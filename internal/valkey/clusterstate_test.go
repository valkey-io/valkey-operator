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

package valkey

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	vclient "github.com/valkey-io/valkey-go"
	vmock "github.com/valkey-io/valkey-go/mock"
	"go.uber.org/mock/gomock"
)

func TestParseSlotsRange(t *testing.T) {
	// Slot range
	slots, err := parseSlotsRange("0-16383")
	if err != nil {
		t.Errorf("Expected not expected, got %v", err)
	}
	expect := SlotsRange{0, 16383}
	if slots != expect {
		t.Errorf("Expected %v, got %v", expect, slots)
	}

	// Single slot range
	slots, err = parseSlotsRange("5")
	if err != nil {
		t.Errorf("Expected not expected, got %v", err)
	}
	expect = SlotsRange{5, 5}
	if slots != expect {
		t.Errorf("Expected %v, got %v", expect, slots)
	}

	// Not a slot or a range
	for _, bad := range []string{"", "x", "-5", "5-", "1-2-3", "9-3", "0--0"} {
		if _, err := parseSlotsRange(bad); err == nil {
			t.Errorf("Expected an error for %q", bad)
		}
	}
}

func TestSubtractSlotsRange(t *testing.T) {
	base := SlotsRange{0, 16383}
	remove := SlotsRange{10, 16380}
	expect := []SlotsRange{{0, 9}, {16381, 16383}}
	result := SubtractSlotsRange(base, remove)
	if !reflect.DeepEqual(result, expect) {
		t.Errorf("Expected %v, got %v", expect, result)
	}

	base = SlotsRange{0, 10}
	remove = SlotsRange{5, 10}
	expect = []SlotsRange{{0, 4}}
	result = SubtractSlotsRange(base, remove)
	if !reflect.DeepEqual(result, expect) {
		t.Errorf("Expected %v, got %v", expect, result)
	}

	base = SlotsRange{0, 10}
	remove = SlotsRange{0, 9}
	expect = []SlotsRange{{10, 10}}
	result = SubtractSlotsRange(base, remove)
	if !reflect.DeepEqual(result, expect) {
		t.Errorf("Expected %v, got %v", expect, result)
	}

	base = SlotsRange{0, 10}
	remove = SlotsRange{0, 10}
	result = SubtractSlotsRange(base, remove)
	if result != nil {
		t.Errorf("Expected nil, got %v", result)
	}
}

func TestClusterState_FindShardForAddress(t *testing.T) {
	state := &ClusterState{
		Shards: []*ShardState{
			{
				Id:        "shard-1",
				PrimaryId: "node-1",
				Nodes: []*NodeState{
					{Address: "10.0.0.1", Id: "node-1", Flags: FlagMyself | FlagMaster},
					{Address: "10.0.0.2", Id: "node-2", Flags: FlagSlave},
				},
			},
			{
				Id:        "shard-2",
				PrimaryId: "node-3",
				Nodes: []*NodeState{
					{Address: "10.0.0.3", Id: "node-3", Flags: FlagMaster},
				},
			},
		},
	}

	t.Run("found in first shard", func(t *testing.T) {
		shard := state.FindShardForAddress("10.0.0.1")
		if shard == nil || shard.Id != "shard-1" {
			t.Errorf("expected shard-1, got %v", shard)
		}
	})

	t.Run("found replica in first shard", func(t *testing.T) {
		shard := state.FindShardForAddress("10.0.0.2")
		if shard == nil || shard.Id != "shard-1" {
			t.Errorf("expected shard-1, got %v", shard)
		}
	})

	t.Run("found in second shard", func(t *testing.T) {
		shard := state.FindShardForAddress("10.0.0.3")
		if shard == nil || shard.Id != "shard-2" {
			t.Errorf("expected shard-2, got %v", shard)
		}
	})

	t.Run("not found", func(t *testing.T) {
		shard := state.FindShardForAddress("10.0.0.99")
		if shard != nil {
			t.Errorf("expected nil, got %v", shard)
		}
	})
}

func TestShardState_GetSyncedReplicas(t *testing.T) {
	// The one primary owning slots reports cluster_size 1, so its own
	// report is the whole quorum.
	primary := &NodeState{
		Id:          "primary-id",
		Address:     "10.0.0.1",
		Flags:       FlagMyself | FlagMaster,
		Info:        map[string]string{"role": "master"},
		ClusterInfo: map[string]string{"cluster_size": "1"},
	}
	syncedReplica := &NodeState{
		Id:      "replica-1-id",
		Address: "10.0.0.2",
		Flags:   FlagSlave,
		Info:    map[string]string{"role": "slave", "master_link_status": "up"},
	}
	unsyncedReplica := &NodeState{
		Id:      "replica-2-id",
		Address: "10.0.0.3",
		Flags:   FlagSlave,
		Info:    map[string]string{"role": "slave", "master_link_status": "down"},
	}
	// A replica whose own scrape looks healthy: its link is up and its own
	// CLUSTER NODES entry, like every node's own entry, carries no failure
	// flag. Only the primary's view of the cluster says it is failing.
	partitionedReplica := &NodeState{
		Id:      "replica-3-id",
		Address: "10.0.0.4",
		Flags:   FlagSlave,
		Info:    map[string]string{"role": "slave", "master_link_status": "up"},
	}
	loadingReplica := &NodeState{
		Id:      "replica-4-id",
		Address: "10.0.0.5",
		Flags:   FlagSlave,
		Info:    map[string]string{"role": "slave", "master_link_status": "up", "loading": "1"},
	}
	syncingReplica := &NodeState{
		Id:      "replica-5-id",
		Address: "10.0.0.6",
		Flags:   FlagSlave,
		Info:    map[string]string{"role": "slave", "master_link_status": "up", "master_sync_in_progress": "1"},
	}
	strandedReplica := &NodeState{
		Id:      "replica-6-id",
		Address: "10.0.0.7",
		Flags:   FlagMyself | FlagSlave,
		Info:    map[string]string{"role": "slave", "master_link_status": "up"},
	}
	strandedReplica.nodes = ParseClusterNodes("replica-6-id 10.0.0.7:6379@16379 myself,slave former-primary-id 0 0 1 connected\n")
	primary.nodes = ParseClusterNodes("primary-id 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5461\n" +
		"replica-1-id 10.0.0.2:6379@16379 slave primary-id 0 0 1 connected\n" +
		"replica-2-id 10.0.0.3:6379@16379 slave primary-id 0 0 1 connected\n" +
		"replica-3-id 10.0.0.4:6379@16379 slave,fail? primary-id 0 0 1 connected\n" +
		"replica-4-id 10.0.0.5:6379@16379 slave primary-id 0 0 1 connected\n" +
		"replica-5-id 10.0.0.6:6379@16379 slave primary-id 0 0 1 connected\n" +
		"replica-6-id 10.0.0.7:6379@16379 slave former-primary-id 0 0 1 connected\n")

	shard := &ShardState{
		Id:        "shard-0",
		PrimaryId: "primary-id",
		Slots:     []SlotsRange{{0, 5461}},
		Nodes:     []*NodeState{primary, syncedReplica, unsyncedReplica, partitionedReplica, loadingReplica, syncingReplica, strandedReplica},
	}
	state := &ClusterState{Shards: []*ShardState{shard}}

	replicas := shard.GetSyncedReplicas(state)
	if len(replicas) != 1 {
		t.Fatalf("expected 1 synced replica, got %d", len(replicas))
	}
	if replicas[0].Id != "replica-1-id" {
		t.Errorf("expected replica-1-id, got %s", replicas[0].Id)
	}
}

func TestShardState_GetSyncedReplicas_Empty(t *testing.T) {
	primary := &NodeState{
		Id:      "primary-id",
		Address: "10.0.0.1",
		Flags:   FlagMyself | FlagMaster,
		Info:    map[string]string{"role": "master"},
	}
	shard := &ShardState{
		Id:        "shard-0",
		PrimaryId: "primary-id",
		Slots:     []SlotsRange{{0, 5461}},
		Nodes:     []*NodeState{primary},
	}

	replicas := shard.GetSyncedReplicas(&ClusterState{Shards: []*ShardState{shard}})
	if len(replicas) != 0 {
		t.Fatalf("expected 0 synced replicas, got %d", len(replicas))
	}
}

func TestGetUnassignedSlots(t *testing.T) {
	// A shard with no unassigned slots
	cluster := ClusterState{
		Shards: []*ShardState{
			{
				Slots: []SlotsRange{{0, 16383}},
			},
		},
	}
	result := cluster.GetUnassignedSlots()
	if len(result) != 0 {
		t.Errorf("Expected empty array, got %v", result)
	}

	// A single shard with the unassigned slot 0
	cluster = ClusterState{
		Shards: []*ShardState{
			{
				Slots: []SlotsRange{{1, 16383}},
			},
		},
	}
	result = cluster.GetUnassignedSlots()
	expect := []SlotsRange{{0, 0}}
	if !reflect.DeepEqual(result, expect) {
		t.Errorf("Expected %v, got %v", expect, result)
	}

	// Three shards with unassigned slots
	cluster = ClusterState{
		Shards: []*ShardState{
			{
				Slots: []SlotsRange{{100, 200}, {300, 400}},
			},
			{
				Slots: []SlotsRange{{700, 800}},
			},
			{
				Slots: []SlotsRange{{500, 600}},
			},
		},
	}
	result = cluster.GetUnassignedSlots()
	expect = []SlotsRange{{0, 99}, {201, 299}, {401, 499}, {601, 699}, {801, 16383}}
	if !reflect.DeepEqual(result, expect) {
		t.Errorf("Expected %v, got %v", expect, result)
	}
}

func TestCurrentEpoch(t *testing.T) {
	t.Run("parses valid epoch", func(t *testing.T) {
		n := &NodeState{ClusterInfo: map[string]string{"cluster_current_epoch": "42"}}
		if n.CurrentEpoch() != 42 {
			t.Errorf("expected 42, got %d", n.CurrentEpoch())
		}
	})

	t.Run("returns 0 for missing key", func(t *testing.T) {
		n := &NodeState{ClusterInfo: map[string]string{}}
		if n.CurrentEpoch() != 0 {
			t.Errorf("expected 0, got %d", n.CurrentEpoch())
		}
	})

	t.Run("returns 0 for nil map", func(t *testing.T) {
		n := &NodeState{}
		if n.CurrentEpoch() != 0 {
			t.Errorf("expected 0, got %d", n.CurrentEpoch())
		}
	})

	t.Run("returns 0 for non-numeric value", func(t *testing.T) {
		n := &NodeState{ClusterInfo: map[string]string{"cluster_current_epoch": "abc"}}
		if n.CurrentEpoch() != 0 {
			t.Errorf("expected 0, got %d", n.CurrentEpoch())
		}
	})
}

func TestClusterState_HasFailoverQuorum(t *testing.T) {
	t.Run("no shards", func(t *testing.T) {
		state := &ClusterState{Shards: []*ShardState{}}
		if state.HasFailoverQuorum() {
			t.Error("expected false with no shards")
		}
	})

	t.Run("majority alive (2 of 3)", func(t *testing.T) {
		state := &ClusterState{
			Shards: []*ShardState{
				{PrimaryId: "p1", Slots: []SlotsRange{{0, 5461}}, Nodes: []*NodeState{{Id: "p1", ClusterInfo: map[string]string{"cluster_size": "3"}}}},
				{PrimaryId: "p2", Slots: []SlotsRange{{5462, 10922}}, Nodes: []*NodeState{{Id: "p2", ClusterInfo: map[string]string{"cluster_size": "3"}}}},
			},
		}
		if !state.HasFailoverQuorum() {
			t.Error("expected true: 2 > 3/2")
		}
	})

	t.Run("no majority (1 of 3)", func(t *testing.T) {
		state := &ClusterState{
			Shards: []*ShardState{
				{PrimaryId: "p1", Slots: []SlotsRange{{0, 5461}}, Nodes: []*NodeState{{Id: "p1", ClusterInfo: map[string]string{"cluster_size": "3"}}}},
			},
		}
		if state.HasFailoverQuorum() {
			t.Error("expected false: 1 <= 3/2")
		}
	})

	t.Run("all alive (3 of 3)", func(t *testing.T) {
		state := &ClusterState{
			Shards: []*ShardState{
				{PrimaryId: "p1", Slots: []SlotsRange{{0, 5461}}, Nodes: []*NodeState{{Id: "p1", ClusterInfo: map[string]string{"cluster_size": "3"}}}},
				{PrimaryId: "p2", Slots: []SlotsRange{{5462, 10922}}, Nodes: []*NodeState{{Id: "p2", ClusterInfo: map[string]string{"cluster_size": "3"}}}},
				{PrimaryId: "p3", Slots: []SlotsRange{{10923, 16383}}, Nodes: []*NodeState{{Id: "p3", ClusterInfo: map[string]string{"cluster_size": "3"}}}},
			},
		}
		if !state.HasFailoverQuorum() {
			t.Error("expected true: 3 > 3/2")
		}
	})

	t.Run("half alive (2 of 4)", func(t *testing.T) {
		state := &ClusterState{
			Shards: []*ShardState{
				{PrimaryId: "p1", Slots: []SlotsRange{{0, 4095}}, Nodes: []*NodeState{{Id: "p1", ClusterInfo: map[string]string{"cluster_size": "4"}}}},
				{PrimaryId: "p2", Slots: []SlotsRange{{4096, 8191}}, Nodes: []*NodeState{{Id: "p2", ClusterInfo: map[string]string{"cluster_size": "4"}}}},
			},
		}
		if state.HasFailoverQuorum() {
			t.Error("expected false: 2 <= 4/2")
		}
	})

	t.Run("only replicas alive (0 primaries of 3)", func(t *testing.T) {
		state := &ClusterState{
			Shards: []*ShardState{
				{PrimaryId: "", Nodes: []*NodeState{{Id: "r1", ClusterInfo: map[string]string{"cluster_size": "3"}}}},
				{PrimaryId: "", Nodes: []*NodeState{{Id: "r2", ClusterInfo: map[string]string{"cluster_size": "3"}}}},
				{PrimaryId: "", Nodes: []*NodeState{{Id: "r3", ClusterInfo: map[string]string{"cluster_size": "3"}}}},
			},
		}
		if state.HasFailoverQuorum() {
			t.Error("expected false: 0 reachable primaries")
		}
	})

	t.Run("counts a primary that answered before a later command failed when its own table lists slots", func(t *testing.T) {
		state := &ClusterState{
			Shards: []*ShardState{
				{PrimaryId: "p1", Slots: []SlotsRange{{0, 5461}}, Nodes: []*NodeState{{Id: "p1", ClusterInfo: map[string]string{"cluster_size": "3"}}}},
			},
		}
		state.NoteIncompleteForTesting("10.0.0.3", "p3", "CLUSTER NODES")
		if state.HasFailoverQuorum() {
			t.Fatal("expected false: p3's table did not come back, so 1 <= 3/2")
		}
		state.NoteIncompleteForTesting("10.0.0.2", "p2", "CLUSTER INFO", SlotsRange{5462, 10922})
		if !state.HasFailoverQuorum() {
			t.Error("expected true: p1 and p2 make 2 > 3/2")
		}
	})

	t.Run("does not count an answered primary the cluster has failed", func(t *testing.T) {
		p1 := &NodeState{Id: "p1", ClusterInfo: map[string]string{"cluster_size": "3"}}
		p1.SetClusterNodesForTesting("p1 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5461\n" +
			"p2 10.0.0.2:6379@16379 master,fail - 0 0 2 connected 5462-10922\n")
		state := &ClusterState{
			Shards: []*ShardState{{PrimaryId: "p1", Slots: []SlotsRange{{0, 5461}}, Nodes: []*NodeState{p1}}},
		}
		// p2 answered CLUSTER MYID, but its own table is stale: the cluster
		// marked it failed while it was cut off.
		state.NoteIncompleteForTesting("10.0.0.2", "p2", "CLUSTER INFO", SlotsRange{5462, 10922})
		if state.HasFailoverQuorum() {
			t.Error("expected false: p2 is failed, so only p1 counts and 1 <= 3/2")
		}
	})

	t.Run("does not count an answered primary whose slots a counted primary owns", func(t *testing.T) {
		state := &ClusterState{
			Shards: []*ShardState{
				{PrimaryId: "p1", Slots: []SlotsRange{{0, 4095}}, Nodes: []*NodeState{{Id: "p1", ClusterInfo: map[string]string{"cluster_size": "4"}}}},
				// r2 took over p2's slots.
				{PrimaryId: "r2", Slots: []SlotsRange{{4096, 8191}}, Nodes: []*NodeState{{Id: "r2", ClusterInfo: map[string]string{"cluster_size": "4"}}}},
			},
		}
		state.NoteIncompleteForTesting("10.0.0.2", "p2", "CLUSTER INFO", SlotsRange{4096, 8191})
		if state.HasFailoverQuorum() {
			t.Error("expected false: r2 already counts p2's slots, so 2 <= 4/2")
		}
	})

	t.Run("counts an answered primary once", func(t *testing.T) {
		state := &ClusterState{
			Shards: []*ShardState{
				{PrimaryId: "p1", Slots: []SlotsRange{{0, 4095}}, Nodes: []*NodeState{{Id: "p1", ClusterInfo: map[string]string{"cluster_size": "4"}}}},
			},
		}
		state.NoteIncompleteForTesting("10.0.0.2", "p2", "CLUSTER INFO", SlotsRange{4096, 8191})
		state.NoteIncompleteForTesting("10.0.0.3", "p2", "CLUSTER INFO", SlotsRange{4096, 8191})
		if state.HasFailoverQuorum() {
			t.Error("expected false: p1 and p2 make 2 <= 4/2")
		}
	})

	t.Run("returns false when cluster_size missing", func(t *testing.T) {
		state := &ClusterState{
			Shards: []*ShardState{
				{PrimaryId: "p1", Slots: []SlotsRange{{0, 8191}}, Nodes: []*NodeState{{Id: "p1", ClusterInfo: map[string]string{}}}},
				{PrimaryId: "p2", Slots: []SlotsRange{{8192, 16383}}, Nodes: []*NodeState{{Id: "p2", ClusterInfo: map[string]string{}}}},
			},
		}
		// Cannot determine cluster size but assume no quorum
		if state.HasFailoverQuorum() {
			t.Error("expected false when cluster_size unavailable")
		}
	})
}

