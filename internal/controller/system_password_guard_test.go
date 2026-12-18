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
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// systemPasswordFixture builds a cluster and, when withSecret is set, its
// system passwords Secret holding all three system user keys.
func systemPasswordFixture(withSecret bool) (*valkeyiov1alpha1.ValkeyCluster, *corev1.Secret, []client.Object) {
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "h1", Namespace: "ns"},
	}
	cluster.Spec.Shards = 3
	var secret *corev1.Secret
	objs := []client.Object{cluster}
	if withSecret {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: getSystemPasswordSecretName(cluster.Name), Namespace: cluster.Namespace},
			Data: map[string][]byte{
				operatorUser:    []byte("op-old"),
				exporterUser:    []byte("ex-old"),
				replicationUser: []byte("re-old"),
			},
		}
		objs = append(objs, secret)
	}
	return cluster, secret, objs
}

// systemPasswordPod builds a pod of clusterName with a server and an exporter
// container. The containers named in running are Running; the others wait,
// the way they do when their Secret is missing.
func systemPasswordPod(clusterName, name string, running ...string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "ns",
			Labels:    map[string]string{LabelCluster: clusterName},
		},
	}
	for _, container := range []string{serverContainerName, metricsExporterContainerName} {
		status := corev1.ContainerStatus{Name: container}
		if slices.Contains(running, container) {
			status.State.Running = &corev1.ContainerStateRunning{}
		} else {
			status.State.Waiting = &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError"}
		}
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, status)
	}
	return pod
}

// loseExporterKey enables the exporter and drops _exporter from the Secret.
func loseExporterKey(cluster *valkeyiov1alpha1.ValkeyCluster, secret *corev1.Secret) {
	delete(secret.Data, exporterUser)
	enabled := true
	cluster.Spec.Exporter = &valkeyiov1alpha1.ExporterSpec{Enabled: &enabled}
}

func storedSystemPasswords(t *testing.T, c client.Client) (*corev1.Secret, bool) {
	t.Helper()
	return getSecret(t, c, getSystemPasswordSecretName("h1"))
}

func requireWarningEvent(t *testing.T, r *ValkeyClusterReconciler, reason string, contains ...string) {
	t.Helper()
	got := drainEvents(r.Recorder.(*events.FakeRecorder))
	require.Len(t, got, 1)
	require.Contains(t, got[0], "Warning "+reason)
	for _, s := range contains {
		require.Contains(t, got[0], s)
	}
}

// A running server holds an ACL built from the old passwords. New ones would
// lock the operator out of it, so the Secret is not recreated.
func TestUpsertRefusesRegenerationWhileAServerRuns(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(false)
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, c := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "valkey-h1-system-passwords does not exist")
	require.Contains(t, err.Error(), "restore the Secret")

	_, exists := storedSystemPasswords(t, c)
	require.False(t, exists, "a regenerated Secret would replace the only copy of the passwords the servers accept")
	requireWarningEvent(t, r, valkeyiov1alpha1.ReasonSystemPasswordSecretMissing, "valkey-h1-system-passwords", "restore the Secret")
}

func TestUpsertRegeneratesOnFreshCluster(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(false)
	r, c := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
	stored, exists := storedSystemPasswords(t, c)
	require.True(t, exists)
	require.NotEmpty(t, stored.Data[operatorUser])
	require.NotEmpty(t, stored.Data[replicationUser])
}

// ValkeyNodes and pods exist, but no server has started: a hibernated or
// restored cluster. Every server that starts later loads the new aclfile.
func TestUpsertRegeneratesWhenNoServerRuns(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(false)
	node := &valkeyiov1alpha1.ValkeyNode{ObjectMeta: metav1.ObjectMeta{
		Name: "h1-0-0", Namespace: "ns", Labels: map[string]string{LabelCluster: "h1"},
	}}
	objs = append(objs, node, systemPasswordPod("h1", "valkey-h1-0-0-0"))
	r, c := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
	stored, exists := storedSystemPasswords(t, c)
	require.True(t, exists)
	require.NotEmpty(t, stored.Data[operatorUser])
}

func TestUpsertRefusesWhileATerminatingPodRunsAServer(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(false)
	pod := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	pod.Finalizers = []string{"test"}
	pod.DeletionTimestamp = &metav1.Time{}
	objs = append(objs, pod)
	r, _ := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
}

