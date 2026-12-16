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
	"context"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

func TestSystemPasswordSecretProtectionAddsFinalizerOnCreateAdoptAndMigrate(t *testing.T) {
	ctx := context.Background()

	t.Run("new system passwords Secret gets finalizer while acl Secret does not", func(t *testing.T) {
		cluster := migrationCluster()
		r, c := newMigrationReconciler(t, cluster)

		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		sysSecret, ok := getSecret(t, c, getSystemPasswordSecretName(cluster.Name))
		require.True(t, ok)
		assert.True(t, controllerutil.ContainsFinalizer(sysSecret, systemPasswordProtectionFinalizer))

		aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
		require.True(t, ok)
		assert.False(t, controllerutil.ContainsFinalizer(aclSecret, systemPasswordProtectionFinalizer))
	})

	t.Run("existing system passwords Secret without finalizer gets it on adoption", func(t *testing.T) {
		cluster := migrationCluster()
		existing := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: getSystemPasswordSecretName(cluster.Name), Namespace: cluster.Namespace},
			Type:       AclSecretType,
			Data: map[string][]byte{
				operatorUser:    []byte("op-pw"),
				replicationUser: []byte("re-pw"),
			},
		})
		r, c := newMigrationReconciler(t, cluster, existing)

		got, err := r.operatorSecret(ctx, cluster, getSystemPasswordSecretName(cluster.Name), legacySystemPasswordSecretName(cluster.Name))
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.True(t, controllerutil.ContainsFinalizer(got, systemPasswordProtectionFinalizer))

		stored, ok := getSecret(t, c, getSystemPasswordSecretName(cluster.Name))
		require.True(t, ok)
		assert.True(t, controllerutil.ContainsFinalizer(stored, systemPasswordProtectionFinalizer))
	})

	t.Run("legacy system passwords migration adds finalizer to new Secret", func(t *testing.T) {
		cluster := migrationCluster()
		legacy := operatorOwned(t, cluster, legacyPasswords())
		r, c := newMigrationReconciler(t, cluster, legacy)

		got, err := r.operatorSecret(ctx, cluster, getSystemPasswordSecretName(cluster.Name), legacySystemPasswordSecretName(cluster.Name))
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.True(t, controllerutil.ContainsFinalizer(got, systemPasswordProtectionFinalizer))

		stored, ok := getSecret(t, c, getSystemPasswordSecretName(cluster.Name))
		require.True(t, ok)
		assert.True(t, controllerutil.ContainsFinalizer(stored, systemPasswordProtectionFinalizer))
	})
}

