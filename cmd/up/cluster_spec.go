/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package up

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	pfactory "adhar-io/adhar/platform/providers"
)

// Cloud facts for the adhar-controlplane controllers.
//
// Once `adhar up` exits, nothing inside the cluster knows which cloud, region,
// instance size or cluster name it came from — that lives in config.yaml on
// the operator's machine. The node autoscaler has to reconstruct the very same
// provider client `adhar cluster scale` uses, so the CLI records the
// credential-free facts in a ConfigMap at bootstrap (credentials stay in the
// per-cloud Secret that already exists for Crossplane).

// Keys used in the recorded cluster spec / provider map.
const (
	keyToken    = "token"
	keyProvider = "provider"
)

// credentialProviderKeys are stripped from the recorded provider map: they are
// secrets and are read from the cloud credentials Secret instead.
var credentialProviderKeys = map[string]bool{
	keyToken:            true,
	"accessKeyId":       true,
	"secretAccessKey":   true,
	"sessionToken":      true,
	"serviceAccountKey": true,
	"clientSecret":      true,
	"credentials_file":  true,
	// PATHS to credential files are stripped as well, and not because they are
	// secret — because they name a file on the machine that ran `adhar up`. They
	// used to survive into the adhar-controlplane provider map, and a provider that
	// prefers a key file over an inline key then chose the laptop path over the
	// credential it had been given: every autoscaling action failed with
	// "credentials file not found: /Users/.../key.json", so a cluster scaled down
	// and could never scale back up. The inline value from
	// `<provider>-credentials` is the only form that means anything adhar-controlplane.
	"serviceAccountKeyFile": true,
	"serviceAccountKeyPath": true,
	"credentialsFile":       true,
	"credentialFile":        true,
	"tokenFile":             true,
	"kubeconfigPath":        true,
}

// nodeShapeKeys are the clusterConfig keys (normalised) that describe a node's
// disk and image, recorded for the adhar-controlplane autoscaler.
var nodeShapeKeys = map[string]bool{
	"disksizegb": true, "disksize": true, "rootvolumesize": true,
	"disktype": true, "volumetype": true, "rootvolumetype": true,
	"ami": true, "amiid": true, "imageid": true, "imagenamefilter": true, "imageowner": true, "imagearchitecture": true,
}

