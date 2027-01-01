package adharplatform

// Knative's data planes run in namespaces the platform names — adhar-serving and
// adhar-eventing — not upstream's knative-serving / knative-eventing
// (packages/CONFLICTS.md "Knative's namespaces"). The name is written in three
// places that never read each other: the knative package (Namespaces, CRs,
// ServiceMonitor), the Function composition (HTTPRoute backend, ReferenceGrant,
// NetworkPolicy), and Eventing's broker default. A rename that misses one
// fails silently: a route to a Kourier that is not there answers 5xx, a
// NetworkPolicy naming a gone namespace drops the activator's traffic, and a
// Broker whose default channel lives in a missing namespace never becomes
// ready.

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestKnativeRunsInThePlatformNamedNamespaces(t *testing.T) {
	// The package puts each CR in its namespace
	// (TestKnativeComponentsNeverInstallIntoThePlatformNamespace); these are
	// the namespaces everything else must agree with.
	serving := knativeString(knativeCR(t, "KnativeServing"), "metadata", "namespace")
	eventing := knativeString(knativeCR(t, "KnativeEventing"), "metadata", "namespace")
	if serving != knativeServingNS || eventing != knativeEventingNS {
		t.Fatalf("KnativeServing is in %q and KnativeEventing in %q, want %s and %s", serving, eventing, knativeServingNS, knativeEventingNS)
	}

	// The Function composition reaches Kourier and admits Knative's pods by
	// those namespaces.
	docs := fnMustRender(t, fnXR(t, "xr-http.yaml"), fnCluster(t, ""), nil)
	policy := fnManifest(t, docs, "ingress-policy")
	var admitted []string
	rules, _ := dig(policy, "spec", "ingress").([]any)
	for _, r := range rules {
		from, _ := dig(r.(map[string]any), "from").([]any)
		for _, f := range from {
			if ns, _ := dig(f.(map[string]any), "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name").(string); ns != "" {
				admitted = append(admitted, ns)
			}
		}
	}
	slices.Sort(admitted)
	if want := []string{eventing, serving}; !slices.Equal(admitted, want) {
		t.Errorf("the function's NetworkPolicy admits %v, want %v: the activator, Kourier and the event dispatchers reach the pods from there", admitted, want)
	}
	route := fnManifest(t, docs, "route")
	if got := dig(route, "spec", "rules").([]any)[0].(map[string]any)["backendRefs"].([]any)[0].(map[string]any)["namespace"]; got != serving {
		t.Errorf("the function's HTTPRoute sends traffic to Kourier in %v, want %s", got, serving)
	}
	if got := dig(fnManifest(t, docs, "route-grant"), "metadata", "namespace"); got != serving {
		t.Errorf("the function's ReferenceGrant is in %v, want %s", got, serving)
	}

	// The operator moves config-br-default-channel with the rest of Eventing
	// but leaves upstream's literal knative-eventing in config-br-defaults.
	raw := knativeString(knativeCR(t, "KnativeEventing"), "spec", "config", "br-defaults", "default-br-config")
	var brDefaults struct {
		ClusterDefault struct {
			BrokerClass string `json:"brokerClass"`
			Kind        string `json:"kind"`
			Name        string `json:"name"`
			Namespace   string `json:"namespace"`
		} `json:"clusterDefault"`
	}
	if err := yaml.Unmarshal([]byte(raw), &brDefaults); err != nil {
		t.Fatalf("KnativeEventing spec.config.br-defaults.default-br-config does not parse: %v", err)
	}
	cd := brDefaults.ClusterDefault
	if cd.Kind != "ConfigMap" || cd.Name != "config-br-default-channel" || cd.Namespace != eventing {
		t.Errorf("the default broker's channel config is %s/%s in %q, want ConfigMap/config-br-default-channel in %s: upstream's default names knative-eventing, which does not exist here",
			cd.Kind, cd.Name, cd.Namespace, eventing)
	}
	if cd.BrokerClass == "" {
		t.Error("the broker default names no brokerClass: the operator then writes its own config-br-defaults over this one, restoring upstream's knative-eventing")
	}

	// And nothing in the stack or the control plane still names upstream's
	// namespaces: as a namespace field, in a list of namespaces, or in a
	// Service address. Comments may tell the history.
	upstream := regexp.MustCompile(`(^|[\s."'/:\[,-])knative-(serving|eventing)(\.svc|[\s"',\]]|$)`)
	nameOnly := regexp.MustCompile(`^\s*(- )?name: knative-(serving|eventing)\s*$|app\.kubernetes\.io/(name|part-of): knative-(serving|eventing)|values: \["knative-(serving|eventing)"\]|knative-(serving|eventing)-`)
	for _, root := range []string{stackPackagesDir(t), controlPlaneDir(t)} {
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".tmpl")) {
				return err
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
			for n := 1; sc.Scan(); n++ {
				line := sc.Text()
				if strings.HasPrefix(strings.TrimSpace(line), "#") || nameOnly.MatchString(line) || !upstream.MatchString(line) {
					continue
				}
				// CRD descriptions vendored from upstream speak of the
				// component, not a namespace.
				if strings.Contains(line, "deployments") {
					continue
				}
				t.Errorf("%s:%d names upstream's Knative namespace; Knative runs in %s and %s: %s", rel(t, path), n, serving, eventing, strings.TrimSpace(line))
			}
			return sc.Err()
		})
	}
}