func TestSystemPasswordSecretRestoreStepsAndIdempotency(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes while cluster exists trigger four-step restore preserving data, annotations, labels and finalizer", func(t *testing.T) {
		cluster := migrationCluster()
		orig := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:        getSystemPasswordSecretName(cluster.Name),
				Namespace:   cluster.Namespace,
				UID:         "orig-uid",
				Labels:      map[string]string{"team": "data"},
				Annotations: map[string]string{rotatedAtAnnotation: "2026-11-01T00:00:00Z"},
				Finalizers:  []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{
				operatorUser:           []byte("op-pw"),
				replicationUser:        []byte("re-pw"),
				operatorUser + ".next": []byte("op-next"),
			},
		})
		r, c := newMigrationReconciler(t, cluster, orig)
		rec := r.Recorder.(*events.FakeRecorder)

		// Delete marks DeletionTimestamp while the finalizer holds the Secret.
		require.NoError(t, c.Delete(ctx, orig))
		terminating, ok := getSecret(t, c, orig.Name)
		require.True(t, ok)
		require.False(t, terminating.DeletionTimestamp.IsZero())

		restored, err := r.operatorSecret(ctx, cluster, orig.Name, legacySystemPasswordSecretName(cluster.Name))
		require.NoError(t, err)
		require.NotNil(t, restored)
		assert.True(t, restored.DeletionTimestamp.IsZero(), "restored Secret must not be terminating")
		assert.Equal(t, orig.Data, restored.Data)
		assert.Equal(t, orig.Annotations, restored.Annotations)
		assert.Equal(t, "data", restored.Labels["team"])
		assert.Equal(t, "valkey-operator", restored.Labels["app.kubernetes.io/managed-by"])
		assert.True(t, metav1.IsControlledBy(restored, cluster))
		assert.True(t, controllerutil.ContainsFinalizer(restored, systemPasswordProtectionFinalizer))

		_, copyExists := getSecret(t, c, systemPasswordRestoreSecretName(cluster.Name))
		assert.False(t, copyExists, "restore copy must be deleted in step 4")

		evts := collectEvents(rec)
		assert.Len(t, filterEvents(evts, eventReasonSystemPasswordSecretRestored), 1)
	})

	t.Run("resumes from step 1 when copy exists and syncs newer data written to terminating original", func(t *testing.T) {
		cluster := migrationCluster()
		now := metav1.Now()
		orig := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              getSystemPasswordSecretName(cluster.Name),
				Namespace:         cluster.Namespace,
				UID:               "orig-uid",
				DeletionTimestamp: &now,
				Annotations:       map[string]string{rotatedAtAnnotation: "2026-12-01T00:00:00Z"},
				Finalizers:        []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{
				operatorUser:    []byte("op-rotated"),
				replicationUser: []byte("re-rotated"),
			},
		})
		staleCopy := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:        systemPasswordRestoreSecretName(cluster.Name),
				Namespace:   cluster.Namespace,
				UID:         "copy-uid",
				Annotations: map[string]string{rotatedAtAnnotation: "2026-11-01T00:00:00Z"},
			},
			Type: AclSecretType,
			Data: map[string][]byte{
				operatorUser:    []byte("op-old"),
				replicationUser: []byte("re-old"),
			},
		})
		r, c := newMigrationReconciler(t, cluster, orig, staleCopy)

		restored, err := r.operatorSecret(ctx, cluster, orig.Name, legacySystemPasswordSecretName(cluster.Name))
		require.NoError(t, err)
		require.NotNil(t, restored)
		assert.Equal(t, []byte("op-rotated"), restored.Data[operatorUser])
		assert.Equal(t, "2026-12-01T00:00:00Z", restored.Annotations[rotatedAtAnnotation])
		assert.True(t, controllerutil.ContainsFinalizer(restored, systemPasswordProtectionFinalizer))

		_, copyExists := getSecret(t, c, staleCopy.Name)
		assert.False(t, copyExists)
	})

	t.Run("resumes from step 3 when original is already gone and restore copy remains", func(t *testing.T) {
		cluster := migrationCluster()
		copySecret := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:        systemPasswordRestoreSecretName(cluster.Name),
				Namespace:   cluster.Namespace,
				UID:         "copy-uid",
				Annotations: map[string]string{rotatedAtAnnotation: "2026-11-01T00:00:00Z"},
			},
			Type: AclSecretType,
			Data: map[string][]byte{
				operatorUser:    []byte("op-saved"),
				replicationUser: []byte("re-saved"),
			},
		})
		r, c := newMigrationReconciler(t, cluster, copySecret)
		rec := r.Recorder.(*events.FakeRecorder)

		restored, err := r.operatorSecret(ctx, cluster, getSystemPasswordSecretName(cluster.Name), legacySystemPasswordSecretName(cluster.Name))
		require.NoError(t, err)
		require.NotNil(t, restored)
		assert.Equal(t, []byte("op-saved"), restored.Data[operatorUser])
		assert.Equal(t, []byte("re-saved"), restored.Data[replicationUser])
		assert.True(t, controllerutil.ContainsFinalizer(restored, systemPasswordProtectionFinalizer))

		_, copyExists := getSecret(t, c, copySecret.Name)
		assert.False(t, copyExists)
		assert.Len(t, filterEvents(collectEvents(rec), eventReasonSystemPasswordSecretRestored), 1)
	})

	t.Run("resumes from step 4 when restored Secret exists and leftover restore copy remains", func(t *testing.T) {
		cluster := migrationCluster()
		restored := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:       getSystemPasswordSecretName(cluster.Name),
				Namespace:  cluster.Namespace,
				Finalizers: []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		leftoverCopy := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      systemPasswordRestoreSecretName(cluster.Name),
				Namespace: cluster.Namespace,
				UID:       "copy-uid",
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		r, c := newMigrationReconciler(t, cluster, restored, leftoverCopy)
		rec := r.Recorder.(*events.FakeRecorder)

		got, err := r.operatorSecret(ctx, cluster, restored.Name, legacySystemPasswordSecretName(cluster.Name))
		require.NoError(t, err)
		require.NotNil(t, got)
		_, copyExists := getSecret(t, c, leftoverCopy.Name)
		assert.False(t, copyExists, "leftover restore copy must be cleaned up")
		assert.Empty(t, filterEvents(collectEvents(rec), eventReasonSystemPasswordSecretRestored), "cleanup must not emit a duplicate restore event")
	})

	t.Run("refuses restore without dropping original finalizer if a foreign controller owns the restore copy name", func(t *testing.T) {
		cluster := migrationCluster()
		now := metav1.Now()
		orig := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              getSystemPasswordSecretName(cluster.Name),
				Namespace:         cluster.Namespace,
				DeletionTimestamp: &now,
				Finalizers:        []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		foreignCopy := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      systemPasswordRestoreSecretName(cluster.Name),
				Namespace: cluster.Namespace,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "external-secrets.io/v1beta1",
					Kind:       "ExternalSecret",
					Name:       "foreign",
					UID:        "foreign-uid",
					Controller: new(true),
				}},
			},
		}
		r, c := newMigrationReconciler(t, cluster, orig, foreignCopy)

		_, err := r.operatorSecret(ctx, cluster, orig.Name, legacySystemPasswordSecretName(cluster.Name))
		require.ErrorIs(t, err, errOperatorSecretForeignController)

		stillHeld, ok := getSecret(t, c, orig.Name)
		require.True(t, ok)
		assert.True(t, controllerutil.ContainsFinalizer(stillHeld, systemPasswordProtectionFinalizer), "original finalizer must stay intact if restore copy cannot be adopted")
	})

	t.Run("recreated cluster under the same name adopts and restores terminating Secret from earlier cluster", func(t *testing.T) {
		oldCluster := migrationCluster()
		oldCluster.UID = "old-cluster-uid"
		now := metav1.Now()
		terminating := operatorOwned(t, oldCluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              getSystemPasswordSecretName(oldCluster.Name),
				Namespace:         oldCluster.Namespace,
				UID:               "old-secret-uid",
				DeletionTimestamp: &now,
				Finalizers:        []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{
				operatorUser:    []byte("old-op-pw"),
				replicationUser: []byte("old-re-pw"),
			},
		})
		newCluster := migrationCluster()
		newCluster.UID = "new-cluster-uid"
		r, c := newMigrationReconciler(t, newCluster, terminating)

		restored, err := r.operatorSecret(ctx, newCluster, terminating.Name, legacySystemPasswordSecretName(newCluster.Name))
		require.NoError(t, err)
		require.NotNil(t, restored)
		assert.True(t, restored.DeletionTimestamp.IsZero())
		assert.True(t, metav1.IsControlledBy(restored, newCluster))
		assert.True(t, controllerutil.ContainsFinalizer(restored, systemPasswordProtectionFinalizer))
		assert.Equal(t, []byte("old-op-pw"), restored.Data[operatorUser])
		assert.Equal(t, []byte("old-re-pw"), restored.Data[replicationUser])

		_, copyExists := getSecret(t, c, systemPasswordRestoreSecretName(newCluster.Name))
		assert.False(t, copyExists)
	})
}

