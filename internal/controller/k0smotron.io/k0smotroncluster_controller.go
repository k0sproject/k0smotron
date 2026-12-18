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

package k0smotronio

import (
	"context"
	"fmt"
	"path"
	"time"

	apps "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/kubernetes/cmd/kubeadm/app/constants"
	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/finalizers"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/secret"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	k0smotroniov1beta2 "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	km "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	kcerts "github.com/k0sproject/k0smotron/v2/internal/certs"
	kutil "github.com/k0sproject/k0smotron/v2/internal/controller/util"
)

var (
	patchOpts []client.PatchOption = []client.PatchOption{
		client.FieldOwner("k0smotron-operator"),
		client.ForceOwnership,
	}
)

// ClusterReconciler reconciles a Cluster object
type ClusterReconciler struct {
	client.Client
	SecretCachingClient client.Client
	Scheme              *runtime.Scheme
	ClientSet           *kubernetes.Clientset
	RESTConfig          *rest.Config
	Recorder            record.EventRecorder
}

const (
	// clusterUIDLabel is the label used to label the resources associated with a k0smotron.Cluster with the UID of the cluster. This is used to easily identify
	// the resources associated with a cluster when were created using v1beta1 where the external owner cannot be used because the resources could be created
	// in a different namespace than the cluster.
	clusterUIDLabel  = "k0smotron.io/cluster-uid"
	clusterFinalizer = "k0smotron.io/finalizer"
)

type kmcScope struct {
	// externalOwner is the owner object used to set the owner reference for the external cluster resources.
	externalOwner client.Object
	// client is the client used to interact with the cluster where the controlplane replicas run.
	client client.Client
	// clientSet is the clientset used to interact with the cluster where the controlplane replicas run.
	clienSet *kubernetes.Clientset
	// restConfig is the rest.Config used to interact with the cluster where the controlplane replicas run.
	restConfig *rest.Config
	// secretCachingClient is the client used to cache secrets for certificate generation.
	secretCachingClient client.Client
	// clusterSettings holds the cluster settings retrieved from the k0sConfig
	clusterSettings clusterSettings
	// currentReconcileState holds the state of the current reconcile loop that can be used generate the status conditions at the end of the loop.
	currentReconcileState currentReconcileState
	// certFingerprints holds the per-workload certificate fingerprint used to
	// trigger a rolling update after renewal. Keys: "controlplane", "etcd".
	certFingerprints map[string]string
}

type currentReconcileState struct {
	message      string
	reason       string
	controlplane controlplaneState
	// certificates holds the inspection results for every certificate this
	// cluster manages, gathered during reconcile.
	certificates []kcerts.Info
	// certificatesReconciled records whether reconcile got far enough to
	// inspect certificates this pass. Without it, an unrelated early return
	// (e.g. a transient services/ingress/config-map error) would let the
	// deferred updateStatus overwrite real certificate state with a false
	// "none found", since kmcScope is freshly zero-valued on every call.
	certificatesReconciled bool
	// certificatesUnparseable holds the purposes of certificates whose secret
	// could not be parsed, e.g. a malformed user-supplied certificate.
	certificatesUnparseable []string
	// certificateRenewalErrors holds the errors encountered while renewing
	// certificates that already existed. These do not abort reconciliation,
	// since the certificate remains valid until its expiry.
	certificateRenewalErrors []string
	// certificatesRenewed records whether any certificate keypair was actually written
	// this reconcile. It gates stamping the rollout fingerprint, so an operator upgrade
	// does not roll pods for certificates that never changed.
	certificatesRenewed bool
	// nextCertificateRenewal is the earliest moment a managed certificate
	// becomes due for renewal, or the zero time when there is nothing to
	// schedule. User-supplied certificates and certificates renewal cannot
	// extend are excluded, since requeueing for them would change nothing.
	nextCertificateRenewal time.Time
	// etcdScaleUpPending records whether the etcd StatefulSet has not been
	// scaled up to the desired replica count yet, because members are added
	// one at a time once every current member is ready.
	etcdScaleUpPending bool
}

// filterPurposes narrows a set of certificate infos to the given purposes, so
// that each StatefulSet's fingerprint covers only the certificates it mounts.
func filterPurposes(is []kcerts.Info, purposes ...string) []kcerts.Info {
	want := make(map[string]struct{}, len(purposes))
	for _, p := range purposes {
		want[p] = struct{}{}
	}

	out := make([]kcerts.Info, 0, len(purposes))
	for _, i := range is {
		if _, ok := want[i.Purpose]; ok {
			out = append(out, i)
		}
	}

	return out
}

