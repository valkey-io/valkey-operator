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
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vmock "github.com/valkey-io/valkey-go/mock"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

func testValkeyNodeWithLabels(name string, shardIndex, nodeIndex int, podIP string) valkeyiov1alpha1.ValkeyNode {
	return valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				LabelShardIndex: strconv.Itoa(shardIndex),
				LabelNodeIndex:  strconv.Itoa(nodeIndex),
			},
		},
		Status: valkeyiov1alpha1.ValkeyNodeStatus{
			PodIP: podIP,
		},
	}
}

func isolatedNodeState(id, ip string, client *vmock.Client) *valkey.NodeState {
	n := &valkey.NodeState{
		Id:          id,
		Address:     ip,
		Port:        6379,
		Flags:       valkey.FlagMaster,
		Client:      client,
		ClusterInfo: map[string]string{"cluster_known_nodes": "1", "cluster_current_epoch": "0"},
	}
	n.SetClusterNodesForTesting(id + " " + ip + ":6379@16379 myself,master - 0 0 0 connected\n")
	return n
}

func TestMeetIsolatedNodes_DoesNotSetConfigEpoch(t *testing.T) {
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"},
	}

	t.Run("fresh bootstrap meets nodes without SET-CONFIG-EPOCH", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		r0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)

		p0 := isolatedNodeState("p0", "10.0.0.1", p0Client)
		r0 := isolatedNodeState("r0", "10.0.0.2", r0Client)
		p1 := isolatedNodeState("p1", "10.0.1.1", p1Client)

		state := &valkey.ClusterState{
			PendingNodes: []*valkey.NodeState{p0, r0, p1},
		}

		// Only bidirectional CLUSTER MEET is issued; no CLUSTER SET-CONFIG-EPOCH.
		gomock.InOrder(
			r0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state)
		require.NoError(t, err)
		assert.Equal(t, 2, met)
	})

	t.Run("joining an existing cluster leaves replicas and replacements at epoch 0", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		primaryClient := vmock.NewClient(ctrl)
		replacementClient := vmock.NewClient(ctrl)

		primary := &valkey.NodeState{
			Id:          "0bcc3f14",
			Address:     "10.0.7.2",
			Port:        6379,
			Flags:       valkey.FlagMaster,
			Client:      primaryClient,
			ClusterInfo: map[string]string{"cluster_known_nodes": "3", "cluster_current_epoch": "366"},
		}
		primary.SetClusterNodesForTesting("0bcc3f14 10.0.7.2:6379@16379 myself,master - 0 0 366 connected 4098-5463\n")
		replacement := isolatedNodeState("0700632b", "10.0.7.1", replacementClient)

		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s7", PrimaryId: "0bcc3f14", Slots: primary.GetSlots(), Nodes: []*valkey.NodeState{primary}},
			},
			PendingNodes: []*valkey.NodeState{replacement},
		}

		replacementClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.7.2", "6379")).
			Return(vmock.Result(vmock.ValkeyString("OK")))
		primaryClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.7.1", "6379")).
			Return(vmock.Result(vmock.ValkeyString("OK")))

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state)
		require.NoError(t, err)
		assert.Equal(t, 1, met)
	})

	t.Run("single-node cluster issues no MEET and no SET-CONFIG-EPOCH", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		p0 := isolatedNodeState("p0", "10.0.0.1", p0Client)
		state := &valkey.ClusterState{PendingNodes: []*valkey.NodeState{p0}}

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state)
		require.NoError(t, err)
		assert.Equal(t, 0, met)
	})
}

func TestParseBumpEpochReply(t *testing.T) {
	for _, tc := range []struct {
		reply      string
		wantBumped bool
		wantEpoch  int64
		wantErr    bool
	}{
		{reply: "BUMPED 17", wantBumped: true, wantEpoch: 17},
		{reply: "STILL 17", wantBumped: false, wantEpoch: 17},
		{reply: "  BUMPED 1\r\n", wantBumped: true, wantEpoch: 1},
		{reply: "STILL 0", wantBumped: false, wantEpoch: 0},
		{reply: "BUMPED", wantErr: true},
		{reply: "BUMPED -1", wantErr: true},
		{reply: "BUMPED abc", wantErr: true},
		{reply: "OK 17", wantErr: true},
		{reply: "", wantErr: true},
	} {
		t.Run(tc.reply, func(t *testing.T) {
			bumped, epoch, err := parseBumpEpochReply(tc.reply)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantBumped, bumped)
			assert.Equal(t, tc.wantEpoch, epoch)
		})
	}
}

