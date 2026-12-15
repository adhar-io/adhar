package provider

// Highly available control planes for compute mode: N (odd) kubeadm control
// planes with STACKED etcd — each control plane runs an etcd member beside its
// API server — behind one API load balancer that forwards TCP 6443 to them.
//
//	                 ┌──────────────────────────────┐
//	kubectl, kubelets│ API load balancer  <lb>:6443 │ (TCP passthrough,
//	workers, Cilium →│                              │  health check :6443)
//	                 └──────┬─────────┬─────────┬───┘
//	                     cp-0      cp-1      cp-2      apiserver + etcd member
//	                        └── etcd 2379-2380 ──┘     (private network)
//
// The load balancer address is the cluster's controlPlaneEndpoint: it is in the
// API server certificate, in every kubeconfig kubeadm writes (admin.conf,
// kubelet.conf on every node) and in the one the CLI saves, so losing any one
// control plane loses nothing a client can see. A single-control-plane cluster
// is built exactly as before — its endpoint is the machine's own public IP and
// none of this file runs for it.
//
// Each cloud provider creates the load balancer and hands this file its
// address plus a callback that adds a control plane to it
// (HAControlPlaneBootstrap.AddBackend). The ordering here is the part every
// cloud shares:
//
//  1. the FIRST control plane goes behind the load balancer before `kubeadm
//     init`, because init's own post-start phases reach the API through the
//     endpoint (admin.conf names it); InitConfiguration.timeouts gives the load
//     balancer ten minutes to notice the API server is healthy, not kubeadm's
//     default one;
//  2. every other control plane joins THROUGH the load balancer and is added to
//     it only AFTER it serves. A GCP passthrough load balancer routes a backend's
//     own traffic to the load balancer address back to itself (the guest agent
//     installs a local route for every forwarding rule targeting the machine),
//     so a joining machine that is already a backend would be talking to its own
//     not-yet-started API server;
//  3. the certificates the joining machines need come from the kubeadm-certs
//     Secret, which kubeadm deletes after two hours — so a fresh key is uploaded
//     right before each join, and a control plane added days later joins exactly
//     like one added during the create;
//  4. every control plane is advertised on its PRIVATE address: etcd peers talk
//     on 2379-2380 over the private network, which is the only network the
//     firewalls open between members.

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"net"
	"path"
	"regexp"
	"strings"
	"time"

	"adhar-io/adhar/platform/types"

	"golang.org/x/crypto/ssh"
)

// sshRun is SSHRun, behind a variable so the orchestration in this file (and
// the kubeadm helpers it calls) can be exercised without a machine.
var sshRun = SSHRun

// waitForNodePrep is WaitForNodePrep, behind a variable for the same reason.
var waitForNodePrep = WaitForNodePrep

const (
	// APIServerPort is the port every kubeadm API server — and the API load
	// balancer in front of a highly available control plane — serves on.
	APIServerPort = 6443

	// DefaultHAControlPlanes is what "highly available" means for a compute-mode
	// control plane: three stacked-etcd members, which survive the loss of one.
	DefaultHAControlPlanes = 3

	// MaxControlPlanes bounds the etcd membership. Every write is acknowledged
	// by a majority, so each member beyond seven makes every write slower while
	// it tolerates one more failure than a cluster that size never sees.
	MaxControlPlanes = 7

	// haKubernetesAPICallTimeout is how long `kubeadm init` keeps retrying the
	// API through the endpoint. kubeadm's default is one minute, and a cloud load
	// balancer marks a new backend healthy only after several consecutive health
	// checks — an AWS NLB target typically takes longer than that to register.
	haKubernetesAPICallTimeout = "10m0s"
)

// ControlPlaneCount is how many control-plane machines a cluster spec asks for:
// spec.ControlPlane.Replicas, at least one, and DefaultHAControlPlanes when the
// spec asks for high availability without saying how many.
func ControlPlaneCount(spec *types.ClusterSpec) int {
	if spec == nil {
		return 1
	}
	n := spec.ControlPlane.Replicas
	if spec.ControlPlane.HighAvailability && n <= 1 {
		return DefaultHAControlPlanes
	}
	if n < 1 {
		return 1
	}
	return n
}

