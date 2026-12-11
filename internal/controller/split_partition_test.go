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
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

func splitClusterValkeyNode(shard, idx int, ip string) valkeyiov1alpha1.ValkeyNode {
	return valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("sp-%d-%d", shard, idx),
			Namespace: "ns",
			Labels: map[string]string{
				LabelCluster:    "sp",
				LabelShardIndex: strconv.Itoa(shard),
				LabelNodeIndex:  strconv.Itoa(idx),
			},
		},
		Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: ip},
	}
}

func TestAssignSlotsSkipsPrimaryWithOnlyHandshakePeer(t *testing.T) {
	// During initial formation, CLUSTER MEET creates a placeholder handshake
	// entry and bumps cluster_known_nodes to 2 before TCP 16379 succeeds (#700).
	// assignSlotsToPendingPrimaries must wait until at least one peer has
	// completed the handshake before assigning slots.
	ctrl := gomock.NewController(t)
	p0Client := vmock.NewClient(ctrl) // no ADDSLOTSRANGE expected while handshake is pending

	p0 := &valkey.NodeState{
		Id:          "p0",
		Address:     "10.0.0.1",
		Port:        6379,
		Flags:       valkey.FlagMaster,
		Client:      p0Client,
		ClusterInfo: map[string]string{"cluster_known_nodes": "2"},
	}
	p0.SetClusterNodesForTesting(
		"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n" +
			"hs-temp 10.0.0.2:6379@16379 handshake - 0 1732527939000 0 disconnected\n")

	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		splitClusterValkeyNode(0, 0, "10.0.0.1"),
		splitClusterValkeyNode(0, 1, "10.0.0.2"),
	}}
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sp", Namespace: "ns"},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: ptr.To[int32](1)},
	}
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

	state := &valkey.ClusterState{PendingNodes: []*valkey.NodeState{p0}}
	assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
	require.NoError(t, err)
	assert.Zero(t, assigned, "must not assign slots while the only peer is an uncompleted handshake")

	// Once the handshake finishes, the peer loses the handshake flag and slot
	// assignment proceeds.
	p0.SetClusterNodesForTesting(
		"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n" +
			"r0 10.0.0.2:6379@16379 master - 0 0 2 connected\n")
	p0Client.EXPECT().
		Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "0", "16383")).
		Return(vmock.Result(vmock.ValkeyString("OK")))

	assigned, err = r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
	require.NoError(t, err)
	assert.Equal(t, 1, assigned)
}

func TestFindMeetTargetSkipsHandshakeOnlyPendingNode(t *testing.T) {
	handshakeOnly := &valkey.NodeState{
		Id:          "p-hs",
		Address:     "10.0.0.1",
		ClusterInfo: map[string]string{"cluster_known_nodes": "2"},
	}
	handshakeOnly.SetClusterNodesForTesting(
		"p-hs 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n" +
			"hs-tmp 10.0.0.9:6379@16379 handshake - 0 1 0 disconnected\n")

	confirmed := &valkey.NodeState{
		Id:          "r-ok",
		Address:     "10.0.0.2",
		ClusterInfo: map[string]string{"cluster_known_nodes": "2"},
	}
	confirmed.SetClusterNodesForTesting(
		"r-ok 10.0.0.2:6379@16379 myself,master - 0 0 2 connected\n" +
			"r-peer 10.0.0.3:6379@16379 master - 0 0 3 connected\n")

	isolated := &valkey.NodeState{
		Id:          "iso",
		Address:     "10.0.0.4",
		ClusterInfo: map[string]string{"cluster_known_nodes": "1"},
	}

	state := &valkey.ClusterState{PendingNodes: []*valkey.NodeState{handshakeOnly, confirmed, isolated}}
	got := findMeetTarget(state, []*valkey.NodeState{isolated})
	require.NotNil(t, got)
	assert.Equal(t, "r-ok", got.Id)
}

