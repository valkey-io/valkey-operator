/*
Copyright 2026 Valkey Contributors.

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

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// errOperatorSecretForeignController is an operator Secret that another
// object controls.
var errOperatorSecretForeignController = errors.New("operator secret controlled by another object")

// legacyInternalSecretName is the name the ACL Secret had before it took the
// valkey- prefix.
func legacyInternalSecretName(clusterName string) string {
	return "internal-" + clusterName + "-acl"
}

// legacySystemPasswordSecretName is the name the system passwords Secret had
// before it took the valkey- prefix.
func legacySystemPasswordSecretName(clusterName string) string {
	return "internal-" + clusterName + "-system-passwords"
}

// renamedSecret pairs an operator-owned Secret with its legacy name.
type renamedSecret struct {
	name, legacyName string
}

func renamedSecrets(clusterName string) []renamedSecret {
	return []renamedSecret{
		{name: getInternalSecretName(clusterName), legacyName: legacyInternalSecretName(clusterName)},
		{name: getSystemPasswordSecretName(clusterName), legacyName: legacySystemPasswordSecretName(clusterName)},
	}
}

// operatorSecret returns the cluster's Secret name, or nil when it does not
// exist. When it does not exist but the Secret legacyName does, it creates name
// first as a copy of that one. The copy does not depend on who controls the
// legacy Secret: the running nodes hold its passwords, so new ones would lock
// the operator out.
//
// The cache holds only Secrets with the operator's managed-by label, and may
// not have seen one created moments ago, so a miss is read again through the
// APIReader before anything is copied or generated.
//
// A Secret under the new name that the cluster does not control is adopted,
// as one restored from a backup is, unless the cluster still controls the
// legacy Secret. Then the copy did not create it, and its passwords may not be
// the ones the nodes hold, so it is refused. See adoptOperatorSecret.
func (r *ValkeyClusterReconciler) operatorSecret(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, name, legacyName string) (*corev1.Secret, error) {
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
	secret := &corev1.Secret{}
	err := r.Get(ctx, key, secret)
	if apierrors.IsNotFound(err) {
		err = r.uncachedReader().Get(ctx, key, secret)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	isSystemPasswords := isSystemPasswordSecretName(cluster.Name, name)
	legacyKey := client.ObjectKey{Namespace: cluster.Namespace, Name: legacyName}
	legacy := &corev1.Secret{}
	if err == nil {
		if !metav1.IsControlledBy(secret, cluster) {
			// Uncached: a legacy Secret the cluster still controls may have
			// lost the managed-by label the cache selects on.
			legacyErr := r.uncachedReader().Get(ctx, legacyKey, legacy)
			if client.IgnoreNotFound(legacyErr) != nil {
				return nil, legacyErr
			}
			if legacyErr == nil && metav1.IsControlledBy(legacy, cluster) {
				return nil, fmt.Errorf("secret %s exists but this cluster does not control it, while it still controls %s: delete %s so the operator can copy %s to it", name, legacyName, name, legacyName)
			}
		}
		if err := r.adoptOperatorSecret(ctx, cluster, secret); err != nil {
			return nil, err
		}
		if isSystemPasswords {
			return r.restoreSystemPasswordSecret(ctx, cluster, secret)
		}
		return secret, nil
	}

	if isSystemPasswords {
		restored, restoreErr := r.restoreSystemPasswordSecret(ctx, cluster, nil)
		if restoreErr != nil || restored != nil {
			return restored, restoreErr
		}
	}

	if err := r.uncachedReader().Get(ctx, legacyKey, legacy); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return r.copyLegacySecret(ctx, cluster, legacy, name)
}

// adoptOperatorSecret gives secret the operator's labels, protection finalizer
// (for the live system passwords Secret), and the cluster as controller when it
// lacks them, as a Secret restored from a backup or by hand does. Without the
// managed-by label the cache never sees it, and without the controller
// reference it outlives the cluster. A Secret an earlier cluster of the same
// name controls is taken over. One another object controls is refused and not
// written. Changes are written with a merge patch so concurrent writes to the
// Secret do not conflict.
func (r *ValkeyClusterReconciler) adoptOperatorSecret(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, secret *corev1.Secret) error {
	before := secret.DeepCopy()
	owner := metav1.GetControllerOf(secret)
	adopted := false
	if owner != nil && owner.UID != cluster.UID {
		if !earlierCluster(owner, cluster) {
			return fmt.Errorf("%w: secret %s is controlled by %s %s; the operator manages this Secret itself", errOperatorSecretForeignController, secret.Name, owner.Kind, owner.Name)
		}
		// That cluster is gone, since the name is this one's. Taking the
		// Secret over stops garbage collection deleting passwords this
		// cluster's servers may already run with.
		secret.OwnerReferences = slices.DeleteFunc(secret.OwnerReferences, func(ref metav1.OwnerReference) bool {
			return ref.UID == owner.UID
		})
		owner = nil
	}
	if secret.Labels == nil {
		secret.Labels = map[string]string{}
	}
	maps.Copy(secret.Labels, labels(cluster))
	if owner == nil {
		if err := controllerutil.SetControllerReference(cluster, secret, r.Scheme); err != nil {
			return err
		}
		adopted = true
	}
	// Do not add a finalizer to a Secret already terminating; the API server
	// rejects it, and restoreSystemPasswordSecret recreates it with the
	// finalizer right after adoption.
	if isSystemPasswordSecretName(cluster.Name, secret.Name) && secret.DeletionTimestamp.IsZero() {
		controllerutil.AddFinalizer(secret, systemPasswordProtectionFinalizer)
	}
	if equality.Semantic.DeepEqual(before, secret) {
		return nil
	}
	// JSON merge patch merges map keys (labels) without conflicting with
	// concurrent writes, but replaces arrays (ownerReferences, finalizers)
	// whole. Guard array changes with an optimistic lock so a concurrently
	// added finalizer or owner reference triggers a retry instead of being
	// overwritten.
	patch := client.MergeFrom(before)
	if adopted || !slices.Equal(before.Finalizers, secret.Finalizers) {
		patch = client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	}
	if err := r.Patch(ctx, secret, patch); err != nil {
		return fmt.Errorf("adopting secret %s: %w", secret.Name, err)
	}
	log := logf.FromContext(ctx)
	if adopted {
		log.Info("adopted the Secret", "name", secret.Name)
	} else {
		log.V(1).Info("updated operator Secret metadata", "name", secret.Name)
	}
	return nil
}

// earlierCluster reports whether owner is a ValkeyCluster with cluster's name.
func earlierCluster(owner *metav1.OwnerReference, cluster *valkeyiov1alpha1.ValkeyCluster) bool {
	return earlierClusterByName(owner, cluster.Name)
}

func earlierClusterByName(owner *metav1.OwnerReference, clusterName string) bool {
	gv, err := schema.ParseGroupVersion(owner.APIVersion)
	return err == nil && gv.Group == valkeyiov1alpha1.GroupVersion.Group &&
		owner.Kind == "ValkeyCluster" && owner.Name == clusterName
}

// copyLegacySecret creates name as a copy of the legacy Secret, with every key,
// annotation and label, and the operator's labels and controller reference.
func (r *ValkeyClusterReconciler) copyLegacySecret(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, legacy *corev1.Secret, name string) (*corev1.Secret, error) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   cluster.Namespace,
			Labels:      maps.Clone(legacy.Labels),
			Annotations: maps.Clone(legacy.Annotations),
		},
		Type: AclSecretType,
		Data: maps.Clone(legacy.Data),
	}
	if secret.Labels == nil {
		secret.Labels = map[string]string{}
	}
	maps.Copy(secret.Labels, labels(cluster))
	if err := controllerutil.SetControllerReference(cluster, secret, r.Scheme); err != nil {
		return nil, err
	}
	if isSystemPasswordSecretName(cluster.Name, name) {
		controllerutil.AddFinalizer(secret, systemPasswordProtectionFinalizer)
	}
	if err := r.Create(ctx, secret); err != nil {
		return nil, fmt.Errorf("copying secret %s to %s: %w", legacy.Name, name, err)
	}
	logf.FromContext(ctx).Info("copied the legacy Secret", "from", legacy.Name, "to", name)
	return secret, nil
}

// retireLegacySecrets handles the cluster's Secrets under their legacy names.
// While any of the cluster's ValkeyNodes, workload templates or pods still
// reads one, it is kept equal to its replacement: a node that has not rolled
// yet keeps loading ACL changes from it, and a container that restarts in place
// reads the current passwords. After that it is deleted. One the cluster does
// not control, or whose replacement does not exist, is left alone.
func (r *ValkeyClusterReconciler) retireLegacySecrets(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) error {
	type retiring struct {
		renamedSecret
		old *corev1.Secret
	}
	var found []retiring
	var legacyNames []string
	for _, s := range renamedSecrets(cluster.Name) {
		old := &corev1.Secret{}
		// Through the cache: this runs on every reconcile, and a Secret the
		// operator created carries the label the cache selects on.
		if err := r.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: s.legacyName}, old); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if !metav1.IsControlledBy(old, cluster) {
			continue
		}
		found = append(found, retiring{renamedSecret: s, old: old})
		legacyNames = append(legacyNames, s.legacyName)
	}
	if len(found) == 0 {
		return nil
	}
	inUse, err := r.secretsInUse(ctx, cluster, legacyNames...)
	if err != nil {
		return err
	}

	log := logf.FromContext(ctx)
	var errs []error
	for _, s := range found {
		old := s.old
		current := &corev1.Secret{}
		if err := r.uncachedReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: s.name}, current); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, err)
			}
			continue
		}
		if !inUse[s.legacyName] {
			uid := old.UID
			if err := r.Delete(ctx, old, client.Preconditions{UID: &uid}); err != nil {
				if !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
					errs = append(errs, fmt.Errorf("deleting secret %s: %w", old.Name, err))
				}
				continue
			}
			log.Info("deleted the legacy Secret", "secret", old.Name, "replacedBy", s.name)
			continue
		}
		if maps.EqualFunc(old.Data, current.Data, bytes.Equal) && maps.Equal(old.Annotations, current.Annotations) {
			continue
		}
		mirrored := old.DeepCopy()
		mirrored.Data = maps.Clone(current.Data)
		mirrored.Annotations = maps.Clone(current.Annotations)
		// A conflict means the cache has not seen an earlier update yet; the
		// next reconcile reads it again.
		if err := r.Update(ctx, mirrored); err != nil {
			if !apierrors.IsConflict(err) {
				errs = append(errs, fmt.Errorf("updating secret %s: %w", old.Name, err))
			}
			continue
		}
		log.Info("updated the legacy Secret to match its replacement", "secret", old.Name, "replacedBy", s.name)
	}
	return errors.Join(errs...)
}
