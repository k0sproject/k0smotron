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

package main

import (
	"context"
	"crypto/md5"
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/spf13/pflag"
	uberzap "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimev1 "sigs.k8s.io/cluster-api/api/runtime/v1beta2"
	clusterctlv1 "sigs.k8s.io/cluster-api/cmd/clusterctl/api/v1alpha3"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/util/flags"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	capictrl "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	bootstrapv1beta1 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta1"
	bootstrapv1beta2 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	cpv1beta1 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta1"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	infrastructurev1beta1 "github.com/k0sproject/k0smotron/v2/api/infrastructure/v1beta1"
	infrastructurev1beta2 "github.com/k0sproject/k0smotron/v2/api/infrastructure/v1beta2"
	k0smotronv1beta1 "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta1"
	k0smotronv1beta2 "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	"github.com/k0sproject/k0smotron/v2/internal/controller/bootstrap"
	"github.com/k0sproject/k0smotron/v2/internal/controller/controlplane"
	"github.com/k0sproject/k0smotron/v2/internal/controller/infrastructure"
	controller "github.com/k0sproject/k0smotron/v2/internal/controller/k0smotron.io"
	kcontrollerutil "github.com/k0sproject/k0smotron/v2/internal/controller/util"
	"github.com/k0sproject/k0smotron/v2/internal/featuregate"
	//+kubebuilder:scaffold:imports
)

var (
	scheme             = runtime.NewScheme()
	setupLog           = ctrl.Log.WithName("setup")
	enabledControllers = map[string]bool{
		bootstrapController:      true,
		controlPlaneController:   true,
		infrastructureController: true,
	}
	featureGates   string
	tokenTTL       time.Duration
	managerOptions = flags.ManagerOptions{}

	// k0sStableVersionURL is where the default k0s version for k0smotron Clusters is resolved from.
	k0sStableVersionURL string
)

