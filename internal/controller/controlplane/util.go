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
package controlplane

import (
	"context"
	"fmt"
	"maps"
	"net"

	"github.com/imdario/mergo"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/certs"
	"sigs.k8s.io/cluster-api/util/kubeconfig"
	"sigs.k8s.io/cluster-api/util/labels/format"
	"sigs.k8s.io/cluster-api/util/secret"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bootstrapv1beta2 "github.com/k0sproject/k0smotron/v2/api/bootstrap/v1beta2"
	cpv1beta2 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta2"
	k0smoutil "github.com/k0sproject/k0smotron/v2/internal/controller/util"
)

func (c *K0sController) getMachineTemplate(ctx context.Context, kcp *cpv1beta2.K0sControlPlane) (*unstructured.Unstructured, error) {
	// The contract reference carries a group rather than a version, so the version is looked up
	// from the referenced CRD's contract labels rather than read off the reference.
	return external.GetObjectFromContractVersionedRef(ctx, c.Client, kcp.Spec.MachineTemplate.InfraRef(), kcp.Namespace)
}

func (c *K0sController) generateKubeconfig(ctx context.Context, clusterKey client.ObjectKey, endpoint string) (*api.Config, error) {
	clusterCA, err := secret.GetFromNamespacedName(ctx, c.SecretCachingClient, clusterKey, secret.ClusterCA)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, kubeconfig.ErrDependentCertificateNotFound
		}
		return nil, err
	}

	cert, err := certs.DecodeCertPEM(clusterCA.Data[secret.TLSCrtDataName])
	if err != nil {
		return nil, fmt.Errorf("failed to decode CA Cert: %w", err)
	} else if cert == nil {
		return nil, fmt.Errorf("certificate not found in config: %w", err)
	}

	key, err := certs.DecodePrivateKeyPEM(clusterCA.Data[secret.TLSKeyDataName])
	if err != nil {
		return nil, fmt.Errorf("failed to decode private key: %w", err)
	} else if key == nil {
		return nil, fmt.Errorf("CA private key not found: %w", err)
	}

	cfg, err := kubeconfig.New(clusterKey.Name, endpoint, cert, key)
	if err != nil {
		return nil, fmt.Errorf("failed to generate a kubeconfig: %w", err)
	}

	return cfg, nil

}

func (c *K0sController) createKubeconfigSecret(ctx context.Context, cfg *api.Config, cluster *clusterv1.Cluster, secretName string, secretMetadata bootstrapv1beta2.SecretMetadata) (*v1.Secret, error) {
	cfgBytes, err := clientcmd.Write(*cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize config to yaml: %w", err)
	}

	clusterName := util.ObjectKey(cluster)
	owner := metav1.OwnerReference{
		APIVersion: clusterv1.GroupVersion.String(),
		Kind:       "Cluster",
		Name:       cluster.Name,
		UID:        cluster.UID,
	}

	kcSecret := kubeconfig.GenerateSecretWithOwner(clusterName, cfgBytes, owner)
	kcSecret.Name = secretName

	// Propagate labels and annotations from the K0sControlPlane spec to the kubeconfig Secret.
	if kcSecret.Labels == nil && len(secretMetadata.Labels) > 0 {
		kcSecret.Labels = make(map[string]string)
	}
	maps.Copy(kcSecret.Labels, secretMetadata.Labels)

	if kcSecret.Annotations == nil && len(secretMetadata.Annotations) > 0 {
		kcSecret.Annotations = make(map[string]string)
	}
	maps.Copy(kcSecret.Annotations, secretMetadata.Annotations)

	err = c.Create(ctx, kcSecret)
	if err != nil {
		return nil, err
	}
	return kcSecret, nil
}

func (c *K0sController) regenerateKubeconfigSecret(ctx context.Context, kubeconfigSecret *v1.Secret, clusterName string) error {
	data, ok := kubeconfigSecret.Data[secret.KubeconfigDataName]
	if !ok {
		return fmt.Errorf("missing key %q in secret data", secret.KubeconfigDataName)
	}

	oldConfig, err := clientcmd.Load(data)
	if err != nil {
		return fmt.Errorf("failed to convert kubeconfig Secret into a clientcmdapi.Config: %w", err)
	}

	endpoint := oldConfig.Clusters[clusterName].Server

	clusterKey := client.ObjectKey{
		Name: clusterName,
		// The namespace of the current kubeconfig secret can be used, as it is always
		// created in the cluster's namespace.
		Namespace: kubeconfigSecret.Namespace,
	}
	newConfig, err := c.generateKubeconfig(ctx, clusterKey, endpoint)
	if err != nil {
		return err
	}

	// The proxy URL needs to be set for the new secret using the old value. That way we
	// cover cases when tunneling mode = "proxy" and proxy url exists.
	for cn := range newConfig.Clusters {
		newConfig.Clusters[cn].ProxyURL = oldConfig.Clusters[clusterName].ProxyURL
	}

	out, err := clientcmd.Write(*newConfig)
	if err != nil {
		return fmt.Errorf("failed to serialize config to yaml: %w", err)
	}
	kubeconfigSecret.Data[secret.KubeconfigDataName] = out

	return c.Update(ctx, kubeconfigSecret)
}

