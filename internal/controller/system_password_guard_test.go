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
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "pod state could not be checked")
	require.NotContains(t, err.Error(), "restore the Secret")
	requireWarningEvent(t, r, valkeyiov1alpha1.ReasonSystemPasswordSecretMissing, "pod state could not be checked")
}

func TestCreateSystemUsersAclRefusesWhileAServerRuns(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(false)
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, _ := newMigrationReconciler(t, objs...)

	_, err := r.createSystemUsersAcl(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.True(t, reportSystemPasswordSecretMissing(cluster, err))
	require.Len(t, drainEvents(recorder), 1)

	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Empty(t, drainEvents(recorder), "an unchanged refusal is not reported again")

	setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonSystemPasswordSecretMissing, "an earlier refusal", metav1.ConditionTrue)
	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "_operator")
	stored, _ := storedSystemPasswords(t, c)
	require.Empty(t, stored.Data[operatorUser])
}

func TestUpsertRegeneratesAnEmptyPasswordWhenNoServerRuns(t *testing.T) {
	cluster, secret, objs := systemPasswordFixture(true)
	secret.Data[operatorUser] = []byte{}
	r, c := newMigrationReconciler(t, objs...)

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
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

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
}

// With no server running, nothing holds the old aclfile.
func TestUpsertAcceptsUnmatchedPasswordsWhenNoServerRuns(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(true)
	objs = append(objs, systemPasswordACL([]string{"op-rotated"}, []string{"re-rotated"}))
	r, _ := newMigrationReconciler(t, objs...)

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.NoError(t, err)
}

// Keys removed from a Secret that still exists are named.
func TestUpsertNamesTheKeysRemovedWhileAServerRuns(t *testing.T) {
	cluster, secret, objs := systemPasswordFixture(true)
	delete(secret.Data, operatorUser)
	delete(secret.Data, replicationUser)
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, _ := newMigrationReconciler(t, objs...)

	_, err := r.upsertSystemUsersPasswordSecret(context.Background(), cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "valkey-h1-system-passwords is missing _operator, _replication")
}

// Degraded carries the refusal's own message, the same text as its event.
func TestReportSystemPasswordSecretMissingUsesTheRefusalMessage(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(false)
	objs = append(objs, systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName))
	r, _ := newMigrationReconciler(t, objs...)

	_, err := r.createSystemUsersAcl(context.Background(), cluster)
	require.True(t, reportSystemPasswordSecretMissing(cluster, err))
	degraded := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.True(t, strings.HasPrefix(degraded.Message, "valkey-h1-system-passwords does not exist"), degraded.Message)
}

// New _operator and _replication passwords are written only in the pass that
// also writes the aclfile accepting them. Written alone, a server that starts
// before the aclfile runs the old ACL with the new passwords, and the guard
// then refuses every reconcile, the one that would write the aclfile too.
func TestReconcileUsersAclHoldsRegenerationWhileAUserIsUnresolved(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(false)
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
		Name:     "alice",
		Password: &valkeyiov1alpha1.ACLUserPassword{Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: new("alice-pw")}},
	}}}
	objs = append(objs, systemPasswordACL([]string{"op-old"}, []string{"re-old"}))
	r, c := newMigrationReconciler(t, objs...)

	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)
	_, exists := storedSystemPasswords(t, c)
	require.False(t, exists, "the aclfile was not written, so new passwords would not match it")

	require.NoError(t, c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-pw", Namespace: "ns"},
		Data:       map[string][]byte{"alice": []byte("alice-pw")},
	}))
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
	stored, exists := storedSystemPasswords(t, c)
	require.True(t, exists)
	acl, _ := getSecret(t, c, getInternalSecretName("h1"))
	for _, user := range []string{operatorUser, replicationUser} {
		require.Contains(t, string(acl.Data[aclFilename]), systemPasswordDigest(stored.Data[user]), user)
	}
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