// normalizeKey folds a config key ignoring case and separators.
func normalizeKey(k string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(k) {
		switch r {
		case '_', '-', '.', ' ':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// recordedWorkerSize is the primary group's worker size as the provider
// resolves it, or the literal lookup when the environment cannot be resolved.
func recordedWorkerSize(envConfig *config.ResolvedEnvironmentConfig) string {
	if envConfig != nil {
		if sizes, err := pfactory.ResolveEffectiveSizes(envConfig); err == nil && sizes.Worker != "" {
			return sizes.Worker
		}
	}
	return firstNonEmpty(
		clusterConfigValue(envConfig, "nodeSize", "nodeInstanceType", "instanceType", "machineType"),
		providerConfigValue(envConfig, "droplet_size", "vm_size", "machine_type", "instance_type"),
	)
}

// clusterConfigValue returns the first matching key from the environment's
// resolved clusterConfig (config.yaml accepts several spellings per concept).
func clusterConfigValue(envConfig *config.ResolvedEnvironmentConfig, keys ...string) string {
	if envConfig == nil {
		return ""
	}
	for _, want := range keys {
		for _, kv := range envConfig.ResolvedClusterConfig {
			if kv.Key == want && kv.Value != "" {
				return kv.Value
			}
		}
	}
	return ""
}

// providerConfigValue reads a key from the provider's nested `config:` section.
func providerConfigValue(envConfig *config.ResolvedEnvironmentConfig, keys ...string) string {
	if envConfig == nil || envConfig.ProviderConfig == nil || envConfig.ProviderConfig.Config == nil {
		return ""
	}
	for _, want := range keys {
		if v, ok := envConfig.ProviderConfig.Config[want].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// ensureClusterSpecConfigMap records the provider facts the adhar-controlplane
// controllers need. It is idempotent and carries no credentials.
func ensureClusterSpecConfigMap(
	ctx context.Context,
	c client.Client,
	envConfig *config.ResolvedEnvironmentConfig,
	clusterName string,
	gatewayAddresses []string,
	// modelMachineType, when given, is the models pool's chosen type (the
	// quota probe decided it, so configuration alone cannot say it).
	modelMachineType ...string,
) error {
	providerName := ""
	if envConfig != nil {
		providerName = envConfig.ResolvedProvider
	}
	canonical := canonicalProvider(providerName)
	if canonical == "" {
		canonical = strings.ToLower(strings.TrimSpace(providerName))
	}

	// The cluster mode, recorded for the adhar-controlplane controllers. It is the one
	// fact they CANNOT work out for themselves: a provided cluster looks exactly
	// like a cluster the platform built, and getting it wrong means reapplying
	// the platform's Cilium over the operator's own, or an autoscaler creating
	// cloud instances for a cluster nobody asked it to grow.
	// Read the way ProvisionEnvironment read it (provider block + the
	// environment's clusterConfig), or a mode set per environment would be
	// recorded as the block's — compute for a cluster `adhar up` only adopted.
	clusterMode := pfactory.ClusterModeCompute
	if envConfig != nil {
		parsed, err := pfactory.EnvironmentClusterMode(envConfig)
		if err != nil {
			return fmt.Errorf("recording the cluster mode: %w", err)
		}
		clusterMode = parsed
	}

	// No provider name at all: nothing in the ConfigMap would be actionable —
	// EXCEPT for a provided cluster, where the mode itself has to reach the
	// controllers whether or not a cloud was named.
	if canonical == "" && pfactory.ClusterLifecycleIsOurs(clusterMode) {
		return nil
	}

	nodeGroup := v1alpha1.DefaultAutoscalingNodeGroup
	if envConfig != nil && envConfig.Autoscaling != nil && envConfig.Autoscaling.NodeGroup != "" {
		nodeGroup = envConfig.Autoscaling.NodeGroup
	}

	data := map[string]string{
		keyProvider:                       canonical,
		globals.ClusterSpecClusterModeKey: clusterMode,
		"clusterName":                     clusterName,
		"nodeGroup":                       nodeGroup,
		// The worker size the cluster was BUILT with, resolved exactly as the
		// provider resolved it (pfactory.ResolveEffectiveSizes). It used to be
		// a literal lookup of a few spellings, which missed Azure's lower-cased
		// `vmsize` and anything left to a default, so an autoscaled worker in an
		// empty group could come up at a size nobody chose.
		"size": recordedWorkerSize(envConfig),
		// Same precedence the provisioner used: the environment's pin (which
		// an explicit `adhar up --kube-version` has already rewritten), else
		// the platform default. It must never be empty — the autoscaler preps
		// a joining node with this version, and an empty one would silently
		// fall back to whatever the controller image was compiled with.
		"kubernetesVersion": firstNonEmpty(
			clusterConfigValue(envConfig, "kubeVersion", "version"),
			globals.DefaultKubernetesVersion,
		),
	}
	if envConfig != nil {
		data["region"] = envConfig.ResolvedRegion
	}
	// The edge addresses, for the clusters that have no load balancer to give
	// the Gateway one. Recorded here because only the CLI can ask the cloud:
	// from inside the cluster the nodes' public IPs are not visible at all (no
	// cloud-controller-manager means no ExternalIP on any Node).
	if len(gatewayAddresses) > 0 {
		data[globals.ClusterSpecGatewayAddressesKey] = strings.Join(gatewayAddresses, ",")
	}
	// How a provided cluster's edge is reached: the controllers cannot tell a
	// cluster with a load balancer from one without, and only the operator
	// knows (the provider block's `edge:`).
	if pfactory.ClusterModeIsProvided(clusterMode) {
		data[globals.ClusterSpecGatewayExposureKey] = environmentGatewayExposure(envConfig)
	}

	// The provider map, minus credentials, so the controller constructs the
	// provider exactly as the CLI does.
	if envConfig != nil && envConfig.ProviderConfig != nil {
		sanitized := map[string]interface{}{}
		for k, v := range envConfig.ProviderConfig.ToProviderMap() {
			if credentialProviderKeys[k] {
				continue
			}
			sanitized[k] = v
		}
		// The environment's disk settings, which the CLI's provider map carries
		// at the top level (buildProviderConfig) and the adhar-controlplane one did not:
		// an autoscaled AWS worker got the built-in disk instead of the
		// configured one. Only the keys that shape a NODE — not the cluster name
		// or counts, which the controller has its own fields for.
		for _, kv := range envConfig.ResolvedClusterConfig {
			if nodeShapeKeys[normalizeKey(kv.Key)] && strings.TrimSpace(kv.Value) != "" {
				sanitized[kv.Key] = strings.TrimSpace(kv.Value)
			}
		}
		// The batch pool's machine type: the autoscaler is the pool's only
		// scaler, and a pool it finds EMPTY has no node to copy a size from, so
		// without this a pool node came back at the general workers' size.
		if t := pfactory.BatchPoolMachineType(envConfig); t != "" {
			sanitized[pfactory.KeyBatchMachineType] = t
		}
		// The models pool's type, for the same reason: the autoscaler restores
		// a lost models node at the type `adhar up` chose.
		if len(modelMachineType) > 0 && strings.TrimSpace(modelMachineType[0]) != "" {
			sanitized[pfactory.KeyModelMachineType] = strings.TrimSpace(modelMachineType[0])
		} else if t := pfactory.ModelPoolConfiguredType(envConfig); t != "" {
			sanitized[pfactory.KeyModelMachineType] = t
		}
		encoded, err := json.Marshal(sanitized)
		if err != nil {
			return fmt.Errorf("encoding provider config: %w", err)
		}
		data["providerConfig"] = string(encoded)
	}

	// The install id the cluster's volumes carry (see
	// platform/providers/volume_attribution.go). This machine's record of it is
	// the starting point; the cluster's own copy, when it already has one, wins.
	registryProvider, registryRegion := "", ""
	if envConfig != nil {
		registryProvider, registryRegion = envConfig.ResolvedProvider, envConfig.ResolvedRegion
	}
	localInstallID := ""
	if pfactory.ClusterLifecycleIsOurs(clusterMode) && registryProvider != "" {
		if inst, err := pfactory.ActiveClusterInstall(registryProvider, registryRegion, clusterName); err == nil && inst != nil {
			localInstallID = inst.ID
		}
	}
	adoptInstallID := ""

	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      globals.ClusterSpecConfigMapName,
		Namespace: globals.AdharSystemNamespace,
	}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, cm, func() error {
		if cm.Labels == nil {
			cm.Labels = map[string]string{}
		}
		cm.Labels["adhar.io/component"] = "cluster-spec"
		installID, adopt := resolveClusterInstallID(cm.Data[globals.ClusterSpecInstallIDKey], localInstallID)
		if installID != "" {
			data[globals.ClusterSpecInstallIDKey] = installID
		}
		adoptInstallID = adopt
		cm.Data = data
		return nil
	})
	if err != nil {
		return fmt.Errorf("writing %s: %w", globals.ClusterSpecConfigMapName, err)
	}
	if adoptInstallID != "" && registryProvider != "" {
		// Best effort: failing to remember the id locally costs attribution on a
		// later teardown from THIS machine, not the bring-up.
		_, _ = pfactory.AdoptClusterInstall(registryProvider, registryRegion, clusterName, adoptInstallID)
	}
	return nil
}

// resolveClusterInstallID decides which install id adhar-cluster-spec records,
// and whether this machine must adopt it.
//
// The cluster's existing value wins over the local record. It is the id the
// cluster's CSI driver was configured with — so the one on its volumes — even
// when this machine never saw that cluster created (another laptop, CI) or
// remembers an older cluster of the same name. Writing the local id over it
// would point every later teardown at volumes that do not exist and leave the
// real ones unattributed. A value that is not an install id is ignored rather
// than propagated.
func resolveClusterInstallID(inCluster, local string) (record, adopt string) {
	inCluster = strings.TrimSpace(inCluster)
	if pfactory.ValidClusterInstallID(inCluster) {
		if inCluster != local {
			return inCluster, inCluster
		}
		return inCluster, ""
	}
	return local, ""
}

// ensureClusterSSHSecret mirrors the cluster's kubeadm SSH key into the
// platform namespace. Adding a worker to a self-managed cluster means running
// kubeadm on the control plane over SSH, so the adhar-controlplane autoscaler needs
// the same key the CLI uses; on managed Kubernetes there is no key and this is
// a no-op. Not finding the key is not an error: the cluster may have been
// created from another machine, in which case autoscaling reports why it
// cannot act instead of failing the bootstrap.
func ensureClusterSSHSecret(ctx context.Context, c client.Client, clusterName string) error {
	dir, err := pfactory.ClusterStateDir(clusterName)
	if err != nil {
		return err
	}
	key, err := os.ReadFile(filepath.Join(dir, globals.ClusterSSHSecretKey))
	if err != nil {
		return nil //nolint:nilerr // managed clusters have no kubeadm SSH key
	}

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:      globals.ClusterSSHSecretName,
		Namespace: globals.AdharSystemNamespace,
	}}
	_, err = controllerutil.CreateOrUpdate(ctx, c, secret, func() error {
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		secret.Labels["adhar.io/component"] = "cluster-ssh"
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{globals.ClusterSSHSecretKey: key}
		return nil
	})
	if err != nil {
		return fmt.Errorf("writing %s: %w", globals.ClusterSSHSecretName, err)
	}
	return nil
}

// autoscalingSpecFromConfig converts the config.yaml block into the API spec,
// leaving unset fields to the API defaults. Malformed durations are reported
// rather than silently ignored — a typo would otherwise change scaling
// behaviour invisibly.
func autoscalingSpecFromConfig(a *config.AutoscalingConfig) (*v1alpha1.AutoscalingSpec, error) {
	if a == nil {
		return nil, nil
	}
	spec := &v1alpha1.AutoscalingSpec{
		Enabled:                       a.Enabled,
		MinWorkers:                    a.MinWorkers,
		MaxWorkers:                    a.MaxWorkers,
		NodeGroup:                     a.NodeGroup,
		ScaleDownUtilizationThreshold: a.ScaleDownUtilizationThreshold,
	}
	parse := func(field, value string) (metav1.Duration, error) {
		if strings.TrimSpace(value) == "" {
			return metav1.Duration{}, nil
		}
		d, err := time.ParseDuration(value)
		if err != nil {
			return metav1.Duration{}, fmt.Errorf("autoscaling.%s: %q is not a duration (e.g. \"10m\"): %w", field, value, err)
		}
		return metav1.Duration{Duration: d}, nil
	}
	var err error
	if spec.ScaleDownDelay, err = parse("scaleDownDelay", a.ScaleDownDelay); err != nil {
		return nil, err
	}
	if spec.ScaleUpCooldown, err = parse("scaleUpCooldown", a.ScaleUpCooldown); err != nil {
		return nil, err
	}
	return spec, nil
}

// batchPoolSpecFromConfig converts environments[].batchPool into the bounds the
// node autoscaler scales the pool between; nil when there is no pool.
func batchPoolSpecFromConfig(b *config.BatchPoolConfig) *v1alpha1.BatchPoolSpec {
	if b == nil {
		return nil
	}
	return &v1alpha1.BatchPoolSpec{
		NodeGroup: config.BatchNodeGroupName,
		MinNodes:  b.MinNodes,
		MaxNodes:  b.MaxNodes,
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// clusterMeshSpecFromConfig reads the environment's Cilium Cluster Mesh
// identity out of `environments[].clusterConfig`. The mesh name defaults to
// the environment's cluster name (so `dev`/adhar-mgmt keeps the identity baked
// into the embedded Cilium manifest and a second environment automatically
// gets its own), and the cluster ID defaults to 1 — the value a single,
// unmeshed platform has always run with. A cluster that others must connect
// TO also needs `clusterMeshApiServer: "true"`, which deploys
// clustermesh-apiserver and exposes it (NodePort by default: a LoadBalancer
// per cluster is real money, and the peer only needs one reachable address).
func clusterMeshSpecFromConfig(envConfig *config.ResolvedEnvironmentConfig) *v1alpha1.ClusterMeshSpec {
	if envConfig == nil {
		return nil
	}
	name := clusterConfigValue(envConfig, "clusterMeshName", "meshName")
	if name == "" {
		name = clusterConfigValue(envConfig, "name", "clusterName")
	}
	idStr := clusterConfigValue(envConfig, "clusterMeshId", "clusterMeshID", "clusterId", "clusterID")
	apiServer := clusterConfigValue(envConfig, "clusterMeshApiServer", "clusterMeshAPIServer")

	spec := &v1alpha1.ClusterMeshSpec{Name: name}
	if id, err := strconv.Atoi(idStr); err == nil && id >= 1 && id <= 255 {
		spec.ID = int32(id)
	}
	if enabled, err := strconv.ParseBool(apiServer); err == nil && enabled {
		svcType := clusterConfigValue(envConfig, "clusterMeshServiceType")
		if svcType == "" {
			svcType = "NodePort"
		}
		api := &v1alpha1.ClusterMeshAPIServerSpec{Enabled: true, ServiceType: svcType}
		if port, err := strconv.Atoi(clusterConfigValue(envConfig, "clusterMeshNodePort")); err == nil && port > 0 {
			api.NodePort = int32(port)
		}
		spec.APIServer = api
	}
	if spec.Name == "" && spec.ID == 0 && spec.APIServer == nil {
		return nil
	}
	return spec
}

// environmentGatewayExposure reads the provider block's `edge:` (top level or
// nested `config:`), normalised; anything unreadable is the default
// (loadBalancer) — NewProvidedProvider has already refused a misspelt value.
func environmentGatewayExposure(envConfig *config.ResolvedEnvironmentConfig) string {
	if envConfig == nil || envConfig.ProviderConfig == nil {
		return pfactory.GatewayExposureLoadBalancer
	}
	m := envConfig.ProviderConfig.ToProviderMap()
	raw, _ := m["edge"].(string)
	if nested, ok := m["config"].(map[string]interface{}); ok && raw == "" {
		raw, _ = nested["edge"].(string)
	}
	exposure, err := pfactory.ParseGatewayExposure(raw)
	if err != nil {
		return pfactory.GatewayExposureLoadBalancer
	}
	return exposure
}