func TestClusterState_IsNodeFailed(t *testing.T) {
	state := &ClusterState{
		Shards: []*ShardState{
			{
				Nodes: []*NodeState{
					{nodes: ParseClusterNodes("abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5461\ndead1 10.0.0.99:6379@16379 master,fail - 0 0 2 connected 5462-10922\npfail1 10.0.0.98:6379@16379 master,fail? - 0 0 3 connected 10923-16383\n")},
				},
			},
		},
	}

	t.Run("fail", func(t *testing.T) {
		if !state.IsNodeFailed("dead1") {
			t.Error("expected true")
		}
	})

	t.Run("pfail", func(t *testing.T) {
		if !state.IsNodeFailed("pfail1") {
			t.Error("expected true for pfail")
		}
	})

	t.Run("not failed", func(t *testing.T) {
		if state.IsNodeFailed("abc123") {
			t.Error("expected false")
		}
	})

	t.Run("unknown", func(t *testing.T) {
		if state.IsNodeFailed("unknown") {
			t.Error("expected false")
		}
	})
}

func TestClusterState_BestReplicaOf(t *testing.T) {
	state := &ClusterState{
		Shards: []*ShardState{
			{
				PrimaryId: "primary1",
				Nodes: []*NodeState{
					{Id: "primary1", Flags: FlagMaster, nodes: ParseClusterNodes("primary1 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5461\n")},
					{Id: "r1", Flags: FlagSlave, Info: map[string]string{"slave_repl_offset": "100"}, nodes: ParseClusterNodes("r1 10.0.0.2:6379@16379 myself,slave primary1 0 0 1 connected\n")},
					{Id: "r2", Flags: FlagSlave, Info: map[string]string{"slave_repl_offset": "500"}, nodes: ParseClusterNodes("r2 10.0.0.3:6379@16379 myself,slave primary1 0 0 1 connected\n")},
					{Id: "r3", Flags: FlagSlave, Info: map[string]string{"slave_repl_offset": "200"}, nodes: ParseClusterNodes("r3 10.0.0.4:6379@16379 myself,slave primary1 0 0 1 connected\n")},
				},
			},
		},
	}

	t.Run("picks highest offset", func(t *testing.T) {
		best := state.BestReplicaOf("primary1")
		if best == nil || best.Id != "r2" {
			t.Errorf("expected r2 (offset 500), got %v", best)
		}
	})

	t.Run("not found", func(t *testing.T) {
		best := state.BestReplicaOf("unknown")
		if best != nil {
			t.Errorf("expected nil, got %v", best.Id)
		}
	})
}

func TestHighestOffsetReplica(t *testing.T) {
	replica := func(id, offset string) *NodeState {
		info := map[string]string{}
		if offset != "" {
			info["slave_repl_offset"] = offset
		}
		return &NodeState{Id: id, Info: info}
	}

	t.Run("nil for no replicas", func(t *testing.T) {
		if got := HighestOffsetReplica(nil); got != nil {
			t.Errorf("expected nil, got %v", got)
		}
	})

	t.Run("picks the greatest offset", func(t *testing.T) {
		got := HighestOffsetReplica([]*NodeState{replica("a", "100"), replica("b", "300"), replica("c", "200")})
		if got == nil || got.Id != "b" {
			t.Errorf("expected b, got %v", got)
		}
	})

	t.Run("a replica with no offset sorts last", func(t *testing.T) {
		got := HighestOffsetReplica([]*NodeState{replica("a", ""), replica("b", "5")})
		if got == nil || got.Id != "b" {
			t.Errorf("expected b, got %v", got)
		}
	})

	t.Run("ties keep slice order", func(t *testing.T) {
		got := HighestOffsetReplica([]*NodeState{replica("a", "10"), replica("b", "10")})
		if got == nil || got.Id != "a" {
			t.Errorf("expected a, got %v", got)
		}
	})

	t.Run("all without an offset keep slice order", func(t *testing.T) {
		got := HighestOffsetReplica([]*NodeState{replica("a", ""), replica("b", "")})
		if got == nil || got.Id != "a" {
			t.Errorf("expected a, got %v", got)
		}
	})
}

func TestClusterState_FindStaleAddressPeers(t *testing.T) {
	// Node table template: viewer knows itself at its new address and its
	// peers at whatever address the persisted nodes.conf recorded.
	node := func(id, address, clusterNodes string) *NodeState {
		return &NodeState{Id: id, Address: address, nodes: ParseClusterNodes(clusterNodes)}
	}

	t.Run("full restart: all peers stale", func(t *testing.T) {
		// Both members restarted with new IPs; each table still holds the
		// other's old IP, flagged fail?.
		a := node("aaa", "10.0.1.1",
			"aaa 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"bbb 10.0.0.2:6379@16379 master,fail? - 0 0 2 connected 8192-16383\n")
		b := node("bbb", "10.0.1.2",
			"bbb 10.0.1.2:6379@16379 myself,master - 0 0 2 connected 8192-16383\n"+
				"aaa 10.0.0.1:6379@16379 master,fail? - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
			{Id: "s2", PrimaryId: "bbb", Nodes: []*NodeState{b}},
		}}

		stale := state.FindStaleAddressPeers()
		if len(stale) != 2 {
			t.Fatalf("expected 2 stale pairs, got %d", len(stale))
		}
		if stale[0].Viewer.Id != "aaa" || stale[0].Reachable.Id != "bbb" {
			t.Errorf("expected aaa->bbb, got %s->%s", stale[0].Viewer.Id, stale[0].Reachable.Id)
		}
		if stale[1].Viewer.Id != "bbb" || stale[1].Reachable.Id != "aaa" {
			t.Errorf("expected bbb->aaa, got %s->%s", stale[1].Viewer.Id, stale[1].Reachable.Id)
		}
	})

	t.Run("fail flag also detected", func(t *testing.T) {
		a := node("aaa", "10.0.1.1",
			"aaa 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"bbb 10.0.0.2:6379@16379 slave,fail aaa 0 0 2 connected\n")
		b := node("bbb", "10.0.1.2",
			"bbb 10.0.1.2:6379@16379 myself,slave aaa 0 0 2 connected\n"+
				"aaa 10.0.1.1:6379@16379 master - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a, b}},
		}}

		stale := state.FindStaleAddressPeers()
		if len(stale) != 1 || stale[0].Viewer.Id != "aaa" || stale[0].Reachable.Id != "bbb" {
			t.Fatalf("expected exactly aaa->bbb, got %v", stale)
		}
		if !stale[0].Failing {
			t.Error("expected the fail entry to be marked failing")
		}
	})

	t.Run("genuinely dead peer is not a stale pair", func(t *testing.T) {
		// Peer ID matches no reachable node — that's forgetStaleNodes territory.
		a := node("aaa", "10.0.1.1",
			"aaa 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n"+
				"ded 10.0.0.9:6379@16379 master,fail - 0 0 2 connected\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
		}}

		if stale := state.FindStaleAddressPeers(); len(stale) != 0 {
			t.Fatalf("expected no stale pairs, got %d", len(stale))
		}
	})

	t.Run("failing peer at its current address is not stale", func(t *testing.T) {
		// Transient pfail during normal operation: address still correct,
		// nothing to heal.
		a := node("aaa", "10.0.1.1",
			"aaa 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"bbb 10.0.1.2:6379@16379 master,fail? - 0 0 2 connected 8192-16383\n")
		b := node("bbb", "10.0.1.2",
			"bbb 10.0.1.2:6379@16379 myself,master - 0 0 2 connected 8192-16383\n"+
				"aaa 10.0.1.1:6379@16379 master - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
			{Id: "s2", PrimaryId: "bbb", Nodes: []*NodeState{b}},
		}}

		if stale := state.FindStaleAddressPeers(); len(stale) != 0 {
			t.Fatalf("expected no stale pairs, got %d", len(stale))
		}
	})

	t.Run("unflagged entry at an old pod IP is stale", func(t *testing.T) {
		// No fail flag: Valkey ignores a gossiped address for a peer it does
		// not flag. bbb's own myself line shows its pod IP, as with the
		// operator's cluster-announce-ip $(POD_IP).
		a := node("aaa", "10.0.1.1",
			"aaa 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"bbb 10.0.0.2:6379@16379 master - 0 0 2 connected 8192-16383\n")
		b := node("bbb", "10.0.1.2",
			"bbb 10.0.1.2:6379@16379 myself,master - 0 0 2 connected 8192-16383\n"+
				"aaa 10.0.1.1:6379@16379 master - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
			{Id: "s2", PrimaryId: "bbb", Nodes: []*NodeState{b}},
		}}

		stale := state.FindStaleAddressPeers()
		if len(stale) != 1 || stale[0].Viewer.Id != "aaa" || stale[0].Reachable.Id != "bbb" {
			t.Fatalf("expected exactly aaa->bbb, got %v", stale)
		}
		if stale[0].Failing {
			t.Error("expected the unflagged entry not to be marked failing")
		}
	})

	t.Run("unflagged entry at an old IP the member's own line still shows is stale", func(t *testing.T) {
		// In Hostname mode the operator sets no cluster-announce-ip, so a
		// restarted member's own myself line keeps the IP from nodes.conf
		// until a MEET reaches it. bbb now answers at 10.0.1.2, and its own
		// line and aaa's unflagged entry still show 10.0.0.2.
		a := node("aaa", "10.0.1.1",
			"aaa 10.0.1.1:6379@16379,valkey-c-0-0-0.valkey-c.default.svc myself,master - 0 0 1 connected 0-8191\n"+
				"bbb 10.0.0.2:6379@16379,valkey-c-1-0-0.valkey-c.default.svc master - 0 0 2 connected 8192-16383\n")
		b := node("bbb", "10.0.1.2",
			"bbb 10.0.0.2:6379@16379,valkey-c-1-0-0.valkey-c.default.svc myself,master - 0 0 2 connected 8192-16383\n"+
				"aaa 10.0.1.1:6379@16379,valkey-c-0-0-0.valkey-c.default.svc master - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
			{Id: "s2", PrimaryId: "bbb", Nodes: []*NodeState{b}},
		}}

		stale := state.FindStaleAddressPeers()
		if len(stale) != 1 || stale[0].Viewer.Id != "aaa" || stale[0].Reachable.Id != "bbb" {
			t.Fatalf("expected exactly aaa->bbb, got %v", stale)
		}
	})

	t.Run("pending nodes participate as viewers and reachable targets", func(t *testing.T) {
		a := node("aaa", "10.0.1.1",
			"aaa 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n"+
				"ppp 10.0.0.7:6379@16379 master,fail? - 0 0 2 connected\n")
		p := node("ppp", "10.0.1.7",
			"ppp 10.0.1.7:6379@16379 myself,master - 0 0 2 connected\n"+
				"aaa 10.0.0.1:6379@16379 master,fail? - 0 0 1 connected 0-16383\n")
		state := &ClusterState{
			Shards:       []*ShardState{{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}}},
			PendingNodes: []*NodeState{p},
		}

		stale := state.FindStaleAddressPeers()
		if len(stale) != 2 {
			t.Fatalf("expected 2 stale pairs, got %d", len(stale))
		}
	})
}

