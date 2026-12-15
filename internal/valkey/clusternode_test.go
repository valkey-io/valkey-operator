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
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

func TestParseClusterNodes(t *testing.T) {
	t.Run("primary and replica line", func(t *testing.T) {
		raw := "abc123 10.0.0.1:6379@16379 myself,master - 0 1700000000000 7 connected 0-5460 10923-16383\n" +
			"def456 10.0.0.2:6379@16379 slave abc123 0 1700000000001 7 connected\n"

		nodes := ParseClusterNodes(raw)
		if len(nodes) != 2 {
			t.Fatalf("expected 2 nodes, got %d", len(nodes))
		}

		primary := nodes[0]
		if primary.Id != "abc123" {
			t.Errorf("expected id abc123, got %q", primary.Id)
		}
		if primary.Host != "10.0.0.1" {
			t.Errorf("expected host 10.0.0.1, got %q", primary.Host)
		}
		if primary.Flags != FlagMyself|FlagMaster {
			t.Errorf("unexpected flags %09b", primary.Flags)
		}
		if primary.PrimaryId != "-" {
			t.Errorf("expected primary id -, got %q", primary.PrimaryId)
		}
		if primary.ConfigEpoch != 7 {
			t.Errorf("expected configEpoch 7, got %d", primary.ConfigEpoch)
		}
		if want := []SlotsRange{{0, 5460}, {10923, 16383}}; !reflect.DeepEqual(primary.Slots, want) {
			t.Errorf("expected slots %v, got %v", want, primary.Slots)
		}
		if !primary.IsMyself() || !primary.IsPrimary() {
			t.Error("expected myself and master flags to be reported")
		}

		replica := nodes[1]
		if replica.PrimaryId != "abc123" {
			t.Errorf("expected replica to point at abc123, got %q", replica.PrimaryId)
		}
		if replica.ConfigEpoch != 7 {
			t.Errorf("expected replica configEpoch 7, got %d", replica.ConfigEpoch)
		}
		if replica.IsPrimary() {
			t.Error("replica should not report as primary")
		}
		if len(replica.Slots) != 0 {
			t.Errorf("expected no slots, got %v", replica.Slots)
		}
	})

	t.Run("skips short and empty lines", func(t *testing.T) {
		raw := "\nabc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\ntruncated line\n" +
			"def456 10.0.0.2:6379@16379 master - 0 0 1\n\n"
		if nodes := ParseClusterNodes(raw); len(nodes) != 1 {
			t.Fatalf("expected 1 node, got %d", len(nodes))
		}
	})

	t.Run("empty output", func(t *testing.T) {
		if nodes := ParseClusterNodes(""); len(nodes) != 0 {
			t.Errorf("expected no nodes, got %v", nodes)
		}
	})

	t.Run("single slot field", func(t *testing.T) {
		raw := "abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 42\n"
		nodes := ParseClusterNodes(raw)
		if want := []SlotsRange{{42, 42}}; !reflect.DeepEqual(nodes[0].Slots, want) {
			t.Errorf("expected %v, got %v", want, nodes[0].Slots)
		}
	})

	t.Run("hostname in endpoint", func(t *testing.T) {
		raw := "abc123 10.0.0.1:6379@16379,node-0.svc myself,master - 0 0 1 connected 0-16383\n"
		nodes := ParseClusterNodes(raw)
		if nodes[0].Host != "10.0.0.1" {
			t.Errorf("expected host 10.0.0.1, got %q", nodes[0].Host)
		}
	})

	// Valkey writes the endpoint as "%s:%i@%i" with a bare IP, so an IPv6
	// address arrives unbracketed with its own colons before the port.
	t.Run("ipv6 endpoint", func(t *testing.T) {
		raw := "abc123 fd00::2:6379@16379 myself,master - 0 0 1 connected 0-16383\n"
		nodes := ParseClusterNodes(raw)
		if nodes[0].Host != "fd00::2" {
			t.Errorf("expected host fd00::2, got %q", nodes[0].Host)
		}
	})

	// Bracketed IPv6 is not what Valkey emits, but nodes.conf and older
	// entries might carry it, so the brackets are stripped.
	t.Run("bracketed ipv6 endpoint", func(t *testing.T) {
		raw := "abc123 [fd00::2]:6379@16379 myself,master - 0 0 1 connected 0-16383\n"
		nodes := ParseClusterNodes(raw)
		if nodes[0].Host != "fd00::2" {
			t.Errorf("expected host fd00::2, got %q", nodes[0].Host)
		}
	})

	t.Run("noaddr entry has no host", func(t *testing.T) {
		raw := "dead1 :0@0 master,noaddr - 0 0 0 disconnected\n"
		nodes := ParseClusterNodes(raw)
		if nodes[0].Host != "" {
			t.Errorf("expected empty host, got %q", nodes[0].Host)
		}
		if !nodes[0].HasNoAddress() {
			t.Error("expected noaddr flag")
		}
		if nodes[0].IsFailing() {
			t.Error("noaddr alone should not report as failing")
		}
	})

	t.Run("nofailover flag", func(t *testing.T) {
		raw := "r1 10.0.0.2:6379@16379 myself,slave,nofailover p1 0 0 1 connected\n" +
			"p1 10.0.0.1:6379@16379 master,fail - 0 0 1 disconnected\n"
		nodes := ParseClusterNodes(raw)
		if !nodes[0].IsAutomaticFailoverDisabled() {
			t.Error("expected nofailover flag")
		}
		if nodes[1].IsAutomaticFailoverDisabled() {
			t.Error("a fail flag should not report as nofailover")
		}
	})
}

