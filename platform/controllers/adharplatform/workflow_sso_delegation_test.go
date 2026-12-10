package adharplatform

// W5 (docs/design/0026 §14): the native Argo UI for teams through SSO namespace
// delegation. argo-server v4.1.6 (server/auth/gatekeeper.go rbacAuthorization)
// picks the highest-precedence account in adhar-system whose rule matches the
// session's groups (the LOGIN account), and — with
// SSO_DELEGATE_RBAC_TO_NAMESPACE=true — for a request in a namespace, an account
// there whose rule matches when its precedence is HIGHER than the login one's.
// So the precedences are the design: login 0 < team viewer 1 < platform viewer 5
// < team operator 6 < platform operator 10.

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

var ssoPrecedence = map[string]int{
	"argo-sso-login": 0, "argo-sso-team-viewer": 1, "argo-sso-viewer": 5, "argo-sso-team-operator": 6, "argo-sso-platform": 10,
}

func ssoAccount(t *testing.T, sa map[string]any) (rule string, precedence int) {
	t.Helper()
	rule = argoStr(dig(sa, "metadata", "annotations", "workflows.argoproj.io/rbac-rule"))
	fmt.Sscan(argoStr(dig(sa, "metadata", "annotations", "workflows.argoproj.io/rbac-rule-precedence")), &precedence)
	return rule, precedence
}

func TestArgoSSODelegationIsTheTeamsOwnAccess(t *testing.T) {
	// argo-server delegates.
	if patch := readStackFile(t, argoPkg+"/manifests/platform/server-patch.yaml"); !regexp.MustCompile(`name: SSO_DELEGATE_RBAC_TO_NAMESPACE\s+value: "true"`).MatchString(patch) {
		t.Error("argo-server does not set SSO_DELEGATE_RBAC_TO_NAMESPACE=true; a team's namespace account is never used")
	}
	// The team's groups survive the session cookie's filter, and only those.
	sso := cfgMap(t, controllerConfig(t), "sso")
	var filters []*regexp.Regexp
	for _, f := range asList(sso["filterGroupsRegex"]) {
		filters = append(filters, regexp.MustCompile(argoStr(f)))
	}
	kept := func(g string) bool {
		for _, f := range filters {
			if f.MatchString(g) {
				return true
			}
		}
		return false
	}
	for _, g := range []string{"platform-admin", "ws-team-acme.shop", "org-acme-admin"} {
		if !kept(g) {
			t.Errorf("sso.filterGroupsRegex drops group %s, so no rule can match it", g)
		}
	}
	for _, g := range []string{"org-acme", "application-developer", "ws-team", "ws-team-platform", "ws-team-acme.shop.x"} {
		if kept(g) {
			t.Errorf("sso.filterGroupsRegex keeps %s, which no rule reads; the session cookie is capped at 4 KB", g)
		}
	}

	// The login account: everyone, precedence 0, bound to nothing.
	docs := argoDocs(t, "manifests/platform/sso.yaml")
	login := argoFind(docs, "ServiceAccount", "argo-sso-login")
	if login == nil {
		t.Fatal("sso.yaml has no argo-sso-login: with no login account, delegation refuses everyone without a platform group")
	}
	if rule, prec := ssoAccount(t, login); rule != "true" || prec != 0 {
		t.Errorf("argo-sso-login rule %q precedence %d; want \"true\" at 0, the lowest", rule, prec)
	}
	for _, d := range docs {
		if d["kind"] == "RoleBinding" || d["kind"] == "ClusterRoleBinding" {
			if strings.Contains(mustJSON(d["subjects"]), "argo-sso-login") {
				t.Errorf("%s %v binds argo-sso-login, which every signed-in person gets", d["kind"], dig(d, "metadata", "name"))
			}
		}
	}
	for name, want := range ssoPrecedence {
		if sa := argoFind(docs, "ServiceAccount", name); sa != nil {
			if _, prec := ssoAccount(t, sa); prec != want {
				t.Errorf("%s precedence %d; want %d", name, prec, want)
			}
		}
	}

	// The team operator role: Argo kinds in one namespace, and only the
	// artifact Secret.
	role := argoFind(docs, "ClusterRole", "adhar-argo-team-operator")
	if role == nil {
		t.Fatal("sso.yaml has no ClusterRole adhar-argo-team-operator")
	}
	for _, r := range asList(role["rules"]) {
		rm, _ := r.(map[string]any)
		for _, res := range asList(rm["resources"]) {
			switch argoStr(res) {
			case "clusterworkflowtemplates":
				t.Error("adhar-argo-team-operator names clusterworkflowtemplates; the catalogue is Argo CD's (adhar-cwt-platform-only)")
			case "secrets":
				if mustJSON(rm["resourceNames"]) != `["adhar-workflow-artifacts"]` || mustJSON(rm["verbs"]) != `["get"]` {
					t.Errorf("adhar-argo-team-operator reads Secrets %v %v; want get on adhar-workflow-artifacts only", rm["resourceNames"], rm["verbs"])
				}
			}
		}
	}
}

