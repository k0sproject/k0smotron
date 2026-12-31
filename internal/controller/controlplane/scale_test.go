//go:build !envtest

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
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	"github.com/k0sproject/k0smotron/v2/internal/featuregate"
	"github.com/stretchr/testify/require"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/collections"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func failureDomainMachine(name, domain string) *clusterv1.Machine {
	return &clusterv1.Machine{
		Name: name, Namespace: "default",
		Spec: clusterv1.MachineSpec{FailureDomain: domain},
	}
}

// TestNextFailureDomain covers where a new control plane machine is placed. The
// signal that matters is how the up to date machines are spread.
func TestNextFailureDomain(t *testing.T) {
	clusterWithDomains := func(names ...string) *clusterv1.Cluster {
		cluster := &clusterv1.Cluster{Name: "c", Namespace: "default"}
		for _, name := range names {
			cluster.Status.FailureDomains = append(cluster.Status.FailureDomains,
				clusterv1.FailureDomain{Name: name, ControlPlane: new(true)})
		}

		return cluster
	}

	t.Run("an empty control plane can go anywhere", func(t *testing.T) {
		scope := &controlplane{
			cluster:          clusterWithDomains("fd-a"),
			activeMachines:   collections.Machines{},
			deletedMachines:  collections.Machines{},
			upToDateMachines: collections.Machines{},
		}

		require.Equal(t, "fd-a", nextFailureDomain(context.Background(), scope))
	})

	t.Run("no failure domains means no choice to make", func(t *testing.T) {
		scope := &controlplane{
			cluster:          &clusterv1.Cluster{},
			activeMachines:   collections.Machines{},
			deletedMachines:  collections.Machines{},
			upToDateMachines: collections.Machines{},
		}

		require.Empty(t, nextFailureDomain(context.Background(), scope))
	})

	// A domain holding only a machine on its way out has no up to date machine, so
	// it is where the replacement belongs.
	t.Run("a domain losing its machine is preferred over one already up to date", func(t *testing.T) {
		upToDate := failureDomainMachine("cp-a", "fd-a")
		goingAway := failureDomainMachine("cp-b", "fd-b")

		scope := &controlplane{
			cluster:          clusterWithDomains("fd-a", "fd-b"),
			activeMachines:   collections.FromMachines(upToDate),
			deletedMachines:  collections.FromMachines(goingAway),
			upToDateMachines: collections.FromMachines(upToDate),
		}

		require.Equal(t, "fd-b", nextFailureDomain(context.Background(), scope),
			"counting deleting machines as the priority signal would pick fd-a here")
	})

	// This one pins the machine total rather than the spread, since a domain is
	// still occupied until its machine is really gone.
	t.Run("machines on their way out still occupy their domain", func(t *testing.T) {
		leaving := failureDomainMachine("cp-a", "fd-a")
		alsoLeaving := failureDomainMachine("cp-b", "fd-a")
		outdated := failureDomainMachine("cp-c", "fd-b")

		scope := &controlplane{
			cluster:          clusterWithDomains("fd-a", "fd-b"),
			activeMachines:   collections.FromMachines(outdated),
			deletedMachines:  collections.FromMachines(leaving, alsoLeaving),
			upToDateMachines: collections.Machines{},
		}

		require.Equal(t, "fd-b", nextFailureDomain(context.Background(), scope),
			"counting only the active machines would pick fd-a and put a third machine there")
	})

	// Guards against the two collections being passed the other way round, which
	// the helper cannot detect for us.
	t.Run("the spread signal is not the machine total", func(t *testing.T) {
		outdatedOne := failureDomainMachine("cp-a", "fd-a")
		outdatedTwo := failureDomainMachine("cp-b", "fd-a")
		current := failureDomainMachine("cp-c", "fd-b")

		scope := &controlplane{
			cluster:          clusterWithDomains("fd-a", "fd-b"),
			activeMachines:   collections.FromMachines(outdatedOne, outdatedTwo, current),
			deletedMachines:  collections.Machines{},
			upToDateMachines: collections.FromMachines(current),
		}

		require.Equal(t, "fd-a", nextFailureDomain(context.Background(), scope),
			"fd-a holds no up to date machine, so the next one belongs there")
	})

	// Worker only domains are not eligible, however empty they look.
	t.Run("a domain that is not for control planes is never chosen", func(t *testing.T) {
		occupied := failureDomainMachine("cp-a", "fd-a")

		cluster := clusterWithDomains("fd-a")
		cluster.Status.FailureDomains = append(cluster.Status.FailureDomains,
			clusterv1.FailureDomain{Name: "fd-workers", ControlPlane: new(false)})

		scope := &controlplane{
			cluster:          cluster,
			activeMachines:   collections.FromMachines(occupied),
			deletedMachines:  collections.Machines{},
			upToDateMachines: collections.FromMachines(occupied),
		}

		require.Equal(t, "fd-a", nextFailureDomain(context.Background(), scope),
			"skipping the control plane filter would pick the emptier worker domain")
	})

	t.Run("with the same spread the emptier domain wins", func(t *testing.T) {
		first := failureDomainMachine("cp-a", "fd-a")
		second := failureDomainMachine("cp-b", "fd-a")

		scope := &controlplane{
			cluster:          clusterWithDomains("fd-a", "fd-b"),
			activeMachines:   collections.FromMachines(first, second),
			deletedMachines:  collections.Machines{},
			upToDateMachines: collections.Machines{},
		}

		require.Equal(t, "fd-b", nextFailureDomain(context.Background(), scope))
	})
}

