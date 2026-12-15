# Workflows

Adhar runs **Argo Workflows** as the platform's orchestration engine: ops
automation, approvals, batch orchestration and game days. This page is the
user guide. The design is [docs/design/0026](design/0026-workflows-and-gamedays.md),
and durable (Temporal) workflows are [docs/design/0029](design/0029-temporal-durable-workflows.md).

The engine is on in the production profile and off locally. Enable it from the
Marketplace (`argo-workflows`) on a local cluster.

## Concepts

| Thing | What it is | Where it comes from |
|---|---|---|
| WorkflowTemplate | a reviewed, reusable definition: the steps, images and identity | Git, or a dev-tier [draft](#drafts) |
| Workflow (a run) | one execution of a template, with arguments | the console, `adhar workflow submit`, a schedule, a trigger |
| CronWorkflow (a schedule) | runs a template on a cron | Git |
| WorkflowEventBinding (a trigger) | starts a template when an event arrives | Git, or the CLI/console in dev and test |
| ClusterWorkflowTemplate | the platform's step catalogue (`adhar-steps`, `adhar-batch-steps`, …) | the platform |

A run **references** its template and never copies it in. Everything a run may
choose is what a run form shows: arguments, the entrypoint, metadata, priority.

```bash
adhar workflow template list                       # what you can run here
adhar workflow submit --from template/ledger-check -p mode=full --watch
adhar workflow list --mine
adhar workflow get <run> -o tree
adhar workflow approve <run> --node <id> --comment "looks right"
```

## Where definitions live (GitOps) {#gitops}

Every definition outside a dev-tier draft comes from Git. There are three homes:

| Home | Path | Deployed by | Lands in |
|---|---|---|---|
| **App** | `deploy/base/workflows/*.yaml` in the application's repository, listed by `deploy/base/workflows/kustomization.yaml` (which `deploy/base/kustomization.yaml` includes) | the app's per-environment Argo CD Applications | each `<project>-<env>`, promoted with the app by Kargo |
| **Project** | `automation/workflows/` in the project repository `<org>/<project>` | Argo CD Application `<project>-automation` (composed by the Project) | the `<project>` home namespace; merge is deploy |
| **Platform** | `application/argo-workflows/manifests/platform-tasks/` | the `argo-workflows` package | `adhar-system` |

Every Project repository is created with `automation/README.md`, and the
`<project>-automation` Application syncs `automation/**/*.yaml` into the home
namespace (prune and self-heal on).

### Saved templates {#saved-templates}

In team namespaces a run must start a saved template (Kyverno policy
`adhar-workflows-reference-templates`, enforced): `spec.workflowTemplateRef`
plus run-form fields. An inline workflow (`spec.templates`) is refused. Write a
WorkflowTemplate, publish it, then run it.

In **test and prod** namespaces, WorkflowTemplates, CronWorkflows and (in prod)
WorkflowEventBindings come only from Git (policy
`adhar-workflow-definitions-gitops-only`). The one exception: platform staff may
suspend or resume a prod schedule (change only `spec.suspend`), which is the
engine's emergency lever.

### Publishing

`adhar workflow template publish` opens a pull request in the home repository,
**authored by you**, through Gitea with your own token:

```bash
export ADHAR_GITEA_TOKEN=<a Gitea token with write:repository>
adhar workflow template publish -f ledger-check.yaml --home app:acme/ledger
adhar workflow template publish -f nightly.cron.yaml --home project:payments-api
adhar workflow template history ledger-check --home app:acme/ledger
adhar workflow template diff ledger-check --home app:acme/ledger -n ledger-dev   # Git vs the live object; exit 1 if they differ
```

| Kind | File in the home |
|---|---|
| WorkflowTemplate | `<name>.yaml` |
| CronWorkflow | `<name>.cron.yaml` |
| WorkflowEventBinding | `<name>.trigger.yaml` |
| DurableWorkflow | `<name>.durable.yaml` |

Publishing strips everything the cluster added (status, uid, namespace, draft
labels), stamps `adhar.io/source` and `adhar.io/spec-hash`, adds the file to the
home's `kustomization.yaml`, and commits nothing when the definition is
unchanged. Publishing the same change twice finds the open pull request instead
of opening a second. `--commit` writes the branch directly (for homes without
review), `--dry-run` shows the plan. A revert is a revert pull request.

## Drafts {#drafts}

The console's designer can test-run a template before it is reviewed. A draft:

- is a WorkflowTemplate named `<name>-draft-<you>`, labelled
  `adhar.io/workflow-draft: "true"`;
- exists only in **dev-tier** namespaces (an Environment's dev namespace, or a
  Project home);
- expires seven days after its last save (`adhar.io/draft-expires`); the
  platform deletes it.

A draft is a scratchpad. What you keep, you publish.

## Identity {#identity}

Runs in team namespaces run as the ServiceAccount **`adhar-workflow`**, which
every Environment and Project namespace has. It may read what the workflow acts
on (`view`), report step results, and start other things in its own namespace
(a child workflow, a Job, a game-day run). Grant it more with a RoleBinding in
your namespace when a step needs to change something.

Three ServiceAccounts in project namespaces belong to the **platform**, and no
workflow, template or schedule may run as them (policy
`adhar-workflow-reserved-serviceaccounts`):

| ServiceAccount | What it is for |
|---|---|
| `adhar-resilience-gate` | the promotion gate's verification Jobs |
| `adhar-release` | the Release composition's promotion Job |
| `adhar-gameday` | game-day runs, which inject faults into non-prod environments |

Who submitted a run is recorded by admission (`adhar.io/submitted-by`), not by
the client, and cannot be changed afterwards. An approval step refuses its own
submitter where the template asks for separation of duties.

## Schedules

A schedule is a CronWorkflow in Git that wraps a template:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: CronWorkflow
metadata: {name: nightly-ledger-check}
spec:
  schedules: ["0 2 * * *"]            # a list; the singular `schedule` was removed in Argo v4
  timezone: Asia/Singapore
  concurrencyPolicy: Forbid
  startingDeadlineSeconds: 300
  stopStrategy: {expression: "cronworkflow.failed >= 3"}   # stop a schedule that keeps failing
  workflowSpec:
    workflowTemplateRef: {name: ledger-check}
```

```bash
adhar workflow cron list                  # a schedule whose stopStrategy fired shows Stopped
adhar workflow cron run-now nightly-ledger-check --wait
adhar workflow cron suspend nightly-ledger-check
adhar workflow cron resume nightly-ledger-check
```

## Triggers {#triggers}

A trigger is a WorkflowEventBinding. Two kinds.

**Webhook.** Anything that can POST JSON with a bearer token (Gitea 1.19 and
later, a script) starts a template:

```bash
adhar workflow trigger create-webhook on-gitea-push -n shop-dev \
  --template integration-suite \
  --selector 'payload.ref == "refs/heads/main"' --param commit=payload.after
adhar workflow trigger token shop-dev/on-gitea-push     # the URL and the token, once
adhar workflow trigger test shop-dev/on-gitea-push -d @push.json
adhar workflow trigger rotate shop-dev/on-gitea-push    # the old token stops working
```

The sender calls `POST https://argo-workflows.<host>/api/v1/events/<ns>/<name>`
with `Authorization: Bearer <token>`. The token belongs to a ServiceAccount
`<name>-webhook` that may read only that template and create workflows. Kubernetes
cannot narrow `create workflows` by name, so the token can start any template in
the namespace; Kyverno still holds every run to a saved template. Delivery is
asynchronous, and a full queue answers 503, so senders must retry.

**Platform events.** A platform CloudEvent about your project starts a template:

```bash
adhar workflow trigger subscribe smoke-on-prod -n shop \
  --event io.adhar.delivery.package.synced --subject shop/checkout-prod \
  --template smoke-test --param event-id='metadata["x-adhar-event-id"][0]'
```

The platform relay reads the event topics (`adhar.delivery`, `adhar.platform`,
`adhar.tenancy`, `adhar.workflow`, `adhar.resilience`, `adhar.batch`) and posts
each event to the home namespace of the project it names (`adharproject`), with
discriminator `adhar-bus`. You only ever receive events about your own project.
Delivery is at least once: a template that must not run twice keys on the event
id (`x-adhar-event-id`). `adhar events tail` shows what is published.

In prod namespaces triggers come from Git. `--dry-run -o yaml` prints what to
commit.

## Reusing results (memoization) {#memoization}

A step that would produce the same result for the same inputs can reuse an
earlier run's output instead of running again:

```yaml
- name: build-index
  memoize:
    key: "{{inputs.parameters.commit}}"
    maxAge: 24h
    cache:
      configMap:
        name: adhar-workflow-memo
```

Every environment namespace and every project home namespace already has the
ConfigMap `adhar-workflow-memo` (labelled `workflows.argoproj.io/configmap-type:
Cache`), and the workflow controller may write that one ConfigMap and no other.
A cache of a different name is not writable and the step fails. Entries are
ordinary ConfigMap keys, so the cache holds about 1 MiB in total; keep keys to
the inputs that decide the result and outputs small (an artifact, not a
parameter, for anything large). Deleting the ConfigMap clears the cache; the
platform re-creates it empty.

To run a failed workflow again while reusing every step that already succeeded,
resubmit it memoized: `adhar workflow resubmit <run> --memoized` (or
`adhar workflow archive resubmit <uid> --memoized` once the live run is gone),
or **Resubmit → reuse results** in the console. Any member of a team that may
submit runs in the namespace can do this; see [from the CLI](#cli-gate).

## Limiting concurrency (locks) {#locks}

A semaphore or mutex keeps a number of runs or steps from overlapping. Locks
live in the workflow database, so they hold across controller restarts:

```yaml
synchronization:
  semaphores:
    - database:
        key: deploy-slots        # the limit is read from the database
  mutexes:
    - name: shared-schema
      database: true
```

A lock is keyed by namespace and name, and belongs to the namespace of the
workflow that takes it. Naming another namespace (`namespace:` on a semaphore
or mutex) is refused outside `adhar-system` (policy
`adhar-workflow-locks-stay-home`), because a lock in someone else's namespace
would let one team hold or starve another's. Two templates in the same
namespace that take the same lock share it.

## Artifacts {#artifacts}

Every environment namespace has a default artifact repository
(`ConfigMap artifact-repositories`, key `workflow-artifacts`): a bucket
`<organisation>.<namespace>.workflows` in the platform object store, reached
with your organisation's own credential (Secret `adhar-workflow-artifacts`).
Steps that declare `outputs.artifacts` upload there without any configuration.
Objects expire after 30 days and the bucket holds 10 GB.

The bucket is private to your **organisation**: other organisations cannot read
it, while other teams of your organisation use the same credential. Do not put
anything in an artifact that a colleague in another team must not see.

## Batch steps and Volcano {#batch}

A step that runs a declared `BatchJob` uses the platform's
`adhar-batch-steps` ClusterWorkflowTemplate (the Batch-job node in the
designer). A step that needs gang scheduling itself can opt ONE pod template
into Volcano:

```yaml
- name: train
  schedulerName: volcano
  metadata:
    annotations:
      scheduling.volcano.sh/queue-name: acme-ml-dev   # optional: <organisation>-<team>-<tier>; another team's queue is refused
  container: { image: ..., command: [...] }
```

Setting `schedulerName: volcano` for the whole workflow (`spec`,
`templateDefaults`, or a `podSpecPatch` there) is refused (policy
`adhar-workflow-control-pods-default-scheduler`): the controller's own pods and
the other steps stay on the default scheduler.

## The Argo UI for teams {#native-ui}

The Argo Workflows UI (`https://argo-workflows.<domain>`) signs in through Keycloak.
In your environment namespaces it acts as your team: members of a team whose
access is admin or edit, and the organisation's admins, may submit, retry and
stop runs there; members with view access may read. Anywhere else you see
nothing unless you hold a platform role. The console's Workflows pages remain
the main way in; the native UI is there for what they do not show.

## Retrying, approving and the archive from the CLI {#cli-gate}

`adhar workflow retry`, `resubmit --memoized`, `approve`/`reject` and
`archive list|get|retry|resubmit` (and `list --archived`) go through the
console as you: the CLI sends your platform sign-in (`adhar auth login`, or
`--token`) to `https://console.<domain>/api/workflows`, and the console makes
the same checks it makes for its own pages. Those checks are your Kubernetes
permission on the run, made as you, and, for a decision, the approval step's
own rules: who may approve, and whether the run's submitter may. Nothing reaches argo-server
unless both pass, and a refusal is printed as the console gives it. The
console is found from your sign-in (`keycloak.<domain>` → `console.<domain>`);
`--console-url` or `ADHAR_CONSOLE_URL` overrides it.

Three differences from the Argo CLI follow from that:

- `retry --node-field-selector` names **one** step: `id=<node id>`, or a single
  `name=`, `displayName=` or `templateName=` that matches exactly one step. A
  selector matching several steps is refused with their ids. Retry each one, or
  retry the whole run.
- `archive list` filters by phase, template and submitter only, and returns at
  most 100 runs a page.
- An approval's message is signed by the console: `Approved by <you> via adhar
  CLI: <comment>`.

The other commands (`submit`, `list`, `get`, `logs`, `stop`, `cron`, `trigger`)
use your kubeconfig directly.

## Alerts on your templates

Two alerts watch every saved template outside `adhar-system`, by namespace and
template name:

| Alert | Fires when |
|---|---|
| `ArgoWorkflowTemplateFailing` | more than half of the last hour's runs failed or errored, with at least three runs, for 10 minutes |
| `ArgoWorkflowTemplateSlow` | the template's 95th-percentile run time over a day exceeds three hours |

They read the controller's `argo_workflows_workflowtemplate_*` metrics, which
count runs started from a template (`workflowTemplateRef`) and not inline
workflows.

## Limits

| Limit | Value | Where |
|---|---|---|
| Running workflows, cluster-wide | 25 | `parallelism` |
| Running workflows, per namespace | 5 (the Environment may set `workflows.argoproj.io/parallelism-limit`) | `namespaceParallelism` |
| Parallel steps in one run | 10 by default | `workflowDefaults.parallelism` |
| Run deadline | 6 h by default, at most 24 h | `workflowDefaults`, policy #5 |
| Live run objects | a day after success, three after a failure; history stays in the archive for 60 days | `ttlStrategy`, `persistence.archiveTTL` |
| Pod creation | 5 per second, burst 10 | `resourceRateLimit` |

Runs count against the namespace's ResourceQuota like any pod.

## Troubleshooting

| Symptom | Likely cause | What to do |
|---|---|---|
| `admission webhook … denied: … must reference a WorkflowTemplate` | an inline workflow in a team namespace | save it as a template ([saved templates](#saved-templates)) |
| `… where workflow definitions come from Git` | `kubectl apply` of a template or schedule in test/prod | publish it ([publishing](#gitops)) |
| a run sits `Pending` with no pods | namespace parallelism (5) or quota | `adhar workflow list -n <ns>`; wait, or raise the Environment's limit |
| a step fails at once with a ServiceAccount error | the workflow names a ServiceAccount that does not exist, or a reserved one | remove `serviceAccountName`; `adhar-workflow` is the default |
| `… go through the console, as your platform sign-in, and there is none` or `the console did not accept your platform token` (exit 3) | retry, memoized resubmit, approve/reject and the archive act as your platform sign-in, and there is none or it expired | `adhar auth login`, or `--token "$(adhar auth token)"` ([from the CLI](#cli-gate)) |
| `the console refused: …` | the console's check failed: no permission on the run in that namespace, you are not an approver of that step, or you submitted the run and the step asks for separation of duties | ask someone who may; the message names the rule |
| `--node-field-selector … matches N steps` | the console re-runs one step at a time | name it with `id=<node id>` (listed in the message), or retry the whole run |
| a webhook answers 503 | argo-server's event queue is full | the sender retries |
| a subscription never fires | the event names another project, or the type/subject do not match | `adhar events tail --type <type>`; `adhar workflow trigger get <name>` |
| a schedule shows `Stopped` | its `stopStrategy` fired | fix the template, then change the schedule in Git |
| `… takes a semaphore or mutex in namespace …` | a semaphore or mutex names another namespace | drop `namespace:` ([locks](#locks)) |
| `… chooses a scheduler for every pod …` | `schedulerName: volcano` set workflow-wide | set it on the one step template ([batch](#batch)) |
| a step fails to save an artifact with `AccessDenied` | the organisation's credential has not reached the namespace yet | `kubectl get externalsecret adhar-workflow-artifacts -n <ns>` |

Platform operators: `kubectl -n adhar-system logs deploy/workflow-controller`,
the Delivery / CI & Artifacts dashboard in Grafana, and the `ArgoWorkflows*` alerts.
argo-server is scraped with a token of its own (`argo-server-metrics`, bound to
nothing; `/metrics` only needs a token that authenticates):
`ArgoServerMetricsUnreadable` means that scrape fails, `ArgoServerAPISlow` that
the API's 95th-percentile latency is over five seconds.

## Purge {#purge}

Switching the `argo-workflows` package off **keeps** the CRDs (`Delete=false,
Prune=false`), the archive database and the artifact bucket, so templates (in
Git) and history survive and switching it back on resumes. A run in flight
while the engine is off is orphaned until it returns.

To remove everything, deliberately, in this order:

1. Switch the package off (Marketplace, or `enabled: "false"` in the
   ApplicationSet) and wait until the `argo-workflows` Application is gone.
2. Delete every run object and definition you no longer want; deleting a CRD
   deletes every object of that kind in every namespace, including the teams'.
3. Delete the CRDs:
   `kubectl get crd -o name | grep '\.argoproj\.io$' | grep -E 'workflow|cronworkflow|workfloweventbinding' | xargs kubectl delete`
4. Delete the archive: `kubectl -n adhar-system delete database.platform.adhar.io argo-workflows-db`.
   CloudNativePG deletes its volumes; the barman backups stay in
   `s3://adhar-backups/cnpg/argo-workflows-db` and can be restored.
5. Delete the artifact bucket if its contents are not needed:
   `kubectl -n adhar-system delete bucket.platform.adhar.io argo-artifacts`
   (a bucket defaults to `deletionPolicy: Orphan`, so its data stays in RustFS
   until removed there).