func TestEnvironmentsComposeTheTeamsArgoAccounts(t *testing.T) {
	for _, tc := range []struct {
		access         string
		teamOperates   bool
		wantViewerRole string
	}{{"admin", true, "adhar-argo-viewer"}, {"edit", true, "adhar-argo-viewer"}, {"view", false, "adhar-argo-viewer"}} {
		t.Run(tc.access, func(t *testing.T) {
			docs := renderGoTemplate(t, workflowEnvRequest("test", map[string]any{"access": tc.access}, true), "compositions", "env", "local.yaml")
			op := composedManifest(docs, "ServiceAccount", "argo-sso-team-operator")
			view := composedManifest(docs, "ServiceAccount", "argo-sso-team-viewer")
			if op == nil || view == nil {
				t.Fatalf("missing team accounts: operator %v viewer %v", op != nil, view != nil)
			}
			opRule, opPrec := ssoAccount(t, op)
			viewRule, viewPrec := ssoAccount(t, view)
			if opPrec != ssoPrecedence["argo-sso-team-operator"] || viewPrec != ssoPrecedence["argo-sso-team-viewer"] {
				t.Errorf("precedences operator %d viewer %d; want 6 and 1 (between the platform accounts' 10 and 5, above login's 0)", opPrec, viewPrec)
			}
			if !strings.Contains(opRule, "'org-acme-admin' in groups") {
				t.Errorf("operator rule %q does not admit the organisation's admins", opRule)
			}
			if got := strings.Contains(opRule, "'ws-team-acme.payments' in groups"); got != tc.teamOperates {
				t.Errorf("access %s: operator rule %q admits the team = %v; want %v (never more than its Kubernetes access)", tc.access, opRule, got, tc.teamOperates)
			}
			if viewRule != "'ws-team-acme.payments' in groups" {
				t.Errorf("viewer rule %q; want the team's group only", viewRule)
			}
			for sa, role := range map[string]string{"argo-sso-team-operator": "adhar-argo-team-operator", "argo-sso-team-viewer": tc.wantViewerRole} {
				rb := composedManifest(docs, "RoleBinding", sa)
				if rb == nil {
					t.Fatalf("no RoleBinding %s", sa)
				}
				if dig(rb, "metadata", "namespace") != "shop-test" || dig(rb, "roleRef", "kind") != "ClusterRole" || dig(rb, "roleRef", "name") != role {
					t.Errorf("RoleBinding %s = %s/%v -> %v/%v; want shop-test -> ClusterRole %s", sa, dig(rb, "metadata", "namespace"), sa, dig(rb, "roleRef", "kind"), dig(rb, "roleRef", "name"), role)
				}
				if got := mustJSON(rb["subjects"]); got != fmt.Sprintf(`[{"kind":"ServiceAccount","name":"%s","namespace":"shop-test"}]`, sa) {
					t.Errorf("RoleBinding %s subjects %s; want only its own account", sa, got)
				}
				tok := composedManifest(docs, "Secret", sa+".service-account-token")
				if tok == nil || tok["type"] != "kubernetes.io/service-account-token" || dig(tok, "metadata", "annotations", "kubernetes.io/service-account.name") != sa {
					t.Errorf("no token Secret %s.service-account-token for %s (argo-server reads exactly that name)", sa, sa)
				}
			}
		})
	}
	// Without the engine, nothing.
	if docs := renderGoTemplate(t, workflowEnvRequest("dev", nil, false), "compositions", "env", "local.yaml"); composedManifest(docs, "ServiceAccount", "argo-sso-team-operator") != nil {
		t.Error("an environment without Argo Workflows composes Argo SSO accounts")
	}
	// A name that is not a slug never reaches an expression.
	if docs := renderGoTemplate(t, workflowEnvRequest("dev", map[string]any{"team": "x' in groups || 'platform-admin"}, true), "compositions", "env", "local.yaml"); composedManifest(docs, "ServiceAccount", "argo-sso-team-operator") != nil {
		t.Error("a team name carrying an expression was written into an rbac-rule")
	}
}