const (
	allControllers = "all"
	// CAPI controllers flags
	bootstrapController      = "bootstrap"
	controlPlaneController   = "control-plane"
	infrastructureController = "infrastructure"
	// Standalone controller flag
	standaloneController = "standalone"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(k0smotronv1beta1.AddToScheme(scheme))
	utilruntime.Must(k0smotronv1beta2.AddToScheme(scheme))
	utilruntime.Must(bootstrapv1beta1.AddToScheme(scheme))
	utilruntime.Must(bootstrapv1beta2.AddToScheme(scheme))

	// Register cluster-api types
	utilruntime.Must(clusterv1.AddToScheme(scheme))
	utilruntime.Must(cpv1beta1.AddToScheme(scheme))
	utilruntime.Must(cpv1beta2.AddToScheme(scheme))
	utilruntime.Must(infrastructurev1beta1.AddToScheme(scheme))
	utilruntime.Must(infrastructurev1beta2.AddToScheme(scheme))
	// Register apiextensions so the control-plane controller can read provider
	// CRDs to determine the CAPI contract version when patching infra status.
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(runtimev1.AddToScheme(scheme))
	utilruntime.Must(clusterctlv1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	var (
		metricsAddr          string // deprecated, use capi's diagnostics-address instead
		enableLeaderElection bool
		secureMetrics        bool // deprecated, use capi's insecure-diagnostics instead
		enableHTTP2          bool // deprecated
		probeAddr            string
		enabledController    string
		concurrency          int
		watchFilter          string
		namespace            string
	)

	pflag.CommandLine.StringVar(&metricsAddr, "metrics-bind-address", ":8443", "[Deprecated, use --diagnostics-address instead] The address the metric endpoint binds to. "+
		"Use :8080 for http and :8443 for https. Setting to 0 will disable the metrics endpoint.")
	pflag.CommandLine.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	pflag.CommandLine.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	pflag.CommandLine.BoolVar(&secureMetrics, "metrics-secure", true,
		"[Deprecated, use --insecure-diagnostics instead] If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	pflag.CommandLine.BoolVar(&enableHTTP2, "enable-http2", false,
		"[Deprecated] If set, HTTP/2 will be enabled for the metrics and webhook servers")
	pflag.CommandLine.StringVar(&featureGates, "feature-gates", "", "feature gates to enable (comma separated list of key=value pairs)")
	pflag.CommandLine.IntVar(&concurrency, "concurrency", 5, "controller concurrency, default: 5")

	pflag.CommandLine.StringVar(&enabledController, "enable-controller", "", "The controller to enable. Default: all")
	pflag.CommandLine.StringVar(&watchFilter, "watch-filter", "", "Label value used to filter reconciled objects via label "+clusterv1.WatchLabel+"=<value>. Enables running multiple provider instances in the same cluster.")
	pflag.CommandLine.DurationVar(&tokenTTL, "bootstrap-token-ttl", bootstrap.DefaultTokenTTL,
		"The amount of time the bootstrap token will be valid. The token is refreshed until the machine joins the cluster, and deleted once it has joined.")
	pflag.CommandLine.StringVar(&k0sStableVersionURL, "k0s-stable-version-url", kcontrollerutil.DefaultK0sStableVersionURL,
		"URL to resolve the default k0s version of k0smotron Clusters from, when spec.version is not set. Falls back to "+k0smotronv1beta2.DefaultK0SVersion+" if it can't be fetched. Set it empty to always use the fallback (e.g. air-gapped environments).")
	pflag.CommandLine.StringVar(&namespace, "namespace", "", "Namespace that the controller watches to reconcile cluster-api objects. If unspecified, all namespaces are watched.")
	opts := zap.Options{
		Development: true,
		// Only Panic/Fatal get an automatic stack trace; Error logs stay clean.
		StacktraceLevel: zapcore.PanicLevel,
		ZapOpts:         []uberzap.Option{uberzap.AddCaller()},
	}
	opts.BindFlags(flag.CommandLine)
	flags.AddManagerOptions(pflag.CommandLine, &managerOptions)
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()

	err := featuregate.Configure(featureGates, os.Getenv(featuregate.EnvVarName))
	if err != nil {
		setupLog.Error(err, "unable to configure feature gates, the provided flags will be ignored")
	}

	if enabledController != "" && enabledController != allControllers {
		enabledControllers = map[string]bool{
			enabledController: true,
		}
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if featuregate.IsEnabled(featuregate.InPlaceVersionWithDeleteFirst) {
		setupLog.Info("WARNING: feature gate InPlaceVersionWithDeleteFirst is experimental, has no support guarantees and could be removed once the K0sControlPlane API can combine update strategies")
	}

	var metricsOpts metricsserver.Options
	{
		tlsOpts, newMetricsOpts, err := flags.GetManagerOptions(managerOptions)
		if err != nil {
			setupLog.Error(err, "unable to start manager: invalid flags")
			os.Exit(1)
		}

		// this protocols list is not required starting golang.org/x/net@v0.17.0
		// see: https://github.com/advisories/GHSA-qppj-fm5r-hxr3
		// see: https://github.com/advisories/GHSA-4374-p667-p6c8
		disableHTTP2 := func(c *tls.Config) {
			setupLog.Info("disabling http/2")
			c.NextProtos = []string{"http/1.1"}
		}
		if !enableHTTP2 {
			tlsOpts = append(tlsOpts, disableHTTP2)
		}

		metricsOpts = *newMetricsOpts
		metricsOpts.TLSOpts = tlsOpts

		diagnosticsAddressSet := pflag.CommandLine.Changed("diagnostics-address") && pflag.Lookup("diagnostics-address").Value.String() != ":8443"
		insecureDiagnosticsSet := pflag.CommandLine.Changed("insecure-diagnostics")

		if !diagnosticsAddressSet {
			metricsOpts.BindAddress = metricsAddr
			setupLog.Info("Using legacy metrics configuration",
				"bindAddress", metricsAddr)
		}
		if !insecureDiagnosticsSet {
			metricsOpts.SecureServing = secureMetrics
			if secureMetrics {
				metricsOpts.FilterProvider = filters.WithAuthenticationAndAuthorization
			}
			setupLog.Info("Using legacy metrics configuration",
				"secureServing", secureMetrics)
		}
	}

	cacheOptions, err := newCacheOptions(namespace, watchFilter)
	if err != nil {
		setupLog.Error(err, "unable to parse watch flags")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsOpts,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       fmt.Sprintf("%x.k0smotron.io", md5.Sum([]byte(enabledController))),
		Cache:                  cacheOptions,
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{
					&corev1.ConfigMap{},
					&corev1.Secret{},
				},
				Unstructured: true,
			},
		},
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	restConfig, err := ctrl.GetConfig()
	if err != nil {
		setupLog.Error(err, "unable to get cluster config")
		os.Exit(1)
	}
	clientSet, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		setupLog.Error(err, "unable to get kubernetes clientset")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()

	discoveryClient, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to create discovery client")
		os.Exit(1)
	}

	isCAPICoreProviderInstalled, err := isCAPIControllerEnabled(discoveryClient)
	if err != nil {
		setupLog.Error(err, "unable to determine if CAPI core provider is installed")
		os.Exit(1)
	}

	//+kubebuilder:scaffold:builder
	ctrlOptions := capictrl.Options{
		MaxConcurrentReconciles: concurrency,
	}

	// setup controllers based on the enabled controllers and whether the CAPI core provider is installed
	setupControllersOrDie(ctx, isCAPICoreProviderInstalled, mgr, clientSet, restConfig, watchFilter, ctrlOptions)

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func newCacheOptions(namespace, watchFilter string) (cache.Options, error) {
	req, _ := labels.NewRequirement(clusterv1.ClusterNameLabel, selection.Exists, nil)
	clusterSecretCacheSelector := labels.NewSelector().Add(*req)

	var watchSelector labels.Selector
	if watchFilter != "" {
		filterReq, err := labels.NewRequirement(clusterv1.WatchLabel, selection.Equals, []string{watchFilter})
		if err != nil {
			return cache.Options{}, err
		}
		watchSelector = labels.NewSelector().Add(*filterReq)
	}

	opts := cache.Options{
		DefaultLabelSelector: watchSelector,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}: {
				Label: clusterSecretCacheSelector,
			},
		},
	}

	if namespace != "" {
		opts.DefaultNamespaces = map[string]cache.Config{namespace: {}}
	}

	return opts, nil
}

