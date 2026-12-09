Trimmed `spec` schemas (descriptions and CEL rules removed) of provider CRDs the
cluster compositions compose, taken from a live cluster running
`xpkg.crossplane.io/crossplane-contrib/provider-gcp-container:v2.0.0`
(2026-12-09), and of `provider-azure-containerservice:v2.0.0` and
`provider-family-azure:v2.8.0` (2026-12-10, the AKS composition). `cluster_composition_schema_test.go` renders the compositions and
validates every composed resource against these, so a field the provider would
reject under strict decoding fails a unit test instead of composing nothing.

Refresh after a provider bump:

    kubectl get crd <name> -o json | jq '<the filter in that test's header>'