// IsHAControlPlane reports whether a spec asks for more than one control plane.
func IsHAControlPlane(spec *types.ClusterSpec) bool {
	return ControlPlaneCount(spec) > 1
}

// ValidateControlPlaneCount refuses a control-plane count etcd cannot use well:
// none, an EVEN number, or more than MaxControlPlanes.
//
// An even count is refused rather than rounded: etcd needs a majority of its
// members to agree, so four members tolerate one failure — exactly what three
// do — while adding one more member every write must wait for; and two members
// tolerate NONE, so a two-control-plane cluster is strictly less available than
// a one-control-plane cluster (either machine failing stops every write).
func ValidateControlPlaneCount(n int) error {
	switch {
	case n < 1:
		return fmt.Errorf("a cluster needs at least one control plane (asked for %d)", n)
	case n%2 == 0:
		return fmt.Errorf("%d control planes is an even etcd membership: it needs %d members to agree and so tolerates "+
			"%d failure(s), no more than %d control planes would, while adding a member every write must wait for; use %d or %d",
			n, n/2+1, (n-1)/2, n-1, n-1, n+1)
	case n > MaxControlPlanes:
		return fmt.Errorf("%d control planes is more etcd members than is useful (at most %d): every write waits for a majority",
			n, MaxControlPlanes)
	}
	return nil
}

// ValidateControlPlaneRemoval refuses to take `remove` control planes out of a
// cluster of `current` in one operation when that could cost etcd its quorum.
//
// A departing member is removed from etcd before its machine is deleted
// (RetireControlPlane), but a removal can fail half-way — the machine is
// deleted by the cloud, the reset never runs — and the cluster must survive
// that. So one operation may remove at most as many members as the cluster
// tolerates losing, (current-1)/2, and must leave an odd, valid count: 5 → 3 is
// allowed, 3 → 1 is not (it removes two members from a cluster that tolerates
// one failure), and nothing removes the last control plane.
func ValidateControlPlaneRemoval(current, remove int) error {
	if remove <= 0 {
		return nil
	}
	remaining := current - remove
	// (Removing every member is covered too: nobody tolerates losing all.)
	if tolerance := (current - 1) / 2; remove > tolerance {
		return fmt.Errorf("removing %d of %d control planes at once could break etcd quorum: %d of %d members must "+
			"answer, so at most %d can be removed in one operation", remove, current, current/2+1, current, tolerance)
	}
	return ValidateControlPlaneCount(remaining)
}

// ValidateControlPlaneChange checks moving a cluster from `current` control
// planes (0 for a cluster not built yet) to `desired`.
//
// Growing a SINGLE control plane into several is refused: that cluster's
// endpoint is its one machine's own address, and every kubeconfig and the API
// server certificate name it, so it cannot move behind a load balancer in place.
// A cluster built highly available (even if a create stopped after its first
// control plane) is detected by its endpoint instead — see
// HAControlPlaneBootstrap.
func ValidateControlPlaneChange(current, desired int) error {
	if err := ValidateControlPlaneCount(desired); err != nil {
		return err
	}
	if desired < current {
		return ValidateControlPlaneRemoval(current, current-desired)
	}
	return nil
}

// APIEndpoint is the controlPlaneEndpoint for an API load balancer address:
// host:6443.
func APIEndpoint(host string) string {
	return net.JoinHostPort(host, fmt.Sprint(APIServerPort))
}

// APIEndpointURL is the https URL of an API load balancer address, what a
// kubeconfig and types.Cluster.Endpoint carry.
func APIEndpointURL(host string) string {
	return "https://" + APIEndpoint(host)
}

// ControlPlaneMachine is one control-plane machine of a highly available
// control plane.
type ControlPlaneMachine struct {
	// Name identifies the machine in logs and errors (the instance name).
	Name string
	// PublicIP is where the CLI reaches it over SSH.
	PublicIP string
	// PrivateIP is the address it advertises: its API server's and its etcd
	// member's. Empty means kubeadm's own choice (the default route).
	PrivateIP string
	// NodeName is kubeadm's --node-name (the name the kubelet registers under);
	// empty lets kubeadm take the machine's hostname.
	NodeName string
}

// node is the name a machine's node registers under, for JoinedNodes lookups.
func (m ControlPlaneMachine) node() string {
	if m.NodeName != "" {
		return m.NodeName
	}
	return m.Name
}

