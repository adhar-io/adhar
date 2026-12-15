package adharplatform

import (
	"fmt"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The EKS composition had never composed anything a composite DataPlane could
// use (found 2026-12-15, before the first composite EKS run):
//
//   - vpcConfig, encryptionConfig and the node group's scalingConfig were
//     one-item LISTS, which provider-aws-eks v2's namespaced Cluster and
//     NodeGroup declare as OBJECTS, so the API server refused them;
//   - the EKS Cluster MR was asked for a connection Secret, and provider-aws-eks
//     v2's Cluster publishes no connection details at all: the kubeconfig the
//     DataPlane controller waits for comes only from a ClusterAuth;
//   - with no networkConfig.subnetIds (a DataPlane never sends any) the cluster
//     had no subnets and the node group selected subnets nothing composed;
//   - the cluster used EKS's default authentication (CONFIG_MAP, no access
//     entry for its creator), so the identity the controller bootstraps the
//     plane as had no way in.
//
// These render the composition the way function-go-templating does and
// validate every composed resource against provider-aws-{eks,ec2,iam} v2.0.0
// (testdata/provider-schemas).

func eksClusterRequest(name, params string) map[string]any {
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

// Exactly what the DataPlane controller builds (clusterFor).
const eksDataPlaneParams = `
    provider: AWS_EKS
    region: ap-southeast-2
    version: "1.34"
    controlPlane: {endpointAccess: Public}
    nodePools: [{name: default, instanceType: m6i.large, count: 2}]
    displayName: eks-syd`

func renderEKS(t *testing.T, params string) []map[string]any {
	t.Helper()
	return renderCompositionSteps(t, eksClusterRequest("eks-syd", params), "compositions", "cluster", "aws-eks.yaml")
}

// eksComposed indexes the composed resources by composition-resource-name.
func eksComposed(docs []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, d := range docs {
		ann, _ := dig(d, "metadata", "annotations").(map[string]any)
		if n, _ := ann["gotemplating.fn.crossplane.io/composition-resource-name"].(string); n != "" {
			out[n] = d
		}
	}
	return out
}

func TestTheEKSCompositionComposesWhatTheProviderAccepts(t *testing.T) {
	schemas := loadProviderSchemas(t)
	for name, c := range map[string]struct {
		params string
		want   []string
	}{
		"a composite DataPlane's XR": {eksDataPlaneParams, []string{
			"Cluster", "ClusterAuth", "NodeGroup", "Role", "VPC", "Subnet", "InternetGateway", "RouteTable", "Route", "RouteTableAssociation",
		}},
		"every optional parameter": {`
    provider: AWS_EKS
    region: us-east-1
    version: "1.34"
    deletionPolicy: Orphan
    tags: {team: payments}
    controlPlane:
      endpointAccess: PublicAndPrivate
      iamRoles: {clusterRoleARN: "arn:aws:iam::1:role/c", nodeRoleARN: "arn:aws:iam::1:role/n"}
    networkConfig: {subnetIds: [subnet-a, subnet-b]}
    providerSettings:
      aws: {encryptionConfigKeyArn: "arn:aws:kms:us-east-1:1:key/k", loggingTypes: [api, audit], securityGroupIds: [sg-1]}
    nodePools:
      - name: gpu
        instanceType: g5.xlarge
        count: 2
        minCount: 1
        maxCount: 4
        storageSize: 120Gi
        labels: {pool: gpu}
        tags: {cost: gpu}
        taints: [{key: gpu, value: "true", effect: NoSchedule}]
        spot: true`, []string{"Cluster", "ClusterAuth", "NodeGroup"}},
	} {
		checked := map[string]bool{}
		for _, d := range renderEKS(t, c.params) {
			gv, _ := d["apiVersion"].(string)
			kind, _ := d["kind"].(string)
			if !strings.Contains(gv, ".aws.m.upbound.io") {
				continue
			}
			s, ok := schemas[gv+"/"+kind]
			if !ok {
				t.Errorf("%s: composed %s %s, which has no schema under testdata/provider-schemas to validate it against", name, gv, kind)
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

// The identity that creates the cluster is its cluster-admin through an access
// entry: the DataPlane controller bootstraps the plane as exactly that identity
// (the platform's AWS credentials), and EKS's default — CONFIG_MAP, no creator
// entry — would leave it locked out of the cluster it just built.
func TestTheEKSClusterMakesItsCreatorAdmin(t *testing.T) {
	cluster := eksComposed(renderEKS(t, eksDataPlaneParams))["eks-cluster"]
	if cluster == nil {
		t.Fatal("no eks-cluster composed")
	}
	ac, _ := dig(cluster, "spec", "forProvider", "accessConfig").(map[string]any)
	if ac["bootstrapClusterCreatorAdminPermissions"] != true {
		t.Errorf("accessConfig.bootstrapClusterCreatorAdminPermissions = %v, want true (the provider's default is false)", ac["bootstrapClusterCreatorAdminPermissions"])
	}
	if ac["authenticationMode"] != "API_AND_CONFIG_MAP" {
		t.Errorf("accessConfig.authenticationMode = %v, want API_AND_CONFIG_MAP (access entries, aws-auth still honoured)", ac["authenticationMode"])
	}
}

// The kubeconfig the DataPlane controller waits for (<xr>-kubeconfig, in the
// XR's namespace) is published by a ClusterAuth bound to THIS XR's cluster;
// the EKS Cluster publishes nothing and must not claim the same Secret.
func TestTheEKSKubeconfigComesFromAClusterAuth(t *testing.T) {
	composed := eksComposed(renderEKS(t, eksDataPlaneParams))
	auth := composed["eks-cluster-auth"]
	if auth == nil || auth["kind"] != "ClusterAuth" {
		t.Fatalf("no ClusterAuth composed; nothing would ever publish eks-syd-kubeconfig (composed %v)", keysOfObjects(composed))
	}
	if got := dig(auth, "spec", "writeConnectionSecretToRef", "name"); got != "eks-syd-kubeconfig" {
		t.Errorf("the ClusterAuth writes %v, want eks-syd-kubeconfig (what the DataPlane controller reads)", got)
	}
	if dig(auth, "spec", "forProvider", "clusterNameSelector", "matchControllerRef") != true {
		t.Errorf("the ClusterAuth does not select this XR's cluster: %v", dig(auth, "spec", "forProvider"))
	}
	if dig(auth, "spec", "forProvider", "region") != "ap-southeast-2" {
		t.Errorf("the ClusterAuth's region is %v", dig(auth, "spec", "forProvider", "region"))
	}
	for name, d := range composed {
		if name != "eks-cluster-auth" && dig(d, "spec", "writeConnectionSecretToRef") != nil {
			t.Errorf("%s also writes a connection Secret; two writers of %v fight over it", name, dig(d, "spec", "writeConnectionSecretToRef", "name"))
		}
	}
}

// Without subnetIds the composition builds a two-AZ public network; each route
// table association names its OWN subnet (a selector resolves to its first
// match), and the cluster and node group use exactly those subnets.
func TestAnEKSDataPlaneGetsANetworkOfItsOwn(t *testing.T) {
	composed := eksComposed(renderEKS(t, eksDataPlaneParams))
	zones := map[string]bool{}
	for i := 0; i < 2; i++ {
		sn := composed[fmt.Sprintf("eks-subnet-%d", i)]
		if sn == nil {
			t.Fatalf("no eks-subnet-%d composed", i)
		}
		zones[fmt.Sprint(dig(sn, "spec", "forProvider", "availabilityZone"))] = true
		if dig(sn, "spec", "forProvider", "mapPublicIpOnLaunch") != true {
			t.Errorf("eks-subnet-%d does not give nodes a public address; with no NAT gateway they could not reach the EKS endpoint", i)
		}
		labels, _ := dig(sn, "metadata", "labels").(map[string]any)
		rta := composed[fmt.Sprintf("eks-subnet-%d-routes", i)]
		sel, _ := dig(rta, "spec", "forProvider", "subnetIdSelector", "matchLabels").(map[string]any)
		if rta == nil || len(sel) == 0 || labels["adhar.io/eks-subnet"] != sel["adhar.io/eks-subnet"] {
			t.Errorf("eks-subnet-%d-routes does not select eks-subnet-%d by its index label (subnet labels %v, selector %v)", i, i, labels, sel)
		}
	}
	vpc := composed["eks-vpc"]
	if dig(vpc, "spec", "forProvider", "enableDnsSupport") != true || dig(vpc, "spec", "forProvider", "enableDnsHostnames") != true {
		t.Errorf("the VPC lacks DNS support/hostnames, without which EKS nodes never register: %v", dig(vpc, "spec", "forProvider"))
	}
	if !zones["ap-southeast-2a"] || !zones["ap-southeast-2b"] {
		t.Errorf("subnets in %v; EKS needs two availability zones", zones)
	}
	route := composed["eks-default-route"]
	if dig(route, "spec", "forProvider", "destinationCidrBlock") != "0.0.0.0/0" || dig(route, "spec", "forProvider", "gatewayIdSelector", "matchControllerRef") != true {
		t.Errorf("no default route through the internet gateway: %v", dig(route, "spec", "forProvider"))
	}
	for _, name := range []string{"eks-cluster", "eks-nodegroup-0"} {
		d := composed[name]
		path := []string{"spec", "forProvider", "subnetIdSelector", "matchLabels", "role"}
		if name == "eks-cluster" {
			path = []string{"spec", "forProvider", "vpcConfig", "subnetIdSelector", "matchLabels", "role"}
		}
		if dig(d, path...) != "eks-subnet" {
			t.Errorf("%s does not select the composed subnets: %v", name, dig(d, "spec", "forProvider"))
		}
	}

	// A node pool's own zones win over the <region>a/b default.
	composed = eksComposed(renderEKS(t, strings.Replace(eksDataPlaneParams, "count: 2}", "count: 2, availabilityZones: [ap-northeast-1a, ap-northeast-1c]}", 1)))
	if z := dig(composed["eks-subnet-1"], "spec", "forProvider", "availabilityZone"); z != "ap-northeast-1c" {
		t.Errorf("the second subnet is in %v, want the node pool's ap-northeast-1c", z)
	}

	// Given subnets, nothing of the network is composed and they are used as is.
	composed = eksComposed(renderEKS(t, eksDataPlaneParams+"\n    networkConfig: {subnetIds: [subnet-a, subnet-b]}"))
	for _, n := range []string{"eks-vpc", "eks-igw", "eks-subnet-0", "eks-default-route"} {
		if composed[n] != nil {
			t.Errorf("%s composed although the XR names its subnets", n)
		}
	}
	if got := fmt.Sprint(dig(composed["eks-cluster"], "spec", "forProvider", "vpcConfig", "subnetIds")); got != "[subnet-a subnet-b]" {
		t.Errorf("the cluster's subnets are %s", got)
	}
}

// EKS spells taint effects NO_SCHEDULE / NO_EXECUTE / PREFER_NO_SCHEDULE; the
// Kubernetes spelling the XRD takes is refused by the EKS API.
func TestEKSNodeGroupTaintsUseTheEKSSpelling(t *testing.T) {
	composed := eksComposed(renderEKS(t, strings.Replace(eksDataPlaneParams, "count: 2}",
		`count: 2, taints: [{key: a, effect: NoSchedule}, {key: b, effect: NoExecute}, {key: c, effect: PreferNoSchedule}]}`, 1)))
	taints, _ := dig(composed["eks-nodegroup-0"], "spec", "forProvider", "taint").([]any)
	var got []string
	for _, tt := range taints {
		got = append(got, fmt.Sprint(tt.(map[string]any)["effect"]))
	}
	if strings.Join(got, ",") != "NO_SCHEDULE,NO_EXECUTE,PREFER_NO_SCHEDULE" {
		t.Errorf("taint effects %v", got)
	}
}

// An unset version is left to EKS (its default), not sent as "".
func TestAnEKSClusterWithNoVersionSendsNone(t *testing.T) {
	cluster := eksComposed(renderEKS(t, strings.Replace(eksDataPlaneParams, `version: "1.34"`, `version: ""`, 1)))["eks-cluster"]
	if v, ok := dig(cluster, "spec", "forProvider").(map[string]any)["version"]; ok {
		t.Errorf("version %q sent; EKS refuses an empty version", v)
	}
}

// Tags reach every resource; a node pool's own tag wins over the cluster's,
// and a `Name` tag never duplicates the VPC's own Name key.
func TestEKSTagsReachTheResources(t *testing.T) {
	composed := eksComposed(renderEKS(t, strings.Replace(eksDataPlaneParams, "count: 2}", "count: 2, tags: {cost: pool}}", 1)+
		"\n    tags: {team: payments, cost: cluster, Name: ignored}"))
	if got := dig(composed["eks-nodegroup-0"], "spec", "forProvider", "tags"); fmt.Sprint(got) != "map[Name:ignored cost:pool team:payments]" {
		t.Errorf("node group tags %v; the pool's cost tag must win", got)
	}
	if got := dig(composed["eks-vpc"], "spec", "forProvider", "tags", "Name"); got != "eks-syd" {
		t.Errorf("VPC Name tag %v, want the XR's name", got)
	}
	if got := dig(composed["eks-cluster"], "spec", "forProvider", "tags", "team"); got != "payments" {
		t.Errorf("cluster tags miss the XR's: %v", dig(composed["eks-cluster"], "spec", "forProvider", "tags"))
	}
}

// The XRD calls the KMS key encryptionConfigKeyArn; the composition read
// kmsKeyArn, which the XRD prunes, so secrets encryption was silently off.
func TestEKSSecretsEncryptionReadsTheXRDField(t *testing.T) {
	cluster := eksComposed(renderEKS(t, eksDataPlaneParams+"\n    providerSettings: {aws: {encryptionConfigKeyArn: \"arn:aws:kms:ap-southeast-2:1:key/k\"}}"))["eks-cluster"]
	if got := dig(cluster, "spec", "forProvider", "encryptionConfig", "provider", "keyArn"); got != "arn:aws:kms:ap-southeast-2:1:key/k" {
		t.Errorf("encryptionConfig.provider.keyArn = %v", got)
	}
	if got := fmt.Sprint(dig(cluster, "spec", "forProvider", "encryptionConfig", "resources")); got != "[secrets]" {
		t.Errorf("encryptionConfig.resources = %s", got)
	}
}
