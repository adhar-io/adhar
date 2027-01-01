package gameday

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// The ad-hoc ChaosEngine: one fault, aimed by hand, as the console's Chaos page
// starts it (adhar-console modules/platform/src/data/chaos.ts engineManifest).
// It is NOT a plan's engine (BuildEngine): no game-day labels, no run. It is
// here so the console and the platform agree byte for byte on what a request
// becomes — the parity fixtures in testdata/gameday-engines/ are generated from
// this function and vendored into the console, whose test compares
// JSON.stringify(engineManifest(input)) with them (design 0026 §15.2, G3).
//
// Byte identity is why the output is built from structs, not maps: Go sorts
// map keys, JavaScript keeps insertion order, and the fixture must match the
// console's order field for field. The env list follows the console's
// Object.assign: the catalogue knobs in order (empty defaults skipped), then
// overrides (an existing key keeps its place, a new one is appended in the
// order given), then TARGET_PODS or PODS_AFFECTED_PERC — or, for a node fault,
// the node in the variable that fault reads (NodeTargetEnv).

// NewChaosEngine is the console's request type (same JSON field names).
type NewChaosEngine struct {
	Fault           string     `json:"fault"`
	Name            string     `json:"name"`
	TargetNamespace string     `json:"targetNamespace"`
	Label           string     `json:"label,omitempty"`
	AppKind         string     `json:"appKind,omitempty"` // deployment|statefulset|daemonset|rollout; empty = deployment
	Mode            string     `json:"mode"`              // one|all|percent
	Percent         string     `json:"percent,omitempty"`
	Env             OrderedEnv `json:"env,omitempty"`
	Node            string     `json:"node,omitempty"`
	// Pods are exact pod names in TargetNamespace (Litmus TARGET_PODS); they
	// replace the share of matching pods.
	Pods        []string          `json:"pods,omitempty"`
	SteadyState *SteadyStateProbe `json:"steadyState,omitempty"`
}

// SteadyStateProbe is the hypothesis: an HTTP check (Kind "" or "http") or a
// Prometheus query that must keep satisfying Criteria Value (Kind "prom").
type SteadyStateProbe struct {
	Kind            string `json:"kind,omitempty"`
	URL             string `json:"url,omitempty"`
	StatusCode      int    `json:"statusCode,omitempty"`
	Endpoint        string `json:"endpoint,omitempty"`
	Query           string `json:"query,omitempty"`
	Criteria        string `json:"criteria,omitempty"`
	Value           string `json:"value,omitempty"`
	IntervalSeconds int    `json:"intervalSeconds"`
}

// singleNodeFaults read their target from TARGET_NODE (one node); every other
// node fault reads TARGET_NODES (a comma list). From the installed definitions
// in platform/stack/packages/application/litmus/manifests/experiments.yaml,
// pinned there by TestNodeTargetEnvMatchesTheInstalledDefinitions. The wrong
// variable is ignored and Litmus picks a node itself: until 2027-01-01 every
// node fault was sent TARGET_NODES, so a node-drain aimed at one worker
// drained whichever node Litmus chose.
var singleNodeFaults = map[string]bool{
	"node-drain": true, "node-taint": true, "kubelet-service-kill": true, "docker-service-kill": true,
}

// NodeTargetEnv is the env var carrying a node fault's target.
func NodeTargetEnv(fault string) string {
	if singleNodeFaults[fault] {
		return "TARGET_NODE"
	}
	return "TARGET_NODES"
}

// EnvVar is one name/value pair, in order.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// OrderedEnv is a JSON object whose key order is kept (JavaScript's
// Object.entries order for string keys).
type OrderedEnv []EnvVar

// MarshalJSON writes the object in order.
func (e OrderedEnv) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, v := range e {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(v.Name)
		val, _ := json.Marshal(v.Value)
		b.Write(k)
		b.WriteByte(':')
		b.Write(val)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// UnmarshalJSON reads the object keeping its order.
func (e *OrderedEnv) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return fmt.Errorf("env must be an object of strings")
	}
	*e = nil
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		var v string
		if err := dec.Decode(&v); err != nil {
			return fmt.Errorf("env %v: %w", t, err)
		}
		e.set(t.(string), v)
	}
	_, err := dec.Token()
	return err
}

func (e *OrderedEnv) set(k, v string) {
	for i := range *e {
		if (*e)[i].Name == k {
			(*e)[i].Value = v
			return
		}
	}
	*e = append(*e, EnvVar{k, v})
}

type adHocEngine struct {
	APIVersion string    `json:"apiVersion"`
	Kind       string    `json:"kind"`
	Metadata   adHocMeta `json:"metadata"`
	Spec       adHocSpec `json:"spec"`
}

type adHocMeta struct {
	Name      string      `json:"name"`
	Namespace string      `json:"namespace"`
	Labels    adHocLabels `json:"labels"`
}

type adHocLabels struct {
	ManagedBy string `json:"app.kubernetes.io/managed-by"`
	Fault     string `json:"adhar.io/chaos-fault"`
	Target    string `json:"adhar.io/chaos-target"`
}

type adHocSpec struct {
	EngineState         string            `json:"engineState"`
	AnnotationCheck     string            `json:"annotationCheck"`
	ChaosServiceAccount string            `json:"chaosServiceAccount"`
	JobCleanUpPolicy    string            `json:"jobCleanUpPolicy"`
	AppInfo             *adHocAppInfo     `json:"appinfo,omitempty"`
	Experiments         []adHocExperiment `json:"experiments"`
}

