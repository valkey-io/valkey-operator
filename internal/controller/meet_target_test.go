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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/tools/events"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// meetTestNode builds a node as the scraper would: its CLUSTER NODES output is
// its own line, flagged myself, then the peer lines, and Flags copies its own.
func meetTestNode(id, addr, flags, primary, slots string, peers ...string) *valkey.NodeState {
	n := &valkey.NodeState{Id: id, Address: addr}
	n.SetClusterNodesForTesting(id + " " + addr + ":6379@16379 myself," + flags + " " + primary +
		" 0 0 1 connected " + slots + "\n" + strings.Join(peers, ""))
	n.Flags = n.Myself().Flags
	return n
}

func TestFindMeetTarget(t *testing.T) {
	// Node IDs name the node's role and shard: p1 and r1 are shard 1's primary
	// and replica, with a suffix for their state; iso-* are isolated nodes.
	isolatedA := &valkey.NodeState{Id: "iso-a", Address: "10.0.1.1", ClusterInfo: map[string]string{"cluster_known_nodes": "1"}}
	isolatedB := &valkey.NodeState{Id: "iso-b", Address: "10.0.1.2", ClusterInfo: map[string]string{"cluster_known_nodes": "1"}}
	isolated := []*valkey.NodeState{isolatedA, isolatedB}

	t.Run("prefers a reachable slot-owning primary over the shard's other members", func(t *testing.T) {
		r1 := meetTestNode("r1", "10.0.0.1", "slave", "p1", "")
		p1 := meetTestNode("p1", "10.0.0.2", "master", "-", "0-16383")
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{
			{Id: "s1", PrimaryId: "p1", Nodes: []*valkey.NodeState{r1, p1}},
		}}
		got := findMeetTarget(state, isolated)
		require.NotNil(t, got)
		assert.Equal(t, "p1", got.Id)
	})

	t.Run("skips a primary that a peer reports failed", func(t *testing.T) {
		// p2 and p3 are the quorum that marked p1 failed. A fail flag in any
		// node's view is enough to skip it.
		p1 := meetTestNode("p1-failed", "10.0.0.1", "master", "-", "0-5460")
		p2 := meetTestNode("p2", "10.0.0.2", "master", "-", "5461-10922",
			"p1-failed 10.0.0.1:6379@16379 master,fail - 0 0 1 connected 0-5460\n")
		p3 := meetTestNode("p3", "10.0.0.3", "master", "-", "10923-16383")
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{
			{Id: "s1", PrimaryId: "p1-failed", Nodes: []*valkey.NodeState{p1}},
			{Id: "s2", PrimaryId: "p2", Nodes: []*valkey.NodeState{p2}},
			{Id: "s3", PrimaryId: "p3", Nodes: []*valkey.NodeState{p3}},
		}}
		got := findMeetTarget(state, isolated)
		require.NotNil(t, got)
		assert.Equal(t, "p2", got.Id)
	})

	t.Run("uses the only primary when one replica reports it fail?", func(t *testing.T) {
		// A replica cut off from the bus marks every peer fail?. Only
		// slot-owning primaries vote on a failure, so its report alone must
		// not rule out the primary that is serving every slot.
		p1PFail := "p1 10.0.0.1:6379@16379 master,fail? - 0 0 1 connected 0-16383\n"
		p1 := meetTestNode("p1", "10.0.0.1", "master", "-", "0-16383")
		r1 := meetTestNode("r1", "10.0.0.2", "slave", "p1", "", p1PFail)
		r1.ClusterInfo = map[string]string{"cluster_size": "1"}
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{
			{Id: "s1", PrimaryId: "p1", Nodes: []*valkey.NodeState{r1, p1}},
		}}
		got := findMeetTarget(state, isolated)
		require.NotNil(t, got)
		assert.Equal(t, "p1", got.Id)
	})

	t.Run("skips a primary that a majority of primaries report fail?", func(t *testing.T) {
		// Two of three slot-owning primaries report p1 fail?, the majority
		// Valkey needs to mark it failed.
		p1PFail := "p1 10.0.0.1:6379@16379 master,fail? - 0 0 1 connected 0-5460\n"
		p1 := meetTestNode("p1", "10.0.0.1", "master", "-", "0-5460")
		p2 := meetTestNode("p2", "10.0.0.2", "master", "-", "5461-10922", p1PFail)
		p3 := meetTestNode("p3", "10.0.0.3", "master", "-", "10923-16383", p1PFail)
		p2.ClusterInfo = map[string]string{"cluster_size": "3"}
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{
			{Id: "s1", PrimaryId: "p1", Nodes: []*valkey.NodeState{p1}},
			{Id: "s2", PrimaryId: "p2", Nodes: []*valkey.NodeState{p2}},
			{Id: "s3", PrimaryId: "p3", Nodes: []*valkey.NodeState{p3}},
		}}
		got := findMeetTarget(state, isolated)
		require.NotNil(t, got)
		assert.Equal(t, "p2", got.Id)
	})

	t.Run("uses a replica when every primary is down", func(t *testing.T) {
		// All primaries were deleted at once: each shard has only its replica
		// left, and the recreated primaries are isolated. They must join the
		// existing cluster, not form a new one around an isolated seed. With
		// no reachable primary the scrape leaves each shard's PrimaryId empty.
		r2 := meetTestNode("r2", "10.0.0.2", "slave", "p2-dead", "")
		r1 := meetTestNode("r1", "10.0.0.1", "slave", "p1-dead", "")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "s1", Nodes: []*valkey.NodeState{r1}},
				{Id: "s2", Nodes: []*valkey.NodeState{r2}},
			},
			PendingNodes: isolated,
		}
		got := findMeetTarget(state, isolated)
		require.NotNil(t, got)
		assert.Equal(t, "r1", got.Id)
	})

	t.Run("prefers a replica that no peer reports failed", func(t *testing.T) {
		// r1a comes first but its shard peer reports it failed. With p1 gone
		// no primary is left to vote, so the flag dates from before the loss.
		r1a := meetTestNode("r1a-failed", "10.0.0.1", "slave", "p1-dead", "")
		r1b := meetTestNode("r1b", "10.0.0.2", "slave", "p1-dead", "",
			"r1a-failed 10.0.0.1:6379@16379 slave,fail p1-dead 0 0 1 connected\n")
		state := &valkey.ClusterState{
			Shards:       []*valkey.ShardState{{Id: "s1", Nodes: []*valkey.NodeState{r1a, r1b}}},
			PendingNodes: isolated,
		}
		got := findMeetTarget(state, isolated)
		require.NotNil(t, got)
		assert.Equal(t, "r1b", got.Id)
	})

	t.Run("uses a shard member that a peer reports failed rather than an isolated seed", func(t *testing.T) {
		// Each replica reports the other failed, flags set before p1 was lost,
		// but both still belong to the existing cluster.
		r1a := meetTestNode("r1a", "10.0.0.1", "slave", "p1-dead", "",
			"r1b 10.0.0.2:6379@16379 slave,fail p1-dead 0 0 1 connected\n")
		r1b := meetTestNode("r1b", "10.0.0.2", "slave", "p1-dead", "",
			"r1a 10.0.0.1:6379@16379 slave,fail p1-dead 0 0 1 connected\n")
		state := &valkey.ClusterState{
			Shards:       []*valkey.ShardState{{Id: "s1", Nodes: []*valkey.NodeState{r1b, r1a}}},
			PendingNodes: isolated,
		}
		got := findMeetTarget(state, isolated)
		require.NotNil(t, got)
		assert.Equal(t, "r1b", got.Id)
	})

	t.Run("prefers a slot-owning primary over a slotless one in an earlier shard", func(t *testing.T) {
		p1 := meetTestNode("p1-slotless", "10.0.0.1", "master", "-", "")
		p2 := meetTestNode("p2", "10.0.0.2", "master", "-", "0-16383")
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{
			{Id: "s1", PrimaryId: "p1-slotless", Nodes: []*valkey.NodeState{p1}},
			{Id: "s2", PrimaryId: "p2", Nodes: []*valkey.NodeState{p2}},
		}}
		got := findMeetTarget(state, isolated)
		require.NotNil(t, got)
		assert.Equal(t, "p2", got.Id)
	})

	t.Run("uses a drained primary that owns no slots", func(t *testing.T) {
		p1 := meetTestNode("p1-drained", "10.0.0.1", "master", "-", "")
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{
			{Id: "s1", PrimaryId: "p1-drained", Nodes: []*valkey.NodeState{p1}},
		}}
		got := findMeetTarget(state, isolated)
		require.NotNil(t, got)
		assert.Equal(t, "p1-drained", got.Id)
	})

	t.Run("falls back to a non-isolated pending node", func(t *testing.T) {
		pending := &valkey.NodeState{Id: "pending", Address: "10.0.0.5", ClusterInfo: map[string]string{"cluster_known_nodes": "3"}}
		state := &valkey.ClusterState{PendingNodes: []*valkey.NodeState{isolatedA, pending}}
		got := findMeetTarget(state, []*valkey.NodeState{isolatedA})
		require.NotNil(t, got)
		assert.Equal(t, "pending", got.Id)
	})

	t.Run("seeds from the first isolated node when no cluster exists yet", func(t *testing.T) {
		state := &valkey.ClusterState{PendingNodes: isolated}
		got := findMeetTarget(state, isolated)
		require.NotNil(t, got)
		assert.Equal(t, "iso-a", got.Id)
	})
}