// _operator.next is not the password the servers authenticate the operator
// with yet, so a lost _operator is refused mid-rotation too.
func TestUpsertRefusesMidRotationWhileAServerRuns(t *testing.T) {
	cluster, secret, objs := systemPasswordFixture(true)
	secret.Data = map[string][]byte{
		systemPasswordNextKey(operatorUser): []byte("op-next"),
		replicationUser:                     []byte("re-old"),
	}
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, c := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "missing _operator ")
	require.NotContains(t, err.Error(), "_replication")
	stored, _ := storedSystemPasswords(t, c)
	require.Equal(t, map[string][]byte{
		systemPasswordNextKey(operatorUser): []byte("op-next"),
		replicationUser:                     []byte("re-old"),
	}, stored.Data)
}

// Enabling the exporter generates _exporter before the pods roll onto the
// sidecar, so the key is generated while only the servers run.
func TestUpsertRegeneratesExporterKeyWhileNoExporterRuns(t *testing.T) {
	cluster, secret, objs := systemPasswordFixture(true)
	loseExporterKey(cluster, secret)
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, c := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
	stored, _ := storedSystemPasswords(t, c)
	require.Equal(t, "op-old", string(stored.Data[operatorUser]))
	require.Equal(t, "re-old", string(stored.Data[replicationUser]))
	require.NotEmpty(t, stored.Data[exporterUser])
	require.Empty(t, r.Recorder.(*events.FakeRecorder).Events, "enabling the exporter is not a lost password")
}

// A lost _exporter cannot be read back from a running exporter, so a new one
// is generated, with a warning: the running exporters keep the old password
// until their pods restart. Refusing would hold the whole cluster for a
// metrics credential.
func TestUpsertRegeneratesExporterKeyWhileTheExporterRuns(t *testing.T) {
	cluster, secret, objs := systemPasswordFixture(true)
	loseExporterKey(cluster, secret)
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName, metricsExporterContainerName))
	r, c := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
	stored, _ := storedSystemPasswords(t, c)
	require.Equal(t, "op-old", string(stored.Data[operatorUser]))
	require.Equal(t, "re-old", string(stored.Data[replicationUser]))
	require.NotEmpty(t, stored.Data[exporterUser])
	requireWarningEvent(t, r, "ExporterPasswordRegenerated", "redis_up 0")
}

func TestUpsertRegeneratesExporterKeyWhenThePodListFails(t *testing.T) {
	cluster, secret, objs := systemPasswordFixture(true)
	loseExporterKey(cluster, secret)
	r, c := newMigrationReconciler(t, objs...)
	r.APIReader = listErrorReader{Reader: c}

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
	stored, _ := storedSystemPasswords(t, c)
	require.NotEmpty(t, stored.Data[exporterUser])
}

// The pods are matched on the exact cluster label, so h10's servers do not
// hold h1's passwords.
func TestUpsertIgnoresPodsOfAnotherCluster(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(false)
	objs = append(objs, systemPasswordPod("h10", "valkey-h10-0-0-0", serverContainerName))
	r, c := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
	_, exists := storedSystemPasswords(t, c)
	require.True(t, exists)
}

// listErrorReader fails every List.
type listErrorReader struct {
	client.Reader
}

func (listErrorReader) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return fmt.Errorf("api unavailable")
}

// An operator that cannot see the pods cannot rule out a running server, so
// it refuses, without claiming the servers run or that a Secret existed.
func TestUpsertRefusesWhenThePodListFails(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(false)
	r, c := newMigrationReconciler(t, objs...)
	r.APIReader = listErrorReader{Reader: c}

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "pod state could not be checked")
	require.NotContains(t, err.Error(), "restore the Secret")
	requireWarningEvent(t, r, valkeyiov1alpha1.ReasonSystemPasswordSecretMissing, "pod state could not be checked")
}

func TestCreateSystemUsersAclRefusesWhileAServerRuns(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(false)
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, _ := newMigrationReconciler(t, objs...)

	_, _, err := r.createSystemUsersAcl(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
}

func TestReportSystemPasswordSecretMissingSetsDegraded(t *testing.T) {
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	err := fmt.Errorf("users: %w: x is missing _operator", errSystemPasswordSecretMissing)

	require.True(t, reportSystemPasswordSecretMissing(cluster, err))
	degraded := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.NotNil(t, degraded)
	require.Equal(t, metav1.ConditionTrue, degraded.Status)
	require.Equal(t, "SystemPasswordSecretMissing", degraded.Reason)
	require.Equal(t, err.Error(), degraded.Message)
	ready := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
	require.NotNil(t, ready)
	require.Equal(t, metav1.ConditionFalse, ready.Status)
	require.Equal(t, "UsersACLError", ready.Reason)
}

// Degraded clears on the first pass past the guard, whatever happens next.
func TestReportSystemPasswordSecretMissingClearsOnSuccess(t *testing.T) {
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	require.True(t, reportSystemPasswordSecretMissing(cluster, fmt.Errorf("%w", errSystemPasswordSecretMissing)))

	require.False(t, reportSystemPasswordSecretMissing(cluster, nil))
	require.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded))

	require.True(t, reportSystemPasswordSecretMissing(cluster, fmt.Errorf("%w", errSystemPasswordSecretMissing)))
	require.False(t, reportSystemPasswordSecretMissing(cluster, fmt.Errorf("other")))
	require.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded))
}

