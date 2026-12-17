package adharplatform

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// Guards for the generated observability manifests: each one pins a setting the
// chart's own output gets wrong for this platform, which a plain
// `generate-manifests.sh` run silently drops.

// tempoInstall and lokiInstall are declared in observability_tenancy_test.go.
const fluentBitInstall = "observability/fluent-bit/manifests/install.yaml"

// obsDocsAsApplied returns a stack file's documents split by a real YAML
// document reader, as kubectl and Argo CD split them. Unlike obsDocs it keeps
// the newline that ends a block scalar sitting last in its document, so a hash
// of an embedded file matches the bytes the API server stores.
func obsDocsAsApplied(t *testing.T, rel string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stackPackagesDir(t), filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
	var docs []map[string]any
	for {
		chunk, err := r.Read()
		if errors.Is(err, io.EOF) {
			return docs
		}
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		var doc map[string]any
		if yaml.Unmarshal(chunk, &doc) == nil && doc != nil {
			docs = append(docs, doc)
		}
	}
}

// obsEmbeddedConfig parses the YAML document a ConfigMap carries under key.
func obsEmbeddedConfig(t *testing.T, rel, cm, key string) map[string]any {
	t.Helper()
	doc := obsDocNamed(t, obsDocs(t, rel), "ConfigMap", cm)
	raw, _ := obsDig(doc, "data", key).(string)
	if raw == "" {
		t.Fatalf("ConfigMap %s in %s has no %s", cm, rel, key)
	}
	var out map[string]any
	if err := yaml.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("ConfigMap %s/%s does not parse: %v", cm, key, err)
	}
	return out
}

// Tempo 2.10 refuses to start on a receiver it no longer builds in —
// `opencensus` was removed, and the tempo chart (1.24.x) still renders
// `opencensus: null` from its defaults. A null value in values.yaml cannot
// remove a key whose default is already null, so the generator strips it after
// render; without that, every Tempo pod crash-loops on "'receivers' unknown type".
func TestTempoOnlyConfiguresReceiversItStillBuilds(t *testing.T) {
	cfg := obsEmbeddedConfig(t, tempoInstall, "tempo", "tempo.yaml")
	receivers, ok := obsDig(cfg, "distributor", "receivers").(map[string]any)
	if !ok || len(receivers) == 0 {
		t.Fatalf("tempo.yaml has no distributor.receivers")
	}
	known := map[string]bool{"jaeger": true, "zipkin": true, "otlp": true, "kafka": true}
	var unknown []string
	for name := range receivers {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	sort.Strings(unknown)
	if len(unknown) > 0 {
		t.Errorf("tempo.yaml configures receivers Tempo 2.10 does not build: %v "+
			"(the post-render in observability/tempo/generate-manifests.sh strips opencensus)", unknown)
	}
}

// A single-replica Loki has no memberlist peer to join when it starts (the
// memberlist Service lists only ready pods), so a ring that aborts on a failed
// join crash-loops the only Loki there is. The grafana-community chart (22.x)
// turns abort_if_cluster_join_fails ON; values.yaml puts Loki's own default
// (false) back through loki.extraMemberlistConfig.
func TestSingleReplicaLokiDoesNotAbortOnAFailedMemberlistJoin(t *testing.T) {
	sts := obsDocNamed(t, obsDocs(t, lokiInstall), "StatefulSet", "loki")
	replicas, _ := obsDig(sts, "spec", "replicas").(float64)
	if replicas > 1 {
		t.Skipf("loki runs %v replicas; a failed join has peers to retry against", replicas)
	}
	cfg := obsEmbeddedConfig(t, lokiInstall, "loki", "config.yaml")
	abort, set := obsDig(cfg, "memberlist", "abort_if_cluster_join_fails").(bool)
	if !set || abort {
		t.Errorf("loki config.yaml memberlist.abort_if_cluster_join_fails = %v (set=%v); "+
			"a single-replica Loki must set it false (loki-stack/values.yaml loki.extraMemberlistConfig)",
			obsDig(cfg, "memberlist", "abort_if_cluster_join_fails"), set)
	}
}

// The fluent-bit ServiceMonitor must land after kube-prometheus has
// installed the CRD. The wave was once a hand edit of install.yaml, and
// regenerating dropped it; it now comes from a post-render step in
// observability/fluent-bit/generate-manifests.sh.
func TestFluentBitServiceMonitorSyncsAfterItsCRD(t *testing.T) {
	sm := obsDocNamed(t, obsDocs(t, fluentBitInstall), "ServiceMonitor", "fluent-bit")
	wave, _ := obsDig(sm, "metadata", "annotations", "argocd.argoproj.io/sync-wave").(string)
	if wave != "10" {
		t.Errorf("ServiceMonitor fluent-bit sync-wave = %q, want \"10\"", wave)
	}
}
