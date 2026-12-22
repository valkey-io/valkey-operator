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
	"maps"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// clusterNodesMinFields is the number of fields every CLUSTER NODES line has
// before the optional slot fields:
//
//	<id> <ip:port@cport[,hostname]> <flags> <primary> <ping-sent> <pong-recv> <config-epoch> <link-state>
//
// Slot fields, when present, start at index clusterNodesMinFields.
const clusterNodesMinFields = 8

// clusterNodesPreallocMax caps the entries reserved up front, so a malicious
// reply cannot force a large allocation.
const clusterNodesPreallocMax = 4096

// SlotMigration is one in-flight slot handoff from a CLUSTER NODES line.
// Peer is the other end of the handoff: the node the slot is moving to for a
// migrating marker, and the node it is coming from for an importing marker.
type SlotMigration struct {
	Slot int
	Peer string
}

// ClusterNode is one parsed line of CLUSTER NODES output.
//
// Slots holds only the ranges this node owns. Migrating and Importing hold the
// in-flight markers ("[5461->-<id>]" and "[5461-<-<id>]") that share the same
// trailing fields on the wire. Keeping them apart matters because a node can
// carry a marker while owning no slots at all, and the two cases mean different
// things to a caller deciding whether a node participates in the slot map.
//
// Fields are limited to what callers need, for a minimal memory footprint.
type ClusterNode struct {
	Id    string
	Host  string // bare host from the endpoint field, unbracketed for IPv6
	Flags NodeFlags
	// PingSent is when the viewer sent the ping this node has not answered
	// yet, in Unix seconds, or 0 when none is pending. Seconds fit beside
	// Flags without growing the struct.
	PingSent    uint32
	PrimaryId   string // "-" on a primary line, the primary's ID on a replica
	ConfigEpoch int64
	Slots       []SlotsRange
	Migrating   []SlotMigration
	Importing   []SlotMigration
}

// NodeFlags is the set of flags on a CLUSTER NODES line.
type NodeFlags uint16

const (
	FlagMyself NodeFlags = 1 << iota
	FlagMaster
	FlagSlave
	FlagPFail
	FlagFail
	FlagHandshake
	FlagNoAddr
	FlagNoFailover
	FlagNoFlags
)

// Has reports whether f has any of the given flags.
func (f NodeFlags) Has(flags NodeFlags) bool {
	return f&flags != 0
}

// String returns the flag names as CLUSTER NODES writes them, e.g. "myself,master".
func (f NodeFlags) String() string {
	var b strings.Builder
	for _, nf := range nodeFlagNames {
		if f.Has(nf.flag) {
			if b.Len() > 0 {
				b.WriteByte(',')
			}
			b.WriteString(nf.name)
		}
	}
	return b.String()
}

// Keep Valkey's order so String writes names in correct order.
var nodeFlagNames = [...]struct {
	flag NodeFlags
	name string
}{
	{FlagMyself, "myself"},
	{FlagMaster, "master"},
	{FlagSlave, "slave"},
	{FlagPFail, "fail?"},
	{FlagFail, "fail"},
	{FlagHandshake, "handshake"},
	{FlagNoAddr, "noaddr"},
	{FlagNoFailover, "nofailover"},
	{FlagNoFlags, "noflags"},
}

// flagNamed returns the flag with the given wire name, or 0 for a name Valkey
// does not write.
func flagNamed(name string) NodeFlags {
	for _, f := range nodeFlagNames {
		if f.name == name {
			return f.flag
		}
	}
	return 0
}

// parseNodeFlags reads the comma-separated flags field. A name outside the set
// above is dropped; no caller reads one.
func parseNodeFlags(s string) NodeFlags {
	var flags NodeFlags
	for s != "" {
		var name string
		name, s, _ = strings.Cut(s, ",")
		flags |= flagNamed(name)
	}
	return flags
}

// HasFlag reports whether the node has any of the given flags.
func (c *ClusterNode) HasFlag(flags NodeFlags) bool {
	return c.Flags.Has(flags)
}

// IsMyself reports whether this line describes the node that produced the
// output.
func (c *ClusterNode) IsMyself() bool {
	return c.HasFlag(FlagMyself)
}

// IsPrimary reports whether this line describes a primary.
func (c *ClusterNode) IsPrimary() bool {
	return c.HasFlag(FlagMaster)
}

// IsFailing reports whether the viewer considers this node down. "fail?"
// (pfail) counts: promoting pfail to fail needs gossip between a majority of
// primaries, so an entry can stay at fail? indefinitely once that majority is
// gone.
func (c *ClusterNode) IsFailing() bool {
	return c.HasFlag(FlagFail) || c.HasFlag(FlagPFail)
}

