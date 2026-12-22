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
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unsafe"

	vclient "github.com/valkey-io/valkey-go"
	vmock "github.com/valkey-io/valkey-go/mock"
	"go.uber.org/mock/gomock"
)

func testNodeTable(raw string) []*ClusterNode {
	return parseNodeTable(raw, nil)
}

func TestNodePoolSharingAndIsolation(t *testing.T) {
	pool := newNodePool()

	// Lines differing only in pong-recv and link-state parse to the same
	// ClusterNode and share one entry.
	base := "aaa 10.0.0.1:6379@16379 master - 0 1700000001000 5 connected 0-5460\n"
	sameFields := "aaa 10.0.0.1:6379@16379 master - 0 1700000099999 5 disconnected 0-5460\n"

	t1 := parseNodeTable(base, pool)
	t2 := parseNodeTable(sameFields, pool)
	if len(t1) != 1 || len(t2) != 1 {
		t.Fatalf("expected 1 entry in each table, got %d and %d", len(t1), len(t2))
	}
	if t1[0] != t2[0] {
		t.Fatalf("lines differing only in ignored fields should share one *ClusterNode")
	}

	// Lines differing in any parsed field must not share an entry.
	distinct := []struct {
		name string
		line string
	}{
		{"myself flag", "aaa 10.0.0.1:6379@16379 myself,master - 0 1700000001000 5 connected 0-5460\n"},
		{"host", "aaa 10.0.0.2:6379@16379 master - 0 1700000001000 5 connected 0-5460\n"},
		{"fail? flag", "aaa 10.0.0.1:6379@16379 master,fail? - 0 1700000001000 5 connected 0-5460\n"},
		{"primary", "aaa 10.0.0.1:6379@16379 slave bbb 0 1700000001000 5 connected\n"},
		{"pingSent", "aaa 10.0.0.1:6379@16379 master - 1700000002100 1700000001000 5 connected 0-5460\n"},
		{"configEpoch", "aaa 10.0.0.1:6379@16379 master - 0 1700000001000 6 connected 0-5460\n"},
		{"slots", "aaa 10.0.0.1:6379@16379 master - 0 1700000001000 5 connected 0-5461\n"},
		{"migration marker", "aaa 10.0.0.1:6379@16379 master - 0 1700000001000 5 connected 0-5460 [5461->-bbb]\n"},
	}

	for _, tc := range distinct {
		t.Run(tc.name, func(t *testing.T) {
			got := parseNodeTable(tc.line, pool)
			if len(got) != 1 {
				t.Fatalf("expected 1 entry, got %d", len(got))
			}
			if got[0] == t1[0] {
				t.Fatalf("variant %q must not share *ClusterNode with base", tc.name)
			}
			want := ParseClusterNodes(tc.line)[0]
			if !reflect.DeepEqual(*got[0], want) {
				t.Fatalf("parsed mismatch: got %+v, want %+v", *got[0], want)
			}
		})
	}
}

func TestParseNodeTableMatchesParseClusterNodesEdgeCases(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"short and malformed lines", "too short\n\n   \nonly seven fields 1 2 3 4\n"},
		{"verbatim prefix and tabs", "txt:aaa\t10.0.0.1:6379@16379\tmyself,master\t-\t0\t0\t1\tconnected\t0-100\t[101->-bbb]\t[102-<-ccc]\r\n"},
		{"bad slot range keeps markers", "aaa 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-10 badrange [5461->-bbb] [not-a-marker]\n"},
		{"ipv6 and negative epoch", "aaa fd00::1:6379@16379 myself,master - 1700000000500 0 -3 connected 0-16383\n"},
		{"noaddr and handshake", "aaa :0@0 handshake,noaddr - 0 0 0 disconnected\n"},
	}

	pool := newNodePool()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := ParseClusterNodes(tc.raw)
			gotPtrs := parseNodeTable(tc.raw, pool)
			got := make([]ClusterNode, len(gotPtrs))
			for i, p := range gotPtrs {
				got[i] = *p
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, want)
			}
		})
	}
}

