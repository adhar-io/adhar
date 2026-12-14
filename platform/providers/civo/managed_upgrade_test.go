package civo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/civo/civogo"
	corev1 "k8s.io/api/core/v1"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

func stubNodeLocalClaims(t *testing.T, claims []string, err error) {
	t.Helper()
	old := nodeLocalClaims
	nodeLocalClaims = func(context.Context, string) ([]string, error) { return claims, err }
	t.Cleanup(func() { nodeLocalClaims = old })
}

// Before a managed upgrade the operator is told which data lives on the
// nodes' own disks, and a cluster that could not be checked is said to be
// unchecked, never assumed clean.
func TestAManagedUpgradeNamesTheDataOnNodeDisks(t *testing.T) {
	buf := captureLog(t)
	stubNodeLocalClaims(t, []string{"adhar-system/data-harbor-db-0", "adhar-system/gitea-data"}, nil)
	warnNodeLocalDataBeforeManagedUpgrade(context.Background(), "c-1", "kubeconfig")
	out := buf.String()
	if !strings.Contains(out, "2 claim(s)") || !strings.Contains(out, "adhar-system/gitea-data") || !strings.Contains(out, "adhar backup") {
		t.Errorf("warning = %q", out)
	}

	buf.Reset()
	stubNodeLocalClaims(t, nil, errors.New("connection refused"))
	warnNodeLocalDataBeforeManagedUpgrade(context.Background(), "c-1", "kubeconfig")
	if !strings.Contains(buf.String(), "could not check") {
		t.Errorf("an unreachable cluster was not called unchecked: %q", buf.String())
	}

	buf.Reset()
	stubNodeLocalClaims(t, nil, nil)
	warnNodeLocalDataBeforeManagedUpgrade(context.Background(), "c-1", "kubeconfig")
	if buf.Len() != 0 {
		t.Errorf("a cluster with no node-local data was warned: %q", buf.String())
	}
}

// Node-local means a Bound volume pinned to ONE node by hostname.
func TestNodeLocalVolumesAreTheHostnamePinnedBoundOnes(t *testing.T) {
	pinned := func(name, node string, phase corev1.PersistentVolumePhase) corev1.PersistentVolume {
		return corev1.PersistentVolume{
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Namespace: "adhar-system", Name: name},
				NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{node}}},
				}}}},
			},
			Status: corev1.PersistentVolumeStatus{Phase: phase},
		}
	}
	zonal := pinned("zonal", "", corev1.VolumeBound)
	zonal.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0].Key = corev1.LabelTopologyZone
	got := provider.NodeLocalVolumes([]corev1.PersistentVolume{
		pinned("harbor", "workers-0", corev1.VolumeBound),
		pinned("released", "workers-1", corev1.VolumeReleased),
		zonal,
	})
	if len(got) != 1 || got["workers-0"] != "adhar-system/harbor" {
		t.Errorf("node-local volumes = %v, want only workers-0 → harbor", got)
	}
}

// The warning is part of the upgrade itself: given before Civo is asked.
func TestTheManagedUpgradeWarnsBeforeItStarts(t *testing.T) {
	buf := captureLog(t)
	stubNodeLocalClaims(t, []string{"adhar-system/gitea-data"}, nil)
	var order []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/kubernetes/clusters/"+liveClusterID:
			_, _ = io.WriteString(w, `{"id":"`+liveClusterID+`","name":"adhar","kubernetes_version":"1.35.0-k3s1","kubeconfig":"apiVersion: v1"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v2/kubernetes/versions":
			_, _ = io.WriteString(w, `[{"version":"1.36.0-k3s1","type":"stable","clustertype":"k3s"},{"version":"1.35.0-k3s1","type":"stable","default":true,"clustertype":"k3s"}]`)
		case r.Method == http.MethodPut && r.URL.Path == "/v2/kubernetes/clusters/"+liveClusterID:
			order = append(order, "update after: "+buf.String())
			_, _ = io.WriteString(w, `{"id":"`+liveClusterID+`","name":"adhar","kubernetes_version":"1.36.0-k3s1"}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{client: client, clusters: map[string]*types.Cluster{}, config: &Config{Region: "mum1", ClusterMode: "managed"}}
	if err := p.UpgradeCluster(context.Background(), liveClusterID, "1.36"); err != nil {
		t.Fatal(err)
	}
	if len(order) != 1 || !strings.Contains(order[0], "adhar-system/gitea-data") {
		t.Errorf("the upgrade was sent before the node-local warning: %v", order)
	}
}
