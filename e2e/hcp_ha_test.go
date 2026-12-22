//go:build e2e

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

package e2e

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k0sproject/k0smotron/v2/e2e/util"
	"github.com/stretchr/testify/require"
	capiframework "sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	capiutil "sigs.k8s.io/cluster-api/util"
)

func TestHCPHAEtcd(t *testing.T) {
	setupAndRun(t, hcpHASpec("etcd"))
}

func TestHCPHANATS(t *testing.T) {
	setupAndRun(t, hcpHASpec("nats"))
}

// hcpHASpec creates a 3-replica hosted control plane on the given storage backend and
// joins a worker. Multi-member etcd/NATS clustering is where IP-family bugs surface,
// so this spec also runs in the IPv6 job.
func hcpHASpec(storage string) func(t *testing.T) {
	return func(t *testing.T) {
		testName := "hcp-ha-" + storage

		namespace, cancelNamespaceWatches := util.SetupSpecNamespace(ctx, testName, bootstrapClusterProxy, artifactFolder)

		clusterName := fmt.Sprintf("%s-%s", testName, capiutil.RandomString(6))

		workloadClusterTemplate := clusterctl.ConfigCluster(ctx, clusterctl.ConfigClusterInput{
			ClusterctlConfigPath:     clusterctlConfigPath,
			KubeconfigPath:           bootstrapClusterProxy.GetKubeconfigPath(),
			Flavor:                   "hcp-ha",
			Namespace:                namespace.Name,
			ClusterName:              clusterName,
			KubernetesVersion:        e2eConfig.MustGetVariable(KubernetesVersion),
			ControlPlaneMachineCount: new(int64(3)),
			InfrastructureProvider:   "docker",
			LogFolder:                filepath.Join(artifactFolder, "clusters", bootstrapClusterProxy.GetName()),
			ClusterctlVariables: map[string]string{
				"CLUSTER_NAME": clusterName,
				"NAMESPACE":    namespace.Name,
				"STORAGE_TYPE": storage,
			},
		})
		require.NotNil(t, workloadClusterTemplate)

		require.Eventually(t, func() bool {
			return bootstrapClusterProxy.CreateOrUpdate(ctx, workloadClusterTemplate) == nil
		}, 10*time.Second, 1*time.Second, "Failed to apply the cluster template")

		cluster, err := util.DiscoveryAndWaitForCluster(ctx, capiframework.DiscoveryAndWaitForClusterInput{
			Getter:    bootstrapClusterProxy.GetClient(),
			Namespace: namespace.Name,
			Name:      clusterName,
		}, util.GetInterval(e2eConfig, testName, "wait-cluster"))
		require.NoError(t, err)

		t.Cleanup(func() {
			util.DumpSpecResourcesAndCleanup(
				ctx,
				bootstrapClusterProxy,
				artifactFolder,
				namespace,
				cancelNamespaceWatches,
				cluster,
				util.GetInterval(e2eConfig, testName, "wait-delete-cluster"),
				skipCleanup,
				clusterctlConfigPath,
			)
		})

		// All replicas ready, not just the first one initialized. For NATS this also proves
		// clustering: kine asks for replicas=3 JetStream buckets, which a standalone server rejects.
		_, err = util.DiscoveryAndWaitForHCPToBeReady(ctx, util.DiscoveryAndWaitForHCPReadyInput{
			Cluster: cluster,
			Lister:  bootstrapClusterProxy.GetClient(),
			Getter:  bootstrapClusterProxy.GetClient(),
		}, util.GetInterval(e2eConfig, testName, "wait-control-plane"))
		require.NoError(t, err)

		if storage == "etcd" {
			// Ready etcd pods could still be three single-member clusters; check they joined.
			out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", bootstrapClusterProxy.GetKubeconfigPath(),
				"-n", namespace.Name, "exec", "kmc-"+clusterName+"-etcd-0", "-c", "etcd", "--",
				"etcdctl", "member", "list", "-w", "simple").Output()
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				out = exitErr.Stderr
			}
			require.NoError(t, err, "etcdctl member list: %s", out)
			t.Logf("etcd members:\n%s", out)
			require.Len(t, strings.Split(strings.TrimSpace(string(out)), "\n"), 3, "expected 3 etcd members")
		}

		workloadClusterKubeconfig := getWorkloadClusterKubeconfig(ctx, t, bootstrapClusterProxy, clusterName, namespace.Name)
		verifyWorkerNodesReady(ctx, t, workloadClusterKubeconfig, 1)
	}
}
