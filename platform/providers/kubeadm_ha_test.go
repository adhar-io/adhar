package provider

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/types"

	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
)

func TestControlPlaneCount(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec *types.ClusterSpec
		want int
	}{
		{"nil spec", nil, 1},
		{"unset", &types.ClusterSpec{}, 1},
		{"one", &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1}}, 1},
		{"HA without a count", &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{HighAvailability: true}}, 3},
		{"HA with one is still HA", &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1, HighAvailability: true}}, 3},
		{"explicit five", &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 5, HighAvailability: true}}, 5},
		{"negative", &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: -2}}, 1},
	} {
		if got := ControlPlaneCount(tc.spec); got != tc.want {
			t.Errorf("%s: %d control planes, want %d", tc.name, got, tc.want)
		}
	}
	if IsHAControlPlane(&types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1}}) {
		t.Error("one control plane reads as HA")
	}
	if !IsHAControlPlane(&types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 3}}) {
		t.Error("three control planes do not read as HA")
	}
}

func TestValidateControlPlaneCountRefusesEvenAndOversizedMemberships(t *testing.T) {
	for n, ok := range map[int]bool{-1: false, 0: false, 1: true, 2: false, 3: true, 4: false, 5: true, 6: false, 7: true, 8: false, 9: false} {
		err := ValidateControlPlaneCount(n)
		if ok && err != nil {
			t.Errorf("%d control planes refused: %v", n, err)
		}
		if !ok && err == nil {
			t.Errorf("%d control planes accepted", n)
		}
	}
	if err := ValidateControlPlaneCount(2); err == nil || !strings.Contains(err.Error(), "use 1 or 3") {
		t.Errorf("an even count must name the odd counts around it: %v", err)
	}
}

func TestValidateControlPlaneRemovalKeepsQuorum(t *testing.T) {
	for _, tc := range []struct {
		current, remove int
		ok              bool
	}{
		{3, 0, true},
		{5, 2, true},  // 5 tolerates two failures
		{7, 2, true},  // 7 → 5
		{7, 4, false}, // 7 tolerates three
		{3, 2, false}, // 3 tolerates one: 3 → 1 in one go is refused
		{3, 1, false}, // leaves an even two
		{5, 1, false}, // leaves an even four
		{1, 1, false}, // the last one
		{3, 3, false},
	} {
		err := ValidateControlPlaneRemoval(tc.current, tc.remove)
		if tc.ok != (err == nil) {
			t.Errorf("remove %d of %d: err=%v, want ok=%v", tc.remove, tc.current, err, tc.ok)
		}
	}
	if err := ValidateControlPlaneRemoval(3, 2); err == nil || !strings.Contains(err.Error(), "quorum") {
		t.Errorf("a quorum-breaking removal must say so: %v", err)
	}
}

func TestValidateControlPlaneChange(t *testing.T) {
	for _, tc := range []struct {
		current, desired int
		ok               bool
	}{
		{0, 1, true}, {0, 3, true}, {0, 2, false}, {3, 5, true}, {5, 3, true}, {3, 1, false}, {3, 4, false}, {1, 1, true},
	} {
		if err := ValidateControlPlaneChange(tc.current, tc.desired); tc.ok != (err == nil) {
			t.Errorf("%d → %d: err=%v, want ok=%v", tc.current, tc.desired, err, tc.ok)
		}
	}
}

func TestAPIEndpoint(t *testing.T) {
	if got := APIEndpoint("203.0.113.7"); got != "203.0.113.7:6443" {
		t.Errorf("APIEndpoint = %s", got)
	}
	if got := APIEndpointURL("api.example.com"); got != "https://api.example.com:6443" {
		t.Errorf("APIEndpointURL = %s", got)
	}
}

