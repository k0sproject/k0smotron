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
	"crypto/md5"
	"fmt"
	"strings"

	"github.com/k0sproject/version"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// ClusterControlPlaneFunctionalCondition surfaces details about the functionality of the control plane.
	ClusterControlPlaneFunctionalCondition = "ControlPlaneFunctional"

	// ClusterControlPlaneFunctionalReason surfaces when the control plane is functional because the
	// kube-system namespace has been found in the workload cluster.
	ClusterControlPlaneFunctionalReason = "KubeSystemNamespaceFound"

	// ClusterDeletingCondition surfaces details about ongoing deletion of the Cluster.
	ClusterDeletingCondition = "Deleting"

	// ClusterNotDeletingReason surfaces when the Cluster is not deleting because the
	// DeletionTimestamp is not set.
	ClusterNotDeletingReason = "NotDeleting"

	// InternalErrorReason surfaces unexpected failures.
	InternalErrorReason = "InternalError"

	// ClusterDeletingDeletionCompletedReason surfaces when the Cluster deletion has been completed.
	// This reason is set prior the `k0smotron.io/finalizer` finalizer is removed.
	// This means that the object will go away (i.e. be removed from etcd), except if there are other
	// finalizers on the Cluster object.
	ClusterDeletingDeletionCompletedReason = "Completed"

	// ClusterControlPlaneUpToDateCondition surfaces details about whether the control plane is up to date with the Cluster spec.
	ClusterControlPlaneUpToDateCondition = "ControlPlaneUpToDate"

	// ClusterControlPlaneReplicasUpToDateReason surfaces when the control plane is up to date with the Cluster spec.
	ClusterControlPlaneReplicasUpToDateReason = "AllReplicasUpToDate"

	// ClusterControlPlaneNotAllReplicasUpToDateReason surfaces when the control plane is not up to date with the Cluster spec yet.
	ClusterControlPlaneNotAllReplicasUpToDateReason = "NotAllReplicasUpToDate"

	// ClusterControlPlaneNoReadyReplicasReason surfaces when the control plane does not have any ready replicas.
	ClusterControlPlaneNoReadyReplicasReason = "NoReadyReplicas"

	// ClusterControlPlaneScalingCondition surfaces details about whether the control plane is scaling.
	ClusterControlPlaneScalingCondition = "ControlPlaneScaling"

	// ClusterControlPlaneScaledUpReason surfaces when the control plane is scaling up.
	ClusterControlPlaneScaledUpReason = "ScalingUp"

	// ClusterControlPlaneScaledDownReason surfaces when the control plane is scaling down.
	ClusterControlPlaneScaledDownReason = "ScalingDown"

	// ClusterControlPlaneNotScalingReason surfaces when the control plane is not scaling because is not needed.
	ClusterControlPlaneNotScalingReason = "ControlPlaneWithDesiredReplicas"

	// ClusterControlPlaneExposedCondition surfaces details about whether the control plane service is exposed.
	ClusterControlPlaneExposedCondition = "ControlPlaneExposed"

	// ClusterControlPlaneExposedReason surfaces details about whether the control plane service is exposed.
	ClusterControlPlaneExposedReason = "ClusterWithExternalAddress"

	// ClusterKubeconfigSecretAvailableCondition surfaces details about the availability of the kubeconfig secret for the workload cluster.
	ClusterKubeconfigSecretAvailableCondition = "KubeconfigSecretAvailable"

	// ClusterCertificatesAvailableCondition surfaces details about the availability of the certificates for the workload cluster.
	ClusterCertificatesAvailableCondition = "CertificatesAvailable"

	// ClusterAvailableCondition surfaces details about the overall availability of the cluster meaning ControlPlaneFunctionalCondition is true,
	// ClusterKubeconfigSecretAvailableCondition is true and ClusterControlPlaneUpToDateCondition is true.
	ClusterAvailableCondition = "Available"

	// CreatedReason surfaces when a resource has been created.
	CreatedReason = "Created"

	// NotFoundReason surfaces when a resource is not found.
	NotFoundReason = "NotFound"

	// AnnotationKeyClusterSpecHash is the annotation key used to store the hash of the desired cluster specification. This
	// is used to detect changes in the specification.
	AnnotationKeyClusterSpecHash = "k0smotron.io/cluster-spec-hash"

	// ClusterCertificatesExpiringCondition surfaces certificates that are within
	// their renewal window or already expired. It has negative polarity: True
	// means attention is needed.
	ClusterCertificatesExpiringCondition = "CertificatesExpiring"

	// ClusterCertificatesValidReason surfaces that every managed certificate is
	// comfortably within its validity period.
	ClusterCertificatesValidReason = "Valid"

	// ClusterCertificatesRenewalDueReason surfaces that at least one managed
	// certificate is within its renewal window.
	ClusterCertificatesRenewalDueReason = "RenewalDue"

	// ClusterCertificatesExpiredReason surfaces that at least one managed
	// certificate has already expired.
	ClusterCertificatesExpiredReason = "CertificatesExpired"

	// ClusterCertificatesWaitingForReportReason surfaces that the child
	// k0smotron Cluster exists but has not yet run its own certificate
	// reconciliation, so there are no certificate conditions to mirror. It
	// lives here, with every sibling reason for the same conditions, because
	// operators and tooling match on Reason: it is part of the API contract.
	ClusterCertificatesWaitingForReportReason = "WaitingForCertificateReport"
)

