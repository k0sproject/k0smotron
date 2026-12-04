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
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	"github.com/google/uuid"
	autopilot "github.com/k0sproject/k0s/pkg/apis/autopilot/v1beta2"
	"github.com/k0sproject/k0smotron/v2/internal/controller/util"
	"github.com/k0sproject/version"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	kubeadmbootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/controllers/external"
	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/certs"
	"sigs.k8s.io/cluster-api/util/collections"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/finalizers"
	"sigs.k8s.io/cluster-api/util/kubeconfig"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/cluster-api/util/predicates"
	"sigs.k8s.io/cluster-api/util/secret"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	bootstrapv2 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	kapi "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	kcerts "github.com/k0sproject/k0smotron/v2/internal/certs"
	"github.com/k0sproject/k0smotron/v2/internal/certs/report"
	kutil "github.com/k0sproject/k0smotron/v2/internal/util"
)

const (
	defaultK0sSuffix  = "k0s.0"
	defaultK0sVersion = "v1.27.9+k0s.0"
)

var (
	// ErrNewMachinesNotReady is used to indicate that the new machines are not ready yet.
	ErrNewMachinesNotReady = fmt.Errorf("waiting for new machines: %w", util.ErrNotReady)
	// FRPTokenNameTemplate is the template for the name of the secret that contains the FRP token.
	FRPTokenNameTemplate = "%s-frp-token"
	// FRPConfigMapNameTemplate is the template for the name of the ConfigMap that contains the FRP configuration.
	FRPConfigMapNameTemplate = "%s-frps-config"
	// FRPDeploymentNameTemplate is the template for the name of the Deployment that runs the FRP server.
	FRPDeploymentNameTemplate = "%s-frps"
	// FRPServiceNameTemplate is the template for the name of the Service that exposes the FRP server.
	FRPServiceNameTemplate = "%s-frps"
	minVersionForETCDName  = version.MustParse("v1.31.1")
)

type machineState struct {
	isVersionUpToDate   bool
	isInfraUpToDate     bool
	isBootstrapUpToDate bool
	controllerConfig    *bootstrapv2.K0sControllerConfig
	infraMachine        *unstructured.Unstructured
	etcdMember          *unstructured.Unstructured
}

type controlplane struct {
	cluster             *clusterv1.Cluster
	kcp                 *cpv1beta2.K0sControlPlane
	activeMachines      collections.Machines
	deletedMachines     collections.Machines
	upToDateMachines    collections.Machines
	notUpToDateMachines collections.Machines
	// etcdManaged records that cluster data lives in etcd rather than in kine, so there
	// are member objects to read at all.
	etcdManaged bool
	// etcdMemberHealth is the joined state of each machine's etcd member, keyed by machine
	// name. A machine is absent when its state could not be determined.
	etcdMemberHealth                   map[string]metav1.ConditionStatus
	controllerConfigs                  map[string]*bootstrapv2.K0sControllerConfig
	infraMachines                      map[string]*unstructured.Unstructured
	hasMachinesWithOnlyVersionOutdated bool
	// availabilityUndecided records that availability was left as it was, so the
	// reconcile has to come back instead of waiting for an unrelated event.
	availabilityUndecided bool
	// deletingReason is the reason that should be used when setting the Deleting condition.
	deletingReason string
	// deletingMessage is the message that should be used when setting the Deleting condition.
	deletingMessage string

	preflightBlockers []string
	etcdMembers       map[string]*unstructured.Unstructured
}

// K0sController is responsible for reconciling K0sControlPlane objects.
type K0sController struct {
	client.Client
	// APIReader is an uncached client reader used to list the control plane Machines the
	// reconciliation operates on, so that scaling decisions are never derived from an informer
	// cache that has not observed Machines created by a previous reconciliation. It must be set.
	APIReader           client.Reader
	SecretCachingClient client.Client
	ClusterCache        clustercache.ClusterCache
	ClientSet           *kubernetes.Clientset
	RESTConfig          *rest.Config
	// workloadClusterKubeClient is used during testing to inject a fake client
	workloadClusterKubeClient *kubernetes.Clientset
	// autopilotUpdateCancels holds the cancel function for the running updateMachineVersions
	// goroutine of each control plane, keyed by its NamespacedName.
	autopilotUpdateCancels sync.Map
	// availabilityFailures counts failed availability reads in a row per control
	// plane. A restart starts the count again, reporting an outage late not early.
	availabilityFailures sync.Map
}

// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=k0scontrolplanes/status,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=k0scontrolplanes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=*,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;clusters/status;machines;machines/status,verbs=get;list;watch;update;patch;create;delete
// +kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=k0scontrollerconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=k0scontrollerconfigs/status,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch
// +kubebuilder:rbac:groups=clusterctl.cluster.x-k8s.io,resources=providers,verbs=get;list;watch
// +kubebuilder:rbac:groups=runtime.cluster.x-k8s.io,resources=extensionconfigs,verbs=get;list;watch

