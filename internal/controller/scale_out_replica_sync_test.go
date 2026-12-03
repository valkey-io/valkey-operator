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
	"strconv"
	"strings"
	"testing"
	"time"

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
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

func scaleOutNode(shard, idx int, ip string) valkeyiov1alpha1.ValkeyNode {
	return valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("rc-%d-%d", shard, idx),
			Namespace: "ns",
			Labels: map[string]string{
				LabelCluster:    "rc",
				LabelShardIndex: strconv.Itoa(shard),
				LabelNodeIndex:  strconv.Itoa(idx),
			},
		},
		Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: ip},
	}
}

func TestReplicatePendingReplicasAttachesToSlotlessScaleOutPrimary(t *testing.T) {
	ctrl := gomock.NewController(t)
	replicaClient := vmock.NewClient(ctrl)
	replicaClient.EXPECT().
		Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "p1")).
		Return(vmock.Result(vmock.ValkeyString("OK")))

	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		scaleOutNode(0, 0, "10.0.0.1"),
		scaleOutNode(0, 1, "10.0.0.2"),
		scaleOutNode(1, 0, "10.0.1.1"),
		scaleOutNode(1, 1, "10.0.1.2"),
	}}
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{{
			Id:        "s0",
			PrimaryId: "p0",
			Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
			Nodes: []*valkey.NodeState{
				{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster},
				{Id: "r0", Address: "10.0.0.2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
			},
		}},
		PendingNodes: []*valkey.NodeState{
			{Id: "p1", Address: "10.0.1.1", Flags: valkey.FlagMaster, ClusterInfo: map[string]string{"cluster_known_nodes": "4"}},
			{Id: "r1", Address: "10.0.1.2", Flags: valkey.FlagMaster, ClusterInfo: map[string]string{"cluster_known_nodes": "4"}, Client: replicaClient},
		},
	}

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 2, ReplicasPerShard: 1}}

	replicated, err := r.replicatePendingReplicas(context.Background(), cluster, state, nodes)
	require.NoError(t, err)
	assert.Equal(t, 1, replicated)
}

func TestReplicatePendingReplicasSkipsPendingPrimaryWhileSlotsUnassigned(t *testing.T) {
	// During initial cluster creation (or when slots are unassigned), replicas
	// wait for Phase 2 to assign slots rather than attaching to a slot-less
	// pending primary and moving it out of PendingNodes.
	ctrl := gomock.NewController(t)
	replicaClient := vmock.NewClient(ctrl) // no Do expected

	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		scaleOutNode(0, 0, "10.0.0.1"),
		scaleOutNode(0, 1, "10.0.0.2"),
	}}
	state := &valkey.ClusterState{
		PendingNodes: []*valkey.NodeState{
			{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster, ClusterInfo: map[string]string{"cluster_known_nodes": "2"}},
			{Id: "r0", Address: "10.0.0.2", Flags: valkey.FlagMaster, ClusterInfo: map[string]string{"cluster_known_nodes": "2"}, Client: replicaClient},
		},
	}

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: 1}}

	replicated, err := r.replicatePendingReplicas(context.Background(), cluster, state, nodes)
	require.NoError(t, err)
	assert.Equal(t, 0, replicated)
}

