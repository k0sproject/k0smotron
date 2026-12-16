//go:build extension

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

package inplaceversionupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/k0sproject/k0smotron/v2/internal/autopilot"
	"github.com/k0sproject/k0smotron/v2/internal/controller/util"
	"github.com/k0sproject/version"
	"gomodules.xyz/jsonpatch/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"

	bootstrapv1 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	"sigs.k8s.io/cluster-api/controllers/external"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// Handler implements the runtime hooks that perform in-place version updates.
type Handler struct {
	client ctrlclient.Client
}

// NewHandler returns a Handler that uses the given client.
func NewHandler(client ctrlclient.Client) *Handler {
	return &Handler{
		client: client,
	}
}

// DoCanUpdateMachine is the CanUpdateMachine runtime hook.
func DoCanUpdateMachine(ctx context.Context, req *runtimehooksv1.CanUpdateMachineRequest, resp *runtimehooksv1.CanUpdateMachineResponse) {
	log := ctrl.LoggerFrom(ctx).WithValues("Machine", klog.KObj(&req.Desired.Machine))
	log.Info("CanUpdateMachine for version update handler is called")

	currentMachine := req.Current.Machine.DeepCopy()
	desiredMachine := req.Desired.Machine.DeepCopy()

	if currentMachine.Spec.Version != desiredMachine.Spec.Version {
		currentMachine.Spec.Version = desiredMachine.Spec.Version
	}

	if err := computeCanUpdateMachineResponse(req, resp, currentMachine); err != nil {
		log.Error(err, "Failed to compute CanUpdateMachineResponse")
		resp.Message = err.Error()
		resp.Status = runtimehooksv1.ResponseStatusFailure
		return
	}

	log.Info("CanUpdateMachine completed successfully", "response", resp)
	resp.Status = runtimehooksv1.ResponseStatusSuccess
}

// DoCanUpdateMachineSet is the CanUpdateMachineSet runtime hook.
func DoCanUpdateMachineSet(ctx context.Context, req *runtimehooksv1.CanUpdateMachineSetRequest, resp *runtimehooksv1.CanUpdateMachineSetResponse) {
	log := ctrl.LoggerFrom(ctx).WithValues("MachineSet", klog.KObj(&req.Desired.MachineSet))
	log.Info("CanUpdateMachineSet for version update handler is called")

	currentMachineSet := req.Current.MachineSet.DeepCopy()
	desiredMachineSet := req.Desired.MachineSet.DeepCopy()

	if currentMachineSet.Spec.Template.Spec.Version != desiredMachineSet.Spec.Template.Spec.Version {
		currentMachineSet.Spec.Template.Spec.Version = desiredMachineSet.Spec.Template.Spec.Version
	}

	if err := computeCanUpdateMachineSetResponse(req, resp, currentMachineSet); err != nil {
		log.Error(err, "Failed to compute CanUpdateMachineSetResponse")
		resp.Message = err.Error()
		resp.Status = runtimehooksv1.ResponseStatusFailure
		return
	}

	log.Info("CanUpdateMachineSet completed successfully", "response", resp)
	resp.Status = runtimehooksv1.ResponseStatusSuccess
}

