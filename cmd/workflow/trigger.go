/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// eventSender is what `trigger test` uses of argo-server.
type eventSender interface {
	SendEvent(ctx context.Context, namespace, discriminator string, payload []byte, headers map[string]string) error
}

// newEventSender builds the argo-server client that sends AS token (empty:
// the kubeconfig's own bearer). Replaceable by tests.
var newEventSender = func(c *clients, token string) (eventSender, error) {
	if c.cfg == nil {
		return nil, errors.New("no cluster configuration to reach argo-server through")
	}
	return workflows.NewArgoServer(c.cfg, globals.AdharSystemNamespace, token)
}

var (
	triggerAll             bool
	triggerTemplate        string
	triggerClusterTemplate bool
	triggerSelector        string
	triggerParams          []string
	triggerEvent           string
	triggerSubject         string
	triggerDryRun          bool
	triggerData            string
	triggerYes             bool
)

var triggerCmd = &cobra.Command{
	Use:     "trigger",
	Aliases: []string{"triggers", "binding", "bindings"},
	Short:   "Webhooks and platform-event subscriptions that start workflows",
	Long: `A trigger is a WorkflowEventBinding (design 0026 §7.2–§7.3): argo-server
submits the template it names whenever an event posted to its namespace matches
its selector. Two kinds:

  webhook       anything that can POST JSON with a bearer token (Gitea 1.19+,
                a script) calls https://argo-workflows.<host>/api/v1/events/<ns>/<name>.
                create-webhook makes the binding and the sender's identity: a
                ServiceAccount that may start only this template, and a token
                the API server mints. ` + "`token`" + ` shows it, ` + "`rotate`" + ` replaces it.
  subscription  a platform CloudEvent about this project (` + "`adhar events tail`" + `
                shows them) starts the template. The platform relay delivers
                every event to the namespace of the project it concerns, so a
                subscription needs no token and never sees another project's events.

Webhook delivery is asynchronous and at least once: a full queue answers 503
and the sender retries, and the relay retries too. A template that must not run
twice for one event keys on the event id: --param event-id='metadata["x-adhar-event-id"][0]'.

In test and prod namespaces bindings come from Git (Kyverno policy
adhar-workflow-definitions-gitops-only); --dry-run -o yaml prints what to commit.`,
}

var triggerListCmd = &cobra.Command{
	Use:     "list [-n NS | -A]",
	Aliases: []string{"ls"},
	Short:   "List triggers",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		if triggerAll {
			ns = ""
		}
		list, err := c.dc.Resource(workflows.WorkflowEventBindingGVR).Namespace(ns).List(ctx(cmd), metav1.ListOptions{})
		if err != nil {
			return kubeErr(err, "triggers", dash(ns), "")
		}
		rows := make([]workflows.TriggerRow, 0, len(list.Items))
		for i := range list.Items {
			rows = append(rows, workflows.TriggerRowOf(&list.Items[i]))
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].Namespace != rows[j].Namespace {
				return rows[i].Namespace < rows[j].Namespace
			}
			return rows[i].Name < rows[j].Name
		})
		if machineReadable() {
			return printMachine(rows)
		}
		if len(rows) == 0 {
			say("%s", helpers.MutedStyle.Render("No triggers here."))
			return nil
		}
		h := []string{"NAME", "KIND", "ON", "STARTS"}
		if ns == "" {
			h = append([]string{"NAMESPACE"}, h...)
		}
		t := helpers.NewTable(h...)
		for _, r := range rows {
			cells := []string{r.Name, r.Kind, triggerOn(r), dash(r.Template)}
			if ns == "" {
				cells = append([]string{r.Namespace}, cells...)
			}
			t.Row(cells...)
		}
		_, _ = fmt.Fprintln(stdout, t.Render())
		return nil
	},
}

// triggerOn says what fires a trigger, in one cell.
func triggerOn(r workflows.TriggerRow) string {
	switch r.Kind {
	case workflows.TriggerBus:
		on := dash(r.EventType)
		if r.Subject != "" {
			on += " (" + r.Subject + ")"
		}
		return on
	case workflows.TriggerWebhook:
		return "POST " + workflows.EventPath(r.Namespace, r.Discriminator)
	}
	return r.Selector
}

