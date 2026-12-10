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
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	"github.com/valkey-io/valkey-go/mock"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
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

// handoverPhase is what a failover target answers from `after` past the
// moment it accepted CLUSTER FAILOVER.
type handoverPhase struct {
	after   time.Duration
	err     error  // every command fails, as while the server is down
	runID   string // INFO server run_id, new on every server start
	role    string // INFO replication role: "master" or "slave"
	loading bool   // INFO persistence loading:1, while the dataset is read
	myself  string // the myself line of CLUSTER NODES
}

// handoverTarget plays a failover target whose answers follow phases.
// phases[0] answers until CLUSTER FAILOVER arrives.
type handoverTarget struct {
	vclient.Client
	mu         sync.Mutex
	phases     []handoverPhase
	failoverAt time.Time
	commands   []string
}

// B returns a builder; the zero value builds commands without a connection.
func (c *handoverTarget) B() vclient.Builder { return vclient.Builder{} }

// Do answers CLUSTER FAILOVER, CLUSTER NODES and INFO from the current phase,
// or fails every command while the phase has an error.
func (c *handoverTarget) Do(_ context.Context, cmd vclient.Completed) vclient.ValkeyResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.answer(cmd, c.phase())
}

// DoMulti answers a pipeline from a single phase, as one round trip.
func (c *handoverTarget) DoMulti(_ context.Context, cmds ...vclient.Completed) []vclient.ValkeyResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.phase()
	results := make([]vclient.ValkeyResult, len(cmds))
	for i, cmd := range cmds {
		results[i] = c.answer(cmd, p)
	}
	return results
}

// answer records cmd and answers it from p. The caller holds c.mu.
func (c *handoverTarget) answer(cmd vclient.Completed, p handoverPhase) vclient.ValkeyResult {
	words := cmd.Commands()
	c.commands = append(c.commands, strings.Join(words, " "))
	if p.err != nil {
		return mock.ErrorResult(p.err)
	}
	switch {
	case len(words) == 2 && words[0] == "CLUSTER" && words[1] == "FAILOVER":
		c.failoverAt = time.Now()
		return mock.Result(mock.ValkeyString("OK"))
	case len(words) == 2 && words[0] == "CLUSTER" && words[1] == "NODES":
		return mock.Result(mock.ValkeyBlobString(p.myself + "\n"))
	case words[0] == "INFO":
		loading := 0
		if p.loading {
			loading = 1
		}
		info := fmt.Sprintf("# Server\r\nrun_id:%s\r\n# Persistence\r\nloading:%d\r\n# Replication\r\nrole:%s\r\n",
			p.runID, loading, p.role)
		return mock.Result(mock.ValkeyBlobString(info))
	}
	return mock.ErrorResult(fmt.Errorf("unexpected command %q", strings.Join(words, " ")))
}

// phase returns the phase in effect now. The caller holds c.mu.
func (c *handoverTarget) phase() handoverPhase {
	if c.failoverAt.IsZero() {
		return c.phases[0]
	}
	since := time.Since(c.failoverAt)
	current := c.phases[0]
	for _, p := range c.phases[1:] {
		if p.after <= since {
			current = p
		}
	}
	return current
}

const (
	handoverReplicaLine  = "r0 10.0.1.0:6379@16379 myself,slave p0 0 0 1 connected"
	handoverPromotedLine = "r0 10.0.1.0:6379@16379 myself,master - 0 0 2 connected 0-8191"
)

// runHandOver runs handOver against a target that answers with phases. The
// target's scraped INFO carries phases[0].runID, as GetClusterState records
// it. It returns the events recorded, the target and handOver's error.
func runHandOver(t *testing.T, timeout time.Duration, phases ...handoverPhase) ([]string, *handoverTarget, error) {
	t.Helper()
	return runHandOverIn(t, primaryShard(0, valkey.SlotsRange{Start: 0, End: 8191}), timeout, phases...)
}

// runHandOverIn is runHandOver with the target added to shard, whose primary
// is p0.
func runHandOverIn(t *testing.T, shard *valkey.ShardState, timeout time.Duration, phases ...handoverPhase) ([]string, *handoverTarget, error) {
	t.Helper()
	return runHandOff(t, shard, proactiveHandoff, timeout, phases...)
}