func TestNodePoolDoesNotRetainReplyBuffer(t *testing.T) {
	reply := strings.Repeat("a", 40) + " 10.244.1.2:6379@16379 myself,master - 1700000000000 1700000001000 7 connected 0-5460 [5461->-" + strings.Repeat("b", 40) + "]\n" +
		strings.Repeat("b", 40) + " 10.244.1.3:6379@16379 master - 0 1700000001000 7 connected 5462-10922 [5461-<-" + strings.Repeat("a", 40) + "]\n" +
		strings.Repeat("c", 40) + " 10.244.1.4:6379@16379 slave " + strings.Repeat("a", 40) + " 0 1700000001000 7 connected\n"
	reply = strings.Clone(reply)

	start := uintptr(unsafe.Pointer(unsafe.StringData(reply)))
	end := start + uintptr(len(reply))
	pointsIntoReply := func(s string) bool {
		if len(s) == 0 {
			return false
		}
		ptr := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		return ptr >= start && ptr < end
	}

	pool := newNodePool()
	entries := parseNodeTable(reply, pool)
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}

	for _, e := range entries {
		for field, s := range map[string]string{
			"Id":        e.Id,
			"Host":      e.Host,
			"PrimaryId": e.PrimaryId,
		} {
			if pointsIntoReply(s) {
				t.Fatalf("entry.%s points into reply buffer", field)
			}
		}
		for _, m := range e.Migrating {
			if pointsIntoReply(m.Peer) {
				t.Fatalf("entry.Migrating peer points into reply buffer")
			}
		}
		for _, m := range e.Importing {
			if pointsIntoReply(m.Peer) {
				t.Fatalf("entry.Importing peer points into reply buffer")
			}
		}
	}

	// Verify no pool map key retains the reply buffer either.
	for i := range pool.shards {
		pool.shards[i].mu.Lock()
		for k := range pool.shards[i].entries {
			for field, s := range map[string]string{
				"id":          k.id,
				"endpoint":    k.endpoint,
				"flags":       k.flags,
				"primary":     k.primary,
				"pingSent":    k.pingSent,
				"configEpoch": k.configEpoch,
				"slots":       k.slots,
			} {
				if pointsIntoReply(s) {
					pool.shards[i].mu.Unlock()
					t.Fatalf("pool key.%s points into reply buffer", field)
				}
			}
		}
		pool.shards[i].mu.Unlock()
	}
}

func TestNodePoolConcurrentSingleEntryPerLine(t *testing.T) {
	const (
		goroutines = 32
		lines      = 64
	)
	var b strings.Builder
	for i := range lines {
		fmt.Fprintf(&b, "%040x 10.244.0.%d:6379@16379 master - 0 %d %d connected %d\n", i+1, i+1, 1700000000000+i, i+1, i)
	}
	raw := b.String()

	pool := newNodePool()
	results := make([][]*ClusterNode, goroutines)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			// Clone per goroutine so each has distinct backing memory and
			// varying pong times.
			table := strings.ReplaceAll(raw, "17000000000", fmt.Sprintf("170000000%02d", idx))
			results[idx] = parseNodeTable(table, pool)
		}(g)
	}
	close(start)
	wg.Wait()

	for g := 1; g < goroutines; g++ {
		if len(results[g]) != lines {
			t.Fatalf("goroutine %d got %d entries, want %d", g, len(results[g]), lines)
		}
		for i := range lines {
			if results[g][i] != results[0][i] {
				t.Fatalf("goroutine %d line %d returned distinct *ClusterNode pointer", g, i)
			}
		}
	}
}

type differentialNodeFixture struct {
	id, shardID, addr, primaryID string
	flags                        string
	epoch                        int64
	pingSent                     int64
	slots                        string
	reachable                    bool
	linkUp                       bool
	replOffset                   int64
}

