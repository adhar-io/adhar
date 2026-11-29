/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

var watchTimeout time.Duration

// pollInterval is how often a run is re-read when the watch cannot be held
// (an identity with get but not watch, or a dropped connection).
var pollInterval = 2 * time.Second

var watchCmd = &cobra.Command{
	Use:   "watch <run>",
	Short: "Follow a run live until it ends, then exit with its outcome",
	Long: `Follow a run: on a terminal the tree is redrawn in place as steps start and
finish; piped, one line is printed per change of state. The command ends when
the run does, with its outcome as the exit code (0 succeeded, 1 failed,
2 error, 4 stopped or terminated), so a script can wait on it.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, name := parseRef(args[0], c.namespaceOf())
		wf, err := follow(ctx(cmd), c, ns, name, true, watchTimeout)
		if err != nil {
			return err
		}
		return outcome(wf)
	},
}

func init() {
	watchCmd.Flags().DurationVar(&watchTimeout, "timeout", 0, "Give up after this long (0: wait for the run to end)")
}

// outcome turns a finished run into the command's exit.
func outcome(wf *unstructured.Unstructured) error {
	s := workflows.StateOf(wf)
	if machineReadable() {
		if err := printMachine(workflows.Summarize(wf)); err != nil {
			return err
		}
	}
	code := workflows.ExitCodeOf(s)
	if code == 0 {
		return nil
	}
	return helpers.ExitCode(code, nil)
}

// follow waits for a run to finish and returns its final object.
//
// It WATCHES the one object (a field selector on its name), so a step that
// starts is shown when it starts rather than at the next poll; when the watch
// cannot be opened or drops, it re-reads every pollInterval instead of failing,
// because seeing the run a little late beats not seeing it.
func follow(c context.Context, cl *clients, ns, name string, live bool, timeout time.Duration) (*unstructured.Unstructured, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		c, cancel = context.WithTimeout(c, timeout)
		defer cancel()
	}
	r := newRedrawer(live && !machineReadable())
	wf, err := getRun(c, cl.dc, ns, name)
	if err != nil {
		return nil, err
	}
	for {
		r.show(wf)
		if workflows.StateOf(wf).Finished() {
			return wf, nil
		}
		next, err := nextVersion(c, cl, wf)
		if err != nil {
			if c.Err() != nil {
				return nil, helpers.ExitCode(workflows.ExitFailed, fmt.Errorf("%s/%s is still %s; stopped waiting", ns, name, workflows.StateOf(wf)))
			}
			return nil, err
		}
		wf = next
	}
}

// resync bounds how long one watch is trusted before the run is re-read
// anyway: a watch that silently stopped delivering must not leave a waiting
// script hanging on a run that ended long ago.
var resync = 30 * time.Second

// nextVersion returns the run once it has changed, or re-read after resync
// (or after pollInterval when it cannot be watched at all).
func nextVersion(c context.Context, cl *clients, wf *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	ri := cl.dc.Resource(workflows.WorkflowGVR).Namespace(wf.GetNamespace())
	wc, cancel := context.WithTimeout(c, resync)
	defer cancel()
	w, err := ri.Watch(wc, metav1.ListOptions{
		FieldSelector:   "metadata.name=" + wf.GetName(),
		ResourceVersion: wf.GetResourceVersion(),
	})
	if err == nil {
		defer w.Stop()
		for {
			select {
			case <-c.Done():
				return nil, c.Err()
			case <-wc.Done():
				return getRun(c, cl.dc, wf.GetNamespace(), wf.GetName())
			case ev, ok := <-w.ResultChan():
				if !ok {
					return getRun(c, cl.dc, wf.GetNamespace(), wf.GetName())
				}
				switch ev.Type {
				case watch.Modified, watch.Added:
					if u, ok := ev.Object.(*unstructured.Unstructured); ok && (u.GetResourceVersion() == "" || u.GetResourceVersion() != wf.GetResourceVersion()) {
						return u, nil
					}
				case watch.Deleted:
					return nil, fmt.Errorf("%s/%s was deleted while being watched", wf.GetNamespace(), wf.GetName())
				case watch.Error:
					return getRun(c, cl.dc, wf.GetNamespace(), wf.GetName())
				}
			}
		}
	}
	select {
	case <-c.Done():
		return nil, c.Err()
	case <-time.After(pollInterval):
	}
	return getRun(c, cl.dc, wf.GetNamespace(), wf.GetName())
}

// redrawer shows successive versions of a run: in place on a terminal, as one
// line per state change otherwise.
type redrawer struct {
	tty   bool
	lines int
	last  string
}

func newRedrawer(live bool) *redrawer {
	tty := false
	if f, ok := stdout.(*os.File); ok && live {
		tty = term.IsTerminal(int(f.Fd()))
	}
	return &redrawer{tty: tty}
}

func (r *redrawer) show(wf *unstructured.Unstructured) {
	if machineReadable() {
		return
	}
	if r.tty {
		frame := renderRun(wf)
		if r.lines > 0 {
			// Up over the previous frame and clear to the end of the screen.
			_, _ = fmt.Fprintf(stdout, "\x1b[%dA\x1b[J", r.lines)
		}
		_, _ = fmt.Fprintln(stdout, frame)
		r.lines = strings.Count(frame, "\n") + 1
		return
	}
	s := workflows.Summarize(wf)
	line := fmt.Sprintf("%s %s %s", s.Name, stateCell(s.State), dash(s.Progress))
	if line != r.last {
		say("%s  %s", now().Format("15:04:05"), line)
		r.last = line
	}
}
