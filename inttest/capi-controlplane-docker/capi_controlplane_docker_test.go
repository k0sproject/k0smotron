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

package capicontolplanedocker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	"github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	"github.com/k0sproject/k0smotron/v2/inttest/util"
)

type CAPIControlPlaneDockerSuite struct {
	suite.Suite
	client           *kubernetes.Clientset
	restConfig       *rest.Config
	clusterYamlsPath string
	ctx              context.Context
}

func TestCAPIControlPlaneDockerSuite(t *testing.T) {
	s := CAPIControlPlaneDockerSuite{}
	suite.Run(t, &s)
}

func (s *CAPIControlPlaneDockerSuite) SetupSuite() {
	kubeConfigPath := os.Getenv("KUBECONFIG")
	s.Require().NotEmpty(kubeConfigPath, "KUBECONFIG env var must be set and point to kind cluster")
	// Get kube client from kubeconfig
	restCfg, err := clientcmd.BuildConfigFromFlags("", kubeConfigPath)
	s.Require().NoError(err)
	s.Require().NotNil(restCfg)
	s.restConfig = restCfg

	// Get kube client from kubeconfig
	kubeClient, err := kubernetes.NewForConfig(restCfg)
	s.Require().NoError(err)
	s.Require().NotNil(kubeClient)
	s.client = kubeClient

	tmpDir := s.T().TempDir()
	s.clusterYamlsPath = tmpDir + "/cluster.yaml"
	s.Require().NoError(os.WriteFile(s.clusterYamlsPath, []byte(dockerClusterYaml), 0644))

	s.ctx, _ = util.NewSuiteContext(s.T())
}

