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
	"hash/fnv"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/imdario/mergo"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/util/contract"
	"sigs.k8s.io/cluster-api/util/finalizers"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/cluster-api/util/predicates"
	"sigs.k8s.io/cluster-api/util/secret"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	kapi "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	kcerts "github.com/k0sproject/k0smotron/v2/internal/certs"
	"github.com/k0sproject/k0smotron/v2/internal/certs/report"
	"github.com/k0sproject/k0smotron/v2/internal/controller/util"
	"github.com/k0sproject/k0smotron/v2/internal/exec"
	"github.com/k0sproject/version"
)

const (
	// AnnotationKeyManagedBy is the annotation key that indicates which controller manages the infrastructure object
	AnnotationKeyManagedBy = "cluster.x-k8s.io/managed-by"

	// AnnotationValueManagedByK0smotron is the value for the managed-by annotation
	AnnotationValueManagedByK0smotron = "k0smotron"
)

var currentSpec kapi.ClusterSpec

// K0smotronController is the controller for K0smotronControlPlane objects.
type K0smotronController struct {
	client.Client
	SecretCachingClient client.Client
	ClusterCache        clustercache.ClusterCache
	Scheme              *runtime.Scheme
	ClientSet           *kubernetes.Clientset
	RESTConfig          *rest.Config
	// availabilityFailures counts failed reads in a row. Its own map, since the key
	// carries no kind and would collide with a K0sControlPlane of the same name.
	availabilityFailures sync.Map
}

// Scope defines the basic context for the reconciliation of a K0smotronControlPlane object.
type Scope struct {
	Config *cpv1beta2.K0smotronControlPlane
	// ConfigOwner *bsutil.ConfigOwner
	Cluster *clusterv1.Cluster
}

type kmcScope struct {
	// externalOwner is the owner object used to set the owner reference for the external cluster resources.
	externalOwner metav1.Object
	// client is the client used to interact with the cluster where the controlplane replicas run.
	client client.Client
	// clientSet is the clientset used to interact with the cluster where the controlplane replicas run.
	clientSet *kubernetes.Clientset
	// restConfig is the rest.Config used to interact with the cluster where the controlplane replicas run.
	restConfig *rest.Config

	secretCachingClient client.Client
}

// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=k0smotroncontrolplanes/status,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=k0smotroncontrolplanes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=k0smotroncontrolplanes/finalizers,verbs=update
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=*,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;clusters/status,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch

// Reconcile reconciles the K0smotronControlPlane to the desired state.
func (c *K0smotronController) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, err error) {
	log := log.FromContext(ctx).WithValues("controlplane", req.NamespacedName)
	log.Info("Reconciling K0smotronControlPlane")

	kcp := &cpv1beta2.K0smotronControlPlane{}
	if err := c.Get(ctx, req.NamespacedName, kcp); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get K0smotronControlPlane")
		return ctrl.Result{}, err
	}

	if finalizerAdded, err := finalizers.EnsureFinalizer(ctx, c.Client, kcp, cpv1beta2.K0smotronControlPlaneFinalizer); err != nil || finalizerAdded {
		return ctrl.Result{}, err
	}

	cluster, err := capiutil.GetOwnerCluster(ctx, c.Client, kcp.ObjectMeta)
	if err != nil {
		log.Error(err, "Failed to get owner cluster")
		return ctrl.Result{}, err
	}
	if cluster == nil {
		log.Info("Waiting for Cluster Controller to set OwnerRef on K0smotronControlPlane")
		return ctrl.Result{}, nil
	}

	// Configure patch helpers for resources updated during the reconcile loop.
	kcpPatchHelper, err := patch.NewHelper(kcp, c.Client)
	if err != nil {
		log.Error(err, "Failed to configure K0smotronControlPlane patch helper")
		return ctrl.Result{Requeue: true}, nil
	}
	clusterPatchHelper, err := patch.NewHelper(cluster, c.Client)
	if err != nil {
		log.Error(err, "Failed to configure Cluster patch helper")
		return ctrl.Result{Requeue: true}, nil
	}

	log = log.WithValues("cluster", cluster.Name)

	// The contract asks for the paused state to be surfaced and not only obeyed, so
	// the helper patches the condition before reporting whether to stop.
	if isPaused, requeue, err := paused.EnsurePausedCondition(ctx, c.Client, cluster, kcp); err != nil || isPaused || requeue {
		return ctrl.Result{}, err
	}

	kmcScope, err := c.getKmcScope(ctx, kcp)
	if err != nil {
		log.Error(err, "Error getting kmc scope")
		return ctrl.Result{}, err
	}

	// If the controlplane replicas run in a different cluster, we need to ensure the external owner is created
	// for garbage collection purposes. Only if the K0smotronControlPlane is not being deleted, otherwise an infinite
	// loop would be created creating the root owner - deleting it - creating it again.
	if kcp.Spec.RemoteHostCluster != nil && kcp.Spec.RemoteHostCluster.KubeconfigRef != nil && kcp.ObjectMeta.DeletionTimestamp.IsZero() {
		// Ensure the namespace exists in the remote cluster before creating any resources
		if err := util.EnsureNamespaceExists(ctx, kmcScope.client, cluster.Namespace); err != nil {
			log.Error(err, "Error ensuring namespace exists in remote cluster")
			return ctrl.Result{}, err
		}

		kmcScope.externalOwner, err = util.EnsureExternalOwner(ctx, cluster.Name, cluster.Namespace, kmcScope.client)
		if err != nil {
			log.Error(err, "Error ensuring external owner")
			return ctrl.Result{}, err
		}
	}

	defer func() {
		// Status is not recomputed while deleting, but the patches below still run,
		// since removing the finalizer is only ever persisted by them.
		var serr error
		if kcp.DeletionTimestamp.IsZero() {
			serr = c.computeStatus(ctx, cluster, kcp, kmcScope)
			if serr != nil {
				if errors.Is(serr, util.ErrNotReady) {
					res = ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}
				} else {
					log.Error(serr, "Failed to update K0smotronControlPlane status")
					// Recorded without returning, since the availability computed above is
					// only ever persisted by the patches below.
					err = kerrors.NewAggregate([]error{err, serr})
				}
			}
		}

		// observedGeneration says the reported status matches this generation, so it is
		// recorded only when the reconcile got that far and the status was computed. The
		// not ready case requeues without setting err, so it is checked on its own, and
		// deleting is excluded because it skips the computation and still moves the
		// generation.
		patchOpts := []patch.Option{}
		if err == nil && serr == nil && kcp.DeletionTimestamp.IsZero() {
			patchOpts = append(patchOpts, patch.WithStatusObservedGeneration{})
		}

		derr := kcpPatchHelper.Patch(ctx, kcp, patchOpts...)
		if derr != nil {
			log.Error(derr, "Failed to patch K0smotronControlPlane")
			err = kerrors.NewAggregate([]error{err, derr})
		}

		derr = clusterPatchHelper.Patch(ctx, cluster)
		if derr != nil {
			log.Error(derr, "Failed to update Cluster endpoint")
			err = kerrors.NewAggregate([]error{err, derr})
		}

		if err != nil {
			// We shouldn't proceed with Infrastructure patching
			// if we couldn't update the Cluster, K0smotronControlPlane object(s)
			return
		}

		derr = c.patchInfrastructureStatus(ctx, cluster)
		if derr != nil {
			log.Error(derr, "Failed to patch Infrastructure object status")
			err = kerrors.NewAggregate([]error{err, derr})
		}
	}()

	if !kcp.ObjectMeta.DeletionTimestamp.IsZero() {
		log.Info("Reconcile K0smotronControlPlane deletion")
		return c.reconcileDelete(ctx, types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, kcp)
	}

	res, err = c.reconcile(ctx, cluster, kcp, kmcScope)
	if err != nil {
		log.Error(err, "Reconciliation failed")
		return res, err
	}
	// Requeue is needed when the k0smotron Cluster has just been created. k0smotron Cluster controller needs to take action
	// before the ControlPlane reconciliation can continue.
	if !res.IsZero() {
		return res, err
	}

	err = c.ensureExternalAddress(ctx, kcp, cluster)
	if err != nil {
		return res, err
	}

	kcp.Status.ExternalManagedControlPlane = new(true)

	return res, err
}

