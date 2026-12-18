# ClusterState Design

`ClusterState` is the operator's view of a running Valkey cluster: it scrapes the
nodes and reports what they currently say about themselves and each other. It
is observed state only, never desired state, and it holds no Kubernetes concepts.
For the controller flow that consumes it see [architecture.md](architecture.md).

## Created only by a scrape

`GetClusterState` is the only way to produce a `ClusterState`. There is no
constructor and no incremental mutation, so every instance is a point-in-time
snapshot of nodes that answered.

It fans out over the given pod IPs, asking each node for `CLUSTER MYID`,
`CLUSTER MYSHARDID`, `INFO`, `CLUSTER INFO`, and `CLUSTER NODES` in one round trip,
on a client pinned to that node so it is never redirected elsewhere. Unreachable
nodes are skipped, and so is a node whose `CLUSTER MYID`, `CLUSTER MYSHARDID`,
`CLUSTER INFO` or `CLUSTER NODES` reply fails or is empty, or whose node table
has no `myself` line. A failed `INFO` only leaves its keys unknown. A primary
with no slot assignment becomes a pending node; everything else is grouped into
a shard by shard ID.

One pass follows: a pending primary that a replica names as its primary, in a
shard that has no primary of its own, moves into that shard. That covers two
cases: a primary drained to zero slots that kept its replica (as a scale-in
reverted right after its drain leaves behind; `cluster-allow-replica-migration
no` keeps it a primary), and a scale-out leader once its first replica attaches
before rebalancing begins. The shard then has a primary and no slots, so
readers that care whether a shard serves check its slots, not only its primary:
`countReadyShards` does not count it, and the role poller reports no role for
its primary. By contrast, `findShardPrimary` does return an adopted slot-less
primary when no slot-owning primary exists for the shard, so later replicas can
attach to it and rolling updates still know which pod is primary. A scale-out
leader with no replica following it yet, and a slot-less primary beside a
shard's slot-owning primary, stay pending.

