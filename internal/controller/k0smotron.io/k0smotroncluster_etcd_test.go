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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	km "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	apps "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestEtcd_calculateDesiredReplicas(t *testing.T) {
	var tests = []struct {
		cluster *km.Cluster
		want    int32
	}{
		{cluster: &km.Cluster{}, want: 1},
		{cluster: &km.Cluster{Spec: km.ClusterSpec{Replicas: 1}}, want: 1},
		{cluster: &km.Cluster{Spec: km.ClusterSpec{Replicas: 2}}, want: 3},
		{cluster: &km.Cluster{Spec: km.ClusterSpec{Replicas: 3}}, want: 3},
		{cluster: &km.Cluster{Spec: km.ClusterSpec{Replicas: 4}}, want: 5},
		{cluster: &km.Cluster{Spec: km.ClusterSpec{Replicas: 5}}, want: 5},
	}

	for _, tc := range tests {
		t.Run("", func(t *testing.T) {
			got := calculateDesiredEtcdReplicas(tc.cluster)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestEtcd_resourceRequirements(t *testing.T) {
	tests := []struct {
		name    string
		cluster *km.Cluster
		want    func(t *testing.T, resources corev1.ResourceRequirements)
	}{
		{
			name:    "Default - No resources specified",
			cluster: &km.Cluster{}, // No Resources specified
			want: func(t *testing.T, resources corev1.ResourceRequirements) {
				assert.Empty(t, resources.Requests)
				assert.Empty(t, resources.Limits)
			},
		},
		{
			name: "Resources specified - Requests only",
			cluster: &km.Cluster{
				Spec: km.ClusterSpec{
					Storage: km.StorageSpec{Etcd: km.EtcdSpec{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("100m"),
								corev1.ResourceMemory: resource.MustParse("128Mi"),
							},
						},
					}},
				},
			},
			want: func(t *testing.T, resources corev1.ResourceRequirements) {
				assert.Equal(t, resource.MustParse("100m"), *resources.Requests.Cpu())
				assert.Equal(t, resource.MustParse("128Mi"), *resources.Requests.Memory())
				assert.Empty(t, resources.Limits)
			},
		},
		{
			name: "Resources specified - Requests and limits",
			cluster: &km.Cluster{
				Spec: km.ClusterSpec{
					Storage: km.StorageSpec{Etcd: km.EtcdSpec{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("100m"),
								corev1.ResourceMemory: resource.MustParse("128Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("200m"),
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							},
						},
					}},
				},
			},
			want: func(t *testing.T, resources corev1.ResourceRequirements) {
				assert.Equal(t, resource.MustParse("100m"), *resources.Requests.Cpu())
				assert.Equal(t, resource.MustParse("128Mi"), *resources.Requests.Memory())
				assert.Equal(t, resource.MustParse("200m"), *resources.Limits.Cpu())
				assert.Equal(t, resource.MustParse("256Mi"), *resources.Limits.Memory())
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sts := generateEtcdStatefulSet(tc.cluster, nil, 1, "", corev1.IPv4Protocol)
			resources := sts.Spec.Template.Spec.Containers[0].Resources
			tc.want(t, resources)
		})
	}
}

func TestEtcd_readinessProbeUsesReadyz(t *testing.T) {
	sts := generateEtcdStatefulSet(&km.Cluster{}, nil, 1, "", corev1.IPv4Protocol)
	c := sts.Spec.Template.Spec.Containers[0]

	probe := c.ReadinessProbe
	assert.Nil(t, probe.Exec, "the probe must be an httpGet on the metrics listener")
	assert.NotNil(t, probe.HTTPGet)
	assert.Equal(t, "/readyz", probe.HTTPGet.Path)
	assert.Equal(t, etcdMetricsPort, probe.HTTPGet.Port.IntVal)
}

func TestEtcd_defragQuotaFromArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"flag=value form", []string{"--quota-backend-bytes=3221225472"}, "3221225472"},
		{"flag value form", []string{"--quota-backend-bytes", "3221225472"}, "3221225472"},
		{"absent", []string{"--snapshot-count=10000"}, ""},
		{"flag with no value is ignored", []string{"--quota-backend-bytes"}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, argValue(tc.args, "--quota-backend-bytes"))
		})
	}
}