func TestAssignSlotsToPendingPrimaries_BumpEpoch(t *testing.T) {
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(1))},
	}

	makeHealthyPeer := func(id, ip, currentEpoch, table string, client *vmock.Client) *valkey.NodeState {
		n := &valkey.NodeState{
			Id:          id,
			Address:     ip,
			Port:        6379,
			Flags:       valkey.FlagMaster,
			Client:      client,
			ClusterInfo: map[string]string{"cluster_known_nodes": "4", "cluster_current_epoch": currentEpoch},
		}
		n.SetClusterNodesForTesting(table)
		return n
	}

	t.Run("fresh bootstrap skips BUMPEPOCH when no peer lists slots", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		p0 := makeHealthyPeer("p0", "10.0.0.1", "0",
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 0 connected\n"+
				"r0 10.0.0.2:6379@16379 master - 0 0 0 connected\n", p0Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			testValkeyNodeWithLabels("c-0-1", 0, 1, "10.0.0.2"),
		}}
		state := &valkey.ClusterState{PendingNodes: []*valkey.NodeState{p0}}

		// Strictly no CLUSTER BUMPEPOCH during fresh bootstrap.
		p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "0", "16383")).
			Return(vmock.Result(vmock.ValkeyString("OK")))

		assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, assigned)
	})

	t.Run("sequential shard loss bumps epoch before ADDSLOTSRANGE when peer lists dead owner", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)
		p2Client := vmock.NewClient(ctrl)

		// Shard 0 lost 0-0-0, promoted 0-1-0 (epoch 16), replacement 0-0-0 joined
		// at epoch 0, then 0-1-0 also died. Peers still list dead 0-1-0 owning 0-5461
		// at epoch 16, and gossip has delivered current_epoch=16 to replacement 0-0-0.
		p1 := makeHealthyPeer("p1", "10.0.1.1", "16",
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 5462-10922\n"+
				"p2 10.0.2.1:6379@16379 master - 0 0 3 connected 10923-16383\n"+
				"dead01 10.0.0.9:6379@16379 master,fail - 0 0 16 disconnected 0-5461\n"+
				"p0new 10.0.0.1:6379@16379 master - 0 0 0 connected\n", p1Client)
		p2 := makeHealthyPeer("p2", "10.0.2.1", "16",
			"p2 10.0.2.1:6379@16379 myself,master - 0 0 3 connected 10923-16383\n"+
				"p1 10.0.1.1:6379@16379 master - 0 0 2 connected 5462-10922\n"+
				"dead01 10.0.0.9:6379@16379 master,fail - 0 0 16 disconnected 0-5461\n"+
				"p0new 10.0.0.1:6379@16379 master - 0 0 0 connected\n", p2Client)
		p0New := makeHealthyPeer("p0new", "10.0.0.1", "16",
			"p0new 10.0.0.1:6379@16379 myself,master - 0 0 0 connected\n"+
				"p1 10.0.1.1:6379@16379 master - 0 0 2 connected 5462-10922\n"+
				"p2 10.0.2.1:6379@16379 master - 0 0 3 connected 10923-16383\n"+
				"dead01 10.0.0.9:6379@16379 master,fail - 0 0 16 disconnected 0-5461\n", p0Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
			testValkeyNodeWithLabels("c-2-0", 2, 0, "10.0.2.1"),
		}}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
				{Id: "s2", PrimaryId: "p2", Slots: p2.GetSlots(), Nodes: []*valkey.NodeState{p2}},
			},
			PendingNodes: []*valkey.NodeState{p0New},
		}

		gomock.InOrder(
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).
				Return(vmock.Result(vmock.ValkeyString("BUMPED 17"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "0", "5461")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, assigned)
	})

	t.Run("dead owner at epoch 0 still triggers BUMPEPOCH before ADDSLOTSRANGE", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)

		p1 := makeHealthyPeer("p1", "10.0.1.1", "0",
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 0 connected 5462-16383\n"+
				"dead0 10.0.0.9:6379@16379 master,fail - 0 0 0 disconnected 0-5461\n", p1Client)
		p0New := makeHealthyPeer("p0new", "10.0.0.1", "0",
			"p0new 10.0.0.1:6379@16379 myself,master - 0 0 0 connected\n"+
				"p1 10.0.1.1:6379@16379 master - 0 0 0 connected 5462-16383\n", p0Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
		}}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
			},
			PendingNodes: []*valkey.NodeState{p0New},
		}

		gomock.InOrder(
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).
				Return(vmock.Result(vmock.ValkeyString("BUMPED 1"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "0", "5461")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, assigned)
	})

	t.Run("nonzero cluster currentEpoch triggers BUMPEPOCH even when no scraped peer lists a dead owner", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)

		// Neither scraped table lists a dead owner for 0-5461 (for example, the
		// peer that still remembers it was missed by this scrape or is restarting
		// from nodes.conf), but cluster_current_epoch is 5. BUMPEPOCH must still
		// run so ADDSLOTSRANGE does not happen at epoch 0.
		p1 := makeHealthyPeer("p1", "10.0.1.1", "5",
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 5462-16383\n"+
				"p0new 10.0.0.1:6379@16379 master - 0 0 0 connected\n", p1Client)
		p0New := makeHealthyPeer("p0new", "10.0.0.1", "5",
			"p0new 10.0.0.1:6379@16379 myself,master - 0 0 0 connected\n"+
				"p1 10.0.1.1:6379@16379 master - 0 0 2 connected 5462-16383\n", p0Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
		}}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
			},
			PendingNodes: []*valkey.NodeState{p0New},
		}

		gomock.InOrder(
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).
				Return(vmock.Result(vmock.ValkeyString("BUMPED 6"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "0", "5461")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, assigned)
	})

	t.Run("defers BUMPEPOCH and ADDSLOTSRANGE while node currentEpoch lags behind peers", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		// Neither BUMPEPOCH nor ADDSLOTSRANGE may be sent while p0New's
		// scraped cluster_current_epoch (0) is behind the dead owner's epoch (1).
		// Bumping early would raise p0New from 0 to 1, tying the dead owner.
		p0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)

		p1 := makeHealthyPeer("p1", "10.0.1.1", "1",
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 0 connected 5462-16383\n"+
				"dead01 10.0.0.9:6379@16379 master,fail - 0 0 1 disconnected 0-5461\n", p1Client)
		p0New := makeHealthyPeer("p0new", "10.0.0.1", "0",
			"p0new 10.0.0.1:6379@16379 myself,master - 0 0 0 connected\n"+
				"p1 10.0.1.1:6379@16379 master - 0 0 0 connected 5462-16383\n", p0Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
		}}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
			},
			PendingNodes: []*valkey.NodeState{p0New},
		}

		assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 0, assigned)
	})

	t.Run("defers ADDSLOTSRANGE when BUMPEPOCH reply does not exceed cluster epoch", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)

		p1 := makeHealthyPeer("p1", "10.0.1.1", "10",
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 5462-16383\n"+
				"dead0 10.0.0.9:6379@16379 master,fail - 0 0 10 disconnected 0-5461\n", p1Client)
		p0New := makeHealthyPeer("p0new", "10.0.0.1", "10",
			"p0new 10.0.0.1:6379@16379 myself,master - 0 0 0 connected\n"+
				"p1 10.0.1.1:6379@16379 master - 0 0 2 connected 5462-16383\n", p0Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
		}}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
			},
			PendingNodes: []*valkey.NodeState{p0New},
		}

		// Hypothetical stale BUMPED 10 does not exceed maxClusterEpoch=10; must not call ADDSLOTSRANGE.
		p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).
			Return(vmock.Result(vmock.ValkeyString("BUMPED 10")))

		assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 0, assigned)
	})

	t.Run("STILL reply above dead owner epoch proceeds on retry after ADDSLOTSRANGE failure", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)

		// Previous pass bumped p0New to 17 and gossip already spread current_epoch=17
		// to peers, while dead0 is still listed at epoch 16 and ADDSLOTSRANGE had failed.
		p1 := makeHealthyPeer("p1", "10.0.1.1", "17",
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 5462-16383\n"+
				"dead0 10.0.0.9:6379@16379 master,fail - 0 0 16 disconnected 0-5461\n", p1Client)
		p0New := makeHealthyPeer("p0new", "10.0.0.1", "17",
			"p0new 10.0.0.1:6379@16379 myself,master - 0 0 17 connected\n"+
				"p1 10.0.1.1:6379@16379 master - 0 0 2 connected 5462-16383\n", p0Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
		}}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
			},
			PendingNodes: []*valkey.NodeState{p0New},
		}

		gomock.InOrder(
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).
				Return(vmock.Result(vmock.ValkeyString("STILL 17"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "0", "5461")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, assigned)
	})

	t.Run("STILL reply tied with dead owner epoch defers ADDSLOTSRANGE", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		recorder := events.NewFakeRecorder(16)
		r := &ValkeyClusterReconciler{Recorder: recorder}

		p0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)

		p1 := makeHealthyPeer("p1", "10.0.1.1", "16",
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 5462-16383\n"+
				"dead0 10.0.0.9:6379@16379 master,fail - 0 0 16 disconnected 0-5461\n", p1Client)
		p0New := makeHealthyPeer("p0new", "10.0.0.1", "16",
			"p0new 10.0.0.1:6379@16379 myself,master - 0 0 16 connected\n"+
				"p1 10.0.1.1:6379@16379 master - 0 0 2 connected 5462-16383\n", p0Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
		}}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
			},
			PendingNodes: []*valkey.NodeState{p0New},
		}

		p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).
			Return(vmock.Result(vmock.ValkeyString("STILL 16")))

		assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 0, assigned)
		select {
		case ev := <-recorder.Events:
			assert.Contains(t, ev, "Warning SlotAssignmentDeferred")
			assert.Contains(t, ev, "STILL 16")
		default:
			t.Fatal("expected SlotAssignmentDeferred warning event")
		}
	})

	t.Run("BUMPEPOCH command error returns error and skips ADDSLOTSRANGE", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		recorder := events.NewFakeRecorder(16)
		r := &ValkeyClusterReconciler{Recorder: recorder}

		p0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)

		p1 := makeHealthyPeer("p1", "10.0.1.1", "10",
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 5462-16383\n"+
				"dead0 10.0.0.9:6379@16379 master,fail - 0 0 10 disconnected 0-5461\n", p1Client)
		p0New := makeHealthyPeer("p0new", "10.0.0.1", "10",
			"p0new 10.0.0.1:6379@16379 myself,master - 0 0 0 connected\n"+
				"p1 10.0.1.1:6379@16379 master - 0 0 2 connected 5462-16383\n", p0Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
		}}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
			},
			PendingNodes: []*valkey.NodeState{p0New},
		}

		p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).
			Return(vmock.ErrorResult(errors.New("NOPERM cluster|bumpepoch")))

		assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
		require.Error(t, err)
		assert.Equal(t, 0, assigned)
		select {
		case ev := <-recorder.Events:
			assert.Contains(t, ev, "SlotAssignmentFailed")
		default:
			t.Fatal("expected SlotAssignmentFailed event")
		}
	})

	t.Run("deferring first primary keeps exact slot split for second primary", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)
		p2Client := vmock.NewClient(ctrl)

		// Two shards died (0-5461 and 5462-10922). p0New still lags at epoch 0
		// so it defers, while p1New already learned epoch 10 and receives ONLY
		// its own half (5462-10922), not the whole 0-10922 range.
		p2 := makeHealthyPeer("p2", "10.0.2.1", "10",
			"p2 10.0.2.1:6379@16379 myself,master - 0 0 10 connected 10923-16383\n"+
				"dead0 10.0.0.9:6379@16379 master,fail - 0 0 8 disconnected 0-5461\n"+
				"dead1 10.0.1.9:6379@16379 master,fail - 0 0 9 disconnected 5462-10922\n", p2Client)
		p0New := makeHealthyPeer("p0new", "10.0.0.1", "0",
			"p0new 10.0.0.1:6379@16379 myself,master - 0 0 0 connected\n"+
				"p2 10.0.2.1:6379@16379 master - 0 0 10 connected 10923-16383\n", p0Client)
		p1New := makeHealthyPeer("p1new", "10.0.1.1", "10",
			"p1new 10.0.1.1:6379@16379 myself,master - 0 0 0 connected\n"+
				"p2 10.0.2.1:6379@16379 master - 0 0 10 connected 10923-16383\n", p1Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
			testValkeyNodeWithLabels("c-2-0", 2, 0, "10.0.2.1"),
		}}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s2", PrimaryId: "p2", Slots: p2.GetSlots(), Nodes: []*valkey.NodeState{p2}},
			},
			PendingNodes: []*valkey.NodeState{p0New, p1New},
		}

		gomock.InOrder(
			p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).
				Return(vmock.Result(vmock.ValkeyString("BUMPED 11"))),
			p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "ADDSLOTSRANGE", "5462", "10922")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, assigned)
	})
}

