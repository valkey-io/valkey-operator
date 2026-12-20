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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	vmock "github.com/valkey-io/valkey-go/mock"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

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
			Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
			Nodes: []*valkey.NodeState{
				{Address: "10.0.0.1", Id: "node-1", Flags: valkey.FlagMaster, ClusterInfo: map[string]string{"cluster_size": "1"}},
				{Address: "10.0.0.2", Id: "node-2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": link}},
			},
		}},
	}
}

// rollWaits returns the cause maybeProactiveFailoverBeforeRoll gives for node
// of shard 2, or "" when the roll may proceed.
func rollWaits(t *testing.T, r *ValkeyClusterReconciler, cluster *valkeyv1.ValkeyCluster, state *valkey.ClusterState, node *valkeyv1.ValkeyNode, rolling bool) string {
	t.Helper()
	deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), cluster, state, 2, nil, node, nil, rolling, false)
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

func TestRollLetsValkeyVoteWhenOnlyTheScrapeIsBlocked(t *testing.T) {
	state := shardState("up")
	state.Shards[0].Slots[0].Start = 8192
	p := state.Shards[0].GetPrimaryNode()
	p.ClusterInfo["cluster_size"] = "2"
	p.SetClusterNodesForTesting("node-1 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 8192-16383\n" +
		"peer 10.0.1.1:6379@16379 master - 0 0 2 connected 0-8191\n")
	state.NoteIncompleteForTesting("10.0.1.1", "", valkey.FailedConnection)
	require.False(t, state.HasFailoverQuorum())
	require.Empty(t, state.AssignableSlots(), "the peer still holds its range")
	calls, restore := stubFailoverCounter()
	t.Cleanup(restore)
	cluster := &valkeyv1.ValkeyCluster{Spec: valkeyv1.ValkeyClusterSpec{Shards: 2, ReplicasPerShard: new(int32(1))}}
	primary := &valkeyv1.ValkeyNode{Status: valkeyv1.ValkeyNodeStatus{PodIP: p.Address}}
	for _, persistence := range []*valkeyv1.PersistenceSpec{nil, {}} {
		cluster.Spec.Persistence = persistence
		wait, err := (&ValkeyClusterReconciler{}).maybeProactiveFailoverBeforeRoll(t.Context(), cluster, state, 0, nil, primary, nil, true, false)
		require.NoError(t, err)
		assert.Nil(t, wait)
	}
	// A synced excess replica can also take over during scale-in.
	cluster.Spec.Persistence = nil
	cluster.Spec.ReplicasPerShard = new(int32(0))
	wait, err := (&ValkeyClusterReconciler{}).maybeProactiveFailoverBeforeRoll(t.Context(), cluster, state, 1, nil, primary, nil, true, false)
	require.NoError(t, err)
	assert.Nil(t, wait)
	assert.Equal(t, 3, *calls)
}

func TestQuorumRecoverySkipsHeldSlotsAndScaleOut(t *testing.T) {
	// Shard 1 is unreachable but its slots are held. Shard 2 lost its
	// primary. Shard 3 is new and has never voted.
	nodes := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{
		*primaryNode(0), *primaryNode(1), *primaryNode(2), *primaryNode(3),
	}}
	p := meetTestNode("p0", "10.0.0.0", "master", "-", "0-4095",
		"p1 10.0.0.1:6379@16379 master - 0 0 2 connected 4096-8191\n")
	p.ClusterInfo = map[string]string{"cluster_size": "3"}
	state := &valkey.ClusterState{Shards: []*valkey.ShardState{
		{Id: "s0", PrimaryId: p.Id, Nodes: []*valkey.NodeState{p}, Slots: p.GetSlots()},
	}}
	state.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)
	cluster := &valkeyv1.ValkeyCluster{Spec: valkeyv1.ValkeyClusterSpec{Shards: 4}}
	require.Equal(t, []valkey.SlotsRange{{Start: 8192, End: 16383}}, state.AssignableSlots())
	assert.Equal(t, []int{2}, quorumSlotTargets(cluster, state, nodes, p.Address))
}

func TestRollWaitsForReplacementPrimarySlots(t *testing.T) {
	r := &ValkeyClusterReconciler{}
	cluster := &valkeyv1.ValkeyCluster{Spec: valkeyv1.ValkeyClusterSpec{Shards: 2, ReplicasPerShard: new(int32(0))}}
	nodes := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{
		{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"}},
			Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.3"}},
		{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "0"}},
			Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.1"}},
	}}
	state := shardState("down")
	state.Shards[0].Nodes = state.Shards[0].Nodes[:1]
	state.Shards[0].Slots[0].Start = 8192
	state.PendingNodes = []*valkey.NodeState{{Address: "10.0.0.3", Flags: valkey.FlagMaster}}
	check := func() *rollDeferredError {
		t.Helper()
		wait, err := r.maybeProactiveFailoverBeforeRoll(t.Context(), cluster, state, 1, nodes, &nodes.Items[1], nil, true, false)
		require.NoError(t, err)
		return wait
	}
	wait := check()
	require.NotNil(t, wait)
	assert.Equal(t, []int{0}, wait.slotTargets, "a Ready replacement still needs MEET and slot assignment")
	// An excess replica still appears synced in the scrape, but the fresh
	// node list no longer includes it as a handoff target.
	state.Shards[0].Nodes = append(state.Shards[0].Nodes, shardState("up").Shards[0].Nodes[1])
	require.NotNil(t, check(), "a disappearing replica must not bypass slot recovery")
	state.Shards[0].Nodes = state.Shards[0].Nodes[:1]
	state.PendingNodes = nil
	state.NoteIncompleteForTesting("10.0.0.3", "", "connection")
	require.NotNil(t, check(), "the first scrape of the replacement can fail")
	state = shardState("down")
	state.Shards[0].Slots[0].Start = 8192
	state.NoteIncompleteForTesting("10.0.0.3", "p0", "CLUSTER INFO", valkey.SlotsRange{Start: 0, End: 8191})
	assert.Nil(t, check(), "a primary still serving its slots only holds its own shard")
	state = shardState("down")
	state.Shards[0].Slots[0].Start = 8192
	nodes.Items[0].Labels[LabelNodeIndex] = "1"
	earlier := &valkey.ShardState{Id: "s0", PrimaryId: "promoted",
		Nodes: []*valkey.NodeState{{Id: "promoted", Address: "10.0.0.3", Flags: valkey.FlagMaster}}}
	state.Shards = append(state.Shards, earlier)
	require.NotNil(t, check(), "a slotless primary cannot vote")
	earlier.Slots = []valkey.SlotsRange{{Start: 0, End: 4095}}
	assert.Nil(t, check(), "a promoted excess replica owns slots even when another range is free")
	nodes.Items[0].Labels[LabelNodeIndex] = "0"
	state = shardState("down")
	state.PendingNodes = []*valkey.NodeState{{Address: "10.0.0.3", Flags: valkey.FlagMaster}}
	assert.Nil(t, check(), "scale-out waits for rebalance and must not block the roll")
}

