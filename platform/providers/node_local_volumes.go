package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"golang.org/x/crypto/ssh"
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

// RetireRefusedError is RetireWorker declining to remove a node whose loss
// would lose data. It is not a failed drain: the caller must stop and leave
// the machine running, never log it and delete the instance anyway.
type RetireRefusedError struct {
	Node   string
	Reason string
}

func (e *RetireRefusedError) Error() string {
	return fmt.Sprintf("not retiring node %s: %s", e.Node, e.Reason)
}

// IsRetireRefused reports whether err is RetireWorker refusing a node, which
// a scale-down must return instead of deleting the machine.
func IsRetireRefused(err error) bool {
	var refused *RetireRefusedError
	return errors.As(err, &refused)
}

// listPVCommand reads every PersistentVolume through the control plane's
// admin kubeconfig. Stderr is discarded: an unavailable aggregated API makes
// kubectl print discovery warnings there, and those must not corrupt the JSON.
const listPVCommand = "kubectl --kubeconfig /etc/kubernetes/admin.conf get pv -o json 2>/dev/null"

// refuseNodeLocalData returns a *RetireRefusedError when nodeName holds a
// Bound node-local volume, or when the volumes cannot be read at all.
//
// The node autoscaler already never picks such a node (Snapshot.NodeLocalVolumes),
// but `adhar cluster scale` retires by index, youngest first, and nothing
// asked. On a BYO cluster (2026-12-15) a CLI scale-down from four workers to
// three retired adhar-workers-3 while it held the local-path volumes of 24
// pods; they sat Pending on volume node affinity until the host was joined
// back. Not knowing is treated as "it might": a drain that cannot see the
// volumes cannot promise their pods will come back.
func refuseNodeLocalData(signer ssh.Signer, user, masterIP, nodeName string) error {
	out, err := sshRun(signer, user, masterIP, listPVCommand, 2*time.Minute)
	if err != nil {
		return &RetireRefusedError{Node: nodeName, Reason: fmt.Sprintf(
			"could not list the cluster's PersistentVolumes to check it for node-local data: %v", err)}
	}
	var list corev1.PersistentVolumeList
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return &RetireRefusedError{Node: nodeName, Reason: fmt.Sprintf(
			"could not read the cluster's PersistentVolumes to check it for node-local data: %v (%s)", err, LastLines(out, 3))}
	}
	var held []string
	for _, pv := range list.Items {
		if claim, ok := NodeLocalVolumes([]corev1.PersistentVolume{pv})[nodeName]; ok {
			held = append(held, claim)
		}
	}
	if len(held) == 0 {
		return nil
	}
	sort.Strings(held)
	named := strings.Join(held, ", ")
	if len(held) > 3 {
		named = strings.Join(held[:3], ", ") + ", …"
	}
	return &RetireRefusedError{Node: nodeName, Reason: fmt.Sprintf(
		"it holds %d node-local volume(s) (%s) whose data is that machine's disk and would be lost with it; "+
			"move or delete those claims first, or let the node autoscaler shrink the cluster — it retires only nodes with no node-local volumes",
		len(held), named)}
}
