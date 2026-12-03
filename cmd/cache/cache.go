/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

// Package cache provides `adhar cache` — self-service in-memory caching.
//
// A cache is a namespaced `Cache` XR (platform.adhar.io), the kind a manifest or
// the Console's catalogue asks for (2026-12-02). Until then this command made a
// `Database` with a cache engine, so a cache made here and one made anywhere
// else were different objects with different fields, and the platform's own
// shared cache (data/valkey) was a Cache this command could not see. A Cache
// resolves to an operator-managed Valkey in the requester's namespace — the
// BSD-licensed drop-in for Redis, protocol-compatible with every redis://
// client — with metrics, a memory limit that evicts rather than OOMs, and an
// optional password.
//
// WHY A COMMAND OF ITS OWN. A developer who needs a cache is not thinking about
// databases and needs three things: a host, a port and a Secret to bind. This
// command asks for the decisions that matter for a cache (replicas, memory,
// password) and defaults the rest.
//
// The request names no composition: Cache has one, its defaultCompositionRef,
// on every platform — a selector carrying the cloud provider would match none.
// Caches an older release requested as a Database are listed by
// `adhar database list`.
package cache

import (
	"context"
	"fmt"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/logger"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/duration"

	"github.com/spf13/cobra"
)

const (
	// xrKind and xrPlural address the Cache XRD (xrd/cache.xrd.yaml).
	xrKind   = "Cache"
	xrPlural = "caches"

	engineValkey = "valkey"
	engineRedis  = "redis"
)

var (
	cacheNamespace string
	cacheEngine    string
	cacheReplicas  int
	cacheNodes     int
	cacheMemory    string
	cachePassword  bool
	outputFormat   string
)

// CacheCmd is `adhar cache`.
var CacheCmd = &cobra.Command{
	Use:     "cache",
	Aliases: []string{"caches", "valkey", "redis"},
	Short:   "Self-service in-memory cache (Valkey/Redis) for your applications",
	Long: `Request and manage an in-memory cache without filing a ticket.

A cache is an ordinary Kubernetes resource in your namespace, so who may create one
is decided by RBAC you already have. The platform provisions it and publishes the
host, port and URI as a Secret; bind that Secret to a workload and the application
is done.

The engine is Valkey — the BSD-licensed drop-in for Redis, managed here by an
operator that handles failover, scaling and metrics. Every standard Redis client
works unchanged: ` + "`valkey://`" + ` and ` + "`redis://`" + ` are interchangeable, and the published
Secret carries both a URI and the host/port separately so either style of
configuration is a one-line bind.

Each cache is metered automatically: the composition emits an exporter and a
ServiceMonitor, so a new cache appears in the Valkey/Redis Grafana dashboard with
no per-instance wiring.

Examples:
  adhar cache create sessions -n shop-dev          # one Valkey node
  adhar cache create sessions --replicas 2         # a primary plus two replicas
  adhar cache create sessions --password --max-memory 512Mi
  adhar cache list
  adhar cache status sessions
  adhar cache connection sessions                  # where the host and URI live
  adhar cache delete sessions

Related:
  adhar application bind <app> <cache>   mount the cache's Secret into a workload
  adhar database                         durable databases rather than caches
  adhar bucket                           object storage`,
}

func init() {
	CacheCmd.PersistentFlags().StringVarP(&cacheNamespace, "namespace", "n", "", "Namespace (default: the platform namespace)")
	CacheCmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "table", "Output format (table, json, yaml)")

	createCmd.Flags().StringVar(&cacheEngine, "engine", engineValkey, "Cache engine (valkey; for a raw Redis Deployment use `adhar database create --engine redis`)")
	createCmd.Flags().IntVar(&cacheReplicas, "replicas", 0, "Replicas per node (0 = a single instance with no failover)")
	createCmd.Flags().IntVar(&cacheNodes, "nodes", 1, "Primary nodes; more than one shards the keyspace (cluster mode)")
	createCmd.Flags().StringVar(&cacheMemory, "max-memory", "", "Memory limit per node, e.g. 512Mi (default 256Mi): at the limit a cache evicts")
	createCmd.Flags().BoolVar(&cachePassword, "password", false, "Generate a password and require it")

	CacheCmd.AddCommand(createCmd, listCmd, statusCmd, connectionCmd, deleteCmd)
}

