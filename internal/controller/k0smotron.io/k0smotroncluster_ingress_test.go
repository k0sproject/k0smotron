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

package k0smotronio

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	km "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
)

func TestOverrideImageRepository(t *testing.T) {
	t.Run("empty repository returns original image", func(t *testing.T) {
		assert.Equal(t, "quay.io/k0sproject/foo:v1", overrideImageRepository("", "quay.io/k0sproject/foo:v1"))
	})

	t.Run("repository without path", func(t *testing.T) {
		repo := "my.registry"
		cases := []struct {
			input    string
			expected string
		}{
			{"repo/image", "my.registry/repo/image"},
			{"registry.com/repo/image", "my.registry/repo/image"},
			{"image", "my.registry/image"},
		}
		for _, tc := range cases {
			assert.Equal(t, tc.expected, overrideImageRepository(repo, tc.input), "input: %s", tc.input)
		}
	})

	t.Run("repository with path", func(t *testing.T) {
		repo := "my.registry/foo"
		cases := []struct {
			input    string
			expected string
		}{
			{"repo/image", "my.registry/foo/repo/image"},
			{"registry.com/repo/image", "my.registry/foo/repo/image"},
			{"image", "my.registry/foo/image"},
		}
		for _, tc := range cases {
			assert.Equal(t, tc.expected, overrideImageRepository(repo, tc.input), "input: %s", tc.input)
		}
	})

	t.Run("idempotent: double application is a no-op", func(t *testing.T) {
		repo := "my.registry/foo"
		cases := []string{"repo/image", "registry.com/repo/image", "image"}
		for _, input := range cases {
			once := overrideImageRepository(repo, input)
			twice := overrideImageRepository(repo, once)
			assert.Equal(t, once, twice, "input: %s", input)
		}
	})
}

func TestGetKonnectivityAgentImage(t *testing.T) {
	scope := &kmcScope{}

	t.Run("no k0sConfig returns default image", func(t *testing.T) {
		kmc := &km.Cluster{}
		assert.Equal(t, "quay.io/k0sproject/apiserver-network-proxy-agent:v0.33.0", scope.getKonnectivityAgentImage(kmc))
	})

	t.Run("custom image and version override", func(t *testing.T) {
		kmc := &km.Cluster{
			Spec: km.ClusterSpec{
				K0sConfig: &unstructured.Unstructured{
					Object: map[string]any{
						"spec": map[string]any{
							"images": map[string]any{
								"konnectivity": map[string]any{
									"image":   "custom-repo/my-konnectivity",
									"version": "v0.0.1",
								},
							},
						},
					},
				},
			},
		}
		assert.Equal(t, "custom-repo/my-konnectivity:v0.0.1", scope.getKonnectivityAgentImage(kmc))
	})

	t.Run("custom image only, no version appended", func(t *testing.T) {
		kmc := &km.Cluster{
			Spec: km.ClusterSpec{
				K0sConfig: &unstructured.Unstructured{
					Object: map[string]any{
						"spec": map[string]any{
							"images": map[string]any{
								"konnectivity": map[string]any{
									"image": "custom-repo/my-konnectivity",
								},
							},
						},
					},
				},
			},
		}
		assert.Equal(t, "custom-repo/my-konnectivity", scope.getKonnectivityAgentImage(kmc))
	})

	t.Run("repository replaces registry host in default image", func(t *testing.T) {
		kmc := &km.Cluster{
			Spec: km.ClusterSpec{
				K0sConfig: &unstructured.Unstructured{
					Object: map[string]any{
						"spec": map[string]any{
							"images": map[string]any{
								"repository": "my.repo",
							},
						},
					},
				},
			},
		}
		assert.Equal(t, "my.repo/k0sproject/apiserver-network-proxy-agent:v0.33.0", scope.getKonnectivityAgentImage(kmc))
	})

	t.Run("repository also applied when custom image is set", func(t *testing.T) {
		kmc := &km.Cluster{
			Spec: km.ClusterSpec{
				K0sConfig: &unstructured.Unstructured{
					Object: map[string]any{
						"spec": map[string]any{
							"images": map[string]any{
								"repository": "my.repo",
								"konnectivity": map[string]any{
									"image":   "my-custom-image",
									"version": "v0.0.1",
								},
							},
						},
					},
				},
			},
		}
		assert.Equal(t, "my.repo/my-custom-image:v0.0.1", scope.getKonnectivityAgentImage(kmc))
	})
}