// clearRenewCertificatesAnnotation removes the force-renewal annotation and
// reports whether it was present, so the caller can emit an event exactly once.
func clearRenewCertificatesAnnotation(kmc *km.Cluster) bool {
	if _, forced := kmc.Annotations[km.RenewCertificatesAnnotation]; !forced {
		return false
	}
	delete(kmc.Annotations, km.RenewCertificatesAnnotation)
	return true
}

type controlplaneState struct {
	sts        *apps.StatefulSet
	svc        svcState
	kubeconfig kubeconfigState
}

type kubeconfigState struct {
	message string
	data    *corev1.Secret
}

type svcState struct {
	message string
	data    *corev1.Service
}

type clusterSettings struct {
	serviceCIDR         string
	clusterDomain       string
	kubernetesServiceIP string
}

// reconcileResource applies user-defined component patches to the given resource
// and then performs a server-side apply. This ensures patches are never accidentally
// skipped when reconciling generated resources.
func (scope *kmcScope) reconcileResource(ctx context.Context, kmc *km.Cluster, obj client.Object) error {
	if err := kutil.ApplyComponentPatches(scope.client.Scheme(), obj, kmc.Spec.Patches); err != nil {
		return fmt.Errorf("failed to apply component patches: %w", err)
	}
	return scope.client.Patch(ctx, obj, client.Apply, patchOpts...) //nolint:forbidigo // reconcileResource implementation itself
}

