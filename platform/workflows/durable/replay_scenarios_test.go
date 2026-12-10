/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

// The replay corpus (§7.9, INV-T10, T1 acceptance 7). Each scenario is one
// released interpreter behaviour, run for real against an in-process Temporal
// dev server by TestRecordReplayCorpus (opt-in, see replay_record_test.go) and
// written to testdata/histories/<release>/<workflow id>.json. The replay test
// then re-runs the CURRENT workflow code over every recorded history, so a
// behavioural change that is not behind workflow.GetVersion fails CI instead
// of every open run on the next interpreter rollout.
//
// The activities are fakes registered under the real names: replay never runs
// an activity (it reads results from history), so what matters is that the
// recorded results have the shape the real activities return.

// replayScenario is one recorded behaviour.
type replayScenario struct {
	// name is also the workflow id ("replay-" + name) and the file name.
	name string
	// spec is the DurableWorkflow spec the fake start activity freezes.
	spec string
	// refs are workflowRef definitions, frozen into the snapshot.
	refs map[string]string
	// params are the run's parameters.
	params map[string]string
	// drive sends updates or a cancel while the run is open (may be nil).
	drive string
	// unreleased marks a scenario added after the newest recorded release: it
	// is recorded with the NEXT release (TestRecordReplayCorpus) and until then
	// exercised only by the in-memory test environment.
	unreleased bool
	// suggestAt makes the recording server SUGGEST continue-as-new once a
	// segment's history passes this many events (recorded in the history, so
	// the decision replays identically); minSegments is what must come of it.
	suggestAt   int
	minSegments int
	// failFirst makes the first user attempt of these templates fail StepFailed.
	failFirst []string
}

func replayID(name string) string { return "replay-" + name }

const stepRes = `{requests: {cpu: 10m, memory: 16Mi}}`

