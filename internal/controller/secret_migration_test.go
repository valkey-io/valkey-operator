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
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// rotatedAtAnnotation is where system password rotation keeps its clock. The
// copy and the mirror have to carry it, with the .next and .previous keys,
// so a rotation in progress survives the rename.
const rotatedAtAnnotation = "valkey.operator/system-password-rotated-at"

func migrationCluster() *valkeyiov1alpha1.ValkeyCluster {
	return &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
	}
}

func newMigrationReconciler(t *testing.T, objs ...client.Object) (*ValkeyClusterReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(100)}, c
}

// operatorOwned marks secret the way the operator creates its Secrets: with its
// labels and the cluster as controller.
func operatorOwned(t *testing.T, cluster *valkeyiov1alpha1.ValkeyCluster, secret *corev1.Secret) *corev1.Secret {
	t.Helper()
	if secret.Labels == nil {
		secret.Labels = map[string]string{}
	}
	maps.Copy(secret.Labels, labels(cluster))
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, controllerutil.SetControllerReference(cluster, secret, scheme))
	return secret
}

// legacyPasswords is a system passwords Secret under its legacy name, in the
// middle of a rotation.
func legacyPasswords() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "internal-c-system-passwords",
			Namespace:   "ns",
			Labels:      map[string]string{"team": "data"},
			Annotations: map[string]string{rotatedAtAnnotation: "2026-11-01T00:00:00Z"},
		},
		Type: AclSecretType,
		Data: map[string][]byte{
			operatorUser:                  []byte("operator-pw"),
			replicationUser:               []byte("replication-pw"),
			exporterUser:                  []byte("exporter-pw"),
			operatorUser + ".next":        []byte("operator-next"),
			replicationUser + ".previous": []byte("replication-previous"),
		},
	}
}

func legacyACL() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "internal-c-acl",
			Namespace:   "ns",
			Annotations: map[string]string{hashAnnotationKey: "legacy-hash"},
		},
		Type: AclSecretType,
		Data: map[string][]byte{aclFilename: []byte("user default off\nuser " + aclRevisionUser + " off resetchannels -@all #legacy\n")},
	}
}

func getSecret(t *testing.T, c client.Client, name string) (*corev1.Secret, bool) {
	t.Helper()
	s := &corev1.Secret{}
	err := c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: name}, s)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	require.NoError(t, err)
	return s, true
}

func hashOf(password string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(password)))
}

// hidingClient reports the named Secrets as not found on Get, the way a cache
// does for a Secret without the managed-by label or one created moments ago.
// Writes go to the real store.
type hidingClient struct {
	client.Client
	hidden []string
}

func (c hidingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, isSecret := obj.(*corev1.Secret); isSecret && slices.Contains(c.hidden, key.Name) {
		return apierrors.NewNotFound(corev1.Resource("secrets"), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// nodeStatefulSet is the StatefulSet of ValkeyNode c-0-0 with the given pod spec.
func nodeStatefulSet(spec corev1.PodSpec) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-0", Namespace: "ns"},
		Spec:       appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: spec}},
	}
}

func TestOperatorSecretNames(t *testing.T) {
	assert.Equal(t, "valkey-c-acl", getInternalSecretName("c"))
	assert.Equal(t, "valkey-c-system-passwords", getSystemPasswordSecretName("c"))
	assert.Equal(t, "internal-c-acl", legacyInternalSecretName("c"))
	assert.Equal(t, "internal-c-system-passwords", legacySystemPasswordSecretName("c"))
}

func TestReconcileUsersAclCopiesTheLegacySecrets(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	legacy := operatorOwned(t, cluster, legacyPasswords())
	r, c := newMigrationReconciler(t, legacy, operatorOwned(t, cluster, legacyACL()))

	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	copied, ok := getSecret(t, c, "valkey-c-system-passwords")
	require.True(t, ok)
	assert.Equal(t, legacy.Data, copied.Data, "every key is copied, the rotation's .next and .previous included, and nothing is generated")
	assert.Equal(t, "2026-11-01T00:00:00Z", copied.Annotations[rotatedAtAnnotation])
	assert.Equal(t, "data", copied.Labels["team"])
	assert.Equal(t, "valkey-operator", copied.Labels["app.kubernetes.io/managed-by"], "the operator's cache only sees managed-by Secrets")
	assert.True(t, metav1.IsControlledBy(copied, cluster))
	assert.Equal(t, AclSecretType, copied.Type)

	acl, ok := getSecret(t, c, "valkey-c-acl")
	require.True(t, ok)
	assert.True(t, metav1.IsControlledBy(acl, cluster))
	assert.Contains(t, string(acl.Data[aclFilename]), "user _operator on #"+hashOf("operator-pw")+" ",
		"the aclfile keeps the password the running nodes hold")

	after, _ := getSecret(t, c, "internal-c-system-passwords")
	assert.Equal(t, legacy.Data, after.Data, "the legacy Secret is not written while the copy is made")
}

