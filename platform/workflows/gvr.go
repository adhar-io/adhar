/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

// Package workflows is the shared client side of the platform's Argo
// Workflows engine (design 0026): the resources, the labels Argo and the
// platform stamp, the node graph a run carries (inflated from
// status.compressedNodes when Argo compressed it), the submission and
// resubmission builders, the approval rules, and the argo-server client that
// reaches the engine THROUGH THE API SERVER'S SERVICE PROXY as the caller.
//
// Everything a person can do to a Kubernetes object goes through their own
// kubeconfig; only what argo-server alone serves (retry, memoized resubmit,
// approvals, the archive) goes to argo-server, and it goes there carrying the
// caller's own bearer, so argo-server (auth-mode client) acts as the caller and
// never as itself.
package workflows

import "k8s.io/apimachinery/pkg/runtime/schema"

// Group and version of every Argo Workflows kind.
const (
	Group   = "argoproj.io"
	Version = "v1alpha1"
)

// The Argo Workflows resources the CLI and the console read and write.
var (
	WorkflowGVR                = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "workflows"}
	WorkflowTemplateGVR        = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "workflowtemplates"}
	ClusterWorkflowTemplateGVR = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "clusterworkflowtemplates"}
	CronWorkflowGVR            = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "cronworkflows"}
	WorkflowEventBindingGVR    = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "workfloweventbindings"}
)

// Labels Argo stamps on its objects (design 0026 F-10). Filtering on them is
// cheap: the API server selects by label without reading the objects.
const (
	LabelPhase                   = "workflows.argoproj.io/phase"
	LabelCompleted               = "workflows.argoproj.io/completed"
	LabelWorkflowTemplate        = "workflows.argoproj.io/workflow-template"
	LabelClusterWorkflowTemplate = "workflows.argoproj.io/cluster-workflow-template"
	LabelCronWorkflow            = "workflows.argoproj.io/cron-workflow"
	LabelResubmittedFrom         = "workflows.argoproj.io/resubmitted-from-workflow"
	LabelCreator                 = "workflows.argoproj.io/creator"

	// LabelPodWorkflow is on every pod a run starts; the node it runs is in
	// the AnnotationPodNode* annotations (v4 pod names are not node ids).
	LabelPodWorkflow      = "workflows.argoproj.io/workflow"
	AnnotationPodNodeID   = "workflows.argoproj.io/node-id"
	AnnotationPodNodeName = "workflows.argoproj.io/node-name"
	AnnotationTitle       = "workflows.argoproj.io/title"
	AnnotationDescription = "workflows.argoproj.io/description"
	argoLabelPrefix       = "workflows.argoproj.io/"
)

// Labels and annotations the platform introduces (design 0026 §4.7).
const (
	// AnnotationSubmittedBy is stamped by Kyverno from the API request's
	// username, never by a client: it is what separation of duties compares.
	AnnotationSubmittedBy = "adhar.io/submitted-by"
	// LabelSubmitter is its DNS-safe slug, also written by Kyverno.
	LabelSubmitter = "adhar.io/submitter"
	// LabelTemplateSpecHash records which version of the template a run
	// started from; copied from the template's AnnotationSpecHash.
	LabelTemplateSpecHash = "adhar.io/template-spec-hash"
	AnnotationSpecHash    = "adhar.io/spec-hash"
	LabelHasApprovals     = "adhar.io/has-approvals"
	// Game-day runs: abort means Stop, never Terminate (INV-8).
	LabelChaosGameDay = "adhar.io/chaos-gameday"
	LabelGameDayRun   = "adhar.io/gameday-run"
	LabelGameDayPlan  = "adhar.io/gameday-plan"
)

// ArgoServerService is where argo-server listens in the platform namespace:
// Service argo-server, port "web" (2746), plain HTTP inside the cluster
// (--secure=false; TLS terminates at the Gateway), auth-mode client.
const (
	ArgoServerService = "argo-server"
	ArgoServerPort    = "web"
)