// HAControlPlaneBootstrap is everything BootstrapHAControlPlane needs.
type HAControlPlaneBootstrap struct {
	// Endpoint is the API load balancer's address (an IP or a DNS name, no
	// port). It becomes controlPlaneEndpoint <Endpoint>:6443.
	Endpoint string
	// Machines are the control planes; Machines[0] runs `kubeadm init`.
	Machines []ControlPlaneMachine
	// PodCIDR for `kubeadm init` ("" = KubeadmPodCIDR).
	PodCIDR string
	// APIServerExtraArgs are applied to EVERY control plane's API server.
	APIServerExtraArgs map[string]string
	// ExtraSANs are added to the API server certificate beside the endpoint
	// and each machine's addresses (a DNS name pointing at the load balancer).
	ExtraSANs []string
	// PrepTimeout bounds the wait for each machine's node preparation
	// (default 15 minutes).
	PrepTimeout time.Duration
	// Prepare runs on every machine once node prep finished and before kubeadm
	// touches it: the provider's kubelet flags (EnableExternalCloudProvider).
	Prepare func(ControlPlaneMachine) error
	// AddBackend puts a control plane behind the API load balancer. It is
	// called for Machines[0] BEFORE `kubeadm init` and for every other machine
	// only AFTER it joined (see the file comment). It must be idempotent: a
	// re-run calls it again for every machine.
	AddBackend func(context.Context, ControlPlaneMachine) error
}

// BootstrapHAControlPlane builds (or, on a re-run, finishes) a highly
// available control plane and returns the `kubeadm join` command a WORKER runs:
// it names the load balancer, so every worker reaches the API through it.
//
// Idempotent: an initialised first control plane is not initialised again, a
// machine already in the cluster is not joined again. A cluster whose first
// control plane was initialised with a DIFFERENT endpoint — a single control
// plane built on its own address — is refused, because it cannot be turned
// into this one in place (ValidateControlPlaneChange).
func BootstrapHAControlPlane(ctx context.Context, signer ssh.Signer, user string, b HAControlPlaneBootstrap) (string, error) {
	if err := ValidateControlPlaneCount(len(b.Machines)); err != nil {
		return "", err
	}
	if strings.TrimSpace(b.Endpoint) == "" {
		return "", fmt.Errorf("a highly available control plane needs an API load balancer address, and none was given")
	}
	if b.AddBackend == nil {
		return "", fmt.Errorf("a highly available control plane needs a way to add control planes to its load balancer")
	}
	timeout := b.PrepTimeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	podCIDR := b.PodCIDR
	if podCIDR == "" {
		podCIDR = KubeadmPodCIDR
	}

	for _, m := range b.Machines {
		if err := waitForNodePrep(ctx, signer, user, m.PublicIP, timeout); err != nil {
			return "", fmt.Errorf("control plane %s not ready: %w", m.Name, err)
		}
		if b.Prepare != nil {
			if err := b.Prepare(m); err != nil {
				return "", fmt.Errorf("control plane %s: %w", m.Name, err)
			}
		}
	}

	first := b.Machines[0]
	endpoint := APIEndpoint(b.Endpoint)
	if err := checkInitialisedEndpoint(signer, user, first, endpoint); err != nil {
		return "", err
	}
	if err := b.AddBackend(ctx, first); err != nil {
		return "", fmt.Errorf("adding control plane %s to the API load balancer: %w", first.Name, err)
	}
	sans := haCertSANs(b.Endpoint, b.Machines, b.ExtraSANs)
	initCmd := kubeadmHAInitCommand(endpoint, first.PrivateIP, podCIDR, first.NodeName, sans, b.APIServerExtraArgs)
	if out, err := sshRun(signer, user, first.PublicIP, initCmd, 20*time.Minute); err != nil {
		return "", fmt.Errorf("kubeadm init on %s failed: %w (output: %s)", first.Name, err, LastLines(out, 15))
	}
	if err := configureControlPlaneNode(signer, user, first.PublicIP, b.APIServerExtraArgs); err != nil {
		return "", fmt.Errorf("control plane %s: %w", first.Name, err)
	}

	joined := KubeadmJoinedNodes(signer, user, first.PublicIP)
	for _, m := range b.Machines[1:] {
		if joined.Has(m.node(), m.PublicIP, m.PrivateIP) {
			log.Printf("Control plane %s is already part of the cluster; skipping its join", m.Name)
		} else {
			if err := joinControlPlane(signer, user, first, m); err != nil {
				return "", err
			}
			if err := configureControlPlaneNode(signer, user, m.PublicIP, b.APIServerExtraArgs); err != nil {
				return "", fmt.Errorf("control plane %s: %w", m.Name, err)
			}
		}
		if err := b.AddBackend(ctx, m); err != nil {
			return "", fmt.Errorf("adding control plane %s to the API load balancer: %w", m.Name, err)
		}
	}

	return JoinCommand(signer, user, first.PublicIP)
}