// The result must not cost more memory than its entries need: sized once, bounded
// for a reply that is not a table, and not pointing into the reply.
func TestParseClusterNodes_Memory(t *testing.T) {
	t.Run("result slice is sized once", func(t *testing.T) {
		var raw strings.Builder
		for i := range 200 {
			fmt.Fprintf(&raw, "id%03d 10.0.0.%d:6379@16379 slave p1 0 0 1 connected\n", i, i)
		}
		nodes := ParseClusterNodes(raw.String())
		if len(nodes) != 200 {
			t.Fatalf("expected 200 nodes, got %d", len(nodes))
		}
		// The trailing newline can leave one spare entry; growth by append ends
		// with dozens.
		if cap(nodes) > len(nodes)+1 {
			t.Errorf("expected capacity close to %d, got %d", len(nodes), cap(nodes))
		}
	})

	// The reserve comes from the number of newlines, so a reply that is mostly
	// newlines must not size it.
	t.Run("reserve is bounded for a reply that is not a table", func(t *testing.T) {
		nodes := ParseClusterNodes(strings.Repeat("\n", 1<<20))
		if len(nodes) != 0 {
			t.Fatalf("expected no nodes, got %d", len(nodes))
		}
		if cap(nodes) > clusterNodesPreallocMax {
			t.Errorf("expected capacity at most %d, got %d", clusterNodesPreallocMax, cap(nodes))
		}
	})

	t.Run("a table larger than the reserve still parses", func(t *testing.T) {
		var raw strings.Builder
		for i := range clusterNodesPreallocMax + 10 {
			fmt.Fprintf(&raw, "id%05d 10.0.0.1:6379@16379 slave p1 0 0 1 connected\n", i)
		}
		if got := len(ParseClusterNodes(raw.String())); got != clusterNodesPreallocMax+10 {
			t.Errorf("expected %d nodes, got %d", clusterNodesPreallocMax+10, got)
		}
	})

	// A node keeps its table for the whole scrape, so an entry that points into
	// the reply would keep the reply alive too. The scrape parses through a
	// stringTable, which must keep its own copies as well.
	for name, strs := range map[string]*stringTable{"without a table": nil, "with a table": {}} {
		t.Run("entries do not point into the reply "+name, func(t *testing.T) {
			raw := strings.Clone("abc123 10.0.0.1:6379@16379,valkey-c-0-0-0.valkey-c.default.svc.cluster.local myself,master - 0 0 1 connected 0-9 [5461->-def456] [5462-<-ghi789]\n" +
				"def456 10.0.0.2:6379@16379,valkey-c-0-1-0.valkey-c.default.svc.cluster.local slave abc123 0 0 1 connected\n")
			start := uintptr(unsafe.Pointer(unsafe.StringData(raw)))
			end := start + uintptr(len(raw))
			inReply := func(s string) bool {
				p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
				return s != "" && p >= start && p < end
			}
			for _, node := range parseClusterNodes(raw, strs) {
				texts := []string{node.Id, node.Host, node.Hostname, node.PrimaryId}
				for _, m := range node.Migrating {
					texts = append(texts, m.Peer)
				}
				for _, m := range node.Importing {
					texts = append(texts, m.Peer)
				}
				for _, s := range texts {
					if inReply(s) {
						t.Errorf("%q points into the reply", s)
					}
				}
			}
		})
	}

	// Two nodes of one scrape report the same migration; their entries share
	// the peer ids through the scrape's table.
	t.Run("a table shares migration peers across tables", func(t *testing.T) {
		raw := "abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-9 [5461->-def456] [5462-<-ghi789]\n"
		strs := &stringTable{}
		a := parseClusterNodes(strings.Clone(raw), strs)[0]
		b := parseClusterNodes(strings.Clone(raw), strs)[0]
		if unsafe.StringData(a.Migrating[0].Peer) != unsafe.StringData(b.Migrating[0].Peer) ||
			unsafe.StringData(a.Importing[0].Peer) != unsafe.StringData(b.Importing[0].Peer) {
			t.Error("each table holds its own copy of the migration peers")
		}
	})
}