func TestFindMeetTargetSkipsForeignLinkedPendingNode(t *testing.T) {
	foreignLinked := &valkey.NodeState{
		Id:          "p-foreign",
		Address:     "10.0.0.1",
		ClusterInfo: map[string]string{"cluster_known_nodes": "2"},
	}
	foreignLinked.SetClusterNodesForTesting(
		"p-foreign 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n" +
			"external-1 10.99.0.1:6379@16379 master - 0 0 9 connected\n")

	isolated := &valkey.NodeState{
		Id:          "iso",
		Address:     "10.0.0.2",
		ClusterInfo: map[string]string{"cluster_known_nodes": "1"},
	}

	state := &valkey.ClusterState{PendingNodes: []*valkey.NodeState{foreignLinked, isolated}}
	state.SetTargetsForTesting("10.0.0.1", "10.0.0.2")

	got := findMeetTarget(state, []*valkey.NodeState{isolated})
	require.NotNil(t, got)
	assert.Equal(t, "iso", got.Id, "must not select a pending node linked to an active external cluster as MEET target")
}

func TestReconcileMergesSplitClusterPartitions(t *testing.T) {
	// Reproduces the exact #700 split end-state through Reconcile:
	// three isolated slot-owning primaries (cluster_known_nodes=1 each) plus a
	// separate 3-node replica partition (cluster_known_nodes=3, no slots).
	// Reconcile must merge all 3 other partitions into the anchor primary via
	// bidirectional CLUSTER MEET and record a SplitPartitionsMerged event.
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sp", Namespace: "ns", UID: "uid-sp"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           3,
			ReplicasPerShard: ptr.To[int32](1),
			Image:            new("valkey/valkey:9.0.0"),
			WorkloadType:     ptr.To(valkeyiov1alpha1.WorkloadTypeStatefulSet),
		},
	}

	ips := [3][2]string{
		{"10.0.0.1", "10.0.1.1"},
		{"10.0.0.2", "10.0.1.2"},
		{"10.0.0.3", "10.0.1.3"},
	}
	objects := make([]client.Object, 0, 7)
	objects = append(objects, cluster)
	for shard := range 3 {
		for index := range 2 {
			node := buildClusterValkeyNode(cluster, shard, index)
			node.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node))
			require.NoError(t, setDesiredWorkloadRevision(node))
			require.NoError(t, controllerutil.SetControllerReference(cluster, node, scheme))
			setNodeReady(node, true)
			node.Status.PodIP = ips[shard][index]
			objects = append(objects, node)
		}
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).Build()
	pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
		return nil, errors.New("unexpected dial")
	})
	t.Cleanup(pool.Close)

	ctrl := gomock.NewController(t)
	p0Client := vmock.NewClient(ctrl)
	p1Client := vmock.NewClient(ctrl)
	p2Client := vmock.NewClient(ctrl)
	r0Client := vmock.NewClient(ctrl)
	r1Client := vmock.NewClient(ctrl)
	r2Client := vmock.NewClient(ctrl)

	// p1 owns 5462 slots (largest), so p1 is chosen as the anchor.
	// Bidirectional MEET between p1 and p0, p2, and r0 (representative of the
	// replica partition).
	p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).Return(vmock.Result(vmock.ValkeyString("OK")))
	p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).Return(vmock.Result(vmock.ValkeyString("OK")))
	p2Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).Return(vmock.Result(vmock.ValkeyString("OK")))
	p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.3", "6379")).Return(vmock.Result(vmock.ValkeyString("OK")))
	r0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).Return(vmock.Result(vmock.ValkeyString("OK")))
	p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.1", "6379")).Return(vmock.Result(vmock.ValkeyString("OK")))

	mkNode := func(id, addr, slots, known string, c vclient.Client, peers string) *valkey.NodeState {
		n := &valkey.NodeState{
			Id:          id,
			Address:     addr,
			Port:        6379,
			Flags:       valkey.FlagMaster,
			Client:      c,
			ClusterInfo: map[string]string{"cluster_known_nodes": known},
		}
		n.SetClusterNodesForTesting(id + " " + addr + ":6379@16379 myself,master - 0 0 1 connected " + slots + "\n" + peers)
		return n
	}

	p0 := mkNode("p0", "10.0.0.1", "0-5460", "1", p0Client, "")
	p1 := mkNode("p1", "10.0.0.2", "5461-10922", "1", p1Client, "")
	p2 := mkNode("p2", "10.0.0.3", "10923-16383", "1", p2Client, "")
	r0 := mkNode("r0", "10.0.1.1", "", "3", r0Client,
		"r1 10.0.1.2:6379@16379 master - 0 0 4 connected\n"+
			"r2 10.0.1.3:6379@16379 master - 0 0 5 connected\n")
	r1 := mkNode("r1", "10.0.1.2", "", "3", r1Client,
		"r0 10.0.1.1:6379@16379 master - 0 0 3 connected\n"+
			"r2 10.0.1.3:6379@16379 master - 0 0 5 connected\n")
	r2 := mkNode("r2", "10.0.1.3", "", "3", r2Client,
		"r0 10.0.1.1:6379@16379 master - 0 0 3 connected\n"+
			"r1 10.0.1.2:6379@16379 master - 0 0 4 connected\n")

	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*valkey.NodeState{p0}},
			{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
			{Id: "s2", PrimaryId: "p2", Slots: p2.GetSlots(), Nodes: []*valkey.NodeState{p2}},
		},
		PendingNodes: []*valkey.NodeState{r0, r1, r2},
	}

	recorder := events.NewFakeRecorder(32)
	r := &ValkeyClusterReconciler{
		Client:        cl,
		APIReader:     cl,
		Scheme:        scheme,
		Recorder:      recorder,
		ValkeyClients: NewClientProvider(cl, cl, pool),
		clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			return state
		},
	}

	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)

	var foundEvent bool
	for len(recorder.Events) > 0 {
		if assert.ObjectsAreEqual("Normal SplitPartitionsMerged Re-introduced 3 split partition(s) via CLUSTER MEET", <-recorder.Events) {
			foundEvent = true
		}
	}
	assert.True(t, foundEvent, "expected SplitPartitionsMerged event")
}

