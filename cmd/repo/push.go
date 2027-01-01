/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package repo

// `adhar repo push` — put a folder's content into a team's repository.
//
// Until 2026-12-25 a Repository came with no way to fill it from the CLI: a
// team that had requested one still needed a personal Gitea token and a git
// remote to put its first commit in, and a tenant moving an existing code base
// onto the platform (one repository per service, split from a monorepo) had to
// script that against Gitea by hand. The push is made by the organisation's
// DELIVERY BOT, the identity the Repository composition already grants write on
// this repository and nothing else, read from its secret with the caller's own
// kube credentials. Who may push is therefore who may read
// adhar-system/tenant-<org>-delivery: platform RBAC decides, and the caller
// needs no Gitea account at all.
//
// The push is one commit on top of the branch, never a force-push. It replaces
// the repository's tree with the folder's, except for what the platform itself
// writes to the repository: --keep names such paths, and the image of each
// environment overlay (deploy/envs/*/kustomization.yaml `images:`), which
// Kargo sets on promotion, is carried over unless --reset-images.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/spf13/cobra"
)

var (
	pushFrom         string
	pushBranch       string
	pushMessage      string
	pushKeep         []string
	pushSkipCI       bool
	pushResetImages  bool
	pushInsecure     bool
	pushDryRun       bool
	pushAllowEmpty   bool
	platformName     = "adhar"
	secretsGVR       = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	servicesGVR      = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	adharPlatformGVR = schema.GroupVersionResource{Group: "platform.adhar.io", Version: "v1alpha1", Resource: "adharplatforms"}
)

func init() {
	pushCmd.Flags().StringVar(&pushFrom, "from", "", "Folder whose content becomes the repository's (required)")
	pushCmd.Flags().StringVar(&pushBranch, "branch", "", "Branch to commit to (default: the repository's default branch)")
	pushCmd.Flags().StringVarP(&pushMessage, "message", "m", "", "Commit message (default: names the folder and its git revision)")
	pushCmd.Flags().StringArrayVar(&pushKeep, "keep", nil, "Path the repository owns: kept as it is there, the folder's copy ignored (repeatable)")
	pushCmd.Flags().BoolVar(&pushSkipCI, "skip-ci", false, "Add [skip ci] to the commit message, so the push builds nothing")
	pushCmd.Flags().BoolVar(&pushResetImages, "reset-images", false, "Take the overlays' images: from the folder instead of keeping what Kargo promoted")
	pushCmd.Flags().BoolVar(&pushInsecure, "insecure", false, "Do not verify Gitea's TLS certificate (self-signed local platforms)")
	pushCmd.Flags().BoolVar(&pushDryRun, "dry-run", false, "Show what would change and push nothing")
	pushCmd.Flags().BoolVar(&pushAllowEmpty, "allow-empty", false, "Commit even when nothing changed, so CI builds what is there again")
	_ = pushCmd.MarkFlagRequired("from")
	RepoCmd.AddCommand(pushCmd)
}