func TestReplicatePendingReplicasAttachesSecondReplicaToAdoptedSlotlessPrimary(t *testing.T) {
	// Once the first replica attaches, adoptDrainedPrimaries moves the slot-less
	// scale-out primary into state.Shards. A second replica (replicasPerShard=2)
	// must still find that primary via findShardPrimary.
	ctrl := gomock.NewController(t)
	replica2Client := vmock.NewClient(ctrl)
	replica2Client.EXPECT().
		Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "p1")).
		Return(vmock.Result(vmock.ValkeyString("OK")))

	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		scaleOutNode(0, 0, "10.0.0.1"),
		scaleOutNode(1, 0, "10.0.1.1"),
		scaleOutNode(1, 1, "10.0.1.2"),
		scaleOutNode(1, 2, "10.0.1.3"),
	}}
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{
				Id:        "s0",
				PrimaryId: "p0",
				Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes:     []*valkey.NodeState{{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}},
			},
			{
				Id:        "s1",
				PrimaryId: "p1",
				Nodes: []*valkey.NodeState{
					{Id: "p1", Address: "10.0.1.1", Flags: valkey.FlagMaster},
					{Id: "r1", Address: "10.0.1.2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "down"}},
				},
			},
		},
		PendingNodes: []*valkey.NodeState{
			{Id: "r2", Address: "10.0.1.3", Flags: valkey.FlagMaster, ClusterInfo: map[string]string{"cluster_known_nodes": "4"}, Client: replica2Client},
		},
	}

	assert.Equal(t, 0, primaryNodeIndexForShard(1, 3, nodes, state), "an adopted slot-less primary is identifiable for node ordering")

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 2, ReplicasPerShard: 2}}

	replicated, err := r.replicatePendingReplicas(context.Background(), cluster, state, nodes)
	require.NoError(t, err)
	assert.Equal(t, 1, replicated)
}

func TestReplicatePendingReplicasReattachesZeroSlotOrphan(t *testing.T) {
	// If a new slot-less scale-out primary pod is deleted and recreated with a
	// new node ID while its replica already followed the old ID, re-attaching
	// directly avoids waiting for FAIL promotion and a 0-slot failover election.
	// With all slots owned by other shards, replicatePendingReplicas re-attaches
	// the replica to the replacement primary.
	ctrl := gomock.NewController(t)
	replicaClient := vmock.NewClient(ctrl)
	replicaClient.EXPECT().
		Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "p1-new")).
		Return(vmock.Result(vmock.ValkeyString("OK")))

	replica := &valkey.NodeState{
		Id:      "r1",
		Address: "10.0.1.2",
		Flags:   valkey.FlagMyself | valkey.FlagSlave,
		Info:    map[string]string{"master_link_status": "down"},
		Client:  replicaClient,
	}
	replica.SetClusterNodesForTesting("r1 10.0.1.2:6379@16379 myself,slave p1-dead 0 0 1 connected\n")

	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		scaleOutNode(0, 0, "10.0.0.1"),
		scaleOutNode(1, 0, "10.0.1.1"),
		scaleOutNode(1, 1, "10.0.1.2"),
	}}
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{
				Id:        "s0",
				PrimaryId: "p0",
				Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes:     []*valkey.NodeState{{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}},
			},
			{
				Id:    "s1",
				Nodes: []*valkey.NodeState{replica},
			},
		},
		PendingNodes: []*valkey.NodeState{
			{Id: "p1-new", Address: "10.0.1.1", Flags: valkey.FlagMaster, ClusterInfo: map[string]string{"cluster_known_nodes": "3"}},
		},
	}

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 2, ReplicasPerShard: 1}}

	replicated, err := r.replicatePendingReplicas(context.Background(), cluster, state, nodes)
	require.NoError(t, err)
	assert.Equal(t, 1, replicated)
}