// TestHealStaleAddressPeers: p1 answers at 10.0.0.2 while p0, p2 and p3 may
// still list it elsewhere. Viewers that flag the entry fail? or fail share one
// MEET per pass, since gossip from the node that got it carries the new
// address to them. Every other stale entry gets its own MEET.
func TestHealStaleAddressPeers(t *testing.T) {
	const (
		current = "p1 10.0.0.2:6379@16379 master - 0 0 2 connected 4096-8191\n"
		old     = "p1 10.0.9.9:6379@16379 master - 0 0 2 connected 4096-8191\n"
		pfail   = "p1 10.0.9.9:6379@16379 master,fail? - 0 0 2 connected 4096-8191\n"
		fail    = "p1 10.0.9.9:6379@16379 master,fail - 0 0 2 connected 4096-8191\n"
		// Valkey 9 also flags a noaddr entry fail; Valkey 8 does not.
		noaddr     = "p1 :0@0 master,noaddr - 0 0 2 connected 4096-8191\n"
		noaddrFail = "p1 :0@0 master,fail,noaddr - 0 0 2 connected 4096-8191\n"
	)
	for name, tc := range map[string]struct {
		p1      [3]string // how p0, p2 and p3 list p1
		refused [3]bool   // viewers that answer CLUSTER MEET with an error
		met     [3]bool   // viewers sent CLUSTER MEET
		healed  int
	}{
		"viewers that flag p1 share one MEET": {
			p1: [3]string{pfail, fail, pfail}, met: [3]bool{true, false, false}, healed: 1,
		},
		"each viewer with an unflagged entry gets its own MEET": {
			p1: [3]string{old, old, old}, met: [3]bool{true, true, true}, healed: 3,
		},
		"a flagged viewer shares the MEET an unflagged one got": {
			p1: [3]string{old, pfail, current}, met: [3]bool{true, false, false}, healed: 1,
		},
		"an unflagged viewer gets its own MEET after a flagged one": {
			p1: [3]string{pfail, old, fail}, met: [3]bool{true, true, false}, healed: 2,
		},
		"noaddr entries without fail, as Valkey 8 lists them, each get a MEET": {
			p1: [3]string{noaddr, noaddr, current}, met: [3]bool{true, true, false}, healed: 2,
		},
		"noaddr entries that Valkey 9 also flags fail share one MEET": {
			p1: [3]string{noaddrFail, noaddrFail, current}, met: [3]bool{true, false, false}, healed: 1,
		},
		"a refused MEET leaves p1 to the next viewer that flags it": {
			p1: [3]string{pfail, pfail, pfail}, refused: [3]bool{true, false, false}, met: [3]bool{true, true, false}, healed: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			p1 := meetTestNode("p1", "10.0.0.2", "master", "-", "4096-8191")
			p1.Port = DefaultPort
			state := &valkey.ClusterState{Shards: []*valkey.ShardState{{Id: "s1", PrimaryId: "p1", Nodes: []*valkey.NodeState{p1}}}}
			ids := [3]string{"p0", "p2", "p3"}
			addrs := [3]string{"10.0.0.1", "10.0.0.3", "10.0.0.4"}
			slots := [3]string{"0-4095", "8192-12287", "12288-16383"}
			var clients [3]*takeoverClient
			for i, id := range ids {
				clients[i] = &takeoverClient{}
				if tc.refused[i] {
					clients[i].err = errors.New("LOADING Valkey is loading the dataset in memory")
				}
				viewer := meetTestNode(id, addrs[i], "master", "-", slots[i], tc.p1[i])
				viewer.Client = clients[i]
				state.Shards = append(state.Shards, &valkey.ShardState{Id: "s-" + id, PrimaryId: id, Nodes: []*valkey.NodeState{viewer}})
			}

			r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10)}
			healed, stale := r.healStaleAddressPeers(context.Background(), &valkeyiov1alpha1.ValkeyCluster{}, state)
			assert.True(t, stale)
			assert.Equal(t, tc.healed, healed)
			for i, c := range clients {
				var want []string
				if tc.met[i] {
					want = []string{"CLUSTER MEET 10.0.0.2 6379"}
				}
				assert.Equal(t, want, c.commands, ids[i])
			}
		})
	}
}

