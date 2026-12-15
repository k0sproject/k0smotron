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
	"fmt"
	"maps"
	"slices"
	"strings"

	km "github.com/k0sproject/k0smotron/v2/api/k0smotron.io/v1beta2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// SyncedObjectLabel marks objects that were copied to the hosting cluster by SyncReferencedObjects.
const SyncedObjectLabel = "k0smotron.io/synced-referenced-object"

// referencedNames returns the names of the Secrets and ConfigMaps referenced by the Cluster, each mapped
// to whether every reference to it is optional.
func referencedNames(kmc *km.Cluster) (secrets, configMaps map[string]bool) {
	secrets, configMaps = map[string]bool{}, map[string]bool{}

	// An object is optional only if every reference to it is.
	add := func(names map[string]bool, name string, optional *bool) {
		if name == "" {
			return
		}
		isOptional := optional != nil && *optional
		if prev, ok := names[name]; ok {
			isOptional = isOptional && prev
		}
		names[name] = isOptional
	}
	addVolumeSource := func(vs corev1.VolumeSource) {
		if vs.Secret != nil {
			add(secrets, vs.Secret.SecretName, vs.Secret.Optional)
		}
		if vs.ConfigMap != nil {
			add(configMaps, vs.ConfigMap.Name, vs.ConfigMap.Optional)
		}
		if vs.Projected != nil {
			for _, p := range vs.Projected.Sources {
				if p.Secret != nil {
					add(secrets, p.Secret.Name, p.Secret.Optional)
				}
				if p.ConfigMap != nil {
					add(configMaps, p.ConfigMap.Name, p.ConfigMap.Optional)
				}
			}
		}
	}

	for _, mount := range kmc.Spec.Mounts {
		addVolumeSource(mount.VolumeSource)
	}
	for _, manifest := range kmc.Spec.Manifests {
		addVolumeSource(manifest.VolumeSource)
	}
	add(secrets, kmc.Spec.Storage.Kine.DataSourceSecretName, nil)

	// The endpoint ConfigMap is created directly in the hosting cluster by reconcileEndpointConfigMap;
	// it does not exist in the management cluster and must not be synced.
	delete(configMaps, kmc.GetEndpointConfigMapName())

	return secrets, configMaps
}

// SyncReferencedObjects copies the Secrets and ConfigMaps referenced by the Cluster from src to dst when
// remote host cluster syncing is enabled. It returns a description of each object it could not sync
// because of a conflict with a pre-existing object in dst.
func SyncReferencedObjects(ctx context.Context, src, dst client.Client, kmc *km.Cluster, externalOwner client.Object) (conflicts []string, err error) {
	if kmc.Spec.RemoteHostCluster == nil || !kmc.Spec.RemoteHostCluster.SyncReferencedObjects {
		return nil, nil
	}

	secrets, configMaps := referencedNames(kmc)
	kinds := []struct {
		kind  string
		names map[string]bool
		new   func() client.Object
		list  client.ObjectList
	}{
		{"Secret", secrets, func() client.Object { return &corev1.Secret{} }, &corev1.SecretList{}},
		{"ConfigMap", configMaps, func() client.Object { return &corev1.ConfigMap{} }, &corev1.ConfigMapList{}},
	}

	for _, k := range kinds {
		for _, name := range slices.Sorted(maps.Keys(k.names)) {
			key := client.ObjectKey{Namespace: kmc.Namespace, Name: name}
			conflict, err := syncObject(ctx, src, dst, k.new(), k.new(), key, k.names[name], externalOwner)
			if err != nil {
				return conflicts, fmt.Errorf("failed to sync %s %s to the remote host cluster: %w", k.kind, key, err)
			}
			if conflict != "" {
				conflicts = append(conflicts, fmt.Sprintf("%s %s: %s", k.kind, key, conflict))
			}
		}
	}

	for _, k := range kinds {
		if err := pruneSyncedObjects(ctx, dst, k.list, kmc.Namespace, k.names, externalOwner); err != nil {
			return conflicts, fmt.Errorf("failed to prune unreferenced %ss on the remote host cluster: %w", k.kind, err)
		}
	}

	return conflicts, nil
}

