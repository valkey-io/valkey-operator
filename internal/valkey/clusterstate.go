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
	"cmp"
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	vclient "github.com/valkey-io/valkey-go"
	"golang.org/x/sync/errgroup"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// DialFunc returns a client for the Valkey node at address (host:port). The
// client belongs to whoever supplies the DialFunc; callers never call Close on
// it. It must be safe for concurrent calls: GetClusterState dials addresses in
// parallel.
type DialFunc func(ctx context.Context, address string) (vclient.Client, error)

// NodeState represents the current state of an inspected cluster node.
type NodeState struct {
	// Client is for commands only. It belongs to whoever supplies the
	// DialFunc; never call Close on it.
	Client      vclient.Client
	Address     string
	Port        int
	Id          string
	Flags       NodeFlags
	ShardId     string
	Info        map[string]string
	ClusterInfo map[string]string

	// nodes is this node's peer table, parsed once from CLUSTER NODES by the
	// scrape.
	nodes []ClusterNode
}

// KnowsNode reports whether this node's peer table holds an entry for the given
// node ID, i.e. whether gossip has introduced that member yet. An ID that only
// appears as another entry's primary, or as a migration marker peer, does not
// count.
func (n *NodeState) KnowsNode(id string) bool {
	for _, entry := range n.nodes {
		if entry.Id == id {
			return true
		}
	}
	return false
}

// SeesNodeAsPrimary reports whether this node's CLUSTER NODES table lists id
// as a confirmed primary (not in handshake). Valkey's CLUSTER REPLICATE rejects
// targets that the replica still believes are replicas or does not know yet.
func (n *NodeState) SeesNodeAsPrimary(id string) bool {
	for _, entry := range n.nodes {
		if entry.Id == id {
			return entry.IsPrimary() && !entry.HasFlag(FlagHandshake)
		}
	}
	return false
}

// SeesSlotsOwnedBy reports whether this node's peer table assigns every given
// slot to the node with the given ID. Gossip carries a node's ID before its
// slots, so KnowsNode can hold while this does not.
func (n *NodeState) SeesSlotsOwnedBy(id string, slots []int) bool {
	for _, entry := range n.nodes {
		if entry.Id != id {
			continue
		}
		for _, slot := range slots {
			if !slices.ContainsFunc(entry.Slots, func(r SlotsRange) bool { return r.Start <= slot && slot <= r.End }) {
				return false
			}
		}
		return true
	}
	return false
}

// PingUnansweredFor returns how long the node with the given ID has left this
// node's ping unanswered, by this node's clock: the ping-sent time of its
// entry against server_time_usec from the INFO of the same round trip. ok is
// false when no ping is pending or either time is missing.
func (n *NodeState) PingUnansweredFor(id string) (unanswered time.Duration, ok bool) {
	now, err := strconv.ParseInt(n.Info["server_time_usec"], 10, 64)
	if err != nil {
		return 0, false
	}
	for _, entry := range n.nodes {
		if entry.Id == id {
			if entry.PingSent == 0 {
				return 0, false
			}
			return time.Duration(now/1_000_000-int64(entry.PingSent)) * time.Second, true
		}
	}
	return 0, false
}

// ReplicationOffset returns this node's processed replication offset from
// INFO replication (slave_repl_offset), or -1 when it is unavailable. A higher
// value means the replica is more caught up with its primary.
func (n *NodeState) ReplicationOffset() int64 {
	v, ok := n.Info["slave_repl_offset"]
	if !ok {
		return -1
	}
	offset, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return -1
	}
	return offset
}

// HighestOffsetReplica returns the replica with the greatest replication offset,
// the one most caught up with its primary. Replicas whose offset is unavailable
// sort last and ties keep slice order. Returns nil for an empty slice.
func HighestOffsetReplica(replicas []*NodeState) *NodeState {
	var best *NodeState
	var bestOffset int64
	for _, replica := range replicas {
		if offset := replica.ReplicationOffset(); best == nil || offset > bestOffset {
			best, bestOffset = replica, offset
		}
	}
	return best
}

// ShardState represents the current state of a shard.
type ShardState struct {
	Id        string
	PrimaryId string
	Slots     []SlotsRange
	Nodes     []*NodeState
	// StalePrimaries also claim the slots, with a lower config epoch than
	// PrimaryId. Valkey demotes them once they hear from it.
	StalePrimaries []*NodeState
	// TiedPrimaries also claim the slots, with PrimaryId's config epoch.
	// PrimaryId has the lowest node ID, which Valkey keeps once they hear each other.
	TiedPrimaries []*NodeState
}

// ClusterState represents the current state of a cluster. It is a snapshot:
// queries memoise what they derive, so build a new ClusterState rather than
// changing it, or the shards and nodes it holds, after the first query. Do not
// copy it.
type ClusterState struct {
	Shards       []*ShardState
	PendingNodes []*NodeState

	// targets are the pod addresses this pass set out to scrape.
	targets map[string]struct{}

	// incomplete are the targets this pass did not keep, in address order.
	incomplete []IncompleteScrape

	// failedByMajority holds the node IDs IsNodeFailedByMajority reports,
	// built from the peer tables on first use.
	failedByMajorityOnce sync.Once
	failedByMajority     map[string]struct{}

	// maxMasterEpoch maps each node ID to the highest configEpoch any scraped
	// peer table lists for it as a non-failing primary, built once on first use.
	maxMasterEpochOnce sync.Once
	maxMasterEpoch     map[string]int64
}

// IncompleteScrape is a pod address a pass set out to scrape and did not keep.
// Id is the node's CLUSTER MYID when that command answered and a later one
// failed, and "" otherwise. Failed is FailedConnection when the dial or the
// round trip failed, and otherwise the command whose reply, an error or an
// empty reply, dropped the node. Slots are the ranges the node's own CLUSTER
// NODES line lists as a primary, when that reply came back.
type IncompleteScrape struct {
	Address string
	Id      string
	Failed  string
	Slots   []SlotsRange
}

// FailedConnection is IncompleteScrape.Failed for a node that never replied.
const FailedConnection = "connection"

// TotalSlots is the number of hash slots in a Valkey cluster (0-16383).
const TotalSlots = 16384

// SlotsRange is an interval or a single slot when Start and End are equal.
type SlotsRange struct {
	Start int
	End   int
}

func (s SlotsRange) String() string {
	if s.Start == s.End {
		return fmt.Sprintf("%d", s.Start)
	}
	return fmt.Sprintf("%d-%d", s.Start, s.End)
}

// FormatSlotsRanges formats a slice of SlotsRange as "0-100,500-600".
func FormatSlotsRanges(ranges []SlotsRange) string {
	parts := make([]string, len(ranges))
	for i, r := range ranges {
		parts[i] = r.String()
	}
	return strings.Join(parts, ",")
}

// GetClusterState connects to Valkey nodes and scrapes the current state.
//
// Nodes are dialled in parallel, so unreachable addresses cost about one dial
// timeout in all rather than one each. The state is built in address order
// whatever order the nodes answer in.
func GetClusterState(ctx context.Context, addresses []string, port int, dial DialFunc) *ClusterState {
	state := ClusterState{
		Shards:       make([]*ShardState, 0),
		PendingNodes: make([]*NodeState, 0),
		targets:      make(map[string]struct{}, len(addresses)),
	}
	for _, address := range addresses {
		state.targets[address] = struct{}{}
	}

	nodes, incomplete := scrapeNodes(ctx, addresses, port, dial)
	state.incomplete = incomplete
	for _, node := range nodes {
		if node != nil {
			// Check if node is pending to be added. A primary carrying only a
			// migration marker is mid-reshard and already part of the slot map,
			// so any slot assignment counts here, not just owned ranges.
			myself := node.Myself()
			if node.IsPrimary() && (myself == nil || !myself.HasSlotAssignment()) {
				// Node not part of any shard yet.
				state.PendingNodes = append(state.PendingNodes, node)
				continue
			}

			// Find a ShardState with the same ShardId as this node.
			var shard *ShardState
			idx := slices.IndexFunc(state.Shards, func(s *ShardState) bool { return s.Id == node.ShardId })
			if idx >= 0 {
				shard = state.Shards[idx]
			} else {
				// Not know yet, adding it.
				shard = &ShardState{
					Id:    node.ShardId,
					Nodes: make([]*NodeState, 0),
				}
				state.Shards = append(state.Shards, shard)
			}
			// Add node and update shard information.
			shard.Nodes = append(shard.Nodes, node)
			if node.IsPrimary() {
				shard.Slots = node.GetSlots()
				shard.PrimaryId = node.Id
			}
		}
	}
	state.adoptDrainedPrimaries()
	state.resolveRivalPrimaries()
	return &state
}

// scrapeConcurrency caps the dials in flight during one scrape. Correctness does
// not need it; it bounds the burst of TCP and TLS handshakes when nothing is
// pooled, as after an operator restart or a credential rotation.
const scrapeConcurrency = 32

