//go:build envtest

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
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	clientcmdlatest "k8s.io/client-go/tools/clientcmd/api/latest"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/certs"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/kubeconfig"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/secret"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/source"

	autopilot "github.com/k0sproject/k0s/pkg/apis/autopilot/v1beta2"
	bootstrapv2 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	kubeadmConfig "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
)

func TestReconcileReturnErrorWhenOwnerClusterIsMissing(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-return-error-cluster-owner-missing")
	require.NoError(t, err)

	cluster, kcp, gmt := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, kcp))
	require.NoError(t, testEnv.Create(ctx, gmt))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, gmt, cluster, ns)

	r := &K0sController{
		Client:              testEnv,
		APIReader:           testEnv.GetAPIReader(),
		SecretCachingClient: secretCachingClient,
		ClusterCache:        clustercache.NewFakeClusterCache(fake.NewClientBuilder().Build(), client.ObjectKey{Name: cluster.Name, Namespace: cluster.Namespace}),
	}

	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(kcp)})
	require.Error(t, err)
	require.NoError(t, testEnv.CleanupAndWait(ctx, cluster))

	require.Eventually(t, func() bool {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(kcp)})
		return err != nil
	}, 5*time.Second, 100*time.Millisecond)
}

func TestReconcileNoK0sControlPlane(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-no-control-plane")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(cluster, ns)

	r := &K0sController{
		Client:    testEnv,
		APIReader: testEnv.GetAPIReader(),
	}

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(kcp)})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
}

// requirePausedCondition reads the control plane back and checks the condition the
// contract asks providers to surface. The read is uncached, since the reconcile patches the
// condition and a cached read can still answer from before that patch.
func requirePausedCondition(t *testing.T, kcp *cpv1beta2.K0sControlPlane, want metav1.ConditionStatus) {
	t.Helper()

	seen := &cpv1beta2.K0sControlPlane{}
	require.NoError(t, testEnv.GetAPIReader().Get(ctx, util.ObjectKey(kcp), seen))

	cond := conditions.Get(seen, clusterv1.PausedCondition)
	require.NotNil(t, cond, "the paused condition is declared, so it has to be set")
	require.Equal(t, want, cond.Status)
}

func TestReconcilePausedCluster(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-paused-cluster")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)

	// Cluster 'paused'.
	cluster.Spec.Paused = new(true)

	require.NoError(t, testEnv.Create(ctx, cluster))
	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	r := &K0sController{
		Client:    testEnv,
		APIReader: testEnv.GetAPIReader(),
	}

	// Both reads go through the cached client, and a reconcile that misses either one
	// returns without doing anything, which reads as a failed assertion rather than a wait.
	require.Eventually(t, func() bool {
		seen := &clusterv1.Cluster{}
		if err := testEnv.Get(ctx, util.ObjectKey(cluster), seen); err != nil {
			return false
		}
		if !ptr.Deref(seen.Spec.Paused, false) {
			return false
		}

		return testEnv.Get(ctx, util.ObjectKey(kcp), &cpv1beta2.K0sControlPlane{}) == nil
	}, 10*time.Second, 100*time.Millisecond)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(kcp)})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	requirePausedCondition(t, kcp, metav1.ConditionTrue)
}

func TestReconcilePausedK0sControlPlane(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-paused-k0scontrolplane")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	// K0sControlPlane with 'paused' annotation.
	kcp.Annotations = map[string]string{"cluster.x-k8s.io/paused": "true"}

	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	r := &K0sController{
		Client:    testEnv,
		APIReader: testEnv.GetAPIReader(),
	}

	// The control plane is read first and the owner after it, both through the cached
	// client, so a reconcile before either lands returns having done nothing.
	require.Eventually(t, func() bool {
		if err := testEnv.Get(ctx, util.ObjectKey(kcp), &cpv1beta2.K0sControlPlane{}); err != nil {
			return false
		}

		return testEnv.Get(ctx, util.ObjectKey(cluster), &clusterv1.Cluster{}) == nil
	}, 10*time.Second, 100*time.Millisecond)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(kcp)})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	requirePausedCondition(t, kcp, metav1.ConditionTrue)

	// Unpausing has to clear it, or the object stays paused in status forever.
	require.NoError(t, testEnv.Get(ctx, util.ObjectKey(kcp), kcp))
	kcp.Annotations = nil
	require.NoError(t, testEnv.Update(ctx, kcp))

	require.Eventually(t, func() bool {
		seen := &cpv1beta2.K0sControlPlane{}
		if err := testEnv.Get(ctx, util.ObjectKey(kcp), seen); err != nil {
			return false
		}

		return len(seen.Annotations) == 0
	}, 10*time.Second, 100*time.Millisecond)

	// The helper patches the flip and asks to be called again, so this reconcile
	// stops right after clearing the condition rather than going on.
	result, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(kcp)})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	requirePausedCondition(t, kcp, metav1.ConditionFalse)
}

func TestReconcileTunneling(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-tunneling")
	require.NoError(t, err)

	node := createNode()
	require.NoError(t, testEnv.Create(ctx, node))

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	kcp.Spec.K0sConfigSpec = bootstrapv2.K0sConfigSpec{
		Tunneling: bootstrapv2.TunnelingSpec{
			Enabled: true,
		},
	}
	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns, node)

	clientSet, err := kubernetes.NewForConfig(testEnv.Config)
	require.NoError(t, err)

	r := &K0sController{
		Client:              testEnv,
		APIReader:           testEnv.GetAPIReader(),
		ClientSet:           clientSet,
		SecretCachingClient: secretCachingClient,
	}
	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}
	err = r.reconcileTunneling(ctx, &controlplane)
	require.NoError(t, err)

	frpToken, err := clientSet.CoreV1().Secrets(ns.Name).Get(ctx, fmt.Sprintf(FRPTokenNameTemplate, cluster.Name), metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, metav1.IsControlledBy(frpToken, kcp))

	frpCM, err := clientSet.CoreV1().ConfigMaps(ns.Name).Get(ctx, fmt.Sprintf(FRPConfigMapNameTemplate, kcp.GetName()), metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, metav1.IsControlledBy(frpCM, kcp))

	frpDeploy, err := clientSet.AppsV1().Deployments(ns.Name).Get(ctx, fmt.Sprintf(FRPDeploymentNameTemplate, kcp.GetName()), metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, metav1.IsControlledBy(frpDeploy, kcp))

	frpService, err := clientSet.CoreV1().Services(ns.Name).Get(ctx, fmt.Sprintf(FRPServiceNameTemplate, kcp.GetName()), metav1.GetOptions{})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, testEnv.Cleanup(ctx, frpService))
	}()
	require.True(t, metav1.IsControlledBy(frpService, kcp))
}