func TestReportSystemPasswordSecretMissingKeepsOtherDegradedReasons(t *testing.T) {
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonUsersACLUnresolved, "alice", metav1.ConditionTrue)

	require.False(t, reportSystemPasswordSecretMissing(cluster, nil))
	degraded := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.NotNil(t, degraded)
	require.Equal(t, valkeyiov1alpha1.ReasonUsersACLUnresolved, degraded.Reason)
}

// The refusal retries every 10s. Its warning is emitted when it first appears
// or changes, not on every retry.
func TestUpsertWarnsOnceWhileTheRefusalHolds(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(false)
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, _ := newMigrationReconciler(t, objs...)
	recorder := r.Recorder.(*events.FakeRecorder)

	_, _, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.True(t, reportSystemPasswordSecretMissing(cluster, err))
	require.Len(t, drainEvents(recorder), 1)

	_, _, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Empty(t, drainEvents(recorder), "an unchanged refusal is not reported again")

	setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonSystemPasswordSecretMissing, "an earlier refusal", metav1.ConditionTrue)
	_, _, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Len(t, drainEvents(recorder), 1, "a changed refusal is reported")
}

// failingUpdateClient fails every Update.
type failingUpdateClient struct {
	client.Client
}

func (failingUpdateClient) Update(_ context.Context, _ client.Object, _ ...client.UpdateOption) error {
	return fmt.Errorf("api unavailable")
}

// The warning says a new _exporter was generated, so it waits for the write.
func TestUpsertWarnsAboutTheExporterKeyOnlyOnceWritten(t *testing.T) {
	cluster, secret, objs := systemPasswordFixture(true)
	loseExporterKey(cluster, secret)
	operatorOwned(t, cluster, secret) // so adoption does not write first
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName, metricsExporterContainerName))
	r, c := newMigrationReconciler(t, objs...)
	r.Client = failingUpdateClient{Client: c}

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.Error(t, err)
	require.Empty(t, drainEvents(r.Recorder.(*events.FakeRecorder)))
}

// A failed kubectl exec in a hand rebuild can store an empty password. The
// aclfile would then give _operator no password, which every running server
// rejects, so an empty value counts as missing.
func TestUpsertRefusesAnEmptyPasswordWhileAServerRuns(t *testing.T) {
	cluster, secret, objs := systemPasswordFixture(true)
	secret.Data[operatorUser] = []byte{}
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, c := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "_operator")
	stored, _ := storedSystemPasswords(t, c)
	require.Empty(t, stored.Data[operatorUser])
}

func TestUpsertRegeneratesAnEmptyPasswordWhenNoServerRuns(t *testing.T) {
	cluster, secret, objs := systemPasswordFixture(true)
	secret.Data[operatorUser] = []byte{}
	r, c := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
	stored, _ := storedSystemPasswords(t, c)
	require.NotEmpty(t, stored.Data[operatorUser])
}

// systemPasswordACL is the cluster's ACL Secret, with an aclfile whose system
// users accept the given passwords.
func systemPasswordACL(operatorPasswords, replicationPasswords []string) *corev1.Secret {
	line := func(user string, passwords []string) string {
		l := "user " + user + " on"
		for _, p := range passwords {
			l += " #" + systemPasswordDigest([]byte(p))
		}
		return l + " resetchannels -@all\n"
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: getInternalSecretName("h1"), Namespace: "ns"},
		Type:       AclSecretType,
		Data:       map[string][]byte{aclFilename: []byte(line(operatorUser, operatorPasswords) + line(replicationUser, replicationPasswords))},
	}
}

// A backup from before a rotation, or a hand edit, holds passwords the
// running servers no longer accept. Writing them into the aclfile would lock
// the operator out of every server, so they are refused like missing ones.
func TestUpsertRefusesPasswordsTheServersDoNotRun(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(true)
	objs = append(objs,
		systemPasswordACL([]string{"op-rotated"}, []string{"re-old"}),
		systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, c := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "_operator")
	require.NotContains(t, err.Error(), "_replication")
	require.Contains(t, err.Error(), "do not match")
	stored, _ := storedSystemPasswords(t, c)
	require.Equal(t, "op-old", string(stored.Data[operatorUser]))
}

