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

package k0smotronio

import (
	"bytes"
	"context"
	"net"
	"strconv"
	"strings"
	"text/template"

	km "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	kcontrollerutil "github.com/k0sproject/k0smotron/v2/internal/controller/util"
	"github.com/k0sproject/version"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var controlPlaneEntrypointTmpl *template.Template
var etcdEntrypointScriptTmpl *template.Template
var minVersionWithoutSetcap = version.MustParse("v1.37.1+k0s.0")

func init() {
	controlPlaneEntrypointTmpl = template.Must(template.New("entrypoint.sh").Parse(entrypointTemplate))
	etcdEntrypointScriptTmpl = template.Must(template.New("entrypoint.sh").Parse(etcdEntrypointScriptTemplate))
}

func (scope *kmcScope) generateControlPlaneEntrypointCM(kmc *km.Cluster) (v1.ConfigMap, error) {
	var entrypointBuf bytes.Buffer
	err := controlPlaneEntrypointTmpl.Execute(&entrypointBuf, map[string]any{
		"KineDataSourceURLPlaceholder": kineDataSourceURLPlaceholder,
		"NatsTokenPlaceholder":         natsTokenPlaceholder,
		"K0sControllerArgs":            getControllerFlags(kmc),
		"BindCapNeeded": kmc.Spec.Service.APIPort <= 1024 &&
			!k0sVersionAtLeast(kmc.Spec.Version, minVersionWithoutSetcap),
		"UniversalSedInplace": universalSedInplace,
		"IPv6":                scope.usesIPv6(kmc),
	})
	if err != nil {
		return v1.ConfigMap{}, err
	}

	cm := v1.ConfigMap{
		Kind:        "ConfigMap",
		APIVersion:  "v1",
		Name:        kmc.GetEntrypointConfigMapName(),
		Namespace:   kmc.Namespace,
		Labels:      kcontrollerutil.LabelsForK0smotronComponent(kmc, kcontrollerutil.ComponentEntrypoint),
		Annotations: kcontrollerutil.AnnotationsForK0smotronCluster(kmc),
		Data: map[string]string{
			"k0smotron-entrypoint.sh": entrypointBuf.String(),
		},
	}

	_ = kcontrollerutil.SetExternalOwnerReference(kmc, &cm, scope.client.Scheme(), scope.externalOwner)
	return cm, nil
}

func (scope *kmcScope) generateEtcdConfigMap(kmc *km.Cluster, replicas int32, isEtcdBootstrapping bool) (v1.ConfigMap, error) {
	var etcdEntrypointScriptBuf bytes.Buffer
	err := etcdEntrypointScriptTmpl.Execute(&etcdEntrypointScriptBuf, struct {
		Args           []string
		InitialCluster string
	}{
		Args:           kmc.Spec.Storage.Etcd.Args,
		InitialCluster: initialCluster(kmc, replicas),
	})
	if err != nil {
		return v1.ConfigMap{}, err
	}

	cm := v1.ConfigMap{
		Kind:        "ConfigMap",
		APIVersion:  "v1",
		Name:        kmc.GetEtcdConfigMapName(),
		Namespace:   kmc.Namespace,
		Labels:      kcontrollerutil.LabelsForK0smotronComponent(kmc, kcontrollerutil.ComponentEtcd),
		Annotations: kcontrollerutil.AnnotationsForK0smotronCluster(kmc),
		Data: map[string]string{
			etcdEntrypointScriptKey: etcdEntrypointScriptBuf.String(),
			etcdJoinScriptKey:       etcdJoinScript,
			isEtcdBootstrappingKey:  strconv.FormatBool(isEtcdBootstrapping),
		},
	}

	_ = kcontrollerutil.SetExternalOwnerReference(kmc, &cm, scope.client.Scheme(), scope.externalOwner)
	return cm, nil
}

func (scope *kmcScope) reconcileControlPlaneEntrypoint(ctx context.Context, kmc *km.Cluster) error {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling entrypoint configmap")

	cm, err := scope.generateControlPlaneEntrypointCM(kmc)
	if err != nil {
		return err
	}

	return scope.reconcileResource(ctx, kmc, &cm)
}

func (scope *kmcScope) reconcileEtcdConfigMap(ctx context.Context, kmc *km.Cluster, replicas int32, isBootstrapping bool) error {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling etcd entrypoint configmap")

	cm, err := scope.generateEtcdConfigMap(kmc, replicas, isBootstrapping)
	if err != nil {
		return err
	}

	return scope.reconcileResource(ctx, kmc, &cm)
}

func (scope *kmcScope) usesIPv6(kmc *km.Cluster) bool {
	if ip, _, err := net.ParseCIDR(scope.clusterSettings.serviceCIDR); err == nil && ip.To4() == nil {
		return true
	}

	if kmc.Spec.K0sConfig != nil {
		dualStack, _, _ := unstructured.NestedBool(kmc.Spec.K0sConfig.Object, "spec", "network", "dualStack", "enabled")
		return dualStack
	}

	return false
}

func getControllerFlags(kmc *km.Cluster) string {
	overrideConfig := false
	overrideDynamicCfg := false
	flags := kmc.Spec.ControlPlaneFlags

	for _, arg := range kmc.Spec.ControlPlaneFlags {
		if strings.HasPrefix(arg, "--config=") || arg == "--config" {
			overrideConfig = true
		}
		if strings.HasPrefix(arg, "--enable-dynamic-config=") || arg == "--enable-dynamic-config" {
			overrideDynamicCfg = true
		}
	}
	if !overrideConfig {
		flags = append(flags, "--config=/etc/k0s/k0s.yaml")
	}
	if !overrideDynamicCfg {
		flags = append(flags, "--enable-dynamic-config")
	}

	if kmc.Spec.Ingress != nil {
		flags = append(flags, "--disable-components=endpoint-reconciler")
	}

	return strings.Join(flags, " ")
}

func k0sVersionAtLeast(specVersion string, minK0sVersion *version.Version) bool {
	if specVersion == "" {
		return false
	}
	v, err := version.NewVersion(kcontrollerutil.NormalizeK0sVersion(specVersion))
	if err != nil {
		return false
	}
	return v.GreaterThanOrEqual(minK0sVersion)
}

const (
	entrypointTemplate = `
#!/bin/sh

# Universal in-place "sedi" function for sed
{{ .UniversalSedInplace }}

# Put the k0s.yaml in place
mkdir -p /etc/k0s && echo "$K0SMOTRON_K0S_YAML" > /etc/k0s/k0s.yaml

# Substitute the kine datasource URL from the env var
escaped_url=$(printf '%s' "$K0SMOTRON_KINE_DATASOURCE_URL" | sed 's/[&/\]/\\&/g')
sedi "s|{{ .KineDataSourceURLPlaceholder }}|$escaped_url|g" /etc/k0s/k0s.yaml

# Generate NATS server config and substitute auth token (no-op for non-NATS clusters)
if [ -n "$K0SMOTRON_NATS_TOKEN" ]; then
  mkdir -p /etc/nats
  {
    echo "server_name: ${HOSTNAME}"
    echo "listen: 127.0.0.1:4222"
    echo "jetstream {"
    echo "  store_dir: /nats-data"
    echo "}"
    if [ "${K0SMOTRON_NATS_REPLICAS:-1}" -gt 1 ]; then
      ORDINAL="${HOSTNAME##*-}"
      echo "cluster {"
      echo "  name: ${K0SMOTRON_NATS_STS_NAME}"
      {{ if .IPv6 -}}
      echo '  listen: "[::]:6222"'
      {{- else -}}
      echo "  listen: 0.0.0.0:6222"
      {{- end }}
      echo "  authorization {"
      echo "    user: nats"
      printf '    password: "%s"\n' "$K0SMOTRON_NATS_TOKEN"
      echo "  }"
      echo "  routes: ["
      i=0
      while [ "$i" -lt "$K0SMOTRON_NATS_REPLICAS" ]; do
        if [ "$i" != "$ORDINAL" ]; then
          printf "    nats://nats:%s@%s-%d.%s.%s.svc:6222\n" \
            "$K0SMOTRON_NATS_TOKEN" "$K0SMOTRON_NATS_STS_NAME" "$i" \
            "$K0SMOTRON_NATS_SVC_NAME" "$POD_NAMESPACE"
        fi
        i=$((i + 1))
      done
      echo "  ]"
      echo "}"
    fi
  } > /etc/nats/nats.conf
  escaped_token=$(printf '%s' "$K0SMOTRON_NATS_TOKEN" | sed 's/[&/\]/\\&/g')
  sedi "s|{{ .NatsTokenPlaceholder }}|$escaped_token|g" /etc/k0s/k0s.yaml
fi

{{if .BindCapNeeded}}
apk add --no-cache libcap
{ while ! setcap 'cap_net_bind_service=+ep' /var/lib/k0s/bin/kube-apiserver; do sleep 1 ; done ; } &
{{end}}

# Run the k0s controller
k0s controller {{ .K0sControllerArgs }}
`
	universalSedInplace = `
sedi() {
    # Try GNU sed
    if sed --version >/dev/null 2>&1; then
        sed -i "$@"
    else
        # BSD sed (macOS) or BusyBox sed
        sed -i '' "$@"
    fi
}
`
)