func TestClusterState_FindNodeById(t *testing.T) {
	state := &ClusterState{
		Shards:       []*ShardState{{Nodes: []*NodeState{{Id: "aaa"}}}},
		PendingNodes: []*NodeState{{Id: "ppp"}},
	}
	if state.FindNodeById("aaa") == nil {
		t.Error("expected shard node found")
	}
	if state.FindNodeById("ppp") == nil {
		t.Error("expected pending node found")
	}
	if state.FindNodeById("zzz") != nil {
		t.Error("expected nil for unknown id")
	}
}

func TestHostFromClusterNodesEndpoint(t *testing.T) {
	cases := []struct{ in, want string }{
		{"10.0.1.2:6379@16379", "10.0.1.2"},
		{"10.0.1.2:6379@16379,node-1.example", "10.0.1.2"},
		{"[fd00::2]:6379@16379", "fd00::2"},
		{"[fd00::2]:6379@16379,node-1.example", "fd00::2"},
		{"[fd00::2]:6379", "fd00::2"},
		{"10.0.1.2:6379", "10.0.1.2"},
		{"garbage", ""},
	}
	for _, c := range cases {
		if got := hostFromClusterNodesEndpoint(c.in); got != c.want {
			t.Errorf("hostFromClusterNodesEndpoint(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestClusterState_FindStaleAddressPeers_IPv6(t *testing.T) {
	node := func(id, address, clusterNodes string) *NodeState {
		return &NodeState{Id: id, Address: address, nodes: ParseClusterNodes(clusterNodes)}
	}

	t.Run("failing IPv6 peer at its current address is not stale", func(t *testing.T) {
		// Bracketed table entry vs bare pod IP must compare equal.
		a := node("aaa", "fd00::1",
			"aaa [fd00::1]:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"bbb [fd00::2]:6379@16379 master,fail? - 0 0 2 connected 8192-16383\n")
		b := node("bbb", "fd00::2",
			"bbb [fd00::2]:6379@16379 myself,master - 0 0 2 connected 8192-16383\n"+
				"aaa [fd00::1]:6379@16379 master - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
			{Id: "s2", PrimaryId: "bbb", Nodes: []*NodeState{b}},
		}}

		if stale := state.FindStaleAddressPeers(); len(stale) != 0 {
			t.Fatalf("expected no stale pairs for current bracketed IPv6 address, got %d", len(stale))
		}
	})

	t.Run("moved IPv6 peer is stale", func(t *testing.T) {
		a := node("aaa", "fd00::11",
			"aaa [fd00::11]:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"bbb [fd00::2]:6379@16379 master,fail? - 0 0 2 connected 8192-16383\n")
		b := node("bbb", "fd00::12",
			"bbb [fd00::12]:6379@16379 myself,master - 0 0 2 connected 8192-16383\n"+
				"aaa [fd00::11]:6379@16379 master - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
			{Id: "s2", PrimaryId: "bbb", Nodes: []*NodeState{b}},
		}}

		stale := state.FindStaleAddressPeers()
		if len(stale) != 1 || stale[0].Viewer.Id != "aaa" || stale[0].Reachable.Id != "bbb" {
			t.Fatalf("expected exactly aaa->bbb, got %v", stale)
		}
	})
}

func TestHostFromClusterNodesEndpoint_UnbracketedIPv6(t *testing.T) {
	// CLUSTER NODES reports IPv6 endpoints without brackets
	// (fd00::2:6379@16379); net.SplitHostPort rejects those, so they take
	// the last-colon fallback path.
	cases := []struct{ in, want string }{
		{"fd00::2:6379@16379", "fd00::2"},
		{"fd00::2:6379@16379,node-1.example", "fd00::2"},
		{"fd00::2:6379", "fd00::2"},
		{"2001:db8::10:6379@16379", "2001:db8::10"},
		{":0@0", ""}, // noaddr placeholder — no host to extract
	}
	for _, c := range cases {
		if got := hostFromClusterNodesEndpoint(c.in); got != c.want {
			t.Errorf("hostFromClusterNodesEndpoint(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestClusterState_FindStaleAddressPeers_UnbracketedIPv6(t *testing.T) {
	node := func(id, address, clusterNodes string) *NodeState {
		return &NodeState{Id: id, Address: address, nodes: ParseClusterNodes(clusterNodes)}
	}

	t.Run("failing unbracketed IPv6 peer at its current address is not stale", func(t *testing.T) {
		a := node("aaa", "fd00::1",
			"aaa fd00::1:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"bbb fd00::2:6379@16379 master,fail? - 0 0 2 connected 8192-16383\n")
		b := node("bbb", "fd00::2",
			"bbb fd00::2:6379@16379 myself,master - 0 0 2 connected 8192-16383\n"+
				"aaa fd00::1:6379@16379 master - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
			{Id: "s2", PrimaryId: "bbb", Nodes: []*NodeState{b}},
		}}

		if stale := state.FindStaleAddressPeers(); len(stale) != 0 {
			t.Fatalf("expected no stale pairs for current unbracketed IPv6 address, got %d", len(stale))
		}
	})

	t.Run("moved unbracketed IPv6 peer is stale", func(t *testing.T) {
		a := node("aaa", "fd00::11",
			"aaa fd00::11:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"bbb fd00::2:6379@16379 master,fail? - 0 0 2 connected 8192-16383\n")
		b := node("bbb", "fd00::12",
			"bbb fd00::12:6379@16379 myself,master - 0 0 2 connected 8192-16383\n"+
				"aaa fd00::11:6379@16379 master - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
			{Id: "s2", PrimaryId: "bbb", Nodes: []*NodeState{b}},
		}}

		stale := state.FindStaleAddressPeers()
		if len(stale) != 1 || stale[0].Viewer.Id != "aaa" || stale[0].Reachable.Id != "bbb" {
			t.Fatalf("expected exactly aaa->bbb, got %v", stale)
		}
	})
}

func TestClusterState_FindStaleAddressPeers_Noaddr(t *testing.T) {
	node := func(id, address, clusterNodes string) *NodeState {
		return &NodeState{Id: id, Address: address, nodes: ParseClusterNodes(clusterNodes)}
	}

	t.Run("noaddr entry with a reachable node is stale despite empty endpoint", func(t *testing.T) {
		// noaddr entries carry the :0@0 placeholder — no address to
		// compare, but a reachable node with that ID always needs a MEET.
		a := node("aaa", "10.0.1.1",
			"aaa 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"bbb :0@0 master,noaddr - 0 0 2 connected 8192-16383\n")
		b := node("bbb", "10.0.1.2",
			"bbb 10.0.1.2:6379@16379 myself,master - 0 0 2 connected 8192-16383\n"+
				"aaa 10.0.1.1:6379@16379 master - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
			{Id: "s2", PrimaryId: "bbb", Nodes: []*NodeState{b}},
		}}

		stale := state.FindStaleAddressPeers()
		if len(stale) != 1 || stale[0].Viewer.Id != "aaa" || stale[0].Reachable.Id != "bbb" {
			t.Fatalf("expected exactly aaa->bbb for noaddr entry, got %v", stale)
		}
		if stale[0].Failing {
			t.Error("expected a noaddr entry without fail not to be marked failing")
		}
	})

	t.Run("noaddr entry with no reachable node is left to forgetStaleNodes", func(t *testing.T) {
		a := node("aaa", "10.0.1.1",
			"aaa 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n"+
				"ded :0@0 master,noaddr - 0 0 2 connected\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s1", PrimaryId: "aaa", Nodes: []*NodeState{a}},
		}}

		if stale := state.FindStaleAddressPeers(); len(stale) != 0 {
			t.Fatalf("expected no stale pairs, got %d", len(stale))
		}
	})
}

func TestNodeState_Myself(t *testing.T) {
	node := &NodeState{
		nodes: ParseClusterNodes("abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n"),
	}
	myself := node.Myself()
	if myself == nil {
		t.Fatal("expected a myself entry")
		return
	}
	if myself.Id != "abc123" {
		t.Errorf("expected abc123, got %q", myself.Id)
	}

	empty := &NodeState{}
	if empty.Myself() != nil {
		t.Error("expected nil for empty CLUSTER NODES output")
	}
}

func TestNodeState_GetSlots(t *testing.T) {
	t.Run("primary returns owned ranges only", func(t *testing.T) {
		node := &NodeState{
			nodes: ParseClusterNodes("abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460 [5461->-def456]\n"),
		}
		if want := []SlotsRange{{0, 5460}}; !reflect.DeepEqual(node.GetSlots(), want) {
			t.Errorf("expected %v, got %v", want, node.GetSlots())
		}
	})

	t.Run("replica returns nil", func(t *testing.T) {
		node := &NodeState{
			nodes: ParseClusterNodes("abc123 10.0.0.1:6379@16379 myself,slave def456 0 0 1 connected\n"),
		}
		if slots := node.GetSlots(); slots != nil {
			t.Errorf("expected nil, got %v", slots)
		}
	})

	t.Run("no myself line returns nil", func(t *testing.T) {
		node := &NodeState{
			nodes: ParseClusterNodes("def456 10.0.0.2:6379@16379 master - 0 0 1 connected 0-16383\n"),
		}
		if slots := node.GetSlots(); slots != nil {
			t.Errorf("expected nil, got %v", slots)
		}
	})
}

// IsNodeFailed reports a failure when any single viewer sees one, even while
// another viewer still considers the same member healthy.
func TestClusterState_IsNodeFailed_ViewersDisagree(t *testing.T) {
	// Viewer aaa still has bbb at its old address and marks it failed; bbb
	// reports itself alive at the new address.
	viewerA := &NodeState{Id: "aaa", Address: "10.0.0.1",
		nodes: ParseClusterNodes("aaa 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
			"bbb 10.0.0.99:6379@16379 master,fail - 0 0 2 disconnected 8192-16383\n")}
	viewerB := &NodeState{Id: "bbb", Address: "10.0.0.2",
		nodes: ParseClusterNodes("bbb 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 8192-16383\n" +
			"aaa 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n")}

	state := &ClusterState{Shards: []*ShardState{{Nodes: []*NodeState{viewerA, viewerB}}}}

	if !state.IsNodeFailed("bbb") {
		t.Error("expected bbb failed: viewer aaa reports it so")
	}
	if state.IsNodeFailed("aaa") {
		t.Error("expected aaa healthy: no viewer reports it failed")
	}
}

func TestNodeState_KnowsNode(t *testing.T) {
	node := &NodeState{}
	node.nodes = ParseClusterNodes("abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460\n" +
		"def456 10.0.0.2:6379@16379 slave abc123 0 0 1 connected\n")

	if !node.KnowsNode("def456") {
		t.Error("expected the peer entry to be known")
	}
	if !node.KnowsNode("abc123") {
		t.Error("expected the myself entry to be known")
	}
	if node.KnowsNode("ghi789") {
		t.Error("expected an unknown id to be reported absent")
	}

	// An ID is only known when it names an entry. Appearing as another entry's
	// primary or as a migration marker peer is not the same thing, which a
	// substring search over the raw output could not distinguish.
	referencing := &NodeState{}
	referencing.nodes = ParseClusterNodes("abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460 [5461->-ghi789]\n" +
		"def456 10.0.0.2:6379@16379 slave ghi789 0 0 1 connected\n")
	if referencing.KnowsNode("ghi789") {
		t.Error("ghi789 has no entry; it is only referenced by others")
	}
}

func TestNodeState_SeesSlotsOwnedBy(t *testing.T) {
	node := &NodeState{}
	node.nodes = ParseClusterNodes("abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n" +
		"def456 10.0.0.2:6379@16379 master - 0 0 2 connected 0-99 200-299\n" +
		"ghi789 10.0.0.3:6379@16379 master - 0 0 0 connected\n")

	cases := []struct {
		name  string
		id    string
		slots []int
		want  bool
	}{
		{"every slot in the peer's ranges", "def456", []int{0, 99, 200, 299}, true},
		{"one slot outside the peer's ranges", "def456", []int{0, 150}, false},
		// Gossip introduced the peer but not yet its slots.
		{"known peer with no slots", "ghi789", []int{0}, false},
		{"unknown peer", "zzz000", []int{0}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := node.SeesSlotsOwnedBy(tc.id, tc.slots); got != tc.want {
				t.Errorf("SeesSlotsOwnedBy(%q, %v) = %v, want %v", tc.id, tc.slots, got, tc.want)
			}
		})
	}
}

func TestNodeState_PingUnansweredFor(t *testing.T) {
	table := "abc123 10.0.0.1:6379@16379 myself,slave def456 0 0 1 connected\n" +
		"def456 10.0.0.2:6379@16379 master,fail - 1760000000999 1759999990000 1 disconnected 0-16383\n" +
		"ghi789 10.0.0.3:6379@16379 master - 0 1760000089000 2 connected\n" +
		"jkl012 10.0.0.4:6379@16379 master,fail - garbage 0 3 disconnected\n"
	const now = "1760000090500000"
	cases := []struct {
		name, id, serverTime string
		want                 time.Duration
		wantOK               bool
	}{
		{"a pending ping, in whole seconds of this node's clock", "def456", now, 90 * time.Second, true},
		{"no pending ping", "ghi789", now, 0, false},
		{"an unreadable ping-sent time", "jkl012", now, 0, false},
		{"no entry for the ID", "zzz000", now, 0, false},
		{"no server time", "def456", "", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := &NodeState{Info: map[string]string{}}
			if tc.serverTime != "" {
				node.Info["server_time_usec"] = tc.serverTime
			}
			node.nodes = ParseClusterNodes(table)
			if got, ok := node.PingUnansweredFor(tc.id); got != tc.want || ok != tc.wantOK {
				t.Errorf("PingUnansweredFor(%q) = %v, %v, want %v, %v", tc.id, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestNodeState_GetFailingNodes(t *testing.T) {
	// fail and noaddr are reported; fail? is not, because the caller forgets
	// these nodes and a pfail entry may still recover.
	node := &NodeState{
		nodes: ParseClusterNodes("abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460\n" +
			"dead1 10.0.0.99:6379@16379 master,fail - 0 0 2 disconnected 5461-10922\n" +
			"pfail1 10.0.0.98:6379@16379 master,fail? - 0 0 3 connected 10923-16383\n" +
			"gone1 :0@0 master,noaddr - 0 0 4 disconnected\n"),
	}

	failing := node.GetFailingNodes()
	if len(failing) != 2 {
		t.Fatalf("expected 2 failing nodes, got %d: %v", len(failing), failing)
	}
	if failing[0].Id != "dead1" || failing[0].Host != "10.0.0.99" {
		t.Errorf("unexpected first entry %+v", failing[0])
	}
	// A noaddr entry is still reported so the caller can act on the ID.
	if failing[1].Id != "gone1" || failing[1].Host != "" {
		t.Errorf("unexpected second entry %+v", failing[1])
	}
}

// Valkey writes the endpoint as "%s:%i@%i" with a bare IP, so an IPv6 address is
// unbracketed and its own colons run into the port. The extracted address must
// still compare equal to the bare pod IP Kubernetes reports.
func TestNodeState_GetFailingNodes_IPv6(t *testing.T) {
	node := &NodeState{
		nodes: ParseClusterNodes("aaa fd00::1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
			"bbb fd00::2:6379@16379 master,fail - 0 0 2 disconnected 8192-16383\n"),
	}

	failing := node.GetFailingNodes()
	if len(failing) != 1 {
		t.Fatalf("expected 1 failing node, got %d", len(failing))
	}
	if failing[0].Host != "fd00::2" {
		t.Errorf("expected fd00::2, got %q", failing[0].Host)
	}
}

func TestClusterState_IsNodeFailedByMajority(t *testing.T) {
	// Four nodes. Views of "target" are injected per viewer.
	// Viewers a, b and c are voting primaries (own slots) unless built as
	// replicas below. Each viewer's table carries its own myself line plus
	// its view of "target", and each reports cluster_size 3: three primaries
	// own slots, so the quorum is two reports.
	size := func(n string) map[string]string { return map[string]string{"cluster_size": n} }
	primary := func(id, view string) *NodeState {
		return &NodeState{Id: id, Flags: FlagMyself | FlagMaster, ClusterInfo: size("3"),
			nodes: ParseClusterNodes(id + " 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-100\n" + view)}
	}
	replica := func(id, view string) *NodeState {
		return &NodeState{Id: id, Flags: FlagMyself | FlagSlave, ClusterInfo: size("3"),
			nodes: ParseClusterNodes(id + " 10.0.0.1:6379@16379 myself,slave p1 0 0 1 connected\n" + view)}
	}
	target := &NodeState{Id: "target", Flags: FlagMyself | FlagSlave,
		nodes: ParseClusterNodes("target 10.0.0.9:6379@16379 myself,slave p1 0 0 1 connected\n")}
	build := func(a, b, c string) *ClusterState {
		return &ClusterState{Shards: []*ShardState{{Nodes: []*NodeState{
			target, primary("a", a), primary("b", b), primary("c", c),
		}}}}
	}
	healthy := "target 10.0.0.9:6379@16379 slave p1 0 0 1 connected\n"
	failing := "target 10.0.0.9:6379@16379 slave,fail? p1 0 0 1 connected\n"
	confirmed := "target 10.0.0.9:6379@16379 slave,fail p1 0 0 1 connected\n"

	t.Run("replica suspicion does not count, however many replicas", func(t *testing.T) {
		// Two replicas and one primary know the target; only the replicas
		// suspect it. Valkey would never promote that to fail, so neither
		// does the operator.
		st := &ClusterState{Shards: []*ShardState{{Nodes: []*NodeState{
			target, replica("r1", failing), replica("r2", failing), primary("a", healthy),
		}}}}
		if st.IsNodeFailedByMajority("target") {
			t.Error("expected false when only replicas suspect the node")
		}
	})

	t.Run("a confirmed fail from one viewer is authoritative", func(t *testing.T) {
		// Valkey sets fail only after a majority of primaries agreed and
		// broadcasts it, so a single table carrying it is not one opinion.
		if !build(confirmed, healthy, healthy).IsNodeFailedByMajority("target") {
			t.Error("expected true for a confirmed fail")
		}
	})
	t.Run("a primary that has not learned the node is still a voter", func(t *testing.T) {
		// Only a knows the target and suspects it; b and c own slots but
		// have no entry yet. The quorum is still 2 of 3, so one report is
		// not enough. Counting only the primaries that know the node would
		// have made this a one-of-one majority.
		if build(failing, "", "").IsNodeFailedByMajority("target") {
			t.Error("expected false: one report out of three voting primaries")
		}
	})
	t.Run("primaries the scrape did not reach still count", func(t *testing.T) {
		// cluster_size says five primaries own slots. The scrape reached
		// three, and two of those suspect the target. Valkey needs three
		// reports out of five, so two is not a majority, even though it
		// would be a majority of the primaries the operator can see.
		st := build(failing, failing, healthy)
		for _, n := range st.Shards[0].Nodes {
			if n.Id != "target" {
				n.ClusterInfo = size("5")
			}
		}
		if st.IsNodeFailedByMajority("target") {
			t.Error("expected false: two reports out of five voting primaries")
		}
	})
	t.Run("one of three viewers is not a majority", func(t *testing.T) {
		if build(failing, healthy, healthy).IsNodeFailedByMajority("target") {
			t.Error("expected false for a single report")
		}
	})
	t.Run("two of three viewers is", func(t *testing.T) {
		if !build(failing, failing, healthy).IsNodeFailedByMajority("target") {
			t.Error("expected true for a majority")
		}
	})
	t.Run("own entry is not a viewer", func(t *testing.T) {
		// Nobody else knows the target: no viewers, so not failed.
		if build("", "", "").IsNodeFailedByMajority("target") {
			t.Error("expected false with no viewers")
		}
	})
	t.Run("a flag on a node's own line does not count", func(t *testing.T) {
		self := &NodeState{Id: "target", Flags: FlagMyself | FlagSlave,
			nodes: ParseClusterNodes("target 10.0.0.9:6379@16379 myself,slave,fail p1 0 0 1 connected\n")}
		st := &ClusterState{Shards: []*ShardState{{Nodes: []*NodeState{
			self, primary("a", healthy), primary("b", healthy), primary("c", healthy),
		}}}}
		if st.IsNodeFailedByMajority("target") {
			t.Error("expected false: a node is not a viewer of itself")
		}
	})
	t.Run("any single report still satisfies IsNodeFailed", func(t *testing.T) {
		if !build(failing, healthy, healthy).IsNodeFailed("target") {
			t.Error("expected the any-viewer rule to report true")
		}
	})
	t.Run("a confirmed fail from a replica's table is authoritative", func(t *testing.T) {
		st := &ClusterState{Shards: []*ShardState{{Nodes: []*NodeState{
			target, replica("r", confirmed), primary("a", healthy), primary("b", healthy),
		}}}}
		if !st.IsNodeFailedByMajority("target") {
			t.Error("expected true: fail counts from any viewer")
		}
	})
	t.Run("a pending node is not a viewer", func(t *testing.T) {
		st := build(healthy, healthy, healthy)
		st.PendingNodes = []*NodeState{replica("pending", confirmed)}
		if st.IsNodeFailedByMajority("target") {
			t.Error("expected false: only shard members' tables count")
		}
	})
	t.Run("a primary that owns no slots does not vote", func(t *testing.T) {
		drained := func(id string) *NodeState {
			return &NodeState{Id: id, Flags: FlagMyself | FlagMaster, ClusterInfo: size("3"),
				nodes: ParseClusterNodes(id + " 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n" + failing)}
		}
		st := &ClusterState{Shards: []*ShardState{{Nodes: []*NodeState{
			target, primary("a", failing), drained("d1"), drained("d2"),
		}}}}
		if st.IsNodeFailedByMajority("target") {
			t.Error("expected false: one voting report out of three")
		}
	})
	t.Run("without cluster_size fail? never reaches a quorum", func(t *testing.T) {
		withoutSize := func(st *ClusterState) *ClusterState {
			for _, n := range st.Shards[0].Nodes {
				n.ClusterInfo = nil
			}
			return st
		}
		if withoutSize(build(failing, failing, failing)).IsNodeFailedByMajority("target") {
			t.Error("expected false with no cluster_size")
		}
		if !withoutSize(build(confirmed, healthy, healthy)).IsNodeFailedByMajority("target") {
			t.Error("expected true: a confirmed fail needs no cluster_size")
		}
	})
	t.Run("the largest cluster_size any member reports sets the quorum", func(t *testing.T) {
		// a and b say three primaries own slots, c says five. Two reports
		// are a majority of three but not of five.
		st := build(failing, failing, healthy)
		st.Shards[0].Nodes[3].ClusterInfo = size("5")
		if st.IsNodeFailedByMajority("target") {
			t.Error("expected false: two reports out of five")
		}
	})
	t.Run("one state answers each node ID on its own evidence", func(t *testing.T) {
		view := func(x, y, z string) string {
			return "x 10.0.0.2:6379@16379 slave" + x + " p1 0 0 1 connected\n" +
				"y 10.0.0.3:6379@16379 slave" + y + " p1 0 0 1 connected\n" +
				"z 10.0.0.4:6379@16379 slave" + z + " p1 0 0 1 connected\n"
		}
		// x: one confirmed fail. y: fail? from two of three voters. z: fail?
		// from one.
		st := build(view(",fail", ",fail?", ",fail?"), view("", ",fail?", ""), view("", "", ""))
		for id, want := range map[string]bool{"x": true, "y": true, "z": false, "unknown": false, "a": false} {
			if got := st.IsNodeFailedByMajority(id); got != want {
				t.Errorf("IsNodeFailedByMajority(%q) = %v, want %v", id, got, want)
			}
		}
	})
}

// A node cut off from the cluster bus marks every peer fail? in its own
// table. That one opinion must not empty the failover target list.
func TestShardState_GetSyncedReplicas_PartitionedPeerDoesNotExcludeEveryone(t *testing.T) {
	primary := &NodeState{Id: "p", Flags: FlagMyself | FlagMaster, Info: map[string]string{"role": "master"},
		ClusterInfo: map[string]string{"cluster_size": "1"}}
	r1 := &NodeState{Id: "r1", Flags: FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
	r2 := &NodeState{Id: "r2", Flags: FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
	primary.nodes = ParseClusterNodes("p 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\nr1 10.0.0.2:6379@16379 slave p 0 0 1 connected\nr2 10.0.0.3:6379@16379 slave p 0 0 1 connected\n")
	r1.nodes = ParseClusterNodes("p 10.0.0.1:6379@16379 master - 0 0 1 connected 0-16383\nr1 10.0.0.2:6379@16379 myself,slave p 0 0 1 connected\nr2 10.0.0.3:6379@16379 slave p 0 0 1 connected\n")
	// r2 is cut off and sees everyone as fail?.
	r2.nodes = ParseClusterNodes("p 10.0.0.1:6379@16379 master,fail? - 0 0 1 connected 0-16383\nr1 10.0.0.2:6379@16379 slave,fail? p 0 0 1 connected\nr2 10.0.0.3:6379@16379 myself,slave p 0 0 1 connected\n")

	shard := &ShardState{Id: "s", PrimaryId: "p", Nodes: []*NodeState{primary, r1, r2}}
	state := &ClusterState{Shards: []*ShardState{shard}}
	got := shard.GetSyncedReplicas(state)
	if len(got) != 2 {
		t.Fatalf("expected both replicas to stay synced, got %d", len(got))
	}
	seen := map[string]bool{}
	for _, n := range got {
		seen[n.Id] = true
	}
	if !seen["r1"] || !seen["r2"] {
		t.Errorf("expected r1 and r2, got %v", seen)
	}
}

// recordingDial returns a dial that fails every address and records it, in
// whatever order the scrape's goroutines reach it.
func recordingDial() (DialFunc, func() []string) {
	var mu sync.Mutex
	var dialled []string
	dial := func(_ context.Context, address string) (vclient.Client, error) {
		mu.Lock()
		defer mu.Unlock()
		dialled = append(dialled, address)
		return nil, errors.New("connection refused")
	}
	return dial, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Sorted(slices.Values(dialled))
	}
}

func TestGetClusterStateSkipsNodesThatFailToDial(t *testing.T) {
	dial, dialled := recordingDial()

	state := GetClusterState(context.Background(), []string{"10.0.0.1", "10.0.0.2"}, 6379, dial)

	if want := []string{"10.0.0.1:6379", "10.0.0.2:6379"}; !reflect.DeepEqual(dialled(), want) {
		t.Fatalf("dialled %v, want %v", dialled(), want)
	}
	if len(state.Shards) != 0 || len(state.PendingNodes) != 0 {
		t.Fatalf("expected an empty state, got %d shards and %d pending nodes", len(state.Shards), len(state.PendingNodes))
	}
	want := []IncompleteScrape{{Address: "10.0.0.1", Failed: "connection"}, {Address: "10.0.0.2", Failed: "connection"}}
	if got := state.IncompleteScrapes(); !reflect.DeepEqual(got, want) {
		t.Fatalf("incomplete scrapes = %+v, want %+v", got, want)
	}
}

func TestGetClusterStateBracketsIPv6Addresses(t *testing.T) {
	dial, dialled := recordingDial()

	GetClusterState(context.Background(), []string{"fd00::1", "10.0.0.2"}, 6379, dial)

	if want := []string{"10.0.0.2:6379", "[fd00::1]:6379"}; !reflect.DeepEqual(dialled(), want) {
		t.Fatalf("dialled %v, want %v", dialled(), want)
	}
}

// Dead addresses each cost a full dial timeout. Dialled one at a time, k of
// them cost k timeouts; dialled together, up to scrapeConcurrency share one.
func TestGetClusterStateDialsConcurrentlyUpToTheCap(t *testing.T) {
	addresses := make([]string, 40)
	for i := range addresses {
		addresses[i] = fmt.Sprintf("10.0.0.%d", i+1)
	}
	var mu sync.Mutex
	active, peak, dialled := 0, 0, 0
	full := make(chan struct{})
	var fullOnce sync.Once
	release := make(chan struct{})
	var dial DialFunc = func(_ context.Context, _ string) (vclient.Client, error) {
		mu.Lock()
		active++
		dialled++
		peak = max(peak, active)
		// Queued dials can refill the slots after release; signal only the first.
		if active == scrapeConcurrency {
			fullOnce.Do(func() { close(full) })
		}
		mu.Unlock()
		<-release
		mu.Lock()
		active--
		mu.Unlock()
		return nil, errors.New("dial timeout")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		GetClusterState(context.Background(), addresses, 6379, dial)
	}()

	select {
	case <-full:
	case <-time.After(2 * time.Second):
		close(release)
		<-done
		t.Fatalf("only %d dials in flight at once, want %d", peak, scrapeConcurrency)
	}
	// Give a dial past the cap time to enter before releasing them all.
	time.Sleep(50 * time.Millisecond)
	close(release)
	<-done

	if dialled != len(addresses) {
		t.Errorf("dialled %d addresses, want %d", dialled, len(addresses))
	}
	if peak != scrapeConcurrency {
		t.Errorf("%d dials in flight at once, want at most %d", peak, scrapeConcurrency)
	}
}

// A panic while scraping one node reaches the caller, as it did when dials ran
// on the caller's goroutine: controller-runtime recovers it there, where a
// panic on another goroutine would end the process.
func TestGetClusterStatePassesAPanicToTheCaller(t *testing.T) {
	dial := func(_ context.Context, address string) (vclient.Client, error) {
		if address == "10.0.0.2:6379" {
			panic("bad reply")
		}
		return nil, errors.New("connection refused")
	}

	defer func() {
		if r := recover(); r != "bad reply" {
			t.Errorf("recovered %v, want the scrape's panic", r)
		}
	}()
	GetClusterState(context.Background(), []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}, 6379, dial)
	t.Error("GetClusterState returned, want a panic")
}

// scrapedNode returns a client that answers the scrape as the node with the
// given id, shard id and CLUSTER NODES "myself" line.
func scrapedNode(ctrl *gomock.Controller, id, shardID, myself string) vclient.Client {
	client := vmock.NewClient(ctrl)
	client.EXPECT().
		DoMulti(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]vclient.ValkeyResult{
			vmock.Result(vmock.ValkeyString(id)),
			vmock.Result(vmock.ValkeyString(shardID)),
			vmock.Result(vmock.ValkeyString("")),
			// An empty CLUSTER INFO drops the node from the scrape.
			vmock.Result(vmock.ValkeyString("cluster_state:ok\r\n")),
			vmock.Result(vmock.ValkeyString(myself + "\n")),
		})
	return client
}

// The state is built in address order, whatever order the nodes answer in:
// findMeetTarget and HighestOffsetReplica depend on it.
func TestGetClusterStateKeepsInputOrder(t *testing.T) {
	ctrl := gomock.NewController(t)
	addresses := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"}
	clients := map[string]vclient.Client{
		"10.0.0.1:6379": scrapedNode(ctrl, "r1", "s1", "r1 10.0.0.1:6379@16379 myself,slave p1 0 0 1 connected"),
		"10.0.0.2:6379": scrapedNode(ctrl, "p2", "s2", "p2 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 0-8191"),
		"10.0.0.3:6379": scrapedNode(ctrl, "p3", "s3", "p3 10.0.0.3:6379@16379 myself,master - 0 0 3 connected"),
		"10.0.0.4:6379": scrapedNode(ctrl, "p1", "s1", "p1 10.0.0.4:6379@16379 myself,master - 0 0 1 connected 8192-16383"),
	}
	// Each dial returns only after the next address's dial has, so answers
	// arrive in reverse order. The fallback keeps a serial scrape from hanging.
	done := make([]chan struct{}, len(addresses))
	for i := range done {
		done[i] = make(chan struct{})
	}
	dial := func(_ context.Context, address string) (vclient.Client, error) {
		i := slices.Index(addresses, strings.TrimSuffix(address, ":6379"))
		if i+1 < len(done) {
			select {
			case <-done[i+1]:
			case <-time.After(100 * time.Millisecond):
			}
		}
		close(done[i])
		return clients[address], nil
	}

	state := GetClusterState(context.Background(), addresses, 6379, dial)

	addressesOf := func(nodes []*NodeState) []string {
		out := make([]string, 0, len(nodes))
		for _, n := range nodes {
			out = append(out, n.Address)
		}
		return out
	}
	if len(state.Shards) != 2 || state.Shards[0].Id != "s1" || state.Shards[1].Id != "s2" {
		t.Fatalf("shards out of input order: %v", state.Shards)
	}
	if got, want := addressesOf(state.Shards[0].Nodes), []string{"10.0.0.1", "10.0.0.4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("shard s1 nodes %v, want %v", got, want)
	}
	if got, want := addressesOf(state.PendingNodes), []string{"10.0.0.3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("pending nodes %v, want %v", got, want)
	}

	empty := GetClusterState(context.Background(), nil, 6379, dial)
	if len(empty.Shards) != 0 || len(empty.PendingNodes) != 0 {
		t.Errorf("expected an empty state for no addresses, got %d shards and %d pending nodes", len(empty.Shards), len(empty.PendingNodes))
	}
}

// A stale ValkeyNode status.podIP can match a sibling pod's IP, placing that
// address in the scrape input twice. GetClusterState must dial each address
// once so the node is not duplicated in its shard or double-counted in failure
// votes (issue #763).
func TestGetClusterStateDeduplicatesAddresses(t *testing.T) {
	const (
		addrA = "10.0.0.1"
		addrB = "10.0.0.2"
		addrC = "10.0.0.3"
		addrT = "10.0.0.4"
		addrD = "10.0.0.9"
	)

	makeTable := func(selfID string, tFailing bool) string {
		tFlags := "slave"
		if tFailing {
			tFlags = "slave,fail?"
		}
		lines := []struct {
			id, addr, flags, primary, slots string
		}{
			{"a", addrA, "master", "-", "0-5460"},
			{"b", addrB, "master", "-", "5461-10922"},
			{"c", addrC, "master", "-", "10923-16383"},
			{"t", addrT, tFlags, "a", ""},
		}
		var b strings.Builder
		for _, l := range lines {
			flags := l.flags
			if l.id == selfID {
				flags = "myself," + strings.TrimSuffix(flags, ",fail?")
			}
			fmt.Fprintf(&b, "%s %s:6379@16379 %s %s 0 0 1 connected", l.id, l.addr, flags, l.primary)
			if l.slots != "" {
				b.WriteByte(' ')
				b.WriteString(l.slots)
			}
			b.WriteByte('\n')
		}
		return b.String()
	}

	clusterInfo := "cluster_state:ok\r\ncluster_size:3\r\ncluster_known_nodes:4\r\n"
	replicaInfo := "role:slave\r\nmaster_link_status:up\r\nloading:0\r\nmaster_sync_in_progress:0\r\n"
	primaryInfo := "role:master\r\nloading:0\r\nmaster_sync_in_progress:0\r\n"

	scrapeWith := func(addresses []string) (*ClusterState, map[string]int) {
		ctrl := gomock.NewController(t)
		newClient := func(id, shardID, info, table string) vclient.Client {
			c := vmock.NewClient(ctrl)
			c.EXPECT().
				DoMulti(gomock.Any(),
					vmock.Match("CLUSTER", "MYID"), vmock.Match("CLUSTER", "MYSHARDID"),
					vmock.Match("INFO", "server", "persistence", "replication"), vmock.Match("CLUSTER", "INFO"),
					vmock.Match("CLUSTER", "NODES")).
				Return([]vclient.ValkeyResult{
					vmock.Result(vmock.ValkeyString(id)),
					vmock.Result(vmock.ValkeyString(shardID)),
					vmock.Result(vmock.ValkeyString(info)),
					vmock.Result(vmock.ValkeyString(clusterInfo)),
					vmock.Result(vmock.ValkeyString(table)),
				}).Times(1)
			return c
		}
		clients := map[string]vclient.Client{
			addrA + ":6379": newClient("a", "sa", primaryInfo, makeTable("a", true)),
			addrB + ":6379": newClient("b", "sb", primaryInfo, makeTable("b", false)),
			addrC + ":6379": newClient("c", "sc", primaryInfo, makeTable("c", false)),
			addrT + ":6379": newClient("t", "sa", replicaInfo, makeTable("t", false)),
		}
		var mu sync.Mutex
		dials := make(map[string]int)
		dial := func(_ context.Context, addr string) (vclient.Client, error) {
			mu.Lock()
			dials[addr]++
			mu.Unlock()
			c, ok := clients[addr]
			if !ok {
				return nil, errors.New("connection refused")
			}
			return c, nil
		}
		return GetClusterState(context.Background(), addresses, 6379, dial), dials
	}

	once, dialsOnce := scrapeWith([]string{addrA, addrB, addrC, addrT, addrD})
	dup, dialsDup := scrapeWith([]string{addrA, addrB, addrA, addrC, addrT, addrD, addrT, addrD})

	if !reflect.DeepEqual(dialsOnce, dialsDup) {
		t.Fatalf("dial counts differ with duplicate addresses: once=%v dup=%v", dialsOnce, dialsDup)
	}
	for _, addr := range []string{addrA, addrB, addrC, addrT, addrD} {
		if dialsDup[addr+":6379"] != 1 {
			t.Errorf("address %s dialled %d times, want 1", addr, dialsDup[addr+":6379"])
		}
	}

	// Shard order and member order must preserve first-seen order without duplicates.
	if len(dup.Shards) != 3 || dup.Shards[0].Id != "sa" || dup.Shards[1].Id != "sb" || dup.Shards[2].Id != "sc" {
		t.Fatalf("unexpected shards: %+v", dup.Shards)
	}
	if len(dup.Shards[0].Nodes) != 2 {
		t.Fatalf("shard sa has %d nodes, want 2 (no duplicate primary)", len(dup.Shards[0].Nodes))
	}
	// Only primary a reports t as fail? (1 of 2 needed for majority of 3).
	if once.IsNodeFailedByMajority("t") {
		t.Fatalf("baseline scrape should not report t failed by majority")
	}
	if dup.IsNodeFailedByMajority("t") {
		t.Fatalf("duplicated address caused a's fail? report on t to be double-counted")
	}
	if got := len(dup.Shards[0].GetSyncedReplicas(dup)); got != 1 {
		t.Fatalf("shard sa GetSyncedReplicas = %d, want 1", got)
	}
	// Duplicate unreachable address must appear once in IncompleteScrapes.
	if got := dup.IncompleteScrapes(); len(got) != 1 || got[0].Address != addrD {
		t.Fatalf("IncompleteScrapes = %+v, want single entry for %s", got, addrD)
	}
}

// A pooled client can be stale: Get returns it without redialling, and the
// server has gone away since it was last used. getNodeState must not turn
// that into a ghost node with empty Id/Flags/ShardId.
func TestGetClusterStateSkipsAStaleClientThatFailsTheRoundTrip(t *testing.T) {
	ctrl := gomock.NewController(t)
	stale := vmock.NewClient(ctrl)
	stale.EXPECT().
		DoMulti(gomock.Any(),
			vmock.Match("CLUSTER", "MYID"), vmock.Match("CLUSTER", "MYSHARDID"),
			vmock.Match("INFO", "server", "persistence", "replication"), vmock.Match("CLUSTER", "INFO"),
			vmock.Match("CLUSTER", "NODES")).
		Return([]vclient.ValkeyResult{vmock.ErrorResult(errors.New("io: read/write on closed pipe"))})

	dial := func(_ context.Context, _ string) (vclient.Client, error) {
		return stale, nil
	}

	state := GetClusterState(context.Background(), []string{"10.0.0.1"}, 6379, dial)

	if len(state.Shards) != 0 || len(state.PendingNodes) != 0 {
		t.Fatalf("expected an empty state, got %d shards and %d pending nodes", len(state.Shards), len(state.PendingNodes))
	}
}

func TestGetClusterStateKeepsServerPersistenceAndReplicationInfo(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := vmock.NewClient(ctrl)
	// A Valkey 9 replica reply, trimmed. Valkey orders the sections itself.
	info := "# Server\r\nuptime_in_seconds:12\r\n\r\n" +
		"# Persistence\r\nloading:1\r\nasync_loading:0\r\n\r\n" +
		"# Replication\r\nrole:slave\r\nmaster_link_status:down\r\nmaster_sync_in_progress:0\r\nslave_repl_offset:3108\r\n"
	client.EXPECT().
		DoMulti(gomock.Any(),
			vmock.Match("CLUSTER", "MYID"), vmock.Match("CLUSTER", "MYSHARDID"),
			vmock.Match("INFO", "server", "persistence", "replication"), vmock.Match("CLUSTER", "INFO"),
			vmock.Match("CLUSTER", "NODES")).
		Return([]vclient.ValkeyResult{
			vmock.Result(vmock.ValkeyString("r1")),
			vmock.Result(vmock.ValkeyString("s1")),
			vmock.Result(vmock.ValkeyBlobString(info)),
			vmock.Result(vmock.ValkeyString("cluster_state:ok\r\n")),
			vmock.Result(vmock.ValkeyString("r1 10.0.0.1:6379@16379 myself,slave p1 0 0 1 connected\n")),
		})
	dial := func(_ context.Context, _ string) (vclient.Client, error) {
		return client, nil
	}

	state := GetClusterState(context.Background(), []string{"10.0.0.1"}, 6379, dial)

	if len(state.Shards) != 1 || len(state.Shards[0].Nodes) != 1 {
		t.Fatalf("expected one shard with one node, got %+v", state.Shards)
	}
	got := state.Shards[0].Nodes[0].Info
	want := map[string]string{
		"uptime_in_seconds":       "12",
		"loading":                 "1",
		"master_link_status":      "down",
		"master_sync_in_progress": "0",
		"slave_repl_offset":       "3108",
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("Info[%q] = %q, want %q", key, got[key], value)
		}
	}
}

func blobResult(s string) vclient.ValkeyResult {
	return vmock.Result(vmock.ValkeyBlobString(s))
}

func valkeyErrorResult(s string) vclient.ValkeyResult {
	return vmock.Result(vmock.ValkeyError(s))
}

// primaryNodesLine is a CLUSTER NODES myself line for node id "abc".
const primaryNodesLine = "abc 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n"

// healthyScrape is the five replies getNodeState asks for, in order:
// CLUSTER MYID, CLUSTER MYSHARDID, INFO, CLUSTER INFO, CLUSTER NODES.
func healthyScrape() []vclient.ValkeyResult {
	return []vclient.ValkeyResult{
		blobResult("abc"),
		blobResult("shard-1"),
		blobResult("role:master\r\n"),
		blobResult("cluster_known_nodes:2\r\ncluster_current_epoch:3\r\n"),
		blobResult(primaryNodesLine),
	}
}

func dialScrapeByAddress(t *testing.T, byAddr map[string][]vclient.ValkeyResult) DialFunc {
	t.Helper()
	ctrl := gomock.NewController(t)
	return func(_ context.Context, address string) (vclient.Client, error) {
		results, ok := byAddr[address]
		if !ok {
			return nil, fmt.Errorf("unexpected dial %s", address)
		}
		c := vmock.NewClient(ctrl)
		c.EXPECT().
			DoMulti(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(results)
		return c, nil
	}
}

// A primary dropped from the scrape at one of its pod addresses can still be
// serving the ranges a scraped node's table gives it, so they are not
// assignable. GetUnassignedSlots still counts them.
func TestAssignableSlotsLeavesOutAnUnscrapedPrimarysRanges(t *testing.T) {
	viewer := func(ghiHost string) []vclient.ValkeyResult {
		r := healthyScrape()
		r[4] = blobResult("abc 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 4096-16383\n" +
			"ghi " + ghiHost + ":6379@16379 master - 0 0 2 connected 0-4095\n")
		return r
	}
	dropped := healthyScrape()
	dropped[0] = blobResult("ghi")
	dropped[3] = valkeyErrorResult("NOPERM this user has no permissions to run the 'cluster|info' command")
	replacement := healthyScrape()
	replacement[0] = blobResult("new")
	replacement[1] = blobResult("shard-9")
	replacement[4] = blobResult("new 10.0.0.3:6379@16379 myself,master - 0 0 3 connected\n")

	for _, tc := range []struct {
		name       string
		addresses  []string
		byAddr     map[string][]vclient.ValkeyResult
		assignable []SlotsRange
	}{
		{"held while the dropped primary's address is a pod", []string{"10.0.0.1", "10.0.0.3"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewer("10.0.0.3"), "10.0.0.3:6379": dropped}, nil},
		{"assignable once that address is no longer a pod", []string{"10.0.0.1"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewer("10.0.0.9")}, []SlotsRange{{0, 4095}}},
		{"assignable once that address answered as another id", []string{"10.0.0.1", "10.0.0.3"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewer("10.0.0.3"), "10.0.0.3:6379": replacement}, []SlotsRange{{0, 4095}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := GetClusterState(context.Background(), tc.addresses, 6379, dialScrapeByAddress(t, tc.byAddr))
			if got, want := state.GetUnassignedSlots(), []SlotsRange{{0, 4095}}; !reflect.DeepEqual(got, want) {
				t.Fatalf("unassigned slots = %v, want %v", got, want)
			}
			if got := state.AssignableSlots(); !reflect.DeepEqual(got, tc.assignable) {
				t.Fatalf("assignable slots = %v, want %v", got, tc.assignable)
			}
		})
	}
}

// A scraped replica that still follows a primary this pass did not reach holds
// that primary's keys and can still be promoted with its slots, so the ranges
// are not assignable whatever happened to the primary's address. A replica of
// another primary does not hold them.
func TestAssignableSlotsHoldsTheRangesOfAPrimaryAReplicaFollows(t *testing.T) {
	viewer := func(ghiHost string) []vclient.ValkeyResult {
		r := healthyScrape()
		r[4] = blobResult("abc 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 4096-16383\n" +
			"ghi " + ghiHost + ":6379@16379 master - 0 0 2 connected 0-4095\n" +
			"def 10.0.0.2:6379@16379 slave ghi 0 0 2 connected\n")
		return r
	}
	replicaOf := func(primary, ghiHost string) []vclient.ValkeyResult {
		return []vclient.ValkeyResult{
			blobResult("def"),
			blobResult("shard-2"),
			blobResult("role:slave\r\nmaster_link_status:down\r\n"),
			blobResult("cluster_known_nodes:3\r\ncluster_current_epoch:3\r\n"),
			blobResult("def 10.0.0.2:6379@16379 myself,slave " + primary + " 0 0 2 connected\n" +
				"ghi " + ghiHost + ":6379@16379 master - 0 0 2 connected 0-4095\n" +
				"abc 10.0.0.1:6379@16379 master - 0 0 1 connected 4096-16383\n"),
		}
	}
	replacement := healthyScrape()
	replacement[0] = blobResult("new")
	replacement[1] = blobResult("shard-9")
	replacement[4] = blobResult("new 10.0.0.3:6379@16379 myself,master - 0 0 3 connected\n")
	// The follower's own scrape fails, so only the viewer's table lists it.
	followerUnscraped := replicaOf("ghi", "10.0.0.3")
	followerUnscraped[3] = valkeyErrorResult("NOPERM this user has no permissions to run the 'cluster|info' command")
	// A node that answers at the follower's address under another id.
	followerReplaced := healthyScrape()
	followerReplaced[0] = blobResult("xyz")
	followerReplaced[1] = blobResult("shard-8")
	followerReplaced[4] = blobResult("xyz 10.0.0.2:6379@16379 myself,master - 0 0 4 connected\n")
	// A node that joined after ghi went away lists it, and its follower,
	// without ghi's slots: only ghi's own shard learned them.
	newcomer := func() []vclient.ValkeyResult {
		r := healthyScrape()
		r[4] = blobResult("abc 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 4096-16383\n" +
			"ghi 10.0.0.3:6379@16379 master - 0 0 2 connected\n" +
			"def 10.0.0.2:6379@16379 slave ghi 0 0 2 connected\n")
		return r
	}

	for _, tc := range []struct {
		name       string
		addresses  []string
		byAddr     map[string][]vclient.ValkeyResult
		assignable []SlotsRange
	}{
		{"held while the follower's own scrape fails", []string{"10.0.0.1", "10.0.0.2"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": viewer("10.0.0.3"),
				"10.0.0.2:6379": followerUnscraped,
			}, nil},
		{"held when no scraped table knows the slots of the primary an unscraped follower follows", []string{"10.0.0.1", "10.0.0.2"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": newcomer(),
				"10.0.0.2:6379": followerUnscraped,
			}, nil},
		{"assignable when the unscraped follower of a primary with unknown slots is no longer a pod", []string{"10.0.0.1"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": newcomer(),
			}, []SlotsRange{{0, 4095}}},
		{"a scraped primary without slots does not hold the free ranges for its replica", []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": viewer("10.0.0.9"),
				"10.0.0.2:6379": replicaOf("new", "10.0.0.9"),
				"10.0.0.3:6379": replacement,
			}, []SlotsRange{{0, 4095}}},
		{"assignable once the unscraped follower's address is no longer a pod", []string{"10.0.0.1"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": viewer("10.0.0.3"),
			}, []SlotsRange{{0, 4095}}},
		{"assignable once the follower's address answered as another id", []string{"10.0.0.1", "10.0.0.2"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": viewer("10.0.0.3"),
				"10.0.0.2:6379": followerReplaced,
			}, []SlotsRange{{0, 4095}}},
		{"a scraped follower's own view wins over a peer's table", []string{"10.0.0.1", "10.0.0.2"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": viewer("10.0.0.3"),
				"10.0.0.2:6379": replicaOf("abc", "10.0.0.3"),
			}, []SlotsRange{{0, 4095}}},
		{"held once the primary's pod is gone", []string{"10.0.0.1", "10.0.0.2"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": viewer("10.0.0.3"),
				"10.0.0.2:6379": replicaOf("ghi", "10.0.0.3"),
			}, nil},
		{"held once the primary's address answered as another id", []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": viewer("10.0.0.3"),
				"10.0.0.2:6379": replicaOf("ghi", "10.0.0.3"),
				"10.0.0.3:6379": replacement,
			}, nil},
		{"assignable when the replica follows another primary", []string{"10.0.0.1", "10.0.0.2"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": viewer("10.0.0.3"),
				"10.0.0.2:6379": replicaOf("abc", "10.0.0.3"),
			}, []SlotsRange{{0, 4095}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := GetClusterState(context.Background(), tc.addresses, 6379, dialScrapeByAddress(t, tc.byAddr))
			if got, want := state.GetUnassignedSlots(), []SlotsRange{{0, 4095}}; !reflect.DeepEqual(got, want) {
				t.Fatalf("unassigned slots = %v, want %v", got, want)
			}
			if got := state.AssignableSlots(); !reflect.DeepEqual(got, tc.assignable) {
				t.Fatalf("assignable slots = %v, want %v", got, tc.assignable)
			}
		})
	}
}

// A primary that answered CLUSTER MYID before CLUSTER INFO failed can have just
// received slots that no peer's table lists yet. Its own table lists them, so
// they are not assignable.
func TestAssignableSlotsHoldsTheOwnSlotsOfAPrimaryThatAnswered(t *testing.T) {
	dropped := healthyScrape()
	dropped[0] = blobResult("ghi")
	dropped[3] = valkeyErrorResult("BUSY Valkey is busy running a script")
	dropped[4] = blobResult("ghi 10.0.0.3:6379@16379 myself,master - 0 0 2 connected 0-99\n" +
		"abc 10.0.0.1:6379@16379 master - 0 0 1 connected 100-16383\n")
	viewer := func(ghiSlots string) []vclient.ValkeyResult {
		r := healthyScrape()
		r[4] = blobResult("abc 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 100-16383\n" +
			"ghi 10.0.0.3:6379@16379 master - 0 0 2 connected" + ghiSlots + "\n" +
			"def 10.0.0.2:6379@16379 slave ghi 0 0 2 connected\n")
		return r
	}
	replica := healthyScrape()
	replica[0] = blobResult("def")
	replica[1] = blobResult("shard-2")
	replica[2] = blobResult("role:slave\r\nmaster_link_status:up\r\n")
	replica[4] = blobResult("def 10.0.0.2:6379@16379 myself,slave ghi 0 0 2 connected\n" +
		"ghi 10.0.0.3:6379@16379 master - 0 0 2 connected 0-49\n" +
		"abc 10.0.0.1:6379@16379 master - 0 0 1 connected 100-16383\n")

	for _, tc := range []struct {
		name      string
		addresses []string
		byAddr    map[string][]vclient.ValkeyResult
	}{
		{"no peer lists its slots", []string{"10.0.0.1", "10.0.0.3"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewer(""), "10.0.0.3:6379": dropped}},
		{"its replica lists only the slots it had before", []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewer(" 0-49"), "10.0.0.2:6379": replica, "10.0.0.3:6379": dropped}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := GetClusterState(context.Background(), tc.addresses, 6379, dialScrapeByAddress(t, tc.byAddr))
			if got, want := state.GetUnassignedSlots(), []SlotsRange{{0, 99}}; !reflect.DeepEqual(got, want) {
				t.Fatalf("unassigned slots = %v, want %v still reported", got, want)
			}
			if got := state.AssignableSlots(); len(got) != 0 {
				t.Fatalf("assignable slots = %v, want none: the dropped primary's own table lists 0-99", got)
			}
		})
	}
}

// A restart moved a primary to a new address, and peers still list it at the
// old one, which is no longer a pod or now belongs to a new pod. Its CLUSTER
// NODES failed, so only the peers' tables list its slots. It answered CLUSTER
// MYID, so it is up and they are not assignable.
func TestAssignableSlotsHoldsTheSlotsOfAPrimaryThatAnsweredAtANewAddress(t *testing.T) {
	moved := healthyScrape()
	moved[0] = blobResult("ghi")
	moved[4] = valkeyErrorResult("NOPERM this user has no permissions to run the 'cluster|nodes' command")
	peers := "abc 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
		"ghi 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383\n"
	newcomer := healthyScrape()
	newcomer[0] = blobResult("jkl")
	newcomer[1] = blobResult("shard-new")
	newcomer[4] = blobResult("jkl 10.0.0.3:6379@16379 myself,master - 0 0 3 connected\n" +
		"abc 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n" +
		"ghi 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383\n")

	for _, tc := range []struct {
		name      string
		addresses []string
		byAddr    map[string][]vclient.ValkeyResult
	}{
		{"the old address is no longer a pod", []string{"10.0.0.1", "10.0.0.4"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewerOf(peers), "10.0.0.4:6379": moved}},
		{"a new pod answers at the old address", []string{"10.0.0.1", "10.0.0.3", "10.0.0.4"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewerOf(peers), "10.0.0.3:6379": newcomer, "10.0.0.4:6379": moved}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := GetClusterState(context.Background(), tc.addresses, 6379, dialScrapeByAddress(t, tc.byAddr))
			if got, want := state.GetUnassignedSlots(), []SlotsRange{{8192, 16383}}; !reflect.DeepEqual(got, want) {
				t.Fatalf("unassigned slots = %v, want %v still reported", got, want)
			}
			if got := state.AssignableSlots(); len(got) != 0 {
				t.Fatalf("assignable slots = %v, want none while the primary that answered may serve them", got)
			}
		})
	}
}

// HeldPrimaries reports the primaries AssignableSlots holds back, with where
// each is and whether a replica still follows it.
func TestHeldPrimaries(t *testing.T) {
	replica := func(primary, table string) []vclient.ValkeyResult {
		r := healthyScrape()
		r[0] = blobResult("def")
		r[1] = blobResult("shard-2")
		r[2] = blobResult("role:slave\r\nmaster_link_status:down\r\n")
		r[4] = blobResult("def 10.0.0.2:6379@16379 myself,slave " + primary + " 0 0 2 connected\n" + table)
		return r
	}
	busy := valkeyErrorResult("BUSY Valkey is busy running a script")
	// ghi at 10.0.0.3 answers CLUSTER MYID, then CLUSTER INFO fails.
	answeredThenFailed := healthyScrape()
	answeredThenFailed[0] = blobResult("ghi")
	answeredThenFailed[3] = busy
	answeredThenFailed[4] = blobResult("ghi 10.0.0.3:6379@16379 myself,master - 0 0 2 connected 0-8191\n")
	unidentified := healthyScrape()
	unidentified[0] = busy
	ghiWithSlots := "ghi 10.0.0.3:6379@16379 master - 0 0 2 connected 0-8191\n"
	abc := "abc 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 8192-16383\n"

	for _, tc := range []struct {
		name      string
		addresses []string
		byAddr    map[string][]vclient.ValkeyResult
		want      []HeldPrimary
	}{
		{"none after a complete scrape", []string{"10.0.0.1"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewerOf(abc + "ghi 10.0.0.9:6379@16379 master - 0 0 2 connected 0-8191\n")}, nil},
		{"a primary that answered before CLUSTER INFO failed, at the address it answered", []string{"10.0.0.1", "10.0.0.3"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewerOf(abc + "ghi 10.0.0.4:6379@16379 master - 0 0 2 connected 0-8191\n"), "10.0.0.3:6379": answeredThenFailed},
			[]HeldPrimary{{Id: "ghi", Host: "10.0.0.3"}}},
		{"a primary at a pod address that did not answer", []string{"10.0.0.1", "10.0.0.3"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewerOf(abc + ghiWithSlots), "10.0.0.3:6379": unidentified},
			[]HeldPrimary{{Id: "ghi", Host: "10.0.0.3"}}},
		{"a primary whose pod is gone while a replica follows it", []string{"10.0.0.1", "10.0.0.2"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewerOf(abc + ghiWithSlots), "10.0.0.2:6379": replica("ghi", ghiWithSlots)},
			[]HeldPrimary{{Id: "ghi", Host: "10.0.0.3", ReplicaFollows: true}}},
		{"a followed primary no table lists with slots", []string{"10.0.0.1", "10.0.0.2"},
			map[string][]vclient.ValkeyResult{
				"10.0.0.1:6379": viewerOf(abc + "ghi 10.0.0.3:6379@16379 master - 0 0 2 connected\n"),
				"10.0.0.2:6379": replica("ghi", "ghi 10.0.0.3:6379@16379 master - 0 0 2 connected\n"),
			},
			[]HeldPrimary{{Id: "ghi", Host: "10.0.0.3", ReplicaFollows: true}}},
		{"none for a primary whose address answered as another id", []string{"10.0.0.1", "10.0.0.3"},
			map[string][]vclient.ValkeyResult{"10.0.0.1:6379": viewerOf(abc + ghiWithSlots), "10.0.0.3:6379": func() []vclient.ValkeyResult {
				r := healthyScrape()
				r[0] = blobResult("new")
				r[1] = blobResult("shard-new")
				r[4] = blobResult("new 10.0.0.3:6379@16379 myself,master - 0 0 3 connected\n")
				return r
			}()}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := GetClusterState(context.Background(), tc.addresses, 6379, dialScrapeByAddress(t, tc.byAddr))
			if got := state.HeldPrimaries(); !slices.Equal(got, tc.want) {
				t.Fatalf("held primaries = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Two tables can list a held primary at different addresses. The reported
// address must not depend on which table was scraped first.
func TestHeldPrimaryHostDoesNotDependOnScrapeOrder(t *testing.T) {
	byAddr := map[string][]vclient.ValkeyResult{
		"10.0.0.1:6379": viewerOf("abc 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 8192-16383\n" +
			"ghi 10.0.0.4:6379@16379 master - 0 0 2 connected 0-8191\n"),
		"10.0.0.2:6379": func() []vclient.ValkeyResult {
			r := healthyScrape()
			r[0] = blobResult("def")
			r[1] = blobResult("shard-2")
			r[2] = blobResult("role:slave\r\nmaster_link_status:down\r\n")
			r[4] = blobResult("def 10.0.0.2:6379@16379 myself,slave ghi 0 0 2 connected\n" +
				"ghi 10.0.0.3:6379@16379 master - 0 0 2 connected 0-8191\n")
			return r
		}(),
	}
	want := []HeldPrimary{{Id: "ghi", Host: "10.0.0.3", ReplicaFollows: true}}
	for _, addresses := range [][]string{{"10.0.0.1", "10.0.0.2"}, {"10.0.0.2", "10.0.0.1"}} {
		state := GetClusterState(context.Background(), addresses, 6379, dialScrapeByAddress(t, byAddr))
		if got := state.HeldPrimaries(); !reflect.DeepEqual(got, want) {
			t.Fatalf("scraping %v: held primaries = %+v, want %+v", addresses, got, want)
		}
	}
}

// #596: "old" was cut off from the cluster bus and still claims the slots its
// replica "new" took over. Each case leaves one rule to decide.
func TestGetClusterStatePicksOnePrimaryWhenTwoClaimAShard(t *testing.T) {
	type pod struct {
		address, id, shard string
		myEpoch            int
		// The epoch column is 0: the fix reads cluster_my_epoch, not this table.
		clusterNodes []string
	}
	isolatedView := []string{
		"old 10.0.0.1:6379@16379 myself,master - 0 0 0 connected 10923-16383",
		"new 10.0.0.2:6379@16379 slave,fail? old 0 0 0 connected",
		"maj 10.0.0.3:6379@16379 master,fail? - 0 0 0 connected 0-10922",
	}
	majority := pod{"10.0.0.3", "maj", "s1", 3, []string{
		"maj 10.0.0.3:6379@16379 myself,master - 0 0 0 connected 0-10922",
		"old 10.0.0.1:6379@16379 master,fail - 0 0 0 disconnected",
		"new 10.0.0.2:6379@16379 master - 0 0 0 connected 10923-16383",
	}}
	oldUnflagged := []string{
		"old 10.0.0.1:6379@16379 myself,master - 0 0 0 connected 10923-16383",
		"new 10.0.0.2:6379@16379 slave old 0 0 0 connected",
		"maj 10.0.0.3:6379@16379 master - 0 0 0 connected 0-10922",
	}
	newUnflagged := []string{
		"new 10.0.0.2:6379@16379 myself,master - 0 0 0 connected 10923-16383",
		"old 10.0.0.1:6379@16379 master - 0 0 0 connected",
		"maj 10.0.0.3:6379@16379 master - 0 0 0 connected 0-10922",
	}

	for _, tc := range []struct {
		name string
		pods []pod
		// The IDs a majority fails. The parser drops a mistyped flag or a short
		// line silently, so this checks the fixture says what the name says.
		failed      []string
		want        string
		stale, tied []string
		wantNodes   int
	}{
		// old has the higher epoch and the higher ID, so only the epoch can pick it.
		{"the higher config epoch wins", []pod{
			{"10.0.0.1", "old", "s0", 7, oldUnflagged},
			{"10.0.0.2", "new", "s0", 2, newUnflagged},
		}, nil, "old", []string{"new"}, nil, 2},
		// Valkey hands the slots to the higher epoch whatever the flags say.
		{"a fail flag does not outrank the config epoch", []pod{
			{"10.0.0.1", "old", "s0", 9, isolatedView},
			{"10.0.0.2", "new", "s0", 7, []string{
				"new 10.0.0.2:6379@16379 myself,master - 0 0 0 connected 10923-16383",
				"old 10.0.0.1:6379@16379 master,fail - 0 0 0 disconnected",
				"maj 10.0.0.3:6379@16379 master - 0 0 0 connected 0-10922",
			}},
			majority,
		}, []string{"old"}, "old", []string{"new"}, nil, 2},
		// "new" sorts before "old".
		{"on equal config epochs the lower node ID wins", []pod{
			{"10.0.0.1", "old", "s0", 7, oldUnflagged},
			{"10.0.0.2", "new", "s0", 7, newUnflagged},
		}, nil, "new", nil, []string{"old"}, 2},
		// new's pod is gone. Dropping old's claim would leave 10923-16383 unassigned.
		{"a sole claimant a peer flags fail keeps its slots", []pod{
			{"10.0.0.1", "old", "s0", 2, isolatedView},
			majority,
		}, []string{"old"}, "old", nil, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byAddr := map[string][]vclient.ValkeyResult{}
			for _, p := range tc.pods {
				byAddr[p.address+":6379"] = []vclient.ValkeyResult{
					blobResult(p.id),
					blobResult(p.shard),
					blobResult("role:master\r\n"),
					// s0 and s1 own slots, so old's lone fail? report on new is no majority.
					blobResult(fmt.Sprintf("cluster_known_nodes:3\r\ncluster_size:2\r\ncluster_my_epoch:%d\r\n", p.myEpoch)),
					blobResult(strings.Join(p.clusterNodes, "\n") + "\n"),
				}
			}
			reversed := slices.Clone(tc.pods)
			slices.Reverse(reversed)
			for _, pods := range [][]pod{tc.pods, reversed} {
				var addresses, order []string
				for _, p := range pods {
					addresses = append(addresses, p.address)
					order = append(order, p.id)
				}
				state := GetClusterState(context.Background(), addresses, 6379, dialScrapeByAddress(t, byAddr))
				for _, id := range []string{"old", "new"} {
					if got, want := state.IsNodeFailedByMajority(id), slices.Contains(tc.failed, id); got != want {
						t.Fatalf("scraping %s: the majority fails %s: %v, want %v", strings.Join(order, ", "), id, got, want)
					}
				}
				i := slices.IndexFunc(state.Shards, func(s *ShardState) bool { return s.Id == "s0" })
				if i < 0 {
					t.Fatalf("scraping %s: no shard s0", strings.Join(order, ", "))
				}
				shard := state.Shards[i]
				if shard.PrimaryId != tc.want || !reflect.DeepEqual(shard.Slots, []SlotsRange{{10923, 16383}}) || len(shard.Nodes) != tc.wantNodes {
					t.Errorf("scraping %s: primary %q, slots %v, %d nodes; want %q, 10923-16383, %d nodes",
						strings.Join(order, ", "), shard.PrimaryId, shard.Slots, len(shard.Nodes), tc.want, tc.wantNodes)
				}
				if stale, tied := nodeIDs(shard.StalePrimaries), nodeIDs(shard.TiedPrimaries); !slices.Equal(stale, tc.stale) || !slices.Equal(tied, tc.tied) {
					t.Errorf("scraping %s: stale %v, tied %v; want stale %v, tied %v", strings.Join(order, ", "), stale, tied, tc.stale, tc.tied)
				}
			}
		})
	}
}

func nodeIDs(nodes []*NodeState) []string {
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.Id)
	}
	return ids
}

// viewerOf returns a healthy scrape of the node at 10.0.0.1 with the given table.
func viewerOf(table string) []vclient.ValkeyResult {
	r := healthyScrape()
	r[4] = blobResult(table)
	return r
}

func dialScrape(t *testing.T, results []vclient.ValkeyResult) DialFunc {
	t.Helper()
	ctrl := gomock.NewController(t)
	c := vmock.NewClient(ctrl)
	c.EXPECT().
		DoMulti(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(results)
	return func(_ context.Context, _ string) (vclient.Client, error) {
		return c, nil
	}
}

func assertNoNodes(t *testing.T, state *ClusterState) {
	t.Helper()
	if len(state.Shards) != 0 || len(state.PendingNodes) != 0 {
		t.Fatalf("expected the node to be skipped, got %d shards and %d pending nodes", len(state.Shards), len(state.PendingNodes))
	}
}

func TestGetClusterStateKeepsACompleteScrape(t *testing.T) {
	state := GetClusterState(context.Background(), []string{"10.0.0.1"}, 6379, dialScrape(t, healthyScrape()))

	if len(state.Shards) != 1 || len(state.PendingNodes) != 0 {
		t.Fatalf("expected one shard, got %d shards and %d pending nodes", len(state.Shards), len(state.PendingNodes))
	}
	shard := state.Shards[0]
	if shard.Id != "shard-1" || shard.PrimaryId != "abc" {
		t.Fatalf("shard id %q primary %q", shard.Id, shard.PrimaryId)
	}
	if got := state.IncompleteScrapes(); len(got) != 0 {
		t.Fatalf("a complete scrape recorded incomplete ones: %+v", got)
	}
}

// A Valkey error or an empty reply on identity or topology must not become a
// member with blank fields. That member would share a shard with every other
// blank id, look joined rather than isolated, and could be picked as a MEET
// target. INFO is the exception: a missing replication section only marks the
// node out of sync.
func TestGetClusterStateSkipsNodeWhenScrapeCommandFails(t *testing.T) {
	busy := valkeyErrorResult("BUSY Valkey is busy running a script")
	// What the pass keeps of the dropped node. Once CLUSTER MYID has answered
	// it keeps the id, and the slots its own table lists when that came back.
	unidentified := func(failed string) IncompleteScrape {
		return IncompleteScrape{Address: "10.0.0.1", Failed: failed}
	}
	answered := func(failed string, slots ...SlotsRange) IncompleteScrape {
		return IncompleteScrape{Address: "10.0.0.1", Id: "abc", Failed: failed, Slots: slots}
	}
	cases := []struct {
		name    string
		results []vclient.ValkeyResult
		want    IncompleteScrape
	}{
		{name: "CLUSTER MYID", want: unidentified("CLUSTER MYID"), results: func() []vclient.ValkeyResult {
			r := healthyScrape()
			r[0] = busy
			return r
		}()},
		{name: "empty CLUSTER MYID", want: unidentified("CLUSTER MYID"), results: func() []vclient.ValkeyResult {
			r := healthyScrape()
			r[0] = blobResult("")
			return r
		}()},
		{name: "CLUSTER MYSHARDID", want: answered("CLUSTER MYSHARDID", SlotsRange{0, 16383}), results: func() []vclient.ValkeyResult {
			r := healthyScrape()
			r[1] = busy
			return r
		}()},
		{name: "CLUSTER INFO", want: answered("CLUSTER INFO", SlotsRange{0, 16383}), results: func() []vclient.ValkeyResult {
			r := healthyScrape()
			r[3] = busy
			return r
		}()},
		{name: "CLUSTER INFO from a replica", want: answered("CLUSTER INFO"), results: func() []vclient.ValkeyResult {
			r := healthyScrape()
			r[3] = busy
			r[4] = blobResult("abc 10.0.0.1:6379@16379 myself,slave p1 0 0 1 connected\n")
			return r
		}()},
		{name: "CLUSTER NODES", want: answered("CLUSTER NODES"), results: func() []vclient.ValkeyResult {
			r := healthyScrape()
			r[4] = busy
			return r
		}()},
		{name: "CLUSTER NODES without myself", want: answered("CLUSTER NODES"), results: func() []vclient.ValkeyResult {
			r := healthyScrape()
			r[4] = blobResult("peer 10.0.0.2:6379@16379 master - 0 0 1 connected 0-16383\n")
			return r
		}()},
		{name: "every command BUSY", want: unidentified("CLUSTER MYID"), results: []vclient.ValkeyResult{busy, busy, busy, busy, busy}},
		{name: "short DoMulti reply", want: unidentified("connection"), results: healthyScrape()[:4]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := GetClusterState(context.Background(), []string{"10.0.0.1"}, 6379, dialScrape(t, tc.results))
			assertNoNodes(t, state)
			if got := state.IncompleteScrapes(); !reflect.DeepEqual(got, []IncompleteScrape{tc.want}) {
				t.Fatalf("incomplete scrapes = %+v, want %+v", got, tc.want)
			}
			if got, want := state.NodeAnswered("abc"), tc.want.Id != ""; got != want {
				t.Fatalf("NodeAnswered(abc) = %v, want %v", got, want)
			}
		})
	}
}

// CLUSTER INFO failed after MYID, and the same round trip still carried
// CLUSTER NODES. The primary stays out of the topology, but it answered and its
// own table lists slots, so a replica's stale fail? must not cost the quorum.
func TestClusterInfoFailureStillCountsAnsweredPrimary(t *testing.T) {
	primary := healthyScrape()
	primary[3] = valkeyErrorResult("BUSY Valkey is busy running a script")
	replica := healthyScrape()
	replica[0] = blobResult("def")
	replica[2] = blobResult("role:slave\r\nmaster_link_status:up\r\n")
	replica[3] = blobResult("cluster_known_nodes:2\r\ncluster_current_epoch:3\r\ncluster_size:1\r\n")
	replica[4] = blobResult("abc 10.0.0.1:6379@16379 master,fail? - 0 0 1 connected 0-16383\n" +
		"def 10.0.0.2:6379@16379 myself,slave abc 0 0 1 connected\n")
	byAddr := map[string][]vclient.ValkeyResult{"10.0.0.1:6379": primary, "10.0.0.2:6379": replica}

	state := GetClusterState(context.Background(), []string{"10.0.0.1", "10.0.0.2"}, 6379, dialScrapeByAddress(t, byAddr))

	if state.FindNodeById("abc") != nil {
		t.Fatal("incomplete primary scrape must not join the topology")
	}
	if !state.NodeAnswered("abc") {
		t.Fatal("primary answered CLUSTER MYID and must not look dead")
	}
	if !state.HasFailoverQuorum() {
		t.Fatal("answered slot owner was left out of the quorum count")
	}

	// Its own table no longer lists slots, as for a replica: it no longer counts.
	primary[4] = blobResult("abc 10.0.0.1:6379@16379 myself,slave def 0 0 2 connected\n")
	state = GetClusterState(context.Background(), []string{"10.0.0.1", "10.0.0.2"}, 6379, dialScrapeByAddress(t, byAddr))
	if !state.NodeAnswered("abc") || state.HasFailoverQuorum() {
		t.Fatalf("answered %v, quorum %v: want an answered node that does not count toward quorum",
			state.NodeAnswered("abc"), state.HasFailoverQuorum())
	}
}

func TestGetClusterStateKeepsNodeWhenInfoFails(t *testing.T) {
	results := healthyScrape()
	results[2] = valkeyErrorResult("BUSY Valkey is busy running a script")

	state := GetClusterState(context.Background(), []string{"10.0.0.1"}, 6379, dialScrape(t, results))

	if len(state.Shards) != 1 || len(state.Shards[0].Nodes) != 1 {
		t.Fatalf("expected the node to stay, got %d shards", len(state.Shards))
	}
	node := state.Shards[0].Nodes[0]
	if node.Id != "abc" || node.ShardId != "shard-1" || !node.IsPrimary() {
		t.Fatalf("identity lost: id %q shard %q flags %v", node.Id, node.ShardId, node.Flags)
	}
	if node.Info["master_link_status"] == "up" || node.Info["role"] != "" {
		t.Fatalf("INFO failure should leave replication fields unknown, got %v", node.Info)
	}
}

// Every scraped node lists every member, so the scrape keeps one copy of each
// id and host for all the tables rather than one per table.
func TestGetClusterStateSharesPeerStrings(t *testing.T) {
	addresses, dial := benchCluster(gomock.NewController(t), 3)
	state := GetClusterState(context.Background(), addresses, 6379, dial)
	nodes := state.AllNodes()
	if len(nodes) != 6 {
		t.Fatalf("got %d nodes, want 6", len(nodes))
	}
	first := nodes[0].nodes
	for _, node := range nodes[1:] {
		for i, entry := range node.nodes {
			for _, pair := range [][2]string{{entry.Id, first[i].Id}, {entry.Host, first[i].Host}, {entry.PrimaryId, first[i].PrimaryId}} {
				if unsafe.StringData(pair[0]) != unsafe.StringData(pair[1]) {
					t.Fatalf("%s's entry %d holds its own copy of %q", node.Address, i, pair[0])
				}
			}
		}
	}
}

func TestNodeViews(t *testing.T) {
	node := func(id, address, table string) *NodeState {
		n := &NodeState{Id: id, Address: address}
		n.SetClusterNodesForTesting(table)
		return n
	}
	state := func(nodes ...*NodeState) *ClusterState {
		return &ClusterState{PendingNodes: nodes}
	}

	t.Run("a scraped node is judged by its own line", func(t *testing.T) {
		a := node("a", "10.0.0.1", "a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-100\n")
		b := node("b", "10.0.0.2", "b 10.0.0.2:6379@16379 myself,master - 0 0 2 connected\n"+
			"a 10.0.0.1:6379@16379 master - 0 0 1 connected\n")
		v := state(a, b).NodeViews()["a"]
		if !v.Scraped || !v.OwnsSlots {
			t.Errorf("got %+v, want Scraped and OwnsSlots", v)
		}
	})

	t.Run("a cut-off peer's stale entry does not give a scraped node slots", func(t *testing.T) {
		a := node("a", "10.0.0.1", "a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n")
		b := node("b", "10.0.0.2", "b 10.0.0.2:6379@16379 myself,master - 0 0 2 connected\n"+
			"a 10.0.0.1:6379@16379 master - 0 0 1 connected 0-100\n")
		if v := state(a, b).NodeViews()["a"]; v.OwnsSlots || !v.ListedWithSlots {
			t.Errorf("got %+v, want OwnsSlots false, ListedWithSlots", v)
		}
	})

	t.Run("an unscraped node takes the union of the tables", func(t *testing.T) {
		a := node("a", "10.0.0.1", "a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-100\n"+
			"x 10.0.0.9:6379@16379 master,fail - 0 0 3 disconnected 200-300\n")
		b := node("b", "10.0.0.2", "b 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 101-199\n"+
			"x 10.0.0.9:6379@16379 master - 0 0 3 connected\n")
		v := state(a, b).NodeViews()["x"]
		if v.Scraped || !v.OwnsSlots || !slices.Equal(v.Hosts, []string{"10.0.0.9"}) {
			t.Errorf("got %+v, want unscraped, OwnsSlots, Hosts [10.0.0.9]", v)
		}
	})

	t.Run("an unscraped replica lists its primary", func(t *testing.T) {
		a := node("a", "10.0.0.1", "a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-100\n"+
			"r 10.0.0.8:6379@16379 slave x 0 0 3 connected\n")
		if v := state(a).NodeViews()["r"]; !slices.Equal(v.PrimaryIDs, []string{"x"}) {
			t.Errorf("got %+v, want PrimaryIDs [x]", v)
		}
	})

	t.Run("a scraped replica's own line wins over what peers list", func(t *testing.T) {
		r := node("r", "10.0.0.8", "r 10.0.0.8:6379@16379 myself,slave x 0 0 3 connected\n")
		a := node("a", "10.0.0.1", "a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-100\n"+
			"r 10.0.0.8:6379@16379 slave y 0 0 3 connected\n")
		v := state(a, r).NodeViews()["r"]
		if !v.Scraped || !slices.Equal(v.PrimaryIDs, []string{"x"}) {
			t.Errorf("got %+v, want Scraped, PrimaryIDs [x]", v)
		}
	})

	t.Run("a scraped node without a myself line is judged by the tables", func(t *testing.T) {
		n := node("n", "10.0.0.7", "")
		a := node("a", "10.0.0.1", "a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n"+
			"n 10.0.0.7:6379@16379 master - 0 0 4 connected 400-500\n")
		v := state(a, n).NodeViews()["n"]
		if v.Scraped || !v.OwnsSlots || !slices.Contains(v.Hosts, "10.0.0.7") {
			t.Errorf("got %+v, want unscraped, OwnsSlots, scrape address in Hosts", v)
		}
	})
}

func TestUnlistedSlots(t *testing.T) {
	node := func(id, address, table string) *NodeState {
		n := &NodeState{Id: id, Address: address}
		n.SetClusterNodesForTesting(table)
		return n
	}
	for _, tc := range []struct {
		name  string
		nodes []*NodeState
		want  []SlotsRange
	}{
		{"every slot listed", []*NodeState{
			node("a", "10.0.0.1", "a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"b 10.0.0.2:6379@16379 master - 0 0 2 connected 8192-16383\n"),
		}, nil},
		{"a range no table lists", []*NodeState{
			node("a", "10.0.0.1", "a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n"+
				"x 10.0.0.9:6379@16379 master,fail? - 0 0 3 connected\n"),
		}, []SlotsRange{{8192, 16383}}},
		{"a failed peer's slots count as listed", []*NodeState{
			node("a", "10.0.0.1", "a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n"),
			node("b", "10.0.0.2", "b 10.0.0.2:6379@16379 myself,master - 0 0 2 connected\n"+
				"x 10.0.0.9:6379@16379 master,fail - 0 0 3 disconnected 8192-16383\n"),
		}, nil},
		{"no node answered", nil, []SlotsRange{{0, 16383}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &ClusterState{PendingNodes: tc.nodes}
			if got := state.UnlistedSlots(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("unlisted slots = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMaxCurrentEpoch(t *testing.T) {
	node := func(id, epoch string) *NodeState {
		return &NodeState{Id: id, ClusterInfo: map[string]string{"cluster_current_epoch": epoch}}
	}
	state := &ClusterState{
		Shards: []*ShardState{
			{Id: "s0", PrimaryId: "p0", Nodes: []*NodeState{node("p0", "12"), node("r0", "14")}},
		},
		PendingNodes: []*NodeState{node("p1", "19")},
	}
	if got := state.MaxCurrentEpoch(); got != 19 {
		t.Fatalf("MaxCurrentEpoch() = %d, want 19", got)
	}
	if got := (&ClusterState{}).MaxCurrentEpoch(); got != 0 {
		t.Fatalf("empty MaxCurrentEpoch() = %d, want 0", got)
	}
}

func TestListedSlotOwnerMaxEpoch(t *testing.T) {
	node := func(id, address, table string) *NodeState {
		n := &NodeState{Id: id, Address: address}
		n.SetClusterNodesForTesting(table)
		return n
	}

	peerA := node("p1", "10.0.1.1",
		"p1 10.0.1.1:6379@16379 myself,master - 0 0 10 connected 5462-10922\n"+
			"dead0 10.0.0.9:6379@16379 master,fail - 0 0 7 disconnected 0-5461\n")
	peerB := node("p2", "10.0.2.1",
		"p2 10.0.2.1:6379@16379 myself,master - 0 0 20 connected 10923-16383\n"+
			"dead0 10.0.0.9:6379@16379 master,fail - 0 0 15 disconnected 0-5461\n")
	zeroOwner := node("p3", "10.0.3.1",
		"p3 10.0.3.1:6379@16379 myself,master - 0 0 0 connected 5462-16383\n"+
			"deadZero 10.0.0.8:6379@16379 master,fail - 0 0 0 disconnected 0-5461\n")

	for _, tc := range []struct {
		name      string
		nodes     []*NodeState
		ranges    []SlotsRange
		wantFound bool
		wantEpoch int64
	}{
		{
			name:      "empty ranges",
			nodes:     []*NodeState{peerA},
			ranges:    nil,
			wantFound: false,
			wantEpoch: 0,
		},
		{
			name:      "unlisted range during bootstrap",
			nodes:     []*NodeState{node("p0", "10.0.0.1", "p0 10.0.0.1:6379@16379 myself,master - 0 0 0 connected\n")},
			ranges:    []SlotsRange{{0, 5461}},
			wantFound: false,
			wantEpoch: 0,
		},
		{
			name:      "highest epoch across multiple peers listing dead owner",
			nodes:     []*NodeState{peerA, peerB},
			ranges:    []SlotsRange{{0, 5461}},
			wantFound: true,
			wantEpoch: 15,
		},
		{
			name:      "partial range overlap still matches",
			nodes:     []*NodeState{peerB},
			ranges:    []SlotsRange{{5000, 5461}},
			wantFound: true,
			wantEpoch: 15,
		},
		{
			name:      "listed dead owner at epoch zero",
			nodes:     []*NodeState{zeroOwner},
			ranges:    []SlotsRange{{0, 5461}},
			wantFound: true,
			wantEpoch: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &ClusterState{PendingNodes: tc.nodes}
			gotFound, gotEpoch := state.ListedSlotOwnerMaxEpoch(tc.ranges)
			if gotFound != tc.wantFound || gotEpoch != tc.wantEpoch {
				t.Errorf("ListedSlotOwnerMaxEpoch(%v) = (%v, %d), want (%v, %d)",
					tc.ranges, gotFound, gotEpoch, tc.wantFound, tc.wantEpoch)
			}
		})
	}
}

func TestSeesNodeAsPrimary(t *testing.T) {
	n := &NodeState{Id: "r0", Address: "10.0.0.2"}
	n.SetClusterNodesForTesting(
		"r0 10.0.0.2:6379@16379 myself,slave pOld 0 0 10 connected\n" +
			"pNew 10.0.0.3:6379@16379 master - 0 0 11 connected 0-16383\n" +
			"otherR 10.0.0.4:6379@16379 slave pNew 0 0 11 connected\n" +
			"hs 10.0.0.5:6379@16379 master,handshake - 0 0 0 disconnected\n",
	)
	if !n.SeesNodeAsPrimary("pNew") {
		t.Error("expected SeesNodeAsPrimary(pNew) = true")
	}
	if n.SeesNodeAsPrimary("otherR") {
		t.Error("expected SeesNodeAsPrimary(otherR) = false for replica")
	}
	if n.SeesNodeAsPrimary("hs") {
		t.Error("expected SeesNodeAsPrimary(hs) = false for handshake entry")
	}
	if n.SeesNodeAsPrimary("unknown") {
		t.Error("expected SeesNodeAsPrimary(unknown) = false")
	}
}

func TestGhostReplicaMaxEpoch(t *testing.T) {
	node := func(id, address, table string) *NodeState {
		n := &NodeState{Id: id, Address: address}
		n.SetClusterNodesForTesting(table)
		return n
	}

	p0 := node("p0", "10.0.0.1",
		"p0 10.0.0.1:6379@16379 myself,master - 0 0 121 connected 0-8191\n"+
			"r0 10.0.0.2:6379@16379 master - 0 0 122 connected\n")
	p1 := node("p1", "10.0.1.1",
		"p1 10.0.1.1:6379@16379 myself,master - 0 0 120 connected 8192-16383\n"+
			"r0 10.0.0.2:6379@16379 master - 0 0 124 connected\n"+
			"rSlotted 10.0.0.4:6379@16379 master - 0 0 126 connected 0-8191\n"+
			"rFailed 10.0.0.3:6379@16379 master,fail - 0 0 130 disconnected\n")
	r0 := node("r0", "10.0.0.2",
		"r0 10.0.0.2:6379@16379 myself,slave p0 0 0 121 connected\n"+
			"p0 10.0.0.1:6379@16379 master - 0 0 121 connected 0-8191\n")

	state := &ClusterState{
		Shards: []*ShardState{
			{Id: "s0", PrimaryId: "p0", Nodes: []*NodeState{p0, r0}},
			{Id: "s1", PrimaryId: "p1", Nodes: []*NodeState{p1}},
		},
	}

	found, epoch := state.GhostReplicaMaxEpoch("r0", 121)
	if !found || epoch != 124 {
		t.Fatalf("GhostReplicaMaxEpoch(r0, 121) = (%v, %d), want (true, 124)", found, epoch)
	}
	found, epoch = state.GhostReplicaMaxEpoch("r0", 124)
	if found || epoch != 0 {
		t.Fatalf("GhostReplicaMaxEpoch(r0, 124) = (%v, %d), want (false, 0)", found, epoch)
	}
	found, epoch = state.GhostReplicaMaxEpoch("rSlotted", 121)
	if found || epoch != 0 {
		t.Fatalf("GhostReplicaMaxEpoch(rSlotted, 121) = (%v, %d), want (false, 0) for slot-owning master", found, epoch)
	}
	found, epoch = state.GhostReplicaMaxEpoch("rFailed", 121)
	if found || epoch != 0 {
		t.Fatalf("GhostReplicaMaxEpoch(rFailed, 121) = (%v, %d), want (false, 0) for failing entry", found, epoch)
	}
}

func TestIncompleteHasSlots(t *testing.T) {
	state := &ClusterState{}
	state.NoteIncompleteForTesting("10.0.0.1", "pOld", "CLUSTER INFO", SlotsRange{Start: 0, End: 8191})
	state.NoteIncompleteForTesting("10.0.0.2", "rOld", "CLUSTER INFO")
	if !state.IncompleteHasSlots("pOld") {
		t.Error("expected IncompleteHasSlots(pOld) = true")
	}
	if state.IncompleteHasSlots("rOld") {
		t.Error("expected IncompleteHasSlots(rOld) = false")
	}
	if state.IncompleteHasSlots("") {
		t.Error("expected IncompleteHasSlots('') = false")
	}
}