// ensureExternalAddress watches the external address of the control plane and updates the status accordingly
func (c *K0smotronController) ensureExternalAddress(ctx context.Context, kcp *cpv1beta2.K0smotronControlPlane, cluster *clusterv1.Cluster) error {
	log := log.FromContext(ctx).WithValues("cluster", cluster.Name)
	log.Info("Starting to wait for external address")
	startTime := time.Now()
	err := wait.PollUntilContextTimeout(ctx, 1*time.Second, 3*time.Minute, true, func(ctx context.Context) (done bool, err error) {
		k0smoCluster := &kapi.Cluster{}
		if err := c.Client.Get(ctx, capiutil.ObjectKey(cluster), k0smoCluster); err != nil {
			log.Error(err, "Failed to get k0smotron Cluster")
			return false, err
		}

		var (
			host string
			port int
		)
		if kcp.Spec.Ingress != nil {
			host = k0smoCluster.Spec.Ingress.APIHost
			port = int(k0smoCluster.Spec.Ingress.Port)
			if port == 0 {
				port = 443
			}
		} else {
			if k0smoCluster.Spec.ExternalAddress == "" {
				elapsed := time.Since(startTime).Round(time.Second)
				log.Info("External address not yet available", "elapsed", elapsed)
				return false, nil
			}
			log.Info("External address found", "address", k0smoCluster.Spec.ExternalAddress, "elapsed", time.Since(startTime).Round(time.Second))

			// Get the external address of the control plane
			host = k0smoCluster.Spec.ExternalAddress
			port = k0smoCluster.Spec.Service.APIPort
		}
		// Update the Clusters endpoint if needed
		if cluster.Spec.InfrastructureRef.IsDefined() && (cluster.Spec.ControlPlaneEndpoint.Host != host || cluster.Spec.ControlPlaneEndpoint.Port != int32(port)) {
			infraCluster, err := external.GetObjectFromContractVersionedRef(ctx, c, cluster.Spec.InfrastructureRef, cluster.Namespace)
			if err != nil {
				log.Error(err, "Failed to get infrastructure cluster from versioned ref")
				return false, err
			}
			log.Info("Found infrastructure cluster")
			newEndpoint := map[string]any{
				"host": host,
				"port": int64(port),
			}
			err = unstructured.SetNestedMap(infraCluster.Object, newEndpoint, "spec", "controlPlaneEndpoint")
			if err != nil {
				log.Error(err, "Failed to set controlPlaneEndpoint in infrastructure cluster")
				return false, err
			}
			if err := c.Client.Update(ctx, infraCluster); err != nil {
				log.Error(err, "Failed to update infrastructure cluster")
				return false, err
			}
			log.Info("Updated infrastructure cluster", "host", host, "port", port)
			cluster.Spec.ControlPlaneEndpoint.Host = host
			cluster.Spec.ControlPlaneEndpoint.Port = int32(port)

			return true, nil
		}
		return true, nil
	})
	if err != nil {
		return err
	}

	return nil
}