func TestDrainExcessShardsSkipsDestinationWithoutSyncedReplicas(t *testing.T) {
	// Scale-out cut short: shards 0, 1, 2 are in-spec and shard 3 is excess.
	// Shard 2 is a new slot-less primary whose replica has not attached/synced
	// yet; shard 0 has a synced replica. Drain must not target shard 2 and
	// must drain into shard 0 instead.
	server := newMigrationStateServer(t, func() [][]string { return nil })
	srcNode := scriptedSrcNode(t, server, "p3")
	srcNode.Flags = valkey.FlagMaster
	srcNode.SetClusterNodesForTesting(
		"p3 " + srcNode.Address + ":6379@16379 myself,master - 0 0 1 connected 8192-16383\n" +
			"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n" +
			"p2 10.0.2.1:6379@16379 master - 0 0 1 connected\n")

	p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}
	p0.SetClusterNodesForTesting(
		"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
			"p3 " + srcNode.Address + ":6379@16379 master - 0 0 1 connected 8192-16383\n")
	r0 := &valkey.NodeState{Id: "r0", Address: "10.0.0.2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}}
	r0.SetClusterNodesForTesting("r0 10.0.0.2:6379@16379 myself,slave p0 0 0 1 connected\n")

	p2 := &valkey.NodeState{Id: "p2", Address: "10.0.2.1", Flags: valkey.FlagMaster}
	p2.SetClusterNodesForTesting(
		"p2 10.0.2.1:6379@16379 myself,master - 0 0 1 connected\n" +
			"p3 " + srcNode.Address + ":6379@16379 master - 0 0 1 connected 8192-16383\n")

	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		scaleOutNode(0, 0, "10.0.0.1"),
		scaleOutNode(0, 1, "10.0.0.2"),
		scaleOutNode(2, 0, "10.0.2.1"),
		scaleOutNode(3, 0, srcNode.Address),
	}}
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{p0, r0}},
			{Id: "s3", PrimaryId: "p3", Slots: []valkey.SlotsRange{{Start: 8192, End: 16383}}, Nodes: []*valkey.NodeState{srcNode}},
		},
		PendingNodes: []*valkey.NodeState{p2},
	}

	cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: 1}}
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

	drained, err := r.drainExcessShards(context.Background(), cluster, state, nodes)
	require.NoError(t, err)
	assert.True(t, drained)

	var migrateCmd []string
	for _, cmd := range server.commands() {
		if len(cmd) >= 2 && strings.EqualFold(cmd[0], "CLUSTER") && strings.EqualFold(cmd[1], "MIGRATESLOTS") {
			migrateCmd = cmd
		}
	}
	require.NotEmpty(t, migrateCmd, "expected MIGRATESLOTS to a ready destination")
	assert.Contains(t, migrateCmd, "p0", "drain must go to ready shard 0, not replica-less shard 2")
	assert.NotContains(t, migrateCmd, "p2")
}

func TestDrainExcessShardsWaitsWhenOnlyDestinationLacksSyncedReplica(t *testing.T) {
	for name, buildDst := range map[string]func(srcAddr string) (*valkey.ShardState, *valkey.NodeState){
		"no replica attached yet": func(srcAddr string) (*valkey.ShardState, *valkey.NodeState) {
			p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}
			p0.SetClusterNodesForTesting(
				"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n" +
					"p1 " + srcAddr + ":6379@16379 master - 0 0 1 connected 0-16383\n")
			return nil, p0
		},
		"replica link still down": func(srcAddr string) (*valkey.ShardState, *valkey.NodeState) {
			p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}
			p0.SetClusterNodesForTesting(
				"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n" +
					"p1 " + srcAddr + ":6379@16379 master - 0 0 1 connected 0-16383\n")
			r0 := &valkey.NodeState{Id: "r0", Address: "10.0.0.2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "down"}}
			r0.SetClusterNodesForTesting("r0 10.0.0.2:6379@16379 myself,slave p0 0 0 1 connected\n")
			return &valkey.ShardState{Id: "s0", PrimaryId: "p0", Nodes: []*valkey.NodeState{p0, r0}}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newMigrationStateServer(t, func() [][]string { return nil })
			srcNode := scriptedSrcNode(t, server, "p1")
			srcNode.Flags = valkey.FlagMaster
			srcNode.SetClusterNodesForTesting(
				"p1 " + srcNode.Address + ":6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
					"p0 10.0.0.1:6379@16379 master - 0 0 1 connected\n")

			dstShard, dstPending := buildDst(srcNode.Address)
			state := &valkey.ClusterState{
				Shards: []*valkey.ShardState{
					{Id: "s1", PrimaryId: "p1", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}}, Nodes: []*valkey.NodeState{srcNode}},
				},
			}
			if dstShard != nil {
				state.Shards = append(state.Shards, dstShard)
			}
			if dstPending != nil {
				state.PendingNodes = []*valkey.NodeState{dstPending}
			}

			nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
				scaleOutNode(0, 0, "10.0.0.1"),
				scaleOutNode(0, 1, "10.0.0.2"),
				scaleOutNode(1, 0, srcNode.Address),
			}}
			cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: 1}}
			recorder := events.NewFakeRecorder(16)
			r := &ValkeyClusterReconciler{Recorder: recorder}

			drained, err := r.drainExcessShards(context.Background(), cluster, state, nodes)
			assert.False(t, drained)
			assert.ErrorIs(t, err, errDrainDestinationsNotSynced, "waiting for destination replicas must report a distinct wait instead of failing or claiming slots are moving")
			assert.False(t, sentMigrateSlots(server), "no MIGRATESLOTS before the destination replica has synced")

			res, handled := r.handleScaleIn(context.Background(), cluster, state, nodes)
			assert.True(t, handled)
			assert.Equal(t, 2*time.Second, res.RequeueAfter)
			assert.Empty(t, recorder.Events, "waiting on destination replicas must not emit DrainFailed")
			ready := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Equal(t, valkeyiov1alpha1.ReasonReconciling, ready.Reason)
			assert.Equal(t, "Waiting for drain destination replicas to sync with primary", ready.Message)
			progressing := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
			require.NotNil(t, progressing)
			assert.Equal(t, metav1.ConditionTrue, progressing.Status)
			assert.Equal(t, valkeyiov1alpha1.ReasonReconciling, progressing.Reason)
			assert.Equal(t, "Waiting for destination replica sync", progressing.Message)
			assert.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded))
		})
	}
}

