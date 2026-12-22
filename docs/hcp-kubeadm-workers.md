# k0s hosted control plane with kubeadm worker nodes

A k0s hosted control plane can take worker nodes that join with `kubeadm join`, for example nodes provisioned by tooling that only knows kubeadm. k0s doesn't need any kubeadm support for it: the control plane is set up through existing k0smotron fields, and the nodes join with the standard command:

```bash
kubeadm join <endpoint> --token <token> --discovery-token-ca-cert-hash sha256:<hash>
```

This page covers the control plane setup and how to join the nodes.

## How it works

`kubeadm join` with token discovery needs a few things from the control plane that k0s doesn't provide by default:

- **Anonymous read of `kube-public/cluster-info`.** kubeadm gets the cluster CA from the `cluster-info` ConfigMap before it has any credentials, so the request is anonymous. k0s disables anonymous authentication by default. An `AuthenticationConfiguration` lets anonymous requests through for the `cluster-info` path only; every other unauthenticated request is still rejected with 401.
- **The `cluster-info` ConfigMap** with the cluster CA and the API server address. The k0s bootstrap signer signs it for each bootstrap token that has the signing usage, which is what kubeadm verifies against the token.
- **The `kubeadm-config` and `kubelet-config` ConfigMaps** in `kube-system`, and RBAC for bootstrap tokens to read them and to get nodes.

The rest of the join is the standard kubelet TLS bootstrap, which k0s already handles for its own workers: bootstrap tokens can create kubelet certificate requests, and they get approved automatically.

## Prerequisites