// scrapeNodes scrapes each address in parallel and returns the results in
// address order, nil where a node was dropped, and the dropped addresses in the
// same order. It waits for every dial, even after ctx is cancelled: valkey-go
// dials a new client without the caller's context.
func scrapeNodes(ctx context.Context, addresses []string, port int, dial DialFunc) ([]*NodeState, []IncompleteScrape) {
	results := make([]*NodeState, len(addresses))
	dropped := make([]IncompleteScrape, len(addresses))
	strs := &stringTable{}
	var g errgroup.Group
	g.SetLimit(scrapeConcurrency)
	var panicked any
	var panicOnce sync.Once
	for i, address := range addresses {
		g.Go(func() error {
			// Hand a panic back to the caller's goroutine, where controller-runtime
			// recovers it. Here it would end the process.
			defer func() {
				if r := recover(); r != nil {
					panicOnce.Do(func() { panicked = r })
				}
			}()
			// Attempt to connect to the Valkey node and extract information.
			results[i], dropped[i] = getNodeState(ctx, address, port, dial, strs)
			return nil
		})
	}
	_ = g.Wait()
	if panicked != nil {
		panic(panicked)
	}
	var incomplete []IncompleteScrape
	for i, node := range results {
		if node == nil {
			incomplete = append(incomplete, dropped[i])
		}
	}
	return results, incomplete
}

// adoptDrainedPrimaries moves a slot-less pending primary into the shard of a
// replica that names it as its primary, when that shard has no primary of its
// own. A primary drained to zero slots keeps its replica and stays a primary
// (cluster-allow-replica-migration no): it leads an empty shard, it is not a
// node waiting to join. A scale-in reverted right after its drain leaves one
// behind. Any other slot-less primary, a scale-out leader before its replicas
// attach or a stray beside a slot-owning primary, stays pending.
func (s *ClusterState) adoptDrainedPrimaries() {
	pending := s.PendingNodes[:0]
	for _, node := range s.PendingNodes {
		idx := slices.IndexFunc(s.Shards, func(shard *ShardState) bool {
			return shard.PrimaryId == "" && slices.ContainsFunc(shard.Nodes, func(n *NodeState) bool {
				return n.PrimaryIdFromSelf() == node.Id
			})
		})
		if idx < 0 {
			pending = append(pending, node)
			continue
		}
		shard := s.Shards[idx]
		shard.Nodes = append(shard.Nodes, node)
		shard.PrimaryId = node.Id
	}
	s.PendingNodes = pending
}

// resolveRivalPrimaries picks one primary where several claim a shard's slots,
// as when a primary cut off from the bus outlives its replica's promotion. Like
// Valkey, it picks the highest config epoch, then the lowest node ID.
func (s *ClusterState) resolveRivalPrimaries() {
	for _, shard := range s.Shards {
		var rivals []*NodeState
		for _, n := range shard.Nodes {
			if n.isVotingPrimary() {
				rivals = append(rivals, n)
			}
		}
		if len(rivals) < 2 {
			continue
		}
		// Node ID order keeps the lists, and messages built from them, the same between passes.
		slices.SortFunc(rivals, func(a, b *NodeState) int { return cmp.Compare(a.Id, b.Id) })
		best := slices.MaxFunc(rivals, func(a, b *NodeState) int {
			return cmp.Or(cmp.Compare(a.ConfigEpoch(), b.ConfigEpoch()), cmp.Compare(b.Id, a.Id))
		})
		shard.PrimaryId = best.Id
		shard.Slots = best.GetSlots()
		for _, n := range rivals {
			switch {
			case n == best:
				// The winner is in neither list.
			case n.ConfigEpoch() < best.ConfigEpoch():
				shard.StalePrimaries = append(shard.StalePrimaries, n)
			default:
				shard.TiedPrimaries = append(shard.TiedPrimaries, n)
			}
		}
	}
}

// GetUnassignedSlots returns all unassigned slots
func (s *ClusterState) GetUnassignedSlots() []SlotsRange {
	remaining := []SlotsRange{{0, 16383}}
	for _, shard := range s.Shards {
		for _, slot := range shard.Slots {
			var next []SlotsRange //nolint:prealloc
			for _, base := range remaining {
				parts := SubtractSlotsRange(base, slot)
				next = append(next, parts...)
			}
			remaining = next
		}
	}
	return remaining
}

// UnlistedSlots returns the slots that no entry in any scraped CLUSTER NODES
// table lists, failed owners included. A node learns a primary's slots only
// from that primary's own messages, so a slot can be owned and still unlisted.
func (s *ClusterState) UnlistedSlots() []SlotsRange {
	remaining := []SlotsRange{{0, 16383}}
	for _, node := range s.AllNodes() {
		for _, entry := range node.nodes {
			for _, slot := range entry.Slots {
				var next []SlotsRange //nolint:prealloc
				for _, base := range remaining {
					next = append(next, SubtractSlotsRange(base, slot)...)
				}
				remaining = next
			}
		}
	}
	return remaining
}

// MaxCurrentEpoch returns the highest cluster_current_epoch reported by any
// scraped node in the cluster state.
func (s *ClusterState) MaxCurrentEpoch() int64 {
	var maxEpoch int64
	for _, node := range s.AllNodes() {
		if e := node.CurrentEpoch(); e > maxEpoch {
			maxEpoch = e
		}
	}
	return maxEpoch
}

// ListedSlotOwnerMaxEpoch reports whether any entry in any scraped CLUSTER NODES
// table lists a slot overlapping ranges, together with the highest configEpoch
// among those listed owners.
func (s *ClusterState) ListedSlotOwnerMaxEpoch(ranges []SlotsRange) (bool, int64) {
	if len(ranges) == 0 {
		return false, 0
	}
	var listed bool
	var maxEpoch int64
	for _, node := range s.AllNodes() {
		for _, entry := range node.nodes {
			if !slotsOverlap(entry.Slots, ranges) {
				continue
			}
			listed = true
			if entry.ConfigEpoch > maxEpoch {
				maxEpoch = entry.ConfigEpoch
			}
		}
	}
	return listed, maxEpoch
}

// IncompleteHasSlots reports whether id answered CLUSTER MYID during this
// scrape with a non-empty slot assignment before a later command failed.
func (s *ClusterState) IncompleteHasSlots(id string) bool {
	if id == "" {
		return false
	}
	for _, inc := range s.incomplete {
		if inc.Id == id && len(inc.Slots) > 0 {
			return true
		}
	}
	return false
}

// GhostReplicaMaxEpoch reports whether any scraped peer's CLUSTER NODES table
// lists replicaID as a non-failing, slotless primary with a configEpoch
// strictly higher than primaryEpoch, together with the highest such
// configEpoch. Peers in that state ignore replica announcements from replicaID
// at primaryEpoch as stale until the primary's configEpoch exceeds that ghost
// epoch. Slot-owning primary entries are excluded so a real failover captured
// mid-scrape is never mistaken for a ghost master.
//
// The underlying node-to-epoch index is built once per ClusterState snapshot,
// so per-replica lookups are O(1).
func (s *ClusterState) GhostReplicaMaxEpoch(replicaID string, primaryEpoch int64) (bool, int64) {
	if replicaID == "" {
		return false, 0
	}
	s.maxMasterEpochOnce.Do(s.buildMaxMasterEpoch)
	epoch, ok := s.maxMasterEpoch[replicaID]
	if !ok || epoch <= primaryEpoch {
		return false, 0
	}
	return true, epoch
}

func (s *ClusterState) buildMaxMasterEpoch() {
	epochs := make(map[string]int64)
	for _, node := range s.AllNodes() {
		for _, entry := range node.nodes {
			if !entry.IsPrimary() || entry.IsFailing() || len(entry.Slots) > 0 {
				continue
			}
			if entry.ConfigEpoch > epochs[entry.Id] {
				epochs[entry.Id] = entry.ConfigEpoch
			}
		}
	}
	s.maxMasterEpoch = epochs
}

// AssignableSlots returns the unassigned slots a new primary can be given:
// GetUnassignedSlots without the slots of the primaries heldPrimaries reports.
// Such a primary can still be serving them, for example when only its CLUSTER
// INFO failed, and a new primary given them would take them over with a
// higher config epoch. While a replica follows one whose slots no scraped
// table lists, it may own any free range, so none is assignable.
// GetUnassignedSlots still counts all of these as unassigned.
func (s *ClusterState) AssignableSlots() []SlotsRange {
	held, unknown := s.heldPrimaries()
	if unknown {
		return nil
	}
	free := s.GetUnassignedSlots()
	for _, h := range held {
		free = subtractSlots(free, h.slots)
	}
	return free
}

// heldPrimary is a primary this pass did not scrape whose slots stay held.
type heldPrimary struct {
	slots    []SlotsRange
	hosts    []string // where the tables list it
	followed bool
}

// HeldPrimary is a primary whose slots AssignableSlots holds back. Host is
// where it answered CLUSTER MYID this pass, or else the lowest address a
// scraped table lists for it, or "" when none does. ReplicaFollows is true
// while a replica still follows it.
type HeldPrimary struct {
	Id             string
	Host           string
	ReplicaFollows bool
}