// Mid-rotation the aclfile accepts the current and the next password.
func TestUpsertAcceptsPasswordsTheAclfileHolds(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(true)
	objs = append(objs,
		systemPasswordACL([]string{"op-old", "op-next"}, []string{"re-old"}),
		systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, _ := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
}

// With no server running, nothing holds the old aclfile.
func TestUpsertAcceptsUnmatchedPasswordsWhenNoServerRuns(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(true)
	objs = append(objs, systemPasswordACL([]string{"op-rotated"}, []string{"re-rotated"}))
	r, _ := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
}

// Keys removed from a Secret that still exists are named.
func TestUpsertNamesTheKeysRemovedWhileAServerRuns(t *testing.T) {
	cluster, secret, objs := systemPasswordFixture(true)
	delete(secret.Data, operatorUser)
	delete(secret.Data, replicationUser)
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, _ := newMigrationReconciler(t, objs...)

	_, _, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "valkey-h1-system-passwords is missing _operator, _replication")
}

// Degraded carries the refusal's own message, the same text as its event.
func TestReportSystemPasswordSecretMissingUsesTheRefusalMessage(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(false)
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, _ := newMigrationReconciler(t, objs...)

	_, _, err := r.createSystemUsersAcl(context.Background(), cluster)
	require.True(t, reportSystemPasswordSecretMissing(cluster, err))
	degraded := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.True(t, strings.HasPrefix(degraded.Message, "valkey-h1-system-passwords does not exist"), degraded.Message)
}

// New _operator and _replication passwords are written only in the pass that
// also writes the aclfile accepting them. When a user Secret read fails with
// a non-NotFound API error (so the aclfile is not written), server password
// generation is held. When a user Secret is simply missing (unresolved), both
// the system passwords Secret and the aclfile accepting them are written
// together (omitting the unresolved new user).
func TestReconcileUsersAclHoldsRegenerationOnFatalUserReadError(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(false)
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
		Name:     "alice",
		Password: &valkeyiov1alpha1.ACLUserPassword{Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: new("alice-pw")}},
	}}}
	objs = append(objs, systemPasswordACL([]string{"op-old"}, []string{"re-old"}))
	r, c := newMigrationReconciler(t, objs...)
	r.APIReader = getErrorReader{Reader: c, secretName: "alice-pw"}

	err := r.reconcileUsersAcl(ctx, cluster)
	require.ErrorContains(t, err, "api unavailable")
	var unresolved *userSecretUnresolvedError
	require.False(t, errors.As(err, &unresolved))
	_, exists := storedSystemPasswords(t, c)
	require.False(t, exists, "the aclfile was not written, so new passwords would not match it")

	// Once the API error clears (even while alice-pw is still NotFound), both
	// Secrets are written together in agreement while reporting alice unresolved.
	r.APIReader = c
	err = r.reconcileUsersAcl(ctx, cluster)
	require.ErrorAs(t, err, &unresolved)
	stored, exists := storedSystemPasswords(t, c)
	require.True(t, exists)
	acl, _ := getSecret(t, c, getInternalSecretName("h1"))
	for _, user := range []string{operatorUser, replicationUser} {
		require.Contains(t, string(acl.Data[aclFilename]), systemPasswordDigest(stored.Data[user]), user)
	}
	require.NotContains(t, string(acl.Data[aclFilename]), "user alice ")
}

type getErrorReader struct {
	client.Reader
	secretName string
}

func (g getErrorReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Secret); ok && key.Name == g.secretName {
		return fmt.Errorf("api unavailable")
	}
	return g.Reader.Get(ctx, key, obj, opts...)
}

// Only the server keys wait for the users: a lost _exporter is generated
// while a user is unresolved, as before.
func TestReconcileUsersAclGeneratesTheExporterKeyWhileAUserIsUnresolved(t *testing.T) {
	ctx := context.Background()
	cluster, secret, objs := systemPasswordFixture(true)
	loseExporterKey(cluster, secret)
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
		Name:     "alice",
		Password: &valkeyiov1alpha1.ACLUserPassword{Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: new("alice-pw")}},
	}}}
	r, c := newMigrationReconciler(t, objs...)

	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)
	stored, _ := storedSystemPasswords(t, c)
	require.NotEmpty(t, stored.Data[exporterUser])
}