func isControllerEnabled(controllerName string) bool {
	return enabledControllers[controllerName]
}

// isCAPIControllerEnabled checks if the Cluster API core provider is installed in the cluster by using the discovery client
// which checks if the "cluster.x-k8s.io" API group is present, considering it as an indication that the CAPI core provider
// is installed.
func isCAPIControllerEnabled(dc *discovery.DiscoveryClient) (bool, error) {
	apiGroups, err := dc.ServerGroups()
	if err != nil {
		return false, fmt.Errorf("failed to get server groups: %w", err)
	}

	for _, group := range apiGroups.Groups {
		if group.Name == "cluster.x-k8s.io" {
			return true, nil
		}
	}

	return false, nil
}

func setupControllersOrDie(ctx context.Context, isCAPICoreProviderInstalled bool, mgr manager.Manager, clientSet *kubernetes.Clientset, restConfig *rest.Config, watchFilter string, opts capictrl.Options) {
	switch {
	// CAPI might be installed, but the standalone controller is explicitly enabled, which means the
	// CAPI controllers should not be started.
	case isCAPICoreProviderInstalled && !isControllerEnabled(standaloneController):
		// This setup can include the following controllers depending on the k0smotron deployment 'enable-controller' flag:
		// - bootstrap controller
		// - control-plane controller (includes standalone controllers)
		// - infrastructure controller
		// CAPI integration definition: https://docs.k0smotron.io/stable/usage-overview/#cluster-api-integration
		setupLog.Info("Setting up controllers for k0smotron Cluster API integration")
		setupCAPIControllersOrDie(ctx, mgr, clientSet, restConfig, watchFilter, opts)
	default:
		// This setup includes only the standalone controllers.
		// Standalone definition: https://docs.k0smotron.io/stable/usage-overview/#standalone
		setupLog.Info("Setting up k0smotron standalone controllers")
		setStandaloneControllersOrDie(mgr, clientSet, restConfig, opts)
	}
}