// syncObject copies the object named key from src to dst, using source and target as empty objects of its kind.
func syncObject(ctx context.Context, src, dst client.Client, source, target client.Object, key client.ObjectKey, optional bool, owner client.Object) (conflict string, err error) {
	srcFound, err := getIfExists(ctx, src, key, source)
	if err != nil {
		return "", fmt.Errorf("failed to get it from the management cluster: %w", err)
	}
	dstFound, err := getIfExists(ctx, dst, key, target)
	if err != nil {
		return "", fmt.Errorf("failed to get it from the remote host cluster: %w", err)
	}
	_, labeled := target.GetLabels()[SyncedObjectLabel]
	synced := dstFound && isSyncedCopy(target, owner)

	switch {
	case srcFound && dstFound && source.GetUID() != "" && source.GetUID() == target.GetUID():
		if hasOwnerReference(target, owner) {
			if err := controllerutil.RemoveOwnerReference(owner, target, dst.Scheme()); err != nil {
				return "", err
			}
			if err := dst.Update(ctx, target); err != nil && !apierrors.IsConflict(err) {
				return "", err
			}
		}
		return "", nil
	case !srcFound && !dstFound && optional:
		return "", nil
	case !srcFound && !dstFound:
		return "", fmt.Errorf("not found on the management cluster nor provided on the remote host cluster")
	case !srcFound && !labeled:
		return "", nil
	case !srcFound && optional:
		return "", releaseCopy(ctx, dst, target, owner)
	case !srcFound:
		return "deleted on the management cluster, keeping the stale copy on the remote host cluster", nil
	case isServiceAccountToken(source):
		return "is a service account token, which is only valid on the cluster that issued it, not syncing it", nil
	case dstFound && !synced:
		if ref := metav1.GetControllerOf(target); ref != nil && ref.Kind == "ConfigMap" && strings.HasSuffix(ref.Name, getExternalOwnerName("")) {
			return fmt.Sprintf("controlled by %s of another Cluster, leaving it as is (a copy made by an earlier version is shared once that Cluster is reconciled)", ref.Name), nil
		}
		return "exists on the remote host cluster and was not created by k0smotron, leaving it as is", nil
	}

	target.SetName(key.Name)
	target.SetNamespace(key.Namespace)
	if err := copyContent(target, source); err != nil {
		return "", err
	}
	if !labeled {
		target.SetLabels(nil)
		target.SetAnnotations(nil)
	}
	labels := target.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[SyncedObjectLabel] = "true"
	target.SetLabels(labels)
	if err := controllerutil.SetOwnerReference(owner, target, dst.Scheme()); err != nil {
		return "", err
	}

	if dstFound {
		return "", dst.Update(ctx, target)
	}
	return "", dst.Create(ctx, target)
}

func getIfExists(ctx context.Context, c client.Client, key client.ObjectKey, obj client.Object) (bool, error) {
	if err := c.Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func isSyncedCopy(obj, owner client.Object) bool {
	if _, ok := obj.GetLabels()[SyncedObjectLabel]; ok {
		return true
	}
	ref := metav1.GetControllerOf(obj)
	return ref != nil && ref.UID == owner.GetUID()
}

func pruneSyncedObjects(ctx context.Context, dst client.Client, list client.ObjectList, namespace string, referenced map[string]bool, owner client.Object) error {
	if err := dst.List(ctx, list, client.InNamespace(namespace), client.HasLabels{SyncedObjectLabel}); err != nil {
		return err
	}
	items, err := meta.ExtractList(list)
	if err != nil {
		return err
	}

	for _, item := range items {
		obj, ok := item.(client.Object)
		if !ok {
			return fmt.Errorf("%T is not a client.Object", item)
		}
		if _, ok := referenced[obj.GetName()]; ok {
			continue
		}
		if err := releaseCopy(ctx, dst, obj, owner); err != nil {
			return err
		}
	}
	return nil
}

// releaseCopy removes owner's reference from a copy and deletes the copy once no owner is left.
func releaseCopy(ctx context.Context, dst client.Client, obj, owner client.Object) error {
	if !hasOwnerReference(obj, owner) {
		return nil
	}
	if err := controllerutil.RemoveOwnerReference(owner, obj, dst.Scheme()); err != nil {
		return err
	}
	var err error
	if len(obj.GetOwnerReferences()) == 0 {
		rv := obj.GetResourceVersion()
		err = dst.Delete(ctx, obj, client.Preconditions{ResourceVersion: &rv})
	} else {
		err = dst.Update(ctx, obj)
	}
	// On a conflict the copy changed since it was read; the next reconcile retries.
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

// hasOwnerReference reports whether obj has a reference to owner, matched by UID.
func hasOwnerReference(obj, owner client.Object) bool {
	return slices.ContainsFunc(obj.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
		return ref.UID == owner.GetUID()
	})
}

func isServiceAccountToken(obj client.Object) bool {
	s, ok := obj.(*corev1.Secret)
	return ok && s.Type == corev1.SecretTypeServiceAccountToken
}

func copyContent(dst, src client.Object) error {
	switch s := src.(type) {
	case *corev1.Secret:
		d, ok := dst.(*corev1.Secret)
		if !ok {
			return fmt.Errorf("expected a Secret to copy to, got %T", dst)
		}
		if d.Type == "" {
			d.Type = s.Type
		}
		d.Data = maps.Clone(s.Data)
	case *corev1.ConfigMap:
		d, ok := dst.(*corev1.ConfigMap)
		if !ok {
			return fmt.Errorf("expected a ConfigMap to copy to, got %T", dst)
		}
		d.Data = maps.Clone(s.Data)
		d.BinaryData = maps.Clone(s.BinaryData)
	default:
		return fmt.Errorf("unsupported referenced object type %T", src)
	}
	return nil
}
