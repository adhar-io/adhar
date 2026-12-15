# Low-Level Design — Control-plane / Data-plane separation

Detailed design for [ADR-0023](../adr/0023-control-dataplane-separation.md). This is the single, authoritative design document: it specifies the goals/invariants, the actual Go types, CRD schema, controller reconcile logic, RBAC, manifests, placement, connectivity, migration, CLI wiring, milestones, risks, and tests down to file-and-function level. Status tracking lives in the [Roadmap](../ROADMAP.md) (Phase 2).

> **As-built status (re-verified against v0.1.82, 2026-12-08).** The `DataPlane` API and its controller are
> built: `vcluster` and `adopt` modes are live-verified on DigitalOcean, `composite` is built but untested
> live. Karmada fleet registration (push mode), declarative Cilium Cluster Mesh peering, observability-hub
> wiring, the fleet roll-up, `adhar get dataplanes`, `adhar fleet list|drift|upgrade` and
> `adhar upgrade split-planes` exist, and the plane-isolation policy ships (Audit). NOT built: the
> control/workload package split (§3–§4.1), environment placement bindings and Karmada placement policies
> (§5), the default local vcluster data plane and `--single` (§7), `adhar dataplane check|logs|describe`
> (§8–§9), controller metrics (§12), and most of the test plan (§10). Sections below are marked
> **as built** or **🔜 not built**; §15 lists the drift.

## 0. Goals & invariants

- **INV-1** Application workloads run only on data planes; the control plane runs only fleet/platform services.
- **INV-2** One control plane manages N data planes through a single first-class `DataPlane` API with aggregate status.
- **INV-3** App→data-plane placement is declared in Git and enforced by Karmada/ApplicationSet, never implicit.
- **INV-4** The separation is exercised at every topology (T1 vcluster data plane → T3 physical fleet); nothing is T3-only.
- **INV-5** Migration from today's dual-role cluster is reversible and staged — no flag day.

## 1. API types (`api/v1alpha1/dataplane_types.go`)

New CRD in the existing group (`platform.adhar.io/v1alpha1`), matching the style of `adharplatform_types.go` (condition slices, `EnvironmentProvider` reuse, `FieldManager = "adhar"`).