func (c *K0smotronController) reconcile(ctx context.Context, cluster *clusterv1.Cluster, kcp *cpv1beta2.K0smotronControlPlane, scope *kmcScope) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	if kcp.Spec.CertificateRefs == nil {
		kcp.Spec.CertificateRefs = []kapi.CertificateRef{
			{
				Type: string(secret.ClusterCA),
				Name: secret.Name(cluster.Name, secret.ClusterCA),
			},
			{
				Type: string(secret.FrontProxyCA),
				Name: secret.Name(cluster.Name, secret.FrontProxyCA),
			},
			{
				Type: string(secret.ServiceAccount),
				Name: secret.Name(cluster.Name, secret.ServiceAccount),
			},
			{
				Type: string(secret.EtcdCA),
				Name: secret.Name(cluster.Name, secret.EtcdCA),
			},
		}

		if err := ensureCertificates(ctx, cluster, kcp, scope); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to ensure certificates for K0smotronControlPlane %s/%s: %w", kcp.Namespace, kcp.Name, err)
		}
	}

	c.reconcileCertificateConditions(ctx, cluster, kcp, scope)

	var err error
	kcp.Spec.K0sConfig, err = enrichK0sConfigWithClusterData(cluster, kcp.Spec.K0sConfig)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to enrich k0s config with cluster data for K0smotronControlPlane %s/%s", kcp.Namespace, kcp.Name)
	}

	specHash, err := generateClusterSpecHashWithoutExternalAddress(kcp.Spec)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to generate cluster spec hash for K0smotronControlPlane %s/%s: %w", kcp.Namespace, kcp.Name, err)
	}

	desiredK0smotronCluster := kapi.Cluster{
		APIVersion: kapi.GroupVersion.String(),
		Kind:       "Cluster",
		Name:       cluster.Name,
		Namespace:  cluster.Namespace,
		Labels: map[string]string{
			clusterv1.ClusterNameLabel: cluster.Name,
		},
		Annotations: map[string]string{
			kapi.AnnotationKeyClusterSpecHash: specHash,
		},
		OwnerReferences: []metav1.OwnerReference{
			{
				APIVersion: cpv1beta2.GroupVersion.String(),
				Kind:       "K0smotronControlPlane",
				Name:       kcp.Name,
				UID:        kcp.UID,
			},
		},
		Spec: kcp.Spec,
	}

	var foundCluster kapi.Cluster
	err = c.Client.Get(ctx, types.NamespacedName{Name: desiredK0smotronCluster.Name, Namespace: desiredK0smotronCluster.Namespace}, &foundCluster)
	if err != nil && apierrors.IsNotFound(err) {
		currentSpec = *kcp.Spec.DeepCopy()
		if err := c.Client.Create(ctx, &desiredK0smotronCluster); err != nil {
			return ctrl.Result{}, err
		}

		logger.Info("Requeuing because k0smotron Cluster has just been created")
		return ctrl.Result{RequeueAfter: 5 * time.Second, Requeue: true}, nil
	}

	if kcp.Spec.ExternalAddress == "" {
		kcp.Spec.ExternalAddress = foundCluster.Spec.ExternalAddress
	}

	isClusterSpecSynced, kcpSpecHash, err := isClusterSpecSynced(foundCluster, kcp.Spec)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error comparing cluster spec between k0smotron.Cluster and k0smotronControlPlane: %w", err)
	}
	if !isClusterSpecSynced {
		patchHelper, err := patch.NewHelper(&foundCluster, c.Client)
		if err != nil {
			return ctrl.Result{}, err
		}

		// update annotation with the new spec hash
		if foundCluster.Annotations == nil {
			foundCluster.Annotations = make(map[string]string)
		}
		foundCluster.Annotations[kapi.AnnotationKeyClusterSpecHash] = kcpSpecHash

		// Modidy current Cluster specification with the desired one.
		foundCluster.Spec = kcp.Spec

		return ctrl.Result{}, patchHelper.Patch(ctx, &foundCluster)
	}

	return ctrl.Result{}, nil
}

