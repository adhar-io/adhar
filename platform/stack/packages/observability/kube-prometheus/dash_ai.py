"""AI folder: the AI plane (the vLLM board stays with its package, which is opt-in in
every profile and ships it only when enabled).

  AI / Gateway & Runtime   the agent runtime (runs, models, tokens, MCP tools,
                           circuit breakers), the agentgateway data plane (traffic,
                           LLM cost / latency per model, guardrails, MCP federation)
                           and k8sgpt. Keeps the uid adhar-ai the platform page links to.
  AI / Model Serving       the platform's self-hosted models (Model XRs, ai/adhar-models):
                           per-model throughput, time to first token and latency,
                           queues, KV cache, errors and up/down for BOTH engines,
                           the gateway's per-model requests, tokens and cost, and
                           where each model runs (node, CPU or GPU).

The first one's halves are Adhar-authored and were verified against a live Prometheus
when they were written (see the notes in the JSON); they are kept as vendored sources in
dashboards-custom/vendored/ (formerly ai/adhar-ai/manifests/dashboard.yaml and
ai/agentgateway/manifests/dashboard.yaml) and folded into one dashboard here. Edit
the JSON, then re-run build-service-dashboards.py.

Model Serving reads ONLY series these exporters publish, checked against their source
at the pinned versions (TestModelServingQueriesOnlyExportedMetrics):
  vLLM v0.34.0        vllm/v1/metrics/loggers.py — labels model_name, engine (an
                      engine INDEX, "0"); counters get _total, histograms _bucket
  llama.cpp v1.1.1    tools/server/server-task.cpp to_metrics() — eleven counters and
                      five gauges, NO labels, NO latency histogram, NO KV-cache gauge,
                      NO error counter, and only with `llama-server --metrics`
  agentgateway        agentgateway_gen_ai_* by gen_ai_request_model (as the gateway
                      board above already reads them)
  kube-state-metrics  kube_node_status_allocatable{resource="nvidia_com_gpu"},
                      kube_pod_container_status_restarts_total
Every model series carries two TARGET labels the Model composition's ServiceMonitor
sets (ai/adhar-models, lane A): `model` (the Model XR, from pod label adhar.io/model)
and `node`. The ServiceMonitor's job is the Service name, `model-<xr>`. Where llama.cpp
has no series (TTFT, latency percentiles, errors), the panels say so and the gateway's
per-model view answers for every engine.
"""
import json
import os

from dashlib import *  # noqa: F401,F403
from dash_common import UIDS, links, tags

VENDORED = os.path.join(os.path.dirname(os.path.abspath(__file__)), "dashboards-custom", "vendored")

# The agentgateway board's guardrail row repeats the runtime board's "Guardrail checks"
# panel: dropped so each panel exists once.
GATEWAY_DUPLICATE_ROWS = ("Guardrails — what the secret / PII filters are catching",)


def _vendored(name):
    with open(os.path.join(VENDORED, name)) as f:
        return json.load(f)


def ai():
    d = Dash(UIDS["ai"], "AI / Gateway & Runtime",
             "The platform's AI plane end to end: agent runs (outcome, duration, steps), models (latency, errors, "
             "tokens, fallbacks), the seven MCP domain servers' tool calls, the agentgateway data plane (status, "
             "guardrails, shed load, xDS), circuit breakers, k8sgpt's explanations and the runtime's pods — then the "
             "gateway's own detail: LLM cost and time-to-first-token per model and MCP federation. Replaces 'Adhar "
             "AI' and 'Adhar AI Gateway (agentgateway)'.",
             tags("AI", "ai", "agentgateway"),
             [ds_var(), qvar("namespace", "Gateway namespace", "label_values(agentgateway_build_info, namespace)")],
             links=links("AI"), collapse={"At a glance"})
    d.embed(_vendored("adhar-ai.json"), var_map={"DS_PROMETHEUS": "datasource"})
    d.embed(_vendored("agentgateway.json"), row="Gateway detail", skip_rows=GATEWAY_DUPLICATE_ROWS)
    return d


# ---------------------------------------------------------------------------------------------
# AI / Model Serving
# ---------------------------------------------------------------------------------------------

# The serving targets: one ServiceMonitor job per Model, named after its Service.
JOB = 'job=~"model-.+"'
M = 'model=~"$model"'
# Models served through the gateway under the platform's own prefix (contract: `local/`).
LOCAL = 'gen_ai_request_model=~"local/.*"'
RI = "[$__rate_interval]"


