#!/usr/bin/env bash
# Prove the Kyverno policies the stack ships against their fixtures: every
# `kyverno-test.yaml` under platform/stack/packages (a package's `policy-tests/`)
# and platform/controlplane/policy-tests (the policies compositions emit) is run with the kyverno CLI the platform's admission controller matches.
#
#   make policy-test                 # downloads the pinned CLI into bin/ once
#   KYVERNO=/path/to/kyverno hack/policy-test.sh [dir ...]
#
# Why this wraps `kyverno test` instead of trusting its exit code: the CLI counts
# two kinds of assertion that never ran as PASSED —
#   * a policy Kyverno refuses to load ("Invalid Policy", e.g. a rule-level
#     message that reads a foreach `element`): every expected result is reported
#     as a skip and the run exits 0;
#   * an expected result for a rule or resource the policy never evaluated (a rule
#     name with a typo, a Pod-controller rule Kyverno did not generate) is
#     reported "Excluded" and counted as a pass.
# So every row must come back Pass with reason Ok, except an expected `skip`,
# which may legitimately be "Excluded" (an excluded subject reads exactly so).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
LOCALBIN="${LOCALBIN:-${ROOT}/bin}"
# The admission controller the platform deploys (security/kyverno, chart 3.10.0).
KYVERNO_VERSION="${KYVERNO_VERSION:-v1.20.0}"
KYVERNO="${KYVERNO:-${LOCALBIN}/kyverno}"

install_kyverno() {
  local target="${LOCALBIN}/kyverno-${KYVERNO_VERSION}"
  if [ ! -x "${target}" ]; then
    local os arch asset url work
    os="$(uname -s | tr '[:upper:]' '[:lower:]')"
    case "$(uname -m)" in
      arm64 | aarch64) arch=arm64 ;;
      x86_64 | amd64) arch=x86_64 ;;
      *) echo "policy-test: no kyverno CLI build for $(uname -m)" >&2; exit 1 ;;
    esac
    asset="kyverno-cli_${KYVERNO_VERSION}_${os}_${arch}.tar.gz"
    url="https://github.com/kyverno/kyverno/releases/download/${KYVERNO_VERSION}"
    work="$(mktemp -d)"
    trap 'rm -rf "${work}"' RETURN
    echo "policy-test: downloading kyverno CLI ${KYVERNO_VERSION} (${os}/${arch})"
    curl -fsSL -o "${work}/${asset}" "${url}/${asset}"
    curl -fsSL -o "${work}/checksums.txt" "${url}/checksums.txt"
    (cd "${work}" && grep " ${asset}\$" checksums.txt | shasum -a 256 -c - >/dev/null) || {
      echo "policy-test: ${asset} does not match the release checksums" >&2
      exit 1
    }
    tar -xzf "${work}/${asset}" -C "${work}" kyverno
    mkdir -p "${LOCALBIN}"
    mv "${work}/kyverno" "${target}"
    chmod +x "${target}"
  fi
  ln -sf "${target}" "${LOCALBIN}/kyverno"
}

if [ "${KYVERNO}" = "${LOCALBIN}/kyverno" ]; then
  install_kyverno
fi
# Not `| head -1`: under pipefail the CLI's SIGPIPE would end the script here.
version="$("${KYVERNO}" version 2>/dev/null || true)"
echo "${version%%$'\n'*}"

if [ "$#" -gt 0 ]; then
  dirs=("$@")
else
  dirs=()
  while IFS= read -r f; do dirs+=("$(dirname "${f}")"); done < <(
    # platform/controlplane/policy-tests: the policies the control plane COMPOSES
    # per XR (compositions/compliancepolicy, compositions/policy), rendered.
    find "${ROOT}/platform/stack/packages" "${ROOT}/platform/controlplane/policy-tests" -name kyverno-test.yaml -not -path '*/.git/*' | sort
  )
fi
if [ "${#dirs[@]}" -eq 0 ]; then
  echo "policy-test: no kyverno-test.yaml under platform/stack/packages" >&2
  exit 1
fi

# Checks one directory's CLI output against its kyverno-test.yaml (stdin: output).
read -r -d '' CHECK <<'PYEOF' || true
import json
import os
import sys

import yaml

test_file, code, rel = sys.argv[1], int(sys.argv[2]), sys.argv[3]  # argv[0] is "-c"
out = sys.stdin.read()

# The expected rows, in the order the CLI reports them: one per resource of
# each result entry.
spec = yaml.safe_load(open(test_file))
expected = []
for r in spec.get("results") or []:
    for res in r.get("resources") or []:
        # A generating policy's expectation is reported once per resource it
        # GENERATED (the row names the generated object, not the trigger), so it
        # stands for one row per document of its generatedResource file.
        if r.get("generatedResource"):
            path = os.path.join(os.path.dirname(test_file), r["generatedResource"])
            for doc in yaml.safe_load_all(open(path)):
                if doc:
                    expected.append((r["policy"], r.get("rule", ""), doc["metadata"]["name"], r["result"], r.get("operation", "CREATE")))
            continue
        expected.append((r["policy"], r.get("rule", ""), res, r["result"], r.get("operation", "CREATE")))

start = out.find("\n[")
if start < 0:
    print(f"FAIL {rel}: kyverno test printed no results (exit {code})\n{out}")
    sys.exit(1)
rows, _ = json.JSONDecoder().raw_decode(out[start + 1:])