// HeldPrimaries returns the primaries whose slots AssignableSlots holds back,
// sorted by id. A primary a replica follows is listed even while no scraped
// table lists its slots, when AssignableSlots holds every free slot for it.
func (s *ClusterState) HeldPrimaries() []HeldPrimary {
	held, _ := s.heldPrimaries()
	out := make([]HeldPrimary, 0, len(held))
	for id, h := range held {
		host := ""
		if i := slices.IndexFunc(s.incomplete, func(inc IncompleteScrape) bool { return inc.Id == id }); i >= 0 {
			host = s.incomplete[i].Address
		} else if len(h.hosts) > 0 {
			host = slices.Min(h.hosts)
		}
		out = append(out, HeldPrimary{Id: id, Host: host, ReplicaFollows: h.followed})
	}
	slices.SortFunc(out, func(a, b HeldPrimary) int { return strings.Compare(a.Id, b.Id) })
	return out
}

// heldPrimaries returns, by id, the primaries this pass did not scrape whose
// slots are not free for a new primary, and whether a replica follows one that
// no scraped table lists with slots. A primary's slots are held:
//   - while a replica follows it, wherever its pod is: the replica holds the
//     keys and can be promoted with the slots;
//   - once it answered CLUSTER MYID before a later command failed, wherever the
//     tables list it, along with the slots its own table lists, which peers may
//     not have learned yet;
//   - while a table lists it at a pod address no other node answered.
//
// A primary whose address answered as another id has been replaced, so its
// slots are free unless one of the first two holds it.
func (s *ClusterState) heldPrimaries() (map[string]*heldPrimary, bool) {
	scraped, reachableByAddress := indexScrapedNodes(s.AllNodes())
	followed := s.followedPrimaries(scraped, reachableByAddress)
	held := make(map[string]*heldPrimary)
	for id := range followed {
		if _, found := scraped[id]; !found {
			held[id] = &heldPrimary{followed: true}
		}
	}
	hold := func(id string) *heldPrimary {
		if held[id] == nil {
			held[id] = &heldPrimary{}
		}
		return held[id]
	}
	answered := make(map[string]struct{})
	for _, inc := range s.incomplete {
		if inc.Id == "" {
			continue
		}
		answered[inc.Id] = struct{}{}
		if len(inc.Slots) > 0 {
			h := hold(inc.Id)
			h.slots = append(h.slots, inc.Slots...)
		}
	}
	for _, node := range s.AllNodes() {
		for _, entry := range node.nodes {
			if entry.IsMyself() || !entry.IsPrimary() {
				continue
			}
			if _, found := scraped[entry.Id]; found {
				continue
			}
			if _, isFollowed := followed[entry.Id]; !isFollowed {
				if len(entry.Slots) == 0 {
					continue
				}
				if _, isAnswered := answered[entry.Id]; !isAnswered && !s.isUnreplacedTarget(entry, reachableByAddress) {
					continue
				}
			}
			h := hold(entry.Id)
			h.slots = append(h.slots, entry.Slots...)
			if entry.Host != "" && !slices.Contains(h.hosts, entry.Host) {
				h.hosts = append(h.hosts, entry.Host)
			}
		}
	}
	return held, s.followsUnknownSlots(scraped, followed)
}

// indexScrapedNodes indexes nodes by ID and pod address. A scraped node always
// has both; the empty checks guard hand-built test states.
func indexScrapedNodes(nodes []*NodeState) (scraped map[string]struct{}, reachableByAddress map[string]string) {
	scraped = make(map[string]struct{}, len(nodes))
	reachableByAddress = make(map[string]string, len(nodes))
	for _, node := range nodes {
		if node.Id == "" {
			continue
		}
		scraped[node.Id] = struct{}{}
		if node.Address != "" {
			reachableByAddress[node.Address] = node.Id
		}
	}
	return scraped, reachableByAddress
}

// isUnreplacedTarget reports whether entry.Host is a current scrape target
// address that did not answer this pass under a different (replacement) node
// ID. Shared by heldPrimaries, followedPrimariesForNodes, and
// buildPartitionInfo so unscraped nodes at active pod addresses stay protected.
func (s *ClusterState) isUnreplacedTarget(entry ClusterNode, reachableByAddress map[string]string) bool {
	if entry.Host == "" {
		return false
	}
	if _, isPod := s.targets[entry.Host]; !isPod {
		return false
	}
	if id, ok := reachableByAddress[entry.Host]; ok && id != entry.Id {
		return false
	}
	return true
}

// slotsOverlap reports whether a range in a shares a slot with one in b.
func slotsOverlap(a, b []SlotsRange) bool {
	for _, x := range a {
		for _, y := range b {
			if x.Start <= y.End && y.Start <= x.End {
				return true
			}
		}
	}
	return false
}

// subtractSlots returns free without the slots in remove.
func subtractSlots(free, remove []SlotsRange) []SlotsRange {
	for _, r := range remove {
		var next []SlotsRange //nolint:prealloc
		for _, base := range free {
			next = append(next, SubtractSlotsRange(base, r)...)
		}
		free = next
	}
	return free
}

// followedPrimaries returns the ids of the primaries some replica follows. A
// scraped node's own myself line decides for that node. A replica this pass
// did not scrape counts from a peer's table while its address is a pod address
// no other node answered, as a primary does in heldPrimaries: a failed
// scrape, such as one CLUSTER INFO error, must not end the hold.
func (s *ClusterState) followedPrimaries(scraped map[string]struct{}, reachableByAddress map[string]string) map[string]struct{} {
	return s.followedPrimariesForNodes(s.AllNodes(), scraped, reachableByAddress)
}

func (s *ClusterState) followedPrimariesForNodes(nodes []*NodeState, scraped map[string]struct{}, reachableByAddress map[string]string) map[string]struct{} {
	followed := make(map[string]struct{})
	for _, node := range nodes {
		for _, entry := range node.nodes {
			if entry.IsPrimary() || entry.PrimaryId == "" || entry.PrimaryId == "-" {
				continue
			}
			// A myself line is a scraped replica's own view of its primary and
			// counts as it is.
			if !entry.IsMyself() {
				// Other nodes' gossip about a replica that answered this pass
				// may be stale, so ignore it.
				if _, found := scraped[entry.Id]; found {
					continue
				}
				if !s.isUnreplacedTarget(entry, reachableByAddress) {
					continue
				}
			}
			followed[entry.PrimaryId] = struct{}{}
		}
	}
	return followed
}

// followsUnknownSlots reports whether a replica follows a primary that this
// pass did not scrape and that no scraped table lists with slots. Only a
// primary's own shard learns its slots; a node that joined later lists it
// without them. Such a primary may own any free range, so none is assignable
// until a replica is promoted with the slots or answers again.
func (s *ClusterState) followsUnknownSlots(scraped, followed map[string]struct{}) bool {
	owners := make(map[string]struct{})
	for _, node := range s.AllNodes() {
		for _, entry := range node.nodes {
			if entry.IsPrimary() && len(entry.Slots) > 0 {
				owners[entry.Id] = struct{}{}
			}
		}
	}
	for id := range followed {
		if _, found := scraped[id]; found {
			continue
		}
		if _, known := owners[id]; !known {
			return true
		}
	}
	return false
}

// FindShardForAddress returns the shard containing a node with the given IP
// address, or nil if no shard contains that address.
func (s *ClusterState) FindShardForAddress(address string) *ShardState {
	for _, shard := range s.Shards {
		for _, node := range shard.Nodes {
			if node.Address == address {
				return shard
			}
		}
	}
	return nil
}

// HasAddress reports whether the node at the given address answered the scrape,
// whether it joined a shard or is still pending. It distinguishes "unreachable"
// from "reachable but not in any shard", which FindShardForAddress alone cannot.
func (s *ClusterState) HasAddress(address string) bool {
	for _, node := range s.AllNodes() {
		if node.Address == address {
			return true
		}
	}
	return false
}

// GetPrimaryNode returns the primary NodeState object
func (s *ShardState) GetPrimaryNode() *NodeState {
	idx := slices.IndexFunc(s.Nodes, func(n *NodeState) bool { return n.Id == s.PrimaryId })
	if idx >= 0 {
		return s.Nodes[idx]
	}
	return nil
}

// GetSyncedReplicas returns replica nodes that are connected, follow this
// shard's current primary, have their replication link up
// (master_link_status:up), and are not loading or syncing an RDB. A replica
// that a majority of the other reachable nodes report as failing ("fail" or
// "fail?") is excluded. That view has to come from the peers, since a node's
// own CLUSTER NODES entry never carries a failure flag, and it has to be a
// majority, since a node cut off from the bus flags every peer in its own
// table and would otherwise leave no failover target anywhere.
func (s *ShardState) GetSyncedReplicas(state *ClusterState) []*NodeState {
	var replicas []*NodeState
	for _, node := range s.Nodes {
		if node.Id == s.PrimaryId {
			continue
		}
		if state.IsNodeFailedByMajority(node.Id) {
			continue
		}
		if node.Info["master_link_status"] != "up" {
			continue
		}
		if node.Info["loading"] == "1" || node.Info["master_sync_in_progress"] == "1" {
			continue
		}
		if followed := node.PrimaryIdFromSelf(); followed != "" && followed != s.PrimaryId {
			continue
		}
		replicas = append(replicas, node)
	}
	return replicas
}