// TestAnnotatedForDeletion covers the upstream delete-machine annotation being read at
// all, since scale down used to pick by age alone.
func TestAnnotatedForDeletion(t *testing.T) {
	machine := func(name string, annotated bool) *clusterv1.Machine {
		m := &clusterv1.Machine{Name: name}
		if annotated {
			m.Annotations = map[string]string{clusterv1.DeleteMachineAnnotation: ""}
		}

		return m
	}

	t.Run("only the annotated machines come back", func(t *testing.T) {
		scope := &controlplane{
			activeMachines: collections.FromMachines(
				machine("plain", false), machine("picked", true), machine("other", false),
			),
		}

		got := annotatedForDeletion(scope.activeMachines)

		require.Equal(t, 1, got.Len())
		require.Equal(t, "picked", got.Oldest().Name)
	})

	t.Run("no annotation means no candidate", func(t *testing.T) {
		scope := &controlplane{
			activeMachines: collections.FromMachines(machine("a", false), machine("b", false)),
		}

		require.Nil(t, annotatedForDeletion(scope.activeMachines).Oldest())
	})

	t.Run("a machine already deleting is not a candidate", func(t *testing.T) {
		scope := &controlplane{
			activeMachines:  collections.Machines{},
			deletedMachines: collections.FromMachines(machine("going", true)),
		}

		require.Equal(t, 1, annotatedForDeletion(scope.deletedMachines).Len(), "the deleting machine carries the annotation")
		require.Nil(t, annotatedForDeletion(scope.activeMachines).Oldest())
	})
}

// TestScaleDownPrefersTheAnnotatedMachine covers the election order, since the
// annotation has to outrank both the outdated and the oldest machine.
func TestScaleDownPrefersTheAnnotatedMachine(t *testing.T) {
	kcp := &cpv1beta2.K0sControlPlane{
		Name: "kcp", Namespace: "default",
	}
	machine := func(name string, age time.Duration, annotated bool) *clusterv1.Machine {
		m := &clusterv1.Machine{
			Name: name, Namespace: "default",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age))}
		if annotated {
			m.Annotations = map[string]string{clusterv1.DeleteMachineAnnotation: ""}
		}

		return m
	}

	// The annotated machine is neither the oldest nor the outdated one, so picking it
	// can only come from the annotation.
	oldest := machine("oldest", time.Hour, false)
	outdated := machine("outdated", 30*time.Minute, false)
	picked := machine("picked", time.Minute, true)

	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(oldest, outdated, picked).Build()

	c := &K0sController{Client: cl}
	scope := &controlplane{
		kcp:                 kcp,
		cluster:             &clusterv1.Cluster{},
		activeMachines:      collections.FromMachines(oldest, outdated, picked),
		notUpToDateMachines: collections.FromMachines(outdated),
		upToDateMachines:    collections.FromMachines(oldest, picked),
	}

	require.NoError(t, c.scaleDown(context.Background(), scope))

	gone := &clusterv1.Machine{}
	require.True(t, apierrors.IsNotFound(
		cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "picked"}, gone)),
		"the annotated machine is the one that goes")
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "outdated"}, gone))
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "oldest"}, gone))
}