var pushCmd = &cobra.Command{
	Use:   "push <name> --from <folder>",
	Short: "Commit a folder's content to the repository, as its organisation's delivery bot",
	Long: `Replace the repository's content with a folder's, in one commit on top of
its branch. Nothing is force-pushed.

The commit is pushed by your organisation's delivery bot, which may write to
the organisation's repositories and nothing else; you need no Gitea account or
token, only kube access to read its credential (adhar-system/tenant-<org>-delivery).

In a git working copy the folder's ignored files (build output, node_modules)
are left out. What the platform writes to the repository survives the push:
the image each environment overlay was promoted to (deploy/envs/*/kustomization.yaml
images:, set by Kargo), and any path given with --keep.

Push a deployable repository BEFORE registering its Application: the platform
reads deploy/envs/* when the Application appears.

Examples:
  adhar repo create payments-api -n shop-dev --team payments
  adhar repo push payments-api -n shop-dev --from ./services/payments-api
  adhar repo push payments-api -n shop-dev --from . --dry-run
  adhar repo push shop-docs --from ./docs --keep automation --skip-ci
  adhar repo push payments-api -n shop-dev --from . --allow-empty -m "Rebuild"   # run CI again`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		if err := validateName(name); err != nil {
			return err
		}
		src, err := filepath.Abs(pushFrom)
		if err != nil {
			return err
		}
		if st, err := os.Stat(src); err != nil || !st.IsDir() {
			return fmt.Errorf("--from %s is not a folder", pushFrom)
		}
		keep, err := cleanKeep(pushKeep)
		if err != nil {
			return err
		}
		client, err := helpers.DynamicClient()
		if err != nil {
			return err
		}
		c := ctx(cmd)
		t, err := resolveTarget(c, client, ns(), name)
		if err != nil {
			return err
		}
		if pushBranch != "" {
			t.Branch = pushBranch
		}
		bot, err := deliveryOrganisation(c, client, t.Org)
		if err != nil {
			return err
		}
		user, pass, err := deliveryCredential(c, client, bot, t.Repo)
		if err != nil {
			return err
		}
		ep, err := giteaEndpoint(c, client)
		if err != nil {
			return err
		}
		plan := pushPlan{
			URL:         ep.repoURL(t.Org, t.Repo),
			Resolve:     ep.Resolve,
			Branch:      t.Branch,
			Username:    user,
			Password:    pass,
			Insecure:    pushInsecure,
			Source:      src,
			Keep:        keep,
			KeepImages:  !pushResetImages,
			Message:     pushMessage,
			SkipCI:      pushSkipCI,
			DryRun:      pushDryRun,
			AllowEmpty:  pushAllowEmpty,
			Destination: t.Org + "/" + t.Repo,
		}
		verb := "Pushing"
		if pushDryRun {
			verb = "Comparing"
		}
		helpers.Printf("▸ %s %s → %s (%s) as %s\n", verb, pushFrom, plan.Destination, plan.Branch, user)
		res, err := runPush(c, plan)
		if err != nil {
			return err
		}
		switch {
		case !res.Changed && res.Commit != "":
			fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Pushed %s to %s (%s): no change, a new build", res.Commit, plan.Destination, plan.Branch)))
		case !res.Changed:
			fmt.Println(helpers.CreateSuccess(fmt.Sprintf("%s is already up to date", plan.Destination)))
		case pushDryRun:
			helpers.Printf("would commit %d change(s) to %s (%s):\n", len(res.Changes), plan.Destination, plan.Branch)
			for _, l := range res.Changes {
				helpers.Println("  " + l)
			}
		default:
			fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Pushed %s to %s (%s): %d change(s)", res.Commit, plan.Destination, plan.Branch, len(res.Changes))))
			if !pushSkipCI {
				helpers.Printf("  CI builds it now; follow it in the Console or with: kubectl get pipelineruns -A -l adhar.io/app=%s\n", t.Repo)
			}
		}
		return nil
	},
}

// pushTarget is where a Repository's content lives in Gitea.
type pushTarget struct {
	Org, Repo, Branch string
}

// resolveTarget reads the Repository request and refuses one whose Gitea
// repository does not exist yet (the composition writes status.cloneURL once
// it does) or that asked for no Git repository at all.
func resolveTarget(c context.Context, client dynamic.Interface, namespace, name string) (pushTarget, error) {
	obj, err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(namespace).Get(c, name, metav1.GetOptions{})
	if err != nil {
		return pushTarget{}, fmt.Errorf("reading repository %s in %s (request it first: adhar repo create %s -n %s): %w", name, namespace, name, namespace, err)
	}
	return targetOf(obj)
}

func targetOf(obj *unstructured.Unstructured) (pushTarget, error) {
	name, namespace := obj.GetName(), obj.GetNamespace()
	if on, found, _ := unstructured.NestedBool(obj.Object, "spec", "parameters", "git", "enabled"); found && !on {
		return pushTarget{}, fmt.Errorf("repository %s has no Git repository (spec.parameters.git.enabled is false)", name)
	}
	// The composition writes status.cloneURL as soon as it knows the name, before
	// its Job has created the repository or granted the delivery bot: wait for Ready.
	clone, _, _ := unstructured.NestedString(obj.Object, "status", "cloneURL")
	if ready, _, _, _ := helpers.XRCondition(obj, "Ready"); clone == "" || ready != "True" {
		return pushTarget{}, fmt.Errorf("repository %s is not provisioned yet; see: adhar repo status %s -n %s", name, name, namespace)
	}
	u, err := url.Parse(clone)
	if err != nil {
		return pushTarget{}, fmt.Errorf("repository %s has an unreadable clone URL %q: %w", name, clone, err)
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return pushTarget{}, fmt.Errorf("repository %s has clone URL %q, not <organisation>/<repository>", name, clone)
	}
	branch, _, _ := unstructured.NestedString(obj.Object, "spec", "parameters", "defaultBranch")
	if branch == "" {
		branch = "main"
	}
	return pushTarget{Org: parts[0], Repo: parts[1], Branch: branch}, nil
}