// SetClusterNodesForTesting replaces the node's peer table with one parsed
// from raw CLUSTER NODES output. The scrape fills the table for reachable nodes;
// tests in other packages use this to build a node with a particular view of
// its peers, and nothing else should.
func (n *NodeState) SetClusterNodesForTesting(raw string) {
	n.nodes = ParseClusterNodes(raw)
}

// NoteIncompleteForTesting records a pod address the pass did not keep, as
// GetClusterState does for a dropped node; the address counts as one the pass
// set out to scrape. Tests in other packages use this to build such a state,
// and nothing else should.
func (s *ClusterState) NoteIncompleteForTesting(address, id, failed string, slots ...SlotsRange) {
	if s.targets == nil {
		s.targets = make(map[string]struct{})
	}
	s.targets[address] = struct{}{}
	s.incomplete = append(s.incomplete, IncompleteScrape{Address: address, Id: id, Failed: failed, Slots: slots})
}

// Myself returns this node's own entry from its last CLUSTER NODES scrape, or
// nil when the output held no "myself" line.
func (n *NodeState) Myself() *ClusterNode {
	return FindMyself(n.nodes)
}

// GetSlots returns the slot ranges this node owns, in CLUSTER NODES order.
// Owned ranges only: in-flight migration markers are held separately on
// ClusterNode and are not assignable slots. Returns nil for a replica or when
// the output held no "myself" line.
func (n *NodeState) GetSlots() []SlotsRange {
	myself := n.Myself()
	if myself == nil || !myself.IsPrimary() {
		return nil
	}
	return myself.Slots
}

// IsPrimary return true if this is a primary node.
func (n *NodeState) IsPrimary() bool {
	return n.Flags.Has(FlagMaster)
}

// CurrentEpoch returns the cluster's current epoch as reported by this node's
// CLUSTER INFO output.
func (n *NodeState) CurrentEpoch() int64 {
	if epoch, err := strconv.ParseInt(n.ClusterInfo["cluster_current_epoch"], 10, 64); err == nil {
		return epoch
	}
	return 0
}

// ConfigEpoch returns cluster_my_epoch from this node's CLUSTER INFO output.
func (n *NodeState) ConfigEpoch() int64 {
	if epoch, err := strconv.ParseInt(n.ClusterInfo["cluster_my_epoch"], 10, 64); err == nil {
		return epoch
	}
	return 0
}

// IsIsolated returns true if the node's cluster_known_nodes is <= 1,
// meaning it hasn't been introduced to any other cluster member yet.
func (n *NodeState) IsIsolated() bool {
	sval, ok := n.ClusterInfo["cluster_known_nodes"]
	if !ok {
		return false
	}
	val, err := strconv.Atoi(sval)
	return err == nil && val <= 1
}

// HasConfirmedPeer reports whether this node knows at least one reachable peer
// whose CLUSTER MEET handshake has completed. CLUSTER INFO's cluster_known_nodes
// counts in-flight handshake entries too, so a node whose MEET is blocked on
// the cluster bus appears non-isolated until the handshake times out. Entries
// flagged fail/fail? or noaddr do not count as confirmed peers either. When
// CLUSTER NODES was not populated (for example in unit tests that only set
// ClusterInfo), this falls back to !IsIsolated().
func (n *NodeState) HasConfirmedPeer() bool {
	if len(n.nodes) == 0 {
		return !n.IsIsolated()
	}
	for _, entry := range n.nodes {
		if !entry.IsMyself() && !entry.HasFlag(FlagHandshake) && !entry.IsFailing() && !entry.HasNoAddress() {
			return true
		}
	}
	return false
}

// IsReplicationInSync returns true if this replica node has its replication
// link up (master_link_status:up in INFO REPLICATION). Primary nodes always
// return true since they don't have a replication link to check.
func (n *NodeState) IsReplicationInSync() bool {
	if n.IsPrimary() {
		return true
	}
	return n.Info["master_link_status"] == "up"
}

// HasReplicaOf returns true if any reachable node in the cluster state reports
// itself as a replica of the given node ID. This is used to prevent
// CLUSTER FORGET from racing with auto-failover: forgetting a failed
// primary from other primaries removes it from their node tables, which
// prevents them from voting in the replica's failover election.
func (s *ClusterState) HasReplicaOf(nodeId string) bool {
	for _, shard := range s.Shards {
		for _, node := range shard.Nodes {
			if node.PrimaryIdFromSelf() == nodeId {
				return true
			}
		}
	}
	return false
}

// clusterSize returns cluster_size from CLUSTER INFO: cluster->size in Valkey,
// every primary that owns slots, reachable or not. Takes the largest value any
// scraped node reports, in case gossip has not fully propagated.
func (s *ClusterState) clusterSize() int {
	var size int
	for _, shard := range s.Shards {
		for _, node := range shard.Nodes {
			if n, err := strconv.Atoi(node.ClusterInfo["cluster_size"]); err == nil && n > size {
				size = n
			}
		}
	}
	return size
}

// HasFailoverQuorum returns true if a majority of slot-owning primaries are
// reachable. Valkey requires a majority of primaries to vote in a failover
// election; if quorum is unreachable, no automatic failover can succeed.
// Uses cluster_size from CLUSTER INFO (total primaries with slots, including
// failed ones) as the denominator.
func (s *ClusterState) HasFailoverQuorum() bool {
	if len(s.Shards) == 0 {
		return false
	}
	var reachablePrimaries int
	var owned []SlotsRange
	for _, shard := range s.Shards {
		if shard.GetPrimaryNode() != nil && len(shard.Slots) > 0 {
			reachablePrimaries++
			owned = append(owned, shard.Slots...)
		}
	}
	// A primary that answered and then failed a later command is up, but not
	// in Shards. Count it when its own table lists slots, or one CLUSTER INFO
	// failure would cost the quorum. Its table can be stale, as when it was cut
	// off from the cluster bus while its replica took over, so it is not counted
	// once the cluster has failed it or a counted primary owns any of those
	// slots.
	for _, inc := range s.incomplete {
		if inc.Id == "" || len(inc.Slots) == 0 || s.IsNodeFailedByMajority(inc.Id) || slotsOverlap(inc.Slots, owned) {
			continue
		}
		owned = append(owned, inc.Slots...)
		reachablePrimaries++
	}
	clusterSize := s.clusterSize()
	if clusterSize == 0 {
		return false
	}
	return reachablePrimaries > (clusterSize / 2)
}

// IsNodeFailedByMajority reports whether nodeId is down by the evidence the
// peers hold, weighing the two flags the way Valkey does. A confirmed "fail"
// is authoritative from any viewer: Valkey only sets it once a majority of
// primaries reported the node unreachable, and then broadcasts it, so one
// table carrying it already stands for a cluster-wide decision. A "fail?" is
// one node's own opinion, and a node cut off from the cluster bus marks every
// peer that way in its own table, so it counts only with the quorum Valkey
// itself requires before promoting it: reports from at least size/2+1 voting
// primaries, where size is cluster_size from CLUSTER INFO, every primary that
// owns slots. That is cluster->size in Valkey and the denominator
// HasFailoverQuorum already uses, so a primary the scrape never reached, or
// one that has no entry for nodeId yet, still counts as a voter that has not
// reported. A replica's suspicion never reaches that vote. IsNodeFailed keeps
// the any-viewer rule for both flags on the takeover path, where one report
// is the trigger.
func (s *ClusterState) IsNodeFailedByMajority(nodeId string) bool {
	s.failedByMajorityOnce.Do(s.buildFailedByMajority)
	_, failed := s.failedByMajority[nodeId]
	return failed
}

// buildFailedByMajority applies the IsNodeFailedByMajority rules to every
// entry of every shard member's table in one pass.
func (s *ClusterState) buildFailedByMajority() {
	failed := make(map[string]struct{})
	reports := make(map[string]int)
	for _, shard := range s.Shards {
		for _, node := range shard.Nodes {
			voting := node.isVotingPrimary()
			for i := range node.nodes {
				entry := &node.nodes[i]
				// Most entries carry no flag, so test that before the ID.
				if !entry.IsFailing() || entry.Id == node.Id {
					continue
				}
				if entry.HasFlag(FlagFail) {
					failed[entry.Id] = struct{}{}
				} else if voting {
					reports[entry.Id]++
				}
			}
		}
	}
	if size := s.clusterSize(); size > 0 {
		for id, n := range reports {
			if n >= size/2+1 {
				failed[id] = struct{}{}
			}
		}
	}
	s.failedByMajority = failed
}

// isVotingPrimary mirrors clusterNodeIsVotingPrimary: a primary that owns
// slots, which is the only kind of node whose failure reports Valkey counts.
func (n *NodeState) isVotingPrimary() bool {
	myself := n.Myself()
	return n.IsPrimary() && myself != nil && myself.HasSlotAssignment()
}

// IsNodeFailed returns true if any reachable node reports the given node ID as
// "fail" or "fail?" in CLUSTER NODES. Includes "fail?" (pfail) because when
// majority of primaries are down, pfail can never promote to fail.
func (s *ClusterState) IsNodeFailed(nodeId string) bool {
	for _, shard := range s.Shards {
		for _, node := range shard.Nodes {
			for _, entry := range node.nodes {
				if entry.Id == nodeId && entry.IsFailing() {
					return true
				}
			}
		}
	}
	return false
}