// DoUpdateMachine is the UpdateMachine runtime hook.
func (ipuv *Handler) DoUpdateMachine(ctx context.Context, req *runtimehooksv1.UpdateMachineRequest, resp *runtimehooksv1.UpdateMachineResponse) {
	log := ctrl.LoggerFrom(ctx).WithValues("Machine", klog.KObj(&req.Desired.Machine))
	log.Info("UpdateMachine for version update handler is called")

	desiredMachine := req.Desired.Machine.DeepCopy()

	cluster := &clusterv1.Cluster{}
	if err := ipuv.client.Get(ctx, ctrlclient.ObjectKey{
		Name:      desiredMachine.Spec.ClusterName,
		Namespace: desiredMachine.Namespace,
	}, cluster); err != nil {
		log.Error(err, "Failed to get cluster")
		resp.Message = err.Error()
		resp.Status = runtimehooksv1.ResponseStatusFailure
		return
	}

	// Use clientset to interact with the workload cluster when creating the autopilot plan. This webhook server
	// doesn't run inside a controller-runtime Manager, so it has no clustercache.ClusterCache available; passing nil
	// makes the helper build the rest.Config directly from the workload cluster's kubeconfig secret instead.
	clientset, err := util.GetWorkloadClusterClientset(ctx, ipuv.client, nil, cluster)
	if err != nil {
		log.Error(err, "Failed to get workload cluster client")
		resp.Message = err.Error()
		resp.Status = runtimehooksv1.ResponseStatusFailure
		return
	}

	isControlPlaneMachine := false
	if _, ok := desiredMachine.Labels[clusterv1.MachineControlPlaneLabel]; ok {
		isControlPlaneMachine = true
	}

	// Cluster API runs no control plane check on the in-place path, so we need to ensure the control plane is with the desired version
	// before updating a worker machine.
	if !isControlPlaneMachine {
		isControlPlaneVersionAtLeast, reason, err := ipuv.isControlPlaneVersionAtLeast(ctx, cluster, desiredMachine.Spec.Version)
		if err != nil {
			log.Error(err, "Failed to check the control plane")
			resp.Message = err.Error()
			resp.Status = runtimehooksv1.ResponseStatusFailure
			return
		}
		if !isControlPlaneVersionAtLeast {
			log.Info("Waiting for the control plane before updating the worker", "reason", reason)
			resp.Status = runtimehooksv1.ResponseStatusSuccess
			resp.Message = "Waiting for the control plane: " + reason
			resp.RetryAfterSeconds = 15
			return
		}
	}

	plan, err := autopilot.GetPlan(ctx, clientset)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Creating autopilot plan")

			if err := createAutopilotPlanForMachine(ctx, ipuv.client, clientset, desiredMachine, isControlPlaneMachine); err != nil {
				log.Error(err, "Failed to create autopilot plan")
				resp.Message = err.Error()
				resp.Status = runtimehooksv1.ResponseStatusFailure
				return
			}
			log.Info("Autopilot plan created, waiting for completion")
			resp.Status = runtimehooksv1.ResponseStatusSuccess
			resp.Message = "Extension is updating Machine"
			resp.RetryAfterSeconds = 15
			return
		}

		log.Error(err, "Failed to get existing autopilot plan")
		resp.Message = err.Error()
		resp.Status = runtimehooksv1.ResponseStatusFailure
		return
	}

	isCompleted, err := autopilot.IsPlanCompleted(plan)
	if err != nil {
		if errors.Is(err, autopilot.ErrUnexpectedPlanState) {
			log.Error(err, "Autopilot plan is in an unexpected state. Check workload cluster logs for more details.")
			resp.Message = fmt.Sprintf("Autopilot plan is in an unexpected state. Check workload cluster logs for more details: %v", err)
			resp.Status = runtimehooksv1.ResponseStatusFailure
			return
		}

		log.Error(err, "Failed to check if autopilot plan is completed")
		resp.Message = err.Error()
		resp.Status = runtimehooksv1.ResponseStatusFailure
		return
	}
	if !isCompleted {
		log.Info("Autopilot plan not completed yet, retrying later")
		resp.Status = runtimehooksv1.ResponseStatusSuccess
		resp.Message = "Extension is updating Machine"
		resp.RetryAfterSeconds = 15
		return
	}

	targetsMachine, err := planTargetsMachine(plan, desiredMachine, isControlPlaneMachine)
	if err != nil {
		log.Error(err, "Failed to get autopilot plan target")
		resp.Message = err.Error()
		resp.Status = runtimehooksv1.ResponseStatusFailure
		return
	}

	targetVersion, err := autopilot.GetPlanTargetVersion(plan)
	if err != nil {
		log.Error(err, "Failed to get autopilot plan target version")
		resp.Message = err.Error()
		resp.Status = runtimehooksv1.ResponseStatusFailure
		return
	}

	// Proceed with the removal of the plan and creation of a new one if any of the following conditions is met:
	// - The completed plan does not target the current machine
	// - The target version of the completed plan does not match the desired version of the current machine
	// the plan carries the normalized version
	if !targetsMachine || targetVersion != util.NormalizeK0sVersion(desiredMachine.Spec.Version) {
		err := autopilot.DeletePlan(ctx, clientset)
		if err != nil {
			log.Error(err, "Failed to delete old autopilot plan")
			resp.Message = err.Error()
			resp.Status = runtimehooksv1.ResponseStatusFailure
			return
		}

		log.Info("Creating autopilot plan")

		if err := createAutopilotPlanForMachine(ctx, ipuv.client, clientset, desiredMachine, isControlPlaneMachine); err != nil {
			log.Error(err, "Failed to create autopilot plan")
			resp.Message = err.Error()
			resp.Status = runtimehooksv1.ResponseStatusFailure
			return
		}
		log.Info("Autopilot plan created, waiting for completion")
		resp.Status = runtimehooksv1.ResponseStatusSuccess
		resp.Message = "Extension is updating Machine"
		resp.RetryAfterSeconds = 15
		return

	}

	log.Info("Autopilot plan completed, Machine updated successfully")
	resp.Status = runtimehooksv1.ResponseStatusSuccess
	resp.Message = "Extension completed updating Machine"
	resp.RetryAfterSeconds = 0
}

