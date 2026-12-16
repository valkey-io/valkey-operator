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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// errClusterDeleting signals that an uncached read found the ValkeyCluster
// deleted or terminating during a restore check, so the finalizer was released
// instead of restoring the Secret.
var errClusterDeleting = errors.New("cluster is being deleted")

const (
	// systemPasswordProtectionFinalizer holds valkey-<cluster>-system-passwords
	// in Terminating when deleted while its ValkeyCluster still exists, so the
	// operator can copy its data and recreate it without losing passwords the
	// running servers accept.
	systemPasswordProtectionFinalizer = "valkey.io/system-passwords-protection"

	// eventReasonSystemPasswordSecretRestored is emitted as a Warning event
	// when a deleted system passwords Secret is recreated from its restore copy.
	eventReasonSystemPasswordSecretRestored = "SystemPasswordSecretRestored"
)

// systemPasswordRestoreSecretName returns the temporary Secret name used while
// restoring a deleted valkey-<cluster>-system-passwords Secret.
func systemPasswordRestoreSecretName(clusterName string) string {
	return getSystemPasswordSecretName(clusterName) + "-restore"
}

// isSystemPasswordSecretName reports whether name is clusterName's system
// passwords Secret.
func isSystemPasswordSecretName(clusterName, name string) bool {
	return name == getSystemPasswordSecretName(clusterName)
}

// restoreSystemPasswordSecret implements the four-step idempotent restore of a
// cluster's system passwords Secret when it is deleted while the cluster exists:
//
//  1. Create valkey-<cluster>-system-passwords-restore with the data,
//     annotations, operator labels (so it enters the informer cache) and the
//     cluster as controller.
//  2. Remove systemPasswordProtectionFinalizer from the terminating original so
//     Kubernetes deletes it.
//  3. Recreate valkey-<cluster>-system-passwords from the restore copy with the
//     finalizer and emit a SystemPasswordSecretRestored warning event.
//  4. Delete the restore copy.
//
// A reconcile interrupted between any two steps resumes from the step implied
// by the objects present. In steady state (secret non-terminating and no
// restore copy in the cache) this makes no API server call. All non-steady
// paths read through uncachedReader() so informer lag never causes a spurious
// restore or drops the finalizer before the restore copy is durable in etcd.
func (r *ValkeyClusterReconciler) restoreSystemPasswordSecret(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, secret *corev1.Secret) (*corev1.Secret, error) {
	copyKey := client.ObjectKey{Namespace: cluster.Namespace, Name: systemPasswordRestoreSecretName(cluster.Name)}

	// Steady state or Step 4 cleanup after a crash between steps 3 and 4.
	if secret != nil && secret.DeletionTimestamp.IsZero() {
		copySecret := &corev1.Secret{}
		if err := r.Get(ctx, copyKey, copySecret); err != nil {
			if apierrors.IsNotFound(err) {
				return secret, nil
			}
			return nil, err
		}
		if metav1.IsControlledBy(copySecret, cluster) {
			canonical, err := r.getSecretUncached(ctx, client.ObjectKeyFromObject(secret))
			if err != nil {
				return nil, err
			}
			if canonical != nil && canonical.DeletionTimestamp.IsZero() {
				r.deleteRestoreCopyIfMatches(ctx, canonical, copySecret)
			}
		}
		return secret, nil
	}

	// Re-read a terminating original through the uncached reader: a previous
	// pass (or earlier operatorSecret call in the same reconcile) may already
	// have finished restoring it while the Secret informer cache still holds
	// the old terminating object.
	if secret != nil {
		fresh, err := r.getSecretUncached(ctx, client.ObjectKeyFromObject(secret))
		if err != nil {
			return nil, err
		}
		if fresh != nil && fresh.DeletionTimestamp.IsZero() {
			if err := r.adoptOperatorSecret(ctx, cluster, fresh); err != nil {
				return nil, err
			}
			copySecret, copyErr := r.getSecretUncached(ctx, copyKey)
			if copyErr != nil {
				return nil, copyErr
			}
			if copySecret != nil && metav1.IsControlledBy(copySecret, cluster) {
				r.deleteRestoreCopyIfMatches(ctx, fresh, copySecret)
			}
			return fresh, nil
		}
		secret = fresh
	}

	// Step 3/4 resume: original is gone; check via uncached reader whether a
	// restore copy exists before deciding whether the cluster is still alive.
	if secret == nil {
		copySecret, err := r.getSecretUncached(ctx, copyKey)
		if err != nil || copySecret == nil {
			return nil, err
		}
		if err := r.verifyClusterActiveForRestore(ctx, cluster); err != nil {
			return nil, err
		}
		if err := r.adoptOperatorSecret(ctx, cluster, copySecret); err != nil {
			// An unrelated controller owning the -restore name must not block
			// legacy migration when the canonical Secret does not exist.
			if errors.Is(err, errOperatorSecretForeignController) {
				return nil, nil
			}
			return nil, err
		}
		return r.recreateSystemPasswordSecretFromCopy(ctx, cluster, copySecret)
	}

	// Confirm the ValkeyCluster itself is still active (not deleted or
	// terminating in etcd) before restoring, so informer lag during cluster or
	// namespace deletion releases the finalizer instead of recreating the Secret.
	if err := r.verifyClusterActiveForRestore(ctx, cluster); err != nil {
		return nil, err
	}

	// Steps 1 -> 2 -> 3 -> 4: original exists and has DeletionTimestamp set.
	copySecret, err := r.ensureSystemPasswordRestoreCopy(ctx, cluster, secret, copyKey)
	if err != nil {
		return nil, err
	}

	if controllerutil.RemoveFinalizer(secret, systemPasswordProtectionFinalizer) {
		if err := r.Update(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("releasing finalizer on terminating secret %s: %w", secret.Name, err)
		}
	}

	return r.recreateSystemPasswordSecretFromCopy(ctx, cluster, copySecret)
}