// Reconcile reconciles a K0sControlPlane object.
func (c *K0sController) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, err error) {
	log := log.FromContext(ctx).WithValues("controlplane", req.NamespacedName)
	kcp := &cpv1beta2.K0sControlPlane{}

	if err := c.Get(ctx, req.NamespacedName, kcp); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get K0sControlPlane")
		return ctrl.Result{}, err
	}

	if finalizerAdded, err := finalizers.EnsureFinalizer(ctx, c.Client, kcp, cpv1beta2.K0sControlPlaneFinalizer); err != nil || finalizerAdded {
		return ctrl.Result{}, err
	}

	kcpPatchHelper, err := patch.NewHelper(kcp, c.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	log.Info("Reconciling K0sControlPlane", "version", kcp.Spec.Version)

	if kcp.Spec.Version == "" {
		kcp.Spec.Version = defaultK0sVersion
	}

	if !strings.Contains(kcp.Spec.Version, "+k0s.") {
		kcp.Spec.Version = fmt.Sprintf("%s+%s", kcp.Spec.Version, defaultK0sSuffix)
	}

	cluster, err := capiutil.GetOwnerCluster(ctx, c.Client, kcp.ObjectMeta)
	if err != nil {
		log.Error(err, "Failed to get owner cluster")
		return ctrl.Result{}, err
	}
	if cluster == nil {
		log.Info("Waiting for Cluster Controller to set OwnerRef on K0sControlPlane")
		return ctrl.Result{}, nil
	}

	clusterPatchHelper, err := patch.NewHelper(cluster, c.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The contract asks for the paused state to be surfaced and not only obeyed, so
	// the helper patches the condition before reporting whether to stop.
	if isPaused, requeue, err := paused.EnsurePausedCondition(ctx, c.Client, cluster, kcp); err != nil || isPaused || requeue {
		return ctrl.Result{}, err
	}

	controlplane, err := c.retrieveControlPlaneState(ctx, cluster, kcp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error getting machines state: %w", err)
	}

	// Always patch the object to update the status
	defer func() {
		log.Info("Updating status")

		var derr error
		// Separate var for status update errors to avoid shadowing err
		derr = c.updateStatus(ctx, controlplane)
		if derr != nil {
			log.Error(derr, "Failed to calculate status")
		}

		// observedGeneration says the reported status matches this generation, so it is
		// recorded only when the reconcile got that far and the status was computed.
		// Deleting is excluded because it skips the computation above and still moves
		// the generation.
		patchOpts := []patch.Option{}
		if err == nil && derr == nil && kcp.DeletionTimestamp.IsZero() {
			patchOpts = append(patchOpts, patch.WithStatusObservedGeneration{})
		}

		derr = kcpPatchHelper.Patch(ctx, controlplane.kcp, patchOpts...)
		if derr != nil {
			log.Error(derr, "Failed to patch status")
			res = ctrl.Result{}
			err = derr
			return
		}
		log.Info("Status updated successfully")

		if ptr.Deref(controlplane.kcp.Status.Initialization.ControlPlaneInitialized, false) {
			if perr := clusterPatchHelper.Patch(ctx, controlplane.cluster); perr != nil {
				err = fmt.Errorf("failed to patch cluster: %w", perr)
			}
		}

		// A settled control plane gets no events of its own, so this is what brings
		// the reconcile back to look at availability again.
		res = requeueResult(err, res, controlplane)
	}()

	if !controlplane.kcp.ObjectMeta.DeletionTimestamp.IsZero() {
		log.Info("Reconcile K0sControlPlane deletion")
		return c.reconcileDelete(ctx, controlplane)
	}

	log = log.WithValues("cluster", cluster.Name)

	if err := c.ensureCertificates(ctx, controlplane); err != nil {
		log.Error(err, "Failed to ensure certificates")
		return ctrl.Result{}, err
	}

	c.reconcileCertificateConditions(ctx, controlplane)

	if err := c.reconcileTunneling(ctx, controlplane); err != nil {
		log.Error(err, "Failed to reconcile tunneling")
		return ctrl.Result{}, err
	}

	if err := c.reconcileConfig(ctx, controlplane); err != nil {
		log.Error(err, "Failed to reconcile config")
		return ctrl.Result{}, err
	}

	err = c.reconcileKubeconfig(ctx, controlplane)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error reconciling kubeconfig secret: %w", err)
	}

	return c.reconcileMachines(ctx, controlplane)
}