func TestSystemPasswordSecretReleaseRule(t *testing.T) {
	ctx := context.Background()

	t.Run("not-found cluster releases finalizer so terminating Secret is deleted", func(t *testing.T) {
		oldCluster := migrationCluster()
		now := metav1.Now()
		secret := operatorOwned(t, oldCluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              getSystemPasswordSecretName(oldCluster.Name),
				Namespace:         oldCluster.Namespace,
				DeletionTimestamp: &now,
				Finalizers:        []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		r, c := newMigrationReconciler(t, secret)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: oldCluster.Name, Namespace: oldCluster.Namespace}})
		require.NoError(t, err)

		_, exists := getSecret(t, c, secret.Name)
		assert.False(t, exists, "releasing the last finalizer on a terminating Secret must let Kubernetes delete it")
	})

	t.Run("deleting cluster (foreground deletion) releases finalizer without restoring", func(t *testing.T) {
		now := metav1.Now()
		cluster := migrationCluster()
		cluster.DeletionTimestamp = &now
		cluster.Finalizers = []string{"foregroundDeletion"}
		secret := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              getSystemPasswordSecretName(cluster.Name),
				Namespace:         cluster.Namespace,
				DeletionTimestamp: &now,
				Finalizers:        []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		r, c := newMigrationReconciler(t, cluster, secret)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}})
		require.NoError(t, err)

		_, exists := getSecret(t, c, secret.Name)
		assert.False(t, exists)
		_, copyExists := getSecret(t, c, systemPasswordRestoreSecretName(cluster.Name))
		assert.False(t, copyExists)
	})

	t.Run("stale cache IsNotFound does not release Secret while APIReader sees active cluster", func(t *testing.T) {
		cluster := migrationCluster()
		secret := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:       getSystemPasswordSecretName(cluster.Name),
				Namespace:  cluster.Namespace,
				Finalizers: []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		// Cached Client does not have cluster yet, while APIReader does.
		r, _ := newMigrationReconciler(t, secret)
		freshAPI := fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(cluster, secret).Build()
		r.APIReader = freshAPI

		// Reconcile sees the cluster in APIReader and proceeds past the not-found
		// release path; regardless of any later error, the finalizer must stay intact.
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}})

		stored := &corev1.Secret{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: secret.Name, Namespace: secret.Namespace}, stored))
		assert.True(t, controllerutil.ContainsFinalizer(stored, systemPasswordProtectionFinalizer))
	})

	t.Run("stale cache terminating original does not trigger a second restore when APIReader shows it already restored", func(t *testing.T) {
		cluster := migrationCluster()
		now := metav1.Now()
		staleTerminating := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              getSystemPasswordSecretName(cluster.Name),
				Namespace:         cluster.Namespace,
				UID:               "old-uid",
				DeletionTimestamp: &now,
				Finalizers:        []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		freshRestored := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:       getSystemPasswordSecretName(cluster.Name),
				Namespace:  cluster.Namespace,
				UID:        "new-uid",
				Finalizers: []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		r, staleClient := newMigrationReconciler(t, cluster, staleTerminating)
		r.APIReader = fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(cluster, freshRestored).Build()
		rec := r.Recorder.(*events.FakeRecorder)

		got, err := r.operatorSecret(ctx, cluster, freshRestored.Name, legacySystemPasswordSecretName(cluster.Name))
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, freshRestored.UID, got.UID, "must return the fresh restored Secret from APIReader")
		assert.Empty(t, filterEvents(collectEvents(rec), eventReasonSystemPasswordSecretRestored))
		_, copyExists := getSecret(t, staleClient, systemPasswordRestoreSecretName(cluster.Name))
		assert.False(t, copyExists, "must not create a restore copy when Secret is already restored")
	})

	t.Run("stale cache ghost restore copy is ignored and recreated in etcd before releasing original finalizer", func(t *testing.T) {
		cluster := migrationCluster()
		now := metav1.Now()
		orig := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              getSystemPasswordSecretName(cluster.Name),
				Namespace:         cluster.Namespace,
				UID:               "orig-uid",
				DeletionTimestamp: &now,
				Finalizers:        []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		ghostCopy := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      systemPasswordRestoreSecretName(cluster.Name),
				Namespace: cluster.Namespace,
				UID:       "ghost-uid",
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		// Cached Get returns ghostCopy, while writes and APIReader go to liveClient (which has no copy yet).
		r, liveClient := newMigrationReconciler(t, cluster, orig)
		staleCache := fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(cluster, orig, ghostCopy).Build()
		createdCopy := false
		r.Client = &laggedSecretClient{
			Client:    liveClient,
			cacheRead: staleCache,
			onCreate: func(obj client.Object) {
				if obj.GetName() == ghostCopy.Name {
					createdCopy = true
				}
			},
		}
		r.APIReader = liveClient

		restored, err := r.operatorSecret(ctx, cluster, orig.Name, legacySystemPasswordSecretName(cluster.Name))
		require.NoError(t, err)
		require.NotNil(t, restored)
		assert.True(t, createdCopy, "must create a durable restore copy in etcd instead of trusting a cached ghost")
		assert.Equal(t, []byte("op-pw"), restored.Data[operatorUser])
		assert.True(t, controllerutil.ContainsFinalizer(restored, systemPasswordProtectionFinalizer))
	})

	t.Run("stale cache non-deleting cluster releases finalizer without restoring when APIReader shows cluster deleted", func(t *testing.T) {
		cluster := migrationCluster()
		now := metav1.Now()
		orig := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              getSystemPasswordSecretName(cluster.Name),
				Namespace:         cluster.Namespace,
				UID:               "orig-uid",
				DeletionTimestamp: &now,
				Finalizers:        []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		// Cached Client still has cluster (not deleting), while APIReader no longer has cluster.
		r, c := newMigrationReconciler(t, cluster, orig)
		r.APIReader = fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(orig).Build()
		rec := r.Recorder.(*events.FakeRecorder)

		_, err := r.operatorSecret(ctx, cluster, orig.Name, legacySystemPasswordSecretName(cluster.Name))
		require.ErrorIs(t, err, errClusterDeleting)

		_, exists := getSecret(t, c, orig.Name)
		assert.False(t, exists, "terminating Secret must be released and deleted instead of restored")
		_, copyExists := getSecret(t, c, systemPasswordRestoreSecretName(cluster.Name))
		assert.False(t, copyExists)
		assert.Empty(t, filterEvents(collectEvents(rec), eventReasonSystemPasswordSecretRestored))
	})

	t.Run("release skips Secret controlled by a foreign object", func(t *testing.T) {
		foreign := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:       getSystemPasswordSecretName("c"),
				Namespace:  "ns",
				Finalizers: []string{systemPasswordProtectionFinalizer},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "external-secrets.io/v1beta1",
					Kind:       "ExternalSecret",
					Name:       "foreign",
					UID:        "foreign-uid",
					Controller: new(true),
				}},
			},
		}
		r, c := newMigrationReconciler(t, foreign)

		require.NoError(t, r.releaseSystemPasswordSecret(ctx, "ns", "c"))

		stored, ok := getSecret(t, c, foreign.Name)
		require.True(t, ok)
		assert.True(t, controllerutil.ContainsFinalizer(stored, systemPasswordProtectionFinalizer))
	})

	t.Run("another finalizer holding Secret keeps reconciliation running without rotating and restores once cleared", func(t *testing.T) {
		cluster := migrationCluster()
		cluster.Spec.Exporter = &valkeyiov1alpha1.ExporterSpec{Enabled: new(false)}
		cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
			SystemUsers: &valkeyiov1alpha1.SystemUsersSpec{
				PasswordRotation: &valkeyiov1alpha1.SystemPasswordRotationSpec{
					IntervalDays: new(int32(1)),
				},
			},
		}
		now := metav1.Now()
		orig := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              getSystemPasswordSecretName(cluster.Name),
				Namespace:         cluster.Namespace,
				UID:               "orig-uid",
				DeletionTimestamp: &now,
				Finalizers:        []string{systemPasswordProtectionFinalizer, "example.com/hold"},
				Annotations:       map[string]string{annotationSystemPasswordsCurrentSince: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("op-pw"), replicationUser: []byte("re-pw")},
		})
		r, c := newMigrationReconciler(t, cluster, orig)
		rec := r.Recorder.(*events.FakeRecorder)

		// First reconcile: saves restore copy, removes our finalizer, and
		// continues serving the still-present Secret without rotating it.
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
		copySecret, ok := getSecret(t, c, systemPasswordRestoreSecretName(cluster.Name))
		require.True(t, ok)
		assert.Equal(t, []byte("op-pw"), copySecret.Data[operatorUser])

		held, ok := getSecret(t, c, orig.Name)
		require.True(t, ok)
		assert.False(t, controllerutil.ContainsFinalizer(held, systemPasswordProtectionFinalizer))
		assert.True(t, controllerutil.ContainsFinalizer(held, "example.com/hold"))
		assert.Empty(t, held.Data[systemPasswordNextKey(operatorUser)], "must not advance rotation on a terminating Secret")
		assert.Empty(t, filterEvents(collectEvents(rec), eventReasonSystemPasswordSecretRestored))

		// Enabling the exporter while the terminating Secret lacks _exporter
		// must hold reconciliation instead of letting exporter pods roll
		// without their required password key.
		cluster.Spec.Exporter = &valkeyiov1alpha1.ExporterSpec{Enabled: new(true)}
		err := r.reconcileUsersAcl(ctx, cluster)
		require.Error(t, err)
		assert.Contains(t, err.Error(), exporterUser)
		cluster.Spec.Exporter = &valkeyiov1alpha1.ExporterSpec{Enabled: new(false)}

		// Once the other finalizer clears, Kubernetes deletes the original, and
		// the next reconcile recreates it from the restore copy.
		controllerutil.RemoveFinalizer(held, "example.com/hold")
		require.NoError(t, c.Update(ctx, held))
		_, exists := getSecret(t, c, orig.Name)
		require.False(t, exists)

		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
		restored, ok := getSecret(t, c, orig.Name)
		require.True(t, ok)
		assert.True(t, restored.DeletionTimestamp.IsZero())
		assert.True(t, controllerutil.ContainsFinalizer(restored, systemPasswordProtectionFinalizer))
		assert.Equal(t, []byte("op-pw"), restored.Data[operatorUser])
		_, copyExists := getSecret(t, c, systemPasswordRestoreSecretName(cluster.Name))
		assert.False(t, copyExists)
		assert.Len(t, filterEvents(collectEvents(rec), eventReasonSystemPasswordSecretRestored), 1)
	})

	t.Run("foreign-controlled restore Secret does not block legacy migration when canonical Secret is absent", func(t *testing.T) {
		cluster := migrationCluster()
		legacy := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      legacySystemPasswordSecretName(cluster.Name),
				Namespace: cluster.Namespace,
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("legacy-op"), replicationUser: []byte("legacy-re")},
		}
		foreignRestore := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      systemPasswordRestoreSecretName(cluster.Name),
				Namespace: cluster.Namespace,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "external-secrets.io/v1beta1",
					Kind:       "ExternalSecret",
					Name:       "foreign",
					UID:        "foreign-uid",
					Controller: new(true),
				}},
			},
			Data: map[string][]byte{operatorUser: []byte("foreign-op")},
		}
		r, c := newMigrationReconciler(t, cluster, legacy, foreignRestore)

		migrated, err := r.operatorSecret(ctx, cluster, getSystemPasswordSecretName(cluster.Name), legacy.Name)
		require.NoError(t, err)
		require.NotNil(t, migrated)
		assert.Equal(t, []byte("legacy-op"), migrated.Data[operatorUser])
		assert.True(t, controllerutil.ContainsFinalizer(migrated, systemPasswordProtectionFinalizer))

		// Foreign Secret left untouched.
		stillThere, ok := getSecret(t, c, foreignRestore.Name)
		require.True(t, ok)
		assert.Equal(t, []byte("foreign-op"), stillThere.Data[operatorUser])
	})

	t.Run("restore copy is retained when live Secret data differs and deleted once they match", func(t *testing.T) {
		cluster := migrationCluster()
		olderLive := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:       getSystemPasswordSecretName(cluster.Name),
				Namespace:  cluster.Namespace,
				Finalizers: []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("older-op"), replicationUser: []byte("older-re")},
		})
		copySecret := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      systemPasswordRestoreSecretName(cluster.Name),
				Namespace: cluster.Namespace,
				UID:       "copy-uid",
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("current-op"), replicationUser: []byte("current-re")},
		})
		r, c := newMigrationReconciler(t, cluster, olderLive, copySecret)

		got, err := r.operatorSecret(ctx, cluster, olderLive.Name, legacySystemPasswordSecretName(cluster.Name))
		require.NoError(t, err)
		require.NotNil(t, got)
		_, copyExists := getSecret(t, c, copySecret.Name)
		assert.True(t, copyExists, "restore copy must be kept when live Secret has different passwords")

		// Once live Secret matches copySecret, cleanup deletes the copy.
		olderLive.Data = map[string][]byte{operatorUser: []byte("current-op"), replicationUser: []byte("current-re")}
		require.NoError(t, c.Update(ctx, olderLive))
		got, err = r.operatorSecret(ctx, cluster, olderLive.Name, legacySystemPasswordSecretName(cluster.Name))
		require.NoError(t, err)
		require.NotNil(t, got)
		_, copyExists = getSecret(t, c, copySecret.Name)
		assert.False(t, copyExists, "restore copy must be deleted once live Secret matches it")
	})

	t.Run("stale cache deleting cluster does not release protection from replacement cluster Secret", func(t *testing.T) {
		now := metav1.Now()
		deletingCached := migrationCluster()
		deletingCached.UID = "old-cluster-uid"
		deletingCached.DeletionTimestamp = &now
		deletingCached.Finalizers = []string{"test/hold"}

		replacementLive := migrationCluster()
		replacementLive.UID = "new-cluster-uid"
		replacementLive.Annotations = map[string]string{valkeyiov1alpha1.AnnotationPauseReconciliation: "true"}
		replacementSecret := operatorOwned(t, replacementLive, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:       getSystemPasswordSecretName(replacementLive.Name),
				Namespace:  replacementLive.Namespace,
				Finalizers: []string{systemPasswordProtectionFinalizer},
			},
			Type: AclSecretType,
			Data: map[string][]byte{operatorUser: []byte("new-op"), replicationUser: []byte("new-re")},
		})

		baseR, _ := newMigrationReconciler(t)
		liveClient := fake.NewClientBuilder().WithScheme(baseR.Scheme).
			WithObjects(replacementLive, replacementSecret).
			WithStatusSubresource(replacementLive).Build()
		cacheClient := fake.NewClientBuilder().WithScheme(liveClient.Scheme()).
			WithObjects(deletingCached, replacementSecret).Build()

		r := &ValkeyClusterReconciler{
			Client:    &laggedSecretClient{Client: liveClient, cacheRead: cacheClient},
			APIReader: liveClient,
			Scheme:    liveClient.Scheme(),
			Recorder:  events.NewFakeRecorder(20),
		}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(replacementLive)})
		require.NoError(t, err)

		stored, ok := getSecret(t, liveClient, replacementSecret.Name)
		require.True(t, ok)
		assert.True(t, controllerutil.ContainsFinalizer(stored, systemPasswordProtectionFinalizer),
			"replacement cluster's Secret must keep its protection finalizer")
	})
}