// isClusterSpecSynced compares the Cluster specification in the K0smotronControlPlane with the one in the K0smotron Cluster and returns true if they are equal, false otherwise.
// The comparison is done by first checking the hash of the specification stored in the annotation, if present. If the annotation is not present, it falls back to a deprecated
// logic that compares the specs while ignoring the fields that are expected to be modified by the K0smotron Cluster controller.
func isClusterSpecSynced(kmc kapi.Cluster, kcpSpec kapi.ClusterSpec) (isSynced bool, kcpSpecHash string, err error) {
	kcpSpecHash, err = generateClusterSpecHashWithoutExternalAddress(kcpSpec)
	if err != nil {
		return false, "", fmt.Errorf("failed to generate cluster spec hash for Cluster %s/%s: %w", kmc.Namespace, kmc.Name, err)
	}
	// Use the hash annotation if present, as it is the most reliable way to detect spec changes.
	if clusterSpecHash, ok := kmc.GetAnnotations()[kapi.AnnotationKeyClusterSpecHash]; ok {
		// Compare separately at the ExternalAddress because it is a field that is expected to be updated by the controller after the creation of the Cluster, so it is not
		// included in the spec hash.
		if kmc.Spec.ExternalAddress == kcpSpec.ExternalAddress {
			// Cluster configuration is consider as synced if the hash of the desired specification matches the hash stored in the annotation in the cluster,
			// which was generated based on the desired specification at the time the last update was made to the cluster.
			if kcpSpecHash == clusterSpecHash {
				return true, kcpSpecHash, nil
			}
		}

		return false, kcpSpecHash, nil
	}

	// Deprecated fallback logic: if the annotation is not present, we compare the specs while ignoring the fields that are expected to be modified
	// by the K0smotron Cluster controller.
	// TODO: Remove this logic in a future release once we are confident all existing clusters have the annotation available or at least we gave enough
	// time for the annotation to be added in all clusters.

	kmcSpec := kmc.Spec
	overridenKmcSpec := kmcSpec.DeepCopy()
	// The definition in K0smotronControlPlane takes precedence, as the K0smotron Cluster is created based on it. For this reason, mergo.WithOverride is
	// used to ensure those values override existing ones.
	err = mergo.Merge(overridenKmcSpec, kcpSpec, mergo.WithOverride)
	if err != nil {
		return false, kcpSpecHash, err
	}
	// K0smotron Cluster controller can add additional certificate references, such as 'apiserver-etcd-client'. Therefore, we explicitly reset the
	// certificate references based on the original Cluster definition.
	overridenKmcSpec.CertificateRefs = kmcSpec.CertificateRefs

	// K0smotron Cluster controller will add additional a manifest for the endpoint configmap. Therefore, we explicitly add the manifest to avoid differences.
	isEndpointConfigMapInManifests := false
	for _, manifest := range overridenKmcSpec.Manifests {
		if manifest.Name == kmc.GetEndpointConfigMapName() {
			isEndpointConfigMapInManifests = true
			break
		}
	}
	if !isEndpointConfigMapInManifests {
		overridenKmcSpec.Manifests = append(overridenKmcSpec.Manifests, v1.Volume{
			Name: kmc.GetEndpointConfigMapName(),
			ConfigMap: &v1.ConfigMapVolumeSource{
				Name: kmc.GetEndpointConfigMapName(),
			},
		})
	}
	// K0smotron Cluster controller will add additional SANs, such as those related to the externaladdress or to the service that exposes the controlplanes.
	// Therefore, we explicitly reset the SANs references based on the original Cluster definition.
	if kmcSpec.K0sConfig != nil {
		kmcSans, found, err := unstructured.NestedSlice(kmcSpec.K0sConfig.Object, "spec", "api", "sans")
		if found && err == nil {
			err = unstructured.SetNestedField(overridenKmcSpec.K0sConfig.Object, kmcSans, "spec", "api", "sans")
			if err != nil {
				return false, kcpSpecHash, fmt.Errorf("failed to set api.sans in K0smotronCluster spec: %w", err)
			}
		}

		desiredK0sConfigName, found, err := unstructured.NestedString(overridenKmcSpec.K0sConfig.Object, "metadata", "name")
		if found && err == nil {
			k0sConfigName, found, err := unstructured.NestedString(kmcSpec.K0sConfig.Object, "metadata", "name")
			if found && err == nil {
				if desiredK0sConfigName != k0sConfigName {
					err = unstructured.SetNestedField(overridenKmcSpec.K0sConfig.Object, k0sConfigName, "metadata", "name")
					if err != nil {
						return false, kcpSpecHash, fmt.Errorf("failed to set metadata.name in K0smotronCluster spec: %w", err)
					}
				}
			}
		}
	}

	return reflect.DeepEqual(kmcSpec, *overridenKmcSpec), kcpSpecHash, nil
}

func ensureCertificates(ctx context.Context, cluster *clusterv1.Cluster, kcp *cpv1beta2.K0smotronControlPlane, scope *kmcScope) error {
	certificates := secret.NewCertificatesForInitialControlPlane(&bootstrapv1.ClusterConfiguration{})

	owner := *metav1.NewControllerRef(kcp, cpv1beta2.GroupVersion.WithKind("K0smotronControlPlane"))
	if scope.externalOwner != nil {
		owner = *util.GetExternalControllerRef(scope.externalOwner)
	}

	return certificates.LookupOrGenerateCached(ctx, scope.secretCachingClient, scope.client, capiutil.ObjectKey(cluster), owner)
}

// reconcileCertificateConditions surfaces certificate state on the
// K0smotronControlPlane. The child k0smotron Cluster is the resource that
// actually signs and renews the leaves, so its conditions are the truth; this
// mirrors them upward so an operator watching only the control plane resource
// still sees an expiring certificate.
//
// The child Cluster always lives in the management cluster and is read with
// c.Client, unlike scope.client, which is swapped to a remote host cluster's
// client when the control plane replicas run there. The CA-only fallback
// below, on the other hand, inspects the certificate secrets, which do live
// wherever scope.client points, since that is where ensureCertificates put
// them.
func (c *K0smotronController) reconcileCertificateConditions(ctx context.Context, cluster *clusterv1.Cluster, kcp *cpv1beta2.K0smotronControlPlane, scope *kmcScope) {
	child := &kapi.Cluster{}
	err := c.Client.Get(ctx, capiutil.ObjectKey(cluster), child)
	if err == nil {
		availableCond := conditions.Get(child, kapi.ClusterCertificatesAvailableCondition)
		expiringCond := conditions.Get(child, kapi.ClusterCertificatesExpiringCondition)

		if availableCond == nil && expiringCond == nil {
			// The child exists but hasn't run its own certificate
			// reconciliation yet (the race right after creation, before its
			// controller's first pass). Report Unknown explicitly rather than
			// leaving whatever value was set on a previous reconcile in
			// place - a stale "not expiring" would look like health when we
			// actually have no data at all yet, the same hazard as an
			// unreadable child below. A brief Unknown -> True transition once
			// the child reports is a cheap price for never lying about
			// certificate state.
			msg := "Waiting for the hosted control plane to report certificate status"
			conditions.Set(kcp, metav1.Condition{
				Type:    kapi.ClusterCertificatesAvailableCondition,
				Status:  metav1.ConditionUnknown,
				Reason:  kapi.ClusterCertificatesWaitingForReportReason,
				Message: msg,
			})
			conditions.Set(kcp, metav1.Condition{
				Type:    kapi.ClusterCertificatesExpiringCondition,
				Status:  metav1.ConditionUnknown,
				Reason:  kapi.ClusterCertificatesWaitingForReportReason,
				Message: msg,
			})
			return
		}

		if availableCond != nil {
			conditions.Set(kcp, *availableCond)
		}
		if expiringCond != nil {
			conditions.Set(kcp, *expiringCond)
		}
		return
	}

	if !apierrors.IsNotFound(err) {
		// BOTH conditions must go Unknown here. Setting only Available would
		// leave Expiring holding whatever it said on the last successful
		// reconcile - typically False/not-expiring - so an operator watching
		// Expiring during an RBAC or apiserver failure would see a
		// reassuring stale value instead of a signal that we have lost
		// visibility.
		msg := fmt.Sprintf("Unable to read the hosted control plane: %v", err)
		conditions.Set(kcp, metav1.Condition{
			Type:    kapi.ClusterCertificatesAvailableCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  kapi.InternalErrorReason,
			Message: msg,
		})
		conditions.Set(kcp, metav1.Condition{
			Type:    kapi.ClusterCertificatesExpiringCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  kapi.InternalErrorReason,
			Message: msg,
		})
		return
	}

	// The child cluster does not exist yet; report what we can see ourselves.
	infos, unreadable := inspectClusterCertificates(ctx, scope.client, capiutil.ObjectKey(cluster))
	status := report.Build(infos, unreadable, kcerts.DefaultRenewBefore, time.Now())
	conditions.Set(kcp, status.Available)
	conditions.Set(kcp, status.Expiring)
}

