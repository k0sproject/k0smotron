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

package k0smotronio

import (
	"encoding/json"
	"testing"

	v1beta1km "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta1"
	km "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	"github.com/k0sproject/k0smotron/v2/internal/controller/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func mustMarshal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestClusterReconciler_serviceLabels(t *testing.T) {
	tests := []struct {
		name string
		kmc  *km.Cluster
		want map[string]string
	}{
		{
			name: "when no labels are set on either Cluster on svc",
			kmc: &km.Cluster{
				Name: "test",
				Spec: km.ClusterSpec{},
			},
			want: map[string]string{
				"app":               "k0smotron",
				"cluster":           "test",
				"component":         "cluster",
				util.ComponentLabel: util.ComponentControlPlane,
			},
		},
		{
			name: "when labels are set on only Cluster",
			kmc: &km.Cluster{
				Name: "test",
				Labels: map[string]string{
					"test": "test",
				},
				Spec: km.ClusterSpec{},
			},
			want: map[string]string{
				"app":               "k0smotron",
				"cluster":           "test",
				"component":         "cluster",
				util.ComponentLabel: util.ComponentControlPlane,
				"test":              "test",
			},
		},
		{
			name: "when labels are set on both Cluster and svc",
			kmc: &km.Cluster{
				Name: "test",
				Labels: map[string]string{
					"test": "test",
				},
				Annotations: map[string]string{
					v1beta1km.ServiceAnnotationLabels: mustMarshal(map[string]string{"foo": "bar"}),
				},
				Spec: km.ClusterSpec{},
			},
			want: map[string]string{
				"app":               "k0smotron",
				"cluster":           "test",
				"component":         "cluster",
				util.ComponentLabel: util.ComponentControlPlane,
				"test":              "test",
				"foo":               "bar",
			},
		},
		{
			name: "when same labels is set on both Cluster and svc the svc labels wins",
			kmc: &km.Cluster{
				Name: "test",
				Labels: map[string]string{
					"test": "test",
				},
				Annotations: map[string]string{
					v1beta1km.ServiceAnnotationLabels: mustMarshal(map[string]string{"test": "foobar"}),
				},
				Spec: km.ClusterSpec{},
			},
			want: map[string]string{
				"app":               "k0smotron",
				"cluster":           "test",
				"component":         "cluster",
				util.ComponentLabel: util.ComponentControlPlane,
				"test":              "foobar",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := generateService(tt.kmc)
			got := svc.Labels
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestClusterReconciler_serviceAnnotations(t *testing.T) {
	tests := []struct {
		name string
		kmc  *km.Cluster
		want map[string]string
	}{
		{
			name: "when no annotations are set on either Cluster on svc",
			kmc: &km.Cluster{
				Name: "test",
				Spec: km.ClusterSpec{},
			},
			want: map[string]string{},
		},
		{
			name: "when annotations are set on only Cluster",
			kmc: &km.Cluster{
				Name: "test",
				Annotations: map[string]string{
					"test": "test",
				},
				Spec: km.ClusterSpec{},
			},
			want: map[string]string{
				"test": "test",
			},
		},
		{
			name: "when annotations are set on both Cluster and svc",
			kmc: &km.Cluster{
				Name: "test",
				Annotations: map[string]string{
					"test":                                 "test",
					v1beta1km.ServiceAnnotationAnnotations: mustMarshal(map[string]string{"foo": "bar"}),
				},
				Spec: km.ClusterSpec{},
			},
			want: map[string]string{
				"test":                                 "test",
				v1beta1km.ServiceAnnotationAnnotations: mustMarshal(map[string]string{"foo": "bar"}),
				"foo":                                  "bar",
			},
		},
		{
			name: "when same annotation is set on both Cluster and svc the svc annotation wins",
			kmc: &km.Cluster{
				Name: "test",
				Annotations: map[string]string{
					"test":                                 "test",
					v1beta1km.ServiceAnnotationAnnotations: mustMarshal(map[string]string{"test": "foobar"}),
				},
				Spec: km.ClusterSpec{},
			},
			want: map[string]string{
				"test":                                 "foobar",
				v1beta1km.ServiceAnnotationAnnotations: mustMarshal(map[string]string{"test": "foobar"}),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := generateService(tt.kmc)
			got := svc.Annotations
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestClusterReconciler_serviceLoadBalancerClass(t *testing.T) {
	tests := []struct {
		name string
		kmc  *km.Cluster
		want *string
	}{
		{
			name: "when no loadBalancerClass is set",
			kmc: &km.Cluster{
				Name: "test",
				Spec: km.ClusterSpec{},
			},
			want: nil,
		},
		{
			name: "when loadBalancerClass is set on LoadBalancer service",
			kmc: &km.Cluster{
				Name: "test",
				Annotations: map[string]string{
					v1beta1km.ServiceAnnotationLoadBalancerClass: mustMarshal("class1"),
				},
				Spec: km.ClusterSpec{
					Service: km.ServiceSpec{
						Type: v1.ServiceTypeLoadBalancer,
					},
				},
			},
			want: new("class1"),
		},
		{
			name: "when loadBalancerClass is set on non LoadBalancer service",
			kmc: &km.Cluster{
				Name: "test",
				Annotations: map[string]string{
					v1beta1km.ServiceAnnotationLoadBalancerClass: mustMarshal("class1"),
				},
				Spec: km.ClusterSpec{
					Service: km.ServiceSpec{
						Type: v1.ServiceTypeClusterIP,
					},
				},
			},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := generateService(tt.kmc)
			got := svc.Spec.LoadBalancerClass
			assert.Equal(t, tt.want, got)
		})
	}
}

// With a remote host cluster, scope.client points at a cluster that has no Cluster
// object (the scheme here does not even register the type), so the load balancer
// address must only be set in memory and persisted by the reconciler's patch helper.
func TestReconcileServicesLoadBalancerAddressWithRemoteHost(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))

	kmc := &km.Cluster{Name: "demo", Namespace: "default", Spec: km.ClusterSpec{
		Service: km.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, APIPort: 6443, KonnectivityPort: 8132},
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&v1.Service{
		Name: kmc.GetLoadBalancerServiceName(), Namespace: "default",
		Status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "203.0.113.10"}}}},
	}).Build()
	scope := &kmcScope{client: c}

	require.NoError(t, scope.reconcileServices(t.Context(), kmc))
	assert.Equal(t, "203.0.113.10", kmc.Spec.ExternalAddress)
}