var _ = Describe("System passwords Secret deletion protection", func() {
	const ns = "default"

	It("restores a deleted system passwords Secret while the cluster exists and releases it on cluster deletion", func() {
		clusterName := "syspw-protect-envtest"
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

		reconciler := &ValkeyClusterReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(50),
		}
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, cluster)
			_ = reconciler.releaseSystemPasswordSecret(ctx, ns, clusterName)
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: getSystemPasswordSecretName(clusterName), Namespace: ns}})
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: systemPasswordRestoreSecretName(clusterName), Namespace: ns}})
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: getInternalSecretName(clusterName), Namespace: ns}})
		})

		Expect(reconciler.reconcileUsersAcl(ctx, cluster)).To(Succeed())

		secretKey := types.NamespacedName{Name: getSystemPasswordSecretName(clusterName), Namespace: ns}
		orig := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, orig)).To(Succeed())
		Expect(controllerutil.ContainsFinalizer(orig, systemPasswordProtectionFinalizer)).To(BeTrue())
		origUID := orig.UID
		origOp := append([]byte(nil), orig.Data[operatorUser]...)
		origRe := append([]byte(nil), orig.Data[replicationUser]...)

		By("deleting the Secret leaves it Terminating due to the finalizer")
		Expect(k8sClient.Delete(ctx, orig)).To(Succeed())
		terminating := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, terminating)).To(Succeed())
		Expect(terminating.DeletionTimestamp.IsZero()).To(BeFalse())

		By("reconciling ACLs restores the Secret with the same passwords and a new UID")
		Expect(reconciler.reconcileUsersAcl(ctx, cluster)).To(Succeed())
		restored := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, restored)).To(Succeed())
		Expect(restored.UID).NotTo(Equal(origUID))
		Expect(restored.DeletionTimestamp.IsZero()).To(BeTrue())
		Expect(controllerutil.ContainsFinalizer(restored, systemPasswordProtectionFinalizer)).To(BeTrue())
		Expect(restored.Data[operatorUser]).To(Equal(origOp))
		Expect(restored.Data[replicationUser]).To(Equal(origRe))

		copySecret := &corev1.Secret{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: systemPasswordRestoreSecretName(clusterName), Namespace: ns}, copySecret)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		By("deleting the ValkeyCluster and reconciling releases the finalizer so the Secret deletes")
		Expect(k8sClient.Delete(ctx, cluster)).To(Succeed())
		Expect(k8sClient.Delete(ctx, restored)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: clusterName, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())

		err = k8sClient.Get(ctx, secretKey, &corev1.Secret{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
})

type laggedSecretClient struct {
	client.Client
	cacheRead client.Reader
	onCreate  func(client.Object)
}

func (c *laggedSecretClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.cacheRead.Get(ctx, key, obj, opts...)
}

func (c *laggedSecretClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.onCreate != nil {
		c.onCreate(obj)
	}
	return c.Client.Create(ctx, obj, opts...)
}