// BestReplicaOf returns the replica with the highest replication offset
// that references the given primary ID, or nil if none found.
func (s *ClusterState) BestReplicaOf(primaryId string) *NodeState {
	var replicas []*NodeState
	for _, shard := range s.Shards {
		for _, node := range shard.Nodes {
			if node.PrimaryIdFromSelf() == primaryId {
				replicas = append(replicas, node)
			}
		}
	}
	return HighestOffsetReplica(replicas)
}

// PrimaryIdFromSelf returns the primary node ID that this node reports as its
// own primary in CLUSTER NODES. Returns "-" for primaries, the primary's node
// ID for replicas, and "" when the output held no "myself" line.
func (n *NodeState) PrimaryIdFromSelf() string {
	if myself := n.Myself(); myself != nil {
		return myself.PrimaryId
	}
	return ""
}

// AllNodes returns every reachable node in the state: shard members first,
// then pending nodes.
func (s *ClusterState) AllNodes() []*NodeState {
	var nodes []*NodeState
	for _, shard := range s.Shards {
		nodes = append(nodes, shard.Nodes...)
	}
	return append(nodes, s.PendingNodes...)
}

// FindNodeById returns the reachable node with the given cluster node ID, or
// nil if no such node was scraped.
func (s *ClusterState) FindNodeById(id string) *NodeState {
	for _, node := range s.AllNodes() {
		if node.Id == id {
			return node
		}
	}
	return nil
}

// NodeAnswered reports whether id answered CLUSTER MYID this pass, including a
// node dropped because a later command failed.
func (s *ClusterState) NodeAnswered(id string) bool {
	if s.FindNodeById(id) != nil {
		return true
	}
	return id != "" && slices.ContainsFunc(s.incomplete, func(inc IncompleteScrape) bool { return inc.Id == id })
}

// IncompleteScrapes returns the pod addresses this pass did not keep, in
// address order.
func (s *ClusterState) IncompleteScrapes() []IncompleteScrape {
	return slices.Clone(s.incomplete)
}

// NodeView is what the scraped nodes report for one node ID.
type NodeView struct {
	Scraped   bool     // the node answered and its own myself line is the view
	Hosts     []string // its scrape address, or every host the tables list for it
	OwnsSlots bool
	// ListedWithSlots is whether any scraped table, its own or a peer's, lists
	// it with slots. The scrape is not one snapshot, so a peer can show a
	// promotion the node's own earlier line does not.
	ListedWithSlots bool
	PrimaryIDs      []string // primaries it is listed as replicating; at most one when Scraped
}

// NodeViews returns one view per node ID any scraped node knows. A node that
// answered is judged by its own myself line alone, since a cut-off peer can
// hold a stale entry for it. Any other ID takes the union of the entries
// across all scraped tables.
func (s *ClusterState) NodeViews() map[string]NodeView {
	nodes := s.AllNodes()
	views := make(map[string]NodeView)

	for _, n := range nodes {
		myself := n.Myself()
		if myself == nil {
			continue
		}
		owns := myself.HasSlotAssignment()
		v := NodeView{Scraped: true, Hosts: []string{n.Address}, OwnsSlots: owns, ListedWithSlots: owns}
		if p := primaryIDOf(myself); p != "" {
			v.PrimaryIDs = []string{p}
		}
		views[n.Id] = v
	}

	merge := func(id, host string, entry *ClusterNode) {
		v := views[id]
		if entry != nil && entry.HasSlotAssignment() {
			v.ListedWithSlots = true
		}
		if v.Scraped {
			views[id] = v
			return
		}
		if host != "" && !slices.Contains(v.Hosts, host) {
			v.Hosts = append(v.Hosts, host)
		}
		if entry != nil {
			v.OwnsSlots = v.OwnsSlots || entry.HasSlotAssignment()
			if p := primaryIDOf(entry); p != "" && !slices.Contains(v.PrimaryIDs, p) {
				v.PrimaryIDs = append(v.PrimaryIDs, p)
			}
		}
		views[id] = v
	}

	for _, n := range nodes {
		if n.Myself() == nil {
			merge(n.Id, n.Address, nil)
		}
		for i := range n.nodes {
			merge(n.nodes[i].Id, n.nodes[i].Host, &n.nodes[i])
		}
	}

	for id, v := range views {
		slices.Sort(v.Hosts)
		slices.Sort(v.PrimaryIDs)
		views[id] = v
	}
	return views
}

// primaryIDOf returns the primary a CLUSTER NODES entry replicates, or "" for a
// primary.
func primaryIDOf(e *ClusterNode) string {
	if e.PrimaryId == "-" {
		return ""
	}
	return e.PrimaryId
}

// hostFromClusterNodesEndpoint extracts the bare host from a CLUSTER NODES
// endpoint field (<ip:port@cport[,hostname]>). Valkey writes the endpoint with a
// bare IP, so an IPv6 host carries its own colons (fd00::2:6379@16379) and
// net.SplitHostPort rejects it as ambiguous; the last-colon fallback below
// handles that case. The result compares equal to the bare pod IP Kubernetes
// reports. Returns "" when the field has no host part.
func hostFromClusterNodesEndpoint(endpoint string) string {
	// Drop the cluster-bus suffix and the optional ,hostname after it.
	if i := strings.Index(endpoint, "@"); i != -1 {
		endpoint = endpoint[:i]
	}
	if host, _, err := net.SplitHostPort(endpoint); err == nil {
		return host
	}
	// Unbracketed IPv6 and entries with no port land here: cut at the last
	// colon, which is the port separator, and drop brackets if present.
	if i := strings.LastIndex(endpoint, ":"); i != -1 {
		return strings.Trim(endpoint[:i], "[]")
	}
	return ""
}

// hostnameFromClusterNodesEndpoint returns the announced hostname in a CLUSTER
// NODES endpoint field (<ip:port@cport[,hostname[,human-nodename]]>), or "".
func hostnameFromClusterNodesEndpoint(endpoint string) string {
	_, rest, _ := strings.Cut(endpoint, ",")
	hostname, _, _ := strings.Cut(rest, ",")
	return hostname
}

func (c *ClusterNode) matchesEndpoint(host, hostname string) bool {
	return (host != "" && c.Host == host) || (hostname != "" && c.Hostname == hostname)
}

// idsAt returns id, when set, and the node IDs the scraped tables list at
// host or hostname.
func (s *ClusterState) idsAt(id, host, hostname string) map[string]bool {
	ids := map[string]bool{}
	if id != "" {
		ids[id] = true
	}
	for _, n := range s.AllNodes() {
		for _, e := range n.nodes {
			if e.matchesEndpoint(host, hostname) {
				ids[e.Id] = true
			}
		}
	}
	return ids
}

// PeerSeesSlotsForMember reports whether a scraped table lists the member's
// recorded node ID id, or a node ID found at host (pod IP) or hostname, with
// slots or a migration marker, or names one in a migration marker, which
// Valkey writes only on the myself line of either end of the migration.
func (s *ClusterState) PeerSeesSlotsForMember(id, host, hostname string) bool {
	ids := s.idsAt(id, host, hostname)
	for _, n := range s.AllNodes() {
		for _, e := range n.nodes {
			if ids[e.Id] && e.HasSlotAssignment() {
				return true
			}
			for _, m := range slices.Concat(e.Migrating, e.Importing) {
				if ids[m.Peer] {
					return true
				}
			}
		}
	}
	return false
}

// HasUnidentifiableSlotOwner reports whether a scraped table lists slots or a
// migration marker for a node with neither address nor hostname, or a
// migration marker whose peer no table lists with either, such as a forgotten
// destination that may still hold keys: either could be any member. With
// requireHostnameForMigrations, for a member whose pod IP is unknown, a
// migration peer without a hostname counts too.
func (s *ClusterState) HasUnidentifiableSlotOwner(requireHostnameForMigrations bool) bool {
	all := s.AllNodes()
	hasEndpoint, hasHostname := map[string]bool{}, map[string]bool{}
	for _, n := range all {
		for _, e := range n.nodes {
			if e.HasSlotAssignment() && e.Host == "" && e.Hostname == "" {
				return true
			}
			hasEndpoint[e.Id] = hasEndpoint[e.Id] || e.Host != "" || e.Hostname != ""
			hasHostname[e.Id] = hasHostname[e.Id] || e.Hostname != ""
		}
	}
	for _, n := range all {
		for _, e := range n.nodes {
			for _, m := range slices.Concat(e.Migrating, e.Importing) {
				if !hasEndpoint[m.Peer] || (requireHostnameForMigrations && !hasHostname[m.Peer]) {
					return true
				}
			}
		}
	}
	return false
}