func TestReattachStrandedReplicas(t *testing.T) {
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"},
	}

	makeNode := func(id, ip, shardID string, flags valkey.NodeFlags, currentEpoch, table string, client *vmock.Client) *valkey.NodeState {
		n := &valkey.NodeState{
			Id:          id,
			Address:     ip,
			Port:        6379,
			ShardId:     shardID,
			Flags:       flags,
			Client:      client,
			ClusterInfo: map[string]string{"cluster_known_nodes": "3", "cluster_current_epoch": currentEpoch},
		}
		n.SetClusterNodesForTesting(table)
		return n
	}

	t.Run("reattaches sibling replica stranded on deleted old primary after failover", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		recorder := events.NewFakeRecorder(16)
		r := &ValkeyClusterReconciler{Recorder: recorder}

		newPrimaryClient := vmock.NewClient(ctrl)
		strandedClient := vmock.NewClient(ctrl)

		pNew := makeNode("ccef499d", "10.0.0.2", "s0", valkey.FlagMaster, "121",
			"ccef499d 10.0.0.2:6379@16379 myself,master - 0 0 121 connected 0-16383\n"+
				"a1e897f0 10.0.0.1:6379@16379 slave 5048c144 0 0 108 connected\n", newPrimaryClient)
		rStranded := makeNode("a1e897f0", "10.0.0.1", "s0", valkey.FlagSlave, "121",
			"a1e897f0 10.0.0.1:6379@16379 myself,slave 5048c144 0 0 108 connected\n"+
				"ccef499d 10.0.0.2:6379@16379 master - 0 0 121 connected 0-16383\n", strandedClient)

		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "ccef499d", Slots: pNew.GetSlots(), Nodes: []*valkey.NodeState{pNew, rStranded}},
			},
		}

		strandedClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "ccef499d")).
			Return(vmock.Result(vmock.ValkeyString("OK")))

		assert.Equal(t, 1, r.reattachStrandedReplicas(context.Background(), cluster, state, nil))
		select {
		case ev := <-recorder.Events:
			assert.Contains(t, ev, "ReplicaReattached")
		default:
			t.Fatal("expected ReplicaReattached event")
		}
	})

	t.Run("reattaches sibling replica still pointing at demoted old primary", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		newPrimaryClient := vmock.NewClient(ctrl)
		oldPrimaryClient := vmock.NewClient(ctrl)
		strandedClient := vmock.NewClient(ctrl)

		pNew := makeNode("ccef499d", "10.0.0.2", "s0", valkey.FlagMaster, "121",
			"ccef499d 10.0.0.2:6379@16379 myself,master - 0 0 121 connected 0-16383\n", newPrimaryClient)
		// Old primary is still reachable but demoted to replica with 0 slots.
		pOldDemoted := makeNode("5048c144", "10.0.0.3", "s0", valkey.FlagSlave, "121",
			"5048c144 10.0.0.3:6379@16379 myself,slave ccef499d 0 0 121 connected\n", oldPrimaryClient)
		rStranded := makeNode("a1e897f0", "10.0.0.1", "s0", valkey.FlagSlave, "121",
			"a1e897f0 10.0.0.1:6379@16379 myself,slave 5048c144 0 0 108 connected\n"+
				"ccef499d 10.0.0.2:6379@16379 master - 0 0 121 connected 0-16383\n", strandedClient)

		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "ccef499d", Slots: pNew.GetSlots(), Nodes: []*valkey.NodeState{pNew, pOldDemoted, rStranded}},
			},
		}

		strandedClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "ccef499d")).
			Return(vmock.Result(vmock.ValkeyString("OK")))

		assert.Equal(t, 1, r.reattachStrandedReplicas(context.Background(), cluster, state, nil))
	})

	t.Run("skips healthy replicas, unknown new primary, and incomplete slot-owning old primary", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		pNewClient := vmock.NewClient(ctrl)
		healthyClient := vmock.NewClient(ctrl)
		notYetMasterClient := vmock.NewClient(ctrl)
		incompleteFollowedClient := vmock.NewClient(ctrl)

		pNew := makeNode("pNew", "10.0.0.2", "s0", valkey.FlagMaster, "121",
			"pNew 10.0.0.2:6379@16379 myself,master - 0 0 121 connected 0-16383\n", pNewClient)
		rHealthy := makeNode("r1", "10.0.0.1", "s0", valkey.FlagSlave, "121",
			"r1 10.0.0.1:6379@16379 myself,slave pNew 0 0 121 connected\n"+
				"pNew 10.0.0.2:6379@16379 master - 0 0 121 connected 0-16383\n", healthyClient)
		// Still believes pNew is a replica, so CLUSTER REPLICATE would be rejected.
		rNotYet := makeNode("r2", "10.0.0.3", "s0", valkey.FlagSlave, "108",
			"r2 10.0.0.3:6379@16379 myself,slave pDead 0 0 108 connected\n"+
				"pNew 10.0.0.2:6379@16379 slave pDead 0 0 108 connected\n", notYetMasterClient)
		// Follows pInc which answered MYID with slots before failing a later scrape command.
		rInc := makeNode("r3", "10.0.0.4", "s0", valkey.FlagSlave, "121",
			"r3 10.0.0.4:6379@16379 myself,slave pInc 0 0 108 connected\n"+
				"pNew 10.0.0.2:6379@16379 master - 0 0 121 connected 0-16383\n", incompleteFollowedClient)

		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "pNew", Slots: pNew.GetSlots(), Nodes: []*valkey.NodeState{pNew, rHealthy, rNotYet, rInc}},
			},
		}
		state.NoteIncompleteForTesting("10.0.0.9", "pInc", "CLUSTER INFO", valkey.SlotsRange{Start: 0, End: 16383})

		assert.Equal(t, 0, r.reattachStrandedReplicas(context.Background(), cluster, state, nil))
	})

	t.Run("emits ReplicaReattachFailed warning when CLUSTER REPLICATE fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		recorder := events.NewFakeRecorder(16)
		r := &ValkeyClusterReconciler{Recorder: recorder}

		pNewClient := vmock.NewClient(ctrl)
		strandedClient := vmock.NewClient(ctrl)

		pNew := makeNode("ccef499d", "10.0.0.2", "s0", valkey.FlagMaster, "121",
			"ccef499d 10.0.0.2:6379@16379 myself,master - 0 0 121 connected 0-16383\n", pNewClient)
		rStranded := makeNode("a1e897f0", "10.0.0.1", "s0", valkey.FlagSlave, "121",
			"a1e897f0 10.0.0.1:6379@16379 myself,slave 5be04ba2 0 0 108 connected\n"+
				"ccef499d 10.0.0.2:6379@16379 master - 0 0 121 connected 0-16383\n", strandedClient)

		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "ccef499d", Slots: pNew.GetSlots(), Nodes: []*valkey.NodeState{pNew, rStranded}},
			},
		}

		strandedClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "ccef499d")).
			Return(vmock.ErrorResult(errors.New("NOPERM user has no permissions")))

		assert.Equal(t, 0, r.reattachStrandedReplicas(context.Background(), cluster, state, nil))
		select {
		case ev := <-recorder.Events:
			assert.Contains(t, ev, "Warning ReplicaReattachFailed")
			assert.Contains(t, ev, "NOPERM")
		default:
			t.Fatal("expected ReplicaReattachFailed warning event")
		}
	})
}

