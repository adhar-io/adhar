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

package autoscaler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/events"
	pfactory "adhar-io/adhar/platform/providers"
)

// errNoClusterSpec is returned when the cloud facts the CLI records at
// bootstrap are missing, so the autoscaler cannot reach the provider. It is a
// configuration problem, surfaced in status rather than retried forever.
var errNoClusterSpec = fmt.Errorf("no %s ConfigMap in the platform namespace: this cluster was not bootstrapped with cloud provider details, so nodes cannot be added or removed automatically", globals.ClusterSpecConfigMapName)

// clusterSpec is the bootstrap-time description of the cloud cluster, read
// from the adhar-cluster-spec ConfigMap. The autoscaler cannot infer any of
// this from inside the cluster.
type clusterSpec struct {
	Provider          string
	Region            string
	ClusterName       string
	NodeGroup         string
	Size              string
	KubernetesVersion string
	// ProviderConfig is the credential-free provider map the CLI built from
	// config.yaml, so the provider client is constructed exactly as the CLI
	// constructs it for `adhar cluster scale`.
	ProviderConfig map[string]interface{}
}

// loadClusterSpec reads the ConfigMap the CLI writes at bootstrap.
func loadClusterSpec(ctx context.Context, c client.Client, namespace string) (*clusterSpec, error) {
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Name: globals.ClusterSpecConfigMapName, Namespace: namespace}, cm); err != nil {
		return nil, err
	}
	spec := &clusterSpec{
		Provider:          cm.Data["provider"],
		Region:            cm.Data["region"],
		ClusterName:       cm.Data["clusterName"],
		NodeGroup:         cm.Data["nodeGroup"],
		Size:              cm.Data["size"],
		KubernetesVersion: cm.Data["kubernetesVersion"],
	}
	if raw := cm.Data["providerConfig"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &spec.ProviderConfig); err != nil {
			return nil, fmt.Errorf("parsing providerConfig in %s: %w", globals.ClusterSpecConfigMapName, err)
		}
	}
	if spec.Provider == "" || spec.ClusterName == "" {
		return nil, fmt.Errorf("%s is missing provider/clusterName", globals.ClusterSpecConfigMapName)
	}
	return spec, nil
}

// Canonical provider names, as recorded in the cluster-spec ConfigMap and
// registered with the provider factory.
const (
	providerDigitalOcean = "digitalocean"
	providerAWS          = "aws"
	providerGCP          = "gcp"
	providerAzure        = "azure"
	providerCivo         = "civo"
)

// credentialKeys maps a provider to the Secret its Crossplane ProviderConfig
// uses — the same Secret `adhar up` materialises (see cmd/up/crossplane_creds.go),
// reused here rather than storing a second copy of the same credential.
func credentialSecretName(provider string) string {
	switch provider {
	case providerDigitalOcean, providerAWS, providerGCP, providerAzure, providerCivo:
		return provider + "-credentials"
	default:
		return ""
	}
}

// providerCredentials turns the credentials Secret into the config-map keys
// each provider's constructor reads (the shapes are fixed by
// config.ConfigProviderConfig.ToProviderMap).
func providerCredentials(provider string, data map[string][]byte) (map[string]interface{}, error) {
	out := map[string]interface{}{}
	switch provider {
	case providerDigitalOcean, providerCivo:
		token := strings.TrimSpace(string(data["token"]))
		if token == "" {
			return nil, fmt.Errorf("secret %s-credentials has no 'token'", provider)
		}
		out["token"] = token
	case providerAWS:
		// The Secret holds an AWS credentials file; the provider constructor
		// wants the two values.
		id, secret := parseAWSCredentialsINI(string(data["credentials"]))
		if id == "" || secret == "" {
			return nil, fmt.Errorf("secret aws-credentials has no usable [default] profile")
		}
		out["accessKeyId"] = id
		out["secretAccessKey"] = secret
	case providerGCP:
		key := strings.TrimSpace(string(data["credentials"]))
		if key == "" {
			return nil, fmt.Errorf("secret gcp-credentials has no 'credentials'")
		}
		out["serviceAccountKey"] = key
	case providerAzure:
		var creds map[string]string
		if err := json.Unmarshal(data["credentials"], &creds); err != nil {
			return nil, fmt.Errorf("secret azure-credentials is not the expected JSON: %w", err)
		}
		for k, v := range creds {
			out[k] = v
		}
	default:
		return nil, fmt.Errorf("provider %q has no credential mapping", provider)
	}
	return out, nil
}