// JoinAdditionalControlPlane joins one more control plane to a running highly
// available cluster through `existing` (any control plane already in it) and
// then adds it to the API load balancer. It is how a control plane is added
// after the create — the certificate key is minted on the spot, so the two-hour
// expiry of the create's key does not matter.
func JoinAdditionalControlPlane(ctx context.Context, signer ssh.Signer, user string, existing, m ControlPlaneMachine,
	apiServerExtraArgs map[string]string, addBackend func(context.Context, ControlPlaneMachine) error) error {
	joined := KubeadmJoinedNodes(signer, user, existing.PublicIP)
	if !joined.Has(m.node(), m.PublicIP, m.PrivateIP) {
		if err := joinControlPlane(signer, user, existing, m); err != nil {
			return err
		}
		if err := configureControlPlaneNode(signer, user, m.PublicIP, apiServerExtraArgs); err != nil {
			return fmt.Errorf("control plane %s: %w", m.Name, err)
		}
	}
	if addBackend == nil {
		return nil
	}
	return addBackend(ctx, m)
}

// joinControlPlane uploads a fresh certificate key on `via` and joins m as a
// control plane through the endpoint the join command names.
func joinControlPlane(signer ssh.Signer, user string, via, m ControlPlaneMachine) error {
	key, err := UploadControlPlaneCerts(signer, user, via.PublicIP)
	if err != nil {
		return err
	}
	join, err := JoinCommand(signer, user, via.PublicIP)
	if err != nil {
		return err
	}
	cmd := kubeadmControlPlaneJoinCommand(join, key, m.PrivateIP, m.NodeName)
	if out, err := sshRun(signer, user, m.PublicIP, cmd, 20*time.Minute); err != nil {
		return fmt.Errorf("kubeadm join --control-plane on %s failed: %w (output: %s)", m.Name, err, LastLines(out, 15))
	}
	log.Printf("Control plane %s joined the cluster", m.Name)
	return nil
}

// configureControlPlaneNode applies, on one control plane, what kubeadm does
// not carry in the cluster's configuration and KubeadmInitMaster applies to the
// single control plane after init: parallel image pulls, the API server's
// kubelet address preference and extra flags, and the controller manager's and
// scheduler's lease timings. Each step is idempotent.
func configureControlPlaneNode(signer ssh.Signer, user, ip string, apiServerExtraArgs map[string]string) error {
	if err := TuneImagePulls(signer, user, ip); err != nil {
		log.Printf("Warning: %v", err)
	}
	if out, err := sshRun(signer, user, ip, apiServerAddressPreferenceFix, 2*time.Minute); err != nil {
		return fmt.Errorf("failed to set apiserver kubelet address preference: %w (output: %s)", err, LastLines(out, 5))
	}
	if err := ApplyAPIServerExtraArgs(signer, user, ip, apiServerExtraArgs); err != nil {
		return err
	}
	return ApplyControlPlaneLeaseArgs(signer, user, ip)
}

// haCertSANs are the API server certificate's extra names: the endpoint first,
// then every control plane's public and private address, then the caller's
// own — each once.
func haCertSANs(endpoint string, machines []ControlPlaneMachine, extra []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	add(endpoint)
	for _, m := range machines {
		add(m.PublicIP)
		add(m.PrivateIP)
	}
	for _, s := range extra {
		add(s)
	}
	return out
}