const (
	// RenewCertificatesAnnotation forces immediate renewal of every leaf
	// certificate k0smotron signs for this cluster, regardless of the renewal
	// threshold. The controller removes the annotation once renewal completes,
	// so its value is irrelevant.
	RenewCertificatesAnnotation = "k0smotron.io/renew-certificates"
)

// ClusterSpec defines the desired state of K0smotronCluster
type ClusterSpec struct {
	// RemoteHostCluster defines the configuration for deploying the k0s control plane in a remote hosting cluster.
	// If not specified, k0smotron will deploy the control plane in the management cluster.
	// +kubebuilder:validation:Optional
	RemoteHostCluster *RemoteHostClusterSpec `json:"remoteHostCluster,omitempty"`
	// Replicas is the desired number of replicas of the k0s control planes.
	// If unspecified, defaults to 1. If the value is above 1, k0smotron requires spec.storage.kine.dataSourceURL to be set.
	// Recommended value is 3.
	//+kubebuilder:validation:Optional
	//+kubebuilder:default=1
	Replicas int32 `json:"replicas,omitempty"`
	// Image defines the k0s image to be deployed. If empty k0smotron
	// will pick it automatically. Must not include the image tag.
	//+kubebuilder:default=quay.io/k0sproject/k0s
	Image string `json:"image,omitempty"`
	// ServiceAccount defines the service account to be used by both k0s and etcd StatefulSets.
	//+kubebuilder:validation:Optional
	ServiceAccount string `json:"serviceAccount,omitempty"`
	// Version defines the k0s version to be deployed. If empty k0smotron
	// will pick it automatically.
	//+kubebuilder:validation:Optional
	Version string `json:"version,omitempty"`
	// ExternalAddress defines k0s external address. See https://docs.k0sproject.io/stable/configuration/#specapi
	// Will be detected automatically for service type LoadBalancer.
	//+kubebuilder:validation:Optional
	ExternalAddress string `json:"externalAddress,omitempty"`
	// Ingress defines the ingress configuration.
	//+kubebuilder:validation:Optional
	Ingress *IngressSpec `json:"ingress,omitempty"`
	// Service defines the service configuration.
	//+kubebuilder:validation:Optional
	//+kubebuilder:default={"type":"ClusterIP","apiPort":30443,"konnectivityPort":30132}
	Service ServiceSpec `json:"service,omitempty"`
	// Persistence defines the persistence configuration. If empty k0smotron
	// will use emptyDir as a volume. See https://docs.k0smotron.io/stable/configuration/#persistence
	//+kubebuilder:validation:Optional
	Persistence PersistenceSpec `json:"persistence,omitempty"`
	// Storage defines the storage backend configuration.
	//+kubebuilder:validation:Optional
	Storage StorageSpec `json:"storage,omitempty"`
	// k0sConfig defines the k0s configuration. Note, that some fields will be overwritten by k0smotron.
	// If empty, will be used default configuration. @see https://docs.k0sproject.io/stable/configuration/
	//+kubebuilder:validation:Optional
	//+kubebuilder:pruning:PreserveUnknownFields
	K0sConfig *unstructured.Unstructured `json:"k0sConfig,omitempty"`
	// CertificateRefs defines the certificate references.
	CertificateRefs []CertificateRef `json:"certificateRefs,omitempty"`
	// Manifests allows to specify list of volumes with manifests to be
	// deployed in the cluster. The volumes will be mounted
	// in /var/lib/k0s/manifests/<manifests.name>, for this reason each
	// manifest is a stack. K0smotron allows any kind of volume, but the
	// recommendation is to use secrets and configmaps.
	// For more information check:
	// https://docs.k0sproject.io/stable/manifests/ and
	// https://kubernetes.io/docs/concepts/storage/volumes
	//+kubebuilder:validation:Optional
	Manifests []v1.Volume `json:"manifests,omitempty"`
	// Mounts allows to specify list of volumes with any files to be
	// mounted in the controlplane pod. K0smotron allows any kind of volume, but the
	// recommendation is to use secrets and configmaps.
	// For more information check:
	// https://kubernetes.io/docs/concepts/storage/volumes
	//+kubebuilder:validation:Optional
	Mounts []Mount `json:"mounts,omitempty"`
	// ControlPlaneFlags allows to configure additional flags for k0s
	// control plane and to override existing ones. The default flags are
	// kept unless they are overriden explicitly. Flags with arguments must
	// be specified as a single string, e.g. --some-flag=argument
	//+kubebuilder:validation:Optional
	ControlPlaneFlags []string `json:"controlPlaneFlags,omitempty"`
	// Monitoring defines the monitoring configuration.
	//+kubebuilder:validation:Optional
	Monitoring MonitoringSpec `json:"monitoring,omitempty"`

	// TopologySpreadConstraints will be passed directly to BOTH etcd and k0s pods.
	// See https://kubernetes.io/docs/concepts/scheduling-eviction/topology-spread-constraints/ for more information.
	TopologySpreadConstraints []v1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
	// Resources describes the compute resource requirements for the control plane pods.
	Resources v1.ResourceRequirements `json:"resources,omitempty"`
	// KubeconfigSecretMetadata specifies metadata (labels and annotations) to be propagated to the kubeconfig Secret
	// created for the workload cluster.
	// Note: This metadata will have precedence over default labels/annotations on the Secret.
	// +kubebuilder:validation:Optional
	KubeconfigSecretMetadata SecretMetadata `json:"kubeconfigSecretMetadata,omitempty,omitzero"`
	// Patches defines patches to apply to generated resources (StatefulSet, Service, ConfigMap, etc.).
	// Patches are applied after generation and before apply. Target resources are matched by Kind and app.kubernetes.io/component label.
	// For the full list of generated resources and their component labels, see https://docs.k0smotron.io/stable/generated-resources/.
	// +kubebuilder:validation:Optional
	Patches []ComponentPatch `json:"patches,omitempty"`
	// Certificates configures certificate lifetime and renewal.
	//+kubebuilder:validation:Optional
	Certificates *CertificatesSpec `json:"certificates,omitempty"`
}