var triggerGetCmd = &cobra.Command{
	Use:   "get <trigger>",
	Short: "One trigger: what fires it, what it starts, and how to call it",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, name := parseRef(args[0], c.namespaceOf())
		u, err := c.dc.Resource(workflows.WorkflowEventBindingGVR).Namespace(ns).Get(ctx(cmd), name, metav1.GetOptions{})
		if err != nil {
			return kubeErr(err, "trigger", ns, name)
		}
		r := workflows.TriggerRowOf(u)
		if machineReadable() {
			return printMachine(u.Object)
		}
		say("%s %s/%s  %s", helpers.IconBullet, ns, name, helpers.MutedStyle.Render(r.Kind))
		say("  on       %s", triggerOn(r))
		say("  selector %s", r.Selector)
		say("  starts   %s", dash(r.Template))
		for _, p := range r.Parameters {
			say("  param    %s", p)
		}
		switch r.Kind {
		case workflows.TriggerWebhook:
			if _, err := c.cs.CoreV1().Secrets(ns).Get(ctx(cmd), name+"-webhook-token", metav1.GetOptions{}); err != nil {
				say("  token    %s", helpers.StateDegraded("no Secret "+name+"-webhook-token: `adhar workflow trigger rotate "+ns+"/"+name+"` makes one"))
			} else {
				say("  token    `adhar workflow trigger token %s/%s`", ns, name)
			}
			say("  url      %s", eventURL(ctx(cmd), c, ns, r.Discriminator))
		case workflows.TriggerBus:
			say("  delivery the platform relay posts every %s event about project %s here", dash(r.EventType), ns)
		}
		return nil
	},
}

func triggerSpecFrom(cmd *cobra.Command, name string, bus bool) (workflows.TriggerSpec, *clients, error) {
	c, err := connect(cmd)
	if err != nil {
		return workflows.TriggerSpec{}, nil, err
	}
	ns, n := parseRef(name, c.namespaceOf())
	params := map[string]string{}
	for _, p := range triggerParams {
		k, v, ok := strings.Cut(p, "=")
		if !ok {
			return workflows.TriggerSpec{}, nil, fmt.Errorf("--param %q: expected name=expression, e.g. commit=payload.after", p)
		}
		params[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	s := workflows.TriggerSpec{Namespace: ns, Name: n, Template: triggerTemplate, ClusterTemplate: triggerClusterTemplate,
		Selector: triggerSelector, Params: params}
	if bus {
		if triggerEvent == "" {
			return s, nil, errors.New("--event is required: the platform event type to subscribe to, e.g. io.adhar.delivery.package.synced")
		}
		s.EventType, s.Subject = triggerEvent, triggerSubject
	}
	return s, c, nil
}

var triggerCreateWebhookCmd = &cobra.Command{
	Use:   "create-webhook <name> --template T [--selector EXPR] [--param name=expr]...",
	Short: "A webhook that starts a template, and the identity its sender uses",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		s, c, err := triggerSpecFrom(cmd, args[0], false)
		if err != nil {
			return err
		}
		return createTrigger(cmd, c, s)
	},
}

var triggerSubscribeCmd = &cobra.Command{
	Use:   "subscribe <name> --event TYPE [--subject S] --template T [--param name=expr]...",
	Short: "Start a template when a platform event about this project is published",
	Long: `subscribe makes a WorkflowEventBinding with discriminator adhar-bus that
matches one platform event type (and, with --subject, one object), in the
project's home namespace. The platform relay posts every event about the
project there. The event is the payload, so --param can read any of it:

  adhar workflow trigger subscribe smoke-on-prod -n shop \
    --event io.adhar.delivery.package.synced --subject shop/checkout-prod \
    --template smoke-test --param event-id='metadata["x-adhar-event-id"][0]'`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		s, c, err := triggerSpecFrom(cmd, args[0], true)
		if err != nil {
			return err
		}
		if err := subscriptionHome(ctx(cmd), c, s.Namespace); err != nil {
			return err
		}
		return createTrigger(cmd, c, s)
	},
}