// parseAWSCredentialsINI pulls the default profile's key pair out of an AWS
// shared-credentials file.
func parseAWSCredentialsINI(s string) (string, string) {
	var id, secret string
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "aws_access_key_id":
			id = v
		case "aws_secret_access_key":
			secret = v
		}
	}
	return id, secret
}

// newProvider builds the cloud provider client the scaling operations run
// through: the bootstrap-time provider config, the credentials Secret, and the
// cluster's SSH key materialised where the kubeadm helpers expect it.
func (r *Reconciler) newProvider(ctx context.Context, spec *clusterSpec) (pfactory.Provider, error) {
	// A PROVIDED cluster is not ours to grow or shrink. The autoscaler adds
	// capacity by creating a cloud instance and kubeadm-joining it, and removes
	// it by draining the node and deleting the instance — on a cluster the
	// platform did not build that bills an account nobody asked it to touch and
	// produces nodes the cluster's own tooling knows nothing about. Refused here,
	// at the single point where every scaling action gets its provider, so no
	// path can route around it.
	if mode, err := pfactory.ParseClusterMode(spec.ProviderConfig); err == nil && !pfactory.ClusterLifecycleIsOurs(mode) {
		return nil, fmt.Errorf("node autoscaling is not available on a provided cluster (clusterMode: %s): "+
			"the platform did not create its nodes and will not add or remove any — "+
			"scale the cluster with the tool that built it", mode)
	}

	cfg := providerMapFor(spec)

	if name := credentialSecretName(spec.Provider); name != "" {
		secret := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: r.Namespace}, secret); err != nil {
			return nil, fmt.Errorf("reading %s: %w", name, err)
		}
		creds, err := providerCredentials(spec.Provider, secret.Data)
		if err != nil {
			return nil, err
		}
		for k, v := range creds {
			cfg[k] = v
		}
	}

	if err := r.ensureClusterSSHKey(ctx, spec.ClusterName); err != nil {
		return nil, err
	}

	return pfactory.DefaultFactory.CreateProvider(spec.Provider, cfg)
}

// providerMapFor is the credential-free provider map a scaling action constructs
// its provider from: the bootstrap-time map, the region, and the recorded worker
// size in the keys the providers read.
func providerMapFor(spec *clusterSpec) map[string]interface{} {
	cfg := map[string]interface{}{}
	for k, v := range spec.ProviderConfig {
		cfg[k] = v
	}
	if spec.Region != "" {
		cfg["region"] = spec.Region
	}
	// Bring-your-own hosts are reached with the operator's key on the
	// operator's machine; in here only the cluster's own key exists, and the
	// provider finds it by the cluster's name.
	if strings.EqualFold(spec.Provider, "custom") && spec.ClusterName != "" {
		if _, set := cfg["clusterName"]; !set {
			cfg["clusterName"] = spec.ClusterName
		}
	}
	// Keep the node size in the nested config section the providers read, so a
	// node added by the autoscaler matches the ones `adhar up` created.
	if spec.Size != "" {
		section, _ := cfg["config"].(map[string]interface{})
		if section == nil {
			section = map[string]interface{}{}
		}
		if _, ok := section["droplet_size"]; !ok {
			section["droplet_size"] = spec.Size
		}
		cfg["config"] = section
		// The provider-agnostic spelling every provider reads as its worker
		// size (below the node group's existing members, above the built-in
		// default). droplet_size above reached DigitalOcean only, so on every
		// other cloud a worker added to an EMPTY group took the provider-wide
		// size — on GCP the provider block's machine_type rather than the
		// environment's worker size the cluster was built with.
		if _, ok := cfg[pfactory.KeyWorkerMachineType]; !ok {
			cfg[pfactory.KeyWorkerMachineType] = spec.Size
		}
	}
	return cfg
}