func (s *CAPIControlPlaneDockerSuite) TestCAPIControlPlaneDocker() {

	// Apply the child cluster objects
	s.applyClusterObjects()
	defer func() {
		keep := os.Getenv("KEEP_AFTER_TEST")
		if keep == "true" {
			return
		}
		if keep == "on-failure" && s.T().Failed() {
			return
		}
		s.T().Log("Deleting cluster objects")
		s.Require().NoError(util.DeleteCluster(context.WithoutCancel(s.ctx), "docker-test-cluster"))
	}()
	s.T().Log("cluster objects applied, waiting for cluster to be ready")

	var localPort int
	// nolint:staticcheck
	err := wait.PollImmediateUntilWithContext(s.ctx, 1*time.Second, func(ctx context.Context) (bool, error) {
		localPort, _ = getLBPort(ctx, "docker-test-cluster-lb")
		return localPort > 0, nil
	})
	s.Require().NoError(err)

	s.T().Log("waiting to see admin kubeconfig secret")
	kmcKC, err := util.GetKMCClientSet(s.ctx, s.client, "docker-test-cluster", "default", localPort)
	s.Require().NoError(err)

	err = wait.PollUntilContextCancel(s.ctx, 1*time.Second, true, func(_ context.Context) (bool, error) {
		b, _ := s.client.RESTClient().
			Get().
			AbsPath("/healthz").
			DoRaw(context.Background())

		return string(b) == "ok", nil
	})
	s.Require().NoError(err)

	err = wait.PollUntilContextCancel(s.ctx, 1*time.Second, true, func(ctx context.Context) (bool, error) {
		var cluster v1beta2.Cluster
		err = s.client.RESTClient().
			Get().
			AbsPath("/apis/cluster.x-k8s.io/v1beta2/namespaces/default/clusters/docker-test-cluster").
			Do(ctx).
			Into(&cluster)

		clusterIDAnnotation, found := cluster.GetAnnotations()[cpv1beta2.K0sClusterIDAnnotation]
		return found && strings.Contains(clusterIDAnnotation, "kube-system"), nil
	})
	s.Require().NoError(err)

	controlPlaneMachineName := ""
	// nolint:staticcheck
	err = wait.PollImmediateUntilWithContext(s.ctx, 1*time.Second, func(ctx context.Context) (bool, error) {
		machines, err := util.GetControlPlaneMachinesByKcpName(ctx, "docker-test", "default", s.client)
		if err != nil {
			return false, nil //nolint:nilerr // wait.Poll stops retrying if it gets an error.
		}

		if len(machines) != 3 {
			return false, nil
		}

		for i := range machines {
			nodeName := fmt.Sprintf("docker-test-cluster-%s", machines[i].GetName())
			output, err := exec.CommandContext(ctx, "docker", "exec", nodeName, "k0s", "status").Output()
			if err != nil {
				return false, nil //nolint:nilerr // wait.Poll stops retrying if it gets an error.
			}

			if !strings.Contains(string(output), "Version:") {
				return false, nil
			}
		}

		controlPlaneMachineName = fmt.Sprintf("docker-test-cluster-%s", machines[0].GetName())
		return true, nil
	})
	s.Require().NoError(err)

	s.T().Log("waiting for node to be ready")
	s.Require().NoError(util.WaitForNodeReadyStatus(s.ctx, kmcKC, "docker-test-worker-0", corev1.ConditionTrue))

	s.T().Log("verifying k0s.yaml")
	k0sConfig, err := getDockerNodeFile(s.ctx, controlPlaneMachineName, "/etc/k0s.yaml")
	s.Require().NoError(err)
	s.Require().Contains(k0sConfig, "controlPlaneLoadBalancing")
	s.Require().Contains(k0sConfig, "192.168.0.0/16")

	s.T().Log("verifying cloud-init extras")
	preStartFile, err := getDockerNodeFile(s.ctx, controlPlaneMachineName, "/tmp/pre-start")
	s.Require().NoError(err)
	s.Require().Equal("pre-start", preStartFile)
	postStartFile, err := getDockerNodeFile(s.ctx, controlPlaneMachineName, "/tmp/post-start")
	s.Require().NoError(err)
	s.Require().Equal("post-start", postStartFile)
	preStartFile, err = getDockerNodeFile(s.ctx, "docker-test-cluster-docker-test-worker-0", "/tmp/pre-start")
	s.Require().NoError(err)
	s.Require().Equal("pre-start", preStartFile)
	postStartFile, err = getDockerNodeFile(s.ctx, "docker-test-cluster-docker-test-worker-0", "/tmp/post-start")
	s.Require().NoError(err)
	s.Require().Equal("post-start", postStartFile)
	customFile, err := getDockerNodeFile(s.ctx, "docker-test-cluster-docker-test-worker-0", "/tmp/custom")
	s.Require().NoError(err)
	s.Require().Equal("custom", customFile)
	extraFile, err := getDockerNodeFile(s.ctx, "docker-test-cluster-docker-test-worker-0", "/tmp/test-file")
	s.Require().NoError(err)
	s.Require().Equal("test-file", extraFile)
	extraFileFromSecret, err := getDockerNodeFile(s.ctx, controlPlaneMachineName, "/tmp/test-file-secret")
	s.Require().NoError(err)
	s.Require().Equal("test", extraFileFromSecret)
	customControllerFile, err := getDockerNodeFile(s.ctx, controlPlaneMachineName, "/tmp/custom")
	s.Require().NoError(err)
	s.Require().Equal("custom", customControllerFile)
	extraFileFromSecret, err = getDockerNodeFile(s.ctx, "docker-test-cluster-docker-test-worker-0", "/tmp/test-file-secret")
	s.Require().NoError(err)
	s.Require().Equal("test", extraFileFromSecret)

	err = s.client.RESTClient().
		Delete().
		AbsPath("/apis/infrastructure.cluster.x-k8s.io/v1beta2/namespaces/default/devmachines/docker-test-2").
		Do(s.ctx).
		Error()

	err = wait.PollUntilContextCancel(s.ctx, 100*time.Millisecond, true, func(_ context.Context) (bool, error) {
		var obj unstructured.UnstructuredList
		err := s.client.RESTClient().
			Get().
			AbsPath("/apis/cluster.x-k8s.io/v1beta1/namespaces/default/machines").
			Do(s.ctx).
			Into(&obj)
		if err != nil {
			return false, nil //nolint:nilerr // wait.Poll stops retrying if it gets an error.
		}

		// We expect 4 machines: 3 control plane and 1 worker
		return len(obj.Items) == 4, nil
	})
	s.Require().NoError(err)

	err = wait.PollUntilContextCancel(s.ctx, 1*time.Second, true, func(_ context.Context) (bool, error) {
		b, _ := s.client.RESTClient().
			Get().
			AbsPath("/healthz").
			DoRaw(context.Background())

		return string(b) == "ok", nil
	})
	s.Require().NoError(err)

}

func (s *CAPIControlPlaneDockerSuite) applyClusterObjects() {
	// Exec via kubectl
	out, err := exec.CommandContext(s.ctx, "kubectl", "apply", "-f", s.clusterYamlsPath).CombinedOutput()
	s.Require().NoError(err, "failed to apply cluster objects: %s", string(out))
}

func getDockerNodeFile(ctx context.Context, nodeName string, path string) (string, error) {
	output, err := exec.CommandContext(ctx, "docker", "exec", nodeName, "cat", path).Output()
	if err != nil {
		return "", fmt.Errorf("failed to get file %s from node %s: %w", path, nodeName, err)
	}

	return string(string(output)), nil
}