func TestEtcd_primaryIPFamily(t *testing.T) {
	tests := []struct {
		name     string
		families []corev1.IPFamily
		want     corev1.IPFamily
	}{
		{name: "none assigned", want: corev1.IPv4Protocol},
		{name: "IPv4", families: []corev1.IPFamily{corev1.IPv4Protocol}, want: corev1.IPv4Protocol},
		{name: "IPv6", families: []corev1.IPFamily{corev1.IPv6Protocol}, want: corev1.IPv6Protocol},
		{name: "dual-stack, IPv4 first", families: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol}, want: corev1.IPv4Protocol},
		{name: "dual-stack, IPv6 first", families: []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol}, want: corev1.IPv6Protocol},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &corev1.Service{Spec: corev1.ServiceSpec{IPFamilies: tc.families}}
			assert.Equal(t, tc.want, primaryIPFamily(svc))
		})
	}
}

func TestEtcd_followsIPFamily(t *testing.T) {
	kmc := &km.Cluster{
		Name: "kmc", Namespace: "default",
		Spec: km.ClusterSpec{Replicas: 1},
	}

	// The IPv4 values are pinned to the byte. The dns-check command is in the
	// pod template of every etcd StatefulSet on an IPv4 management cluster, and
	// a different one rolls their members when the operator is upgraded.
	ipv4 := struct{ dnsCheck, listen string }{
		dnsCheck: "getent ahostsv4 ${HOSTNAME}.${SVC_NAME}.default.svc",
		listen: "  --listen-peer-urls=https://0.0.0.0:2380 \\\n" +
			"  --listen-client-urls=https://0.0.0.0:2379 \\\n" +
			"  --listen-metrics-urls=http://0.0.0.0:2381 \\\n",
	}

	tests := []struct {
		name         string
		ipFamily     corev1.IPFamily
		wantDNSCheck string
		wantListen   string
	}{
		{name: "IPv4", ipFamily: corev1.IPv4Protocol, wantDNSCheck: ipv4.dnsCheck, wantListen: ipv4.listen},
		{name: "no family", ipFamily: "", wantDNSCheck: ipv4.dnsCheck, wantListen: ipv4.listen},
		{
			name:         "IPv6",
			ipFamily:     corev1.IPv6Protocol,
			wantDNSCheck: "getent ahosts ${HOSTNAME}.${SVC_NAME}.default.svc",
			wantListen: "  --listen-peer-urls=https://[::]:2380 \\\n" +
				"  --listen-client-urls=https://[::]:2379 \\\n" +
				"  --listen-metrics-urls=http://[::]:2381 \\\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			podSpec := generateEtcdStatefulSet(kmc, nil, 1, "", tc.ipFamily).Spec.Template.Spec
			assert.Equal(t, "dns-check", podSpec.InitContainers[0].Name)
			assert.Equal(t, []string{tc.wantDNSCheck}, podSpec.InitContainers[0].Args)

			cm, err := newCertTestScope().generateEtcdConfigMap(kmc, 1, true, tc.ipFamily)
			require.NoError(t, err)
			assert.Contains(t, cm.Data[etcdEntrypointScriptKey], tc.wantListen)
		})
	}
}