func TestGetKonnectivityAgentPullPolicy(t *testing.T) {
	scope := &kmcScope{}

	t.Run("no k0sConfig returns IfNotPresent", func(t *testing.T) {
		kmc := &km.Cluster{}
		assert.Equal(t, "IfNotPresent", scope.getKonnectivityAgentPullPolicy(kmc))
	})

	t.Run("empty defaultPullPolicy returns IfNotPresent", func(t *testing.T) {
		kmc := &km.Cluster{
			Spec: km.ClusterSpec{
				K0sConfig: &unstructured.Unstructured{
					Object: map[string]any{
						"spec": map[string]any{},
					},
				},
			},
		}
		assert.Equal(t, "IfNotPresent", scope.getKonnectivityAgentPullPolicy(kmc))
	})

	t.Run("default_pull_policy Never is respected", func(t *testing.T) {
		kmc := &km.Cluster{
			Spec: km.ClusterSpec{
				K0sConfig: &unstructured.Unstructured{
					Object: map[string]any{
						"spec": map[string]any{
							"images": map[string]any{
								"default_pull_policy": "Never",
							},
						},
					},
				},
			},
		}
		assert.Equal(t, "Never", scope.getKonnectivityAgentPullPolicy(kmc))
	})

	t.Run("default_pull_policy Always is respected", func(t *testing.T) {
		kmc := &km.Cluster{
			Spec: km.ClusterSpec{
				K0sConfig: &unstructured.Unstructured{
					Object: map[string]any{
						"spec": map[string]any{
							"images": map[string]any{
								"default_pull_policy": "Always",
							},
						},
					},
				},
			},
		}
		assert.Equal(t, "Always", scope.getKonnectivityAgentPullPolicy(kmc))
	})
}

func TestHasNativeIngressKonnectivity(t *testing.T) {
	cases := []struct {
		version string
		native  bool
	}{
		{"v1.35.1+k0s.0", true},
		{"v1.35.1-k0s.0", true},
		{"v1.35.2+k0s.0", true},
		{"v1.36.0+k0s.0", true},
		{"v1.34.1+k0s.0", false},
		{"v1.34.5+k0s.0", false},
		{"v1.27.9-k0s.0", false},
		{"", false}, // defaults to DefaultK0SVersion (old)
		{"not-a-version", false},
	}
	for _, tc := range cases {
		spec := km.ClusterSpec{Version: tc.version}
		assert.Equal(t, tc.native, spec.HasNativeIngressKonnectivity(), "version: %q", tc.version)
	}
}

func TestKubernetesServiceIPFamilyFollowsServiceIP(t *testing.T) {
	tests := []struct {
		name string
		ip   string
		want string
	}{
		{"IPv4", "10.96.0.1", "ipFamilies:\n  - IPv4\n  ipFamilyPolicy: SingleStack"},
		{"IPv6", "fd01::1", "ipFamilies:\n  - IPv6\n  ipFamilyPolicy: SingleStack"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scope := &kmcScope{clusterSettings: clusterSettings{kubernetesServiceIP: tc.ip}}
			kmc := &km.Cluster{Name: "kmc", Namespace: "default", Spec: km.ClusterSpec{Ingress: &km.IngressSpec{APIHost: "api.example.com", Port: 443}}}

			cm, err := scope.generateIngressManifestsConfigMap(kmc)
			require.NoError(t, err)

			svc := cm.Data["3_kube-service.yaml"]
			assert.Contains(t, svc, "clusterIP: "+tc.ip)
			assert.Contains(t, svc, tc.want)
		})
	}
}

func TestReconcileIngress_deployDisabled(t *testing.T) {
	newScope := func(objs ...client.Object) *kmcScope {
		scheme := runtime.NewScheme()
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, networkingv1.AddToScheme(scheme))
		require.NoError(t, km.AddToScheme(scheme))
		return &kmcScope{client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()}
	}
	newCluster := func(deploy bool) *km.Cluster {
		return &km.Cluster{Name: "kmc", Namespace: "default", UID: "cluster-uid", Spec: km.ClusterSpec{
			Service: km.ServiceSpec{Type: corev1.ServiceTypeClusterIP, APIPort: 30443, KonnectivityPort: 30132},
			Ingress: &km.IngressSpec{Deploy: new(deploy), APIHost: "api.example.com", KonnectivityHost: "konnectivity.example.com", Port: 443},
		}}
	}
	ingressNames := func(scope *kmcScope) []string {
		list := &networkingv1.IngressList{}
		require.NoError(t, scope.client.List(t.Context(), list))
		names := []string{}
		for _, ingress := range list.Items {
			names = append(names, ingress.Name)
		}
		return names
	}

	for _, tc := range []struct {
		name          string
		externalOwner client.Object
	}{
		{"deletes the Ingress it created", nil},
		{"deletes the Ingress it created in a remote host cluster", &corev1.ConfigMap{Name: "kmc-root-owner", Namespace: "default", UID: "external-owner-uid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope, kmc := newScope(), newCluster(true)
			scope.externalOwner = tc.externalOwner
			require.NoError(t, scope.reconcileIngress(t.Context(), kmc))
			require.Equal(t, []string{"kmc-kmc"}, ingressNames(scope))
			manifests := kmc.Spec.Manifests

			kmc.Spec.Ingress.Deploy = new(false)
			require.NoError(t, scope.reconcileIngress(t.Context(), kmc))
			assert.Empty(t, ingressNames(scope))
			assert.Equal(t, manifests, kmc.Spec.Manifests, "the workload cluster still uses the ingress hosts")

			require.NoError(t, scope.reconcileIngress(t.Context(), kmc), "nothing left to delete")
		})
	}

	t.Run("keeps an Ingress it didn't create", func(t *testing.T) {
		scope := newScope(&networkingv1.Ingress{Name: "kmc-kmc", Namespace: "default"})
		require.NoError(t, scope.reconcileIngress(t.Context(), newCluster(false)))
		assert.Equal(t, []string{"kmc-kmc"}, ingressNames(scope))
	})
}