func (c *K0sController) reconcileKubeconfig(ctx context.Context, controlplane *controlplane) error {
	logger := log.FromContext(ctx, "cluster", controlplane.cluster.Name, "kcp", controlplane.kcp.Name)

	if controlplane.cluster.Spec.ControlPlaneEndpoint.IsZero() {
		return fmt.Errorf("control plane endpoint is not set: %w", util.ErrNotReady)
	}

	kubeconfigSecrets := []*corev1.Secret{}

	// Always rotate certificates if needed.
	defer func() {
		for _, kc := range kubeconfigSecrets {
			needsRotation, err := kubeconfig.NeedsClientCertRotation(kc, certs.ClientCertificateRenewalDuration)
			if err != nil {
				logger.Error(err, "Failed to check if certificate needs rotation.")
				return
			}

			if needsRotation {
				logger.Info("Rotating kubeconfig secret", "Secret", kc.GetName())
				if err := c.regenerateKubeconfigSecret(ctx, kc, controlplane.cluster.Name); err != nil {
					logger.Error(err, "Failed to regenerate kubeconfig")
					return
				}
			}
		}
	}()

	clusterKey := client.ObjectKey{
		Name:      controlplane.cluster.GetName(),
		Namespace: controlplane.cluster.GetNamespace(),
	}

	workloadClusterKubeconfigSecret, err := secret.GetFromNamespacedName(ctx, c.SecretCachingClient, capiutil.ObjectKey(controlplane.cluster), secret.Kubeconfig)
	if err != nil {
		if apierrors.IsNotFound(err) {
			kc, err := c.generateKubeconfig(ctx, clusterKey, fmt.Sprintf("https://%s", controlplane.cluster.Spec.ControlPlaneEndpoint.String()))
			if err != nil {
				return err
			}

			workloadClusterKubeconfigSecret, err = c.createKubeconfigSecret(ctx, kc, controlplane.cluster, secret.Name(controlplane.cluster.Name, secret.Kubeconfig), controlplane.kcp.Spec.KubeconfigSecretMetadata)
		} else {
			return err
		}
	}
	kubeconfigSecrets = append(kubeconfigSecrets, workloadClusterKubeconfigSecret)

	if controlplane.kcp.Spec.K0sConfigSpec.Tunneling.Enabled {

		if controlplane.kcp.Spec.K0sConfigSpec.Tunneling.Mode == "proxy" {

			secretName := secret.Name(controlplane.cluster.Name+"-proxied", secret.Kubeconfig)

			proxiedKubeconfig := &corev1.Secret{}
			err := c.SecretCachingClient.Get(ctx, client.ObjectKey{Namespace: controlplane.cluster.Namespace, Name: secretName}, proxiedKubeconfig)
			if err != nil {
				if apierrors.IsNotFound(err) {
					kc, err := c.generateKubeconfig(ctx, clusterKey, fmt.Sprintf("https://%s", controlplane.cluster.Spec.ControlPlaneEndpoint.String()))
					if err != nil {
						return err
					}

					for cn := range kc.Clusters {
						kc.Clusters[cn].ProxyURL = fmt.Sprintf("http://%s:%d", controlplane.kcp.Spec.K0sConfigSpec.Tunneling.ServerAddress, controlplane.kcp.Spec.K0sConfigSpec.Tunneling.TunnelingNodePort)
					}

					proxiedKubeconfig, err = c.createKubeconfigSecret(ctx, kc, controlplane.cluster, secretName, controlplane.kcp.Spec.KubeconfigSecretMetadata)
					if err != nil {
						return err
					}
				} else {
					return err
				}
			}
			kubeconfigSecrets = append(kubeconfigSecrets, proxiedKubeconfig)

		} else {
			secretName := secret.Name(controlplane.cluster.Name+"-tunneled", secret.Kubeconfig)

			tunneledKubeconfig := &corev1.Secret{}
			err := c.SecretCachingClient.Get(ctx, client.ObjectKey{Namespace: controlplane.cluster.Namespace, Name: secretName}, tunneledKubeconfig)
			if err != nil {
				if apierrors.IsNotFound(err) {
					kc, err := c.generateKubeconfig(ctx, clusterKey, fmt.Sprintf("https://%s:%d", controlplane.kcp.Spec.K0sConfigSpec.Tunneling.ServerAddress, controlplane.kcp.Spec.K0sConfigSpec.Tunneling.TunnelingNodePort))
					if err != nil {
						return err
					}

					tunneledKubeconfig, err = c.createKubeconfigSecret(ctx, kc, controlplane.cluster, secretName, controlplane.kcp.Spec.KubeconfigSecretMetadata)
					if err != nil {
						return err
					}
				} else {
					return err
				}
			}
			kubeconfigSecrets = append(kubeconfigSecrets, tunneledKubeconfig)
		}
	}

	return nil
}

func (c *K0sController) createBootstrapConfig(ctx context.Context, name string, k0sConfigSpec *bootstrapv2.K0sConfigSpec, kcp *cpv1beta2.K0sControlPlane, clusterName string) error {

	controllerConfig := bootstrapv2.K0sControllerConfig{
		APIVersion:  "bootstrap.cluster.x-k8s.io/v1beta2",
		Kind:        "K0sControllerConfig",
		Name:        name,
		Namespace:   kcp.Namespace,
		Labels:      controlPlaneCommonLabelsForCluster(kcp, clusterName),
		Annotations: kcp.Spec.MachineTemplate.ObjectMeta.Annotations,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: cpv1beta2.GroupVersion.String(),
			Kind:       "K0sControlPlane",
			Name:       kcp.GetName(),
			UID:        kcp.GetUID(),
		}},
		Spec: bootstrapv2.K0sControllerConfigSpec{
			K0sConfigSpec: k0sConfigSpec,
		},
	}

	if err := c.Client.Patch(ctx, &controllerConfig, client.Apply, &client.PatchOptions{
		FieldManager: "k0smotron",
	}); err != nil {
		return fmt.Errorf("error patching K0sControllerConfig: %w", err)
	}

	return nil
}

