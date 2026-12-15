package custom

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"adhar-io/adhar/platform/config"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

func TestParseControlPlaneEndpoint(t *testing.T) {
	cases := []struct {
		in, want string
		bad      bool
	}{
		{"", "", false},
		{"  ", "", false},
		{"192.0.2.100", "192.0.2.100", false},
		{"192.0.2.100:6443", "192.0.2.100", false},
		{"https://api.example.com:6443/", "api.example.com", false},
		{"api.example.com", "api.example.com", false},
		{"[2001:db8::1]:6443", "2001:db8::1", false},
		{"2001:db8::1", "2001:db8::1", false},
		{"192.0.2.100:443", "", true},
		{"api.example.com:8443", "", true},
		{"api.example.com/path", "", true},
		{"a b", "", true},
		{":6443", "", true},
		{"lb]:6443", "", true},
	}
	for _, c := range cases {
		got, err := parseControlPlaneEndpoint(c.in)
		if (err != nil) != c.bad || got != c.want {
			t.Errorf("parseControlPlaneEndpoint(%q) = %q, %v; want %q (error: %v)", c.in, got, err, c.want, c.bad)
		}
	}
}

func TestControlPlaneHostsAreValidatedBeforeAnythingRuns(t *testing.T) {
	cases := map[string]struct {
		cfg Config
		bad string
	}{
		"one host, no endpoint":       {Config{MasterIPs: []string{"10.0.0.1"}}, ""},
		"one host behind an endpoint": {Config{MasterIPs: []string{"10.0.0.1"}, ControlPlaneEndpoint: "10.0.0.100"}, ""},
		"three behind an endpoint":    {Config{MasterIPs: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}, ControlPlaneEndpoint: "10.0.0.100"}, ""},
		"three without an endpoint":   {Config{MasterIPs: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}}, "controlPlaneEndpoint"},
		"two":                         {Config{MasterIPs: []string{"10.0.0.1", "10.0.0.2"}, ControlPlaneEndpoint: "10.0.0.100"}, "even"},
		"nine":                        {Config{MasterIPs: strings.Split("1 2 3 4 5 6 7 8 9", " "), ControlPlaneEndpoint: "10.0.0.100"}, "masterIPs"},
		"a host twice":                {Config{MasterIPs: []string{"10.0.0.1", "10.0.0.2", "10.0.0.1"}, ControlPlaneEndpoint: "10.0.0.100"}, "twice"},
		"a control plane as worker":   {Config{MasterIPs: []string{"10.0.0.1"}, WorkerIPs: []string{"10.0.0.2", "10.0.0.1"}}, "both"},
		"endpoint is a control plane": {Config{MasterIPs: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}, ControlPlaneEndpoint: "10.0.0.2"}, "one of the control-plane hosts"},
	}
	for name, c := range cases {
		err := validateControlPlanes(&c.cfg)
		switch {
		case c.bad == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case c.bad != "" && (err == nil || !strings.Contains(err.Error(), c.bad)):
			t.Errorf("%s: err = %v, want one mentioning %q", name, err, c.bad)
		}
	}
}

// NewProvider refuses an unusable control plane, and the endpoint reaches the
// provider through the real config loader (nested, lower-cased by Viper).
func TestTheControlPlaneEndpointReachesTheProvider(t *testing.T) {
	if _, err := NewProvider(&Config{MasterIPs: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}, SSHUser: "u", SSHKeyPath: "/k"}); err == nil {
		t.Fatal("three control planes without an endpoint accepted")
	}
	if _, err := NewProvider(&Config{MasterIPs: []string{"10.0.0.1"}, ControlPlaneEndpoint: "lb:8443", SSHUser: "u", SSHKeyPath: "/k"}); err == nil {
		t.Fatal("an endpoint on another port accepted")
	}

	yaml := strings.Replace(documentedConfig, `      masterIPs:
        - 192.0.2.10
`, `      masterIPs:
        - 192.0.2.10
        - 192.0.2.20
        - 192.0.2.30
      controlPlaneEndpoint: "192.0.2.100:6443"
`, 1)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveEnvironments(); err != nil {
		t.Fatal(err)
	}
	c := configFromMap(cfg.ResolvedEnvironments["dev"].ProviderConfig.ToProviderMap())
	c.SSHKeyPath = "/k"
	p, err := NewProvider(c)
	if err != nil {
		t.Fatal(err)
	}
	if p.config.ControlPlaneEndpoint != "192.0.2.100" || len(p.config.MasterIPs) != 3 {
		t.Fatalf("config = %+v", p.config)
	}
	if got := p.apiEndpointURL(); got != "https://192.0.2.100:6443" {
		t.Fatalf("endpoint = %s", got)
	}
	if got := p.allIPs(); !reflect.DeepEqual(got, []string{"192.0.2.10", "192.0.2.20", "192.0.2.30", "192.0.2.11", "192.0.2.12", "192.0.2.13"}) {
		t.Fatalf("allIPs = %v: every control plane is prepared and checked", got)
	}
}