// kubeadmHAInitCommand is the idempotent `kubeadm init` of a highly available
// control plane's FIRST member. It always runs from a configuration file —
// InitConfiguration.timeouts and localAPIEndpoint have no flag form that
// combines with the rest — with --upload-certs, the one flag kubeadm accepts
// beside --config, so the other members can fetch the cluster's certificates.
// The authentication config is chosen ON THE NODE by the file's presence, as in
// kubeadmInitCommand.
func kubeadmHAInitCommand(endpoint, advertiseIP, podCIDR, nodeName string, sans []string, apiServerExtraArgs map[string]string) string {
	write := func(withAuthn bool) string {
		cfg := base64.StdEncoding.EncodeToString([]byte(kubeadmHAInitConfigYAML(endpoint, advertiseIP, podCIDR, nodeName, sans, withAuthn)))
		return fmt.Sprintf("mkdir -p %[1]s && echo %[2]s | base64 -d >%[3]s && kubeadm init --config=%[3]s --upload-certs",
			path.Dir(kubeadmInitConfigPath), cfg, kubeadmInitConfigPath)
	}
	if apiServerArgsRuleOutAuthnConfig(apiServerExtraArgs) {
		return "if [ -f /etc/kubernetes/admin.conf ]; then :; else " + write(false) + "; fi"
	}
	return fmt.Sprintf("if [ -f /etc/kubernetes/admin.conf ]; then :; elif [ -s %s ]; then %s; else %s; fi",
		apiServerAuthnFile, write(true), write(false))
}

// kubeadmHAInitConfigYAML is kubeadmInitConfigYAML for a highly available
// control plane: the endpoint is the load balancer, the member advertises its
// private address, and kubeadm waits haKubernetesAPICallTimeout for the API
// through the endpoint.
func kubeadmHAInitConfigYAML(endpoint, advertiseIP, podCIDR, nodeName string, sans []string, withAuthn bool) string {
	var b strings.Builder
	b.WriteString("# Written by adhar (platform/providers/kubeadm_ha.go) for `kubeadm init --config --upload-certs`:\n")
	b.WriteString("# the first member of a highly available control plane.\n")
	b.WriteString("apiVersion: kubeadm.k8s.io/v1beta4\n")
	b.WriteString("kind: InitConfiguration\n")
	b.WriteString("skipPhases:\n")
	b.WriteString("  - addon/kube-proxy\n")
	if advertiseIP != "" {
		fmt.Fprintf(&b, "localAPIEndpoint:\n  advertiseAddress: %q\n  bindPort: %d\n", advertiseIP, APIServerPort)
	}
	if nodeName != "" {
		fmt.Fprintf(&b, "nodeRegistration:\n  name: %q\n", nodeName)
	}
	fmt.Fprintf(&b, "timeouts:\n  kubernetesAPICall: %s\n", haKubernetesAPICallTimeout)
	b.WriteString("---\n")
	b.WriteString("apiVersion: kubeadm.k8s.io/v1beta4\n")
	b.WriteString("kind: ClusterConfiguration\n")
	fmt.Fprintf(&b, "controlPlaneEndpoint: %q\n", endpoint)
	fmt.Fprintf(&b, "networking:\n  podSubnet: %q\n", podCIDR)
	b.WriteString("apiServer:\n")
	b.WriteString("  certSANs:\n")
	for _, san := range sans {
		fmt.Fprintf(&b, "    - %q\n", san)
	}
	if withAuthn {
		b.WriteString("  extraArgs:\n")
		b.WriteString("    - name: authentication-config\n")
		fmt.Fprintf(&b, "      value: %s\n", apiServerAuthnFile)
		b.WriteString("  extraVolumes:\n")
		b.WriteString("    - name: adhar-authn\n")
		fmt.Fprintf(&b, "      hostPath: %s\n", apiServerAuthnDir)
		fmt.Fprintf(&b, "      mountPath: %s\n", apiServerAuthnDir)
		b.WriteString("      readOnly: true\n")
		b.WriteString("      pathType: DirectoryOrCreate\n")
	}
	return b.String()
}

// kubeadmControlPlaneJoinCommand turns a worker join command into the
// idempotent join of another control plane: --control-plane with the uploaded
// certificate key, advertised on its private address (its etcd member's peer
// address), under its node name.
func kubeadmControlPlaneJoinCommand(join, certKey, advertiseIP, nodeName string) string {
	cmd := strings.TrimSpace(join) + " --control-plane --certificate-key=" + certKey
	if advertiseIP != "" {
		cmd += " --apiserver-advertise-address=" + advertiseIP
	}
	if nodeName != "" && !strings.Contains(join, "--node-name") {
		cmd += " --node-name=" + nodeName
	}
	return "test -f /etc/kubernetes/admin.conf || " + cmd
}