// listControlPlanePods returns the control plane pods for the given cluster. The listing is scoped to the
// cluster's namespace so that clusters sharing the same name in different namespaces do not affect each
// other's replica counts.
func listControlPlanePods(ctx context.Context, cl client.Client, cluster *clusterv1.Cluster) (*corev1.PodList, error) {
	controlPlanePods := &corev1.PodList{}
	opts := &client.ListOptions{
		Namespace: cluster.Namespace,
		LabelSelector: labels.SelectorFromSet(map[string]string{
			"cluster.x-k8s.io/cluster-name":  cluster.Name,
			"cluster.x-k8s.io/control-plane": "true",
		}),
	}
	if err := cl.List(ctx, controlPlanePods, opts); err != nil {
		return nil, err
	}
	return controlPlanePods, nil
}

func (c *K0smotronController) computeStatus(ctx context.Context, cluster *clusterv1.Cluster, kcp *cpv1beta2.K0smotronControlPlane, scope *kmcScope) error {
	// First, so the early returns below cannot leave a control plane that went away
	// still reporting the last good state.
	c.computeAvailability(ctx, cluster, kcp)

	setHostedDeletingCondition(kcp, clusterv1.NotDeletingReason, "")

	var kmc kapi.Cluster
	err := c.Client.Get(ctx, types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, &kmc)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// The cluster is not yet created.
			return nil
		}

		return err
	}

	contolPlanePods, err := listControlPlanePods(ctx, scope.client, cluster)
	if err != nil {
		return err
	}

	// Held back until every counter below is known, so an error on the way there
	// cannot persist one of them against stale values for the rest.
	replicas := int32(len(contolPlanePods.Items))

	var upToDateReplicas, readyReplicas, unavailableReplicas, availableReplicas int

	desiredVersionStr := kcp.Spec.Version
	if !strings.Contains(desiredVersionStr, "-k0s.") && !strings.Contains(desiredVersionStr, "+k0s.") {
		// Use default k0s suffix format when spec version does not contain either -k0s. or +k0s.
		desiredVersionStr = fmt.Sprintf("%s+%s", desiredVersionStr, kapi.DefaultK0SSuffix)
	}
	desiredVersion, err := version.NewVersion(desiredVersionStr)
	if err != nil {
		return err
	}

	var allVersionsInCluster []string
	for _, pod := range contolPlanePods.Items {
		isPodReady := false
		for _, c := range pod.Status.Conditions {
			// readiness probe in pod will propagate pod status Ready = True if k0s service is running successfully.
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				isPodReady = true
				break
			}
		}
		if isPodReady {
			readyReplicas++
			availableReplicas++
		} else {
			unavailableReplicas++
			// if pod is unavailable subsequent checks do not apply
			continue
		}

		currentVersion, err := scope.getK0sVersionRunningInPod(ctx, &pod)
		if err != nil {
			return err
		}
		allVersionsInCluster = append(allVersionsInCluster, currentVersion.String())

		// Align version format in spec to the current version format for comparison. DO NOT modify version format in spec.
		currentVersion, err = alignToSpecVersionFormat(desiredVersion, currentVersion)
		if err != nil {
			return err
		}

		if desiredVersion.Equal(currentVersion) {
			upToDateReplicas++
		}
	}

	kcp.Status.Replicas = new(replicas)
	kcp.Status.UpToDateReplicas = new(int32(upToDateReplicas))
	kcp.Status.ReadyReplicas = new(int32(readyReplicas))
	kcp.Status.AvailableReplicas = new(replicas - int32(unavailableReplicas))

	kcp.Status.Versions = aggregatedVersions(allVersionsInCluster)

	if len(kcp.Status.Versions) > 0 {
		kcp.Status.Version = kcp.Status.Versions[0].Version
	}

	setHostedScalingConditions(kcp, replicas, int32(upToDateReplicas))

	// if no replicas are yet available or the desired version is not in the current state of the
	// control plane, the reconciliation is requeued waiting for the desired replicas to become available.
	// Additionally, if the ControlPlaneReadyCondition is false (e.g., due to DNS resolution failures),
	// we should also requeue to retry the connection.
	if unavailableReplicas > 0 ||
		desiredVersion.String() != kcp.Status.Version ||
		!conditions.IsTrue(kcp, string(cpv1beta2.ControlPlaneAvailableCondition)) {
		return util.ErrNotReady
	}

	return nil
}