// A single host with no endpoint is reported exactly as before.
func TestASingleHostKeepsItsOwnEndpoint(t *testing.T) {
	p := &Provider{config: &Config{MasterIPs: []string{"10.0.0.1"}}}
	if got := p.apiEndpointURL(); got != "https://10.0.0.1:6443" {
		t.Fatalf("endpoint = %s", got)
	}
}

func TestTheSpecMustAgreeWithMasterIPs(t *testing.T) {
	three := &Provider{config: &Config{MasterIPs: []string{"a", "b", "c"}, ControlPlaneEndpoint: "lb"}}
	one := &Provider{config: &Config{MasterIPs: []string{"a"}}}
	spec := func(replicas int, ha bool) *types.ClusterSpec {
		s := &types.ClusterSpec{}
		s.ControlPlane.Replicas, s.ControlPlane.HighAvailability = replicas, ha
		return s
	}
	if err := three.checkSpecControlPlanes(spec(0, false)); err != nil {
		t.Errorf("masterIPs alone decides: %v", err)
	}
	if err := three.checkSpecControlPlanes(spec(3, true)); err != nil {
		t.Errorf("agreeing spec refused: %v", err)
	}
	if err := three.checkSpecControlPlanes(spec(0, true)); err != nil {
		t.Errorf("highAvailability with three hosts refused: %v", err)
	}
	if err := one.checkSpecControlPlanes(spec(3, true)); err == nil {
		t.Error("three control planes on one host accepted")
	}
	if err := three.checkSpecControlPlanes(spec(5, true)); err == nil {
		t.Error("five control planes on three hosts accepted")
	}
}

func joinedOf(nodeAt map[string]string) provider.JoinedNodes {
	j := provider.JoinedNodes{Names: map[string]bool{}, Addresses: map[string]bool{}, NodeAt: map[string]string{}}
	for ip, name := range nodeAt {
		j.Names[name], j.Addresses[ip], j.NodeAt[ip] = true, true, name
	}
	return j
}

func nodeNames(ms []provider.ControlPlaneMachine) []string {
	var out []string
	for _, m := range ms {
		if m.Name != m.PublicIP || m.PublicIP != m.PrivateIP {
			out = append(out, "BAD-ADDRESS:"+m.Name)
		}
		out = append(out, m.NodeName)
	}
	return out
}

func TestControlPlaneNodeNames(t *testing.T) {
	hosts := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	if got := nodeNames(controlPlaneMachines("c", hosts, joinedOf(nil))); !reflect.DeepEqual(got, []string{"c-cp-0", "c-cp-1", "c-cp-2"}) {
		t.Errorf("fresh: %v", got)
	}
	// Joined hosts keep their names; a new one takes the lowest free index,
	// never a name another host holds, whatever the order of masterIPs.
	j := joinedOf(map[string]string{"10.0.0.1": "c-cp-0", "10.0.0.3": "c-cp-1", "10.0.0.9": "c-workers-0"})
	if got := nodeNames(controlPlaneMachines("c", hosts, j)); !reflect.DeepEqual(got, []string{"c-cp-0", "c-cp-2", "c-cp-1"}) {
		t.Errorf("re-run: %v", got)
	}
	// A cluster whose control plane registered under its hostname keeps that
	// scheme for every new control plane (kubeadm's default name).
	legacy := joinedOf(map[string]string{"10.0.0.1": "host-a"})
	if got := nodeNames(controlPlaneMachines("c", hosts, legacy)); !reflect.DeepEqual(got, []string{"host-a", "", ""}) {
		t.Errorf("legacy: %v", got)
	}
}

func TestANewFirstHostNeverInitialisesASecondCluster(t *testing.T) {
	hosts := []string{"10.0.0.9", "10.0.0.1", "10.0.0.2"}
	running := joinedOf(map[string]string{"10.0.0.1": "c-cp-0", "10.0.0.2": "c-cp-1"})
	if err := firstHostCheck(hosts, running, "10.0.0.1"); err == nil {
		t.Fatal("a new host first in masterIPs accepted over a running cluster")
	}
	if err := firstHostCheck([]string{"10.0.0.1", "10.0.0.2", "10.0.0.9"}, running, "10.0.0.1"); err != nil {
		t.Fatalf("growing a running cluster refused: %v", err)
	}
	if err := firstHostCheck(hosts, provider.JoinedNodes{}, ""); err != nil {
		t.Fatalf("a new cluster refused: %v", err)
	}
}

