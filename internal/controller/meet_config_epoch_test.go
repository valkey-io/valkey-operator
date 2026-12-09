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

func TestMeetIsolatedNodes_ConfigEpochPolicy(t *testing.T) {
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"},
	}

	t.Run("fresh bootstrap with replica as meetTarget sets sequential epochs only on primaries before MEET", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		// Order isolated nodes starting with a replica to prove meetTarget==isolated[0]
		// still leaves replicas at epoch 0 and assigns contiguous epochs 1, 2 to primaries.
		r0Client := vmock.NewClient(ctrl)
		p0Client := vmock.NewClient(ctrl)
		r1Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)

		r0 := isolatedNodeState("r0", "10.0.0.2", r0Client)
		p0 := isolatedNodeState("p0", "10.0.0.1", p0Client)
		r1 := isolatedNodeState("r1", "10.0.1.2", r1Client)
		p1 := isolatedNodeState("p1", "10.0.1.1", p1Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{
			Items: []valkeyiov1alpha1.ValkeyNode{
				testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
				testValkeyNodeWithLabels("c-0-1", 0, 1, "10.0.0.2"),
				testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
				testValkeyNodeWithLabels("c-1-1", 1, 1, "10.0.1.2"),
			},
		}
		state := &valkey.ClusterState{
			PendingNodes: []*valkey.NodeState{r0, p0, r1, p1},
		}

		// SET-CONFIG-EPOCH must happen BEFORE CLUSTER MEET on each primary.
		gomock.InOrder(
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "SET-CONFIG-EPOCH", "1")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "SET-CONFIG-EPOCH", "2")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			r0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			r1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			r0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.2", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			r0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 3, met)
	})

	t.Run("fresh bootstrap with primary as meetTarget still sets epoch on meetTarget before MEET", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		r0Client := vmock.NewClient(ctrl)
		p1Client := vmock.NewClient(ctrl)
		r1Client := vmock.NewClient(ctrl)

		p0 := isolatedNodeState("p0", "10.0.0.1", p0Client)
		r0 := isolatedNodeState("r0", "10.0.0.2", r0Client)
		p1 := isolatedNodeState("p1", "10.0.1.1", p1Client)
		r1 := isolatedNodeState("r1", "10.0.1.2", r1Client)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{
			Items: []valkeyiov1alpha1.ValkeyNode{
				testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
				testValkeyNodeWithLabels("c-0-1", 0, 1, "10.0.0.2"),
				testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
				testValkeyNodeWithLabels("c-1-1", 1, 1, "10.0.1.2"),
			},
		}
		state := &valkey.ClusterState{
			PendingNodes: []*valkey.NodeState{p0, r0, p1, r1},
		}

		// p0 is isolated[0] (the bootstrap meetTarget): it must receive SET-CONFIG-EPOCH 1
		// before isolated = isolated[1:] removes it from the MEET loop.
		gomock.InOrder(
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "SET-CONFIG-EPOCH", "1")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "SET-CONFIG-EPOCH", "2")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			r0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			r1Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.2", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 3, met)
	})

	t.Run("single-node cluster sets epoch 1 on sole primary with no MEET", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		p0Client := vmock.NewClient(ctrl)
		p0 := isolatedNodeState("p0", "10.0.0.1", p0Client)
		nodes := &valkeyiov1alpha1.ValkeyNodeList{
			Items: []valkeyiov1alpha1.ValkeyNode{
				testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
			},
		}
		state := &valkey.ClusterState{PendingNodes: []*valkey.NodeState{p0}}

		p0Client.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "SET-CONFIG-EPOCH", "1")).
			Return(vmock.Result(vmock.ValkeyString("OK")))

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 0, met)
	})

	t.Run("rejoining replica does not receive SET-CONFIG-EPOCH", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		primaryClient := vmock.NewClient(ctrl)
		replicaClient := vmock.NewClient(ctrl)

		primary := &valkey.NodeState{
			Id:          "p0",
			Address:     "10.0.0.1",
			Port:        6379,
			Flags:       valkey.FlagMaster,
			Client:      primaryClient,
			ClusterInfo: map[string]string{"cluster_known_nodes": "3", "cluster_current_epoch": "366"},
		}
		primary.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 366 connected 0-16383\n")
		replica := isolatedNodeState("r0new", "10.0.0.2", replicaClient)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{
			Items: []valkeyiov1alpha1.ValkeyNode{
				testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
				testValkeyNodeWithLabels("c-0-1", 0, 1, "10.0.0.2"),
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "p0", Slots: primary.GetSlots(), Nodes: []*valkey.NodeState{primary}},
			},
			PendingNodes: []*valkey.NodeState{replica},
		}

		// Strictly no CLUSTER SET-CONFIG-EPOCH on replicaClient.
		replicaClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
			Return(vmock.Result(vmock.ValkeyString("OK")))
		primaryClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).
			Return(vmock.Result(vmock.ValkeyString("OK")))

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, met)
	})

	t.Run("post-failover node-index=0 replacement does not receive SET-CONFIG-EPOCH", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		promotedClient := vmock.NewClient(ctrl)
		replacementClient := vmock.NewClient(ctrl)

		// Node index 1 (10.0.7.2) was promoted to primary of shard 7 at epoch 366.
		promoted := &valkey.NodeState{
			Id:          "0bcc3f14",
			Address:     "10.0.7.2",
			Port:        6379,
			Flags:       valkey.FlagMaster,
			Client:      promotedClient,
			ClusterInfo: map[string]string{"cluster_known_nodes": "3", "cluster_current_epoch": "366"},
		}
		promoted.SetClusterNodesForTesting("0bcc3f14 10.0.7.2:6379@16379 myself,master - 0 0 366 connected 4098-5463\n")
		// Node index 0 (10.0.7.1) restarted without persistence and is isolated.
		replacement := isolatedNodeState("0700632b", "10.0.7.1", replacementClient)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{
			Items: []valkeyiov1alpha1.ValkeyNode{
				testValkeyNodeWithLabels("c-7-0", 7, 0, "10.0.7.1"),
				testValkeyNodeWithLabels("c-7-1", 7, 1, "10.0.7.2"),
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s7", PrimaryId: "0bcc3f14", Slots: promoted.GetSlots(), Nodes: []*valkey.NodeState{promoted}},
			},
			PendingNodes: []*valkey.NodeState{replacement},
		}

		// Strictly no CLUSTER SET-CONFIG-EPOCH (which would set 367 > 366 and strand
		// peers listing 0700632b as a slotless master after CLUSTER REPLICATE).
		replacementClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.7.2", "6379")).
			Return(vmock.Result(vmock.ValkeyString("OK")))
		promotedClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.7.1", "6379")).
			Return(vmock.Result(vmock.ValkeyString("OK")))

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, met)
	})

	t.Run("mid-failover orphaned replica in shard prevents SET-CONFIG-EPOCH on restarted node-index=0", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		orphanClient := vmock.NewClient(ctrl)
		replacementClient := vmock.NewClient(ctrl)

		orphan := &valkey.NodeState{
			Id:          "r0",
			Address:     "10.0.0.2",
			Port:        6379,
			Flags:       valkey.FlagSlave,
			Client:      orphanClient,
			ClusterInfo: map[string]string{"cluster_known_nodes": "2", "cluster_current_epoch": "10"},
		}
		orphan.SetClusterNodesForTesting("r0 10.0.0.2:6379@16379 myself,slave deadp0 0 0 10 connected\n")
		replacement := isolatedNodeState("p0new", "10.0.0.1", replacementClient)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{
			Items: []valkeyiov1alpha1.ValkeyNode{
				testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
				testValkeyNodeWithLabels("c-0-1", 0, 1, "10.0.0.2"),
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "", Slots: nil, Nodes: []*valkey.NodeState{orphan}},
			},
			PendingNodes: []*valkey.NodeState{replacement},
		}

		// Orphan replica is in state.Shards and will be promoted; restarted 0-0 stays at epoch 0.
		replacementClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).
			Return(vmock.Result(vmock.ValkeyString("OK")))
		orphanClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
			Return(vmock.Result(vmock.ValkeyString("OK")))

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, met)
	})

	t.Run("post-failover node-index=0 skips SET-CONFIG-EPOCH when promoted primary is unreadable-but-serving", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		otherShardClient := vmock.NewClient(ctrl)
		replacementClient := vmock.NewClient(ctrl)

		// Shard 0 is scraped and lists shard 7's promoted primary (0bcc3f14 at 10.0.7.2) with slots.
		otherShard := &valkey.NodeState{
			Id:          "p0",
			Address:     "10.0.0.1",
			Port:        6379,
			Flags:       valkey.FlagMaster,
			Client:      otherShardClient,
			ClusterInfo: map[string]string{"cluster_known_nodes": "2", "cluster_current_epoch": "366"},
		}
		otherShard.SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 10 connected 0-4097\n" +
				"0bcc3f14 10.0.7.2:6379@16379 master - 0 0 366 connected 4098-5463\n",
		)
		replacement := isolatedNodeState("0700632b", "10.0.7.1", replacementClient)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{
			Items: []valkeyiov1alpha1.ValkeyNode{
				testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
				testValkeyNodeWithLabels("c-7-0", 7, 0, "10.0.7.1"),
				testValkeyNodeWithLabels("c-7-1", 7, 1, "10.0.7.2"),
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "p0", Slots: otherShard.GetSlots(), Nodes: []*valkey.NodeState{otherShard}},
			},
			PendingNodes: []*valkey.NodeState{replacement},
		}
		// Promoted primary answered with a command error (not FailedConnection),
		// so it was dropped from state.Shards into IncompleteScrapes.
		state.NoteIncompleteForTesting("10.0.7.2", "0bcc3f14", "CLUSTER INFO")

		replacementClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
			Return(vmock.Result(vmock.ValkeyString("OK")))
		otherShardClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.7.1", "6379")).
			Return(vmock.Result(vmock.ValkeyString("OK")))

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, met)
	})

	t.Run("transient FailedConnection to Ready promoted primary skips SET-CONFIG-EPOCH, whereas NotReady sibling allows it", func(t *testing.T) {
		for _, siblingReady := range []bool{true, false} {
			name := "siblingReady=true"
			if !siblingReady {
				name = "siblingReady=false"
			}
			t.Run(name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

				otherShardClient := vmock.NewClient(ctrl)
				replacementClient := vmock.NewClient(ctrl)

				otherShard := &valkey.NodeState{
					Id:          "p0",
					Address:     "10.0.0.1",
					Port:        6379,
					Flags:       valkey.FlagMaster,
					Client:      otherShardClient,
					ClusterInfo: map[string]string{"cluster_known_nodes": "2", "cluster_current_epoch": "366"},
				}
				otherShard.SetClusterNodesForTesting(
					"p0 10.0.0.1:6379@16379 myself,master - 0 0 10 connected 0-4097\n" +
						"0bcc3f14 10.0.7.2:6379@16379 master - 0 0 366 connected 4098-5463\n",
				)
				replacement := isolatedNodeState("0700632b", "10.0.7.1", replacementClient)

				promotedVN := testValkeyNodeWithLabels("c-7-1", 7, 1, "10.0.7.2")
				promotedVN.Status.Ready = siblingReady

				nodes := &valkeyiov1alpha1.ValkeyNodeList{
					Items: []valkeyiov1alpha1.ValkeyNode{
						testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
						testValkeyNodeWithLabels("c-7-0", 7, 0, "10.0.7.1"),
						promotedVN,
					},
				}
				state := &valkey.ClusterState{
					Shards: []*valkey.ShardState{
						{Id: "s0", PrimaryId: "p0", Slots: otherShard.GetSlots(), Nodes: []*valkey.NodeState{otherShard}},
					},
					PendingNodes: []*valkey.NodeState{replacement},
				}
				state.NoteIncompleteForTesting("10.0.7.2", "", valkey.FailedConnection)

				if !siblingReady {
					gomock.InOrder(
						replacementClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "SET-CONFIG-EPOCH", "367")).
							Return(vmock.Result(vmock.ValkeyString("OK"))),
						replacementClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
							Return(vmock.Result(vmock.ValkeyString("OK"))),
						otherShardClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.7.1", "6379")).
							Return(vmock.Result(vmock.ValkeyString("OK"))),
					)
				} else {
					replacementClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
						Return(vmock.Result(vmock.ValkeyString("OK")))
					otherShardClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.7.1", "6379")).
						Return(vmock.Result(vmock.ValkeyString("OK")))
				}

				met, err := r.meetIsolatedNodes(context.Background(), cluster, state, nodes)
				require.NoError(t, err)
				assert.Equal(t, 1, met)
			})
		}
	})

	t.Run("dead-shard replacement and scale-out use cluster-wide max epoch only on node-index=0", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		meetTargetClient := vmock.NewClient(ctrl)
		higherEpochClient := vmock.NewClient(ctrl)
		newPrimaryClient := vmock.NewClient(ctrl)
		newReplicaClient := vmock.NewClient(ctrl)

		// meetTarget (shard 0) lags at current_epoch 40 while shard 2 already reports 45.
		// New primary 1-0 must get 46 (cluster-wide max + 1), and 1-1 must get none.
		meetTarget := &valkey.NodeState{
			Id:          "p0",
			Address:     "10.0.0.1",
			Port:        6379,
			Flags:       valkey.FlagMaster,
			Client:      meetTargetClient,
			ClusterInfo: map[string]string{"cluster_known_nodes": "3", "cluster_current_epoch": "40"},
		}
		meetTarget.SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 10 connected 0-5461\n" +
				"p2 10.0.2.1:6379@16379 master - 0 0 40 connected 10923-16383\n" +
				"dead1 10.0.1.99:6379@16379 master,fail - 0 0 42 disconnected 5462-10922\n",
		)
		higherEpoch := &valkey.NodeState{
			Id:          "p2",
			Address:     "10.0.2.1",
			Port:        6379,
			Flags:       valkey.FlagMaster,
			Client:      higherEpochClient,
			ClusterInfo: map[string]string{"cluster_known_nodes": "3", "cluster_current_epoch": "45"},
		}
		higherEpoch.SetClusterNodesForTesting(
			"p2 10.0.2.1:6379@16379 myself,master - 0 0 45 connected 10923-16383\n" +
				"p0 10.0.0.1:6379@16379 master - 0 0 10 connected 0-5461\n" +
				"dead1 10.0.1.99:6379@16379 master,fail - 0 0 42 disconnected 5462-10922\n",
		)

		newPrimary := isolatedNodeState("p1new", "10.0.1.1", newPrimaryClient)
		newReplica := isolatedNodeState("r1new", "10.0.1.2", newReplicaClient)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{
			Items: []valkeyiov1alpha1.ValkeyNode{
				testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
				testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
				testValkeyNodeWithLabels("c-1-1", 1, 1, "10.0.1.2"),
				testValkeyNodeWithLabels("c-2-0", 2, 0, "10.0.2.1"),
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "p0", Slots: meetTarget.GetSlots(), Nodes: []*valkey.NodeState{meetTarget}},
				{Id: "s2", PrimaryId: "p2", Slots: higherEpoch.GetSlots(), Nodes: []*valkey.NodeState{higherEpoch}},
			},
			PendingNodes: []*valkey.NodeState{newReplica, newPrimary},
		}

		gomock.InOrder(
			newPrimaryClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "SET-CONFIG-EPOCH", "46")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			newReplicaClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			meetTargetClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.2", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			newPrimaryClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			meetTargetClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 2, met)
	})

	t.Run("SET-CONFIG-EPOCH error is tolerated and MEET still executes", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

		targetClient := vmock.NewClient(ctrl)
		newPrimaryClient := vmock.NewClient(ctrl)

		target := &valkey.NodeState{
			Id:          "p0",
			Address:     "10.0.0.1",
			Port:        6379,
			Flags:       valkey.FlagMaster,
			Client:      targetClient,
			ClusterInfo: map[string]string{"cluster_known_nodes": "2", "cluster_current_epoch": "5"},
		}
		target.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 5 connected 0-8191\n")
		newPrimary := isolatedNodeState("p1", "10.0.1.1", newPrimaryClient)

		nodes := &valkeyiov1alpha1.ValkeyNodeList{
			Items: []valkeyiov1alpha1.ValkeyNode{
				testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
				testValkeyNodeWithLabels("c-1-0", 1, 0, "10.0.1.1"),
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s0", PrimaryId: "p0", Slots: target.GetSlots(), Nodes: []*valkey.NodeState{target}},
			},
			PendingNodes: []*valkey.NodeState{newPrimary},
		}

		gomock.InOrder(
			newPrimaryClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "SET-CONFIG-EPOCH", "6")).
				Return(vmock.ErrorResult(errors.New("ERR Node config epoch is already non-zero"))),
			newPrimaryClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
			targetClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.1.1", "6379")).
				Return(vmock.Result(vmock.ValkeyString("OK"))),
		)

		met, err := r.meetIsolatedNodes(context.Background(), cluster, state, nodes)
		require.NoError(t, err)
		assert.Equal(t, 1, met)
	})

	t.Run("nil ValkeyNodeList or missing node entry skips SET-CONFIG-EPOCH safely", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			nodes *valkeyiov1alpha1.ValkeyNodeList
		}{
			{name: "nil list", nodes: nil},
			{name: "missing node entry", nodes: &valkeyiov1alpha1.ValkeyNodeList{
				Items: []valkeyiov1alpha1.ValkeyNode{
					testValkeyNodeWithLabels("c-0-0", 0, 0, "10.0.0.1"),
				},
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

				targetClient := vmock.NewClient(ctrl)
				isoClient := vmock.NewClient(ctrl)

				target := &valkey.NodeState{
					Id:          "p0",
					Address:     "10.0.0.1",
					Port:        6379,
					Flags:       valkey.FlagMaster,
					Client:      targetClient,
					ClusterInfo: map[string]string{"cluster_known_nodes": "2", "cluster_current_epoch": "5"},
				}
				target.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 5 connected 0-16383\n")
				iso := isolatedNodeState("iso", "10.0.0.2", isoClient)

				state := &valkey.ClusterState{
					Shards: []*valkey.ShardState{
						{Id: "s0", PrimaryId: "p0", Slots: target.GetSlots(), Nodes: []*valkey.NodeState{target}},
					},
					PendingNodes: []*valkey.NodeState{iso},
				}

				isoClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
					Return(vmock.Result(vmock.ValkeyString("OK")))
				targetClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.2", "6379")).
					Return(vmock.Result(vmock.ValkeyString("OK")))

				met, err := r.meetIsolatedNodes(context.Background(), cluster, state, tc.nodes)
				require.NoError(t, err)
				assert.Equal(t, 1, met)
			})
		}
	})
}