// TestOldestInFullestFailureDomain covers scale down taking the spread into account,
// since it used to pick by age alone and could empty a domain.
func TestOldestInFullestFailureDomain(t *testing.T) {
	machine := func(name, fd string, age time.Duration) *clusterv1.Machine {
		return &clusterv1.Machine{
			Name:              name,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
			Spec:              clusterv1.MachineSpec{FailureDomain: fd},
		}
	}
	cluster := func(names ...string) *clusterv1.Cluster {
		c := &clusterv1.Cluster{}
		for _, n := range names {
			c.Status.FailureDomains = append(c.Status.FailureDomains,
				clusterv1.FailureDomain{Name: n, ControlPlane: new(true)})
		}

		return c
	}

	t.Run("the fullest domain gives up a machine, not the oldest overall", func(t *testing.T) {
		// fd-a holds one and it is the oldest, fd-b holds two, so fd-b has to shrink.
		oldestOverall := machine("a-0", "fd-a", time.Hour)
		bOlder := machine("b-0", "fd-b", 30*time.Minute)
		bNewer := machine("b-1", "fd-b", time.Minute)

		scope := &controlplane{
			cluster:         cluster("fd-a", "fd-b"),
			activeMachines:  collections.FromMachines(oldestOverall, bOlder, bNewer),
			deletedMachines: collections.Machines{},
		}
		candidates := collections.FromMachines(oldestOverall, bOlder, bNewer)

		got := oldestInFullestFailureDomain(context.Background(), scope, candidates)

		require.NotNil(t, got)
		require.Equal(t, "b-0", got.Name, "the oldest of the fullest domain")
	})

	t.Run("no failure domains falls back to the oldest", func(t *testing.T) {
		oldest := machine("m-0", "", time.Hour)
		newest := machine("m-1", "", time.Minute)

		scope := &controlplane{
			cluster:         &clusterv1.Cluster{},
			activeMachines:  collections.FromMachines(oldest, newest),
			deletedMachines: collections.Machines{},
		}

		got := oldestInFullestFailureDomain(context.Background(), scope,
			collections.FromMachines(oldest, newest))

		require.NotNil(t, got)
		require.Equal(t, "m-0", got.Name)
	})

	t.Run("no candidates means nothing to delete", func(t *testing.T) {
		scope := &controlplane{
			cluster:         cluster("fd-a"),
			activeMachines:  collections.Machines{},
			deletedMachines: collections.Machines{},
		}

		require.Nil(t, oldestInFullestFailureDomain(context.Background(), scope, collections.Machines{}))
	})
}

