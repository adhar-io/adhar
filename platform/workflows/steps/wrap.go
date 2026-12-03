/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

// Package steps holds what runs INSIDE a durable step's pod (docs/design/0029
// §7.11): the output wrapper and the HTTP step. Both write one JSON object to
// the termination message, which is all of a step that reaches history.
package steps

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"syscall"
)

// TerminationLimit is the kubelet's termination-message cap.
const TerminationLimit = 4096

// ResultTail is how much of stdout becomes `result`.
const ResultTail = 3 * 1024

// Output is what a step writes to its termination message.
type Output struct {
	Result     string            `json:"result,omitempty"`
	Parameters map[string]string `json:"parameters,omitempty"`
	Truncated  []string          `json:"truncated,omitempty"`
}

// tail keeps the last n bytes written to it.
type tail struct {
	n   int
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.n {
		t.buf = t.buf[len(t.buf)-t.n:]
	}
	return len(p), nil
}

// WrapOptions configure the wrapper.
type WrapOptions struct {
	Outputs    map[string]string // name -> path
	RedactEnv  []string          // env vars whose VALUES must never leave the pod (secretKeyRef)
	ScriptEnv  string            // the env var holding a script's source
	ScriptFile string            // where to write it
	Command    []string
	// TerminationLog defaults to /dev/termination-log.
	TerminationLog string
	Stdout, Stderr io.Writer
}

// Wrap runs the step's command, then writes its outputs to the termination
// message, and returns the command's exit code.
func Wrap(o WrapOptions) int {
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	if o.TerminationLog == "" {
		o.TerminationLog = "/dev/termination-log"
	}
	cmdline := append([]string(nil), o.Command...)
	if o.ScriptEnv != "" {
		if err := os.WriteFile(o.ScriptFile, []byte(os.Getenv(o.ScriptEnv)), 0o755); err != nil {
			fmt.Fprintf(o.Stderr, "adhar-wrap: writing the script: %v\n", err)
			return 126
		}
		_ = os.Unsetenv(o.ScriptEnv)
		cmdline = append(cmdline, o.ScriptFile)
	}
	if len(cmdline) == 0 {
		fmt.Fprintln(o.Stderr, "adhar-wrap: no command")
		return 126
	}
	t := &tail{n: ResultTail}
	cmd := exec.Command(cmdline[0], cmdline[1:]...)
	cmd.Stdout = io.MultiWriter(o.Stdout, t)
	cmd.Stderr = o.Stderr
	cmd.Env = os.Environ()
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			code = ee.ExitCode()
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int(ws.Signal())
			}
		default:
			fmt.Fprintf(o.Stderr, "adhar-wrap: %v\n", err)
			code = 127
		}
	}
	out := Output{Result: strings.TrimRight(string(t.buf), "\n"), Parameters: map[string]string{}}
	names := make([]string, 0, len(o.Outputs))
	for n := range o.Outputs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		b, err := os.ReadFile(o.Outputs[n])
		if err != nil {
			if code == 0 {
				fmt.Fprintf(o.Stderr, "adhar-wrap: output %s: %v\n", n, err)
				code = 1
			}
			continue
		}
		out.Parameters[n] = strings.TrimRight(string(b), "\n")
	}
	WriteTermination(o.TerminationLog, Fit(Redact(out, o.RedactEnv)))
	return code
}

// Redact replaces the value of every listed environment variable — the ones the
// kubelet resolved from a Secret — wherever it appears in the outputs, so a
// resolved secret never reaches history from the platform's side (INV-T13).
func Redact(out Output, envs []string) Output {
	var secrets []string
	for _, e := range envs {
		if v := os.Getenv(strings.TrimSpace(e)); len(v) >= 4 {
			secrets = append(secrets, v)
		}
	}
	if len(secrets) == 0 {
		return out
	}
	r := func(s string) string {
		for _, v := range secrets {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
		return s
	}
	out.Result = r(out.Result)
	for k, v := range out.Parameters {
		out.Parameters[k] = r(v)
	}
	return out
}

// Fit makes the output fit the termination message: parameters longer than
// 1 KiB are cut first (the longest first), then the result's head, then any
// parameter — each cut is named in `truncated`.
func Fit(out Output) Output {
	size := func() int { b, _ := json.Marshal(out); return len(b) }
	longest := func(min int) string {
		l := ""
		for k, v := range out.Parameters {
			if len(v) > min && (len(v) > len(out.Parameters[l]) || (len(v) == len(out.Parameters[l]) && k < l)) {
				l = k
			}
		}
		return l
	}
	mark := func(n string) {
		if !contains(out.Truncated, n) {
			out.Truncated = append(out.Truncated, n)
		}
	}
	for size() > TerminationLimit {
		if k := longest(1024); k != "" {
			v := out.Parameters[k]
			out.Parameters[k] = v[:max(1024, len(v)/2)]
			mark(k)
			continue
		}
		if len(out.Result) > 0 {
			cut := min(size()-TerminationLimit, len(out.Result))
			out.Result = out.Result[cut:]
			mark("result")
			continue
		}
		k := longest(0)
		if k == "" {
			break
		}
		out.Parameters[k] = out.Parameters[k][:len(out.Parameters[k])/2]
		mark(k)
	}
	sort.Strings(out.Truncated)
	return out
}

func contains(xs []string, x string) bool {
	for _, e := range xs {
		if e == x {
			return true
		}
	}
	return false
}

// WriteTermination writes the JSON output; failing to is logged, never fatal.
func WriteTermination(path string, out Output) {
	b, _ := json.Marshal(out)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "adhar-wrap: termination message: %v\n", err)
	}
}

// InstallWrapper copies the running binary to dest (the init container: the
// platform image is distroless and has no cp).
func InstallWrapper(dest string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
