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
package v1beta2

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func TestClusterValidator_validateVersionSuffix(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    admission.Warnings
	}{
		{
			name:    "version without k0s suffix",
			version: "v1.23.4",
			want:    admission.Warnings{"The specified version 'v1.23.4' requires a k0s suffix (k0s.<number>). Using 'v1.23.4-k0s.0' instead."},
		},
		{
			name:    "version with k0s suffix",
			version: "v1.23.4-k0s.2",
			want:    admission.Warnings{},
		},
		{
			name:    "empty version",
			version: "",
			want:    admission.Warnings{},
		},
		{
			name:    "version with +k0s. suffix",
			version: "v1.23.4+k0s.2",
			want:    admission.Warnings{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c ClusterValidator
			require.Equal(t, tt.want, c.validateVersionSuffix(tt.version))
		})
	}
}

func TestValidateEtcdVersionUpgrade(t *testing.T) {
	tests := []struct {
		name        string
		oldImage    string
		newImage    string
		wantError   bool
		wantWarning bool
	}{
		{
			name:     "same version",
			oldImage: "quay.io/k0sproject/etcd:v3.5.13",
			newImage: "quay.io/k0sproject/etcd:v3.5.13",
		},
		{
			name:     "one minor version upgrade",
			oldImage: "quay.io/k0sproject/etcd:v3.5.13",
			newImage: "quay.io/k0sproject/etcd:v3.6.0",
		},
		{
			name:     "patch version upgrade",
			oldImage: "quay.io/k0sproject/etcd:v3.5.13",
			newImage: "quay.io/k0sproject/etcd:v3.5.14",
		},
		{
			name:     "downgrade is not blocked by this check",
			oldImage: "quay.io/k0sproject/etcd:v3.6.0",
			newImage: "quay.io/k0sproject/etcd:v3.5.13",
		},
		{
			name:      "skipping a minor version is rejected",
			oldImage:  "quay.io/k0sproject/etcd:v3.5.13",
			newImage:  "quay.io/k0sproject/etcd:v3.7.1",
			wantError: true,
		},
		{
			name:        "unparsable old tag skips the check with a warning",
			oldImage:    "quay.io/k0sproject/etcd:latest",
			newImage:    "quay.io/k0sproject/etcd:v3.7.1",
			wantWarning: true,
		},
		{
			name:        "unparsable new tag skips the check with a warning",
			oldImage:    "quay.io/k0sproject/etcd:v3.5.13",
			newImage:    "quay.io/k0sproject/etcd:latest",
			wantWarning: true,
		},
		{
			name:        "custom image without a tag skips the check with a warning",
			oldImage:    "myregistry.example.com:5000/etcd",
			newImage:    "myregistry.example.com:5000/etcd",
			wantWarning: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warnings, err := validateEtcdVersionUpgrade(tt.oldImage, tt.newImage)
			if tt.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tt.wantWarning {
				require.NotEmpty(t, warnings)
			} else {
				require.Empty(t, warnings)
			}
		})
	}
}

