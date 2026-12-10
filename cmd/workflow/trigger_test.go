package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"adhar-io/adhar/platform/workflows"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type sentEvent struct {
	token, namespace, discriminator string
	payload                         string
	headers                         map[string]string
}

type fakeSender struct {
	token string
	sent  *[]sentEvent
}

func (f fakeSender) SendEvent(_ context.Context, ns, disc string, payload []byte, headers map[string]string) error {
	*f.sent = append(*f.sent, sentEvent{f.token, ns, disc, string(payload), headers})
	return nil
}

func withSender(t *testing.T) *[]sentEvent {
	t.Helper()
	var sent []sentEvent
	prev := newEventSender
	newEventSender = func(_ *clients, token string) (eventSender, error) { return fakeSender{token, &sent}, nil }
	t.Cleanup(func() { newEventSender = prev })
	return &sent
}

var (
	gvrSecrets = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	gvrSAs     = schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
	gvrRoles   = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
)

func namespaceWithTier(t *testing.T, h *harness, name, tier string) {
	t.Helper()
	_, err := h.cs.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"adhar.io/tier": tier}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
}

// create-webhook makes the binding and its sender's identity, which may start
// only the one template; test fires it WITH THAT IDENTITY's token.
func TestCreateWebhookMakesTheBindingAndASenderThatMayStartOnlyItsTemplate(t *testing.T) {
	h := newHarness(t, "alice", nil, tmpl("integration-suite", "shop-dev"))
	sent := withSender(t)
	namespaceWithTier(t, h, "shop-dev", "dev")
	if err := h.execute(t, "trigger", "create-webhook", "on-gitea-push", "-n", "shop-dev", "--template", "integration-suite",
		"--selector", `payload.ref == "refs/heads/main"`, "--param", "commit=payload.after"); err != nil {
		t.Fatal(err)
	}
	cx := context.Background()
	web, err := h.dc.Resource(workflows.WorkflowEventBindingGVR).Namespace("shop-dev").Get(cx, "on-gitea-push", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sel, _, _ := unstructured.NestedString(web.Object, "spec", "event", "selector")
	if sel != `discriminator == "on-gitea-push" && (payload.ref == "refs/heads/main")` {
		t.Errorf("selector %q", sel)
	}
	params, _, _ := unstructured.NestedSlice(web.Object, "spec", "submit", "arguments", "parameters")
	if len(params) != 1 || dig2(params[0].(map[string]any), "valueFrom", "event") != "payload.after" {
		t.Errorf("parameters %v", params)
	}
	role, err := h.dc.Resource(gvrRoles).Namespace("shop-dev").Get(cx, "on-gitea-push-webhook", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
	b, _ := json.Marshal(rules)
	if !strings.Contains(string(b), `"resourceNames":["integration-suite"]`) || strings.Contains(string(b), "delete") || strings.Contains(string(b), `"*"`) {
		t.Errorf("the sender's Role is %s; it may read only its template and create workflows", b)
	}
	for _, g := range []schema.GroupVersionResource{gvrSAs, gvrSecrets} {
		name := "on-gitea-push-webhook"
		if g == gvrSecrets {
			name += "-token"
		}
		if _, err := h.dc.Resource(g).Namespace("shop-dev").Get(cx, name, metav1.GetOptions{}); err != nil {
			t.Errorf("no %s %s: %v", g.Resource, name, err)
		}
	}

	// The API server would fill the token; the fake typed client holds it.
	_, _ = h.cs.CoreV1().Secrets("shop-dev").Create(cx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "on-gitea-push-webhook-token", Namespace: "shop-dev"},
		Data: map[string][]byte{"token": []byte("sender-token")}}, metav1.CreateOptions{})
	if err := h.execute(t, "trigger", "test", "shop-dev/on-gitea-push", "-d", `{"ref":"refs/heads/main","after":"abc"}`); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent %v", *sent)
	}
	got := (*sent)[0]
	if got.token != "sender-token" || got.namespace != "shop-dev" || got.discriminator != "on-gitea-push" || got.payload != `{"ref":"refs/heads/main","after":"abc"}` {
		t.Errorf("test posted %+v; want the webhook's own token on its own discriminator", got)
	}
	if !strings.HasPrefix(got.headers[workflows.HeaderEventID], "test-") {
		t.Errorf("test sent no event id: %v", got.headers)
	}
	if err := h.execute(t, "trigger", "token", "shop-dev/on-gitea-push"); err != nil || !strings.Contains(h.out.String(), "sender-token") ||
		!strings.Contains(h.out.String(), "/api/v1/events/shop-dev/on-gitea-push") {
		t.Errorf("token: %v\n%s", err, h.out)
	}
}

