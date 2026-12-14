package cluster

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"adhar-io/adhar/globals"
)

type fakeEdge struct {
	addrs []string
	err   error
}

func (f fakeEdge) GatewayAddresses(context.Context, string) ([]string, error) { return f.addrs, f.err }

func specMap(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: globals.ClusterSpecConfigMapName, Namespace: globals.AdharSystemNamespace}, Data: data}
}

func recorded(t *testing.T, cs *fake.Clientset) map[string]string {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps(globals.AdharSystemNamespace).Get(context.Background(), globals.ClusterSpecConfigMapName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return cm.Data
}

// After `adhar cluster scale` the recorded edge follows the nodes: a removed
// node's address leaves the DNS records, an added node's joins them — and the
// ConfigMap's other keys are untouched.
func TestACLIScaleMovesTheEdgeWithTheNodes(t *testing.T) {
	cs := fake.NewSimpleClientset(specMap(map[string]string{
		globals.ClusterSpecGatewayAddressesKey: "203.0.113.1,203.0.113.2,203.0.113.3",
		"clusterMode":                          "compute",
	}))
	msg, err := refreshEdgeAddresses(context.Background(), cs, fakeEdge{addrs: []string{"203.0.113.1", "203.0.113.2", "203.0.113.9"}}, "c")
	if err != nil {
		t.Fatal(err)
	}
	got := recorded(t, cs)
	if got[globals.ClusterSpecGatewayAddressesKey] != "203.0.113.1,203.0.113.2,203.0.113.9" || got["clusterMode"] != "compute" {
		t.Errorf("recorded = %v", got)
	}
	if msg == "" {
		t.Error("the change was not reported")
	}
}

// A cluster whose edge is a load balancer has no recorded addresses and is
// left alone; a provider that cannot list the nodes never empties the record.
func TestTheEdgeRecordIsNeverInventedOrEmptied(t *testing.T) {
	lb := fake.NewSimpleClientset(specMap(map[string]string{"clusterMode": "compute"}))
	if _, err := refreshEdgeAddresses(context.Background(), lb, fakeEdge{addrs: []string{"203.0.113.9"}}, "c"); err != nil {
		t.Fatal(err)
	}
	if _, ok := recorded(t, lb)[globals.ClusterSpecGatewayAddressesKey]; ok {
		t.Error("an edge address was recorded on a load-balancer cluster")
	}

	nodes := fake.NewSimpleClientset(specMap(map[string]string{globals.ClusterSpecGatewayAddressesKey: "203.0.113.1"}))
	for _, edge := range []fakeEdge{{err: errors.New("api down")}, {addrs: nil}} {
		if _, err := refreshEdgeAddresses(context.Background(), nodes, edge, "c"); err == nil {
			t.Errorf("%+v: no error", edge)
		}
		if got := recorded(t, nodes)[globals.ClusterSpecGatewayAddressesKey]; got != "203.0.113.1" {
			t.Errorf("%+v: record became %q", edge, got)
		}
	}
}

// Nodes that did not move are not reported as moved.
func TestAnUnchangedEdgeIsNotReportedAsMoved(t *testing.T) {
	cs := fake.NewSimpleClientset(specMap(map[string]string{globals.ClusterSpecGatewayAddressesKey: "203.0.113.1,203.0.113.2"}))
	msg, err := refreshEdgeAddresses(context.Background(), cs, fakeEdge{addrs: []string{"203.0.113.1", "203.0.113.2"}}, "c")
	if err != nil || msg != "" {
		t.Errorf("unchanged edge: %q, %v", msg, err)
	}
}
