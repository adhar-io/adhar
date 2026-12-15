Trimmed `spec` schemas (descriptions and CEL rules removed) of provider CRDs the
cluster compositions compose, taken from a live cluster running
`xpkg.crossplane.io/crossplane-contrib/provider-gcp-container:v2.0.0`
(2026-12-09), and of `provider-azure-containerservice:v2.0.0` and
`provider-family-azure:v2.8.0` (2026-12-10, the AKS composition), and — for the
EKS composition — of `provider-aws-{eks,ec2,iam}:v2.0.0` (2026-12-15, from
`package/crds/{eks,ec2,iam}.aws.m.upbound.io_*.yaml` at tag `v2.0.0` of
crossplane-contrib/provider-upjet-aws). `cluster_composition_schema_test.go`
(and `cluster_composition_{aks,eks}_test.go`) render the compositions and
validate every composed resource against these, so a field the provider would
reject under strict decoding fails a unit test instead of composing nothing.

Refresh after a provider bump:

    kubectl get crd <name> -o json | jq '<the filter in that test's header>'

or, from the provider's CRD YAML, keep the storage version's
`openAPIV3Schema.properties.spec` with every `description` and
`x-kubernetes-validations` removed.
