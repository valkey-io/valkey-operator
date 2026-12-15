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

package valkey

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func splitTestNode(id, addr, flags, primary, slots string, knownNodes string, peers ...string) *NodeState {
	n := &NodeState{
		Id:          id,
		Address:     addr,
		Port:        6379,
		ClusterInfo: map[string]string{"cluster_known_nodes": knownNodes},
	}
	n.SetClusterNodesForTesting(id + " " + addr + ":6379@16379 myself," + flags + " " + primary +
		" 0 0 1 connected " + slots + "\n" + strings.Join(peers, ""))
	n.Flags = n.Myself().Flags
	return n
}

func TestNodeState_HasConfirmedPeer(t *testing.T) {
	t.Run("false when only myself is in CLUSTER NODES", func(t *testing.T) {
		n := splitTestNode("p0", "10.0.0.1", "master", "-", "", "1")
		assert.False(t, n.HasConfirmedPeer())
	})

	t.Run("false when the only peer is an in-flight handshake", func(t *testing.T) {
		// Valkey increments cluster_known_nodes as soon as CLUSTER MEET creates
		// a placeholder handshake entry, before TCP 16379 completes (#700).
		n := splitTestNode("p0", "10.0.0.1", "master", "-", "", "2",
			"deadbeef0000 10.0.0.2:6379@16379 handshake - 0 1732527939000 0 disconnected\n")
		assert.False(t, n.IsIsolated(), "cluster_known_nodes is 2 during handshake")
		assert.False(t, n.HasConfirmedPeer(), "handshake entry must not count as a confirmed peer")
	})

	t.Run("false when the only peers are failing or have no address", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			peer string
		}{
			{"fail", "p1 10.0.0.2:6379@16379 master,fail - 0 0 2 disconnected\n"},
			{"pfail", "p1 10.0.0.2:6379@16379 master,fail? - 0 0 2 disconnected\n"},
			{"noaddr", "p1 :0@0 master,noaddr - 0 0 2 disconnected\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				n := splitTestNode("p0", "10.0.0.1", "master", "-", "", "2", tc.peer)
				assert.False(t, n.HasConfirmedPeer(), "%s peer must not count as confirmed", tc.name)
			})
		}
	})

	t.Run("true when at least one non-handshake peer exists", func(t *testing.T) {
		n := splitTestNode("p0", "10.0.0.1", "master", "-", "", "2",
			"p1 10.0.0.2:6379@16379 master - 0 0 2 connected\n")
		assert.True(t, n.HasConfirmedPeer())
	})

	t.Run("falls back to !IsIsolated when CLUSTER NODES is not populated", func(t *testing.T) {
		iso := &NodeState{Id: "p0", ClusterInfo: map[string]string{"cluster_known_nodes": "1"}}
		joined := &NodeState{Id: "p1", ClusterInfo: map[string]string{"cluster_known_nodes": "3"}}
		assert.False(t, iso.HasConfirmedPeer())
		assert.True(t, joined.HasConfirmedPeer())
	})
}

