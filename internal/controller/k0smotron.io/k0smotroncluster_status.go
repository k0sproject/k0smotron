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

package k0smotronio

import (
	"context"
	"fmt"
	"time"

	"github.com/cloudflare/cfssl/log"
	k0smotroniov1beta2 "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	"github.com/k0sproject/k0smotron/v2/internal/certs/report"
	"github.com/k0sproject/k0smotron/v2/internal/controller/util"
	apps "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *ClusterReconciler) updateStatus(ctx context.Context, kmc *k0smotroniov1beta2.Cluster, scope currentReconcileState) {
	// Set the status fields based on the current state of the cluster
	translateStatusFromStatefulSet(kmc, scope.controlplane.sts)
	// Set conditions based on the current state of the cluster
	setControlPlaneScalingCondition(kmc, scope.controlplane.sts)
	setControlPlaneUpToDateCondition(kmc, scope.controlplane.sts)
	setControlPlaneExposedCondition(kmc, scope.controlplane.svc)
	setControlPlaneKubeconfigAvailableCondition(kmc, scope.controlplane)
	setControlPlaneFunctionalCondition(ctx, r.Client, kmc, scope.controlplane.sts)
	setCertificatesConditions(kmc, scope)
	setDeletingCondition(kmc, scope.reason, scope.message)
	setAvailableCondition(kmc)
}

func translateStatusFromStatefulSet(kmc *k0smotroniov1beta2.Cluster, sts *apps.StatefulSet) {
	if sts != nil {
		kmc.Status.Replicas = sts.Status.Replicas
		kmc.Status.UpdatedReplicas = sts.Status.UpdatedReplicas
		selector, _ := metav1.LabelSelectorAsSelector(sts.Spec.Selector)
		kmc.Status.Selector = selector.String()
		kmc.Status.ReadyReplicas = sts.Status.ReadyReplicas
		// use historical field logic to set the deprecated Ready field for backward compatibility where Ready is true if the number of ready
		// replicas matches the desired replicas in the spec.
		kmc.SetReadyStatus(sts.Status.ReadyReplicas == kmc.Spec.Replicas)
	}
}

func setAvailableCondition(kmc *k0smotroniov1beta2.Cluster) {
	summaryOpts := []conditions.SummaryOption{
		conditions.ForConditionTypes{
			k0smotroniov1beta2.ClusterControlPlaneFunctionalCondition,
			k0smotroniov1beta2.ClusterKubeconfigSecretAvailableCondition,
			k0smotroniov1beta2.ClusterControlPlaneExposedCondition,
		},
		// Instruct summary to consider Deleting condition with negative polarity.
		conditions.NegativePolarityConditionTypes{k0smotroniov1beta2.ClusterDeletingCondition},
	}
	availableCondition, err := conditions.NewSummaryCondition(kmc, k0smotroniov1beta2.ClusterAvailableCondition, summaryOpts...)
	if err != nil {
		log.Error(err, "Failed to set Available condition")
		availableCondition = &metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterAvailableCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  k0smotroniov1beta2.InternalErrorReason,
			Message: "Please check controller logs for errors",
		}
	}

	conditions.Set(kmc, *availableCondition)

}

func setCertificatesConditions(kmc *k0smotroniov1beta2.Cluster, state currentReconcileState) {
	if !state.certificatesReconciled {
		// Reconcile returned early (e.g. a transient error in an unrelated
		// step) before it got far enough to inspect certificates this pass.
		// Leave whatever the previous reconcile established: a stale-but-true
		// warning is strictly better than overwriting it with a fresh lie
		// ("no certificates found" / "not expiring").
		return
	}

	if len(kmc.Spec.CertificateRefs) == 0 {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterCertificatesAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  k0smotroniov1beta2.NotFoundReason,
			Message: "Check controller logs for more details",
		})
		// No certificate refs means we know nothing about any certificate, so
		// we have no basis for claiming "not expiring". Reporting False/Valid
		// here would be a reassuring value backed by zero data.
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterCertificatesExpiringCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  k0smotroniov1beta2.NotFoundReason,
			Message: "Check controller logs for more details",
		})
		return
	}

	// An empty leaf set is not a failure here. ensureCertificates always
	// populates the four CA refs, but k0smotron only signs leaf certificates
	// for some configurations: with storage.type kine and no ingress it signs
	// none at all, so state.certificates is legitimately empty. report.Build
	// would map that to False/NotFound ("No certificates found for this
	// cluster") forever - correct for the control plane controllers, where an
	// empty set means the CA secrets are genuinely absent, but a permanent
	// false alarm here. False must mean a proven failure.
	if len(state.certificates) == 0 && len(state.certificatesUnparseable) == 0 {
		conditions.Set(kmc, metav1.Condition{
			Type:   k0smotroniov1beta2.ClusterCertificatesAvailableCondition,
			Status: metav1.ConditionTrue,
			Reason: k0smotroniov1beta2.CreatedReason,
		})
		conditions.Set(kmc, metav1.Condition{
			Type:   k0smotroniov1beta2.ClusterCertificatesExpiringCondition,
			Status: metav1.ConditionFalse,
			Reason: k0smotroniov1beta2.ClusterCertificatesValidReason,
		})
		return
	}

	_, renewBefore := certificateSettings(kmc)
	status := report.Build(state.certificates, state.certificatesUnparseable, renewBefore, time.Now())

	conditions.Set(kmc, status.Available)
	conditions.Set(kmc, status.Expiring)
}

