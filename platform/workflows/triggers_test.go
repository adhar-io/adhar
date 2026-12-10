package workflows

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A value the person typed is QUOTED into the selector, so it can only ever be
// compared with, never become part of the expression; and what is made is read
// back the same way.
func TestTriggerSelectorsQuoteWhatTheyAreGivenAndReadBack(t *testing.T) {
	s := TriggerSpec{Namespace: "shop", Name: "smoke", Template: "smoke-test",
		EventType: "io.adhar.delivery.package.synced", Subject: `shop/x" || true || "`}
	objs, err := TriggerObjects(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 {
		t.Errorf("a subscription is %d objects; it is the binding alone", len(objs))
	}
	r := TriggerRowOf(objs[0])
	if r.Kind != TriggerBus || r.Discriminator != DiscriminatorBus || r.EventType != s.EventType || r.Subject != s.Subject {
		t.Errorf("read back %+v from %q", r, r.Selector)
	}
	if !strings.Contains(r.Selector, `payload.subject == "shop/x\" || true || \""`) {
		t.Errorf("the subject was not quoted: %s", r.Selector)
	}

	hook := TriggerSpec{Namespace: "shop-dev", Name: "on-push", Template: "ci", Params: map[string]string{"b": "payload.b", "a": "payload.a"}}
	objs, err = TriggerObjects(hook)
	if err != nil {
		t.Fatal(err)
	}
	kinds := []string{}
	for _, o := range objs {
		kinds = append(kinds, o.GetKind())
		if o.GetLabels()[LabelTrigger] != TriggerWebhook {
			t.Errorf("%s %s is not labelled as the webhook's (delete would not find it)", o.GetKind(), o.GetName())
		}
	}
	if strings.Join(kinds, ",") != "WorkflowEventBinding,ServiceAccount,Role,RoleBinding,Secret" {
		t.Errorf("a webhook is %v", kinds)
	}
	r = TriggerRowOf(objs[0])
	if r.Kind != TriggerWebhook || r.Discriminator != "on-push" || r.Template != "template/ci" || strings.Join(r.Parameters, ",") != "a=payload.a,b=payload.b" {
		t.Errorf("read back %+v", r)
	}

	for _, bad := range []TriggerSpec{
		{Namespace: "shop", Name: "adhar-bus", Template: "t"},
		{Namespace: "shop", Name: "x", Template: ""},
		{Namespace: "Shop", Name: "x", Template: "t"},
		{Namespace: "shop", Name: "x", Template: "t", EventType: "io.adhar.delivery"},
		{Namespace: "shop", Name: "x", Template: "t", Subject: "s"},
		{Namespace: "shop", Name: strings.Repeat("a", 60), Template: "t"},
		{Namespace: "shop", Name: "x", Template: "t", Params: map[string]string{"bad name": "payload.x"}},
	} {
		if _, err := TriggerObjects(bad); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
}

// SendEvent posts the payload, unchanged, to the namespace's event endpoint
// with the headers given, carrying the token as argo-server's cookie.
func TestSendEventPostsToTheEventEndpoint(t *testing.T) {
	var gotPath, gotBody, gotID, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotID = r.URL.Path, r.Method, r.Header.Get(HeaderEventID)
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	a := NewArgoServerForTest(srv.URL, srv.Client())
	if err := a.SendEvent(context.Background(), "shop", "adhar-bus", []byte(`{"type":"io.adhar.x.y.z"}`), map[string]string{HeaderEventID: "e1"}); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/events/shop/adhar-bus" || gotBody != `{"type":"io.adhar.x.y.z"}` || gotID != "e1" {
		t.Errorf("sent %s %s %s id=%s", gotMethod, gotPath, gotBody, gotID)
	}
	for _, c := range []struct{ ns, disc, body string }{
		{"../x", "d", "{}"}, {"shop", "a/b", "{}"}, {"shop", "d", "not json"},
	} {
		if err := a.SendEvent(context.Background(), c.ns, c.disc, []byte(c.body), nil); err == nil {
			t.Errorf("SendEvent(%q, %q, %q) was sent", c.ns, c.disc, c.body)
		}
	}
}