```go
package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// DataPlaneInfraMode selects how the underlying cluster is realised.
type DataPlaneInfraMode string

const (
	InfraModeComposite DataPlaneInfraMode = "composite" // Crossplane Cluster
	InfraModeVCluster  DataPlaneInfraMode = "vcluster"  // vcluster on the control plane (T1/T2)
	InfraModeAdopt     DataPlaneInfraMode = "adopt"     // register an existing kubeconfig
)

// DataPlaneProfile is the thin-agent bundle a data plane runs.
type DataPlaneProfile string

const (
	ProfileStandard DataPlaneProfile = "standard" // metrics-server, kyverno(+policies), alloy, eso-agent, spire-agent, gateway
	ProfileEdge     DataPlaneProfile = "edge"     // standard minus heavy collectors
	ProfileGPU      DataPlaneProfile = "gpu"      // standard + device-plugin, GPU feature discovery
	ProfileIsolated DataPlaneProfile = "isolated" // standard + stricter NetworkPolicies, dedicated node pools
)

// DataPlane condition types (metav1.Condition.Type values).
const (
	DataPlaneInfraReady        = "InfraReady"
	DataPlaneRegistered        = "Registered"
	DataPlaneAgentsReady       = "AgentsReady"
	DataPlaneMeshJoined        = "MeshJoined"
	DataPlaneFleetJoined        = "FleetJoined" // Karmada membership (as built; not in the original design)
	DataPlaneObservabilityWired = "ObservabilityWired"
	DataPlaneReady             = "Ready" // aggregate
)

// Condition reasons.
const (
	ReasonProvisioning     = "Provisioning"
	ReasonInfraReady       = "InfraReady"
	ReasonRegistering      = "Registering"
	ReasonAgentsProgressing = "AgentsProgressing"
	ReasonMeshConnecting   = "MeshConnecting"
	ReasonFleetJoining     = "FleetJoining"
	ReasonFleetNotInstalled = "FleetNotInstalled" // no Karmada in this profile — not a failure
	ReasonReady            = "Ready"
	ReasonError            = "ReconcileError"
)

type NodePoolSpec struct {
	Name  string `json:"name"`
	Size  string `json:"size"`
	Count int    `json:"count"`
	// +optional
	GPU bool `json:"gpu,omitempty"`
}

type DataPlaneInfrastructure struct {
	// +kubebuilder:validation:Enum=composite;vcluster;adopt
	Mode DataPlaneInfraMode `json:"mode"`
	// +optional
	Provider EnvironmentProvider `json:"provider,omitempty"` // for mode=composite
	// +optional
	Region string `json:"region,omitempty"`
	// Version is the target Kubernetes version (passed to the Cluster XR; edited by `adhar fleet upgrade`).
	// +optional
	Version string `json:"version,omitempty"`
	// +optional
	NodePools []NodePoolSpec `json:"nodePools,omitempty"`
	// CompositeRef links the Cluster XR the controller created (mode=composite).
	// +optional
	CompositeRef *NamedRef `json:"compositeRef,omitempty"`
	// KubeconfigSecretRef references a kubeconfig secret (mode=adopt).
	// +optional
	KubeconfigSecretRef *NamedRef `json:"kubeconfigSecretRef,omitempty"`
}

type NamedRef struct {
	Name string `json:"name"`
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

type DataPlaneMesh struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
}

type DataPlaneObservability struct {
	// Hub is the control-plane mesh identity that stores telemetry (default "adhar-mgmt").
	// +optional
	Hub string `json:"hub,omitempty"`
}

type DataPlanePlacement struct {
	// Labels are stamped on the ArgoCD cluster secret AND on this plane's
	// Karmada member Cluster, so ApplicationSet cluster generators and Karmada
	// PropagationPolicy cluster affinity can both select this plane.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// DataPlaneSpec is the desired state.
type DataPlaneSpec struct {
	Infrastructure DataPlaneInfrastructure `json:"infrastructure"`
	// +kubebuilder:validation:Enum=standard;edge;gpu;isolated
	// +kubebuilder:default=standard
	Profile DataPlaneProfile `json:"profile,omitempty"`
	// +optional
	Mesh DataPlaneMesh `json:"mesh,omitempty"`
	// +optional
	Observability DataPlaneObservability `json:"observability,omitempty"`
	// +optional
	Placement DataPlanePlacement `json:"placement,omitempty"`
}

// DataPlaneStatus is the observed state.
type DataPlaneStatus struct {
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// +optional
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`
	// +optional
	ArgoCDCluster string `json:"argocdCluster,omitempty"`
	// KarmadaCluster is the fleet member name, empty when no Karmada hub is installed.
	// +optional
	KarmadaCluster string `json:"karmadaCluster,omitempty"`
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// +optional
	AppCount int `json:"appCount,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=dp
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.infrastructure.mode`
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.infrastructure.provider`
// +kubebuilder:printcolumn:name="Apps",type=integer,JSONPath=`.status.appCount`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type DataPlane struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DataPlaneSpec   `json:"spec,omitempty"`
	Status            DataPlaneStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DataPlaneList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DataPlane `json:"items"`
}

func init() { SchemeBuilder.Register(&DataPlane{}, &DataPlaneList{}) }
```

**As built.** `make manifests generate` regenerates the CRD and `zz_generated.deepcopy.go`. The CRD is embedded as `platform/controllers/resources/platform.adhar.io_dataplanes.yaml` and installed by `EnsureCRDs` ([crd.go](../../platform/controllers/crd.go)) alongside the other three.

The aggregate roll-up on `AdharPlatform` (as built — the shape differs from the original sketch, which had `readyDataPlanes`/`placedApps`):

```go
// api/v1alpha1/adharplatform_types.go — AdharPlatformStatus.Fleet *FleetStatus
type FleetStatus struct {
	DataPlanes int          `json:"dataPlanes"`
	Ready      int          `json:"ready"`
	Planes     []FleetPlane `json:"planes,omitempty"` // name, mode, ready, apps, kubernetesVersion
}
// Written by the DataPlane reconciler (rollUpFleet), not the AdharPlatform reconciler,
// after every reconcile and finalize.
```

## 2. Controller (`platform/controllers/dataplane/`)

Files (as built): `controller.go` (reconcile, finalize, fleet roll-up), `infra.go` (composite/vcluster/adopt), `register.go` (ArgoCD), `karmada.go` (fleet membership), `agents.go` (profile health), `mesh.go` + `mesh_peering.go` (Cilium Cluster Mesh), `observability.go` (hub wiring), `conditions.go`, `consts.go`. Registered in `platform/controllers/run.go` with the other controllers (AdharPlatform, GitRepository, CustomPackage, node autoscaler).

### 2.1 Reconcile as a phase pipeline