// platformRepos are the platform organisation's own repositories: `adhar
// upgrade` and the platform write them, and app-ci never builds them (the same
// names as its trigger's filter, 70-app-ci.yaml). Applications requested in the
// platform organisation live next to them and are pushed like a tenant's.
var platformRepos = map[string]bool{
	"adhar": true, "adhar-kit": true, "adhar-ui": true, globals.GitOpsRepoTemplates: true, "templates": true,
	globals.GitOpsRepoPackages: true, globals.GitOpsRepoEnvironments: true, "performance-tests": true,
}

// deliveryOrganisation is the organisation whose delivery bot pushes to a
// repository of Gitea owner `owner`. Usually the owner itself. A project's own
// Gitea organisation (2026-12-31: a new Project holds its repositories in a
// Gitea organisation of its NAME) is no tenancy organisation and has no bot of
// its own: the project composition puts its tenancy organisation's bot in that
// organisation's `delivery` team, so that bot pushes. As the Repository
// composition does, the owner counts as a project's organisation only when the
// Project of that name in adhar-system says so itself (status.giteaOrganisation)
// and belongs to another organisation. Without that, `repo push` into
// pariksha/<repo> looked for Secret tenant-pariksha-delivery, which no
// organisation has (2027-01-01).
func deliveryOrganisation(c context.Context, client dynamic.Interface, owner string) (string, error) {
	obj, err := client.Resource(helpers.XRGVR("projects")).Namespace(globals.AdharSystemNamespace).Get(c, owner, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
		return owner, nil
	}
	if err != nil {
		return "", fmt.Errorf("reading whether %s is a project's Gitea organisation: %w", owner, err)
	}
	if gitea, _, _ := unstructured.NestedString(obj.Object, "status", "giteaOrganisation"); gitea != owner {
		return owner, nil
	}
	org, _, _ := unstructured.NestedString(obj.Object, "status", "organisation")
	if org == "" {
		org, _, _ = unstructured.NestedString(obj.Object, "spec", "parameters", "organisation")
	}
	if org == "" {
		org = globals.GiteaPlatformOrg
	}
	return org, nil
}

// deliveryCredential reads the organisation's delivery bot with the CALLER's
// kube credentials. The platform organisation has one too (Secret
// tenant-adhar-delivery, granted on each repository requested there), but the
// repositories the platform itself writes are never pushed to.
func deliveryCredential(c context.Context, client dynamic.Interface, org, repo string) (string, string, error) {
	if org == globals.GiteaPlatformOrg && platformRepos[repo] {
		return "", "", fmt.Errorf("%s/%s is the platform's own repository, written by adhar upgrade; push only to a repository requested with adhar repo create", org, repo)
	}
	secret := "tenant-" + org + "-delivery"
	obj, err := client.Resource(secretsGVR).Namespace(globals.AdharSystemNamespace).Get(c, secret, metav1.GetOptions{})
	if err != nil {
		return "", "", fmt.Errorf("reading the delivery bot of organisation %s (%s/%s; reading it is what allows a push): %w", org, globals.AdharSystemNamespace, secret, err)
	}
	user, err1 := secretValue(obj, "gitUsername")
	pass, err2 := secretValue(obj, "gitPassword")
	if err := errors.Join(err1, err2); err != nil {
		return "", "", fmt.Errorf("%s/%s: %w", globals.AdharSystemNamespace, secret, err)
	}
	return user, pass, nil
}