// IsMemberConfirmedFailed reports whether this scrape proves the member with
// recorded node ID id, at host (pod IP) or hostname, is down: some node was
// scraped; the member did not answer, at its pod IP (not even with an error)
// or under id or a node ID listed there at any address; and every table lists
// those IDs with "fail", since peers can hold different addresses for one node. With
// requirePeerFail, for a pod whose container may outlive its kubelet, every
// scraped shard member must also list it with "fail".
func (s *ClusterState) IsMemberConfirmedFailed(id, host, hostname string, requirePeerFail bool) bool {
	all := s.AllNodes()
	if (host == "" && hostname == "") || len(all) == 0 || (host != "" && (s.HasAddress(host) ||
		slices.ContainsFunc(s.incomplete, func(inc IncompleteScrape) bool { return inc.Address == host && inc.Failed != FailedConnection }))) {
		return false
	}
	ids := s.idsAt(id, host, hostname)
	for id := range ids {
		if s.NodeAnswered(id) {
			return false
		}
	}
	for _, n := range all {
		for _, e := range n.nodes {
			if ids[e.Id] && !e.HasFlag(FlagFail) {
				return false
			}
		}
	}
	if !requirePeerFail {
		return true
	}
	peers := 0
	for _, shard := range s.Shards {
		for _, viewer := range shard.Nodes {
			peers++
			if !slices.ContainsFunc(viewer.nodes, func(e ClusterNode) bool {
				return !e.IsMyself() && e.matchesEndpoint(host, hostname) && e.HasFlag(FlagFail)
			}) {
				return false
			}
		}
	}
	return peers > 0
}

// StaleAddressPeer pairs a viewer node with a reachable cluster member whose
// address in the viewer's node table is outdated.
type StaleAddressPeer struct {
	Viewer    *NodeState // node whose table holds the stale entry
	Reachable *NodeState // the same member, reachable at its current address
	Failing   bool       // the viewer flags the entry fail? or fail, the only kind gossip moves
}

// FindStaleAddressPeers detects cluster members that restarted with a new
// address while other nodes' tables (persisted in nodes.conf) still point at
// the old one. This happens when many pods restart at once — e.g. a full
// Kubernetes cluster restart — leaving no surviving member to gossip the new
// addresses from, so the cluster stays partitioned until the peers are
// re-introduced (see valkey-io/valkey-operator#275).
//
// A peer entry is stale when a node with the same cluster ID was scraped
// alive at a different address. Valkey takes a gossiped address only for a
// peer it flags fail? or fail, and an entry at a dead address can stay
// unflagged while gossip from nodes that reach the member keeps its pong time
// fresh, so an entry without those flags counts too. The member's own myself
// line does not decide this, since without cluster-announce-ip, as in Hostname
// mode, it keeps the old IP after a restart until a MEET reaches the member.
// CLUSTER NODES would show a client address announced with
// cluster-announce-client-ipv4 or -ipv6 in place of the member's IP, in every
// table, so spec.config reserves both. Entries whose ID matches no reachable
// node are genuinely dead and left for forgetStaleNodes.
func (s *ClusterState) FindStaleAddressPeers() []StaleAddressPeer {
	all := s.AllNodes()
	reachable := make(map[string]*NodeState, len(all))
	for _, node := range all {
		reachable[node.Id] = node
	}
	var stale []StaleAddressPeer
	for _, viewer := range all {
		for _, entry := range viewer.nodes {
			if entry.IsMyself() {
				continue
			}
			peer, ok := reachable[entry.Id]
			if !ok {
				continue
			}
			// A noaddr entry carries no endpoint at all (:0@0) — the ID is
			// known but no address ever completed a handshake. A reachable node
			// with that ID always needs re-introduction.
			if entry.HasNoAddress() {
				stale = append(stale, StaleAddressPeer{Viewer: viewer, Reachable: peer, Failing: entry.IsFailing()})
				continue
			}
			if entry.Host != "" && entry.Host != peer.Address {
				stale = append(stale, StaleAddressPeer{Viewer: viewer, Reachable: peer, Failing: entry.IsFailing()})
			}
		}
	}
	return stale
}

// PartitionMerge pairs a node from the anchor partition with a representative
// node from a disjoint partition that can be safely merged via CLUSTER MEET.
type PartitionMerge struct {
	Anchor         *NodeState
	Representative *NodeState
}

// SplitPartitionReport summarizes disjoint membership partitions found across
// the cluster's reachable nodes.
type SplitPartitionReport struct {
	// Merges lists one (Anchor, Representative) pair for each disjoint
	// partition whose slot ranges do not overlap with the anchor or other
	// partitions already queued to merge, and which has no CLUSTER MEET
	// handshake already in flight.
	Merges []PartitionMerge

	// ConflictingPartitions is the number of disjoint partitions skipped
	// because their owned slot ranges overlap with another partition.
	ConflictingPartitions int

	// ExternalPeerPartitions is the number of disjoint partitions skipped
	// because a member has an active peer outside this cluster's pod addresses.
	ExternalPeerPartitions int

	// HandshakesInProgress is the number of disjoint partitions skipped because
	// a CLUSTER MEET handshake is already in flight.
	HandshakesInProgress int
}

type slotBitset [TotalSlots / 64]uint64

func (b *slotBitset) addRanges(ranges []SlotsRange) {
	for _, r := range ranges {
		start := max(r.Start, 0)
		end := min(r.End, TotalSlots-1)
		for slot := start; slot <= end; slot++ {
			b[slot/64] |= 1 << (uint(slot) % 64)
		}
	}
}

func (b *slotBitset) overlaps(other *slotBitset) bool {
	for i := range b {
		if b[i]&other[i] != 0 {
			return true
		}
	}
	return false
}

func (b *slotBitset) unionWith(other *slotBitset) {
	for i := range b {
		b[i] |= other[i]
	}
}

func countSlotRanges(ranges []SlotsRange) int {
	total := 0
	for _, r := range ranges {
		if r.End >= r.Start {
			total += r.End - r.Start + 1
		}
	}
	return total
}

// SetTargetsForTesting replaces the scrape target address set on a hand-built
// ClusterState in tests outside this package.
func (s *ClusterState) SetTargetsForTesting(addresses ...string) {
	s.targets = make(map[string]struct{}, len(addresses))
	for _, a := range addresses {
		s.targets[a] = struct{}{}
	}
}

// HasExternalPeer reports whether n's CLUSTER NODES table contains a
// confirmed, non-failing peer that does not belong to this cluster's answered
// nodes or target pod addresses. Returns false when targets were not populated
// (for example in hand-built unit test states).
func (s *ClusterState) HasExternalPeer(n *NodeState) bool {
	if len(s.targets) == 0 || len(n.nodes) == 0 {
		return false
	}
	answered := make(map[string]struct{})
	for _, node := range s.AllNodes() {
		if node.Id != "" {
			answered[node.Id] = struct{}{}
		}
	}
	for _, inc := range s.incomplete {
		if inc.Id != "" {
			answered[inc.Id] = struct{}{}
		}
	}
	return nodeHasExternalPeer(n, answered, s.targets)
}

func nodeHasExternalPeer(n *NodeState, answered, targets map[string]struct{}) bool {
	if len(targets) == 0 {
		return false
	}
	for _, entry := range n.nodes {
		if entry.IsMyself() || entry.Id == "" || entry.HasFlag(FlagHandshake) {
			continue
		}
		if entry.IsFailing() || entry.HasNoAddress() {
			continue
		}
		if _, ok := answered[entry.Id]; ok {
			continue
		}
		if entry.Host != "" {
			if _, isPod := targets[entry.Host]; isPod {
				continue
			}
		}
		return true
	}
	return false
}

type partitionInfo struct {
	nodes                  []*NodeState
	rep                    *NodeState
	rank                   int
	slotCount              int
	slots                  slotBitset
	addrs                  map[string]struct{}
	hasExternalPeer        bool
	hasIncompleteHandshake bool
}

type splitScrapeContext struct {
	scraped            map[string]struct{}
	answered           map[string]struct{}
	reachableByAddress map[string]string
	incompleteSlots    map[string][]SlotsRange
	unscrapedAddrs     map[string]struct{}
}

func (s *ClusterState) buildSplitScrapeContext(nodes []*NodeState) splitScrapeContext {
	scraped, reachableByAddress := indexScrapedNodes(nodes)
	answered := make(map[string]struct{}, len(scraped)+len(s.incomplete))
	for id := range scraped {
		answered[id] = struct{}{}
	}
	sc := splitScrapeContext{
		scraped:            scraped,
		answered:           answered,
		reachableByAddress: reachableByAddress,
	}
	addUnscraped := func(addr string) {
		if addr == "" {
			return
		}
		if sc.unscrapedAddrs == nil {
			sc.unscrapedAddrs = make(map[string]struct{})
		}
		sc.unscrapedAddrs[addr] = struct{}{}
	}
	for _, inc := range s.incomplete {
		addUnscraped(inc.Address)
		if inc.Id == "" {
			continue
		}
		sc.answered[inc.Id] = struct{}{}
		if len(inc.Slots) > 0 {
			if sc.incompleteSlots == nil {
				sc.incompleteSlots = make(map[string][]SlotsRange)
			}
			sc.incompleteSlots[inc.Id] = append(sc.incompleteSlots[inc.Id], inc.Slots...)
		}
	}
	for addr := range s.targets {
		if _, ok := sc.reachableByAddress[addr]; !ok {
			addUnscraped(addr)
		}
	}
	return sc
}