func TestReconcileUsersAclGeneratesPasswordsOnlyWithoutAnySecret(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	r, c := newMigrationReconciler(t)

	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	created, ok := getSecret(t, c, "valkey-c-system-passwords")
	require.True(t, ok)
	for _, user := range systemUsers {
		assert.Len(t, created.Data[user], passwordLength, user)
	}
	assert.True(t, metav1.IsControlledBy(created, cluster))
	_, legacyExists := getSecret(t, c, "internal-c-system-passwords")
	assert.False(t, legacyExists, "nothing is created under the legacy name")
}

// A Secret restored from a backup, or left by deleting the cluster with
// --cascade=orphan and creating it again, is not controlled by the cluster,
// and may not carry the managed-by label the cache selects on. Its passwords
// are still the ones the nodes hold.
func TestReconcileUsersAclCopiesALegacySecretItCannotSeeInTheCache(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	legacy := legacyPasswords()
	legacy.Labels = nil
	r, c := newMigrationReconciler(t, legacy)
	r.Client = labelFilteredClient{Client: c}

	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	copied, ok := getSecret(t, c, "valkey-c-system-passwords")
	require.True(t, ok)
	assert.Equal(t, legacy.Data, copied.Data)
	assert.True(t, metav1.IsControlledBy(copied, cluster))

	require.NoError(t, r.retireLegacySecrets(ctx, cluster))
	after, ok := getSecret(t, c, "internal-c-system-passwords")
	require.True(t, ok, "retiring leaves the legacy Secret alone")
	assert.Equal(t, legacy.Data, after.Data)
}

// A cluster with a user whose Secret is missing keeps running on its last
// aclfile. After an upgrade that aclfile is in the legacy Secret, and the nodes
// mount the new name once they roll, so it is copied rather than left behind.
func TestInternalAclSecretExistsCopiesTheLegacyACL(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
		Name:     "alice",
		Password: &valkeyiov1alpha1.ACLUserPassword{Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: new("missing")}},
	}}}
	legacy := operatorOwned(t, cluster, legacyACL())
	r, c := newMigrationReconciler(t, operatorOwned(t, cluster, legacyPasswords()), legacy)

	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)
	assert.True(t, r.internalAclSecretExists(ctx, cluster), "the legacy aclfile is the one to fall back to")

	copied, ok := getSecret(t, c, "valkey-c-acl")
	require.True(t, ok)
	assert.Equal(t, legacy.Data, copied.Data)
	assert.Equal(t, legacy.Annotations, copied.Annotations)
	assert.True(t, metav1.IsControlledBy(copied, cluster))
}

func TestOperatorSecretReadsACacheMissThroughTheAPIReader(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	current := operatorOwned(t, cluster, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-system-passwords", Namespace: "ns"},
		Data:       map[string][]byte{operatorUser: []byte("current-pw")},
	})
	r, c := newMigrationReconciler(t, current, operatorOwned(t, cluster, legacyPasswords()))
	r.Client = hidingClient{Client: c, hidden: []string{"valkey-c-system-passwords"}}

	got, err := r.operatorSecret(ctx, cluster, "valkey-c-system-passwords", "internal-c-system-passwords")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "current-pw", string(got.Data[operatorUser]), "a Secret the cache has not seen yet is not copied over again")
}

func TestOperatorSecretRefusesASecretTheClusterDoesNotControl(t *testing.T) {
	ctx := context.Background()
	stranger := func() *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-system-passwords", Namespace: "ns"},
			Data:       map[string][]byte{operatorUser: []byte("someone-elses-pw"), replicationUser: []byte("x")},
		}
	}

	t.Run("while the cluster still controls the legacy Secret", func(t *testing.T) {
		cluster := migrationCluster()
		legacy := operatorOwned(t, cluster, legacyPasswords())
		r, c := newMigrationReconciler(t, stranger(), legacy)

		err := r.reconcileUsersAcl(ctx, cluster)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "valkey-c-system-passwords exists but this cluster does not control it")
		assert.Contains(t, err.Error(), "internal-c-system-passwords")
		theirs, _ := getSecret(t, c, "valkey-c-system-passwords")
		assert.Equal(t, stranger().Data, theirs.Data, "the Secret is not written")
		assert.Empty(t, theirs.OwnerReferences, "or adopted")
		_, aclExists := getSecret(t, c, "valkey-c-acl")
		assert.False(t, aclExists, "no aclfile is built from its passwords")
	})

	t.Run("even when the legacy Secret it controls has lost the managed-by label", func(t *testing.T) {
		cluster := migrationCluster()
		legacy := operatorOwned(t, cluster, legacyPasswords())
		delete(legacy.Labels, "app.kubernetes.io/managed-by")
		r, c := newMigrationReconciler(t, stranger(), legacy)
		r.Client = labelFilteredClient{Client: c}

		err := r.reconcileUsersAcl(ctx, cluster)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "valkey-c-system-passwords exists but this cluster does not control it")
	})

	t.Run("but uses it when the legacy Secret is not the cluster's either", func(t *testing.T) {
		cluster := migrationCluster()
		r, c := newMigrationReconciler(t, stranger(), legacyPasswords())

		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
		acl, ok := getSecret(t, c, "valkey-c-acl")
		require.True(t, ok)
		assert.Contains(t, string(acl.Data[aclFilename]), "user _operator on #"+hashOf("someone-elses-pw")+" ")
		adopted, _ := getSecret(t, c, "valkey-c-system-passwords")
		assert.True(t, metav1.IsControlledBy(adopted, cluster), "and adopts it")
	})
}

