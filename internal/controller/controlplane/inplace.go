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
	"strings"
	"time"

	"github.com/go-logr/logr"
	bootstrapv2 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	"github.com/k0sproject/k0smotron/v2/internal/autopilot"
	"github.com/k0sproject/k0smotron/v2/internal/featuregate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	runtimev1 "sigs.k8s.io/cluster-api/api/runtime/v1beta2"
	runtimecatalog "sigs.k8s.io/cluster-api/exp/runtime/catalog"
	"sigs.k8s.io/cluster-api/util/collections"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// isVersionInPlaceEnabled returns true if the in-place version update strategy is enabled for the given control plane.
func isVersionInPlaceEnabled(kcp *cpv1beta2.K0sControlPlane) bool {
	enabledBySpecStrategy := kcp.Spec.UpdateStrategy == cpv1beta2.UpdateInPlace
	enabledByFeatureGate := kcp.Spec.UpdateStrategy == cpv1beta2.UpdateRecreateDeleteFirst && featuregate.IsEnabled(featuregate.InPlaceVersionWithDeleteFirst)

	return enabledBySpecStrategy || enabledByFeatureGate
}

// reconcileInplaceK0sVersionUpdate handles the in-place update of the K0s version for the control plane. It waits for a previous update to complete,
// updating the machine's state accordingly. After it, if a new update is required, it proceeds with the in-place update.
//
// TODO: Refactor this method to improve readability. It should first reconcile any existing plan and then create a new one if necessary by checking a
// fresh state. We should avoid have spread-out logic that run updates in multiple places throughout the method.
func (c *K0sController) reconcileInplaceK0sVersionUpdate(ctx context.Context, scope *controlplane) (ctrl.Result, error) {
	controlplaneRequiresInplaceUpdate := scope.hasOnlyInplaceTriggers && isVersionInPlaceEnabled(scope.kcp)

	// Ahead of every gate below, since a Machine whose trigger stopped short of the hook is not
	// outdated in any way those gates look at, so they would return before reaching it.
	letInterruptedToComplete, err := c.completeInterruptedTriggers(ctx, scope, log.FromContext(ctx))
	if err != nil {
		return ctrl.Result{}, err
	}
	if letInterruptedToComplete {
		return ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}, nil
	}

	if !conditions.IsTrue(scope.kcp, cpv1beta2.ControlPlaneAvailableCondition) {
		// If the control plane is not available, we cannot proceed with the in-place update, as access to the
		// workload cluster is required to manage the autopilot plan.

		// Falling through would replace machines an in place update should upgrade
		// where they are. Only the rollout is held, never a count that does not match.
		countMatches := scope.activeMachines.Len() == int(scope.kcp.Spec.Replicas)
		if controlplaneRequiresInplaceUpdate && countMatches {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}

		return ctrl.Result{}, nil
	}

	logger := log.FromContext(ctx).WithValues("version", scope.kcp.Spec.Version)

	kubeClient, err := c.getWorkloadClusterClientset(ctx, scope.cluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error getting cluster client set for machine update: %w", err)
	}

	plan, err := autopilot.GetPlan(ctx, kubeClient)
	if err != nil {
		if apierrors.IsNotFound(err) {
			if controlplaneRequiresInplaceUpdate {
				err := c.runInplaceUpdate(ctx, kubeClient, scope, logger)
				if err != nil {
					return ctrl.Result{}, fmt.Errorf("error running in-place update: %w", err)
				}

				// Requeue until the autopilot plan is completed, to avoid scaling up or down the control plane
				// while the update is still in progress.
				return ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}, nil
			}
			// Update is not required, so we can proceed with the scaling operations.
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("error getting autopilot plan: %w", err)
	}

	completed, err := autopilot.IsPlanCompleted(plan)
	if err != nil {
		if errors.Is(err, autopilot.ErrUnexpectedPlanState) {
			return ctrl.Result{}, fmt.Errorf("autopilot plan is in an unexpected state: %w", err)
		}

		return ctrl.Result{}, fmt.Errorf("error checking if autopilot plan is completed: %w", err)
	}

	if !completed {
		// Requeue until the autopilot plan is completed, to avoid scaling up or down the control plane
		// while the update is still in progress.
		logger.Info("Autopilot plan is still in progress, requeuing")
		return ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}, nil
	}

	// The plan is completed, so the background updateMachineVersions loop, if still running, no
	// longer has anything to wait for. Stop it now instead of leaving it to notice the plan is gone
	// on its next poll, so it can't race with a new plan created for a subsequent version update.
	c.stopUpdateMachineVersions(scope.kcp)
	// Align the machine states with the desired state after the autopilot plan is completed. Once
	// the in-place update has been applied, we need to ensure that all machines reflect the desired state to
	// ensure that the desired state is achieved for all machines.
	err = c.alignMachineStateWithLatestPlan(ctx, scope, plan)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error ensuring machine states are aligned: %w", err)
	}
	// Re-initialize the control plane scope to get the updated state after updating the machines. Machines
	// upToDateMachines and notUpToDateMachines control the scaling operations, so we need to ensure that
	// the state is updated after the update is completed.
	updatedScope, err := c.retrieveControlPlaneState(ctx, scope.cluster, scope.kcp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error re-initializing control plane scope: %w", err)
	}
	*scope = *updatedScope

	controlplaneRequiresInplaceUpdate = scope.hasOnlyInplaceTriggers && isVersionInPlaceEnabled(scope.kcp)
	if controlplaneRequiresInplaceUpdate {
		// Only delete the last autopilot plan if the control plane requires a new update, preserving it
		// for historical purposes.
		err = autopilot.DeletePlan(ctx, kubeClient)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("error deleting autopilot plan: %w", err)
		}

		err = c.runInplaceUpdate(ctx, kubeClient, scope, logger)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("error running in-place update: %w", err)
		}

		// Requeue until the autopilot plan is completed, to avoid scaling up or down the control plane
		// while the update is still in progress.
		return ctrl.Result{RequeueAfter: 10 * time.Second, Requeue: true}, nil
	}

	logger.Info("Autopilot plan completed and deleted, in-place update finished")
	return ctrl.Result{}, nil
}