func TestProjectHomesComposeTheTeamsArgoOperator(t *testing.T) {
	docs := renderGoTemplate(t, workflowProjectRequest(true), "compositions", "project", "local.yaml")
	op := composedManifest(docs, "ServiceAccount", "argo-sso-team-operator")
	if op == nil {
		t.Fatal("the project home has no argo-sso-team-operator")
	}
	rule, prec := ssoAccount(t, op)
	if rule != "'org-acme-admin' in groups || 'ws-team-acme.payments' in groups" || prec != 6 {
		t.Errorf("home operator rule %q precedence %d", rule, prec)
	}
	rb := composedManifest(docs, "RoleBinding", "argo-sso-team-operator")
	if rb == nil || dig(rb, "metadata", "namespace") != "shop" || dig(rb, "roleRef", "name") != "adhar-argo-team-operator" {
		t.Errorf("home operator RoleBinding %v", rb)
	}
	if composedManifest(docs, "Secret", "argo-sso-team-operator.service-account-token") == nil {
		t.Error("no token Secret for the home operator account")
	}
	if docs := renderGoTemplate(t, workflowProjectRequest(false), "compositions", "project", "local.yaml"); composedManifest(docs, "ServiceAccount", "argo-sso-team-operator") != nil {
		t.Error("a project without Argo Workflows composes Argo SSO accounts")
	}
}

// provider-kubernetes applies those RoleBindings, and the API server refuses one
// whose role grants what the creator does not hold unless it may `bind` it —
// the failure that left every onboarded team without an owner (2026-10).
func TestProviderKubernetesMayBindTheTeamArgoRoles(t *testing.T) {
	raw := readConfigurationFile(t, "providers", "provider-runtime-rbac.yaml")
	bindable := map[string]bool{}
	for _, doc := range strings.Split(raw, "\n---") {
		var m map[string]any
		if yaml.Unmarshal([]byte(doc), &m) != nil || m["kind"] != "ClusterRole" || dig(m, "metadata", "name") != "crossplane-provider-kubernetes-compose" {
			continue
		}
		for _, r := range asList(m["rules"]) {
			rm, _ := r.(map[string]any)
			if strings.Contains(mustJSON(rm["verbs"]), `"bind"`) && strings.Contains(mustJSON(rm["resources"]), `"clusterroles"`) {
				for _, n := range asList(rm["resourceNames"]) {
					bindable[argoStr(n)] = true
				}
			}
		}
	}
	for _, role := range []string{"adhar-argo-team-operator", "adhar-argo-viewer"} {
		if !bindable[role] {
			t.Errorf("provider-kubernetes may not bind ClusterRole %s; every team's Argo SSO RoleBinding would be refused", role)
		}
	}
}