// uploadCertsCommand re-uploads the control-plane certificates into the
// kubeadm-certs Secret, encrypted with a NEW key it prints on its last line.
// It reads the cluster's own ClusterConfiguration, so it needs no config file.
const uploadCertsCommand = "kubeadm init phase upload-certs --upload-certs"

var certificateKeyLine = regexp.MustCompile(`^[0-9a-f]{64}$`)

// UploadControlPlaneCerts uploads the control-plane certificates on a control
// plane and returns the certificate key a joining control plane needs. The key
// and the Secret it decrypts expire after two hours, which is why it is minted
// right before every join rather than kept from `kubeadm init`.
func UploadControlPlaneCerts(signer ssh.Signer, user, controlPlaneIP string) (string, error) {
	out, err := sshRun(signer, user, controlPlaneIP, uploadCertsCommand, 5*time.Minute)
	if err != nil {
		return "", fmt.Errorf("uploading the control-plane certificates on %s: %w (output: %s)", controlPlaneIP, err, LastLines(out, 5))
	}
	return parseCertificateKey(out)
}

// parseCertificateKey finds the certificate key `kubeadm init phase
// upload-certs` printed: the last line that is 64 hex digits.
func parseCertificateKey(out string) (string, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); certificateKeyLine.MatchString(l) {
			return l, nil
		}
	}
	return "", fmt.Errorf("kubeadm printed no certificate key (output: %s)", LastLines(out, 5))
}

// clusterEndpointCommand prints the controlPlaneEndpoint an initialised
// control plane was built with, or nothing on a machine not initialised yet.
const clusterEndpointCommand = `if [ -f /etc/kubernetes/admin.conf ]; then kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system get configmap kubeadm-config -o jsonpath='{.data.ClusterConfiguration}' | sed -n 's/^controlPlaneEndpoint: *//p'; fi`

// InitialisedControlPlaneEndpoint reads, from a control-plane machine, the
// controlPlaneEndpoint it was initialised with — "" when kubeadm has not
// initialised it. A provider uses it to tell an interrupted highly available
// create (a first control plane that never ran `kubeadm init`) from a cluster
// built with a single control plane (initialised on its own address) BEFORE it
// creates anything for the second.
func InitialisedControlPlaneEndpoint(signer ssh.Signer, user, ip string) (string, error) {
	out, err := sshRun(signer, user, ip, clusterEndpointCommand, 2*time.Minute)
	if err != nil {
		return "", fmt.Errorf("reading the control-plane endpoint of %s: %w (output: %s)", ip, err, LastLines(out, 5))
	}
	return strings.Trim(strings.TrimSpace(out), `"'`), nil
}

// checkInitialisedEndpoint refuses to continue when the first control plane is
// ALREADY initialised with an endpoint other than the load balancer — a
// cluster built with a single control plane, whose certificates and
// kubeconfigs name its own address. An uninitialised machine, or one built
// with this endpoint (a re-run of an interrupted create), passes.
func checkInitialisedEndpoint(signer ssh.Signer, user string, first ControlPlaneMachine, endpoint string) error {
	got, err := InitialisedControlPlaneEndpoint(signer, user, first.PublicIP)
	if err != nil {
		return fmt.Errorf("control plane %s: %w", first.Name, err)
	}
	if got == "" || got == endpoint {
		return nil
	}
	return fmt.Errorf("control plane %s was initialised with endpoint %s, not the API load balancer %s: a cluster built with "+
		"a single control plane names its own address in its certificates and every kubeconfig, so it cannot become highly "+
		"available in place — keep controlPlaneReplicas at 1 for this cluster, or build a new one", first.Name, got, endpoint)
}

// selfNodeNameShell prints, on a control plane, the name of its own node: the
// node one of whose addresses is one of this machine's. kubectl runs with the
// machine's admin.conf, which every control plane has. The case pattern carries
// its optional leading parenthesis: it is embedded in $(…), and a bare `pat)`
// there closes the substitution early in some shells.
const selfNodeNameShell = `IPS=" $(hostname -I) "; kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes -o jsonpath='{range .items[*]}{.metadata.name}{range .status.addresses[*]} {.address}{end}{"\n"}{end}' | while read -r n rest; do for a in $rest; do case "$IPS" in (*" $a "*) echo "$n"; exit 0;; esac; done; done`

