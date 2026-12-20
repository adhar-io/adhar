package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// An organisation's administrators create its teams, so ceilings per team put no
// limit on the organisation (2026-12-19).

type params = map[string]any

func quotaObject(kind, namespace, name string, p params) *unstructured.Unstructured {
	p["name"] = name
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": namespace},
		"spec":     map[string]any{"parameters": p},
	}}
}

// oneEnv is a project of one environment: its home namespace and that one.
func oneEnv(org, name, team, cpu string) *unstructured.Unstructured {
	return quotaObject("Project", testNS, name, params{"organisation": org, "team": team, "cpuQuota": cpu,
		"environments": []any{map[string]any{"name": "dev"}}})
}

func namespaceOf(name, org string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"adhar.io/organisation": org}}}
}

// ask sends one admission request to the webhook that takes this kind.
func ask(t *testing.T, c client.Client, obj, old *unstructured.Unstructured) admission.Response {
	t.Helper()
	raw := func(u *unstructured.Unstructured) runtime.RawExtension {
		if u == nil {
			return runtime.RawExtension{}
		}
		b, err := json.Marshal(u.Object)
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: b}
	}
	var h admission.Handler = &OrganisationQuotaValidator{Client: c, Namespace: testNS}
	if obj.GetKind() == "Project" {
		h = &ProjectValidator{Client: c, Namespace: testNS}
	}
	return h.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Object: raw(obj), OldObject: raw(old)}})
}

func quotaCluster(quotas map[string]string, objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(append(objs, quotaCM(quotas))...).Build()
}

func TestAnOrganisationsCeilingCoversAllItsTeams(t *testing.T) {
	c := quotaCluster(map[string]string{"organisation_acme": "cpu: \"10\"\n"},
		oneEnv("acme", "a", "payments", "2"), // 4 over two namespaces
		oneEnv("globex", "theirs", "payments", "50"))
	if r := ask(t, c, oneEnv("acme", "b", "search", "3"), nil); !r.Allowed {
		t.Fatalf("4 + 6 fits in 10, and another organisation's usage is not acme's: %s", r.Result.Message)
	}
	r := ask(t, c, oneEnv("acme", "b", "search", "4"), nil)
	if r.Allowed {
		t.Fatal("4 + 8 > 10: a second team must not be a second allowance")
	}
	for _, want := range []string{`"acme"`, "4 granted now, 12 with this, limit 10", `"organisation_acme"`, TenantQuotaConfigMap} {
		if !strings.Contains(r.Result.Message, want) {
			t.Errorf("the refusal does not say %q: %s", want, r.Result.Message)
		}
	}
	// A project of no team is the organisation's all the same.
	if r := ask(t, c, oneEnv("acme", "b", "", "4"), nil); r.Allowed {
		t.Error("a project naming no team escapes the organisation's ceiling")
	}
}

func TestWhichOrganisationsHaveACeiling(t *testing.T) {
	big := func(org string) *unstructured.Unstructured { return oneEnv(org, "p", "t", "100") }
	for name, c := range map[string]struct {
		quotas  map[string]string
		org     string
		refused bool
	}{
		"nothing declared":                     {nil, "acme", false},
		"a team's entries are not its":         {map[string]string{"acme": "cpu: 1\n", "acme.other": "cpu: 1\n"}, "acme", false},
		"the default":                          {map[string]string{"organisation_default": "cpu: 1\n"}, "acme", true},
		"its own entry wins":                   {map[string]string{"organisation_default": "cpu: 1\n", "organisation_acme": "cpu: 500\n"}, "acme", false},
		"another's entry":                      {map[string]string{"organisation_acme-corp": "cpu: 1\n"}, "acme", false},
		"the default spares the platform's":    {map[string]string{"organisation_default": "cpu: 1\n"}, "adhar", false},
		"the platform's own entry":             {map[string]string{"organisation_adhar": "cpu: 1\n"}, "adhar", true},
		"no organisation means the platform's": {map[string]string{"organisation_adhar": "cpu: 1\n"}, "", true},
		"an unreadable entry":                  {map[string]string{"organisation_acme": "cpu: lots\n"}, "acme", false},
	} {
		if r := ask(t, quotaCluster(c.quotas), big(c.org), nil); r.Allowed == c.refused {
			t.Errorf("%s: allowed = %v", name, r.Allowed)
		}
	}
}