func setControlPlaneKubeconfigAvailableCondition(kmc *k0smotroniov1beta2.Cluster, controlPlaneState controlplaneState) {
	reason := k0smotroniov1beta2.InternalErrorReason
	if controlPlaneState.kubeconfig.message == "" {
		if controlPlaneState.sts == nil {
			controlPlaneState.kubeconfig.message = "Control plane StatefulSet not found"
		} else if controlPlaneState.sts.Status.ReadyReplicas == 0 {
			controlPlaneState.kubeconfig.message = "It is needed to have at least 1 ready replica to generate the workload kubeconfig"
			reason = k0smotroniov1beta2.ClusterControlPlaneNoReadyReplicasReason
		} else {
			controlPlaneState.kubeconfig.message = "Please check controller logs for errors"
		}
	}

	if controlPlaneState.kubeconfig.data == nil {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterKubeconfigSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  reason,
			Message: controlPlaneState.kubeconfig.message,
		})
		return
	}

	conditions.Set(kmc, metav1.Condition{
		Type:   k0smotroniov1beta2.ClusterKubeconfigSecretAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: k0smotroniov1beta2.CreatedReason,
	})
}

func setControlPlaneExposedCondition(kmc *k0smotroniov1beta2.Cluster, svc svcState) {
	if svc.data == nil {
		message := svc.message
		if message == "" {
			message = "Check controller logs for more details"
		}
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneExposedCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  k0smotroniov1beta2.NotFoundReason,
			Message: message,
		})
		return
	}

	if kmc.Spec.ExternalAddress != "" {
		conditions.Set(kmc, metav1.Condition{
			Type:   k0smotroniov1beta2.ClusterControlPlaneExposedCondition,
			Status: metav1.ConditionTrue,
			Reason: k0smotroniov1beta2.ClusterControlPlaneExposedReason,
		})
	} else {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneExposedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  k0smotroniov1beta2.ClusterControlPlaneExposedReason,
			Message: "Waiting for external address. Check controller logs for more details.",
		})
	}

	// TODO: check ingress required resources are deployed accordingly.
}

func setControlPlaneScalingCondition(kmc *k0smotroniov1beta2.Cluster, sts *apps.StatefulSet) {
	if sts == nil {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneScalingCondition,
			Status:  metav1.ConditionFalse,
			Reason:  k0smotroniov1beta2.NotFoundReason,
			Message: "Check controller logs for more details",
		})
		return
	}

	if kmc.Spec.Replicas > sts.Status.Replicas {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneScalingCondition,
			Status:  metav1.ConditionTrue,
			Reason:  k0smotroniov1beta2.ClusterControlPlaneScaledUpReason,
			Message: fmt.Sprintf("Control plane is scaling up: %d/%d replicas required", sts.Status.Replicas, kmc.Spec.Replicas),
		})
		return
	}

	if sts.Status.Replicas > kmc.Spec.Replicas {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneScalingCondition,
			Status:  metav1.ConditionTrue,
			Reason:  k0smotroniov1beta2.ClusterControlPlaneScaledDownReason,
			Message: fmt.Sprintf("Control plane is scaling down: %d/%d replicas desired", sts.Status.Replicas, kmc.Spec.Replicas),
		})
		return
	}

	if sts.Status.UpdatedReplicas < kmc.Spec.Replicas {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneScalingCondition,
			Status:  metav1.ConditionTrue,
			Reason:  k0smotroniov1beta2.ClusterControlPlaneScaledUpReason,
			Message: fmt.Sprintf("Control plane is scaling up: %d/%d replicas created", sts.Status.UpdatedReplicas, kmc.Spec.Replicas),
		})
		return
	}

	if sts.Status.UpdatedReplicas > kmc.Spec.Replicas {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneScalingCondition,
			Status:  metav1.ConditionTrue,
			Reason:  k0smotroniov1beta2.ClusterControlPlaneScaledDownReason,
			Message: fmt.Sprintf("Control plane is scaling down: %d/%d replicas desired", sts.Status.UpdatedReplicas, kmc.Spec.Replicas),
		})
		return
	}

	conditions.Set(kmc, metav1.Condition{
		Type:   k0smotroniov1beta2.ClusterControlPlaneScalingCondition,
		Status: metav1.ConditionFalse,
		Reason: k0smotroniov1beta2.ClusterControlPlaneNotScalingReason,
	})
}