func (c *K0sController) checkMachineIsReady(ctx context.Context, machineName string, cluster *clusterv1.Cluster) error {
	kubeClient, err := c.getWorkloadClusterClientset(ctx, cluster)
	if err != nil {
		return fmt.Errorf("error getting cluster client set for machine update: %w", err)
	}
	var cn autopilot.ControlNode
	err = kubeClient.RESTClient().Get().AbsPath("/apis/autopilot.k0sproject.io/v1beta2/controlnodes/" + machineName).Do(ctx).Into(&cn)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ErrNewMachinesNotReady
		}
		return fmt.Errorf("error getting controlnode: %w", err)
	}

	joinedAt := cn.CreationTimestamp.Time

	// Check if the node has joined properly more than a minute ago
	// This allows a small "cool down" period between new nodes joining and old ones leaving
	if time.Since(joinedAt) < time.Minute {
		return ErrNewMachinesNotReady
	}

	return nil
}

func (c *K0sController) ensureCertificates(ctx context.Context, controlplane *controlplane) error {
	certificates := secret.NewCertificatesForInitialControlPlane(&kubeadmbootstrapv1.ClusterConfiguration{
		CertificatesDir: "/var/lib/k0s/pki",
	})

	lookupFailed := metav1.Condition{
		Type:    kapi.ClusterCertificatesAvailableCondition,
		Status:  metav1.ConditionUnknown,
		Reason:  kapi.InternalErrorReason,
		Message: "Please check controller logs for errors",
	}

	// Before the control plane is up the certificates are ours to mint. Once it is up
	// they are in use, and a fresh authority would invalidate every node and kubeconfig.
	if !ptr.Deref(controlplane.kcp.Status.Initialization.ControlPlaneInitialized, false) {
		err := certificates.LookupOrGenerateCached(ctx, c.SecretCachingClient, c.Client, capiutil.ObjectKey(controlplane.cluster), *metav1.NewControllerRef(controlplane.kcp, cpv1beta2.GroupVersion.WithKind("K0sControlPlane")))
		if err != nil {
			conditions.Set(controlplane.kcp, lookupFailed)
		}
		return err
	}

	if err := certificates.LookupCached(ctx, c.SecretCachingClient, c.Client, capiutil.ObjectKey(controlplane.cluster)); err != nil {
		conditions.Set(controlplane.kcp, lookupFailed)
		return fmt.Errorf("error looking up cluster certificates: %w", err)
	}

	// A missing internal certificate is skipped there rather than reported, so the
	// gap has to be found here.
	var missing []string
	for _, certificate := range certificates {
		if certificate.Secret == nil {
			missing = append(missing, string(certificate.Purpose))
		}
	}

	if len(missing) > 0 {
		conditions.Set(controlplane.kcp, metav1.Condition{
			Type:    kapi.ClusterCertificatesAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  kapi.NotFoundReason,
			Message: fmt.Sprintf("Missing certificates: %s", strings.Join(missing, ", ")),
		})
		return fmt.Errorf("cluster certificates %s are missing and are not regenerated for a control plane that is already up, restore the secrets from a backup", strings.Join(missing, ", "))
	}

	return nil
}

// reconcileCertificateConditions reports CA expiry on the K0sControlPlane.
// Leaf certificates on K0sControlPlane machines are generated by k0s on the
// machine itself and are not visible from the management cluster, so only
// the CAs can be reported here.
func (c *K0sController) reconcileCertificateConditions(ctx context.Context, controlplane *controlplane) {
	infos, unreadable := inspectClusterCertificates(ctx, c.Client,
		capiutil.ObjectKey(controlplane.cluster))
	status := report.Build(infos, unreadable, kcerts.DefaultRenewBefore, time.Now())
	conditions.Set(controlplane.kcp, status.Available)
	conditions.Set(controlplane.kcp, status.Expiring)
}