func TestAssignSlotsHoldsWhileAnyNewPrimaryIsHandshakeOnly(t *testing.T) {
	// With 3 shards coming up and bus traffic recovering node by node, p0 may
	// confirm a peer while p1 and p2 are still handshake-only. Slot assignment
	// must hold until all new primaries have confirmed peers so 0-16383 is
	// split evenly in one pass rather than handing everything to p0.
	ctrl := gomock.NewController(t)
	p0Client := vmock.NewClient(ctrl)
	p1Client := vmock.NewClient(ctrl)
	p2Client := vmock.NewClient(ctrl)

	p0 := &valkey.NodeState{
		Id: "p0", Address: "10.0.0.1", Port: 6379, Flags: valkey.FlagMaster,
		Client: p0Client, ClusterInfo: map[string]string{"cluster_known_nodes": "2"},
	}
	p0.SetClusterNodesForTesting(
		"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n" +
			"r0 10.0.1.1:6379@16379 master - 0 0 4 connected\n")

	p1 := &valkey.NodeState{
		Id: "p1", Address: "10.0.0.2", Port: 6379, Flags: valkey.FlagMaster,
		Client: p1Client, ClusterInfo: map[string]string{"cluster_known_nodes": "2"},
	}
	p1.SetClusterNodesForTesting(
		"p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected\n" +
			"hs-1 10.0.0.1:6379@16379 handshake - 0 1 0 disconnected\n")

	p2 := &valkey.NodeState{
		Id: "p2", Address: "10.0.0.3", Port: 6379, Flags: valkey.FlagMaster,
		Client: p2Client, ClusterInfo: map[string]string{"cluster_known_nodes": "2"},
	}
	p2.SetClusterNodesForTesting(
		"p2 10.0.0.3:6379@16379 myself,master - 0 0 3 connected\n" +
			"hs-2 10.0.0.1:6379@16379 handshake - 0 1 0 disconnected\n")

	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		splitClusterValkeyNode(0, 0, "10.0.0.1"),
		splitClusterValkeyNode(1, 0, "10.0.0.2"),
		splitClusterValkeyNode(2, 0, "10.0.0.3"),
	}}
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sp", Namespace: "ns"},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: ptr.To[int32](1)},
	}
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}
	state := &valkey.ClusterState{PendingNodes: []*valkey.NodeState{p0, p1, p2}}

	// No ADDSLOTSRANGE expected on any primary while p1 and p2 are still handshaking.
	assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
	require.NoError(t, err)
	assert.Zero(t, assigned, "must hold slot assignment while any new primary is still handshake-only")

	// Once p1 and p2 also confirm peers, all three split 0-16383 evenly in one pass.
	p1.SetClusterNodesForTesting(
		"p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected\n" +
			"p0 10.0.0.1:6379@16379 master - 0 0 1 connected\n")
	p2.SetClusterNodesForTesting(
		"p2 10.0.0.3:6379@16379 myself,master - 0 0 3 connected\n" +
			"p0 10.0.0.1:6379@16379 master - 0 0 1 connected\n")
	p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "0", "5461")).Return(vmock.Result(vmock.ValkeyString("OK")))
	p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "5462", "10922")).Return(vmock.Result(vmock.ValkeyString("OK")))
	p2Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "10923", "16383")).Return(vmock.Result(vmock.ValkeyString("OK")))

	assigned, err = r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
	require.NoError(t, err)
	assert.Equal(t, 3, assigned)
}

