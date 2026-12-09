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

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"time"

	bootstrapv2 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	"github.com/k0sproject/k0smotron/v2/internal/featuregate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/storage/names"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/collections"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/failuredomains"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func (c *K0sController) reconcileMachines(ctx context.Context, scope *controlplane) (res ctrl.Result, err error) {
	logger := log.FromContext(ctx)

	defer func() {
		if err := c.syncMachines(ctx, scope); err != nil {
			logger.Error(err, "Failed to sync machines")
		}
		// UpToDate conditions is set by the controller owning the machine.
		if err := c.setUpToDateMachineCondition(ctx, scope); err != nil {
			logger.Error(err, "Failed to set up-to-date machine condition")
		}
		if err := c.setEtcdMemberHealthyCondition(ctx, scope); err != nil {
			logger.Error(err, "Failed to set etcd member healthy machine condition")
		}
	}()

	if res, err := c.preflightChecks(ctx, scope); err != nil || !res.IsZero() {
		return res, err
	}

	// Reconcile k0s version with in-place update strategy, if required.
	if res, err := c.reconcileInplaceK0sVersionUpdate(ctx, scope); err != nil || !res.IsZero() {
		return res, err
	}

	logger.Info("Reconciling control plane machines",
		"active", scope.activeMachines.Len(),
		"upToDate", scope.upToDateMachines.Len(),
		"notUpToDate", scope.notUpToDateMachines.Len(),
		"deleted", scope.deletedMachines.Len(),
		"desired", int(scope.kcp.Spec.Replicas))

	var scaled bool
	switch {
	case isNeededScaleUp(scope):
		logger.Info("Scaling up control plane")
		if err := c.scaleUp(ctx, scope); err != nil {
			return ctrl.Result{}, fmt.Errorf("error scaling up control plane: %w", err)
		}
		scaled = true
	case isNeededScaleDown(scope):
		logger.Info("Scaling down control plane")
		if err := c.scaleDown(ctx, scope); err != nil {
			return ctrl.Result{}, fmt.Errorf("error scaling down control plane: %w", err)
		}
		scaled = true
	}

	if scaled {
		updatedScope, err := c.retrieveControlPlaneState(ctx, scope.cluster, scope.kcp)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("error re-initializing control plane scope: %w", err)
		}
		*scope = *updatedScope
	}

	// Enqueue until the desired state is reached.
	if !isDesiredStateReached(scope) {
		logger.Info("Desired state not reached yet", "upToDate", scope.upToDateMachines.Len(), "notUpToDate", scope.notUpToDateMachines.Len(), "desired", int(scope.kcp.Spec.Replicas))
		res = ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}
		return
	}

	logger.Info("Control plane machines are in the desired state")
	return ctrl.Result{}, nil
}

// syncMachines carries the in-place mutable fields of the machine template onto existing Machines.
func (c *K0sController) syncMachines(ctx context.Context, scope *controlplane) error {
	tmpl := scope.kcp.Spec.MachineTemplate.Spec
	var errs []error

	// A full apply would put back the pre-terminate hook a deleting Machine may already have
	// released, so only the deletion timeouts and taints are patched.
	for _, m := range scope.deletedMachines {
		patchHelper, err := patch.NewHelper(m, c.Client)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		m.Spec.Deletion.NodeDrainTimeoutSeconds = tmpl.Deletion.NodeDrainTimeoutSeconds
		m.Spec.Deletion.NodeVolumeDetachTimeoutSeconds = tmpl.Deletion.NodeVolumeDetachTimeoutSeconds
		// The Machine webhook defaults an unset value, so clearing it would patch again on every pass.
		if tmpl.Deletion.NodeDeletionTimeoutSeconds != nil {
			m.Spec.Deletion.NodeDeletionTimeoutSeconds = tmpl.Deletion.NodeDeletionTimeoutSeconds
		}
		m.Spec.Taints = tmpl.Taints

		if err := patchHelper.Patch(ctx, m); err != nil {
			errs = append(errs, fmt.Errorf("error patching machine %s: %w", m.Name, err))
		}
	}

	for _, m := range scope.activeMachines {
		desired, err := c.generateMachine(ctx, m.Name, scope.cluster, scope.kcp, m.Spec.InfrastructureRef, m.Spec.FailureDomain, m)
		if err != nil {
			errs = append(errs, fmt.Errorf("error generating machine %s: %w", m.Name, err))
			continue
		}

		err = c.Client.Patch(ctx, desired, client.Apply, client.ForceOwnership, &client.PatchOptions{
			FieldManager: "k0smotron",
		})
		// A Machine changed or deleted since the list is left to the next pass.
		if err != nil && !apierrors.IsConflict(err) {
			errs = append(errs, fmt.Errorf("error applying machine %s: %w", m.Name, err))
		}
	}

	return kerrors.NewAggregate(errs)
}