func TestRollRestoresReplacementBesideDrainedShard(t *testing.T) {
	// Reverting scale-in left shard 1 empty but with a replica, so the
	// scrape adopted its primary. Only shard 0 needs a replacement.
	nodes := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{
		*primaryNode(0), *primaryNode(1), *replicaNode(1), *primaryNode(2),
	}}
	conn := vmock.NewClient(gomock.NewController(t))
	replacement := &valkey.NodeState{Id: "new", Address: "10.0.0.0", Flags: valkey.FlagMaster,
		Client: conn, ClusterInfo: map[string]string{"cluster_known_nodes": "3"}}
	drained := meetTestNode("p1", "10.0.0.1", "master", "-", "")
	replica := meetTestNode("r1", "10.0.1.1", "slave", "p1", "")
	current := meetTestNode("p2", "10.0.0.2", "master", "-", "8192-16383")
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{Id: "s1", PrimaryId: drained.Id, Nodes: []*valkey.NodeState{drained, replica}},
			{Id: "s2", PrimaryId: current.Id, Nodes: []*valkey.NodeState{current}, Slots: current.GetSlots()},
		},
		PendingNodes: []*valkey.NodeState{replacement},
	}
	cluster := &valkeyv1.ValkeyCluster{Spec: valkeyv1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(0))}}
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10)}
	targets := rollSlotTargets(state, nodes, 2, current.Address)
	assert.Equal(t, []int{0}, targets)
	conn.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "0", "8191")).Return(vmock.Result(vmock.ValkeyString("OK")))
	assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes, targets...)
	require.NoError(t, err)
	assert.Equal(t, 1, assigned)
}

func TestRollDeferredErrorText(t *testing.T) {
	deferred := &rollDeferredError{shardIndex: 2, role: RolePrimary, node: "valkey-c-2-0", cause: "the shard has no synced replica to fail over to"}
	assert.Equal(t, "the roll of shard 2 primary valkey-c-2-0 is waiting, the shard has no synced replica to fail over to", deferred.Error())
	replicaDeferred := &rollDeferredError{shardIndex: 0, role: RoleReplica, node: "valkey-c-0-2", cause: "the shard has no other synced replica"}
	assert.Equal(t, "the roll of shard 0 replica valkey-c-0-2 is waiting, the shard has no other synced replica", replicaDeferred.Error())
	held := &rollDeferredError{shardIndex: 0, role: roleUnknown, node: "valkey-c-0-0", cause: "the operator cannot reach its pod, whose server container is ready"}
	assert.Equal(t, "the roll of shard 0 node valkey-c-0-0 (role unknown) is waiting, the operator cannot reach its pod, whose server container is ready", held.Error())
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

	deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), cluster, unreachable, 2, nil, node, nil, true, false)
	require.NoError(t, err)
	require.NotNil(t, deferred)
	assert.Equal(t, "the roll of shard 2 node valkey-c-2-0 (role unknown) is waiting, the operator cannot reach its pod, whose server container is ready", deferred.Error())

	deferred, err = reconciler(node, pod(false)).maybeProactiveFailoverBeforeRoll(context.Background(), cluster, unreachable, 2, nil, node, nil, true, false)
	assert.NoError(t, err)
	assert.Nil(t, deferred, "a server container that is not ready, as when crash-looping, rolls")

	deferred, err = reconciler(node).maybeProactiveFailoverBeforeRoll(context.Background(), cluster, unreachable, 2, nil, node, nil, true, false)
	assert.NoError(t, err)
	assert.Nil(t, deferred, "a pod that is gone has no server to protect")

	single := cluster.DeepCopy()
	single.Spec.ReplicasPerShard = new(int32(0))
	deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), single, unreachable, 2, nil, node, nil, true, false)
	assert.NoError(t, err)
	assert.Nil(t, deferred, "without replicas the roll restarts the only member either way")

	broken := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10), Client: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()}
	_, err = broken.maybeProactiveFailoverBeforeRoll(context.Background(), cluster, unreachable, 2, nil, node, nil, true, false)
	assert.Error(t, err, "a failed read of the pod or the shard's members holds the roll")
}