// runHandOff is runHandOverIn for the handoff h.
func runHandOff(t *testing.T, shard *valkey.ShardState, h handoff, timeout time.Duration, phases ...handoverPhase) ([]string, *handoverTarget, error) {
	t.Helper()
	target := scrapedNode("r0", "10.0.1.0", "myself,slave", "p0")
	stub := &handoverTarget{phases: phases}
	target.Client = stub
	if phases[0].runID != "" {
		target.Info = map[string]string{"run_id": phases[0].runID}
	}
	shard.Nodes = append(shard.Nodes, target)
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"}}
	recorder := events.NewFakeRecorder(20)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := handOver(ctx, recorder, cluster, shard, target, h)
	return drainEvents(recorder), stub, err
}

// hasEvent reports whether any recorded event has the given reason.
func hasEvent(recorded []string, reason string) bool {
	return slices.ContainsFunc(recorded, func(e string) bool { return strings.Contains(e, " "+reason+" ") })
}

// hasRestartEvent reports whether a FailoverFailed event says the target
// restarted.
func hasRestartEvent(recorded []string) bool {
	return slices.ContainsFunc(recorded, func(e string) bool {
		return strings.Contains(e, " "+eventReasonFailoverFailed+" ") && strings.Contains(e, "restarted during the failover")
	})
}

// TestHandOverDoesNotCompleteOnARestartingTarget checks that a target that
// restarts before promotion, and reports role:master while loading, does not
// complete the failover.
func TestHandOverDoesNotCompleteOnARestartingTarget(t *testing.T) {
	recorded, _, err := runHandOver(t, 3500*time.Millisecond,
		handoverPhase{runID: "run-a", role: "slave", myself: handoverReplicaLine},
		handoverPhase{after: 500 * time.Millisecond, err: errors.New("connect: connection refused")},
		handoverPhase{after: 1500 * time.Millisecond, runID: "run-b", role: "master", loading: true, myself: handoverReplicaLine},
	)

	require.Error(t, err, "a target that restarted and still lists itself as a replica was reported as promoted")
	assert.False(t, hasEvent(recorded, eventReasonFailoverCompleted), "events: %v", recorded)
	assert.True(t, hasRestartEvent(recorded), "events: %v", recorded)
}

// TestHandOverReportsAFailbackRestartAsFailbackFailed checks that a failback
// whose target restarts reports FailbackFailed, not FailoverFailed.
func TestHandOverReportsAFailbackRestartAsFailbackFailed(t *testing.T) {
	recorded, _, err := runHandOff(t, primaryShard(0, valkey.SlotsRange{Start: 0, End: 8191}), failbackHandoff, 3*time.Second,
		handoverPhase{runID: "run-a", role: "slave", myself: handoverReplicaLine},
		handoverPhase{after: 300 * time.Millisecond, runID: "run-b", role: "master", myself: handoverPromotedLine},
	)

	require.Error(t, err)
	assert.True(t, slices.ContainsFunc(recorded, func(e string) bool {
		return strings.Contains(e, " "+eventReasonFailbackFailed+" ") && strings.Contains(e, "restarted during the failover")
	}), "events: %v", recorded)
	assert.False(t, hasEvent(recorded, eventReasonFailoverFailed), "events: %v", recorded)
	assert.False(t, hasEvent(recorded, eventReasonFailbackCompleted), "events: %v", recorded)
}

// TestHandOverDoesNotCompleteOnARestartedOrLoadingPrimary checks that a target
// that lists itself as a primary owning slots does not complete the failover
// while it has restarted or is still loading its dataset. A restart fails the
// failover at once; a target still loading is polled until the deadline.
func TestHandOverDoesNotCompleteOnARestartedOrLoadingPrimary(t *testing.T) {
	for name, tc := range map[string]struct {
		promoted  handoverPhase
		restarted bool
	}{
		"restarted after promotion and still loading":    {promoted: handoverPhase{runID: "run-b", loading: true}, restarted: true},
		"restarted after promotion and finished loading": {promoted: handoverPhase{runID: "run-b"}, restarted: true},
		"promoted and still loading":                     {promoted: handoverPhase{runID: "run-a", loading: true}},
	} {
		t.Run(name, func(t *testing.T) {
			promoted := tc.promoted
			promoted.after = 300 * time.Millisecond
			promoted.role = "master"
			promoted.myself = handoverPromotedLine
			recorded, _, err := runHandOver(t, 3*time.Second,
				handoverPhase{runID: "run-a", role: "slave", myself: handoverReplicaLine},
				promoted,
			)

			require.Error(t, err)
			assert.False(t, hasEvent(recorded, eventReasonFailoverCompleted), "events: %v", recorded)
			if tc.restarted {
				assert.True(t, hasRestartEvent(recorded), "events: %v", recorded)
			} else {
				assert.ErrorIs(t, err, context.DeadlineExceeded)
			}
		})
	}
}