// +kubebuilder:rbac:groups=k0smotron.io,resources=clusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=k0smotron.io,resources=clusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=k0smotron.io,resources=clusters/scale,verbs=get;update;patch
// +kubebuilder:rbac:groups=k0smotron.io,resources=clusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=secrets/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=persistentvolumes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;delete;watch
// +kubebuilder:rbac:groups=core,resources=pods/exec,verbs=create
// +kubebuilder:rbac:groups=core,resources=namespaces,verbs=list
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=cronjobs,verbs=create;update;patch;delete
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the Cluster object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.14.1/pkg/reconcile
func (r *ClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, retErr error) {
	logger := log.FromContext(ctx)

	kmc := &km.Cluster{}
	if err := r.Get(ctx, req.NamespacedName, kmc); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Cluster not found")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "unable to fetch Cluster")
		return ctrl.Result{}, err
	}
	logger.Info("Reconciling")

	if finalizerAdded, err := finalizers.EnsureFinalizer(ctx, r.Client, kmc, clusterFinalizer); err != nil || finalizerAdded {
		return ctrl.Result{}, err
	}

	kmcScope, err := r.getKmcScope(ctx, kmc)
	if err != nil {
		logger.Error(err, "Error getting kmc scope")
		return ctrl.Result{}, err
	}

	if kmc.Spec.RemoteHostCluster != nil && kmc.Spec.RemoteHostCluster.KubeconfigRef != nil {
		// We need to ensure that the external owner exists in the external cluster only if the K0smotron cluster
		// is not being deleted. Otherwise, we would enter an infinite loop trying to ensure the external owner
		// while the K0smotron cluster controller deletes the external owner.
		if !kmc.ObjectMeta.DeletionTimestamp.IsZero() {
			kmcScope.externalOwner, err = kutil.GetExternalOwner(ctx, kmc.Name, kmc.Namespace, kmcScope.client)
			if err != nil {
				if !apierrors.IsNotFound(err) {
					logger.Error(err, "Error getting external owner")
					return ctrl.Result{}, err
				}
			}
		} else {
			// Ensure the namespace exists in the remote cluster before creating any resources
			if err := kutil.EnsureNamespaceExists(ctx, kmcScope.client, kmc.Namespace); err != nil {
				logger.Error(err, "Error ensuring namespace exists in remote cluster")
				return ctrl.Result{}, err
			}

			kmcScope.externalOwner, err = kutil.EnsureExternalOwner(ctx, kmc.Name, kmc.Namespace, kmcScope.client)
			if err != nil {
				logger.Error(err, "Error ensuring external owner")
				return ctrl.Result{}, err
			}

			// Objects referenced by the Cluster live in the management cluster, but the workloads run in the remote host cluster.
			if kmc.Spec.RemoteHostCluster.SyncReferencedObjects {
				conflicts, err := kutil.SyncReferencedObjects(ctx, r.Client, kmcScope.client, kmc, kmcScope.externalOwner)
				for _, conflict := range conflicts {
					r.Recorder.Event(kmc, corev1.EventTypeWarning, "ReferencedObjectNotSynced", conflict)
				}
				if err != nil {
					logger.Error(err, "Error syncing referenced objects to remote cluster")
					return ctrl.Result{}, err
				}
			}
		}

	}

	patchHelper, err := patch.NewHelper(kmc, r.Client)
	if err != nil {
		logger.Error(err, "Failed to configure the patch helper")
		return ctrl.Result{Requeue: true}, nil
	}

	defer func() {
		r.updateStatus(ctx, kmc, kmcScope.currentReconcileState)

		derr := patchHelper.Patch(ctx, kmc)
		if derr != nil {
			logger.Error(derr, "Unable to update k0smotron Cluster")
			retErr = kerrors.NewAggregate([]error{retErr, derr})
		}

		if res.IsZero() && kmc.DeletionTimestamp.IsZero() {
			if !conditions.IsTrue(kmc, k0smotroniov1beta2.ClusterControlPlaneFunctionalCondition) ||
				!conditions.IsTrue(kmc, k0smotroniov1beta2.ClusterAvailableCondition) {
				res = ctrl.Result{RequeueAfter: 20 * time.Second}
			}
		}
	}()

	if !kmc.ObjectMeta.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, kmcScope, kmc)
	}

	if err := kmcScope.reconcileServices(ctx, kmc); err != nil {
		kmc.SetReconciliationStatus(fmt.Sprintf("Failed reconciling services, %s", err.Error()))
		return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, err
	}

	if err := kmcScope.reconcileIngress(ctx, kmc); err != nil {
		kmc.SetReconciliationStatus(fmt.Sprintf("Failed reconciling ingress, %s", err.Error()))
		return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, err
	}

	if err := kmcScope.reconcileK0sConfig(ctx, kmc, r.Client); err != nil {
		kmc.SetReconciliationStatus(fmt.Sprintf("Failed reconciling configmap, %s", err.Error()))
		return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, err
	}

	if err := kmcScope.reconcileControlPlaneEntrypoint(ctx, kmc); err != nil {
		kmc.SetReconciliationStatus(fmt.Sprintf("Failed reconciling entrypoint configmap, %s", err.Error()))
		return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, err
	}

	if kmc.Spec.Monitoring.Enabled {
		if err := kmcScope.reconcileMonitoringCM(ctx, kmc); err != nil {
			kmc.SetReconciliationStatus(fmt.Sprintf("Failed reconciling prometheus configmap, %s", err.Error()))
			return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, err
		}
	}

	if kmc.Spec.CertificateRefs == nil {
		if err := kmcScope.ensureCertificates(ctx, kmc); err != nil {
			return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, err
		}
	}
	kmcScope.certFingerprints = map[string]string{}

	// allCertInfos accumulates the inspection results from every certificate
	// group reconciled below, so they can be reported as conditions/metrics and
	// used to schedule the renewal requeue.
	var allCertInfos []kcerts.Info

	if kmc.Spec.Storage.Type == km.StorageTypeEtcd {
		isAPIServerEtcdClientCertRef := false
		for _, cr := range kmc.Spec.CertificateRefs {
			if cr.Type == string(secret.APIServerEtcdClient) {
				isAPIServerEtcdClientCertRef = true
				break
			}
		}
		logger.Info("Reconciling etcd certs")
		etcdInfos, err := kmcScope.ensureEtcdCertificates(ctx, kmc)
		if err != nil {
			// This path also covers first issuance (e.g. a missing etcd CA on a
			// brand-new cluster), so it must not claim a renewal failed for
			// something that was never renewed. Only the per-purpose renewal
			// errors accumulated below use CertificateRenewalFailed.
			r.Recorder.Eventf(kmc, corev1.EventTypeWarning, "CertificateIssuanceFailed",
				"Failed to ensure etcd certificates: %v", err)
			return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, fmt.Errorf("error generating etcd certificates: %w", err)
		}

		// Each workload rolls only on the certificates it actually mounts.
		kmcScope.certFingerprints["etcd"] = kcerts.Fingerprint(filterPurposes(etcdInfos, "etcd-server", "etcd-peer"))
		kmcScope.certFingerprints["controlplane"] = kcerts.Fingerprint(filterPurposes(etcdInfos, "apiserver-etcd-client"))

		allCertInfos = append(allCertInfos, etcdInfos...)

		if !isAPIServerEtcdClientCertRef {
			kmc.Spec.CertificateRefs = append(kmc.Spec.CertificateRefs, km.CertificateRef{
				Type: string(secret.APIServerEtcdClient),
				Name: secret.Name(kmc.Name, secret.APIServerEtcdClient),
			})
		}
	}

	if kmc.Spec.Ingress != nil {
		haproxyInfos, err := kmcScope.ensureHAProxyCerts(ctx, kmc)
		if err != nil {
			// Also covers first issuance; see the etcd case above.
			r.Recorder.Eventf(kmc, corev1.EventTypeWarning, "CertificateIssuanceFailed",
				"Failed to ensure ingress certificates: %v", err)
			return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, fmt.Errorf("error generating ingress certificates: %w", err)
		}
		allCertInfos = append(allCertInfos, haproxyInfos...)
	}

	kmcScope.currentReconcileState.certificates = allCertInfos
	kmcScope.currentReconcileState.certificatesReconciled = true

	// Renewal failures do not abort reconciliation, so surface them here as
	// events instead. The certificate remains valid until its expiry; the next
	// reconcile retries.
	for _, msg := range kmcScope.currentReconcileState.certificateRenewalErrors {
		r.Recorder.Event(kmc, corev1.EventTypeWarning, "CertificateRenewalFailed", msg)
	}

	// Clear the force-renewal annotation as soon as the leaves have been
	// re-signed, so the operator's request is consumed exactly once.
	//
	// This MUST land in the same task as the fingerprint, not later. shouldRenew
	// returns true on every reconcile while the annotation is present, and this
	// task makes every re-sign change the pod-template fingerprint. That updates
	// the StatefulSet, which the controller Owns(), which triggers another
	// reconcile, which re-signs again — a self-sustaining etcd rolling-restart
	// loop. Without the fingerprint the annotation was merely wasteful; with it
	// the annotation is an outage.
	//
	// The request is consumed even when a renewal failed: retrying it would
	// re-sign, and roll, every certificate that did succeed. The failure is
	// already surfaced by the CertificateRenewalFailed events above, and a
	// certificate that is actually due is retried by the regular threshold.
	if clearRenewCertificatesAnnotation(kmc) && len(kmcScope.currentReconcileState.certificateRenewalErrors) == 0 {
		r.Recorder.Event(kmc, corev1.EventTypeNormal, "CertificateRenewed",
			"Certificates renewed on request")
	}

	if err := kmcScope.reconcilePVC(ctx, kmc); err != nil {
		kmc.SetReconciliationStatus(fmt.Sprintf("Failed reconciling PVCs: %s", err.Error()))
		return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, err
	}

	if err := kmcScope.reconcileNats(ctx, kmc); err != nil {
		kmc.SetReconciliationStatus(fmt.Sprintf("Failed reconciling NATS, %s", err.Error()))
		return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, err
	}

	logger.Info("Reconciling etcd")
	result, err := kmcScope.reconcileEtcd(ctx, kmc, kmcScope.certFingerprints["etcd"])
	if err != nil {
		kmc.SetReconciliationStatus(fmt.Sprintf("Failed reconciling etcd, %s", err.Error()))
		return result, err
	}

	logger.Info("Reconciling statefulset")
	if result, err := kmcScope.reconcileStatefulSet(ctx, kmc); err != nil || !result.IsZero() {
		if err != nil {
			kmc.SetReconciliationStatus(fmt.Sprintf("Failed reconciling statefulset, %s", err.Error()))
		}
		return result, err
	}

	// We obtain the kubeconfig secret by running "k0s kubeconfig create admin" meaning that we need at least one ready replica ready.
	if kmc.Status.ReadyReplicas > 0 {
		if err := kmcScope.reconcileKubeConfigSecret(ctx, r.Client, kmc); err != nil {
			kmc.SetReconciliationStatus(fmt.Sprintf("Failed reconciling secret, %s", err.Error()))
			return ctrl.Result{Requeue: true, RequeueAfter: time.Minute}, err
		}
	} else {
		// There is still pending work to do, but we need to wait for the statefulset to have a ready replica before trying to
		// generate the kubeconfig secret.
		logger.Info("Kubeconfig secret cannot be generated until there is at least one ready replica, requeuing...")
		result := ctrl.Result{Requeue: true, RequeueAfter: time.Minute}
		requeueForReferencedObjectsSync(kmc, &result)
		return result, nil
	}

	if kmcScope.currentReconcileState.etcdScaleUpPending {
		kmc.SetReconciliationStatus("Waiting for etcd members to be ready before scaling up etcd")
	} else {
		kmc.SetReconciliationStatus("Reconciliation successful")
	}

	// Requeue when the earliest certificate becomes due, rather than relying on
	// the resync period: an otherwise idle cluster must still renew on time.
	if due := kmcScope.currentReconcileState.nextCertificateRenewal; !due.IsZero() {
		after := time.Until(due)
		if after <= 0 {
			// Already past due, which is exactly what a failed renewal looks
			// like. Skipping the requeue here would drop the retry back to the
			// long resync period in the one case where a prompt retry matters
			// most, so use a short floor instead.
			after = time.Minute
		}
		// Only ever lower an existing RequeueAfter, never raise it.
		if result.RequeueAfter == 0 || after < result.RequeueAfter {
			result.RequeueAfter = after
		}
	}

	requeueForReferencedObjectsSync(kmc, &result)

	return result, nil
}