func TestHealGhostReplicaEpochs(t *testing.T) {
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"},
	}

	makeNode := func(id, ip, shardID string, flags valkey.NodeFlags, currentEpoch, table string, client *vmock.Client) *valkey.NodeState {
		n := &valkey.NodeState{
			Id:          id,
			Address:     ip,
			Port:        6379,
			ShardId:     shardID,
			Flags:       flags,
			Client:      client,
			ClusterInfo: map[string]string{"cluster_known_nodes": "3", "cluster_current_epoch": currentEpoch},
		}
		n.SetClusterNodesForTesting(table)
		return n
	}

	t.Run("bumps primary epoch once when peer lists live replica as higher-epoch master", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		recorder := events.NewFakeRecorder(16)
		r := &ValkeyClusterReconciler{Recorder: recorder}

		p0Client := vmock.NewClient(ctrl)
		r0Client := vmock.NewClient(ctrl)

		p0 := makeNode("ccef499d", "10.0.0.2", "s0", valkey.FlagMaster, "140",
			"ccef499d 10.0.0.2:6379@16379 myself,master - 0 0 121 connected 0-16383\n"+
				"a1e897f0 10.0.0.1:6379@16379 master - 0 0 122 connected\n", p0Client)
		r0 := makeNode("a1e897f0", "10.0.0.1", "s0", valkey.FlagSlave, "140",
			"a1e897f0 10.0.0.1:6379@16379 myself,slave ccef499d 0 0 121 connected\n"+
				"ccef499d 10.0.0.2:6379@16379 master - 0 0 121 connected 0-16383\n", r0Client)

		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "ccef499d", Slots: p0.GetSlots(), Nodes: []*valkey.NodeState{p0, r0}},
			},
		}

		p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).
			Return(vmock.Result(vmock.ValkeyString("BUMPED 141")))

		assert.Equal(t, 1, r.healGhostReplicaEpochs(context.Background(), cluster, state))
		select {
		case ev := <-recorder.Events:
			assert.Contains(t, ev, "PrimaryEpochBumped")
		default:
			t.Fatal("expected PrimaryEpochBumped event")
		}
	})

	t.Run("defers BUMPEPOCH until primary currentEpoch reaches ghost epoch and does not loop once above it", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)
		r0Client := vmock.NewClient(ctrl)

		// p1 lists r0 at ghost epoch 122, while p0's currentEpoch still lags at 121 -> defer.
		p0 := makeNode("ccef499d", "10.0.0.2", "s0", valkey.FlagMaster, "121",
			"ccef499d 10.0.0.2:6379@16379 myself,master - 0 0 121 connected 0-8191\n"+
				"a1e897f0 10.0.0.1:6379@16379 slave ccef499d 0 0 121 connected\n", p0Client)
		p1 := makeNode("p1", "10.0.1.1", "s1", valkey.FlagMaster, "122",
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 120 connected 8192-16383\n"+
				"a1e897f0 10.0.0.1:6379@16379 master - 0 0 122 connected\n", p1Client)
		r0 := makeNode("a1e897f0", "10.0.0.1", "s0", valkey.FlagSlave, "121",
			"a1e897f0 10.0.0.1:6379@16379 myself,slave ccef499d 0 0 121 connected\n", r0Client)

		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "ccef499d", Slots: p0.GetSlots(), Nodes: []*valkey.NodeState{p0, r0}},
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*valkey.NodeState{p1}},
			},
		}
		assert.Equal(t, 0, r.healGhostReplicaEpochs(context.Background(), cluster, state))

		// Once p0 has already bumped to 141 (> 122), even if p1 still shows 122, no second bump fires.
		p0.SetClusterNodesForTesting("ccef499d 10.0.0.2:6379@16379 myself,master - 0 0 141 connected 0-8191\n")
		p0.ClusterInfo["cluster_current_epoch"] = "141"
		assert.Equal(t, 0, r.healGhostReplicaEpochs(context.Background(), cluster, state))
	})

	t.Run("emits PrimaryEpochBumpFailed warning when CLUSTER BUMPEPOCH fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		recorder := events.NewFakeRecorder(16)
		r := &ValkeyClusterReconciler{Recorder: recorder}

		p0Client := vmock.NewClient(ctrl)
		r0Client := vmock.NewClient(ctrl)

		p0 := makeNode("ccef499d", "10.0.0.2", "s0", valkey.FlagMaster, "140",
			"ccef499d 10.0.0.2:6379@16379 myself,master - 0 0 121 connected 0-16383\n"+
				"a1e897f0 10.0.0.1:6379@16379 master - 0 0 122 connected\n", p0Client)
		r0 := makeNode("a1e897f0", "10.0.0.1", "s0", valkey.FlagSlave, "140",
			"a1e897f0 10.0.0.1:6379@16379 myself,slave ccef499d 0 0 121 connected\n"+
				"ccef499d 10.0.0.2:6379@16379 master - 0 0 121 connected 0-16383\n", r0Client)

		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "ccef499d", Slots: p0.GetSlots(), Nodes: []*valkey.NodeState{p0, r0}},
			},
		}

		p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).
			Return(vmock.ErrorResult(errors.New("NOPERM user has no permissions")))

		assert.Equal(t, 0, r.healGhostReplicaEpochs(context.Background(), cluster, state))
		select {
		case ev := <-recorder.Events:
			assert.Contains(t, ev, "Warning PrimaryEpochBumpFailed")
			assert.Contains(t, ev, "NOPERM")
		default:
			t.Fatal("expected PrimaryEpochBumpFailed warning event")
		}
	})
}