// When the Secret and aclfile disagree but every running server accepts the
// Secret's password on a fresh AUTH probe, the aclfile is stale and reconcile
// rewrites it without refusing.
func TestGuardAllowsRewriteWhenEveryRunningServerAcceptsSecretPasswords(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(true)
	pod0 := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	pod1 := systemPasswordPod("h1", "valkey-h1-0-1-0", serverContainerName)
	objs = append(objs, systemPasswordACL([]string{"op-stale"}, []string{"re-stale"}), pod0, pod1)
	r, c := newMigrationReconciler(t, objs...)

	var (
		mu     sync.Mutex
		probed []string
	)
	r.systemPasswordAuthFunc = func(_ context.Context, _ *valkeyiov1alpha1.ValkeyCluster, pod *corev1.Pod, user, password string) error {
		mu.Lock()
		probed = append(probed, pod.Name+":"+user+"="+password)
		mu.Unlock()
		return nil
	}

	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
	require.ElementsMatch(t, []string{
		"valkey-h1-0-0-0:_operator=op-old",
		"valkey-h1-0-0-0:_replication=re-old",
		"valkey-h1-0-1-0:_operator=op-old",
		"valkey-h1-0-1-0:_replication=re-old",
	}, probed)
	evts := drainEvents(r.Recorder.(*events.FakeRecorder))
	require.Equal(t, []string{"Normal InternalSecretsUpdated Synchronized internal ACLs"}, evts,
		"rewrites aclfile without emitting a refusal event")

	acl, ok := getSecret(t, c, getInternalSecretName("h1"))
	require.True(t, ok)
	require.Contains(t, string(acl.Data[aclFilename]), systemPasswordDigest([]byte("op-old")))
	require.Contains(t, string(acl.Data[aclFilename]), systemPasswordDigest([]byte("re-old")))
}

// Even if valkey-<cluster>-acl keeps the hash annotation matching the desired
// ACL while its users.acl data was hand-edited or corrupted, a passing AUTH
// probe must repair the stored bytes rather than skipping the update.
func TestGuardRepairsStaleACLDataEvenWhenHashAnnotationMatches(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(true)
	pod0 := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	objs = append(objs, pod0)
	r, c := newMigrationReconciler(t, objs...)

	// First reconcile creates valkey-h1-acl with the valid hash annotation.
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
	acl, ok := getSecret(t, c, getInternalSecretName("h1"))
	require.True(t, ok)
	validHash := acl.Annotations[hashAnnotationKey]
	require.NotEmpty(t, validHash)

	// Corrupt only users.acl data while preserving the already-matching hash annotation.
	acl.Data[aclFilename] = systemPasswordACL([]string{"op-stale"}, []string{"re-stale"}).Data[aclFilename]
	require.NoError(t, c.Update(ctx, acl))

	r.systemPasswordAuthFunc = func(context.Context, *valkeyiov1alpha1.ValkeyCluster, *corev1.Pod, string, string) error {
		return nil
	}
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	repaired, ok := getSecret(t, c, getInternalSecretName("h1"))
	require.True(t, ok)
	require.Equal(t, validHash, repaired.Annotations[hashAnnotationKey])
	require.Contains(t, string(repaired.Data[aclFilename]), systemPasswordDigest([]byte("op-old")))
	require.Contains(t, string(repaired.Data[aclFilename]), systemPasswordDigest([]byte("re-old")))
}

// When the probe pass context expires while concurrency slots are busy,
// remaining pods are recorded as inconclusive without blocking indefinitely.
func TestGuardRespectsOverallProbeBudget(t *testing.T) {
	cluster, _, objs := systemPasswordFixture(true)
	objs = append(objs, systemPasswordACL([]string{"op-other"}, []string{"re-old"}))
	for i := range maxConcurrentAuthProbes + 4 {
		objs = append(objs, systemPasswordPod("h1", fmt.Sprintf("valkey-h1-%02d-0-0", i), serverContainerName))
	}
	r, _ := newMigrationReconciler(t, objs...)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	r.systemPasswordAuthFunc = func(pctx context.Context, _ *valkeyiov1alpha1.ValkeyCluster, _ *corev1.Pod, _, _ string) error {
		<-pctx.Done()
		return pctx.Err()
	}

	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "live AUTH check was inconclusive")
	require.Contains(t, err.Error(), fmt.Sprintf("valkey-h1-%02d-0-0", maxConcurrentAuthProbes+3))
}

// When every running server answers WRONGPASS, the refusal states that the
// password was tested and rejected and explains both recovery paths.
func TestGuardRefusesWhenEveryRunningServerRejectsWithWrongPass(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(true)
	pod0 := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	pod1 := systemPasswordPod("h1", "valkey-h1-0-1-0", serverContainerName)
	objs = append(objs, systemPasswordACL([]string{"op-rotated"}, []string{"re-old"}), pod0, pod1)
	r, _ := newMigrationReconciler(t, objs...)

	r.systemPasswordAuthFunc = func(_ context.Context, _ *valkeyiov1alpha1.ValkeyCluster, _ *corev1.Pod, _, _ string) error {
		return errors.New("WRONGPASS invalid username-password pair or user is disabled.")
	}

	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "tested and rejected by every running server (valkey-h1-0-0-0, valkey-h1-0-1-0)")
	require.Contains(t, err.Error(), "delete valkey-h1-acl")
	require.Contains(t, err.Error(), "_operator")
	require.NotContains(t, err.Error(), "_replication")
	requireWarningEvent(t, r, valkeyiov1alpha1.ReasonSystemPasswordSecretMissing, "tested and rejected by every running server")
}

