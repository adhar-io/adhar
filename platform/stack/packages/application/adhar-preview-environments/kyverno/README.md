# Kyverno half of preview environments

Applied by the `preview-environments-kyverno` ApplicationSet element, separate
from `preview-environments` so previews work without Kyverno (the local
curated core turns Kyverno off). Requires the `kyverno` package:

- `10-preview-guardrails.yaml` — the GeneratingPolicy (a ClusterPolicy before
  the Kyverno 1.20 migration) that fences `preview-*` namespaces with a
  ResourceQuota and a LimitRange.