func TestEtcd_argsChangeRollsMembers(t *testing.T) {
	kmc := &km.Cluster{
		Name: "kmc", Namespace: "default",
		Spec: km.ClusterSpec{Replicas: 1},
	}
	kmc.Spec.Storage.Etcd.Args = []string{"--quota-backend-bytes=2147483648"}
	sts := generateEtcdStatefulSet(kmc, nil, 1, "abc123", corev1.IPv4Protocol)

	kmc.Spec.Storage.Etcd.Args = []string{"--quota-backend-bytes=4294967296"}
	other := generateEtcdStatefulSet(kmc, nil, 1, "abc123", corev1.IPv4Protocol)

	assert.Equal(t, []string{"--quota-backend-bytes=2147483648"}, sts.Spec.Template.Spec.Containers[0].Args)
	assert.NotEqual(t, sts.Spec.Template, other.Spec.Template)
	assert.Equal(t, []string{"/bin/bash", etcdConfigMountPath + "/" + etcdEntrypointScriptKey}, sts.Spec.Template.Spec.Containers[0].Command)
}

func TestEtcd_entrypointScript(t *testing.T) {
	script, err := renderEtcdEntrypointScript([]string{`"$@"`}, "", "0.0.0.0")
	require.NoError(t, err)
	assert.Regexp(t, `--snapshot-count=10000 \\\n\s+"\$@" \\\n\s+--data-dir=`, script)

	legacy, err := renderEtcdEntrypointScript([]string{"--quota-backend-bytes=4294967296"}, "", "0.0.0.0")
	require.NoError(t, err)
	assert.Contains(t, legacy, "--quota-backend-bytes=4294967296 \\")
}

func TestEtcd_certificateFingerprintAnnotation(t *testing.T) {
	kmc := &km.Cluster{
		Name: "kmc", Namespace: "default",
		Spec: km.ClusterSpec{Replicas: 1},
	}

	sts := generateEtcdStatefulSet(kmc, nil, 1, "abc123", corev1.IPv4Protocol)
	assert.Equal(t, "abc123", sts.Spec.Template.Annotations[certificateFingerprintAnnotation])

	// A different fingerprint must produce a different pod template, which is
	// what makes Kubernetes roll the pods after a renewal.
	other := generateEtcdStatefulSet(kmc, nil, 1, "def456", corev1.IPv4Protocol)
	assert.NotEqual(t,
		sts.Spec.Template.Annotations[certificateFingerprintAnnotation],
		other.Spec.Template.Annotations[certificateFingerprintAnnotation])
}

// TestEtcd_upgradeDoesNotRoll is the regression test for the upgrade-time
// etcd restart: a cluster created by an older k0smotron has an etcd
// StatefulSet whose pod template carries no certificate-fingerprint
// annotation. This mirrors what reconcileEtcdStatefulSet does: it computes
// the effective fingerprint from the existing StatefulSet before calling
// generateEtcdStatefulSet. Since certificates were not renewed this
// reconcile, the generated pod template must carry no annotation, or
// Kubernetes rolls (and potentially loses quorum on) every etcd cluster in
// the fleet for nothing.
func TestEtcd_upgradeDoesNotRoll(t *testing.T) {
	kmc := &km.Cluster{
		Name: "kmc", Namespace: "default",
		Spec: km.ClusterSpec{Replicas: 1},
	}

	// A pre-existing etcd StatefulSet with no fingerprint annotation, as
	// created by a stable operator that predates it.
	existingSts := &apps.StatefulSet{
		Name: kmc.GetEtcdStatefulSetName(), Namespace: kmc.Namespace,
	}

	// certificates were not renewed this reconcile (they are perfectly valid).
	effectiveFingerprint := effectiveCertFingerprint(existingSts, "abc123", false)

	sts := generateEtcdStatefulSet(kmc, existingSts, 1, effectiveFingerprint, corev1.IPv4Protocol)
	_, ok := sts.Spec.Template.Annotations[certificateFingerprintAnnotation]
	assert.False(t, ok, "adopting a pre-existing etcd StatefulSet without a genuine renewal must not stamp the fingerprint, or the upgrade rolls etcd for nothing")
}