func (c *K0sController) setUpToDateMachineCondition(ctx context.Context, scope *controlplane) error {
	errs := make([]error, 0, len(scope.activeMachines))
	for _, machine := range scope.activeMachines {
		patchHelper, err := patch.NewHelper(machine, c.Client)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if scope.upToDateMachines.Has(machine) {
			conditions.Set(machine, metav1.Condition{
				Type:   clusterv1.MachineUpToDateCondition,
				Status: metav1.ConditionTrue,
				Reason: clusterv1.MachineUpToDateReason,
			})
		} else {
			conditions.Set(machine, metav1.Condition{
				Type:   clusterv1.MachineUpToDateCondition,
				Status: metav1.ConditionFalse,
				Reason: clusterv1.MachineNotUpToDateReason,
			})
		}

		errs = append(errs, patchHelper.Patch(ctx, machine))
	}

	return kerrors.NewAggregate(errs)
}

// setEtcdMemberHealthyCondition reports each machine's etcd member on the machine itself,
// including when there are no members to report, so a stale reading cannot sit there.
func (c *K0sController) setEtcdMemberHealthyCondition(ctx context.Context, scope *controlplane) error {
	errs := make([]error, 0, len(scope.activeMachines))
	for _, machine := range scope.activeMachines {
		patchHelper, err := patch.NewHelper(machine, c.Client)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		condition := metav1.Condition{
			Type:    cpv1beta2.K0sControlPlaneMachineEtcdMemberHealthyCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  cpv1beta2.K0sControlPlaneMachineEtcdMemberHealthyUnknownReason,
			Message: "The etcd member state could not be determined",
		}
		// Reported even when the cluster keeps no members, so a condition set while it
		// did cannot sit there afterwards still claiming the member is fine.
		switch {
		case !scope.etcdManaged:
			condition.Reason = cpv1beta2.K0sControlPlaneMachineNoEtcdMembersReason
			condition.Message = ""
		case scope.etcdMemberHealth[machine.Name] == metav1.ConditionTrue:
			condition.Status = metav1.ConditionTrue
			condition.Reason = cpv1beta2.K0sControlPlaneMachineEtcdMemberHealthyReason
			condition.Message = ""
		case scope.etcdMemberHealth[machine.Name] == metav1.ConditionFalse:
			condition.Status = metav1.ConditionFalse
			condition.Reason = cpv1beta2.K0sControlPlaneMachineEtcdMemberNotHealthyReason
			condition.Message = "The etcd member left the cluster or k0s failed to reconcile it"
		}

		conditions.Set(machine, condition)

		errs = append(errs, patchHelper.Patch(ctx, machine))
	}

	return kerrors.NewAggregate(errs)
}

// isDesiredStateReached checks if the control plane has reached the desired state, which is when the number of up to date machines is
// equal to the desired replicas, there are no not up to date machines and no machine is still being deleted.
func isDesiredStateReached(scope *controlplane) bool {
	if scope.upToDateMachines.Len() != int(scope.kcp.Spec.Replicas) {
		return false
	}

	if scope.notUpToDateMachines.Len() > 0 {
		return false
	}

	return scope.deletedMachines.Len() == 0
}