// A Secret restored without its labels and owner, the way a backup tool or
// kubectl create brings it back, keeps its passwords and is the cluster's
// again, so the cache sees it and garbage collection removes it with the
// cluster.
func TestOperatorSecretAdoptsAnUnlabelledSecret(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	restored := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-system-passwords", Namespace: "ns"},
		Data:       map[string][]byte{operatorUser: []byte("restored-pw")},
	}
	r, c := newMigrationReconciler(t, restored)
	r.Client = hidingClient{Client: c, hidden: []string{"valkey-c-system-passwords"}}

	got, err := r.operatorSecret(ctx, cluster, "valkey-c-system-passwords", "internal-c-system-passwords")
	require.NoError(t, err)
	assert.Equal(t, "restored-pw", string(got.Data[operatorUser]))
	stored, _ := getSecret(t, c, "valkey-c-system-passwords")
	assert.Equal(t, "valkey-operator", stored.Labels["app.kubernetes.io/managed-by"])
	assert.True(t, metav1.IsControlledBy(stored, cluster))
	assert.Equal(t, map[string][]byte{operatorUser: []byte("restored-pw")}, stored.Data)
}

func TestOperatorSecretRestoresTheLabelsOfAControlledSecret(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	secret := operatorOwned(t, cluster, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-acl", Namespace: "ns"},
		Data:       map[string][]byte{aclFilename: []byte("user default off\n")},
	})
	delete(secret.Labels, "app.kubernetes.io/managed-by")
	r, c := newMigrationReconciler(t, secret)
	r.Client = labelFilteredClient{Client: c}

	_, err := r.operatorSecret(ctx, cluster, "valkey-c-acl", "internal-c-acl")
	require.NoError(t, err)
	stored, _ := getSecret(t, c, "valkey-c-acl")
	assert.Equal(t, "valkey-operator", stored.Labels["app.kubernetes.io/managed-by"])
}

// A steady Secret is not written: an Update on every reconcile would change
// its resourceVersion and requeue the cluster forever.
func TestOperatorSecretLeavesAnAdoptedSecretAlone(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	secret := operatorOwned(t, cluster, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-acl", Namespace: "ns"},
	})
	r, c := newMigrationReconciler(t, secret)
	before, _ := getSecret(t, c, "valkey-c-acl")

	_, err := r.operatorSecret(ctx, cluster, "valkey-c-acl", "internal-c-acl")
	require.NoError(t, err)
	after, _ := getSecret(t, c, "valkey-c-acl")
	assert.Equal(t, before.ResourceVersion, after.ResourceVersion)
}

// A Secret another controller owns, External Secrets Operator say, would be
// overwritten by it, so the operator neither adopts nor uses it.
func TestOperatorSecretRefusesASecretAnotherControllerOwns(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	isController := true
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "valkey-c-system-passwords", Namespace: "ns",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "external-secrets.io/v1beta1", Kind: "ExternalSecret", Name: "es", UID: "u", Controller: &isController,
			}},
		},
		Data: map[string][]byte{operatorUser: []byte("theirs")},
	}
	r, c := newMigrationReconciler(t, foreign)

	_, err := r.operatorSecret(ctx, cluster, "valkey-c-system-passwords", "internal-c-system-passwords")
	require.ErrorIs(t, err, errOperatorSecretForeignController)
	assert.Contains(t, err.Error(), "ExternalSecret es")
	stored, _ := getSecret(t, c, "valkey-c-system-passwords")
	assert.Empty(t, stored.Labels)
	assert.Equal(t, foreign.OwnerReferences, stored.OwnerReferences)
}