func TestReconcileReportsSplitClusterBlockedOnceAndClears(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sp-blocked", Namespace: "ns", UID: "uid-spb"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           2,
			ReplicasPerShard: ptr.To[int32](0),
			Image:            new("valkey/valkey:9.0.0"),
			WorkloadType:     ptr.To(valkeyiov1alpha1.WorkloadTypeStatefulSet),
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}).Build()
	recorder := events.NewFakeRecorder(16)
	r := &ValkeyClusterReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Port: 6379, Flags: valkey.FlagMaster}
	p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
	p1 := &valkey.NodeState{Id: "p1", Address: "10.0.0.2", Port: 6379, Flags: valkey.FlagMaster}
	p1.SetClusterNodesForTesting("p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 0-16383\n")
	conflictingState := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*valkey.NodeState{p0}},
			{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
		},
	}

	// Pre-populate ClusterFormed=True to verify blocked split clears it.
	setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonTopologyComplete, "All nodes joined cluster", metav1.ConditionTrue)

	// First pass sets Degraded/Ready/Progressing/ClusterFormed and records one Warning event.
	res, handled := r.reconcileSplitPartitions(context.Background(), cluster, conflictingState)
	assert.True(t, handled)
	assert.Positive(t, res.RequeueAfter)
	degraded := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.NotNil(t, degraded)
	assert.Equal(t, metav1.ConditionTrue, degraded.Status)
	assert.Equal(t, valkeyiov1alpha1.ReasonSplitClusterBlocked, degraded.Reason)
	assert.Contains(t, degraded.Message, "overlapping slot ownership")
	formed := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionClusterFormed)
	require.NotNil(t, formed)
	assert.Equal(t, metav1.ConditionFalse, formed.Status)
	assert.Equal(t, valkeyiov1alpha1.ReasonSplitClusterBlocked, formed.Reason)
	ready := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, valkeyiov1alpha1.ReasonSplitClusterBlocked, ready.Reason)
	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, "Warning SplitClusterBlocked Cannot auto-merge split cluster partitions")

	// Verify external-peer message wording describes blocked partitions accurately.
	assert.Contains(t, splitClusterBlockedMessage(valkey.SplitPartitionReport{ExternalPeerPartitions: 2}),
		"2 partition(s) are blocked by active peer(s) outside this cluster")
	assert.Contains(t, splitClusterBlockedMessage(valkey.SplitPartitionReport{ConflictingPartitions: 1, ExternalPeerPartitions: 2}),
		"and 2 are blocked by active peer(s) outside this cluster")

	// Second identical pass keeps the condition without emitting a duplicate Warning event.
	res, handled = r.reconcileSplitPartitions(context.Background(), cluster, conflictingState)
	assert.True(t, handled)
	assert.Positive(t, res.RequeueAfter)
	assert.Empty(t, recorder.Events, "must not re-emit SplitClusterBlocked Warning on repeated passes")

	// Once the conflict resolves (connected cluster), Degraded=SplitClusterBlocked clears.
	p0.SetClusterNodesForTesting(
		"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
			"p1 10.0.0.2:6379@16379 master - 0 0 2 connected 8192-16383\n")
	p1.SetClusterNodesForTesting(
		"p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 8192-16383\n" +
			"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n")
	_, handled = r.reconcileSplitPartitions(context.Background(), cluster, conflictingState)
	assert.False(t, handled)
	assert.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded))
}