// isNeededScaleDown checks if it's needed to scale down the control plane based on the current state of the cluster and the desired number of replicas.
func isNeededScaleDown(scope *controlplane) bool {
	if scope.deletedMachines.Len() > 0 {
		// If there are machines being deleted, we should not scale down until they are gone.
		return false
	}

	potentialMachinesCount := scope.activeMachines.Len() - 1
	minimumAllowedMachines := 1
	// Never scale down if that would cause to have zero machines, to avoid having a non-functional control plane.
	if potentialMachinesCount < minimumAllowedMachines {
		return false
	}

	// Reduce the number of control plane machines if there are more machines than the desired replicas,
	// regardless of they are up to date or not, to ensure that we don't end up with more machines than
	// desired during the scaling process.
	if scope.activeMachines.Len() > int(scope.kcp.Spec.Replicas) {
		return true
	}

	// Always scale down machines that are not up to date, to ensure that we don't have machines with old versions running in the cluster.
	return scope.notUpToDateMachines.Len() > 0
}

// isNeededScaleUp checks if it's needed to scale up the control plane based on the current state of the cluster and the desired number of replicas.
func isNeededScaleUp(scope *controlplane) bool {
	potentialMachinesCount := scope.activeMachines.Len() + scope.deletedMachines.Len() + 1
	maxSurge := calculateMaxSurge(scope)
	// If we already have the maximum allowed machines, we cannot scale up anymore until some machines are deleted.
	if potentialMachinesCount > maxSurge {
		return false
	}

	// Scale up control plane machines if there are less up to date machines than the desired replicas.
	return scope.upToDateMachines.Len() < int(scope.kcp.Spec.Replicas)
}

// isDeleteFirstStrategyEnabled returns true if the delete-first strategy is enabled for the given control plane.
func isDeleteFirstStrategyEnabled(kcp *cpv1beta2.K0sControlPlane) bool {
	enabledBySpecStrategy := kcp.Spec.UpdateStrategy == cpv1beta2.UpdateRecreateDeleteFirst
	enabledByFeatureGate := kcp.Spec.UpdateStrategy == cpv1beta2.UpdateInPlace && featuregate.IsEnabled(featuregate.InPlaceVersionWithDeleteFirst)

	return enabledBySpecStrategy || enabledByFeatureGate
}

func calculateMaxSurge(scope *controlplane) int {
	if isDeleteFirstStrategyEnabled(scope.kcp) && scope.kcp.Spec.Replicas >= 3 {
		// We cannot exceed desired replicas when UpdateRecreateDeleteFirst strategy is set. Consider this
		// strategy when spec replicas >= 3.
		return int(scope.kcp.Spec.Replicas)

	}

	return int(scope.kcp.Spec.Replicas) + 1
}

// selectOptimalEtcdMemberToDelete selects the optimal etcd member to delete from the eligible machines. It prefers followers over the leader in order to
// provoke the least leader elections during the scale down process. Removing the leader as the last resort minimizes disruption to the cluster caused by
// leader changes.
func selectOptimalEtcdMemberToDelete(scope *controlplane, eligible collections.Machines) *clusterv1.Machine {
	// Choose a follower first.
	for _, m := range eligible.UnsortedList() {
		if etcdMember, ok := scope.etcdMembers[m.Name]; ok {
			isLeader, found, err := unstructured.NestedBool(etcdMember.Object, "status", "isLeader")
			if !isLeader && found && err == nil {
				return m
			}
		}
	}

	// Once followers have been removed first, we proceed to delete the leader. At this point, only leader member is present.
	// Picking the oldest one in case we retrieve not up-to-date etcd members reporting more than one leader.
	return eligible.Oldest()
}