func (c *K0sController) reconcileConfig(ctx context.Context, controlplane *controlplane) error {
	logger := log.FromContext(ctx)

	if controlplane.kcp.Spec.K0sConfigSpec.K0s != nil {
		nllbEnabled, found, err := unstructured.NestedBool(controlplane.kcp.Spec.K0sConfigSpec.K0s.Object, "spec", "network", "nodeLocalLoadBalancing", "enabled")
		if err != nil {
			return fmt.Errorf("error getting nodeLocalLoadBalancing: %v", err)
		}
		// Set the external address if NLLB is not enabled
		// Otherwise, just add the external address to the SANs to allow the clients to connect using LB address
		if !(found && nllbEnabled) {
			err = unstructured.SetNestedField(controlplane.kcp.Spec.K0sConfigSpec.K0s.Object, controlplane.cluster.Spec.ControlPlaneEndpoint.Host, "spec", "api", "externalAddress")
			if err != nil {
				return fmt.Errorf("error setting control plane endpoint: %v", err)
			}
		} else if controlplane.cluster.Spec.ControlPlaneEndpoint.Host != "" {
			sans := []string{controlplane.cluster.Spec.ControlPlaneEndpoint.Host}
			existingSANs, sansFound, err := unstructured.NestedStringSlice(controlplane.kcp.Spec.K0sConfigSpec.K0s.Object, "spec", "api", "sans")
			if err == nil && sansFound {
				sans = util.AddToExistingSans(existingSANs, sans)
			}
			err = unstructured.SetNestedStringSlice(controlplane.kcp.Spec.K0sConfigSpec.K0s.Object, sans, "spec", "api", "sans")
			if err != nil {
				return fmt.Errorf("error setting sans: %v", err)
			}
		}

		if controlplane.kcp.Spec.K0sConfigSpec.Tunneling.ServerAddress != "" {
			sans, _, err := unstructured.NestedStringSlice(controlplane.kcp.Spec.K0sConfigSpec.K0s.Object, "spec", "api", "sans")
			if err != nil {
				return fmt.Errorf("error getting sans from config: %v", err)
			}
			sans = util.AddToExistingSans(sans, []string{controlplane.kcp.Spec.K0sConfigSpec.Tunneling.ServerAddress})
			err = unstructured.SetNestedStringSlice(controlplane.kcp.Spec.K0sConfigSpec.K0s.Object, sans, "spec", "api", "sans")
			if err != nil {
				return fmt.Errorf("error setting sans to the config: %v", err)
			}
		}

		controlplane.kcp.Spec.K0sConfigSpec.K0s, err = enrichK0sConfigWithClusterData(controlplane.cluster, controlplane.kcp.Spec.K0sConfigSpec.K0s)
		if err != nil {
			return err
		}

		workloadClient, err := util.GetControllerRuntimeClient(ctx, c.Client, c.ClusterCache, controlplane.kcp, client.ObjectKeyFromObject(controlplane.cluster))
		if err != nil {
			if errors.Is(err, util.ErrNotReady) {
				return nil
			}

			return fmt.Errorf("error getting workload cluster client: %w", err)
		}

		err = kutil.ReconcileDynamicConfig(ctx, workloadClient, *controlplane.kcp.Spec.K0sConfigSpec.K0s.DeepCopy())
		if err != nil {
			logger.Error(err, "Failed to reconcile dynamic config, will retry")
		}
	}

	return nil
}

func (c *K0sController) reconcileTunneling(ctx context.Context, controlplane *controlplane) error {
	if !controlplane.kcp.Spec.K0sConfigSpec.Tunneling.Enabled {
		return nil
	}

	if controlplane.kcp.Spec.K0sConfigSpec.Tunneling.ServerAddress == "" {
		ip, err := util.FindNodeAddress(ctx, c.Client)
		if err != nil {
			return fmt.Errorf("error detecting node IP: %w", err)
		}
		controlplane.kcp.Spec.K0sConfigSpec.Tunneling.ServerAddress = ip
	}

	frpToken, err := c.createFRPToken(ctx, controlplane.cluster, controlplane.kcp)
	if err != nil {
		return fmt.Errorf("error creating FRP token secret: %w", err)
	}

	var frpsConfig string
	if controlplane.kcp.Spec.K0sConfigSpec.Tunneling.Mode == "proxy" {
		frpsConfig = `
[common]
bind_port = 7000
tcpmux_httpconnect_port = 6443
authentication_method = token
token = ` + frpToken + `
`
	} else {
		frpsConfig = `
[common]
bind_port = 7000
authentication_method = token
token = ` + frpToken + `
`
	}

	frpsCMName := fmt.Sprintf(FRPConfigMapNameTemplate, controlplane.kcp.GetName())
	cm := corev1.ConfigMap{
		Kind:       "ConfigMap",
		APIVersion: "v1",
		Name:       frpsCMName,
		Namespace:  controlplane.kcp.GetNamespace(),
		Labels: map[string]string{
			util.ComponentLabel: util.ComponentTunneling,
		},
		Data: map[string]string{
			"frps.ini": frpsConfig,
		},
	}

	_ = ctrl.SetControllerReference(controlplane.kcp, &cm, c.Client.Scheme())
	err = c.Client.Patch(ctx, &cm, client.Apply, &client.PatchOptions{FieldManager: "k0s-bootstrap"})
	if err != nil {
		return fmt.Errorf("error creating ConfigMap: %w", err)
	}

	// Deployment selector is immutable after creation. Add app.kubernetes.io/component only to metadata and template labels.
	frpsSelectorLabels := map[string]string{
		"k0smotron_cluster": controlplane.kcp.GetName(),
		"app":               "frps",
	}
	frpsDeployment := appsv1.Deployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       fmt.Sprintf(FRPDeploymentNameTemplate, controlplane.kcp.GetName()),
		Namespace:  controlplane.kcp.GetNamespace(),
		Labels: map[string]string{
			"k0smotron_cluster": controlplane.kcp.GetName(),
			"app":               "frps",
			util.ComponentLabel: util.ComponentTunneling,
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: frpsSelectorLabels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"k0smotron_cluster": controlplane.kcp.GetName(),
						"app":               "frps",
						util.ComponentLabel: util.ComponentTunneling,
					},
				},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{{
						Name: frpsCMName,
						ConfigMap: &corev1.ConfigMapVolumeSource{
							Name: frpsCMName,
							Items: []corev1.KeyToPath{{
								Key:  "frps.ini",
								Path: "frps.ini",
							}},
						},
					}},
					Containers: []corev1.Container{{
						Name:            "frps",
						Image:           "snowdreamtech/frps:0.51.3",
						ImagePullPolicy: corev1.PullIfNotPresent,
						Ports: []corev1.ContainerPort{
							{
								Name:          "api",
								Protocol:      corev1.ProtocolTCP,
								ContainerPort: 7000,
							},
							{
								Name:          "tunnel",
								Protocol:      corev1.ProtocolTCP,
								ContainerPort: 6443,
							},
						},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      frpsCMName,
							MountPath: "/etc/frp/frps.ini",
							SubPath:   "frps.ini",
						}},
					}},
				}},
		},
	}
	_ = ctrl.SetControllerReference(controlplane.kcp, &frpsDeployment, c.Client.Scheme())
	err = c.Client.Patch(ctx, &frpsDeployment, client.Apply, &client.PatchOptions{FieldManager: "k0s-bootstrap"})
	if err != nil {
		return fmt.Errorf("error creating Deployment: %w", err)
	}

	frpsService := corev1.Service{
		APIVersion: "v1",
		Kind:       "Service",
		Name:       fmt.Sprintf(FRPServiceNameTemplate, controlplane.kcp.GetName()),
		Namespace:  controlplane.kcp.GetNamespace(),
		Labels: map[string]string{
			"k0smotron_cluster": controlplane.kcp.GetName(),
			"app":               "frps",
			util.ComponentLabel: util.ComponentTunneling,
		},
		Spec: corev1.ServiceSpec{
			Selector: frpsSelectorLabels,
			Ports: []corev1.ServicePort{{
				Name:       "api",
				Protocol:   corev1.ProtocolTCP,
				Port:       7000,
				TargetPort: intstr.FromInt(7000),
				NodePort:   controlplane.kcp.Spec.K0sConfigSpec.Tunneling.ServerNodePort,
			}, {
				Name:       "tunnel",
				Protocol:   corev1.ProtocolTCP,
				Port:       6443,
				TargetPort: intstr.FromInt(6443),
				NodePort:   controlplane.kcp.Spec.K0sConfigSpec.Tunneling.TunnelingNodePort,
			}},
			Type: corev1.ServiceTypeNodePort,
		},
	}
	_ = ctrl.SetControllerReference(controlplane.kcp, &frpsService, c.Client.Scheme())
	err = c.Client.Patch(ctx, &frpsService, client.Apply, &client.PatchOptions{FieldManager: "k0s-bootstrap"})
	if err != nil {
		return fmt.Errorf("error creating Service: %w", err)
	}

	return nil
}