// The bootstrap asks each host in turn for the cluster, refuses a new first
// host, and hands kubeadm the operator's endpoint and every host.
func TestTheBootstrapUsesTheOperatorsEndpoint(t *testing.T) {
	p := &Provider{config: &Config{MasterIPs: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}, ControlPlaneEndpoint: "10.0.0.100", SSHUser: "u"}}
	origJ, origB := joinedNodes, bootstrapHA
	t.Cleanup(func() { joinedNodes, bootstrapHA = origJ, origB })

	var asked []string
	members := map[string]provider.JoinedNodes{"10.0.0.2": joinedOf(map[string]string{"10.0.0.1": "c-cp-0", "10.0.0.2": "c-cp-1"})}
	joinedNodes = func(_ ssh.Signer, _ string, ip string) provider.JoinedNodes {
		asked = append(asked, ip)
		return members[ip]
	}
	var got provider.HAControlPlaneBootstrap
	bootstrapHA = func(_ context.Context, _ ssh.Signer, _ string, b provider.HAControlPlaneBootstrap) (string, error) {
		got = b
		return "kubeadm join 10.0.0.100:6443", nil
	}
	join, err := p.bootstrapControlPlanes(context.Background(), nil, &types.ClusterSpec{ObjectMeta: types.ObjectMeta{Name: "c"}})
	if err != nil {
		t.Fatal(err)
	}
	if join != "kubeadm join 10.0.0.100:6443" || got.Endpoint != "10.0.0.100" || got.AddBackend == nil {
		t.Fatalf("join=%q bootstrap=%+v", join, got)
	}
	if !reflect.DeepEqual(asked, []string{"10.0.0.1", "10.0.0.2"}) {
		t.Fatalf("asked %v: the first host that knows the cluster answers", asked)
	}
	if names := nodeNames(got.Machines); !reflect.DeepEqual(names, []string{"c-cp-0", "c-cp-1", "c-cp-2"}) {
		t.Fatalf("machines = %v", names)
	}
	if err := got.AddBackend(context.Background(), got.Machines[0]); err != nil {
		t.Fatalf("the operator's load balancer is theirs: %v", err)
	}

	// A new host moved to the front stops the create before kubeadm runs.
	p.config.MasterIPs = []string{"10.0.0.9", "10.0.0.1", "10.0.0.2"}
	got = provider.HAControlPlaneBootstrap{}
	if _, err := p.bootstrapControlPlanes(context.Background(), nil, &types.ClusterSpec{ObjectMeta: types.ObjectMeta{Name: "c"}}); err == nil || got.Endpoint != "" {
		t.Fatalf("err = %v, bootstrap ran = %v", err, got.Endpoint != "")
	}
}

func TestTeardownRemovesTheFirstControlPlaneLast(t *testing.T) {
	p := &Provider{config: &Config{MasterIPs: []string{"m1", "m2", "m3"}, WorkerIPs: []string{"w1", "w2"}}}
	if got := p.teardownOrder(); !reflect.DeepEqual(got, []string{"w1", "w2", "m3", "m2", "m1"}) {
		t.Fatalf("order = %v", got)
	}
	single := &Provider{config: &Config{MasterIPs: []string{"m1"}, WorkerIPs: []string{"w1"}}}
	if got := single.teardownOrder(); !reflect.DeepEqual(got, []string{"w1", "m1"}) {
		t.Fatalf("single = %v", got)
	}
}

func TestTheKubeconfigComesFromAnyControlPlaneThatAnswers(t *testing.T) {
	p := &Provider{config: &Config{MasterIPs: []string{"m1", "m2", "m3"}}}
	orig := fetchAdminKubeconfig
	t.Cleanup(func() { fetchAdminKubeconfig = orig })
	var asked []string
	fetchAdminKubeconfig = func(_ ssh.Signer, _ string, ip string) (string, error) {
		asked = append(asked, ip)
		if ip == "m1" {
			return "", errors.New("down")
		}
		return "from " + ip, nil
	}
	kc, err := p.adminKubeconfig(nil)
	if err != nil || kc != "from m2" || !reflect.DeepEqual(asked, []string{"m1", "m2"}) {
		t.Fatalf("kc=%q err=%v asked=%v", kc, err, asked)
	}
	fetchAdminKubeconfig = func(ssh.Signer, string, string) (string, error) { return "", errors.New("down") }
	if _, err := p.adminKubeconfig(nil); err == nil {
		t.Fatal("no control plane answered and no error")
	}
}

func TestTheUpgradeReachesEveryControlPlane(t *testing.T) {
	path, _ := writeOperatorKey(t, t.TempDir())
	p, err := NewProvider(&Config{MasterIPs: []string{"m1", "m2", "m3"}, WorkerIPs: []string{"w1"}, ControlPlaneEndpoint: "lb", SSHUser: "u", SSHKeyPath: path})
	if err != nil {
		t.Fatal(err)
	}
	orig := kubeadmUpgradeCluster
	t.Cleanup(func() { kubeadmUpgradeCluster = orig })
	var first string
	var workers, others []string
	kubeadmUpgradeCluster = func(_ context.Context, _ ssh.Signer, _ string, masterIP string, workerIPs []string, _ string, otherCPs ...string) error {
		first, workers, others = masterIP, workerIPs, otherCPs
		return nil
	}
	if err := p.UpgradeCluster(context.Background(), "custom-c", "1.37.4"); err != nil {
		t.Fatal(err)
	}
	if first != "m1" || !reflect.DeepEqual(others, []string{"m2", "m3"}) || !reflect.DeepEqual(workers, []string{"w1"}) {
		t.Fatalf("first=%s others=%v workers=%v", first, others, workers)
	}
}