A last pass settles a shard whose slots more than one primary claims, as when
a primary cut off from the cluster bus keeps its client port while the
majority promotes its replica. Like Valkey, it gives the shard to the highest
config epoch (`cluster_my_epoch`), then to the lowest node ID, the one Valkey
keeps once the claimants hear each other. The others go in the shard's
`StalePrimaries` (a lower epoch) or `TiedPrimaries` (the same epoch). The
controller reports them on `Degraded` and holds the roll and scale-in of a
tied shard; see [`Degraded`](status-conditions.md#degraded).

Two consequences follow:

- **Never nil, but often empty.** With nothing reachable, shards and pending nodes
  are both empty, so callers test emptiness rather than nil.
- **The pool owns the clients.** `GetClusterState` gets each node's client
  through the `DialFunc` it is given, and the snapshot holds it for the
  reconcile. The `ClientProvider` backs the `DialFunc` with the pool in
  `internal/valkey/pool.go`, which keeps one client per address across
  reconciles and poller ticks, so callers never close them. Each pooled
  client stays connected as `_operator`, and valkey-go sends it a PING about
  every second while idle, so `CLIENT LIST` on a node shows a standing
  operator connection named `valkey-operator`.

## Scale-out recovery

A primary can die after its first replica attaches and before the shard gets
slots. Without persistence, the replacement starts with a new node ID and
shard ID. The operator matches the stranded replica to the replacement by
shard index. It uses an established primary if one exists, or the pending
node at index zero once it has joined the cluster.

The operator waits for confirmed failure of the old primary, with no answer
from that ID and no ValkeyNode still recording it. All slots must be assigned
elsewhere. If any scraped table lists a slot assignment for the old primary,
the replica or the replacement, the operator skips this repair.

Once the replica sees the replacement as a primary, the operator sends
`CLUSTER REPLICATE`. On the next scrape the replacement can be adopted even
before it receives slots. If peers still see the replica as a slotless
primary at a higher config epoch, the operator uses `CLUSTER BUMPEPOCH`
on the replacement so peers accept the replica's new role.

## Skipped nodes

The scrape keeps each address it skips as an `IncompleteScrape`, with what
failed there: the connection, or the first command that failed. Once
`CLUSTER MYID` has answered, the node's id is kept too, and so are the slots its
own `myself` line lists when `CLUSTER NODES` came back in the same round trip.
That node is up: `NodeAnswered` reports it, so it is never taken over, and
`HasFailoverQuorum` counts it when its own table lists slots, unless the cluster
has failed it or a primary it already counts owns any of them, since that table
can be stale. A node that refused `CLUSTER MYID` gives no id but did reply,
unlike one with `FailedConnection`; the roll guard in the controller then goes
by the node ID its ValkeyNode records.

`AssignableSlots` is what slot assignment hands to new primaries:
`GetUnassignedSlots` without the slots of a primary the pass did not scrape
while a replica follows it, while it answered `CLUSTER MYID` (the slots its own
table lists, and those any table lists for it at any address), or while a table
lists it at a pod address no other node answered. `GetUnassignedSlots` still
counts those slots, so `SlotsAssigned` stays false until the owner answers
again. `HeldPrimaries` lists those primaries and `IncompleteScrapes` the
skipped addresses, which the `NodesUnreachable` condition reports.

## NodeState vs ClusterNode

`NodeState` and `ClusterNode` both describe a node. They differ in *whose view* they
hold, and that is the whole reason both exist.

`NodeState` is one scraped node: it holds the client the scrape used (owned by the
pool, not by `NodeState`), the dialled address, and that node's own command output.

`ClusterNode` is one line of that node's `CLUSTER NODES` output, describing a cluster
member **as the scraped node sees it**. Node A may list B as failed at an old address
while C lists B as healthy at its new one, and neither is wrong. Reconciling that
disagreement is the job of `FindStaleAddressPeers` and `IsNodeFailed`; a single
per-node type could not represent it.

A scrape therefore yields one `NodeState` per reachable node, and each of those
carries N `ClusterNode`s, one per member it knows about:

```text
ClusterState
  |
  +-- Shards []*ShardState
  |            |
  |            +-- Nodes []*NodeState   (one per scraped node)
  |                        |
  |                        +-- nodes []ClusterNode  (N peer views)
  .
```

`NodeState.Myself()` is where the two types meet, selecting the row that describes
the scraped node itself; `GetSlots` and `PrimaryIdFromSelf` read through it.

The scrape parses `CLUSTER NODES` once and keeps only the result. The raw output is
not retained, and the parsed table is unexported, so callers reach it through
`Myself()`, `GetSlots`, `KnowsNode` and the other accessors rather than directly.

## Owned slots and migration markers stay separate

While resharding, Valkey appends markers to the same trailing fields that carry owned
ranges: `[5461->-<id>]` for a slot leaving the node, `[5461-<-<id>]` for one
arriving. They are parsed into separate fields because those trailing fields carry
three distinct meanings:

| Slot fields | Owns slots | In the slot map |
|---|---|---|
| none | no | no, has not joined yet |
| markers only | no | yes, mid-reshard |
| ranges, with or without markers | yes | yes |

A primary holding only a marker owns no assignable range yet already participates in
the slot map, so testing "owns no slots" wrongly makes it look pending and unjoined.
`HasSlotAssignment` answers that question and is what the scrape uses to decide
pending; `GetSlots` answers the narrower one of which ranges are owned.

## Flag predicates differ on purpose

Flags are read through named predicates, the `Is...` and `Has...` methods on
`ClusterNode`, rather than raw flag checks, and the two failure-related readers
deliberately disagree:

- `IsFailing` covers `fail` **and** `fail?`. Promoting `fail?` (pfail) to `fail`
  needs gossip between a majority of primaries, so once that majority is gone an
  entry can sit at `fail?` indefinitely. Partition detection must treat it as down.
- `GetFailingNodes` returns the entries that carry `fail` or `noaddr`, but **not**
  `fail?`. Its caller forgets these nodes and `CLUSTER FORGET` bans a node for a
  minute, while a pfail entry may recover on its own.

Each one names the question it answers, because the distinction is easy to get
wrong. `HasFlag` is for the callers that need one flag on its own, such as
`HasFlag(FlagFail)` without `fail?`.

## INFO sections

The scrape sends `INFO persistence replication`, not a full `INFO`, and keeps
both sections in `Info`. The keys read are `loading` (persistence) and
`master_link_status`, `master_sync_in_progress` and `slave_repl_offset`
(replication). A key from any other section reads as `""`, so a new reader
must add its section to the command. On a Valkey 9 replica the reply is about
1.5 KiB, against about 6.4 KiB for a full `INFO`.

## Known limitations

**`Info` keeps every key of both sections.** Only four are read, so the rest
is retained per node for nothing.