// The scale-out replica still follows a dead primary. A voter saw the
// replica's earlier promotion and now refuses to vote for it (#883).
func TestSlotlessShardRecovery(t *testing.T) {
	for _, tc := range []string{"recover", "adopted sibling", "slots missing", "old owner listed with slots", "old primary answered",
		"wrong shard", "replacement not known", "old primary only suspected", "replica listed with slots", "persistent"} {
		t.Run(tc, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}
			cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 2}}
			old := "old 10.0.0.3:6379@16379 master,fail - 0 0 4 disconnected"
			ghost := "rep 10.0.0.2:6379@16379 master - 0 0 5 connected"
			target := "new 10.0.0.4:6379@16379 master - 0 0 1 connected"
			slots := "0-16383"
			index := 1
			switch tc {
			case "slots missing":
				slots = "0-16382"
			case "old owner listed with slots":
				old += " 16383"
			case "replica listed with slots":
				ghost += " 16383"
			case "wrong shard":
				index = 0
			case "replacement not known":
				target = ""
			case "old primary only suspected":
				old = "old 10.0.0.3:6379@16379 master,fail? - 0 0 4 disconnected"
			case "persistent":
				cluster.Spec.Persistence = &valkeyiov1alpha1.PersistenceSpec{}
			}
			report := old
			if tc == "old primary only suspected" {
				report = ""
			}
			voter := orphanTestNode("p", "p 10.0.0.1:6379@16379 myself,master - 0 0 2 connected "+slots, report, ghost)
			voter.Flags = valkey.FlagMaster
			rep := orphanTestNode("rep", "rep 10.0.0.2:6379@16379 myself,slave old 0 0 4 connected", old, target)
			rep.Flags = valkey.FlagSlave
			replacement := orphanTestNode("new", "new 10.0.0.4:6379@16379 myself,master - 0 0 1 connected",
				"p 10.0.0.1:6379@16379 master - 0 0 2 connected "+slots)
			replacement.Flags = valkey.FlagMaster
			for _, n := range []*valkey.NodeState{voter, rep, replacement} {
				n.ClusterInfo["cluster_size"] = "1"
				n.ClusterInfo["cluster_current_epoch"] = "6"
				n.Address = n.Myself().Host
			}
			repClient, newClient := vmock.NewClient(ctrl), vmock.NewClient(ctrl)
			rep.Client, replacement.Client = repClient, newClient
			nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
				testValkeyNodeWithLabels("rep", 1, 1, rep.Address),
				testValkeyNodeWithLabels("new", index, 0, replacement.Address),
			}}
			serving := &valkey.ShardState{PrimaryId: voter.Id, Nodes: []*valkey.NodeState{voter}, Slots: voter.GetSlots()}
			state := &valkey.ClusterState{Shards: []*valkey.ShardState{serving, {Id: "s1", Nodes: []*valkey.NodeState{rep}}},
				PendingNodes: []*valkey.NodeState{replacement}}
			if tc == "old primary answered" {
				state.NoteIncompleteForTesting("10.0.0.3", "old", "CLUSTER INFO")
			}
			if tc == "adopted sibling" {
				nodes.Items[1].Labels[LabelNodeIndex] = "2"
				state.PendingNodes = nil
				state.Shards[1].PrimaryId = replacement.Id
				state.Shards[1].Nodes = append(state.Shards[1].Nodes, replacement)
			}
			if tc != "recover" && tc != "adopted sibling" {
				require.Zero(t, r.reattachStrandedReplicas(context.Background(), cluster, state, nodes))
				return
			}
			require.Empty(t, orphansToTakeOver(state))
			repClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "REPLICATE", "new")).Return(vmock.Result(vmock.ValkeyString("OK")))
			require.Equal(t, 1, r.reattachStrandedReplicas(context.Background(), cluster, state, nodes))

			// On the next scrape the replica names the replacement, so it is
			// adopted into the shard even though neither owns slots yet.
			rep.SetClusterNodesForTesting("rep 10.0.0.2:6379@16379 myself,slave new 0 0 1 connected\n" + target + "\n")
			next := &valkey.ClusterState{Shards: []*valkey.ShardState{serving,
				{Id: "s2", PrimaryId: replacement.Id, Nodes: []*valkey.NodeState{replacement, rep}}}}
			newClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "BUMPEPOCH")).Return(vmock.Result(vmock.ValkeyString("BUMPED 7")))
			require.Equal(t, 1, r.healGhostReplicaEpochs(context.Background(), cluster, next))
			voterClient := vmock.NewClient(ctrl)
			voter.Client = voterClient
			voterClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "FORGET", "old")).Return(vmock.Result(vmock.ValkeyString("OK")))
			r.forgetStaleNodes(context.Background(), cluster, next, nodes)
		})
	}
}