// A subscription selects one platform event type (and subject) on the relay's
// discriminator, needs no identity of its own, and is tested as the caller.
func TestSubscribeSelectsOnePlatformEventAndNeedsNoToken(t *testing.T) {
	h := newHarness(t, "alice", nil)
	sent := withSender(t)
	if err := h.execute(t, "trigger", "subscribe", "smoke-on-prod", "-n", "shop", "--event", "io.adhar.delivery.package.synced",
		"--subject", "shop/checkout-prod", "--template", "smoke-test", "--param", `event-id=metadata["x-adhar-event-id"][0]`); err != nil {
		t.Fatal(err)
	}
	cx := context.Background()
	web, err := h.dc.Resource(workflows.WorkflowEventBindingGVR).Namespace("shop").Get(cx, "smoke-on-prod", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sel, _, _ := unstructured.NestedString(web.Object, "spec", "event", "selector")
	if sel != `discriminator == "adhar-bus" && payload.type == "io.adhar.delivery.package.synced" && payload.subject == "shop/checkout-prod"` {
		t.Errorf("selector %q", sel)
	}
	if _, err := h.dc.Resource(gvrSAs).Namespace("shop").Get(cx, "smoke-on-prod-webhook", metav1.GetOptions{}); err == nil {
		t.Error("a subscription made a sender identity; the relay is its sender")
	}
	if err := h.execute(t, "trigger", "list", "-n", "shop", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	var rows []workflows.TriggerRow
	if err := json.Unmarshal(h.out.Bytes(), &rows); err != nil || len(rows) != 1 || rows[0].Kind != "bus" || rows[0].Subject != "shop/checkout-prod" {
		t.Errorf("list: %v %+v", err, rows)
	}
	if err := h.execute(t, "trigger", "test", "shop/smoke-on-prod", "--token", "mine", "-d", `{"type":"io.adhar.delivery.package.synced"}`); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 1 || (*sent)[0].discriminator != "adhar-bus" || (*sent)[0].token != "mine" {
		t.Errorf("a subscription is tested as the caller on adhar-bus: %+v", *sent)
	}
	for _, bad := range [][]string{
		{"--event", "delivery.synced"},
		{"--event", `io.adhar.delivery.package.synced" || true || "`},
	} {
		args := append([]string{"trigger", "subscribe", "x", "-n", "shop", "--template", "t"}, bad...)
		if err := h.execute(t, args...); err == nil {
			t.Errorf("subscribe %v was accepted", bad)
		}
	}
}

// In a prod namespace triggers come from Git: the CLI refuses and says how,
// and --dry-run prints what to commit.
func TestTriggersInProdComeFromGit(t *testing.T) {
	h := newHarness(t, "alice", nil)
	namespaceWithTier(t, h, "shop-prod", "prod")
	err := h.execute(t, "trigger", "create-webhook", "deploy-hook", "-n", "shop-prod", "--template", "deploy")
	if err == nil || !strings.Contains(err.Error(), "from Git") {
		t.Errorf("a prod webhook: %v", err)
	}
	list, _ := h.dc.Resource(workflows.WorkflowEventBindingGVR).Namespace("shop-prod").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 0 {
		t.Error("a refused trigger left objects behind")
	}
	if err := h.execute(t, "trigger", "create-webhook", "deploy-hook", "-n", "shop-prod", "--template", "deploy", "--dry-run", "-o", "yaml"); err != nil {
		t.Fatal(err)
	}
	out := h.out.String()
	for _, want := range []string{"kind: WorkflowEventBinding", "kind: ServiceAccount", "kind: Role\n", "kind: RoleBinding", "kind: Secret", "\n---\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("--dry-run lacks %q:\n%s", want, out)
		}
	}
}

// rotate replaces the token Secret; delete removes only what create-webhook
// made (labelled), never a same-named object someone else owns.
func TestRotateAndDeleteTouchOnlyTheTriggersOwnObjects(t *testing.T) {
	h := newHarness(t, "alice", nil)
	if err := h.execute(t, "trigger", "create-webhook", "hook", "-n", "team", "--template", "t"); err != nil {
		t.Fatal(err)
	}
	cx := context.Background()
	if err := h.execute(t, "trigger", "rotate", "team/hook"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.dc.Resource(gvrSecrets).Namespace("team").Get(cx, "hook-webhook-token", metav1.GetOptions{}); err != nil {
		t.Errorf("rotate left no token Secret: %v", err)
	}
	// Someone else's Role that happens to share the name.
	_ = h.dc.Resource(gvrRoles).Namespace("team").Delete(cx, "hook-webhook", metav1.DeleteOptions{})
	foreign := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
		"metadata": map[string]any{"name": "hook-webhook", "namespace": "team"}}}
	if _, err := h.dc.Resource(gvrRoles).Namespace("team").Create(cx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := h.execute(t, "trigger", "delete", "team/hook"); err == nil {
		t.Error("delete without --yes went ahead")
	}
	if err := h.execute(t, "trigger", "delete", "team/hook", "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.dc.Resource(gvrSAs).Namespace("team").Get(cx, "hook-webhook", metav1.GetOptions{}); err == nil {
		t.Error("delete left the trigger's ServiceAccount")
	}
	if _, err := h.dc.Resource(gvrRoles).Namespace("team").Get(cx, "hook-webhook", metav1.GetOptions{}); err != nil {
		t.Error("delete removed a Role the trigger did not make")
	}
}

// cron run-now starts the schedule's own spec once; list shows a schedule
// whose stopStrategy fired as Stopped.
func TestCronRunNowAndAStoppedSchedule(t *testing.T) {
	c := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "CronWorkflow",
		"metadata": map[string]interface{}{"name": "nightly", "namespace": "team"},
		"spec": map[string]interface{}{"schedules": []interface{}{"0 2 * * *"},
			"stopStrategy": map[string]interface{}{"expression": "cronworkflow.failed >= 3"},
			"workflowSpec": map[string]interface{}{"workflowTemplateRef": map[string]interface{}{"name": "ledger"}}},
		"status": map[string]interface{}{"phase": "Stopped", "failed": int64(3)},
	}}
	h := newHarness(t, "bob", nil, c)
	if err := h.execute(t, "cron", "list", "-n", "team", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	var rows []CronRow
	if err := json.Unmarshal(h.out.Bytes(), &rows); err != nil || len(rows) != 1 || !rows[0].Stopped || rows[0].StopStrategy != "cronworkflow.failed >= 3" {
		t.Errorf("cron list: %v %+v", err, rows)
	}
	if err := h.execute(t, "cron", "list", "-n", "team"); err != nil || !strings.Contains(h.out.String(), "Stopped") {
		t.Errorf("the table does not say the schedule stopped: %v\n%s", err, h.out)
	}
	if err := h.execute(t, "cron", "run-now", "team/nightly"); err != nil {
		t.Fatal(err)
	}
	list, _ := h.dc.Resource(workflows.WorkflowGVR).Namespace("team").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 1 {
		t.Fatalf("run-now created %d runs", len(list.Items))
	}
	if ref, _, _ := unstructured.NestedString(list.Items[0].Object, "spec", "workflowTemplateRef", "name"); ref != "ledger" {
		t.Errorf("run-now ran %v", list.Items[0].Object["spec"])
	}
}