func (r *ValkeyClusterReconciler) getSecretUncached(ctx context.Context, key client.ObjectKey) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	err := r.uncachedReader().Get(ctx, key, secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return secret, nil
}

// verifyClusterActiveForRestore checks via uncachedReader() that cluster still
// exists, is not terminating, and keeps the same UID. If the cluster is gone or
// terminating, it releases the Secret's protection finalizer and returns
// errClusterDeleting.
func (r *ValkeyClusterReconciler) verifyClusterActiveForRestore(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) error {
	fresh := &valkeyiov1alpha1.ValkeyCluster{}
	err := r.uncachedReader().Get(ctx, client.ObjectKeyFromObject(cluster), fresh)
	if apierrors.IsNotFound(err) || (err == nil && !fresh.DeletionTimestamp.IsZero()) {
		if relErr := r.releaseSystemPasswordSecret(ctx, cluster.Namespace, cluster.Name); relErr != nil {
			return relErr
		}
		return errClusterDeleting
	}
	if err != nil {
		return err
	}
	if fresh.UID != cluster.UID {
		return fmt.Errorf("cluster %s UID changed during restore; requeueing", cluster.Name)
	}
	return nil
}

func (r *ValkeyClusterReconciler) ensureSystemPasswordRestoreCopy(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, orig *corev1.Secret, copyKey client.ObjectKey) (*corev1.Secret, error) {
	copySecret, err := r.getSecretUncached(ctx, copyKey)
	if err != nil {
		return nil, err
	}
	if copySecret == nil {
		copyLabels := maps.Clone(orig.Labels)
		if copyLabels == nil {
			copyLabels = map[string]string{}
		}
		maps.Copy(copyLabels, labels(cluster))
		copySecret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:        copyKey.Name,
				Namespace:   copyKey.Namespace,
				Labels:      copyLabels,
				Annotations: maps.Clone(orig.Annotations),
			},
			Type: AclSecretType,
			Data: maps.Clone(orig.Data),
		}
		if err := controllerutil.SetControllerReference(cluster, copySecret, r.Scheme); err != nil {
			return nil, err
		}
		if err := r.Create(ctx, copySecret); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return nil, fmt.Errorf("creating restore copy %s: %w", copyKey.Name, err)
			}
			copySecret = &corev1.Secret{}
			if getErr := r.uncachedReader().Get(ctx, copyKey, copySecret); getErr != nil {
				return nil, fmt.Errorf("reading existing restore copy %s: %w", copyKey.Name, getErr)
			}
		} else {
			return copySecret, nil
		}
	}

	if err := r.adoptOperatorSecret(ctx, cluster, copySecret); err != nil {
		return nil, err
	}
	if !copySecret.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("restore copy %s is terminating; waiting before releasing %s", copySecret.Name, orig.Name)
	}
	// A Secret held in Terminating still accepts data updates (e.g. a rotation
	// write), so refresh the copy if orig changed after the copy was created.
	if !maps.EqualFunc(copySecret.Data, orig.Data, bytes.Equal) || !maps.Equal(copySecret.Annotations, orig.Annotations) {
		copySecret.Data = maps.Clone(orig.Data)
		copySecret.Annotations = maps.Clone(orig.Annotations)
		if err := r.Update(ctx, copySecret); err != nil {
			return nil, fmt.Errorf("syncing restore copy %s: %w", copySecret.Name, err)
		}
	}
	return copySecret, nil
}