func setControlPlaneUpToDateCondition(kmc *k0smotroniov1beta2.Cluster, sts *apps.StatefulSet) {
	if sts == nil {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneUpToDateCondition,
			Status:  metav1.ConditionFalse,
			Reason:  k0smotroniov1beta2.NotFoundReason,
			Message: "Check controller logs for more details",
		})
		return
	}

	if kmc.Spec.Replicas != sts.Status.UpdatedReplicas {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneUpToDateCondition,
			Status:  metav1.ConditionFalse,
			Reason:  k0smotroniov1beta2.ClusterControlPlaneNotAllReplicasUpToDateReason,
			Message: fmt.Sprintf("Control plane is updating: %d/%d replicas with desired template", sts.Status.UpdatedReplicas, kmc.Spec.Replicas),
		})
	} else {
		conditions.Set(kmc, metav1.Condition{
			Type:   k0smotroniov1beta2.ClusterControlPlaneUpToDateCondition,
			Status: metav1.ConditionTrue,
			Reason: k0smotroniov1beta2.ClusterControlPlaneReplicasUpToDateReason,
		})
	}
}

func setControlPlaneFunctionalCondition(ctx context.Context, c client.Client, kmc *k0smotroniov1beta2.Cluster, sts *apps.StatefulSet) {
	if sts == nil {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneFunctionalCondition,
			Status:  metav1.ConditionFalse,
			Reason:  k0smotroniov1beta2.NotFoundReason,
			Message: "Check controller logs for more details",
		})
		return
	}

	if !conditions.IsTrue(kmc, k0smotroniov1beta2.ClusterKubeconfigSecretAvailableCondition) {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneFunctionalCondition,
			Status:  metav1.ConditionFalse,
			Reason:  k0smotroniov1beta2.ClusterControlPlaneFunctionalReason,
			Message: "Waiting for kubeconfig secret to be available",
		})
		return
	}

	workloadClusterClient, err := util.GetControllerRuntimeClient(ctx, c, nil, nil, client.ObjectKeyFromObject(kmc))
	if err != nil {
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneFunctionalCondition,
			Status:  metav1.ConditionFalse,
			Reason:  k0smotroniov1beta2.InternalErrorReason,
			Message: fmt.Sprintf("failed to create workload cluster client: %v", err),
		})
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
	err = workloadClusterClient.Get(pingCtx, nsKey, ns)
	if err != nil {
		if apierrors.IsNotFound(err) {
			conditions.Set(kmc, metav1.Condition{
				Type:    k0smotroniov1beta2.ClusterControlPlaneFunctionalCondition,
				Status:  metav1.ConditionFalse,
				Reason:  k0smotroniov1beta2.ClusterControlPlaneFunctionalReason,
				Message: "Namespace 'kube-system' not found",
			})
			return
		}
		conditions.Set(kmc, metav1.Condition{
			Type:    k0smotroniov1beta2.ClusterControlPlaneFunctionalCondition,
			Status:  metav1.ConditionFalse,
			Reason:  k0smotroniov1beta2.InternalErrorReason,
			Message: fmt.Sprintf("failed to get namespace 'kube-system': %v", err),
		})
		return
	}

	conditions.Set(kmc, metav1.Condition{
		Type:   k0smotroniov1beta2.ClusterControlPlaneFunctionalCondition,
		Status: metav1.ConditionTrue,
		Reason: k0smotroniov1beta2.ClusterControlPlaneFunctionalReason,
	})
}

func setDeletingCondition(kmc *k0smotroniov1beta2.Cluster, reason, message string) {
	if kmc.DeletionTimestamp.IsZero() {
		conditions.Set(kmc, metav1.Condition{
			Type:   k0smotroniov1beta2.ClusterDeletingCondition,
			Status: metav1.ConditionFalse,
			Reason: k0smotroniov1beta2.ClusterNotDeletingReason,
		})
		return
	}

	conditions.Set(kmc, metav1.Condition{
		Type:    k0smotroniov1beta2.ClusterDeletingCondition,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
}