State machine — each phase gates the next; a failed phase sets its condition `False` and requeues; a satisfied phase sets it `True` and proceeds. Mirrors the `AdharPlatformReconciler` requeue idiom (`defaultRequeueTime` = 30s, `errRequeueTime` = 5s). **As built**, a phase 2b sits between `Registered` and `AgentsReady`: `ensureKarmadaRegistration` sets `FleetJoined` (True/`FleetNotInstalled` when no Karmada hub exists; False/`FleetJoining` while the hub has not confirmed the member) and never blocks the later phases.

```
                 +-----------+   ok   +------------+  ok  +-------------+
  reconcile ---> | InfraReady| -----> | Registered | ---> | AgentsReady |
                 +-----------+        +------------+      +-------------+
                       |                                        |
                    not ready (requeue 30s)               ok    v
                                              +-----------+  +---------------------+
                                              | MeshJoined| <-| ObservabilityWired |
                                              +-----------+  +---------------------+
                                                    |                 (skip if disabled)
                                                    v
                                               +---------+
                                               |  Ready  |  -> requeue defaultRequeueTime (steady poll)
                                               +---------+
```

```go
func (r *DataPlaneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	dp := &v1alpha1.DataPlane{}
	if err := r.Get(ctx, req.NamespacedName, dp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// Finalizer for orderly teardown (deregister ArgoCD, delete Cluster/vcluster).
	if !dp.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, dp)
	}
	if !controllerutil.ContainsFinalizer(dp, dataPlaneFinalizer) {
		controllerutil.AddFinalizer(dp, dataPlaneFinalizer)
		return ctrl.Result{Requeue: true}, r.Update(ctx, dp)
	}

	// Phase 1 — infra
	kube, ready, err := r.ensureInfra(ctx, dp) // returns a client to the data plane once reachable
	if err != nil { return r.fail(ctx, dp, DataPlaneInfraReady, err) }
	if !ready { r.setCond(dp, DataPlaneInfraReady, metav1.ConditionFalse, ReasonProvisioning, "waiting for infra")
		return r.progress(ctx, dp, 30*time.Second) }
	r.setCond(dp, DataPlaneInfraReady, metav1.ConditionTrue, ReasonInfraReady, "cluster reachable")

	// Phase 2 — register with ArgoCD (create/patch the cluster secret + placement labels)
	argoName, err := r.ensureArgoRegistration(ctx, dp, kube)
	if err != nil { return r.fail(ctx, dp, DataPlaneRegistered, err) }
	dp.Status.ArgoCDCluster = argoName
	r.setCond(dp, DataPlaneRegistered, metav1.ConditionTrue, ReasonReady, "registered")

	// Phase 2b (as built) — Karmada fleet membership; additive, never blocking
	fleetName, fleetReady, err := r.ensureKarmadaRegistration(ctx, dp)
	// … sets FleetJoined, dp.Status.KarmadaCluster = fleetName

	// Phase 3 — thin-agent profile healthy on the data plane
	if ok, err := r.ensureAgents(ctx, dp); err != nil {
		return r.fail(ctx, dp, DataPlaneAgentsReady, err)
	} else if !ok {
		r.setCond(dp, DataPlaneAgentsReady, metav1.ConditionFalse, ReasonAgentsProgressing, "agents converging")
		return r.progress(ctx, dp, 20*time.Second)
	}
	r.setCond(dp, DataPlaneAgentsReady, metav1.ConditionTrue, ReasonReady, "agents healthy")

	// Phase 4 — mesh (optional)
	if dp.Spec.Mesh.Enabled {
		if ok, err := r.ensureMesh(ctx, dp, kube); err != nil {
			return r.fail(ctx, dp, DataPlaneMeshJoined, err)
		} else if !ok { return r.progress(ctx, dp, 30*time.Second) }
	}
	r.setCond(dp, DataPlaneMeshJoined, condFrom(dp.Spec.Mesh.Enabled), ReasonReady, "")

	// Phase 5 — observability hub wiring
	if err := r.ensureObservability(ctx, dp, kube); err != nil {
		return r.fail(ctx, dp, DataPlaneObservabilityWired, err)
	}
	r.setCond(dp, DataPlaneObservabilityWired, metav1.ConditionTrue, ReasonReady, "")

	// Aggregate
	dp.Status.AppCount = r.countPlacedApps(ctx, argoName)
	r.setCond(dp, DataPlaneReady, metav1.ConditionTrue, ReasonReady, "data plane ready")
	dp.Status.ObservedGeneration = dp.Generation
	if err := r.Status().Update(ctx, dp); err != nil { return ctrl.Result{}, err }
	r.rollUpFleet(ctx) // AdharPlatform.status.fleet
	return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
}
```

### 2.2 Phase implementations (as built)