func TestRetireLegacySecrets(t *testing.T) {
	ctx := context.Background()
	secretEnv := func(name string) []corev1.EnvVar {
		return []corev1.EnvVar{{Name: "PRIMARY_AUTH", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: replicationUser,
		}}}}
	}
	aclVolume := []corev1.Volume{{Name: "users-acl", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "internal-c-acl"}}}}
	projectedACL := []corev1.Volume{{Name: "users-acl", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		Sources: []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "internal-c-acl"}}}},
	}}}}
	node := func(workloadType valkeyiov1alpha1.WorkloadType, aclSecret string) *valkeyiov1alpha1.ValkeyNode {
		return &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "c-0-0", Namespace: "ns", Labels: map[string]string{LabelCluster: "c"}},
			Spec:       valkeyiov1alpha1.ValkeyNodeSpec{WorkloadType: workloadType, UsersACLSecretName: aclSecret},
		}
	}
	rolled := node(valkeyiov1alpha1.WorkloadTypeStatefulSet, "valkey-c-acl")
	pod := func(clusterName string, phase corev1.PodPhase, spec corev1.PodSpec) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p-" + clusterName, Namespace: "ns", Labels: map[string]string{LabelCluster: clusterName}},
			Spec:       spec,
			Status:     corev1.PodStatus{Phase: phase},
		}
	}

	for desc, tc := range map[string]struct {
		objs []client.Object
		// kept lists the legacy Secrets that must stay, equal to their replacement.
		kept []string
	}{
		"nothing reads them": {objs: []client.Object{rolled}},
		"a node spec still names the legacy ACL Secret": {
			objs: []client.Object{node(valkeyiov1alpha1.WorkloadTypeStatefulSet, "internal-c-acl")},
			kept: []string{"internal-c-acl"},
		},
		"a sidecar the node spec declares reads the passwords while its workload and pod are gone": {
			objs: []client.Object{func() client.Object {
				n := node(valkeyiov1alpha1.WorkloadTypeStatefulSet, "valkey-c-acl")
				n.Spec.Containers = []corev1.Container{{Name: "sidecar", Env: secretEnv("internal-c-system-passwords")}}
				return n
			}()},
			kept: []string{"internal-c-system-passwords"},
		},
		"a StatefulSet template reads the passwords through env": {
			objs: []client.Object{rolled, nodeStatefulSet(corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Env: secretEnv("internal-c-system-passwords")}}})},
			kept: []string{"internal-c-system-passwords"},
		},
		"an init container in the template reads the passwords": {
			objs: []client.Object{rolled, nodeStatefulSet(corev1.PodSpec{InitContainers: []corev1.Container{{Name: "server-init", Env: secretEnv("internal-c-system-passwords")}}})},
			kept: []string{"internal-c-system-passwords"},
		},
		"a Deployment template mounts the ACL Secret": {
			objs: []client.Object{
				node(valkeyiov1alpha1.WorkloadTypeDeployment, "valkey-c-acl"),
				&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-0", Namespace: "ns"}, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: aclVolume}}}},
			},
			kept: []string{"internal-c-acl"},
		},
		"a running pod reads the passwords through envFrom": {
			objs: []client.Object{rolled, pod("c", corev1.PodRunning, corev1.PodSpec{Containers: []corev1.Container{{Name: "sidecar", EnvFrom: []corev1.EnvFromSource{
				{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "internal-c-system-passwords"}}},
			}}}})},
			kept: []string{"internal-c-system-passwords"},
		},
		"a pending pod mounts the ACL Secret through a projected volume": {
			objs: []client.Object{rolled, pod("c", corev1.PodPending, corev1.PodSpec{Volumes: projectedACL})},
			kept: []string{"internal-c-acl"},
		},
		"only a finished pod reads them": {
			objs: []client.Object{rolled, pod("c", corev1.PodSucceeded, corev1.PodSpec{Volumes: aclVolume, Containers: []corev1.Container{{Name: "server", Env: secretEnv("internal-c-system-passwords")}}})},
		},
		"only another cluster's pod reads them": {
			objs: []client.Object{rolled, pod("d", corev1.PodRunning, corev1.PodSpec{Volumes: aclVolume, Containers: []corev1.Container{{Name: "server", Env: secretEnv("internal-c-system-passwords")}}})},
		},
	} {
		t.Run(desc, func(t *testing.T) {
			cluster := migrationCluster()
			current := map[string]*corev1.Secret{
				"internal-c-system-passwords": operatorOwned(t, cluster, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-system-passwords", Namespace: "ns", Annotations: map[string]string{rotatedAtAnnotation: "2026-11-02T00:00:00Z"}},
					Data:       map[string][]byte{operatorUser: []byte("operator-next"), replicationUser: []byte("replication-pw")},
				}),
				"internal-c-acl": operatorOwned(t, cluster, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-acl", Namespace: "ns", Annotations: map[string]string{hashAnnotationKey: "current-hash"}},
					Data:       map[string][]byte{aclFilename: []byte("current aclfile")},
				}),
			}
			objs := append([]client.Object{
				current["internal-c-system-passwords"], current["internal-c-acl"],
				operatorOwned(t, cluster, legacyPasswords()), operatorOwned(t, cluster, legacyACL()),
			}, tc.objs...)
			r, c := newMigrationReconciler(t, objs...)

			require.NoError(t, r.retireLegacySecrets(ctx, cluster))

			for legacyName, replacement := range current {
				old, exists := getSecret(t, c, legacyName)
				if !slices.Contains(tc.kept, legacyName) {
					assert.False(t, exists, "%s is deleted once nothing reads it", legacyName)
					continue
				}
				require.True(t, exists, "%s is kept while something reads it", legacyName)
				assert.Equal(t, replacement.Data, old.Data, "%s carries every key of %s, and no other", legacyName, replacement.Name)
				assert.Equal(t, replacement.Annotations, old.Annotations, "%s carries the annotations of %s", legacyName, replacement.Name)
				assert.True(t, metav1.IsControlledBy(old, cluster))
			}
		})
	}

	t.Run("keeps a legacy Secret whose replacement does not exist", func(t *testing.T) {
		cluster := migrationCluster()
		r, c := newMigrationReconciler(t, rolled, operatorOwned(t, cluster, legacyPasswords()))

		require.NoError(t, r.retireLegacySecrets(ctx, cluster))
		_, exists := getSecret(t, c, "internal-c-system-passwords")
		assert.True(t, exists, "it may be the only copy of the passwords the nodes hold")
	})

	t.Run("leaves a legacy Secret the cluster does not control", func(t *testing.T) {
		cluster := migrationCluster()
		theirs := legacyPasswords()
		current := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-system-passwords", Namespace: "ns"},
			Data:       map[string][]byte{operatorUser: []byte("changed")},
		})
		inUse := nodeStatefulSet(corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Env: secretEnv("internal-c-system-passwords")}}})
		for _, objs := range [][]client.Object{{rolled}, {rolled, inUse}} {
			r, c := newMigrationReconciler(t, append(objs, theirs.DeepCopy(), current.DeepCopy())...)
			require.NoError(t, r.retireLegacySecrets(ctx, cluster))
			after, exists := getSecret(t, c, "internal-c-system-passwords")
			require.True(t, exists, "not deleted")
			assert.Equal(t, theirs.Data, after.Data, "and not written")
		}
	})
}