// Owned slots and in-flight markers must stay in separate fields: conflating
// them is the ambiguity this parser exists to remove.
func TestParseClusterNodes_MigrationMarkers(t *testing.T) {
	t.Run("owned range alongside both markers", func(t *testing.T) {
		raw := "abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460 [5461->-def456] [5462-<-ghi789]\n"
		node := ParseClusterNodes(raw)[0]

		if want := []SlotsRange{{0, 5460}}; !reflect.DeepEqual(node.Slots, want) {
			t.Errorf("expected owned %v, got %v", want, node.Slots)
		}
		if want := []SlotMigration{{Slot: 5461, Peer: "def456"}}; !reflect.DeepEqual(node.Migrating, want) {
			t.Errorf("expected migrating %v, got %v", want, node.Migrating)
		}
		if want := []SlotMigration{{Slot: 5462, Peer: "ghi789"}}; !reflect.DeepEqual(node.Importing, want) {
			t.Errorf("expected importing %v, got %v", want, node.Importing)
		}
	})

	// A primary holding only a marker is mid-reshard: it owns no range but is
	// already part of the slot map, so it must not look like a pending node.
	t.Run("marker only owns no slots but has an assignment", func(t *testing.T) {
		raw := "abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected [5461-<-def456]\n"
		node := ParseClusterNodes(raw)[0]

		if len(node.Slots) != 0 {
			t.Errorf("expected no owned slots, got %v", node.Slots)
		}
		if len(node.Importing) != 1 {
			t.Fatalf("expected 1 importing marker, got %v", node.Importing)
		}
		if !node.HasSlotAssignment() {
			t.Error("a marker-only primary should report a slot assignment")
		}
	})

	// A primary with no slot field at all has not joined the slot map.
	t.Run("no slot fields has no assignment", func(t *testing.T) {
		raw := "abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected\n"
		node := ParseClusterNodes(raw)[0]
		if node.HasSlotAssignment() {
			t.Error("expected no slot assignment")
		}
	})

	t.Run("malformed markers are not treated as slots", func(t *testing.T) {
		raw := "abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460 [notaslot->-def456] [5461->-]\n"
		node := ParseClusterNodes(raw)[0]

		if want := []SlotsRange{{0, 5460}}; !reflect.DeepEqual(node.Slots, want) {
			t.Errorf("expected owned slots %v, got %v", want, node.Slots)
		}
		if len(node.Migrating) != 0 || len(node.Importing) != 0 {
			t.Errorf("expected no markers, got migrating=%v importing=%v", node.Migrating, node.Importing)
		}
	})

	// A range that does not parse drops the owned ranges of its line only; the
	// markers on it and the other lines stay.
	t.Run("unparsable range drops the owned slots and keeps the markers", func(t *testing.T) {
		raw := "abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460 1-2-3 [5461->-def456]\n" +
			"def456 10.0.0.2:6379@16379 master - 0 0 1 connected 6000-7000\n"
		nodes := ParseClusterNodes(raw)

		if nodes[0].Slots != nil {
			t.Errorf("expected no owned slots, got %v", nodes[0].Slots)
		}
		if want := []SlotMigration{{Slot: 5461, Peer: "def456"}}; !reflect.DeepEqual(nodes[0].Migrating, want) {
			t.Errorf("expected migrating %v, got %v", want, nodes[0].Migrating)
		}
		if want := []SlotsRange{{6000, 7000}}; !reflect.DeepEqual(nodes[1].Slots, want) {
			t.Errorf("expected the next line's slots %v, got %v", want, nodes[1].Slots)
		}
	})
}

