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
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"sigs.k8s.io/cluster-api/test/framework"
	capiframework "sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/bootstrap"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
	"sigs.k8s.io/yaml"

	cpv1beta1 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta1"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	"github.com/k0sproject/k0smotron/v2/e2e/mothership"
	"github.com/k0sproject/k0smotron/v2/e2e/util"
)

// Test suite constants for e2e config variables.
const (
	KubernetesVersion                = "KUBERNETES_VERSION"
	KubernetesVersionManagement      = "KUBERNETES_VERSION_MANAGEMENT"
	KubernetesVersionFirstUpgradeTo  = "KUBERNETES_VERSION_FIRST_UPGRADE_TO"
	KubernetesVersionSecondUpgradeTo = "KUBERNETES_VERSION_SECOND_UPGRADE_TO"
	ControlPlaneMachineCount         = "CONTROL_PLANE_MACHINE_COUNT"
	IPFamily                         = "IP_FAMILY"
	PodCIDR                          = "POD_CIDR"
	ServiceCIDR                      = "SERVICE_CIDR"
	SSHPublicKey                     = "SSH_PUBLIC_KEY"
	SSHKeyName                       = "SSH_KEY_NAME"
)

var (
	ctx = ctrl.SetupSignalHandler()

	// watchesCtx is used in log streaming to be able to get canceled via cancelWatches after ending the test suite.
	watchesCtx, cancelWatches = context.WithCancel(ctx)

	// configPath is the path to the e2e config file.
	configPath string

	// e2eConfig to be used for this test, read from configPath.
	e2eConfig *clusterctl.E2EConfig

	// clusterctlConfig is the file which tests will use as a clusterctl config.
	clusterctlConfig string

	// useExistingCluster instructs the test to use the current cluster instead of creating a new one (default discovery rules apply).
	useExistingCluster bool

	// clusterctlConfigPath to be used for this test, created by generating a clusterctl local repository
	// with the providers specified in the configPath.
	clusterctlConfigPath string

	// artifactFolder is the folder to store e2e test artifacts.
	artifactFolder string

	// skipCleanup prevents cleanup of test resources e.g. for debug purposes.
	skipCleanup bool

	// managementClusterProvider manages provisioning of the bootstrap cluster to be used for the e2e tests.
	// Please note that provisioning will be skipped if e2e.use-existing-cluster is provided.
	bootstrapClusterProvider bootstrap.ClusterProvider

	// managementClusterProxy allows to interact with the management cluster to be used for the e2e tests.
	bootstrapClusterProxy capiframework.ClusterProxy

	// flavor is the workload cluster template variant to be used for a particular test.
	flavor string
)

func init() {

	flag.StringVar(&configPath, "config", "", "path to the e2e config file")
	flag.BoolVar(&skipCleanup, "skip-resource-cleanup", false, "if true, the resource cleanup after tests will be skipped")
	flag.StringVar(&artifactFolder, "artifacts-folder", "", "folder where e2e test artifact should be stored")
	flag.BoolVar(&useExistingCluster, "use-existing-cluster", false, "if true, the test uses the current cluster instead of creating a new one (default discovery rules apply)")
	flag.StringVar(&flavor, "flavor", "", "the workload cluster template variant to be used for a particular test")

	// On the k0smotron side we avoid using Gomega for assertions but since we want to use the
	// cluster-api framework as much as possible, the framework assertions require registering
	// a fail handler beforehand.
	gomega.RegisterFailHandler(func(message string, _ ...int) {
		panic(message)
	})
}

func setupAndRun(t *testing.T, test func(t *testing.T)) {
	ctrl.SetLogger(klog.Background())
	flag.Parse()

	err := setupMothership()
	if err != nil {
		panic(err)
	}

	// tearDown is registered via t.Cleanup so it shares LIFO ordering with the rest
	// of the test cleanups. Registered FIRST → runs LAST: spec cleanups and the
	// reconcile-storm assert both still see a live management cluster.
	t.Cleanup(func() {
		if !skipCleanup {
			tearDown(bootstrapClusterProvider, bootstrapClusterProxy)
		}
	})

	// Baseline reconcile counters for k0smotron controllers. The Assert cleanup is
	// registered AFTER test(t) returns so it sits on top of the spec's t.Cleanup
	// stack; LIFO ordering means Assert runs BEFORE the spec's own cleanup (and
	// before tearDown), so the rate measurement does not include deletion-triggered
	// reconciles or hit a torn-down apiserver.
	guard, err := util.NewReconcileStormGuardForNamespace(ctx, bootstrapClusterProxy.GetClientSet(), "k0smotron")
	if err != nil {
		t.Fatalf("baseline reconcile counters: %v", err)
	}

	test(t)

	t.Cleanup(func() {
		guard.Assert(ctx, t, 2.0, nil)
	})
}

