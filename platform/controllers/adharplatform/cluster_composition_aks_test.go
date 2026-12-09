package adharplatform

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The AKS composition composed `ManagedCluster` and `AgentPool` with one-item
// LISTS for every block. provider-azure-containerservice v2 has neither kind
// (it has KubernetesCluster and KubernetesClusterNodePool, with OBJECT blocks),
// and the composition refused to render without a resource group a DataPlane
// never supplies — so no Azure Cluster XR, composite DataPlanes included, ever
// composed anything (found 2026-12-10, before the first composite AKS run).

func aksClusterRequest(name, params string) map[string]any {
	xr := map[string]any{}
	_ = yaml.Unmarshal([]byte(`
apiVersion: platform.adhar.io/v1alpha1
kind: Cluster
metadata: {name: `+name+`, namespace: adhar-system}
spec:
  writeConnectionSecretToRef: {name: `+name+`-kubeconfig, namespace: adhar-system}
  parameters:
`+params), &xr)
	return map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": xr}, "resources": map[string]any{}}}
}

const aksDataPlaneParams = `
    provider: AZURE_AKS
    region: southeastasia
    version: "1.34"
    controlPlane: {endpointAccess: Public}
    nodePools: [{name: default, instanceType: Standard_D4ds_v5, count: 1}]
    displayName: aks-dp`

func TestTheAKSCompositionComposesWhatTheProviderAccepts(t *testing.T) {
	schemas := loadProviderSchemas(t)
	for name, c := range map[string]struct {
		params string
		want   []string
	}{
		// Exactly what the DataPlane controller builds (clusterFor).
		"a composite DataPlane's XR": {aksDataPlaneParams, []string{"KubernetesCluster", "ResourceGroup"}},
		"every optional parameter": {`
    provider: AZURE_AKS
    region: westeurope
    version: "1.34"
    deletionPolicy: Orphan
    tags: {team: shop}
    nodePools:
      - {name: system, instanceType: Standard_D4ds_v5, count: 2, osDiskSizeGb: 128, availabilityZones: ["1", "2"]}
      - {name: work, instanceType: Standard_E8ds_v5, count: 3, mode: User, publicIPNodePool: true, taints: [{key: gpu, value: "true", effect: NoSchedule}], labels: {tier: batch}}
    networkConfig: {podCidrBlock: 10.244.0.0/16, serviceCidrBlock: 10.0.0.0/16, dnsServiceIP: 10.0.0.10}
    controlPlane: {identity: {type: UserAssigned, userAssignedIdentityIDs: [/subscriptions/x/id]}}
    providerSettings:
      azure:
        resourceGroupName: shop-rg
        dnsPrefix: shop
        networkPlugin: kubenet
        networkPolicy: calico
        outboundType: loadBalancer
        loadBalancerSku: standard
        enableAzureRBAC: true
        aadProfile: {adminGroupObjectIDs: [g1], tenantId: t1}
        authorizedIPRanges: ["1.2.3.4/32"]
        enableAzurePolicy: true
        enableOmsAgent: true
        logAnalyticsWorkspaceId: /subscriptions/x/ws
        addonProfiles: {httpApplicationRouting: {enabled: true}}
        autoScalerProfile: {scaleDownDelayAfterAdd: 10m, scaleDownUnneededTime: 10m}`, []string{"KubernetesCluster", "KubernetesClusterNodePool"}},
	} {
		docs := renderCompositionSteps(t, aksClusterRequest("aks-dp", c.params), "compositions", "cluster", "azure-aks.yaml")
		checked := map[string]bool{}
		for _, d := range docs {
			gv, _ := d["apiVersion"].(string)
			kind, _ := d["kind"].(string)
			if !strings.Contains(gv, "azure") {
				continue
			}
			s, ok := schemas[gv+"/"+kind]
			if !ok {
				t.Errorf("%s: composed %s %s, which the installed Azure providers do not serve", name, gv, kind)
				continue
			}
			checked[kind] = true
			for _, e := range schemaErrors("spec", d["spec"], s.Spec) {
				t.Errorf("%s: composed %s %s", name, kind, e)
			}
		}
		for _, k := range c.want {
			if !checked[k] {
				t.Errorf("%s: the composition composed no %s to validate", name, k)
			}
		}
	}
}

// A DataPlane names no resource group, and AKS cannot be created without one:
// the composition creates its own and the cluster selects it; a given group
// is used as is and none is composed.
func TestTheAKSClusterGetsAResourceGroup(t *testing.T) {
	docs := renderCompositionSteps(t, aksClusterRequest("aks-dp", aksDataPlaneParams), "compositions", "cluster", "azure-aks.yaml")
	var rg, cluster map[string]any
	for _, d := range docs {
		switch d["kind"] {
		case "ResourceGroup":
			rg = d
		case "KubernetesCluster":
			cluster = d
		}
	}
	if rg == nil || dig(rg, "metadata", "annotations", "crossplane.io/external-name") != "aks-dp-rg" || dig(rg, "spec", "forProvider", "location") != "southeastasia" {
		t.Fatalf("no resource group aks-dp-rg in the XR's region composed: %v", rg)
	}
	if cluster == nil || dig(cluster, "spec", "forProvider", "resourceGroupNameSelector", "matchControllerRef") != true ||
		dig(cluster, "spec", "forProvider", "dnsPrefix") != "aks-dp" {
		t.Fatalf("the cluster does not select its own resource group or lacks a dnsPrefix: %v", dig(cluster, "spec", "forProvider"))
	}

	docs = renderCompositionSteps(t, aksClusterRequest("shop", aksDataPlaneParams+`
    providerSettings: {azure: {resourceGroupName: shop-rg}}`), "compositions", "cluster", "azure-aks.yaml")
	for _, d := range docs {
		if d["kind"] == "ResourceGroup" {
			t.Fatal("a resource group was composed although the XR names one")
		}
		if d["kind"] == "KubernetesCluster" && dig(d, "spec", "forProvider", "resourceGroupName") != "shop-rg" {
			t.Fatalf("the named resource group did not reach the cluster: %v", dig(d, "spec", "forProvider"))
		}
	}
}
