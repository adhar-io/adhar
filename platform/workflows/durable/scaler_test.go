/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// D-40, V-23, V-28: the interpreter's KEDA trigger must read series that
// exist, or a sleeping interpreter never wakes (a run waits forever) and a
// busy one is scaled in under a running step. Each term was checked at its
// source: the server's backlog gauge is labelled `taskqueue` (temporal
// v1.32.2 common/metrics/tags.go), the in-flight gauge is this package's own,
// and the pending-request count is the temporal package's recording rule.
// The server's reporter rewrites "-" and "." in label VALUES to "_" (seen live
// on EKS, 2026-12-10: taskqueue="adhar_interpreter", temporal_namespace=
// "dev_adhar"), so the backlog term must match the rewritten names.
func TestInterpreterScalerReadsSeriesThatExist(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	comp, err := os.ReadFile(filepath.Join(root, "platform/controlplane/configuration/compositions/temporalnamespace/local.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s+query: \{\{ printf "(.*)" (\(\$ns \| replace "-" "_"\)|\$ns) `).FindSubmatch(comp)
	if m == nil {
		t.Fatal("the ScaledObject's prometheus query was not found")
	}
	q := string(m[1])
	if string(m[2]) != `($ns | replace "-" "_")` {
		t.Errorf("the backlog term is matched against the namespace as written (%s); the server reports it with - and . rewritten to _", m[2])
	}
	for _, want := range []string{`approximate_backlog_count{temporal_namespace=~\"%s(_adhar)?\"`, `taskqueue=\"adhar_interpreter\"`, MetricActivitiesRunning + `{temporal_namespace=`, `adhar_durable_requests_pending{namespace=`} {
		if !strings.Contains(q, want) {
			t.Errorf("the scaler query lacks %s: %s", want, q)
		}
	}
	for _, never := range []string{`task_queue=`, `temporal_worker_`, `adhar-interpreter`, `.adhar)`} {
		if strings.Contains(q, never) {
			t.Errorf("the scaler query reads %s, which the server/interpreter never publish: %s", never, q)
		}
	}
	rules, err := os.ReadFile(filepath.Join(root, "platform/stack/packages/application/temporal/manifests/platform/rules.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rules), "record: adhar_durable_requests_pending") {
		t.Error("nothing records adhar_durable_requests_pending: a new DurableRun would never wake a sleeping interpreter")
	}
}
