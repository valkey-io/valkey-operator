/*
Copyright 2024.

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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// shardState is a shard whose primary is at 10.0.0.1 with one replica whose
// replication link is in the given state.
func shardState(link string) *valkey.ClusterState {
	return &valkey.ClusterState{
		Shards: []*valkey.ShardState{{
			Id:        "shard-2",
			PrimaryId: "node-1",
			Nodes: []*valkey.NodeState{
				{Address: "10.0.0.1", Id: "node-1", Flags: valkey.FlagMaster},
				{Address: "10.0.0.2", Id: "node-2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": link}},
			},
		}},
	}
}

// rollWaits returns the cause maybeProactiveFailoverBeforeRoll gives for node
// of shard 2, or "" when the roll may proceed.
func rollWaits(t *testing.T, r *ValkeyClusterReconciler, cluster *valkeyv1.ValkeyCluster, state *valkey.ClusterState, node *valkeyv1.ValkeyNode, rolling bool) string {
	t.Helper()
	deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), cluster, state, 2, node, rolling)
	assert.NoError(t, err)
	if deferred == nil {
		return ""
	}
	assert.Equal(t, RolePrimary, deferred.role)
	return deferred.cause
}

func TestMaybeProactiveFailoverBeforeRollCause(t *testing.T) {
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10)}
	cluster := &valkeyv1.ValkeyCluster{Spec: valkeyv1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(1))}}
	primary := &valkeyv1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-2-0"},
		Status:     valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.1"},
	}

	cause := rollWaits(t, r, cluster, shardState("down"), primary, true)
	assert.Equal(t, "the shard has no synced replica to fail over to", cause, "a primary with no synced replica waits, and says why")

	assert.Empty(t, rollWaits(t, r, cluster, shardState("down"), primary, false), "a spec update that does not roll the pod needs no failover")
	replica := &valkeyv1.ValkeyNode{ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-2-1"}, Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.2"}}
	assert.Empty(t, rollWaits(t, r, cluster, shardState("down"), replica, true), "a replica rolls without failover")
	single := &valkeyv1.ValkeyCluster{Spec: valkeyv1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(0))}}
	assert.Empty(t, rollWaits(t, r, single, shardState("down"), primary, true), "without replicas there is nothing to wait for")
}

func TestMaybeProactiveFailoverBeforeRollFailoverError(t *testing.T) {
	// A synced replica exists, so the roll tries the failover, and it does not complete.
	orig := proactiveFailoverFn
	proactiveFailoverFn = func(context.Context, events.EventRecorder, *valkeyv1.ValkeyCluster, *valkey.ShardState, []*valkey.NodeState) error {
		return errors.New("CLUSTER FAILOVER timed out")
	}
	t.Cleanup(func() { proactiveFailoverFn = orig })

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10)}
	cluster := &valkeyv1.ValkeyCluster{Spec: valkeyv1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(1))}}
	primary := &valkeyv1.ValkeyNode{ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-2-0"}, Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.1"}}

	cause := rollWaits(t, r, cluster, shardState("up"), primary, true)
	assert.Equal(t, "the proactive failover to a synced replica did not complete (CLUSTER FAILOVER timed out)", cause)

	proactiveFailoverFn = func(context.Context, events.EventRecorder, *valkeyv1.ValkeyCluster, *valkey.ShardState, []*valkey.NodeState) error {
		return nil
	}
	assert.Empty(t, rollWaits(t, r, cluster, shardState("up"), primary, true), "a completed failover lets the roll proceed")
}

func TestRollDeferredErrorText(t *testing.T) {
	deferred := &rollDeferredError{shardIndex: 2, role: RolePrimary, node: "valkey-c-2-0", cause: "the shard has no synced replica to fail over to"}
	assert.Equal(t, "the roll of shard 2 primary valkey-c-2-0 is waiting, the shard has no synced replica to fail over to", deferred.Error())
	held := &rollDeferredError{shardIndex: 0, role: roleUnknown, node: "valkey-c-0-0", cause: "the operator cannot reach its pod, whose server container is ready"}
	assert.Equal(t, "the roll of shard 0 node valkey-c-0-0 (role unknown) is waiting, the operator cannot reach its pod, whose server container is ready", held.Error())
	waiting := &rollDeferredError{shardIndex: 0, node: "valkey-c-0-0", cause: "valkey-c-0-1 of its shard has not settled"}
	assert.Equal(t, "the roll of shard 0 node valkey-c-0-0 is waiting, valkey-c-0-1 of its shard has not settled", waiting.Error())
}

func TestMaybeProactiveFailoverBeforeRollUnreachable(t *testing.T) {
	// The ValkeyNode is not Ready, as when its exporter sidecar is not ready,
	// but the server container is: the pod is serving and the roll waits.
	node := &valkeyv1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-2-0", Namespace: "default", Labels: map[string]string{LabelCluster: "c", LabelShardIndex: "2"}},
		Status:     valkeyv1.ValkeyNodeStatus{PodName: "valkey-c-2-0-0", PodIP: "10.0.0.1"},
	}
	setNodeReady(node, false)
	pod := func(serverReady bool) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-2-0-0", Namespace: "default"},
			Status: corev1.PodStatus{PodIP: "10.0.0.1", ContainerStatuses: []corev1.ContainerStatus{
				{Name: serverContainerName, Ready: serverReady, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				{Name: "metrics-exporter", Ready: false, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			}},
		}
	}
	unreachable := &valkey.ClusterState{}
	unreachable.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)
	cluster := &valkeyv1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"}, Spec: valkeyv1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(1))}}
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	reconciler := func(objs ...client.Object) *ValkeyClusterReconciler {
		return &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10), Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()}
	}
	r := reconciler(node, pod(true))

	deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), cluster, unreachable, 2, node, true)
	require.NoError(t, err)
	require.NotNil(t, deferred)
	assert.Equal(t, "the roll of shard 2 node valkey-c-2-0 (role unknown) is waiting, the operator cannot reach its pod, whose server container is ready", deferred.Error())

	deferred, err = reconciler(node, pod(false)).maybeProactiveFailoverBeforeRoll(context.Background(), cluster, unreachable, 2, node, true)
	assert.NoError(t, err)
	assert.Nil(t, deferred, "a server container that is not ready, as when crash-looping, rolls")

	deferred, err = reconciler(node).maybeProactiveFailoverBeforeRoll(context.Background(), cluster, unreachable, 2, node, true)
	assert.NoError(t, err)
	assert.Nil(t, deferred, "a pod that is gone has no server to protect")

	single := cluster.DeepCopy()
	single.Spec.ReplicasPerShard = new(int32(0))
	deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), single, unreachable, 2, node, true)
	assert.NoError(t, err)
	assert.Nil(t, deferred, "without replicas the roll restarts the only member either way")

	broken := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10), Client: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()}
	_, err = broken.maybeProactiveFailoverBeforeRoll(context.Background(), cluster, unreachable, 2, node, true)
	assert.Error(t, err, "a failed read of the pod or the shard's members holds the roll")
}