func TestHAInitConfigNamesTheLoadBalancerAndAdvertisesThePrivateAddress(t *testing.T) {
	sans := haCertSANs("203.0.113.7", []ControlPlaneMachine{
		{PublicIP: "198.51.100.1", PrivateIP: "10.0.0.1"},
		{PublicIP: "198.51.100.2", PrivateIP: "10.0.0.2"},
	}, []string{"api.example.com", "10.0.0.1"})
	if strings.Join(sans, ",") != "203.0.113.7,198.51.100.1,10.0.0.1,198.51.100.2,10.0.0.2,api.example.com" {
		t.Fatalf("SANs = %v: the endpoint first, every address once", sans)
	}
	docs := kubeadmConfig(t, kubeadmHAInitConfigYAML("203.0.113.7:6443", "10.0.0.1", "10.244.0.0/16", "c-cp-0", sans, true))
	init, cluster := docs["InitConfiguration"], docs["ClusterConfiguration"]
	if cluster["controlPlaneEndpoint"] != "203.0.113.7:6443" {
		t.Errorf("controlPlaneEndpoint = %v, want the load balancer", cluster["controlPlaneEndpoint"])
	}
	local, _ := init["localAPIEndpoint"].(map[string]any)
	if local["advertiseAddress"] != "10.0.0.1" || fmt.Sprint(local["bindPort"]) != "6443" {
		t.Errorf("localAPIEndpoint = %v, want the private address on 6443 (etcd peers use it)", local)
	}
	timeouts, _ := init["timeouts"].(map[string]any)
	if timeouts["kubernetesAPICall"] != haKubernetesAPICallTimeout {
		t.Errorf("timeouts = %v: kubeadm must wait for the load balancer longer than its one-minute default", timeouts)
	}
	if stringOf(init["skipPhases"]) != "[addon/kube-proxy]" {
		t.Errorf("skipPhases = %v", init["skipPhases"])
	}
	if nr, _ := init["nodeRegistration"].(map[string]any); nr["name"] != "c-cp-0" {
		t.Errorf("nodeRegistration = %v", nr)
	}
	apiServer, _ := cluster["apiServer"].(map[string]any)
	if got := stringOf(apiServer["certSANs"]); got != "["+strings.Join(sans, " ")+"]" {
		t.Errorf("certSANs = %s", got)
	}
	if apiServer["extraArgs"] == nil || apiServer["extraVolumes"] == nil {
		t.Error("the authentication config is missing from the config that carries it")
	}

	plain := kubeadmConfig(t, kubeadmHAInitConfigYAML("lb:6443", "", KubeadmPodCIDR, "", []string{"lb"}, false))
	if _, ok := plain["ClusterConfiguration"]["apiServer"].(map[string]any)["extraArgs"]; ok {
		t.Error("the plain config carries the authentication config")
	}
	if _, ok := plain["InitConfiguration"]["localAPIEndpoint"]; ok {
		t.Error("localAPIEndpoint set without an address")
	}
}