func TestReconcileScaleOutWaitsForReplicaSyncBeforeRebalance(t *testing.T) {
	// Through the full Reconcile loop: scaling 1 -> 2 shards with
	// replicasPerShard: 1 must not send MIGRATESLOTS onto the new primary
	// while it has no replica yet or while its replica is still syncing, and
	// must start migrating once the replica's link is up.
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "rc", Namespace: "ns", UID: "uid-rc"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           2,
			ReplicasPerShard: 1,
			Image:            "valkey/valkey:9.0.0",
			WorkloadType:     valkeyiov1alpha1.WorkloadTypeStatefulSet,
		},
	}

	server := newMigrationStateServer(t, func() [][]string { return nil })
	srcNode := scriptedSrcNode(t, server, "p0")
	srcNode.Flags = valkey.FlagMaster
	srcNode.SetClusterNodesForTesting(
		"p0 " + srcNode.Address + ":6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
			"r0 10.0.0.2:6379@16379 slave p0 0 0 1 connected\n" +
			"p1 10.0.1.1:6379@16379 master - 0 0 2 connected\n")

	r0 := &valkey.NodeState{Id: "r0", Address: "10.0.0.2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}}
	r0.SetClusterNodesForTesting("r0 10.0.0.2:6379@16379 myself,slave p0 0 0 1 connected\n")
	p1 := &valkey.NodeState{Id: "p1", Address: "10.0.1.1", Flags: valkey.FlagMaster, ClusterInfo: map[string]string{"cluster_known_nodes": "4"}}
	p1.SetClusterNodesForTesting(
		"p1 10.0.1.1:6379@16379 myself,master - 0 0 2 connected\n" +
			"p0 " + srcNode.Address + ":6379@16379 master - 0 0 1 connected 0-16383\n")

	ips := [2][2]string{{srcNode.Address, "10.0.0.2"}, {"10.0.1.1", "10.0.1.2"}}
	objects := make([]client.Object, 0, 5)
	objects = append(objects, cluster)
	for shard := range 2 {
		for index := range 2 {
			node := buildClusterValkeyNode(cluster, shard, index)
			node.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node))
			require.NoError(t, setDesiredWorkloadRevision(node))
			require.NoError(t, controllerutil.SetControllerReference(cluster, node, scheme))
			node.Status.Ready = true
			node.Status.PodIP = ips[shard][index]
			objects = append(objects, node)
		}
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).Build()
	pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
		return nil, errors.New("unexpected live dial")
	})
	t.Cleanup(pool.Close)

	var currentState *valkey.ClusterState
	r := &ValkeyClusterReconciler{
		Client:        cl,
		APIReader:     cl,
		Scheme:        scheme,
		Recorder:      events.NewFakeRecorder(64),
		ValkeyClients: NewClientProvider(cl, cl, pool),
		clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			return currentState
		},
	}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

	// 1. New primary p1 is pending with no replica attached yet: Reconcile
	// must hold at MissingReplicas and send no MIGRATESLOTS.
	currentState = &valkey.ClusterState{
		Shards: []*valkey.ShardState{{
			Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
			Nodes: []*valkey.NodeState{srcNode, r0},
		}},
		PendingNodes: []*valkey.NodeState{p1},
	}
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	assert.False(t, sentMigrateSlots(server), "must not rebalance onto a new primary with no replica")
	gotCluster := &valkeyiov1alpha1.ValkeyCluster{}
	require.NoError(t, cl.Get(context.Background(), req.NamespacedName, gotCluster))
	ready := meta.FindStatusCondition(gotCluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, valkeyiov1alpha1.ReasonMissingReplicas, ready.Reason)

	// 2. Replica r1 attached to p1 (adopted into state.Shards) but its first
	// sync is still in progress: Reconcile must wait for sync and send no
	// MIGRATESLOTS.
	r1 := &valkey.NodeState{Id: "r1", Address: "10.0.1.2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "down"}}
	currentState = &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{srcNode, r0},
			},
			{
				Id: "s1", PrimaryId: "p1",
				Nodes: []*valkey.NodeState{p1, r1},
			},
		},
	}
	res, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	assert.False(t, sentMigrateSlots(server), "must not rebalance onto a new primary whose replica has not finished its first sync")

	// 3. Replica r1 finished its first full sync (master_link_status:up):
	// Reconcile now issues MIGRATESLOTS onto p1.
	r1.Info["master_link_status"] = "up"
	res, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	assert.True(t, sentMigrateSlots(server), "rebalance must start once the new primary's replica is in sync")
}