func TestReconcileKubeconfigEmptyAPIEndpoints(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-kubeconfig-empty-api-endpoints")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)

	// Host and Port with zero values.
	cluster.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{}

	require.NoError(t, testEnv.Create(ctx, cluster))
	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	r := &K0sController{
		Client:              testEnv,
		APIReader:           testEnv.GetAPIReader(),
		SecretCachingClient: secretCachingClient,
	}
	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}
	err = r.reconcileKubeconfig(ctx, &controlplane)
	require.Error(t, err)

	kubeconfigSecret := &corev1.Secret{}
	secretKey := client.ObjectKey{
		Namespace: cluster.Namespace,
		Name:      secret.Name(cluster.Name, secret.Kubeconfig),
	}
	require.ErrorContains(t, testEnv.Get(ctx, secretKey, kubeconfigSecret), "not found")
}

func TestReconcileKubeconfigMissingCACertificate(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-kubeconfig-missing-ca-certificates")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))
	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	r := &K0sController{
		Client:              testEnv,
		APIReader:           testEnv.GetAPIReader(),
		SecretCachingClient: secretCachingClient,
	}

	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		err = r.reconcileKubeconfig(ctx, &controlplane)
		assert.Error(c, err)

		kubeconfigSecret := &corev1.Secret{}
		secretKey := client.ObjectKey{
			Namespace: cluster.Namespace,
			Name:      secret.Name(cluster.Name, secret.Kubeconfig),
		}
		assert.ErrorContains(c, testEnv.Get(ctx, secretKey, kubeconfigSecret), "not found")
	}, 10*time.Second, 100*time.Millisecond)

}

func TestReconcileKubeconfigTunnelingModeNotEnabled(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-kubeconfig-tunneling-mode-not-enabled")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	// Tunneling not enabled.
	kcp.Spec.K0sConfigSpec.Tunneling.Enabled = false

	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	kubeconfigSecret := &corev1.Secret{
		Name:      secret.Name(cluster.Name, secret.Kubeconfig),
		Namespace: cluster.Namespace,
		Labels: map[string]string{
			clusterv1.ClusterNameLabel: cluster.Name,
		},
		OwnerReferences: []metav1.OwnerReference{},
		Data: map[string][]byte{
			secret.KubeconfigDataName: {},
		},
	}
	require.NoError(t, testEnv.Create(ctx, kubeconfigSecret))

	r := &K0sController{
		Client:              testEnv,
		APIReader:           testEnv.GetAPIReader(),
		SecretCachingClient: secretCachingClient,
	}

	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}
	require.Eventually(t, func() bool {
		return r.reconcileKubeconfig(ctx, &controlplane) == nil
	}, 5*time.Second, 100*time.Millisecond)

}

func TestReconcileKubeconfigTunnelingModeProxy(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-kubeconfig-tunneling-mode-proxy")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	// Tunneling mode = 'proxy'
	kcp.Spec.K0sConfigSpec.Tunneling = bootstrapv2.TunnelingSpec{
		Enabled:           true,
		Mode:              "proxy",
		ServerAddress:     "test.com",
		TunnelingNodePort: 9999,
	}

	// Custom labels and annotations for the kubeconfig Secret.
	kcp.Spec.KubeconfigSecretMetadata = bootstrapv2.SecretMetadata{
		Labels: map[string]string{
			"custom-label": "custom-value",
		},
		Annotations: map[string]string{
			"custom-annotation": "custom-value",
		},
	}

	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	kubeconfigSecret := &corev1.Secret{
		Name:      secret.Name(cluster.Name, secret.Kubeconfig),
		Namespace: cluster.Namespace,
		Labels: map[string]string{
			clusterv1.ClusterNameLabel: cluster.Name,
		},
		OwnerReferences: []metav1.OwnerReference{},
		Data: map[string][]byte{
			secret.KubeconfigDataName: {},
		},
	}
	require.NoError(t, testEnv.Create(ctx, kubeconfigSecret))

	clusterCerts := secret.NewCertificatesForInitialControlPlane(&kubeadmConfig.ClusterConfiguration{})
	require.NoError(t, clusterCerts.Generate())
	caCert := clusterCerts.GetByPurpose(secret.ClusterCA)
	caCertSecret := caCert.AsSecret(
		client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name},
		*metav1.NewControllerRef(kcp, cpv1beta2.GroupVersion.WithKind("K0sControlPlane")),
	)
	require.NoError(t, testEnv.Create(ctx, caCertSecret))

	r := &K0sController{
		Client:              testEnv,
		APIReader:           testEnv.GetAPIReader(),
		SecretCachingClient: secretCachingClient,
	}

	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		err = r.reconcileKubeconfig(ctx, &controlplane)
		assert.NoError(c, err)

		secretKey := client.ObjectKey{
			Namespace: cluster.Namespace,
			Name:      secret.Name(cluster.Name+"-proxied", secret.Kubeconfig),
		}

		kubeconfigProxiedSecret := &corev1.Secret{}
		assert.NoError(c, testEnv.Get(ctx, secretKey, kubeconfigProxiedSecret))

		kubeconfigProxiedSecretCrt, _ := runtime.Decode(clientcmdlatest.Codec, kubeconfigProxiedSecret.Data["value"])
		if !assert.NotNil(c, kubeconfigProxiedSecretCrt) {
			return
		}
		for _, v := range kubeconfigProxiedSecretCrt.(*api.Config).Clusters {
			assert.Equal(c, "https://test.endpoint:6443", v.Server)
			assert.Equal(c, "http://test.com:9999", v.ProxyURL)
		}

		// Verify custom labels and annotations are present in the proxied kubeconfig Secret.
		for k, v := range kcp.Spec.KubeconfigSecretMetadata.Labels {
			assert.Equal(c, v, kubeconfigProxiedSecret.Labels[k])
		}
		for k, v := range kcp.Spec.KubeconfigSecretMetadata.Annotations {
			assert.Equal(c, v, kubeconfigProxiedSecret.Annotations[k])
		}

	}, 10*time.Second, 100*time.Millisecond)
}