// TestSelectMachineToDelete covers the whole priority order, which the reason string
// makes observable.
func TestSelectMachineToDelete(t *testing.T) {
	machine := func(name string, age time.Duration, annotated bool) *clusterv1.Machine {
		m := &clusterv1.Machine{
			Name: name, CreationTimestamp: metav1.NewTime(time.Now().Add(-age))}
		if annotated {
			m.Annotations = map[string]string{clusterv1.DeleteMachineAnnotation: ""}
		}

		return m
	}

	picked := machine("picked", time.Minute, true)
	outdated := machine("outdated", 30*time.Minute, false)
	upToDate := machine("up-to-date", time.Hour, false)

	scope := func(active, notUpToDate, upToDateSet collections.Machines) *controlplane {
		return &controlplane{
			cluster:             &clusterv1.Cluster{},
			activeMachines:      active,
			deletedMachines:     collections.Machines{},
			notUpToDateMachines: notUpToDate,
			upToDateMachines:    upToDateSet,
			etcdMemberHealth:    map[string]metav1.ConditionStatus{},
		}
	}

	t.Run("the annotated machine comes first", func(t *testing.T) {
		got, reason := selectMachineToDelete(context.Background(), scope(
			collections.FromMachines(picked, outdated, upToDate),
			collections.FromMachines(outdated),
			collections.FromMachines(picked, upToDate),
		))

		require.Equal(t, "picked", got.Name)
		require.Equal(t, "annotated", reason)
	})

	t.Run("an annotated outdated machine outranks an annotated up to date one", func(t *testing.T) {
		annotatedOutdated := machine("annotated-outdated", 10*time.Minute, true)

		got, reason := selectMachineToDelete(context.Background(), scope(
			collections.FromMachines(picked, annotatedOutdated, upToDate),
			collections.FromMachines(annotatedOutdated),
			collections.FromMachines(picked, upToDate),
		))

		require.Equal(t, "annotated-outdated", got.Name)
		require.Equal(t, "annotated and outdated", reason)
	})

	t.Run("an outdated machine with an unhealthy etcd member goes before a healthy outdated one", func(t *testing.T) {
		broken := machine("broken", 5*time.Minute, false)

		sc := scope(
			collections.FromMachines(broken, outdated, upToDate),
			collections.FromMachines(broken, outdated),
			collections.FromMachines(upToDate),
		)
		sc.etcdMemberHealth = map[string]metav1.ConditionStatus{"broken": metav1.ConditionFalse}

		got, reason := selectMachineToDelete(context.Background(), sc)

		require.Equal(t, "broken", got.Name)
		require.Equal(t, "outdated with an unhealthy etcd member", reason)
	})

	// The tier is for a rollout, so an up to date machine does not jump the queue just
	// because its member is unhealthy. Remediation is what handles that one.
	t.Run("an unhealthy but up to date machine does not jump the queue", func(t *testing.T) {
		sc := scope(
			collections.FromMachines(outdated, upToDate),
			collections.FromMachines(outdated),
			collections.FromMachines(upToDate),
		)
		sc.etcdMemberHealth = map[string]metav1.ConditionStatus{"up-to-date": metav1.ConditionFalse}

		got, reason := selectMachineToDelete(context.Background(), sc)

		require.Equal(t, "outdated", got.Name)
		require.Equal(t, "outdated", reason)
	})

	t.Run("an annotated machine still outranks an unhealthy etcd member", func(t *testing.T) {
		sc := scope(
			collections.FromMachines(picked, outdated, upToDate),
			collections.FromMachines(outdated),
			collections.FromMachines(picked, upToDate),
		)
		sc.etcdMemberHealth = map[string]metav1.ConditionStatus{"outdated": metav1.ConditionFalse}

		got, reason := selectMachineToDelete(context.Background(), sc)

		require.Equal(t, "picked", got.Name)
		require.Equal(t, "annotated", reason)
	})

	t.Run("then an outdated machine", func(t *testing.T) {
		got, reason := selectMachineToDelete(context.Background(), scope(
			collections.FromMachines(outdated, upToDate),
			collections.FromMachines(outdated),
			collections.FromMachines(upToDate),
		))

		require.Equal(t, "outdated", got.Name)
		require.Equal(t, "outdated", reason)
	})

	t.Run("then the excess, oldest first", func(t *testing.T) {
		newer := machine("newer", time.Minute, false)

		got, reason := selectMachineToDelete(context.Background(), scope(
			collections.FromMachines(newer, upToDate),
			collections.Machines{},
			collections.FromMachines(newer, upToDate),
		))

		require.Equal(t, "up-to-date", got.Name)
		require.Equal(t, "excess", reason)
	})

	t.Run("nothing to pick from", func(t *testing.T) {
		got, _ := selectMachineToDelete(context.Background(), scope(
			collections.Machines{}, collections.Machines{}, collections.Machines{},
		))

		require.Nil(t, got)
	})
}