func (c *K0sController) runInplaceUpdate(ctx context.Context, workloadClientset *kubernetes.Clientset, scope *controlplane, logger logr.Logger) error {
	isK0smotronExtensionForInplaceUpdateDeployed, err := isK0smotronExtensionForInplaceUpdateDeployed(ctx, c.Client)
	if err != nil {
		logger.Info("error checking if k0smotron extension for in-place updates is deployed", "error", err)
	}

	if featuregate.IsEnabled(featuregate.InPlaceUpdates) && isK0smotronExtensionForInplaceUpdateDeployed {
		machineToUpdate, infraMachineToUpdate, bootstrapConfigToUpdate, err := retrieveOldestMachineOutOfDate(scope)
		if err != nil {
			return fmt.Errorf("error retrieving machine to update: %w", err)
		}

		logger.Info("Starting CAPI in-place update", "machine", machineToUpdate.Name)
		err = triggerCAPIInplaceVersionUpdate(ctx, c.Client, scope.kcp.Spec.Version, machineToUpdate, infraMachineToUpdate, bootstrapConfigToUpdate)
		if err != nil {
			return fmt.Errorf("error triggering in-place version update for machine %s: %w", machineToUpdate.Name, err)
		}

		return nil
	}

	logger.Info("Starting standalone in-place update")
	return c.runStandaloneAutopilotPlan(ctx, workloadClientset, scope)
}

func (c *K0sController) runStandaloneAutopilotPlan(ctx context.Context, clientset *kubernetes.Clientset, scope *controlplane) error {
	timestamp := fmt.Sprintf("%d", time.Now().Unix())

	params := autopilot.PlanParameters{
		ID:          fmt.Sprintf("id-%s-%s", scope.kcp.Name, timestamp),
		Timestamp:   timestamp,
		Version:     scope.kcp.Spec.Version,
		DownloadURL: scope.kcp.Spec.K0sConfigSpec.DownloadURL,
		Target:      autopilot.ControllersTarget,
		Nodes:       scope.notUpToDateMachines.Names(),
	}

	err := autopilot.CreatePlan(ctx, clientset, &params)
	if err != nil {
		return fmt.Errorf("error creating autopilot plan: %w", err)
	}
	c.startUpdateMachineVersions(ctx, clientset, scope)

	return nil
}

func isK0smotronExtensionForInplaceUpdateDeployed(ctx context.Context, c client.Client) (bool, error) {
	var k0smotronInplaceVersionUpdateExtension runtimev1.ExtensionConfig
	err := c.Get(ctx, client.ObjectKey{Name: "inplace-version-update-extensionconfig"}, &k0smotronInplaceVersionUpdateExtension)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("error getting k0smotron inplace version update extension: %w", err)
	}

	return true, nil
}