func (c *K0sController) reconcileDelete(ctx context.Context, controlplane *controlplane) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	clearAvailabilityFailures(&c.availabilityFailures, controlplane.kcp)

	// Read from the API server: an empty list makes the finalizer be removed, which cannot be undone,
	// so it must not be decided from a cache that may not have observed the Machines yet.
	allMachines, err := collections.GetFilteredMachinesForCluster(ctx, c.APIReader, controlplane.cluster)
	if err != nil {
		controlplane.deletingReason = cpv1beta2.K0sControlPlaneDeletingInternalErrorReason
		controlplane.deletingMessage = "Please check controller logs for errors"
		return ctrl.Result{}, fmt.Errorf("failed to get machines: %w", err)
	}

	cpMachines := allMachines.Filter(collections.ControlPlaneMachines(controlplane.cluster.Name))

	if len(cpMachines) == 0 {
		// No machines left, we can finally delete the K0sControlPlane by removing the finalizer.
		controllerutil.RemoveFinalizer(controlplane.kcp, cpv1beta2.K0sControlPlaneFinalizer)
		controlplane.deletingReason = cpv1beta2.K0sControlPlaneDeletingDeletionCompletedReason
		controlplane.deletingMessage = "Deletion completed"
		return ctrl.Result{}, nil
	}

	// Wait for removing worker machines first to avoid possible issues removing worker nodes without a controlplane running.
	if workerMachines := allMachines.Difference(cpMachines); len(workerMachines) > 0 {
		logger.Info("Waiting for worker nodes to be deleted first")
		controlplane.deletingReason = cpv1beta2.K0sControlPlaneDeletingWaitingForWorkersDeletionReason
		controlplane.deletingMessage = fmt.Sprintf("K0sControlPlane deletion blocked because following objects worker machines still exist:\n%s", strings.Join(workerMachines.Names(), "\n"))
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	var errs []error
	for _, m := range cpMachines {
		if !m.DeletionTimestamp.IsZero() {
			// Machine is already being deleted.
			continue
		}

		err := c.Delete(ctx, m)
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("failed to delete control plane Machine '%s': %w", m.Name, err))
			continue
		}

		if err := c.removePreTerminateHookAnnotationFromMachine(ctx, m); err != nil {
			errs = append(errs, fmt.Errorf("failed to remove pre-terminate hook from control plane Machine '%s': %w", m.Name, err))
		}
	}

	controlplane.deletingReason = cpv1beta2.K0sControlPlaneDeletingWaitingForMachineDeletionReason
	controlplane.deletingMessage = fmt.Sprintf("K0sControlPlane deletion blocked because following control plane machines still exist:\n%s", strings.Join(cpMachines.Names(), "\n"))
	// Requeue to wait for the machines and their dependencies to be deleted.
	return ctrl.Result{RequeueAfter: 10 * time.Second}, kerrors.NewAggregate(errs)
}