// RemoteHostClusterSpec defines the configuration for deploying the k0s control plane in a remote hosting cluster.
type RemoteHostClusterSpec struct {
	// KubeconfigRef is the reference to the kubeconfig of the hosting cluster.
	// This kubeconfig will be used to deploy the k0s control plane.
	//+kubebuilder:validation:Optional
	KubeconfigRef *KubeconfigRef `json:"kubeconfigRef,omitempty"`
	// When true, resources consumed by HCP StatefulSet are copied from the
	// management cluster to the remote host cluster on each reconciliation and deleted with the Cluster.
	//+kubebuilder:default=false
	//+kubebuilder:validation:Optional
	SyncReferencedObjects bool `json:"syncReferencedObjects,omitempty"`
}

// ComponentPatch defines a patch to apply to a generated resource.
type ComponentPatch struct {
	// Target selects which generated resource to patch.
	// +kubebuilder:validation:Required
	Target PatchTarget `json:"target"`
	// Patch defines the patch type and content to apply.
	// +kubebuilder:validation:Required
	Patch PatchSpec `json:"patch"`
}

// PatchTarget selects the generated resource to patch.
type PatchTarget struct {
	// Kind is the Kubernetes Kind of the target resource (e.g. "StatefulSet", "Service", "ConfigMap").
	// +kubebuilder:validation:Required
	Kind string `json:"kind"`
	// Component is the value of the app.kubernetes.io/component label on the target resource.
	// +kubebuilder:validation:Required
	Component string `json:"component"`
}

// PatchSpec defines the patch type and content to apply.
type PatchSpec struct {
	// Type is the patch type to apply: "json", "merge", or "strategic".
	// +kubebuilder:validation:Enum=json;strategic;merge
	// +kubebuilder:validation:Required
	Type PatchType `json:"type"`
	// Content is the patch content (JSON/YAML). The format depends on Type.
	// +kubebuilder:validation:Required
	Content string `json:"content"`
}

// PatchType defines the type of patch to apply.
type PatchType string

const (
	// JSONPatchType is RFC 6902 JSON Patch (array of operations).
	JSONPatchType PatchType = "json"
	// StrategicMergePatchType is Kubernetes strategic merge patch.
	StrategicMergePatchType PatchType = "strategic"
	// MergePatchType is RFC 7386 JSON Merge Patch.
	MergePatchType PatchType = "merge"
)