// TestHealStaleAddressPeersWaitsForLoads: p0 lists its replica r0 at an old
// address. A loading server answers CLUSTER MEET with LOADING, and one with no
// primary, as a replica is while it loads at startup, accepts no cluster bus
// connection, so the MEET waits for the load. A replica loading the data its
// primary sent accepts the connection.
func TestHealStaleAddressPeersWaitsForLoads(t *testing.T) {
	for name, tc := range map[string]struct {
		viewer, target map[string]string // the INFO of p0 and of r0
		met            bool
	}{
		"p0 loading":                       {viewer: map[string]string{"loading": "1"}},
		"r0 loading at startup":            {target: map[string]string{"loading": "1", "role": "master"}},
		"r0 loading what its primary sent": {target: map[string]string{"loading": "1", "role": "slave"}, met: true},
		"both done loading": {viewer: map[string]string{"loading": "0"},
			target: map[string]string{"loading": "0", "role": "slave"}, met: true},
	} {
		t.Run(name, func(t *testing.T) {
			client := &takeoverClient{}
			p0 := meetTestNode("p0", "10.0.0.1", "master", "-", "0-16383", "r0 10.0.9.9:6379@16379 slave,fail? p0 0 0 1 connected\n")
			p0.Client, p0.Info = client, tc.viewer
			r0 := meetTestNode("r0", "10.0.0.2", "slave", "p0", "")
			r0.Port, r0.Info = DefaultPort, tc.target
			state := &valkey.ClusterState{Shards: []*valkey.ShardState{{Id: "s0", PrimaryId: "p0", Nodes: []*valkey.NodeState{p0, r0}}}}

			r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10)}
			healed, stale := r.healStaleAddressPeers(context.Background(), &valkeyiov1alpha1.ValkeyCluster{}, state)
			assert.True(t, stale, "a pair left for a later pass still holds Ready")
			var want []string
			if tc.met {
				want = []string{"CLUSTER MEET 10.0.0.2 6379"}
			}
			assert.Equal(t, want, client.commands)
			assert.Equal(t, len(want), healed)
		})
	}
}