func TestParseClusterNodes_Whitespace(t *testing.T) {
	raw := "  abc123\t10.0.0.1:6379@16379  myself,master -  0 0 1 connected   0-9 \t10-19\r\n" +
		"short line\n" +
		"def456 10.0.0.2:6379@16379 slave abc123 0 0 1 connected\n"
	nodes := ParseClusterNodes(raw)

	if len(nodes) != 2 {
		t.Fatalf("expected the short line to be skipped, got %d nodes", len(nodes))
	}
	if nodes[0].Id != "abc123" || nodes[0].PrimaryId != "-" {
		t.Errorf("unexpected fields: id %q, primary %q", nodes[0].Id, nodes[0].PrimaryId)
	}
	if want := []SlotsRange{{0, 9}, {10, 19}}; !reflect.DeepEqual(nodes[0].Slots, want) {
		t.Errorf("expected slots %v, got %v", want, nodes[0].Slots)
	}
}

// The same member is described differently by each viewer. This is the property
// a single per-node type could not express, and it is why the parser returns one
// entry per line rather than a single node view.
func TestParseClusterNodes_ViewersDisagree(t *testing.T) {
	// aaa still has bbb at its old address, flagged fail.
	fromA := "aaa 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
		"bbb 10.0.0.99:6379@16379 master,fail - 0 0 2 disconnected 8192-16383\n"
	// bbb reports itself healthy at its new address.
	fromB := "bbb 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 8192-16383\n" +
		"aaa 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n"

	find := func(raw, id string) *ClusterNode {
		for _, entry := range ParseClusterNodes(raw) {
			if entry.Id == id {
				return &entry
			}
		}
		return nil
	}

	bSeenByA := find(fromA, "bbb")
	if bSeenByA == nil {
		t.Fatal("expected aaa to know bbb")
	}
	if !bSeenByA.IsFailing() || bSeenByA.Host != "10.0.0.99" {
		t.Errorf("aaa should see bbb failing at the stale address, got %+v", bSeenByA)
	}

	bSeenByB := find(fromB, "bbb")
	if bSeenByB == nil {
		t.Fatal("expected bbb to know itself")
	}
	if bSeenByB.IsFailing() || bSeenByB.Host != "10.0.0.2" {
		t.Errorf("bbb should see itself healthy at the new address, got %+v", bSeenByB)
	}

	// Only the viewer's own line carries myself.
	if !bSeenByB.IsMyself() || bSeenByA.IsMyself() {
		t.Error("myself should be set only on the line describing the viewer")
	}
}

func TestFindMyself(t *testing.T) {
	t.Run("finds the myself line", func(t *testing.T) {
		raw := "def456 10.0.0.2:6379@16379 master - 0 0 1 connected 0-5460\n" +
			"abc123 10.0.0.1:6379@16379 myself,slave def456 0 0 1 connected\n"
		myself := FindMyself(ParseClusterNodes(raw))
		if myself == nil {
			t.Fatal("expected a myself entry")
			return
		}
		if myself.Id != "abc123" {
			t.Errorf("expected abc123, got %q", myself.Id)
		}
	})

	t.Run("no myself line", func(t *testing.T) {
		raw := "def456 10.0.0.2:6379@16379 master - 0 0 1 connected 0-5460\n"
		if myself := FindMyself(ParseClusterNodes(raw)); myself != nil {
			t.Errorf("expected nil, got %v", myself)
		}
	})
}

// ParseClusterNodesMyself must agree with FindMyself over the full table.
func TestParseClusterNodesMyself(t *testing.T) {
	const (
		primary = "def456 10.0.0.2:6379@16379 master - 0 0 1 connected 0-5460 [5461->-ghi789]\n"
		replica = "ghi789 10.0.0.3:6379@16379 slave def456 0 0 1 connected\n"
		viewer  = "abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 5461-10922\n"
		// "myself" in the hostname must not match on its own.
		decoy = "jkl012 10.0.0.4:6379@16379,myself-1.example slave def456 0 0 1 connected\n"
	)
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"myself first", viewer + primary + replica},
		{"myself in the middle", primary + viewer + replica},
		{"myself last without a newline", primary + replica + strings.TrimSuffix(viewer, "\n")},
		{"hostname containing myself before the viewer", decoy + viewer},
		{"hostname containing myself and no viewer", primary + decoy},
		{"no myself line", primary + replica},
		{"truncated myself line", primary + "abc123 10.0.0.1:6379@16379 myself,master -\n"},
		{"empty output", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseClusterNodesMyself(tc.raw)
			want := FindMyself(ParseClusterNodes(tc.raw))
			if !reflect.DeepEqual(got, want) {
				t.Errorf("expected %+v, got %+v", want, got)
			}
		})
	}
}