// TestHandOverDoesNotCompleteOnTheINFORole checks that the role comes from
// CLUSTER NODES: a target whose INFO says role:master, not loading and with the
// scraped run_id, but whose myself line is still a replica, does not complete
// the failover.
func TestHandOverDoesNotCompleteOnTheINFORole(t *testing.T) {
	recorded, _, err := runHandOver(t, 3*time.Second,
		handoverPhase{runID: "run-a", role: "slave", myself: handoverReplicaLine},
		handoverPhase{after: 300 * time.Millisecond, runID: "run-a", role: "master", myself: handoverReplicaLine},
	)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, hasEvent(recorded, eventReasonFailoverCompleted), "events: %v", recorded)
}

// TestHandOverCompletesOnceTheTargetOwnsTheSlots checks that a target that
// becomes a primary owning slots completes the failover.
func TestHandOverCompletesOnceTheTargetOwnsTheSlots(t *testing.T) {
	recorded, _, err := runHandOver(t, 3*time.Second,
		handoverPhase{runID: "run-a", role: "slave", myself: handoverReplicaLine},
		handoverPhase{after: 300 * time.Millisecond, runID: "run-a", role: "master", myself: handoverPromotedLine},
	)

	require.NoError(t, err)
	assert.True(t, hasEvent(recorded, eventReasonFailoverCompleted), "events: %v", recorded)
}

// TestHandOverInAShardWithoutSlots checks that in a shard that owns no slots,
// such as one a reverted scale-in drained, a target that lists itself as a
// primary completes the failover, while in a shard that owns slots a primary
// without them does not.
func TestHandOverInAShardWithoutSlots(t *testing.T) {
	const slotlessPrimaryLine = "r0 10.0.1.0:6379@16379 myself,master - 0 0 2 connected"
	for name, tc := range map[string]struct {
		shard     *valkey.ShardState
		completes bool
	}{
		"shard without slots": {shard: primaryShard(0), completes: true},
		"shard with slots":    {shard: primaryShard(0, valkey.SlotsRange{Start: 0, End: 8191})},
	} {
		t.Run(name, func(t *testing.T) {
			recorded, _, err := runHandOverIn(t, tc.shard, 2*time.Second,
				handoverPhase{runID: "run-a", role: "slave", myself: handoverReplicaLine},
				handoverPhase{after: 300 * time.Millisecond, runID: "run-a", role: "master", myself: slotlessPrimaryLine},
			)

			if tc.completes {
				require.NoError(t, err)
				assert.True(t, hasEvent(recorded, eventReasonFailoverCompleted), "events: %v", recorded)
				return
			}
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.False(t, hasEvent(recorded, eventReasonFailoverCompleted), "events: %v", recorded)
		})
	}
}

// TestHandOverCompletesAfterAPollError checks that a poll error, such as a
// dropped connection, does not end the failover: the target answers again
// with the same run_id and is promoted.
func TestHandOverCompletesAfterAPollError(t *testing.T) {
	recorded, _, err := runHandOver(t, 3*time.Second,
		handoverPhase{runID: "run-a", role: "slave", myself: handoverReplicaLine},
		handoverPhase{after: 500 * time.Millisecond, err: errors.New("read: connection reset by peer")},
		handoverPhase{after: 1200 * time.Millisecond, runID: "run-a", role: "master", myself: handoverPromotedLine},
	)

	require.NoError(t, err)
	assert.True(t, hasEvent(recorded, eventReasonFailoverCompleted), "events: %v", recorded)
}

// TestHandOverSendsNoFailoverWithoutTheTargetRunID checks that no CLUSTER
// FAILOVER is sent when the scrape has no run_id for the target.
func TestHandOverSendsNoFailoverWithoutTheTargetRunID(t *testing.T) {
	recorded, target, err := runHandOver(t, 3*time.Second,
		handoverPhase{role: "slave", myself: handoverReplicaLine},
		handoverPhase{after: 300 * time.Millisecond, role: "master", myself: handoverPromotedLine},
	)

	require.Error(t, err)
	assert.NotContains(t, target.commands, "CLUSTER FAILOVER")
	assert.True(t, hasEvent(recorded, eventReasonFailoverFailed), "events: %v", recorded)
}