func computeCanUpdateMachineResponse(req *runtimehooksv1.CanUpdateMachineRequest, resp *runtimehooksv1.CanUpdateMachineResponse, currentMachine *clusterv1.Machine) error {
	marshalledCurrentMachine, err := json.Marshal(req.Current.Machine)
	if err != nil {
		return err
	}

	var machinePatch []byte
	if isMachineBootstrappedWithK0s(currentMachine) {
		// This extension can only update machines bootstrapped with k0s. Otherwise, we
		// emit an empty patch, indicating that this webhook cannot handle the update.
		machinePatch, err = createJSONPatch(marshalledCurrentMachine, currentMachine)
		if err != nil {
			return err
		}
	}
	resp.MachinePatch = runtimehooksv1.Patch{
		PatchType: runtimehooksv1.JSONPatchType,
		Patch:     machinePatch,
	}
	bootstrapConfigPatch, err := computeDownloadURLPatch(req.Current.BootstrapConfig, req.Desired.BootstrapConfig, "spec", "downloadURL")
	if err != nil {
		return fmt.Errorf("failed to compute bootstrap config patch: %w", err)
	}
	// Leave the patch empty when there is nothing to patch: CAPI tries to decode any patch that has a
	// PatchType set, and an empty JSON patch fails to decode.
	if len(bootstrapConfigPatch) > 0 {
		resp.BootstrapConfigPatch = runtimehooksv1.Patch{
			PatchType: runtimehooksv1.JSONPatchType,
			Patch:     bootstrapConfigPatch,
		}
	}
	resp.InfrastructureMachinePatch = runtimehooksv1.Patch{
		PatchType: runtimehooksv1.JSONPatchType,
		Patch:     nil,
	}
	return nil
}

func computeCanUpdateMachineSetResponse(req *runtimehooksv1.CanUpdateMachineSetRequest, resp *runtimehooksv1.CanUpdateMachineSetResponse, currentMachineSet *clusterv1.MachineSet) error {
	marshalledCurrentMachineSet, err := json.Marshal(req.Current.MachineSet)
	if err != nil {
		return err
	}
	machineSetPatch, err := createJSONPatch(marshalledCurrentMachineSet, currentMachineSet)
	if err != nil {
		return err
	}

	resp.MachineSetPatch = runtimehooksv1.Patch{
		PatchType: runtimehooksv1.JSONPatchType,
		Patch:     machineSetPatch,
	}

	bootstrapConfigTemplatePatch, err := computeDownloadURLPatch(req.Current.BootstrapConfigTemplate, req.Desired.BootstrapConfigTemplate, "spec", "template", "spec", "downloadURL")
	if err != nil {
		return fmt.Errorf("failed to compute bootstrap config template patch: %w", err)
	}
	// Leave the patch empty when there is nothing to patch: CAPI tries to decode any patch that has a
	// PatchType set, and an empty JSON patch fails to decode.
	if len(bootstrapConfigTemplatePatch) > 0 {
		resp.BootstrapConfigTemplatePatch = runtimehooksv1.Patch{
			PatchType: runtimehooksv1.JSONPatchType,
			Patch:     bootstrapConfigTemplatePatch,
		}
	}

	return nil
}

func computeDownloadURLPatch(current, desired runtime.RawExtension, fields ...string) ([]byte, error) {
	currentObj, err := rawExtensionToUnstructured(current)
	if err != nil || currentObj == nil {
		return nil, err
	}
	desiredObj, err := rawExtensionToUnstructured(desired)
	if err != nil || desiredObj == nil {
		return nil, err
	}
	if currentObj.GroupVersionKind().Group != bootstrapv1.GroupVersion.Group ||
		desiredObj.GroupVersionKind().Group != bootstrapv1.GroupVersion.Group {
		return nil, nil
	}

	currentURL, _, err := unstructured.NestedString(currentObj.Object, fields...)
	if err != nil {
		return nil, err
	}
	desiredURL, _, err := unstructured.NestedString(desiredObj.Object, fields...)
	if err != nil {
		return nil, err
	}
	if currentURL == desiredURL {
		return nil, nil
	}

	marshalledCurrent, err := json.Marshal(currentObj)
	if err != nil {
		return nil, err
	}
	modified := currentObj.DeepCopy()
	if desiredURL == "" {
		unstructured.RemoveNestedField(modified.Object, fields...)
	} else if err := unstructured.SetNestedField(modified.Object, desiredURL, fields...); err != nil {
		return nil, err
	}
	return createJSONPatch(marshalledCurrent, modified)
}