// setHostedScalingConditions reports scaling from the pod total and a rollout from how
// many of those pods are behind, which are separate questions.
func setHostedScalingConditions(kcp *cpv1beta2.K0smotronControlPlane, replicas, upToDateReplicas int32) {
	desired := kcp.Spec.Replicas

	scalingUp := metav1.Condition{
		Type:   clusterv1.ScalingUpCondition,
		Status: metav1.ConditionFalse,
		Reason: clusterv1.NotScalingUpReason,
	}
	if replicas < desired {
		scalingUp.Status = metav1.ConditionTrue
		scalingUp.Reason = clusterv1.ScalingUpReason
		scalingUp.Message = fmt.Sprintf("Control plane is scaling up: %d/%d", replicas, desired)
	}
	conditions.Set(kcp, scalingUp)

	scalingDown := metav1.Condition{
		Type:   clusterv1.ScalingDownCondition,
		Status: metav1.ConditionFalse,
		Reason: clusterv1.NotScalingDownReason,
	}
	if replicas > desired {
		scalingDown.Status = metav1.ConditionTrue
		scalingDown.Reason = clusterv1.ScalingDownReason
		scalingDown.Message = fmt.Sprintf("Control plane is scaling down: %d/%d", replicas, desired)
	}
	conditions.Set(kcp, scalingDown)

	rollingOut := metav1.Condition{
		Type:   clusterv1.RollingOutCondition,
		Status: metav1.ConditionFalse,
		Reason: clusterv1.NotRollingOutReason,
	}
	if behind := replicas - upToDateReplicas; behind > 0 {
		rollingOut.Status = metav1.ConditionTrue
		rollingOut.Reason = clusterv1.RollingOutReason
		rollingOut.Message = fmt.Sprintf("Rolling out %d not up-to-date replicas", behind)
	}
	conditions.Set(kcp, rollingOut)
}

// alignToSpecVersionFormat ensures that the currentVersion format matches the desiredVersion format.
func alignToSpecVersionFormat(specVersion, currentVersion *version.Version) (*version.Version, error) {
	specVersionUsesDefaultK0SSuffix := strings.Contains(specVersion.String(), "+k0s.")
	currentVersionUsesDefaultK0SSuffix := strings.Contains(currentVersion.String(), "+k0s.")

	isFormatAligned := (specVersionUsesDefaultK0SSuffix && currentVersionUsesDefaultK0SSuffix) ||
		(!specVersionUsesDefaultK0SSuffix && !currentVersionUsesDefaultK0SSuffix)

	if isFormatAligned {
		return currentVersion, nil
	}

	currentVersionStr := currentVersion.String()
	if !specVersionUsesDefaultK0SSuffix {
		// Spec version format is like "vX.Y.Z-k0s.0".
		// Current version format is like "vX.Y.Z+k0s.0".
		// Convert currentVersion to match it.
		currentVersionAlignedStr := strings.Replace(currentVersionStr, "+k0s.", "-k0s.", 1)
		return version.NewVersion(currentVersionAlignedStr)
	}
	// Spec version format is like "vX.Y.Z+k0s.0".
	// Current version format is like "vX.Y.Z-k0s.0".
	// Convert currentVersion to match it.
	currentVersionAlignedStr := strings.Replace(currentVersionStr, "-k0s.", "+k0s.", 1)
	return version.NewVersion(currentVersionAlignedStr)
}

// computeAvailability checks if the control plane is ready by connecting to the API server
// and checking if the control plane is initialized
func (c *K0smotronController) computeAvailability(ctx context.Context, cluster *clusterv1.Cluster, kcp *cpv1beta2.K0smotronControlPlane) {
	logger := log.FromContext(ctx).WithValues("cluster", cluster.Name)

	// Assumed unavailable up front for the same reasons as in the K0sControlPlane
	// flavour, including the read below being what latches initialization.
	everReached := initialized(kcp.Status.Initialization.ControlPlaneInitialized)
	if !everReached {
		conditions.Set(kcp, metav1.Condition{
			Type:    string(cpv1beta2.ControlPlaneAvailableCondition),
			Status:  metav1.ConditionUnknown,
			Reason:  cpv1beta2.ControlPlaneAvailableUnknownReason,
			Message: "the workload cluster API has not been reached yet",
		})
	}

	// Check if the control plane is ready by connecting to the API server
	// and checking if the control plane is initialized
	logger.Info("Pinging the workload cluster API")

	// Uncached, since the cache answers a read from its own store and would call a
	// control plane that cannot serve one available.
	client, err := c.ClusterCache.GetUncachedClient(ctx, client.ObjectKeyFromObject(cluster))
	if err != nil {
		logger.Info("Failed to get cluster client", "error", err)

		if !everReached {
			return
		}

		setUnavailableAfterGracePeriod(&c.availabilityFailures, kcp, err.Error())

		return
	}

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// If we can get 'kube-system' namespace, it's safe to say the API is up-and-running
	ns := &corev1.Namespace{}
	nsKey := types.NamespacedName{
		Namespace: "",
		Name:      "kube-system",
	}
	err = client.Get(pingCtx, nsKey, ns)
	if err != nil {
		logger.Info("Failed to get workload cluster namespace", "error", err)

		if !everReached {
			return
		}

		setUnavailableAfterGracePeriod(&c.availabilityFailures, kcp, err.Error())

		return
	}

	logger.Info("Successfully verified workload cluster API availability")

	clearAvailabilityFailures(&c.availabilityFailures, kcp)

	// Set condition for successful API access
	conditions.Set(kcp, metav1.Condition{
		Type:   string(cpv1beta2.ControlPlaneAvailableCondition),
		Status: metav1.ConditionTrue,
		Reason: cpv1beta2.ControlPlaneAvailableReason,
	})

	kcp.Status.Initialization.ControlPlaneInitialized = new(true)

	// Set the k0s cluster ID annotation
	annotations.AddAnnotations(cluster, map[string]string{
		cpv1beta2.K0sClusterIDAnnotation: fmt.Sprintf("kube-system:%s", ns.GetUID()),
	})
}

