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
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestComputeDownloadURLPatch(t *testing.T) {
	template := func(apiVersion, url string) runtime.RawExtension {
		spec := `{}`
		if url != "" {
			spec = `{"downloadURL":"` + url + `"}`
		}
		return runtime.RawExtension{Raw: []byte(`{"apiVersion":"` + apiVersion + `","kind":"K0sWorkerConfigTemplate","spec":{"template":{"spec":` + spec + `}}}`)}
	}
	fields := []string{"spec", "template", "spec", "downloadURL"}
	k0s := "bootstrap.cluster.x-k8s.io/v1beta2"

	tests := []struct {
		name             string
		current, desired runtime.RawExtension
		want             string
	}{
		{name: "changed", current: template(k0s, "https://a"), desired: template(k0s, "https://b"),
			want: `[{"op":"replace","path":"/spec/template/spec/downloadURL","value":"https://b"}]`},
		{name: "added", current: template(k0s, ""), desired: template(k0s, "https://b"),
			want: `[{"op":"add","path":"/spec/template/spec/downloadURL","value":"https://b"}]`},
		{name: "removed", current: template(k0s, "https://a"), desired: template(k0s, ""),
			want: `[{"op":"remove","path":"/spec/template/spec/downloadURL"}]`},
		{name: "unchanged", current: template(k0s, "https://a"), desired: template(k0s, "https://a")},
		{name: "not a k0s bootstrap object", current: template("other.io/v1", "https://a"), desired: template("other.io/v1", "https://b")},
		{name: "missing bootstrap object", desired: template(k0s, "https://b")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patch, err := computeDownloadURLPatch(tt.current, tt.desired, fields...)
			require.NoError(t, err)
			if tt.want == "" {
				require.Nil(t, patch)
				return
			}
			require.JSONEq(t, tt.want, string(patch))
		})
	}
}

func TestAreControlPlaneReplicasRunningVersion(t *testing.T) {
	controlPlane := func(specVersion, statusVersion string, replicas, upToDate, available int64) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{"version": specVersion, "replicas": replicas},
			"status": map[string]any{
				"version":           statusVersion,
				"replicas":          replicas,
				"upToDateReplicas":  upToDate,
				"availableReplicas": available,
			},
		}}
	}

	tests := []struct {
		name          string
		controlPlane  *unstructured.Unstructured
		workerVersion string
		ready         bool
	}{
		{name: "controllers not upgraded yet", controlPlane: controlPlane("v1.37.2+k0s.1", "v1.36.3+k0s.1", 3, 0, 3), workerVersion: "v1.37.2+k0s.1"},
		{name: "recreate one replica short", controlPlane: controlPlane("v1.37.2+k0s.1", "v1.37.2+k0s.1", 3, 2, 2), workerVersion: "v1.37.2+k0s.1"},
		{name: "control plane rolling out to a newer version", controlPlane: controlPlane("v1.38.0+k0s.0", "v1.37.2+k0s.1", 3, 0, 3), workerVersion: "v1.37.2+k0s.1"},
		{name: "no status.version", controlPlane: controlPlane("v1.37.2+k0s.1", "", 3, 3, 3), workerVersion: "v1.37.2+k0s.1"},
		{name: "control plane upgraded", controlPlane: controlPlane("v1.37.2+k0s.1", "v1.37.2+k0s.1", 3, 3, 3), workerVersion: "v1.37.2+k0s.1", ready: true},
		{name: "worker older than control plane", controlPlane: controlPlane("v1.37.2+k0s.1", "v1.37.2+k0s.1", 3, 3, 3), workerVersion: "v1.36.3+k0s.1", ready: true},
		{name: "versions in dash format", controlPlane: controlPlane("v1.37.2-k0s.1", "v1.37.2+k0s.1", 3, 3, 3), workerVersion: "v1.37.2-k0s.1", ready: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ready, reason, err := areControlPlaneReplicasRunningVersion(tt.controlPlane, tt.workerVersion)
			require.NoError(t, err)
			require.Equal(t, tt.ready, ready, reason)
		})
	}
}
