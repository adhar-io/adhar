#!/usr/bin/env python3
"""Post-render for the APISIX chart (see generate-manifests.sh for the why).

Reads `helm template` output, refuses what must never ship, applies the
platform's settings, and prints the result. Requires PyYAML.
"""
import sys

import yaml

GATEWAY_API_GROUP = "gateway.networking.k8s.io"
APISIX_GROUP = "apisix.apache.org"

# Every kind the chart may render; anything else stops the generator so a new
# chart version is reviewed instead of shipped.
ALLOWED = {
    "CustomResourceDefinition", "ServiceAccount", "ConfigMap", "ClusterRole",
    "ClusterRoleBinding", "Role", "RoleBinding", "Service", "Deployment",
    "IngressClass", "GatewayProxy", "ServiceMonitor",
}

WAVES = {
    "CustomResourceDefinition": "-5",
    "Deployment": "2",
    "GatewayProxy": "3",
}


def fail(msg):
    sys.exit(f"apisix/generate-manifests.sh: REFUSING to write install.yaml: {msg}")


def main(path):
    docs = [d for d in yaml.safe_load_all(open(path)) if d]
    out = []
    for d in docs:
        kind, name = d["kind"], d["metadata"]["name"]
        if kind == "Secret":
            fail(f"the chart rendered Secret/{name}: admin keys come from "
                 "manifests/admin-credentials.yaml (apisix.admin.credentials.secretName), "
                 "etcd runs without auth (externalEtcd.user empty)")
        if kind in ("ValidatingWebhookConfiguration", "MutatingWebhookConfiguration"):
            fail(f"the chart rendered {kind}/{name}: ingress-controller.webhook.enabled must stay "
                 "false (a render-time certificate would commit its private key)")
        if kind == "StatefulSet":
            fail(f"the chart rendered StatefulSet/{name}: etcd.enabled must stay false "
                 "(the package runs its own member, manifests/etcd.yaml)")
        if kind == "CustomResourceDefinition":
            group = d["spec"]["group"]
            if group == GATEWAY_API_GROUP:
                fail(f"the chart rendered the Gateway API CRD {name}: those belong to the "
                     "bootstrap (ingress-controller.crds.gatewayAPI.enabled must stay false)")
            if group != APISIX_GROUP:
                fail(f"unexpected CRD {name} in group {group}")
        if kind not in ALLOWED:
            fail(f"unexpected {kind}/{name}: review it and extend ALLOWED on purpose")

        if d["metadata"].get("annotations") is None:
            d["metadata"]["annotations"] = {}
        if not d["metadata"]["annotations"]:
            del d["metadata"]["annotations"]
        wave = WAVES.get(kind)
        if wave:
            d["metadata"].setdefault("annotations", {})["argocd.argoproj.io/sync-wave"] = wave
        if kind == "CustomResourceDefinition":
            # Large CRDs: server-side apply is the appset default; never prune a
            # CRD (it would delete every team's ApisixRoute with it).
            d["metadata"]["annotations"]["argocd.argoproj.io/sync-options"] = "Prune=false"

        if kind == "Deployment":
            spec = d["spec"]["template"]["spec"]
            spec["enableServiceLinks"] = False
            if spec.get("initContainers") is None:
                spec.pop("initContainers", None)
            for c in spec.get("containers", []) + spec.get("initContainers", []):
                image = c["image"]
                tag = image.rsplit(":", 1)[-1] if ":" in image.rsplit("/", 1)[-1] else ""
                if not tag or tag == "latest":
                    fail(f"{name}/{c['name']} image {image} is not pinned to a tag")
        out.append(d)

    names = {(d["kind"], d["metadata"]["name"]) for d in out}
    for required in (("Deployment", "apisix"), ("Deployment", "apisix-ingress-controller"),
                     ("GatewayProxy", "apisix-config"), ("ServiceMonitor", "apisix"),
                     ("Service", "apisix-gateway"), ("Service", "apisix-admin")):
        if required not in names:
            fail(f"expected {required[0]}/{required[1]} in the render")

    sys.stdout.write(yaml.safe_dump_all(out, sort_keys=False, default_flow_style=False, width=1000))


if __name__ == "__main__":
    main(sys.argv[1])