func setupMothership() error {
	var err error
	e2eConfig, err = loadE2EConfig(ctx, configPath)
	if err != nil {
		return fmt.Errorf("failed to load e2e config: %w", err)
	}

	if flavor == "InPlaceCAPI" {
		e2eConfig.Variables["EXP_IN_PLACE_UPDATES"] = "true"
		e2eConfig.Variables["K0SMOTRON_FEATURE_GATES"] = "InPlaceUpdates=true"
	}

	// IP_FAMILY can be overridden via env (the e2e config prefers env over file values).
	// Switch the workload network with it so templates stay family-agnostic.
	// This only reaches templates through the generated clusterctl repository: a custom
	// clusterctlConfig keeps whatever POD_CIDR/SERVICE_CIDR it defines.
	if e2eConfig.MustGetVariable(IPFamily) == "IPv6" {
		e2eConfig.Variables[PodCIDR] = "fd00::/108"
		e2eConfig.Variables[ServiceCIDR] = "fd01::/108"
		if clusterctlConfig != "" {
			fmt.Println("WARNING: IP_FAMILY=IPv6 with a custom clusterctl config; POD_CIDR/SERVICE_CIDR come from that config")
		}
	}

	if clusterctlConfig == "" {
		clusterctlConfigPath = clusterctl.CreateRepository(ctx, clusterctl.CreateRepositoryInput{
			E2EConfig:        e2eConfig,
			RepositoryFolder: filepath.Join(artifactFolder, "repository"),
		})
	} else {
		clusterctlConfigPath = clusterctlConfig
	}

	scheme, err := initScheme()
	if err != nil {
		return err
	}

	kubeconfigPath := ""
	if !useExistingCluster {
		bootstrapClusterProvider = bootstrap.CreateKindBootstrapClusterAndLoadImages(ctx, bootstrap.CreateKindBootstrapClusterAndLoadImagesInput{
			Name:               e2eConfig.ManagementClusterName,
			Images:             e2eConfig.Images,
			KubernetesVersion:  e2eConfig.MustGetVariable(KubernetesVersionManagement),
			RequiresDockerSock: e2eConfig.HasDockerProvider(),
			IPFamily:           e2eConfig.MustGetVariable(IPFamily),
			LogFolder:          filepath.Join(artifactFolder, "kind"),
			ExtraPortMappings: []v1alpha4.PortMapping{
				{
					ContainerPort: 32143, // haproxy ingress port
					HostPort:      32143,
				},
				{
					ContainerPort: 30443, // HCP api nodeport
					HostPort:      30443,
				},
			},
		})
		if bootstrapClusterProvider == nil {
			return errors.New("failed to create a management cluster")
		}
		kubeconfigPath = bootstrapClusterProvider.GetKubeconfigPath()
	} else {
		fmt.Println("Using an existing bootstrap cluster")
	}

	bootstrapClusterProxy = capiframework.NewClusterProxy("bootstrap", kubeconfigPath, scheme, framework.WithMachineLogCollector(framework.DockerLogCollector{}))
	if bootstrapClusterProxy == nil {
		return errors.New("failed to get a management cluster proxy")
	}

	err = mothership.InitAndWatchControllerLogs(watchesCtx, clusterctl.InitManagementClusterAndWatchControllerLogsInput{
		ClusterProxy:              bootstrapClusterProxy,
		ClusterctlConfigPath:      clusterctlConfigPath,
		InfrastructureProviders:   e2eConfig.InfrastructureProviders(),
		DisableMetricsCollection:  true,
		BootstrapProviders:        []string{"k0sproject-k0smotron"},
		ControlPlaneProviders:     []string{"k0sproject-k0smotron"},
		RuntimeExtensionProviders: []string{"k0sproject-k0smotron"},
		LogFolder:                 filepath.Join(artifactFolder, "capi"),
	}, util.GetInterval(e2eConfig, "bootstrap", "wait-deployment-available"))
	if err != nil {
		return fmt.Errorf("failed to init management cluster: %w", err)
	}

	// Enable plain-HTTP, unauthenticated metrics on the k0smotron controllers so e2e
	// reconcile-storm guards can scrape /metrics via the apiserver pod-proxy without
	// dealing with TLS or token-based auth. Prod manifests are unchanged.
	if err := util.EnableInsecureMetricsForNamespace(ctx, bootstrapClusterProxy.GetClientSet(), "k0smotron"); err != nil {
		return fmt.Errorf("failed to enable insecure metrics: %w", err)
	}

	return nil
}

func tearDown(bootstrapClusterProvider bootstrap.ClusterProvider, bootstrapClusterProxy framework.ClusterProxy) {
	cancelWatches()
	if bootstrapClusterProxy != nil {
		bootstrapClusterProxy.Dispose(ctx)
	}
	if bootstrapClusterProvider != nil {
		bootstrapClusterProvider.Dispose(ctx)
	}
}

func initScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	capiframework.TryAddDefaultSchemes(s)
	err := cpv1beta1.AddToScheme(s)
	if err != nil {
		return nil, err
	}
	err = cpv1beta2.AddToScheme(s)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func loadE2EConfig(ctx context.Context, configPath string) (*clusterctl.E2EConfig, error) {
	configData, err := os.ReadFile(configPath)

	if err != nil {
		return nil, fmt.Errorf("failed to read the e2e test config file: %w", err)
	}

	config := &clusterctl.E2EConfig{}
	err = yaml.Unmarshal(configData, config)
	if err != nil {
		return nil, fmt.Errorf("failed to convert the e2e test config file to yaml: %w", err)
	}

	err = config.ResolveReleases(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve release markers in e2e test config file: %w", err)
	}

	config.Defaults()
	config.AbsPaths(filepath.Dir(configPath))

	return config, nil
}
