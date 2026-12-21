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
	"context"
	"crypto/x509"
	"encoding/pem"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/cluster-api/util/secret"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	km "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
)

// leafCert returns the certificate stored in the "tls.crt" key of the named Secret.
func leafCert(t *testing.T, c client.Client, namespace, name string) *x509.Certificate {
	t.Helper()
	s := &corev1.Secret{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, s))
	block, _ := pem.Decode(s.Data["tls.crt"])
	require.NotNil(t, block, "secret %s has no certificate", name)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}

func assertHasLoopbackIPs(t *testing.T, cert *x509.Certificate) {
	t.Helper()
	var ips []string
	for _, ip := range cert.IPAddresses {
		ips = append(ips, ip.String())
	}
	assert.Contains(t, ips, "127.0.0.1")
	assert.Contains(t, ips, net.IPv6loopback.String(), "the IPv6 loopback must be a SAN so IPv6-only clusters can connect to localhost")
}

func caSecret(kmcName, purpose string, certPEM, keyPEM []byte) *corev1.Secret {
	return &corev1.Secret{
		Name: secret.Name(kmcName, secret.Purpose(purpose)), Namespace: "default",
		Data: map[string][]byte{"tls.crt": certPEM, "tls.key": keyPEM},
	}
}

func TestEtcdCertificatesIncludeIPv6Loopback(t *testing.T) {
	caCertPEM, caKeyPEM := testCA(t, time.Now().Add(10*365*24*time.Hour))
	scope := newCertTestScope(caSecret("kmc", string(secret.EtcdCA), caCertPEM, caKeyPEM))
	kmc := &km.Cluster{Name: "kmc", Namespace: "default", UID: "uid"}

	_, err := scope.ensureEtcdCertificates(context.Background(), kmc)
	require.NoError(t, err)

	for _, purpose := range []string{"etcd-server", "etcd-peer", "apiserver-etcd-client"} {
		assertHasLoopbackIPs(t, leafCert(t, scope.client, "default", secret.Name("kmc", secret.Purpose(purpose))))
	}
}

func TestHAProxyCertificateIncludesIPv6Loopback(t *testing.T) {
	caCertPEM, caKeyPEM := testCA(t, time.Now().Add(10*365*24*time.Hour))
	scope := newCertTestScope(caSecret("kmc", string(secret.ClusterCA), caCertPEM, caKeyPEM))
	kmc := &km.Cluster{Name: "kmc", Namespace: "default", UID: "uid"}

	_, err := scope.ensureHAProxyCerts(context.Background(), kmc)
	require.NoError(t, err)

	assertHasLoopbackIPs(t, leafCert(t, scope.client, "default", secret.Name("kmc", secret.Purpose("ingress-haproxy"))))
}

func TestGenSANsIncludesIPv6Loopback(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	kmc := &km.Cluster{Name: "kmc", Namespace: "default"}
	kmc.Spec.Service.Type = corev1.ServiceTypeClusterIP
	kmc.Spec.Ingress = &km.IngressSpec{APIHost: "api.example.com", Port: 443}
	svc := &corev1.Service{Name: kmc.GetServiceName(), Namespace: "default"}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(svc).Build()

	sans, err := genSANs(t.Context(), kmc, c)
	require.NoError(t, err)
	assert.Contains(t, sans, "127.0.0.1")
	assert.Contains(t, sans, "::1")

	// The local proxy SANs are only needed when an API host is set.
	kmc.Spec.Ingress.APIHost = ""
	sans, err = genSANs(t.Context(), kmc, c)
	require.NoError(t, err)
	assert.NotContains(t, sans, "::1")
}

func TestHAProxyBackendBracketsIPv6Host(t *testing.T) {
	tests := []struct {
		name    string
		apiHost string
		want    string
	}{
		{"IPv4", "10.0.0.1", "server kube_api 10.0.0.1:443 ssl verify required ca-file /etc/haproxy/certs/ca.crt sni str(10.0.0.1)"},
		{"hostname", "api.example.com", "server kube_api api.example.com:443 ssl verify required ca-file /etc/haproxy/certs/ca.crt sni str(api.example.com)"},
		{"IPv6", "fd00::1", "server kube_api [fd00::1]:443 ssl verify required ca-file /etc/haproxy/certs/ca.crt sni str(fd00::1)"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kmc := &km.Cluster{Name: "kmc", Namespace: "default"}
			kmc.Spec.Ingress = &km.IngressSpec{APIHost: tc.apiHost, Port: 443}

			cm, err := (&kmcScope{}).generateIngressManifestsConfigMap(kmc)
			require.NoError(t, err)

			assert.Contains(t, cm.Data["1_haproxy-configmap.yaml"], tc.want)
		})
	}
}