// TestCarryRemediationLineage covers what a replacement records about the machine it replaced.
func TestCarryRemediationLineage(t *testing.T) {
	const marker = `{"machine":"cp-0","timestamp":"2023-11-14T22:13:20Z","retryCount":1}`

	tests := []struct {
		name    string
		kcp     map[string]string
		machine map[string]string
		want    string
	}{
		{
			// A scale up that is not a remediation leaves the machine unmarked, so the lineage
			// cannot be mistaken for one later.
			name: "no remediation in progress",
			kcp:  map[string]string{"other": "x"},
		},
		{
			name: "the marker moves onto a machine with no annotations",
			kcp:  map[string]string{cpv1beta2.RemediationInProgressAnnotation: marker},
			want: marker,
		},
		{
			// An upgrade with a remediation in flight finds this. Copying it would leave the
			// replacement carrying an annotation no reader can use, for the rest of its life.
			name: "a marker no reader can make sense of is not copied",
			kcp:  map[string]string{cpv1beta2.RemediationInProgressAnnotation: "true"},
		},
		{
			name:    "the marker moves onto a machine that already has annotations",
			kcp:     map[string]string{cpv1beta2.RemediationInProgressAnnotation: marker},
			machine: map[string]string{cpv1beta2.MachineK0sConfigAnnotation: "{}"},
			want:    marker,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kcp := &cpv1beta2.K0sControlPlane{Name: "kcp", Annotations: tt.kcp}
			machine := &clusterv1.Machine{Name: "cp-1", Annotations: tt.machine}

			carryRemediationLineage(kcp, machine)

			if tt.want == "" {
				require.NotContains(t, machine.Annotations, cpv1beta2.RemediationForAnnotation)

				return
			}

			require.Equal(t, tt.want, machine.Annotations[cpv1beta2.RemediationForAnnotation])
			for k, v := range tt.machine {
				require.Equal(t, v, machine.Annotations[k], "an existing annotation must survive")
			}
		})
	}
}

func TestInPlaceVersionWithDeleteFirstGate(t *testing.T) {
	tests := []struct {
		strategy        cpv1beta2.UpdateStrategy
		isGateEnabled   string
		wantInPlace     bool
		wantDeleteFirst bool
	}{
		{cpv1beta2.UpdateInPlace, "false", true, false},
		{cpv1beta2.UpdateRecreateDeleteFirst, "false", false, true},
		{cpv1beta2.UpdateRecreate, "false", false, false},
		{cpv1beta2.UpdateInPlace, "true", true, true},
		{cpv1beta2.UpdateRecreateDeleteFirst, "true", true, true},
		{cpv1beta2.UpdateRecreate, "true", false, false},
	}
	for _, tc := range tests {
		t.Run(string(tc.strategy), func(t *testing.T) {
			if err := featuregate.Configure("InPlaceVersionWithDeleteFirst="+tc.isGateEnabled, ""); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = featuregate.Configure("InPlaceVersionWithDeleteFirst=false", "") })

			kcp := &cpv1beta2.K0sControlPlane{Spec: cpv1beta2.K0sControlPlaneSpec{UpdateStrategy: tc.strategy}}
			require.Equal(t, tc.wantInPlace, isVersionInPlaceEnabled(kcp))
			require.Equal(t, tc.wantDeleteFirst, isDeleteFirstStrategyEnabled(kcp))
		})
	}
}