// ns resolves the namespace a cache lives in.
func ns() string {
	if cacheNamespace != "" {
		return cacheNamespace
	}
	// The platform namespace: every platform package lives there (ADR-0011), and a
	// cache requested without a namespace belongs with them.
	return globals.AdharSystemNamespace
}

var createCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Request a new cache",
	Long: `Request a new in-memory cache.

The name is the Kubernetes resource name and the Service name, so it must be a
valid DNS label: lowercase letters, digits and dashes.

Replicas are read replicas of one primary, for read-heavy workloads and for
surviving a node going away — not shards. The default is a single node, which is
the right shape for a session store or a request cache.

The cache is unauthenticated inside the cluster by default, which is deliberate for
a cache reached over the pod network: for anything that must not be readable by a
neighbouring workload, pass --password.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		if err := validateName(name); err != nil {
			return err
		}
		engine, err := normalizeEngine(cacheEngine)
		if err != nil {
			return err
		}
		spec, err := cacheSpec(engine)
		if err != nil {
			return err
		}
		obj := helpers.NewDefaultXR(xrKind, name, ns(), spec)

		logger.Info(fmt.Sprintf("▸ Requesting %s cache %s in %s", engine, name, ns()))

		if err := helpers.ApplyXR(ctx(cmd), xrPlural, obj); err != nil {
			return fmt.Errorf("requesting cache %s: %w", name, err)
		}
		fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Cache %s requested in namespace %s", name, ns())))
		helpers.Printf("  connection details will appear in Secret %s-cache; see: adhar cache connection %s\n", name, name)
		return nil
	},
}

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List caches in the namespace",
	RunE: func(cmd *cobra.Command, args []string) error {
		items, err := listCaches(ctx(cmd))
		if err != nil {
			return err
		}
		if len(items) == 0 {
			helpers.Printf("No caches in namespace %s\n", ns())
			return nil
		}
		switch outputFormat {
		case "json":
			return helpers.PrintJSON(items)
		case "yaml":
			return helpers.PrintYAML(items)
		}
		t := helpers.NewTable("NAME", "ENGINE", "READY", "REPLICAS", "ENDPOINT", "AGE")
		for _, c := range items {
			t.Row(c.Name, c.Engine, readyLabel(c.Ready), fmt.Sprintf("%d", c.Replicas), dash(c.Endpoint), c.Age)
		}
		fmt.Println(t.Render())
		return nil
	},
}

var statusCmd = &cobra.Command{
	Use:   "status <name>",
	Short: "Show one cache's readiness and connection details",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := getCache(ctx(cmd), args[0])
		if err != nil {
			return err
		}
		if outputFormat == "json" {
			return helpers.PrintJSON(c)
		}
		if outputFormat == "yaml" {
			return helpers.PrintYAML(c)
		}
		helpers.Printf("▸ %s\n", c.Name)
		fmt.Printf("  namespace   %s\n", ns())
		fmt.Printf("  engine      %s\n", c.Engine)
		fmt.Printf("  ready       %s\n", readyLabel(c.Ready))
		fmt.Printf("  replicas    %d\n", c.Replicas)
		fmt.Printf("  endpoint    %s\n", dash(c.Endpoint))
		fmt.Printf("  secret      %s\n", dash(c.SecretName))
		if !c.Ready && c.Message != "" {
			// The composition's own words: a cache that is not ready is usually
			// waiting on the valkey-operator or on scheduling capacity, and
			// paraphrasing loses the detail that identifies which.
			fmt.Printf("  waiting on  %s\n", c.Message)
		}
		return nil
	},
}

var connectionCmd = &cobra.Command{
	Use:     "connection <name>",
	Aliases: []string{"conn", "credentials", "creds"},
	Short:   "Show where the cache's host, port and URI are published",
	Long: `Show the Secret holding the cache's connection details.

