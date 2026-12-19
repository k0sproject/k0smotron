/*
Copyright 2023.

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

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/imdario/mergo"
	"github.com/k0sproject/k0smotron/v2/internal/controller/util"
	"github.com/k0sproject/version"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/collections"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	bootstrapv1 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta1"
	bootstrapv2 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	"github.com/k0sproject/k0smotron/v2/internal/provisioner"
)

const (
	etcdMemberConditionTypeJoined = "Joined"

	// Defaults applied by the v1beta2 CRD schema. Kept here to normalize machine configs parsed
	// from annotations, which are not defaulted by the API server. See withV1Beta2Defaults.
	defaultK0sInstallDir           = "/usr/local/bin"
	defaultTunnelingServerNodePort = 31700
	defaultTunnelingNodePort       = 31443
	defaultTunnelingMode           = "tunnel"
)

var (
	errMachineWithoutK0sConfigAnnotation = fmt.Errorf("k0s config annotation not found on machine")
)

func (c *K0sController) deleteMachine(ctx context.Context, name string, kcp *cpv1beta2.K0sControlPlane) error {
	machine := &clusterv1.Machine{

		APIVersion: clusterv1.GroupVersion.String(),
		Kind:       "Machine",
		Name:       name,
		Namespace:  kcp.Namespace,
	}

	err := c.Client.Delete(ctx, machine)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("error deleting machine: %w", err)
	}
	return nil
}

func (c *K0sController) generateMachine(_ context.Context, name string, cluster *clusterv1.Cluster, kcp *cpv1beta2.K0sControlPlane, infraRef clusterv1.ContractVersionedObjectReference, failureDomain string, existing *clusterv1.Machine) (*clusterv1.Machine, error) {
	v := kcp.Spec.Version

	labels := controlPlaneCommonLabelsForCluster(kcp, cluster.Name)

	if kcp.WorkerEnabled() {
		labels["k0smotron.io/control-plane-worker-enabled"] = "true"
	}

	annotations := map[string]string{
		cpv1beta2.K0ControlPlanePreTerminateHookCleanupAnnotation: "",
	}
	// Add the annotations from the MachineTemplate.
	// Note: we intentionally don't use the map directly to ensure we don't modify the map in KCP.
	maps.Copy(annotations, kcp.Spec.MachineTemplate.ObjectMeta.Annotations)

	k0sConfigAnnotationValue, err := generateK0sConfigAnnotationValueForMachine(kcp, name)
	if err != nil {
		return nil, err
	}
	annotations[cpv1beta2.MachineK0sConfigAnnotation] = k0sConfigAnnotationValue

	machine := &clusterv1.Machine{
		APIVersion:  clusterv1.GroupVersion.String(),
		Kind:        "Machine",
		Name:        name,
		Namespace:   kcp.Namespace,
		Labels:      labels,
		Annotations: annotations,
		Spec: clusterv1.MachineSpec{
			Version:       v,
			ClusterName:   cluster.Name,
			FailureDomain: failureDomain,
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					Kind:     "K0sControllerConfig",
					Name:     name,
					APIGroup: bootstrapv2.GroupVersion.Group,
				},
			},
			InfrastructureRef: infraRef,
			// The machine controller reads these off the Machine, so a template that
			// only declared them would be accepted and then ignored.
			ReadinessGates: kcp.Spec.MachineTemplate.Spec.ReadinessGates,
			Deletion: clusterv1.MachineDeletionSpec{
				NodeDrainTimeoutSeconds:        kcp.Spec.MachineTemplate.Spec.Deletion.NodeDrainTimeoutSeconds,
				NodeVolumeDetachTimeoutSeconds: kcp.Spec.MachineTemplate.Spec.Deletion.NodeVolumeDetachTimeoutSeconds,
				NodeDeletionTimeoutSeconds:     kcp.Spec.MachineTemplate.Spec.Deletion.NodeDeletionTimeoutSeconds,
			},
			Taints: kcp.Spec.MachineTemplate.Spec.Taints,
		},
	}
	_ = ctrl.SetControllerReference(kcp, machine, c.Client.Scheme())

	if existing == nil {
		// Before the machine is created, so the sequence survives the marker being cleared and a
		// later failure reads as a retry.
		carryRemediationLineage(kcp, machine)

		return machine, nil
	}

	// The UID keeps a Machine deleted since the list from being recreated, and the resource
	// version keeps a write made since, such as an in-place version update, from being reverted.
	machine.UID = existing.UID
	machine.ResourceVersion = existing.ResourceVersion
	machine.Spec.Version = existing.Spec.Version
	preserve := func(desired, existing map[string]string, key string) {
		if v, ok := existing[key]; ok {
			desired[key] = v
		} else {
			delete(desired, key)
		}
	}
	preserve(machine.Labels, existing.Labels, "k0smotron.io/control-plane-worker-enabled")
	preserve(machine.Annotations, existing.Annotations, cpv1beta2.MachineK0sConfigAnnotation)
	preserve(machine.Annotations, existing.Annotations, cpv1beta2.RemediationForAnnotation)

	return machine, nil
}

func generateK0sConfigForMachine(kcp *cpv1beta2.K0sControlPlane, machineName string) (*bootstrapv2.K0sConfigSpec, error) {
	// We make a copy of the K0sControlPlane to avoid modifying the original object with a value that is specific to a machine.
	kcpCopy := kcp.DeepCopy()

	currentKCPVersion, err := version.NewVersion(kcpCopy.Spec.Version)
	if err != nil {
		return nil, fmt.Errorf("error parsing k0s version: %w", err)
	}

	if currentKCPVersion.GreaterThanOrEqual(minVersionForETCDName) {
		if kcpCopy.Spec.K0sConfigSpec.K0s == nil {
			kcpCopy.Spec.K0sConfigSpec.K0s = &unstructured.Unstructured{
				Object: make(map[string]any),
			}
		}
		// If it is not explicitly indicated to use Kine storage, we use the machine name to name the ETCD member.
		kineStorage, found, err := unstructured.NestedString(kcpCopy.Spec.K0sConfigSpec.K0s.Object, "spec", "storage", "kine", "dataSource")
		if err != nil {
			return nil, fmt.Errorf("error retrieving storage.kine.datasource: %w", err)
		}
		if !found || kineStorage == "" {
			extraArgs := map[string]any{}
			val, found, err := unstructured.NestedFieldNoCopy(kcpCopy.Spec.K0sConfigSpec.K0s.Object, "spec", "storage", "etcd", "extraArgs")
			if err != nil {
				return nil, fmt.Errorf("error retrieving storage.etcd.extraArgs: %w", err)
			}
			if found && val != nil {
				m, ok := val.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("storage.etcd.extraArgs must be a map, got %T", val)
				}
				extraArgs = m
			}
			extraArgs["name"] = machineName
			err = unstructured.SetNestedMap(kcpCopy.Spec.K0sConfigSpec.K0s.Object, extraArgs, "spec", "storage", "etcd", "extraArgs")
			if err != nil {
				return nil, fmt.Errorf("error setting storage.etcd.extraArgs.name: %w", err)
			}
		}
	}

	return &kcpCopy.Spec.K0sConfigSpec, nil
}

func generateK0sConfigAnnotationValueForMachine(kcp *cpv1beta2.K0sControlPlane, machineName string) (string, error) {
	k0sConfigSpec, err := generateK0sConfigForMachine(kcp, machineName)
	if err != nil {
		return "", err
	}

	data, err := json.Marshal(k0sConfigSpec)
	if err != nil {
		return "", fmt.Errorf("failed to marshal K0sConfigSpec: %w", err)
	}
	return string(data), nil
}

func (c *K0sController) createMachineFromTemplate(ctx context.Context, name string, cluster *clusterv1.Cluster, kcp *cpv1beta2.K0sControlPlane) (*unstructured.Unstructured, error) {
	infraMachine, err := c.generateMachineFromTemplate(ctx, name, cluster, kcp)
	if err != nil {
		return nil, err
	}

	existingInfraMachine := &unstructured.Unstructured{}
	existingInfraMachine.SetAPIVersion(infraMachine.GetAPIVersion())
	existingInfraMachine.SetKind(infraMachine.GetKind())
	err = c.Get(ctx, client.ObjectKey{Namespace: infraMachine.GetNamespace(), Name: infraMachine.GetName()}, existingInfraMachine)
	if err != nil {
		if apierrors.IsNotFound(err) {
			if err = c.Client.Patch(ctx, infraMachine, client.Apply, &client.PatchOptions{
				FieldManager: "k0smotron",
			}); err != nil {
				return nil, fmt.Errorf("error apply patching: %w", err)
			}
			return infraMachine, nil
		}

		return nil, fmt.Errorf("error getting machine implementation: %w", err)
	}

	err = mergo.Merge(existingInfraMachine, infraMachine, mergo.WithSliceDeepCopy)
	if err != nil {
		return nil, err
	}

	spec, _, _ := unstructured.NestedMap(existingInfraMachine.Object, "spec")
	patch := unstructured.Unstructured{Object: map[string]any{
		"spec": spec,
	}}
	data, err := patch.MarshalJSON()
	if err != nil {
		return nil, err
	}

	pluralName := ""
	resList, _ := c.ClientSet.Discovery().ServerResourcesForGroupVersion(existingInfraMachine.GetAPIVersion())
	for _, apiRes := range resList.APIResources {
		if apiRes.Kind == existingInfraMachine.GetKind() && !strings.Contains(apiRes.Name, "/") {
			pluralName = apiRes.Name
			break
		}
	}
	req := c.ClientSet.RESTClient().Patch(types.MergePatchType).
		Body(data).
		AbsPath("apis", infraMachine.GetAPIVersion(), "namespaces", infraMachine.GetNamespace(), pluralName, infraMachine.GetName())
	_, err = req.DoRaw(ctx)
	if err != nil {
		return nil, fmt.Errorf("error patching: %w", err)
	}
	return infraMachine, nil
}

func (c *K0sController) generateMachineFromTemplate(ctx context.Context, name string, cluster *clusterv1.Cluster, kcp *cpv1beta2.K0sControlPlane) (*unstructured.Unstructured, error) {
	infraMachineTemplate, err := c.getMachineTemplate(ctx, kcp)
	if err != nil {
		return nil, err
	}

	_ = ctrl.SetControllerReference(cluster, infraMachineTemplate, c.Client.Scheme())
	err = c.Client.Patch(ctx, infraMachineTemplate, client.Merge, &client.PatchOptions{FieldManager: "k0smotron"})
	if err != nil {
		return nil, err
	}

	template, found, err := unstructured.NestedMap(infraMachineTemplate.UnstructuredContent(), "spec", "template")
	if !found {
		return nil, fmt.Errorf("missing spec.template on %v %q", infraMachineTemplate.GroupVersionKind(), infraMachineTemplate.GetName())
	} else if err != nil {
		return nil, fmt.Errorf("error getting spec.template map on %v %q: %w", infraMachineTemplate.GroupVersionKind(), infraMachineTemplate.GetName(), err)
	}

	infraMachine := &unstructured.Unstructured{Object: template}
	infraMachine.SetName(name)
	infraMachine.SetNamespace(kcp.Namespace)

	annotations := map[string]string{}
	maps.Copy(annotations, kcp.Annotations)

	// The marker says a replacement is owed, and this object is part of that replacement, so
	// carrying it here would assert something untrue for the life of the machine.
	delete(annotations, cpv1beta2.RemediationInProgressAnnotation)

	maps.Copy(annotations, kcp.Spec.MachineTemplate.ObjectMeta.Annotations)

	infRef := kcp.Spec.MachineTemplate.InfraRef()
	annotations[clusterv1.TemplateClonedFromNameAnnotation] = infRef.Name
	annotations[clusterv1.TemplateClonedFromGroupKindAnnotation] = schema.GroupKind{Group: infRef.APIGroup, Kind: infRef.Kind}.String()
	infraMachine.SetAnnotations(annotations)

	infraMachine.SetLabels(controlPlaneCommonLabelsForCluster(kcp, cluster.GetName()))

	infraMachine.SetAPIVersion(infraMachineTemplate.GetAPIVersion())
	infraMachine.SetKind(strings.TrimSuffix(infraMachineTemplate.GetKind(), clusterv1.TemplateSuffix))

	return infraMachine, nil
}

func isBootstrapConfigUpToDate(bootstrapConfig *bootstrapv2.K0sControllerConfig, kcp *cpv1beta2.K0sControlPlane, machine *clusterv1.Machine, logger logr.Logger) bool {
	if machine == nil {
		return false
	}

	if bootstrapConfig == nil {
		// In cases where the bootstrap config is not found, follow more conservative approach and consider it up to date.
		return true
	}
	// If the machine has the k0s config annotation, use it for comparison instead of manually comparing the K0sConfigSpec.
	// We will fall back to the manual comparison only if the annotation is missing or invalid. This is required to support
	// the scenario where the machine was created using old k0smotron versions where the k0s config was a mutable resource.
	currentK0sConfigInMachine, err := getMachineK0sConfig(machine)
	if err != nil {
		// TODO: Remove this fallback logic in a future release.
		if errors.Is(err, errMachineWithoutK0sConfigAnnotation) {
			return !deprecatedIsK0sConfigChanged(bootstrapConfig, kcp, machine)
		}
		logger.Error(err, "Failed to get K0sConfig from machine annotation", "machine", machine.Name, "error", err)
		return false
	}

	desiredK0sConfigInMachine, err := generateK0sConfigForMachine(kcp, machine.Name)
	if err != nil {
		logger.Error(err, "Failed to generate desired K0sConfig for machine", "machine", machine.Name, "error", err)
		return false
	}
	// Do not take into account diff from values that are reconciled dynamically.
	if err := withoutDynamicValues(currentK0sConfigInMachine); err != nil {
		logger.Error(err, "Failed to remove dynamic values from current K0sConfig")
		return false
	}
	if err := withoutDynamicValues(desiredK0sConfigInMachine); err != nil {
		logger.Error(err, "Failed to remove dynamic values from desired K0sConfig")
		return false
	}
	// When a machine runs k0s version prior to v1.31.1+k0s.0, the etcd member name is derived from the hostname, not the machine name. Upgrading to
	// a machine running v1.31.1+k0s.0 or later, k0smotron sets the etcd member name to the machine name. This field is never user configuration and
	// should not trigger a rollout when it changes so we remove it from the comparison.
	if err := withoutEtcdName(currentK0sConfigInMachine); err != nil {
		logger.Error(err, "Failed to remove etcd name from current K0sConfig")
		return false
	}
	if err := withoutEtcdName(desiredK0sConfigInMachine); err != nil {
		logger.Error(err, "Failed to remove etcd name from desired K0sConfig")
		return false
	}

	// Exclude the download URL from the comparison, as it may change and may be handled in a in-place
	// update separately.
	desiredK0sConfigInMachine.DownloadURL = ""
	currentK0sConfigInMachine.DownloadURL = ""

	// Apply the v1beta2 defaults to both sides before comparing. The API server defaults the
	// K0sControlPlane spec on read, but the value parsed from the machine annotation is not
	// defaulted. Normalizing both sides ensures a default-only difference is never reported as a
	// configuration change, which would trigger a needless control plane rollout (e.g. on upgrade).
	// See https://github.com/k0sproject/k0smotron/issues/1478
	withV1Beta2Defaults(desiredK0sConfigInMachine)
	withV1Beta2Defaults(currentK0sConfigInMachine)

	diff := cmp.Diff(desiredK0sConfigInMachine, currentK0sConfigInMachine)
	if diff != "" {
		logger.Info("K0sConfig has changed", "machine", machine.Name, "diff", diff)
	}
	return diff == ""
}

// withoutDynamicValues removes fields from the K0sConfigSpec that are dynamically reconciled.
func withoutDynamicValues(spec *bootstrapv2.K0sConfigSpec) error {
	if spec == nil || spec.K0s == nil {
		return nil
	}

	var nonDynamicK0sConfigFields = [][]string{
		{"spec", "api"},
		{"spec", "storage"},
		{"spec", "network", "controlPlaneLoadBalancing"},
	}

	filtered := map[string]any{}
	for _, path := range nonDynamicK0sConfigFields {
		val, found, _ := unstructured.NestedFieldCopy(spec.K0s.Object, path...)
		if found && val != nil {
			if err := unstructured.SetNestedField(filtered, val, path...); err != nil {
				return fmt.Errorf("failed to set nested field for path %v", path)
			}
		}
	}

	if len(filtered) == 0 {
		spec.K0s = nil
		return nil
	}
	spec.K0s = &unstructured.Unstructured{Object: filtered}
	return nil
}

// withoutEtcdName removes storage.etcd.extraArgs.name, along with the maps it leaves empty.
func withoutEtcdName(spec *bootstrapv2.K0sConfigSpec) error {
	if spec == nil || spec.K0s == nil {
		return nil
	}

	path := []string{"spec", "storage", "etcd", "extraArgs", "name"}
	unstructured.RemoveNestedField(spec.K0s.Object, path...)
	for i := len(path) - 1; i > 0; i-- {
		parent, found, err := unstructured.NestedMap(spec.K0s.Object, path[:i]...)
		if err != nil {
			return fmt.Errorf("failed to get nested map for path %v", path[:i])
		}
		if !found || len(parent) > 0 {
			break
		}
		unstructured.RemoveNestedField(spec.K0s.Object, path[:i]...)
	}

	if len(spec.K0s.Object) == 0 {
		spec.K0s = nil
	}
	return nil
}

// withV1Beta2Defaults mutates spec in place, filling unset fields with the same defaults the
// v1beta2 CRD schema applies via the API server. Keep this in sync with the +kubebuilder:default
// markers on bootstrapv2.K0sConfigSpec, ProvisionerSpec and TunnelingSpec.
func withV1Beta2Defaults(spec *bootstrapv2.K0sConfigSpec) {
	if spec == nil {
		return
	}

	if spec.K0sInstallDir == "" {
		spec.K0sInstallDir = defaultK0sInstallDir
	}
	if spec.DownloadURL == "" {
		spec.DownloadURL = util.DefaultK0sDownloadURL
	}
	if spec.Provisioner.Type == "" {
		spec.Provisioner.Type = provisioner.CloudInitProvisioningFormat
	}
	if spec.Provisioner.Platform == "" {
		spec.Provisioner.Platform = bootstrapv2.PlatformLinux
	}
	if spec.Tunneling.ServerNodePort == 0 {
		spec.Tunneling.ServerNodePort = defaultTunnelingServerNodePort
	}
	if spec.Tunneling.TunnelingNodePort == 0 {
		spec.Tunneling.TunnelingNodePort = defaultTunnelingNodePort
	}
	if spec.Tunneling.Mode == "" {
		spec.Tunneling.Mode = defaultTunnelingMode
	}
}

// Deprecated: This function is kept for backward compatibility with clusters created with versions that does not add an annotation in the
// Machine with the k0s config. Due to its complexity, it is also prone to bugs, so it should not be used in new code and remove its support
// in future releases.
//
// deprecatedIsK0sConfigChanged compares the K0sConfigSpec in the K0sControlPlane with the one in the K0sControllerConfig used to bootstrap
// the Machine.
func deprecatedIsK0sConfigChanged(bootstrapConfig *bootstrapv2.K0sControllerConfig, kcp *cpv1beta2.K0sControlPlane, machine *clusterv1.Machine) bool {
	kcpK0sConfigSpecCopy := kcp.Spec.K0sConfigSpec.DeepCopy()
	bootstrapConfigCopy := bootstrapConfig.DeepCopy()
	kcpK0sConfigSpecCopy.Args = uniqueArgs(kcpK0sConfigSpecCopy.Args)

	removeArgsGeneratedInControllerConfigReconcile(bootstrapConfigCopy)
	bootstrapConfigSpecCopy := bootstrapConfigCopy.Spec.K0sConfigSpec.DeepCopy()

	// The k0s config is optional on both sides, and the lookups below read the map
	// rather than the pointer, so an absent one reads as a config with nothing in it.
	var bootstrapK0s, kcpK0s map[string]any
	if bootstrapConfigSpecCopy.K0s != nil {
		bootstrapK0s = bootstrapConfigSpecCopy.K0s.Object
	}
	if kcpK0sConfigSpecCopy.K0s != nil {
		kcpK0s = kcpK0sConfigSpecCopy.K0s.Object
	}

	// k0s config will be reconciled using dynamic config, so leave it out of the comparison
	bootstrapAPIConfig, _, _ := unstructured.NestedMap(bootstrapK0s, "spec", "api")
	kcpAPIConfig, _, _ := unstructured.NestedMap(kcpK0s, "spec", "api")
	bootstrapStorageConfig, _, _ := unstructured.NestedMap(bootstrapK0s, "spec", "storage")
	kcpStorageConfig, _, _ := unstructured.NestedMap(kcpK0s, "spec", "storage")

	// Handle nil cases consistently - convert nil to empty map for comparison
	if bootstrapStorageConfig == nil {
		bootstrapStorageConfig = make(map[string]any)
	}
	if kcpStorageConfig == nil {
		kcpStorageConfig = make(map[string]any)
	}

	// Bootstrap controller did set etcd name to the K0sControllerConfig, so we need to compare it with the name set in the K0sControlPlane
	kcpStorageConfigEtcdWithName, _, _ := unstructured.NestedMap(kcpK0s, "spec", "storage")
	if kcpStorageConfigEtcdWithName == nil {
		kcpStorageConfigEtcdWithName = make(map[string]any)
	}
	_ = unstructured.SetNestedField(kcpStorageConfigEtcdWithName, machine.Name, "etcd", "extraArgs", "name")

	bootstrapConfigCopy.Spec.K0sConfigSpec.K0s = kcpK0sConfigSpecCopy.K0s

	// leave out the tunneling spec for the bootstrap config
	bootstrapConfigCopy.Spec.K0sConfigSpec.Tunneling = kcpK0sConfigSpecCopy.Tunneling

	return !reflect.DeepEqual(kcpK0sConfigSpecCopy, bootstrapConfigCopy.Spec.K0sConfigSpec) ||
		!reflect.DeepEqual(kcpAPIConfig, bootstrapAPIConfig) ||
		(!reflect.DeepEqual(kcpStorageConfig, bootstrapStorageConfig) && !reflect.DeepEqual(kcpStorageConfigEtcdWithName, bootstrapStorageConfig))
}

func getMachineK0sConfig(machine *clusterv1.Machine) (*bootstrapv2.K0sConfigSpec, error) {
	k0sConfigAnnotationValue, ok := machine.GetAnnotations()[cpv1beta2.MachineK0sConfigAnnotation]
	if !ok {
		return nil, errMachineWithoutK0sConfigAnnotation
	}

	// Machines created by k0smotron < v2.0.0 stored the annotation using the v1beta1 K0sConfigSpec
	// schema, which has no "provisioner" object and uses preStartCommands/postStartCommands. v1beta2
	// always serializes the provisioner (it is a value struct), so its absence means the annotation
	// predates v1beta2 and must be converted before comparison. Otherwise the diff against the
	// (defaulted) v1beta2 K0sControlPlane spec is always non-empty and triggers a needless control
	// plane rollout on upgrade. See https://github.com/k0sproject/k0smotron/issues/1478
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(k0sConfigAnnotationValue), &probe); err != nil {
		return nil, fmt.Errorf("failed to unmarshal K0sConfigSpec: %w", err)
	}
	if _, hasProvisioner := probe["provisioner"]; !hasProvisioner {
		legacySpec := &bootstrapv1.K0sConfigSpec{}
		if err := json.Unmarshal([]byte(k0sConfigAnnotationValue), legacySpec); err != nil {
			return nil, fmt.Errorf("failed to unmarshal legacy K0sConfigSpec: %w", err)
		}
		return bootstrapv1.ConvertK0sConfigSpecV1beta1ToV1beta2(legacySpec), nil
	}

	k0sConfigSpec := &bootstrapv2.K0sConfigSpec{}
	if err := json.Unmarshal([]byte(k0sConfigAnnotationValue), k0sConfigSpec); err != nil {
		return nil, fmt.Errorf("failed to unmarshal K0sConfigSpec: %w", err)
	}

	return k0sConfigSpec, nil
}

func isInfraMachineUpToDate(infraMachine *unstructured.Unstructured, kcp *cpv1beta2.K0sControlPlane, machine *clusterv1.Machine) bool {
	if machine == nil {
		return false
	}

	if infraMachine == nil {
		return false
	}

	clonedFromName := infraMachine.GetAnnotations()[clusterv1.TemplateClonedFromNameAnnotation]
	clonedFromGroupKind := infraMachine.GetAnnotations()[clusterv1.TemplateClonedFromGroupKindAnnotation]

	infRef := kcp.Spec.MachineTemplate.InfraRef()

	return clonedFromName == infRef.Name &&
		clonedFromGroupKind == schema.GroupKind{Group: infRef.APIGroup, Kind: infRef.Kind}.String()
}

func (c *K0sController) checkMachineLeft(ctx context.Context, name string, clientset *kubernetes.Clientset) (bool, error) {
	var etcdMember unstructured.Unstructured
	err := clientset.RESTClient().
		Get().
		AbsPath("/apis/etcd.k0sproject.io/v1beta1/etcdmembers/" + name).
		Do(ctx).
		Into(&etcdMember)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("error getting etcd member: %w", err)
	}

	conditions, _, err := unstructured.NestedSlice(etcdMember.Object, "status", "conditions")
	if err != nil {
		return false, fmt.Errorf("error getting etcd member conditions: %w", err)
	}

	for _, condition := range conditions {
		conditionMap, ok := condition.(map[string]any)
		if !ok {
			continue
		}
		if conditionMap["type"] == etcdMemberConditionTypeJoined && conditionMap["status"] == "False" {
			err = clientset.RESTClient().
				Delete().
				AbsPath("/apis/etcd.k0sproject.io/v1beta1/etcdmembers/" + name).
				Do(ctx).
				Into(&etcdMember)
			if err != nil && !apierrors.IsNotFound(err) {
				return false, fmt.Errorf("error deleting etcd member %s: %w", name, err)
			}

			return true, nil
		}
	}
	return false, nil
}

func (c *K0sController) markChildControlNodeToLeave(ctx context.Context, name string, clientset *kubernetes.Clientset) error {
	if clientset == nil {
		return nil
	}

	logger := log.FromContext(ctx).WithValues("controlNode", name)

	err := clientset.RESTClient().
		Patch(types.MergePatchType).
		AbsPath("/apis/etcd.k0sproject.io/v1beta1/etcdmembers/" + name).
		Body([]byte(`{"spec":{"leave":true}, "metadata": {"annotations": {"k0smotron.io/marked-to-leave-at": "` + time.Now().String() + `"}}}`)).
		Do(ctx).
		Error()
	if err != nil {
		logger.Error(err, "error marking etcd member to leave. Trying to mark control node to leave")
		err := clientset.RESTClient().
			Patch(types.MergePatchType).
			AbsPath("/apis/autopilot.k0sproject.io/v1beta2/controlnodes/" + name).
			Body([]byte(`{"metadata":{"annotations":{"k0smotron.io/leave":"true"}}}`)).
			Do(ctx).
			Error()
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("error marking control node to leave: %w", err)
		}
	}
	logger.Info("marked etcd to leave")

	return nil
}

func (c *K0sController) deleteControlNode(ctx context.Context, name string, clientset *kubernetes.Clientset) error {
	if clientset == nil {
		return nil
	}

	err := clientset.RESTClient().
		Delete().
		AbsPath("/apis/autopilot.k0sproject.io/v1beta2/controlnodes/" + name).
		Do(ctx).
		Error()
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	return nil
}

func filterControlPlaneFailureDomains(cluster clusterv1.Cluster) []clusterv1.FailureDomain {
	var cpFailureDomains []clusterv1.FailureDomain
	for _, spec := range cluster.Status.FailureDomains {
		if ptr.Deref(spec.ControlPlane, false) {
			cpFailureDomains = append(cpFailureDomains, spec)
		}
	}

	return cpFailureDomains
}

// minVersion returns the minimum version from a list of machines
func minVersion(machines collections.Machines) (string, error) {
	if machines == nil || machines.Len() == 0 {
		return "", nil
	}

	versions := make([]*version.Version, 0, len(machines))
	for _, m := range machines {
		v, err := version.NewVersion(m.Spec.Version)
		if err != nil {
			return "", fmt.Errorf("failed to parse version %s: %w", m.Spec.Version, err)
		}

		versions = append(versions, v)
	}

	sort.Sort(version.Collection(versions))

	return versions[0].String(), nil
}

// removeArgsGeneratedInControllerConfigReconcile removes '--config /etc/k0s.yaml' arg generated by the bootstrap controller
// that should not be included when comparing if the k0s configuration has changed because control plane k0s config will not
// include it.
func removeArgsGeneratedInControllerConfigReconcile(bootstrapConfig *bootstrapv2.K0sControllerConfig) {
	argsWithoutConfig := []string{}
	for _, arg := range bootstrapConfig.Spec.K0sConfigSpec.Args {
		if arg != "--config" && arg != bootstrapConfig.Spec.GetK0sConfigPath() {
			argsWithoutConfig = append(argsWithoutConfig, arg)
		}
	}
	bootstrapConfig.Spec.K0sConfigSpec.Args = argsWithoutConfig
}

func uniqueArgs(args []string) []string {
	uniqueArgsSlice := []string{}
	uniqueArgsMap := make(map[string]struct{})
	for _, arg := range args {
		if _, exists := uniqueArgsMap[arg]; !exists {
			uniqueArgsSlice = append(uniqueArgsSlice, arg)
			uniqueArgsMap[arg] = struct{}{}
		}
	}

	return uniqueArgsSlice
}
