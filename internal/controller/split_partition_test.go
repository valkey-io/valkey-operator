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
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: 1},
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
	assert.Equal(t, "iso", got.Id, "must not select a pending node linked to a live external cluster as MEET target")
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
			ReplicasPerShard: 1,
			Image:            "valkey/valkey:9.0.0",
			WorkloadType:     valkeyiov1alpha1.WorkloadTypeStatefulSet,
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
		if assert.ObjectsAreEqual("Normal SplitPartitionsMerged Merged 3 split cluster partition(s)", <-recorder.Events) {
			foundEvent = true
		}
	}
	assert.True(t, foundEvent, "expected SplitPartitionsMerged event")
}