// partitionComponents groups nodes into connected components using their
// confirmed (non-handshake) CLUSTER NODES peer IDs. Two reachable nodes that
// know each other, or share an active (non-failing) or answered unscraped peer
// ID, land in the same component. Dead/unanswered peers flagged fail, fail?, or
// noaddr are not used as bridges, so pending nodes cut off together when their
// MEET target dies remain distinguishable from the main cluster. Handshake
// entries carry random placeholder IDs and are never unioned.
func partitionComponents(nodes []*NodeState, answered map[string]struct{}) [][]*NodeState {
	parent := make(map[string]string, len(nodes))
	var find func(string) string
	find = func(id string) string {
		p, ok := parent[id]
		if !ok {
			parent[id] = id
			return id
		}
		if p != id {
			parent[id] = find(p)
		}
		return parent[id]
	}
	union := func(a, b string) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[rb] = ra
		}
	}

	for _, n := range nodes {
		find(n.Id)
		for _, entry := range n.nodes {
			if entry.IsMyself() || entry.Id == "" || entry.HasFlag(FlagHandshake) {
				continue
			}
			if _, ok := answered[entry.Id]; !ok && (entry.IsFailing() || entry.HasNoAddress()) {
				continue
			}
			union(n.Id, entry.Id)
		}
	}

	byRoot := make(map[string][]*NodeState)
	var roots []string
	for _, n := range nodes {
		root := find(n.Id)
		if _, exists := byRoot[root]; !exists {
			roots = append(roots, root)
		}
		byRoot[root] = append(byRoot[root], n)
	}
	components := make([][]*NodeState, 0, len(roots))
	for _, root := range roots {
		components = append(components, byRoot[root])
	}
	return components
}

// partitionNodeRank ranks a node as a MEET anchor/representative, matching
// findMeetTarget priority (1 best .. 5 lowest).
func (s *ClusterState) partitionNodeRank(n *NodeState, inShard map[string]bool, hasExternalPeer bool) (rank, slots int) {
	if n.IsPrimary() {
		if sc := countSlotRanges(n.GetSlots()); sc > 0 && !s.IsNodeFailedByMajority(n.Id) {
			return 1, sc
		}
	}
	if inShard[n.Id] {
		if !s.IsNodeFailedByMajority(n.Id) {
			return 2, 0
		}
		return 3, 0
	}
	if n.HasConfirmedPeer() && !hasExternalPeer {
		return 4, 0
	}
	return 5, 0
}

func (s *ClusterState) buildPartitionInfo(members []*NodeState, inShard map[string]bool, sc splitScrapeContext) partitionInfo {
	info := partitionInfo{
		nodes:                  members,
		rank:                   6,
		addrs:                  make(map[string]struct{}, len(members)),
		hasIncompleteHandshake: len(sc.unscrapedAddrs) > 0 && hasHandshakeTo(members, sc.unscrapedAddrs),
	}
	followedPrimaries := s.followedPrimariesForNodes(members, sc.scraped, sc.reachableByAddress)
	var repSlots int
	for _, n := range members {
		if n.Address != "" {
			info.addrs[n.Address] = struct{}{}
		}
		if n.IsPrimary() {
			info.slotCount += countSlotRanges(n.GetSlots())
		}
		for _, entry := range n.nodes {
			if !entry.IsMyself() && entry.Id != "" && !entry.HasFlag(FlagHandshake) {
				// A primary that answered CLUSTER MYID and CLUSTER NODES before
				// a later scrape command failed may own slots peers have not
				// learned yet; reserve them on any partition that knows it.
				if ownSlots := sc.incompleteSlots[entry.Id]; len(ownSlots) > 0 {
					info.slots.addRanges(ownSlots)
				}
			}
			if !entry.IsPrimary() || len(entry.Slots) == 0 {
				continue
			}
			// Only drop stale slot claims once peers mark an unscraped primary
			// failing or noaddr (unlike heldPrimaries, which also drops
			// non-failing replaced-address entries): a non-failing entry is
			// still treated as active by its partition (used as a bridge in
			// partitionComponents and checked by nodeHasExternalPeer), so its
			// slots stay reserved until peers mark it failed. Even when
			// failing, keep its slots while a member replica follows it, it
			// answered CLUSTER MYID this pass, or its address is an unreplaced
			// pod target.
			if !entry.IsMyself() && (entry.IsFailing() || entry.HasNoAddress()) {
				if _, ok := sc.answered[entry.Id]; !ok {
					if _, followed := followedPrimaries[entry.Id]; !followed && !s.isUnreplacedTarget(entry, sc.reachableByAddress) {
						continue
					}
				}
			}
			info.slots.addRanges(entry.Slots)
		}
		ext := nodeHasExternalPeer(n, sc.answered, s.targets)
		if ext {
			info.hasExternalPeer = true
		}
		r, scSlots := s.partitionNodeRank(n, inShard, ext)
		if info.rep == nil || r < info.rank ||
			(r == info.rank && scSlots > repSlots) ||
			(r == info.rank && scSlots == repSlots && n.Id < info.rep.Id) {
			info.rep = n
			info.rank = r
			repSlots = scSlots
		}
	}
	return info
}

func hasHandshakeTo(from []*NodeState, targets map[string]struct{}) bool {
	for _, n := range from {
		for _, entry := range n.nodes {
			if entry.HasFlag(FlagHandshake) {
				if _, ok := targets[entry.Host]; ok {
					return true
				}
			}
		}
	}
	return false
}

// handshakeGroups clusters partition indices connected by any active
// FlagHandshake entry between their member addresses.
func handshakeGroups(comps []partitionInfo) [][]int {
	parent := make([]int, len(comps))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
	}

	for i := range comps {
		for j := i + 1; j < len(comps); j++ {
			if hasHandshakeTo(comps[i].nodes, comps[j].addrs) || hasHandshakeTo(comps[j].nodes, comps[i].addrs) {
				union(i, j)
			}
		}
	}

	byRoot := make(map[int][]int)
	var roots []int
	for i := range comps {
		r := find(i)
		if _, exists := byRoot[r]; !exists {
			roots = append(roots, r)
		}
		byRoot[r] = append(byRoot[r], i)
	}
	groups := make([][]int, 0, len(roots))
	for _, r := range roots {
		groups = append(groups, byRoot[r])
	}
	return groups
}

// FindSplitPartitions inspects every scraped node's CLUSTER NODES table to
// detect disjoint membership partitions (connected components that share no
// confirmed non-handshake peer IDs).
//
// Nodes without a parsed CLUSTER NODES table are ignored so hand-built test
// states that omit CLUSTER NODES do not produce false positives. Partitions
// whose slot ownership overlaps with another partition (including transitively
// through an active CLUSTER MEET handshake) are reported in
// ConflictingPartitions and excluded from Merges to avoid silent data loss.
func (s *ClusterState) FindSplitPartitions() SplitPartitionReport {
	all := s.AllNodes()
	nodes := make([]*NodeState, 0, len(all))
	for _, n := range all {
		if n.Id != "" && len(n.nodes) > 0 {
			nodes = append(nodes, n)
		}
	}
	if len(nodes) < 2 {
		return SplitPartitionReport{}
	}

	sc := s.buildSplitScrapeContext(nodes)
	rawComponents := partitionComponents(nodes, sc.answered)
	if len(rawComponents) <= 1 {
		return SplitPartitionReport{}
	}

	inShard := make(map[string]bool)
	for _, shard := range s.Shards {
		for _, n := range shard.Nodes {
			inShard[n.Id] = true
		}
	}

	comps := make([]partitionInfo, 0, len(rawComponents))
	for _, members := range rawComponents {
		comps = append(comps, s.buildPartitionInfo(members, inShard, sc))
	}

	// Deterministic anchor selection: best rank, then most observed slots, then
	// most members, then lexicographically smallest representative ID.
	slices.SortFunc(comps, func(a, b partitionInfo) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		if a.slotCount != b.slotCount {
			return b.slotCount - a.slotCount
		}
		if len(a.nodes) != len(b.nodes) {
			return len(b.nodes) - len(a.nodes)
		}
		return strings.Compare(a.rep.Id, b.rep.Id)
	})

	return planSplitMergeGroups(comps, handshakeGroups(comps))
}