// machinesInFullestFailureDomain narrows the candidates to the ones in the failure domain
// holding the most machines, so a scale down does not unbalance the spread.
func machinesInFullestFailureDomain(ctx context.Context, scope *controlplane, candidates collections.Machines) collections.Machines {
	allMachines := collections.FromMachines(append(scope.activeMachines.UnsortedList(), scope.deletedMachines.UnsortedList()...)...)

	if fd := failuredomains.PickMost(ctx, filterControlPlaneFailureDomains(*scope.cluster), allMachines, candidates); fd != "" {
		if inDomain := candidates.Filter(collections.InFailureDomains(fd)); inDomain.Len() > 0 {
			return inDomain
		}
	}

	return candidates
}

// annotatedForDeletion returns the machines an operator has marked for removal with the
// upstream delete-machine annotation.
func annotatedForDeletion(machines collections.Machines) collections.Machines {
	return machines.Filter(func(m *clusterv1.Machine) bool {
		_, ok := m.Annotations[clusterv1.DeleteMachineAnnotation]

		return ok
	})
}

// nextFailureDomain picks the failure domain for a new control plane machine.
// A deleting machine still occupies one, so it counts toward the total.
func nextFailureDomain(ctx context.Context, scope *controlplane) string {
	allMachines := collections.FromMachines(append(scope.activeMachines.UnsortedList(), scope.deletedMachines.UnsortedList()...)...)

	// The last argument is the priority signal, which upstream fills with the up
	// to date machines so a rollout spreads them evenly.
	return failuredomains.PickFewest(ctx, filterControlPlaneFailureDomains(*scope.cluster), allMachines, scope.upToDateMachines)
}

func (c *K0sController) scaleUp(ctx context.Context, scope *controlplane) error {
	logger := log.FromContext(ctx)
	newMachineName := names.SimpleNameGenerator.GenerateName(fmt.Sprintf("%s-", scope.kcp.Name))

	infraMachine, err := c.createMachineFromTemplate(ctx, newMachineName, scope.cluster, scope.kcp)
	if err != nil {
		return fmt.Errorf("error creating machine from template: %w", err)
	}

	infraRef := clusterv1.ContractVersionedObjectReference{
		Kind:     infraMachine.GetKind(),
		Name:     infraMachine.GetName(),
		APIGroup: clusterv1.GroupVersionInfrastructure.Group,
	}

	selectedFailureDomain := nextFailureDomain(ctx, scope)

	logger.Info("Creating new control plane machine", "name", newMachineName, "failureDomain", selectedFailureDomain)

	machine, err := c.generateMachine(ctx, newMachineName, scope.cluster, scope.kcp, infraRef, selectedFailureDomain, nil)
	if err != nil {
		return fmt.Errorf("error generating machine: %w", err)
	}

	machineK0sConfig, err := getMachineK0sConfig(machine)
	if err != nil {
		return fmt.Errorf("error getting machine k0s config: %w", err)
	}

	err = c.createBootstrapConfig(ctx, machine.Name, machineK0sConfig, scope.kcp, scope.cluster.Name)
	if err != nil {
		return fmt.Errorf("error creating bootstrap config: %w", err)
	}

	err = c.Client.Patch(ctx, machine, client.Apply, &client.PatchOptions{
		FieldManager: "k0smotron",
	})
	if err != nil {
		return fmt.Errorf("error patching machine: %w", err)
	}

	// Remove the annotation tracking that a remediation is in progress.
	// A remediation is completed when the replacement machine has been created above.
	delete(scope.kcp.Annotations, cpv1beta2.RemediationInProgressAnnotation)

	return nil
}

// carryRemediationLineage records on a replacement machine which machine it replaced. Going
// through the payload drops a marker no reader could use and bounds what reaches the machine.
func carryRemediationLineage(kcp *cpv1beta2.K0sControlPlane, machine *clusterv1.Machine) {
	data, ok := remediationDataFrom(kcp.Annotations, cpv1beta2.RemediationInProgressAnnotation)
	if !ok {
		return
	}

	if machine.Annotations == nil {
		machine.Annotations = map[string]string{}
	}
	machine.Annotations[cpv1beta2.RemediationForAnnotation] = data.marshal()
}