// subscriptionHome refuses a subscription the relay can never reach: it posts
// every event about project P to P's HOME namespace (the CloudEvent's
// `adharproject`), so a binding in an environment namespace such as P-dev is
// created, listed and never fires (AWS, 2026-12-10). A namespace that cannot
// be read is let through; argo-server and RBAC have the last word.
func subscriptionHome(cx context.Context, c *clients, ns string) error {
	if c == nil || c.cs == nil {
		return nil
	}
	n, err := c.cs.CoreV1().Namespaces().Get(cx, ns, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	env, project := n.Labels["adhar.io/environment"], n.Labels["adhar.io/project"]
	if env == "" || project == "" || project == ns {
		return nil
	}
	return fmt.Errorf("%s is the %s environment of project %s; the platform relay posts events about %s to its home namespace only,\n"+
		"  so a subscription here would never fire: use -n %s", ns, env, project, project, project)
}

// gvrOfObject maps the objects a trigger is made of to their resources.
func gvrOfObject(u *unstructured.Unstructured) schema.GroupVersionResource {
	switch u.GetKind() {
	case "WorkflowEventBinding":
		return workflows.WorkflowEventBindingGVR
	case "ServiceAccount":
		return schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
	case "Secret":
		return schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	case "Role":
		return schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
	case "RoleBinding":
		return schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
	}
	return schema.GroupVersionResource{}
}

func createTrigger(cmd *cobra.Command, c *clients, s workflows.TriggerSpec) error {
	if err := checkOutput(); err != nil {
		return err
	}
	objs, err := workflows.TriggerObjects(s)
	if err != nil {
		return err
	}
	if triggerDryRun {
		return printObjects(objs)
	}
	cx := ctx(cmd)
	if namespaceTier(cx, c, s.Namespace) == "prod" {
		return fmt.Errorf("%s is a prod namespace, where triggers come from Git (Kyverno adhar-workflow-definitions-gitops-only):\n"+
			"  print the objects with --dry-run -o yaml and commit them; a subscription alone can go through\n"+
			"  `adhar workflow template publish -f FILE --home …`", s.Namespace)
	}
	var made []string
	for _, o := range objs {
		_, err := c.dc.Resource(gvrOfObject(o)).Namespace(s.Namespace).Create(cx, o, metav1.CreateOptions{})
		if err != nil {
			if apierrors.IsAlreadyExists(err) && o.GetKind() == "WorkflowEventBinding" {
				return fmt.Errorf("trigger %s/%s already exists; `adhar workflow trigger delete %s/%s` first, or pick another name", s.Namespace, s.Name, s.Namespace, s.Name)
			}
			if len(made) > 0 {
				return fmt.Errorf("creating %s %s: %w (already made: %s; `adhar workflow trigger delete %s/%s` removes them)", o.GetKind(), o.GetName(), err, strings.Join(made, ", "), s.Namespace, s.Name)
			}
			return kubeErr(err, strings.ToLower(o.GetKind()), s.Namespace, o.GetName())
		}
		made = append(made, o.GetKind()+"/"+o.GetName())
	}
	if machineReadable() {
		return printMachine(workflows.TriggerRowOf(objs[0]))
	}
	say("%s Trigger %s/%s starts %s on %s", helpers.IconReady, s.Namespace, s.Name, s.Template, triggerOn(workflows.TriggerRowOf(objs[0])))
	if !s.IsBus() {
		say("  The sender's token: adhar workflow trigger token %s/%s", s.Namespace, s.Name)
		say("  Try it:             adhar workflow trigger test %s/%s -d @payload.json", s.Namespace, s.Name)
	}
	return nil
}

// printObjects writes objs as one multi-document YAML stream (or a JSON list).
func printObjects(objs []*unstructured.Unstructured) error {
	if outputFlag == "json" {
		items := make([]any, 0, len(objs))
		for _, o := range objs {
			items = append(items, o.Object)
		}
		return printMachine(items)
	}
	for i, o := range objs {
		b, err := yaml.Marshal(o.Object)
		if err != nil {
			return err
		}
		if i > 0 {
			_, _ = fmt.Fprintln(stdout, "---")
		}
		_, _ = stdout.Write(b)
	}
	return nil
}

// namespaceTier reads adhar.io/tier; "" when unset or unreadable (admission
// then decides).
func namespaceTier(cx context.Context, c *clients, ns string) string {
	if c.cs == nil {
		return ""
	}
	n, err := c.cs.CoreV1().Namespaces().Get(cx, ns, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	return n.Labels["adhar.io/tier"]
}

var triggerTokenCmd = &cobra.Command{
	Use:   "token <trigger>",
	Short: "The webhook's URL and the token its sender presents",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, name := parseRef(args[0], c.namespaceOf())
		tok, err := webhookToken(ctx(cmd), c, ns, name)
		if err != nil {
			return err
		}
		url := eventURL(ctx(cmd), c, ns, name)
		if machineReadable() {
			return printMachine(map[string]string{"url": url, "token": tok, "header": "Authorization: Bearer <token>"})
		}
		say("URL     %s", url)
		say("Header  Authorization: Bearer <the token below>")
		_, _ = fmt.Fprintln(stdout, tok)
		return nil
	},
}

func webhookToken(cx context.Context, c *clients, ns, name string) (string, error) {
	sec, err := c.cs.CoreV1().Secrets(ns).Get(cx, name+"-webhook-token", metav1.GetOptions{})
	if err != nil {
		return "", kubeErr(err, "webhook token Secret", ns, name+"-webhook-token")
	}
	tok := strings.TrimSpace(string(sec.Data["token"]))
	if tok == "" {
		return "", fmt.Errorf("Secret %s/%s-webhook-token holds no token yet (the API server fills it in a moment after it is created)", ns, name)
	}
	return tok, nil
}

var triggerRotateCmd = &cobra.Command{
	Use:   "rotate <trigger>",
	Short: "Replace a webhook's token (the old one stops working at once)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, name := parseRef(args[0], c.namespaceOf())
		cx := ctx(cmd)
		if _, err := c.dc.Resource(workflows.WorkflowEventBindingGVR).Namespace(ns).Get(cx, name, metav1.GetOptions{}); err != nil {
			return kubeErr(err, "trigger", ns, name)
		}
		secrets := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
		err = c.dc.Resource(secrets).Namespace(ns).Delete(cx, name+"-webhook-token", metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return kubeErr(err, "webhook token Secret", ns, name+"-webhook-token")
		}
		if _, err := c.dc.Resource(secrets).Namespace(ns).Create(cx, workflows.TokenSecret(ns, name), metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("the old token is revoked but a new one could not be made: %w", err)
		}
		say("%s Rotated the token of %s/%s; the old one no longer works. Give the sender the new one:", helpers.IconReady, ns, name)
		say("  adhar workflow trigger token %s/%s", ns, name)
		return nil
	},
}

