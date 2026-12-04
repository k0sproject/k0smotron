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
	"os"
	"os/exec"
	"strings"
	"testing"

	km "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGetControllerFlags(t *testing.T) {
	tests := []struct {
		name   string
		kmc    km.Cluster
		result string
	}{
		{
			"Undefined flags must not panic",
			km.Cluster{},
			"--config=/etc/k0s/k0s.yaml --enable-dynamic-config",
		},
		{
			"Empty flags",
			km.Cluster{Spec: km.ClusterSpec{ControlPlaneFlags: []string{}}},
			"--config=/etc/k0s/k0s.yaml --enable-dynamic-config",
		},
		{
			"Multiple flags",
			km.Cluster{Spec: km.ClusterSpec{ControlPlaneFlags: []string{"--foo=bar", "--bar=baz"}}},
			"--foo=bar --bar=baz --config=/etc/k0s/k0s.yaml --enable-dynamic-config",
		},
		{
			"Override dynamic config",
			km.Cluster{Spec: km.ClusterSpec{ControlPlaneFlags: []string{"--enable-dynamic-config=false"}}},
			"--enable-dynamic-config=false --config=/etc/k0s/k0s.yaml",
		},
		{
			"Override config path",
			km.Cluster{Spec: km.ClusterSpec{ControlPlaneFlags: []string{"--config=/custom/path"}}},
			"--config=/custom/path --enable-dynamic-config",
		},
	}

	for _, test := range tests {
		assert.Equal(t, test.result, getControllerFlags(&test.kmc), test.name)
	}
}

func TestKineDataSourceURLSubstitution(t *testing.T) {
	if _, err := exec.LookPath("sed"); err != nil {
		t.Skip("sed command not available, skipping test")
	}

	tests := []struct {
		name                 string
		kineDataSourceURL    string
		expectedSubstitution string
	}{
		{
			name:                 "URL without ampersands",
			kineDataSourceURL:    "postgres://user:pass@host:5432/db?sslmode=disable",
			expectedSubstitution: "postgres://user:pass@host:5432/db?sslmode=disable",
		},
		{
			name:                 "URL with single ampersand",
			kineDataSourceURL:    "postgres://user:pass@host:5432/db?param1=value1&param2=value2",
			expectedSubstitution: "postgres://user:pass@host:5432/db?param1=value1&param2=value2",
		},
		{
			name:                 "URL with multiple ampersands",
			kineDataSourceURL:    "postgres://user:pass@host:5432/db?param1=value1&param2=value2&param3=value3",
			expectedSubstitution: "postgres://user:pass@host:5432/db?param1=value1&param2=value2&param3=value3",
		},
		{
			name:                 "URL with ampersand in password",
			kineDataSourceURL:    "postgres://user:pa&ss@host:5432/db",
			expectedSubstitution: "postgres://user:pa&ss@host:5432/db",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kmc := &km.Cluster{
				Name:      "test-cluster",
				Namespace: "default",
				Spec: km.ClusterSpec{
					Service: km.ServiceSpec{
						APIPort: 6443,
					},
					Storage: km.StorageSpec{Kine: km.KineSpec{DataSourceURL: tc.kineDataSourceURL}},
				},
			}

			scheme := runtime.NewScheme()
			require.NoError(t, km.AddToScheme(scheme))

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(kmc).
				Build()

			scope := &kmcScope{
				client: client,
			}

			cm, err := scope.generateControlPlaneEntrypointCM(kmc)
			require.NoError(t, err)

			entrypointScript := cm.Data["k0smotron-entrypoint.sh"]

			lines := strings.Split(entrypointScript, "\n")
			var printfLine, sedLine string
			for _, line := range lines {
				line = strings.TrimSpace(line)
				if strings.Contains(line, "escaped_url=$(printf") && strings.Contains(line, "K0SMOTRON_KINE_DATASOURCE_URL") {
					printfLine = line
				}
				if strings.Contains(line, "sedi") && strings.Contains(line, "$escaped_url") {
					sedLine = line
				}
			}
			require.NotEmpty(t, printfLine, "printf command not found in entrypoint script")
			require.NotEmpty(t, sedLine, "sedi command not found in entrypoint script")

			testK0sConfig := `apiVersion: k0s.k0sproject.io/v1beta1
kind: ClusterConfig
metadata:
  name: k0s
spec:
  storage:
    type: kine
    kine:
      dataSource: ` + kineDataSourceURLPlaceholder + `
  api:
    port: 6443`

			tmpFile, err := os.CreateTemp(t.TempDir(), "k0s-test-*.yaml")
			require.NoError(t, err)

			_, err = tmpFile.WriteString(testK0sConfig)
			require.NoError(t, err)
			require.NoError(t, tmpFile.Close())

			t.Setenv("K0SMOTRON_KINE_DATASOURCE_URL", tc.kineDataSourceURL)

			actualSediCmd := strings.Replace(sedLine, "/etc/k0s/k0s.yaml", tmpFile.Name(), 1)

			combinedScript := universalSedInplace + "\n" + printfLine + "\n" + actualSediCmd

			cmd := exec.Command("sh", "-c", combinedScript)
			cmd.Env = append(os.Environ(), "K0SMOTRON_KINE_DATASOURCE_URL="+tc.kineDataSourceURL)

			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Logf("Combined script: %s", combinedScript)
				t.Logf("Script output: %s", string(output))
			}
			require.NoError(t, err, "Shell script failed: %s", string(output))

			modifiedContent, err := os.ReadFile(tmpFile.Name())
			require.NoError(t, err)

			modifiedStr := string(modifiedContent)
			assert.Contains(t, modifiedStr, tc.expectedSubstitution,
				"Expected URL %q not found in modified config", tc.expectedSubstitution)
			assert.NotContains(t, modifiedStr, kineDataSourceURLPlaceholder,
				"Placeholder should be completely replaced")
		})
	}
}