// TestParseClusterNodesMyselfStripsVerbatimPrefix: over RESP3 the reply is a
// verbatim string whose "txt:" prefix sits on the first line.
func TestParseClusterNodesMyselfStripsVerbatimPrefix(t *testing.T) {
	const viewer = "abc123 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 5461-10922\n"
	got := ParseClusterNodesMyself("txt:" + viewer)
	if got == nil || got.Id != "abc123" {
		t.Errorf("expected id abc123, got %+v", got)
	}
}

func BenchmarkParseClusterNodesMyself(b *testing.B) {
	var raw strings.Builder
	for i := range 200 {
		flags := "slave"
		if i == 100 {
			flags = "myself,master"
		}
		fmt.Fprintf(&raw, "%040d 10.0.%d.%d:6379@16379,valkey-%d.example %s - 0 0 1 connected\n", i, i/250, i%250, i, flags)
	}
	b.Run("full table", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = FindMyself(ParseClusterNodes(raw.String()))
		}
	})
	b.Run("myself only", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ParseClusterNodesMyself(raw.String())
		}
	})
}

func TestParseNodeFlags(t *testing.T) {
	t.Run("every flag Valkey writes", func(t *testing.T) {
		var want NodeFlags
		for _, nf := range nodeFlagNames {
			if got := parseNodeFlags(nf.name); got != nf.flag {
				t.Errorf("parseNodeFlags(%q) = %09b, want %09b", nf.name, got, nf.flag)
			}
			want |= nf.flag
		}
		all := "myself,master,slave,fail?,fail,handshake,noaddr,nofailover,noflags"
		if got := parseNodeFlags(all); got != want {
			t.Errorf("parseNodeFlags(%q) = %09b, want %09b", all, got, want)
		}
	})

	// fail? and fail are distinct flags; the majority check reads them apart.
	t.Run("pfail is not fail", func(t *testing.T) {
		node := ClusterNode{Flags: parseNodeFlags("master,fail?")}
		if !node.HasFlag(FlagPFail) || node.HasFlag(FlagFail) {
			t.Errorf("got %09b, want fail? without fail", node.Flags)
		}
	})

	t.Run("an unknown name is dropped", func(t *testing.T) {
		got := parseNodeFlags("slave,future-flag,nofailover")
		if want := FlagSlave | FlagNoFailover; got != want {
			t.Errorf("got %09b, want %09b", got, want)
		}
	})
}

func TestNodeFlagsString(t *testing.T) {
	for _, tc := range []struct {
		flags NodeFlags
		want  string
	}{
		{0, ""},
		{FlagMaster, "master"},
		{FlagMyself | FlagMaster, "myself,master"},
		{FlagSlave | FlagPFail | FlagNoFailover, "slave,fail?,nofailover"},
		// The output follows Valkey's order, not the order the bits are combined in.
		{FlagNoFailover | FlagSlave | FlagMyself, "myself,slave,nofailover"},
	} {
		if got := tc.flags.String(); got != tc.want {
			t.Errorf("NodeFlags(%09b).String() = %q, want %q", uint16(tc.flags), got, tc.want)
		}
	}
}

func TestNodeFlagsHas(t *testing.T) {
	f := FlagSlave | FlagFail
	if !f.Has(FlagFail) || !f.Has(FlagMaster|FlagSlave) {
		t.Errorf("%v: want fail and one of master|slave", f)
	}
	if f.Has(FlagMaster) || f.Has(0) {
		t.Errorf("%v: want neither master nor the empty set", f)
	}
}

