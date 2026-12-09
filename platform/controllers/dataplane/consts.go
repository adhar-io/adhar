/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package dataplane

// Shared string constants for the DataPlane reconciler (kept in one place both
// for clarity and to satisfy the goconst linter).
const (
	apiVersionV1alpha1 = "v1alpha1"
	dataPlaneLabelKey  = "adhar.io/dataplane"
	clusterLabelKey    = "adhar.io/cluster"
	// dataPlaneModeLabelKey carries spec.infrastructure.mode on the ArgoCD
	// cluster secret so ApplicationSets can vary the profile per mode.
	dataPlaneModeLabelKey = "adhar.io/dataplane-mode"
	// metricsAPILabelKey marks a plane on which something beneath the platform
	// already serves metrics.k8s.io; the workload ApplicationSet installs no
	// metrics-server there.
	metricsAPILabelKey = "adhar.io/metrics-api"
	keyName            = "name"
)