// HasNoAddress reports whether the viewer knows this node's ID but has no
// address for it.
func (c *ClusterNode) HasNoAddress() bool {
	return c.HasFlag(FlagNoAddr)
}

// IsAutomaticFailoverDisabled reports whether the node carries the nofailover
// flag, set for example by cluster-replica-no-failover. Such a replica does not
// promote itself, but still accepts CLUSTER FAILOVER TAKEOVER.
func (c *ClusterNode) IsAutomaticFailoverDisabled() bool {
	return c.HasFlag(FlagNoFailover)
}

// HasSlotAssignment reports whether the line carries any slot field, either an
// owned range or an in-flight migration marker. A primary with no slot field at
// all has not joined the slot map yet, whereas one holding only a marker is
// mid-reshard and is already part of it.
func (c *ClusterNode) HasSlotAssignment() bool {
	return len(c.Slots) > 0 || len(c.Migrating) > 0 || len(c.Importing) > 0
}

// FindMyself returns the entry flagged "myself", or nil when none carries it.
func FindMyself(nodes []ClusterNode) *ClusterNode {
	for i := range nodes {
		if nodes[i].IsMyself() {
			return &nodes[i]
		}
	}
	return nil
}

// findMyself returns the entry flagged "myself" from a pointer table, or nil
// when none carries it.
func findMyself(nodes []*ClusterNode) *ClusterNode {
	for _, entry := range nodes {
		if entry.IsMyself() {
			return entry
		}
	}
	return nil
}

// ParseClusterNodesMyself returns the entry flagged "myself" in CLUSTER NODES
// output, or nil when none carries it. Only lines containing "myself" are
// parsed, so a caller that needs the viewer alone does not pay for the table.
// A RESP3 verbatim-string "txt:" prefix is stripped.
func ParseClusterNodesMyself(raw string) *ClusterNode {
	for line := range strings.SplitSeq(strings.TrimPrefix(raw, "txt:"), "\n") {
		if !strings.Contains(line, "myself") {
			continue
		}
		// The substring can also sit in an id or hostname; the flag decides.
		if node, ok := parseClusterNodesLine(line, nil); ok && node.IsMyself() {
			return &node
		}
	}
	return nil
}

// ParseClusterNodes parses CLUSTER NODES output into one entry per node.
// Lines with fewer than clusterNodesMinFields fields are skipped, which covers
// the trailing empty line and any partial output. A RESP3 verbatim-string
// "txt:" prefix is stripped.
func ParseClusterNodes(raw string) []ClusterNode {
	return parseClusterNodes(raw, nil)
}

// parseClusterNodes is ParseClusterNodes with the node ids, hosts, primary ids
// and migration peers taken from strs, or copied when strs is nil.
func parseClusterNodes(raw string, strs *stringTable) []ClusterNode {
	raw = strings.TrimPrefix(raw, "txt:")
	// One entry per line at most. Growing the slice by append would allocate
	// about twice the final size on every one of the scrape's node tables. A
	// table beyond the cap still parses; the slice grows by append past it.
	nodes := make([]ClusterNode, 0, min(strings.Count(raw, "\n")+1, clusterNodesPreallocMax))
	for line := range strings.SplitSeq(raw, "\n") {
		if node, ok := parseClusterNodesLine(line, strs); ok {
			nodes = append(nodes, node)
		}
	}
	return nodes
}

// parseNodeTable parses CLUSTER NODES output into a slice of shared read-only
// *ClusterNode entries. When pool is non-nil, lines that parse to the same
// ClusterNode share one *ClusterNode across every peer table in the scrape.
// When pool is nil, each entry is freshly allocated with cloned strings.
func parseNodeTable(raw string, pool *nodePool) []*ClusterNode {
	raw = strings.TrimPrefix(raw, "txt:")
	nodes := make([]*ClusterNode, 0, min(strings.Count(raw, "\n")+1, clusterNodesPreallocMax))
	for line := range strings.SplitSeq(raw, "\n") {
		if pool != nil {
			if entry, ok := pool.getOrParse(line); ok {
				nodes = append(nodes, entry)
			}
			continue
		}
		if node, ok := parseClusterNodesLine(line, nil); ok {
			nodes = append(nodes, &node)
		}
	}
	return nodes
}

// nodeLine holds the raw substrings of every field parseClusterNodesLine reads
// from a CLUSTER NODES line. Two lines with the same nodeLine parse to the
// same ClusterNode (pong-recv and link-state are dropped), and lookup avoids
// parsing endpoint, flags, ping-sent, config-epoch and slots on cache hits.
type nodeLine struct {
	id          string
	endpoint    string
	flags       string
	primary     string
	pingSent    string
	configEpoch string
	slots       string
}