func TestParseClusterNodesHostname(t *testing.T) {
	for line, want := range map[string][2]string{
		"a0 10.0.0.1:6379@16379,valkey-c-0-0-0.valkey-c.default.svc.cluster.local myself,master - 0 0 1 connected 0-5460":    {"10.0.0.1", "valkey-c-0-0-0.valkey-c.default.svc.cluster.local"},
		"a1 [fd00::2]:6379@16379,valkey-c-0-1-0.valkey-c.default.svc.cluster.local,shard0-replica1 slave a0 0 0 1 connected": {"fd00::2", "valkey-c-0-1-0.valkey-c.default.svc.cluster.local"},
		"a2 10.0.0.3:6379@16379 master,fail - 0 0 2 disconnected 5461-10922":                                                 {"10.0.0.3", ""},
		"a3 :0@0,valkey-c-1-0-0.valkey-c.default.svc.cluster.local master,fail,noaddr - 0 0 2 disconnected":                  {"", "valkey-c-1-0-0.valkey-c.default.svc.cluster.local"},
	} {
		nodes := ParseClusterNodes(line)
		if len(nodes) != 1 || nodes[0].Host != want[0] || nodes[0].Hostname != want[1] {
			t.Errorf("%q: got %+v, want host %q and hostname %q", line, nodes, want[0], want[1])
		}
	}
}

// tableOf is a scraped node with the given CLUSTER NODES table.
func tableOf(id, address string, lines ...string) *NodeState {
	n := &NodeState{Id: id, Address: address}
	n.SetClusterNodesForTesting(strings.Join(lines, "\n"))
	return n
}

func oneShard(nodes ...*NodeState) *ClusterState {
	return &ClusterState{Shards: []*ShardState{{Id: "s0", Nodes: nodes}}}
}

const (
	p0Self       = "p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191"
	p1Self       = "p1 10.0.0.3:6379@16379 myself,master - 0 0 2 connected 8192-16383"
	memberFQDN   = "valkey-c-0-1-0.valkey-c.ns.svc.cluster.local"
	failedMember = "r1 10.0.0.2:6379@16379," + memberFQDN + " slave,fail p0 0 0 1 disconnected"
)

