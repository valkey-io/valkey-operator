/*
Copyright 2025 Valkey Contributors.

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
	"testing"

	"github.com/stretchr/testify/assert"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

func TestFindFailoverShard(t *testing.T) {
	t.Run("primary with synced replica returns shard", func(t *testing.T) {
		primary := &valkey.NodeState{Address: "10.0.0.1", Id: "node-1", Flags: valkey.FlagMaster}
		primary.SetClusterNodesForTesting("node-1 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
			"node-2 10.0.0.2:6379@16379 slave node-1 0 0 1 connected\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-1",
					PrimaryId: "node-1",
					Nodes: []*valkey.NodeState{
						primary,
						{Address: "10.0.0.2", Id: "node-2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
					},
				},
			},
		}
		shard, replicas := findFailoverShard(state, "10.0.0.1")
		assert.NotNil(t, shard)
		assert.Len(t, replicas, 1)
	})

	t.Run("primary that has not learnt synced replica returns nil", func(t *testing.T) {
		// Replica reports master_link_status:up, but the primary's CLUSTER NODES
		// does not list it yet (gossip has not reached the primary).
		primary := &valkey.NodeState{Address: "10.0.0.1", Id: "node-1", Flags: valkey.FlagMaster}
		primary.SetClusterNodesForTesting("node-1 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-1",
					PrimaryId: "node-1",
					Nodes: []*valkey.NodeState{
						primary,
						{Address: "10.0.0.2", Id: "node-2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
					},
				},
			},
		}
		shard, replicas := findFailoverShard(state, "10.0.0.1")
		assert.Nil(t, shard)
		assert.Nil(t, replicas)
	})

	t.Run("2-shard primary whose peer primary has not learnt synced replica returns nil", func(t *testing.T) {
		p0 := &valkey.NodeState{Address: "10.0.0.1", Id: "node-0", Flags: valkey.FlagMaster}
		p0.SetClusterNodesForTesting("node-0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n")
		p1 := &valkey.NodeState{Address: "10.0.1.1", Id: "node-1", Flags: valkey.FlagMaster}
		p1.SetClusterNodesForTesting("node-1 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 8192-16383\n" +
			"node-2 10.0.1.2:6379@16379 slave node-1 0 0 1 connected\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "node-0", Nodes: []*valkey.NodeState{p0}},
				{
					Id:        "shard-1",
					PrimaryId: "node-1",
					Nodes: []*valkey.NodeState{
						p1,
						{Address: "10.0.1.2", Id: "node-2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
					},
				},
			},
		}
		shard, replicas := findFailoverShard(state, "10.0.1.1")
		assert.Nil(t, shard)
		assert.Nil(t, replicas)
	})

	t.Run("replica address returns nil", func(t *testing.T) {
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-1",
					PrimaryId: "node-1",
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.1", Id: "node-1", Flags: valkey.FlagMaster},
						{Address: "10.0.0.2", Id: "node-2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
					},
				},
			},
		}
		shard, replicas := findFailoverShard(state, "10.0.0.2")
		assert.Nil(t, shard)
		assert.Nil(t, replicas)
	})

	t.Run("primary with no replicas returns nil", func(t *testing.T) {
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-1",
					PrimaryId: "node-1",
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.1", Id: "node-1", Flags: valkey.FlagMaster},
					},
				},
			},
		}
		shard, replicas := findFailoverShard(state, "10.0.0.1")
		assert.Nil(t, shard)
		assert.Nil(t, replicas)
	})

	t.Run("primary with unsynced replica returns nil", func(t *testing.T) {
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-1",
					PrimaryId: "node-1",
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.1", Id: "node-1", Flags: valkey.FlagMaster},
						{Address: "10.0.0.2", Id: "node-2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "down"}},
					},
				},
			},
		}
		shard, replicas := findFailoverShard(state, "10.0.0.1")
		assert.Nil(t, shard)
		assert.Nil(t, replicas)
	})

	t.Run("primary whose only replica a peer reports as fail? returns nil", func(t *testing.T) {
		// The replica's own scrape is clean: link up, no failure flag on its
		// own entry. The primary's CLUSTER NODES is what marks it fail?.
		primary := &valkey.NodeState{Address: "10.0.0.1", Id: "node-1", Flags: valkey.FlagMaster,
			ClusterInfo: map[string]string{"cluster_size": "1"}}
		primary.SetClusterNodesForTesting("node-1 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
			"node-2 10.0.0.2:6379@16379 slave,fail? node-1 0 0 1 connected\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-1",
					PrimaryId: "node-1",
					Nodes: []*valkey.NodeState{
						primary,
						{Address: "10.0.0.2", Id: "node-2", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
					},
				},
			},
		}
		shard, replicas := findFailoverShard(state, "10.0.0.1")
		assert.Nil(t, shard)
		assert.Nil(t, replicas)
	})

	t.Run("unknown address returns nil", func(t *testing.T) {
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-1",
					PrimaryId: "node-1",
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.1", Id: "node-1", Flags: valkey.FlagMaster},
					},
				},
			},
		}
		shard, replicas := findFailoverShard(state, "10.0.0.99")
		assert.Nil(t, shard)
		assert.Nil(t, replicas)
	})
}

func TestNeedsProactiveFailoverForRoll(t *testing.T) {
	base := func() (*valkeyiov1alpha1.ValkeyNode, *valkeyiov1alpha1.ValkeyNode) {
		current := &valkeyiov1alpha1.ValkeyNode{
			Spec:   valkeyiov1alpha1.ValkeyNodeSpec{Image: "valkey:8", WorkloadRevision: "rev-a"},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.1"},
		}
		desired := current.DeepCopy()
		return current, desired
	}

	t.Run("observed template matches desired template does not need failover", func(t *testing.T) {
		current, desired := base()
		assert.False(t, needsProactiveFailoverForRoll(current, desired, "rev-a"))
	})

	t.Run("stale current spec with unchanged template does not need failover", func(t *testing.T) {
		// The #401 class: the stored spec encodes differently from desired
		// (e.g. bool→*bool conversion) but renders the same template.
		current, desired := base()
		current.Spec.Image = "stale-encoding"
		assert.False(t, needsProactiveFailoverForRoll(current, desired, "rev-a"))
	})

	t.Run("observed template differs from desired template needs failover", func(t *testing.T) {
		current, desired := base()
		desired.Spec.WorkloadRevision = "rev-b"
		assert.True(t, needsProactiveFailoverForRoll(current, desired, "rev-a"))
	})

	t.Run("no running pod does not need failover", func(t *testing.T) {
		current, desired := base()
		current.Status.PodIP = ""
		desired.Spec.WorkloadRevision = "rev-b"
		assert.False(t, needsProactiveFailoverForRoll(current, desired, "rev-a"))
	})

	t.Run("missing workload with a recorded pod IP needs failover on a revision change", func(t *testing.T) {
		// The workload was orphan-deleted and the pod kept running; its
		// template is unknown, so a new revision may replace it.
		current, desired := base()
		desired.Spec.WorkloadRevision = "rev-b"
		assert.True(t, needsProactiveFailoverForRoll(current, desired, ""))
	})

	t.Run("missing workload with an unchanged revision does not need failover", func(t *testing.T) {
		current, desired := base()
		assert.False(t, needsProactiveFailoverForRoll(current, desired, ""))
	})

	t.Run("empty revision backfill when the observed template matches does not need failover", func(t *testing.T) {
		current, desired := base()
		current.Spec.WorkloadRevision = ""
		desired.Spec.WorkloadRevision = "rev-b"
		assert.False(t, needsProactiveFailoverForRoll(current, desired, "rev-b"))
	})

	t.Run("workload type swap needs failover even with identical template", func(t *testing.T) {
		current, desired := base()
		current.Spec.WorkloadType = valkeyiov1alpha1.WorkloadTypeDeployment
		desired.Spec.WorkloadType = valkeyiov1alpha1.WorkloadTypeStatefulSet
		assert.True(t, needsProactiveFailoverForRoll(current, desired, "rev-a"))
	})

	t.Run("defaulted workload type is not a swap", func(t *testing.T) {
		// "" means StatefulSet (CRD default); ""→"StatefulSet" is a spec-shape
		// change, not a workload swap.
		current, desired := base()
		current.Spec.WorkloadType = ""
		desired.Spec.WorkloadType = valkeyiov1alpha1.WorkloadTypeStatefulSet
		assert.False(t, needsProactiveFailoverForRoll(current, desired, "rev-a"))
	})
}