func TestPreflightChecksLetsAReplacementPastAnUnhealthyNewestMachine(t *testing.T) {
	scheme := machineScheme(t)
	marker := remediationData{Machine: "cp-1", Timestamp: metav1.NewTime(time.Unix(4000, 0))}.marshal()

	tests := []struct {
		name         string
		newest       *clusterv1.Machine
		unmarked     bool
		replicas     int32
		provisioning bool
		inplace      bool
		recreate     bool
		outdated     bool
		marker       bool
		held         bool
	}{
		{name: "an unhealthy newest machine during a remediation is not waited for", newest: remediationMachine("cp-2", false, false), marker: true},
		{name: "a newest machine not marked for remediation is waited for", newest: remediationMachine("cp-2", false, false), unmarked: true, marker: true, held: true},
		{name: "an unhealthy newest machine with no remediation started is waited for", newest: remediationMachine("cp-2", false, false),
			replicas: 4, provisioning: true, held: true},
		{name: "an unhealthy newest machine is still waited for when no machine is missing", newest: remediationMachine("cp-2", false, false),
			replicas: 2, outdated: true, marker: true, held: true},
		{name: "an unhealthy newest machine is still waited for while an in place update is pending", newest: remediationMachine("cp-2", false, false),
			inplace: true, marker: true, held: true},
		{name: "a version bump rolled out by replacement does not hold the skip", newest: remediationMachine("cp-2", false, false),
			inplace: true, recreate: true, marker: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldest := remediationMachine("cp-0", true, false)
			oldest.CreationTimestamp = metav1.NewTime(time.Unix(1000, 0))
			tt.newest.CreationTimestamp = metav1.NewTime(time.Unix(3000, 0))
			if tt.unmarked {
				conditions.Delete(tt.newest, clusterv1.MachineOwnerRemediatedCondition)
			}

			kcp := &cpv1beta2.K0sControlPlane{Name: "kcp", Namespace: "default"}
			kcp.Spec.Replicas = 3
			if tt.replicas != 0 {
				kcp.Spec.Replicas = tt.replicas
			}
			kcp.Spec.UpdateStrategy = cpv1beta2.UpdateInPlace
			if tt.recreate {
				kcp.Spec.UpdateStrategy = cpv1beta2.UpdateRecreate
			}
			kcp.Status.Initialization.ControlPlaneInitialized = new(true)
			if tt.marker {
				kcp.Annotations = map[string]string{cpv1beta2.RemediationInProgressAnnotation: marker}
			}

			active := []*clusterv1.Machine{oldest, tt.newest}
			if tt.provisioning {
				joining := remediationMachine("cp-1", true, false)
				joining.Status.NodeRef = clusterv1.MachineNodeReference{}
				joining.CreationTimestamp = metav1.NewTime(time.Unix(2000, 0))
				active = append(active, joining)
			}

			objs := []client.Object{kcp}
			infra := map[string]*unstructured.Unstructured{}
			for _, m := range active {
				objs = append(objs, m)
				infra[m.Name] = &unstructured.Unstructured{}
			}
			c := &K0sController{Client: fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(objs...).WithStatusSubresource(objs...).Build()}
			scope := &controlplane{
				cluster:                &clusterv1.Cluster{Name: "c", Namespace: "default"},
				kcp:                    kcp,
				activeMachines:         collections.FromMachines(active...),
				upToDateMachines:       collections.FromMachines(active...),
				deletedMachines:        collections.Machines{},
				infraMachines:          infra,
				hasOnlyInplaceTriggers: tt.inplace,
			}
			if tt.outdated {
				scope.notUpToDateMachines = collections.FromMachines(oldest)
			}

			res, err := c.preflightChecks(t.Context(), scope)
			require.NoError(t, err)
			require.Equal(t, tt.held, !res.IsZero())
			if tt.held {
				require.Equal(t, []string{"* waiting for Machine cp-2 to become ready"}, scope.preflightBlockers)
				return
			}
			require.Empty(t, scope.preflightBlockers)
		})
	}
}