// When one unmatched key is accepted everywhere and another is rejected
// everywhere, only the failing key is refused.
func TestGuardOnlyRefusesUnmatchedKeysNotAcceptedByEveryServer(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(true)
	pod0 := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	objs = append(objs, systemPasswordACL([]string{"op-stale"}, []string{"re-stale"}), pod0)
	r, _ := newMigrationReconciler(t, objs...)

	r.systemPasswordAuthFunc = func(_ context.Context, _ *valkeyiov1alpha1.ValkeyCluster, _ *corev1.Pod, user, _ string) error {
		if user == operatorUser {
			return nil
		}
		return errors.New("WRONGPASS invalid username-password pair")
	}

	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "_replication")
	require.NotContains(t, err.Error(), "_operator")
	require.Contains(t, err.Error(), "tested and rejected by every running server")
}

// Mixed answers or unreachable servers refuse and name the pods on each side
// in sorted order so 10s retries do not churn events.
func TestGuardRefusesMixedAndUnreachableAuthProbeResultsNamingEachSide(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(true)
	// Insert out of sorted order to verify deterministic sorting.
	pod2 := systemPasswordPod("h1", "valkey-h1-0-2-0", serverContainerName)
	pod0 := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	pod1 := systemPasswordPod("h1", "valkey-h1-0-1-0", serverContainerName)
	objs = append(objs, systemPasswordACL([]string{"op-other"}, []string{"re-old"}), pod2, pod0, pod1)
	r, _ := newMigrationReconciler(t, objs...)

	r.systemPasswordAuthFunc = func(_ context.Context, _ *valkeyiov1alpha1.ValkeyCluster, pod *corev1.Pod, _, _ string) error {
		switch pod.Name {
		case "valkey-h1-0-0-0":
			return nil
		case "valkey-h1-0-1-0":
			return errors.New("WRONGPASS invalid username-password pair")
		default:
			return errors.New("dial tcp: i/o timeout")
		}
	}

	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "live AUTH check was inconclusive")
	require.Contains(t, err.Error(), "accepted by valkey-h1-0-0-0")
	require.Contains(t, err.Error(), "rejected by valkey-h1-0-1-0")
	require.Contains(t, err.Error(), "unreachable: valkey-h1-0-2-0")

	// Repeated refusals with identical outcomes stay deterministic and emit
	// only a single Warning event once reported on status.
	reportSystemPasswordSecretMissing(cluster, err)
	require.Len(t, drainEvents(r.Recorder.(*events.FakeRecorder)), 1)
	_, err2 := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.Equal(t, err.Error(), err2.Error())
	require.Empty(t, drainEvents(r.Recorder.(*events.FakeRecorder)))
}

// Multiple unmatched keys with different per-pod outcomes are summarized per
// user, and non-WRONGPASS server errors (such as BUSY or LOADING) are treated
// as inconclusive rather than rejected.
func TestGuardSummarizesMultipleUnmatchedKeysAndNonWrongPassErrors(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(true)
	pod0 := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	pod1 := systemPasswordPod("h1", "valkey-h1-0-1-0", serverContainerName)
	objs = append(objs, systemPasswordACL([]string{"op-other"}, []string{"re-other"}), pod0, pod1)
	r, _ := newMigrationReconciler(t, objs...)

	r.systemPasswordAuthFunc = func(_ context.Context, _ *valkeyiov1alpha1.ValkeyCluster, pod *corev1.Pod, user, _ string) error {
		if user == operatorUser {
			if pod.Name == "valkey-h1-0-0-0" {
				return errors.New("WRONGPASS invalid username-password pair")
			}
			return errors.New("LOADING Valkey is loading the dataset in memory")
		}
		if pod.Name == "valkey-h1-0-0-0" {
			return nil
		}
		return errors.New("BUSY Valkey is busy running a script")
	}

	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "live AUTH check was inconclusive")
	require.Contains(t, err.Error(), "_operator: rejected by valkey-h1-0-0-0; unreachable: valkey-h1-0-1-0 | _replication: accepted by valkey-h1-0-0-0; unreachable: valkey-h1-0-1-0")
}

