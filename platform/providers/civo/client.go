package civo

import (
	"errors"
	"log"
	"net/http"
	"os"
	"reflect"
	"strings"
	"time"
	"unsafe"

	"github.com/civo/civogo"
)

// civoAPIRequestTimeout bounds one Civo API request, as doAPIRequestTimeout
// does for DigitalOcean. civogo builds its http.Client with no timeout and
// takes no context, so one request the API never answers hung the caller for
// ever — the in-cluster autoscaler's per-action deadline bounded nothing, and
// one stuck call stopped autoscaling until the manager restarted.
const civoAPIRequestTimeout = 60 * time.Second

func newCivoClient(token, region string) (*civogo.Client, error) {
	client, err := civogo.NewClient(token, region)
	if err != nil {
		return nil, err
	}
	if !boundCivoRequests(client, civoAPIRequestTimeout) {
		log.Printf("Warning: could not set a timeout on the Civo API client; a Civo request that never answers will block its caller")
	}
	return client, nil
}

// boundCivoRequests sets Timeout on civogo's private http.Client. civogo
// replaces the client's Transport on every request but keeps the client, so
// the Timeout survives; there is no exported way to set it (v0.7.2).
// TestTheCivoClientTimesOutAHungRequest fails if a civogo bump moves the field.
func boundCivoRequests(client *civogo.Client, timeout time.Duration) bool {
	if client == nil {
		return false
	}
	f := reflect.ValueOf(client).Elem().FieldByName("httpClient")
	if !f.IsValid() || f.Type() != reflect.TypeOf((*http.Client)(nil)) {
		return false
	}
	hc := *(**http.Client)(unsafe.Pointer(f.UnsafeAddr()))
	if hc == nil {
		return false
	}
	hc.Timeout = timeout
	return true
}

// tokenFromEnv reads the Civo API key from CIVO_TOKEN, then CIVO_API_KEY (the
// name the civo CLI and the DNS / Crossplane credential steps also accept).
func tokenFromEnv() string {
	for _, name := range []string{"CIVO_TOKEN", "CIVO_API_KEY"} {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

// civoNotFound reports whether err is Civo saying the object does not exist.
// Only that means "deleted": any other error (5xx, timeout, rate limit) says
// nothing about whether the object is still there and still billing.
func civoNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, civogo.DatabaseKubernetesClusterNotFoundError) ||
		errors.Is(err, civogo.DatabaseInstanceNotFoundError) ||
		errors.Is(err, civogo.DatabaseNetworkNotFoundError) ||
		errors.Is(err, civogo.DatabaseFirewallNotFoundError) ||
		errors.Is(err, civogo.ZeroMatchesError) {
		return true
	}
	var he civogo.HTTPError
	if errors.As(err, &he) && he.Code == http.StatusNotFound {
		return true
	}
	// An API code civogo does not map arrives as a generic error carrying the
	// body, e.g. {"code":"database_kubernetes_cluster_not_found",...}.
	return strings.Contains(strings.ToLower(err.Error()), "_not_found")
}
