package webhooks

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A team is the pair (organisation, team) (2026-12-01). Team slugs are unique
// only inside one organisation, so a quota keyed by the bare slug pooled every
// organisation's `payments` team into one usage sum, and a tenant team called
// `platform` inherited the platform team's allowance.

func orgProject(org, name, team, cpu string) *unstructured.Unstructured {
	u := projectObj(name, team, cpu, "", 0)
	if org != "" {
		params := u.Object["spec"].(map[string]interface{})["parameters"].(map[string]interface{})
		params["organisation"] = org
	}
	return u
}

func TestAllowanceKeysAreOrganisationQualified(t *testing.T) {
	for _, c := range []struct {
		org, team string
		want      []string
	}{
		{"acme", "payments", []string{"acme.payments", "default"}},
		// The legacy bare key belongs to the platform organisation alone.
		{"adhar", "platform", []string{"adhar.platform", "platform", "default"}},
		// A Project naming no organisation is the platform's, as in the composition.
		{"", "platform", []string{"adhar.platform", "platform", "default"}},
	} {
		if got := AllowanceKeys(NewTeamRef(c.org, c.team)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("AllowanceKeys(%q, %q) = %v, want %v", c.org, c.team, got, c.want)
		}
	}
}

func TestSameNamedTeamsInDifferentOrganisationsDoNotPoolUsage(t *testing.T) {
	// globex/payments already holds 9 of a 10-CPU default; acme/payments is
	// another tenant and starts from zero.
	theirs := orgProject("globex", "theirs", "payments", "9")
	c := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(quotaCM(map[string]string{"default": "cpu: \"10\"\n"}), theirs).Build()
	v := &ProjectValidator{Client: c, Namespace: testNS}
	if r := handle(t, v, orgProject("acme", "mine", "payments", "9")); !r.Allowed {
		t.Fatalf("another organisation's team of the same name must not be charged here: %s", r.Result.Message)
	}
	// ...while the same organisation's team IS charged.
	if r := handle(t, v, orgProject("globex", "second", "payments", "2")); r.Allowed {
		t.Fatal("globex/payments at 9 + 2 > 10 must be denied")
	}
}

func TestATenantTeamDoesNotInheritAPlatformTeamsBareEntry(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(quotaCM(map[string]string{
			"default":  "cpu: \"2\"\n",
			"platform": "cpu: \"100\"\n", // the platform team's generous allowance
		})).Build()
	v := &ProjectValidator{Client: c, Namespace: testNS}
	r := handle(t, v, orgProject("acme", "p", "platform", "50"))
	if r.Allowed {
		t.Fatal("acme/platform took the platform team's bare `platform` allowance; it must fall to default")
	}
	if want := `"acme.platform"`; !strings.Contains(r.Result.Message, want) {
		t.Errorf("the denial must name the key to raise, %s: %s", want, r.Result.Message)
	}
	// The platform's own team keeps its existing bare entry (migration-safe).
	if r := handle(t, v, orgProject("adhar", "q", "platform", "50")); !r.Allowed {
		t.Fatalf("adhar/platform must keep its legacy bare entry: %s", r.Result.Message)
	}
}

func TestAnOrganisationQualifiedEntryWinsOverTheBareOne(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(quotaCM(map[string]string{
			"platform":       "cpu: \"100\"\n",
			"adhar.platform": "cpu: \"4\"\n",
			"acme.payments":  "cpu: \"40\"\n",
			"default":        "cpu: \"1\"\n",
		})).Build()
	v := &ProjectValidator{Client: c, Namespace: testNS}
	if r := handle(t, v, orgProject("adhar", "p", "platform", "5")); r.Allowed {
		t.Fatal("adhar.platform (4) must win over the bare platform entry (100)")
	}
	if r := handle(t, v, orgProject("acme", "p", "payments", "30")); !r.Allowed {
		t.Fatalf("acme.payments (40) must apply to acme/payments: %s", r.Result.Message)
	}
}