func (c *K0sController) scaleDown(ctx context.Context, scope *controlplane) error {
	machineToDelete, reason := selectMachineToDelete(ctx, scope)
	if machineToDelete == nil {
		return fmt.Errorf("no machine found to delete")
	}

	log.FromContext(ctx).Info("Deleting control plane machine", "machine", machineToDelete.Name, "reason", reason)

	return c.deleteMachine(ctx, machineToDelete.Name, scope.kcp)
}

// selectMachineToDelete returns the machine to remove and why, in the two phases upstream
// uses. An eligible subset is chosen first, then one machine out of the fullest domain.
func selectMachineToDelete(ctx context.Context, scope *controlplane) (*clusterv1.Machine, string) {
	var (
		eligible collections.Machines
		reason   string
	)

	outdatedWithUnhealthyEtcd := scope.notUpToDateMachines.Filter(func(m *clusterv1.Machine) bool {
		return scope.etcdMemberHealth[m.Name] == metav1.ConditionFalse
	})

	outdatedAnnotatedForDeletion := annotatedForDeletion(scope.notUpToDateMachines)
	allAnnotatedForDeletion := annotatedForDeletion(scope.activeMachines)

	switch {
	// An operator naming a machine outranks every other signal, and an outdated one
	// among those named outranks the rest, so the rollout gets the same delete.
	case outdatedAnnotatedForDeletion.Len() > 0:
		eligible, reason = outdatedAnnotatedForDeletion, "annotated and outdated"
	case allAnnotatedForDeletion.Len() > 0:
		eligible, reason = allAnnotatedForDeletion, "annotated"
	// Upstream weighs every control plane component here. k0s supervises the API server,
	// the scheduler and the controller manager as processes, so only etcd is observable.
	case outdatedWithUnhealthyEtcd.Len() > 0:
		eligible, reason = outdatedWithUnhealthyEtcd, "outdated with an unhealthy etcd member"
	case scope.notUpToDateMachines.Len() > 0:
		eligible, reason = scope.notUpToDateMachines, "outdated"
	default:
		eligible, reason = scope.activeMachines, "excess"
	}

	eligible = machinesInFullestFailureDomain(ctx, scope, eligible)

	return selectOptimalEtcdMemberToDelete(scope, eligible), reason
}

// preflightChecks performs necessary checks before updating the control plane, ensuring that the cluster is in a healthy state and ready
// for scaling/updating operations. This includes verifying that there are no machines currently being deleted, and that the most recently created machine
// is available, or awaiting remediation, before proceeding with scaling.
func (c *K0sController) preflightChecks(ctx context.Context, scope *controlplane) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if res, err := c.reconcileUnhealthyMachines(ctx, scope); err != nil || !res.IsZero() {
		return res, err
	}
	// Before machines scaling, we need to make sure that all deleted machines are fully reconciled, to avoid having machines in a limbo state during
	// the scaling process, which could lead to unexpected behaviors and issues. This includes deleting the k0s node resources for the machines deleted
	// and also deleting the machines whose infrastructure has been deleted.
	if res, err := c.reconcileMachineDeletions(ctx, scope); err != nil || !res.IsZero() {
		if err == nil {
			scope.preflightBlockers = append(scope.preflightBlockers, "* waiting for a control plane Machine to complete deletion")
		}
		return res, err
	}

	// Wait for the latest created machine to be available before proceeding with scaling if the desired number of replicas is not met,
	// ensuring etcd stability.
	// A machine is considered available if the machines is ready for more than 'machine.spec.mindReadySeconds' seconds. This value
	// is set by the controller when creating the controlplane machine.
	if !isLatestMachineAwaitingRemediation(scope) && !c.isLatestMachineReady(ctx, scope) {
		if latest := scope.activeMachines.Newest(); latest != nil {
			logger.Info("Waiting for latest machine to be ready before scaling", "machine", latest.Name)
			scope.preflightBlockers = append(scope.preflightBlockers, fmt.Sprintf("* waiting for Machine %s to become ready", latest.Name))
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}, nil
	}

	// When a machine is being updated in-place, Updating condition is set to true, and we need to wait for the update to finish before update
	// the next machine, as it needs a new autopilot plan to be created for the next machine, and we cannot have multiple plans running at the same time.
	if isAnyMachineUpdating(scope) {
		logger.Info("Waiting for machines to finish updating before scaling")
		scope.preflightBlockers = append(scope.preflightBlockers, "* waiting for control plane Machines to finish updating in place")
		return ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}, nil
	}

	return ctrl.Result{}, nil
}