// ensureClusterSSHKey writes the cluster's kubeadm SSH key to the on-disk
// location the provider helpers load it from (~/.adhar/clusters/<name>/).
// Growing a self-managed cluster means running `kubeadm token create` on the
// control plane and `kubeadm join` on the new machine, both over SSH — the key
// normally only exists on the laptop that ran `adhar up`, so the CLI mirrors
// it into a Secret for the adhar-controlplane manager. Managed-Kubernetes clusters
// have no such Secret and need none.
func (r *Reconciler) ensureClusterSSHKey(ctx context.Context, clusterName string) error {
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: globals.ClusterSSHSecretName, Namespace: r.Namespace}, secret)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s: %w", globals.ClusterSSHSecretName, err)
	}
	key := secret.Data[globals.ClusterSSHSecretKey]
	if len(key) == 0 {
		return nil
	}
	dir, err := pfactory.ClusterStateDir(clusterName)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, globals.ClusterSSHSecretKey)
	if existing, err := os.ReadFile(path); err == nil && string(existing) == string(key) {
		return nil
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return fmt.Errorf("materialising cluster SSH key: %w", err)
	}
	return nil
}

// scaleUp adds one worker through the provider, using the same node-group
// scaling path as `adhar cluster scale` (which prepares the machine and joins
// it with kubeadm, including the standard node-prep script).
// scaleUp grows the worker group to an absolute desired count. Taking the
// target rather than a delta lets one call serve both a single step and a
// multi-node burst, and keeps the arithmetic in the decision where it is tested.
func (r *Reconciler) scaleUp(ctx context.Context, spec *clusterSpec, nodeGroup string, desired int32) error {
	prov, err := r.newProvider(ctx, spec)
	if err != nil {
		return err
	}
	clusterID := resolveClusterID(ctx, prov, spec.ClusterName)
	log.FromContext(ctx).Info("scaling up worker node group", "cluster", clusterID, "nodeGroup", nodeGroup, "desired", desired)
	err = prov.ScaleNodeGroup(ctx, clusterID, nodeGroup, int(desired))
	// Emitted AFTER the provider answers, and the outcome is part of the event:
	// a scale-up that was decided and then refused (no quota, no network on a
	// rediscovered tracker) is the case an operator most needs to see, and a
	// bus carrying only successes would be silent exactly then.
	r.publishScale(ctx, events.TypeNodeAdded, clusterID, nodeGroup, "", int(desired), err)
	if err == nil {
		r.refreshGatewayAddresses(ctx, prov, clusterID)
	}
	return err
}

// scaleDown drains the chosen worker and then removes the machine behind it.
// The provider must be able to remove that specific node: a desired-count API
// would delete whichever instance it likes, not the one we drained.
func (r *Reconciler) scaleDown(ctx context.Context, spec *clusterSpec, nodeName string) error {
	prov, err := r.newProvider(ctx, spec)
	if err != nil {
		return err
	}
	remover, ok := prov.(pfactory.NodeRemover)
	if !ok {
		return fmt.Errorf("provider %s cannot remove an individual node; scale down manually with `adhar cluster scale`", spec.Provider)
	}
	clusterID := resolveClusterID(ctx, prov, spec.ClusterName)

	if err := r.drainOrRestore(ctx, nodeName); err != nil {
		return err
	}
	if err := remover.RemoveWorkerNode(ctx, clusterID, nodeName); err != nil {
		r.publishScale(ctx, events.TypeNodeRemoved, clusterID, "", nodeName, 0, err)
		// The drain finished but the machine is still here: give it back rather
		// than leave a cordoned node no later tick will ever choose again.
		if rerr := r.liftAutoscalerCordon(ctx, nodeName); rerr != nil {
			return fmt.Errorf("%w; and returning %s to service failed: %v", err, nodeName, rerr)
		}
		return err
	}
	r.publishScale(ctx, events.TypeNodeRemoved, clusterID, "", nodeName, 0, nil)
	r.refreshGatewayAddresses(ctx, prov, clusterID)
	// The provider's removal path deletes the Node object through the control
	// plane, but that is best-effort; make sure no ghost node is left behind.
	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, node); err == nil {
		if err := r.Delete(ctx, node); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting node object %s: %w", nodeName, err)
		}
	}
	return nil
}

// resolveClusterID maps the platform's cluster name onto the provider-native
// ID, exactly as `adhar cluster scale` resolves it. Self-managed clusters are
// identified by name, so a listing failure is not fatal — the name is then
// used directly.
func resolveClusterID(ctx context.Context, prov pfactory.Provider, name string) string {
	clusters, err := prov.ListClusters(ctx)
	if err != nil {
		return name
	}
	for _, c := range clusters {
		if c.Name == name || c.ID == name {
			return c.ID
		}
	}
	return name
}

