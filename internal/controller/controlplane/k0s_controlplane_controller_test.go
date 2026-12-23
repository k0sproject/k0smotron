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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bootstrapv1beta2 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	kapi "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
)

func TestK0sConfigEnrichment(t *testing.T) {
	var testCases = []struct {
		cluster *clusterv1.Cluster
		kcp     *cpv1beta2.K0sControlPlane
		want    *unstructured.Unstructured
	}{
		{
			cluster: &clusterv1.Cluster{},
			kcp:     &cpv1beta2.K0sControlPlane{},
			want:    nil,
		},
		{
			cluster: &clusterv1.Cluster{
				Spec: clusterv1.ClusterSpec{
					ClusterNetwork: clusterv1.ClusterNetwork{
						Services: clusterv1.NetworkRanges{
							CIDRBlocks: []string{"10.96.0.0/12"},
						},
						Pods: clusterv1.NetworkRanges{
							CIDRBlocks: []string{"10.244.0.0/16"},
						},
					},
				},
			},
			kcp: &cpv1beta2.K0sControlPlane{},
			want: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "k0s.k0sproject.io/v1beta1",
				"kind":       "ClusterConfig",
				"spec": map[string]any{
					"network": map[string]any{"serviceCIDR": "10.96.0.0/12", "podCIDR": "10.244.0.0/16"},
				},
			}},
		},
		{
			cluster: &clusterv1.Cluster{
				Spec: clusterv1.ClusterSpec{
					ClusterNetwork: clusterv1.ClusterNetwork{
						Services: clusterv1.NetworkRanges{
							CIDRBlocks: []string{"10.96.0.0/12"},
						},
						Pods: clusterv1.NetworkRanges{
							CIDRBlocks: []string{"10.244.0.0/16"},
						},
					},
				},
			},
			kcp: &cpv1beta2.K0sControlPlane{
				Spec: cpv1beta2.K0sControlPlaneSpec{
					K0sConfigSpec: bootstrapv1beta2.K0sConfigSpec{
						K0s: &unstructured.Unstructured{Object: map[string]any{
							"spec": map[string]any{
								"network": map[string]any{"serviceCIDR": "10.98.0.0/12"},
							},
						}},
					},
				},
			},
			want: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "k0s.k0sproject.io/v1beta1",
				"kind":       "ClusterConfig",
				"spec": map[string]any{
					"network": map[string]any{"serviceCIDR": "10.98.0.0/12", "podCIDR": "10.244.0.0/16"},
				},
			}},
		},
		{
			cluster: &clusterv1.Cluster{
				Spec: clusterv1.ClusterSpec{
					ClusterNetwork: clusterv1.ClusterNetwork{
						ServiceDomain: "cluster.local",
					},
				},
			},
			kcp: &cpv1beta2.K0sControlPlane{},
			want: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "k0s.k0sproject.io/v1beta1",
				"kind":       "ClusterConfig",
				"spec": map[string]any{
					"network": map[string]any{"clusterDomain": "cluster.local"},
				},
			}},
		},
	}

	for _, tc := range testCases {
		t.Run("", func(t *testing.T) {
			actual, err := enrichK0sConfigWithClusterData(tc.cluster, tc.kcp.Spec.K0sConfigSpec.K0s)
			require.NoError(t, err)
			require.Equal(t, tc.want, actual)
		})
	}
}