- **`ensureInfra`** — switch on `spec.infrastructure.mode`:
  - `composite` (`ensureComposite`): server-side apply a `Cluster` XR (see §2.3) owned by the DataPlane, record `spec.infrastructure.compositeRef` once, and wait for the composition to publish `<dp>-kubeconfig` in `adhar-system`. A missing Cluster CRD is tolerated (envtest).
  - **Plane identity** (`plane_identity.go`, composite and vcluster): the provider's `<dp>-kubeconfig` is used ONCE, to create ServiceAccount `kube-system/adhar-dataplane` (cluster-admin, long-lived token Secret) on the plane and publish `<dp>-access`, which every later phase reads. What the provider's kubeconfig carries differs by cloud, so `withProviderCredential` fills the gap first: GKE's has an empty user, so a Google token is added from the `gcp-credentials` Secret (else ambient credentials); an EKS kubeconfig published by the composition's `ClusterAuth` carries a provider-minted bearer token and is used as is, and one whose user is an `aws eks get-token` / `aws-iam-authenticator token` exec plugin has the plugin replaced by a token minted in process (`dataplane/ekstoken`: presigned `sts:GetCallerIdentity`, `x-k8s-aws-id: <cluster>` signed in, `X-Amz-Expires=60`, re-minted before its 14-minute lifetime ends) as the `aws-credentials` identity (else ambient), which the EKS composition makes cluster-admin through `accessConfig.bootstrapClusterCreatorAdminPermissions`. Any other exec plugin, and any other cloud whose kubeconfig has no credential, is an explicit error — the plane is never tried anonymously.
  - `vcluster` (`ensureVCluster`): apply an Argo CD Application `dp-<name>-vcluster` (chart `vclusterChartVersion` 0.36.1, finalizer `resources-finalizer.argocd.argoproj.io`) that installs vcluster into namespace `dp-<name>` on the control plane, with metrics proxied from the host and ingress off; mirror vcluster's `vc-<name>` Secret into `adhar-system/<dp>-kubeconfig` and verify the API server answers. See [design 0016](0016-vcluster-local-first-development.md).
  - `adopt` (`ensureAdopt`): load `kubeconfigSecretRef`, build the client, verify discovery.
- **`ensureArgoRegistration`** — SSA the Argo CD cluster `Secret` (`argocd.argoproj.io/secret-type: cluster`) with server + config, labelled `adhar.io/dataplane`, `adhar.io/cluster` (what the workload ApplicationSet selects), `adhar.io/dataplane-mode`, plus `spec.placement.labels`.
- **`ensureKarmadaRegistration`** — when a Karmada hub is installed (`fleetClient` returns nil otherwise), write the member credential Secret and a `cluster.karmada.io` `Cluster` in **Push** mode carrying the placement labels. Push, not pull: pull would give every data plane a credential to the fleet API. A kubeconfig without a bearer token is refused.
- **`ensureAgents`** — ready when the Argo CD cluster secret exists and every Application targeting this cluster is `Healthy` (no targeted apps yet ⇒ ready). It does not create anything: the workload ApplicationSet (§4.2) places the profile by label.
- **`ensureMesh`** — `ensureMeshPeering` writes each cluster's coordinates into the other's clustermesh Secrets declaratively (the cilium CLI cannot connect a manifest-installed Cilium); a Job `clustermesh-connect-<dp>` (image `quay.io/cilium/cilium-cli:v0.18.6`, distroless, steps as initContainers) then runs `cilium clustermesh status --wait` against both contexts, and `MeshJoined` is True only once it succeeds. No SPIFFE trust-domain registration (SPIRE is not shipped).
- **`ensureObservability`** — SSA namespace `adhar-system` (labelled `adhar.io/plane: data`) and ConfigMap `observability-hub` onto the data plane with `HUB_MIMIR_URL`, `HUB_LOKI_URL`, `HUB_TEMPO_URL`, `HUB_CLUSTER_NAME`, `hub` (default `adhar-mgmt`) and `profile`.
- **`finalize`** — in order: unlabel the Argo CD cluster secret so the workload ApplicationSet stops regenerating (`stopPlacingApps`), delete the plane's Applications and wait for them while Argo CD can still reach the cluster (`deletePlacedApps`), remove the mesh peering, deregister from Karmada (best effort), delete the Argo CD cluster secret, delete controller-created infra (never `adopt`), remove the finalizer, roll up the fleet.

### 2.3 Cluster XR authored by the controller (mode=composite) — as built (`clusterFor`)