// drainOrRestore drains a node for removal and, when the drain does not
// finish, puts the node back into service if it was this drain that cordoned
// it.
//
// Leaving it cordoned was the old behaviour, on the theory that "the next tick
// retries the drain". It never did: a cordoned node is not a worker to Decide
// (IsWorker), so it is never chosen as a scale-down candidate again. A drain
// blocked by a PodDisruptionBudget therefore stranded a billing machine
// forever — still hosting the pods the budget protected, unschedulable for
// everything else, and subtracted from the worker count, which can itself
// trigger a scale-up to replace capacity the cluster still pays for. A node an
// operator cordoned before the autoscaler touched it stays cordoned.
func (r *Reconciler) drainOrRestore(ctx context.Context, nodeName string) error {
	cordonedHere, err := r.drainNode(ctx, nodeName)
	if err == nil || !cordonedHere {
		return err
	}
	// The reconcile context may be what ended the drain, so the uncordon gets
	// its own short deadline (inside liftAutoscalerCordon), and it clears the
	// cordon mark this drain added.
	if lerr := r.liftAutoscalerCordon(ctx, nodeName); lerr != nil {
		return fmt.Errorf("%w; and uncordoning %s failed: %v", err, nodeName, lerr)
	}
	log.FromContext(ctx).Info("drain did not finish; node returned to service", "node", nodeName, "error", err.Error())
	return err
}