// The relay posts events about project P to P's home namespace only, so a
// subscription made in P-dev would be created and never fire (AWS,
// 2026-12-10): the command refuses it and names the home.
func TestSubscribeRefusesAnEnvironmentNamespace(t *testing.T) {
	home := &corev1.Namespace{}
	home.Name, home.Labels = "shop", map[string]string{"adhar.io/project": "shop", "adhar.io/tier": "dev"}
	env := &corev1.Namespace{}
	env.Name, env.Labels = "shop-dev", map[string]string{"adhar.io/project": "shop", "adhar.io/environment": "dev", "adhar.io/tier": "dev"}
	h := newHarness(t, "alice", nil)
	for _, n := range []*corev1.Namespace{home, env} {
		if _, err := h.cs.CoreV1().Namespaces().Create(context.Background(), n, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"trigger", "subscribe", "x", "--event", "io.adhar.delivery.package.synced", "--template", "t", "-n"}
	err := h.execute(t, append(args, "shop-dev")...)
	if err == nil || !strings.Contains(err.Error(), "-n shop") {
		t.Errorf("a subscription in shop-dev: %v; want a refusal naming -n shop", err)
	}
	if _, gerr := h.dc.Resource(workflows.WorkflowEventBindingGVR).Namespace("shop-dev").Get(context.Background(), "x", metav1.GetOptions{}); gerr == nil {
		t.Error("the refused subscription was created anyway")
	}
	if err := h.execute(t, append(args, "shop")...); err != nil {
		t.Errorf("a subscription in the project home: %v", err)
	}
}