// Every step of the migration is a separate reconcile, so an operator restart
// can fall between any two of them. Each pass reads the state afresh: here a
// new reconciler on the same store stands for each restart.
func TestSecretMigrationSurvivesARestartAtEveryStep(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	unrolled := nodeStatefulSet(corev1.PodSpec{
		Containers: []corev1.Container{{Name: "server", Env: []corev1.EnvVar{{Name: "PRIMARY_AUTH", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "internal-c-system-passwords"}, Key: replicationUser,
		}}}}}},
		Volumes: []corev1.Volume{{Name: "users-acl", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "internal-c-acl"}}}},
	})
	node := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "c-0-0", Namespace: "ns", Labels: map[string]string{LabelCluster: "c"}},
		Spec:       valkeyiov1alpha1.ValkeyNodeSpec{UsersACLSecretName: "internal-c-acl"},
	}
	_, store := newMigrationReconciler(t, node, unrolled, operatorOwned(t, cluster, legacyPasswords()), operatorOwned(t, cluster, legacyACL()))
	pass := func() {
		t.Helper()
		r := &ValkeyClusterReconciler{Client: store, APIReader: store, Scheme: store.Scheme(), Recorder: events.NewFakeRecorder(100)}
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
		require.NoError(t, r.retireLegacySecrets(ctx, cluster))
	}
	versions := func(names ...string) []string {
		out := make([]string, 0, len(names))
		for _, name := range names {
			s, ok := getSecret(t, store, name)
			require.True(t, ok, name)
			out = append(out, s.ResourceVersion)
		}
		return out
	}
	assertMirrored := func() {
		t.Helper()
		for _, s := range renamedSecrets("c") {
			current, _ := getSecret(t, store, s.name)
			old, ok := getSecret(t, store, s.legacyName)
			require.True(t, ok, s.legacyName)
			assert.Equal(t, current.Data, old.Data, s.legacyName)
			assert.Equal(t, current.Annotations, old.Annotations, s.legacyName)
		}
	}

	pass()
	assertMirrored()
	copiedPassword, _ := getSecret(t, store, "valkey-c-system-passwords")
	assert.Equal(t, "operator-pw", string(copiedPassword.Data[operatorUser]))

	names := []string{"valkey-c-system-passwords", "valkey-c-acl", "internal-c-system-passwords", "internal-c-acl"}
	settled := versions(names...)
	pass()
	assert.Equal(t, settled, versions(names...), "a restart after the copy writes nothing")

	// A writer updates the new Secret, and the operator restarts before the
	// legacy one is updated to match.
	current, _ := getSecret(t, store, "valkey-c-system-passwords")
	current.Data[operatorUser+".next"] = []byte("operator-next-2")
	delete(current.Data, replicationUser+".previous")
	current.Annotations[rotatedAtAnnotation] = "2026-11-03T00:00:00Z"
	require.NoError(t, store.Update(ctx, current))
	pass()
	assertMirrored()

	// The node rolls: first its spec moves to the new names, then its template.
	require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(node), node))
	node.Spec.UsersACLSecretName = "valkey-c-acl"
	require.NoError(t, store.Update(ctx, node))
	pass()
	_, aclKept := getSecret(t, store, "internal-c-acl")
	assert.True(t, aclKept, "the template still mounts it")
	sts := &appsv1.StatefulSet{}
	require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(unrolled), sts))
	sts.Spec.Template.Spec.Containers[0].Env[0].ValueFrom.SecretKeyRef.Name = "valkey-c-system-passwords"
	sts.Spec.Template.Spec.Volumes[0].Secret.SecretName = "valkey-c-acl"
	require.NoError(t, store.Update(ctx, sts))

	pass()
	for _, s := range renamedSecrets("c") {
		_, exists := getSecret(t, store, s.legacyName)
		assert.False(t, exists, s.legacyName)
		_, exists = getSecret(t, store, s.name)
		assert.True(t, exists, s.name)
	}
	final := versions("valkey-c-system-passwords", "valkey-c-acl")
	pass()
	assert.Equal(t, final, versions("valkey-c-system-passwords", "valkey-c-acl"), "nothing is left to do")
}