// ensureInplaceTriggerAreAligned updates machine related data that can trigger an in-place update based on the desired state. This function
// is expected to be called after an autopilot plan is completed which guarantees that the machine state is aligned with the desired state.
// Currently, those triggers include the machine version and the download URL in the controller config.
func (c *K0sController) alignMachineStateWithLatestPlan(ctx context.Context, scope *controlplane, plan *unstructured.Unstructured) error {
	targetNodes, err := autopilot.GetPlanTargetNodes(plan)
	if err != nil {
		return fmt.Errorf("error getting plan target nodes: %w", err)
	}

	targetVersion, err := autopilot.GetPlanTargetVersion(plan)
	if err != nil {
		return fmt.Errorf("error getting plan target version: %w", err)
	}

	targetDownloadURL, err := autopilot.GetPlanDownloadURL(plan)
	if err != nil {
		return fmt.Errorf("error getting plan download URL: %w", err)
	}

	for _, nodeStr := range targetNodes {
		machine, ok := scope.activeMachines[nodeStr]
		if !ok {
			// Plan might target a worker node, which is not part of the control plance controller scope, so we can skip it.
			continue
		}

		err = c.updateMachineVersion(ctx, machine, targetVersion)
		if err != nil {
			return fmt.Errorf("error updating machine version for %s: %w", machine.Name, err)
		}

		// Update the controller config's download URL to match the desired state. Even if the bootstrap script has been executed with a different URL,
		// we want to ensure the controller config reflects the desired download URL because it is used as storage to calculate the current state
		// running on the machine.
		if controllerConfig, ok := scope.controllerConfigs[machine.Name]; ok {
			err = c.updateControllerConfigDownloadURL(ctx, targetDownloadURL, controllerConfig)
			if err != nil {
				return fmt.Errorf("error updating machine controller config for %s: %w", machine.Name, err)
			}
		}
	}

	return nil
}

// cancelHandle wraps a context.CancelFunc so it can be stored in and compared by sync.Map, which
// requires comparable values: function values (context.CancelFunc) are not comparable, but
// pointers to this struct are.
type cancelHandle struct {
	cancel context.CancelFunc
}

// startUpdateMachineVersions launches updateMachineVersions in the background with a cancellable
// context, and tracks the cancel function so stopUpdateMachineVersions can stop it early.
func (c *K0sController) startUpdateMachineVersions(ctx context.Context, clientset *kubernetes.Clientset, scope *controlplane) {
	updateCtx, cancel := context.WithCancel(ctx)
	key := client.ObjectKeyFromObject(scope.kcp)
	handle := &cancelHandle{cancel: cancel}
	c.autopilotUpdateCancels.Store(key, handle)

	go func() {
		defer c.autopilotUpdateCancels.CompareAndDelete(key, handle)

		if err := c.updateMachineVersions(updateCtx, clientset, scope); err != nil && !errors.Is(err, context.Canceled) {
			log.FromContext(updateCtx).Error(err, "error updating machine versions for in-place update")
		}
	}()
}

// stopUpdateMachineVersions cancels the running updateMachineVersions goroutine for kcp, if any.
func (c *K0sController) stopUpdateMachineVersions(kcp *cpv1beta2.K0sControlPlane) {
	key := client.ObjectKeyFromObject(kcp)
	if v, ok := c.autopilotUpdateCancels.LoadAndDelete(key); ok {
		v.(*cancelHandle).cancel()
	}
}

func (c *K0sController) updateMachineVersions(ctx context.Context, clientset *kubernetes.Clientset, scope *controlplane) error {
	return wait.PollUntilContextCancel(ctx, 5*time.Second, true, func(ctx context.Context) (bool, error) {
		plan, err := autopilot.GetPlan(ctx, clientset)
		if err != nil {
			return false, err
		}

		commands, found, err := unstructured.NestedSlice(plan.Object, "status", "commands")
		if err != nil {
			return false, fmt.Errorf("error reading status.commands: %w", err)
		}
		if !found || len(commands) == 0 {
			return false, nil
		}

		k0sUpdateCommand, ok := commands[0].(map[string]any)
		if !ok {
			return false, fmt.Errorf("unexpected type for command")
		}

		controllers, found, err := unstructured.NestedSlice(k0sUpdateCommand, "k0supdate", "controllers")
		if err != nil {
			return false, fmt.Errorf("error reading k0supdate.controllers: %w", err)
		}
		if !found {
			return false, nil
		}

		allCompleted := true
		for _, ctrl := range controllers {
			ctrlMap, ok := ctrl.(map[string]any)
			if !ok {
				continue
			}

			name, _, _ := unstructured.NestedString(ctrlMap, "name")
			state, _, _ := unstructured.NestedString(ctrlMap, "state")

			if state != "SignalCompleted" {
				allCompleted = false
				continue
			}

			machine, exists := scope.activeMachines[name]
			if !exists {
				continue
			}

			err := c.updateMachineVersion(ctx, machine, scope.kcp.Spec.Version)
			if err != nil {
				return false, fmt.Errorf("error updating machine version for %s: %w", machine.Name, err)
			}

		}

		return allCompleted, nil
	})
}