func secretValue(obj *unstructured.Unstructured, key string) (string, error) {
	enc, _, _ := unstructured.NestedString(obj.Object, "data", key)
	if enc == "" {
		return "", fmt.Errorf("no %s", key)
	}
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(b) == 0 {
		return "", fmt.Errorf("%s is not base64", key)
	}
	return string(b), nil
}

// endpoint is Gitea as reached from outside the cluster.
type endpoint struct {
	Protocol, Host, Port string
	// Resolve is git's http.curloptResolve value (host:port:ip) sending the
	// connection to the gateway's load balancer rather than trusting DNS for the
	// platform's own hostname; see dialAddress.
	Resolve string
}

func (e endpoint) repoURL(org, repo string) string {
	host := "gitea." + e.Host
	if e.Port != "" {
		host += ":" + e.Port
	}
	u := url.URL{Scheme: e.Protocol, Host: host, Path: "/" + org + "/" + repo + ".git"}
	return u.String()
}

// giteaEndpoint reads the platform's public host from its AdharPlatform, as
// `adhar upgrade` does: Gitea is always the gitea.<host> subdomain.
func giteaEndpoint(c context.Context, client dynamic.Interface) (endpoint, error) {
	res := client.Resource(adharPlatformGVR).Namespace(globals.AdharSystemNamespace)
	obj, err := res.Get(c, platformName, metav1.GetOptions{})
	if err != nil {
		list, listErr := res.List(c, metav1.ListOptions{})
		if listErr != nil || len(list.Items) != 1 {
			return endpoint{}, fmt.Errorf("reading AdharPlatform %s/%s (is a platform running on the current context?): %w", globals.AdharSystemNamespace, platformName, err)
		}
		obj = &list.Items[0]
	}
	// Field by field: buildCustomization also holds booleans and objects.
	field := func(k string) string {
		v, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "buildCustomization", k)
		if v == nil {
			return ""
		}
		return fmt.Sprint(v)
	}
	e := endpoint{Protocol: field("protocol"), Host: field("ingressHost"), Port: field("port")}
	if e.Host == "" {
		e.Host = field("host")
	}
	if e.Host == "" {
		return endpoint{}, fmt.Errorf("AdharPlatform %s names no host (spec.buildCustomization.host)", obj.GetName())
	}
	if e.Protocol == "" {
		e.Protocol = "https"
	}
	if ip := dialAddress(c, client); ip != "" && e.Port != "" {
		e.Resolve = fmt.Sprintf("gitea.%s:%s:%s", e.Host, e.Port, ip)
	}
	return e, nil
}

// dialAddress is the IP of the platform gateway's load balancer, or "" (a
// provider that hands out a hostname is left to DNS). The same reasoning as
// cmd/upgrade's gatewayDialAddress: a stale DNS record for the platform's own
// hostname must not make the push fail. Certificates are still verified (the
// name is unchanged), unless --insecure.
func dialAddress(c context.Context, client dynamic.Interface) string {
	list, err := client.Resource(servicesGVR).Namespace(globals.AdharSystemNamespace).List(c, metav1.ListOptions{})
	if err != nil {
		return ""
	}
	for _, svc := range list.Items {
		typ, _, _ := unstructured.NestedString(svc.Object, "spec", "type")
		if typ != "LoadBalancer" || !strings.HasPrefix(svc.GetName(), "cilium-gateway-") {
			continue
		}
		ingress, _, _ := unstructured.NestedSlice(svc.Object, "status", "loadBalancer", "ingress")
		for _, i := range ingress {
			if m, ok := i.(map[string]interface{}); ok {
				if ip, _ := m["ip"].(string); net.ParseIP(ip) != nil {
					return ip
				}
			}
		}
	}
	return ""
}

func cleanKeep(paths []string) ([]string, error) {
	var out []string
	for _, p := range paths {
		c := path.Clean(filepath.ToSlash(strings.TrimSpace(p)))
		if c == "." || c == "" || strings.HasPrefix(c, "../") || c == ".." || path.IsAbs(c) || c == ".git" || strings.HasPrefix(c, ".git/") {
			return nil, fmt.Errorf("--keep %q: give a path inside the repository", p)
		}
		out = append(out, c)
	}
	return out, nil
}