func TestReconcileKubeconfigTunnelingModeTunnel(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-kubeconfig-tunneling-mode-tunnel")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	// Tunneling mode = 'tunnel'
	kcp.Spec.K0sConfigSpec.Tunneling = bootstrapv2.TunnelingSpec{
		Enabled:           true,
		Mode:              "tunnel",
		ServerAddress:     "test.com",
		TunnelingNodePort: 9999,
	}

	// Custom labels and annotations for the kubeconfig Secret.
	kcp.Spec.KubeconfigSecretMetadata = bootstrapv2.SecretMetadata{
		Labels: map[string]string{
			"custom-label": "custom-value",
		},
		Annotations: map[string]string{
			"custom-annotation": "custom-value",
		},
	}

	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	kubeconfigSecret := &corev1.Secret{
		Name:      secret.Name(cluster.Name, secret.Kubeconfig),
		Namespace: cluster.Namespace,
		Labels: map[string]string{
			clusterv1.ClusterNameLabel: cluster.Name,
		},
		OwnerReferences: []metav1.OwnerReference{},
		Data: map[string][]byte{
			secret.KubeconfigDataName: {},
		},
	}
	require.NoError(t, testEnv.Create(ctx, kubeconfigSecret))

	clusterCerts := secret.NewCertificatesForInitialControlPlane(&kubeadmConfig.ClusterConfiguration{})
	require.NoError(t, clusterCerts.Generate())
	caCert := clusterCerts.GetByPurpose(secret.ClusterCA)
	caCertSecret := caCert.AsSecret(
		client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name},
		*metav1.NewControllerRef(kcp, cpv1beta2.GroupVersion.WithKind("K0sControlPlane")),
	)
	require.NoError(t, testEnv.Create(ctx, caCertSecret))

	r := &K0sController{
		Client:              testEnv,
		APIReader:           testEnv.GetAPIReader(),
		SecretCachingClient: secretCachingClient,
	}

	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		err = r.reconcileKubeconfig(ctx, &controlplane)
		assert.NoError(c, err)

		secretKey := client.ObjectKey{
			Namespace: cluster.Namespace,
			Name:      secret.Name(cluster.Name+"-tunneled", secret.Kubeconfig),
		}
		kubeconfigProxiedSecret := &corev1.Secret{}
		assert.NoError(c, testEnv.Get(ctx, secretKey, kubeconfigProxiedSecret))

		kubeconfigProxiedSecretCrt, _ := runtime.Decode(clientcmdlatest.Codec, kubeconfigProxiedSecret.Data["value"])
		if !assert.NotNil(c, kubeconfigProxiedSecretCrt) {
			return
		}
		for _, v := range kubeconfigProxiedSecretCrt.(*api.Config).Clusters {
			assert.Equal(c, "https://test.com:9999", v.Server)
		}

		// Verify custom labels and annotations are present in the proxied kubeconfig Secret.
		for k, v := range kcp.Spec.KubeconfigSecretMetadata.Labels {
			assert.Equal(c, v, kubeconfigProxiedSecret.Labels[k])
		}
		for k, v := range kcp.Spec.KubeconfigSecretMetadata.Annotations {
			assert.Equal(c, v, kubeconfigProxiedSecret.Annotations[k])
		}

	}, 10*time.Second, 100*time.Millisecond)

}

func TestReconcileKubeconfigCertsRotation(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-config-k0sconfig-certs-rotation")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	type tunneligSpec struct {
		bootstrapv2.TunnelingSpec
		secretName string
	}
	tunnelingSpecs := []tunneligSpec{
		{
			Enabled:           true,
			Mode:              "proxy",
			ServerAddress:     "test.com",
			TunnelingNodePort: 9999,
			secretName:        secret.Name(cluster.Name+"-proxied", secret.Kubeconfig),
		},
		{
			Enabled:           true,
			Mode:              "tunnel",
			ServerAddress:     "test.com",
			TunnelingNodePort: 9999,
			secretName:        secret.Name(cluster.Name+"-tunneled", secret.Kubeconfig),
		},
	}

	for i := range tunnelingSpecs {
		kcp.Spec.K0sConfigSpec.Tunneling = tunnelingSpecs[i].TunnelingSpec

		outdatedKubeconfigData, err := generateKubeconfigRequiringRotation(cluster.Name)
		require.NoError(t, err)

		secretsWithCertsToRotate := []*corev1.Secret{}
		kubeconfigSecret := &corev1.Secret{
			Name:      secret.Name(cluster.Name, secret.Kubeconfig),
			Namespace: cluster.Namespace,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: cluster.Name,
			},
			OwnerReferences: []metav1.OwnerReference{},
			Data: map[string][]byte{
				secret.KubeconfigDataName: outdatedKubeconfigData,
			},
		}
		require.NoError(t, testEnv.Create(ctx, kubeconfigSecret))
		secretsWithCertsToRotate = append(secretsWithCertsToRotate, kubeconfigSecret)

		tunneledKubeconfigSecret := &corev1.Secret{
			Name:      tunnelingSpecs[i].secretName,
			Namespace: cluster.Namespace,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: cluster.Name,
			},
			OwnerReferences: []metav1.OwnerReference{},
			Data: map[string][]byte{
				secret.KubeconfigDataName: outdatedKubeconfigData,
			},
		}
		require.NoError(t, testEnv.Create(ctx, tunneledKubeconfigSecret))
		secretsWithCertsToRotate = append(secretsWithCertsToRotate, tunneledKubeconfigSecret)

		cc := secret.Certificates{
			&secret.Certificate{
				Purpose:  secret.ClusterCA,
				CertFile: "ca.crt",
				KeyFile:  "ca.key",
			},
		}
		require.NoError(t, cc.LookupOrGenerateCached(ctx, secretCachingClient, testEnv, util.ObjectKey(cluster), *metav1.NewControllerRef(kcp, cpv1beta2.GroupVersion.WithKind("K0sControlPlane"))))

		r := &K0sController{
			Client:              testEnv,
			APIReader:           testEnv.GetAPIReader(),
			SecretCachingClient: secretCachingClient,
		}

		controlplane := controlplane{
			cluster: cluster,
			kcp:     kcp,
		}

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			err = r.reconcileKubeconfig(ctx, &controlplane)
			assert.NoError(c, err)

			for _, s := range secretsWithCertsToRotate {
				secretKey := client.ObjectKey{
					Namespace: s.Namespace,
					Name:      s.Name,
				}
				kubeconfigSecret := &corev1.Secret{}
				assert.NoError(c, testEnv.Get(ctx, secretKey, kubeconfigSecret))

				needsRotation, err := kubeconfig.NeedsClientCertRotation(kubeconfigSecret, certs.ClientCertificateRenewalDuration)
				assert.NoError(c, err)
				assert.False(c, needsRotation)
			}
		}, 10*time.Second, 100*time.Millisecond)

		require.NoError(t, testEnv.Delete(ctx, kubeconfigSecret))
		require.NoError(t, testEnv.Delete(ctx, tunneledKubeconfigSecret))
	}
}

func TestReconcileK0sConfigNotProvided(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-config-k0sconfig-not-provided")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	kcp.Spec.K0sConfigSpec.K0s = nil
	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	r := &K0sController{
		Client:    testEnv,
		APIReader: testEnv.GetAPIReader(),
	}
	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}
	err = r.reconcileConfig(ctx, &controlplane)
	require.NoError(t, err)
	require.Nil(t, kcp.Spec.K0sConfigSpec.K0s)
}

func TestReconcileK0sConfigNotProvidedWithClusterNetwork(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-config-k0sconfig-not-provided-cluster-network")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	cluster.Spec.ClusterNetwork.Pods.CIDRBlocks = []string{"fd00:10:244::/104"}
	cluster.Spec.ClusterNetwork.Services.CIDRBlocks = []string{"fd00:10:96::/108"}
	require.NoError(t, testEnv.Create(ctx, cluster))

	kcp.Spec.K0sConfigSpec.K0s = nil
	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	r := &K0sController{
		Client:       testEnv,
		APIReader:    testEnv.GetAPIReader(),
		ClusterCache: clustercache.NewFakeClusterCache(fake.NewClientBuilder().Build(), client.ObjectKey{Name: "another-cluster", Namespace: "another-namespace"}),
	}

	t.Run("new cluster gets the Cluster network", func(t *testing.T) {
		cp := controlplane{cluster: cluster, kcp: kcp.DeepCopy()}
		require.NoError(t, r.reconcileConfig(ctx, &cp))
		require.NotNil(t, cp.kcp.Spec.K0sConfigSpec.K0s)

		network, _, err := unstructured.NestedMap(cp.kcp.Spec.K0sConfigSpec.K0s.Object, "spec", "network")
		require.NoError(t, err)
		require.Equal(t, "fd00:10:244::/104", network["podCIDR"])
		require.Equal(t, "fd00:10:96::/108", network["serviceCIDR"])
	})

	t.Run("initialized cluster keeps the k0s defaults", func(t *testing.T) {
		cp := controlplane{cluster: cluster, kcp: kcp.DeepCopy()}
		cp.kcp.Status.Initialization.ControlPlaneInitialized = new(true)
		require.NoError(t, r.reconcileConfig(ctx, &cp))
		require.Nil(t, cp.kcp.Spec.K0sConfigSpec.K0s)
	})
}