// controlPlaneDrainCommand drains the machine's own node through its own
// admin.conf. Best effort, like RetireWorker's drain: a control plane holds
// only DaemonSet and static pods plus the odd toleration, and an upgrade must
// not stop on a PodDisruptionBudget that cannot be satisfied.
func controlPlaneDrainCommand() string {
	return `NODE="$(` + selfNodeNameShell + `)"; [ -z "$NODE" ] || kubectl --kubeconfig /etc/kubernetes/admin.conf drain "$NODE" --ignore-daemonsets --delete-emptydir-data --timeout=5m || true`
}

// controlPlaneUncordonCommand lifts the drain's cordon.
func controlPlaneUncordonCommand() string {
	return `NODE="$(` + selfNodeNameShell + `)"; [ -z "$NODE" ] || kubectl --kubeconfig /etc/kubernetes/admin.conf uncordon "$NODE"`
}

// etcdMemberRemoveCommand, run on a SURVIVING control plane, removes the etcd
// member named after a departing node if it is still listed (kubeadm names
// each stacked member after its node). The reset on the departing machine
// normally removed it already; this covers a machine that could not be reached.
func etcdMemberRemoveCommand(departingNode string) string {
	return `ME="$(` + selfNodeNameShell + `)"; ` +
		`E="kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system exec etcd-$ME -- etcdctl --endpoints=https://127.0.0.1:2379 ` +
		`--cacert=/etc/kubernetes/pki/etcd/ca.crt --cert=/etc/kubernetes/pki/etcd/server.crt --key=/etc/kubernetes/pki/etcd/server.key"; ` +
		`ID="$($E member list | awk -F', ' -v n=` + shellQuote(departingNode) + ` '$3==n {print $1}')"; ` +
		`[ -z "$ID" ] || $E member remove "$ID"`
}

// RetireControlPlane takes one control plane out of a highly available
// cluster without costing etcd its quorum: its node is drained through a
// SURVIVING control plane, `kubeadm reset` on the departing machine removes its
// own etcd member (its remove-etcd-member phase), any member still listed under
// its node name is removed through the survivor, and the Node object is
// deleted. Only then may the caller remove it from the load balancer and delete
// the machine. The caller checks ValidateControlPlaneRemoval first.
func RetireControlPlane(signer ssh.Signer, user, survivorIP, departingIP, departingNode string) error {
	if survivorIP == "" || survivorIP == departingIP {
		return fmt.Errorf("retiring control plane %s needs another control plane to act through", departingNode)
	}
	drain := fmt.Sprintf("kubectl --kubeconfig /etc/kubernetes/admin.conf drain %s --ignore-daemonsets --delete-emptydir-data --timeout=5m || true",
		shellQuote(departingNode))
	if out, err := sshRun(signer, user, survivorIP, drain, 10*time.Minute); err != nil {
		return fmt.Errorf("draining control plane %s: %w (%s)", departingNode, err, LastLines(out, 5))
	}
	if departingIP != "" {
		if out, err := sshRun(signer, user, departingIP, KubeadmResetCommand(), 10*time.Minute); err != nil {
			// Not fatal: an unreachable machine's member is removed below.
			log.Printf("Warning: kubeadm reset on control plane %s failed: %v (%s)", departingNode, err, LastLines(out, 5))
		}
	}
	if out, err := sshRun(signer, user, survivorIP, etcdMemberRemoveCommand(departingNode), 5*time.Minute); err != nil {
		return fmt.Errorf("removing the etcd member of %s: %w (%s)", departingNode, err, LastLines(out, 5))
	}
	del := "kubectl --kubeconfig /etc/kubernetes/admin.conf delete node " + shellQuote(departingNode) + " --ignore-not-found"
	if out, err := sshRun(signer, user, survivorIP, del, 2*time.Minute); err != nil {
		return fmt.Errorf("deleting node %s: %w (%s)", departingNode, err, LastLines(out, 5))
	}
	return nil
}