func TestFetchSystemUserPasswordFallsBackToTheLegacySecret(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	legacy := operatorOwned(t, cluster, legacyPasswords())

	_, c := newMigrationReconciler(t, legacy)
	password, err := fetchSystemUserPassword(ctx, operatorUser, c, "c", "ns")
	require.NoError(t, err)
	assert.Equal(t, "operator-pw", password, "an upgraded cluster is dialled before its Secret is copied")

	_, c = newMigrationReconciler(t, legacy.DeepCopy(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-system-passwords", Namespace: "ns"},
		Data:       map[string][]byte{operatorUser: []byte("current-pw")},
	})
	password, err = fetchSystemUserPassword(ctx, operatorUser, c, "c", "ns")
	require.NoError(t, err)
	assert.Equal(t, "current-pw", password, "the new Secret wins once it exists")

	_, c = newMigrationReconciler(t)
	_, err = fetchSystemUserPassword(ctx, operatorUser, c, "c", "ns")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "valkey-c-system-passwords", "the error names the Secret the operator expects")
}

// A cluster deleted and created again under the same name finds the old
// Secret until garbage collection removes it. The new cluster takes it over,
// so the passwords its servers may already run with are not deleted.
func TestOperatorSecretTakesOverTheSecretOfAnEarlierClusterWithTheSameName(t *testing.T) {
	ctx := context.Background()
	earlier := migrationCluster()
	earlier.UID = "earlier-uid"
	secret := operatorOwned(t, earlier, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-system-passwords", Namespace: "ns"},
		Data:       map[string][]byte{operatorUser: []byte("earlier-pw")},
	})
	r, c := newMigrationReconciler(t, secret)

	got, err := r.operatorSecret(ctx, migrationCluster(), "valkey-c-system-passwords", "internal-c-system-passwords")
	require.NoError(t, err)
	assert.Equal(t, "earlier-pw", string(got.Data[operatorUser]))
	stored, _ := getSecret(t, c, "valkey-c-system-passwords")
	assert.True(t, metav1.IsControlledBy(stored, migrationCluster()))
	assert.Len(t, stored.OwnerReferences, 1, "the earlier cluster's reference is replaced")
	assert.Equal(t, map[string][]byte{operatorUser: []byte("earlier-pw")}, stored.Data)
}