func TestK0sVersionAtLeast(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    bool
	}{
		{"empty", "", false},
		{"invalid", "not-a-version", false},
		{"older", "v1.36.2+k0s.0", false},
		{"older with dash suffix", "v1.36.2-k0s.0", false},
		{"older without suffix", "v1.36.0", false},
		{"exact", "v1.37.0", false},
		{"exact with plus suffix", "v1.37.0+k0s.0", false},
		{"exact with dash suffix", "v1.37.0-k0s.0", false},
		{"newer", "v1.38.1+k0s.1", true},
		{"boundary with plus suffix", "v1.37.1+k0s.0", true},
		{"boundary with dash suffix", "v1.37.1-k0s.0", true},
		{"boundary without suffix", "v1.37.1", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, k0sVersionAtLeast(tt.version, minVersionWithoutSetcap))
		})
	}
}

func TestNatsClusterListenFollowsIPFamily(t *testing.T) {
	dualStack := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"network": map[string]any{"dualStack": map[string]any{"enabled": true}}},
	}}

	tests := []struct {
		name        string
		serviceCIDR string
		k0sConfig   *unstructured.Unstructured
		want        string
		notWant     string
	}{
		{"IPv4", "10.96.0.0/12", nil, `echo "  listen: 0.0.0.0:6222"`, "[::]"},
		{"IPv6 single-stack", "fd01::/108", nil, `echo '  listen: "[::]:6222"'`, "0.0.0.0:6222"},
		{"dual-stack with IPv4 primary", "10.96.0.0/12", dualStack, `echo '  listen: "[::]:6222"'`, "0.0.0.0:6222"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kmc := &km.Cluster{Name: "test-cluster", Namespace: "default", Spec: km.ClusterSpec{K0sConfig: tc.k0sConfig}}

			scheme := runtime.NewScheme()
			require.NoError(t, km.AddToScheme(scheme))
			scope := &kmcScope{
				client:          fake.NewClientBuilder().WithScheme(scheme).WithObjects(kmc).Build(),
				clusterSettings: clusterSettings{serviceCIDR: tc.serviceCIDR},
			}

			cm, err := scope.generateControlPlaneEntrypointCM(kmc)
			require.NoError(t, err)

			script := cm.Data["k0smotron-entrypoint.sh"]
			assert.Contains(t, script, tc.want)
			assert.NotContains(t, script, tc.notWant)
		})
	}
}