func TestReconcileK0sConfigWithNLLBEnabled(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-config-nllb-enabled")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	// Enable '.spec.network.nodeLocalLoadBalancing'
	kcp.Spec.K0sConfigSpec = bootstrapv2.K0sConfigSpec{
		K0s: &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "k0s.k0sproject.io/v1beta1",
				"kind":       "ClusterConfig",
				"spec": map[string]any{
					"api": map[string]any{
						"sans": []any{
							"test.com",
						},
					},
					"network": map[string]any{
						"nodeLocalLoadBalancing": map[string]any{
							"enabled": true,
						},
					},
				},
			},
		},
	}

	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	r := &K0sController{
		Client:    testEnv,
		APIReader: testEnv.GetAPIReader(),
		// We set a ClusterCache with a non-related Cluster accessor to verify to trigger an 'clustercache.ErrClusterNotConnected' error, which should be handled
		// gracefully by the controller and not cause the reconciliation to fail because it is expected that the workload cluster config reconciliation might not
		// be complete until the Cluster is fully connected and available.
		ClusterCache: clustercache.NewFakeClusterCache(fake.NewClientBuilder().Build(), client.ObjectKey{Name: "another-cluster", Namespace: "another-namespace"}),
	}
	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}
	err = r.reconcileConfig(ctx, &controlplane)
	require.NoError(t, err)

	expectedk0sConfig := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "k0s.k0sproject.io/v1beta1",
			"kind":       "ClusterConfig",
			"spec": map[string]any{
				"api": map[string]any{
					"sans": []any{
						"test.endpoint",
						"test.com",
					},
				},
				"network": map[string]any{
					"nodeLocalLoadBalancing": map[string]any{
						"enabled": true,
					},
				},
			},
		},
	}
	require.Equal(t, normalizeUnstructured(expectedk0sConfig), normalizeUnstructured(kcp.Spec.K0sConfigSpec.K0s))
}

func TestReconcileK0sConfigWithNLLBDisabled(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-config-nllb-disabled")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	// Disable '.spec.network.nodeLocalLoadBalancing'
	kcp.Spec.K0sConfigSpec = bootstrapv2.K0sConfigSpec{
		K0s: &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "k0s.k0sproject.io/v1beta1",
				"kind":       "ClusterConfig",
				"spec": map[string]any{
					"api": map[string]any{
						"sans": []any{
							"test.com",
						},
					},
				},
			},
		},
	}

	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	r := &K0sController{
		Client:    testEnv,
		APIReader: testEnv.GetAPIReader(),
		// We set a ClusterCache with a non-related Cluster accessor to verify to trigger an 'clustercache.ErrClusterNotConnected' error, which should be handled
		// gracefully by the controller and not cause the reconciliation to fail because it is expected that the workload cluster config reconciliation might not
		// be complete until the Cluster is fully connected and available.
		ClusterCache: clustercache.NewFakeClusterCache(fake.NewClientBuilder().Build(), client.ObjectKey{Name: "another-cluster", Namespace: "another-namespace"}),
	}
	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}
	err = r.reconcileConfig(ctx, &controlplane)
	require.NoError(t, err)

	expectedk0sConfig := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "k0s.k0sproject.io/v1beta1",
			"kind":       "ClusterConfig",
			"spec": map[string]any{
				"api": map[string]any{
					"sans": []any{
						"test.com",
					},
					"externalAddress": "test.endpoint",
				},
			},
		},
	}
	require.Equal(t, normalizeUnstructured(expectedk0sConfig), normalizeUnstructured(kcp.Spec.K0sConfigSpec.K0s))
}

func TestReconcileK0sConfigTunnelingServerAddressToApiSans(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-config-tunneling-serveraddress-to-api-sans")
	require.NoError(t, err)

	cluster, kcp, _ := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))

	// With '.spec.k0sConfigSpec.Tunneling.ServerAddress'
	kcp.Spec.K0sConfigSpec = bootstrapv2.K0sConfigSpec{
		K0s: &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "k0s.k0sproject.io/v1beta1",
				"kind":       "ClusterConfig",
				"spec": map[string]any{
					"api": map[string]any{
						"sans": []any{
							"test.com",
						},
					},
				},
			},
		},
		Tunneling: bootstrapv2.TunnelingSpec{
			ServerAddress: "my-tunneling-server-address.com",
		},
	}

	require.NoError(t, testEnv.Create(ctx, kcp))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, ns)

	r := &K0sController{
		Client:    testEnv,
		APIReader: testEnv.GetAPIReader(),
		// We set a ClusterCache with a non-related Cluster accessor to verify to trigger an 'clustercache.ErrClusterNotConnected' error, which should be handled
		// gracefully by the controller and not cause the reconciliation to fail because it is expected that the workload cluster config reconciliation might not
		// be complete until the Cluster is fully connected and available.
		ClusterCache: clustercache.NewFakeClusterCache(fake.NewClientBuilder().Build(), client.ObjectKey{Name: "another-cluster", Namespace: "another-namespace"}),
	}
	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}
	err = r.reconcileConfig(ctx, &controlplane)
	require.NoError(t, err)

	expectedk0sConfig := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "k0s.k0sproject.io/v1beta1",
			"kind":       "ClusterConfig",
			"spec": map[string]any{
				"api": map[string]any{
					"sans": []any{
						"test.com",
						"my-tunneling-server-address.com",
					},
					"externalAddress": "test.endpoint",
				},
			},
		},
	}
	require.Equal(t, normalizeUnstructured(expectedk0sConfig), normalizeUnstructured(kcp.Spec.K0sConfigSpec.K0s))
}

