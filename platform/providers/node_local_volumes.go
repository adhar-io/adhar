package provider

import (
	"context"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// NodeLocalVolumes maps each node to one Bound PersistentVolume pinned to it by
// a required node affinity on the hostname: a node-local volume (local-path /
// adhar-local), whose data is that machine's disk and goes with it. The node
// autoscaler never retires such a node; a managed upgrade that replaces nodes
// takes the data with it.
func NodeLocalVolumes(pvs []corev1.PersistentVolume) map[string]string {
	out := map[string]string{}
	for _, pv := range pvs {
		if pv.Status.Phase != corev1.VolumeBound || pv.Spec.ClaimRef == nil || pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
			continue
		}
		claim := pv.Spec.ClaimRef.Namespace + "/" + pv.Spec.ClaimRef.Name
		for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
			for _, e := range term.MatchExpressions {
				if e.Key == corev1.LabelHostname && e.Operator == corev1.NodeSelectorOpIn {
					for _, node := range e.Values {
						if _, seen := out[node]; !seen {
							out[node] = claim
						}
					}
				}
			}
		}
	}
	return out
}

// NodeLocalClaims lists every claim bound to a node-local volume (sorted),
// read with the given kubeconfig.
func NodeLocalClaims(ctx context.Context, kubeconfig string) ([]string, error) {
	cfg, err := clientcmd.RESTConfigFromKubeConfig([]byte(kubeconfig))
	if err != nil {
		return nil, fmt.Errorf("reading the cluster's kubeconfig: %w", err)
	}
	cfg.Timeout = 30 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	pvs, err := cs.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing PersistentVolumes: %w", err)
	}
	return nodeLocalClaimsOf(pvs.Items), nil
}

func nodeLocalClaimsOf(pvs []corev1.PersistentVolume) []string {
	seen := map[string]bool{}
	var out []string
	for _, pv := range pvs {
		one := NodeLocalVolumes([]corev1.PersistentVolume{pv})
		for _, claim := range one {
			if !seen[claim] {
				seen[claim] = true
				out = append(out, claim)
			}
		}
	}
	sort.Strings(out)
	return out
}