func (c *K0sController) createFRPToken(ctx context.Context, cluster *clusterv1.Cluster, kcp *cpv1beta2.K0sControlPlane) (string, error) {
	secretName := fmt.Sprintf(FRPTokenNameTemplate, cluster.Name)

	var existingSecret corev1.Secret
	err := c.SecretCachingClient.Get(ctx, client.ObjectKey{Name: secretName, Namespace: cluster.Namespace}, &existingSecret)
	if err == nil {
		return string(existingSecret.Data["value"]), nil
	} else if !apierrors.IsNotFound(err) {
		return "", err
	}

	frpToken := uuid.New().String()
	frpSecret := &corev1.Secret{
		APIVersion: "v1",
		Kind:       "Secret",
		Name:       secretName,
		Namespace:  cluster.Namespace,
		Labels: map[string]string{
			clusterv1.ClusterNameLabel: cluster.Name,
		},
		Data: map[string][]byte{
			"value": []byte(frpToken),
		},
		Type: clusterv1.ClusterSecretType,
	}

	_ = ctrl.SetControllerReference(kcp, frpSecret, c.Client.Scheme())

	return frpToken, c.Client.Patch(ctx, frpSecret, client.Apply, &client.PatchOptions{
		FieldManager: "k0smotron",
	})
}

func (c *K0sController) retrieveControlPlaneState(ctx context.Context, cluster *clusterv1.Cluster, kcp *cpv1beta2.K0sControlPlane) (*controlplane, error) {
	machines, err := collections.GetFilteredMachinesForCluster(ctx, c.APIReader, cluster, collections.ControlPlaneMachines(cluster.Name))
	if err != nil {
		return nil, fmt.Errorf("failed to filter machines for control plane: %w", err)
	}

	if machines == nil {
		return nil, fmt.Errorf("machines collection is nil")
	}

	var wcClient *kubernetes.Clientset
	if ptr.Deref(kcp.Status.Initialization.ControlPlaneInitialized, false) {
		wcClient, err = c.getWorkloadClusterClientset(ctx, cluster)
		if err != nil {
			return nil, fmt.Errorf("error getting cluster client set for deletion: %w", err)
		}
	}

	deletedMachines := machines.Filter(collections.HasDeletionTimestamp)
	activeMachines := machines.Filter(collections.ActiveMachines)

	var (
		upToDateMachines                   = collections.New()
		controllerConfigs                  = make(map[string]*bootstrapv2.K0sControllerConfig)
		infraMachines                      = make(map[string]*unstructured.Unstructured)
		etcdMembers                        = make(map[string]*unstructured.Unstructured)
		hasMachinesWithOnlyVersionOutdated bool
	)
	for _, machine := range activeMachines {
		machineState, err := c.calculateMachineState(ctx, wcClient, kcp, machine)
		if err != nil {
			return nil, fmt.Errorf("error calculating machine state for machine %s: %w", machine.Name, err)
		}

		infraSpecAndBootstrapSpecUpToDate := machineState.isInfraUpToDate && machineState.isBootstrapUpToDate

		if machineState.isVersionUpToDate && infraSpecAndBootstrapSpecUpToDate {
			upToDateMachines.Insert(machine)
		}

		// InPlace upgrade strategy needs to know if there are any machines that have only version outdated,
		// otherwise a recreation strategy will be used.
		if !machineState.isVersionUpToDate && infraSpecAndBootstrapSpecUpToDate {
			hasMachinesWithOnlyVersionOutdated = true
		}

		if machineState.controllerConfig != nil {
			controllerConfigs[machine.Name] = machineState.controllerConfig
		}

		if machineState.infraMachine != nil {
			infraMachines[machine.Name] = machineState.infraMachine
		}

		if machineState.etcdMember != nil {
			etcdMembers[machine.Name] = machineState.etcdMember
		}
	}

	scope := &controlplane{
		cluster:                            cluster,
		kcp:                                kcp,
		deletedMachines:                    deletedMachines,
		activeMachines:                     activeMachines,
		upToDateMachines:                   upToDateMachines,
		notUpToDateMachines:                activeMachines.Difference(upToDateMachines),
		hasMachinesWithOnlyVersionOutdated: hasMachinesWithOnlyVersionOutdated,
		controllerConfigs:                  controllerConfigs,
		infraMachines:                      infraMachines,
		etcdMembers:                        etcdMembers,
	}

	// A kine cluster has no etcd members to read, so the health stays empty and every
	// caller treats it the way it treats an unreadable one.
	// Named without a field, since any of three storage paths can be the one that
	// failed and the accessor error already says which.
	scope.etcdManaged, err = etcdManaged(kcp)
	if err != nil {
		return nil, fmt.Errorf("error determining whether etcd is managed: %w", err)
	}
	if scope.etcdManaged {
		scope.etcdMemberHealth = c.etcdMemberHealth(ctx, cluster, activeMachines)
	}

	return scope, nil
}