func TestDeferredRollReportsSplitClusterBlocked(t *testing.T) {
	// When a primary roll is deferred (no synced replica yet) while the cluster
	// also has a conflicting split partition, the deferred-roll path returns
	// before reconcileSplitPartitions runs; it must still report
	// SplitClusterBlocked on Degraded and emit the Warning event.
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sp-roll", Namespace: "ns", UID: "uid-spr"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           2,
			ReplicasPerShard: ptr.To[int32](1),
			Image:            new("valkey/valkey:9.0.1"),
			WorkloadType:     ptr.To(valkeyiov1alpha1.WorkloadTypeStatefulSet),
		},
	}

	// Build nodes: replica 0-1 already rolled to 9.0.1; primary 0-0 still on
	// 9.0.0 so reconcileValkeyNode defers rolling 0-0 waiting for a synced replica.
	oldCluster := cluster.DeepCopy()
	oldCluster.Spec.Image = new("valkey/valkey:9.0.0")

	ips := [2][2]string{{"10.0.0.1", "10.0.1.1"}, {"10.0.0.2", "10.0.1.2"}}
	objects := make([]client.Object, 0, 5)
	objects = append(objects, cluster)
	nodes := &valkeyiov1alpha1.ValkeyNodeList{}
	for shard := range 2 {
		for idx := range 2 {
			src := cluster
			if shard == 0 && idx == 0 {
				src = oldCluster
			}
			n := buildClusterValkeyNode(src, shard, idx)
			n.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(n))
			require.NoError(t, setDesiredWorkloadRevision(n))
			require.NoError(t, controllerutil.SetControllerReference(cluster, n, scheme))
			setNodeReady(n, true)
			n.Status.PodIP = ips[shard][idx]
			objects = append(objects, n)
			nodes.Items = append(nodes.Items, *n)
		}
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).Build()
	recorder := events.NewFakeRecorder(16)
	r := &ValkeyClusterReconciler{
		Client:    cl,
		APIReader: cl,
		Scheme:    scheme,
		Recorder:  recorder,
	}

	// Overlapping split: p0 and p1 both own 0-16383 in disjoint partitions, and
	// p0 has no synced replica so rolling 0-0 defers.
	p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Port: 6379, Flags: valkey.FlagMaster, ClusterInfo: map[string]string{"cluster_known_nodes": "1"}}
	p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
	p1 := &valkey.NodeState{Id: "p1", Address: "10.0.0.2", Port: 6379, Flags: valkey.FlagMaster, ClusterInfo: map[string]string{"cluster_known_nodes": "1"}}
	p1.SetClusterNodesForTesting("p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 0-16383\n")
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*valkey.NodeState{p0}},
			{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
		},
	}

	requeue, err := r.reconcileValkeyNodes(context.Background(), cluster, nodes, state, "")
	assert.True(t, requeue)
	var deferred *rollDeferredError
	require.ErrorAs(t, err, &deferred)

	degraded := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.NotNil(t, degraded)
	assert.Equal(t, metav1.ConditionTrue, degraded.Status)
	assert.Equal(t, valkeyiov1alpha1.ReasonSplitClusterBlocked, degraded.Reason)
	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, "Warning SplitClusterBlocked Cannot auto-merge split cluster partitions")
}