The values are not printed for you to copy: bind the Secret to a workload instead,
so the application reads it from the environment and no connection string ends up
in scrollback or a CI log.

  adhar application bind <app> <cache>

To read one key deliberately:
  kubectl -n <namespace> get secret <name>-cache -o jsonpath='{.data.uri}' | base64 -d`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := getCache(ctx(cmd), args[0])
		if err != nil {
			return err
		}
		secret := c.SecretName
		if secret == "" {
			// The Cache composition publishes `<name>-cache`; say so rather than
			// reporting nothing while the XR is still settling.
			secret = c.Name + "-cache"
		}
		helpers.Printf("%s %s\n", helpers.IconSecurity, secret)
		fmt.Printf("  namespace  %s\n", ns())
		fmt.Printf("  keys       host, port, uri (and password with --password)\n")
		if !c.Ready {
			fmt.Printf("  note       the cache is not Ready yet, so the Secret may not exist\n")
		}
		fmt.Printf("\n  bind it:   adhar application bind <app> %s\n", c.Name)
		return nil
	},
}

var deleteCmd = &cobra.Command{
	Use:     "delete <name>",
	Aliases: []string{"rm"},
	Short:   "Delete a cache",
	Long: `Delete a cache.

A cache holds no durable data by design, so this is a cheap operation — but it is
immediate: anything relying on the cache starts missing, and a workload that treats
it as a store rather than a cache loses what was in it.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		// Read it first: deleting only what is a Cache, by its real name.
		c, err := getCache(ctx(cmd), name)
		if err != nil {
			return err
		}
		client, err := helpers.DynamicClient()
		if err != nil {
			return err
		}
		if err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(ns()).
			Delete(ctx(cmd), c.Name, metav1.DeleteOptions{}); err != nil {
			return fmt.Errorf("deleting cache %s: %w", name, err)
		}
		fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Cache %s deleted from namespace %s", name, ns())))
		return nil
	},
}

// ---------------------------------------------------------------------------
// Plumbing
// ---------------------------------------------------------------------------

func ctx(cmd *cobra.Command) context.Context {
	if c := cmd.Context(); c != nil {
		return c
	}
	return context.Background()
}

// normalizeEngine accepts the friendly spellings and rejects anything that is not
// a Cache engine. A typo must never become a different kind of request.
func normalizeEngine(engine string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(engine))
	switch e {
	case "", engineValkey:
		return engineValkey, nil
	case engineRedis:
		// The Cache kind is Valkey only; plain Redis is a Database engine.
		return "", fmt.Errorf("a Cache is Valkey, which every Redis client speaks; for a raw Redis Deployment use `adhar database create --engine redis`")
	}
	return "", fmt.Errorf("unknown cache engine %q — a Cache is valkey (for a durable database use `adhar database create --engine %s`)", engine, e)
}

// cacheSpec is the Cache's spec for the create flags, bounded as the XRD is.
func cacheSpec(engine string) (map[string]interface{}, error) {
	if cacheReplicas < 0 || cacheReplicas > 5 {
		return nil, fmt.Errorf("--replicas must be between 0 and 5 (the Cache XRD's bounds), got %d", cacheReplicas)
	}
	if cacheNodes < 1 || cacheNodes > 6 {
		return nil, fmt.Errorf("--nodes must be between 1 and 6 (the Cache XRD's bounds), got %d", cacheNodes)
	}
	p := map[string]interface{}{"engine": engine, "password": cachePassword}
	if cacheReplicas > 0 {
		p["replicas"] = int64(cacheReplicas)
	}
	if cacheNodes > 1 {
		p["nodes"] = int64(cacheNodes)
	}
	if m := strings.TrimSpace(cacheMemory); m != "" {
		p["maxMemory"] = m
	}
	return map[string]interface{}{"parameters": p}, nil
}