// Nothing watches the objects in the management cluster, so a periodic reconcile is what propagates changes.
const referencedObjectsSyncInterval = 30 * time.Second

// requeueForReferencedObjectsSync lowers result.RequeueAfter to the sync interval when the cluster syncs
// referenced objects. It only ever lowers an existing RequeueAfter, never raises it.
func requeueForReferencedObjectsSync(kmc *km.Cluster, result *ctrl.Result) {
	if kmc.Spec.RemoteHostCluster == nil || !kmc.Spec.RemoteHostCluster.SyncReferencedObjects {
		return
	}
	if result.RequeueAfter == 0 || referencedObjectsSyncInterval < result.RequeueAfter {
		result.RequeueAfter = referencedObjectsSyncInterval
	}
}

func (r *ClusterReconciler) reconcileDelete(ctx context.Context, scope *kmcScope, kmc *km.Cluster) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	logger.Info("Reconcile cluster delete")

	// If controlplanes run in a different cluster, we need to delete the resources associated with
	// the k0smotron.Cluster by deleting the external owner which owns all the resources associated
	// with the k0smotron.Cluster.
	if scope.externalOwner != nil {
		err := scope.client.Delete(ctx, scope.externalOwner)
		if err != nil {
			scope.currentReconcileState.reason = km.InternalErrorReason
			scope.currentReconcileState.message = fmt.Sprintf("Error deleting external owner: %v", err)
			return ctrl.Result{}, fmt.Errorf("error deleting root configmap: %w", err)
		}
	}

	// TODO: Remove this deprecated JoinTokenRequests removal. Once v1beta1 is removed, this logic can be simplified by relying on owner references
	// to automatically delete the JoinTokenRequests when the cluster is deleted.
	{
		outOfNamespaceJtrList := &km.JoinTokenRequestList{}
		err := r.List(ctx, outOfNamespaceJtrList,
			client.MatchingLabels{
				clusterUIDLabel: string(kmc.GetUID()),
			},
		)
		if err != nil {
			scope.currentReconcileState.reason = km.InternalErrorReason
			scope.currentReconcileState.message = fmt.Sprintf("Error retrieving out-of-namespace JoinTokenRequests: %v", err)
			logger.Error(err, "Error retrieving out-of-namespace JoinTokenRequests")
			return ctrl.Result{}, nil
		}
		for i := range outOfNamespaceJtrList.Items {
			jtr := &outOfNamespaceJtrList.Items[i]
			if _, ok := jtr.Annotations[km.V1Beta1ClusterRefNamespaceAnnotation]; !ok {
				// Having 'V1Beta1ClusterRefNamespaceAnnotation' annotation means that the JoinTokenRequest was created in v1beta1 where GC cannot use
				// owner references because the JoinTokenRequest could be in a different namespace than the cluster, so we need to manually delete it.
				continue
			}
			err := r.Delete(ctx, jtr)
			if err != nil {
				scope.currentReconcileState.reason = km.InternalErrorReason
				scope.currentReconcileState.message = fmt.Sprintf("Error removing JoinTokenRequests: %v", err)
				logger.Error(err, "Error removing JoinTokenRequests")
				return ctrl.Result{}, nil
			}
		}
	}

	scope.currentReconcileState.reason = km.ClusterDeletingDeletionCompletedReason

	if updated := controllerutil.RemoveFinalizer(kmc, clusterFinalizer); updated {
		logger.Info("Removed finalizer from k0smotron Cluster")
	}

	return ctrl.Result{}, nil
}