func rawExtensionToUnstructured(ext runtime.RawExtension) (*unstructured.Unstructured, error) {
	raw := ext.Raw
	if len(raw) == 0 {
		if ext.Object == nil {
			return nil, nil
		}
		var err error
		if raw, err = json.Marshal(ext.Object); err != nil {
			return nil, err
		}
	}
	u := &unstructured.Unstructured{}
	if err := u.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return u, nil
}

// createJSONPatch creates a RFC 6902 JSON patch from the original and the modified object.
func createJSONPatch(marshalledOriginal []byte, modified runtime.Object) ([]byte, error) {
	// TODO: avoid producing patches for status (although they will be ignored by the KCP / MD controllers anyway)
	marshalledModified, err := json.Marshal(modified)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal modified object: %v", err)
	}

	patch, err := jsonpatch.CreatePatch(marshalledOriginal, marshalledModified)
	if err != nil {
		return nil, fmt.Errorf("failed to create patch: %v", err)
	}

	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal patch: %v", err)
	}

	return patchBytes, nil
}

func isMachineBootstrappedWithK0s(machine *clusterv1.Machine) bool {
	if machine.Spec.Bootstrap.ConfigRef.GroupKind().Group == bootstrapv1.GroupVersion.Group {
		if machine.Spec.Bootstrap.ConfigRef.Kind == "K0sControllerConfig" ||
			machine.Spec.Bootstrap.ConfigRef.Kind == "K0sWorkerConfig" {
			return true
		}
	}

	return false
}

// isControlPlaneVersionAtLeast checks whether a control plane is already using the provided version.
func (ipuv *Handler) isControlPlaneVersionAtLeast(ctx context.Context, cluster *clusterv1.Cluster, version string) (bool, string, error) {
	if !cluster.Spec.ControlPlaneRef.IsDefined() {
		return false, "", nil
	}

	controlPlane, err := external.GetObjectFromContractVersionedRef(ctx, ipuv.client, cluster.Spec.ControlPlaneRef, cluster.Namespace)
	if err != nil {
		return false, "", fmt.Errorf("error fetching control plane: %w", err)
	}

	return areControlPlaneReplicasRunningVersion(controlPlane, version)
}

// areControlPlaneReplicasRunningVersion checks if every replica is running the desired version.
func areControlPlaneReplicasRunningVersion(controlPlane *unstructured.Unstructured, machineVersion string) (bool, string, error) {
	statusVersion, _, err := unstructured.NestedString(controlPlane.Object, "status", "version")
	if err != nil {
		return false, "", err
	}
	if statusVersion == "" {
		return false, "control plane has not reported status.version yet", nil
	}
	specVersion, _, err := unstructured.NestedString(controlPlane.Object, "spec", "version")
	if err != nil {
		return false, "", err
	}

	controlPlaneVersion, err := version.NewVersion(util.NormalizeK0sVersion(statusVersion))
	if err != nil {
		return false, "", fmt.Errorf("error parsing control plane status.version: %w", err)
	}
	desiredControlPlaneVersion, err := version.NewVersion(util.NormalizeK0sVersion(specVersion))
	if err != nil {
		return false, "", fmt.Errorf("error parsing control plane spec.version: %w", err)
	}
	desiredVersion, err := version.NewVersion(util.NormalizeK0sVersion(machineVersion))
	if err != nil {
		return false, "", fmt.Errorf("error parsing machine version: %w", err)
	}

	// At least one replica is running a version older than the desired machine version.
	if controlPlaneVersion.LessThan(desiredVersion) {
		return false, fmt.Sprintf("control plane runs %s, older than %s", statusVersion, machineVersion), nil
	}
	// Control plane is in the process of rolling out a new version.
	if !controlPlaneVersion.Equal(desiredControlPlaneVersion) {
		return false, fmt.Sprintf("control plane is rolling out from %s to %s", statusVersion, specVersion), nil
	}

	// Version alone can match while replicas are still updating, deleting or unavailable. Check the replica counts to
	// ensure all replicas are ready, meaning the controlplane is fully updated.
	replicas, _, err := unstructured.NestedInt64(controlPlane.Object, "spec", "replicas")
	if err != nil {
		return false, "", err
	}
	for _, field := range []string{"replicas", "upToDateReplicas", "availableReplicas"} {
		count, _, err := unstructured.NestedInt64(controlPlane.Object, "status", field)
		if err != nil {
			return false, "", err
		}
		if count != replicas {
			return false, fmt.Sprintf("control plane has %d/%d %s", count, replicas, field), nil
		}
	}

	return true, "", nil
}