func (r *ValkeyClusterReconciler) recreateSystemPasswordSecretFromCopy(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, copySecret *corev1.Secret) (*corev1.Secret, error) {
	secretName := getSystemPasswordSecretName(cluster.Name)
	restoredLabels := maps.Clone(copySecret.Labels)
	if restoredLabels == nil {
		restoredLabels = map[string]string{}
	}
	maps.Copy(restoredLabels, labels(cluster))
	restored := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        secretName,
			Namespace:   cluster.Namespace,
			Labels:      restoredLabels,
			Annotations: maps.Clone(copySecret.Annotations),
			Finalizers:  []string{systemPasswordProtectionFinalizer},
		},
		Type: AclSecretType,
		Data: maps.Clone(copySecret.Data),
	}
	if err := controllerutil.SetControllerReference(cluster, restored, r.Scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, restored); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("restoring secret %s from %s: %w", secretName, copySecret.Name, err)
		}
		existing := &corev1.Secret{}
		if getErr := r.uncachedReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: secretName}, existing); getErr != nil {
			return nil, fmt.Errorf("reading secret %s after AlreadyExists: %w", secretName, getErr)
		}
		if adoptErr := r.adoptOperatorSecret(ctx, cluster, existing); adoptErr != nil {
			return nil, adoptErr
		}
		if !existing.DeletionTimestamp.IsZero() {
			// Another finalizer still holds the terminating Secret while our
			// restore copy is already saved. Keep serving the still-present
			// Secret so reconciliation can continue until that finalizer clears
			// and the Secret finishes deleting.
			logf.FromContext(ctx).V(1).Info("system passwords Secret still held in Terminating by another finalizer; keeping restore copy until deletion finishes",
				"secret", secretName, "restoreCopy", copySecret.Name)
			return existing, nil
		}
		r.deleteRestoreCopyIfMatches(ctx, existing, copySecret)
		return existing, nil
	}

	logf.FromContext(ctx).Info("restored system passwords Secret after deletion", "secret", restored.Name)
	r.Recorder.Eventf(cluster, restored, corev1.EventTypeWarning, eventReasonSystemPasswordSecretRestored, "ReconcileUsers",
		"Restored deleted system passwords Secret %s", restored.Name)
	r.deleteRestoreCopy(ctx, copySecret)
	return restored, nil
}

// deleteRestoreCopyIfMatches removes copySecret only after confirming live
// already holds the same Data and Annotations, so an older Secret recreated at
// the canonical name cannot discard the only operator-held copy of the current
// passwords.
func (r *ValkeyClusterReconciler) deleteRestoreCopyIfMatches(ctx context.Context, live, copySecret *corev1.Secret) {
	if !maps.EqualFunc(live.Data, copySecret.Data, bytes.Equal) || !maps.Equal(live.Annotations, copySecret.Annotations) {
		logf.FromContext(ctx).Info("retaining restore copy because live system passwords Secret differs",
			"secret", live.Name, "restoreCopy", copySecret.Name)
		return
	}
	r.deleteRestoreCopy(ctx, copySecret)
}

func (r *ValkeyClusterReconciler) deleteRestoreCopy(ctx context.Context, copySecret *corev1.Secret) {
	uid := copySecret.UID
	rv := copySecret.ResourceVersion
	if err := r.Delete(ctx, copySecret, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil &&
		!apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		logf.FromContext(ctx).Error(err, "failed to delete system passwords restore copy", "secret", copySecret.Name)
	}
}

// releaseSystemPasswordSecret removes systemPasswordProtectionFinalizer from a
// cluster's system passwords Secret without restoring it. Called when no
// ValkeyCluster of that name exists or the cluster itself is being deleted,
// covering background deletion, foreground deletion and namespace deletion.
func (r *ValkeyClusterReconciler) releaseSystemPasswordSecret(ctx context.Context, namespace, clusterName string) error {
	secretName := getSystemPasswordSecretName(clusterName)
	secret := &corev1.Secret{}
	if err := r.uncachedReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: secretName}, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !controllerutil.ContainsFinalizer(secret, systemPasswordProtectionFinalizer) {
		return nil
	}
	if owner := metav1.GetControllerOf(secret); owner != nil && !earlierClusterByName(owner, clusterName) {
		return nil
	}
	controllerutil.RemoveFinalizer(secret, systemPasswordProtectionFinalizer)
	if err := r.Update(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("removing finalizer from secret %s: %w", secretName, err)
	}
	logf.FromContext(ctx).Info("released system passwords Secret finalizer", "secret", secretName)
	return nil
}