```yaml
apiVersion: platform.adhar.io/v1alpha1
kind: Cluster
metadata:
  name: <dp>
  namespace: adhar-system
  labels: { adhar.io/dataplane: <dp> }
  ownerReferences: [ <DataPlane> ]      # GC when the DataPlane is deleted
spec:
  crossplane:
    compositionSelector:                 # Crossplane v2 reads spec.crossplane.*
      matchLabels: { feature: cluster, provider: <compositionProvider(provider)> }
  compositionSelector: { … same … }      # legacy copy for the XRD's required field
  parameters:
    provider: <xrdProvider(provider)>
    region: <region>
    version: <version>
    controlPlane: { endpointAccess: Public }
    nodePools: [ { name, instanceType, count, gpu? } ]   # default: one pool of 2 × defaultNodeSize(provider)
    displayName: <dp>
  writeConnectionSecretToRef: { name: <dp>-kubeconfig, namespace: adhar-system }
```

The selected compositions are the managed ones in `compositions/cluster/` (`aws-eks`, `azure-aks`, `gcp-gke`, `digitalocean-doks`, `civo-k3s`, `kind-kubernetes`); there is no kubeadm-on-raw-compute composition (see [design 0022](0022-custom-clusters-no-managed-k8s.md)).

### 2.4 `SetupWithManager`

**As built** — deliberately only core types:

```go
func (r *DataPlaneReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.DataPlane{}).
		Owns(&corev1.Secret{}).
		Complete(r)
}
```

The designed `Owns(Cluster)` and `Watches(Application)` were removed: both CRDs arrive late in (or after) bootstrap, and a watch on a not-yet-registered kind blocks the manager's cache sync until `WaitForCacheSyncTimeout` kills it — which once left Argo CD empty on a fresh `adhar up`. Progress on infra and app health is picked up by the 30s requeue instead.

## 3. Package `plane` label and split — 🔜 partly built

> **As built:** the bootstrap controller labels `adhar-system` `adhar.io/plane: control`
> (`controller.go`); the hierarchy compositions stamp `adhar.io/plane: workload` on what they emit; the
> workload ApplicationSet's elements carry `plane` (`both`/`workload`); and in the platform ApplicationSets
> only the 11 AI elements carry `plane: "control"`. Nothing reads the `plane` key (no template or generator
> references `.plane`) and no parity test requires it. The design below is not implemented.

Every package directory declares its plane via an annotation consumed by the appset generator and a Kyverno check:

- Add `adhar.io/plane: control | workload | both` to each package's kustomization/label set. Agents that must also run on the control plane (metrics-server, kyverno, alloy) are `both`.
- The list generator elements in the appsets carry `plane` so a single source of truth drives placement.

## 4. ApplicationSets

### 4.1 `platform/stack/adhar-appset-control.yaml` — 🔜 not built

The control plane is still served by the existing platform ApplicationSets (`adhar-appset-local.yaml` /
`adhar-appset-production.yaml`), which deploy every enabled package to Argo CD's built-in `in-cluster`
destination. The proposed split:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: ApplicationSet
metadata: { name: adhar-control, namespace: adhar-system }
spec:
  goTemplate: true
  generators:
    - matrix:
        generators:
          - clusters: { selector: { matchLabels: { "argocd.argoproj.io/secret-type": "local" } } }  # in-cluster only
          - list:
              elements:   # only plane in (control, both)
                - { packageName: argo-cd,   plane: control, manifestPath: "core/argo-cd/manifests" }
                - { packageName: gitea,     plane: control, manifestPath: "core/gitea/manifests" }
                - { packageName: keycloak,  plane: control, manifestPath: "security/keycloak/manifests" }
                - { packageName: adhar-ai,  plane: control, manifestPath: "ai/adhar-ai/manifests" }
                # …crossplane, vault, external-secrets, cert-manager, hub(grafana/mimir/loki/tempo), harbor, karmada, kargo, console
  template: { … same source/syncPolicy shape as today … }
```

### 4.2 `platform/stack/adhar-appset-workload.yaml` — thin profile as built; app catalog 🔜

**As built:** ApplicationSet `adhar-workload-clusters` with two matrix generators over Argo CD clusters
labelled `adhar.io/cluster` (the management cluster's `in-cluster` destination has no such label):
non-vcluster planes get `metrics-server`, `kyverno`, `kyverno-policies`, `alloy` (`plane: both`) and
`external-secrets` (`plane: workload`); vcluster planes (`adhar.io/dataplane-mode: vcluster`) get the same
minus metrics-server, which vcluster proxies from the host. Apps are named `<cluster>-<package>`. The CLI
seeds it with the other appsets. Profiles (`standard|edge|gpu|isolated`) are recorded in the
`observability-hub` ConfigMap but do not yet change which agents are placed.

**🔜** Add the `plane in (workload, both)` app packages, gated by placement labels via the cluster generator selector, and let the **cluster selector** + Karmada decide which data plane receives which app.

## 5. Placement — environments repo + Karmada

### 5.1 Environment→plane binding (`environments/<env>/placement.yaml`) — 🔜 not built

`platform/stack/environments/{local,dev,test,prod}/` carry only `config.yaml`.

```yaml
placement:
  environment: production
  dataPlaneSelector:
    matchLabels: { tier: production, region: sgp1 }