func TestReconcileDeleteControlPlanes(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-delete-controlplane")
	require.NoError(t, err)

	cluster, kcp, gmt := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))
	require.NoError(t, testEnv.Create(ctx, kcp))
	require.NoError(t, testEnv.Create(ctx, gmt))
	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, cluster, gmt, ns)

	r := &K0sController{
		Client:    testEnv,
		APIReader: testEnv.GetAPIReader(),
	}

	controlplane := controlplane{
		cluster: cluster,
		kcp:     kcp,
	}
	// All control plane machines are already deleted.
	res, err := r.reconcileDelete(ctx, &controlplane)
	require.NoError(t, err)
	require.True(t, res.IsZero())

	clusterOwnerRef := *metav1.NewControllerRef(kcp, clusterv1.GroupVersion.WithKind("Cluster"))

	workerMachine := &clusterv1.Machine{
		Name:      fmt.Sprintf("%s-%d", kcp.Name, 0),
		Namespace: ns.Name,
		Labels: map[string]string{
			clusterv1.ClusterNameLabel: cluster.Name,
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: cluster.Name,
			Version:     "v1.30.0",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				Kind:     "GenericInfrastructureMachineTemplate",
				Name:     gmt.GetName(),
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
			},
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					Name:     "machine-for-controller-bootstrap",
					APIGroup: clusterv1.GroupVersionBootstrap.Group,
					Kind:     "K0sControllerConfig",
				},
			},
		},
	}
	workerMachine.SetOwnerReferences([]metav1.OwnerReference{clusterOwnerRef})
	require.NoError(t, testEnv.Create(ctx, workerMachine))

	controlplaneMachine := &clusterv1.Machine{
		Name:      fmt.Sprintf("%s-%d", kcp.Name, 1),
		Namespace: ns.Name,
		Labels: map[string]string{
			clusterv1.ClusterNameLabel:             cluster.Name,
			clusterv1.MachineControlPlaneLabel:     "true",
			clusterv1.MachineControlPlaneNameLabel: kcp.GetName(),
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: cluster.Name,
			Version:     "v1.30.0",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				Kind:     "GenericInfrastructureMachineTemplate",
				Name:     gmt.GetName(),
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
			},
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					Name:     "machine-for-controller-bootstrap",
					APIGroup: clusterv1.GroupVersionBootstrap.Group,
					Kind:     "K0sControllerConfig",
				},
			},
		},
	}
	controlplaneMachine.SetOwnerReferences([]metav1.OwnerReference{clusterOwnerRef})
	require.NoError(t, testEnv.Create(ctx, controlplaneMachine))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		// Worker machines needs to be deleted first.
		res, err = r.reconcileDelete(ctx, &controlplane)
		assert.NoError(c, err)
		assert.False(c, res.IsZero())
	}, 10*time.Second, 100*time.Millisecond)

	require.NoError(t, testEnv.Delete(ctx, workerMachine))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		// Control plane machine can be deleted.
		res, err = r.reconcileDelete(ctx, &controlplane)
		assert.NoError(c, err)
		assert.False(c, res.IsZero())
	}, 10*time.Second, 100*time.Millisecond)

}

func TestReconcileInitializeControlPlanes(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-initialize-controlplanes")
	require.NoError(t, err)

	cluster, kcp, gmt := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))
	kcp.Spec.Replicas = 1
	require.NoError(t, testEnv.Create(ctx, kcp))
	require.NoError(t, testEnv.Create(ctx, gmt))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, gmt, cluster, ns)

	expectedLabels := map[string]string{clusterv1.ClusterNameLabel: cluster.Name}

	frt := &fakeRoundTripper{}
	fakeClient := &restfake.RESTClient{
		Client: restfake.CreateHTTPClient(frt.run),
	}

	restClient, _ := rest.RESTClientFor(&rest.Config{
		NegotiatedSerializer: scheme.Codecs,
		GroupVersion:         &metav1.SchemeGroupVersion,
	})
	restClient.Client = fakeClient.Client

	r := &K0sController{
		Client:                    testEnv,
		APIReader:                 testEnv.GetAPIReader(),
		workloadClusterKubeClient: kubernetes.New(restClient),
		SecretCachingClient:       secretCachingClient,
		ClusterCache:              clustercache.NewFakeClusterCache(fake.NewClientBuilder().Build(), client.ObjectKey{Name: cluster.Name, Namespace: cluster.Namespace}),
	}

	// Adding the finalizer and recording the paused condition each return early, and
	// the cached client trails both, so how many passes it takes is not fixed.
	require.Eventually(t, func() bool {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(kcp)}); err != nil {
			return false
		}

		// Uncached, since the status is patched and a cached read still answers from
		// before the patch.
		if err := testEnv.GetAPIReader().Get(ctx, client.ObjectKey{Name: kcp.Name, Namespace: kcp.Namespace}, kcp); err != nil {
			return false
		}

		return kcp.Status.Selector != ""
	}, 20*time.Second, 200*time.Millisecond, "the reconcile never got far enough to write the status")

	require.Equal(t, "v1.30.0+k0s.0", kcp.Status.Version)
	require.Equal(t, int32(1), ptr.Deref(kcp.Status.Replicas, 0))
	require.NoError(t, testEnv.GetAPIReader().Get(ctx, util.ObjectKey(gmt), gmt))
	require.Contains(t, gmt.GetOwnerReferences(), metav1.OwnerReference{
		APIVersion:         clusterv1.GroupVersion.String(),
		Kind:               "Cluster",
		Name:               cluster.Name,
		Controller:         new(true),
		BlockOwnerDeletion: new(true),
		UID:                cluster.UID,
	})
	require.False(t, conditions.IsFalse(kcp, string(cpv1beta2.ControlPlaneAvailableCondition)))

	// Expected secrets are created
	caSecret, err := secret.GetFromNamespacedName(ctx, testEnv, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}, secret.ClusterCA)
	require.NoError(t, err)
	require.NotNil(t, caSecret)
	require.NotEmpty(t, caSecret.Data)
	require.Equal(t, expectedLabels, caSecret.Labels)

	etcdSecret, err := secret.GetFromNamespacedName(ctx, testEnv, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}, secret.EtcdCA)
	require.NoError(t, err)
	require.NotNil(t, etcdSecret)
	require.NotEmpty(t, etcdSecret.Data)
	require.Equal(t, expectedLabels, etcdSecret.Labels)

	kubeconfigSecret, err := secret.GetFromNamespacedName(ctx, testEnv, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}, secret.Kubeconfig)
	require.NoError(t, err)
	require.NotNil(t, kubeconfigSecret)
	require.NotEmpty(t, kubeconfigSecret.Data)
	require.Equal(t, expectedLabels, kubeconfigSecret.Labels)
	k, err := kubeconfig.FromSecret(ctx, testEnv, util.ObjectKey(cluster))
	require.NoError(t, err)
	require.NotEmpty(t, k)

	proxySecret, err := secret.GetFromNamespacedName(ctx, testEnv, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}, secret.FrontProxyCA)
	require.NoError(t, err)
	require.NotNil(t, proxySecret)
	require.NotEmpty(t, proxySecret.Data)
	require.Equal(t, expectedLabels, proxySecret.Labels)

	saSecret, err := secret.GetFromNamespacedName(ctx, testEnv, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}, secret.ServiceAccount)
	require.NoError(t, err)
	require.NotNil(t, saSecret)
	require.NotEmpty(t, saSecret.Data)
	require.Equal(t, expectedLabels, saSecret.Labels)

	machineList := &clusterv1.MachineList{}
	require.NoError(t, testEnv.GetAPIReader().List(ctx, machineList, client.InNamespace(cluster.Namespace)))
	require.Len(t, machineList.Items, 1)
	machine := machineList.Items[0]
	require.True(t, strings.HasPrefix(machine.Name, kcp.Name))
	require.Equal(t, "v1.30.0+k0s.0", machine.Spec.Version)
	// Newly cloned infra objects should have the infraref annotation.
	infraObj, err := external.GetObjectFromContractVersionedRef(ctx, r.Client, machine.Spec.InfrastructureRef, machine.Namespace)
	require.NoError(t, err)
	require.Equal(t, gmt.GetName(), infraObj.GetAnnotations()[clusterv1.TemplateClonedFromNameAnnotation])
	require.Equal(t, gmt.GroupVersionKind().GroupKind().String(), infraObj.GetAnnotations()[clusterv1.TemplateClonedFromGroupKindAnnotation])

	k0sBootstrapConfigList := &bootstrapv2.K0sControllerConfigList{}
	require.NoError(t, testEnv.GetAPIReader().List(ctx, k0sBootstrapConfigList, client.InNamespace(cluster.Namespace)))
	require.Len(t, k0sBootstrapConfigList.Items, 1)
}