func (scope *kmcScope) getK0sVersionRunningInPod(ctx context.Context, pod *corev1.Pod) (*version.Version, error) {
	currentVersionOutput, err := exec.PodExecCmdOutput(ctx, scope.clientSet, scope.restConfig, pod.GetName(), pod.GetNamespace(), "k0s version")
	if err != nil {
		return nil, err
	}
	currentVersionStr, _ := strings.CutSuffix(currentVersionOutput, "\n")
	return version.NewVersion(currentVersionStr)
}

// patchInfrastructureStatus updates the ready status of the infrastructure object referenced by the cluster.
func (c *K0smotronController) patchInfrastructureStatus(ctx context.Context, cluster *clusterv1.Cluster) error {
	log := log.FromContext(ctx).WithValues("cluster", cluster.Name)

	ready := cluster.Spec.ControlPlaneEndpoint.IsValid()

	infraObj, err := external.GetObjectFromContractVersionedRef(ctx, c, cluster.Spec.InfrastructureRef, cluster.Namespace)
	if err != nil {
		return fmt.Errorf("failed to get Infrastructure object: %w", err)
	}

	// Check if the object has the required annotation
	annotations := infraObj.GetAnnotations()
	if annotations == nil || annotations[AnnotationKeyManagedBy] != AnnotationValueManagedByK0smotron {
		return nil
	}

	// The status field a provider uses for "provisioned" depends on the CAPI
	// CONTRACT it implements, which is NOT the same as the object's apiVersion:
	// a provider can serve a v1beta2 apiVersion while still implementing the
	// older `status.ready` contract (e.g. CAPA v2.9.0). Determine the contract
	// from the provider CRD's `cluster.x-k8s.io/<contract>` labels — keying off
	// the apiVersion would pick `status.initialization.provisioned` for such
	// providers, an unknown field that a merge patch silently prunes (the API
	// server returns success while nothing is actually set).
	contractVersion, err := c.infraContractVersion(ctx, infraObj.GroupVersionKind().GroupKind())
	if err != nil {
		return fmt.Errorf("failed to determine infrastructure contract version: %w", err)
	}

	var (
		statusPath []string
		patchData  []byte
	)
	switch contractVersion {
	case "v1beta1":
		statusPath = []string{"status", "ready"}
		patchData = fmt.Appendf(nil, `{"status":{"ready":%t}}`, ready)
	default: // v1beta2 and newer use the initialization contract
		statusPath = []string{"status", "initialization", "provisioned"}
		patchData = fmt.Appendf(nil, `{"status":{"initialization":{"provisioned":%t}}}`, ready)
	}

	// Check current provisioned value
	currentReady, found, err := unstructured.NestedBool(infraObj.Object, statusPath...)
	if err != nil {
		return fmt.Errorf("failed to get provisioned status: %w", err)
	}
	if found && currentReady == ready {
		return nil
	}

	field := strings.Join(statusPath, ".")
	log.Info("Patching Infrastructure object status", "field", field, "provisioned", ready)
	if err := c.Client.Status().Patch(ctx, infraObj, client.RawPatch(types.MergePatchType, patchData)); err != nil {
		return fmt.Errorf("failed to patch Infrastructure object: %w", err)
	}

	// Verify the patch took effect. A field the provider's schema does not
	// define is pruned by the API server and returns no error, which would
	// otherwise be reported as a success while nothing changed.
	verify := infraObj.DeepCopy()
	if err := c.Client.Get(ctx, client.ObjectKeyFromObject(infraObj), verify); err != nil {
		return fmt.Errorf("failed to re-read Infrastructure object after patch: %w", err)
	}
	if got, ok, err := unstructured.NestedBool(verify.Object, statusPath...); err != nil || !ok || got != ready {
		return fmt.Errorf("status patch to %s did not take effect (field missing or pruned); provider may not implement the %s contract", field, contractVersion)
	}

	log.Info("Successfully patched Infrastructure object status", "field", field)
	return nil
}

// infraContractVersion returns the CAPI contract version the infrastructure
// provider implements, read from its CRD's `cluster.x-k8s.io/<contract>`
// labels. This is authoritative even when it differs from the object's
// apiVersion (a provider may serve apiVersion v1beta2 while still implementing
// the v1beta1 contract).
func (c *K0smotronController) infraContractVersion(ctx context.Context, gk schema.GroupKind) (string, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := c.Client.Get(ctx, client.ObjectKey{Name: contract.CalculateCRDName(gk.Group, gk.Kind)}, crd); err != nil {
		return "", fmt.Errorf("failed to get CRD for %s: %w", gk.String(), err)
	}

	labels := crd.GetLabels()
	// Prefer the newest known contract the provider advertises.
	switch {
	case labels[clusterv1.GroupVersion.Group+"/v1beta2"] != "":
		return "v1beta2", nil
	case labels[clusterv1.GroupVersion.Group+"/v1beta1"] != "":
		return "v1beta1", nil
	default:
		return "", fmt.Errorf("CRD %s has no cluster.x-k8s.io/<contract> version label", crd.GetName())
	}
}