func TestK0sConfigEnrichmentIPFamilies(t *testing.T) {
	newCluster := func(pods, services []string) *clusterv1.Cluster {
		return &clusterv1.Cluster{Spec: clusterv1.ClusterSpec{ClusterNetwork: clusterv1.ClusterNetwork{
			Pods:     clusterv1.NetworkRanges{CIDRBlocks: pods},
			Services: clusterv1.NetworkRanges{CIDRBlocks: services},
		}}}
	}

	tests := []struct {
		name    string
		cluster *clusterv1.Cluster
		want    map[string]any
	}{
		{
			name:    "IPv4",
			cluster: newCluster([]string{"10.244.0.0/16"}, []string{"10.96.0.0/12"}),
			want:    map[string]any{"podCIDR": "10.244.0.0/16", "serviceCIDR": "10.96.0.0/12"},
		},
		{
			name:    "dual-stack keeps IPv4 as primary and moves IPv6 to dualStack",
			cluster: newCluster([]string{"10.244.0.0/16", "fd00::/108"}, []string{"10.96.0.0/12", "fd01::/108"}),
			want: map[string]any{
				"podCIDR":     "10.244.0.0/16",
				"serviceCIDR": "10.96.0.0/12",
				"dualStack": map[string]any{
					"enabled":         true,
					"IPv6podCIDR":     "fd00::/108",
					"IPv6serviceCIDR": "fd01::/108",
				},
			},
		},
		{
			name:    "dual-stack is detected regardless of the order of the CIDRs",
			cluster: newCluster([]string{"fd00::/108", "10.244.0.0/16"}, []string{"fd01::/108", "10.96.0.0/12"}),
			want: map[string]any{
				"podCIDR":     "10.244.0.0/16",
				"serviceCIDR": "10.96.0.0/12",
				"dualStack": map[string]any{
					"enabled":         true,
					"IPv6podCIDR":     "fd00::/108",
					"IPv6serviceCIDR": "fd01::/108",
				},
			},
		},
		{
			name:    "IPv6 single-stack",
			cluster: newCluster([]string{"fd00::/108"}, []string{"fd01::/108"}),
			want: map[string]any{
				"podCIDR":     "fd00::/108",
				"serviceCIDR": "fd01::/108",
				"kuberouter":  map[string]any{"extraArgs": map[string]any{"router-id": "generate"}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			actual, err := enrichK0sConfigWithClusterData(tc.cluster, nil)
			require.NoError(t, err)

			network, _, err := unstructured.NestedMap(actual.Object, "spec", "network")
			require.NoError(t, err)
			require.Equal(t, tc.want, network)

			for _, key := range []string{"podCIDR", "serviceCIDR"} {
				require.NotContains(t, network[key], ",", "k0s rejects comma separated CIDRs in %s", key)
			}
		})
	}

	t.Run("invalid CIDR", func(t *testing.T) {
		_, err := enrichK0sConfigWithClusterData(newCluster([]string{"not-a-cidr"}, nil), nil)
		require.Error(t, err)
	})

	t.Run("multiple CIDRs of the same family are rejected", func(t *testing.T) {
		for name, cluster := range map[string]*clusterv1.Cluster{
			"two IPv4 pod blocks":      newCluster([]string{"10.244.0.0/16", "10.245.0.0/16"}, nil),
			"two IPv6 service blocks":  newCluster(nil, []string{"fd01::/108", "fd02::/108"}),
			"dual-stack with extra v6": newCluster([]string{"10.244.0.0/16", "fd00::/108", "fd02::/108"}, nil),
			"v4 pods, v6 services":     newCluster([]string{"10.244.0.0/16"}, []string{"fd01::/108"}),
			"dual pods, v4 services":   newCluster([]string{"10.244.0.0/16", "fd00::/108"}, []string{"10.96.0.0/12"}),
		} {
			_, err := enrichK0sConfigWithClusterData(cluster, nil)
			require.Error(t, err, name)
		}
	})

	t.Run("explicit dualStack.enabled=false in the user config is kept", func(t *testing.T) {
		k0sConfig := &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{"network": map[string]any{
				"dualStack": map[string]any{"enabled": false},
			}},
		}}
		cluster := newCluster([]string{"10.244.0.0/16", "fd00::/108"}, []string{"10.96.0.0/12", "fd01::/108"})
		actual, err := enrichK0sConfigWithClusterData(cluster, k0sConfig)
		require.NoError(t, err)

		enabled, found, err := unstructured.NestedBool(actual.Object, "spec", "network", "dualStack", "enabled")
		require.NoError(t, err)
		require.True(t, found)
		require.False(t, enabled)
	})

	t.Run("IPv6 single-stack keeps the user's kube-router args", func(t *testing.T) {
		k0sConfig := &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{"network": map[string]any{
				"kuberouter": map[string]any{"extraArgs": map[string]any{"router-id": "10.0.0.1", "v": "2"}},
			}},
		}}
		actual, err := enrichK0sConfigWithClusterData(newCluster([]string{"fd00::/108"}, []string{"fd01::/108"}), k0sConfig)
		require.NoError(t, err)

		extraArgs, _, err := unstructured.NestedStringMap(actual.Object, "spec", "network", "kuberouter", "extraArgs")
		require.NoError(t, err)
		require.Equal(t, map[string]string{"router-id": "10.0.0.1", "v": "2"}, extraArgs)
	})

	t.Run("IPv6 single-stack leaves other CNI providers alone", func(t *testing.T) {
		k0sConfig := &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{"network": map[string]any{"provider": "calico"}},
		}}
		actual, err := enrichK0sConfigWithClusterData(newCluster([]string{"fd00::/108"}, []string{"fd01::/108"}), k0sConfig)
		require.NoError(t, err)

		_, found, err := unstructured.NestedFieldNoCopy(actual.Object, "spec", "network", "kuberouter")
		require.NoError(t, err)
		require.False(t, found)
	})
}