var triggerTestCmd = &cobra.Command{
	Use:   "test <trigger> [-d JSON|@file.json]",
	Short: "Post an event to a trigger, exactly as its sender would",
	Long: `test posts the payload to argo-server's event endpoint for the trigger.

A webhook is called WITH ITS OWN TOKEN, so the test also proves the sender's
identity may start the template. A subscription is called with YOUR token on
discriminator adhar-bus, as the relay would; give it a CloudEvent
(-d '{"type":"io.adhar.delivery.package.synced","subject":"shop/checkout-prod"}').
The endpoint queues the event and answers at once: ` + "`adhar workflow list`" + ` shows
whether a run started.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, name := parseRef(args[0], c.namespaceOf())
		cx := ctx(cmd)
		u, err := c.dc.Resource(workflows.WorkflowEventBindingGVR).Namespace(ns).Get(cx, name, metav1.GetOptions{})
		if err != nil {
			return kubeErr(err, "trigger", ns, name)
		}
		r := workflows.TriggerRowOf(u)
		payload, err := readPayload(triggerData)
		if err != nil {
			return err
		}
		token, disc := tokenFlag, r.Discriminator
		switch r.Kind {
		case workflows.TriggerWebhook:
			if token, err = webhookToken(cx, c, ns, name); err != nil {
				return err
			}
		case workflows.TriggerBus:
		default:
			if disc == "" {
				return fmt.Errorf("trigger %s/%s names no discriminator in its selector (%s); nothing can post to it", ns, name, r.Selector)
			}
		}
		snd, err := newEventSender(c, token)
		if err != nil {
			return err
		}
		id := "test-" + randomHex(8)
		if err := snd.SendEvent(cx, ns, disc, payload, map[string]string{workflows.HeaderEventID: id}); err != nil {
			return c.argoFail(cx, err)
		}
		say("%s Posted to %s as event %s; argo-server queued it.", helpers.IconReady, workflows.EventPath(ns, disc), id)
		say("  Did it start a run? adhar workflow list -n %s", ns)
		return nil
	},
}

func readPayload(d string) ([]byte, error) {
	switch {
	case d == "":
		return []byte("{}"), nil
	case strings.HasPrefix(d, "@"):
		b, err := os.ReadFile(strings.TrimPrefix(d, "@"))
		if err != nil {
			return nil, err
		}
		return b, nil
	}
	return []byte(d), nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var triggerDeleteCmd = &cobra.Command{
	Use:   "delete <trigger> --yes",
	Short: "Delete a trigger and, for a webhook, its sender's identity and token",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !triggerYes {
			return errors.New("deleting a trigger stops whatever calls it; pass --yes")
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, name := parseRef(args[0], c.namespaceOf())
		cx := ctx(cmd)
		u, err := c.dc.Resource(workflows.WorkflowEventBindingGVR).Namespace(ns).Get(cx, name, metav1.GetOptions{})
		if err != nil {
			return kubeErr(err, "trigger", ns, name)
		}
		kind := workflows.TriggerRowOf(u).Kind
		if err := c.dc.Resource(workflows.WorkflowEventBindingGVR).Namespace(ns).Delete(cx, name, metav1.DeleteOptions{}); err != nil {
			return kubeErr(err, "trigger", ns, name)
		}
		if kind == workflows.TriggerWebhook {
			// Only what create-webhook made, by name AND label: never a
			// same-named object somebody else owns.
			for _, o := range []schema.GroupVersionResource{
				{Version: "v1", Resource: "secrets"},
				{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
				{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
				{Version: "v1", Resource: "serviceaccounts"},
			} {
				n := name + "-webhook"
				if o.Resource == "secrets" {
					n += "-token"
				}
				got, err := c.dc.Resource(o).Namespace(ns).Get(cx, n, metav1.GetOptions{})
				if err != nil || got.GetLabels()[workflows.LabelTrigger] != workflows.TriggerWebhook {
					continue
				}
				if err := c.dc.Resource(o).Namespace(ns).Delete(cx, n, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
					return fmt.Errorf("the trigger is gone but %s %s is not: %w", o.Resource, n, err)
				}
			}
		}
		say("%s Deleted trigger %s/%s.", helpers.IconReady, ns, name)
		return nil
	},
}

// eventURL is the public URL of a namespace's event endpoint, from the
// argo-workflows HTTPRoute when the caller may read it.
func eventURL(cx context.Context, c *clients, ns, discriminator string) string {
	host := "argo-workflows.<platform host>"
	routes := schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes"}
	if u, err := c.dc.Resource(routes).Namespace(globals.AdharSystemNamespace).Get(cx, "argo-workflows", metav1.GetOptions{}); err == nil {
		if hs, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "hostnames"); len(hs) > 0 {
			host = hs[0]
		}
	}
	return "https://" + host + workflows.EventPath(ns, discriminator)
}

func init() {
	triggerListCmd.Flags().BoolVarP(&triggerAll, "all-namespaces", "A", false, "Triggers in every namespace you can read")
	for _, c := range []*cobra.Command{triggerCreateWebhookCmd, triggerSubscribeCmd} {
		c.Flags().StringVar(&triggerTemplate, "template", "", "The WorkflowTemplate it starts")
		c.Flags().BoolVar(&triggerClusterTemplate, "cluster-template", false, "--template names a platform ClusterWorkflowTemplate")
		c.Flags().StringVar(&triggerSelector, "selector", "", "An extra condition on the event (expr), e.g. 'payload.ref == \"refs/heads/main\"'")
		c.Flags().StringArrayVar(&triggerParams, "param", nil, "A template parameter from the event, name=expression (repeatable)")
		c.Flags().BoolVar(&triggerDryRun, "dry-run", false, "Print the objects (-o yaml|json) instead of creating them")
	}
	triggerSubscribeCmd.Flags().StringVar(&triggerEvent, "event", "", "The platform event type, io.adhar.<domain>.<object>.<verb>")
	triggerSubscribeCmd.Flags().StringVar(&triggerSubject, "subject", "", "Only events about this object (the CloudEvent subject)")
	triggerTestCmd.Flags().StringVarP(&triggerData, "data", "d", "", "The payload: JSON, or @file.json (default {})")
	triggerDeleteCmd.Flags().BoolVar(&triggerYes, "yes", false, "Confirm")
	triggerCmd.AddCommand(triggerListCmd, triggerGetCmd, triggerCreateWebhookCmd, triggerSubscribeCmd,
		triggerTokenCmd, triggerRotateCmd, triggerTestCmd, triggerDeleteCmd)
	WorkflowCmd.AddCommand(triggerCmd)
}