func buildDifferentialFixture(t *testing.T, scenario string, shards int) ([]differentialNodeFixture, []string, map[string]string, DialFunc) {
	t.Helper()
	ctrl := gomock.NewController(t)
	nodes := make([]differentialNodeFixture, 0, shards*2+2)
	for s := range shards {
		shardID := fmt.Sprintf("%040x", 1<<32|s)
		pID := fmt.Sprintf("%040x", 2<<32|s)
		rID := fmt.Sprintf("%040x", 3<<32|s)
		start := s * 16384 / shards
		end := (s+1)*16384/shards - 1
		mid := (start + end) / 2
		slotText := fmt.Sprintf("%d-%d", start, end)
		if s%5 == 0 {
			// Fragmented slot ranges after resharding.
			slotText = fmt.Sprintf("%d-%d %d-%d", start, mid-1, mid, end)
		}
		nodes = append(nodes,
			differentialNodeFixture{
				id: pID, shardID: shardID, addr: fmt.Sprintf("10.244.1.%d", s+1),
				primaryID: "-", flags: "master", epoch: int64(s + 1), slots: slotText,
				reachable: true, linkUp: true,
			},
			differentialNodeFixture{
				id: rID, shardID: shardID, addr: fmt.Sprintf("10.244.2.%d", s+1),
				primaryID: pID, flags: "slave", epoch: int64(s + 1),
				reachable: true, linkUp: true, replOffset: int64(1000 + s),
			},
		)
	}

	// Two pending primaries (no slots yet).
	for p := range 2 {
		nodes = append(nodes, differentialNodeFixture{
			id: fmt.Sprintf("%040x", 4<<32|p), shardID: fmt.Sprintf("%040x", 5<<32|p),
			addr: fmt.Sprintf("10.244.3.%d", p+1), primaryID: "-", flags: "master",
			epoch: 0, reachable: true, linkUp: true,
		})
	}

	applyDifferentialScenario(scenario, shards, nodes)

	clients := make(map[string]vclient.Client, len(nodes))
	rawTables := make(map[string]string, len(nodes))
	addresses := make([]string, 0, len(nodes))
	for i, viewer := range nodes {
		addresses = append(addresses, viewer.addr)
		if !viewer.reachable {
			continue
		}
		rawTable := renderDifferentialTable(scenario, i, nodes)
		rawTables[viewer.id] = rawTable
		clients[viewer.addr+":6379"] = newDifferentialBenchNode(ctrl, viewer, shards, len(nodes), rawTable)
	}

	dial := func(_ context.Context, addr string) (vclient.Client, error) {
		c, ok := clients[addr]
		if !ok {
			return nil, fmt.Errorf("unreachable %s", addr)
		}
		return c, nil
	}
	return nodes, addresses, rawTables, dial
}

func applyDifferentialScenario(scenario string, shards int, nodes []differentialNodeFixture) {
	switch scenario {
	case "realistic":
		migSlot := 1*16384/shards + 1
		nodes[2].slots += fmt.Sprintf(" [%d->-%s]", migSlot, nodes[4].id)
		nodes[4].slots += fmt.Sprintf(" [%d-<-%s]", migSlot, nodes[2].id)
		for _, s := range []int{10, 11, 12} {
			nodes[s*2].reachable = false
			nodes[s*2].flags = "master,fail"
			nodes[s*2+1].linkUp = false
		}
	case "unreachable-fragmented":
		nodes[10].reachable = false
		nodes[10].flags = "master,fail?"
		nodes[10].slots = "1638-1700 1750-1800 1900-1965"
		nodes[11].linkUp = false
	case "partial-migration":
		migSlot := 3*16384/shards + 2
		nodes[8].slots += fmt.Sprintf(" [%d-<-%s]", migSlot, nodes[6].id)
	}
}

func renderDifferentialTable(scenario string, viewerIdx int, nodes []differentialNodeFixture) string {
	var table strings.Builder
	for j, target := range nodes {
		flags := target.flags
		if viewerIdx == j {
			flags = "myself," + flags
		}
		if scenario == "realistic" && j == 5 && viewerIdx < 20 && viewerIdx != j {
			flags += ",fail?"
		}
		addr := target.addr
		if scenario == "stale-address" && j == 7 && viewerIdx%2 == 1 && viewerIdx != j {
			addr = "10.244.99.7"
		}
		pingSent := target.pingSent
		if !target.reachable && viewerIdx%3 == 0 {
			pingSent = 1700000000000 + int64(viewerIdx)*1000
		}
		pong := 1700000050000 + int64(viewerIdx*17+j)
		link := "connected"
		if !target.reachable {
			link = "disconnected"
		}
		line := fmt.Sprintf("%s %s:6379@16379 %s %s %d %d %d %s",
			target.id, addr, flags, target.primaryID, pingSent, pong, target.epoch, link)
		if slots := peerVisibleSlots(target.slots, viewerIdx == j); slots != "" {
			line += " " + slots
		}
		table.WriteString(line)
		table.WriteByte('\n')
	}
	return table.String()
}