func isAnyMachineUpdating(scope *controlplane) bool {
	for _, machine := range scope.activeMachines {
		if conditions.IsTrue(machine, clusterv1.MachineUpdatingCondition) {
			return true
		}
	}
	return false
}

func isLatestMachineAwaitingRemediation(scope *controlplane) bool {
	if _, ok := scope.kcp.Annotations[cpv1beta2.RemediationInProgressAnnotation]; !ok {
		return false
	}
	if scope.hasMachinesWithOnlyVersionOutdated && isVersionInPlaceEnabled(scope.kcp) {
		return false
	}
	if scope.activeMachines.Len()+scope.deletedMachines.Len() >= int(scope.kcp.Spec.Replicas) {
		return false
	}

	return collections.IsUnhealthyAndOwnerRemediated(scope.activeMachines.Newest())
}

func (c *K0sController) isLatestMachineReady(ctx context.Context, scope *controlplane) bool {
	latestCreatedMachine := scope.activeMachines.Newest()
	if latestCreatedMachine == nil {
		return true
	}

	// Ideally, we should rely on the MachineAvailableCondition to check if the machine is ready, but this is not possible when:
	// - Machine does not act as a worker node. See https://github.com/kubernetes-sigs/cluster-api/issues/13692
	// - Controller config is not available to check if the machine is a worker or not.
	// Use a more conservative approach and check if the machine is ready based on ControlNode k0s resource.
	controllerConfig, found := scope.controllerConfigs[latestCreatedMachine.Name]
	if !found || controllerConfig == nil || !controllerConfig.WorkerEnabled() {
		return c.checkMachineIsReady(ctx, latestCreatedMachine.Name, scope.cluster) == nil
	}

	return conditions.IsTrue(latestCreatedMachine, clusterv1.MachineAvailableCondition)
}

func retrieveOldestMachineOutOfDate(scope *controlplane) (*clusterv1.Machine, *unstructured.Unstructured, *bootstrapv2.K0sControllerConfig, error) {
	machine := scope.notUpToDateMachines.Oldest()

	config, ok := scope.controllerConfigs[machine.Name]
	if !ok {
		return nil, nil, nil, errors.New("controller config not found for machine")
	}
	infra, ok := scope.infraMachines[machine.Name]
	if !ok {
		return nil, nil, nil, errors.New("infrastructure machine not found for machine")
	}

	return machine, infra, config, nil
}

func (c *K0sController) reconcileMachineDeletions(ctx context.Context, scope *controlplane) (ctrl.Result, error) {
	var errs []error

	deletedShorted := scope.deletedMachines.SortedByCreationTimestamp()
	if len(deletedShorted) > 0 {
		highestPriorityDeleted := deletedShorted[0]
		if !isWaitingForPreTerminateHook(highestPriorityDeleted) {
			// When machine is not waiting for pre-terminate hook yet it means that it is still draining or detaching volumes
			// as part of the machine deletion process in the machine controller side.
			return ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}, nil
		}
		err := c.deleteK0sNodeResources(ctx, scope, highestPriorityDeleted)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("error deleting k0s node resources for machine %s: %w", highestPriorityDeleted.Name, err)
		}

		return ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}, nil
	}

	// Delete k0s node resources and machine resource when infrastructure has been deleted.
	for _, m := range scope.activeMachines {
		if _, exists := scope.infraMachines[m.Name]; !exists {
			err := c.deleteK0sNodeResources(ctx, scope, m)
			if err != nil {
				errs = append(errs, fmt.Errorf("error deleting k0s node resources: %w", err))
			}

			err = c.deleteMachine(ctx, m.Name, scope.kcp)
			if err != nil {
				errs = append(errs, fmt.Errorf("error deleting machine: %w", err))
			}

			// At this point, nothing related to the machine should be left, so we remove the machine
			// from the scope to have a clear state.
			removeMachineFromScope(scope, m.Name)
		}
	}

	if len(errs) > 0 {
		return ctrl.Result{}, kerrors.NewAggregate(errs)
	}

	if len(scope.deletedMachines) > 0 {
		// Wait until deleting machines are gone before any scale operation.
		return ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}, nil
	}

	return ctrl.Result{}, nil
}