// pushPlan is everything runPush needs; it touches no cluster.
type pushPlan struct {
	URL, Resolve, Branch string
	Username, Password   string
	Insecure             bool
	Source               string
	Keep                 []string
	KeepImages           bool
	Message              string
	SkipCI               bool
	DryRun               bool
	AllowEmpty           bool
	Destination          string
}

type pushResult struct {
	Changed bool
	Changes []string // git status --porcelain lines
	Commit  string
}

// runPush fetches the branch into a scratch repository, replaces its tree with
// the folder's and pushes one commit. The credential goes to git in a private
// config file included for each command, so it is in no argument, URL,
// environment variable or .git/config.
func runPush(c context.Context, p pushPlan) (pushResult, error) {
	scratch, err := os.MkdirTemp("", "adhar-repo-push-")
	if err != nil {
		return pushResult{}, err
	}
	defer os.RemoveAll(scratch)
	if err := os.Chmod(scratch, 0o700); err != nil {
		return pushResult{}, err
	}
	g := gitRunner{secret: p.Password, config: filepath.Join(scratch, "gitconfig")}
	if err := os.WriteFile(g.config, gitConfig(p), 0o600); err != nil {
		return pushResult{}, err
	}
	work := filepath.Join(scratch, "work")

	if _, err := g.run(c, "", "init", "-q", work); err != nil {
		return pushResult{}, err
	}
	if _, err := g.run(c, work, "remote", "add", "origin", p.URL); err != nil {
		return pushResult{}, err
	}
	heads, err := g.run(c, work, "ls-remote", "--heads", "origin", "refs/heads/"+p.Branch)
	if err != nil {
		return pushResult{}, fmt.Errorf("reaching %s: %w", p.Destination, err)
	}
	hasBranch := strings.TrimSpace(heads) != ""
	if hasBranch {
		if _, err := g.run(c, work, "fetch", "-q", "--depth", "1", "origin", "refs/heads/"+p.Branch); err != nil {
			return pushResult{}, err
		}
		if _, err := g.run(c, work, "checkout", "-q", "-B", p.Branch, "FETCH_HEAD"); err != nil {
			return pushResult{}, err
		}
		if _, err := g.run(c, work, "rm", "-rq", "--ignore-unmatch", "--", "."); err != nil {
			return pushResult{}, err
		}
	} else if _, err := g.run(c, work, "symbolic-ref", "HEAD", "refs/heads/"+p.Branch); err != nil {
		return pushResult{}, err
	}

	files, rev, dirty, err := sourceFiles(c, p.Source)
	if err != nil {
		return pushResult{}, err
	}
	if err := copyFiles(p.Source, work, files); err != nil {
		return pushResult{}, err
	}
	for _, k := range p.Keep {
		if err := os.RemoveAll(filepath.Join(work, filepath.FromSlash(k))); err != nil {
			return pushResult{}, err
		}
		if hasBranch && g.exists(c, work, k) {
			if _, err := g.run(c, work, "checkout", "-q", "HEAD", "--", k); err != nil {
				return pushResult{}, err
			}
		}
	}
	if hasBranch && p.KeepImages {
		if err := keepPromotedImages(c, g, work); err != nil {
			return pushResult{}, err
		}
	}
	if _, err := g.run(c, work, "add", "-A"); err != nil {
		return pushResult{}, err
	}
	status, err := g.run(c, work, "status", "--porcelain")
	if err != nil {
		return pushResult{}, err
	}
	res := pushResult{}
	for _, l := range strings.Split(strings.TrimRight(status, "\n"), "\n") {
		if l != "" {
			res.Changes = append(res.Changes, l)
		}
	}
	res.Changed = len(res.Changes) > 0
	if p.DryRun || (!res.Changed && !(p.AllowEmpty && hasBranch)) {
		return res, nil
	}

	name, email := identity(c, p)
	msg := commitMessage(p, rev, dirty)
	if _, err := g.run(c, work, "-c", "user.name="+name, "-c", "user.email="+email, "commit", "-q", "--allow-empty", "-m", msg); err != nil {
		return pushResult{}, err
	}
	if _, err := g.run(c, work, "push", "-q", "origin", "HEAD:refs/heads/"+p.Branch); err != nil && !pushLanded(c, g, work, p.Branch) {
		return pushResult{}, fmt.Errorf("pushing to %s (someone pushed meanwhile? run it again; nothing is force-pushed): %w", p.Destination, err)
	}
	sha, err := g.run(c, work, "rev-parse", "--short", "HEAD")
	if err != nil {
		return pushResult{}, err
	}
	res.Commit = strings.TrimSpace(sha)
	return res, nil
}