func TestReconcileMachineDeletionsHoldsAfterReleasingAHook(t *testing.T) {
	scheme := machineScheme(t)

	leaving := remediationMachine("cp-0", true, true)
	leaving.Annotations = map[string]string{cpv1beta2.K0ControlPlanePreTerminateHookCleanupAnnotation: ""}
	conditions.Set(leaving, metav1.Condition{
		Type: clusterv1.MachineDeletingCondition, Status: metav1.ConditionTrue,
		Reason: clusterv1.MachineDeletingWaitingForPreTerminateHookReason,
	})
	staying := remediationMachine("cp-1", true, false)

	kcp := &cpv1beta2.K0sControlPlane{Name: "kcp", Namespace: "default"}
	c := &K0sController{Client: fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(leaving, staying, kcp).WithStatusSubresource(leaving, staying, kcp).Build()}

	res, err := c.reconcileMachineDeletions(t.Context(), &controlplane{
		cluster:         &clusterv1.Cluster{Name: "c", Namespace: "default"},
		kcp:             kcp,
		activeMachines:  collections.FromMachines(staying),
		deletedMachines: collections.FromMachines(leaving),
		infraMachines:   map[string]*unstructured.Unstructured{"cp-1": {}},
	})
	require.NoError(t, err)
	require.False(t, res.IsZero(), "nothing else may scale in the pass that lets a machine go")

	released := &clusterv1.Machine{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(leaving), released))
	require.NotContains(t, released.Annotations, cpv1beta2.K0ControlPlanePreTerminateHookCleanupAnnotation)
}

func TestReconcileMachineDeletionsPassesOverADrainingMachine(t *testing.T) {
	scheme := machineScheme(t)
	hook := cpv1beta2.K0ControlPlanePreTerminateHookCleanupAnnotation

	deleting := func(name, reason string, created int64, hooked bool) *clusterv1.Machine {
		m := remediationMachine(name, true, true)
		m.CreationTimestamp = metav1.NewTime(time.Unix(created, 0))
		if hooked {
			m.Annotations = map[string]string{hook: ""}
		}
		conditions.Set(m, metav1.Condition{
			Type: clusterv1.MachineDeletingCondition, Status: metav1.ConditionTrue, Reason: reason,
		})
		return m
	}

	for _, tt := range []struct {
		name         string
		oldest       *clusterv1.Machine
		wantReleased bool
	}{
		{
			name:         "a drained machine does not wait for an older one that drains",
			oldest:       deleting("cp-0", clusterv1.MachineDeletingDrainingNodeReason, 1000, true),
			wantReleased: true,
		},
		{
			name:         "a drained machine does not wait for an older one held before its drain",
			oldest:       deleting("cp-0", clusterv1.MachineDeletingWaitingForPreDrainHookReason, 1000, true),
			wantReleased: true,
		},
		{
			name:   "a drained machine waits until an older one that has left is gone",
			oldest: deleting("cp-0", clusterv1.MachineDeletingWaitingForInfrastructureDeletionReason, 1000, false),
		},
		{
			name:   "only one machine is let go per pass, the oldest first",
			oldest: deleting("cp-0", clusterv1.MachineDeletingWaitingForPreTerminateHookReason, 1000, true),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			drained := deleting("cp-1", clusterv1.MachineDeletingWaitingForPreTerminateHookReason, 2000, true)
			kcp := &cpv1beta2.K0sControlPlane{Name: "kcp", Namespace: "default"}
			c := &K0sController{Client: fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(tt.oldest, drained, kcp).WithStatusSubresource(tt.oldest, drained, kcp).Build()}

			res, err := c.reconcileMachineDeletions(t.Context(), &controlplane{
				cluster:         &clusterv1.Cluster{Name: "c", Namespace: "default"},
				kcp:             kcp,
				deletedMachines: collections.FromMachines(tt.oldest, drained),
			})
			require.NoError(t, err)
			require.False(t, res.IsZero(), "nothing else may scale while a machine is being deleted")

			got := &clusterv1.Machine{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(drained), got))
			_, held := got.Annotations[hook]
			require.Equal(t, tt.wantReleased, !held)
		})
	}
}