var replayScenarios = []replayScenario{
	{
		// Container with declared outputs, a script reading the output through
		// a token, an HTTP step, CEL `when` (one true, one false), and onExit.
		name: "steps-outputs-when",
		spec: `
contract: 1
entrypoint: main
arguments: {parameters: [{name: env, value: dev}]}
onExit: notify
templates:
  - name: main
    dag:
      tasks:
        - {name: build, template: build}
        - name: use
          depends: build
          template: use
          arguments: {parameters: [{name: version, value: "{{tasks.build.outputs.parameters.version}}"}]}
        - {name: smoke, template: smoke, depends: use, when: "workflow.parameters.env == 'dev'"}
        - {name: prod-only, template: smoke, depends: use, when: "workflow.parameters.env == 'prod'"}
  - name: build
    container: {image: busybox:1.36, command: [sh, -c, "echo 1.2.3 > /tmp/v"], resources: ` + stepRes + `}
    outputs: {parameters: [{name: version, valueFrom: {path: /tmp/v}}]}
  - name: use
    inputs: {parameters: [{name: version}]}
    script: {image: busybox:1.36, command: [sh], source: 'echo "$PARAM_VERSION"', resources: ` + stepRes + `}
  - name: smoke
    http: {url: "https://shop.{{workflow.parameters.env}}.example/healthz", successCondition: "response.statusCode == 200", timeoutSeconds: 10}
  - name: notify
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
`,
	},
	{
		// Three independent tasks: they start in NAME order in one workflow
		// task (§7.4). Map iteration in the scheduler breaks this replay.
		name: "parallel-name-order",
		spec: `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      tasks:
        - {name: c, template: step}
        - {name: a, template: step}
        - {name: b, template: step}
        - {name: join, template: step, depends: "a && b && c"}
  - name: step
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
`,
	},
	{
		// withItems fan-out under maxParallel 2.
		name: "fanout-maxparallel",
		spec: `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      maxParallel: 2
      tasks:
        - {name: per-region, template: warm, withItems: [eu, us, ap], arguments: {parameters: [{name: region, value: "{{item}}"}]}}
        - {name: after, template: warm, depends: per-region, arguments: {parameters: [{name: region, value: all}]}}
  - name: warm
    inputs: {parameters: [{name: region}]}
    container: {image: busybox:1.36, command: [echo, "{{inputs.parameters.region}}"], resources: ` + stepRes + `}
`,
	},
	{
		// An approval: a decision from an unlisted group is refused by the
		// handler (recorded), then an org admin approves.
		name: "approval",
		spec: `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      tasks:
        - name: approve
          templateRef: {name: adhar-steps, template: approval, clusterScope: true}
          arguments:
            parameters:
              - {name: approvers, value: "org-acme-admin"}
              - {name: forbidSelfApproval, value: "true"}
              - {name: timeout, value: 1h}
        - {name: ship, template: step, depends: approve}
  - name: step
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
`,
		drive: "approve",
	},
	{
		// A declared signal released by adhar.signal, then a durable timer.
		name: "signal-timer",
		spec: `
contract: 1
entrypoint: main
signals:
  - name: hold
    schema: {type: object, required: [reason], properties: {reason: {type: string}}}
templates:
  - name: main
    dag:
      tasks:
        - {name: wait, template: wait}
        - {name: pause, template: pause, depends: wait}
  - name: wait
    signal: {name: hold, timeout: 1h}
  - name: pause
    suspend: {duration: 2s}
`,
		drive: "signal",
	},
	{
		// The user's retry loop: attempt @0 fails StepFailed, a durable backoff
		// timer, attempt @1 succeeds.
		name: "user-retry",
		spec: `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      tasks:
        - {name: flaky, template: flaky}
  - name: flaky
    retryStrategy: {limit: 2, backoff: {duration: 1s, factor: 2}}
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
`,
		failFirst: []string{"flaky"},
	},
	{
		// A saga cancelled mid-run: the completed step's compensation, then
		// onExit, on a disconnected context.
		name: "saga-cancel",
		spec: `
contract: 1
entrypoint: main
onExit: notify
templates:
  - name: main
    dag:
      tasks:
        - {name: reserve, template: step, compensate: {template: undo}}
        - {name: hold, template: hold, depends: reserve}
  - name: step
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
  - name: undo
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
  - name: notify
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
  - name: hold
    suspend: {duration: 1h}
`,
		drive: "cancel",
	},
	{
		// A code-first workflow whose input holds tokens: the GetVersion marker
		// of adhar.code-workflow-input-tokens (T4) is in this history.
		name:   "code-workflow-tokens",
		params: map[string]string{"orderId": "o-1"},
		spec: `
contract: 1
entrypoint: main
arguments: {parameters: [{name: orderId}]}
templates:
  - name: main
    dag:
      tasks:
        - name: order
          workflow: {type: OrderWorkflow, taskQueue: orders, input: {orderId: "{{workflow.parameters.orderId}}", amount: 1}}
`,
	},
	{
		// workflowRef: a child interpreter run with the parent's frozen snapshot.
		name: "child-workflowref",
		spec: `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      tasks:
        - {name: sub, workflowRef: {name: notes}}
`,
		refs: map[string]string{"notes": `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      tasks:
        - {name: write, template: step}
  - name: step
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
`},
	},
	{
		// A long linear chain: 12 sequential steps. Recorded BEFORE
		// continue-as-new existed (v0.1.83), so replaying it with a tiny event
		// budget proves continue-as-new is behind its GetVersion gate.
		name: "long-linear",
		spec: longLinearSpec(12),
	},
	{
		// Continue-as-new (§7.8): the server suggests it after ~20 events, so
		// the chain hands its snapshot and finished tasks to new segments at
		// quiescent points — behind GetVersion(adhar.continue-as-new) — and the
		// saga's compensation stack and onExit survive the hand-over.
		name: "continue-as-new",
		spec: `
contract: 1
entrypoint: main
onExit: notify
templates:
  - name: main
    dag:
      tasks:
        - {name: sa, template: step, compensate: {template: undo}}
        - {name: sb, template: step, depends: sa}
        - {name: sc, template: step, depends: sb}
        - {name: sd, template: step, depends: sc}
        - {name: se, template: step, depends: sd}
        - {name: sf, template: step, depends: se}
  - name: step
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
  - name: undo
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
  - name: notify
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
`,
		suggestAt:   20,
		minSegments: 2,
		unreleased:  true,
	},
}

func longLinearSpec(n int) string {
	s := `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      tasks:
`
	prev := ""
	for i := 0; i < n; i++ {
		name := "s" + string(rune('a'+i))
		if prev == "" {
			s += "        - {name: " + name + ", template: step}\n"
		} else {
			s += "        - {name: " + name + ", template: step, depends: " + prev + "}\n"
		}
		prev = name
	}
	return s + `  - name: step
    container: {image: busybox:1.36, command: ["true"], resources: ` + stepRes + `}
`
}