```

### 5.2 Karmada placement (packaged; one policy per environment)

**As built:** Karmada (`core/karmada`, `installMode: host`) is enabled in production and off locally.
Members are registered by the DataPlane controller (`ensureKarmadaRegistration`),
which creates the `cluster.karmada.io` `Cluster` in **Push** mode (§2.2) and copies the
plane's placement labels onto it — so the selector below reads the same labels
the ArgoCD cluster secret carries. **🔜** No `PropagationPolicy` ships yet: the
package has only `manifests/install.yaml`, with no `placement/` directory.

```yaml
apiVersion: policy.karmada.io/v1alpha1
kind: PropagationPolicy
metadata: { name: apps-production, namespace: adhar-system }
spec:
  placement:
    clusterAffinity:
      labelSelector:
        matchLabels: { tier: production }
  # Apps themselves come via ArgoCD. Karmada owns the fleet-wide objects that
  # must exist identically on every matching plane and that no single
  # Application should own — the baseline NetworkPolicies, the per-plane pull
  # secret, team RBAC.
  resourceSelectors:
    - apiVersion: networking.k8s.io/v1
      kind: NetworkPolicy
```

**The split is by object, never by cluster**, and it is not negotiable: two
controllers that both continuously enforce one object fight forever (the CNPG /
selfHeal failure). ArgoCD owns everything under `packages/`; Karmada owns only
what is declared under the karmada package's `placement/` directory.

## 6. Enforcement (`platform/stack/packages/security/adhar-policy-packs/manifests/plane-isolation.yaml`)

**As built** — a Kyverno 1.20 CEL `ValidatingPolicy` (the legacy `ClusterPolicy` sketched originally enforces
nothing on 1.20), proven by `policy-tests/plane-isolation`:

```yaml
apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata:
  name: control-plane-no-apps
  labels: { adhar.io/policy-pack: plane-isolation, adhar.io/plane: control }
spec:
  failurePolicy: Ignore              # a Kyverno outage never wedges the platform (ADR-0012)
  validationActions: [Audit]         # -> [Deny] after migration (M5)
  evaluation: { background: { enabled: true } }
  matchConstraints:
    resourceRules:
      - apiGroups: ["*"]             # any group's Deployment/…/Rollout, Volcano Job/CronJob included
        apiVersions: ["*"]
        operations: [CREATE, UPDATE]
        resources: [deployments, statefulsets, daemonsets, jobs, cronjobs, rollouts]
    namespaceSelector:               # excludes adhar.io/plane=control + named system namespaces
      matchExpressions: [ … ]
  validations:
    - expression: "false"
      messageExpression: "… application workloads must target a data plane (ADR-0023) …"
```

`adhar-system` carries `adhar.io/plane: control` (stamped by the bootstrap controller); anything else is
reported. **Note:** `adhar-policy-packs` is `enabled: "false"` in both the local and production profiles, so
the policy is not deployed by default.

## 7. Local data plane (T1) — vcluster — 🔜 not built

`adhar up` does not create a data plane, and there is no `--single` flag: a local platform is still the
collapsed dual-role cluster. The same result is reachable by hand — `adhar upgrade split-planes --execute`
creates `DataPlane/local` (mode vcluster), and the `vcluster` package is off locally. The original plan:

`adhar up` (local) after the foundation:

1. Create namespace `dp-local` labeled `adhar.io/plane: data`.
2. Helm-template vcluster (values pin: sync ingresses off, expose via the host Gateway, storage = local-path) into `dp-local`.
3. Register the vcluster with the local ArgoCD as cluster `local` with labels `{ tier: local }`.
4. The workload appset places app packages into cluster `local` (the vcluster); the control appset keeps platform services on the host.
5. `adhar up --single` bypasses steps 1-4 (collapsed dual role) for constrained laptops.

## 8. Cross-plane connectivity (implementation)

| Dependency | Concrete wiring |
|---|---|
| OIDC | Keycloak `HTTPRoute` on the control plane; data-plane apps use the external issuer URL + `validate_server_cert:false` for self-signed (the proven console/JupyterHub pattern) |
| Secrets | Each data plane runs an ESO instance with a `ClusterSecretStore` pointing at the control-plane Vault (`https://vault.<domain>`), auth via a SPIFFE-scoped Kubernetes auth role |
| Registry | Harbor robot account per data plane, delivered as a pull secret through ESO |
| East-west | Cilium Cluster Mesh; `CiliumNetworkPolicy` gates cross-plane calls by SPIFFE identity |
| Telemetry | Alloy `remote_write`/OTLP to Mimir/Loki/Tempo ingest `HTTPRoute`s, cluster label = DataPlane name |