func TestClusterToK0sControlPlane(t *testing.T) {
	newCluster := func(kind, name string) *clusterv1.Cluster {
		return &clusterv1.Cluster{
			Name: "c", Namespace: "ns",
			Spec: clusterv1.ClusterSpec{
				ControlPlaneRef: clusterv1.ContractVersionedObjectReference{Kind: kind, Name: name},
			},
		}
	}

	for _, tc := range []struct {
		name string
		obj  client.Object
		want []ctrl.Request
	}{
		{
			name: "a k0s control plane is enqueued in the cluster namespace",
			obj:  newCluster("K0sControlPlane", "cp"),
			want: []ctrl.Request{{Namespace: "ns", Name: "cp"}},
		},
		{
			name: "the hosted control plane flavor is left to its own controller",
			obj:  newCluster("K0smotronControlPlane", "cp"),
		},
		{
			name: "a cluster with no control plane reference is skipped",
			obj:  newCluster("K0sControlPlane", ""),
		},
		{
			name: "anything that is not a cluster is skipped",
			obj:  &clusterv1.Machine{Name: "m", Namespace: "ns"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, clusterToK0sControlPlane(context.Background(), tc.obj))
		})
	}
}

// certScheme is the minimum needed to store certificate secrets.
func certScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	return scheme
}

func certScope(initialized bool) *controlplane {
	return &controlplane{
		cluster: &clusterv1.Cluster{Name: "test", Namespace: "default"},
		kcp: &cpv1beta2.K0sControlPlane{
			Name: "test", Namespace: "default", UID: "kcp-uid",
			Status: cpv1beta2.K0sControlPlaneStatus{
				Initialization: cpv1beta2.Initialization{
					ControlPlaneInitialized: new(initialized),
				},
			},
		},
	}
}

