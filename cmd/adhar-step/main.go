/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

// Command adhar-step is what runs INSIDE a durable workflow step's pod
// (docs/design/0029 §7.11), shipped in the platform image beside /adhar:
//
//	adhar-step install DEST      the init container: copy itself into the step's emptyDir
//	adhar-step wrap [flags] -- CMD [ARGS...]
//	                             run the step's command, then write its result and
//	                             declared outputs to the termination message
//	adhar-step http              an HTTP step, from the tenant namespace
//
// It is a separate, small binary on purpose: the init container copies it into
// every step pod, and the platform binary is ~250 MB (copying it OOM-killed the
// init container in the T1 live run).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"adhar-io/adhar/platform/workflows/steps"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: adhar-step install DEST | wrap [flags] -- CMD... | http")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "install":
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: adhar-step install DEST")
			os.Exit(2)
		}
		if err := steps.InstallWrapper(os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "adhar-step install: %v\n", err)
			os.Exit(1)
		}
	case "wrap":
		fs := flag.NewFlagSet("wrap", flag.ExitOnError)
		var outputs multi
		fs.Var(&outputs, "output", "an output parameter NAME=PATH (repeatable)")
		redact := fs.String("redact-env", "", "env vars from Secrets whose values never leave the pod")
		scriptEnv := fs.String("script-env", "", "env var holding a script source")
		scriptFile := fs.String("script-file", "", "where the script source is written")
		_ = fs.Parse(os.Args[2:])
		outs := map[string]string{}
		for _, o := range outputs {
			name, path, ok := strings.Cut(o, "=")
			if !ok {
				fmt.Fprintf(os.Stderr, "adhar-step wrap: --output %q is not NAME=PATH\n", o)
				os.Exit(2)
			}
			outs[name] = path
		}
		var red []string
		if *redact != "" {
			red = strings.Split(*redact, ",")
		}
		os.Exit(steps.Wrap(steps.WrapOptions{Outputs: outs, RedactEnv: red, ScriptEnv: *scriptEnv, ScriptFile: *scriptFile, Command: fs.Args()}))
	case "http":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		code := steps.HTTPStep(ctx, "/dev/termination-log", nil)
		stop()
		os.Exit(code)
	default:
		fmt.Fprintf(os.Stderr, "adhar-step: unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}
