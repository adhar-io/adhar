// Command loadgen is the T0 load generator for the platform's Temporal server
// (docs/design/0029-temporal-durable-workflows.md, T0-11): a trivial worker and a
// starter that runs N executions of a workflow with a fixed number of sequential
// no-op activities, at a fixed start rate, and reports throughput and end-to-end
// latency. It is the load behind V-1's soak and V-6's shard measurement.
//
// It is its own Go module so the platform's go.mod never gains go.temporal.io.
// The SDK pin follows D-38 (the newest release at least 14 days old on the
// package's start date: v1.51.0 of 2026-11-10 on 2026-12-02).
//
// It authenticates the way a team worker does: a Keycloak client-credentials
// token, refreshed before it expires, sent as a bearer over TLS to the public
// frontend. The client secret is read from an environment variable, never a flag.
//
//	loadgen -address temporal-frontend.adhar-system.svc:7233 \
//	  -ca /ca/ca.crt -server-name temporal-frontend.adhar-system.svc \
//	  -token-url http://keycloak.adhar-system.svc.cluster.local:8080/realms/adhar/protocol/openid-connect/token \
//	  -client-id <client> -namespace <ns> -runs 3000 -rate 10 -activities 20
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// LoadWorkflow runs n sequential no-op activities: the history shape of a short
// automation run (2 events per activity task plus 3 per workflow task).
func LoadWorkflow(ctx workflow.Context, n int) (int, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 30 * time.Second})
	done := 0
	for i := 0; i < n; i++ {
		var out int
		if err := workflow.ExecuteActivity(ctx, Noop, i).Get(ctx, &out); err != nil {
			return done, err
		}
		done++
	}
	return done, nil
}

// Noop is the activity: no work, so the load measured is the server's.
func Noop(_ context.Context, i int) (int, error) { return i, nil }

type tokenSource struct {
	url, clientID, secret string
	mu                    sync.Mutex
	token                 string
	expires               time.Time
}

func (t *tokenSource) get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && time.Until(t.expires) > 30*time.Second {
		return t.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {t.clientID}, "client_secret": {t.secret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.AccessToken == "" {
		return "", fmt.Errorf("token endpoint answered %s", resp.Status)
	}
	t.token, t.expires = body.AccessToken, time.Now().Add(time.Duration(body.ExpiresIn)*time.Second)
	return t.token, nil
}

func main() {
	address := flag.String("address", "temporal-frontend.adhar-system.svc:7233", "frontend gRPC address")
	caFile := flag.String("ca", "", "CA bundle that signed the frontend certificate")
	serverName := flag.String("server-name", "temporal-frontend.adhar-system.svc", "TLS server name")
	tokenURL := flag.String("token-url", "", "Keycloak token endpoint")
	clientID := flag.String("client-id", "", "Keycloak client (secret from $LOADGEN_CLIENT_SECRET)")
	namespace := flag.String("namespace", "", "Temporal namespace")
	queue := flag.String("task-queue", "loadgen", "task queue")
	runs := flag.Int("runs", 100, "executions to start")
	rate := flag.Float64("rate", 5, "starts per second")
	activities := flag.Int("activities", 20, "sequential activities per execution")
	pollers := flag.Int("pollers", 4, "workflow and activity pollers each")
	flag.Parse()

	pool := x509.NewCertPool()
	if *caFile != "" {
		pem, err := os.ReadFile(*caFile)
		if err != nil || !pool.AppendCertsFromPEM(pem) {
			log.Fatalf("reading CA %s: %v", *caFile, err)
		}
	}
	ts := &tokenSource{url: *tokenURL, clientID: *clientID, secret: os.Getenv("LOADGEN_CLIENT_SECRET")}
	c, err := client.Dial(client.Options{
		HostPort:    *address,
		Namespace:   *namespace,
		Credentials: client.NewAPIKeyDynamicCredentials(ts.get),
		ConnectionOptions: client.ConnectionOptions{
			TLS: &tls.Config{RootCAs: pool, ServerName: *serverName, MinVersion: tls.VersionTLS12},
		},
	})
	if err != nil {
		log.Fatalf("dial: %v", err)
	}
	defer c.Close()

	w := worker.New(c, *queue, worker.Options{
		MaxConcurrentWorkflowTaskPollers: *pollers,
		MaxConcurrentActivityTaskPollers: *pollers,
	})
	w.RegisterWorkflow(LoadWorkflow)
	w.RegisterActivity(Noop)
	if err := w.Start(); err != nil {
		log.Fatalf("worker: %v", err)
	}
	defer w.Stop()

	ctx := context.Background()
	prefix := fmt.Sprintf("load-%d", time.Now().Unix())
	tick := time.NewTicker(time.Duration(float64(time.Second) / *rate))
	defer tick.Stop()
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		latencies []time.Duration
		failures  int
	)
	start := time.Now()
	for i := 0; i < *runs; i++ {
		<-tick.C
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			t0 := time.Now()
			run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
				ID: fmt.Sprintf("%s-%d", prefix, i), TaskQueue: *queue,
			}, LoadWorkflow, *activities)
			if err == nil {
				var n int
				err = run.Get(ctx, &n)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures++
				if failures <= 5 {
					log.Printf("run %d: %v", i, err)
				}
				return
			}
			latencies = append(latencies, time.Since(t0))
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	sort.Slice(latencies, func(a, b int) bool { return latencies[a] < latencies[b] })
	pct := func(p float64) time.Duration {
		if len(latencies) == 0 {
			return 0
		}
		return latencies[int(p*float64(len(latencies)-1))]
	}
	fmt.Printf("runs=%d ok=%d failed=%d activities=%d elapsed=%s completed/s=%.2f activities/s=%.1f p50=%s p95=%s p99=%s\n",
		*runs, len(latencies), failures, *activities, elapsed.Round(time.Second),
		float64(len(latencies))/elapsed.Seconds(), float64(len(latencies)**activities)/elapsed.Seconds(),
		pct(0.50).Round(time.Millisecond), pct(0.95).Round(time.Millisecond), pct(0.99).Round(time.Millisecond))
	if failures > 0 {
		os.Exit(1)
	}
}