func (c *K0sController) getWorkloadClusterClientset(ctx context.Context, cluster *clusterv1.Cluster) (*kubernetes.Clientset, error) {
	if c.workloadClusterKubeClient != nil {
		return c.workloadClusterKubeClient, nil
	}

	return k0smoutil.GetWorkloadClusterClientset(ctx, c.Client, c.ClusterCache, cluster)
}

func enrichK0sConfigWithClusterData(cluster *clusterv1.Cluster, k0sConfig *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	podV4, podV6, err := splitCIDRsByFamily(cluster.Spec.ClusterNetwork.Pods.CIDRBlocks)
	if err != nil {
		return nil, fmt.Errorf("invalid pods CIDR: %w", err)
	}
	serviceV4, serviceV6, err := splitCIDRsByFamily(cluster.Spec.ClusterNetwork.Services.CIDRBlocks)
	if err != nil {
		return nil, fmt.Errorf("invalid services CIDR: %w", err)
	}

	// k0s can't express pods and services in different IP families.
	if (podV4 != "" || podV6 != "") && (serviceV4 != "" || serviceV6 != "") &&
		((podV4 != "") != (serviceV4 != "") || (podV6 != "") != (serviceV6 != "")) {
		return nil, fmt.Errorf("pods and services CIDRs must cover the same IP families")
	}

	clusterNetworkValues := make(map[string]any)
	setIfNotEmpty := func(m map[string]any, key, value string) {
		if value != "" {
			m[key] = value
		}
	}

	hasV4 := podV4 != "" || serviceV4 != ""
	hasV6 := podV6 != "" || serviceV6 != ""
	switch {
	case hasV4 && hasV6:
		setIfNotEmpty(clusterNetworkValues, "podCIDR", podV4)
		setIfNotEmpty(clusterNetworkValues, "serviceCIDR", serviceV4)
		dualStack := map[string]any{"enabled": true}
		setIfNotEmpty(dualStack, "IPv6podCIDR", podV6)
		setIfNotEmpty(dualStack, "IPv6serviceCIDR", serviceV6)
		// mergo treats false as unset, so keep an explicit user value.
		if k0sConfig != nil {
			if _, found, _ := unstructured.NestedFieldNoCopy(k0sConfig.Object, "spec", "network", "dualStack", "enabled"); found {
				delete(dualStack, "enabled")
			}
		}
		clusterNetworkValues["dualStack"] = dualStack
	case hasV6:
		setIfNotEmpty(clusterNetworkValues, "podCIDR", podV6)
		setIfNotEmpty(clusterNetworkValues, "serviceCIDR", serviceV6)
		// kube-router derives its BGP router-id from the node's IPv4 address, which an IPv6-only node lacks.
		var provider string
		if k0sConfig != nil {
			provider, _, _ = unstructured.NestedString(k0sConfig.Object, "spec", "network", "provider")
		}
		if provider == "" || provider == "kuberouter" {
			clusterNetworkValues["kuberouter"] = map[string]any{"extraArgs": map[string]any{"router-id": "generate"}}
		}
	default:
		setIfNotEmpty(clusterNetworkValues, "podCIDR", podV4)
		setIfNotEmpty(clusterNetworkValues, "serviceCIDR", serviceV4)
	}
	if cluster.Spec.ClusterNetwork.ServiceDomain != "" {
		clusterNetworkValues["clusterDomain"] = cluster.Spec.ClusterNetwork.ServiceDomain
	}

	if len(clusterNetworkValues) == 0 {
		return k0sConfig, nil
	}

	if k0sConfig == nil {
		k0sConfig = &unstructured.Unstructured{}
	}

	clusterValues := map[string]any{
		"apiVersion": "k0s.k0sproject.io/v1beta1",
		"kind":       "ClusterConfig",
		"spec": map[string]any{
			"network": clusterNetworkValues,
		},
	}

	err = mergo.Merge(&k0sConfig.Object, clusterValues)
	return k0sConfig, err
}

func splitCIDRsByFamily(cidrs []string) (v4, v6 string, err error) {
	set := func(dst *string, cidr string) error {
		if *dst != "" {
			return fmt.Errorf("multiple CIDRs of the same address family: %s and %s", *dst, cidr)
		}
		*dst = cidr
		return nil
	}

	for _, cidr := range cidrs {
		ip, _, err := net.ParseCIDR(cidr)
		if err != nil {
			return "", "", err
		}
		if ip.To4() != nil {
			err = set(&v4, cidr)
		} else {
			err = set(&v6, cidr)
		}
		if err != nil {
			return "", "", err
		}
	}
	return v4, v6, nil
}

func controlPlaneCommonLabelsForCluster(kcp *cpv1beta2.K0sControlPlane, clusterName string) map[string]string {
	labels := map[string]string{}

	// Add the labels from the MachineTemplate.
	// Note: we intentionally don't use the map directly to ensure we don't modify the map in KCP.
	maps.Copy(labels, kcp.Spec.MachineTemplate.ObjectMeta.Labels)

	// Always force these labels over the ones coming from the spec.
	labels[clusterv1.ClusterNameLabel] = clusterName
	labels[clusterv1.MachineControlPlaneLabel] = "true"
	// Note: MustFormatValue is used here as the label value can be a hash if the control plane name is longer than 63 characters.
	labels[clusterv1.MachineControlPlaneNameLabel] = format.MustFormatValue(kcp.Name)
	return labels
}