// TestReportStaleAddressHoldNamesAnnouncedClientKeys: the client address that
// a stored spec.config announces for the pods' IP family replaces each
// member's pod IP in every table, where no MEET changes it, so Progressing
// names that key, and not the other family's.
func TestReportStaleAddressHoldNamesAnnouncedClientKeys(t *testing.T) {
	ipv4 := map[string]string{"cluster-announce-client-ipv4": "203.0.113.7"}
	ipv6 := map[string]string{"cluster-announce-client-ipv6": "2001:db8::7"}
	both := map[string]string{"cluster-announce-client-ipv4": "203.0.113.7", "cluster-announce-client-ipv6": "2001:db8::7"}
	for name, tc := range map[string]struct {
		podIP  string
		config map[string]string
		named  string // the key Progressing names
	}{
		"no client announce key": {podIP: "10.0.0.1", config: map[string]string{"maxmemory": "1gb"}},
		"ipv4 on IPv4 pods":      {podIP: "10.0.0.1", config: ipv4, named: "cluster-announce-client-ipv4"},
		"ipv6 on IPv4 pods":      {podIP: "10.0.0.1", config: ipv6},
		"ipv4 on IPv6 pods":      {podIP: "fd00::1", config: ipv4},
		"both on IPv4 pods":      {podIP: "10.0.0.1", config: both, named: "cluster-announce-client-ipv4"},
		"both on IPv6 pods":      {podIP: "fd00::1", config: both, named: "cluster-announce-client-ipv6"},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Config: tc.config}}
			state := &valkey.ClusterState{Shards: []*valkey.ShardState{{Nodes: []*valkey.NodeState{{Address: tc.podIP}}}}}
			reportStaleAddressHold(cluster, state)
			progressing := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
			require.NotNil(t, progressing)
			if tc.named == "" {
				assert.Equal(t, "Re-introducing peers with changed addresses", progressing.Message)
				return
			}
			assert.Contains(t, progressing.Message, "Re-introducing peers with changed addresses; spec.config sets "+tc.named+": ")
		})
	}
}