func TestReconcileSplitPartitionsPreservesBlockedConditionOnMeetError(t *testing.T) {
	// When one partition is blocked by overlapping slots AND another safe
	// partition's MEET fails on the same pass, Degraded must keep
	// SplitClusterBlocked so repeated passes do not re-emit the unchanged
	// SplitClusterBlocked Warning event.
	ctrl := gomock.NewController(t)
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sp-mixed", Namespace: "ns", UID: "uid-spm"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           3,
			ReplicasPerShard: ptr.To[int32](0),
			Image:            new("valkey/valkey:9.0.0"),
			WorkloadType:     ptr.To(valkeyiov1alpha1.WorkloadTypeStatefulSet),
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}).Build()
	recorder := events.NewFakeRecorder(16)
	r := &ValkeyClusterReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	pAClient := vmock.NewClient(ctrl)
	pCClient := vmock.NewClient(ctrl)
	pA := &valkey.NodeState{Id: "pA", Address: "10.0.0.1", Port: 6379, Flags: valkey.FlagMaster, Client: pAClient}
	pA.SetClusterNodesForTesting("pA 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n")
	pB := &valkey.NodeState{Id: "pB", Address: "10.0.0.2", Port: 6379, Flags: valkey.FlagMaster}
	pB.SetClusterNodesForTesting("pB 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 0-8191\n")
	pC := &valkey.NodeState{Id: "pC", Address: "10.0.0.3", Port: 6379, Flags: valkey.FlagMaster, Client: pCClient}
	pC.SetClusterNodesForTesting("pC 10.0.0.3:6379@16379 myself,master - 0 0 3 connected 8192-16383\n")
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*valkey.NodeState{pA}},
			{Id: "sB", PrimaryId: "pB", Slots: pB.GetSlots(), Nodes: []*valkey.NodeState{pB}},
			{Id: "sC", PrimaryId: "pC", Slots: pC.GetSlots(), Nodes: []*valkey.NodeState{pC}},
		},
	}

	// Both passes fail the safe pC -> pA MEET while pB remains conflicting.
	pCClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
		Return(vmock.ErrorResult(assert.AnError)).Times(2)

	res, handled := r.reconcileSplitPartitions(context.Background(), cluster, state)
	assert.True(t, handled)
	assert.Positive(t, res.RequeueAfter)
	degraded := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.NotNil(t, degraded)
	assert.Equal(t, valkeyiov1alpha1.ReasonSplitClusterBlocked, degraded.Reason)

	// Drain pass-1 events: 1 ClusterMeetFailed + 1 SplitClusterBlocked.
	var pass1 []string
	for len(recorder.Events) > 0 {
		pass1 = append(pass1, <-recorder.Events)
	}
	assert.Len(t, pass1, 2)

	// Pass 2: only ClusterMeetFailed is emitted; SplitClusterBlocked is NOT repeated.
	res, handled = r.reconcileSplitPartitions(context.Background(), cluster, state)
	assert.True(t, handled)
	assert.Positive(t, res.RequeueAfter)
	var pass2 []string
	for len(recorder.Events) > 0 {
		pass2 = append(pass2, <-recorder.Events)
	}
	require.Len(t, pass2, 1)
	assert.Contains(t, pass2[0], "ClusterMeetFailed")
}