# A CEL policy that matches only Pods is evaluated against a pod controller as
# TWO policies of one name: itself, which does not match a Deployment, and the
# variant Kyverno generates for controllers, which does. The 1.20 CLI prints a
# row for each, the first an "Excluded" one with no rule. That row is noise
# beside its evaluated twin and is dropped; a resource with ONLY the Excluded
# row was never evaluated and keeps it, so it still cannot pass for a `pass`.
collapsed, i = [], 0
while i < len(rows):
    j = i
    while j < len(rows) and (rows[j].get("POLICY"), rows[j].get("RESOURCE")) == (rows[i].get("POLICY"), rows[i].get("RESOURCE")):
        j += 1
    group = rows[i:j]
    if any(r.get("REASON") != "Excluded" for r in group):
        group = [r for r in group if r.get("REASON") != "Excluded" or r.get("RULE")]
    collapsed += group
    i = j
rows = collapsed

messages = {}
messages_file = os.path.join(os.path.dirname(test_file), "kyverno-messages.yaml")
if os.path.exists(messages_file):
    messages = yaml.safe_load(open(messages_file)) or {}

# An ImageValidatingPolicy that does not apply to a resource (an excluded
# namespace, a kind it does not match) leaves NO engine response, and the 1.20
# CLI reports an expected `skip` for it as a failed "Not found" row — the only
# way it can say "skipped" (the 1.19 CLI does the same for a GeneratingPolicy).
# The same row is what a misspelt policy name or a policy that failed to load
# produces, so it is accepted only for an `isImageValidatingPolicy` /
# `isGeneratingPolicy` expectation whose policy has an evaluated (Ok) row
# elsewhere in the same run: the name is right and the policy loaded. A
# misspelt RESOURCE produces no row at all and still fails the count below.
ivpol_skips = set()
for r in spec.get("results") or []:
    if (r.get("isImageValidatingPolicy") or r.get("isGeneratingPolicy")) and r["result"] == "skip":
        for res in r.get("resources") or []:
            ivpol_skips.add((r["policy"], res))
evaluated = {row.get("POLICY") for row in rows if row.get("RESULT") == "Pass" and row.get("REASON") == "Ok"}
def ivpol_skip(row, policy, res):
    return (row.get("REASON") == "Not found" and (policy, res) in ivpol_skips and policy in evaluated
            and row.get("POLICY") == policy and row.get("RESOURCE", "").endswith("/" + res))
tolerated = sum(1 for row, (policy, _, res, _, _) in zip(rows, expected) if ivpol_skip(row, policy, res))
failed_rows = sum(1 for row in rows if row.get("RESULT") != "Pass")

problems = []
# The CLI exits 1 when any row failed; when every failed row is a tolerated
# ImageValidatingPolicy skip, that exit is the CLI's, not the policy's.
if code != 0 and not (code == 1 and tolerated and failed_rows == tolerated):
    problems.append(f"kyverno test exited {code}")
if len(rows) != len(expected):
    problems.append(f"{len(rows)} results for {len(expected)} expectations")
for row, (policy, rule, res, want, op) in zip(rows, expected):
    if want == "skip" and ivpol_skip(row, policy, res):
        continue
    where = f"{policy}/{rule} {op} {res} (want {want})"
    # A CEL policy (policies.kyverno.io) has no named rules, so its expectations
    # carry no `rule`; the CLI then reports the rule column as "" (1.19) or as
    # "validation"/"mutation" for an evaluated row (1.20). Only a NAMED rule is
    # correlated.
    if row.get("POLICY") != policy or (rule and row.get("RULE") != rule) or not row.get("RESOURCE", "").endswith("/" + res):
        problems.append(f"cannot correlate {where} with {row.get('RESOURCE')} {row.get('RULE')}")
        continue
    reason = row.get("REASON")
    if row.get("RESULT") != "Pass":
        problems.append(f"{where}: {row.get('RESULT')} ({reason})")
    elif want in ("pass", "fail") and reason != "Ok":
        problems.append(f"{where}: never evaluated ({reason})")
    elif want == "skip" and reason not in ("Ok", "Excluded"):
        problems.append(f"{where}: {reason}")
    # WHICH validation refused it. A CEL policy reports one result per policy, so a
    # `fail` row no longer says which of its validations fired, and a resource that
    # trips the wrong one would pass. A suite that ships kyverno-messages.yaml
    # (policy -> resource -> the refusal's opening words) has every `fail` row of
    # that policy held to it; a missing entry is an error, never a silent gap.
    elif want == "fail" and policy in messages:
        prefix = (messages[policy] or {}).get(res)
        said = " ".join((row.get("Message") or "").split())
        if not prefix:
            problems.append(f"{where}: kyverno-messages.yaml names no refusal for it")
        elif not said.startswith(" ".join(prefix.split())):
            problems.append(f"{where}: refused with {said!r}, want it to start {prefix!r}")

if problems:
    print(f"FAIL {rel}")
    for p in problems:
        print(f"  - {p}")
    sys.exit(1)
print(f"ok   {rel} ({len(rows)} assertions)")
PYEOF

failed=0
for dir in "${dirs[@]}"; do
  rel="${dir#"${ROOT}/"}"
  set +e
  out="$("${KYVERNO}" test "${dir}" --remove-color --detailed-results -o json 2>&1)"
  code=$?
  set -e
  if ! python3 -c "${CHECK}" "${dir}/kyverno-test.yaml" "${code}" "${rel}" <<<"${out}"; then
    failed=1
  fi
done

if [ "${failed}" -ne 0 ]; then
  echo "policy-test: FAILED" >&2
  exit 1
fi
echo "policy-test: all policy tests passed"