// getReferencedObject reads an object referenced by a Machine through the informer cache and, only
// when the cache does not know it, retries against the API server. A Machine whose infra machine or
// bootstrap config looks missing is treated as not up to date, which makes the controller scale up
// or delete it, so the objects of a just created Machine must not be reported as missing merely
// because the cache has not observed them yet.
func (c *K0sController) getReferencedObject(ctx context.Context, ref clusterv1.ContractVersionedObjectReference, namespace string) (*unstructured.Unstructured, error) {
	obj, err := external.GetObjectFromContractVersionedRef(ctx, c.Client, ref, namespace)
	if err == nil || !apierrors.IsNotFound(err) {
		return obj, err
	}

	return external.GetObjectFromContractVersionedRef(ctx, c.APIReader, ref, namespace)
}

func (c *K0sController) calculateMachineState(ctx context.Context, wcClient *kubernetes.Clientset, kcp *cpv1beta2.K0sControlPlane, m *clusterv1.Machine) (machineState, error) {
	logger := log.FromContext(ctx, "machine", m.Name)

	uInfraMachine, err := c.getReferencedObject(ctx, m.Spec.InfrastructureRef, m.Namespace)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return machineState{}, fmt.Errorf("failed to retrieve infra machine for machine object %s: %w", m.Name, err)
		}
		logger.Info("Infrastructure machine not found")
	}

	uBootstrapConfig, err := c.getReferencedObject(ctx, m.Spec.Bootstrap.ConfigRef, m.Namespace)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return machineState{}, fmt.Errorf("failed to retrieve controller config for machine object %s: %w", m.Name, err)
		}
		logger.Info("Bootstrap config not found")
	}
	var bootstrapConfig *bootstrapv2.K0sControllerConfig
	if uBootstrapConfig != nil {
		bootstrapConfig = &bootstrapv2.K0sControllerConfig{}
		err = runtime.DefaultUnstructuredConverter.FromUnstructured(uBootstrapConfig.Object, bootstrapConfig)
		if err != nil {
			return machineState{}, fmt.Errorf("failed to convert bootstrap config for machine object %s: %w", m.Name, err)
		}
	}

	var etcdMember *unstructured.Unstructured
	if wcClient != nil {
		etcdMember, err = getEtcdMember(ctx, wcClient, m.Name)
		if err != nil {
			return machineState{}, fmt.Errorf("failed to get etcd member for machine object %s: %w", m.Name, err)
		}
	}

	ms := machineState{
		isVersionUpToDate:   versionMatches(m, kcp.Spec.Version),
		isInfraUpToDate:     isInfraMachineUpToDate(uInfraMachine, kcp, m),
		isBootstrapUpToDate: isBootstrapConfigUpToDate(bootstrapConfig, kcp, m),
		controllerConfig:    bootstrapConfig,
		infraMachine:        uInfraMachine,
		etcdMember:          etcdMember,
	}
	return ms, nil
}

func getEtcdMember(ctx context.Context, clientset *kubernetes.Clientset, name string) (*unstructured.Unstructured, error) {
	var etcdMember unstructured.Unstructured
	err := clientset.RESTClient().
		Get().
		AbsPath("/apis/etcd.k0sproject.io/v1beta1/etcdmembers/" + name).
		Do(ctx).
		Into(&etcdMember)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("error getting etcd member: %w", err)
	}

	return &etcdMember, nil
}

// clusterToK0sControlPlane maps a Cluster event onto the control plane it points
// at, and ignores clusters running any other kind of control plane.
func clusterToK0sControlPlane(_ context.Context, o client.Object) []ctrl.Request {
	cluster, ok := o.(*clusterv1.Cluster)
	if !ok {
		return nil
	}

	ref := cluster.Spec.ControlPlaneRef
	if ref.Kind != "K0sControlPlane" || ref.Name == "" {
		return nil
	}

	return []ctrl.Request{{
		Namespace: cluster.Namespace, Name: ref.Name,
	}}
}

// SetupWithManager sets up the controller with the Manager.
func (c *K0sController) SetupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	if c.APIReader == nil {
		return errors.New("APIReader must not be nil")
	}

	log := mgr.GetLogger().WithValues("controller", "k0scontrolplane")

	// Check if the cluster.x-k8s.io API is available and if not, don't try to watch for Machine objects
	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		WithOptions(opts).
		For(&cpv1beta2.K0sControlPlane{}).
		Owns(&clusterv1.Machine{}).
		// Reconcile returns before the requeue is armed while paused, so unpausing the
		// owning Cluster leaves nothing to bring this control plane back.
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(clusterToK0sControlPlane),
			builder.WithPredicates(predicates.ClusterPausedTransitionsOrInfrastructureProvisioned(mgr.GetScheme(), log)),
		)

	// Nothing schedules a reconcile while the control plane reports available, so
	// without this a cluster whose connection drops is only noticed by chance.

	// Connect and disconnect events need no option. WatchForProbeFailure keys off the
	// cache's own probe, which says nothing about one read through a tunnel.
	if c.ClusterCache != nil {
		ctrlBuilder = ctrlBuilder.WatchesRawSource(c.ClusterCache.GetClusterSource("k0scontrolplane", clusterToK0sControlPlane))
	}

	return ctrlBuilder.Complete(c)
}