func TestHAInitCommandAlwaysUsesTheConfigAndUploadsCerts(t *testing.T) {
	const ep, priv, name = "203.0.113.7:6443", "10.0.0.1", "c-cp-0"
	sans := []string{"203.0.113.7", "10.0.0.1"}
	cmd := kubeadmHAInitCommand(ep, priv, KubeadmPodCIDR, name, sans, nil)
	if strings.Contains(cmd, "\n") {
		t.Fatalf("the command must be one line for SSHRun:\n%s", cmd)
	}
	run := func(t *testing.T, cmd string, prepare func(r *nodeRoot)) (*nodeRoot, string) {
		r := newNodeRoot(t)
		r.stub("kubeadm", `echo "$@" >"$ROOT/kubeadm.args"
for a in "$@"; do case "$a" in --config=*) cp "${a#--config=}" "$ROOT/kubeadm.config";; esac; done`)
		prepare(r)
		if out, err := r.run(cmd); err != nil {
			t.Fatalf("the init command failed: %v\n%s", err, out)
		}
		if !r.exists("/kubeadm.args") {
			return r, ""
		}
		return r, strings.TrimSpace(r.read("/kubeadm.args"))
	}
	t.Run("with the authentication config", func(t *testing.T) {
		r, args := run(t, cmd, func(r *nodeRoot) { r.write(apiServerAuthnFile, issuerlessAuthenticationConfigYAML()) })
		if args != "init --config="+r.path(kubeadmInitConfigPath)+" --upload-certs" {
			t.Fatalf("kubeadm %s", args)
		}
		if got := r.read("/kubeadm.config"); got != kubeadmHAInitConfigYAML(ep, priv, KubeadmPodCIDR, name, sans, true) {
			t.Errorf("kubeadm read:\n%s", got)
		}
	})
	t.Run("without it", func(t *testing.T) {
		r, args := run(t, cmd, func(*nodeRoot) {})
		if args != "init --config="+r.path(kubeadmInitConfigPath)+" --upload-certs" {
			t.Fatalf("kubeadm %s", args)
		}
		if got := r.read("/kubeadm.config"); got != kubeadmHAInitConfigYAML(ep, priv, KubeadmPodCIDR, name, sans, false) {
			t.Errorf("kubeadm read:\n%s", got)
		}
	})
	t.Run("already initialised", func(t *testing.T) {
		_, args := run(t, cmd, func(r *nodeRoot) { r.write("/etc/kubernetes/admin.conf", "apiVersion: v1\n") })
		if args != "" {
			t.Errorf("kubeadm ran on an initialised control plane: %s", args)
		}
	})
	t.Run("legacy oidc flags", func(t *testing.T) {
		legacy := kubeadmHAInitCommand(ep, priv, KubeadmPodCIDR, name, sans, map[string]string{"oidc-issuer-url": "https://k/realms/adhar"})
		r, _ := run(t, legacy, func(r *nodeRoot) { r.write(apiServerAuthnFile, issuerlessAuthenticationConfigYAML()) })
		if got := r.read("/kubeadm.config"); got != kubeadmHAInitConfigYAML(ep, priv, KubeadmPodCIDR, name, sans, false) {
			t.Errorf("the API server would refuse to start with both:\n%s", got)
		}
	})
}

func TestControlPlaneJoinCommand(t *testing.T) {
	join := "kubeadm join 203.0.113.7:6443 --token abc.def --discovery-token-ca-cert-hash sha256:00"
	key := strings.Repeat("ab", 32)
	got := kubeadmControlPlaneJoinCommand(join+"\n", key, "10.0.0.2", "c-cp-1")
	want := "test -f /etc/kubernetes/admin.conf || " + join + " --control-plane --certificate-key=" + key +
		" --apiserver-advertise-address=10.0.0.2 --node-name=c-cp-1"
	if got != want {
		t.Errorf("join command:\n got %s\nwant %s", got, want)
	}
	if got := kubeadmControlPlaneJoinCommand(join+" --node-name=x", key, "", "c-cp-1"); strings.Count(got, "--node-name") != 1 || strings.Contains(got, "advertise") {
		t.Errorf("join command = %s", got)
	}
}

func TestParseCertificateKey(t *testing.T) {
	key := strings.Repeat("0f", 32)
	out := "I1215 10:00:00 upload-certs\n[upload-certs] Storing the certificates in Secret \"kubeadm-certs\"\n[upload-certs] Using certificate key:\n" + key + "\n"
	if got, err := parseCertificateKey(out); err != nil || got != key {
		t.Errorf("parseCertificateKey = %q, %v", got, err)
	}
	if _, err := parseCertificateKey("[upload-certs] failed\n" + strings.Repeat("0f", 31)); err == nil {
		t.Error("a truncated key was accepted")
	}
}

// fakeNodes stands in for SSH: every command a machine is sent is recorded in
// order, and answered by the first matching rule.
type fakeNodes struct {
	log   []string
	reply func(ip, cmd string) (string, error)
}

func (f *fakeNodes) install(t *testing.T) {
	t.Helper()
	oldRun, oldWait := sshRun, waitForNodePrep
	sshRun = func(_ ssh.Signer, _, ip, cmd string, _ time.Duration) (string, error) {
		f.log = append(f.log, ip+" "+cmd)
		if f.reply != nil {
			return f.reply(ip, cmd)
		}
		return "", nil
	}
	waitForNodePrep = func(_ context.Context, _ ssh.Signer, _, ip string, _ time.Duration) error {
		f.log = append(f.log, ip+" PREP")
		return nil
	}
	t.Cleanup(func() { sshRun, waitForNodePrep = oldRun, oldWait })
}