// nodePoolShards is the number of independent map shards in nodePool. Must be
// a power of two. 256 eliminates lock contention across scrapeConcurrency=32
// parallel scrapes of 500-node tables.
const nodePoolShards = 256

// nodePoolSnapshotLimit caps eager snapshot publication on small shards; past
// this size a fresh snapshot is published only once slow-path misses reach
// len(entries) (amortized O(1) per insert, preventing O(K^2) map copies).
const nodePoolSnapshotLimit = 8

type nodePoolShard struct {
	// snap holds an immutable snapshot of this shard's entries so cache hits
	// (99%+ of lookups in a scrape) are lock-free with a single atomic load.
	snap    atomic.Pointer[map[nodeLine]*ClusterNode]
	mu      sync.Mutex
	entries map[nodeLine]*ClusterNode
	misses  int
	// Pad to avoid false sharing between adjacent shards across cores.
	_ [64]byte
}

// nodePool deduplicates parsed *ClusterNode entries across all peer tables
// within one GetClusterState scrape. Entries are read-only and live as long as
// the returned ClusterState; the pool itself is discarded when the scrape ends.
type nodePool struct {
	shards [nodePoolShards]nodePoolShard
	strs   stringTable
}

func newNodePool() *nodePool {
	return &nodePool{}
}

func hashNodeID(id string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(id); i++ {
		h ^= uint32(id[i])
		h *= 16777619
	}
	return h
}

func (p *nodePool) getOrParse(line string) (*ClusterNode, bool) {
	key, ok := parseClusterNodesKey(line)
	if !ok {
		return nil, false
	}

	// Lines flagged "myself" appear only in the viewer's own reply, and lines
	// with a non-zero pending pingSent timestamp are viewer-specific during
	// outages. Skip the pool map for both so they never add pool churn or
	// contention, while still interning their IDs/hosts via p.strs.
	if key.pingSent != "0" || strings.Contains(key.flags, "myself") {
		node := buildClusterNode(key, &p.strs)
		return &node, true
	}

	shard := &p.shards[hashNodeID(key.id)&(nodePoolShards-1)]

	if m := shard.snap.Load(); m != nil {
		if entry, hit := (*m)[key]; hit {
			return entry, true
		}
	}

	shard.mu.Lock()
	if existing, hit := shard.entries[key]; hit {
		shard.misses++
		if shard.misses >= len(shard.entries) {
			shard.publishSnapshotLocked()
		}
		shard.mu.Unlock()
		return existing, true
	}

	node := buildClusterNode(key, &p.strs)
	// Own every string in the map key so the pool never retains a reply buffer.
	ownedKey := nodeLine{
		id:          node.Id,
		endpoint:    strings.Clone(key.endpoint),
		flags:       strings.Clone(key.flags),
		primary:     node.PrimaryId,
		pingSent:    strings.Clone(key.pingSent),
		configEpoch: strings.Clone(key.configEpoch),
		slots:       strings.Clone(key.slots),
	}
	if shard.entries == nil {
		shard.entries = make(map[nodeLine]*ClusterNode, nodePoolSnapshotLimit)
	}
	shard.entries[ownedKey] = &node
	shard.misses++
	if len(shard.entries) <= nodePoolSnapshotLimit || shard.misses >= len(shard.entries) {
		shard.publishSnapshotLocked()
	}
	shard.mu.Unlock()
	return &node, true
}

func (s *nodePoolShard) publishSnapshotLocked() {
	snap := make(map[nodeLine]*ClusterNode, len(s.entries))
	maps.Copy(snap, s.entries)
	s.snap.Store(&snap)
	s.misses = 0
}

// parseClusterNodesKey splits the fixed header of a CLUSTER NODES line without
// allocating. All string fields in the returned nodeLine slice directly into
// line and must not outlive it unless cloned.
func parseClusterNodesKey(line string) (nodeLine, bool) {
	var head [clusterNodesMinFields]string
	rest := line
	for i := range head {
		head[i], rest = nextField(rest)
		if head[i] == "" {
			return nodeLine{}, false
		}
	}

	return nodeLine{
		id:          head[0],
		endpoint:    head[1],
		flags:       head[2],
		primary:     head[3],
		pingSent:    head[4],
		configEpoch: head[6],
		slots:       trimASCIISpace(rest),
	}, true
}