func GetKMCClientSet(ctx context.Context, kc *kubernetes.Clientset, name string, namespace string) (*kubernetes.Clientset, error) {
	secretName := fmt.Sprintf("%s-kubeconfig", name)
	// Wait first to see the secret exists
	if err := util.WaitForSecret(ctx, kc, secretName, namespace); err != nil {
		return nil, err
	}
	kubeConf, err := kc.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	kmcCfg, err := clientcmd.RESTConfigFromKubeConfig([]byte(kubeConf.Data["value"]))
	if err != nil {
		return nil, err
	}

	return kubernetes.NewForConfig(kmcCfg)
}

func getLBPort(ctx context.Context, name string) (int, error) {
	b, err := exec.CommandContext(ctx, "docker", "inspect", name, "--format", "{{json .NetworkSettings.Ports}}").Output()
	if err != nil {
		return 0, fmt.Errorf("failed to get inspect info from container %s: %w", name, err)
	}

	var ports map[string][]map[string]string
	err = json.Unmarshal(b, &ports)
	if err != nil {
		return 0, fmt.Errorf("failed to unmarshal inspect info from container %s: %w", name, err)
	}

	return strconv.Atoi(ports["6443/tcp"][0]["HostPort"])
}

var dockerClusterYaml = `
apiVersion: cluster.x-k8s.io/v1beta1
kind: Cluster
metadata:
  name: docker-test-cluster
  namespace: default
spec:
  clusterNetwork:
    pods:
      cidrBlocks:
      - 192.168.0.0/16
    serviceDomain: cluster.local
    services:
      cidrBlocks:
      - 10.128.0.0/12
  controlPlaneRef:
    apiVersion: controlplane.cluster.x-k8s.io/v1beta1
    kind: K0sControlPlane
    name: docker-test
  infrastructureRef:
    apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
    kind: DevCluster
    name: docker-test
---
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: DevMachineTemplate
metadata:
  name: docker-test-cp-template
  namespace: default
spec:
  template:
    spec:
      backend:
        docker:
          customImage: kindest/node:v1.31.0
---
apiVersion: controlplane.cluster.x-k8s.io/v1beta1
kind: K0sControlPlane
metadata:
  name: docker-test
  namespace: default
spec:
  replicas: 3
  version: v1.33.3+k0s.0
  k0sConfigSpec:
    k0s:
      apiVersion: k0s.k0sproject.io/v1beta1
      kind: ClusterConfig
      metadata:
        name: k0s
      spec:
        api:
          k0sApiPort: 14443
          extraArgs:
            anonymous-auth: "true"
        telemetry:
          enabled: false
        network:
          controlPlaneLoadBalancing:
            enabled: false
    files:
    - path: /tmp/test-file-secret
      contentFrom:
        secretRef:
          name: test-file-secret
          key: value
    preStartCommands:
      - echo -n "pre-start" > /tmp/pre-start
    postStartCommands:
      - echo -n "post-start" > /tmp/post-start
    customUserDataRef:
      configMapRef:
        name: custom-user-data
        key: customUserData
  machineTemplate:
    spec:
      infrastructureRef:
        apiGroup: infrastructure.cluster.x-k8s.io
        kind: DevMachineTemplate
        name: docker-test-cp-template
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: custom-user-data
  namespace: default
data:
  customUserData: |
   runcmd:
     - echo -n "custom" > /tmp/custom
---
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: DevCluster
metadata:
  name: docker-test
  namespace: default
spec:
  backend:
    docker: {}
---
apiVersion: cluster.x-k8s.io/v1beta1
kind: Machine
metadata:
  name:  docker-test-worker-0
  namespace: default
spec:
  version: v1.33.2+k0s.0
  clusterName: docker-test-cluster
  bootstrap:
    configRef:
      apiVersion: bootstrap.cluster.x-k8s.io/v1beta1
      kind: K0sWorkerConfig
      name: docker-test-worker-0
  infrastructureRef:
    apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
    kind: DevMachine
    name: docker-test-worker-0
---
apiVersion: bootstrap.cluster.x-k8s.io/v1beta1
kind: K0sWorkerConfig
metadata:
  name: docker-test-worker-0
  namespace: default
spec:
  args:
    - --labels=k0sproject.io/foo=bar
  preStartCommands:
    - echo -n "pre-start" > /tmp/pre-start
  postStartCommands:
    - echo -n "post-start" > /tmp/post-start
  files:
    - path: /tmp/test-file
      content: test-file
    - path: /tmp/test-file-secret
      contentFrom:
        secretRef:
          name: test-file-secret
          key: value
  customUserDataRef:
    configMapRef:
      name: custom-user-data
      key: customUserData
---
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: DevMachine
metadata:
  name: docker-test-worker-0
  namespace: default
spec:
  backend:
    docker:
      customImage: kindest/node:v1.31.0
---
apiVersion: v1
kind: Secret
metadata:
  name: test-file-secret
  namespace: default
type: Opaque
data:
  value: dGVzdA==
`