// reconcileDelete handles the deletion of the K0smotronControlPlane object when the controlplane replicas runs in a different cluster.
func (c *K0smotronController) reconcileDelete(ctx context.Context, key types.NamespacedName, kcp *cpv1beta2.K0smotronControlPlane) (res ctrl.Result, err error) {
	clearAvailabilityFailures(&c.availabilityFailures, kcp)

	defer func() {
		if err != nil && apierrors.IsNotFound(err) {
			// The cluster is already deleted. Remove the finalizer from the K0smotronControlPlane object for complete cleanup.
			controllerutil.RemoveFinalizer(kcp, cpv1beta2.K0smotronControlPlaneFinalizer)
			err = nil
			setHostedDeletingCondition(kcp, clusterv1.DeletionCompletedReason, "Deletion completed")
			return
		}
		if err != nil {
			setHostedDeletingCondition(kcp, clusterv1.InternalErrorReason, "Please check controller logs for errors")
			return
		}
		setHostedDeletingCondition(kcp, clusterv1.DeletingReason, "Waiting for the k0smotron Cluster to be deleted")
	}()

	kmc := &kapi.Cluster{}
	err = c.Client.Get(ctx, key, kmc)
	if err != nil {
		return ctrl.Result{}, err
	}

	if !kmc.GetDeletionTimestamp().IsZero() {
		// Requeue the reconciliation to wait for the complete deletion of the k0smotron Cluster meaning all dependent resources are deleted.
		return ctrl.Result{Requeue: true, RequeueAfter: 5 * time.Second}, nil
	}

	if err := c.Client.Delete(ctx, kmc); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func setHostedDeletingCondition(kcp *cpv1beta2.K0smotronControlPlane, reason, message string) {
	status := metav1.ConditionTrue
	if reason == clusterv1.NotDeletingReason {
		status = metav1.ConditionFalse
	}

	conditions.Set(kcp, metav1.Condition{
		Type:    clusterv1.DeletingCondition,
		Status:  status,
		Reason:  reason,
		Message: message,
	})
}

func (c *K0smotronController) getKmcScope(ctx context.Context, kcp *cpv1beta2.K0smotronControlPlane) (*kmcScope, error) {
	logger := log.FromContext(ctx)

	// By default, the controlplane replicas run in the mothership cluster so we set the
	// clients using the controller's clients.
	kmcScope := &kmcScope{
		client:     c.Client,
		clientSet:  c.ClientSet,
		restConfig: c.RESTConfig,
	}

	if kcp.Spec.RemoteHostCluster != nil && kcp.Spec.RemoteHostCluster.KubeconfigRef != nil {
		var err error
		kmcScope.client, kmcScope.clientSet, kmcScope.restConfig, err = util.GetKmcClientFromClusterKubeconfigSecret(ctx, c.Client, kcp.Spec.RemoteHostCluster.KubeconfigRef)
		if err != nil {
			logger.Error(err, "Error getting client from cluster kubeconfig reference")
			return nil, err
		}

		kmcScope.secretCachingClient = kmcScope.client
	}

	return kmcScope, nil
}

// generateClusterSpecHashWithoutExternalAddress generates a hash of the ClusterSpec. The ExternalAddress field is excluded from the hash generation
// as the initial configuration'snapshot' may not contain the ExternalAddress, which is expected to be updated by the controller after the Cluster
// creation and must not be a reason to mark the specs as not synced.
// JSON marshaling is used instead of spew-based hashing so that fields with omitempty and zero/nil values are omitted from the hash input,
// making the hash stable when new optional fields are added to ClusterSpec.
func generateClusterSpecHashWithoutExternalAddress(spec kapi.ClusterSpec) (string, error) {
	normalizedSpec := spec.DeepCopy()
	normalizedSpec.ExternalAddress = ""
	data, err := json.Marshal(normalizedSpec)
	if err != nil {
		return "", fmt.Errorf("failed to marshal cluster spec for hashing: %w", err)
	}
	hasher := fnv.New32a()
	_, _ = hasher.Write(data)
	return rand.SafeEncodeString(fmt.Sprint(hasher.Sum32())), nil
}

// SetupWithManager sets up the controller with the Manager.
func (c *K0smotronController) SetupWithManager(mgr ctrl.Manager, opts crcontroller.Options) error {
	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		WithOptions(opts).
		For(&cpv1beta2.K0smotronControlPlane{}).
		Owns(&kapi.Cluster{}, builder.MatchEveryOwner)

	// Reconcile returns before the requeue is armed while paused, so unpausing the
	// owning Cluster leaves nothing to bring this control plane back.
	ctrlBuilder = ctrlBuilder.Watches(
		&clusterv1.Cluster{},
		handler.EnqueueRequestsFromMapFunc(clusterToK0smotronControlPlane),
		builder.WithPredicates(predicates.ClusterPausedTransitionsOrInfrastructureProvisioned(
			mgr.GetScheme(), mgr.GetLogger().WithValues("controller", "k0smotroncontrolplane"))),
	)

	// Nothing schedules a reconcile while this control plane reports available, so
	// without the cache events a dropped connection is only noticed by chance.
	if c.ClusterCache != nil {
		ctrlBuilder = ctrlBuilder.WatchesRawSource(
			c.ClusterCache.GetClusterSource("k0smotroncontrolplane", clusterToK0smotronControlPlane))
	}

	return ctrlBuilder.Complete(c)
}

// clusterToK0smotronControlPlane maps a Cluster event onto the control plane it points
// at, and ignores clusters running any other kind of control plane.
func clusterToK0smotronControlPlane(_ context.Context, o client.Object) []ctrl.Request {
	cluster, ok := o.(*clusterv1.Cluster)
	if !ok {
		return nil
	}

	ref := cluster.Spec.ControlPlaneRef
	if ref.Kind != "K0smotronControlPlane" || ref.Name == "" {
		return nil
	}

	return []ctrl.Request{{
		Namespace: cluster.Namespace, Name: ref.Name,
	}}
}
