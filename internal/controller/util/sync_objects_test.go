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

package util

import (
	"context"
	"testing"

	km "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestSyncReferencedObjects(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	ctx := context.Background()

	secret := func(name string, data string) *corev1.Secret {
		return &corev1.Secret{
			Name: name, Namespace: "ns",
			Data: map[string][]byte{"key": []byte(data)},
		}
	}
	secretMount := func(name string, optional bool) km.Mount {
		return km.Mount{
			Path:   "/mnt/" + name,
			Secret: &corev1.SecretVolumeSource{SecretName: name, Optional: &optional},
		}
	}
	newKmc := func(mounts []km.Mount, kineSecret string) *km.Cluster {
		kmc := &km.Cluster{Name: "kmc", Namespace: "ns"}
		kmc.Spec.RemoteHostCluster = &km.RemoteHostClusterSpec{SyncReferencedObjects: true}
		kmc.Spec.Mounts = mounts
		kmc.Spec.Storage.Kine.DataSourceSecretName = kineSecret
		return kmc
	}

	owner := &corev1.ConfigMap{Name: "kmc-root-owner", Namespace: "ns", UID: "owner-uid"}
	otherOwner := &corev1.ConfigMap{Name: "other-root-owner", Namespace: "ns", UID: "other-owner-uid"}
	ownerRef := func(o client.Object) metav1.OwnerReference {
		return metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: o.GetName(), UID: o.GetUID()}
	}
	syncedLabels := map[string]string{SyncedObjectLabel: "true"}

	configMap := func(name string, data string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			Name: name, Namespace: "ns",
			Data:       map[string]string{"key": data},
			BinaryData: map[string][]byte{"bin": []byte(data)},
		}
	}
	configMapMount := func(name string, optional bool) km.Mount {
		return km.Mount{
			Path:      "/mnt/" + name,
			ConfigMap: &corev1.ConfigMapVolumeSource{Name: name, Optional: &optional},
		}
	}
	// A copy made by the sync, owned by the given owners.
	syncedSecret := func(name, data string, owners ...client.Object) *corev1.Secret {
		s := secret(name, data)
		s.Labels = map[string]string{SyncedObjectLabel: "true"}
		for _, o := range owners {
			s.OwnerReferences = append(s.OwnerReferences, ownerRef(o))
		}
		return s
	}
	sync := func(t *testing.T, src, dst client.Client, kmc *km.Cluster, o client.Object) []string {
		t.Helper()
		conflicts, err := SyncReferencedObjects(ctx, src, dst, kmc, o)
		require.NoError(t, err)
		return conflicts
	}
	getSecret := func(t *testing.T, c client.Client, name string) *corev1.Secret {
		t.Helper()
		got := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "ns", Name: name}, got))
		return got
	}

	t.Run("does nothing unless syncReferencedObjects is enabled", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("kine", "a"), configMap("cm", "b")).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()

		for name, remoteHostCluster := range map[string]*km.RemoteHostClusterSpec{
			"unset":    nil,
			"disabled": {SyncReferencedObjects: false},
		} {
			kmc := newKmc([]km.Mount{configMapMount("cm", false)}, "kine")
			kmc.Spec.RemoteHostCluster = remoteHostCluster

			_, err := SyncReferencedObjects(ctx, src, dst, kmc, owner)
			require.NoError(t, err, name)
		}

		require.True(t, apierrors.IsNotFound(dst.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "kine"}, &corev1.Secret{})))
		require.True(t, apierrors.IsNotFound(dst.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "cm"}, &corev1.ConfigMap{})))
	})

	t.Run("creates configmaps referenced by mounts and manifests with a label and a plain owner reference", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			configMap("mounted", "a"), configMap("manifest", "b"), configMap("unreferenced", "c"),
			secret("manifest-secret", "d"),
		).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()
		kmc := newKmc([]km.Mount{configMapMount("mounted", false)}, "")
		kmc.Spec.Manifests = []corev1.Volume{
			{Name: "manifest", ConfigMap: &corev1.ConfigMapVolumeSource{Name: "manifest"}},
			{Name: "manifest-secret", Secret: &corev1.SecretVolumeSource{SecretName: "manifest-secret"}},
		}

		require.Empty(t, sync(t, src, dst, kmc, owner))

		for name, data := range map[string]string{"mounted": "a", "manifest": "b"} {
			got := &corev1.ConfigMap{}
			require.NoError(t, dst.Get(ctx, client.ObjectKey{Namespace: "ns", Name: name}, got))
			require.Equal(t, data, got.Data["key"])
			require.Equal(t, []byte(data), got.BinaryData["bin"])
			require.Equal(t, syncedLabels, got.Labels)
			require.Len(t, got.OwnerReferences, 1)
			require.Equal(t, owner.UID, got.OwnerReferences[0].UID)
			require.Nil(t, got.OwnerReferences[0].Controller)
		}
		require.True(t, apierrors.IsNotFound(dst.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "unreferenced"}, &corev1.ConfigMap{})))
		require.NoError(t, dst.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "manifest-secret"}, &corev1.Secret{}))
	})

	t.Run("creates secrets and configmaps referenced by projected volumes", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("proj-secret", "a"), configMap("proj-cm", "b")).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()
		kmc := newKmc([]km.Mount{{Path: "/proj", Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{
				{Secret: &corev1.SecretProjection{Name: "proj-secret"}},
				{ConfigMap: &corev1.ConfigMapProjection{Name: "proj-cm"}},
				{ConfigMap: &corev1.ConfigMapProjection{Name: "missing", Optional: new(true)}},
			},
		}}}, "")

		require.Empty(t, sync(t, src, dst, kmc, owner))

		require.Equal(t, []byte("a"), getSecret(t, dst, "proj-secret").Data["key"])
		require.NoError(t, dst.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "proj-cm"}, &corev1.ConfigMap{}))
	})

	t.Run("updates data of an existing copy, keeps its labels and does not copy labels and annotations", func(t *testing.T) {
		srcSecret := secret("kine", "new")
		srcSecret.Type = corev1.SecretTypeOpaque
		srcSecret.Labels = map[string]string{"from": "src"}
		srcSecret.Annotations = map[string]string{"note": "src"}
		dstSecret := syncedSecret("kine", "old", owner)
		dstSecret.Labels["host"] = "label"
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srcSecret).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dstSecret).Build()

		require.Empty(t, sync(t, src, dst, newKmc(nil, "kine"), owner))

		got := getSecret(t, dst, "kine")
		require.Equal(t, []byte("new"), got.Data["key"])
		require.Equal(t, corev1.SecretTypeOpaque, got.Type)
		require.Equal(t, map[string]string{SyncedObjectLabel: "true", "host": "label"}, got.Labels)
		require.Empty(t, got.Annotations)
		require.Len(t, got.OwnerReferences, 1)
	})

	t.Run("a copy shared by two clusters is owned by both", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("shared", "x")).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()
		other := newKmc([]km.Mount{secretMount("shared", false)}, "")
		other.Name = "other"

		require.Empty(t, sync(t, src, dst, newKmc([]km.Mount{secretMount("shared", false)}, ""), owner))
		require.Empty(t, sync(t, src, dst, other, otherOwner))

		got := getSecret(t, dst, "shared")
		require.ElementsMatch(t, []metav1.OwnerReference{ownerRef(owner), ownerRef(otherOwner)}, got.OwnerReferences)
	})

	t.Run("adopts a copy made by an earlier version with a controller reference", func(t *testing.T) {
		legacy := secret("kine", "old")
		legacy.Labels = map[string]string{"from": "src"}
		legacy.Annotations = map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}"}
		ref := ownerRef(owner)
		ref.Controller = new(true)
		legacy.OwnerReferences = []metav1.OwnerReference{ref}
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("kine", "new")).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacy).Build()

		require.Empty(t, sync(t, src, dst, newKmc(nil, "kine"), owner))

		got := getSecret(t, dst, "kine")
		require.Equal(t, []byte("new"), got.Data["key"])
		require.Equal(t, syncedLabels, got.Labels)
		require.Empty(t, got.Annotations)
		require.Equal(t, []metav1.OwnerReference{ownerRef(owner)}, got.OwnerReferences)
	})

	t.Run("a copy made by an earlier version for another cluster is reported as such", func(t *testing.T) {
		legacy := secret("kine", "old")
		ref := ownerRef(otherOwner)
		ref.Controller = new(true)
		legacy.OwnerReferences = []metav1.OwnerReference{ref}
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("kine", "new")).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacy).Build()

		conflicts := sync(t, src, dst, newKmc(nil, "kine"), owner)

		require.Len(t, conflicts, 1)
		require.Contains(t, conflicts[0], "controlled by other-root-owner")
		require.Equal(t, []byte("old"), getSecret(t, dst, "kine").Data["key"])
	})

	t.Run("an object on the host not created by the sync is left as is and reported", func(t *testing.T) {
		hostSecret := secret("kine", "host")
		hostSecret.Labels = map[string]string{"owned": "by-host"}
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("kine", "mgmt")).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hostSecret).Build()

		conflicts := sync(t, src, dst, newKmc(nil, "kine"), owner)

		require.Len(t, conflicts, 1)
		require.Contains(t, conflicts[0], "ns/kine")
		got := getSecret(t, dst, "kine")
		require.Equal(t, []byte("host"), got.Data["key"])
		require.Equal(t, map[string]string{"owned": "by-host"}, got.Labels)
		require.Empty(t, got.OwnerReferences)
	})

	t.Run("an object missing on the management cluster but provided on the host is accepted", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("kine", "host")).Build()

		require.Empty(t, sync(t, src, dst, newKmc(nil, "kine"), owner))
		require.Empty(t, getSecret(t, dst, "kine").OwnerReferences)
	})

	t.Run("does not touch the source when the remote host is the management cluster", func(t *testing.T) {
		source := secret("kine", "v")
		source.UID = "source-uid"
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(source).Build()

		require.Empty(t, sync(t, c, c, newKmc(nil, "kine"), owner))

		got := getSecret(t, c, "kine")
		require.Empty(t, got.Labels)
		require.Empty(t, got.OwnerReferences)
	})

	t.Run("removes the owner reference an earlier version set on the source when the remote host is the management cluster", func(t *testing.T) {
		ref := ownerRef(owner)
		ref.Controller = new(true)
		source := secret("kine", "v")
		source.UID = "source-uid"
		source.OwnerReferences = []metav1.OwnerReference{ref, ownerRef(otherOwner)}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(source).Build()

		require.Empty(t, sync(t, c, c, newKmc(nil, "kine"), owner))

		got := getSecret(t, c, "kine")
		require.Equal(t, []byte("v"), got.Data["key"])
		require.Equal(t, []metav1.OwnerReference{ownerRef(otherOwner)}, got.OwnerReferences)
	})

	t.Run("releases the copy of an optional object deleted on the management cluster", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			syncedSecret("sole", "s", owner),
			syncedSecret("shared", "s", owner, otherOwner),
		).Build()
		kmc := newKmc([]km.Mount{secretMount("sole", true), secretMount("shared", true)}, "")

		require.Empty(t, sync(t, src, dst, kmc, owner))

		require.True(t, apierrors.IsNotFound(dst.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "sole"}, &corev1.Secret{})))
		require.Equal(t, []metav1.OwnerReference{ownerRef(otherOwner)}, getSecret(t, dst, "shared").OwnerReferences)
	})

	t.Run("keeps the copy of a required object deleted on the management cluster and reports it as stale", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).WithObjects(syncedSecret("kine", "s", owner)).Build()

		conflicts := sync(t, src, dst, newKmc(nil, "kine"), owner)

		require.Len(t, conflicts, 1)
		require.Contains(t, conflicts[0], "keeping the stale copy")
		require.Equal(t, []metav1.OwnerReference{ownerRef(owner)}, getSecret(t, dst, "kine").OwnerReferences)
	})

	t.Run("leaves an object k0smotron generated on the remote host alone when the source is missing", func(t *testing.T) {
		// Generated objects carry the same controller reference as copies made by an earlier version.
		generated := secret("generated", "g")
		ref := ownerRef(owner)
		ref.Controller = new(true)
		generated.OwnerReferences = []metav1.OwnerReference{ref}
		src := fake.NewClientBuilder().WithScheme(scheme).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).WithObjects(generated).Build()

		require.Empty(t, sync(t, src, dst, newKmc([]km.Mount{secretMount("generated", true)}, ""), owner))
		require.Empty(t, sync(t, src, dst, newKmc([]km.Mount{secretMount("generated", false)}, ""), owner))

		require.Equal(t, []metav1.OwnerReference{ref}, getSecret(t, dst, "generated").OwnerReferences)
	})

	t.Run("does not sync service account tokens", func(t *testing.T) {
		token := secret("token", "t")
		token.Type = corev1.SecretTypeServiceAccountToken
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(token).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()

		conflicts := sync(t, src, dst, newKmc([]km.Mount{secretMount("token", false)}, ""), owner)

		require.Len(t, conflicts, 1)
		require.Contains(t, conflicts[0], "service account token")
		require.True(t, apierrors.IsNotFound(dst.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "token"}, &corev1.Secret{})))
	})

	t.Run("does not delete a copy that changed since it was read", func(t *testing.T) {
		dst := fake.NewClientBuilder().WithScheme(scheme).WithObjects(syncedSecret("s", "s", owner)).Build()
		stale := getSecret(t, dst, "s")
		// Another Cluster starts sharing the copy after it was read.
		shared := stale.DeepCopy()
		shared.OwnerReferences = append(shared.OwnerReferences, ownerRef(otherOwner))
		require.NoError(t, dst.Update(ctx, shared))

		require.NoError(t, releaseCopy(ctx, dst, stale, owner))

		require.ElementsMatch(t, []metav1.OwnerReference{ownerRef(owner), ownerRef(otherOwner)}, getSecret(t, dst, "s").OwnerReferences)
	})

	t.Run("prunes copies no longer referenced", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("kept", "k")).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			syncedSecret("kept", "k", owner),
			syncedSecret("sole", "s", owner),
			syncedSecret("shared", "s", owner, otherOwner),
			syncedSecret("others", "o", otherOwner),
			secret("host", "h"),
		).Build()

		require.Empty(t, sync(t, src, dst, newKmc([]km.Mount{secretMount("kept", false)}, ""), owner))

		require.Len(t, getSecret(t, dst, "kept").OwnerReferences, 1)
		require.True(t, apierrors.IsNotFound(dst.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "sole"}, &corev1.Secret{})))
		require.Equal(t, []metav1.OwnerReference{ownerRef(otherOwner)}, getSecret(t, dst, "shared").OwnerReferences)
		require.Equal(t, []metav1.OwnerReference{ownerRef(otherOwner)}, getSecret(t, dst, "others").OwnerReferences)
		getSecret(t, dst, "host")
	})

	t.Run("missing required configmap fails and missing optional one is skipped", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()

		_, err := SyncReferencedObjects(ctx, src, dst, newKmc([]km.Mount{configMapMount("cm", false)}, ""), owner)
		require.Error(t, err)
		require.Empty(t, sync(t, src, dst, newKmc([]km.Mount{configMapMount("cm", true)}, ""), owner))
	})

	t.Run("certificateRefs are not synced (they live in the hosting cluster already)", func(t *testing.T) {
		kmc := newKmc(nil, "")
		kmc.Spec.CertificateRefs = []km.CertificateRef{{Type: "ca", Name: "ca"}, {Type: "sa"}}

		secrets, configMaps := referencedNames(kmc)

		require.Empty(t, secrets)
		require.Empty(t, configMaps)
	})

	t.Run("endpoint ConfigMap is not synced (created directly in the hosting cluster)", func(t *testing.T) {
		kmc := newKmc(nil, "")
		kmc.Spec.ExternalAddress = "1.2.3.4"
		// Simulate what reconcileEndpointConfigMap does: add the endpoint CM to Manifests.
		endpointCMName := kmc.GetEndpointConfigMapName()
		kmc.Spec.Manifests = []corev1.Volume{
			{Name: endpointCMName, ConfigMap: &corev1.ConfigMapVolumeSource{Name: endpointCMName}},
		}

		_, configMaps := referencedNames(kmc)

		require.Empty(t, configMaps)
	})

	t.Run("creates mount and kine secrets, ignores other volume types", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("mounted", "a"), secret("kine", "b"), secret("unreferenced", "c")).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()
		kmc := newKmc([]km.Mount{
			secretMount("mounted", false),
			{Path: "/cm", ConfigMap: &corev1.ConfigMapVolumeSource{}},
		}, "kine")

		require.Empty(t, sync(t, src, dst, kmc, owner))

		got := getSecret(t, dst, "mounted")
		require.Equal(t, []byte("a"), got.Data["key"])
		require.Equal(t, []metav1.OwnerReference{ownerRef(owner)}, got.OwnerReferences)
		got = getSecret(t, dst, "kine")
		require.Equal(t, []byte("b"), got.Data["key"])
		require.Equal(t, []metav1.OwnerReference{ownerRef(owner)}, got.OwnerReferences)
		require.True(t, apierrors.IsNotFound(dst.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "unreferenced"}, got)))
	})

	t.Run("secret referenced twice is synced once", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret("shared", "x")).Build()
		creates := 0
		dst := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				creates++
				return c.Create(ctx, obj, opts...)
			},
		}).Build()

		require.Empty(t, sync(t, src, dst, newKmc([]km.Mount{secretMount("shared", false)}, "shared"), owner))
		require.Equal(t, 1, creates)
	})

	t.Run("secret referenced as optional and required is required", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()

		_, err := SyncReferencedObjects(ctx, src, dst, newKmc([]km.Mount{secretMount("shared", true)}, "shared"), owner)
		require.Error(t, err)
	})

	t.Run("missing required secret fails", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()

		_, err := SyncReferencedObjects(ctx, src, dst, newKmc(nil, "kine"), owner)
		require.Error(t, err)
	})

	t.Run("missing optional secret is skipped", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()

		require.Empty(t, sync(t, src, dst, newKmc([]km.Mount{secretMount("opt", true)}, ""), owner))
	})

	t.Run("no references is a no-op", func(t *testing.T) {
		src := fake.NewClientBuilder().WithScheme(scheme).Build()
		dst := fake.NewClientBuilder().WithScheme(scheme).Build()

		require.Empty(t, sync(t, src, dst, newKmc(nil, ""), owner))
	})
}