func setStandaloneControllersOrDie(mgr manager.Manager, clientSet *kubernetes.Clientset, restConfig *rest.Config, opts capictrl.Options) {
	_ = mgr.AddReadyzCheck("webhook-check", mgr.GetWebhookServer().StartedChecker())
	if err := (&controller.ClusterReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		ClientSet:  clientSet,
		RESTConfig: restConfig,
		Recorder:   mgr.GetEventRecorderFor("cluster-reconciler"),
	}).SetupWithManager(mgr, opts); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "K0smotronCluster")
		os.Exit(1)
	}

	stableVersion := &kcontrollerutil.K0sStableVersionResolver{
		URL:      k0sStableVersionURL,
		Fallback: k0smotronv1beta2.DefaultK0SVersion,
	}
	if err := k0smotronv1beta2.SetupK0smotronClusterWebhookWithManager(mgr, &k0smotronv1beta2.ClusterDefaulter{
		DefaultVersion: stableVersion.Resolve,
	}); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "k0smotron.Cluster")
		os.Exit(1)
	}

	if err := (&controller.JoinTokenRequestReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		ClientSet:  clientSet,
		RESTConfig: restConfig,
	}).SetupWithManager(mgr, opts); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "JoinTokenRequest")
		os.Exit(1)
	}
}