// Only a ValkeyCluster of this API group counts as an earlier cluster.
func TestOperatorSecretRefusesASameNamedOwnerOfAnotherGroup(t *testing.T) {
	ctx := context.Background()
	isController := true
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "valkey-c-system-passwords", Namespace: "ns",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "example.com/v1", Kind: "ValkeyCluster", Name: "c", UID: "other", Controller: &isController,
		}},
	}}
	r, _ := newMigrationReconciler(t, secret)

	_, err := r.operatorSecret(ctx, migrationCluster(), "valkey-c-system-passwords", "internal-c-system-passwords")
	require.ErrorIs(t, err, errOperatorSecretForeignController)
}

func TestAdoptOperatorSecretLogsAdoptionOnlyWhenControllerRefChanges(t *testing.T) {
	newLogCtx := func(level zapcore.Level) (context.Context, *bytes.Buffer) {
		var buf bytes.Buffer
		logger := zap.New(zap.WriteTo(&buf), zap.Level(level))
		return logf.IntoContext(context.Background(), logger), &buf
	}

	t.Run("sets missing controller reference at info level", func(t *testing.T) {
		cluster := migrationCluster()
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-acl", Namespace: "ns"},
		}
		r, _ := newMigrationReconciler(t, secret)
		ctx, buf := newLogCtx(zapcore.InfoLevel)

		require.NoError(t, r.adoptOperatorSecret(ctx, cluster, secret))
		assert.Contains(t, buf.String(), "adopted the Secret")
	})

	t.Run("replaces earlier cluster controller reference at info level", func(t *testing.T) {
		earlier := migrationCluster()
		earlier.UID = "earlier-uid"
		secret := operatorOwned(t, earlier, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-system-passwords", Namespace: "ns"},
		})
		r, _ := newMigrationReconciler(t, secret)
		ctx, buf := newLogCtx(zapcore.InfoLevel)

		require.NoError(t, r.adoptOperatorSecret(ctx, migrationCluster(), secret))
		assert.Contains(t, buf.String(), "adopted the Secret")
	})

	t.Run("relabelling an already-controlled Secret logs only at debug level", func(t *testing.T) {
		cluster := migrationCluster()
		secret := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-acl", Namespace: "ns"},
		})
		r, c := newMigrationReconciler(t, secret)
		cluster.Labels = map[string]string{"helm.sh/chart": "valkey-resources-0.8.0"}

		infoCtx, infoBuf := newLogCtx(zapcore.InfoLevel)
		require.NoError(t, r.adoptOperatorSecret(infoCtx, cluster, secret))
		assert.Empty(t, infoBuf.String(), "label-only update must not log at info level")
		stored, _ := getSecret(t, c, "valkey-c-acl")
		assert.Equal(t, "valkey-resources-0.8.0", stored.Labels["helm.sh/chart"])

		// Relabel again with debug logging enabled to confirm the debug log.
		cluster.Labels["helm.sh/chart"] = "valkey-resources-0.9.0"
		debugCtx, debugBuf := newLogCtx(zapcore.DebugLevel)
		require.NoError(t, r.adoptOperatorSecret(debugCtx, cluster, stored))
		assert.NotContains(t, debugBuf.String(), "adopted the Secret")
		assert.Contains(t, debugBuf.String(), "updated operator Secret metadata")
	})

	t.Run("adding the protection finalizer to an already-controlled Secret logs only at debug level", func(t *testing.T) {
		cluster := migrationCluster()
		secret := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-system-passwords", Namespace: "ns"},
		})
		secret.Finalizers = nil
		r, c := newMigrationReconciler(t, secret)

		infoCtx, infoBuf := newLogCtx(zapcore.InfoLevel)
		require.NoError(t, r.adoptOperatorSecret(infoCtx, cluster, secret))
		assert.Empty(t, infoBuf.String(), "finalizer-only update must not log at info level")
		stored, _ := getSecret(t, c, "valkey-c-system-passwords")
		assert.True(t, controllerutil.ContainsFinalizer(stored, systemPasswordProtectionFinalizer))

		// Verify debug output when adding the finalizer.
		stored.Finalizers = nil
		require.NoError(t, c.Update(context.Background(), stored))
		debugCtx, debugBuf := newLogCtx(zapcore.DebugLevel)
		require.NoError(t, r.adoptOperatorSecret(debugCtx, cluster, stored))
		assert.NotContains(t, debugBuf.String(), "adopted the Secret")
		assert.Contains(t, debugBuf.String(), "updated operator Secret metadata")
	})
}

