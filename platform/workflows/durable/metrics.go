/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import "github.com/prometheus/client_golang/prometheus"

// MetricActivitiesRunning is the interpreter's own "work in flight" gauge. The
// TemporalNamespace composition's KEDA trigger adds it to the task-queue
// backlog so an interpreter is never scaled to zero while a step's Job or a
// code workflow is being waited on (D-40, V-28). It is the interpreter's own
// series because the SDK's temporal_worker_task_slots_used is published only
// through an SDK metrics handler, which the interpreter does not install.
// Its `namespace` label becomes `temporal_namespace` through the PodMonitor's
// exported_namespace relabelling.
const MetricActivitiesRunning = "adhar_durable_activities_running"

var activitiesRunning = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: MetricActivitiesRunning, Help: "Step and code-workflow activities this interpreter is running now.",
}, []string{"namespace"})

func init() { prometheus.MustRegister(activitiesRunning) }

// trackRunning counts one activity in flight until the returned func runs.
func trackRunning(ns string) func() {
	g := activitiesRunning.WithLabelValues(ns)
	g.Inc()
	return g.Dec
}
