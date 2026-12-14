package cluster

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"adhar-io/adhar/globals"
	pfactory "adhar-io/adhar/platform/providers"
)

// refreshEdgeAfterScale re-records the platform edge's addresses after
// `adhar cluster scale` changed the node set, on a cluster whose edge IS its
// nodes (host-network Gateway, no load balancer: Civo compute, custom hosts).
// The adhar-controlplane autoscaler does this after its own scaling
// (autoscaler/gateway_addresses.go); a scale from the CLI left the recorded
// list stale — a removed node's public IP stayed in the round-robin A records
// (a share of requests failed, and Civo can hand that IP to another customer)
// and an added node never served the edge. Best effort, like the autoscaler's:
// the scale itself has succeeded, so a failure here is reported, not returned.
func refreshEdgeAfterScale(ctx context.Context, out io.Writer, prov pfactory.Provider, clusterID string) {
	gp, ok := prov.(pfactory.GatewayAddressProvider)
	if !ok {
		return
	}
	kubeconfig, err := prov.GetKubeconfig(ctx, clusterID)
	if err != nil {
		fmt.Fprintf(out, "Warning: could not reach the cluster to refresh its edge addresses (%v); the platform's DNS keeps the old node list until the next `adhar up`\n", err)
		return
	}
	cs, err := clientsetFromKubeconfig(kubeconfig)
	if err != nil {
		fmt.Fprintf(out, "Warning: could not refresh the edge addresses: %v\n", err)
		return
	}
	msg, err := refreshEdgeAddresses(ctx, cs, gp, clusterID)
	if err != nil {
		fmt.Fprintf(out, "Warning: could not refresh the edge addresses: %v\n", err)
		return
	}
	if msg != "" {
		fmt.Fprintln(out, msg)
	}
}

var clientsetFromKubeconfig = func(kubeconfig string) (kubernetes.Interface, error) {
	cfg, err := clientcmd.RESTConfigFromKubeConfig([]byte(kubeconfig))
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 30 * time.Second
	return kubernetes.NewForConfig(cfg)
}

// refreshEdgeAddresses rewrites the recorded edge addresses when the node set
// moved them. Nothing recorded means the edge is a load balancer: untouched.
// It patches only its own key, so a concurrent writer of the ConfigMap's other
// keys is not undone.
func refreshEdgeAddresses(ctx context.Context, cs kubernetes.Interface, gp pfactory.GatewayAddressProvider, clusterID string) (string, error) {
	cm, err := cs.CoreV1().ConfigMaps(globals.AdharSystemNamespace).Get(ctx, globals.ClusterSpecConfigMapName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", globals.ClusterSpecConfigMapName, err)
	}
	current := strings.TrimSpace(cm.Data[globals.ClusterSpecGatewayAddressesKey])
	if current == "" {
		return "", nil
	}
	addrs, err := gp.GatewayAddresses(ctx, clusterID)
	if err != nil {
		return "", fmt.Errorf("listing the nodes' public addresses: %w", err)
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("the provider reported no public node addresses; keeping %s", current)
	}
	next := strings.Join(addrs, ",")
	if next == current {
		return "", nil
	}
	patch := fmt.Sprintf(`{"data":{%q:%q}}`, globals.ClusterSpecGatewayAddressesKey, next)
	if _, err := cs.CoreV1().ConfigMaps(globals.AdharSystemNamespace).Patch(ctx, globals.ClusterSpecConfigMapName, ktypes.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
		return "", fmt.Errorf("recording the new edge addresses: %w", err)
	}
	return fmt.Sprintf("● Edge addresses follow the nodes: %s → %s (DNS updates within a few minutes)", current, next), nil
}