func TestMaybeProactiveFailoverBeforeRollLastSyncedReplica(t *testing.T) {
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10)}
	twoReplicas := &valkeyv1.ValkeyCluster{Spec: valkeyv1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: new(int32(2))}}
	oneReplica := &valkeyv1.ValkeyCluster{Spec: valkeyv1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: new(int32(1))}}

	p0Node := &valkeyv1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-0", Namespace: "default", Labels: map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "0"}},
		Status:     valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.1"},
	}
	setNodeReady(p0Node, true)
	r1 := &valkeyv1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "default", Labels: map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"}},
		Status:     valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
	}
	setNodeReady(r1, true)
	r2 := &valkeyv1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-2", Namespace: "default", Labels: map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "2"}},
		Status:     valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.3"},
	}
	setNodeReady(r2, true)
	r3Excess := &valkeyv1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-3", Namespace: "default", Labels: map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "3"}},
		Status:     valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.4"},
	}
	setNodeReady(r3Excess, true)

	makeState := func(r1Link, r2Link string) *valkey.ClusterState {
		p0 := &valkey.NodeState{
			Address:     "10.0.0.1",
			Id:          "p0",
			Flags:       valkey.FlagMyself | valkey.FlagMaster,
			ClusterInfo: map[string]string{"cluster_size": "1"},
		}
		p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		nodes := []*valkey.NodeState{p0}
		if r1Link != "" {
			n := &valkey.NodeState{Address: "10.0.0.2", Id: "r1", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"master_link_status": r1Link}}
			n.SetClusterNodesForTesting("r1 10.0.0.2:6379@16379 myself,slave p0 0 0 1 connected\n")
			nodes = append(nodes, n)
		}
		if r2Link != "" {
			n := &valkey.NodeState{Address: "10.0.0.3", Id: "r2", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"master_link_status": r2Link}}
			n.SetClusterNodesForTesting("r2 10.0.0.3:6379@16379 myself,slave p0 0 0 1 connected\n")
			nodes = append(nodes, n)
		}
		return &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id:        "shard-0",
				PrimaryId: "p0",
				Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes:     nodes,
			}},
		}
	}

	t.Run("defers the sole remaining synced replica when replicasPerShard >= 2", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			state *valkey.ClusterState
		}{
			{"other replica not yet attached", makeState("", "up")},
			{"other replica still syncing", makeState("down", "up")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, tc.state, 0, nil, r2, nil, true, false)
				require.NoError(t, err)
				require.NotNil(t, deferred)
				assert.Equal(t, RoleReplica, deferred.role)
				assert.Equal(t, "the roll of shard 0 replica valkey-c-0-2 is waiting, the shard has no other synced replica", deferred.Error())
			})
		}
	})

	t.Run("defers the primary when replicasPerShard >= 2 and only 1 synced replica exists", func(t *testing.T) {
		orig := proactiveFailoverFn
		t.Cleanup(func() { proactiveFailoverFn = orig })
		called := false
		proactiveFailoverFn = func(context.Context, events.EventRecorder, *valkeyv1.ValkeyCluster, *valkey.ShardState, []*valkey.NodeState) error {
			called = true
			return nil
		}

		deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, makeState("up", "down"), 0, nil, p0Node, nil, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RolePrimary, deferred.role)
		assert.Equal(t, "the roll of shard 0 primary valkey-c-0-0 is waiting, the shard has only 1 synced replica; waiting for another replica to sync before failing over", deferred.Error())
		assert.False(t, called, "must not fail over primary while only 1 replica is synced")

		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, makeState("up", "up"), 0, nil, p0Node, nil, true, false)
		require.NoError(t, err)
		assert.Nil(t, deferred)
		assert.True(t, called, "primary must fail over once 2 synced replicas exist")
	})

	t.Run("excludes excess replicas slated for deletion during replicasPerShard scale-in", func(t *testing.T) {
		orig := proactiveFailoverFn
		t.Cleanup(func() { proactiveFailoverFn = orig })
		var targets []*valkey.NodeState
		proactiveFailoverFn = func(_ context.Context, _ events.EventRecorder, _ *valkeyv1.ValkeyCluster, _ *valkey.ShardState, replicas []*valkey.NodeState) error {
			targets = replicas
			return nil
		}

		allNodes := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{*p0Node, *r1, *r2, *r3Excess}}
		state := makeState("down", "up")
		excess := &valkey.NodeState{Address: "10.0.0.4", Id: "r3", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}}
		excess.SetClusterNodesForTesting("r3 10.0.0.4:6379@16379 myself,slave p0 0 0 1 connected\n")
		state.Shards[0].Nodes = append(state.Shards[0].Nodes, excess)

		// 0-3 is excess (node-index 3 >= nodesPerShard=3), so 0-2 is the sole kept synced replica and must wait.
		deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, state, 0, allNodes, r2, nil, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RoleReplica, deferred.role)

		// Primary also sees only 1 kept synced replica (0-2), so it waits instead of failing over onto excess 0-3.
		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, state, 0, allNodes, p0Node, nil, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RolePrimary, deferred.role)
		assert.Empty(t, targets)

		// Once 0-1 syncs, primary fails over using only kept replicas (0-1, 0-2) and never targets excess 0-3.
		state.Shards[0].Nodes[1].Info["master_link_status"] = "up"
		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, state, 0, allNodes, p0Node, nil, true, false)
		require.NoError(t, err)
		assert.Nil(t, deferred)
		require.Len(t, targets, 2)
		for _, rep := range targets {
			assert.NotEqual(t, "10.0.0.4", rep.Address, "excess replica must not be a failover target")
		}
	})

	t.Run("excludes stranded replicas following a former primary and majority-failed siblings", func(t *testing.T) {
		strandedState := makeState("up", "up")
		strandedState.Shards[0].Nodes[1].SetClusterNodesForTesting("r1 10.0.0.2:6379@16379 myself,slave old-primary 0 0 1 connected\n")
		deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, strandedState, 0, nil, r2, nil, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RoleReplica, deferred.role)

		failedSiblingState := makeState("up", "up")
		failedSiblingState.Shards[0].Nodes[0].SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
				"r1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 connected\n" +
				"r2 10.0.0.3:6379@16379 slave p0 0 0 1 connected\n")
		failedSiblingState.Shards[0].Nodes[2].SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-16383\n" +
				"r1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 connected\n" +
				"r2 10.0.0.3:6379@16379 myself,slave p0 0 0 1 connected\n")
		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, failedSiblingState, 0, nil, r2, nil, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RoleReplica, deferred.role)
	})

	t.Run("excludes siblings with an in-flight roll even while their old pod reports synced", func(t *testing.T) {
		orig := proactiveFailoverFn
		t.Cleanup(func() { proactiveFailoverFn = orig })
		failoverCalls := 0
		proactiveFailoverFn = func(context.Context, events.EventRecorder, *valkeyv1.ValkeyCluster, *valkey.ShardState, []*valkey.NodeState) error {
			failoverCalls++
			return nil
		}

		desired := &valkeyv1.ValkeyNode{Spec: valkeyv1.ValkeyNodeSpec{WorkloadRevision: "rev-new"}}
		p0Copy := *p0Node
		p0Copy.Generation = 1
		p0Copy.Status.ObservedGeneration = 1
		p0Copy.Spec.WorkloadRevision = "rev-old"
		setNodeReady(&p0Copy, true)

		r1Copy := *r1
		r1Copy.Generation = 1
		r1Copy.Status.ObservedGeneration = 1
		r1Copy.Spec.WorkloadRevision = "rev-old"
		setNodeReady(&r1Copy, true)

		// Case 1: 0-2's spec was updated (Generation 2 != ObservedGeneration 1) while its old pod is still synced.
		r2Rolling := *r2
		r2Rolling.Generation = 2
		r2Rolling.Status.ObservedGeneration = 1
		r2Rolling.Spec.WorkloadRevision = "rev-new"
		setNodeReady(&r2Rolling, true)

		nodes := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{p0Copy, r1Copy, r2Rolling}}
		state := makeState("up", "up")

		deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, state, 0, nodes, &r1Copy, desired, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RoleReplica, deferred.role, "0-1 must wait while 0-2 has an unobserved spec update")

		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, state, 0, nodes, &p0Copy, desired, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RolePrimary, deferred.role, "primary must wait while 0-2 has an unobserved spec update")
		assert.Zero(t, failoverCalls)

		// Case 2: ValkeyNode observed gen 2 and set Ready=False while StatefulSet/Deployment still rolls out,
		// including during operator upgrade when 0-1's WorkloadRevision is empty and hashes differ per node.
		r1Copy.Spec.WorkloadRevision = ""
		nodes.Items[1] = r1Copy
		r2Rolling.Status.ObservedGeneration = 2
		r2Rolling.Spec.WorkloadRevision = "rev-node-2-distinct"
		setNodeReady(&r2Rolling, false)
		nodes.Items[2] = r2Rolling

		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, state, 0, nodes, &r1Copy, desired, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RoleReplica, deferred.role, "0-1 must wait while 0-2 rollout is not Ready even with empty/distinct WorkloadRevision")

		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, state, 0, nodes, &p0Copy, desired, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RolePrimary, deferred.role, "primary must wait while 0-2 rollout is not Ready")
		assert.Zero(t, failoverCalls)

		// Case 3: once 0-2's rollout completes (Ready=True) and is synced, both 0-1 and primary may proceed.
		setNodeReady(&r2Rolling, true)
		nodes.Items[2] = r2Rolling

		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, state, 0, nodes, &r1Copy, desired, true, false)
		require.NoError(t, err)
		assert.Nil(t, deferred)

		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, state, 0, nodes, &p0Copy, desired, true, false)
		require.NoError(t, err)
		assert.Nil(t, deferred)
		assert.Equal(t, 1, failoverCalls)
	})

	t.Run("excludes terminating pods and reads fresh shard members via APIReader", func(t *testing.T) {
		orig := proactiveFailoverFn
		t.Cleanup(func() { proactiveFailoverFn = orig })
		failoverCalls := 0
		proactiveFailoverFn = func(context.Context, events.EventRecorder, *valkeyv1.ValkeyCluster, *valkey.ShardState, []*valkey.NodeState) error {
			failoverCalls++
			return nil
		}

		scheme := runtime.NewScheme()
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, appsv1.AddToScheme(scheme))
		require.NoError(t, valkeyv1.AddToScheme(scheme))

		cluster := &valkeyv1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"},
			Spec:       valkeyv1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: new(int32(2))},
		}
		mkNode := func(base *valkeyv1.ValkeyNode, podName string) *valkeyv1.ValkeyNode {
			n := base.DeepCopy()
			n.Generation = 1
			n.Status.ObservedGeneration = 1
			n.Status.PodName = podName
			setNodeReady(n, true)
			return n
		}
		mkPod := func(name, ip string, terminating bool) *corev1.Pod {
			p := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: ip,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  serverContainerName,
						Ready: true,
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				},
			}
			if terminating {
				now := metav1.Now()
				p.DeletionTimestamp = &now
				p.Finalizers = []string{"valkey.io/test"}
			}
			return p
		}

		p0N := mkNode(p0Node, "valkey-c-0-0-0")
		r1N := mkNode(r1, "valkey-c-0-1-0")
		r2N := mkNode(r2, "valkey-c-0-2-0")

		// Sub-case A: 0-2's ValkeyNode still reports Ready=True, but its pod is terminating.
		termClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			p0N, r1N, r2N,
			mkPod("valkey-c-0-0-0", "10.0.0.1", false),
			mkPod("valkey-c-0-1-0", "10.0.0.2", false),
			mkPod("valkey-c-0-2-0", "10.0.0.3", true),
		).Build()
		rc := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10), Client: termClient, APIReader: termClient}

		deferred, err := rc.maybeProactiveFailoverBeforeRoll(context.Background(), cluster, makeState("up", "up"), 0, nil, r1N, nil, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RoleReplica, deferred.role, "0-1 must not roll while 0-2's pod is terminating")

		deferred, err = rc.maybeProactiveFailoverBeforeRoll(context.Background(), cluster, makeState("up", "up"), 0, nil, p0N, nil, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RolePrimary, deferred.role, "primary must not fail over while 0-2's pod is terminating")
		assert.Zero(t, failoverCalls)

		// Sub-case B: cached Client still shows 0-2 at gen 1 Ready=True, while APIReader sees gen 2 (roll in flight).
		staleCache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			p0N, r1N, r2N,
			mkPod("valkey-c-0-0-0", "10.0.0.1", false),
			mkPod("valkey-c-0-1-0", "10.0.0.2", false),
			mkPod("valkey-c-0-2-0", "10.0.0.3", false),
		).Build()
		r2Fresh := r2N.DeepCopy()
		r2Fresh.Generation = 2
		freshAPI := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			p0N, r1N, r2Fresh,
			mkPod("valkey-c-0-0-0", "10.0.0.1", false),
			mkPod("valkey-c-0-1-0", "10.0.0.2", false),
			mkPod("valkey-c-0-2-0", "10.0.0.3", false),
		).Build()
		staleList := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{*p0N, *r1N, *r2N}}
		rcStale := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10), Client: staleCache, APIReader: freshAPI}

		deferred, err = rcStale.maybeProactiveFailoverBeforeRoll(context.Background(), cluster, makeState("up", "up"), 0, staleList, r1N, nil, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RoleReplica, deferred.role, "0-1 must see 0-2's updated generation via APIReader even when cache is stale")
	})

	t.Run("preserves graceful failover when scaling replicasPerShard from 1 to 0 in the same edit as a roll", func(t *testing.T) {
		orig := proactiveFailoverFn
		t.Cleanup(func() { proactiveFailoverFn = orig })
		var targets []*valkey.NodeState
		var failErr error
		proactiveFailoverFn = func(_ context.Context, _ events.EventRecorder, _ *valkeyv1.ValkeyCluster, _ *valkey.ShardState, replicas []*valkey.NodeState) error {
			targets = replicas
			return failErr
		}

		scheme := runtime.NewScheme()
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, valkeyv1.AddToScheme(scheme))

		zeroReplicas := &valkeyv1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"},
			Spec:       valkeyv1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: new(int32(0))},
		}
		mkNode := func(base *valkeyv1.ValkeyNode, podName string) *valkeyv1.ValkeyNode {
			n := base.DeepCopy()
			n.Generation = 1
			n.Status.ObservedGeneration = 1
			n.Status.PodName = podName
			setNodeReady(n, true)
			return n
		}
		mkPod := func(name, ip string, terminating bool) *corev1.Pod {
			p := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: ip,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  serverContainerName,
						Ready: true,
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				},
			}
			if terminating {
				now := metav1.Now()
				p.DeletionTimestamp = &now
				p.Finalizers = []string{"valkey.io/test"}
			}
			return p
		}

		p0N := mkNode(p0Node, "valkey-c-0-0-0")
		r1N := mkNode(r1, "valkey-c-0-1-0")
		state := makeState("up", "")

		// With existing synced replica 0-1 still healthy, scaling 1->0 while rolling primary 0-0 fails over first.
		healthyClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			p0N, r1N,
			mkPod("valkey-c-0-0-0", "10.0.0.1", false),
			mkPod("valkey-c-0-1-0", "10.0.0.2", false),
		).Build()
		rc := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10), Client: healthyClient, APIReader: healthyClient}

		deferred, err := rc.maybeProactiveFailoverBeforeRoll(context.Background(), zeroReplicas, state, 0, nil, p0N, nil, true, false)
		require.NoError(t, err)
		assert.Nil(t, deferred)
		require.Len(t, targets, 1)
		assert.Equal(t, "10.0.0.2", targets[0].Address, "must gracefully fail over to existing synced replica before rolling 0-0")

		// If the failover attempt fails, the roll defers with the failover error (matching main).
		targets = nil
		failErr = errors.New("CLUSTER FAILOVER timed out")
		deferred, err = rc.maybeProactiveFailoverBeforeRoll(context.Background(), zeroReplicas, state, 0, nil, p0N, nil, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RolePrimary, deferred.role)
		assert.Contains(t, deferred.cause, "CLUSTER FAILOVER timed out")

		// If 0-1's pod is already terminating, 0-0 rolls directly instead of hanging on a replica being removed.
		targets = nil
		failErr = nil
		termClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			p0N, r1N,
			mkPod("valkey-c-0-0-0", "10.0.0.1", false),
			mkPod("valkey-c-0-1-0", "10.0.0.2", true),
		).Build()
		rcTerm := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10), Client: termClient, APIReader: termClient}

		deferred, err = rcTerm.maybeProactiveFailoverBeforeRoll(context.Background(), zeroReplicas, state, 0, nil, p0N, nil, true, false)
		require.NoError(t, err)
		assert.Nil(t, deferred, "must not wait when the only replica being removed is already terminating")
		assert.Empty(t, targets)
	})

	t.Run("still defers sole synced replica when its own Generation lags ObservedGeneration from a live config edit", func(t *testing.T) {
		desired := &valkeyv1.ValkeyNode{Spec: valkeyv1.ValkeyNodeSpec{WorkloadRevision: "rev-new"}}
		p0Copy := *p0Node
		p0Copy.Generation = 1
		p0Copy.Status.ObservedGeneration = 1
		setNodeReady(&p0Copy, true)

		// 0-1 had a live-only config update (Generation 2, ObservedGeneration 1) while staying synced.
		r1Live := *r1
		r1Live.Generation = 2
		r1Live.Status.ObservedGeneration = 1
		r1Live.Spec.WorkloadRevision = "rev-old"
		setNodeReady(&r1Live, true)

		r2Syncing := *r2
		r2Syncing.Generation = 1
		r2Syncing.Status.ObservedGeneration = 1
		r2Syncing.Spec.WorkloadRevision = "rev-old"
		setNodeReady(&r2Syncing, true)

		nodes := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{p0Copy, r1Live, r2Syncing}}
		deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, makeState("up", "down"), 0, nodes, &r1Live, desired, true, false)
		require.NoError(t, err)
		require.NotNil(t, deferred)
		assert.Equal(t, RoleReplica, deferred.role, "sole synced replica must not be filtered out by its own Generation lag")
	})

	t.Run("proceeds once another replica is synced", func(t *testing.T) {
		deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, makeState("up", "up"), 0, nil, r2, nil, true, false)
		require.NoError(t, err)
		assert.Nil(t, deferred)
	})

	t.Run("proceeds for an unsynced replica so broken replicas can still roll", func(t *testing.T) {
		deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, makeState("down", "down"), 0, nil, r1, nil, true, false)
		require.NoError(t, err)
		assert.Nil(t, deferred)

		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, makeState("down", "up"), 0, nil, r1, nil, true, false)
		require.NoError(t, err)
		assert.Nil(t, deferred)
	})

	t.Run("proceeds when replicasPerShard == 1, not rolling, or pastUnschedulable", func(t *testing.T) {
		deferred, err := r.maybeProactiveFailoverBeforeRoll(context.Background(), oneReplica, makeState("", "up"), 0, nil, r2, nil, true, false)
		require.NoError(t, err)
		assert.Nil(t, deferred)

		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, makeState("", "up"), 0, nil, r2, nil, false, false)
		require.NoError(t, err)
		assert.Nil(t, deferred)

		deferred, err = r.maybeProactiveFailoverBeforeRoll(context.Background(), twoReplicas, makeState("", "up"), 0, nil, r2, nil, true, true)
		require.NoError(t, err)
		assert.Nil(t, deferred)
	})
}