func generateKubeconfigRequiringRotation(clusterName string) ([]byte, error) {
	caKey, err := certs.NewPrivateKey()
	if err != nil {
		return nil, err
	}

	cfg := certs.Config{
		CommonName: "kubernetes",
	}

	now := time.Now().UTC()

	tmpl := x509.Certificate{
		SerialNumber: new(big.Int).SetInt64(0),
		Subject: pkix.Name{
			CommonName:   cfg.CommonName,
			Organization: cfg.Organization,
		},
		NotBefore:             now.Add(-730 * 24 * time.Hour), // 2 year ago
		NotAfter:              now.Add(-365 * 24 * time.Hour), // 1 year ago
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		MaxPathLenZero:        true,
		BasicConstraintsValid: true,
		MaxPathLen:            0,
		IsCA:                  true,
	}

	b, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, caKey.Public(), caKey)
	if err != nil {
		return nil, err
	}

	caCert, err := x509.ParseCertificate(b)
	if err != nil {
		return nil, err
	}

	userName := "foo"
	contextName := "foo"
	config := &api.Config{
		Clusters: map[string]*api.Cluster{
			clusterName: {
				Server:                   "https://127:0.0.1:4003",
				CertificateAuthorityData: certs.EncodeCertPEM(caCert),
			},
		},
		Contexts: map[string]*api.Context{
			contextName: {
				Cluster:  clusterName,
				AuthInfo: userName,
			},
		},
		AuthInfos: map[string]*api.AuthInfo{
			userName: {
				ClientKeyData:         certs.EncodePrivateKeyPEM(caKey),
				ClientCertificateData: certs.EncodeCertPEM(caCert),
			},
		},
		CurrentContext: contextName,
	}

	return clientcmd.Write(*config)
}

type fakeRoundTripper struct {
	plan *autopilot.Plan
	// etcdMembers is what the workload cluster answers the member list with. Left empty
	// the list is a 404, which is how every test that does not care about it behaves.
	etcdMembers []etcdMember
}

func (f *fakeRoundTripper) run(req *http.Request) (*http.Response, error) {
	header := http.Header{}
	header.Set("Content-Type", runtime.ContentTypeJSON)

	switch req.Method {
	case "GET":
		if req.URL.Path == etcdMembersAPIPath && f.etcdMembers != nil {
			res, err := json.Marshal(etcdMemberList{Items: f.etcdMembers})
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(res))}, nil
		}
		if strings.HasPrefix(req.URL.Path, "/apis/autopilot.k0sproject.io/v1beta2/controlnodes/") {
			res, err := json.Marshal(autopilot.ControlNode{})
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(res))}, nil

		}
		if strings.HasPrefix(req.URL.Path, "/apis/autopilot.k0sproject.io/v1beta2/plans/autopilot") {
			if f.plan != nil {
				res, err := yaml.Marshal(f.plan)
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(res))}, nil
			}

			return &http.Response{StatusCode: http.StatusNotFound, Header: header, Body: nil}, nil
		}
	case "DELETE":
		if strings.HasPrefix(req.URL.Path, "/apis/autopilot.k0sproject.io/v1beta2/controlnodes/") {
			return &http.Response{StatusCode: http.StatusOK, Header: header, Body: nil}, nil
		}
	case "PATCH":
		switch {
		case strings.HasPrefix(req.URL.Path, "/apis/etcd.k0sproject.io/v1beta1/etcdmembers/"):
			{
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: nil}, nil
			}
		case strings.HasPrefix(req.URL.Path, "/apis/autopilot.k0sproject.io/v1beta2/controlnodes/"):
			{
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: nil}, nil
			}
		case strings.HasPrefix(req.URL.Path, "/apis/infrastructure.cluster.x-k8s.io/v1beta2/namespaces/"):
			{
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: nil}, nil
			}
		}
	}

	return &http.Response{StatusCode: http.StatusNotFound, Header: header, Body: nil}, nil
}

func newCluster(namespacedName *types.NamespacedName) *clusterv1.Cluster {
	return &clusterv1.Cluster{
		Kind:       "Cluster",
		APIVersion: clusterv1.GroupVersion.String(),
		Namespace:  namespacedName.Namespace,
		Name:       namespacedName.Name,
	}
}

func createNode() *corev1.Node {
	return &corev1.Node{
		Name:   "foo",
		Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{
				{
					Type:    corev1.NodeExternalIP,
					Address: "1.1.1.1",
				},
			},
		},
	}
}

func createClusterWithControlPlane(namespace string) (*clusterv1.Cluster, *cpv1beta2.K0sControlPlane, *unstructured.Unstructured) {
	kcpName := fmt.Sprintf("kcp-foo-%s", util.RandomString(6))

	cluster := newCluster(&types.NamespacedName{Name: kcpName, Namespace: namespace})
	cluster.Spec = clusterv1.ClusterSpec{
		ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
			Kind:     "K0sControlPlane",
			Name:     kcpName,
			APIGroup: cpv1beta2.GroupVersion.Group,
		},
		ControlPlaneEndpoint: clusterv1.APIEndpoint{
			Host: "test.endpoint",
			Port: 6443,
		},
	}

	kcp := &cpv1beta2.K0sControlPlane{
		APIVersion: cpv1beta2.GroupVersion.String(),
		Kind:       "K0sControlPlane",
		Name:       kcpName,
		Namespace:  namespace,
		UID:        "1",
		OwnerReferences: []metav1.OwnerReference{
			{
				Kind:       "Cluster",
				APIVersion: clusterv1.GroupVersion.String(),
				Name:       kcpName,
				UID:        "1",
			},
		},
		Finalizers: []string{cpv1beta2.K0sControlPlaneFinalizer},
		Spec: cpv1beta2.K0sControlPlaneSpec{
			MachineTemplate: &cpv1beta2.K0sControlPlaneMachineTemplate{
				Spec: cpv1beta2.K0sControlPlaneMachineTemplateSpec{
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						Kind:     "GenericInfrastructureMachineTemplate",
						Name:     "infra-foo",
						APIGroup: "infrastructure.cluster.x-k8s.io",
					},
				},
			},
			UpdateStrategy: cpv1beta2.UpdateRecreate,
			Replicas:       int32(1),
			Version:        "v1.30.0",
		},
	}

	genericMachineTemplate := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericInfrastructureMachineTemplate",
			"apiVersion": "infrastructure.cluster.x-k8s.io/v1beta1",
			"metadata": map[string]any{
				"name":      "infra-foo",
				"namespace": namespace,
				"annotations": map[string]any{
					clusterv1.TemplateClonedFromNameAnnotation:      kcp.Spec.MachineTemplate.Spec.InfrastructureRef.Name,
					clusterv1.TemplateClonedFromGroupKindAnnotation: schema.GroupKind{Group: kcp.Spec.MachineTemplate.Spec.InfrastructureRef.APIGroup, Kind: kcp.Spec.MachineTemplate.Spec.InfrastructureRef.Kind}.String(),
				},
			},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"hello": "world",
					},
				},
			},
		},
	}
	return cluster, kcp, genericMachineTemplate
}