// TestEnsureCertificatesDoesNotRegenerateAfterInit covers a deleted certificate
// authority being reported rather than quietly replaced with a new one.
func TestEnsureCertificatesDoesNotRegenerateAfterInit(t *testing.T) {
	cl := fake.NewClientBuilder().WithScheme(certScheme(t)).Build()
	c := &K0sController{Client: cl, SecretCachingClient: cl}

	// Generated on the way up, which is the path that has to keep working.
	require.NoError(t, c.ensureCertificates(context.Background(), certScope(false)))

	stored := &corev1.SecretList{}
	require.NoError(t, cl.List(context.Background(), stored))
	require.Len(t, stored.Items, 4, "all four authorities are internal, so all four are minted")

	// Up now, so the same call must not mint anything.
	require.NoError(t, c.ensureCertificates(context.Background(), certScope(true)))

	ca := &corev1.Secret{}
	caKey := client.ObjectKey{Namespace: "default", Name: "test-ca"}
	require.NoError(t, cl.Get(context.Background(), caKey, ca))
	require.NoError(t, cl.Delete(context.Background(), ca))

	err := c.ensureCertificates(context.Background(), certScope(true))
	require.ErrorContains(t, err, "are missing and are not regenerated")
	require.ErrorContains(t, err, "certificates ca are missing", "the error has to name the purpose that is gone")

	require.True(t, apierrors.IsNotFound(cl.Get(context.Background(), caKey, &corev1.Secret{})),
		"a new authority here would invalidate every node certificate in the cluster")
}

// TestEnsureCertificatesGeneratesBeforeInit covers the pre init path still filling a
// gap, since nothing is using the certificates yet.
func TestEnsureCertificatesGeneratesBeforeInit(t *testing.T) {
	cl := fake.NewClientBuilder().WithScheme(certScheme(t)).Build()
	c := &K0sController{Client: cl, SecretCachingClient: cl}

	require.NoError(t, c.ensureCertificates(context.Background(), certScope(false)))

	ca := &corev1.Secret{}
	caKey := client.ObjectKey{Namespace: "default", Name: "test-ca"}
	require.NoError(t, cl.Get(context.Background(), caKey, ca))
	require.NoError(t, cl.Delete(context.Background(), ca))

	require.NoError(t, c.ensureCertificates(context.Background(), certScope(false)))
	require.NoError(t, cl.Get(context.Background(), caKey, ca), "an unused authority is still generated")
}

func TestEnsureCertificatesReportsMissingCertificates(t *testing.T) {
	cl := fake.NewClientBuilder().WithScheme(certScheme(t)).Build()
	c := &K0sController{Client: cl, SecretCachingClient: cl}
	require.NoError(t, c.ensureCertificates(t.Context(), certScope(false)))

	scope := certScope(true)

	require.NoError(t, cl.Delete(t.Context(), &corev1.Secret{Namespace: "default", Name: "test-ca"}))
	require.Error(t, c.ensureCertificates(t.Context(), scope))

	got := conditions.Get(scope.kcp, kapi.ClusterCertificatesAvailableCondition)
	require.NotNil(t, got)
	require.Equal(t, metav1.ConditionFalse, got.Status)
	require.Equal(t, kapi.NotFoundReason, got.Reason)
	require.Equal(t, "Missing certificates: ca", got.Message)
}

func TestEnsureCertificatesReportsAFailedLookup(t *testing.T) {
	for _, tt := range []struct {
		name        string
		initialized bool
	}{
		{name: "before init", initialized: false},
		{name: "after init", initialized: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(certScheme(t)).Build()
			c := &K0sController{Client: cl, SecretCachingClient: cl}
			require.NoError(t, c.ensureCertificates(t.Context(), certScope(false)))

			ca := &corev1.Secret{}
			require.NoError(t, cl.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "test-ca"}, ca))
			delete(ca.Data, "tls.crt")
			require.NoError(t, cl.Update(t.Context(), ca))

			scope := certScope(tt.initialized)
			require.ErrorContains(t, c.ensureCertificates(t.Context(), scope), "tls.crt")

			got := conditions.Get(scope.kcp, kapi.ClusterCertificatesAvailableCondition)
			require.NotNil(t, got)
			require.Equal(t, metav1.ConditionUnknown, got.Status)
			require.Equal(t, kapi.InternalErrorReason, got.Reason)
			require.Equal(t, "Please check controller logs for errors", got.Message)
		})
	}
}
