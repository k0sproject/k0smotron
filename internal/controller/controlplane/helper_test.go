//go:build !envtest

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
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	bootstrapv1 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta1"
	bootstrapv2 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	"github.com/k0sproject/k0smotron/v2/internal/provisioner"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestHasControllerConfigChanged(t *testing.T) {
	logger := logr.Discard()
	var testCases = []struct {
		name                      string
		machine                   *clusterv1.Machine
		kcp                       *cpv1beta2.K0sControlPlane
		bootstrapConfig           *bootstrapv2.K0sControllerConfig
		isBootstrapConfigUpToDate bool
	}{
		{
			name: "equal configs",
			machine: &clusterv1.Machine{
				Name: "test",
				Status: clusterv1.MachineStatus{
					Phase: string(clusterv1.MachinePhaseRunning),
				},
			},
			kcp: &cpv1beta2.K0sControlPlane{
				Spec: cpv1beta2.K0sControlPlaneSpec{
					K0sConfigSpec: bootstrapv2.K0sConfigSpec{
						K0s: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "k0s.k0sproject.io/v1beta1",
								"kind":       "ClusterConfig",
								"metadata": map[string]any{
									"name": "k0s",
								},
								"spec": map[string]any{
									"api": map[string]any{
										"externalAddress": "172.18.0.3",
										"extraArgs": map[string]any{
											"anonymous-auth": "true",
										},
									},
									"network": map[string]any{
										"clusterDomain": "cluster.local",
										"podCIDR":       "192.168.0.0/16",
										"serviceCIDR":   "10.128.0.0/12",
									},
									"telemetry": map[string]any{
										"enabled": "false",
									},
									"storage": map[string]any{
										"etcd": map[string]any{
											"extraArgs": map[string]any{
												"name": "test",
											},
										},
									},
								},
							},
						},
					},
				},
				Status: cpv1beta2.K0sControlPlaneStatus{
					Initialization: cpv1beta2.Initialization{
						ControlPlaneInitialized: new(true),
					},
				},
			},
			bootstrapConfig: &bootstrapv2.K0sControllerConfig{
				Spec: bootstrapv2.K0sControllerConfigSpec{
					K0sConfigSpec: &bootstrapv2.K0sConfigSpec{
						K0s: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "k0s.k0sproject.io/v1beta1",
								"kind":       "ClusterConfig",
								"metadata": map[string]any{
									"name": "k0s",
								},
								"spec": map[string]any{
									"api": map[string]any{
										"externalAddress": "172.18.0.3",
										"extraArgs": map[string]any{
											"anonymous-auth": "true",
										},
									},
									"network": map[string]any{
										"clusterDomain": "cluster.local",
										"podCIDR":       "192.168.0.0/16",
										"serviceCIDR":   "10.128.0.0/12",
									},
									"telemetry": map[string]any{
										"enabled": "false",
									},
									"storage": map[string]any{
										"etcd": map[string]any{
											"extraArgs": map[string]any{
												"name": "test",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			isBootstrapConfigUpToDate: true,
		},
		{
			name: "not equal configs: new k0sInstallDir",
			machine: &clusterv1.Machine{
				Name: "test",
				Status: clusterv1.MachineStatus{
					Phase: string(clusterv1.MachinePhaseRunning),
				},
			},
			kcp: &cpv1beta2.K0sControlPlane{
				Spec: cpv1beta2.K0sControlPlaneSpec{
					K0sConfigSpec: bootstrapv2.K0sConfigSpec{
						K0sInstallDir: "/opt",
						K0s: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "k0s.k0sproject.io/v1beta1",
								"kind":       "ClusterConfig",
								"metadata": map[string]any{
									"name": "k0s",
								},
								"spec": map[string]any{
									"api": map[string]any{
										"externalAddress": "172.18.0.3",
										"extraArgs": map[string]any{
											"anonymous-auth": "true",
										},
									},
									"network": map[string]any{
										"clusterDomain": "cluster.local",
										"podCIDR":       "192.168.0.0/16",
										"serviceCIDR":   "10.128.0.0/12",
									},
									"telemetry": map[string]any{
										"enabled": "false",
									},
									"storage": map[string]any{
										"etcd": map[string]any{
											"extraArgs": map[string]any{
												"name": "test",
											},
										},
									},
								},
							},
						},
					},
				},
				Status: cpv1beta2.K0sControlPlaneStatus{
					Initialization: cpv1beta2.Initialization{
						ControlPlaneInitialized: new(true),
					},
				},
			},
			bootstrapConfig: &bootstrapv2.K0sControllerConfig{
				Spec: bootstrapv2.K0sControllerConfigSpec{
					K0sConfigSpec: &bootstrapv2.K0sConfigSpec{
						K0sInstallDir: "/usr/local/bin",
						K0s: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "k0s.k0sproject.io/v1beta1",
								"kind":       "ClusterConfig",
								"metadata": map[string]any{
									"name": "k0s",
								},
								"spec": map[string]any{
									"api": map[string]any{
										"externalAddress": "172.18.0.3",
										"extraArgs": map[string]any{
											"anonymous-auth": "true",
										},
									},
									"network": map[string]any{
										"clusterDomain": "cluster.local",
										"podCIDR":       "192.168.0.0/16",
										"serviceCIDR":   "10.128.0.0/12",
									},
									"telemetry": map[string]any{
										"enabled": "false",
									},
									"storage": map[string]any{
										"etcd": map[string]any{
											"extraArgs": map[string]any{
												"name": "test",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			isBootstrapConfigUpToDate: false,
		},
		{
			name: "not equal configs: enabling worker in kcp",
			machine: &clusterv1.Machine{
				Name: "test",
				Status: clusterv1.MachineStatus{
					Phase: string(clusterv1.MachinePhaseRunning),
				},
			},
			kcp: &cpv1beta2.K0sControlPlane{
				Spec: cpv1beta2.K0sControlPlaneSpec{
					K0sConfigSpec: bootstrapv2.K0sConfigSpec{
						Args: []string{
							"--enable-worker",
						},
						K0s: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "k0s.k0sproject.io/v1beta1",
								"kind":       "ClusterConfig",
								"metadata": map[string]any{
									"name": "k0s",
								},
								"spec": map[string]any{
									"api": map[string]any{
										"externalAddress": "172.18.0.3",
										"extraArgs": map[string]any{
											"anonymous-auth": "true",
										},
									},
									"network": map[string]any{
										"clusterDomain": "cluster.local",
										"podCIDR":       "192.168.0.0/16",
										"serviceCIDR":   "10.128.0.0/12",
									},
									"telemetry": map[string]any{
										"enabled": "false",
									},
									"storage": map[string]any{
										"etcd": map[string]any{
											"extraArgs": map[string]any{
												"name": "test",
											},
										},
									},
								},
							},
						},
					},
				},
				Status: cpv1beta2.K0sControlPlaneStatus{
					Initialization: cpv1beta2.Initialization{
						ControlPlaneInitialized: new(true),
					},
				},
			},
			bootstrapConfig: &bootstrapv2.K0sControllerConfig{
				Spec: bootstrapv2.K0sControllerConfigSpec{
					K0sConfigSpec: &bootstrapv2.K0sConfigSpec{
						K0s: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "k0s.k0sproject.io/v1beta1",
								"kind":       "ClusterConfig",
								"metadata": map[string]any{
									"name": "k0s",
								},
								"spec": map[string]any{
									"api": map[string]any{
										"externalAddress": "172.18.0.3",
										"extraArgs": map[string]any{
											"anonymous-auth": "true",
										},
									},
									"network": map[string]any{
										"clusterDomain": "cluster.local",
										"podCIDR":       "192.168.0.0/16",
										"serviceCIDR":   "10.128.0.0/12",
									},
									"telemetry": map[string]any{
										"enabled": "false",
									},
									"storage": map[string]any{
										"etcd": map[string]any{
											"extraArgs": map[string]any{
												"name": "test",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			isBootstrapConfigUpToDate: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.isBootstrapConfigUpToDate, isBootstrapConfigUpToDate(tc.bootstrapConfig, tc.kcp, tc.machine, logger))
		})
	}
}

// TestGetMachineK0sConfig_LegacyAnnotation ensures that a machine carrying a v1beta1-formatted
// k0s config annotation (written by k0smotron < v2.0.0) is converted to v1beta2 on read, so that
// the comparison in hasControllerConfigChanged does not report a spurious change and trigger a
// control plane rollout after upgrading k0smotron. See https://github.com/k0sproject/k0smotron/issues/1478
func TestGetMachineK0sConfig_LegacyAnnotation(t *testing.T) {
	// Serialize a K0sConfigSpec the way old k0smotron versions did: using the v1beta1 schema,
	// which has no "provisioner" field and uses preStartCommands/postStartCommands.
	legacySpec := bootstrapv1.K0sConfigSpec{
		K0sInstallDir:     "/usr/local/bin",
		DownloadURL:       "https://get.k0s.sh",
		PreStartCommands:  []string{"echo pre"},
		PostStartCommands: []string{"echo post"},
		Args:              []string{"--enable-worker"},
	}
	legacyJSON, err := json.Marshal(legacySpec)
	require.NoError(t, err)
	require.NotContains(t, string(legacyJSON), "provisioner")
	require.Contains(t, string(legacyJSON), "preStartCommands")

	machine := &clusterv1.Machine{
		Name: "test",
		Annotations: map[string]string{
			cpv1beta2.MachineK0sConfigAnnotation: string(legacyJSON),
		},
	}

	got, err := getMachineK0sConfig(machine)
	require.NoError(t, err)

	// The provisioner must be defaulted exactly as the API server defaults the K0sControlPlane
	// spec it is compared against, otherwise the diff is non-empty and the machine is recreated.
	require.Equal(t, provisioner.CloudInitProvisioningFormat, got.Provisioner.Type)
	require.Equal(t, bootstrapv2.PlatformLinux, got.Provisioner.Platform)
	// Renamed command fields must be carried over.
	require.Equal(t, []string{"echo pre"}, got.PreK0sCommands)
	require.Equal(t, []string{"echo post"}, got.PostK0sCommands)
}

// TestHasControllerConfigChanged_LegacyAnnotationNoRollout reproduces issue #1478: after upgrading
// k0smotron, an API-server-defaulted K0sControlPlane is compared against a minimal legacy
// annotation that carries none of those defaults. The configs are semantically equal, so no
// rollout must be triggered.
func TestHasControllerConfigChanged_LegacyAnnotationNoRollout(t *testing.T) {
	// Minimal v1beta1 config as written by k0smotron < v2.0.0: no provisioner, no defaulted
	// scalar fields persisted.
	legacyConfig := bootstrapv1.K0sControllerConfig{
		Name: "test",
		Spec: bootstrapv1.K0sControllerConfigSpec{
			K0sConfigSpec: &bootstrapv1.K0sConfigSpec{
				K0s: &unstructured.Unstructured{
					Object: map[string]any{
						"apiVersion": "k0s.k0sproject.io/v1beta1",
						"kind":       "ClusterConfig",
						"metadata": map[string]any{
							"name": "k0s",
						},
						"spec": map[string]any{
							"storage": map[string]any{
								"etcd": map[string]any{
									"extraArgs": map[string]any{
										"name": "test",
									},
								},
							},
						},
					},
				},
			},
		},
	}
	legacyJSON, err := json.Marshal(legacyConfig.Spec)
	require.NoError(t, err)

	machine := &clusterv1.Machine{
		Name: "test",
		Annotations: map[string]string{
			cpv1beta2.MachineK0sConfigAnnotation: string(legacyJSON),
		},
		Status: clusterv1.MachineStatus{
			Phase: string(clusterv1.MachinePhaseRunning),
		},
	}

	// K0sControlPlane spec as the API server serves it: provisioner + scalar defaults applied.
	kcp := &cpv1beta2.K0sControlPlane{
		Spec: cpv1beta2.K0sControlPlaneSpec{
			Version: "v1.33.0+k0s.0",
			K0sConfigSpec: bootstrapv2.K0sConfigSpec{
				K0sInstallDir: "/usr/local/bin",
				DownloadURL:   "https://get.k0s.sh",
				Provisioner: bootstrapv2.ProvisionerSpec{
					Type:     provisioner.CloudInitProvisioningFormat,
					Platform: bootstrapv2.PlatformLinux,
				},
				Tunneling: bootstrapv2.TunnelingSpec{
					ServerNodePort:    31700,
					TunnelingNodePort: 31443,
					Mode:              "tunnel",
				},
			},
		},
		Status: cpv1beta2.K0sControlPlaneStatus{
			Initialization: cpv1beta2.Initialization{
				ControlPlaneInitialized: new(true),
			},
		},
	}

	convertedLegacyConfig := &bootstrapv2.K0sControllerConfig{
		Name: "test",
	}
	require.NoError(t, legacyConfig.ConvertTo(convertedLegacyConfig))
	// bootstrapConfigs is only used by the deprecated fallback path; the annotation path is taken here.
	require.True(t, isBootstrapConfigUpToDate(convertedLegacyConfig, kcp, machine, testr.New(t)))
}

func TestDeprecatedIsK0sConfigChangedWithNoK0sConfig(t *testing.T) {
	machine := &clusterv1.Machine{Name: "machine-0"}

	t.Run("neither side sets a k0s config", func(t *testing.T) {
		kcp := &cpv1beta2.K0sControlPlane{
			Spec: cpv1beta2.K0sControlPlaneSpec{
				Version:       "v1.33.0+k0s.0",
				K0sConfigSpec: bootstrapv2.K0sConfigSpec{},
			},
		}
		bootstrapConfig := &bootstrapv2.K0sControllerConfig{
			Spec: bootstrapv2.K0sControllerConfigSpec{
				Version:       "v1.33.0+k0s.0",
				K0sConfigSpec: &bootstrapv2.K0sConfigSpec{},
			},
		}

		require.False(t, deprecatedIsK0sConfigChanged(bootstrapConfig, kcp, machine))
	})

	t.Run("only the control plane sets one", func(t *testing.T) {
		kcp := &cpv1beta2.K0sControlPlane{
			Spec: cpv1beta2.K0sControlPlaneSpec{
				Version: "v1.33.0+k0s.0",
				K0sConfigSpec: bootstrapv2.K0sConfigSpec{
					K0s: &unstructured.Unstructured{Object: map[string]any{
						"spec": map[string]any{
							"storage": map[string]any{"type": "etcd"},
						},
					}},
				},
			},
		}
		bootstrapConfig := &bootstrapv2.K0sControllerConfig{
			Spec: bootstrapv2.K0sControllerConfigSpec{
				Version:       "v1.33.0+k0s.0",
				K0sConfigSpec: &bootstrapv2.K0sConfigSpec{},
			},
		}

		require.True(t, deprecatedIsK0sConfigChanged(bootstrapConfig, kcp, machine))
	})
}

// TestGenerateMachineCopiesMachineTemplateSpec covers the template spec reaching the
// Machine, which is the only place the machine controller reads any of it from.
func TestGenerateMachineCopiesMachineTemplateSpec(t *testing.T) {
	cluster := &clusterv1.Cluster{Name: "test", Namespace: "default"}

	newKCP := func(deletion cpv1beta2.K0sControlPlaneMachineTemplateDeletionSpec) *cpv1beta2.K0sControlPlane {
		return &cpv1beta2.K0sControlPlane{
			Name: "test", Namespace: "default",
			Spec: cpv1beta2.K0sControlPlaneSpec{
				Version: "v1.31.0",
				MachineTemplate: &cpv1beta2.K0sControlPlaneMachineTemplate{
					Spec: cpv1beta2.K0sControlPlaneMachineTemplateSpec{Deletion: deletion},
				},
			},
		}
	}

	c := &K0sController{Client: fake.NewClientBuilder().WithScheme(machineScheme(t)).Build()}

	t.Run("set timeouts are carried over", func(t *testing.T) {
		kcp := newKCP(cpv1beta2.K0sControlPlaneMachineTemplateDeletionSpec{
			NodeDrainTimeoutSeconds:        new(int32(60)),
			NodeVolumeDetachTimeoutSeconds: new(int32(120)),
			NodeDeletionTimeoutSeconds:     new(int32(30)),
		})

		machine, err := c.generateMachine(context.Background(), "test-0", cluster, kcp,
			clusterv1.ContractVersionedObjectReference{}, "", nil)
		require.NoError(t, err)

		require.Equal(t, int32(60), *machine.Spec.Deletion.NodeDrainTimeoutSeconds)
		require.Equal(t, int32(120), *machine.Spec.Deletion.NodeVolumeDetachTimeoutSeconds)
		require.Equal(t, int32(30), *machine.Spec.Deletion.NodeDeletionTimeoutSeconds)
	})

	t.Run("readiness gates are carried over", func(t *testing.T) {
		kcp := newKCP(cpv1beta2.K0sControlPlaneMachineTemplateDeletionSpec{})
		kcp.Spec.MachineTemplate.Spec.ReadinessGates = []clusterv1.MachineReadinessGate{
			{ConditionType: "MyExternalThingReady"},
			{ConditionType: "MyExternalThingStuck", Polarity: clusterv1.NegativePolarityCondition},
		}

		machine, err := c.generateMachine(context.Background(), "test-0", cluster, kcp,
			clusterv1.ContractVersionedObjectReference{}, "", nil)
		require.NoError(t, err)

		require.Equal(t, kcp.Spec.MachineTemplate.Spec.ReadinessGates, machine.Spec.ReadinessGates)
	})

	t.Run("taints are carried over", func(t *testing.T) {
		kcp := newKCP(cpv1beta2.K0sControlPlaneMachineTemplateDeletionSpec{})
		kcp.Spec.MachineTemplate.Spec.Taints = []clusterv1.MachineTaint{
			{Key: "dedicated", Value: "control-plane", Effect: corev1.TaintEffectNoSchedule, Propagation: clusterv1.MachineTaintPropagationAlways},
		}

		machine, err := c.generateMachine(t.Context(), "test-0", cluster, kcp,
			clusterv1.ContractVersionedObjectReference{}, "", nil)
		require.NoError(t, err)

		require.Equal(t, kcp.Spec.MachineTemplate.Spec.Taints, machine.Spec.Taints)
	})

	t.Run("no readiness gates leaves the Machine list unset", func(t *testing.T) {
		machine, err := c.generateMachine(context.Background(), "test-0", cluster,
			newKCP(cpv1beta2.K0sControlPlaneMachineTemplateDeletionSpec{}),
			clusterv1.ContractVersionedObjectReference{}, "", nil)
		require.NoError(t, err)

		require.Nil(t, machine.Spec.ReadinessGates)
	})

	t.Run("unset timeouts stay unset rather than becoming zero", func(t *testing.T) {
		machine, err := c.generateMachine(context.Background(), "test-0", cluster,
			newKCP(cpv1beta2.K0sControlPlaneMachineTemplateDeletionSpec{}),
			clusterv1.ContractVersionedObjectReference{}, "", nil)
		require.NoError(t, err)

		require.Nil(t, machine.Spec.Deletion.NodeDrainTimeoutSeconds)
		require.Nil(t, machine.Spec.Deletion.NodeVolumeDetachTimeoutSeconds)
		require.Nil(t, machine.Spec.Deletion.NodeDeletionTimeoutSeconds)
	})
}

func TestGenerateMachineKeepsWhatAnExistingMachineWasCreatedWith(t *testing.T) {
	cluster := &clusterv1.Cluster{Name: "test", Namespace: "default"}
	kcp := &cpv1beta2.K0sControlPlane{
		Name:        "test",
		Namespace:   "default",
		Annotations: map[string]string{cpv1beta2.RemediationInProgressAnnotation: remediationData{Machine: "other", Timestamp: metav1.Now()}.marshal()},
		Spec: cpv1beta2.K0sControlPlaneSpec{
			Version:         "v1.31.0",
			MachineTemplate: &cpv1beta2.K0sControlPlaneMachineTemplate{},
			K0sConfigSpec:   bootstrapv2.K0sConfigSpec{Args: []string{"--enable-worker"}},
		},
	}
	existing := &clusterv1.Machine{
		UID:             "existing-uid",
		ResourceVersion: "42",
		Annotations: map[string]string{
			cpv1beta2.MachineK0sConfigAnnotation: "created-with",
			cpv1beta2.RemediationForAnnotation:   "lineage",
		},
		Spec: clusterv1.MachineSpec{Version: "v1.30.0+k0s.0"},
	}

	c := &K0sController{Client: fake.NewClientBuilder().WithScheme(machineScheme(t)).Build()}
	machine, err := c.generateMachine(t.Context(), "test-0", cluster, kcp, clusterv1.ContractVersionedObjectReference{}, "", existing)
	require.NoError(t, err)

	require.Equal(t, existing.UID, machine.UID)
	require.Equal(t, existing.ResourceVersion, machine.ResourceVersion)
	require.Equal(t, "v1.30.0+k0s.0", machine.Spec.Version)
	require.NotContains(t, machine.Labels, "k0smotron.io/control-plane-worker-enabled")
	require.Equal(t, "created-with", machine.Annotations[cpv1beta2.MachineK0sConfigAnnotation])
	require.Equal(t, "lineage", machine.Annotations[cpv1beta2.RemediationForAnnotation])
}

// machineScheme is the minimum needed for the owner reference generateMachine sets.
func machineScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, cpv1beta2.AddToScheme(scheme))
	require.NoError(t, clusterv1.AddToScheme(scheme))

	return scheme
}

func TestGenerateK0sConfigAnnotationValueForMachineEtcdExtraArgs(t *testing.T) {
	testCases := []struct {
		name     string
		k0sSpec  map[string]any
		expected map[string]any
	}{
		{
			name: "keeps the extraArgs set in the K0sControlPlane",
			k0sSpec: map[string]any{
				"storage": map[string]any{
					"type": "etcd",
					"etcd": map[string]any{
						"extraArgs": map[string]any{"quota-backend-bytes": "10737418240"},
					},
				},
			},
			expected: map[string]any{"quota-backend-bytes": "10737418240", "name": "machine-0"},
		},
		{
			name:     "creates extraArgs when there is no storage config",
			k0sSpec:  map[string]any{},
			expected: map[string]any{"name": "machine-0"},
		},
		{
			name: "replaces null extraArgs",
			k0sSpec: map[string]any{
				"storage": map[string]any{
					"etcd": map[string]any{"extraArgs": nil},
				},
			},
			expected: map[string]any{"name": "machine-0"},
		},
		{
			name: "does not set the name with kine storage",
			k0sSpec: map[string]any{
				"storage": map[string]any{
					"type": "kine",
					"kine": map[string]any{"dataSource": "sqlite:///var/lib/k0s/db/state.db"},
				},
			},
			expected: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			kcp := &cpv1beta2.K0sControlPlane{
				Spec: cpv1beta2.K0sControlPlaneSpec{
					Version: "v1.33.4+k0s.0",
					K0sConfigSpec: bootstrapv2.K0sConfigSpec{
						K0s: &unstructured.Unstructured{Object: map[string]any{
							"apiVersion": "k0s.k0sproject.io/v1beta1",
							"kind":       "ClusterConfig",
							"spec":       tc.k0sSpec,
						}},
					},
				},
			}
			original := kcp.DeepCopy()

			value, err := generateK0sConfigAnnotationValueForMachine(kcp, "machine-0")
			require.NoError(t, err)
			require.Equal(t, original, kcp, "the K0sControlPlane must not be modified")

			var spec bootstrapv2.K0sConfigSpec
			require.NoError(t, json.Unmarshal([]byte(value), &spec))
			extraArgs, _, err := unstructured.NestedMap(spec.K0s.Object, "spec", "storage", "etcd", "extraArgs")
			require.NoError(t, err)
			require.Equal(t, tc.expected, extraArgs)
		})
	}
}

func TestIsBootstrapConfigUpToDateEtcdName(t *testing.T) {
	newKCP := func(version string, etcdExtraArgs map[string]any) *cpv1beta2.K0sControlPlane {
		kcp := &cpv1beta2.K0sControlPlane{
			Spec: cpv1beta2.K0sControlPlaneSpec{
				Version: version,
				K0sConfigSpec: bootstrapv2.K0sConfigSpec{
					K0s: &unstructured.Unstructured{Object: map[string]any{
						"apiVersion": "k0s.k0sproject.io/v1beta1",
						"kind":       "ClusterConfig",
						"spec": map[string]any{
							"api": map[string]any{"externalAddress": "172.18.0.3"},
						},
					}},
				},
			},
		}
		if etcdExtraArgs != nil {
			kcp.Spec.K0sConfigSpec.K0s.Object["spec"].(map[string]any)["storage"] = map[string]any{
				"etcd": map[string]any{"extraArgs": etcdExtraArgs},
			}
		}
		return kcp
	}

	testCases := []struct {
		name       string
		machineKCP *cpv1beta2.K0sControlPlane
		kcp        *cpv1beta2.K0sControlPlane
		upToDate   bool
	}{
		{
			name:       "machine created before etcd name support, upgraded past it",
			machineKCP: newKCP("v1.31.0+k0s.0", nil),
			kcp:        newKCP("v1.31.2+k0s.0", nil),
			upToDate:   true,
		},
		{
			name:       "machine created before etcd name support, other etcd extraArgs kept",
			machineKCP: newKCP("v1.31.0+k0s.0", map[string]any{"quota-backend-bytes": "1"}),
			kcp:        newKCP("v1.31.2+k0s.0", map[string]any{"quota-backend-bytes": "1"}),
			upToDate:   true,
		},
		{
			name:       "etcd extraArgs changed by the user",
			machineKCP: newKCP("v1.31.0+k0s.0", map[string]any{"quota-backend-bytes": "1"}),
			kcp:        newKCP("v1.31.2+k0s.0", map[string]any{"quota-backend-bytes": "2"}),
			upToDate:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			annotation, err := generateK0sConfigAnnotationValueForMachine(tc.machineKCP, "test")
			require.NoError(t, err)
			machine := &clusterv1.Machine{
				Name:        "test",
				Annotations: map[string]string{cpv1beta2.MachineK0sConfigAnnotation: annotation},
			}

			require.Equal(t, tc.upToDate, isBootstrapConfigUpToDate(&bootstrapv2.K0sControllerConfig{}, tc.kcp, machine, testr.New(t)))
		})
	}
}