// The total is of NAMESPACES: what the ResourceQuotas in the cluster add up to.
func TestWhatAnOrganisationIsCharged(t *testing.T) {
	envs := func(e ...any) []any { return e }
	for name, c := range map[string]struct {
		obj            *unstructured.Unstructured
		cpu, memory    string
		pods, projects int64
	}{
		"a project and its three default environments": {
			quotaObject("Project", testNS, "shop", params{"organisation": "acme", "cpuQuota": "2", "memoryQuota": "4Gi", "podQuota": int64(10)}), "8", "16Gi", 40, 1},
		"an environment's own numbers": {
			quotaObject("Project", testNS, "shop", params{"organisation": "acme", "cpuQuota": "2", "memoryQuota": "4Gi", "podQuota": int64(10),
				"environments": envs(map[string]any{"name": "prod", "cpuQuota": "6", "memoryQuota": "", "podQuota": int64(0)})}), "8", "8Gi", 20, 1},
		"the project of the organisation itself has no home of its own": {
			quotaObject("Project", testNS, "acme", params{"organisation": "acme", "cpuQuota": "2", "environments": envs(map[string]any{"name": "dev"})}), "2", "0", 0, 1},
		"an environment": {
			quotaObject("Environment", testNS, "shop-dev", params{"cpuQuota": "3", "memoryQuota": "1Gi", "podQuota": int64(5)}), "3", "1Gi", 5, 0},
		"an agent": {
			quotaObject("AgentWorkload", testNS, "bot", params{"environment": "dev", "resources": map[string]any{"cpu": "1", "memory": "1Gi", "pods": int64(3)}}), "1", "1Gi", 3, 0},
		"an agent that states nothing": {quotaObject("AgentWorkload", testNS, "bot", params{}), "2", "4Gi", 10, 0},
	} {
		u, err := QuotaGrantedBy(c.obj)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if u.CPU.String() != c.cpu || u.Memory.String() != c.memory || u.Pods != c.pods || int64(u.Projects) != c.projects {
			t.Errorf("%s: charged cpu %s, memory %s, pods %d, projects %d; want %s, %s, %d, %d",
				name, u.CPU.String(), u.Memory.String(), u.Pods, u.Projects, c.cpu, c.memory, c.pods, c.projects)
		}
	}
}

func TestOneNamespaceIsChargedOnce(t *testing.T) {
	// The Project composes Environment `shop-dev`; both are in the cluster.
	c := quotaCluster(map[string]string{"organisation_acme": "cpu: \"8\"\n"}, oneEnv("acme", "shop", "t", "4"))
	env := func(name, cpu string) *unstructured.Unstructured {
		return quotaObject("Environment", testNS, name, params{"organisation": "acme", "cpuQuota": cpu})
	}
	if r := ask(t, c, env("shop-dev", "4"), nil); !r.Allowed {
		t.Fatalf("the Environment a Project composes is the Project's own capacity: %s", r.Result.Message)
	}
	// One declared on its own is not, nor is one raised past its project's number.
	if r := ask(t, c, env("extra", "1"), nil); r.Allowed {
		t.Error("an Environment declared without a project walks around the ceiling")
	}
	if r := ask(t, c, env("shop-dev", "5"), nil); r.Allowed {
		t.Error("an Environment raised above its project's number walks around the ceiling")
	}
	if r := ask(t, c, quotaObject("AgentWorkload", testNS, "bot", params{"organisation": "acme"}), nil); r.Allowed {
		t.Error("an AgentWorkload walks around the ceiling")
	}

	// An AgentWorkload that names no environment is in dev.
	c = quotaCluster(map[string]string{"organisation_acme": "cpu: \"2\"\n"}, env("bot-dev", "2"))
	if r := ask(t, c, quotaObject("AgentWorkload", testNS, "bot", params{"organisation": "acme"}), nil); !r.Allowed {
		t.Errorf("namespace bot-dev is charged twice: %s", r.Result.Message)
	}
	// Memory and pods too, not CPU alone.
	project := quotaObject("Project", testNS, "shop", params{"organisation": "acme", "memoryQuota": "4Gi", "podQuota": int64(10), "environments": []any{map[string]any{"name": "dev"}}})
	c = quotaCluster(map[string]string{"organisation_acme": "memory: 8Gi\npods: \"20\"\n"}, project)
	if r := ask(t, c, quotaObject("Environment", testNS, "shop-dev", params{"organisation": "acme", "memoryQuota": "4Gi", "podQuota": int64(10)}), nil); !r.Allowed {
		t.Errorf("a composed Environment is charged a second time: %s", r.Result.Message)
	}
}

func TestAnObjectBelongsToItsNamespacesOrganisation(t *testing.T) {
	inOrg := func(ns, claims, name, cpu string) *unstructured.Unstructured {
		u := oneEnv(claims, name, "t", cpu)
		u.SetNamespace(ns)
		return u
	}
	c := quotaCluster(map[string]string{"organisation_acme": "cpu: \"10\"\n", "globex.t": "cpu: \"10\"\n"},
		namespaceOf("globex", "globex"), namespaceOf("acme", "acme"),
		// globex claims to be acme, to use acme's ceiling up.
		inOrg("globex", "acme", "spoof", "50"))
	if r := ask(t, c, oneEnv("acme", "a", "t", "5"), nil); !r.Allowed {
		t.Fatalf("another organisation's object used acme's ceiling up: %s", r.Result.Message)
	}
	// Nor does acme leave its ceiling by naming somebody else.
	if r := ask(t, c, inOrg("acme", "globex", "a", "6"), nil); r.Allowed {
		t.Error("a project in acme's namespace escaped acme's ceiling by naming globex")
	}
	// The team's ceiling reads it the same way.
	if r := ask(t, c, oneEnv("globex", "b", "t", "1"), nil); r.Allowed {
		t.Error("globex's team is not charged for the project in its own namespace that names acme")
	}
}