func TestEtcd_emptyFingerprintOmitsAnnotation(t *testing.T) {
	kmc := &km.Cluster{
		Name: "kmc", Namespace: "default",
		Spec: km.ClusterSpec{Replicas: 1},
	}

	sts := generateEtcdStatefulSet(kmc, nil, 1, "", corev1.IPv4Protocol)
	_, ok := sts.Spec.Template.Annotations[certificateFingerprintAnnotation]
	assert.False(t, ok, "an empty fingerprint must not add an annotation, so existing clusters do not roll on upgrade")
}

func Test_calculateReplicasToApply(t *testing.T) {
	tests := []struct {
		name                string
		desired             int32
		current             int32
		ready               int32
		isEtcdBootstrapping bool
		want                int32
	}{
		{
			name:                "bootstrapping with no ready replicas",
			desired:             3,
			current:             3,
			ready:               0,
			isEtcdBootstrapping: true,
			want:                3,
		},
		{
			// This state is reached in a very specific scenario during bootstrapping when join configmap has not
			// yet marked the cluster as bootstrapped.
			name:                "bootstrapping with ready replicas",
			desired:             5,
			current:             3,
			ready:               1,
			isEtcdBootstrapping: true,
			want:                3,
		},
		{
			name:                "etcd cluster not ready to be scaled up",
			desired:             5,
			current:             3,
			ready:               1,
			isEtcdBootstrapping: false,
			want:                3,
		},
		{
			name:                "scaled up one by one. One replicas to add -> only one to be applied",
			desired:             4,
			current:             3,
			ready:               3,
			isEtcdBootstrapping: false,
			want:                4,
		},
		{
			name:                "scaled up one by one. Two replicas to add -> only one to be applied",
			desired:             5,
			current:             3,
			ready:               3,
			isEtcdBootstrapping: false,
			want:                4,
		},
		{
			name:                "scaled down not supported",
			desired:             2,
			current:             3,
			ready:               3,
			isEtcdBootstrapping: false,
			want:                3,
		},
		{
			name:                "state reached",
			desired:             3,
			current:             3,
			ready:               3,
			isEtcdBootstrapping: false,
			want:                3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateReplicasToApply(tt.desired, tt.current, tt.ready, tt.isEtcdBootstrapping)
			require.Equal(t, tt.want, got)
		})
	}
}

func Test_isEtcdBootstrapping(t *testing.T) {
	tests := []struct {
		name          string
		sts           *apps.StatefulSet
		joinConfigMap *corev1.ConfigMap
		want          bool
	}{
		{
			name: "etcd cluster not found: nil sts",
			sts:  nil,
			want: true,
		},
		{
			name: "etcd cluster not found: empty sts (go-client case for NotFound)",
			sts:  &apps.StatefulSet{},
			want: true,
		},
		{
			name: "join config map not found",
			sts: &apps.StatefulSet{
				Name: "test",
			},
			joinConfigMap: nil,
			want:          false,
		},
		{
			name: "join config reporting cluster created",
			sts: &apps.StatefulSet{
				Name: "test",
			},
			joinConfigMap: &corev1.ConfigMap{
				Name: "test",
				Data: map[string]string{
					isEtcdBootstrappingKey: "false",
				},
			},
			want: false,
		},
		{
			name: "some members ready, meaning cluster is already created",
			sts: &apps.StatefulSet{
				Name: "test",
				Status: apps.StatefulSetStatus{
					ReadyReplicas: 1,
				},
			},
			joinConfigMap: &corev1.ConfigMap{
				Name: "test",
				Data: map[string]string{
					isEtcdBootstrappingKey: "true",
				},
			},
			want: false,
		},
		{
			name: "etcd is bootstrapping",
			sts: &apps.StatefulSet{
				Name: "test",
				Status: apps.StatefulSetStatus{
					ReadyReplicas: 0,
				},
			},
			joinConfigMap: &corev1.ConfigMap{
				Name: "test",
				Data: map[string]string{
					isEtcdBootstrappingKey: "true",
				},
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isEtcdBootstrapping(tt.sts, tt.joinConfigMap)
			require.Equal(t, tt.want, got)
		})
	}
}