def _both(vllm, llamacpp):
    """One per-model series from whichever engine serves the model. Each side is
    empty when no model runs that engine, and `or` keeps the side that exists."""
    return f"({vllm}) or ({llamacpp})"


def models():
    d = Dash(UIDS["ai-models"], "AI / Model Serving",
             "The platform's self-hosted models (Model XRs from ai/adhar-models): which are up and where they run "
             "(node, CPU or GPU), per-model generation and prompt throughput, time to first token and latency "
             "percentiles, queue depth, KV-cache use and errors — for vLLM (GPU) and llama.cpp (CPU) alike — and the "
             "gateway's view of the same models: requests, tokens and cost per model. llama.cpp publishes no latency "
             "histogram, KV-cache gauge or error counter, so for a llama.cpp model those come from the gateway rows.",
             tags("AI", "ai", "models", "vllm", "llama.cpp"),
             [ds_var(), qvar("model", "Model", f"label_values(up{{{JOB}}}, model)")],
             links=links("AI"), collapse={"At a glance"})

    # ---- At a glance ----------------------------------------------------------------------
    d.row("At a glance")
    d.line(4,
           (stat("Models up", "Model servers whose /metrics answered on the last scrape. Fewer than the Models "
                 "you declared means one is starting, crash-looping or Pending for room on the models pool.",
                 [f"count(up{{{JOB},{M}}} == 1) or vector(0)"], th=steps((RED, None), (GREEN, 1))), 4),
           (stat("Models down", "Model servers Prometheus could not scrape. Any value above 0 is an outage of "
                 "that model; the gateway falls back to the next model in the route.",
                 [f"count(up{{{JOB},{M}}} == 0) or vector(0)"], th=OK_BAD), 4),
           (stat("Generation tokens / s", "Output tokens produced per second across the selected models "
                 "(vLLM generation_tokens + llama.cpp tokens_predicted).",
                 [f"(sum(rate(vllm:generation_tokens_total{{{M}}}{RI})) or vector(0)) + "
                  f"(sum(rate(llamacpp:tokens_predicted_total{{{M}}}{RI})) or vector(0))"],
                 unit="short", decimals=1, graph="area"), 4),
           (stat("Waiting requests", "Requests queued in the engines (vLLM num_requests_waiting + llama.cpp "
                 "requests_deferred). Sustained non-zero means the model is saturated: add replicas or a "
                 "bigger node.",
                 [f"(sum(vllm:num_requests_waiting{{{M}}}) or vector(0)) + "
                  f"(sum(llamacpp:requests_deferred{{{M}}}) or vector(0))"],
                 th=OK_WARN_BAD, graph="area"), 4),
           (stat("Gateway requests / s (local models)", "LLM requests per second agentgateway sent to the "
                 "platform's own models (gen_ai_request_model local/*), every engine.",
                 [f"sum(rate(agentgateway_gen_ai_server_request_duration_count{{{LOCAL}}}{RI})) or vector(0)"],
                 unit="reqps", decimals=2, graph="area"), 4),
           (stat("GPUs in the cluster", "nvidia.com/gpu allocatable across all nodes (kube-state-metrics). 0 "
                 "means every model runs on CPU with llama.cpp.",
                 [f'sum(kube_node_status_allocatable{{job="kube-state-metrics",resource="nvidia_com_gpu"}}) or vector(0)'],
                 decimals=0), 4))
    d.line(6,
           (timeline("Model up / down", "Scrape health of every model server over time; red is a model that "
                     "stopped answering.",
                     [(f"max by (model) (up{{{JOB},{M}}})", "{{model}}")],
                     vmap((0, "Down", "red"), (1, "Up", "green"))), 12),
           (table("Placement — where each model runs", "Each serving pod, the node it runs on, and whether "
                  "that node offers GPUs (nvidia.com/gpu allocatable > 0). Models land on the `models` node pool "
                  "(adhar.io/node-pool=models); GPU means vLLM, CPU means llama.cpp.",
                  [(f'label_replace(max by (model, pod, node) (up{{{JOB},{M}}}) and on (node) '
                    f'(max by (node) (kube_node_status_allocatable{{job="kube-state-metrics",resource="nvidia_com_gpu"}}) > 0), '
                    f'"accelerator", "GPU", "", "") or label_replace(max by (model, pod, node) (up{{{JOB},{M}}}), '
                    f'"accelerator", "CPU", "", "")', "")],
                  [("model", "Model", None, None), ("pod", "Pod", None, None), ("node", "Node", None, None),
                   ("accelerator", "Runs on", None, None),
                   ("Value", "Up", None, {"cell": "color-background",
                                          "mappings": vmap((0, "Down", "red"), (1, "Up", "green"))})],
                  hide=("Time",)), 12))

    # ---- Throughput -------------------------------------------------------------------------
    d.row("Throughput — tokens per second, per model")
    d.line(8,
           (ts("Generation tokens / s by model", "Output tokens produced per second by each model.",
               [(_both(f"sum by (model) (rate(vllm:generation_tokens_total{{{M}}}{RI}))",
                       f"sum by (model) (rate(llamacpp:tokens_predicted_total{{{M}}}{RI}))"), "{{model}}")],
               unit="short", decimals=1), 12),
           (ts("Prompt tokens / s by model", "Prompt (prefill) tokens processed per second. llama.cpp counts "
               "only tokens it had to compute; its cache hits are in the KV row.",
               [(_both(f"sum by (model) (rate(vllm:prompt_tokens_total{{{M}}}{RI}))",
                       f"sum by (model) (rate(llamacpp:prompt_tokens_total{{{M}}}{RI}))"), "{{model}}")],
               unit="short", decimals=1), 12))

    # ---- Latency ----------------------------------------------------------------------------
    d.row("Latency — time to first token and request duration")
    d.line(8,
           (ts("Time to first token (vLLM) p50 / p95", "From the request reaching the engine to its first "
               "output token, per model. vLLM only; llama.cpp's is in the gateway panel beside this one.",
               [(f"histogram_quantile(0.50, sum by (le, model) (rate(vllm:time_to_first_token_seconds_bucket{{{M}}}{RI})))", "{{model}} p50"),
                (f"histogram_quantile(0.95, sum by (le, model) (rate(vllm:time_to_first_token_seconds_bucket{{{M}}}{RI})))", "{{model}} p95")],
               unit="s"), 12),
           (ts("Time to first token at the gateway p50 / p95 (every engine)", "agentgateway's measurement of "
               "the same, for every local model including llama.cpp: queueing at the model counts.",
               [(f"histogram_quantile(0.50, sum by (le, gen_ai_request_model) (rate(agentgateway_gen_ai_server_time_to_first_token_bucket{{{LOCAL}}}{RI})))", "{{gen_ai_request_model}} p50"),
                (f"histogram_quantile(0.95, sum by (le, gen_ai_request_model) (rate(agentgateway_gen_ai_server_time_to_first_token_bucket{{{LOCAL}}}{RI})))", "{{gen_ai_request_model}} p95")],
               unit="s"), 12))
    d.line(8,
           (ts("End-to-end latency (vLLM) p50 / p95 / p99", "Whole request in the engine, queue included.",
               [(f"histogram_quantile({q}, sum by (le, model) (rate(vllm:e2e_request_latency_seconds_bucket{{{M}}}{RI})))", "{{model}} p" + str(int(q * 100)))
                for q in (0.5, 0.95, 0.99)], unit="s"), 8),
           (ts("Request duration at the gateway p50 / p95 (every engine)", "agentgateway's request duration "
               "for each local model.",
               [(f"histogram_quantile({q}, sum by (le, gen_ai_request_model) (rate(agentgateway_gen_ai_server_request_duration_bucket{{{LOCAL}}}{RI})))", "{{gen_ai_request_model}} p" + str(int(q * 100)))
                for q in (0.5, 0.95)], unit="s"), 8),
           (ts("Time per output token", "Seconds per generated token: vLLM's inter-token latency p50, and "
               "llama.cpp's generation time divided by tokens generated (an average — llama.cpp has no "
               "histogram).",
               [(f"histogram_quantile(0.50, sum by (le, model) (rate(vllm:inter_token_latency_seconds_bucket{{{M}}}{RI})))", "{{model}} (vLLM p50)"),
                (f"sum by (model) (rate(llamacpp:tokens_predicted_seconds_total{{{M}}}{RI})) / "
                 f"sum by (model) (rate(llamacpp:tokens_predicted_total{{{M}}}{RI}))", "{{model}} (llama.cpp avg)")],
               unit="s"), 8))

    # ---- Queue & cache ------------------------------------------------------------------------
    d.row("Queue depth and KV cache")
    d.line(8,
           (ts("Running and waiting requests", "Requests being decoded and requests queued, per model. Waiting "
               "that does not drain is a saturated model.",
               [(f"sum by (model) (vllm:num_requests_running{{{M}}})", "{{model}} running"),
                (f"sum by (model) (vllm:num_requests_waiting{{{M}}})", "{{model}} waiting"),
                (f"sum by (model) (llamacpp:requests_processing{{{M}}})", "{{model}} running"),
                (f"sum by (model) (llamacpp:requests_deferred{{{M}}})", "{{model}} waiting")],
               overrides=[ov_dashed(".* waiting", RED)]), 8),
           (ts("KV-cache use (vLLM)", "Share of the GPU KV cache in use. Near 100% vLLM preempts requests "
               "(recomputes them) — see preemptions. llama.cpp publishes no equivalent.",
               [(f"max by (model) (vllm:kv_cache_usage_perc{{{M}}}) * 100", "{{model}}")],
               unit="percent", min=0, max=100, th=steps((GREEN, None), (AMBER, 85), (RED, 95))), 8),
           (ts("Prompt cache reuse", "Share of prompt tokens served from cache instead of computed: vLLM's "
               "prefix cache hits / queries, llama.cpp's cached prompt tokens / all prompt tokens.",
               [(f"sum by (model) (rate(vllm:prefix_cache_hits_total{{{M}}}{RI})) / "
                 f"sum by (model) (rate(vllm:prefix_cache_queries_total{{{M}}}{RI}))", "{{model}} (vLLM)"),
                (f"sum by (model) (rate(llamacpp:prompt_tokens_cached_total{{{M}}}{RI})) / "
                 f"(sum by (model) (rate(llamacpp:prompt_tokens_cached_total{{{M}}}{RI})) + "
                 f"sum by (model) (rate(llamacpp:prompt_tokens_total{{{M}}}{RI})))", "{{model}} (llama.cpp)")],
               unit="percentunit", min=0, max=1), 8))

    # ---- Errors -----------------------------------------------------------------------------
    d.row("Errors and restarts")
    d.line(8,
           (ts("Finished requests by reason (vLLM)", "Why vLLM finished each request: stop and length are "
               "normal; abort is the client leaving; error is an internal failure (a 500); repetition is the "
               "model looping.",
               [(f"sum by (model, finished_reason) (rate(vllm:request_success_total{{{M}}}{RI}))",
                 "{{model}} {{finished_reason}}")],
               unit="reqps", overrides=[ov_color(".* error", RED), ov_color(".* abort", AMBER)]), 8),
           (ts("Preemptions / s (vLLM)", "Requests vLLM evicted from the KV cache and must recompute: the cache "
               "is too small for the concurrency.",
               [(f"sum by (model) (rate(vllm:num_preemptions_total{{{M}}}{RI}))", "{{model}}")],
               unit="short"), 8),
           (ts("Model container restarts (1h)", "Restarts of each model server's containers: OOM kills on a CPU "
               "node, a failed model download, a GPU driver fault.",
               [("sum by (model) (increase(kube_pod_container_status_restarts_total{job=\"kube-state-metrics\",namespace=\"adhar-system\"}[1h]) "
                 f"* on (namespace, pod) group_left (model) max by (namespace, pod, model) (up{{{JOB},{M}}}))",
                 "{{model}}")],
               unit="short", decimals=0), 8))

    # ---- Gateway --------------------------------------------------------------------------
    d.row("Gateway — requests, tokens and cost per model")
    d.line(8,
           (ts("Requests / s by model", "LLM requests agentgateway completed per model, local and hosted.",
               [(f"sum by (gen_ai_request_model) (rate(agentgateway_gen_ai_server_request_duration_count{RI}))",
                 "{{gen_ai_request_model}}")], unit="reqps"), 8),
           (ts("Tokens / s by model and direction", "Input and output tokens per model as the gateway counted "
               "them (the same numbers budgets are charged in).",
               [(f"sum by (gen_ai_request_model, gen_ai_token_type) (rate(agentgateway_gen_ai_client_token_usage_sum{RI}))",
                 "{{gen_ai_request_model}} {{gen_ai_token_type}}")], unit="short"), 8),
           (ts("Cost by model (USD per interval)", "Realised API spend per model from agentgateway's cost "
               "catalog. Self-hosted local/* models cost no API spend and stay at 0 — the point of running them.",
               [(f"sum by (gen_ai_request_model) (increase(agentgateway_gen_ai_client_cost_usd_total{RI}))",
                 "{{gen_ai_request_model}}")], unit="currencyUSD", decimals=4), 8))
    return d


DASHBOARDS = [
    ("ai", "AI", ai),
    ("ai-models", "AI", models),
]
