package traces

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Tempo keeps one tenant per organisation (design 0030 §10) and answers
// `401 no org id` to a query that names none, so every CLI query carries one.
func TestEveryTempoQueryNamesATenant(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("X-Scope-OrgID"))
		_, _ = w.Write([]byte(`{"traces":[]}`))
	}))
	defer srv.Close()

	prev := tenant
	defer func() { tenant = prev }()

	t.Setenv("ADHAR_TRACES_TENANT", "")
	tenant = defaultTenant()
	if _, err := searchTraces(context.Background(), srv.URL, "svc", "", "", 1); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADHAR_TRACES_TENANT", "adhar|acme")
	tenant = defaultTenant()
	if _, err := getTrace(context.Background(), srv.URL, "abc"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "adhar" || got[1] != "adhar|acme" {
		t.Errorf("X-Scope-OrgID sent = %q, want [adhar adhar|acme]", got)
	}
}