// index is the position of the first log line that starts with ip and
// contains part, or -1.
func (f *fakeNodes) index(ip, part string) int {
	for i, l := range f.log {
		if strings.HasPrefix(l, ip+" ") && strings.Contains(l, part) {
			return i
		}
	}
	return -1
}

func haMachines() []ControlPlaneMachine {
	return []ControlPlaneMachine{
		{Name: "c-cp-0", PublicIP: "1.0.0.0", PrivateIP: "10.0.0.0", NodeName: "c-cp-0"},
		{Name: "c-cp-1", PublicIP: "1.0.0.1", PrivateIP: "10.0.0.1", NodeName: "c-cp-1"},
		{Name: "c-cp-2", PublicIP: "1.0.0.2", PrivateIP: "10.0.0.2", NodeName: "c-cp-2"},
	}
}

func TestBootstrapHAControlPlaneOrdersTheLoadBalancerAroundEachMember(t *testing.T) {
	keys := 0
	f := &fakeNodes{reply: func(ip, cmd string) (string, error) {
		switch {
		case cmd == uploadCertsCommand:
			keys++
			return fmt.Sprintf("[upload-certs] Using certificate key:\n%064d\n", keys), nil
		case strings.Contains(cmd, "token create"):
			return "kubeadm join 9.9.9.9:6443 --token t --discovery-token-ca-cert-hash sha256:h\n", nil
		}
		return "", nil
	}}
	f.install(t)
	var backends []string
	b := HAControlPlaneBootstrap{
		Endpoint: "9.9.9.9",
		Machines: haMachines(),
		AddBackend: func(_ context.Context, m ControlPlaneMachine) error {
			backends = append(backends, m.Name)
			f.log = append(f.log, "LB add "+m.Name)
			return nil
		},
		Prepare: func(m ControlPlaneMachine) error {
			f.log = append(f.log, m.PublicIP+" PREPARE")
			return nil
		},
		APIServerExtraArgs: map[string]string{"audit-log-maxage": "7"},
	}
	join, err := BootstrapHAControlPlane(context.Background(), nil, "u", b)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(join, "kubeadm join 9.9.9.9:6443") {
		t.Errorf("the worker join must name the load balancer: %s", join)
	}
	if strings.Join(backends, ",") != "c-cp-0,c-cp-1,c-cp-2" {
		t.Errorf("backends added: %v", backends)
	}
	lbAdd := func(name string) int {
		for i, l := range f.log {
			if l == "LB add "+name {
				return i
			}
		}
		return -1
	}
	initAt := f.index("1.0.0.0", "kubeadm init --config")
	if initAt < 0 || lbAdd("c-cp-0") > initAt {
		t.Errorf("the first control plane must be behind the load balancer BEFORE init (init reaches the API through it):\n%s", strings.Join(f.log, "\n"))
	}
	for i, m := range haMachines()[1:] {
		joinAt := f.index(m.PublicIP, "--control-plane --certificate-key=")
		if joinAt < 0 {
			t.Fatalf("%s never joined:\n%s", m.Name, strings.Join(f.log, "\n"))
		}
		if lbAdd(m.Name) < joinAt {
			t.Errorf("%s was added to the load balancer before it joined", m.Name)
		}
		// A FRESH key per join, minted on the first control plane.
		if !strings.Contains(f.log[joinAt], fmt.Sprintf("--certificate-key=%064d", i+1)) {
			t.Errorf("%s joined with a stale key: %s", m.Name, f.log[joinAt])
		}
		if !strings.Contains(f.log[joinAt], "--apiserver-advertise-address="+m.PrivateIP) || !strings.Contains(f.log[joinAt], "--node-name="+m.Name) {
			t.Errorf("%s join: %s", m.Name, f.log[joinAt])
		}
		// Configured like the first: address preference, extra flags, leases.
		for _, part := range []string{"kubelet-preferred-address-types", "--audit-log-maxage=7", "leader-elect-lease-duration"} {
			if at := f.index(m.PublicIP, part); at < joinAt {
				t.Errorf("%s: %q not applied after its join", m.Name, part)
			}
		}
		if f.index(m.PublicIP, "PREPARE") > joinAt {
			t.Errorf("%s: kubelet prepared after the join", m.Name)
		}
	}
	if keys != 2 {
		t.Errorf("%d certificate uploads for two joins", keys)
	}
}