func TestAdoptOperatorSecretUsesMergePatchAndGuardsArrayChanges(t *testing.T) {
	ctx := context.Background()
	newScheme := func(t *testing.T) *runtime.Scheme {
		t.Helper()
		scheme := runtime.NewScheme()
		require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
		require.NoError(t, corev1.AddToScheme(scheme))
		return scheme
	}

	t.Run("label-only update uses lock-free merge patch without clobbering concurrent writes", func(t *testing.T) {
		cluster := migrationCluster()
		secret := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-acl", Namespace: "ns"},
			Data:       map[string][]byte{aclFilename: []byte("initial")},
		})
		scheme := newScheme(t)

		var patchTypes []types.PatchType
		var patchData [][]byte
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					return fmt.Errorf("unexpected Update on Secret %s; expected merge Patch", obj.GetName())
				}
				return cl.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					patchTypes = append(patchTypes, patch.Type())
					data, err := patch.Data(obj)
					require.NoError(t, err)
					patchData = append(patchData, data)
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}).Build()

		// Read a snapshot before a concurrent write modifies Data and Annotations.
		stale := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(secret), stale))

		// Simulate a concurrent write that bumps ResourceVersion and updates Annotations + Data.
		concurrent := stale.DeepCopy()
		concurrentBase := stale.DeepCopy()
		concurrent.Annotations = map[string]string{"concurrent": "yes"}
		concurrent.Data = map[string][]byte{aclFilename: []byte("concurrent-update")}
		require.NoError(t, c.Patch(ctx, concurrent, client.MergeFrom(concurrentBase)))
		patchTypes = nil
		patchData = nil

		r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(16)}
		cluster.Labels = map[string]string{"helm.sh/chart": "valkey-resources-0.8.0"}

		require.NoError(t, r.adoptOperatorSecret(ctx, cluster, stale))
		assert.Equal(t, []types.PatchType{types.MergePatchType}, patchTypes)
		require.Len(t, patchData, 1)
		assert.NotContains(t, string(patchData[0]), "resourceVersion", "label-only merge patch must not require optimistic lock")

		stored, ok := getSecret(t, c, "valkey-c-acl")
		require.True(t, ok)
		assert.Equal(t, "valkey-resources-0.8.0", stored.Labels["helm.sh/chart"])
		assert.Equal(t, "yes", stored.Annotations["concurrent"], "merge patch must not clobber concurrent annotation writes")
		assert.Equal(t, []byte("concurrent-update"), stored.Data[aclFilename], "merge patch must not clobber concurrent data writes")
	})

	t.Run("finalizer change uses optimistic lock so concurrent finalizers are not dropped", func(t *testing.T) {
		cluster := migrationCluster()
		secret := operatorOwned(t, cluster, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-system-passwords", Namespace: "ns"},
		})
		secret.Finalizers = nil
		scheme := newScheme(t)

		var patchData [][]byte
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					data, err := patch.Data(obj)
					require.NoError(t, err)
					patchData = append(patchData, data)
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}).Build()

		stale := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(secret), stale))

		// Another controller concurrently adds its own finalizer.
		concurrent := stale.DeepCopy()
		concurrentBase := stale.DeepCopy()
		controllerutil.AddFinalizer(concurrent, "example.com/external-safeguard")
		require.NoError(t, c.Patch(ctx, concurrent, client.MergeFrom(concurrentBase)))
		patchData = nil

		r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(16)}
		err := r.adoptOperatorSecret(ctx, cluster, stale)
		require.Error(t, err)
		assert.True(t, apierrors.IsConflict(err), "expected optimistic-lock conflict, got: %v", err)
		require.Len(t, patchData, 1)
		assert.Contains(t, string(patchData[0]), "resourceVersion")

		stored, ok := getSecret(t, c, "valkey-c-system-passwords")
		require.True(t, ok)
		assert.True(t, controllerutil.ContainsFinalizer(stored, "example.com/external-safeguard"), "concurrent finalizer must remain intact")
	})

	t.Run("controller-reference adoption uses optimistic lock so concurrent owners are not overwritten", func(t *testing.T) {
		cluster := migrationCluster()
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-acl", Namespace: "ns"},
		}
		scheme := newScheme(t)

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
		stale := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(secret), stale))

		// Another controller concurrently claims ownership.
		concurrent := stale.DeepCopy()
		concurrentBase := stale.DeepCopy()
		isController := true
		concurrent.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "example.com/v1", Kind: "Other", Name: "other", UID: "other-uid", Controller: &isController,
		}}
		require.NoError(t, c.Patch(ctx, concurrent, client.MergeFrom(concurrentBase)))

		r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(16)}
		err := r.adoptOperatorSecret(ctx, cluster, stale)
		require.Error(t, err)
		assert.True(t, apierrors.IsConflict(err), "expected optimistic-lock conflict, got: %v", err)

		stored, ok := getSecret(t, c, "valkey-c-acl")
		require.True(t, ok)
		owner := metav1.GetControllerOf(stored)
		require.NotNil(t, owner)
		assert.Equal(t, types.UID("other-uid"), owner.UID, "concurrent foreign controller must not be overwritten")
	})
}