// drainNode cordons a node and evicts every pod that can move, honouring
// PodDisruptionBudgets through the eviction API. DaemonSet and static pods are
// left alone: nothing can reschedule them, and the machine is about to go.
// cordonedHere reports whether this call is what cordoned the node.
func (r *Reconciler) drainNode(ctx context.Context, nodeName string) (cordonedHere bool, err error) {
	logger := log.FromContext(ctx)

	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
		return false, fmt.Errorf("getting node %s: %w", nodeName, err)
	}
	if !node.Spec.Unschedulable {
		patched := node.DeepCopy()
		patched.Spec.Unschedulable = true
		// The mark says THIS autoscaler cordoned the node, and when, so a cordon
		// that outlives its scale-down (a failed removal, a controller restarted
		// mid-drain) is lifted later — and an operator's cordon, unmarked, never is.
		if patched.Annotations == nil {
			patched.Annotations = map[string]string{}
		}
		patched.Annotations[autoscalerCordonAnnotation] = r.Now().UTC().Format(time.RFC3339)
		if err := r.Patch(ctx, patched, client.MergeFrom(node)); err != nil {
			return false, fmt.Errorf("cordoning node %s: %w", nodeName, err)
		}
		cordonedHere = true
	}

	deadline := time.Now().Add(r.drainTimeout())
	for {
		pods := &corev1.PodList{}
		if err := r.List(ctx, pods); err != nil {
			return cordonedHere, fmt.Errorf("listing pods on %s: %w", nodeName, err)
		}
		remaining := 0
		for i := range pods.Items {
			p := pods.Items[i]
			// Filtered client-side: a field-selector index would have to be
			// registered on the manager cache, and the pod list is already
			// cached in memory.
			if p.Spec.NodeName != nodeName || isDaemonSetPod(p) || isMirrorPod(p) || isTerminated(p) {
				continue
			}
			remaining++
			if p.DeletionTimestamp != nil {
				continue
			}
			// The decision saw no such pod, and one has landed here since (the
			// node was schedulable until the cordon above). Give the node back
			// rather than evict something that asked not to be.
			if refusesEviction(p) {
				return cordonedHere, fmt.Errorf("pod %s/%s on %s is annotated %s: \"false\"; not draining", p.Namespace, p.Name, nodeName, safeToEvictAnnotation)
			}
			evict := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace}}
			if err := r.SubResource("eviction").Create(ctx, &p, evict); err != nil {
				// 429 means a PodDisruptionBudget is holding the pod back —
				// exactly what we want; retry on the next pass.
				if apierrors.IsTooManyRequests(err) || apierrors.IsConflict(err) {
					logger.V(1).Info("eviction blocked by disruption budget; retrying", "pod", p.Namespace+"/"+p.Name)
					continue
				}
				if apierrors.IsNotFound(err) {
					continue
				}
				return cordonedHere, fmt.Errorf("evicting %s/%s: %w", p.Namespace, p.Name, err)
			}
		}
		if remaining == 0 {
			return cordonedHere, nil
		}
		if time.Now().After(deadline) {
			return cordonedHere, fmt.Errorf("drain of %s timed out with %d pod(s) still running", nodeName, remaining)
		}
		select {
		case <-ctx.Done():
			return cordonedHere, ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

func (r *Reconciler) drainTimeout() time.Duration {
	if r.DrainTimeout > 0 {
		return r.DrainTimeout
	}
	return 5 * time.Minute
}

// publishScale puts one node-lifecycle fact on the bus.
//
// The OUTCOME is part of the event rather than a reason to stay silent. A
// scale-up the autoscaler decided on and the cloud then refused is the case an
// operator most needs to see — it is how "19 pods Pending and three workers at
// 100% CPU" persisted for an afternoon while the decision was being made
// correctly every three minutes and failing on a tracker with no network. A bus
// carrying only successes is quietest exactly when something is wrong.
func (r *Reconciler) publishScale(ctx context.Context, eventType, clusterID, nodeGroup, nodeName string, desired int, cause error) {
	if r.Events == nil {
		return
	}
	data := map[string]any{"cluster": clusterID, "succeeded": cause == nil}
	if nodeGroup != "" {
		data["nodeGroup"] = nodeGroup
	}
	if nodeName != "" {
		data["node"] = nodeName
	}
	if desired > 0 {
		data["desiredWorkers"] = desired
	}
	subject := clusterID
	if nodeName != "" {
		subject = clusterID + "/" + nodeName
	}
	if cause != nil {
		data["error"] = cause.Error()
		// A refusal is a different FACT from a node appearing or disappearing,
		// so it gets its own type rather than a success event with a flag a
		// consumer has to remember to check.
		eventType = events.TypeScaleRefused
	}
	r.Events.Publish(ctx, events.Event{
		Type:            eventType,
		Subject:         subject,
		DataContentType: "application/json",
		Data:            marshalOrNil(data),
		Plane:           "control",
	})
}

// marshalOrNil keeps a payload that cannot be marshalled from costing the
// envelope: an event saying a node was removed is useful with no data at all.
func marshalOrNil(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// autoscalerCordonAnnotation marks a cordon THIS autoscaler added, with when.
const autoscalerCordonAnnotation = "adhar.io/autoscaler-cordoned-at"

// staleCordonAfter is how long an autoscaler cordon may outlive its scale-down
// before a later tick lifts it: a drain is bounded by drainTimeout, removal by
// the provider's own timeouts, so a mark older than this belongs to a
// scale-down that is no longer running.
func (r *Reconciler) staleCordonAfter() time.Duration {
	return r.drainTimeout() + 25*time.Minute
}

// liftAutoscalerCordon uncordons a node this autoscaler cordoned and clears the
// mark. A node without the mark — an operator's cordon — is left alone.
func (r *Reconciler) liftAutoscalerCordon(ctx context.Context, nodeName string) error {
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	node := &corev1.Node{}
	if err := r.Get(uctx, types.NamespacedName{Name: nodeName}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if _, marked := node.Annotations[autoscalerCordonAnnotation]; !marked {
		return nil
	}
	patched := node.DeepCopy()
	patched.Spec.Unschedulable = false
	delete(patched.Annotations, autoscalerCordonAnnotation)
	if err := r.Patch(uctx, patched, client.MergeFrom(node)); err != nil {
		return err
	}
	log.FromContext(ctx).Info("autoscaler cordon lifted; node returned to service", "node", nodeName)
	return nil
}

// liftStaleCordons returns to service every node still carrying an autoscaler
// cordon older than staleCordonAfter. It runs every tick, before any gate.
func (r *Reconciler) liftStaleCordons(ctx context.Context) error {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return err
	}
	now := r.Now()
	for _, n := range nodes.Items {
		at, marked := n.Annotations[autoscalerCordonAnnotation]
		if !marked || !n.Spec.Unschedulable || n.DeletionTimestamp != nil {
			continue
		}
		when, err := time.Parse(time.RFC3339, at)
		if err == nil && now.Sub(when) < r.staleCordonAfter() {
			continue
		}
		if err := r.liftAutoscalerCordon(ctx, n.Name); err != nil {
			return fmt.Errorf("lifting stale autoscaler cordon on %s: %w", n.Name, err)
		}
	}
	return nil
}