func TestReattachZeroSlotOrphansAfterReplacementPrimaryAdopted(t *testing.T) {
	// With two replicas, the first replica may attach to the replacement 0-slot
	// primary while the second still lags in gossip. On the next scrape, the
	// replacement primary has been adopted into state.Shards and PendingNodes
	// is empty. Reconcile must still reach reattachZeroSlotOrphans and repair
	// the second orphan so scale-out does not stall waiting for it.
	ctrl := gomock.NewController(t)
	orphan2Client := vmock.NewClient(ctrl)
	orphan2Client.EXPECT().
		Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "new-p1")).
		Return(vmock.Result(vmock.ValkeyString("OK")))

	orphan2 := &valkey.NodeState{
		Id:      "r1b",
		Address: "10.0.1.3",
		Flags:   valkey.FlagSlave,
		Client:  orphan2Client,
	}
	orphan2.SetClusterNodesForTesting("r1b 10.0.1.3:6379@16379 myself,slave dead-p1 0 0 1 connected\n")

	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "rc", Namespace: "ns", UID: "uid-rc"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           2,
			ReplicasPerShard: 2,
			Image:            "valkey/valkey:9.0.0",
			WorkloadType:     valkeyiov1alpha1.WorkloadTypeStatefulSet,
		},
	}

	ips := [2][3]string{
		{"10.0.0.1", "10.0.0.2", "10.0.0.3"},
		{"10.0.1.1", "10.0.1.2", "10.0.1.3"},
	}
	objects := make([]client.Object, 0, 7)
	objects = append(objects, cluster)
	for shard := range 2 {
		for index := range 3 {
			node := buildClusterValkeyNode(cluster, shard, index)
			node.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node))
			require.NoError(t, setDesiredWorkloadRevision(node))
			require.NoError(t, controllerutil.SetControllerReference(cluster, node, scheme))
			node.Status.Ready = true
			node.Status.PodIP = ips[shard][index]
			objects = append(objects, node)
		}
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).Build()
	pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
		return nil, errors.New("unexpected live dial")
	})
	t.Cleanup(pool.Close)

	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{
					{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster},
					{Id: "r0a", Address: "10.0.0.2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
					{Id: "r0b", Address: "10.0.0.3", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
				},
			},
			{
				// Replacement primary already adopted into state.Shards because r1a attached.
				Id: "s1-new", PrimaryId: "new-p1",
				Nodes: []*valkey.NodeState{
					{Id: "new-p1", Address: "10.0.1.1", Flags: valkey.FlagMaster},
					{Id: "r1a", Address: "10.0.1.2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
				},
			},
			{
				// Remaining orphan still following dead-p1; PendingNodes is empty.
				Id: "s1-old", PrimaryId: "dead-p1",
				Nodes: []*valkey.NodeState{orphan2},
			},
		},
	}

	r := &ValkeyClusterReconciler{
		Client:        cl,
		APIReader:     cl,
		Scheme:        scheme,
		Recorder:      events.NewFakeRecorder(16),
		ValkeyClients: NewClientProvider(cl, cl, pool),
		clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			return state
		},
	}

	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
}

