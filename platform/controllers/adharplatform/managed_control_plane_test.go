package adharplatform

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
)

func civoNode(name string, external string) *corev1.Node {
	addrs := []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.1." + name[len(name)-1:]}}
	if external != "" {
		addrs = append(addrs, corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: external})
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Addresses: addrs},
	}
}

// k3sServer marks a node the way k3s marks every node it runs a server on.
func k3sServer(n *corev1.Node) *corev1.Node {
	n.Labels = map[string]string{controlPlaneRoleLabel: "true", k3sMasterRoleLabel: "true"}
	return n
}

func civoSpecCM(mode string) *corev1.ConfigMap {
	cm := clusterSpecCM(mode)
	cm.Data["provider"] = "civo"
	return cm
}

// When a Civo managed cluster's k3s server runs on one of its own nodes, that
// node must be reserved before anything is scheduled, or the platform's pods
// share it with the control plane. The server is the node k3s labels as one —
// NOT the node holding the public address, which here is a different node.
func TestTheCivoManagedControlPlaneNodeIsReservedBeforeAnythingIsScheduled(t *testing.T) {
	s := providedScheme(t)
	ctx := context.Background()
	platform := &v1alpha1.AdharPlatform{ObjectMeta: metav1.ObjectMeta{
		Name: "adhar", Namespace: globals.AdharSystemNamespace, UID: "uid",
	}}
	r := &AdharPlatformReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(
			platform, foreignCiliumDaemonSet(), civoSpecCM("managed"),
			ciliumConfig(foreignCiliumNamespace, map[string]string{"kube-proxy-replacement": "true"}),
			takenOverBinding("cilium", "cilium"),
			civoNode("k3s-adhar-node-1", "212.2.252.7"),
			k3sServer(civoNode("k3s-adhar-node-2", "")),
			civoNode("k3s-adhar-node-3", ""),
		).Build(),
		Scheme: s,
	}
	if _, err := r.ReconcileCilium(ctx, ctrlRequestFor(platform), platform); err != nil {
		t.Fatalf("ReconcileCilium: %v", err)
	}

	server := &corev1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: "k3s-adhar-node-2"}, server); err != nil {
		t.Fatal(err)
	}
	if !hasControlPlaneTaint(server) {
		t.Error("the node k3s runs its server on was not tainted NoSchedule; platform pods will share it with the control plane")
	}
	for _, worker := range []string{"k3s-adhar-node-1", "k3s-adhar-node-3"} {
		n := &corev1.Node{}
		if err := r.Get(ctx, client.ObjectKey{Name: worker}, n); err != nil {
			t.Fatal(err)
		}
		if hasControlPlaneTaint(n) {
			t.Errorf("agent %s was tainted; only a node k3s runs a server on hosts the control plane", worker)
		}
	}

	// Idempotent: a second pass adds no second taint.
	if _, err := r.ReconcileCilium(ctx, ctrlRequestFor(platform), platform); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKey{Name: "k3s-adhar-node-2"}, server); err != nil {
		t.Fatal(err)
	}
	if n := len(server.Spec.Taints); n != 1 {
		t.Errorf("after two passes the control-plane node carries %d taints, want 1", n)
	}
}

// Hosted control planes have no special node; a non-Civo managed cluster and a
// cluster with no single public node must be left alone.
func TestOnlyCivoManagedClustersGetAControlPlaneNodeReserved(t *testing.T) {
	s := providedScheme(t)
	ctx := context.Background()
	platform := &v1alpha1.AdharPlatform{ObjectMeta: metav1.ObjectMeta{
		Name: "adhar", Namespace: globals.AdharSystemNamespace, UID: "uid",
	}}
	doks := clusterSpecCM("managed")
	doks.Data["provider"] = "digitalocean"
	r := &AdharPlatformReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(
			platform, foreignCiliumDaemonSet(), doks,
			ciliumConfig(foreignCiliumNamespace, map[string]string{"kube-proxy-replacement": "true"}),
			takenOverBinding("cilium", "cilium"),
			civoNode("pool-1", "1.2.3.4"),
		).Build(),
		Scheme: s,
	}
	if _, err := r.ReconcileCilium(ctx, ctrlRequestFor(platform), platform); err != nil {
		t.Fatal(err)
	}
	n := &corev1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: "pool-1"}, n); err != nil {
		t.Fatal(err)
	}
	if hasControlPlaneTaint(n) {
		t.Error("a DOKS node was tainted; its control plane is hosted by the cloud")
	}

	// The label this reservation writes ("") is not k3s's ("true"): a node
	// an earlier release reserved by address is not taken for a server.
	ours := civoNode("a1", "1.1.1.1")
	ours.Labels = map[string]string{controlPlaneRoleLabel: ""}
	if got := k3sServerNodes([]corev1.Node{*ours, *civoNode("b2", "")}); len(got) != 0 {
		t.Errorf("%s was taken for a k3s server; only k3s's own label says that", got[0].Name)
	}
}