// pushLanded reports whether the branch on the remote is the commit just made.
// Over HTTPS git can send one push twice (the first request is retried when
// its answer is lost or challenged): the first updates the branch, the second
// is refused with "cannot lock ref ... is at <our commit> but expected <the
// old one>", and git exits 1 although the push is there. A push that really
// lost a race leaves the branch at someone else's commit, and stays an error.
func pushLanded(c context.Context, g gitRunner, work, branch string) bool {
	head, err := g.run(c, work, "rev-parse", "HEAD")
	if err != nil {
		return false
	}
	remote, err := g.run(c, work, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return false
	}
	fields := strings.Fields(remote)
	return len(fields) > 0 && fields[0] == strings.TrimSpace(head)
}

// gitConfig is the private config every git command of the push includes.
// credential.helper= switches off the developer's own helpers (a keychain
// entry for the same host would be sent instead of, or ahead of, the bot).
func gitConfig(p pushPlan) []byte {
	var b bytes.Buffer
	auth := base64.StdEncoding.EncodeToString([]byte(p.Username + ":" + p.Password))
	b.WriteString("[http]\n")
	fmt.Fprintf(&b, "\textraHeader = Authorization: Basic %s\n", auth)
	if p.Insecure {
		b.WriteString("\tsslVerify = false\n")
	}
	if p.Resolve != "" {
		fmt.Fprintf(&b, "\tcurloptResolve = %s\n", p.Resolve)
	}
	b.WriteString("[credential]\n\thelper =\n")
	return b.Bytes()
}

type gitRunner struct {
	secret string
	config string
}

func (g gitRunner) run(c context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(c, "git", append([]string{"-c", "include.path=" + g.config}, args...)...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", verb(args), err, strings.TrimSpace(g.sanitize(out.String())))
	}
	return out.String(), nil
}

// verb is the git subcommand among args, skipping -c key=value options.
func verb(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" {
			i++
			continue
		}
		return args[i]
	}
	return ""
}

func (g gitRunner) exists(c context.Context, dir, p string) bool {
	_, err := g.run(c, dir, "cat-file", "-e", "HEAD:"+p)
	return err == nil
}

func (g gitRunner) sanitize(s string) string {
	if g.secret == "" {
		return s
	}
	return strings.ReplaceAll(s, g.secret, "***")
}

// gitEnv is the caller's environment without what would point git at another
// repository, and with prompts off: a failure stays a failure, not a hang.
func gitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_ASKPASS", "SSH_ASKPASS":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0")
}

// sourceFiles lists the folder's files, relative to it. In a git working copy
// these are the files git tracks or would track (its ignored files, such as
// target/ or node_modules/, stay behind); elsewhere every file but .git.
func sourceFiles(c context.Context, dir string) (files []string, rev string, dirty bool, err error) {
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(c, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = gitEnv()
		out, err := cmd.Output()
		return string(out), err
	}
	if _, gerr := git("rev-parse", "--show-toplevel"); gerr == nil {
		out, err := git("ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", ".")
		if err != nil {
			return nil, "", false, fmt.Errorf("listing the files of %s: %w", dir, err)
		}
		for _, f := range strings.Split(out, "\x00") {
			if f == "" {
				continue
			}
			// A tracked file deleted in the working copy, or a submodule, is not a file to copy.
			if st, err := os.Lstat(filepath.Join(dir, f)); err != nil || st.IsDir() {
				continue
			}
			files = append(files, filepath.ToSlash(f))
		}
		if r, err := git("rev-parse", "--short", "HEAD"); err == nil {
			rev = strings.TrimSpace(r)
		}
		if s, err := git("status", "--porcelain", "--", "."); err == nil {
			dirty = strings.TrimSpace(s) != ""
		}
	} else {
		err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
			return nil
		})
		if err != nil {
			return nil, "", false, err
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, "", false, fmt.Errorf("%s has no files to push", dir)
	}
	return files, rev, dirty, nil
}