- k0s v1.36.4 or v1.37.1 and later. Older versions always pass `--anonymous-auth` to the API server, which refuses to start when the authentication configuration has an `anonymous` section (see [k0sproject/k0s#7961](https://github.com/k0sproject/k0s/issues/7961)).
- Worker nodes with containerd, kubelet and kubeadm installed. The kubelet must not be newer than the Kubernetes version of k0s, nor more than three minor versions older.
- The control plane exposed at an address and ports that the nodes can reach: the API port, and the konnectivity port that the konnectivity agent on each node connects to.

## Control plane setup

The authentication configuration, to be mounted into the control plane pod:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: kubeadm-test-authentication-config
  namespace: default
data:
  authentication-config.yaml: |
    apiVersion: apiserver.config.k8s.io/v1
    kind: AuthenticationConfiguration
    anonymous:
      enabled: true
      conditions:
      - path: /api/v1/namespaces/kube-public/configmaps/cluster-info
```

What kubeadm reads, as [manifests](https://docs.k0sproject.io/stable/manifests/) that k0s applies. `kubernetesVersion` must match the Kubernetes version of k0s, and the network settings must match the cluster: `serviceSubnet` is the k0s service CIDR, and `clusterDNS` the CoreDNS service IP of k0s, the tenth address of that CIDR.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: kubeadm-test-kubeadm-manifests
  namespace: default
stringData:
  kubeadm.yaml: |
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: kubeadm-config
      namespace: kube-system
    data:
      ClusterConfiguration: |
        apiVersion: kubeadm.k8s.io/v1beta4
        kind: ClusterConfiguration
        clusterName: kubeadm-test
        kubernetesVersion: v1.37.2
        networking:
          dnsDomain: cluster.local
          serviceSubnet: 10.128.0.0/12
    ---
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: kubelet-config
      namespace: kube-system
    data:
      kubelet: |
        apiVersion: kubelet.config.k8s.io/v1beta1
        kind: KubeletConfiguration
        cgroupDriver: systemd
        clusterDomain: cluster.local
        clusterDNS:
        - 10.128.0.10
    ---
    # The anonymous read of the cluster-info.
    apiVersion: rbac.authorization.k8s.io/v1
    kind: Role
    metadata:
      name: kubeadm:bootstrap-signer-clusterinfo
      namespace: kube-public
    rules:
    - apiGroups: [""]
      resources: [configmaps]
      resourceNames: [cluster-info]
      verbs: [get]
    ---
    apiVersion: rbac.authorization.k8s.io/v1
    kind: RoleBinding
    metadata:
      name: kubeadm:bootstrap-signer-clusterinfo
      namespace: kube-public
    roleRef:
      apiGroup: rbac.authorization.k8s.io
      kind: Role
      name: kubeadm:bootstrap-signer-clusterinfo
    subjects:
    - apiGroup: rbac.authorization.k8s.io
      kind: User
      name: system:anonymous
    ---
    # What joining nodes read with their bootstrap token.
    apiVersion: rbac.authorization.k8s.io/v1
    kind: Role
    metadata:
      name: kubeadm:nodes-kubeadm-config
      namespace: kube-system
    rules:
    - apiGroups: [""]
      resources: [configmaps]
      resourceNames: [kubeadm-config]
      verbs: [get]
    ---
    apiVersion: rbac.authorization.k8s.io/v1
    kind: RoleBinding
    metadata:
      name: kubeadm:nodes-kubeadm-config
      namespace: kube-system
    roleRef:
      apiGroup: rbac.authorization.k8s.io
      kind: Role
      name: kubeadm:nodes-kubeadm-config
    subjects:
    - apiGroup: rbac.authorization.k8s.io
      kind: Group
      name: system:bootstrappers:kubeadm:default-node-token
    - apiGroup: rbac.authorization.k8s.io
      kind: Group
      name: system:nodes
    ---
    apiVersion: rbac.authorization.k8s.io/v1
    kind: Role
    metadata:
      name: kubeadm:kubelet-config
      namespace: kube-system
    rules:
    - apiGroups: [""]
      resources: [configmaps]
      resourceNames: [kubelet-config]
      verbs: [get]
    ---
    apiVersion: rbac.authorization.k8s.io/v1
    kind: RoleBinding
    metadata:
      name: kubeadm:kubelet-config
      namespace: kube-system
    roleRef:
      apiGroup: rbac.authorization.k8s.io
      kind: Role
      name: kubeadm:kubelet-config
    subjects:
    - apiGroup: rbac.authorization.k8s.io
      kind: Group
      name: system:bootstrappers:kubeadm:default-node-token
    - apiGroup: rbac.authorization.k8s.io
      kind: Group
      name: system:nodes
    ---
    apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRole
    metadata:
      name: kubeadm:get-nodes
    rules:
    - apiGroups: [""]
      resources: [nodes]
      verbs: [get]
    ---
    apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRoleBinding
    metadata:
      name: kubeadm:get-nodes
    roleRef:
      apiGroup: rbac.authorization.k8s.io
      kind: ClusterRole
      name: kubeadm:get-nodes
    subjects:
    - apiGroup: rbac.authorization.k8s.io
      kind: Group
      name: system:bootstrappers:kubeadm:default-node-token
```

The RBAC targets `system:bootstrappers:kubeadm:default-node-token`, the group that kubeadm gives its bootstrap tokens.

The control plane sets the address and ports that the nodes reach, the manifests, and the authentication configuration, mounted and passed to the API server:

```yaml
apiVersion: k0smotron.io/v1beta2
kind: Cluster
metadata:
  name: kubeadm-test
  namespace: default
spec:
  version: v1.37.2-k0s.1
  externalAddress: <external-address>
  service:
    type: NodePort
    apiPort: 30443
    konnectivityPort: 30132
  manifests:
  - name: kubeadm
    secret:
      secretName: kubeadm-test-kubeadm-manifests
  mounts:
  - path: /etc/k0s/authentication-config
    configMap:
      name: kubeadm-test-authentication-config
  k0sConfig:
    apiVersion: k0s.k0sproject.io/v1beta1
    kind: ClusterConfig
    spec:
      api:
        extraArgs:
          authentication-config: /etc/k0s/authentication-config/authentication-config.yaml
      network:
        serviceCIDR: 10.128.0.0/12
```

`<external-address>` is the address that the nodes reach the control plane at, for a `NodePort` service an address of a node of the management cluster.

### Publish the cluster-info

kubeadm creates `cluster-info` when it initializes a control plane, k0s doesn't. Once the control plane is up, publish it in the hosted cluster with the cluster CA and the address the nodes reach:

```bash
kubectl get secret kubeadm-test-kubeconfig -o jsonpath='{.data.value}' | base64 -d > kubeadm-test.kubeconfig
ENDPOINT=https://<external-address>:30443
CA=$(kubectl get secret kubeadm-test-ca -o jsonpath='{.data.tls\.crt}')

cat <<EOF | kubectl --kubeconfig kubeadm-test.kubeconfig apply -f -
apiVersion: v1
kind: ConfigMap
metadata:
  name: cluster-info
  namespace: kube-public
data:
  kubeconfig: |
    apiVersion: v1
    kind: Config
    clusters:
    - name: ""
      cluster:
        server: $ENDPOINT
        certificate-authority-data: $CA
EOF
```

Update it if the address or the CA change.

## Join the nodes

Create a bootstrap token in the hosted cluster, as `kubeadm token create` does. The signing usage lets the k0s bootstrap signer sign the `cluster-info` for it, and the extra group gives it the RBAC above:

```bash
TOKEN_ID=$(openssl rand -hex 3)
TOKEN_SECRET=$(openssl rand -hex 8)

cat <<EOF | kubectl --kubeconfig kubeadm-test.kubeconfig apply -f -
apiVersion: v1
kind: Secret
type: bootstrap.kubernetes.io/token
metadata:
  name: bootstrap-token-$TOKEN_ID
  namespace: kube-system
stringData:
  token-id: "$TOKEN_ID"
  token-secret: "$TOKEN_SECRET"
  expiration: "$(date -u -d '+24 hours' +%Y-%m-%dT%H:%M:%SZ)"  # GNU date
  usage-bootstrap-authentication: "true"
  usage-bootstrap-signing: "true"
  auth-extra-groups: system:bootstrappers:kubeadm:default-node-token
EOF
```

The CA hash that the node pins the cluster CA with:

```bash
CA_HASH="sha256:$(echo "$CA" | base64 -d | openssl x509 -pubkey -noout | openssl pkey -pubin -outform der | openssl dgst -sha256 -hex | sed 's/^.* //')"
```

Then, on the node:

```bash
kubeadm join <external-address>:30443 --token $TOKEN_ID.$TOKEN_SECRET --discovery-token-ca-cert-hash $CA_HASH
```

Any tool that creates a bootstrap token like this and runs `kubeadm join` works the same way.

## Verify

The nodes show up in the hosted cluster:

```bash
kubectl --kubeconfig kubeadm-test.kubeconfig get nodes
```

## Limitations

- **`kubeadm-config`, `kubelet-config` and `cluster-info` are static.** Keep them in line with the k0s configuration, for example when upgrading k0s or changing the cluster network.
- **The k0s components that run as DaemonSets also run on the kubeadm nodes**: the CNI, kube-proxy and the konnectivity agent, which the API server uses to reach the kubelets for `kubectl logs` and `kubectl exec`.