type adHocAppInfo struct {
	AppNS    string `json:"appns"`
	AppLabel string `json:"applabel,omitempty"`
	AppKind  string `json:"appkind"`
}

type adHocExperiment struct {
	Name string       `json:"name"`
	Spec adHocExpSpec `json:"spec"`
}

type adHocExpSpec struct {
	Components struct {
		Env []EnvVar `json:"env"`
	} `json:"components"`
	Probe []adHocProbe `json:"probe,omitempty"`
}

type adHocProbe struct {
	Name          string `json:"name"`
	Type          string `json:"type"`
	Mode          string `json:"mode"`
	RunProperties struct {
		ProbeTimeout  string `json:"probeTimeout"`
		Interval      string `json:"interval"`
		Retry         int    `json:"retry"`
		StopOnFailure bool   `json:"stopOnFailure"`
	} `json:"runProperties"`
	Inputs     *adHocHTTPInputs `json:"httpProbe/inputs,omitempty"`
	PromInputs *adHocPromInputs `json:"promProbe/inputs,omitempty"`
}

type adHocHTTPInputs struct {
	URL                string `json:"url"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify"`
	Method             struct {
		Get struct {
			Criteria     string `json:"criteria"`
			ResponseCode string `json:"responseCode"`
		} `json:"get"`
	} `json:"method"`
}

type adHocPromInputs struct {
	Endpoint   string `json:"endpoint"`
	Query      string `json:"query"`
	Comparator struct {
		Criteria string `json:"criteria"`
		Value    string `json:"value"`
	} `json:"comparator"`
}

// PodsAffected is the console's podsAffected: all → 100, percent → the
// trimmed value or 50, one → none (the fault's own default).
func PodsAffected(mode, percent string) string {
	switch mode {
	case "all":
		return "100"
	case "percent":
		if p := strings.TrimSpace(percent); p != "" {
			return p
		}
		return "50"
	}
	return ""
}

// AdHocEngine builds the console's ad-hoc ChaosEngine as JSON in the console's
// key order. The fault must be in the catalogue.
func AdHocEngine(cat *Catalogue, in NewChaosEngine) ([]byte, error) {
	fault, ok := cat.Fault(in.Fault)
	if !ok {
		return nil, fmt.Errorf("unknown chaos fault: %s", in.Fault)
	}
	var env OrderedEnv
	for _, k := range fault.Knobs {
		if k.Default != "" {
			env.set(k.Env, k.Default)
		}
	}
	for _, v := range in.Env {
		env.set(v.Name, v.Value)
	}
	var pods []string
	for _, p := range in.Pods {
		if p = strings.TrimSpace(p); p != "" {
			pods = append(pods, p)
		}
	}
	if !fault.Node {
		if len(pods) > 0 {
			env.set("TARGET_PODS", strings.Join(pods, ","))
		} else if pct := PodsAffected(in.Mode, in.Percent); pct != "" {
			env.set("PODS_AFFECTED_PERC", pct)
		}
	} else if in.Node != "" {
		env.set(NodeTargetEnv(in.Fault), in.Node)
	}

	e := adHocEngine{APIVersion: "litmuschaos.io/v1alpha1", Kind: "ChaosEngine"}
	e.Metadata = adHocMeta{Name: in.Name, Namespace: PlatformNamespace,
		Labels: adHocLabels{ManagedBy: "adhar-console", Fault: in.Fault, Target: in.TargetNamespace}}
	e.Spec = adHocSpec{EngineState: "active", AnnotationCheck: "false",
		ChaosServiceAccount: ChaosRunnerIdentity, JobCleanUpPolicy: "retain"}
	if !fault.Node {
		kind := in.AppKind
		if kind == "" {
			kind = "deployment"
		}
		e.Spec.AppInfo = &adHocAppInfo{AppNS: in.TargetNamespace, AppLabel: in.Label, AppKind: kind}
	}
	x := adHocExperiment{Name: in.Fault}
	x.Spec.Components.Env = append([]EnvVar{}, env...)
	if s := in.SteadyState; s != nil {
		p := adHocProbe{Name: "steady-state", Type: "httpProbe", Mode: "Continuous"}
		p.RunProperties.ProbeTimeout = "5s"
		p.RunProperties.Interval = fmt.Sprintf("%ds", s.IntervalSeconds)
		p.RunProperties.Retry = 1
		p.RunProperties.StopOnFailure = true
		if s.Kind == "prom" {
			p.Type = "promProbe"
			p.PromInputs = &adHocPromInputs{Endpoint: s.Endpoint, Query: s.Query}
			p.PromInputs.Comparator.Criteria = s.Criteria
			p.PromInputs.Comparator.Value = s.Value
		} else {
			p.Inputs = &adHocHTTPInputs{URL: s.URL, InsecureSkipVerify: true}
			p.Inputs.Method.Get.Criteria = "=="
			p.Inputs.Method.Get.ResponseCode = fmt.Sprint(s.StatusCode)
		}
		x.Spec.Probe = []adHocProbe{p}
	}
	e.Spec.Experiments = []adHocExperiment{x}

	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // JSON.stringify does not escape <, > or &
	if err := enc.Encode(e); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}