func buildClusterNode(key nodeLine, strs *stringTable) ClusterNode {
	configEpoch, _ := strconv.ParseInt(key.configEpoch, 10, 64)
	if configEpoch < 0 {
		configEpoch = 0
	}

	node := ClusterNode{
		Id:          shared(key.id, strs),
		Host:        shared(hostFromClusterNodesEndpoint(key.endpoint), strs),
		Flags:       parseNodeFlags(key.flags),
		PrimaryId:   shared(key.primary, strs),
		PingSent:    unixSeconds(key.pingSent),
		ConfigEpoch: configEpoch,
	}

	// Owned ranges and migration markers are interleaved in the same trailing
	// fields. A range that does not parse drops the owned ranges of the line
	// and keeps the markers. A "[" field that is not a well-formed marker is
	// skipped.
	ranges := []SlotsRange{}
	rangesOK := true
	rest := key.slots
	for {
		var field string
		field, rest = nextField(rest)
		if field == "" {
			break
		}
		migration, direction, ok := parseSlotMigration(field, strs)
		switch {
		case !ok:
			if !rangesOK || strings.HasPrefix(field, "[") {
				continue
			}
			r, err := parseSlotsRange(field)
			if err != nil {
				rangesOK = false
				continue
			}
			ranges = append(ranges, r)
		case direction == slotMigrating:
			node.Migrating = append(node.Migrating, migration)
		default:
			node.Importing = append(node.Importing, migration)
		}
	}
	if rangesOK {
		node.Slots = ranges
	}

	return node
}

// parseClusterNodesLine parses a single CLUSTER NODES line. The bool is false
// when the line is too short to describe a node.
func parseClusterNodesLine(line string, strs *stringTable) (ClusterNode, bool) {
	key, ok := parseClusterNodesKey(line)
	if !ok {
		return ClusterNode{}, false
	}
	return buildClusterNode(key, strs), true
}

func trimASCIISpace(s string) string {
	start := 0
	for start < len(s) && isASCIISpace(s[start]) {
		start++
	}
	end := len(s)
	for end > start && isASCIISpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

// nextField returns the first field of s, which is delimited by ASCII
// whitespace, and the text after it. The field is empty when s has none left.
func nextField(s string) (field, rest string) {
	start := 0
	for start < len(s) && isASCIISpace(s[start]) {
		start++
	}
	end := start
	for end < len(s) && !isASCIISpace(s[end]) {
		end++
	}
	return s[start:end], s[end:]
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

// unixSeconds converts a millisecond Unix time from CLUSTER NODES to whole
// seconds, or 0 when it does not parse.
func unixSeconds(ms string) uint32 {
	v, err := strconv.ParseUint(ms, 10, 64)
	if err != nil {
		return 0
	}
	return uint32(min(v/1000, math.MaxUint32))
}

type slotMigrationDirection int

const (
	slotMigrating slotMigrationDirection = iota
	slotImporting
)

// parseSlotMigration parses an in-flight slot marker: "[5461->-<id>]" for a
// slot leaving this node and "[5461-<-<id>]" for one arriving. The bool is
// false for any field that is not a well-formed marker, including a plain slot
// range.
func parseSlotMigration(field string, strs *stringTable) (SlotMigration, slotMigrationDirection, bool) {
	if !strings.HasPrefix(field, "[") || !strings.HasSuffix(field, "]") {
		return SlotMigration{}, slotMigrating, false
	}
	body := field[1 : len(field)-1]

	direction := slotMigrating
	slotPart, peer, found := strings.Cut(body, "->-")
	if !found {
		direction = slotImporting
		slotPart, peer, found = strings.Cut(body, "-<-")
		if !found {
			return SlotMigration{}, slotMigrating, false
		}
	}

	slot, err := strconv.Atoi(slotPart)
	if err != nil || peer == "" {
		return SlotMigration{}, slotMigrating, false
	}
	return SlotMigration{Slot: slot, Peer: shared(peer, strs)}, direction, true
}

// shared returns s as a copy that is not part of the reply it was cut from,
// since cutting it from the reply would keep each reply alive. With strs,
// equal values share its copy. Without it each value gets its own copy, which
// suits a single line or table parsed outside a scrape.
func shared(s string, strs *stringTable) string {
	if strs == nil {
		return strings.Clone(s)
	}
	return strs.intern(s)
}

// stringTable holds one copy of each node id, host, primary id and migration
// peer a scrape parses. Every scraped node parses a table that lists all the
// nodes, so the same values repeat in each of them; with one copy per scrape,
// N tables of N entries keep N strings instead of N*N. It is safe for the
// scrape's parallel parses, and it lives only as long as the scrape.
type stringTable struct {
	m sync.Map // string -> string
}

func (t *stringTable) intern(s string) string {
	if v, ok := t.m.Load(s); ok {
		return v.(string)
	}
	// One conversion to any, used as both key and value.
	c := any(strings.Clone(s))
	v, _ := t.m.LoadOrStore(c, c)
	return v.(string)
}