func TestDeferredRollSkipsSplitMergeAfterMeetAttempt(t *testing.T) {
	// If meetIsolatedNodes sends CLUSTER MEET during a deferred roll, the same
	// pass must NOT also run mergeSplitPartitions on the stale snapshot (which
	// could otherwise MEET the isolated node to a second overlapping partition).
	ctrl := gomock.NewController(t)
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sp-roll-meet", Namespace: "ns", UID: "uid-sprm"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           2,
			ReplicasPerShard: ptr.To[int32](1),
			Image:            new("valkey/valkey:9.0.1"),
			WorkloadType:     ptr.To(valkeyiov1alpha1.WorkloadTypeStatefulSet),
		},
	}
	oldCluster := cluster.DeepCopy()
	oldCluster.Spec.Image = new("valkey/valkey:9.0.0")

	ips := [2][2]string{{"10.0.0.1", "10.0.1.1"}, {"10.0.0.2", "10.0.1.2"}}
	objects := make([]client.Object, 0, 5)
	objects = append(objects, cluster)
	nodes := &valkeyiov1alpha1.ValkeyNodeList{}
	for shard := range 2 {
		for idx := range 2 {
			src := cluster
			if shard == 0 && idx == 0 {
				src = oldCluster
			}
			n := buildClusterValkeyNode(src, shard, idx)
			n.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(n))
			require.NoError(t, setDesiredWorkloadRevision(n))
			require.NoError(t, controllerutil.SetControllerReference(cluster, n, scheme))
			setNodeReady(n, true)
			n.Status.PodIP = ips[shard][idx]
			objects = append(objects, n)
			nodes.Items = append(nodes.Items, *n)
		}
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).Build()
	r := &ValkeyClusterReconciler{
		Client:    cl,
		APIReader: cl,
		Scheme:    scheme,
		Recorder:  events.NewFakeRecorder(16),
	}

	// p0 and p1 are overlapping partitions (both own 0-16383), and iso is an
	// isolated pending node. findMeetTarget picks p0 (first shard) so
	// meetIsolatedNodes introduces iso <-> p0. mergeSplitPartitions MUST NOT
	// run on the same stale snapshot (which would otherwise pick p1 as anchor
	// if p1 had more slots and bridge iso <-> p1!).
	p0Client := vmock.NewClient(ctrl)
	p1Client := vmock.NewClient(ctrl)
	isoClient := vmock.NewClient(ctrl)
	p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Port: 6379, Flags: valkey.FlagMaster, Client: p0Client, ClusterInfo: map[string]string{"cluster_known_nodes": "1"}}
	p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n")
	p1 := &valkey.NodeState{Id: "p1", Address: "10.0.0.2", Port: 6379, Flags: valkey.FlagMaster, Client: p1Client, ClusterInfo: map[string]string{"cluster_known_nodes": "1"}}
	p1.SetClusterNodesForTesting("p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 0-16383\n")
	iso := &valkey.NodeState{Id: "iso", Address: "10.0.1.1", Port: 6379, Flags: valkey.FlagMaster, Client: isoClient, ClusterInfo: map[string]string{"cluster_known_nodes": "1", "cluster_current_epoch": "1"}}
	iso.SetClusterNodesForTesting("iso 10.0.1.1:6379@16379 myself,master - 0 0 0 connected\n")
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*valkey.NodeState{p0}},
			{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
		},
		PendingNodes: []*valkey.NodeState{iso},
	}

	// Only meetIsolatedNodes (iso <-> p0) and replicatePendingReplicas (iso -> p0)
	// may execute; p1Client must receive NO CLUSTER MEET from mergeSplitPartitions.
	isoClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "SET-CONFIG-EPOCH", "1")).
		Return(vmock.Result(vmock.ValkeyString("OK")))
	isoClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
		Return(vmock.Result(vmock.ValkeyString("OK")))
	p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.1", "6379")).
		Return(vmock.Result(vmock.ValkeyString("OK")))
	isoClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "p0")).
		Return(vmock.Result(vmock.ValkeyString("OK")))

	requeue, err := r.reconcileValkeyNodes(context.Background(), cluster, nodes, state, "")
	assert.True(t, requeue)
	var deferred *rollDeferredError
	require.ErrorAs(t, err, &deferred)
}

