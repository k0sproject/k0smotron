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
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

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

func TestGetDefaultPullPolicy(t *testing.T) {
	scope := &kmcScope{}

	t.Run("no k0sConfig returns IfNotPresent", func(t *testing.T) {
		kmc := &km.Cluster{}
		assert.Equal(t, "IfNotPresent", scope.getDefaultPullPolicy(kmc))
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
		assert.Equal(t, "IfNotPresent", scope.getDefaultPullPolicy(kmc))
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
		assert.Equal(t, "Never", scope.getDefaultPullPolicy(kmc))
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
		assert.Equal(t, "Always", scope.getDefaultPullPolicy(kmc))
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

func TestHAProxyDaemonSetImage(t *testing.T) {
	tests := []struct {
		name       string
		image      string
		k0sConfig  *unstructured.Unstructured
		wantImage  string
		wantPolicy string
	}{
		{
			name:       "default image and pull policy",
			wantImage:  `image: "haproxy:2.8"`,
			wantPolicy: `imagePullPolicy: "IfNotPresent"`,
		},
		{
			name:       "image pinned by digest from a mirror",
			image:      "registry.example.com:5000/mirror/haproxy:2.8.16@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			wantImage:  `image: "registry.example.com:5000/mirror/haproxy:2.8.16@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`,
			wantPolicy: `imagePullPolicy: "IfNotPresent"`,
		},
		{
			name:  "pull policy follows the k0s default_pull_policy",
			image: "registry.example.com/haproxy:3.2",
			k0sConfig: &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{"images": map[string]any{"default_pull_policy": "Never"}},
			}},
			wantImage:  `image: "registry.example.com/haproxy:3.2"`,
			wantPolicy: `imagePullPolicy: "Never"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scope := &kmcScope{clusterSettings: clusterSettings{kubernetesServiceIP: "10.96.0.1"}}
			kmc := &km.Cluster{Name: "kmc", Namespace: "default", Spec: km.ClusterSpec{
				K0sConfig: tc.k0sConfig,
				Ingress:   &km.IngressSpec{APIHost: "api.example.com", Port: 443, HAProxyImage: tc.image},
			}}

			cm, err := scope.generateIngressManifestsConfigMap(kmc)
			require.NoError(t, err)

			ds := cm.Data["2_haproxy-ds.yaml"]
			assert.Contains(t, ds, tc.wantImage)
			assert.Contains(t, ds, tc.wantPolicy)

			var parsed appsv1.DaemonSet
			require.NoError(t, yaml.UnmarshalStrict([]byte(ds), &parsed))
			require.Len(t, parsed.Spec.Template.Spec.Containers, 1)
			assert.Equal(t, getHAProxyImage(kmc), parsed.Spec.Template.Spec.Containers[0].Image)
		})
	}
}