func TestClusterState_FindSplitPartitions(t *testing.T) {
	t.Run("returns empty report for a connected cluster", func(t *testing.T) {
		p0 := splitTestNode("p0", "10.0.0.1", "master", "-", "0-8191", "2",
			"p1 10.0.0.2:6379@16379 master - 0 0 2 connected 8192-16383\n")
		p1 := splitTestNode("p1", "10.0.0.2", "master", "-", "8192-16383", "2",
			"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*NodeState{p0}},
			{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*NodeState{p1}},
		}}
		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges)
		assert.Zero(t, report.ConflictingPartitions)
		assert.Zero(t, report.HandshakesInProgress)
	})

	t.Run("treats nodes sharing an unscraped peer ID as one partition", func(t *testing.T) {
		// p0 and p2 both know p1, even if p1 was not scraped this pass.
		p0 := splitTestNode("p0", "10.0.0.1", "master", "-", "0-5460", "2",
			"p1 10.0.0.2:6379@16379 master - 0 0 2 connected 5461-10922\n")
		p2 := splitTestNode("p2", "10.0.0.3", "master", "-", "10923-16383", "2",
			"p1 10.0.0.2:6379@16379 master - 0 0 2 connected 5461-10922\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*NodeState{p0}},
			{Id: "s2", PrimaryId: "p2", Slots: p2.GetSlots(), Nodes: []*NodeState{p2}},
		}}
		report := state.FindSplitPartitions()
		assert.Equal(t, SplitPartitionReport{}, report)
	})

	t.Run("detects #700 split: three isolated slot-owning primaries and a 3-replica partition", func(t *testing.T) {
		p0 := splitTestNode("p0", "10.0.0.1", "master", "-", "0-5460", "1")
		p1 := splitTestNode("p1", "10.0.0.2", "master", "-", "5461-10922", "1")
		p2 := splitTestNode("p2", "10.0.0.3", "master", "-", "10923-16383", "1")
		r0 := splitTestNode("r0", "10.0.1.1", "master", "-", "", "3",
			"r1 10.0.1.2:6379@16379 master - 0 0 4 connected\n",
			"r2 10.0.1.3:6379@16379 master - 0 0 5 connected\n")
		r1 := splitTestNode("r1", "10.0.1.2", "master", "-", "", "3",
			"r0 10.0.1.1:6379@16379 master - 0 0 3 connected\n",
			"r2 10.0.1.3:6379@16379 master - 0 0 5 connected\n")
		r2 := splitTestNode("r2", "10.0.1.3", "master", "-", "", "3",
			"r0 10.0.1.1:6379@16379 master - 0 0 3 connected\n",
			"r1 10.0.1.2:6379@16379 master - 0 0 4 connected\n")

		state := &ClusterState{
			Shards: []*ShardState{
				{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*NodeState{p0}},
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*NodeState{p1}},
				{Id: "s2", PrimaryId: "p2", Slots: p2.GetSlots(), Nodes: []*NodeState{p2}},
			},
			PendingNodes: []*NodeState{r0, r1, r2},
		}

		report := state.FindSplitPartitions()
		assert.Zero(t, report.ConflictingPartitions)
		assert.Zero(t, report.HandshakesInProgress)
		require.Len(t, report.Merges, 3)
		// p1 owns 5462 slots (largest), so it is selected as the anchor.
		assert.Equal(t, "p1", report.Merges[0].Anchor.Id)
		reps := []string{report.Merges[0].Representative.Id, report.Merges[1].Representative.Id, report.Merges[2].Representative.Id}
		assert.ElementsMatch(t, []string{"p0", "p2", "r0"}, reps)
	})

	t.Run("detects #535 split: orphaned replica cluster and separate slotless pending partition", func(t *testing.T) {
		r0 := splitTestNode("r0", "10.0.0.1", "slave", "p0-dead", "", "4",
			"p0-dead 10.0.9.1:6379@16379 master,fail - 0 0 1 disconnected 0-8191\n",
			"p1-dead 10.0.9.2:6379@16379 master,fail - 0 0 2 disconnected 8192-16383\n",
			"r1 10.0.0.2:6379@16379 slave p1-dead 0 0 2 connected\n")
		r1 := splitTestNode("r1", "10.0.0.2", "slave", "p1-dead", "", "4",
			"p0-dead 10.0.9.1:6379@16379 master,fail - 0 0 1 disconnected 0-8191\n",
			"p1-dead 10.0.9.2:6379@16379 master,fail - 0 0 2 disconnected 8192-16383\n",
			"r0 10.0.0.1:6379@16379 slave p0-dead 0 0 1 connected\n")
		p0New := splitTestNode("p0-new", "10.0.1.1", "master", "-", "", "2",
			"p1-new 10.0.1.2:6379@16379 master - 0 0 2 connected\n")
		p1New := splitTestNode("p1-new", "10.0.1.2", "master", "-", "", "2",
			"p0-new 10.0.1.1:6379@16379 master - 0 0 1 connected\n")

		state := &ClusterState{
			Shards: []*ShardState{
				{Id: "s0", Nodes: []*NodeState{r0}},
				{Id: "s1", Nodes: []*NodeState{r1}},
			},
			PendingNodes: []*NodeState{p0New, p1New},
		}

		report := state.FindSplitPartitions()
		assert.Zero(t, report.ConflictingPartitions)
		require.Len(t, report.Merges, 1)
		assert.Equal(t, "r0", report.Merges[0].Anchor.Id)
		assert.Equal(t, "p0-new", report.Merges[0].Representative.Id)
	})

	t.Run("skips partitions that already have an active handshake in flight", func(t *testing.T) {
		p0 := splitTestNode("p0", "10.0.0.1", "master", "-", "0-8191", "2",
			"temp-hs-1 10.0.0.2:6379@16379 handshake - 0 1732527939000 0 disconnected\n")
		p1 := splitTestNode("p1", "10.0.0.2", "master", "-", "8192-16383", "2",
			"temp-hs-2 10.0.0.1:6379@16379 handshake - 0 1732527939000 0 disconnected\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*NodeState{p0}},
			{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*NodeState{p1}},
		}}
		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges)
		assert.Equal(t, 1, report.HandshakesInProgress)
	})

	t.Run("skips fresh bootstrap singletons that are all mid-handshake to the seed", func(t *testing.T) {
		// Seed p9 has a lexicographically larger ID than p1/p2; all nodes only
		// have in-flight handshakes to p9, so FindSplitPartitions must not start
		// competing handshakes to p1.
		p9 := splitTestNode("p9", "10.0.0.9", "master", "-", "", "3",
			"hs1 10.0.0.1:6379@16379 handshake - 0 1 0 disconnected\n",
			"hs2 10.0.0.2:6379@16379 handshake - 0 1 0 disconnected\n")
		p1 := splitTestNode("p1", "10.0.0.1", "master", "-", "", "2",
			"hs9a 10.0.0.9:6379@16379 handshake - 0 1 0 disconnected\n")
		p2 := splitTestNode("p2", "10.0.0.2", "master", "-", "", "2",
			"hs9b 10.0.0.9:6379@16379 handshake - 0 1 0 disconnected\n")
		state := &ClusterState{PendingNodes: []*NodeState{p9, p1, p2}}
		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges)
		assert.Equal(t, 2, report.HandshakesInProgress)
	})

	t.Run("refuses to auto-merge partitions with overlapping slot ownership", func(t *testing.T) {
		p0a := splitTestNode("p0a", "10.0.0.1", "master", "-", "0-8191", "1")
		p0b := splitTestNode("p0b", "10.0.0.2", "master", "-", "0-8191", "1")
		p1 := splitTestNode("p1", "10.0.0.3", "master", "-", "8192-16383", "1")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s0a", PrimaryId: "p0a", Slots: p0a.GetSlots(), Nodes: []*NodeState{p0a}},
			{Id: "s0b", PrimaryId: "p0b", Slots: p0b.GetSlots(), Nodes: []*NodeState{p0b}},
			{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*NodeState{p1}},
		}}
		report := state.FindSplitPartitions()
		assert.Equal(t, 1, report.ConflictingPartitions)
		require.Len(t, report.Merges, 1)
		assert.Equal(t, "p0a", report.Merges[0].Anchor.Id)
		assert.Equal(t, "p1", report.Merges[0].Representative.Id)
	})

	t.Run("refuses to merge a slot-owning partition overlapping a dead primary followed by replicas", func(t *testing.T) {
		r0 := splitTestNode("r0", "10.0.0.1", "slave", "p0-dead", "", "2",
			"p0-dead 10.0.9.1:6379@16379 master,fail - 0 0 1 disconnected 0-16383\n")
		p0New := splitTestNode("p0-new", "10.0.0.2", "master", "-", "0-16383", "1")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "s0", Nodes: []*NodeState{r0}},
			{Id: "s0-new", PrimaryId: "p0-new", Slots: p0New.GetSlots(), Nodes: []*NodeState{p0New}},
		}}
		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges)
		assert.Equal(t, 1, report.ConflictingPartitions)
	})

	t.Run("reserves slots of an in-flight handshake across retry passes", func(t *testing.T) {
		// Three primaries ordered A < B < C: A owns 0-8191, while B and C both
		// own 8192-16383.
		// Pass 1: queues A-B and rejects C as conflicting.
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-8191", "1")
		pB := splitTestNode("pB", "10.0.0.2", "master", "-", "8192-16383", "1")
		pC := splitTestNode("pC", "10.0.0.3", "master", "-", "8192-16383", "1")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}},
			{Id: "sB", PrimaryId: "pB", Slots: pB.GetSlots(), Nodes: []*NodeState{pB}},
			{Id: "sC", PrimaryId: "pC", Slots: pC.GetSlots(), Nodes: []*NodeState{pC}},
		}}
		pass1 := state.FindSplitPartitions()
		require.Len(t, pass1.Merges, 1)
		assert.Equal(t, "pA", pass1.Merges[0].Anchor.Id)
		assert.Equal(t, "pB", pass1.Merges[0].Representative.Id)
		assert.Equal(t, 1, pass1.ConflictingPartitions)

		// Pass 2: A-B handshake is still pending. B's slots must stay reserved
		// so C is still rejected rather than also merging into A.
		pA2 := splitTestNode("pA", "10.0.0.1", "master", "-", "0-8191", "2",
			"hs-b 10.0.0.2:6379@16379 handshake - 0 1 0 disconnected\n")
		pB2 := splitTestNode("pB", "10.0.0.2", "master", "-", "8192-16383", "2",
			"hs-a 10.0.0.1:6379@16379 handshake - 0 1 0 disconnected\n")
		state2 := &ClusterState{Shards: []*ShardState{
			{Id: "sA", PrimaryId: "pA", Slots: pA2.GetSlots(), Nodes: []*NodeState{pA2}},
			{Id: "sB", PrimaryId: "pB", Slots: pB2.GetSlots(), Nodes: []*NodeState{pB2}},
			{Id: "sC", PrimaryId: "pC", Slots: pC.GetSlots(), Nodes: []*NodeState{pC}},
		}}
		pass2 := state2.FindSplitPartitions()
		assert.Empty(t, pass2.Merges, "must not admit conflicting owner pC while pB is joining pA")
		assert.Equal(t, 1, pass2.HandshakesInProgress)
		assert.Equal(t, 1, pass2.ConflictingPartitions)
	})

	t.Run("does not merge a partition that is handshaking with an owner overlapping the anchor", func(t *testing.T) {
		// Anchor A owns 0-9999, B owns 10000-16383, and C owns 0-3999 (overlapping A)
		// with an active handshake to B. Merging B into A while C->B is in flight
		// would transitively join overlapping owners A and C once C->B completes.
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-9999", "1")
		pB := splitTestNode("pB", "10.0.0.2", "master", "-", "10000-16383", "1")
		pC := splitTestNode("pC", "10.0.0.3", "master", "-", "0-3999", "2",
			"hs-b 10.0.0.2:6379@16379 handshake - 0 1 0 disconnected\n")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}},
			{Id: "sB", PrimaryId: "pB", Slots: pB.GetSlots(), Nodes: []*NodeState{pB}},
			{Id: "sC", PrimaryId: "pC", Slots: pC.GetSlots(), Nodes: []*NodeState{pC}},
		}}
		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges, "must not merge B into A while overlapping owner C is handshaking with B")
		assert.Positive(t, report.HandshakesInProgress)
		assert.Equal(t, 2, report.ConflictingPartitions)
	})

	t.Run("counts an in-flight handshake to anchor as conflicting when its slots overlap the anchor", func(t *testing.T) {
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-9999", "2",
			"hs-c 10.0.0.3:6379@16379 handshake - 0 1 0 disconnected\n")
		pC := splitTestNode("pC", "10.0.0.3", "master", "-", "0-3999", "1")
		state := &ClusterState{Shards: []*ShardState{
			{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}},
			{Id: "sC", PrimaryId: "pC", Slots: pC.GetSlots(), Nodes: []*NodeState{pC}},
		}}
		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges)
		assert.Equal(t, 1, report.HandshakesInProgress)
		assert.Equal(t, 1, report.ConflictingPartitions)
	})

	t.Run("merges two cut-off pending nodes that only share a dead MEET target with the cluster", func(t *testing.T) {
		// Variant from #743 review: pNew and rNew were MEETed to deadTarget in
		// one batch; deadTarget gossiped them to each other and died before
		// gossiping them to the cluster. Both partitions list deadTarget as
		// failing, so deadTarget must not bridge them into one component.
		p0 := splitTestNode("p0", "10.0.0.1", "master", "-", "0-8191", "3",
			"p1 10.0.0.2:6379@16379 master - 0 0 2 connected 8192-16383\n",
			"dead-target 10.0.0.9:6379@16379 master,fail - 0 0 3 disconnected\n")
		p1 := splitTestNode("p1", "10.0.0.2", "master", "-", "8192-16383", "3",
			"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n",
			"dead-target 10.0.0.9:6379@16379 master,fail - 0 0 3 disconnected\n")
		pNew := splitTestNode("p-new", "10.0.1.1", "master", "-", "", "3",
			"r-new 10.0.1.2:6379@16379 master - 0 0 5 connected\n",
			"dead-target 10.0.0.9:6379@16379 master,fail? - 0 0 3 disconnected\n")
		rNew := splitTestNode("r-new", "10.0.1.2", "master", "-", "", "3",
			"p-new 10.0.1.1:6379@16379 master - 0 0 4 connected\n",
			"dead-target 10.0.0.9:6379@16379 master,fail? - 0 0 3 disconnected\n")

		state := &ClusterState{
			Shards: []*ShardState{
				{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*NodeState{p0}},
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*NodeState{p1}},
			},
			PendingNodes: []*NodeState{pNew, rNew},
		}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2", "10.0.1.1", "10.0.1.2")

		report := state.FindSplitPartitions()
		assert.Zero(t, report.ConflictingPartitions)
		assert.Zero(t, report.ExternalPeerPartitions)
		require.Len(t, report.Merges, 1)
		assert.Equal(t, "p0", report.Merges[0].Anchor.Id)
		assert.Equal(t, "p-new", report.Merges[0].Representative.Id)
	})

	t.Run("merges cut-off pending nodes that still list stale slots of a dead MEET target after failover", func(t *testing.T) {
		// pNew and rNew learned each other from dead-target (which owned 0-8191)
		// before dead-target died and its replica r0 took over 0-8191 in the
		// main cluster. Neither pNew nor rNew owns slots or follows dead-target,
		// so dead-target's stale failing slot claim must not block recovery.
		r0 := splitTestNode("r0", "10.0.0.1", "master", "-", "0-8191", "3",
			"p1 10.0.0.2:6379@16379 master - 0 0 2 connected 8192-16383\n",
			"dead-target 10.0.0.9:6379@16379 master,fail - 0 0 1 disconnected\n")
		p1 := splitTestNode("p1", "10.0.0.2", "master", "-", "8192-16383", "3",
			"r0 10.0.0.1:6379@16379 master - 0 0 4 connected 0-8191\n",
			"dead-target 10.0.0.9:6379@16379 master,fail - 0 0 1 disconnected\n")
		pNew := splitTestNode("p-new", "10.0.1.1", "master", "-", "", "3",
			"r-new 10.0.1.2:6379@16379 master - 0 0 5 connected\n",
			"dead-target 10.0.0.9:6379@16379 master,fail? - 0 0 1 disconnected 0-8191\n")
		rNew := splitTestNode("r-new", "10.0.1.2", "master", "-", "", "3",
			"p-new 10.0.1.1:6379@16379 master - 0 0 4 connected\n",
			"dead-target 10.0.0.9:6379@16379 master,fail? - 0 0 1 disconnected 0-8191\n")

		state := &ClusterState{
			Shards: []*ShardState{
				{Id: "s0", PrimaryId: "r0", Slots: r0.GetSlots(), Nodes: []*NodeState{r0}},
				{Id: "s1", PrimaryId: "p1", Slots: p1.GetSlots(), Nodes: []*NodeState{p1}},
			},
			PendingNodes: []*NodeState{pNew, rNew},
		}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2", "10.0.1.1", "10.0.1.2")

		report := state.FindSplitPartitions()
		assert.Zero(t, report.ConflictingPartitions, "stale failing slots of an unfollowed dead peer must not block merge")
		assert.Zero(t, report.ExternalPeerPartitions)
		require.Len(t, report.Merges, 1)
		assert.Equal(t, "p1", report.Merges[0].Anchor.Id)
		assert.Equal(t, "p-new", report.Merges[0].Representative.Id)
	})

	t.Run("does not merge a conflicting owner when a failing primary missed this scrape at a current target address", func(t *testing.T) {
		// Primary A lists P (at 10.0.0.2, still a current target address) as
		// master,fail? owning 8192-16383, and P missed this scrape (e.g.
		// CLUSTER INFO failed). Separate B claims 8192-16383. P's slots must
		// stay protected while 10.0.0.2 has not answered under a replacement ID.
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-8191", "2",
			"pP 10.0.0.2:6379@16379 master,fail? - 0 0 2 disconnected 8192-16383\n")
		pB := splitTestNode("pB", "10.0.0.3", "master", "-", "8192-16383", "1")

		state := &ClusterState{Shards: []*ShardState{
			{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}},
			{Id: "sB", PrimaryId: "pB", Slots: pB.GetSlots(), Nodes: []*NodeState{pB}},
		}}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2", "10.0.0.3")

		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges, "must not merge conflicting owner B while unscraped target P may still serve 8192-16383")
		assert.Equal(t, 1, report.ConflictingPartitions)

		// Once a replacement pod answers at 10.0.0.2 with a new ID, P's stale
		// entry no longer blocks non-overlapping recovery.
		pReplacement := splitTestNode("pRepl", "10.0.0.2", "master", "-", "", "1")
		state.PendingNodes = []*NodeState{pReplacement}
		report = state.FindSplitPartitions()
		assert.Zero(t, report.ConflictingPartitions)
		require.Len(t, report.Merges, 2)
	})

	t.Run("does not merge a partition attached to an active external peer until that peer fails", func(t *testing.T) {
		p0 := splitTestNode("p0", "10.0.0.1", "master", "-", "0-16383", "1")
		pStray := splitTestNode("p-new", "10.0.1.1", "master", "-", "", "2",
			"stray-ext 10.99.0.1:6379@16379 master - 0 0 9 connected\n")

		state := &ClusterState{
			Shards:       []*ShardState{{Id: "s0", PrimaryId: "p0", Slots: p0.GetSlots(), Nodes: []*NodeState{p0}}},
			PendingNodes: []*NodeState{pStray},
		}
		state.SetTargetsForTesting("10.0.0.1", "10.0.1.1")

		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges, "must not pull an active external cluster into this cluster")
		assert.Equal(t, 1, report.ExternalPeerPartitions)

		// Once the external peer stops answering (fail?), p-new is safe to recover.
		pStray.SetClusterNodesForTesting(
			"p-new 10.0.1.1:6379@16379 myself,master - 0 0 1 connected\n" +
				"stray-ext 10.99.0.1:6379@16379 master,fail? - 0 0 9 disconnected\n")
		report = state.FindSplitPartitions()
		assert.Zero(t, report.ExternalPeerPartitions)
		require.Len(t, report.Merges, 1)
		assert.Equal(t, "p0", report.Merges[0].Anchor.Id)
		assert.Equal(t, "p-new", report.Merges[0].Representative.Id)
	})

	t.Run("does not merge partitions when the slot-owning anchor has an active external peer", func(t *testing.T) {
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-9999", "2",
			"stray-ext 10.99.0.1:6379@16379 master - 0 0 9 connected\n")
		pB := splitTestNode("pB", "10.0.0.2", "master", "-", "10000-16383", "1")

		state := &ClusterState{Shards: []*ShardState{
			{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}},
			{Id: "sB", PrimaryId: "pB", Slots: pB.GetSlots(), Nodes: []*NodeState{pB}},
		}}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2")

		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges, "must not join pB to an anchor linked to an active external peer")
		assert.Equal(t, 1, report.ExternalPeerPartitions)
	})

	t.Run("does not merge partitions when the anchor is handshaking with a partition that has an active external peer", func(t *testing.T) {
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-9999", "2",
			"hs-h 10.0.0.3:6379@16379 handshake - 0 1 0 disconnected\n")
		pB := splitTestNode("pB", "10.0.0.2", "master", "-", "10000-16383", "1")
		pH := splitTestNode("pH", "10.0.0.3", "master", "-", "", "2",
			"stray-ext 10.99.0.1:6379@16379 master - 0 0 9 connected\n")

		state := &ClusterState{
			Shards: []*ShardState{
				{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}},
				{Id: "sB", PrimaryId: "pB", Slots: pB.GetSlots(), Nodes: []*NodeState{pB}},
			},
			PendingNodes: []*NodeState{pH},
		}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2", "10.0.0.3")

		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges, "must not join pB to pA while pA is handshaking with externally linked pH")
		assert.Equal(t, 1, report.HandshakesInProgress)
		assert.Equal(t, 1, report.ExternalPeerPartitions)
	})

	t.Run("preserves dead primary slots when an unscraped replica at a current target follows it", func(t *testing.T) {
		// pA owns 0-8191. Partition B has a pending node pB whose table lists a
		// dead primary deadP (old IP 10.0.0.99, no longer a target) claiming
		// 0-8191 AND an unscraped replica repB at current target 10.0.0.3 that
		// still follows deadP. Because repB may reconnect and be promoted with
		// deadP's slots, partition B must keep deadP's slots protected and
		// refuse to merge with pA.
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-8191", "1")
		pB := splitTestNode("pB", "10.0.0.2", "master", "-", "", "3",
			"deadP 10.0.0.99:6379@16379 master,fail - 0 0 2 disconnected 0-8191\n",
			"repB 10.0.0.3:6379@16379 slave,fail deadP 0 0 2 disconnected\n")

		state := &ClusterState{
			Shards:       []*ShardState{{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}}},
			PendingNodes: []*NodeState{pB},
		}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2", "10.0.0.3")

		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges, "unscraped replica at current target must keep its dead primary's slots protected")
		assert.Equal(t, 1, report.ConflictingPartitions)

		// Once 10.0.0.3 is no longer a target, deadP's stale slots are dropped and pB merges cleanly.
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2")
		report = state.FindSplitPartitions()
		require.Len(t, report.Merges, 1)
		assert.Zero(t, report.ConflictingPartitions)
	})

	t.Run("treats a node that answered CLUSTER MYID on a new IP as internal, not external", func(t *testing.T) {
		// pMoved restarted on 10.0.0.9, answered CLUSTER MYID, and failed
		// CLUSTER INFO. pA's stale table still lists pMoved at old IP 10.0.0.99
		// (outside targets). Because pMoved answered this pass, it must not
		// block merging pB into pA as an external peer.
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-8191", "2",
			"pMoved 10.0.0.99:6379@16379 master - 0 0 2 connected\n")
		pB := splitTestNode("pB", "10.0.0.2", "master", "-", "8192-16383", "1")

		state := &ClusterState{Shards: []*ShardState{
			{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}},
			{Id: "sB", PrimaryId: "pB", Slots: pB.GetSlots(), Nodes: []*NodeState{pB}},
		}}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2", "10.0.0.9")
		state.NoteIncompleteForTesting("10.0.0.9", "pMoved", "CLUSTER INFO")

		assert.False(t, state.HasExternalPeer(pA))
		report := state.FindSplitPartitions()
		assert.Zero(t, report.ExternalPeerPartitions)
		require.Len(t, report.Merges, 1)
	})

	t.Run("preserves slots of a primary that answered CLUSTER MYID before failing CLUSTER INFO", func(t *testing.T) {
		// pHeld owns 0-8191 on its own CLUSTER NODES reply before CLUSTER INFO
		// failed, while pA lists pHeld at an old IP without slots yet (or as
		// master,fail?). Merging pA with pB (also claiming 0-8191) must be
		// refused as a slot conflict.
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "", "2",
			"pHeld 10.0.0.99:6379@16379 master,fail? - 0 0 2 disconnected\n")
		pB := splitTestNode("pB", "10.0.0.2", "master", "-", "0-8191", "1")

		state := &ClusterState{
			Shards:       []*ShardState{{Id: "sB", PrimaryId: "pB", Slots: pB.GetSlots(), Nodes: []*NodeState{pB}}},
			PendingNodes: []*NodeState{pA},
		}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2", "10.0.0.9")
		state.NoteIncompleteForTesting("10.0.0.9", "pHeld", "CLUSTER INFO", SlotsRange{Start: 0, End: 8191})

		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges, "must preserve slots reported by an answered incomplete primary")
		assert.Equal(t, 1, report.ConflictingPartitions)
	})

	t.Run("defers merge when a partition has an active handshake to an incomplete scrape target", func(t *testing.T) {
		// pA owns 0-8191, pB is slot-less and handshaking with pC (10.0.0.3),
		// and pC also owns 0-8191 but failed CLUSTER INFO. Because pC's state
		// was dropped from this pass, pB must not be merged into pA while the
		// pB-pC handshake is in flight.
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-8191", "1")
		pB := splitTestNode("pB", "10.0.0.2", "master", "-", "", "2",
			"hs-c 10.0.0.3:6379@16379 handshake - 0 1 0 disconnected\n")

		state := &ClusterState{
			Shards:       []*ShardState{{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}}},
			PendingNodes: []*NodeState{pB},
		}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2", "10.0.0.3")
		state.NoteIncompleteForTesting("10.0.0.3", "pC", "CLUSTER INFO", SlotsRange{Start: 0, End: 8191})

		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges, "must defer merge while pB is handshaking with an incomplete scrape target")
		assert.Equal(t, 1, report.HandshakesInProgress)
		assert.Zero(t, report.ConflictingPartitions)
	})

	t.Run("defers merge when the anchor has an active handshake to an incomplete scrape target", func(t *testing.T) {
		// Anchor pA is handshaking with incomplete pC (10.0.0.3), whose slots
		// are unknown. pB must wait before merging into pA.
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-8191", "2",
			"hs-c 10.0.0.3:6379@16379 handshake - 0 1 0 disconnected\n")
		pB := splitTestNode("pB", "10.0.0.2", "master", "-", "8192-16383", "1")

		state := &ClusterState{Shards: []*ShardState{
			{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}},
			{Id: "sB", PrimaryId: "pB", Slots: pB.GetSlots(), Nodes: []*NodeState{pB}},
		}}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2", "10.0.0.3")
		state.NoteIncompleteForTesting("10.0.0.3", "", FailedConnection)

		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges, "must defer merge while anchor is handshaking with an incomplete scrape target")
		assert.Equal(t, 1, report.HandshakesInProgress)
	})

	t.Run("counts each partition in a handshake group blocked by an external peer", func(t *testing.T) {
		// Anchor pA has an active external peer. pB and pC are handshaking with
		// each other, so both partitions in {pB, pC} are blocked by the
		// external peer (ExternalPeerPartitions == 2, matching the count if
		// they were not handshaking with each other).
		pA := splitTestNode("pA", "10.0.0.1", "master", "-", "0-8191", "2",
			"stray-ext 10.99.0.1:6379@16379 master - 0 0 9 connected\n")
		pB := splitTestNode("pB", "10.0.0.2", "master", "-", "8192-12000", "2",
			"hs-c 10.0.0.3:6379@16379 handshake - 0 1 0 disconnected\n")
		pC := splitTestNode("pC", "10.0.0.3", "master", "-", "12001-16383", "1")

		state := &ClusterState{Shards: []*ShardState{
			{Id: "sA", PrimaryId: "pA", Slots: pA.GetSlots(), Nodes: []*NodeState{pA}},
			{Id: "sB", PrimaryId: "pB", Slots: pB.GetSlots(), Nodes: []*NodeState{pB}},
			{Id: "sC", PrimaryId: "pC", Slots: pC.GetSlots(), Nodes: []*NodeState{pC}},
		}}
		state.SetTargetsForTesting("10.0.0.1", "10.0.0.2", "10.0.0.3")

		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges)
		assert.Equal(t, 2, report.HandshakesInProgress)
		assert.Equal(t, 2, report.ExternalPeerPartitions)
		assert.Zero(t, report.ConflictingPartitions)
	})

	t.Run("ignores nodes without parsed CLUSTER NODES tables", func(t *testing.T) {
		p0 := &NodeState{Id: "p0", Address: "10.0.0.1", Flags: FlagMaster}
		p1 := &NodeState{Id: "p1", Address: "10.0.0.2", Flags: FlagMaster}
		state := &ClusterState{PendingNodes: []*NodeState{p0, p1}}
		report := state.FindSplitPartitions()
		assert.Empty(t, report.Merges)
	})
}
