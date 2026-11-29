/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

var (
	logsNode      string
	logsContainer string
	logsFollow    bool
)

var logsCmd = &cobra.Command{
	Use:   "logs <run> [--node ID|NAME] [-c main|wait|init] [-f]",
	Short: "Print the logs of a run's steps",
	Long: `Print the logs of a run's step pods, oldest first, from the main container
(-c wait or -c init for Argo's own). --node keeps one step. With -f the logs of
every running step are followed, each line prefixed with its step, until the
run ends.

Pods are cleaned up after a run (on success at once, otherwise with the run's
TTL); their logs then live in Loki, and the command says how to find them.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		switch logsContainer {
		case "main", "wait", "init":
		default:
			return fmt.Errorf("-c %q: expected main, wait or init", logsContainer)
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, name := parseRef(args[0], c.namespaceOf())
		return printLogs(ctx(cmd), c, ns, name, logsNode, logsContainer, logsFollow, stdout)
	},
}

func init() {
	logsCmd.Flags().StringVar(&logsNode, "node", "", "Only this step: node id, name or display name")
	logsCmd.Flags().StringVarP(&logsContainer, "container", "c", "main", "Container: main, wait or init")
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "Follow until the run ends")
}

// stepPod is a pod of the run and the step it runs.
type stepPod struct {
	pod  string
	step string
	at   time.Time
}

// podsOf lists the run's pods, by the label Argo puts on each, keeping the
// one step asked for (by the node-id annotation; v4 pod names are not ids).
func podsOf(c context.Context, cs kubernetes.Interface, ns, run string, node *workflows.Node) ([]stepPod, error) {
	list, err := cs.CoreV1().Pods(ns).List(c, metav1.ListOptions{LabelSelector: workflows.LabelPodWorkflow + "=" + run})
	if err != nil {
		return nil, fmt.Errorf("listing the pods of %s/%s: %w", ns, run, err)
	}
	var out []stepPod
	for _, p := range list.Items {
		id := p.Annotations[workflows.AnnotationPodNodeID]
		if node != nil && id != node.ID && p.Name != node.ID {
			continue
		}
		if p.Status.Phase == corev1.PodPending {
			continue
		}
		step := p.Annotations[workflows.AnnotationPodNodeName]
		if step == "" {
			step = p.Name
		}
		out = append(out, stepPod{pod: p.Name, step: step, at: p.CreationTimestamp.Time})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].at.Before(out[j].at) })
	return out, nil
}

func printLogs(c context.Context, cl *clients, ns, name, nodeRef, container string, follow bool, out io.Writer) error {
	wf, err := getRun(c, cl.dc, ns, name)
	if err != nil {
		return err
	}
	var node *workflows.Node
	if nodeRef != "" {
		nodes, err := workflows.Nodes(wf)
		if err != nil {
			return err
		}
		n, err := workflows.FindNode(nodes, nodeRef)
		if err != nil {
			return err
		}
		node = &n
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	started := map[string]bool{}
	for {
		pods, err := podsOf(c, cl.cs, ns, name, node)
		if err != nil {
			return err
		}
		for _, p := range pods {
			if started[p.pod] {
				continue
			}
			started[p.pod] = true
			if !follow {
				_, _ = fmt.Fprintln(out, helpers.Indent(helpers.MutedStyle.Render(fmt.Sprintf("── %s (%s) ──", p.step, p.pod))))
				streamPod(c, cl.cs, ns, p, container, false, "", out, &mu)
				continue
			}
			wg.Add(1)
			go func(p stepPod) {
				defer wg.Done()
				streamPod(c, cl.cs, ns, p, container, true, p.step+" │ ", out, &mu)
			}(p)
		}
		if !follow {
			if len(started) == 0 {
				gone(ns, name, node, out)
			}
			return nil
		}
		if workflows.StateOf(wf).Finished() {
			wg.Wait()
			if len(started) == 0 {
				gone(ns, name, node, out)
			}
			return nil
		}
		select {
		case <-c.Done():
			wg.Wait()
			return nil
		case <-time.After(pollInterval):
		}
		if wf, err = getRun(c, cl.dc, ns, name); err != nil {
			wg.Wait()
			return err
		}
	}
}

// gone explains where the logs of a cleaned-up run are.
func gone(ns, name string, node *workflows.Node, out io.Writer) {
	what := "this run"
	if node != nil {
		what = "step " + node.Label()
	}
	_, _ = fmt.Fprintln(out, helpers.Indent(helpers.MutedStyle.Render(fmt.Sprintf(
		"No pod of %s exists (not started yet, or cleaned up after the run). Logs of cleaned-up pods are in Loki:\n"+
			"  {namespace=%q, pod=~%q}   (Grafana → Explore, or `adhar logs search %s --namespace=%s`)",
		what, ns, name+"-.*", name, ns))))
}

func streamPod(c context.Context, cs kubernetes.Interface, ns string, p stepPod, container string, follow bool, prefix string, out io.Writer, mu *sync.Mutex) {
	stream, err := cs.CoreV1().Pods(ns).GetLogs(p.pod, &corev1.PodLogOptions{Container: container, Follow: follow}).Stream(c)
	if err != nil {
		mu.Lock()
		_, _ = fmt.Fprintln(out, helpers.Indent(helpers.MutedStyle.Render(fmt.Sprintf("(cannot read the %s logs of %s: %v)", container, p.pod, err))))
		mu.Unlock()
		return
	}
	defer func() { _ = stream.Close() }()
	sc := bufio.NewScanner(stream)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		mu.Lock()
		_, _ = fmt.Fprintln(out, prefix+sc.Text())
		mu.Unlock()
	}
}