**As built:** OIDC, secrets (ESO is in the thin profile; the production store is OpenBao, still named
`vault`), telemetry (`observability-hub` ConfigMap) and east-west (Cluster Mesh) have their mechanisms;
SPIFFE identities are not used (SPIRE does not ship), and a per-plane Harbor robot is not composed.
**🔜** `adhar dataplane check <name>` (one probe per row, pass/fail table) is not built.

## 9. CLI (`cmd/get/dataplanes.go`, `cmd/fleet/`, `cmd/migrate/`)

- **As built:** `adhar get dataplanes [name]` (aliases `dataplane`, `dp`, `dps`) — table from `DataPlaneList`.
- **As built:** `adhar fleet list|drift|upgrade` (alias `planes`) — acts across every DataPlane; `upgrade --to-version` rolls `spec.infrastructure.version` out in canary waves gated on Ready (`--canary`, `--batch-size`, `--selector`, `--rollback-on-failure`, `--dry-run`). The version reaches only `composite` planes (it is a `Cluster` XR parameter); the vcluster Application does not read it.
- **As built:** `adhar upgrade split-planes [--execute] [--name local]` — mounted under `adhar upgrade` (`migrate.Migrations()` in `cmd/main.go`). Dry run by default: prints the five-step plan with each step's status; `--execute` performs only step 1 (create the `DataPlane`, mode vcluster). Steps 3 and 5 (placement bindings, Audit→Deny) are left to the operator as Git changes.
- **🔜** `adhar dataplane check <name>` — connectivity contract probes (§8).
- **🔜** `adhar dataplane logs/describe <name>` — proxied through the control plane.

## 10. Tests

**As built:** `platform/controllers/dataplane/karmada_test.go` (registration skipped without Karmada,
placement labels on the member, push mode, token-less kubeconfig refused, deregistration tolerates a missing
fleet); `cmd/fleet/plan_test.go` (wave planning); `policy-tests/plane-isolation` (run by
`make policy-test`); `status_ownership_test.go` / `event_filter_test.go` in the AdharPlatform controller
cover the fleet roll-up's status writes. There is no envtest for the phase pipeline and no e2e. The rest of this section is
the 🔜 plan.

- **Unit**: `dataplane_types_test.go` (enum validation via envtest apply), deepcopy round-trip.
- **envtest** (`platform/controllers/dataplane/controller_test.go`): fake Cluster (unstructured) + fake ArgoCD Application/Secret; assert condition progression InfraReady→…→Ready, finalizer teardown, app recount on Application health change.
- **parity** (`parity_test.go` additions): assert every package's `plane` label is set; no `plane: workload` element appears in `adhar-appset-control.yaml`; control and workload appsets together cover the same package set as today (superset invariant).
- **policy** (`chainsaw`/kyverno-test): app Deployment denied in a non-control namespace on the control plane; admitted in a data-plane namespace.
- **e2e T1** (`tests/e2e/bootstrap`): after `adhar up`, assert a `DataPlane` named `local` is `Ready`, a sample app's pods run in the vcluster (not `adhar-system`), and `adhar-system` has zero `plane: workload` workloads.
- **e2e T3 (live)**: a `DataPlane` provisions a cloud plane, registers, gets agents, joins mesh, receives a placed app, reports `Ready`; delete-and-recreate drill (control plane unaffected).

## 11. File inventory