// A ceiling lowered below what is granted must not lock what exists.
func TestAnObjectOverTheCeilingCanStillBeKeptLoweredAndDeleted(t *testing.T) {
	for _, quotas := range []map[string]string{{"organisation_acme": "cpu: \"10\"\nprojects: 1\n"}, {"acme.t": "cpu: \"5\"\nprojects: 1\n"}} {
		c := quotaCluster(quotas, oneEnv("acme", "a", "t", "20"), oneEnv("acme", "b", "t", "20"))
		old := oneEnv("acme", "a", "t", "20")
		for cpu, allowed := range map[string]bool{"20": true, "18": true, "21": false} {
			if r := ask(t, c, oneEnv("acme", "a", "t", cpu), old); r.Allowed != allowed {
				t.Errorf("%v: 20 → %s CPU: allowed = %v", quotas, cpu, r.Allowed)
			}
		}
		gone := oneEnv("acme", "a", "t", "20")
		gone.SetFinalizers(nil)
		now := metav1.Now()
		gone.SetDeletionTimestamp(&now)
		if r := ask(t, c, gone, nil); !r.Allowed {
			t.Errorf("%v: a project over the ceiling cannot finish being deleted: %s", quotas, r.Result.Message)
		}
		if r := ask(t, c, oneEnv("acme", "new", "t", "1"), nil); r.Allowed {
			t.Errorf("%v: a new project was admitted over the ceiling", quotas)
		}
	}
	// Every axis, and the other kinds too.
	pods := func(n int64) *unstructured.Unstructured {
		return quotaObject("Project", testNS, "a", params{"organisation": "acme", "team": "t", "podQuota": n})
	}
	for n, allowed := range map[int64]bool{50: true, 40: true, 51: false} {
		if r := ask(t, quotaCluster(map[string]string{"acme.t": "pods: \"5\"\n"}, pods(50)), pods(n), pods(50)); r.Allowed != allowed {
			t.Errorf("50 → %d pods: allowed = %v", n, r.Allowed)
		}
	}
	gone := quotaObject("Environment", testNS, "x", params{"organisation": "acme", "cpuQuota": "20"})
	now := metav1.Now()
	gone.SetDeletionTimestamp(&now)
	if r := ask(t, quotaCluster(map[string]string{"organisation_acme": "cpu: \"1\"\n"}), gone, nil); !r.Allowed {
		t.Errorf("an Environment over the ceiling cannot finish being deleted: %s", r.Result.Message)
	}
	// An update replaces what the object held: at the ceiling, one environment for another.
	test := quotaObject("Project", testNS, "a", params{"organisation": "acme", "team": "t", "cpuQuota": "5", "environments": []any{map[string]any{"name": "test"}}})
	if r := ask(t, quotaCluster(map[string]string{"organisation_acme": "cpu: \"10\"\n"}, oneEnv("acme", "a", "t", "5")), test, oneEnv("acme", "a", "t", "5")); !r.Allowed {
		t.Errorf("the version being replaced was charged as well: %s", r.Result.Message)
	}
	// Moving a project to a full team is new to that team, whatever it held before.
	c := quotaCluster(map[string]string{"acme.full": "cpu: \"5\"\n"}, oneEnv("acme", "x", "full", "5"), oneEnv("acme", "a", "t", "20"))
	if r := ask(t, c, oneEnv("acme", "a", "full", "20"), oneEnv("acme", "a", "t", "20")); r.Allowed {
		t.Error("a project moved into a full team was not charged to it")
	}
}

func TestTheOrganisationsCeilingFailsOpenOnThePlatformAndClosedOnTheCaller(t *testing.T) {
	objs := []client.Object{quotaCM(map[string]string{"organisation_acme": "cpu: \"1\"\n"})}
	broken := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("down")
		},
	}).Build()
	if r := ask(t, broken, oneEnv("acme", "a", "t", "9"), nil); !r.Allowed {
		t.Errorf("an unreadable cluster must not stop every project: %s", r.Result.Message)
	}
	// A kind this cluster does not have is nobody's usage.
	partial := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, o ...client.ListOption) error {
			if l.GetObjectKind().GroupVersionKind().Kind == "AgentWorkloadList" {
				return &meta.NoKindMatchError{}
			}
			return c.List(ctx, l, o...)
		},
	}).Build()
	if r := ask(t, partial, oneEnv("acme", "a", "t", "9"), nil); r.Allowed {
		t.Error("a kind that is not installed switched the ceiling off")
	}
	// A sibling nobody can read grants nothing, and does not switch the ceiling off.
	c := quotaCluster(map[string]string{"organisation_acme": "cpu: \"1\"\n"}, oneEnv("acme", "odd", "t", "1 cpu"))
	if r := ask(t, c, oneEnv("acme", "a", "t", "9"), nil); r.Allowed {
		t.Error("one unreadable object switched the ceiling off")
	}
	if r := ask(t, c, oneEnv("acme", "a", "", "1 cpu"), nil); r.Allowed {
		t.Error("the caller's own unreadable number was read as zero")
	}
}