// normalizeUnstructured normalizes an unstructured object by sorting the "sans" field
func normalizeUnstructured(obj *unstructured.Unstructured) *unstructured.Unstructured {
	normalized := obj.DeepCopy()

	sans, found, err := unstructured.NestedSlice(normalized.Object, "spec", "api", "sans")
	if err == nil && found {
		strSans := make([]string, len(sans))
		for i, v := range sans {
			strSans[i] = fmt.Sprint(v)
		}

		sort.Strings(strSans)

		sortedSans := make([]any, len(strSans))
		for i, v := range strSans {
			sortedSans[i] = v
		}

		_ = unstructured.SetNestedSlice(normalized.Object, sortedSans, "spec", "api", "sans")
	}

	return normalized
}

// recordingClusterCache notes the controller asking for a cluster source and
// hands back a real one, so the builder still gets something usable.
type recordingClusterCache struct {
	clustercache.ClusterCache

	controllerNames []string
	mapFuncs        []func(context.Context, client.Object) []ctrl.Request
}

func (r *recordingClusterCache) GetClusterSource(controllerName string, mapFunc func(context.Context, client.Object) []ctrl.Request, opts ...clustercache.GetClusterSourceOption) source.Source {
	r.controllerNames = append(r.controllerNames, controllerName)
	r.mapFuncs = append(r.mapFuncs, mapFunc)

	return clustercache.NewFakeEmptyClusterCache().GetClusterSource(controllerName, mapFunc, opts...)
}

// TestSetupWithManagerWatchesTheClusterCache pins the watch. Without it nothing
// reconciles while the control plane still reports itself available.
func TestSetupWithManagerWatchesTheClusterCache(t *testing.T) {
	newManager := func(t *testing.T) ctrl.Manager {
		mgr, err := ctrl.NewManager(testEnv.GetConfig(), ctrl.Options{
			Scheme: testEnv.GetScheme(),
			Metrics: metricsserver.Options{
				BindAddress: "0",
			},
		})
		require.NoError(t, err)

		return mgr
	}

	t.Run("the cluster cache is watched", func(t *testing.T) {
		cache := &recordingClusterCache{}
		c := &K0sController{Client: testEnv, APIReader: testEnv.GetAPIReader(), ClusterCache: cache}

		require.NoError(t, c.SetupWithManager(newManager(t), controller.Options{SkipNameValidation: new(true)}))
		require.Equal(t, []string{"k0scontrolplane"}, cache.controllerNames,
			"a cluster whose connection drops has to enqueue its control plane")

		// Recording the call is not enough, the wired mapper has to be the one
		// that turns a cluster into its own control plane.
		require.Len(t, cache.mapFuncs, 1)
		cluster := &clusterv1.Cluster{
			Name: "c", Namespace: "ns",
			Spec: clusterv1.ClusterSpec{
				ControlPlaneRef: clusterv1.ContractVersionedObjectReference{Kind: "K0sControlPlane", Name: "cp"},
			},
		}
		require.Equal(t,
			[]ctrl.Request{{Namespace: "ns", Name: "cp"}},
			cache.mapFuncs[0](ctx, cluster))
	})

	t.Run("no cluster cache is still a valid setup", func(t *testing.T) {
		c := &K0sController{Client: testEnv, APIReader: testEnv.GetAPIReader()}

		require.NoError(t, c.SetupWithManager(newManager(t), controller.Options{SkipNameValidation: new(true)}))
	})
}

// TestHostedSetupWithManagerWatchesTheClusterCache covers the hosted flavour getting
// the same wake up, since nothing else notices it going away either.
func TestHostedSetupWithManagerWatchesTheClusterCache(t *testing.T) {
	mgr, err := ctrl.NewManager(testEnv.GetConfig(), ctrl.Options{
		Scheme:  testEnv.GetScheme(),
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	require.NoError(t, err)

	cache := &recordingClusterCache{}
	c := &K0smotronController{Client: testEnv, ClusterCache: cache}

	require.NoError(t, c.SetupWithManager(mgr, controller.Options{SkipNameValidation: new(true)}))
	require.Equal(t, []string{"k0smotroncontrolplane"}, cache.controllerNames)

	require.Len(t, cache.mapFuncs, 1)
	cluster := &clusterv1.Cluster{
		Name: "c", Namespace: "ns",
		Spec: clusterv1.ClusterSpec{
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{Kind: "K0smotronControlPlane", Name: "cp"},
		},
	}
	require.Equal(t,
		[]ctrl.Request{{Namespace: "ns", Name: "cp"}},
		cache.mapFuncs[0](ctx, cluster))

	// A cluster running the other flavour must not be enqueued here.
	cluster.Spec.ControlPlaneRef.Kind = "K0sControlPlane"
	require.Nil(t, cache.mapFuncs[0](ctx, cluster))
}

// TestReconcileArmsTheAvailabilityRequeue covers availabilityRequeueAfter reaching the
// caller through the deferred block. Which interval it picks is covered by its own test.
func TestReconcileArmsTheAvailabilityRequeue(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-requeues-settled")
	require.NoError(t, err)

	cluster, kcp, gmt := createClusterWithControlPlane(ns.Name)
	// No machines wanted, so reconcileMachines cannot return an interval of its own
	// and shadow the availability one.
	kcp.Spec.Replicas = 0

	require.NoError(t, testEnv.Create(ctx, cluster))
	require.NoError(t, testEnv.Create(ctx, kcp))
	require.NoError(t, testEnv.Create(ctx, gmt))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, gmt, cluster, ns)

	r := &K0sController{
		Client:              testEnv,
		APIReader:           testEnv.GetAPIReader(),
		SecretCachingClient: secretCachingClient,
		ClusterCache: clustercache.NewFakeClusterCache(fake.NewClientBuilder().Build(),
			client.ObjectKey{Name: cluster.Name, Namespace: cluster.Namespace}),
	}

	// The owner lookup goes through the cached client and errors outright when it
	// misses, which would take the reconcile down a path that proves nothing.
	require.Eventually(t, func() bool {
		return testEnv.Get(ctx, util.ObjectKey(cluster), &clusterv1.Cluster{}) == nil
	}, 10*time.Second, 100*time.Millisecond)

	var res ctrl.Result
	require.Eventually(t, func() bool {
		res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(kcp)})

		// The pass that records the paused condition returns early with a zero
		// result, so wait for one that reached the deferred block.
		return err == nil && !res.IsZero()
	}, 20*time.Second, 200*time.Millisecond, "the reconcile never got far enough to arm a requeue")

	// Not available here, since nothing serves the workload API, so this is the
	// unsettled interval. The point is that an interval is armed at all.
	require.Equal(t, availabilityRetryInterval, res.RequeueAfter,
		"the deferred block has to pass the interval out, or nothing notices an outage")
}