// A running server pod without a PodIP yet cannot be probed and refuses as
// unreachable rather than allowing an overwrite.
func TestGuardRefusesPodWithoutIPAsUnreachable(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(true)
	pod0 := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	pod0.Status.PodIP = ""
	objs = append(objs, systemPasswordACL([]string{"op-other"}, []string{"re-old"}), pod0)
	r, _ := newMigrationReconciler(t, objs...)

	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "live AUTH check was inconclusive")
	require.Contains(t, err.Error(), "unreachable: valkey-h1-0-0-0")
}

// When both valkey-<cluster>-acl and legacy internal-<cluster>-acl exist (such
// as right after legacy migration), an all-rejected refusal tells the user to
// delete both and wait for valkey-<cluster>-acl to rebuild before restarting.
func TestGuardAllRejectedAfterLegacyACLMigration(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(true)
	legacyACL := systemPasswordACL([]string{"op-other"}, []string{"re-old"})
	legacyACL.Name = legacyInternalSecretName("h1")
	pod0 := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	objs = append(objs, legacyACL, pod0)
	r, _ := newMigrationReconciler(t, objs...)

	r.systemPasswordAuthFunc = func(context.Context, *valkeyiov1alpha1.ValkeyCluster, *corev1.Pod, string, string) error {
		return errors.New("WRONGPASS invalid username-password pair")
	}

	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "delete "+getInternalSecretName("h1")+" and "+legacyInternalSecretName("h1"))
	require.Contains(t, err.Error(), "wait for the operator to rebuild "+getInternalSecretName("h1"))
}

// Missing TLS Secret prevents probing servers when TLS is enabled, refusing
// safely instead of overwriting passwords.
func TestGuardRefusesWhenTLSConfigCannotBeBuiltForAuthProbe(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(true)
	cluster.Spec.Networking = &valkeyiov1alpha1.NetworkingSpec{
		TLS: &valkeyiov1alpha1.TLSSpec{
			Certificates: valkeyiov1alpha1.TLSCertificates{
				Server: valkeyiov1alpha1.CertificateSource{SecretName: "missing-tls"},
			},
		},
	}
	pod0 := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	pod0.Status.PodIP = "127.0.0.1"
	objs = append(objs, systemPasswordACL([]string{"op-other"}, []string{"re-old"}), pod0)
	r, _ := newMigrationReconciler(t, objs...)

	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.ErrorIs(t, err, errSystemPasswordSecretMissing)
	require.Contains(t, err.Error(), "TLS config:")
	require.Contains(t, err.Error(), "unreachable: valkey-h1-0-0-0")
}

// Steady-state reconciles (where the digest check passes) never dial servers.
func TestGuardDoesNotProbeWhenAclfileMatches(t *testing.T) {
	ctx := context.Background()
	cluster, _, objs := systemPasswordFixture(true)
	pod0 := systemPasswordPod("h1", "valkey-h1-0-0-0", serverContainerName)
	objs = append(objs, systemPasswordACL([]string{"op-old"}, []string{"re-old"}), pod0)
	r, _ := newMigrationReconciler(t, objs...)

	called := false
	r.systemPasswordAuthFunc = func(context.Context, *valkeyiov1alpha1.ValkeyCluster, *corev1.Pod, string, string) error {
		called = true
		return nil
	}

	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	require.False(t, called)
}