func removeMachineFromScope(scope *controlplane, machineName string) {
	delete(scope.activeMachines, machineName)
	delete(scope.upToDateMachines, machineName)
	delete(scope.notUpToDateMachines, machineName)
	delete(scope.infraMachines, machineName)
	delete(scope.controllerConfigs, machineName)
	delete(scope.deletedMachines, machineName)
	delete(scope.etcdMemberHealth, machineName)
}

func (c *K0sController) deleteK0sNodeResources(ctx context.Context, scope *controlplane, machine *clusterv1.Machine) error {
	logger := log.FromContext(ctx)

	if ptr.Deref(scope.kcp.Status.Initialization.ControlPlaneInitialized, false) {
		kubeClient, err := c.getWorkloadClusterClientset(ctx, scope.cluster)
		if err != nil {
			return fmt.Errorf("error getting cluster client set for deletion: %w", err)
		}

		waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		err = wait.PollUntilContextCancel(waitCtx, 10*time.Second, true, func(fctx context.Context) (bool, error) {
			if err := c.markChildControlNodeToLeave(fctx, machine.Name, kubeClient); err != nil {
				return false, fmt.Errorf("error marking controlnode to leave: %w", err)
			}

			ok, err := c.checkMachineLeft(fctx, machine.Name, kubeClient)
			if err != nil {
				logger.Error(err, "Error checking machine left", "machine", machine.Name)
			}
			return ok, err
		})
		if err != nil {
			return fmt.Errorf("error checking machine left: %w", err)
		}

		err = c.deleteControlNode(ctx, machine.Name, kubeClient)
		if err != nil {
			return fmt.Errorf("error deleting controlnode: %w", err)
		}
	}

	if err := c.removePreTerminateHookAnnotationFromMachine(ctx, machine); err != nil {
		return fmt.Errorf("failed to remove pre-terminate hook from control plane Machine '%s': %w", machine.Name, err)
	}

	return nil
}

func (c *K0sController) removePreTerminateHookAnnotationFromMachine(ctx context.Context, machine *clusterv1.Machine) error {
	if _, exists := machine.Annotations[cpv1beta2.K0ControlPlanePreTerminateHookCleanupAnnotation]; !exists {
		// Nothing to do, the annotation is not set (anymore) on the Machine
		return nil
	}

	log := log.FromContext(ctx)
	log.Info("Removing pre-terminate hook from control plane Machine")

	machineOriginal := machine.DeepCopy()
	delete(machine.Annotations, cpv1beta2.K0ControlPlanePreTerminateHookCleanupAnnotation)
	if err := c.Client.Patch(ctx, machine, client.MergeFrom(machineOriginal)); err != nil {
		return fmt.Errorf("failed to remove pre-terminate hook from control plane Machine: %w", err)
	}

	return nil
}

// isWaitingForPreTerminateHook checks if the given Machine is waiting for the pre-terminate hook to complete before deletion.
func isWaitingForPreTerminateHook(m *clusterv1.Machine) bool {
	c := conditions.Get(m, clusterv1.MachineDeletingCondition)
	return c != nil && c.Status == metav1.ConditionTrue &&
		c.Reason == clusterv1.MachineDeletingWaitingForPreTerminateHookReason
}