// SecretMetadata defines metadata to be propagated to the bootstrap Secret
type SecretMetadata struct {
	// Labels to be added to the bootstrap Secret
	// +kubebuilder:validation:Optional
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations to be added to the bootstrap Secret
	// +kubebuilder:validation:Optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// IngressSpec defines the ingress configuration for accessing the Kubernetes API and konnectivity server via host names
type IngressSpec struct {
	// Deploy defines whether to deploy an ingress resource for the cluster or let the user do it manually.
	// Default: true
	Deploy *bool `json:"deploy,omitempty"`
	// Port defines the port used by the ingress controller
	//+kubebuilder:validation:Optional
	//+kubebuilder:default=443
	Port int64 `json:"port,omitempty"`
	//+kubebuilder:validation:Required
	APIHost string `json:"apiHost,omitempty"`
	//+kubebuilder:validation:Required
	KonnectivityHost string `json:"konnectivityHost,omitempty"`
	// ClassName defines the ingress class name to be used by the ingress controller.
	//+kubebuilder:validation:Optional
	ClassName *string `json:"className,omitempty"`
	// Annotations defines extra annotations to be added to the ingress controller service.
	//+kubebuilder:validation:Optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

var ingressCompatibleVersions = []*version.Version{
	version.MustParse("v1.34.1+k0s.0"),
}

// coreVersion returns the version without prerelease and metadata (eg v1.2.3 from v1.2.3-rc1+k0s.0).
func coreVersion(v *version.Version) *version.Version {
	seg := v.Segments()
	return version.MustParse(fmt.Sprintf("v%d.%d.%d", seg[0], seg[1], seg[2]))
}

// Validate checks if the ingress controller is compatible with the given k0s version
func (i *IngressSpec) Validate(clusterVersion string) (admission.Warnings, error) {
	warnings := admission.Warnings{}
	v, err := version.NewVersion(clusterVersion)
	if err != nil {
		return warnings, fmt.Errorf("failed to parse k0s version %s: %w", clusterVersion, err)
	}

	for _, iv := range ingressCompatibleVersions {
		if v.Segments()[1] == iv.Segments()[1] {
			if coreVersion(v).LessThan(coreVersion(iv)) {
				return warnings, fmt.Errorf("ingress controller is not supported with k0s version %s, minimum supported version for ingress is %s", clusterVersion, iv.String())
			}
		}
	}

	if i.Deploy != nil && *i.Deploy && len(i.Annotations) == 0 {
		warnings = append(warnings, "no annotations specified for the ingress controller, make sure that ingress controller supports tls passthrough")
	}

	return warnings, nil
}

// Mount defines a volume to be mounted in the control plane pod,
// along with the mount path and read-only flag.
type Mount struct {
	Path string `json:"path"`
	// ReadOnly specifies whether the volume should be mounted as read-only. (default: false, except for ConfigMaps and Secrets)
	//+kubebuilder:validation:Optional
	ReadOnly        bool `json:"readOnly,omitempty"`
	v1.VolumeSource `json:",inline"`
}

const (
	defaultK0SImage = "quay.io/k0sproject/k0s"
	// DefaultK0SVersion is the default k0s version used by k0smotron if no version is specified in the ClusterSpec.
	DefaultK0SVersion = "v1.27.9-k0s.0"
	// DefaultK0SSuffix is the default suffix added to the k0s version if no suffix is specified.
	// This is needed because k0s images are tagged with -k0s.X suffix.
	DefaultK0SSuffix = "k0s.0"
	// DefaultEtcdImage is the default etcd image used by k0smotron if no image is specified in the ClusterSpec.
	DefaultEtcdImage = "quay.io/k0sproject/etcd:v3.7.4"
)

// GetImage returns the full image name with tag for the k0s image to be deployed,
// based on the ClusterSpec.
func (c *ClusterSpec) GetImage() string {
	k0sVersion := c.Version
	if k0sVersion == "" {
		k0sVersion = DefaultK0SVersion
	}

	// Ensure any version with +k0s. is converted to -k0s. for image tagging
	k0sVersion = strings.Replace(k0sVersion, "+k0s.", "-k0s.", 1)

	if !strings.Contains(k0sVersion, "-k0s.") {
		k0sVersion = fmt.Sprintf("%s-%s", k0sVersion, DefaultK0SSuffix)
	}

	if c.Image == "" {
		return fmt.Sprintf("%s:%s", defaultK0SImage, k0sVersion)
	}

	return fmt.Sprintf("%s:%s", c.Image, k0sVersion)
}

// nativeKonnectivityMinVersion is the first k0s release whose konnectivity
// agent honors spec.konnectivity.externalAddress (k0s commit c5b3a4ef, first
// released in v1.35.1+k0s.0). Below this, the field is accepted but silently
// ignored, so k0smotron must ship its own konnectivity agent manifest for the
// ingress topology. Compared on Core() (major.minor.patch) since the
// "+k0s.N"/"-k0s.N" build suffix is not meaningful for this decision.
var nativeKonnectivityMinVersion = version.MustParse("v1.35.1")

// HasNativeIngressKonnectivity reports whether the target k0s version deploys
// the ingress konnectivity agent itself (pointed at externalAddress). When
// false, k0smotron ships its own konnectivity agent manifest instead (see
// generateKonnectivityIngressConfigMap). An unparseable version falls back to
// false so we keep shipping the manifest rather than silently lose konnectivity.
func (c *ClusterSpec) HasNativeIngressKonnectivity() bool {
	k0sVersion := c.Version
	if k0sVersion == "" {
		k0sVersion = DefaultK0SVersion
	}
	v, err := version.NewVersion(k0sVersion)
	if err != nil {
		return false
	}
	return !coreVersion(v).LessThan(coreVersion(nativeKonnectivityMinVersion))
}

// GetConditions returns the conditions of the Cluster status.
func (kmc *Cluster) GetConditions() []metav1.Condition {
	return kmc.Status.Conditions
}

// SetConditions sets the conditions on the Cluster status.
func (kmc *Cluster) SetConditions(conditions []metav1.Condition) {
	kmc.Status.Conditions = conditions
}

// ClusterStatus defines the observed state of K0smotronCluster
type ClusterStatus struct {
	// Replicas is the total number of pods targeted by this cluster
	Replicas int32 `json:"replicas,omitempty"`
	// ReadyReplicas is the number of controlplane pods targeted by this Cluster with a Ready Condition.
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
	// UpdatedReplicas is the number of pods targeted by this Cluster that have been updated to match the Cluster spec.
	UpdatedReplicas int32 `json:"updatedReplicas,omitempty"`
	// selector is the label selector for pods that should match the replicas count.
	Selector string `json:"selector,omitempty"`
	// Conditions represents the observations of the k0smotron cluster's state.
	// Known condition types are Available, Deleting.
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// deprecated groups all the status fields that are deprecated and will be removed when all the nested field are removed.
	// +optional
	Deprecated *ClusterStatusDeprecated `json:"deprecated,omitempty"`
}

// ClusterStatusDeprecated defines the observed state of K0smotronCluster for deprecated fields, which will be removed in future versions.
type ClusterStatusDeprecated struct {
	// v1beta1 groups all the status fields that are deprecated and will be removed when support for v1beta1 will be dropped.
	// +optional
	V1Beta1 *ClusterStatusV1beta1Deprecated `json:"v1beta1,omitempty"`
}

// ClusterStatusV1beta1Deprecated defines the observed state of K0smotronCluster for v1beta1, which is deprecated and will be removed in future versions.
type ClusterStatusV1beta1Deprecated struct {
	ReconciliationStatus string `json:"reconciliationStatus,omitempty"`
	Ready                bool   `json:"ready,omitempty"`
}

// GetReconciliationStatus returns the reconciliation status of the Cluster.
func (kmc *Cluster) GetReconciliationStatus() string {
	if kmc.Status.Deprecated != nil && kmc.Status.Deprecated.V1Beta1 != nil {
		return kmc.Status.Deprecated.V1Beta1.ReconciliationStatus
	}
	return ""
}

// GetReadyStatus returns the ready status of the Cluster.
func (kmc *Cluster) GetReadyStatus() bool {
	if kmc.Status.Deprecated != nil && kmc.Status.Deprecated.V1Beta1 != nil {
		return kmc.Status.Deprecated.V1Beta1.Ready
	}
	return false
}

// SetReconciliationStatus sets the reconciliation status of the Cluster.
func (kmc *Cluster) SetReconciliationStatus(status string) {
	if kmc.Status.Deprecated == nil {
		kmc.Status.Deprecated = &ClusterStatusDeprecated{}
	}
	if kmc.Status.Deprecated.V1Beta1 == nil {
		kmc.Status.Deprecated.V1Beta1 = &ClusterStatusV1beta1Deprecated{}
	}
	kmc.Status.Deprecated.V1Beta1.ReconciliationStatus = status
}

// SetReadyStatus sets the ready status of the Cluster.
func (kmc *Cluster) SetReadyStatus(ready bool) {
	if kmc.Status.Deprecated == nil {
		kmc.Status.Deprecated = &ClusterStatusDeprecated{}
	}
	if kmc.Status.Deprecated.V1Beta1 == nil {
		kmc.Status.Deprecated.V1Beta1 = &ClusterStatusV1beta1Deprecated{}
	}
	kmc.Status.Deprecated.V1Beta1.Ready = ready
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:resource:shortName=kmc
// +kubebuilder:storageversion

// Cluster is the Schema for the k0smotronclusters API
type Cluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	//+kubebuilder:validation:Optional
	//+kubebuilder:default={service:{type:NodePort}}
	Spec   ClusterSpec   `json:"spec,omitempty"`
	Status ClusterStatus `json:"status,omitempty"`
}

// ServiceSpec defines the service configuration for the k0s control plane.
type ServiceSpec struct {
	//+kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	//+kubebuilder:default=ClusterIP
	Type v1.ServiceType `json:"type"`
	// APIPort defines the kubernetes API port. If empty k0smotron
	// will pick it automatically.
	//+kubebuilder:validation:Optional
	//+kubebuilder:default=30443
	APIPort int `json:"apiPort,omitempty"`
	// KonnectivityPort defines the konnectivity port. If empty k0smotron
	// will pick it automatically.
	//+kubebuilder:validation:Optional
	//+kubebuilder:default=30132
	KonnectivityPort int `json:"konnectivityPort,omitempty"`
}

//+kubebuilder:object:root=true

// ClusterList contains a list of K0smotronCluster
type ClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Cluster `json:"items"`
}

// CertificatesSpec configures the lifetime and renewal of the certificates
// k0smotron signs for this cluster.
type CertificatesSpec struct {
	// Duration is the requested validity period for certificates k0smotron
	// signs. Leaf certificates are additionally clamped so that they never
	// outlive the CA that issued them.
	//+kubebuilder:default="8760h"
	//+kubebuilder:validation:Optional
	Duration *metav1.Duration `json:"duration,omitempty"`

	// RenewBefore is how long before expiry a certificate is renewed. It must
	// be positive and shorter than Duration.
	//+kubebuilder:default="720h"
	//+kubebuilder:validation:Optional
	RenewBefore *metav1.Duration `json:"renewBefore,omitempty"`
}

// PersistenceSpec defines the persistence configuration for the k0s control plane.
type PersistenceSpec struct {
	//+kubebuilder:validation:Enum:emptyDir;hostPath;pvc
	//+kubebuilder:default=emptyDir
	Type string `json:"type"`
	// PersistentVolumeClaim defines the PVC configuration. Will be used as is in case of .spec.persistence.type is pvc.
	//+kubebuilder:validation:Optional
	PersistentVolumeClaim *PersistentVolumeClaim `json:"persistentVolumeClaim,omitempty"`
	// AutoDeletePVCs defines whether the PVC should be deleted when the cluster is deleted.
	//+kubebuilder:default=false
	//+kubebuilder:validation:Optional
	AutoDeletePVCs bool `json:"autoDeletePVCs,omitempty"`
	// HostPath defines the host path configuration. Will be used as is in case of .spec.persistence.type is hostPath.
	//+kubebuilder:validation:Optional
	HostPath string `json:"hostPath,omitempty"`
}

// PersistentVolumeClaim is a user's request for and claim to a persistent volume
type PersistentVolumeClaim struct {
	metav1.TypeMeta `json:",inline"`
	// Standard object's metadata.
	// More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#metadata
	// +optional
	ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	// spec defines the desired characteristics of a volume requested by a pod author.
	// More info: https://kubernetes.io/docs/concepts/storage/persistent-volumes#persistentvolumeclaims
	// +optional
	Spec v1.PersistentVolumeClaimSpec `json:"spec,omitempty" protobuf:"bytes,2,opt,name=spec"`

	// status represents the current information/status of a persistent volume claim.
	// Read-only.
	// More info: https://kubernetes.io/docs/concepts/storage/persistent-volumes#persistentvolumeclaims
	// +optional
	Status v1.PersistentVolumeClaimStatus `json:"status,omitempty" protobuf:"bytes,3,opt,name=status"`
}

// ObjectMeta defines metadata for Kubernetes objects. This is a simplified version of metav1.ObjectMeta
// used in the ClusterSpec to avoid importing the entire metav1 package in the API definition.
type ObjectMeta struct {
	// +optional
	Name string `json:"name,omitempty" protobuf:"bytes,1,opt,name=name"`

	// +optional
	Namespace string `json:"namespace,omitempty" protobuf:"bytes,3,opt,name=namespace"`

	// +optional
	Labels map[string]string `json:"labels,omitempty" protobuf:"bytes,11,rep,name=labels"`

	// +optional
	Annotations map[string]string `json:"annotations,omitempty" protobuf:"bytes,12,rep,name=annotations"`

	// +optional
	// +patchStrategy=merge
	Finalizers []string `json:"finalizers,omitempty" patchStrategy:"merge" protobuf:"bytes,14,rep,name=finalizers"`
}

// MonitoringSpec defines the monitoring configuration for the k0s control plane.
type MonitoringSpec struct {
	// Enabled enables prometheus sidecar that scrapes metrics from the child cluster system components and expose
	// them as usual kubernetes pod metrics.
	Enabled bool `json:"enabled"`
	// PrometheusImage defines the image used for the prometheus sidecar.
	//+kubebuilder:default="quay.io/k0sproject/prometheus:v2.44.0"
	PrometheusImage string `json:"prometheusImage"`
	// ProxyImage defines the image used for the nginx proxy sidecar.
	//+kubebuilder:default="nginx:1.19.10"
	ProxyImage string `json:"proxyImage"`
}

// StorageType defines the storage backend type for the k0s control plane.
type StorageType string

const (
	// StorageTypeEtcd defines the etcd storage backend type for the k0s control plane.
	StorageTypeEtcd StorageType = "etcd"
	// StorageTypeKine defines the kine storage backend type for the k0s control plane.
	StorageTypeKine StorageType = "kine"
	// StorageTypeNATS defines the embedded NATS JetStream storage backend.
	// This is experimental and does not support scaling (replicas must remain fixed after creation).
	// For production HA use cases, prefer the kine storage type with an external NATS cluster
	// by setting spec.storage.kine.dataSourceURL to a nats:// URL pointing to your own cluster.
	StorageTypeNATS StorageType = "nats"
)

// NATSSpec defines the configuration for the embedded NATS JetStream storage backend.
type NATSSpec struct {
	// Persistence defines the persistence configuration for the embedded NATS JetStream store.
	//+kubebuilder:validation:Optional
	Persistence StoragePersistenceSpec `json:"persistence,omitempty"`
}

// KineSpec defines kine datasource configuration.
type KineSpec struct {
	// DataSourceURL defines the kine datasource URL.
	//+kubebuilder:validation:Optional
	DataSourceURL string `json:"dataSourceURL,omitempty"`
	// DataSourceSecretName defines the name of the secret containing the kine datasource URL.
	//+kubebuilder:validation:Optional
	DataSourceSecretName string `json:"dataSourceSecretName,omitempty"`
}

// StorageSpec defines the storage backend configuration for the k0s control plane.
type StorageSpec struct {
	// Type defines the storage backend type. Can be etcd, kine, or nats.
	//+kubebuilder:validation:Enum=etcd;kine;nats
	//+kubebuilder:default=etcd
	Type StorageType `json:"type,omitempty"`
	// Kine defines the kine storage configuration.
	//+kubebuilder:validation:Optional
	Kine KineSpec `json:"kine,omitempty"`
	// Etcd defines the etcd storage configuration.
	//+kubebuilder:default={"image":"quay.io/k0sproject/etcd:v3.7.4","persistence":{}}
	Etcd EtcdSpec `json:"etcd,omitempty"`
	// NATS defines the embedded NATS JetStream storage configuration.
	// Used when Type is set to nats.
	//+kubebuilder:validation:Optional
	NATS NATSSpec `json:"nats,omitempty"`
}

// EtcdSpec defines the etcd configuration for the k0s control plane.
type EtcdSpec struct {
	// Image defines the etcd image to be deployed.
	//+kubebuilder:default="quay.io/k0sproject/etcd:v3.7.4"
	Image string `json:"image"`
	// Args defines the etcd arguments.
	//+kubebuilder:validation:Optional
	Args []string `json:"args,omitempty"`
	// Persistence defines the persistence configuration.
	//+kubebuilder:validation:Optional
	Persistence StoragePersistenceSpec `json:"persistence"`
	// AutoDeletePVCs defines whether the PVC should be deleted when the etcd cluster is deleted.
	//+kubebuilder:default=false
	//+kubebuilder:validation:Optional
	AutoDeletePVCs bool `json:"autoDeletePVCs,omitempty"`
	// DefragJob defines the etcd defragmentation job configuration.
	//+kubebuilder:validation:Optional
	DefragJob DefragJob `json:"defragJob"`
	// Resources defines the compute resource requirements for the etcd container.
	//+kubebuilder:validation:Optional
	Resources v1.ResourceRequirements `json:"resources,omitempty"`
}

// DefragJob defines the configuration for the etcd defragmentation job.
type DefragJob struct {
	// Enabled enables the etcd defragmentation job.
	//+kubebuilder:default=false
	Enabled bool `json:"enabled"`
	// Schedule defines the etcd defragmentation job schedule.
	//+kubebuilder:default="0 12 * * *"
	Schedule string `json:"schedule"`
	// Rule defines the etcd defragmentation job defrag-rule.
	// For more information check: https://github.com/ahrtr/etcd-defrag/tree/main?tab=readme-ov-file#defragmentation-rule
	//+kubebuilder:default="dbQuotaUsage > 0.8 || dbSize - dbSizeInUse > 200*1024*1024"
	Rule string `json:"rule"`
	// Image defines the etcd defragmentation job image.
	//+kubebuilder:default="ghcr.io/ahrtr/etcd-defrag:v0.16.0"
	Image string `json:"image"`
}

// StoragePersistenceSpec defines the persistence configuration for storage backends like etcd or NATS.
type StoragePersistenceSpec struct {
	// StorageClass defines the storage class to be used. If empty, the default storage class is used.
	//+kubebuilder:validation:Optional
	StorageClass string `json:"storageClass"`
	// Size defines the size of the volume. Default: 1Gi
	//+kubebuilder:default="1Gi"
	//+kubebuilder:validation:Optional
	Size resource.Quantity `json:"size"`
}

// CertificateRef defines a reference to a certificate that should be included in the cluster configuration.
type CertificateRef struct {
	//+kubebuilder:validation:Enum=ca;sa;proxy;etcd;apiserver-etcd-client;etcd-peer;etcd-server
	Type string `json:"type"`
	//+kubebuilder:validation:Optional
	Name string `json:"name,omitempty"`
}

// KubeconfigRef defines the reference to the kubeconfig of the hosting cluster.
type KubeconfigRef struct {
	// Name is the name of the secret containing the kubeconfig of the hosting cluster.
	//+kubebuilder:validation:Required
	Name string `json:"name"`
	// Namespace is the namespace of the secret containing the kubeconfig of the hosting cluster.
	//+kubebuilder:validation:Required
	Namespace string `json:"namespace,omitempty"`
	// Key is the key in the secret containing the kubeconfig of the hosting cluster.
	//+kubebuilder:validation:Optional
	//+kubebuilder:default="value"
	Key string `json:"key,omitempty"`
}

// Add RBAC for the authorized diagnostics endpoint.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

func init() {
	SchemeBuilder.Register(&Cluster{}, &ClusterList{})
}

// GetStatefulSetName returns the name of the statefulset for the k0s control plane.
// The name is generated based on the cluster name and is shortened if it exceeds the
// Kubernetes name length limit.
func GetStatefulSetName(clusterName string) string {
	return shortName(fmt.Sprintf("kmc-%s", clusterName))
}

// GetStatefulSetName returns the name of the statefulset for the k0s control plane.
func (kmc *Cluster) GetStatefulSetName() string {
	return GetStatefulSetName(kmc.Name)
}

// GetNatsServiceName returns the name of the headless service used for NATS cluster routing.
func (kmc *Cluster) GetNatsServiceName() string {
	return kmc.getObjectName("kmc-%s-nats")
}

// GetNatsTokenSecretName returns the name of the Secret holding the NATS auth token.
func (kmc *Cluster) GetNatsTokenSecretName() string {
	return kmc.getObjectName("kmc-%s-nats-token")
}

// GetEtcdStatefulSetName returns the name of the statefulset for the etcd cluster.
func (kmc *Cluster) GetEtcdStatefulSetName() string {
	return kmc.getObjectName("kmc-%s-etcd")
}

// GetEtcdDefragJobName returns the name of the etcd defragmentation job.
func (kmc *Cluster) GetEtcdDefragJobName() string {
	return kmc.getObjectName("kmc-%s-defrag")
}

// GetAdminConfigSecretName returns the name of the secret containing the admin kubeconfig
// for the workload cluster.
func (kmc *Cluster) GetAdminConfigSecretName() string {
	// This is the form CAPI expects the secret to be named, don't try to shorten it
	return fmt.Sprintf("%s-kubeconfig", kmc.Name)
}

// GetEntrypointConfigMapName returns the name of the configmap containing the k0s entrypoint script.
func (kmc *Cluster) GetEntrypointConfigMapName() string {
	return kmc.getObjectName("kmc-entrypoint-%s-config")
}

// GetEtcdConfigMapName returns the name of the configmap containing the etcd configuration consumed by each etcd pod.
func (kmc *Cluster) GetEtcdConfigMapName() string {
	return kmc.getObjectName("kmc-%s-etcd-config")
}

// GetMonitoringConfigMapName returns the name of the configmap containing the prometheus
// configuration for monitoring the cluster.
func (kmc *Cluster) GetMonitoringConfigMapName() string {
	return kmc.getObjectName("kmc-prometheus-%s-config")
}

// GetMonitoringNginxConfigMapName returns the name of the configmap containing the nginx
// configuration for the prometheus sidecar.
func (kmc *Cluster) GetMonitoringNginxConfigMapName() string {
	return kmc.getObjectName("kmc-prometheus-%s-config-nginx")
}

// GetConfigMapName returns the name of the configmap containing the k0s configuration for the cluster.
func (kmc *Cluster) GetConfigMapName() string {
	return kmc.getObjectName("kmc-%s-config")
}

// GetServiceName returns the name of the service for the k0s control plane based on the
// service type specified in the ClusterSpec.
func (kmc *Cluster) GetServiceName() string {
	switch kmc.Spec.Service.Type {
	case v1.ServiceTypeNodePort:
		return kmc.GetNodePortServiceName()
	case v1.ServiceTypeLoadBalancer:
		return kmc.GetLoadBalancerServiceName()
	case v1.ServiceTypeClusterIP:
		return kmc.GetClusterIPServiceName()
	default:
		// The list of service types is limited and defined as enum in the CRD, so the default case should never be reached
		panic("unknown service type")
	}
}

// GetClusterIPServiceName returns the name of the service for the k0s control plane
// when service type is ClusterIP.
func (kmc *Cluster) GetClusterIPServiceName() string {
	return kmc.getObjectName("kmc-%s")
}

// GetEtcdServiceName returns the name of the service for the etcd cluster.
func (kmc *Cluster) GetEtcdServiceName() string {
	return kmc.getObjectName("kmc-%s-etcd")
}

// GetLoadBalancerServiceName returns the name of the service for the k0s control plane
// when service type is LoadBalancer.
func (kmc *Cluster) GetLoadBalancerServiceName() string {
	return kmc.getObjectName("kmc-%s-lb")
}

// GetNodePortServiceName returns the name of the service for the k0s control plane
// when service type is NodePort.
func (kmc *Cluster) GetNodePortServiceName() string {
	return kmc.getObjectName("kmc-%s-nodeport")
}

// GetVolumeName returns the name of the volume for the k0s control plane.
func (kmc *Cluster) GetVolumeName() string {
	return kmc.getObjectName("kmc-%s")
}

// GetIngressName returns the name of the ingress resource
func (kmc *Cluster) GetIngressName() string {
	return kmc.getObjectName("kmc-%s")
}

// GetIngressManifestsConfigMapName returns the name of the configmap containing the manifests needed for the ingress
func (kmc *Cluster) GetIngressManifestsConfigMapName() string {
	return kmc.getObjectName("kmc-%s-ingress")
}

// GetEndpointConfigMapName returns the name of the configmap containing the API server endpoint manifest
func (kmc *Cluster) GetEndpointConfigMapName() string {
	return kmc.getObjectName("kmc-%s-endpoint")
}

const kubeNameLengthLimit = 63

func (kmc *Cluster) getObjectName(pattern string) string {
	return shortName(fmt.Sprintf(pattern, kmc.Name))
}

func shortName(name string) string {
	if len(name) > kubeNameLengthLimit {
		return fmt.Sprintf("%s-%s", name[:kubeNameLengthLimit-6], fmt.Sprintf("%x", md5.Sum([]byte(name)))[:5])
	}
	return name
}