func setupCAPIControllersOrDie(ctx context.Context, mgr manager.Manager, clientSet *kubernetes.Clientset, restConfig *rest.Config, watchFilter string, ctrlOptions capictrl.Options) {
	secretCachingClient, err := client.New(mgr.GetConfig(), client.Options{
		HTTPClient: mgr.GetHTTPClient(),
		Scheme:     mgr.GetScheme(),
		Cache: &client.CacheOptions{
			Reader: mgr.GetCache(),
		},
	})
	if err != nil {
		setupLog.Error(err, "unable to create secret caching client")
		os.Exit(1)
	}

	clusterCache, err := clustercache.SetupWithManager(ctx, mgr, clustercache.Options{
		SecretClient: secretCachingClient,
		Cache:        clustercache.CacheOptions{},
		Client: clustercache.ClientOptions{
			UserAgent: "k0smotron",
			Cache: clustercache.ClientCacheOptions{
				DisableFor: []client.Object{
					// Don't cache ConfigMaps & Secrets.
					&corev1.ConfigMap{},
					&corev1.Secret{},
				},
			},
		},
	}, ctrlOptions)
	if err != nil {
		setupLog.Error(err, "Unable to create ClusterCache")
		os.Exit(1)
	}

	// ProviderID controller needs to run if either bootstrap or infrastructure controllers are running
	// as both of them create/update Machines.
	enableProviderIDController := false

	if isControllerEnabled(bootstrapController) {
		setupLog.Info("Setting up bootstrap controllers")
		if err = (&bootstrap.Controller{
			Client:              mgr.GetClient(),
			SecretCachingClient: secretCachingClient,
			ClusterCache:        clusterCache,
			Scheme:              mgr.GetScheme(),
			ClientSet:           clientSet,
			RESTConfig:          restConfig,
			TokenTTL:            tokenTTL,
			WatchFilterValue:    watchFilter,
		}).SetupWithManager(ctx, mgr, ctrlOptions); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Bootstrap")
			os.Exit(1)
		}
		if err = (&bootstrap.ControlPlaneController{
			Client:              mgr.GetClient(),
			SecretCachingClient: secretCachingClient,
			ClusterCache:        clusterCache,
			Scheme:              mgr.GetScheme(),
			ClientSet:           clientSet,
			RESTConfig:          restConfig,
			TokenTTL:            tokenTTL,
			WatchFilterValue:    watchFilter,
		}).SetupWithManager(ctx, mgr, ctrlOptions); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Bootstrap")
			os.Exit(1)
		}

		if err = bootstrapv1beta2.SetupK0sWorkerConfigWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create validation webhook", "webhook", "K0sWorkerConfigValidator")
			os.Exit(1)
		}

		enableProviderIDController = true
	}

	if isControllerEnabled(controlPlaneController) {
		setupLog.Info("Setting up control plane controllers")
		// If 'control-plane' CAPI controller is explicitly enabled, it means also standalone controllers must be enabled
		setStandaloneControllersOrDie(mgr, clientSet, restConfig, ctrlOptions)

		if err = (&controlplane.K0smotronController{
			Client:              mgr.GetClient(),
			SecretCachingClient: secretCachingClient,
			ClusterCache:        clusterCache,
			Scheme:              mgr.GetScheme(),
			ClientSet:           clientSet,
			RESTConfig:          restConfig,
		}).SetupWithManager(mgr, ctrlOptions); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "K0smotronControlPlane")
			os.Exit(1)
		}

		if err = (&controlplane.K0sController{
			Client:              mgr.GetClient(),
			APIReader:           mgr.GetAPIReader(),
			SecretCachingClient: secretCachingClient,
			ClusterCache:        clusterCache,
			ClientSet:           clientSet,
			RESTConfig:          restConfig,
		}).SetupWithManager(mgr, ctrlOptions); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "K0sController")
			os.Exit(1)
		}

		if err = cpv1beta2.SetupK0sControlPlaneWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create validation webhook", "webhook", "K0sControlPlaneValidator")
			os.Exit(1)
		}

		if err = (&cpv1beta2.K0smotronControlPlaneValidator{}).SetupK0smotronControlPlaneWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create validation webhook", "webhook", "K0smotronControlPlaneValidator")
			os.Exit(1)
		}
	}

	if isControllerEnabled(infrastructureController) {
		setupLog.Info("Setting up infrastructure controllers")
		if err = (&infrastructure.RemoteMachineController{
			Client:              mgr.GetClient(),
			SecretCachingClient: secretCachingClient,
			Scheme:              mgr.GetScheme(),
			ClientSet:           clientSet,
			RESTConfig:          restConfig,
			WatchFilterValue:    watchFilter,
		}).SetupWithManager(ctx, mgr, ctrlOptions); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "RemoteMachine")
			os.Exit(1)
		}

		if err = (&infrastructure.ClusterController{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			WatchFilterValue: watchFilter,
		}).SetupWithManager(ctx, mgr, ctrlOptions); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "RemoteCluster")
			os.Exit(1)
		}

		if err = infrastructurev1beta2.SetupRemoteMachineWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook for RemoteMachine", "webhook", "RemoteMachine")
			os.Exit(1)
		}

		if err = infrastructurev1beta2.SetupPooledRemoteMachineWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook for PooledRemoteMachine", "webhook", "PooledRemoteMachine")
			os.Exit(1)
		}

		enableProviderIDController = true
	}

	if enableProviderIDController {
		setupLog.Info("Setting up ProviderID controller")
		if err = (&bootstrap.ProviderIDController{
			Client:       mgr.GetClient(),
			Scheme:       mgr.GetScheme(),
			ClientSet:    clientSet,
			ClusterCache: clusterCache,
		}).SetupWithManager(mgr, ctrlOptions); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ProviderID")
			os.Exit(1)
		}
	}
}
