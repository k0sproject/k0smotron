/*
Copyright 2024.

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
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/k0sproject/k0smotron/v2/internal/controller/util"
	kutil "github.com/k0sproject/k0smotron/v2/internal/controller/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/collections"
	"sigs.k8s.io/cluster-api/util/conditions"
	clog "sigs.k8s.io/cluster-api/util/log"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/go-logr/logr"
	bootstrapv2 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	"github.com/k0sproject/version"
)

func (c *K0sController) updateStatus(ctx context.Context, controlplane *controlplane) (err error) {
	logger := log.FromContext(ctx)

	defer func() {
		if err != nil {
			if errors.Is(err, kutil.ErrNotReady) {
				logger.Info("Skipping availability computation since the control plane is not ready yet")
				return
			}
		}
		// The availability of a controlplane is computed in the same way regardless of the type of strategy followed for its upgrade.
		c.computeAvailability(ctx, controlplane, logger)
	}()

	controlplane.kcp.Status.Selector = collections.ControlPlaneSelectorForCluster(controlplane.cluster.Name).String()

	// Ahead of computeReplicas, which gives up on an unparseable machine version, so the machines
	// stay reported for the control plane most likely to have something wrong with them.
	setMachinesReadyCondition(ctx, controlplane)

	if controlplane.etcdManaged {
		members := controlplane.activeMachines.Filter(func(m *clusterv1.Machine) bool {
			return m.Spec.ProviderID != "" || !conditions.IsUnknown(m, cpv1beta2.K0sControlPlaneMachineEtcdMemberHealthyCondition)
		})
		healthy, err := conditions.NewAggregateCondition(
			members.UnsortedList(), cpv1beta2.K0sControlPlaneMachineEtcdMemberHealthyCondition,
			conditions.TargetConditionType(cpv1beta2.K0sControlPlaneEtcdClusterHealthyCondition),
			conditions.CustomMergeStrategy{
				MergeStrategy: conditions.DefaultMergeStrategy(
					conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
						cpv1beta2.K0sControlPlaneEtcdClusterNotHealthyReason,
						cpv1beta2.K0sControlPlaneEtcdClusterHealthUnknownReason,
						cpv1beta2.K0sControlPlaneEtcdClusterHealthyReason,
					)),
				),
			},
		)
		switch {
		case members.Len() == 0:
			conditions.Set(controlplane.kcp, metav1.Condition{
				Type:    cpv1beta2.K0sControlPlaneEtcdClusterHealthyCondition,
				Status:  metav1.ConditionUnknown,
				Reason:  cpv1beta2.K0sControlPlaneEtcdClusterHealthUnknownReason,
				Message: "No control plane machine is provisioned yet",
			})
		case err != nil:
			ctrl.LoggerFrom(ctx).Error(err, "Failed to aggregate the machine conditions for the EtcdClusterHealthy condition")
			conditions.Set(controlplane.kcp, metav1.Condition{
				Type:    cpv1beta2.K0sControlPlaneEtcdClusterHealthyCondition,
				Status:  metav1.ConditionUnknown,
				Reason:  cpv1beta2.K0sControlPlaneEtcdClusterInspectionFailedReason,
				Message: "Please check controller logs for errors",
			})
		default:
			conditions.Set(controlplane.kcp, *healthy)
		}
	} else {
		conditions.Delete(controlplane.kcp, cpv1beta2.K0sControlPlaneEtcdClusterHealthyCondition)
	}

	// Ahead of computeReplicas, which gives up on an unparseable machine version, so remediation
	// stays reported for the cluster most likely to be undergoing it.
	setRemediatingCondition(ctx, controlplane)

	setLastRemediation(controlplane)

	// Ahead of computeReplicas, which gives up on an unparseable machine version, so the machines
	// stay reported for the control plane most likely to be mid rollout.
	setMachinesUpToDateCondition(ctx, controlplane)

	var allReplicas []*clusterv1.Machine
	allReplicas = append(allReplicas, controlplane.activeMachines.UnsortedList()...)
	allReplicas = append(allReplicas, controlplane.deletedMachines.UnsortedList()...)

	setReplicas(controlplane.kcp, allReplicas)
	setVersions(controlplane.kcp, allReplicas)
	setExternalManaged(controlplane.kcp)

	setScalingConditions(controlplane)
	setRollingOutCondition(controlplane)
	setDeletingCondition(controlplane.kcp, controlplane.deletingReason, controlplane.deletingMessage)

	return nil
}

func setDeletingCondition(kcp *cpv1beta2.K0sControlPlane, reason, message string) {
	if kcp.DeletionTimestamp.IsZero() {
		conditions.Set(kcp, metav1.Condition{
			Type:   cpv1beta2.K0sControlPlaneDeletingCondition,
			Status: metav1.ConditionFalse,
			Reason: cpv1beta2.K0sControlPlaneNotDeletingReason,
		})
		return
	}

	conditions.Set(kcp, metav1.Condition{
		Type:    cpv1beta2.K0sControlPlaneDeletingCondition,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
}

// setMachinesReadyCondition aggregates the machines' own Ready conditions, which is what carries
// the reason a control plane is not ready down to the machine it is wrong on.
func setMachinesReadyCondition(ctx context.Context, controlplane *controlplane) {
	// Deleting machines are included, matching the replica counters, since a machine on its way
	// out is still one the control plane is answering for.
	var all []*clusterv1.Machine
	all = append(all, controlplane.activeMachines.UnsortedList()...)
	all = append(all, controlplane.deletedMachines.UnsortedList()...)

	if len(all) == 0 {
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:   string(cpv1beta2.K0sControlPlaneMachinesReadyCondition),
			Status: metav1.ConditionTrue,
			Reason: cpv1beta2.K0sControlPlaneMachinesReadyNoReplicasReason,
		})

		return
	}

	readyCondition, err := conditions.NewAggregateCondition(
		all, clusterv1.MachineReadyCondition,
		conditions.TargetConditionType(cpv1beta2.K0sControlPlaneMachinesReadyCondition),
		// The merge reasons default to generic ones like IssuesReported, so they are overridden
		// with the ready wording a reader of this condition expects.
		conditions.CustomMergeStrategy{
			MergeStrategy: conditions.DefaultMergeStrategy(
				conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
					cpv1beta2.K0sControlPlaneMachinesNotReadyReason,
					cpv1beta2.K0sControlPlaneMachinesReadyUnknownReason,
					cpv1beta2.K0sControlPlaneMachinesReadyReason,
				)),
			),
		},
	)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to aggregate the machine conditions for the MachinesReady condition")
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:    string(cpv1beta2.K0sControlPlaneMachinesReadyCondition),
			Status:  metav1.ConditionUnknown,
			Reason:  cpv1beta2.K0sControlPlaneMachinesReadyInternalErrorReason,
			Message: "Please check controller logs for errors",
		})

		return
	}

	conditions.Set(controlplane.kcp, *readyCondition)
}

// machineUpToDateGracePeriod is how long a machine is allowed to say nothing about being up to
// date before its silence is reported. Matches upstream, which uses it for the same reason.
const machineUpToDateGracePeriod = 10 * time.Second

// setMachinesUpToDateCondition aggregates the machines' own UpToDate conditions, which is what
// carries the reason a rollout is outstanding down to the machine it is outstanding on.
func setMachinesUpToDateCondition(ctx context.Context, controlplane *controlplane) {
	// Deleting machines are included, matching the replica counters, since a machine on its way
	// out is still one the control plane is answering for.
	var all []*clusterv1.Machine
	all = append(all, controlplane.activeMachines.UnsortedList()...)
	all = append(all, controlplane.deletedMachines.UnsortedList()...)

	// A machine takes a moment to get its first UpToDate condition, and counting that silence as
	// unknown would flip this condition on every scale up.
	reportable := []*clusterv1.Machine{}
	for _, m := range all {
		if conditions.Has(m, clusterv1.MachineUpToDateCondition) || time.Since(m.CreationTimestamp.Time) > machineUpToDateGracePeriod {
			reportable = append(reportable, m)
		}
	}

	if len(reportable) == 0 {
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:   string(cpv1beta2.K0sControlPlaneMachinesUpToDateCondition),
			Status: metav1.ConditionTrue,
			Reason: cpv1beta2.K0sControlPlaneMachinesUpToDateNoReplicasReason,
		})

		return
	}

	upToDateCondition, err := conditions.NewAggregateCondition(
		reportable, clusterv1.MachineUpToDateCondition,
		conditions.TargetConditionType(cpv1beta2.K0sControlPlaneMachinesUpToDateCondition),
		// The merge reasons default to generic ones like IssuesReported, so they are overridden
		// with the up to date wording a reader of this condition expects.
		conditions.CustomMergeStrategy{
			MergeStrategy: conditions.DefaultMergeStrategy(
				conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
					cpv1beta2.K0sControlPlaneMachinesNotUpToDateReason,
					cpv1beta2.K0sControlPlaneMachinesUpToDateUnknownReason,
					cpv1beta2.K0sControlPlaneMachinesUpToDateReason,
				)),
			),
		},
	)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to aggregate the machine conditions for the MachinesUpToDate condition")
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:    string(cpv1beta2.K0sControlPlaneMachinesUpToDateCondition),
			Status:  metav1.ConditionUnknown,
			Reason:  cpv1beta2.K0sControlPlaneMachinesUpToDateInternalErrorReason,
			Message: "Please check controller logs for errors",
		})

		return
	}

	conditions.Set(controlplane.kcp, *upToDateCondition)
}

// setRemediatingCondition reports the machines the control plane is replacing, and when it is
// replacing none, names the unhealthy machines it is leaving alone.
func setRemediatingCondition(ctx context.Context, controlplane *controlplane) {
	// Deleting machines count, since a machine stays under remediation from the moment it is
	// marked until it is gone, and deleting it is how the control plane remediates.
	var all []*clusterv1.Machine
	all = append(all, controlplane.activeMachines.UnsortedList()...)
	all = append(all, controlplane.deletedMachines.UnsortedList()...)
	machines := collections.FromMachines(all...)

	toBeRemediated := machines.Filter(collections.IsUnhealthyAndOwnerRemediated)
	if toBeRemediated.Len() == 0 {
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:    string(cpv1beta2.K0sControlPlaneRemediatingCondition),
			Status:  metav1.ConditionFalse,
			Reason:  cpv1beta2.K0sControlPlaneNotRemediatingReason,
			Message: unremediatedMachinesMessage(machines.Filter(collections.IsUnhealthy)),
		})

		return
	}

	// The per machine condition carries why each remediation is where it is, including the
	// preflight refusals, so aggregating it is what makes those visible on the control plane.
	aggregated, err := conditions.NewAggregateCondition(
		toBeRemediated.UnsortedList(), clusterv1.MachineOwnerRemediatedCondition,
		conditions.TargetConditionType(cpv1beta2.K0sControlPlaneRemediatingCondition),
	)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to aggregate the machine conditions for the Remediating condition")
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:    string(cpv1beta2.K0sControlPlaneRemediatingCondition),
			Status:  metav1.ConditionUnknown,
			Reason:  cpv1beta2.K0sControlPlaneRemediatingInternalErrorReason,
			Message: "Please check controller logs for errors",
		})

		return
	}

	conditions.Set(controlplane.kcp, metav1.Condition{
		Type:    aggregated.Type,
		Status:  metav1.ConditionTrue,
		Reason:  cpv1beta2.K0sControlPlaneRemediatingReason,
		Message: aggregated.Message,
	})
}

// unremediatedMachinesMessage names the machines known to be unhealthy that the control plane is
// not replacing, since a bare Remediating=False reads as nothing being wrong with any of them.
func unremediatedMachinesMessage(machines collections.Machines) string {
	names := machines.Names()
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)

	subject, verb := "Machine", "is"
	if len(names) > 1 {
		subject, verb = "Machines", "are"
	}

	return fmt.Sprintf("%s %s %s not healthy and not being remediated by the K0sControlPlane",
		subject, clog.ListToString(names, func(s string) string { return s }, 3), verb)
}

// setLastRemediation reports the most recent remediation, taken from the in progress marker while
// one is set and otherwise from the newest machine recording what it replaced.
func setLastRemediation(controlplane *controlplane) {
	last, ok := remediationDataFrom(controlplane.kcp.Annotations, cpv1beta2.RemediationInProgressAnnotation)
	if !ok {
		// Deleting machines count, since the replacement carries the annotation from the moment it
		// is created and the machine it replaced may still be going away.
		var all []*clusterv1.Machine
		all = append(all, controlplane.activeMachines.UnsortedList()...)
		all = append(all, controlplane.deletedMachines.UnsortedList()...)

		// Named order, because the annotation records whole seconds and two machines remediated
		// inside one second would otherwise report whichever the map yielded first.
		sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })

		for _, machine := range all {
			data, found := remediationDataFrom(machine.Annotations, cpv1beta2.RemediationForAnnotation)
			if found && (!ok || last.Timestamp.Before(&data.Timestamp)) {
				last, ok = data, true
			}
		}
	}

	if !ok {
		return
	}

	controlplane.kcp.Status.LastRemediation = cpv1beta2.LastRemediationStatus{
		Machine:    last.Machine,
		Time:       last.Timestamp,
		RetryCount: new(int32(last.RetryCount)),
	}
}

// setExternalManaged marks the controlplane as externally managed when its spec does NOT have
// workers enabled. Otherwise CAPI assumes it'll find node objects for the machines.
func setExternalManaged(kcp *cpv1beta2.K0sControlPlane) {
	if !kcp.WorkerEnabled() {
		kcp.Status.ExternalManagedControlPlane = new(true)
	}
}

func setVersions(kcp *cpv1beta2.K0sControlPlane, machines []*clusterv1.Machine) {
	var allVersionsInCluster []string
	for _, machine := range machines {
		if machine.Spec.Version != "" {
			allVersionsInCluster = append(allVersionsInCluster, machine.Spec.Version)
		}
	}

	kcp.Status.Versions = aggregatedVersions(allVersionsInCluster)

	if len(kcp.Status.Versions) == 0 {
		return
	}
	// Per contract, the first element in the Versions slice represents the lowest version.
	lowest := kcp.Status.Versions[0].Version
	kcp.Status.Version = lowest

	// If kcp has suffix but machines don't, we need to add it to the lowest version
	// Otherwise CAPI topology will not be able to match the versions and might try to recreate the machines
	// or restrict the upgrade path
	if suffix := getVersionSuffix(kcp.Spec.Version); suffix != "" && !strings.Contains(lowest, "+") {
		kcp.Status.Version = lowest + "+" + suffix
	}
}

// versionsFromMachines groups the machines by version, lowest version first.
// Versions that cannot be parsed sort after the valid ones, alphabetically.
func aggregatedVersions(allVersionsInCluster []string) []clusterv1.StatusVersion {
	count := map[string]int32{}
	for _, v := range allVersionsInCluster {
		if v == "" {
			continue
		}
		count[v]++
	}

	type entry struct {
		status clusterv1.StatusVersion
		parsed *version.Version
	}
	entries := make([]entry, 0, len(count))
	for v, n := range count {
		parsed, _ := version.NewVersion(v) // nil when unparseable
		entries = append(entries, entry{clusterv1.StatusVersion{Version: v, Replicas: n}, parsed})
	}

	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		switch {
		case a.parsed != nil && b.parsed != nil:
			if c := a.parsed.Compare(b.parsed); c != 0 {
				return c < 0
			}
		case a.parsed != nil || b.parsed != nil:
			return a.parsed != nil
		}
		return a.status.Version < b.status.Version
	})

	versions := make([]clusterv1.StatusVersion, len(entries))
	for i, e := range entries {
		versions[i] = e.status
	}

	return versions
}

func setReplicas(kcp *cpv1beta2.K0sControlPlane, machines []*clusterv1.Machine) {
	var readyReplicas, availableReplicas, upToDateReplicas int32
	for _, machine := range machines {
		if conditions.IsTrue(machine, clusterv1.MachineReadyCondition) {
			readyReplicas++
		}
		if conditions.IsTrue(machine, clusterv1.MachineAvailableCondition) {
			availableReplicas++
		}
		if conditions.IsTrue(machine, clusterv1.MachineUpToDateCondition) {
			upToDateReplicas++
		}
	}

	kcp.Status.Replicas = new(int32(len(machines)))
	kcp.Status.ReadyReplicas = new(int32(readyReplicas))
	kcp.Status.UpToDateReplicas = new(int32(upToDateReplicas))
	kcp.Status.AvailableReplicas = new(int32(availableReplicas))
}

// setRollingOutCondition reports whether a machine still has to be replaced or
// updated, which is the progress the scaling conditions must not carry.
func setRollingOutCondition(controlplane *controlplane) {
	rollingOutReplicas := controlplane.notUpToDateMachines.Len()

	if rollingOutReplicas == 0 {
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:   string(cpv1beta2.K0sControlPlaneRollingOutCondition),
			Status: metav1.ConditionFalse,
			Reason: cpv1beta2.K0sControlPlaneNotRollingOutReason,
		})

		return
	}

	conditions.Set(controlplane.kcp, metav1.Condition{
		Type:    string(cpv1beta2.K0sControlPlaneRollingOutCondition),
		Status:  metav1.ConditionTrue,
		Reason:  cpv1beta2.K0sControlPlaneRollingOutReason,
		Message: fmt.Sprintf("Rolling out %d not up-to-date replicas", rollingOutReplicas),
	})
}

func setScalingConditions(controlplane *controlplane) {
	// Scaling is about how many machines exist, not how many are up to date. Deleting
	// machines count too, so a scale down stays true until they are gone.
	replicas := controlplane.activeMachines.Len() + controlplane.deletedMachines.Len()

	var blocked string
	if len(controlplane.preflightBlockers) > 0 {
		blocked = "\nBlocked because:\n" + strings.Join(controlplane.preflightBlockers, "\n")
	}

	if replicas < int(controlplane.kcp.Spec.Replicas) {
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:   string(cpv1beta2.K0sControlPlaneScalingUpCondition),
			Status: metav1.ConditionTrue,
			Reason: cpv1beta2.K0sControlPlaneScalingUpReason,
			Message: fmt.Sprintf("Control plane is scaling up: %d/%d",
				replicas, controlplane.kcp.Spec.Replicas) + blocked,
		})
	} else {
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:   string(cpv1beta2.K0sControlPlaneScalingUpCondition),
			Status: metav1.ConditionFalse,
			Reason: cpv1beta2.K0sControlPlaneNotScalingUpReason,
		})
	}

	if replicas > int(controlplane.kcp.Spec.Replicas) {
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:   string(cpv1beta2.K0sControlPlaneScalingDownCondition),
			Status: metav1.ConditionTrue,
			Reason: cpv1beta2.K0sControlPlaneScalingDownReason,
			Message: fmt.Sprintf("Control plane is scaling down: %d/%d",
				replicas, controlplane.kcp.Spec.Replicas) + blocked,
		})
	} else {
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:   string(cpv1beta2.K0sControlPlaneScalingDownCondition),
			Status: metav1.ConditionFalse,
			Reason: cpv1beta2.K0sControlPlaneNotScalingDownReason,
		})
	}
}

// versionMatches checks if the machine version matches the kcp version taking the possibly missing suffix into account
func versionMatches(currentVersion, desiredVersion string) bool {

	if currentVersion == "" {
		return false
	}

	if currentVersion == desiredVersion {
		return true
	}

	// If either of the versions is missing the suffix, we need to add it
	// But take the suffix from kcp version if present
	kcpSuffix := getVersionSuffix(desiredVersion)
	if kcpSuffix == "" {
		kcpSuffix = "k0s.0"
		desiredVersion = desiredVersion + "+" + kcpSuffix
	}
	if machineSuffix := getVersionSuffix(currentVersion); machineSuffix == "" {
		currentVersion = currentVersion + "+" + kcpSuffix
	}

	// Compare the versions
	vMachine := version.MustParse(currentVersion)
	vKCP := version.MustParse(desiredVersion)

	return vKCP.Equal(vMachine)
}

func downloadURLMatches(bootstrapConfig *bootstrapv2.K0sControllerConfig, desiredURL string) bool {
	if bootstrapConfig == nil {
		return false
	}
	if desiredURL == "" {
		desiredURL = util.DefaultK0sDownloadURL
	}
	currentURL := bootstrapConfig.Spec.DownloadURL
	if currentURL == "" {
		currentURL = util.DefaultK0sDownloadURL
	}
	return currentURL == desiredURL
}

// initialized reports whether the control plane has ever been reachable. Takes the
// latch itself, since the two flavours carry it on different status structs.
func initialized(latch *bool) bool {
	return ptr.Deref(latch, false)
}

// How much failure the cache has to have seen before its word is taken for it. The
// count means probes once connected and connect attempts before that.
const (
	clusterCacheFailureThreshold      = 5
	clusterCacheConnectionGracePeriod = 75 * time.Second
)

// clusterCacheConnectionDown reports whether the cache considers its own connection
// down rather than merely not established yet.
func (c *K0sController) clusterCacheConnectionDown(ctx context.Context, controlplane *controlplane) bool {
	if c.ClusterCache == nil {
		// No second opinion to be had, so the failure that just happened is all the
		// evidence there is.
		return true
	}

	state := c.ClusterCache.GetHealthCheckingState(ctx, client.ObjectKeyFromObject(controlplane.cluster))

	// The cache has given up on its own, which is as definitive as it gets. Waiting the
	// grace period out from a stale success only adds to a verdict already reached.
	if state.ConsecutiveFailures >= clusterCacheFailureThreshold {
		return true
	}

	// A cluster the cache never reached has no probe to go by, and the zero value that
	// comes back means unknown rather than healthy.
	if state.LastProbeSuccessTime.IsZero() {
		return false
	}

	return time.Since(state.LastProbeSuccessTime) > clusterCacheConnectionGracePeriod
}

// availabilityFailureThreshold is how many failed reads have to be seen by this process
// before an outage is reported, whatever the persisted anchor says about the time.
const availabilityFailureThreshold = 2

// availabilityGracePeriod is how long reads have to keep failing before an outage
// is reported. A duration, since this reconcile does not own how often it runs.
const availabilityGracePeriod = 2 * time.Minute

// availabilityCondition decides what the Available condition should say, given what it
// already says. failingSince is when reads started failing and cause names the failure.
func availabilityCondition(existing *metav1.Condition, now, failingSince time.Time, gracePeriod time.Duration, failures int, cause string) metav1.Condition {
	down := metav1.Condition{
		Type:   string(cpv1beta2.ControlPlaneAvailableCondition),
		Status: metav1.ConditionFalse,
		Reason: cpv1beta2.ControlPlaneNotAvailableReason,
		// Written once, on the way in. Refreshing it would rewrite status on every
		// retry whenever the error names a rotating endpoint.
		Message: fmt.Sprintf("the workload cluster API could not be read: %s", cause),
	}

	// Already reported, so a read that is still failing changes nothing. Going back to
	// Unknown would flap, and rewriting the message would churn.
	if existing != nil && existing.Status == metav1.ConditionFalse {
		down.Message = existing.Message

		return down
	}

	// The anchor says how long, and the count says that this process watched it
	// happen. Age alone cannot tell a continued outage from a look that was missed.
	if failures >= availabilityFailureThreshold && !now.Before(failingSince.Add(gracePeriod)) {
		return down
	}

	return metav1.Condition{
		Type:   string(cpv1beta2.ControlPlaneAvailableCondition),
		Status: metav1.ConditionUnknown,
		// One reason for both failure paths. A reason that alternates with the cache
		// connecting and disconnecting would patch status on every retry.
		Reason: cpv1beta2.ControlPlaneConnectionDownReason,
		Message: fmt.Sprintf("the workload cluster API has not been readable since %s",
			failingSince.UTC().Format(time.RFC3339)),
	}
}

// availabilityReporter is what both control plane flavours have in common, so the
// grace period is applied the same way to each.
type availabilityReporter interface {
	client.Object
	conditions.Getter
	conditions.Setter
}

// setUnavailableAfterGracePeriod records that the API could not be read. Without it
// a control plane that goes away keeps reporting the last good state.
func setUnavailableAfterGracePeriod(failures *sync.Map, cp availabilityReporter, cause string) {
	key := availabilityKey(cp)
	existing := conditions.Get(cp, string(cpv1beta2.ControlPlaneAvailableCondition))
	created := cp.GetCreationTimestamp().Time
	now := time.Now()

	// Held in memory rather than read back, so a cached read that has not caught up
	// with the last patch cannot move the anchor forward and restart the window.
	state := availabilityFailures{since: now, seen: 1}

	switch previous, ok := failures.Load(key); {
	case ok:
		state = availabilityFailures{since: previous.(availabilityFailures).since, seen: previous.(availabilityFailures).seen + 1}
	case existing != nil && existing.Status == metav1.ConditionUnknown &&
		existing.Reason == cpv1beta2.ControlPlaneConnectionDownReason &&
		existing.LastTransitionTime.Time.After(created):
		// First failure here, so carry on from the window that was persisted. Only an
		// outage of its own is one, and an anchor older than the object is not evidence.
		state.since = existing.LastTransitionTime.Time
	}

	failures.Store(key, state)

	conditions.Set(cp, availabilityCondition(existing, now, state.since, availabilityGracePeriod, state.seen, cause))
}

// availabilityFailures is what one control plane's failing reads look like so far.
type availabilityFailures struct {
	since time.Time
	seen  int
}

// availabilityKey identifies one control plane across its whole life. The UID keeps a
// recreated one from inheriting the count its dead predecessor left behind.
func availabilityKey(cp client.Object) types.UID {
	return cp.GetUID()
}

// clearAvailabilityFailures forgets the failures counted so far, so a control plane
// has to be watched failing again rather than inheriting an old outage.
func clearAvailabilityFailures(failures *sync.Map, cp client.Object) {
	failures.Delete(availabilityKey(cp))
}

func (c *K0sController) computeAvailability(ctx context.Context, controlplane *controlplane, logger logr.Logger) {
	logger.Info("Computed status", "status", controlplane.kcp.Status)

	// Assumed unavailable while nothing has reached this control plane yet, so the
	// condition says so rather than leaving CAPI to infer it from the contract field.
	everReached := initialized(controlplane.kcp.Status.Initialization.ControlPlaneInitialized)
	if !everReached {
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:   string(cpv1beta2.ControlPlaneAvailableCondition),
			Status: metav1.ConditionUnknown,
			Reason: cpv1beta2.ControlPlaneAvailableUnknownReason,
			// Written before the read below, which is the only thing that can say
			// otherwise and is also what latches initialization.
			Message: "the workload cluster API has not been reached yet",
		})
	}

	// Check if the control plane is ready by connecting to the API server
	// and checking if the control plane is initialized
	logger.Info("Pinging the workload cluster API")
	// Get the CAPI cluster accessor
	client, err := kutil.GetControllerRuntimeClient(ctx, c.Client, c.ClusterCache, controlplane.kcp, client.ObjectKeyFromObject(controlplane.cluster))
	if err != nil {
		logger.Info("Failed to get cluster client", "error", err)

		if !everReached {
			return
		}

		// A cache that is not connected yet is also normal for a while after this
		// controller starts, and it is the one failure the cache can speak to.
		if errors.Is(err, kutil.ErrClusterCacheNotConnected) && !c.clusterCacheConnectionDown(ctx, controlplane) {
			// The last known state is kept here, and a cluster that never connects
			// produces no cache event either, so ask for another look.
			controlplane.availabilityUndecided = true

			return
		}

		setUnavailableAfterGracePeriod(&c.availabilityFailures, controlplane.kcp, err.Error())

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
		logger.Info("Failed to ping the workload cluster API", "error", err)

		if !everReached {
			return
		}

		// The cache probe only asks for the API root, which a server with
		// broken storage still answers, so this read decides on its own.
		setUnavailableAfterGracePeriod(&c.availabilityFailures, controlplane.kcp, err.Error())

		return
	}
	logger.Info("Successfully pinged the workload cluster API")

	clearAvailabilityFailures(&c.availabilityFailures, controlplane.kcp)

	// Set the conditions
	conditions.Set(controlplane.kcp, metav1.Condition{
		Type:   string(cpv1beta2.ControlPlaneAvailableCondition),
		Status: metav1.ConditionTrue,
		Reason: cpv1beta2.ControlPlaneAvailableReason,
	})
	controlplane.kcp.Status.Initialization.ControlPlaneInitialized = new(true)

	// Set the k0s cluster ID annotation
	annotations.AddAnnotations(controlplane.cluster, map[string]string{
		cpv1beta2.K0sClusterIDAnnotation: fmt.Sprintf("kube-system:%s", ns.GetUID()),
	})
}

const (
	// availabilityRetryInterval is how soon an unsettled control plane is looked at
	// again.
	availabilityRetryInterval = 20 * time.Second
	// availabilityPollInterval is how often a healthy looking control plane is read
	// again, since the cluster cache watches an endpoint this may not read through.
	availabilityPollInterval = time.Minute
)

// requeueResult decides the result to hand back. An error goes back on its own,
// since controller-runtime ignores a result given alongside one and says so loudly.
func requeueResult(err error, res ctrl.Result, controlplane *controlplane) ctrl.Result {
	if err != nil {
		return ctrl.Result{}
	}

	// The scale and in place logic ask for their own shorter intervals, so nothing
	// below has to reason about replicas.
	if !res.IsZero() {
		return res
	}

	return ctrl.Result{RequeueAfter: availabilityRequeueAfter(controlplane)}
}

// availabilityRequeueAfter reports how long to wait before looking again, or zero to wait
// for an event. Availability is only observed here, so even a settled control plane polls.
func availabilityRequeueAfter(controlplane *controlplane) time.Duration {
	kcp := controlplane.kcp

	// A deleting control plane drives its own requeue, and its status fields were
	// deliberately left alone.
	if !kcp.DeletionTimestamp.IsZero() {
		return 0
	}

	if controlplane.availabilityUndecided {
		return availabilityRetryInterval
	}

	if !conditions.IsTrue(kcp, string(cpv1beta2.ControlPlaneAvailableCondition)) {
		return availabilityRetryInterval
	}

	return availabilityPollInterval
}

func getVersionSuffix(version string) string {
	if strings.Contains(version, "+") {
		return strings.Split(version, "+")[1]
	}
	return ""
}