// copyFiles copies the listed files, keeping symlinks as links and the
// executable bit.
func copyFiles(src, dst string, files []string) error {
	for _, f := range files {
		from := filepath.Join(src, filepath.FromSlash(f))
		to := filepath.Join(dst, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		st, err := os.Lstat(from)
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(from)
			if err != nil {
				return err
			}
			if err := os.Symlink(target, to); err != nil {
				return err
			}
			continue
		}
		if err := copyFile(from, to, st.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(from, to string, perm os.FileMode) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// keepPromotedImages puts back, in every environment overlay the branch
// already has, the `images:` block the branch has there: Kargo promotes by
// rewriting it, while the folder being pushed usually still says `latest`.
func keepPromotedImages(c context.Context, g gitRunner, work string) error {
	overlays, err := filepath.Glob(filepath.Join(work, "deploy", "envs", "*", "kustomization.yaml"))
	if err != nil {
		return err
	}
	for _, o := range overlays {
		rel, _ := filepath.Rel(work, o)
		rel = filepath.ToSlash(rel)
		if !g.exists(c, work, rel) {
			continue
		}
		before, err := g.run(c, work, "show", "HEAD:"+rel)
		if err != nil {
			return err
		}
		now, err := os.ReadFile(o)
		if err != nil {
			return err
		}
		merged := withImages(now, imagesBlock([]byte(before)))
		if !bytes.Equal(merged, now) {
			if err := os.WriteFile(o, merged, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

// imagesBlock is the top-level `images:` key of a kustomization and the lines
// under it: up to the next line that starts a top-level key.
func imagesBlock(doc []byte) []string {
	var block []string
	in := false
	for _, l := range strings.SplitAfter(string(doc), "\n") {
		switch {
		case strings.HasPrefix(l, "images:"):
			in = true
		case in && startsTopLevelKey(l):
			return block
		}
		if in && l != "" {
			block = append(block, l)
		}
	}
	return block
}

// withImages replaces doc's top-level `images:` block with block. A document
// without one, or an empty block, leaves doc as it is.
func withImages(doc []byte, block []string) []byte {
	if len(block) == 0 {
		return doc
	}
	if !strings.HasSuffix(block[len(block)-1], "\n") {
		block[len(block)-1] += "\n"
	}
	var out strings.Builder
	skipping, replaced := false, false
	for _, l := range strings.SplitAfter(string(doc), "\n") {
		switch {
		case !replaced && strings.HasPrefix(l, "images:"):
			for _, b := range block {
				out.WriteString(b)
			}
			skipping, replaced = true, true
			continue
		case skipping && startsTopLevelKey(l):
			skipping = false
		}
		if !skipping {
			out.WriteString(l)
		}
	}
	if !replaced {
		return doc
	}
	return []byte(out.String())
}

// startsTopLevelKey: not indented, not a list item, not a comment, not blank.
func startsTopLevelKey(l string) bool {
	if l == "" || l == "\n" {
		return false
	}
	switch l[0] {
	case ' ', '\t', '-', '#', '\n', '\r':
		return false
	}
	return true
}

func commitMessage(p pushPlan, rev string, dirty bool) string {
	msg := p.Message
	if msg == "" {
		msg = "Publish " + filepath.Base(p.Source)
		if rev != "" {
			msg += " at " + rev
			if dirty {
				msg += " with uncommitted changes"
			}
		}
	}
	if p.SkipCI && !strings.Contains(msg, "[skip ci]") {
		msg += " [skip ci]"
	}
	return msg
}

// identity is the author the commit carries: the caller's git identity when
// there is one (the push is the bot's, the change is theirs), else the bot.
func identity(c context.Context, p pushPlan) (string, string) {
	get := func(key string) string {
		cmd := exec.CommandContext(c, "git", "-C", p.Source, "config", "--get", key)
		cmd.Env = gitEnv()
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	name, email := get("user.name"), get("user.email")
	if name == "" || email == "" {
		host := "adhar.local"
		if u, err := url.Parse(p.URL); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		}
		return p.Username, p.Username + "@noreply." + host
	}
	return name, email
}