func (c *K0sController) updateMachineVersion(ctx context.Context, machine *clusterv1.Machine, version string) error {
	if machine.Spec.Version == version {
		return nil
	}

	patchHelper, err := patch.NewHelper(machine, c)
	if err != nil {
		return fmt.Errorf("error creating patch helper for machine %s: %w", machine.Name, err)
	}

	machine.Spec.Version = version

	if err := patchHelper.Patch(ctx, machine); err != nil {
		return fmt.Errorf("error patching machine %s: %w", machine.Name, err)
	}

	return nil
}

func (c *K0sController) updateControllerConfigDownloadURL(ctx context.Context, downloadURL string, controllerConfig *bootstrapv2.K0sControllerConfig) error {
	if controllerConfig.Spec.DownloadURL == downloadURL {
		return nil
	}

	patchHelper, err := patch.NewHelper(controllerConfig, c)
	if err != nil {
		return fmt.Errorf("error creating patch helper for controller config %s: %w", controllerConfig.Name, err)
	}

	controllerConfig.Spec.DownloadURL = downloadURL

	if err := patchHelper.Patch(ctx, controllerConfig); err != nil {
		return fmt.Errorf("error patching controller config %s: %w", controllerConfig.Name, err)
	}

	return nil
}

// updateMachineHook names the hook in the form the machine controller reads it from the list.
func updateMachineHook() string {
	return runtimecatalog.HookName(runtimehooksv1.UpdateMachine)
}

// pendingHooks reads the hooks tracked on the object. Upstream keeps them as one comma separated
// annotation, sorted and deduplicated, and it is the reader, so the format is not ours to choose.
func pendingHooks(obj client.Object) sets.Set[string] {
	hooks := sets.New(strings.Split(obj.GetAnnotations()[runtimev1.PendingHooksAnnotation], ",")...)

	// Splitting an absent or empty annotation yields one empty entry rather than none.
	hooks.Delete("")

	return hooks
}

// hasPendingHook reports whether the object already tracks the hook.
func hasPendingHook(obj client.Object, hook string) bool {
	return pendingHooks(obj).Has(hook)
}

// markHookPending adds the hook to whatever the object already tracks, rather than replacing it,
// so a hook some other controller is waiting on does not disappear when this one is set.
func markHookPending(obj client.Object, hook string) {
	hooks := pendingHooks(obj)
	hooks.Insert(hook)

	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[runtimev1.PendingHooksAnnotation] = strings.Join(sets.List(hooks), ",")
	obj.SetAnnotations(annotations)
}