func startFakeAuthServer(t *testing.T, tlsCfg *tls.Config, expected map[string]string) (string, *atomic.Int32) {
	t.Helper()
	var (
		ln  net.Listener
		err error
	)
	if tlsCfg != nil {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	var conns atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				for {
					hdr, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(hdr, "*") {
						_, _ = c.Write([]byte("-ERR expected array\r\n"))
						return
					}
					n, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
					if err != nil || n != 3 {
						_, _ = c.Write([]byte("-ERR expected 3 args\r\n"))
						return
					}
					args := make([]string, 3)
					for i := range 3 {
						lenLine, err := r.ReadString('\n')
						if err != nil {
							return
						}
						l, err := strconv.Atoi(strings.TrimSpace(lenLine[1:]))
						if err != nil {
							return
						}
						buf := make([]byte, l+2)
						if _, err := io.ReadFull(r, buf); err != nil {
							return
						}
						args[i] = string(buf[:l])
					}
					if strings.ToUpper(args[0]) != "AUTH" {
						_, _ = c.Write([]byte("-NOPERM only AUTH allowed\r\n"))
						continue
					}
					if expected[args[1]] == args[2] {
						_, _ = c.Write([]byte("+OK\r\n"))
					} else {
						_, _ = c.Write([]byte("-WRONGPASS invalid username-password pair or user is disabled.\r\n"))
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), &conns
}

func TestProbeServerAuthRawRESPAndTLS(t *testing.T) {
	ctx := context.Background()

	t.Run("plain TCP sends only AUTH commands on a single connection", func(t *testing.T) {
		addr, conns := startFakeAuthServer(t, nil, map[string]string{
			operatorUser:    "op-good",
			replicationUser: "re-good",
		})
		res := probeServerAuth(ctx, addr, nil, nil,
			[]string{operatorUser, replicationUser},
			map[string]string{operatorUser: "op-good", replicationUser: "re-wrong"})
		require.NoError(t, res[operatorUser])
		require.Error(t, res[replicationUser])
		require.Contains(t, res[replicationUser].Error(), "WRONGPASS")
		require.Equal(t, int32(1), conns.Load(), "must use one connection per server probe")
	})

	t.Run("TLS with mTLS clientCertFallback retries with client cert", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "valkey"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
			BasicConstraintsValid: true,
			IsCA:                  true,
			IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		require.NoError(t, err)
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyDER, err := x509.MarshalECPrivateKey(key)
		require.NoError(t, err)
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
		tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
		require.NoError(t, err)
		pool := x509.NewCertPool()
		require.True(t, pool.AppendCertsFromPEM(certPEM))

		for _, tc := range []struct {
			name   string
			minVer uint16
			maxVer uint16
		}{
			{name: "TLS 1.2 handshake refusal", minVer: tls.VersionTLS12, maxVer: tls.VersionTLS12},
			{name: "TLS 1.3 post-handshake refusal", minVer: tls.VersionTLS13, maxVer: tls.VersionTLS13},
		} {
			t.Run(tc.name, func(t *testing.T) {
				serverTLS := &tls.Config{
					Certificates: []tls.Certificate{tlsCert},
					ClientCAs:    pool,
					ClientAuth:   tls.RequireAndVerifyClientCert,
					MinVersion:   tc.minVer,
					MaxVersion:   tc.maxVer,
				}
				addr, conns := startFakeAuthServer(t, serverTLS, map[string]string{operatorUser: "op-good"})

				noClientCert := &tls.Config{RootCAs: pool, MinVersion: tc.minVer, MaxVersion: tc.maxVer}
				withClientCert := &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{tlsCert}, MinVersion: tc.minVer, MaxVersion: tc.maxVer}

				res := probeServerAuth(ctx, addr, noClientCert, withClientCert,
					[]string{operatorUser}, map[string]string{operatorUser: "op-good"})
				require.NoError(t, res[operatorUser])
				require.Equal(t, int32(2), conns.Load(), "must fail initial dial without client cert and retry once with fallback")
			})
		}
	})

	t.Run("non-OK simple string and unexpected reply fail closed and abort stream", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			buf := make([]byte, 256)
			_, _ = conn.Read(buf)
			// Return a non-+OK simple string followed by a +OK on the next line;
			// the probe must reject the first and abort without reading the second.
			_, _ = conn.Write([]byte("+PONG\r\n+OK\r\n"))
		}()

		res := probeServerAuth(ctx, ln.Addr().String(), nil, nil,
			[]string{operatorUser, replicationUser},
			map[string]string{operatorUser: "op-good", replicationUser: "re-good"})
		require.Error(t, res[operatorUser])
		require.Contains(t, res[operatorUser].Error(), "unexpected AUTH reply")
		require.Error(t, res[replicationUser])
		require.Contains(t, res[replicationUser].Error(), "unexpected AUTH reply")
	})

	t.Run("mid-loop connection drop keeps first outcome and does not retry fallback", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		var conns atomic.Int32
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				conns.Add(1)
				go func(c net.Conn) {
					defer func() { _ = c.Close() }()
					buf := make([]byte, 256)
					_, _ = c.Read(buf)
					_, _ = c.Write([]byte("+OK\r\n"))
					// Close immediately before second AUTH command.
				}(conn)
			}
		}()

		res := probeServerAuth(ctx, ln.Addr().String(), nil, &tls.Config{MinVersion: tls.VersionTLS12},
			[]string{operatorUser, replicationUser},
			map[string]string{operatorUser: "op-good", replicationUser: "re-good"})
		require.NoError(t, res[operatorUser])
		require.Error(t, res[replicationUser])
		require.Equal(t, int32(1), conns.Load())
	})
}