func (scope *kmcScope) ensureCertificates(ctx context.Context, kmc *km.Cluster) error {
	certificates := secret.NewCertificatesForInitialControlPlane(&bootstrapv1.ClusterConfiguration{})
	if kmc.Spec.Ingress != nil {
		ingressCert := secret.Certificates{
			&secret.Certificate{
				Purpose:  "server",
				CertFile: path.Join(secret.DefaultCertificatesDir, "ca.crt"),
				KeyFile:  path.Join(secret.DefaultCertificatesDir, "ca.key"),
			},
			&secret.Certificate{
				Purpose:  "apiserver-kubelet-client",
				CertFile: path.Join(secret.DefaultCertificatesDir, "ca.crt"),
				KeyFile:  path.Join(secret.DefaultCertificatesDir, "ca.key"),
			},
		}
		certificates = append(certificates, ingressCert...)
	}
	owner := *metav1.NewControllerRef(kmc, km.GroupVersion.WithKind("Cluster"))
	if scope.externalOwner != nil {
		owner = *kutil.GetExternalControllerRef(scope.externalOwner)
	}

	err := certificates.LookupOrGenerateCached(ctx, scope.secretCachingClient, scope.client, util.ObjectKey(kmc), owner)
	if err != nil {
		return fmt.Errorf("error generating cluster certificates: %w", err)
	}

	kmc.Spec.CertificateRefs = []km.CertificateRef{
		{
			Type: string(secret.ClusterCA),
			Name: secret.Name(kmc.Name, secret.ClusterCA),
		},
		{
			Type: string(secret.FrontProxyCA),
			Name: secret.Name(kmc.Name, secret.FrontProxyCA),
		},
		{
			Type: string(secret.ServiceAccount),
			Name: secret.Name(kmc.Name, secret.ServiceAccount),
		},
		{
			Type: string(secret.EtcdCA),
			Name: secret.Name(kmc.Name, secret.EtcdCA),
		},
	}

	return nil
}