```
api/v1alpha1/dataplane_types.go                         (built)
api/v1alpha1/adharplatform_types.go                     (built: FleetStatus / FleetPlane)
platform/controllers/dataplane/{controller,infra,register,karmada,agents,mesh,mesh_peering,observability,conditions,consts}.go (built)
platform/controllers/resources/platform.adhar.io_dataplanes.yaml (built, embedded)
platform/controllers/crd.go                             (built: installs the DataPlane CRD)
platform/controllers/run.go                             (built: wires DataPlaneReconciler)
cmd/get/dataplanes.go                                   (built)
cmd/fleet/{fleet,plan,upgrade}.go                       (built)
cmd/migrate/{migrate,split_planes}.go                   (built; mounted under `adhar upgrade`)
platform/stack/adhar-appset-workload.yaml               (built: thin profile only)
platform/stack/packages/security/adhar-policy-packs/manifests/plane-isolation.yaml (built; package disabled)
platform/stack/packages/core/karmada/                   (built: install only)
cmd/dataplane/{check,describe}.go                       (🔜)
platform/stack/adhar-appset-control.yaml                (🔜)
platform/stack/packages/**/ (adhar.io/plane on every package)  (🔜 partial)
platform/stack/packages/core/karmada/manifests/placement/*.yaml      (🔜)
platform/stack/environments/*/placement.yaml            (🔜)
docs/PRODUCTION.md                                       (exists; split-plane runbook 🔜)
tests/e2e/bootstrap/bootstrap_test.go                   (T1 assertions 🔜)
```

## 12. Observability & failure modes

- 🔜 Controller metrics `dataplane_reconcile_duration_seconds`, `dataplane_phase{phase,result}`, `dataplane_apps_placed` are not exported; the fleet is visible through `AdharPlatform.status.fleet`, `adhar get dataplanes` and `adhar fleet list`.
- Requeue matrix (as built): infra 30s, agents 20s, mesh 30s, steady poll `defaultRequeueTime` (30s); hard errors use `errRequeueTime` (5s) and set the phase condition `False` with the error message (`conditions.go` `fail`).
- Idempotency: every apply is SSA with `FieldManager="adhar"`; re-running a partially-failed reconcile adopts existing infra (compositeRef/argo secret checked before create).

## 13. Milestones

- **M1 — API + controller skeleton**: ✅ `DataPlane` CRD, deepcopy, controller, `adhar get dataplanes`.
- **M2 — Package split + placement**: 🔜 `plane` labels exist on some elements only; no `adhar-appset-control.yaml`, no Karmada placement, no parity tests. Karmada fleet registration (push) ✅.
- **M3 — Local vcluster data plane**: 🔜 not created by `adhar up`; available via `adhar upgrade split-planes --execute`.
- **M4 — Composite + vcluster infra modes**: ✅ vcluster + adopt live on DigitalOcean; composite built, not live-tested; mesh + observability wiring automated (Cluster Mesh live-verified separately).
- **M5 — Migration + enforcement**: 🟡 `adhar upgrade split-planes` (dry run + step 1) and the Audit policy ship; Deny, `adhar dataplane check` and the runbook do not.

## 14. Risks

- Cross-plane latency/availability for identity/secrets/registry — mitigate with the connectivity contract (§8) + `dataplane check` gating.
- vcluster fidelity at T1 (some CRDs/host-networking differ) — the dual-role default is the escape hatch today (there is no `--single` flag, because nothing creates a local data plane yet); document known vcluster caveats.
- Placement mistakes stranding apps — parity tests + `--dry-run` migration + ArgoCD's own health gating.
- Control plane becomes a hard dependency for provisioning/identity/secrets — reinforces the Phase 1 HA/DR requirement.

## 15. Drift (design vs. as built, 2026-12-08)

- **Built beyond the design:** Karmada fleet membership (phase 2b, `FleetJoined`, `status.karmadaCluster`) in **Push** mode — the design said pull; push keeps every credential on the control plane. `spec.infrastructure.version` and `adhar fleet` (canary-wave upgrades). Declarative Cluster Mesh peering plus a status-proof Job.
- **Changed:** `FleetStatus` is `{dataPlanes, ready, planes[]}` and is written by the DataPlane reconciler. `SetupWithManager` watches only DataPlanes and owned Secrets (cache-sync death). vcluster is installed through an Argo CD Application, not a helm render. The plane-isolation policy is a CEL `ValidatingPolicy` and also matches Jobs/CronJobs of any API group. `split-planes` lives under `adhar upgrade`, defaults to dry run and automates only step 1.
- **Not built:** the control/workload ApplicationSet split and `plane`-driven generation; environment `placement.yaml`; Karmada `PropagationPolicy`s; the default local vcluster plane and `--single`; `adhar dataplane check|logs|describe`; controller metrics; envtest/e2e coverage of the phase pipeline; agent profiles beyond a label; SPIFFE-scoped cross-plane auth.
- **Inert by default:** `adhar-policy-packs` (which carries `control-plane-no-apps`) is disabled in both profiles, so the migration's final step has no deployed policy to flip.
- **`fleet upgrade` vs vcluster:** the version edit reaches `composite` planes only; vcluster and adopted planes ignore it.