func TestDeferredRollEmitsSplitMergedAndSkipsReplicate(t *testing.T) {
	// When mergeSplitPartitions re-introduces a split partition during a
	// deferred roll, it must emit SplitPartitionsMerged and requeue without
	// running replicatePendingReplicas on the pre-merge snapshot.
	ctrl := gomock.NewController(t)
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sp-roll-merge", Namespace: "ns", UID: "uid-sprmg"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           2,
			ReplicasPerShard: ptr.To[int32](1),
			Image:            new("valkey/valkey:9.0.1"),
			WorkloadType:     ptr.To(valkeyiov1alpha1.WorkloadTypeStatefulSet),
		},
	}
	oldCluster := cluster.DeepCopy()
	oldCluster.Spec.Image = new("valkey/valkey:9.0.0")

	ips := [2][2]string{{"10.0.0.1", "10.0.1.1"}, {"10.0.0.2", "10.0.1.2"}}
	objects := make([]client.Object, 0, 5)
	objects = append(objects, cluster)
	nodes := &valkeyiov1alpha1.ValkeyNodeList{}
	for shard := range 2 {
		for idx := range 2 {
			src := cluster
			if shard == 0 && idx == 0 {
				src = oldCluster
			}
			n := buildClusterValkeyNode(src, shard, idx)
			n.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(n))
			require.NoError(t, setDesiredWorkloadRevision(n))
			require.NoError(t, controllerutil.SetControllerReference(cluster, n, scheme))
			setNodeReady(n, true)
			n.Status.PodIP = ips[shard][idx]
			objects = append(objects, n)
			nodes.Items = append(nodes.Items, *n)
		}
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).Build()
	recorder := events.NewFakeRecorder(16)
	r := &ValkeyClusterReconciler{
		Client:    cl,
		APIReader: cl,
		Scheme:    scheme,
		Recorder:  recorder,
	}

	// Partition A: p0 (0-8191) and p1 (8192-16383) are connected.
	// Partition B: r0 and r1 are non-isolated pending replicas (know each other,
	// so meetIsolatedNodes does nothing) in a disjoint slot-less partition.
	// mergeSplitPartitions merges Partition B into Partition A (r0 <-> p0),
	// emits SplitPartitionsMerged, and returns before replicatePendingReplicas
	// can issue CLUSTER REPLICATE on the stale snapshot.
	p0Client := vmock.NewClient(ctrl)
	p1Client := vmock.NewClient(ctrl)
	r0Client := vmock.NewClient(ctrl)
	r1Client := vmock.NewClient(ctrl)
	p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1", Port: 6379, Flags: valkey.FlagMaster, Client: p0Client, ClusterInfo: map[string]string{"cluster_known_nodes": "2"}}
	p0.SetClusterNodesForTesting(
		"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
			"p1 10.0.0.2:6379@16379 master - 0 0 2 connected 8192-16383\n")
	p1 := &valkey.NodeState{Id: "p1", Address: "10.0.0.2", Port: 6379, Flags: valkey.FlagMaster, Client: p1Client, ClusterInfo: map[string]string{"cluster_known_nodes": "2"}}
	p1.SetClusterNodesForTesting(
		"p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 8192-16383\n" +
			"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n")
	r0 := &valkey.NodeState{Id: "r0", Address: "10.0.1.1", Port: 6379, Flags: valkey.FlagMaster, Client: r0Client, ClusterInfo: map[string]string{"cluster_known_nodes": "2"}}
	r0.SetClusterNodesForTesting(
		"r0 10.0.1.1:6379@16379 myself,master - 0 0 0 connected\n" +
			"r1 10.0.1.2:6379@16379 master - 0 0 0 connected\n")
	r1 := &valkey.NodeState{Id: "r1", Address: "10.0.1.2", Port: 6379, Flags: valkey.FlagMaster, Client: r1Client, ClusterInfo: map[string]string{"cluster_known_nodes": "2"}}
	r1.SetClusterNodesForTesting(
		"r1 10.0.1.2:6379@16379 myself,master - 0 0 0 connected\n" +
			"r0 10.0.1.1:6379@16379 master - 0 0 0 connected\n")

	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*valkey.NodeState{p0}},
			{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
		},
		PendingNodes: []*valkey.NodeState{r0, r1},
	}

	// Only bidirectional CLUSTER MEET r0 <-> p0 may execute; neither r0Client
	// nor r1Client may receive CLUSTER REPLICATE on this pass.
	r0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
		Return(vmock.Result(vmock.ValkeyString("OK")))
	p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.1", "6379")).
		Return(vmock.Result(vmock.ValkeyString("OK")))

	requeue, err := r.reconcileValkeyNodes(context.Background(), cluster, nodes, state, "")
	assert.True(t, requeue)
	var deferred *rollDeferredError
	require.ErrorAs(t, err, &deferred)

	var evs []string
	for len(recorder.Events) > 0 {
		evs = append(evs, <-recorder.Events)
	}
	require.Len(t, evs, 1)
	assert.Contains(t, evs[0], "SplitPartitionsMerged")
}
