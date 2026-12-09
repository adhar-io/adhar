#!/usr/bin/env python3
"""A fake kubectl for TestTheObservabilityTenancyVerifierProvesIsolation.

It serves `kubectl get` from objects.json (the stack's real manifests, plus the
reconciler's real output, written by the Go test) and turns `kubectl exec
deploy/<probe> -c <container> -- python3 -c <client> <url> <headers…>` into a
LOCAL run of the verifier's own HTTP client against the test's HTTP server:
the cluster URL's host:port travels as the X-Fake-Upstream header, so the Go
handler answers as Mimir, Loki, Tempo or Grafana would.

Every invocation is appended to calls.log, so the test can assert the verifier
never writes (no apply/patch/delete/run/create) and never reads a Secret.
"""
import json
import os
import re
import subprocess
import sys

FAKE = os.environ["FAKE_KUBE_DIR"]

KINDS = {
    "configmap": "ConfigMap", "configmaps": "ConfigMap", "cm": "ConfigMap",
    "service": "Service", "services": "Service", "svc": "Service",
    "deployment": "Deployment", "deployments": "Deployment", "deploy": "Deployment",
    "prometheus": "Prometheus", "prometheuses": "Prometheus",
    "prometheusrule": "PrometheusRule", "prometheusrules": "PrometheusRule",
    "ciliumnetworkpolicies.cilium.io": "CiliumNetworkPolicy",
    "ciliumnetworkpolicy": "CiliumNetworkPolicy", "ciliumnetworkpolicies": "CiliumNetworkPolicy",
    "namespace": "Namespace", "namespaces": "Namespace", "ns": "Namespace",
    "pod": "Pod", "pods": "Pod",
}


def die(msg, code=1):
    sys.stderr.write(msg + "\n")
    sys.exit(code)


def main(argv):
    with open(os.path.join(FAKE, "calls.log"), "a") as fh:
        fh.write(json.dumps(argv) + "\n")
    args, namespace, i = [], None, 0
    while i < len(argv):
        a = argv[i]
        if a in ("--context", "-n", "--namespace"):
            if a != "--context":
                namespace = argv[i + 1]
            i += 2
            continue
        if a.startswith("--context=") or a.startswith("--namespace="):
            i += 1
            continue
        if a == "--":
            args.extend(argv[i:])
            break
        args.append(a)
        i += 1

    objects = json.load(open(os.path.join(FAKE, "objects.json")))

    if args[:2] == ["config", "current-context"]:
        print("fake")
        return 0
    if args[:2] == ["config", "view"]:
        sys.stdout.write("https://fake.invalid:6443")
        return 0

    if args and args[0] == "exec":
        target, container = args[1], args[args.index("-c") + 1]
        cmd = args[args.index("--") + 1:]
        kind, _, name = target.partition("/")
        dep = next((o for o in objects if o["kind"] == "Deployment" and o["metadata"]["name"] == name
                    and o["metadata"].get("namespace") == namespace), None)
        if KINDS.get(kind) != "Deployment" or dep is None:
            die(f'Error from server (NotFound): deployments.apps "{name}" not found')
        if container not in [c["name"] for c in dep["spec"]["template"]["spec"]["containers"]]:
            die(f"error: container {container} not found in pod")
        if cmd[:2] != ["python3", "-c"]:
            die(f"unexpected exec: {cmd}")
        client, url, headers = cmd[2], cmd[3], cmd[4:]
        m = re.match(r"^http://([^/:]+)(?::(\d+))?(/.*)?$", url)
        if not m:
            die(f"unexpected URL {url}")
        upstream = f"{m.group(1)}:{m.group(2) or '80'}"
        env = dict(os.environ, GRAFANA_ADMIN_USER="fake-admin", GRAFANA_ADMIN_PASSWORD="fake-password")
        run = subprocess.run(["python3", "-c", client, os.environ["FAKE_HTTP"] + (m.group(3) or "/"), *headers,
                              f"X-Fake-Upstream: {upstream}"], env=env)
        return run.returncode

    if args and args[0] == "get":
        kind = KINDS.get(args[1])
        if kind is None:
            die(f'error: the server doesn\'t have a resource type "{args[1]}"')
        rest = args[2:]
        name = rest[0] if rest and not rest[0].startswith("-") else None
        selector = rest[rest.index("-l") + 1] if "-l" in rest else None
        output = rest[rest.index("-o") + 1] if "-o" in rest else ""
        all_namespaces = "-A" in rest
        cluster_scoped = kind == "Namespace"
        matches = [o for o in objects if o["kind"] == kind
                   and (cluster_scoped or all_namespaces or o["metadata"].get("namespace") == namespace)]
        if selector:
            want = dict(kv.split("=", 1) for kv in selector.split(","))
            matches = [o for o in matches
                       if all((o["metadata"].get("labels") or {}).get(k) == v for k, v in want.items())]
        if name is not None:
            found = [o for o in matches if o["metadata"]["name"] == name]
            if not found:
                die(f'Error from server (NotFound): {args[1]} "{name}" not found')
            print(json.dumps(found[0]))
            return 0
        if output == "name":
            for o in matches:
                print(f"{kind.lower()}/{o['metadata']['name']}")
            return 0
        print(json.dumps({"apiVersion": "v1", "kind": "List", "items": matches}))
        return 0

    die(f"fake kubectl: unsupported {argv}", 2)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