func TestDrainExcessShardsIgnoresUnsyncedRemovedReplicas(t *testing.T) {
	// Scaling down both shards (2 -> 1) and replicas (2 -> 1) at once: kept
	// shard 0 already has 1 synced replica (meeting the new ReplicasPerShard=1)
	// plus an excess replica whose link is down waiting to be deleted after the
	// drain. drainExcessShards must not stall on that excess replica.
	server := newMigrationStateServer(t, func() [][]string { return nil })
	srcNode := scriptedSrcNode(t, server, "p1")
	srcNode.Flags = valkey.FlagMaster
	srcNode.SetClusterNodesForTesting(
		"p1 " + srcNode.Address + ":6379@16379 myself,master - 0 0 2 connected 8192-16383\n" +
			"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n")

	dstNode := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}
	dstNode.SetClusterNodesForTesting(
		"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
			"p1 " + srcNode.Address + ":6379@16379 master - 0 0 2 connected 8192-16383\n")

	keptReplica := &valkey.NodeState{
		Id: "r0a", Address: "10.0.0.2", Flags: valkey.FlagSlave,
		Info: map[string]string{"master_link_status": "up"},
	}
	keptReplica.SetClusterNodesForTesting("r0a 10.0.0.2:6379@16379 myself,slave p0 0 0 1 connected\n")
	excessBrokenReplica := &valkey.NodeState{
		Id: "r0b", Address: "10.0.0.3", Flags: valkey.FlagSlave,
		Info: map[string]string{"master_link_status": "down"},
	}

	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}},
				Nodes: []*valkey.NodeState{dstNode, keptReplica, excessBrokenReplica},
			},
			{
				Id: "s1", PrimaryId: "p1", Slots: []valkey.SlotsRange{{Start: 8192, End: 16383}},
				Nodes: []*valkey.NodeState{srcNode},
			},
		},
	}
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		scaleOutNode(0, 0, "10.0.0.1"),
		scaleOutNode(0, 1, "10.0.0.2"),
		scaleOutNode(0, 2, "10.0.0.3"),
		scaleOutNode(1, 0, srcNode.Address),
	}}
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "rc", Namespace: "ns"},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: 1},
	}
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

	drained, err := r.drainExcessShards(context.Background(), cluster, state, nodes)
	require.NoError(t, err)
	assert.True(t, drained)
	assert.True(t, sentMigrateSlots(server), "drain must proceed when required synced replicas are already present")
}