func TestCluster_ValidateCertificates(t *testing.T) {
	dur := func(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }

	tests := []struct {
		name        string
		certs       *CertificatesSpec
		wantErr     bool
		errContains string
	}{
		{name: "nil is valid", certs: nil},
		{name: "defaults are valid", certs: &CertificatesSpec{
			Duration: dur(8760 * time.Hour), RenewBefore: dur(720 * time.Hour)}},
		{
			name:        "renewBefore equal to duration is rejected",
			certs:       &CertificatesSpec{Duration: dur(48 * time.Hour), RenewBefore: dur(48 * time.Hour)},
			wantErr:     true,
			errContains: "renewBefore must be less than duration",
		},
		{
			name:        "renewBefore greater than duration is rejected",
			certs:       &CertificatesSpec{Duration: dur(24 * time.Hour), RenewBefore: dur(48 * time.Hour)},
			wantErr:     true,
			errContains: "renewBefore must be less than duration",
		},
		{
			name:        "zero duration is rejected",
			certs:       &CertificatesSpec{Duration: dur(0), RenewBefore: dur(time.Hour)},
			wantErr:     true,
			errContains: "duration must be positive",
		},
		{
			name:        "zero renewBefore is rejected",
			certs:       &CertificatesSpec{Duration: dur(48 * time.Hour), RenewBefore: dur(0)},
			wantErr:     true,
			errContains: "renewBefore must be positive",
		},
		{
			name:        "negative renewBefore is rejected",
			certs:       &CertificatesSpec{Duration: dur(48 * time.Hour), RenewBefore: dur(-time.Hour)},
			wantErr:     true,
			errContains: "renewBefore must be positive",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateCertificates(&ClusterSpec{Certificates: tc.certs})
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errContains)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestValidateService(t *testing.T) {
	for _, tc := range []struct {
		name         string
		spec         *ServiceSpec
		wantErr      string
		wantWarnings []string
	}{
		{name: "nil", spec: nil},
		{name: "unset ports", spec: &ServiceSpec{Type: corev1.ServiceTypeClusterIP}},
		{name: "clusterip ok", spec: &ServiceSpec{Type: corev1.ServiceTypeClusterIP, APIPort: 443, KonnectivityPort: 8132}},
		{name: "port too high", spec: &ServiceSpec{Type: corev1.ServiceTypeClusterIP, APIPort: 70000}, wantErr: "1-65535"},
		{name: "negative port", spec: &ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, KonnectivityPort: -1}, wantErr: "1-65535"},
		{name: "same ports", spec: &ServiceSpec{Type: corev1.ServiceTypeClusterIP, APIPort: 6443, KonnectivityPort: 6443}, wantErr: "must be different"},
		{name: "nodeport lower bound", spec: &ServiceSpec{Type: corev1.ServiceTypeNodePort, APIPort: 30000, KonnectivityPort: 30001}},
		{name: "nodeport upper bound", spec: &ServiceSpec{Type: corev1.ServiceTypeNodePort, APIPort: 32767, KonnectivityPort: 32766}},
		{name: "nodeport api out of range", spec: &ServiceSpec{Type: corev1.ServiceTypeNodePort, APIPort: 6443, KonnectivityPort: 30132}, wantWarnings: []string{"service.apiPort 6443"}},
		{name: "nodeport konnectivity out of range", spec: &ServiceSpec{Type: corev1.ServiceTypeNodePort, APIPort: 30443, KonnectivityPort: 32768}, wantWarnings: []string{"service.konnectivityPort 32768"}},
		{name: "clusterip out of nodeport range", spec: &ServiceSpec{Type: corev1.ServiceTypeClusterIP, APIPort: 6443, KonnectivityPort: 8132}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings, err := validateService(tc.spec)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, warnings, len(tc.wantWarnings))
			for i, w := range tc.wantWarnings {
				require.Contains(t, warnings[i], w)
			}
		})
	}
}

func TestClusterDefaulter_Version(t *testing.T) {
	defaulter := ClusterDefaulter{DefaultVersion: func(context.Context) string { return "v1.38.1+k0s.0" }}

	tests := []struct {
		name       string
		defaulter  ClusterDefaulter
		operation  admissionv1.Operation
		oldVersion string
		version    string
		want       string
	}{
		{"create without resolver uses built-in default", ClusterDefaulter{}, admissionv1.Create, "", "", DefaultK0SVersion},
		{"create uses resolved version", defaulter, admissionv1.Create, "", "", "v1.38.1+k0s.0"},
		{"create keeps given version", defaulter, admissionv1.Create, "", "v1.36.2+k0s.0", "v1.36.2+k0s.0"},
		{"update keeps previous version", defaulter, admissionv1.Update, "v1.37.3+k0s.0", "", "v1.37.3+k0s.0"},
		{"update without previous version uses built-in default", defaulter, admissionv1.Update, "", "", DefaultK0SVersion},
		{"update keeps given version", defaulter, admissionv1.Update, "v1.37.3+k0s.0", "v1.38.1+k0s.0", "v1.38.1+k0s.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldRaw, err := json.Marshal(&Cluster{Spec: ClusterSpec{Version: tt.oldVersion}})
			require.NoError(t, err)
			req := admission.Request{
				Operation: tt.operation,
				OldObject: runtime.RawExtension{Raw: oldRaw},
			}
			ctx := admission.NewContextWithRequest(context.Background(), req)

			kmc := &Cluster{Spec: ClusterSpec{Version: tt.version}}
			require.NoError(t, tt.defaulter.Default(ctx, kmc))
			require.Equal(t, tt.want, kmc.Spec.Version)
		})
	}
}