func TestPeerSeesSlotsForMember(t *testing.T) {
	for _, tc := range []struct {
		name               string
		state              *ClusterState
		id, host, hostname string
		want               bool
	}{
		{"not for a replica with no slots", oneShard(tableOf("p0", "10.0.0.1", p0Self, failedMember)), "", "10.0.0.2", memberFQDN, false},
		{"for a slot owner at the pod IP", oneShard(tableOf("p0", "10.0.0.1", p0Self, "p1 10.0.0.2:6379@16379 master,fail - 0 0 2 disconnected 8192-16383")), "", "10.0.0.2", "", true},
		{
			"for a slot owner under the hostname, without an address",
			oneShard(tableOf("p0", "10.0.0.1", p0Self, "p1 :0@0,"+memberFQDN+" master,fail,noaddr - 0 0 2 disconnected 8192-16383")), "", "10.0.0.99", memberFQDN, true,
		},
		{"for a migration marker on the member's line", oneShard(tableOf("p0", "10.0.0.1", p0Self, "p1 10.0.0.2:6379@16379 master,fail - 0 0 2 disconnected [100-<-p0]")), "", "10.0.0.2", "", true},
		{
			// Valkey writes [slot->-dest] only on the source's myself line.
			"for a migration marker on the source's line naming the member",
			oneShard(tableOf("p0", "10.0.0.1", p0Self+" [100->-dest1]", "dest1 10.0.0.2:6379@16379 master,fail - 0 0 2 disconnected")), "", "10.0.0.2", "", true,
		},
		{
			"for slots another peer lists under the member's node ID at another address",
			oneShard(
				tableOf("p0", "10.0.0.1", p0Self, "x1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected"),
				tableOf("p1", "10.0.0.3", p1Self, "x1 10.0.0.99:6379@16379 master,fail - 0 0 2 disconnected 16001-16383"),
			),
			"", "10.0.0.2", "", true,
		},
		{"not when neither address nor hostname is known", oneShard(tableOf("p0", "10.0.0.1", p0Self, "p1 :0@0 master,fail,noaddr - 0 0 2 disconnected 8192-16383")), "", "", "", false},
		{
			"for slots under the recorded node ID at an old address, without a hostname",
			oneShard(tableOf("p0", "10.0.0.1", p0Self, "p1 10.0.0.99:6379@16379 master,fail - 0 0 2 disconnected 8192-16383")), "p1", "", memberFQDN, true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.state.PeerSeesSlotsForMember(tc.id, tc.host, tc.hostname); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHasUnidentifiableSlotOwner(t *testing.T) {
	toIPOnly := []string{p0Self + " [100->-dest1]", "dest1 10.0.0.2:6379@16379 master,fail - 0 0 2 disconnected"}
	for _, tc := range []struct {
		name                         string
		table                        []string
		requireHostnameForMigrations bool
		want                         bool
	}{
		{"a slot owner with neither address nor hostname", []string{p0Self, "p1 :0@0 master,fail,noaddr - 0 0 2 disconnected 8192-16383"}, false, true},
		{"a migration to a peer no table lists", []string{p0Self + " [100->-forgotten-dest]"}, false, true},
		{"not a migration to a peer with an address", toIPOnly, false, false},
		{"a migration to a peer without a hostname when the member's IP is unknown", toIPOnly, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := oneShard(tableOf("p0", "10.0.0.1", tc.table...)).HasUnidentifiableSlotOwner(tc.requireHostnameForMigrations); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsMemberConfirmedFailed(t *testing.T) {
	dropped := func(s *ClusterState, address, id, failed string) *ClusterState {
		s.NoteIncompleteForTesting(address, id, failed)
		return s
	}
	x1Failed := "x1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected"
	for _, tc := range []struct {
		name            string
		state           *ClusterState
		id              string
		host, hostname  string
		requirePeerFail bool
		want            bool
	}{
		{
			"when every shard member flags it fail", oneShard(tableOf("p0", "10.0.0.1", p0Self, failedMember), tableOf("p1", "10.0.0.3", p1Self, failedMember)),
			"", "10.0.0.2", memberFQDN, true, true,
		},
		{
			"not when a node answered at its pod IP, whatever that node announces",
			oneShard(tableOf("p0", "10.0.0.1", p0Self), tableOf("x9", "10.0.0.2", "x9 10.0.0.9:6379@16379 myself,master - 0 0 3 connected")),
			"", "10.0.0.2", "", false, false,
		},
		{
			"not when it answered under its hostname",
			oneShard(tableOf("p0", "10.0.0.1", p0Self), tableOf("r1", "10.0.0.99", "r1 10.0.0.99:6379@16379,"+memberFQDN+" myself,slave p0 0 0 1 connected")),
			"", "", memberFQDN, false, false,
		},
		{
			"not when it replied, even with an error to the first command",
			dropped(oneShard(tableOf("p0", "10.0.0.1", p0Self, failedMember)), "10.0.0.2", "", "CLUSTER MYID"), "", "10.0.0.2", "", true, false,
		},
		{
			"when its pod IP failed only the connection",
			dropped(oneShard(tableOf("p0", "10.0.0.1", p0Self, failedMember)), "10.0.0.2", "", FailedConnection), "", "10.0.0.2", "", true, true,
		},
		{
			"not when a peer lists its node ID at another address without fail",
			oneShard(tableOf("p0", "10.0.0.1", p0Self, x1Failed), tableOf("p1", "10.0.0.3", p1Self, "x1 10.0.0.99:6379@16379 slave p0 0 0 1 connected")),
			"", "10.0.0.2", "", false, false,
		},
		{
			"not when its node ID answered CLUSTER MYID at another address",
			dropped(oneShard(tableOf("p0", "10.0.0.1", p0Self, x1Failed)), "10.0.0.99", "x1", "CLUSTER NODES"), "", "10.0.0.2", "", false, false,
		},
		{
			"not when a peer flags it only fail?",
			oneShard(tableOf("p0", "10.0.0.1", p0Self, failedMember), tableOf("p1", "10.0.0.3", p1Self, "r1 10.0.0.2:6379@16379 slave,fail? p0 0 0 1 connected")),
			"", "10.0.0.2", "", false, false,
		},
		{"not when no peer lists it and every one must", oneShard(tableOf("p0", "10.0.0.1", p0Self)), "", "10.0.0.2", memberFQDN, true, false},
		{"when no peer lists it and none must", oneShard(tableOf("p0", "10.0.0.1", p0Self)), "", "", memberFQDN, false, true},
		{
			"not when a peer lists its recorded node ID at an old address without fail",
			oneShard(tableOf("p0", "10.0.0.1", p0Self, "x1 10.0.0.99:6379@16379 slave p0 0 0 1 connected")), "x1", "", memberFQDN, false, false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.state.IsMemberConfirmedFailed(tc.id, tc.host, tc.hostname, tc.requirePeerFail); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