func TestShardHasSyncedKeptReplica(t *testing.T) {
	synced := func(id, addr, primaryID string) *valkey.NodeState {
		n := &valkey.NodeState{
			Id:      id,
			Address: addr,
			Flags:   valkey.FlagSlave,
			Info:    map[string]string{"master_link_status": "up"},
		}
		n.SetClusterNodesForTesting(id + " " + addr + ":6379@16379 myself,slave " + primaryID + " 0 0 1 connected\n")
		return n
	}
	unsynced := func(id, addr, primaryID string) *valkey.NodeState {
		n := &valkey.NodeState{
			Id:      id,
			Address: addr,
			Flags:   valkey.FlagSlave,
			Info:    map[string]string{"master_link_status": "down"},
		}
		n.SetClusterNodesForTesting(id + " " + addr + ":6379@16379 myself,slave " + primaryID + " 0 0 1 connected\n")
		return n
	}

	t.Run("one healthy kept synced replica is enough when requiredReplicas > 1", func(t *testing.T) {
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}
		r1 := synced("r1", "10.0.0.2", "p0")
		r2 := unsynced("r2", "10.0.0.3", "p0")
		shard := &valkey.ShardState{Id: "s0", PrimaryId: "p0", Nodes: []*valkey.NodeState{p0, r1, r2}}
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{shard}}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			scaleOutNode(0, 0, "10.0.0.1"),
			scaleOutNode(0, 1, "10.0.0.2"),
			scaleOutNode(0, 2, "10.0.0.3"),
		}}
		assert.True(t, shardHasSyncedKeptReplica(state, shard, nodes, 2))
	})

	t.Run("an excess synced replica does not satisfy the gate", func(t *testing.T) {
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}
		keptDown := unsynced("r1", "10.0.0.2", "p0")
		excessSynced := synced("r2", "10.0.0.3", "p0")
		shard := &valkey.ShardState{Id: "s0", PrimaryId: "p0", Nodes: []*valkey.NodeState{p0, keptDown, excessSynced}}
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{shard}}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			scaleOutNode(0, 0, "10.0.0.1"),
			scaleOutNode(0, 1, "10.0.0.2"),
			scaleOutNode(0, 2, "10.0.0.3"),
		}}
		assert.False(t, shardHasSyncedKeptReplica(state, shard, nodes, 1))
	})

	t.Run("a kept synced replica failed by majority does not satisfy the gate", func(t *testing.T) {
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}
		p0.SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
				"r1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected\n")
		p1 := &valkey.NodeState{Id: "p1", Address: "10.0.1.1", Flags: valkey.FlagMaster}
		p1.SetClusterNodesForTesting(
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 8192-16383\n" +
				"r1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected\n")
		r1 := synced("r1", "10.0.0.2", "p0")
		shard0 := &valkey.ShardState{Id: "s0", PrimaryId: "p0", Nodes: []*valkey.NodeState{p0, r1}}
		shard1 := &valkey.ShardState{Id: "s1", PrimaryId: "p1", Nodes: []*valkey.NodeState{p1}}
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{shard0, shard1}}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			scaleOutNode(0, 0, "10.0.0.1"),
			scaleOutNode(0, 1, "10.0.0.2"),
			scaleOutNode(1, 0, "10.0.1.1"),
		}}
		assert.False(t, shardHasSyncedKeptReplica(state, shard0, nodes, 1))
	})

	t.Run("a synced replica following a former primary does not satisfy the gate", func(t *testing.T) {
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}
		r1 := synced("r1", "10.0.0.2", "former-p0")
		shard := &valkey.ShardState{Id: "s0", PrimaryId: "p0", Nodes: []*valkey.NodeState{p0, r1}}
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{shard}}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			scaleOutNode(0, 0, "10.0.0.1"),
			scaleOutNode(0, 1, "10.0.0.2"),
		}}
		assert.False(t, shardHasSyncedKeptReplica(state, shard, nodes, 1))
	})
}