// Observed on 2026-12-14 (mum1, 1.35.0-k3s1): the node holding the cluster's
// public address — Civo's `master_ip` and `api_endpoint` — ran `k3s agent`,
// nothing on it listened on :6443, and every agent pointed at a server on
// 192.168.1.2, which no node holds: Civo hosts the control plane. Reserving
// that node by its address tainted the 64 GB models node and kept the platform
// off it for nothing. With no k3s server among the nodes, nothing is reserved
// and nothing waits.
func TestThePublicAddressDoesNotMakeANodeTheControlPlane(t *testing.T) {
	s := providedScheme(t)
	ctx := context.Background()
	r := &AdharPlatformReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(
			civoSpecCM("managed"), civoNode("k3s-adhar-models-1", "212.2.254.11"),
			civoNode("k3s-adhar-node-2", ""), civoNode("k3s-adhar-node-3", ""),
		).Build(),
		Scheme: s,
	}
	pending, err := r.reserveManagedControlPlaneNode(ctx)
	if err != nil || pending {
		t.Fatalf("every node has registered and none is a k3s server: want no wait, got pending=%t err=%v", pending, err)
	}
	for _, name := range []string{"k3s-adhar-models-1", "k3s-adhar-node-2", "k3s-adhar-node-3"} {
		n := &corev1.Node{}
		if err := r.Get(ctx, client.ObjectKey{Name: name}, n); err != nil {
			t.Fatal(err)
		}
		if hasControlPlaneTaint(n) {
			t.Errorf("%s was tainted as the control plane; it runs a k3s agent and the server is hosted by Civo", name)
		}
	}
	if spare, err := r.controlPlaneNodeToSpare(ctx); err != nil || spare != "" {
		t.Errorf("the Cilium restart would spare %q (err %v); with a hosted control plane every agent needs it", spare, err)
	}

	b, err := os.ReadFile("controller.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	call := strings.Index(src, "r.reserveManagedControlPlaneNode(ctx)\n")
	foundation := strings.Index(src, "// Install FOUNDATION packages only")
	if call < 0 || foundation < 0 || call > foundation {
		t.Error("Reconcile does not reserve the managed control-plane node on every pass before the foundation steps")
	}
}

// A NoSchedule taint does not move pods that already landed, so a reservation
// that arrives after the foundation is installed protects nothing (2026-10-20:
// Argo CD, Gitea, Crossplane and Falco landed two minutes before one). Until
// the nodes have registered, whether a k3s server is among them is unknown,
// and Reconcile must WAIT.
func TestNothingIsInstalledBeforeTheControlPlaneNodeIsReserved(t *testing.T) {
	s := providedScheme(t)
	ctx := context.Background()
	platform := &v1alpha1.AdharPlatform{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "adhar-system"}}
	r := &AdharPlatformReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(platform).WithObjects(
			platform, civoSpecCM("managed"),
		).Build(),
		Scheme: s,
	}
	pending, err := r.reserveManagedControlPlaneNode(ctx)
	if err != nil || !pending {
		t.Fatalf("no node has registered yet: want pending, got pending=%t err=%v", pending, err)
	}
	res, err := r.Reconcile(ctx, ctrlRequestFor(platform))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter == 0 || res.RequeueAfter > 30*time.Second || r.reserveWaitStart.IsZero() {
		t.Fatalf("Reconcile did not wait for the control-plane node (result %+v)", res)
	}
	// It must have stopped BEFORE the foundation: on this fake cluster any
	// install attempt fails and is recorded as the last failure.
	if r.lastFailureMessage != "" {
		t.Fatalf("Reconcile tried to install the platform while the control-plane node was unreserved: %s", r.lastFailureMessage)
	}
	// Once the wait is spent it proceeds rather than blocking forever.
	r.reserveWaitStart = time.Now().Add(-controlPlaneReserveWait - time.Second)
	if p, _ := r.reserveManagedControlPlaneNode(ctx); !p {
		t.Fatal("still no node, so still pending")
	}

	// A cluster whose control plane is hosted never waits.
	doks := clusterSpecCM("managed")
	doks.Data["provider"] = "digitalocean"
	r2 := &AdharPlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(doks, civoNode("n", "")).Build(), Scheme: s}
	if p, _ := r2.reserveManagedControlPlaneNode(ctx); p {
		t.Error("a DOKS cluster was held waiting for a control-plane node it does not have")
	}
}

// On Civo's managed k3s the API server is reached through the control-plane
// node's Cilium. Restarting that agent to pick up Gateway API preceded the API
// going dark on two runs in a row (2026-10-20), so on such a cluster only the
// OTHER nodes' agents are restarted, by pod, and the DaemonSet template — whose
// change would roll every node — is left alone.
func TestCiliumIsRestartedEverywhereButTheManagedControlPlaneNode(t *testing.T) {
	s := providedScheme(t)
	ctx := context.Background()
	sel := map[string]string{"k8s-app": "cilium"}
	ds := foreignCiliumDaemonSet()
	ds.Spec.Selector = &metav1.LabelSelector{MatchLabels: sel}
	master := k3sServer(civoNode("k3s-node-1", ""))
	master.Spec.Taints = []corev1.Taint{{Key: controlPlaneTaintKey, Effect: corev1.TaintEffectNoSchedule}}
	pod := func(name, node string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: foreignCiliumNamespace, Labels: sel},
			Spec: corev1.PodSpec{NodeName: node}}
	}
	r := &AdharPlatformReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(
			civoSpecCM("managed"), ds, master, civoNode("k3s-node-2", ""), civoNode("k3s-node-3", ""),
			pod("cilium-a", "k3s-node-1"), pod("cilium-b", "k3s-node-2"), pod("cilium-c", "k3s-node-3"),
		).Build(),
		Scheme: s,
	}
	if err := r.restartCilium(ctx, foreignCiliumNamespace); err != nil {
		t.Fatal(err)
	}
	got := &appsv1.DaemonSet{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(ds), got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Template.Annotations[restartedAtAnnotation] != "" {
		t.Error("the Cilium DaemonSet template was changed, which rolls the agent on the control-plane node too")
	}
	for name, want := range map[string]bool{"cilium-a": true, "cilium-b": false, "cilium-c": false} {
		err := r.Get(ctx, client.ObjectKey{Namespace: foreignCiliumNamespace, Name: name}, &corev1.Pod{})
		if exists := err == nil; exists != want {
			t.Errorf("pod %s: exists=%t, want %t (only the control-plane node's agent is spared)", name, exists, want)
		}
	}
}