func TestReconcileWaitsForRolledReplicaSyncBeforeNextReplica(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))
	require.NoError(t, valkeyv1.AddToScheme(scheme))

	newRollFixture := func(t *testing.T, initialReplicas, desiredReplicas int32, initialImage, desiredImage string) (*ValkeyClusterReconciler, *valkeyv1.ValkeyCluster) {
		t.Helper()
		cluster := &valkeyv1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "c",
				Namespace:  "ns",
				UID:        "cluster-uid",
				Generation: 2,
			},
			Spec: valkeyv1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: new(initialReplicas),
				Image:            new(initialImage),
			},
		}
		r := &ValkeyClusterReconciler{
			Scheme:   scheme,
			Recorder: events.NewFakeRecorder(32),
		}
		objs := make([]client.Object, 0, 2+2*int(initialReplicas)+2)
		objs = append(objs, cluster)
		for i := range 1 + int(initialReplicas) {
			n := buildClusterValkeyNode(cluster, 0, i)
			n.Generation = 1
			require.NoError(t, controllerutil.SetControllerReference(cluster, n, scheme))
			require.NoError(t, r.setDesiredConfigRevision(ctx, n, nil, ""))
			require.NoError(t, setDesiredWorkloadRevision(n))
			podIP := fmt.Sprintf("10.0.0.%d", 1+i)
			podName := valkeyNodeResourceName(n) + "-0"
			n.Status = valkeyv1.ValkeyNodeStatus{
				ObservedGeneration: 1,
				PodIP:              podIP,
				PodName:            podName,
				ClusterNodeID:      fmt.Sprintf("n%d", i),
			}
			setNodeReady(n, true)
			objs = append(objs, n, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: cluster.Namespace},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: podIP,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  serverContainerName,
						Ready: true,
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				},
			})
		}
		cluster.Spec.ReplicasPerShard = new(desiredReplicas)
		cluster.Spec.Image = new(desiredImage)
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&valkeyv1.ValkeyCluster{}, &valkeyv1.ValkeyNode{}, &corev1.Pod{}).
			WithObjects(objs...).
			Build()
		r.Client = c
		r.APIReader = c
		return r, cluster
	}

	t.Run("a scale-out leader cannot take the missing replacement's slots", func(t *testing.T) {
		const image = "valkey/valkey:9.0.1"
		r, cluster := newRollFixture(t, 0, 0, image, image)
		r.ValkeyClients = noopRollClients{}
		cluster.Spec.Shards = 3
		require.NoError(t, r.Update(ctx, cluster))
		for _, index := range []int{1, 2} {
			node := buildClusterValkeyNode(cluster, index, 0)
			node.Spec.WorkloadRevision = "prior-revision"
			node.Status.PodIP = fmt.Sprintf("10.0.%d.1", index)
			setNodeReady(node, true)
			require.NoError(t, controllerutil.SetControllerReference(cluster, node, scheme))
			require.NoError(t, r.Create(ctx, node))
		}
		ctrlMock := gomock.NewController(t)
		leader := &valkey.NodeState{Id: "scale-out", Address: "10.0.2.1", Flags: valkey.FlagMaster,
			Client: vmock.NewClient(ctrlMock), ClusterInfo: map[string]string{"cluster_known_nodes": "2"}}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{Id: "s1", PrimaryId: "p1", Slots: []valkey.SlotsRange{{Start: 8192, End: 16383}},
				Nodes: []*valkey.NodeState{{Id: "p1", Address: "10.0.1.1", Flags: valkey.FlagMaster}}}},
			PendingNodes: []*valkey.NodeState{leader},
		}
		r.clusterStateFunc = func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState { return state }
		step := func() string {
			t.Helper()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
			require.NoError(t, err)
			next := &valkeyv1.ValkeyNode{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "c-1-0"}, next))
			return next.Spec.WorkloadRevision
		}
		// The first scrape missed the Ready replacement. No ADDSLOTSRANGE
		// should go to the only visible candidate, even with a confirmed peer.
		require.Equal(t, "prior-revision", step())
		conn := vmock.NewClient(ctrlMock)
		replacement := &valkey.NodeState{Id: "new", Address: "10.0.0.1", Flags: valkey.FlagMaster,
			Client: conn, ClusterInfo: map[string]string{"cluster_known_nodes": "3"}}
		state.PendingNodes = append(state.PendingNodes, replacement)
		conn.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "0", "8191")).Return(vmock.Result(vmock.ValkeyString("OK")))
		require.Equal(t, "prior-revision", step())
		state.PendingNodes = []*valkey.NodeState{leader}
		state.Shards = append(state.Shards, &valkey.ShardState{Id: "s0", PrimaryId: replacement.Id,
			Nodes: []*valkey.NodeState{replacement}, Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}})
		assert.NotEqual(t, "prior-revision", step())
	})

	t.Run("a roll without quorum restores slots before failing over to an excess replica", func(t *testing.T) {
		const oldImage, newImage = "valkey/valkey:9.0.0", "valkey/valkey:9.0.1"
		r, cluster := newRollFixture(t, 1, 0, oldImage, newImage)
		r.ValkeyClients = noopRollClients{}
		cluster.Spec.Shards = 3
		require.NoError(t, r.Update(ctx, cluster))
		scaleOut := buildClusterValkeyNode(cluster, 2, 0)
		scaleOut.Status.PodIP = "10.0.2.1"
		setNodeReady(scaleOut, true)
		require.NoError(t, r.Create(ctx, scaleOut))
		state := shardState("up")
		leader := &valkey.NodeState{Id: "scale-out", Address: scaleOut.Status.PodIP, Flags: valkey.FlagMaster,
			Client: vmock.NewClient(gomock.NewController(t)), ClusterInfo: map[string]string{"cluster_known_nodes": "3"}}
		state.PendingNodes = []*valkey.NodeState{leader}
		owner := state.Shards[0]
		owner.Slots[0].Start = 8192
		owner.Nodes[0].ClusterInfo["cluster_size"] = "2"
		r.clusterStateFunc = func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState { return state }
		calls, restore := stubFailoverCounter()
		t.Cleanup(restore)
		step := func() {
			t.Helper()
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
			require.NoError(t, err)
			require.NotZero(t, result.RequeueAfter)
		}

		// Only the new shard has answered. Keep the slots for shard 1
		// and keep shard 0's excess replica for the handoff.
		step()
		assert.Zero(t, *calls)
		require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "c-0-1"}, &valkeyv1.ValkeyNode{}))
		stored := &valkeyv1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
		ready := meta.FindStatusCondition(stored.Status.Conditions, valkeyv1.ConditionReady)
		require.NotNil(t, ready)
		assert.Contains(t, ready.Message, "failover quorum")

		// The replacement has joined. Give it the free range on this pass,
		// then wait for the next scrape to confirm that it owns the slots.
		replacement := buildClusterValkeyNode(cluster, 1, 0)
		replacement.Status.PodIP = "10.0.1.1"
		setNodeReady(replacement, true)
		require.NoError(t, r.Create(ctx, replacement))
		conn := vmock.NewClient(gomock.NewController(t))
		pending := &valkey.NodeState{Id: "new", Address: replacement.Status.PodIP, Flags: valkey.FlagMaster, Client: conn,
			ClusterInfo: map[string]string{"cluster_known_nodes": "3"}}
		state.PendingNodes = []*valkey.NodeState{leader, pending}
		// An unrelated unschedulable pod must not block slot assignment.
		blocked := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "blocked", Namespace: cluster.Namespace, Labels: map[string]string{LabelCluster: cluster.Name}},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
			}}},
		}
		require.NoError(t, r.Create(ctx, blocked))
		conn.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "0", "8191")).Return(vmock.Result(vmock.ValkeyString("OK")))
		step()
		assert.Zero(t, *calls)
		require.NoError(t, r.Delete(ctx, blocked))
		state.PendingNodes = []*valkey.NodeState{leader}
		state.Shards = append(state.Shards, &valkey.ShardState{Id: "s1", PrimaryId: pending.Id,
			Nodes: []*valkey.NodeState{pending}, Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}})
		step()
		assert.Equal(t, 1, *calls)
	})

	t.Run("2-replica roll holds second replica and MEETs rolled first replica until first replica syncs", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		p0Client := vmock.NewClient(mockCtrl)
		r1NewClient := vmock.NewClient(mockCtrl)

		r, cluster := newRollFixture(t, 2, 2, "valkey/valkey:9.0.0", "valkey/valkey:9.0.1")
		r.ValkeyClients = noopRollClients{}

		p0 := &valkey.NodeState{
			Id:          "n0",
			Address:     "10.0.0.1",
			Port:        DefaultPort,
			Flags:       valkey.FlagMyself | valkey.FlagMaster,
			Client:      p0Client,
			Info:        map[string]string{"role": "master"},
			ClusterInfo: map[string]string{"cluster_state": "ok", "cluster_known_nodes": "3", "cluster_size": "1"},
		}
		p0.SetClusterNodesForTesting("n0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		r1 := &valkey.NodeState{
			Id:          "n1",
			Address:     "10.0.0.2",
			Flags:       valkey.FlagMyself | valkey.FlagSlave,
			Info:        map[string]string{"role": "slave", "master_link_status": "up"},
			ClusterInfo: map[string]string{"cluster_state": "ok", "cluster_known_nodes": "3", "cluster_size": "1"},
		}
		r1.SetClusterNodesForTesting("n1 10.0.0.2:6379@16379 myself,slave n0 0 0 1 connected\n")
		r2 := &valkey.NodeState{
			Id:          "n2",
			Address:     "10.0.0.3",
			Flags:       valkey.FlagMyself | valkey.FlagSlave,
			Info:        map[string]string{"role": "slave", "master_link_status": "up"},
			ClusterInfo: map[string]string{"cluster_state": "ok", "cluster_known_nodes": "3", "cluster_size": "1"},
		}
		r2.SetClusterNodesForTesting("n2 10.0.0.3:6379@16379 myself,slave n0 0 0 1 connected\n")

		currentState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "n0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0, r1, r2},
			}},
		}
		r.clusterStateFunc = func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
			return currentState
		}

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}

		// Pass 1: both replicas are synced, so replica 0-1 rolls while 0-2 keeps data.
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		n1 := &valkeyv1.ValkeyNode{}
		n2 := &valkeyv1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 1), Namespace: cluster.Namespace}, n1))
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 2), Namespace: cluster.Namespace}, n2))
		assert.Equal(t, "valkey/valkey:9.0.1", n1.Spec.Image, "first replica must roll when second replica is synced")
		assert.Equal(t, "valkey/valkey:9.0.0", n2.Spec.Image, "only one node rolls per pass")

		// Pass 2: 0-1's replacement pod answers PING (Ready=true) but is isolated/empty in PendingNodes.
		// Replica 0-2 must NOT roll; deferRoll must MEET the new 0-1 and surface the wait message.
		n1.Status.ObservedGeneration = n1.Generation
		n1.Status.PodIP = "10.0.0.12"
		setNodeReady(n1, true)
		require.NoError(t, r.Status().Update(ctx, n1))
		p1Pod := &corev1.Pod{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: n1.Status.PodName, Namespace: cluster.Namespace}, p1Pod))
		p1Pod.Status.PodIP = "10.0.0.12"
		require.NoError(t, r.Status().Update(ctx, p1Pod))

		r1New := &valkey.NodeState{
			Id:          "n1new",
			Address:     "10.0.0.12",
			Port:        DefaultPort,
			Flags:       valkey.FlagMyself | valkey.FlagMaster,
			Client:      r1NewClient,
			Info:        map[string]string{"role": "master"},
			ClusterInfo: map[string]string{"cluster_state": "fail", "cluster_known_nodes": "1"},
		}
		r1New.SetClusterNodesForTesting("n1new 10.0.0.12:6379@16379 myself,master - 0 0 0 connected\n")
		currentState = &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "n0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0, r2},
			}},
			PendingNodes: []*valkey.NodeState{r1New},
		}
		gomock.InOrder(
			r1NewClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.12", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			r1NewClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "n0")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 2), Namespace: cluster.Namespace}, n2))
		assert.Equal(t, "valkey/valkey:9.0.0", n2.Spec.Image, "second replica must wait while first rolled replica is unattached")
		got := &valkeyv1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, valkeyv1.ReasonUpdatingNodes, ready.Reason)
		assert.Contains(t, ready.Message, "the shard has no other synced replica")

		// Pass 3: 0-1 attached and performing full sync (master_link_status=down). 0-2 must still wait.
		r1Syncing := &valkey.NodeState{
			Id:          "n1new",
			Address:     "10.0.0.12",
			Flags:       valkey.FlagMyself | valkey.FlagSlave,
			Info:        map[string]string{"role": "slave", "master_link_status": "down", "master_sync_in_progress": "1"},
			ClusterInfo: map[string]string{"cluster_state": "ok", "cluster_known_nodes": "3", "cluster_size": "1"},
		}
		r1Syncing.SetClusterNodesForTesting("n1new 10.0.0.12:6379@16379 myself,slave n0 0 0 1 connected\n")
		currentState = &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "n0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0, r1Syncing, r2},
			}},
		}
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 2), Namespace: cluster.Namespace}, n2))
		assert.Equal(t, "valkey/valkey:9.0.0", n2.Spec.Image, "second replica must wait while first rolled replica is mid-sync")

		// Pass 4: 0-1 finishes sync (master_link_status=up). 0-2 may now roll.
		r1Syncing.Info["master_link_status"] = "up"
		r1Syncing.Info["master_sync_in_progress"] = "0"
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 2), Namespace: cluster.Namespace}, n2))
		assert.Equal(t, "valkey/valkey:9.0.1", n2.Spec.Image, "second replica must roll once first rolled replica is synced")

		// Pass 5: 0-2's replacement pod is Ready (empty in PendingNodes). Primary 0-0 must NOT
		// fail over to 0-1 yet; deferRoll must MEET and REPLICATE 0-2 first.
		origFailover := proactiveFailoverFn
		t.Cleanup(func() { proactiveFailoverFn = origFailover })
		failoverCalls := 0
		proactiveFailoverFn = func(context.Context, events.EventRecorder, *valkeyv1.ValkeyCluster, *valkey.ShardState, []*valkey.NodeState) error {
			failoverCalls++
			return nil
		}

		n2.Status.ObservedGeneration = n2.Generation
		n2.Status.PodIP = "10.0.0.13"
		setNodeReady(n2, true)
		require.NoError(t, r.Status().Update(ctx, n2))
		p2Pod := &corev1.Pod{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: n2.Status.PodName, Namespace: cluster.Namespace}, p2Pod))
		p2Pod.Status.PodIP = "10.0.0.13"
		require.NoError(t, r.Status().Update(ctx, p2Pod))

		r2NewClient := vmock.NewClient(mockCtrl)
		r2New := &valkey.NodeState{
			Id:          "n2new",
			Address:     "10.0.0.13",
			Port:        DefaultPort,
			Flags:       valkey.FlagMyself | valkey.FlagMaster,
			Client:      r2NewClient,
			Info:        map[string]string{"role": "master"},
			ClusterInfo: map[string]string{"cluster_state": "fail", "cluster_known_nodes": "1"},
		}
		r2New.SetClusterNodesForTesting("n2new 10.0.0.13:6379@16379 myself,master - 0 0 0 connected\n")
		currentState = &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "n0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0, r1Syncing},
			}},
			PendingNodes: []*valkey.NodeState{r2New},
		}
		gomock.InOrder(
			r2NewClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.13", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			r2NewClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "n0")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		n0 := &valkeyv1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 0), Namespace: cluster.Namespace}, n0))
		assert.Equal(t, "valkey/valkey:9.0.0", n0.Spec.Image, "primary must wait while second rolled replica is unsynced")
		assert.Zero(t, failoverCalls, "must not fail over primary while only 1 replica is synced")
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		ready = meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, valkeyv1.ReasonUpdatingNodes, ready.Reason)
		assert.Contains(t, ready.Message, "the shard has only 1 synced replica")

		// Pass 6: once 0-2 finishes sync, primary 0-0 fails over and rolls.
		r2Synced := &valkey.NodeState{
			Id:          "n2new",
			Address:     "10.0.0.13",
			Flags:       valkey.FlagMyself | valkey.FlagSlave,
			Info:        map[string]string{"role": "slave", "master_link_status": "up"},
			ClusterInfo: map[string]string{"cluster_state": "ok", "cluster_known_nodes": "3", "cluster_size": "1"},
		}
		r2Synced.SetClusterNodesForTesting("n2new 10.0.0.13:6379@16379 myself,slave n0 0 0 1 connected\n")
		currentState = &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "n0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0, r1Syncing, r2Synced},
			}},
		}
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 0), Namespace: cluster.Namespace}, n0))
		assert.Equal(t, "valkey/valkey:9.0.1", n0.Spec.Image, "primary must roll once both replicas are synced")
		assert.Equal(t, 1, failoverCalls)
	})

	t.Run("3-replica deferred replica still runs deferRoll for pending third replica when second replica is not ready", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		p0Client := vmock.NewClient(mockCtrl)
		r3Client := vmock.NewClient(mockCtrl)

		r, cluster := newRollFixture(t, 3, 3, "valkey/valkey:9.0.0", "valkey/valkey:9.0.1")
		r.ValkeyClients = noopRollClients{}

		// 0-2 is already on the desired image but NotReady (returns nodeRequeued); 0-3 is Ready and pending MEET/REPLICATE.
		n2 := &valkeyv1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 2), Namespace: cluster.Namespace}, n2))
		n2.Spec.Image = "valkey/valkey:9.0.1"
		require.NoError(t, r.setDesiredConfigRevision(ctx, n2, nil, ""))
		require.NoError(t, setDesiredWorkloadRevision(n2))
		require.NoError(t, r.Update(ctx, n2))
		n2.Status.ObservedGeneration = n2.Generation
		n2.Status.PodIP = ""
		setNodeReady(n2, false)
		require.NoError(t, r.Status().Update(ctx, n2))

		p0 := &valkey.NodeState{
			Id: "n0", Address: "10.0.0.1", Port: DefaultPort,
			Flags: valkey.FlagMyself | valkey.FlagMaster, Client: p0Client,
			Info: map[string]string{"role": "master"},
		}
		p0.SetClusterNodesForTesting("n0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		r1 := &valkey.NodeState{
			Id: "n1", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave,
			Info: map[string]string{"role": "slave", "master_link_status": "up"},
		}
		r1.SetClusterNodesForTesting("n1 10.0.0.2:6379@16379 myself,slave n0 0 0 1 connected\n")
		r3Pending := &valkey.NodeState{
			Id: "n3", Address: "10.0.0.4", Port: DefaultPort,
			Flags: valkey.FlagMyself | valkey.FlagMaster, Client: r3Client,
			Info: map[string]string{"role": "master"}, ClusterInfo: map[string]string{"cluster_known_nodes": "1"},
		}
		r3Pending.SetClusterNodesForTesting("n3 10.0.0.4:6379@16379 myself,master - 0 0 0 connected\n")

		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "n0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0, r1},
			}},
			PendingNodes: []*valkey.NodeState{r3Pending},
		}
		nodes := &valkeyv1.ValkeyNodeList{}
		require.NoError(t, r.List(ctx, nodes, client.InNamespace(cluster.Namespace)))

		gomock.InOrder(
			r3Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.4", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			r3Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "n0")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		requeue, err := r.reconcileValkeyNodes(ctx, cluster, nodes, state, "")
		assert.True(t, requeue)
		var deferred *rollDeferredError
		require.ErrorAs(t, err, &deferred)
		assert.Equal(t, RoleReplica, deferred.role)
	})

	t.Run("simultaneous replicasPerShard 1->2 scale-out and image roll creates new replica without rolling sole synced replica or primary", func(t *testing.T) {
		r, cluster := newRollFixture(t, 1, 2, "valkey/valkey:9.0.0", "valkey/valkey:9.0.1")
		r.ValkeyClients = noopRollClients{}

		p0 := &valkey.NodeState{
			Id: "n0", Address: "10.0.0.1", Flags: valkey.FlagMyself | valkey.FlagMaster,
			Info: map[string]string{"role": "master"},
		}
		p0.SetClusterNodesForTesting("n0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		r1 := &valkey.NodeState{
			Id: "n1", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave,
			Info: map[string]string{"role": "slave", "master_link_status": "up"},
		}
		r1.SetClusterNodesForTesting("n1 10.0.0.2:6379@16379 myself,slave n0 0 0 1 connected\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "n0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0, r1},
			}},
		}
		nodes := &valkeyv1.ValkeyNodeList{}
		require.NoError(t, r.List(ctx, nodes, client.InNamespace(cluster.Namespace)))

		requeue, err := r.reconcileValkeyNodes(ctx, cluster, nodes, state, "")
		assert.True(t, requeue)
		var deferred *rollDeferredError
		require.ErrorAs(t, err, &deferred)
		assert.Equal(t, RoleReplica, deferred.role)

		// New replica 0-2 must have been created, while 0-1 and primary 0-0 stay on the old image.
		n0 := &valkeyv1.ValkeyNode{}
		n1 := &valkeyv1.ValkeyNode{}
		n2 := &valkeyv1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 0), Namespace: cluster.Namespace}, n0))
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 1), Namespace: cluster.Namespace}, n1))
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 2), Namespace: cluster.Namespace}, n2))
		assert.Equal(t, "valkey/valkey:9.0.0", n0.Spec.Image, "primary must not roll while replica roll is deferred")
		assert.Equal(t, "valkey/valkey:9.0.0", n1.Spec.Image, "sole synced replica must wait for new replica 0-2 to sync")
		assert.Equal(t, "valkey/valkey:9.0.1", n2.Spec.Image, "missing replica 0-2 must still be created to break deadlock")
	})

	t.Run("unschedulable second replica surfaces PodUnschedulable instead of hiding behind replica wait", func(t *testing.T) {
		r, cluster := newRollFixture(t, 2, 2, "valkey/valkey:9.0.0", "valkey/valkey:9.0.1")

		// 0-2 is already on the desired spec, NotReady, and its pod is Unschedulable.
		n2 := &valkeyv1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 2), Namespace: cluster.Namespace}, n2))
		n2.Spec.Image = "valkey/valkey:9.0.1"
		require.NoError(t, r.setDesiredConfigRevision(ctx, n2, nil, ""))
		require.NoError(t, setDesiredWorkloadRevision(n2))
		require.NoError(t, r.Update(ctx, n2))
		n2.Status.ObservedGeneration = n2.Generation
		n2.Status.PodIP = ""
		setNodeReady(n2, false)
		require.NoError(t, r.Status().Update(ctx, n2))
		unschedPod := &corev1.Pod{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: n2.Status.PodName, Namespace: cluster.Namespace}, unschedPod))
		unschedPod.Status = corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type:    corev1.PodScheduled,
				Status:  corev1.ConditionFalse,
				Reason:  corev1.PodReasonUnschedulable,
				Message: "0/2 nodes are available: insufficient memory",
			}},
		}
		require.NoError(t, r.Status().Update(ctx, unschedPod))

		p0 := &valkey.NodeState{
			Id: "n0", Address: "10.0.0.1", Flags: valkey.FlagMyself | valkey.FlagMaster,
			Info: map[string]string{"role": "master"},
		}
		p0.SetClusterNodesForTesting("n0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		r1 := &valkey.NodeState{
			Id: "n1", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave,
			Info: map[string]string{"role": "slave", "master_link_status": "up"},
		}
		r1.SetClusterNodesForTesting("n1 10.0.0.2:6379@16379 myself,slave n0 0 0 1 connected\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "n0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0, r1},
			}},
		}
		nodes := &valkeyv1.ValkeyNodeList{}
		require.NoError(t, r.List(ctx, nodes, client.InNamespace(cluster.Namespace)))

		requeue, err := r.reconcileValkeyNodes(ctx, cluster, nodes, state, "")
		assert.False(t, requeue)
		assert.ErrorIs(t, err, errRollHeldUnschedulable)
	})

	t.Run("does not overlap replica rolls if deferred sibling's link recovers before its pod is replaced", func(t *testing.T) {
		r, cluster := newRollFixture(t, 2, 2, "valkey/valkey:9.0.0", "valkey/valkey:9.0.1")
		r.ValkeyClients = noopRollClients{}

		p0 := &valkey.NodeState{
			Id: "n0", Address: "10.0.0.1", Flags: valkey.FlagMyself | valkey.FlagMaster,
			Info:        map[string]string{"role": "master"},
			ClusterInfo: map[string]string{"cluster_state": "ok", "cluster_known_nodes": "3", "cluster_size": "1"},
		}
		p0.SetClusterNodesForTesting("n0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		r1 := &valkey.NodeState{
			Id: "n1", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave,
			Info:        map[string]string{"role": "slave", "master_link_status": "up"},
			ClusterInfo: map[string]string{"cluster_state": "ok", "cluster_known_nodes": "3", "cluster_size": "1"},
		}
		r1.SetClusterNodesForTesting("n1 10.0.0.2:6379@16379 myself,slave n0 0 0 1 connected\n")
		r2 := &valkey.NodeState{
			Id: "n2", Address: "10.0.0.3", Flags: valkey.FlagMyself | valkey.FlagSlave,
			Info:        map[string]string{"role": "slave", "master_link_status": "down"},
			ClusterInfo: map[string]string{"cluster_state": "ok", "cluster_known_nodes": "3", "cluster_size": "1"},
		}
		r2.SetClusterNodesForTesting("n2 10.0.0.3:6379@16379 myself,slave n0 0 0 1 connected\n")

		currentState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "n0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0, r1, r2},
			}},
		}
		r.clusterStateFunc = func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
			return currentState
		}

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}

		// Pass 1: 0-1 is sole synced replica (deferred), walk continues and authorizes 0-2's roll.
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		n1 := &valkeyv1.ValkeyNode{}
		n2 := &valkeyv1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 1), Namespace: cluster.Namespace}, n1))
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 2), Namespace: cluster.Namespace}, n2))
		assert.Equal(t, "valkey/valkey:9.0.0", n1.Spec.Image)
		assert.Equal(t, "valkey/valkey:9.0.1", n2.Spec.Image)
		// Simulate API server incrementing metadata.generation on the spec update.
		n2.Generation = 2
		require.NoError(t, r.Update(ctx, n2))

		// Pass 2: 0-2's old pod recovers master_link_status=up before replacement (ObservedGeneration still 1).
		// 0-1 must NOT roll concurrently with 0-2.
		r2.Info["master_link_status"] = "up"
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 1), Namespace: cluster.Namespace}, n1))
		assert.Equal(t, "valkey/valkey:9.0.0", n1.Spec.Image, "0-1 must not roll while 0-2's spec update is unobserved")

		// Pass 3: ValkeyNode observes gen 2 and marks Ready=False while workload is replacing old pod.
		n2.Status.ObservedGeneration = 2
		setNodeReady(n2, false)
		require.NoError(t, r.Status().Update(ctx, n2))
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 1), Namespace: cluster.Namespace}, n1))
		assert.Equal(t, "valkey/valkey:9.0.0", n1.Spec.Image, "0-1 must not roll while 0-2's workload rollout is still in flight")

		// Pass 4: 0-2's replacement pod finishes rollout (Ready=True) and rejoins sync; 0-1 may now roll.
		setNodeReady(n2, true)
		require.NoError(t, r.Status().Update(ctx, n2))
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: valkeyNodeName(cluster.Name, 0, 1), Namespace: cluster.Namespace}, n1))
		assert.Equal(t, "valkey/valkey:9.0.1", n1.Spec.Image, "0-1 must roll once 0-2's rollout is complete and synced")
	})
}

type noopRollClients struct{}

func (noopRollClients) ForCluster(context.Context, *valkeyv1.ValkeyCluster) (valkey.DialFunc, error) {
	return func(context.Context, string) (vclient.Client, error) { return nil, nil }, nil
}

func (noopRollClients) ForNode(context.Context, *valkeyv1.ValkeyNode) (vclient.Client, error) {
	return nil, nil
}