func peerVisibleSlots(slots string, isMyself bool) string {
	if slots == "" || isMyself || !strings.Contains(slots, "[") {
		return slots
	}
	parts := strings.Fields(slots)
	kept := parts[:0]
	for _, p := range parts {
		if !strings.HasPrefix(p, "[") {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, " ")
}

func newDifferentialBenchNode(ctrl *gomock.Controller, viewer differentialNodeFixture, shards, totalNodes int, rawTable string) *benchNode {
	role := "role:master\r\n"
	if viewer.primaryID != "-" {
		linkStatus := "up"
		if !viewer.linkUp {
			linkStatus = "down"
		}
		role = fmt.Sprintf("role:slave\r\nmaster_link_status:%s\r\nslave_repl_offset:%d\r\n", linkStatus, viewer.replOffset)
	}
	info := fmt.Sprintf("# Server\r\nserver_time_usec:1700000100000000\r\n# Replication\r\n%sloading:0\r\nmaster_sync_in_progress:0\r\n", role)
	cinfo := fmt.Sprintf("cluster_state:ok\r\ncluster_size:%d\r\ncluster_known_nodes:%d\r\ncluster_current_epoch:%d\r\ncluster_my_epoch:%d\r\n",
		shards, totalNodes, shards+10, viewer.epoch)
	return &benchNode{
		Client:      vmock.NewClient(ctrl),
		id:          viewer.id,
		shardID:     viewer.shardID,
		info:        info,
		clusterInfo: cinfo,
		nodes:       rawTable,
	}
}

func assertClusterStatesEqual(t *testing.T, sharedState, unsharedState *ClusterState, fixtures []differentialNodeFixture) {
	t.Helper()
	if len(sharedState.Shards) != len(unsharedState.Shards) {
		t.Fatalf("shard count mismatch: %d vs %d", len(sharedState.Shards), len(unsharedState.Shards))
	}
	for i := range sharedState.Shards {
		s1, s2 := sharedState.Shards[i], unsharedState.Shards[i]
		if s1.Id != s2.Id || s1.PrimaryId != s2.PrimaryId || !reflect.DeepEqual(s1.Slots, s2.Slots) {
			t.Fatalf("shard %d mismatch", i)
		}
		if len(s1.Nodes) != len(s2.Nodes) {
			t.Fatalf("shard %d node count mismatch", i)
		}
		if r1, r2 := stateNodeIDs(s1.GetSyncedReplicas(sharedState)), stateNodeIDs(s2.GetSyncedReplicas(unsharedState)); !reflect.DeepEqual(r1, r2) {
			t.Fatalf("shard %d synced replicas mismatch: %v vs %v", i, r1, r2)
		}
	}
	if !reflect.DeepEqual(stateNodeIDs(sharedState.PendingNodes), stateNodeIDs(unsharedState.PendingNodes)) {
		t.Fatalf("PendingNodes mismatch")
	}
	if !reflect.DeepEqual(sharedState.GetUnassignedSlots(), unsharedState.GetUnassignedSlots()) {
		t.Fatalf("GetUnassignedSlots mismatch")
	}
	if !reflect.DeepEqual(sharedState.AssignableSlots(), unsharedState.AssignableSlots()) {
		t.Fatalf("AssignableSlots mismatch")
	}
	if sharedState.HasFailoverQuorum() != unsharedState.HasFailoverQuorum() {
		t.Fatalf("HasFailoverQuorum mismatch")
	}
	if !reflect.DeepEqual(stalePeerKeys(sharedState.FindStaleAddressPeers()), stalePeerKeys(unsharedState.FindStaleAddressPeers())) {
		t.Fatalf("FindStaleAddressPeers mismatch")
	}
	if !reflect.DeepEqual(sharedState.NodeViews(), unsharedState.NodeViews()) {
		t.Fatalf("NodeViews mismatch")
	}
	assertPerIDQueriesEqual(t, sharedState, unsharedState, fixtures)
	assertViewerMethodsEqual(t, sharedState, unsharedState, fixtures)
}

func assertPerIDQueriesEqual(t *testing.T, sharedState, unsharedState *ClusterState, fixtures []differentialNodeFixture) {
	t.Helper()
	for _, f := range fixtures {
		id := f.id
		if sharedState.IsNodeFailedByMajority(id) != unsharedState.IsNodeFailedByMajority(id) {
			t.Fatalf("IsNodeFailedByMajority(%s) mismatch", id)
		}
		if sharedState.IsNodeFailed(id) != unsharedState.IsNodeFailed(id) {
			t.Fatalf("IsNodeFailed(%s) mismatch", id)
		}
		if sharedState.HasReplicaOf(id) != unsharedState.HasReplicaOf(id) {
			t.Fatalf("HasReplicaOf(%s) mismatch", id)
		}
		if nodeIDOf(sharedState.BestReplicaOf(id)) != nodeIDOf(unsharedState.BestReplicaOf(id)) {
			t.Fatalf("BestReplicaOf(%s) mismatch", id)
		}
		g1, e1 := sharedState.GhostReplicaMaxEpoch(id, 0)
		g2, e2 := unsharedState.GhostReplicaMaxEpoch(id, 0)
		if g1 != g2 || e1 != e2 {
			t.Fatalf("GhostReplicaMaxEpoch(%s) mismatch: (%v,%d) vs (%v,%d)", id, g1, e1, g2, e2)
		}
	}
}

func assertViewerMethodsEqual(t *testing.T, sharedState, unsharedState *ClusterState, fixtures []differentialNodeFixture) {
	t.Helper()
	sharedAll := sharedState.AllNodes()
	unsharedAll := unsharedState.AllNodes()
	if len(sharedAll) != len(unsharedAll) {
		t.Fatalf("AllNodes count mismatch")
	}
	probeSlots := []int{0, 1638, 8192}
	for i := range sharedAll {
		n1, n2 := sharedAll[i], unsharedAll[i]
		if len(n1.nodes) != len(n2.nodes) {
			t.Fatalf("viewer %s table length mismatch: %d vs %d", n1.Id, len(n1.nodes), len(n2.nodes))
		}
		for j := range n1.nodes {
			if !reflect.DeepEqual(*n1.nodes[j], *n2.nodes[j]) {
				t.Fatalf("viewer %s entry %d mismatch:\ngot:  %+v\nwant: %+v", n1.Id, j, *n1.nodes[j], *n2.nodes[j])
			}
		}
		if !reflect.DeepEqual(n1.GetFailingNodes(), n2.GetFailingNodes()) {
			t.Fatalf("viewer %s GetFailingNodes mismatch", n1.Id)
		}
		for _, f := range fixtures {
			if n1.KnowsNode(f.id) != n2.KnowsNode(f.id) {
				t.Fatalf("viewer %s KnowsNode(%s) mismatch", n1.Id, f.id)
			}
			if n1.SeesNodeAsPrimary(f.id) != n2.SeesNodeAsPrimary(f.id) {
				t.Fatalf("viewer %s SeesNodeAsPrimary(%s) mismatch", n1.Id, f.id)
			}
			if n1.SeesSlotsOwnedBy(f.id, probeSlots) != n2.SeesSlotsOwnedBy(f.id, probeSlots) {
				t.Fatalf("viewer %s SeesSlotsOwnedBy(%s) mismatch", n1.Id, f.id)
			}
			d1, ok1 := n1.PingUnansweredFor(f.id)
			d2, ok2 := n2.PingUnansweredFor(f.id)
			if d1 != d2 || ok1 != ok2 {
				t.Fatalf("viewer %s PingUnansweredFor(%s) mismatch: (%v,%v) vs (%v,%v)", n1.Id, f.id, d1, ok1, d2, ok2)
			}
		}
	}
}

// TestGetClusterStateSharedMatchesUnsharedDifferential scrapes a 50-shard
// fixture twice (shared nodePool vs independent ParseClusterNodes) across four
// degraded scenarios and verifies every reader agrees.
func TestGetClusterStateSharedMatchesUnsharedDifferential(t *testing.T) {
	const shards = 50
	for _, scenario := range []string{"realistic", "unreachable-fragmented", "stale-address", "partial-migration"} {
		t.Run(scenario, func(t *testing.T) {
			fixtures, addresses, rawTables, dial := buildDifferentialFixture(t, scenario, shards)
			ctx := context.Background()

			sharedState := GetClusterState(ctx, addresses, 6379, dial)

			// Build an unshared reference state where every node's peer table
			// is parsed independently via ParseClusterNodes (bypassing nodePool).
			unsharedState := GetClusterState(ctx, addresses, 6379, dial)
			for _, n := range unsharedState.AllNodes() {
				parsed := ParseClusterNodes(rawTables[n.Id])
				ptrs := make([]*ClusterNode, len(parsed))
				for i := range parsed {
					ptrs[i] = &parsed[i]
				}
				n.nodes = ptrs
			}

			uniquePtrs := make(map[*ClusterNode]struct{})
			totalEntries := 0
			for _, n := range sharedState.AllNodes() {
				for _, e := range n.nodes {
					uniquePtrs[e] = struct{}{}
					totalEntries++
				}
			}
			if len(uniquePtrs) >= totalEntries/10 {
				t.Fatalf("expected strong entry sharing, got %d unique entries out of %d total", len(uniquePtrs), totalEntries)
			}

			assertClusterStatesEqual(t, sharedState, unsharedState, fixtures)
		})
	}
}

// TestNodePoolOutageBurstyKeysLinear ensures many distinct lines for the same
// node ID (such as per-viewer pingSent timestamps or differing config epochs
// during an outage) do not trigger quadratic map copying or bloat a shard.
func TestNodePoolOutageBurstyKeysLinear(t *testing.T) {
	pool := newNodePool()
	deadID := strings.Repeat("d", 40)

	// 400 viewers each report a distinct pingSent for the same dead node:
	// these bypass the pool map altogether.
	for i := range 400 {
		line := fmt.Sprintf("%s 10.244.0.9:6379@16379 master,fail? - %d 0 5 disconnected 0-100\n", deadID, 1700000000000+i)
		entries := parseNodeTable(line, pool)
		if len(entries) != 1 || entries[0].PingSent != uint32((1700000000000+i)/1000) {
			t.Fatalf("unexpected entry at viewer %d: %+v", i, entries)
		}
	}
	shard := &pool.shards[hashNodeID(deadID)&(nodePoolShards-1)]
	if len(shard.entries) != 0 {
		t.Fatalf("expected non-zero pingSent lines to bypass shard map, got %d entries", len(shard.entries))
	}

	// 200 distinct configEpochs for the same node ID with pingSent=0 exercise
	// amortized snapshot publication past nodePoolSnapshotLimit.
	for i := range 200 {
		line := fmt.Sprintf("%s 10.244.0.9:6379@16379 master - 0 0 %d connected 0-100\n", deadID, i+1)
		e1 := parseNodeTable(line, pool)
		e2 := parseNodeTable(line, pool)
		if len(e1) != 1 || len(e2) != 1 || e1[0] != e2[0] {
			t.Fatalf("expected shared entry for epoch %d", i+1)
		}
	}
	if len(shard.entries) != 200 {
		t.Fatalf("expected 200 distinct pooled entries, got %d", len(shard.entries))
	}
}

func stateNodeIDs(nodes []*NodeState) []string {
	ids := make([]string, len(nodes))
	for i, n := range nodes {
		ids[i] = n.Id
	}
	return ids
}

func nodeIDOf(n *NodeState) string {
	if n == nil {
		return ""
	}
	return n.Id
}

func stalePeerKeys(peers []StaleAddressPeer) []string {
	out := make([]string, len(peers))
	for i, p := range peers {
		out[i] = fmt.Sprintf("%s->%s:%v", p.Viewer.Id, p.Reachable.Id, p.Failing)
	}
	return out
}