func (r *ClusterReconciler) getKmcScope(ctx context.Context, kmc *km.Cluster) (*kmcScope, error) {
	logger := log.FromContext(ctx)

	// By default, the controlplane replicas run in the mothership cluster so we set the
	// clients using the controller's clients.
	kmcScope := &kmcScope{
		client:              r.Client,
		clienSet:            r.ClientSet,
		restConfig:          r.RESTConfig,
		secretCachingClient: r.SecretCachingClient,
		clusterSettings: clusterSettings{
			serviceCIDR:         "10.96.0.0/12",  // Default service CIDR
			kubernetesServiceIP: "10.96.0.1",     // Default kubernetes service IP
			clusterDomain:       "cluster.local", // Default cluster domain
		},
	}

	if kmc.Spec.RemoteHostCluster != nil && kmc.Spec.RemoteHostCluster.KubeconfigRef != nil {
		var err error
		kmcScope.client, kmcScope.clienSet, kmcScope.restConfig, err = kutil.GetKmcClientFromClusterKubeconfigSecret(ctx, r.Client, kmc.Spec.RemoteHostCluster.KubeconfigRef)
		if err != nil {
			logger.Error(err, "Error getting client from cluster kubeconfig reference")
			return nil, err
		}
		kmcScope.secretCachingClient = kmcScope.client
	}

	if kmc.Spec.K0sConfig != nil {
		cidr, found, err := unstructured.NestedString(kmc.Spec.K0sConfig.Object, "spec", "network", "serviceCIDR")
		if err != nil {
			return kmcScope, fmt.Errorf("error retrieving service CIDR: %w", err)
		}
		if found {
			kmcScope.clusterSettings.serviceCIDR = cidr
		}

		domain, found, err := unstructured.NestedString(kmc.Spec.K0sConfig.Object, "spec", "network", "clusterDomain")
		if err != nil {
			return kmcScope, fmt.Errorf("error retrieving cluster domain: %w", err)
		}
		if found {
			kmcScope.clusterSettings.clusterDomain = domain
		}
	}
	kubeSvcIP, err := constants.GetAPIServerVirtualIP(kmcScope.clusterSettings.serviceCIDR)
	if err != nil {
		return kmcScope, fmt.Errorf("failed to get kubernetes service IP from CIDR %q: %w", kmcScope.clusterSettings.serviceCIDR, err)
	}
	kmcScope.clusterSettings.kubernetesServiceIP = kubeSvcIP.String()

	return kmcScope, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ClusterReconciler) SetupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(opts).
		For(&km.Cluster{}).
		Owns(&apps.StatefulSet{}).
		Complete(r)
}