func validateName(name string) error {
	if name == "" {
		return fmt.Errorf("a cache name is required")
	}
	if len(name) > 63 {
		return fmt.Errorf("cache name %q is too long (63 characters maximum)", name)
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' {
			return fmt.Errorf("cache name %q is not a valid DNS label: use lowercase letters, digits and dashes", name)
		}
	}
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return fmt.Errorf("cache name %q may not start or end with a dash", name)
	}
	return nil
}

func readyLabel(ready bool) string {
	if ready {
		return helpers.StateReady("Ready")
	}
	return helpers.StatePending("Pending")
}

func dash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// cacheInfo is the flattened view the commands print.
type cacheInfo struct {
	Name       string `json:"name"`
	Engine     string `json:"engine"`
	Ready      bool   `json:"ready"`
	Replicas   int    `json:"replicas"`
	Endpoint   string `json:"endpoint,omitempty"`
	SecretName string `json:"secretName,omitempty"`
	Message    string `json:"message,omitempty"`
	Age        string `json:"age"`
}

func listCaches(c context.Context) ([]cacheInfo, error) {
	client, err := helpers.DynamicClient()
	if err != nil {
		return nil, err
	}
	list, err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(ns()).List(c, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing caches in %s: %w", ns(), err)
	}
	out := make([]cacheInfo, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, flatten(&list.Items[i]))
	}
	return out, nil
}

func getCache(c context.Context, name string) (cacheInfo, error) {
	client, err := helpers.DynamicClient()
	if err != nil {
		return cacheInfo{}, err
	}
	obj, err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(ns()).Get(c, name, metav1.GetOptions{})
	if err != nil {
		return cacheInfo{}, fmt.Errorf("reading cache %s in %s (a cache an older release made is a Database: adhar database list): %w", name, ns(), err)
	}
	return flatten(obj), nil
}

// flatten reads the display fields out of a Cache.
func flatten(obj *unstructured.Unstructured) cacheInfo {
	params, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	engine, _ := params["engine"].(string)
	if engine == "" {
		engine = engineValkey
	}
	// int64 is what the apiserver returns; float64 is what a JSON decode produces.
	// Those are the only two an unstructured object may legally hold for a number,
	// and reading just one of them showed every cache as having 0 replicas.
	num := func(v interface{}) int {
		switch n := v.(type) {
		case int64:
			return int(n)
		case float64:
			return int(n)
		}
		return 0
	}
	ready, message := readiness(obj)
	host, _, _ := unstructured.NestedString(obj.Object, "status", "host")
	port := num(func() interface{} { v, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "status", "port"); return v }())
	endpoint := host
	if host != "" && port > 0 {
		endpoint = fmt.Sprintf("%s:%d", host, port)
	}
	secret, _, _ := unstructured.NestedString(obj.Object, "status", "connectionSecret")
	return cacheInfo{
		Name:       obj.GetName(),
		Engine:     engine,
		Ready:      ready,
		Replicas:   num(params["replicas"]),
		Endpoint:   endpoint,
		SecretName: secret,
		Message:    message,
		Age:        duration.HumanDuration(time.Since(obj.GetCreationTimestamp().Time)),
	}
}

// readiness reads the standard Crossplane Ready condition.
func readiness(obj *unstructured.Unstructured) (bool, string) {
	conds, found, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if !found {
		return false, ""
	}
	for _, c := range conds {
		cond, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if cond["type"] == "Ready" {
			msg, _ := cond["message"].(string)
			if msg == "" {
				msg, _ = cond["reason"].(string)
			}
			return cond["status"] == "True", msg
		}
	}
	return false, ""
}
