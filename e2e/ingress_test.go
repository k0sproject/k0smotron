//go:build e2e

/*
Copyright 2025.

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

package e2e

import (
	"bytes"
	"fmt"
	"net/netip"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k0sproject/k0s/inttest/common"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	e2eutil "github.com/k0sproject/k0smotron/v2/e2e/util"
	podexec "github.com/k0sproject/k0smotron/v2/internal/exec"
	"github.com/k0sproject/k0smotron/v2/internal/util"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/cluster-api/test/framework"
	capiframework "sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
)

func TestIngressKubeRouter(t *testing.T) {
	setupAndRun(t, ingressSupportSpec("ingress"))
}

// TestIngressCalico reproduces the worker bootstrap deadlock from
// https://github.com/k0sproject/k0smotron/issues/1492. With Calico as the CNI,
// calico-node reaches the API through the in-cluster `kubernetes` Service VIP.
// While the node is NotReady the node-lifecycle controller marks the hostNetwork
// HAProxy pod NotReady, so the Service endpoints are empty and calico-node cannot
// reach the API to install the CNI -> the node never becomes Ready. kube-router
// (the default CNI) hides this because it does not route bootstrap traffic through
// the VIP.
func TestIngressCalico(t *testing.T) {
	setupAndRun(t, ingressSupportSpec("ingress-calico"))
}

func ingressSupportSpec(flavor string) func(t *testing.T) {
	return func(t *testing.T) {
		testName := flavor

		// Setup a Namespace where to host objects for this spec and create a watcher for the namespace events.
		testNamespace, testCancelWatches := framework.CreateNamespaceAndWatchEvents(ctx, framework.CreateNamespaceAndWatchEventsInput{
			Creator:   bootstrapClusterProxy.GetClient(),
			ClientSet: bootstrapClusterProxy.GetClientSet(),
			Name:      testName,
			LogFolder: filepath.Join(artifactFolder, "clusters", "bootstrap"),
		})

		// Install HAProxy ingress controller
		installHAProxyIngress(t, bootstrapClusterProxy)

		workloadClusterName := fmt.Sprintf("%s-workload-%s", testName, util.RandomString(6))
		workloadClusterNamespace := testNamespace.Name

		// Detect kind IP for DNS names
		kindIP := detectKindIP(t)
		t.Logf("Detected kind IP: %s", kindIP)

		// Create test file secret for the cluster template
		testFileSecret := &corev1.Secret{
			Name:      "test-file-secret",
			Namespace: workloadClusterNamespace,
			Data: map[string][]byte{
				"value": []byte("test-content"),
			},
		}
		require.NoError(t, bootstrapClusterProxy.GetClient().Create(ctx, testFileSecret), "Should create test file secret")

		// Create a cluster with ingress configuration
		workloadClusterTemplate := clusterctl.ConfigCluster(ctx, clusterctl.ConfigClusterInput{
			ClusterctlConfigPath:     clusterctlConfigPath,
			KubeconfigPath:           bootstrapClusterProxy.GetKubeconfigPath(),
			InfrastructureProvider:   "docker",
			Flavor:                   flavor,
			Namespace:                workloadClusterNamespace,
			ClusterName:              workloadClusterName,
			KubernetesVersion:        e2eConfig.MustGetVariable(KubernetesVersion),
			ControlPlaneMachineCount: new(int64(1)),
			LogFolder:                filepath.Join(artifactFolder, "clusters", bootstrapClusterProxy.GetName()),
			ClusterctlVariables: map[string]string{
				"CLUSTER_NAME": workloadClusterName,
				"NAMESPACE":    workloadClusterNamespace,
				"KIND_HOST":    ipDNSName(kindIP),
				"HAPROXY_PORT": "32143", // HAProxy svc NodePort for HTTPS
			},
		})

		// Apply the cluster template yaml
		require.Eventually(t, func() bool {
			return bootstrapClusterProxy.CreateOrUpdate(ctx, workloadClusterTemplate) == nil
		}, 10*time.Second, 1*time.Second, "Failed to apply the cluster template")

		// Wait for the cluster to be ready using the utility function
		cluster, err := e2eutil.DiscoveryAndWaitForCluster(ctx, capiframework.DiscoveryAndWaitForClusterInput{
			Getter:    bootstrapClusterProxy.GetClient(),
			Namespace: workloadClusterNamespace,
			Name:      workloadClusterName,
		}, e2eutil.GetInterval(e2eConfig, testName, "wait-cluster"))
		require.NoError(t, err)

		t.Cleanup(func() {
			e2eutil.DumpSpecResourcesAndCleanup(
				ctx,
				bootstrapClusterProxy,
				artifactFolder,
				testNamespace,
				testCancelWatches,
				cluster,
				e2eutil.GetInterval(e2eConfig, testName, "wait-delete-cluster"),
				skipCleanup,
				clusterctlConfigPath,
			)

			testCancelWatches()
		})

		// Wait for the control plane to be initialized
		_, err = e2eutil.DiscoveryAndWaitForHCPToBeReady(ctx, e2eutil.DiscoveryAndWaitForHCPReadyInput{
			Cluster: cluster,
			Lister:  bootstrapClusterProxy.GetClient(),
			Getter:  bootstrapClusterProxy.GetClient(),
		}, e2eutil.GetInterval(e2eConfig, testName, "wait-controllers"))
		require.NoError(t, err)

		fmt.Print("Waiting for MachineDeployment to be ready\n")
		require.Eventually(t, func() bool {
			md := &clusterv1.MachineDeployment{}
			err := bootstrapClusterProxy.GetClient().Get(ctx, client.ObjectKey{
				Namespace: workloadClusterNamespace,
				Name:      workloadClusterName,
			}, md)
			if err != nil {
				return false
			}
			return *md.Status.ReadyReplicas == 2
		}, 5*time.Minute, 10*time.Second, "MachineDeployment failed to become ready")

		fmt.Println("Check kube api connection from the nodes through the proxy")
		machineList := &clusterv1.MachineList{}
		require.NoError(t, bootstrapClusterProxy.GetClient().List(ctx, machineList, client.InNamespace(workloadClusterNamespace), client.MatchingLabels{
			clusterv1.ClusterNameLabel: workloadClusterName,
		}), "Should list machines")

		workloadCluster := bootstrapClusterProxy.GetWorkloadCluster(ctx, workloadClusterNamespace, workloadClusterName, capiframework.WithRESTConfigModifier(func(config *rest.Config) {
			config.Host = "https://localhost:30443"
		}))
		wcs, err := kubernetes.NewForConfig(workloadCluster.GetRESTConfig())
		require.NoError(t, err, "Should get workload clientset")
		require.NoError(t, common.WaitForDaemonSet(ctx, wcs, "konnectivity-agent"))

		podList := &corev1.PodList{}
		err = bootstrapClusterProxy.GetClient().List(ctx, podList, client.InNamespace(testNamespace.Name))
		require.NoError(t, err, "Should list k0smotron pods")
		out, err := podexec.PodExecCmdOutput(ctx, bootstrapClusterProxy.GetClientSet(), bootstrapClusterProxy.GetRESTConfig(), podList.Items[0].Name, testNamespace.Name, "k0s kc logs -n kube-system ds/konnectivity-agent")
		require.NoError(t, err)
		t.Logf("Konnectivity agent logs:\n%s", out)
		require.Contains(t, out, "successfully connected to new proxy server")

		// The kubernetes Service VIP is the first address of the service CIDR.
		svcCIDR := netip.MustParsePrefix(e2eConfig.MustGetVariable("SERVICE_CIDR"))
		healthzURL := "https://" + netip.AddrPortFrom(svcCIDR.Addr().Next(), 443).String() + "/healthz"

		for _, m := range machineList.Items {
			var (
				stdout bytes.Buffer
				stderr bytes.Buffer
			)
			cmd := exec.CommandContext(ctx, "docker", "exec", m.Name, "curl", healthzURL, "--cacert", "/etc/haproxy/certs/ca.crt")
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err = cmd.Run()
			require.NoError(t, err, stderr.String())
			require.Equal(t, "ok", stdout.String(), "Expected to get 'ok' from the healthz endpoint")
		}
		fmt.Println("All good")
	}
}

func detectKindIP(t *testing.T) string {
	// Get the kind cluster IP from the bootstrap cluster
	var nodes corev1.NodeList
	require.NoError(t, bootstrapClusterProxy.GetClient().List(ctx, &nodes), "Should list nodes")

	for _, node := range nodes.Items {
		if node.Spec.ProviderID != "" && len(node.Status.Addresses) > 0 {
			for _, addr := range node.Status.Addresses {
				if addr.Type == corev1.NodeInternalIP {
					// Extract IP from provider ID or use the address directly
					ip := addr.Address
					if ip != "" && ip != "127.0.0.1" {
						return ip
					}
				}
			}
		}
	}

	require.Fail(t, "Failed to detect kind IP")
	return ""
}

// ipDNSName returns a wildcard DNS name resolving to ip. nip.io can't encode IPv6,
// sslip.io can, with ':' replaced by '-'.
func ipDNSName(ip string) string {
	if strings.Contains(ip, ":") {
		return strings.ReplaceAll(ip, ":", "-") + ".sslip.io"
	}
	return ip + ".nip.io"
}

func installHAProxyIngress(t *testing.T, bootstrapClusterProxy capiframework.ClusterProxy) {
	out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", bootstrapClusterProxy.GetKubeconfigPath(), "apply", "-f", "./data/haproxy-ingress.yaml").CombinedOutput()
	t.Log("haproxy ingress installation logs: ", string(out))
	require.NoError(t, err, "should apply HAProxy yaml")
}