func TestBootstrapHAControlPlaneSkipsMembersAlreadyJoined(t *testing.T) {
	f := &fakeNodes{reply: func(ip, cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "get nodes"):
			return "c-cp-0 10.0.0.0\nc-cp-1 10.0.0.1\n", nil
		case cmd == uploadCertsCommand:
			return strings.Repeat("a", 64), nil
		case strings.Contains(cmd, "token create"):
			return "kubeadm join 9.9.9.9:6443 --token t", nil
		}
		return "", nil
	}}
	f.install(t)
	var backends []string
	_, err := BootstrapHAControlPlane(context.Background(), nil, "u", HAControlPlaneBootstrap{
		Endpoint: "9.9.9.9", Machines: haMachines(),
		AddBackend: func(_ context.Context, m ControlPlaneMachine) error { backends = append(backends, m.Name); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.index("1.0.0.1", "--control-plane") >= 0 {
		t.Error("a control plane already in the cluster was joined again")
	}
	if f.index("1.0.0.2", "--control-plane") < 0 {
		t.Error("the missing control plane was not joined")
	}
	// A re-run still makes sure every member is behind the load balancer.
	if strings.Join(backends, ",") != "c-cp-0,c-cp-1,c-cp-2" {
		t.Errorf("backends = %v", backends)
	}
}

func TestBootstrapHAControlPlaneRefusesASingleControlPlaneCluster(t *testing.T) {
	for endpoint, ok := range map[string]bool{"": true, "9.9.9.9:6443": true, "1.0.0.0": false, "'1.0.0.0'": false} {
		f := &fakeNodes{reply: func(ip, cmd string) (string, error) {
			if cmd == clusterEndpointCommand {
				return endpoint + "\n", nil
			}
			if cmd == uploadCertsCommand {
				return strings.Repeat("a", 64), nil
			}
			return "", nil
		}}
		f.install(t)
		added := 0
		_, err := BootstrapHAControlPlane(context.Background(), nil, "u", HAControlPlaneBootstrap{
			Endpoint: "9.9.9.9", Machines: haMachines(),
			AddBackend: func(context.Context, ControlPlaneMachine) error { added++; return nil },
		})
		if ok && err != nil {
			t.Errorf("endpoint %q: %v", endpoint, err)
		}
		if !ok {
			if err == nil || !strings.Contains(err.Error(), "cannot become highly available in place") {
				t.Errorf("endpoint %q: a single-control-plane cluster was not refused: %v", endpoint, err)
			}
			if added != 0 || f.index("1.0.0.0", "kubeadm init") >= 0 {
				t.Errorf("endpoint %q: something changed before the refusal", endpoint)
			}
		}
	}
}

func TestBootstrapHAControlPlaneRefusesBadShapesBeforeTouchingAMachine(t *testing.T) {
	f := &fakeNodes{}
	f.install(t)
	add := func(context.Context, ControlPlaneMachine) error { return nil }
	for name, b := range map[string]HAControlPlaneBootstrap{
		"even":        {Endpoint: "9.9.9.9", Machines: haMachines()[:2], AddBackend: add},
		"no endpoint": {Machines: haMachines(), AddBackend: add},
		"no backends": {Endpoint: "9.9.9.9", Machines: haMachines()},
	} {
		if _, err := BootstrapHAControlPlane(context.Background(), nil, "u", b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(f.log) != 0 {
		t.Errorf("machines were touched: %v", f.log)
	}
}

func TestJoinAdditionalControlPlaneMintsAKeyAndAddsTheBackend(t *testing.T) {
	f := &fakeNodes{reply: func(ip, cmd string) (string, error) {
		switch {
		case cmd == uploadCertsCommand:
			return strings.Repeat("c", 64), nil
		case strings.Contains(cmd, "token create"):
			return "kubeadm join 9.9.9.9:6443 --token t", nil
		}
		return "", nil
	}}
	f.install(t)
	m := haMachines()
	added := ""
	if err := JoinAdditionalControlPlane(context.Background(), nil, "u", m[0], m[2], nil,
		func(_ context.Context, cp ControlPlaneMachine) error { added = cp.Name; return nil }); err != nil {
		t.Fatal(err)
	}
	up := f.index("1.0.0.0", uploadCertsCommand)
	join := f.index("1.0.0.2", "--certificate-key="+strings.Repeat("c", 64))
	if up < 0 || join < up {
		t.Errorf("the key must be uploaded on the existing member before the join:\n%s", strings.Join(f.log, "\n"))
	}
	if added != "c-cp-2" {
		t.Errorf("backend added: %q", added)
	}
}

// A single control plane upgrades with exactly the steps it always had — no
// drain, nothing else — and an HA one upgrades each member drained, the first
// with `upgrade apply`, the rest with `upgrade node`, before any worker.
func TestKubeadmUpgradeClusterHandlesEachControlPlane(t *testing.T) {
	t.Run("single control plane", func(t *testing.T) {
		f := &fakeNodes{}
		f.install(t)
		if err := KubeadmUpgradeCluster(context.Background(), nil, "u", "1.0.0.0", []string{"2.0.0.0"}, "v1.37.2"); err != nil {
			t.Fatal(err)
		}
		var cp []string
		for _, l := range f.log {
			if strings.HasPrefix(l, "1.0.0.0 ") {
				cp = append(cp, strings.TrimPrefix(l, "1.0.0.0 "))
			}
		}
		if len(cp) != 4 || !strings.HasPrefix(cp[0], "curl -fsSL https://pkgs.k8s.io/core:/stable:/v1.37/deb/Release.key") ||
			cp[1] != "apt-mark unhold kubeadm && apt-get -o DPkg::Lock::Timeout=600 install -y kubeadm && apt-mark hold kubeadm" ||
			cp[2] != "kubeadm upgrade apply -y v1.37.2" ||
			cp[3] != "apt-mark unhold kubelet kubectl && apt-get -o DPkg::Lock::Timeout=600 install -y kubelet kubectl && apt-mark hold kubelet kubectl && systemctl restart kubelet" {
			t.Errorf("the single control plane's steps changed:\n%s", strings.Join(cp, "\n"))
		}
		if strings.Contains(strings.Join(f.log, "\n"), "drain") {
			t.Error("a single control plane was drained")
		}
	})
	t.Run("highly available", func(t *testing.T) {
		f := &fakeNodes{}
		f.install(t)
		if err := KubeadmUpgradeCluster(context.Background(), nil, "u", "1.0.0.0", []string{"2.0.0.0"}, "v1.37.2", "1.0.0.1", "1.0.0.2"); err != nil {
			t.Fatal(err)
		}
		prev := -1
		for _, ip := range []string{"1.0.0.0", "1.0.0.1", "1.0.0.2"} {
			drain, uncordon := f.index(ip, " drain "), f.index(ip, " uncordon ")
			upgrade := f.index(ip, "kubeadm upgrade ")
			if drain < 0 || upgrade < drain || uncordon < upgrade || drain < prev {
				t.Errorf("%s: drain %d, upgrade %d, uncordon %d (previous member finished at %d)", ip, drain, upgrade, uncordon, prev)
			}
			prev = uncordon
		}
		if !strings.Contains(f.log[f.index("1.0.0.0", "kubeadm upgrade ")], "upgrade apply") {
			t.Error("the first control plane must run upgrade apply")
		}
		for _, ip := range []string{"1.0.0.1", "1.0.0.2"} {
			if !strings.Contains(f.log[f.index(ip, "kubeadm upgrade ")], "kubeadm upgrade node") || f.index(ip, "upgrade apply") >= 0 {
				t.Errorf("%s must run upgrade node, never apply", ip)
			}
		}
		if w := f.index("2.0.0.0", "kubeadm upgrade node"); w < prev {
			t.Error("a worker was upgraded before every control plane")
		}
	})
}

func TestSelfNodeNameFindsTheNodeByTheMachinesOwnAddress(t *testing.T) {
	r := newNodeRoot(t)
	r.stub("hostname", `echo "10.0.0.2 172.17.0.1 "`)
	r.stub("kubectl", `case "$*" in
*"get nodes"*) printf 'c-cp-0 10.0.0.1 1.0.0.1\nc-cp-1 10.0.0.2 1.0.0.2\nc-workers-0 10.0.0.3\n';;
*) echo "$@" >>"$ROOT/kubectl.log";;
esac`)
	out, err := r.run(selfNodeNameShell)
	if err != nil || strings.TrimSpace(out) != "c-cp-1" {
		t.Fatalf("self node = %q, %v", out, err)
	}
	if out, err := r.run(controlPlaneDrainCommand() + "; " + controlPlaneUncordonCommand()); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	log := r.read("/kubectl.log")
	if !strings.Contains(log, "drain c-cp-1 --ignore-daemonsets") || !strings.Contains(log, "uncordon c-cp-1") {
		t.Errorf("kubectl calls:\n%s", log)
	}
}

func TestEtcdMemberRemoveRemovesOnlyTheDepartingMember(t *testing.T) {
	r := newNodeRoot(t)
	r.stub("hostname", `echo "10.0.0.1"`)
	r.stub("kubectl", `case "$*" in
*"get nodes"*) printf 'c-cp-0 10.0.0.1\nc-cp-1 10.0.0.2\nc-cp-2 10.0.0.3\n';;
*"member list"*) echo "$@" >>"$ROOT/kubectl.log"; printf '8e9e05c52164694d, started, c-cp-0, https://10.0.0.1:2380, https://10.0.0.1:2379, false\n91bc3c398fb3c146, started, c-cp-2, https://10.0.0.3:2380, https://10.0.0.3:2379, false\nfd422379fda50e48, started, c-cp-20, https://10.0.0.9:2380, https://10.0.0.9:2379, false\n';;
*) echo "$@" >>"$ROOT/kubectl.log";;
esac`)
	if out, err := r.run(etcdMemberRemoveCommand("c-cp-2")); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	log := r.read("/kubectl.log")
	if !strings.Contains(log, "exec etcd-c-cp-0 -- etcdctl") {
		t.Errorf("etcdctl must run in the survivor's own etcd pod:\n%s", log)
	}
	if !strings.Contains(log, "member remove 91bc3c398fb3c146") || strings.Contains(log, "fd422379fda50e48") || strings.Contains(log, "8e9e05c52164694d") {
		t.Errorf("wrong member removed:\n%s", log)
	}

	// Already gone (the reset removed it): nothing to remove.
	r2 := newNodeRoot(t)
	r2.stub("hostname", `echo "10.0.0.1"`)
	r2.stub("kubectl", `case "$*" in
*"get nodes"*) printf 'c-cp-0 10.0.0.1\n';;
*"member list"*) printf '8e9e05c52164694d, started, c-cp-0, a, b, false\n';;
*) echo "$@" >>"$ROOT/kubectl.log";;
esac`)
	if out, err := r2.run(etcdMemberRemoveCommand("c-cp-2")); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if r2.exists("/kubectl.log") {
		t.Errorf("removed a member that was not there: %s", r2.read("/kubectl.log"))
	}
}

func TestRetireControlPlaneRemovesTheMemberBeforeTheNode(t *testing.T) {
	f := &fakeNodes{}
	f.install(t)
	if err := RetireControlPlane(nil, "u", "1.0.0.0", "1.0.0.2", "c-cp-2"); err != nil {
		t.Fatal(err)
	}
	drain := f.index("1.0.0.0", "drain 'c-cp-2'")
	reset := f.index("1.0.0.2", "kubeadm reset -f")
	member := f.index("1.0.0.0", "member remove")
	del := f.index("1.0.0.0", "delete node 'c-cp-2'")
	if drain < 0 || reset < drain || member < reset || del < member {
		t.Errorf("order drain %d, reset %d, member %d, delete %d:\n%s", drain, reset, member, del, strings.Join(f.log, "\n"))
	}
	if err := RetireControlPlane(nil, "u", "1.0.0.2", "1.0.0.2", "c-cp-2"); err == nil {
		t.Error("retired a control plane through itself")
	}
}

func TestControlPlaneSSHAddressesListsEveryControlPlane(t *testing.T) {
	// EnableClusterOIDC must reach every member: each API server reads its
	// own authentication config. A member with no external address is reached
	// on its internal one rather than skipped.
	nodes := oidcControlPlaneNodes("1.0.0.0", "", "1.0.0.2")
	if got := strings.Join(controlPlaneSSHAddresses(nodes), ","); got != "1.0.0.0,10.0.0.1,1.0.0.2" {
		t.Errorf("addresses = %s", got)
	}
}

func TestControlPlaneWithoutExternalAddressIsReachedOnItsInternalOne(t *testing.T) {
	// Civo compute and custom hosts run no cloud-controller-manager, so no
	// node has an ExternalIP. The API server's OIDC trust was never applied
	// there and Headlamp's sign-in failed with 401 (2027-01-01).
	nodes := oidcControlPlaneNodes("")
	nodes[0].Status.Addresses = append([]corev1.NodeAddress{{Type: corev1.NodeHostName, Address: "c-cp-0"}}, nodes[0].Status.Addresses...)
	if got := strings.Join(controlPlaneSSHAddresses(nodes), ","); got != "10.0.0.0" {
		t.Errorf("addresses = %q, want the internal address 10.0.0.0", got)
	}
	// An entry with no address is not an address: the next one of its type is.
	blank := oidcControlPlaneNodes("")
	blank[0].Status.Addresses = append([]corev1.NodeAddress{{Type: corev1.NodeExternalIP}, {Type: corev1.NodeInternalIP}}, blank[0].Status.Addresses...)
	if got := strings.Join(controlPlaneSSHAddresses(blank), ","); got != "10.0.0.0" {
		t.Errorf("addresses = %q, want the internal address past the empty entries", got)
	}
	none := []corev1.Node{{}}
	if got := controlPlaneSSHAddresses(none); len(got) != 0 {
		t.Errorf("a node with no address yielded %v", got)
	}
}

func haEnv(providerType, mode string, haMode bool, kvs ...string) *config.ResolvedEnvironmentConfig {
	env := cloudEnv(providerType, true, kvs...)
	env.ProviderConfig.ClusterMode = mode
	env.GlobalSettings = &config.GlobalSettings{EnableHAMode: haMode}
	return env
}

func TestEnableHAModeMeansThreeControlPlanesInComputeModeOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  *config.ResolvedEnvironmentConfig
		want int
		ha   bool
		err  bool
	}{
		{"compute, HA", haEnv("civo", "compute", true), 3, true, false},
		{"default mode is compute", haEnv("aws", "", true), 3, true, false},
		{"compute, no HA", haEnv("gcp", "compute", false), 1, false, false},
		{"explicit count wins", haEnv("digitalocean", "compute", true, "controlPlaneReplicas", "1"), 1, false, false},
		{"explicit five", haEnv("azure", "compute", false, "control_plane_replicas", "5"), 5, true, false},
		{"even refused", haEnv("azure", "compute", false, "controlPlaneReplicas", "2"), 0, false, true},
		{"managed untouched", haEnv("civo", "managed", true), 1, false, false},
		{"provided untouched", haEnv("aws", "provided", true), 1, false, false},
		{"custom counts its masterIPs", haEnv("custom", "", true), 1, false, false},
		{"kind untouched", haEnv("kind", "", true), 1, false, false},
	} {
		spec, err := buildClusterSpec(tc.env, "c")
		if tc.err {
			if err == nil {
				t.Errorf("%s: accepted", tc.name)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if spec.ControlPlane.Replicas != tc.want || spec.ControlPlane.HighAvailability != tc.ha {
			t.Errorf("%s: %d control planes (HA %v), want %d (HA %v)", tc.name, spec.ControlPlane.Replicas, spec.ControlPlane.HighAvailability, tc.want, tc.ha)
		}
	}
}

func oidcControlPlaneNodes(externalIPs ...string) []corev1.Node {
	var nodes []corev1.Node
	for i, ip := range externalIPs {
		n := corev1.Node{}
		n.Name = fmt.Sprintf("c-cp-%d", i)
		n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: fmt.Sprintf("10.0.0.%d", i)}}
		if ip != "" {
			n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: ip})
		}
		nodes = append(nodes, n)
	}
	return nodes
}