// TestAvailabilityAnchorSurvivesAPatch covers the timestamp the grace period is
// measured from surviving a real status patch, which no in memory test can show.
func TestAvailabilityAnchorSurvivesAPatch(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-availability-anchor")
	require.NoError(t, err)

	cluster, kcp, gmt := createClusterWithControlPlane(ns.Name)
	require.NoError(t, testEnv.Create(ctx, cluster))
	require.NoError(t, testEnv.Create(ctx, kcp))
	require.NoError(t, testEnv.Create(ctx, gmt))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, gmt, cluster, ns)

	readBack := func() *metav1.Condition {
		got := &cpv1beta2.K0sControlPlane{}
		require.NoError(t, testEnv.GetAPIReader().Get(ctx, util.ObjectKey(kcp), got))

		return conditions.Get(got, string(cpv1beta2.ControlPlaneAvailableCondition))
	}

	// A read that has only just started failing, aged so the assertion below cannot
	// pass by both timestamps happening to be now.
	anchor := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	helper, err := patch.NewHelper(kcp, testEnv)
	require.NoError(t, err)
	conditions.Set(kcp, metav1.Condition{
		Type:               string(cpv1beta2.ControlPlaneAvailableCondition),
		Status:             metav1.ConditionUnknown,
		Reason:             cpv1beta2.ControlPlaneConnectionDownReason,
		Message:            "reading the workload cluster API has been failing",
		LastTransitionTime: anchor,
	})
	require.NoError(t, helper.Patch(ctx, kcp))

	persisted := readBack()
	require.NotNil(t, persisted, "the condition has to reach the API server at all")
	require.Equal(t, metav1.ConditionUnknown, persisted.Status)
	require.Equal(t, cpv1beta2.ControlPlaneConnectionDownReason, persisted.Reason)
	require.True(t, anchor.Equal(&persisted.LastTransitionTime),
		"the grace period is measured from this, so it has to round trip exactly")

	// A later failing read refreshes the message only. If the patch moved the
	// timestamp the grace period could never elapse and no outage would be reported.
	helper, err = patch.NewHelper(kcp, testEnv)
	require.NoError(t, err)
	conditions.Set(kcp, availabilityCondition(persisted, time.Now(), persisted.LastTransitionTime.Time,
		availabilityGracePeriod, availabilityFailureThreshold, "etcdserver request timed out"))
	require.NoError(t, helper.Patch(ctx, kcp))

	retried := readBack()
	require.NotNil(t, retried)
	require.Equal(t, metav1.ConditionUnknown, retried.Status, "still inside the grace period")
	require.True(t, anchor.Equal(&retried.LastTransitionTime),
		"a retry must not restart the clock through a patch either")
	require.Equal(t, cpv1beta2.ControlPlaneConnectionDownReason, retried.Reason)

	// Once the anchor is old enough the outage is reported, decided purely from what
	// the API server holds.
	helper, err = patch.NewHelper(kcp, testEnv)
	require.NoError(t, err)
	conditions.Set(kcp, availabilityCondition(retried, retried.LastTransitionTime.Add(availabilityGracePeriod),
		retried.LastTransitionTime.Time, availabilityGracePeriod, availabilityFailureThreshold,
		"etcdserver request timed out"))
	require.NoError(t, helper.Patch(ctx, kcp))

	require.Equal(t, metav1.ConditionFalse, readBack().Status)
}

// TestReconcileRecordsObservedGeneration covers the staleness signal, which says the
// reported status was computed from this generation of the spec.
func TestReconcileRecordsObservedGeneration(t *testing.T) {
	ns, err := testEnv.CreateNamespace(ctx, "test-reconcile-observed-generation")
	require.NoError(t, err)

	cluster, kcp, gmt := createClusterWithControlPlane(ns.Name)
	kcp.Spec.Replicas = 1
	require.NoError(t, testEnv.Create(ctx, cluster))
	require.NoError(t, testEnv.Create(ctx, kcp))
	require.NoError(t, testEnv.Create(ctx, gmt))

	defer func(do ...client.Object) {
		require.NoError(t, testEnv.Cleanup(ctx, do...))
	}(kcp, gmt, cluster, ns)

	frt := &fakeRoundTripper{}
	fakeClient := &restfake.RESTClient{
		Client: restfake.CreateHTTPClient(frt.run),
	}
	restClient, _ := rest.RESTClientFor(&rest.Config{
		NegotiatedSerializer: scheme.Codecs,
		GroupVersion:         &metav1.SchemeGroupVersion,
	})
	restClient.Client = fakeClient.Client

	r := &K0sController{
		Client:                    testEnv,
		APIReader:                 testEnv.GetAPIReader(),
		workloadClusterKubeClient: kubernetes.New(restClient),
		SecretCachingClient:       secretCachingClient,
		ClusterCache:              clustercache.NewFakeClusterCache(fake.NewClientBuilder().Build(), client.ObjectKey{Name: cluster.Name, Namespace: cluster.Namespace}),
	}

	// The reconcile defaults the version suffix, which is itself a spec write, so the
	// generation moves under the first passes and only settles once it stops changing.
	caughtUp := func() bool {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(kcp)}); err != nil {
			return false
		}

		// Uncached, since the status is patched and a cached read still answers from
		// before the patch.
		if err := testEnv.GetAPIReader().Get(ctx, util.ObjectKey(kcp), kcp); err != nil {
			return false
		}

		return kcp.Status.ObservedGeneration == kcp.Generation
	}

	require.Eventually(t, caughtUp, 20*time.Second, 200*time.Millisecond,
		"the reconcile never recorded the generation it observed")
	require.NotZero(t, kcp.Generation, "a zero generation would make the assertion above vacuous")

	// A spec edit moves the generation, and the field has to follow it rather than
	// stay at whatever was observed first.
	before := kcp.Generation
	kcp.Spec.Replicas = 2
	require.NoError(t, testEnv.Update(ctx, kcp))
	require.NoError(t, testEnv.GetAPIReader().Get(ctx, util.ObjectKey(kcp), kcp))
	require.Greater(t, kcp.Generation, before, "the edit has to move the generation")

	require.Eventually(t, caughtUp, 20*time.Second, 200*time.Millisecond,
		"the field did not follow the generation after a spec edit")
}