// planSplitMergeGroups evaluates handshake-connected groups of partitions
// against the anchor partition (comps[0]) and returns safe merges plus counts
// of deferred or blocked partitions.
func planSplitMergeGroups(comps []partitionInfo, groups [][]int) SplitPartitionReport {
	anchor := comps[0]
	mergedSlots := anchor.slots
	anchorHasExternalPeer := anchor.hasExternalPeer
	anchorHasIncompleteHandshake := anchor.hasIncompleteHandshake
	var report SplitPartitionReport

	// Because anchor is at index 0 and union keeps the smaller root, groups[0]
	// is always the anchor's handshake group. Reserve its members' slots,
	// external-peer state, and incomplete-handshake state first.
	for _, idx := range groups[0][1:] {
		report.HandshakesInProgress++
		if comps[idx].hasExternalPeer {
			anchorHasExternalPeer = true
		}
		if comps[idx].hasIncompleteHandshake {
			anchorHasIncompleteHandshake = true
		}
		if mergedSlots.overlaps(&comps[idx].slots) {
			report.ConflictingPartitions++
		}
		mergedSlots.unionWith(&comps[idx].slots)
	}

	for _, group := range groups[1:] {
		if len(group) > 1 {
			// Partitions in this group are actively handshaking with each other;
			// defer merging any of them until the handshake settles so an
			// overlapping slot owner cannot be connected transitively to anchor.
			report.HandshakesInProgress += len(group)
			var groupSlots slotBitset
			conflict := false
			external := anchorHasExternalPeer
			for _, idx := range group {
				if groupSlots.overlaps(&comps[idx].slots) || mergedSlots.overlaps(&comps[idx].slots) {
					conflict = true
				}
				if comps[idx].hasExternalPeer {
					external = true
				}
				groupSlots.unionWith(&comps[idx].slots)
			}
			if external {
				report.ExternalPeerPartitions += len(group)
			} else if conflict {
				report.ConflictingPartitions += len(group)
			}
			continue
		}
		comp := comps[group[0]]
		if comp.hasExternalPeer || anchorHasExternalPeer {
			report.ExternalPeerPartitions++
			continue
		}
		if mergedSlots.overlaps(&comp.slots) {
			report.ConflictingPartitions++
			continue
		}
		// Defer merging when either side has an active handshake to a target
		// dropped from this scrape whose slots cannot be verified yet.
		if comp.hasIncompleteHandshake || anchorHasIncompleteHandshake {
			report.HandshakesInProgress++
			continue
		}
		mergedSlots.unionWith(&comp.slots)
		report.Merges = append(report.Merges, PartitionMerge{
			Anchor:         anchor.rep,
			Representative: comp.rep,
		})
	}
	return report
}

// GetFailingNodes returns the peer-table entries this node considers failing.
//
// Only "fail" and "noaddr" count here, deliberately not "fail?": the caller
// forgets these nodes, and a pfail entry may still recover on its own.
func (n *NodeState) GetFailingNodes() []ClusterNode {
	var nodes []ClusterNode
	for _, entry := range n.nodes {
		if entry.IsMyself() {
			continue
		}
		if entry.HasFlag(FlagFail) || entry.HasNoAddress() {
			nodes = append(nodes, entry)
		}
	}
	return nodes
}

// Connect to a single Valkey node and scrapes its current state. A node that is
// dropped comes back nil, with what was learned about it.
func getNodeState(ctx context.Context, address string, port int, dial DialFunc, strs *stringTable) (*NodeState, IncompleteScrape) {
	hostPort := net.JoinHostPort(address, strconv.Itoa(port))
	log := logf.FromContext(ctx).WithValues("address", hostPort)

	client, err := dial(ctx, hostPort)
	if err != nil {
		log.Error(err, "failed to create Valkey client")
		return nil, IncompleteScrape{Address: address, Failed: FailedConnection}
	}

	node := NodeState{Client: client,
		Address: address,
		Port:    port}

	results := client.DoMulti(ctx,
		client.B().ClusterMyid().Build(),
		client.B().ClusterMyshardid().Build(),
		client.B().Info().Section("server", "persistence", "replication").Build(),
		client.B().ClusterInfo().Build(),
		client.B().ClusterNodes().Build(),
	)

	// The round trip can fail without a dial error: a pooled client may point
	// at a server that went away since its last use, or the caller's context
	// may have expired, as when the role poller's pass budget runs out. All
	// five commands share one wire, so a transport-level failure on the first
	// result means the whole round trip failed, not just one command.
	if len(results) > 0 && results[0].NonValkeyError() != nil {
		log.Error(results[0].NonValkeyError(), "failed to reach Valkey node")
		return nil, IncompleteScrape{Address: address, Failed: FailedConnection}
	}
	if len(results) != 5 {
		log.Error(fmt.Errorf("expected 5 results from DoMulti, got %d", len(results)), "failed to query node state")
		return nil, IncompleteScrape{Address: address, Failed: FailedConnection}
	}

	// Identity and topology have to come back whole. An empty id, shard id,
	// or node table is not a node we can place: GetClusterState would group
	// every such node into one shard, skip isolation, and may hand it slots.
	// A Valkey error (BUSY, NOPERM, a renamed command) is that case. Drop the
	// node for this pass, the same as a dial failure. Callers already requeue
	// when a member is missing. Once CLUSTER MYID has answered, the process is
	// up and may be serving slots, so its id goes back with the drop, and so do
	// the slots its own table lists when that reply came back.
	id, err := requiredScrapeString(results[0])
	if err != nil {
		log.Error(err, "command failed: CLUSTER MYID")
		return nil, IncompleteScrape{Address: address, Failed: "CLUSTER MYID"}
	}
	node.Id = id

	shardid, err := requiredScrapeString(results[1])
	if err != nil {
		log.Error(err, "command failed: CLUSTER MYSHARDID")
		return nil, IncompleteScrape{Address: address, Id: id, Failed: "CLUSTER MYSHARDID", Slots: myselfOwnedSlots(results[4])}
	}
	node.ShardId = shardid

	// INFO is different. A replica with no master_link_status counts as out
	// of sync, and a primary's role comes from CLUSTER NODES, not from INFO.
	// Keep the node and leave replication fields unknown.
	info, err := results[2].ToString()
	if err != nil {
		log.Error(err, "command failed: INFO")
	} else {
		node.Info = infoStringToMap(info)
	}

	cinfo, err := requiredScrapeString(results[3])
	if err != nil {
		log.Error(err, "command failed: CLUSTER INFO")
		return nil, IncompleteScrape{Address: address, Id: id, Failed: "CLUSTER INFO", Slots: myselfOwnedSlots(results[4])}
	}
	node.ClusterInfo = infoStringToMap(cinfo)

	cnodes, err := requiredScrapeString(results[4])
	if err != nil {
		log.Error(err, "command failed: CLUSTER NODES")
		return nil, IncompleteScrape{Address: address, Id: id, Failed: "CLUSTER NODES"}
	}
	node.nodes = parseClusterNodes(cnodes, strs)
	myself := node.Myself()
	if myself == nil {
		log.Error(fmt.Errorf("CLUSTER NODES reply has no myself entry"), "command failed: CLUSTER NODES")
		return nil, IncompleteScrape{Address: address, Id: id, Failed: "CLUSTER NODES"}
	}
	node.Flags = myself.Flags
	return &node, IncompleteScrape{}
}

// myselfOwnedSlots returns the ranges the myself line of a CLUSTER NODES reply
// owns as a primary, or nil for an error, a replica, or no myself line.
func myselfOwnedSlots(res vclient.ValkeyResult) []SlotsRange {
	raw, err := requiredScrapeString(res)
	if err != nil {
		return nil
	}
	myself := ParseClusterNodesMyself(raw)
	if myself == nil || !myself.IsPrimary() {
		return nil
	}
	return myself.Slots
}

// requiredScrapeString returns the reply of one scrape command. A Valkey
// error and an empty reply are both failures: either one leaves a field the
// caller would otherwise treat as known.
func requiredScrapeString(res vclient.ValkeyResult) (string, error) {
	s, err := res.ToString()
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", fmt.Errorf("empty reply")
	}
	return s, nil
}

// Convert a string containing INFO elements to a map.
func infoStringToMap(s string) map[string]string {
	m := map[string]string{}
	// Remove the encoding string included in a verbatim string.
	for line := range strings.SplitSeq(strings.TrimPrefix(s, "txt:"), "\r\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		if key, val, found := strings.Cut(line, ":"); found {
			m[key] = val
		}
	}
	return m
}

// parseSlotsRange parses a string to find a single SlotsRange
func parseSlotsRange(s string) (SlotsRange, error) {
	if startText, endText, isRange := strings.Cut(s, "-"); isRange {
		if strings.Contains(endText, "-") {
			return SlotsRange{}, fmt.Errorf("invalid range: %s", s)
		}
		start, err := strconv.Atoi(startText)
		if err != nil {
			return SlotsRange{}, err
		}
		end, err := strconv.Atoi(endText)
		if err != nil {
			return SlotsRange{}, err
		}
		if start > end {
			return SlotsRange{}, fmt.Errorf("invalid range: start > end")
		}
		return SlotsRange{start, end}, nil
	}

	// Single number range
	n, err := strconv.Atoi(s)
	if err != nil {
		return SlotsRange{}, fmt.Errorf("invalid number: %s", s)
	}
	return SlotsRange{n, n}, nil
}

// SubtractSlotsRange subtracts a SlotsRange from another SlotsRange.
func SubtractSlotsRange(base, remove SlotsRange) []SlotsRange {
	var result []SlotsRange

	// No overlap
	if remove.End < base.Start || remove.Start > base.End {
		return []SlotsRange{base}
	}
	// Add range remaining on the left side.
	if remove.Start > base.Start {
		left := SlotsRange{base.Start, remove.Start - 1}
		result = append(result, left)
	}
	// Add range remaining on the right side.
	if remove.End < base.End {
		right := SlotsRange{remove.End + 1, base.End}
		result = append(result, right)
	}
	return result
}
