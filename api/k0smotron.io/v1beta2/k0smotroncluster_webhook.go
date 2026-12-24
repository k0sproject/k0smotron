/*
Copyright 2026.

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
package v1beta2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/k0sproject/version"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// +kubebuilder:webhook:path=/mutate-k0smotron-io-v1beta2-cluster,mutating=true,failurePolicy=fail,sideEffects=None,groups=k0smotron.io,resources=clusters,verbs=create;update,versions=v1beta2,name=mutate-k0smotron-cluster-v1beta2.k0smotron.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-k0smotron-io-v1beta2-cluster,mutating=false,failurePolicy=fail,sideEffects=None,groups=k0smotron.io,resources=clusters,verbs=create;update,versions=v1beta2,name=validate-k0smotron-cluster-v1beta2.k0smotron.io,admissionReviewVersions=v1

// ClusterDefaulter is a webhook that sets default values for the Cluster resource.
// +kubebuilder:object:generate=false
type ClusterDefaulter struct {
	// DefaultVersion returns the k0s version to use when none is specified. If nil, DefaultK0SVersion is used.
	DefaultVersion func(ctx context.Context) string
}

// ClusterValidator is a webhook that validates the Cluster resource.
type ClusterValidator struct{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type Cluster.
func (c *ClusterValidator) ValidateCreate(_ context.Context, kmc *Cluster) (warnings admission.Warnings, err error) {
	if kmc == nil {
		return nil, fmt.Errorf("expected a Cluster object but got nil")
	}

	return c.ValidateClusterSpec(&kmc.Spec)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type Cluster.
func (c *ClusterValidator) ValidateUpdate(_ context.Context, oldKmc, newKmc *Cluster) (warnings admission.Warnings, err error) {
	if oldKmc == nil {
		return nil, fmt.Errorf("expected an old Cluster object but got nil")
	}
	if newKmc == nil {
		return nil, fmt.Errorf("expected a new Cluster object but got nil")
	}

	return c.ValidateClusterSpecUpdate(&oldKmc.Spec, &newKmc.Spec)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type Cluster.
func (c *ClusterValidator) ValidateDelete(_ context.Context, _ *Cluster) (warnings admission.Warnings, err error) {
	return nil, nil
}

// ValidateClusterSpecUpdate validates the ClusterSpec during an update and returns any warnings or errors.
func (c *ClusterValidator) ValidateClusterSpecUpdate(oldKCS, kcs *ClusterSpec) (warnings admission.Warnings, err error) {
	// This doesn't prevent running kubectl scale command, but better than nothing
	if kcs.Storage.Type == StorageTypeNATS && oldKCS.Replicas != kcs.Replicas {
		return warnings, fmt.Errorf("NATS storage does not support scaling, replicas cannot be changed from %d to %d. "+
			"Please back up your data, update NATS cluster configuration, and recreate your cluster",
			oldKCS.Replicas,
			kcs.Replicas)
	}

	if (kcs.Storage.Type == "" || kcs.Storage.Type == StorageTypeEtcd) &&
		oldKCS.Storage.Etcd.Image != kcs.Storage.Etcd.Image {
		warn, err := validateEtcdVersionUpgrade(oldKCS.Storage.Etcd.Image, kcs.Storage.Etcd.Image)
		warnings = append(warnings, warn...)
		if err != nil {
			return warnings, err
		}
	}

	specWarnings, err := c.ValidateClusterSpec(kcs)
	warnings = append(warnings, specWarnings...)
	return warnings, err
}

// validateEtcdVersionUpgrade rejects etcd upgrades that skip a minor version. etcd only
// supports upgrading one minor version at a time; skipping one is likely to leave etcd
// unable to start on its existing data (see https://etcd.io/docs/v3.6/upgrades/upgrading-etcd/).
// If either image's tag cannot be parsed as a version (e.g. a custom image or a non-semver
// tag), the check is skipped and a warning is returned instead of blocking the update.
func validateEtcdVersionUpgrade(oldImage, newImage string) (admission.Warnings, error) {
	oldV, err := imageVersion(oldImage)
	if err != nil {
		return admission.Warnings{fmt.Sprintf("could not determine etcd version from image %q (%v), skipping etcd upgrade path validation", oldImage, err)}, nil
	}
	newV, err := imageVersion(newImage)
	if err != nil {
		return admission.Warnings{fmt.Sprintf("could not determine etcd version from image %q (%v), skipping etcd upgrade path validation", newImage, err)}, nil
	}

	if newV.LessThanOrEqual(oldV) {
		return nil, nil
	}

	if newV.Core().Segments()[1]-oldV.Core().Segments()[1] > 1 {
		return nil, fmt.Errorf("upgrading etcd image from %q to %q is not allowed: etcd does not support skipping a minor "+
			"version when upgrading, please upgrade to an intermediate version first", oldImage, newImage)
	}

	return nil, nil
}

// imageVersion extracts the version from a container image reference, e.g.
// "quay.io/k0sproject/etcd:v3.7.1" returns the version "v3.7.1".
func imageVersion(image string) (*version.Version, error) {
	ref := image
	if idx := strings.LastIndex(ref, "/"); idx != -1 {
		ref = ref[idx+1:]
	}

	_, tag, found := strings.Cut(ref, ":")
	if !found {
		return nil, fmt.Errorf("no tag found in image %q", image)
	}

	return version.NewVersion(tag)
}

// ValidateClusterSpec validates the ClusterSpec and returns any warnings or errors.
func (c *ClusterValidator) ValidateClusterSpec(kcs *ClusterSpec) (warnings admission.Warnings, err error) {
	warnings = c.validateVersionSuffix(kcs.Version)

	if err := validateCertificates(kcs); err != nil {
		return warnings, err
	}

	if kcs.Ingress != nil {
		warn, err := kcs.Ingress.Validate(kcs.Version)
		warnings = append(warnings, warn...)
		if err != nil {
			return nil, err
		}

		if kcs.Ingress.Deploy != nil && *kcs.Ingress.Deploy && len(kcs.Ingress.Annotations) == 0 {
			warnings = append(warnings, "ingress annotations are not set, make sure that the ingress controller supports tls passthrough")
		}
	}

	svcWarnings, err := validateService(&kcs.Service)
	if err != nil {
		return warnings, err
	}
	warnings = append(warnings, svcWarnings...)

	if err := c.validatePatches(kcs.Patches); err != nil {
		return warnings, err
	}

	return warnings, nil
}

// validateService validates service configuration.
func validateService(serviceSpec *ServiceSpec) (admission.Warnings, error) {
	if serviceSpec == nil {
		return nil, nil
	}

	ports := []struct {
		name  string
		value int
	}{
		{"apiPort", serviceSpec.APIPort},
		{"konnectivityPort", serviceSpec.KonnectivityPort},
	}

	for _, port := range ports {
		if port.value != 0 && (port.value < 1 || port.value > 65535) {
			return nil, fmt.Errorf("service.%s must be in the range 1-65535, got %d", port.name, port.value)
		}
	}

	if serviceSpec.APIPort != 0 && serviceSpec.APIPort == serviceSpec.KonnectivityPort {
		return nil, fmt.Errorf("service.apiPort and service.konnectivityPort must be different, both are %d", serviceSpec.APIPort)
	}

	// defaultNodePortRange mirrors the kube-apiserver default for --service-node-port-range (30000-32767).
	// It is duplicated here to avoid importing k8s.io/kubernetes from the API package.
	var defaultNodePortRange = utilnet.PortRange{Base: 30000, Size: 2768}

	var warnings admission.Warnings
	if serviceSpec.Type == corev1.ServiceTypeNodePort {
		for _, port := range ports {
			if port.value != 0 && !defaultNodePortRange.Contains(port.value) {
				warnings = append(warnings, fmt.Sprintf(
					"service.%s %d is outside the default NodePort range %s; it will be rejected unless the hosting cluster's kube-apiserver --service-node-port-range allows it",
					port.name, port.value, defaultNodePortRange.String()))
			}
		}
	}

	return warnings, nil
}

// validatePatches validates the Patches spec.
func (c *ClusterValidator) validatePatches(patches []ComponentPatch) error {
	for i, p := range patches {
		switch p.Patch.Type {
		case JSONPatchType, StrategicMergePatchType, MergePatchType:
			// valid
		default:
			return fmt.Errorf("invalid patch type %q at index %d: must be one of json, strategic, merge", p.Patch.Type, i)
		}
	}
	return nil
}

// validateCertificates validates the Certificates spec.
//
// It takes a *ClusterSpec rather than a *Cluster so that it can be shared by
// every resource carrying a ClusterSpec. A K0smotronControlPlane's spec is
// copied verbatim into the child k0smotron Cluster, so a value this function
// rejects must be rejected at admission on BOTH resources. Validating only the
// Cluster would let an invalid K0smotronControlPlane be admitted and then have
// its child Cluster Create rejected by this same rule inside the controller,
// leaving the hosted control plane permanently unprovisioned with the reason
// visible only in controller logs.
func validateCertificates(kcs *ClusterSpec) error {
	if kcs.Certificates == nil {
		return nil
	}

	if kcs.Certificates.Duration != nil && kcs.Certificates.Duration.Duration <= 0 {
		return fmt.Errorf("spec.certificates.duration must be positive")
	}

	if kcs.Certificates.RenewBefore != nil && kcs.Certificates.RenewBefore.Duration <= 0 {
		return fmt.Errorf("spec.certificates.renewBefore must be positive")
	}

	if kcs.Certificates.Duration == nil || kcs.Certificates.RenewBefore == nil {
		return nil
	}

	if kcs.Certificates.RenewBefore.Duration >= kcs.Certificates.Duration.Duration {
		return fmt.Errorf("spec.certificates.renewBefore must be less than duration")
	}

	return nil
}

// validateVersionSuffix checks if the version has a k0s suffix and returns a warning if it doesn't
func (c *ClusterValidator) validateVersionSuffix(version string) admission.Warnings {
	warnings := admission.Warnings{}
	// When using CAPI clusterclass version can be specified with a +k0s. suffix.
	if version != "" && (!strings.Contains(version, "-k0s.") && !strings.Contains(version, "+k0s.")) {
		warnings = append(warnings, fmt.Sprintf("The specified version '%s' requires a k0s suffix (k0s.<number>). Using '%s-k0s.0' instead.", version, version))
	}

	return warnings
}

// Default sets default values for the Cluster resource.
func (c *ClusterDefaulter) Default(ctx context.Context, kmc *Cluster) error {
	if kmc == nil {
		return fmt.Errorf("expected a Cluster object but got nil")
	}

	if kmc.Spec.Replicas == 0 {
		kmc.Spec.Replicas = 1
	}

	if kmc.Spec.Version == "" {
		kmc.Spec.Version = c.defaultVersion(ctx)
	}

	if kmc.Spec.Service.Type == "" {
		kmc.Spec.Service.Type = corev1.ServiceTypeClusterIP
		kmc.Spec.Service.APIPort = 30443
		kmc.Spec.Service.KonnectivityPort = 30132
	}

	if kmc.Spec.Storage.Etcd.Image == "" {
		kmc.Spec.Storage.Etcd.Image = DefaultEtcdImage
	}

	if kmc.Spec.Ingress != nil {
		if kmc.Spec.Ingress.Deploy == nil {
			kmc.Spec.Ingress.Deploy = new(true)
		}
	}

	return nil
}

// defaultVersion only resolves a new version on create. On update it keeps the version the cluster
// already had, so a cluster without spec.version is not upgraded when the resolved version changes.
func (c *ClusterDefaulter) defaultVersion(ctx context.Context) string {
	req, err := admission.RequestFromContext(ctx)
	if err == nil && req.Operation == admissionv1.Update {
		oldKmc := &Cluster{}
		if err := json.Unmarshal(req.OldObject.Raw, oldKmc); err == nil && oldKmc.Spec.Version != "" {
			return oldKmc.Spec.Version
		}
		return DefaultK0SVersion
	}

	if c.DefaultVersion != nil {
		return c.DefaultVersion(ctx)
	}
	return DefaultK0SVersion
}

var _ admission.Defaulter[*Cluster] = &ClusterDefaulter{}
var _ admission.Validator[*Cluster] = &ClusterValidator{}

// SetupK0smotronClusterWebhookWithManager sets up the webhook with the manager.
func SetupK0smotronClusterWebhookWithManager(mgr ctrl.Manager, defaulter *ClusterDefaulter) error {
	return ctrl.NewWebhookManagedBy(mgr, &Cluster{}).
		WithDefaulter(defaulter).
		WithValidator(&ClusterValidator{}).
		Complete()
}