// triggerCAPIInplaceVersionUpdate marks a Machine and the objects it points at as being updated in
// place. The latch goes on first and the pending hook last, which is the order upstream uses.
func triggerCAPIInplaceVersionUpdate(ctx context.Context, c client.Client, desiredVersion string, desiredMachine *clusterv1.Machine, desiredInfraMachine *unstructured.Unstructured, desiredBootstrapConfig *bootstrapv2.K0sControllerConfig) error {
	// First, so a trigger that stops part way leaves the Machine carrying something to be found
	// by. Everything below is re-runnable, which is what machinesToCompleteTrigger relies on.
	if _, ok := desiredMachine.Annotations[clusterv1.UpdateInProgressAnnotation]; !ok {
		orig := desiredMachine.DeepCopy()
		if desiredMachine.Annotations == nil {
			desiredMachine.Annotations = map[string]string{}
		}
		desiredMachine.Annotations[clusterv1.UpdateInProgressAnnotation] = ""
		if err := c.Patch(ctx, desiredMachine, client.MergeFrom(orig)); err != nil {
			return fmt.Errorf("failed to trigger in-place update for Machine %s by setting the %s annotation: %w",
				klog.KObj(desiredMachine), clusterv1.UpdateInProgressAnnotation, err)
		}
	}

	if _, ok := desiredInfraMachine.GetAnnotations()[clusterv1.UpdateInProgressAnnotation]; !ok {
		origInfra := desiredInfraMachine.DeepCopy()
		infraMachineAnnotations := desiredInfraMachine.GetAnnotations()
		if infraMachineAnnotations == nil {
			infraMachineAnnotations = map[string]string{}
		}
		infraMachineAnnotations[clusterv1.UpdateInProgressAnnotation] = ""
		desiredInfraMachine.SetAnnotations(infraMachineAnnotations)
		if err := c.Patch(ctx, desiredInfraMachine, client.MergeFrom(origInfra)); err != nil {
			return fmt.Errorf("failed to trigger in-place update for InfrastructureMachine %s by setting the %s annotation: %w",
				klog.KObj(desiredInfraMachine), clusterv1.UpdateInProgressAnnotation, err)
		}
	}

	if _, ok := desiredBootstrapConfig.Annotations[clusterv1.UpdateInProgressAnnotation]; !ok {
		origBootstrap := desiredBootstrapConfig.DeepCopy()
		if desiredBootstrapConfig.Annotations == nil {
			desiredBootstrapConfig.Annotations = map[string]string{}
		}
		desiredBootstrapConfig.Annotations[clusterv1.UpdateInProgressAnnotation] = ""
		if err := c.Patch(ctx, desiredBootstrapConfig, client.MergeFrom(origBootstrap)); err != nil {
			return fmt.Errorf("failed to trigger in-place update for BootstrapConfig %s by setting the %s annotation: %w",
				klog.KObj(desiredBootstrapConfig), clusterv1.UpdateInProgressAnnotation, err)
		}
	}

	// Last, since the machine controller starts the update the moment it sees the hook, and by
	// then the two objects above have to be marked. The version rides along in the same patch.
	if !hasPendingHook(desiredMachine, updateMachineHook()) {
		orig := desiredMachine.DeepCopy()
		desiredMachine.Spec.Version = desiredVersion
		markHookPending(desiredMachine, updateMachineHook())
		if err := c.Patch(ctx, desiredMachine, client.MergeFrom(orig)); err != nil {
			return fmt.Errorf("failed to trigger in-place update for Machine %s by setting the %s annotation: %w",
				klog.KObj(desiredMachine), runtimev1.PendingHooksAnnotation, err)
		}
	}

	return nil
}

// machinesToCompleteTrigger finds Machines whose trigger stopped between the latch and the hook.
// Completion clears the latch before the hook, so this cannot match a Machine that is finishing.
func machinesToCompleteTrigger(scope *controlplane) collections.Machines {
	return scope.activeMachines.Filter(func(m *clusterv1.Machine) bool {
		_, latched := m.Annotations[clusterv1.UpdateInProgressAnnotation]

		return latched && !hasPendingHook(m, updateMachineHook())
	})
}

// completeInterruptedTriggers finishes any trigger that did not get as far as the hook, before a
// new machine is picked. Without it such a Machine waits on a hook that was never marked pending.
func (c *K0sController) completeInterruptedTriggers(ctx context.Context, scope *controlplane, logger logr.Logger) (bool, error) {
	if !featuregate.IsEnabled(featuregate.InPlaceUpdates) {
		return false, nil
	}

	interrupted := machinesToCompleteTrigger(scope)
	if interrupted.Len() == 0 {
		return false, nil
	}

	deployed, err := isK0smotronExtensionForInplaceUpdateDeployed(ctx, c.Client)
	if err != nil {
		return false, fmt.Errorf("error checking if k0smotron extension for in-place updates is deployed: %w", err)
	}
	if !deployed {
		return false, nil
	}

	for _, machine := range interrupted.SortedByCreationTimestamp() {
		infraMachine, ok := scope.infraMachines[machine.Name]
		if !ok {
			return false, fmt.Errorf("infrastructure machine not found for machine %s", machine.Name)
		}
		controllerConfig, ok := scope.controllerConfigs[machine.Name]
		if !ok {
			return false, fmt.Errorf("controller config not found for machine %s", machine.Name)
		}

		logger.Info("Completing an in-place update trigger that did not finish", "machine", machine.Name)
		if err := triggerCAPIInplaceVersionUpdate(ctx, c.Client, scope.kcp.Spec.Version, machine, infraMachine, controllerConfig); err != nil {
			return false, fmt.Errorf("error completing in-place update trigger for machine %s: %w", machine.Name, err)
		}
	}

	return true, nil
}
