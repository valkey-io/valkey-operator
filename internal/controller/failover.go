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
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

const (
	proactiveFailoverTimeout = 10 * time.Second
	proactiveFailoverPoll    = 1 * time.Second

	eventReasonFailoverInitiated = "FailoverInitiated"
	eventReasonFailoverFailed    = "FailoverFailed"
	eventReasonFailoverTimeout   = "FailoverTimeout"
	eventReasonFailoverCompleted = "FailoverCompleted"
	eventActionProactiveFailover = "ProactiveFailover"

	eventReasonFailbackInitiated = "FailbackInitiated"
	eventReasonFailbackFailed    = "FailbackFailed"
	eventReasonFailbackTimeout   = "FailbackTimeout"
	eventReasonFailbackCompleted = "FailbackCompleted"
	eventActionFailback          = "Failback"
)

type FailoverType string

const (
	FailoverProactive FailoverType = "proactive"
	FailoverFailback  FailoverType = "failback"
)

var FailoverTypes = []FailoverType{
	FailoverProactive,
	FailoverFailback,
}

func (ft FailoverType) String() string {
	return string(ft)
}

// findFailoverShard returns the shard and its synced replicas if the node at
// address is a primary that should be gracefully failed over before being
// updated, or nil if no failover is needed. A replica answering at a
// terminating pod of one of nodes is not a target: it exits soon, and its
// replacement may not have synced yet.
func findFailoverShard(state *valkey.ClusterState, address string, nodes []valkeyiov1alpha1.ValkeyNode) (*valkey.ShardState, []*valkey.NodeState) {
	shard := state.FindShardForAddress(address)
	if shard == nil {
		return nil, nil
	}
	primary := shard.GetPrimaryNode()
	if primary == nil || primary.Address != address {
		return nil, nil
	}
	replicas := slices.DeleteFunc(shard.GetSyncedReplicas(state), func(n *valkey.NodeState) bool {
		return hasNodeWithTerminatingPodIP(nodes, n.Address)
	})
	if len(replicas) == 0 {
		return nil, nil
	}
	return shard, replicas
}

// proactiveFailoverFn is what the roll calls; tests swap it for a stub, the
// way nodeInfoFunc stands in for INFO in the node controller.
var proactiveFailoverFn = proactiveFailover

// handoff names the events and metric of one kind of graceful handoff.
type handoff struct {
	kind                                   FailoverType
	action                                 string
	initiated, failed, timedOut, completed string
}

var (
	proactiveHandoff = handoff{FailoverProactive, eventActionProactiveFailover,
		eventReasonFailoverInitiated, eventReasonFailoverFailed, eventReasonFailoverTimeout, eventReasonFailoverCompleted}
	failbackHandoff = handoff{FailoverFailback, eventActionFailback,
		eventReasonFailbackInitiated, eventReasonFailbackFailed, eventReasonFailbackTimeout, eventReasonFailbackCompleted}
)

// proactiveFailover issues CLUSTER FAILOVER to the most caught-up of replicas,
// the one with the highest replication offset: a graceful CLUSTER FAILOVER
// holds writes on the primary until the target catches up, so that replica
// keeps the write pause shortest. shard must be non-nil; replicas must be
// non-empty.
func proactiveFailover(ctx context.Context, recorder events.EventRecorder, cluster *valkeyiov1alpha1.ValkeyCluster, shard *valkey.ShardState, replicas []*valkey.NodeState) error {
	return handOver(ctx, recorder, cluster, shard, valkey.HighestOffsetReplica(replicas), proactiveHandoff)
}

// failbackFn is what failback calls; tests swap it for a stub.
var failbackFn = func(ctx context.Context, recorder events.EventRecorder, cluster *valkeyiov1alpha1.ValkeyCluster, shard *valkey.ShardState, target *valkey.NodeState) error {
	return handOver(ctx, recorder, cluster, shard, target, failbackHandoff)
}

// handOver issues CLUSTER FAILOVER to target, a synced replica in shard, then
// polls until the target lists itself as a primary that owns slots (any
// primary, in a shard that owns none), with no load in progress and without
// having restarted since the scrape, or until the timeout. The role comes
// from CLUSTER NODES, as for status.role.
func handOver(ctx context.Context, recorder events.EventRecorder, cluster *valkeyiov1alpha1.ValkeyCluster, shard *valkey.ShardState, target *valkey.NodeState, h handoff) error {
	log := logf.FromContext(ctx)
	primaryAddress := shard.GetPrimaryNode().Address

	// run_id is new on every server start, so a poll that answers with the
	// scraped value shows the target has not restarted since the scrape.
	runID := target.Info["run_id"]
	if runID == "" {
		recorder.Eventf(cluster, nil, corev1.EventTypeWarning, h.failed, h.action, "Not sending CLUSTER FAILOVER to %s in shard %s: no INFO field run_id in the last scrape", target.Address, shard.Id)
		return fmt.Errorf("no INFO field run_id for %s in the last scrape", target.Address)
	}

	log.Info("initiating graceful failover", "type", h.kind, "shard", shard.Id, "target", target.Address)

	// Emit the initiated event before the command so observers see the event at
	// the moment the failover begins, not after.
	recorder.Eventf(cluster, nil, corev1.EventTypeNormal, h.initiated, h.action, "Initiated failover from %s to %s in shard %s", primaryAddress, target.Address, shard.Id)

	err := target.Client.Do(ctx, target.Client.B().ClusterFailover().Build()).Error()
	if err != nil {
		recorder.Eventf(cluster, nil, corev1.EventTypeWarning, h.failed, h.action, "CLUSTER FAILOVER command failed on %s: %v", target.Address, err)
		return fmt.Errorf("CLUSTER FAILOVER failed on %s: %w", target.Address, err)
	}

	timer := time.NewTimer(proactiveFailoverTimeout)
	defer timer.Stop()
	ticker := time.NewTicker(proactiveFailoverPoll)
	defer ticker.Stop()

	for {
		select {
		case <-timer.C:
			recorder.Eventf(cluster, nil, corev1.EventTypeWarning, h.timedOut, h.action, "Failover to %s in shard %s did not complete within %s", target.Address, shard.Id, proactiveFailoverTimeout)
			return fmt.Errorf("failover to %s timed out after %s", target.Address, proactiveFailoverTimeout)
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			myself, polledRunID, loading, err := pollHandoverTarget(ctx, target)
			if err != nil {
				log.V(1).Info("failed to poll the failover target", "target", target.Address, "err", err)
				continue
			}
			// A restart since the scrape changes run_id. The failover may have completed,
			// but no poll confirmed it, so the caller retries from a new scrape.
			if polledRunID != runID {
				recorder.Eventf(cluster, nil, corev1.EventTypeWarning, h.failed, h.action, "%s restarted during the failover in shard %s; cannot confirm it completed", target.Address, shard.Id)
				return fmt.Errorf("%s restarted during the failover; cannot confirm it completed: run_id %q, was %q", target.Address, polledRunID, runID)
			}
			if handoverPromoted(myself, shard) && !loading {
				recorder.Eventf(cluster, nil, corev1.EventTypeNormal, h.completed, h.action, "Failover completed: %s is now primary in shard %s", target.Address, shard.Id)
				log.Info("graceful failover completed", "type", h.kind, "newPrimary", target.Address, "shard", shard.Id)
				failoversTotal.WithLabelValues(cluster.Name, cluster.Namespace, h.kind.String()).Inc()
				return nil
			}
		}
	}
}

// pollHandoverTarget reads the target's CLUSTER NODES myself line, then its
// run_id and whether INFO persistence shows a dataset load in progress. Both
// go in one pipeline, which the server runs in order: CLUSTER NODES first, so
// a run_id that still matches the scraped one also vouches for the myself line.
func pollHandoverTarget(ctx context.Context, target *valkey.NodeState) (myself *valkey.ClusterNode, runID string, loading bool, err error) {
	replies := target.Client.DoMulti(ctx,
		target.Client.B().ClusterNodes().Build(),
		target.Client.B().Info().Section("server", "persistence").Build())
	if len(replies) != 2 {
		return nil, "", false, fmt.Errorf("expected 2 results from DoMulti, got %d", len(replies))
	}
	nodes, err := replies[0].ToString()
	if err != nil {
		return nil, "", false, fmt.Errorf("CLUSTER NODES: %w", err)
	}
	info, err := replies[1].ToString()
	if err != nil {
		return nil, "", false, fmt.Errorf("INFO: %w", err)
	}
	return valkey.ParseClusterNodesMyself(nodes), infoValue(info, "run_id"), infoValue(info, "loading") == "1", nil
}

// infoValue returns the value of key in an INFO reply, or "" when it is absent.
func infoValue(info, key string) string {
	for line := range strings.SplitSeq(info, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), key+":"); ok {
			return value
		}
	}
	return ""
}

// handoverPromoted reports whether myself shows the target as the primary of
// shard. That takes slots, unless the shard owns none: a primary drained by a
// reverted scale-in leads an empty shard, and its replica is promoted to a
// primary without slots.
func handoverPromoted(myself *valkey.ClusterNode, shard *valkey.ShardState) bool {
	return myself != nil && myself.IsPrimary() && (myself.HasSlotAssignment() || len(shard.Slots) == 0)
}

// effectiveWorkloadType maps the empty WorkloadType to StatefulSet (the CRD
// default), so ""→"StatefulSet" spec changes are not mistaken for a swap.
func effectiveWorkloadType(t valkeyiov1alpha1.WorkloadType) valkeyiov1alpha1.WorkloadType {
	if t == "" {
		return valkeyiov1alpha1.WorkloadTypeStatefulSet
	}
	return t
}

// needsProactiveFailoverForRoll reports whether a Spec update should run
// proactive failover before applying.
//
// A pod roll is decided by the rendered template, not the spec encoding:
// desired.Spec.WorkloadRevision already holds podTemplateRollHash of the
// desired template (see setDesiredWorkloadRevision), and observedTemplateHash
// is the same hash of the observed StatefulSet/Deployment template (empty when
// the workload does not exist). Changes to Spec that render the same template
// therefore never fail over. An empty observedTemplateHash on a node that
// still records a pod IP means the workload was deleted, usually orphaned with
// its pod left running; the pod's template is unknown, so any revision change
// counts as a roll. The recorded IP can be stale, but then the failover finds
// no primary at that address and does nothing. Config never enters the decision
// directly: live-settable keys are applied via CONFIG SET (see applyLiveConfig)
// and the roll-relevant subset reaches the template through spec.configRevision
// (see buildPodTemplateAnnotations), so it is captured by the hashes.
func needsProactiveFailoverForRoll(current, desired *valkeyiov1alpha1.ValkeyNode, observedTemplateHash string) bool {
	if current.Status.PodIP == "" {
		return false
	}
	// A StatefulSet↔Deployment swap replaces pods even when both kinds render
	// an identical template.
	if effectiveWorkloadType(current.Spec.WorkloadType) != effectiveWorkloadType(desired.Spec.WorkloadType) {
		return true
	}
	if observedTemplateHash == "" {
		// No workload but a recorded pod IP: recreating the workload with a
		// new revision can replace a pod it orphaned.
		return current.Spec.WorkloadRevision != desired.Spec.WorkloadRevision
	}
	return observedTemplateHash != desired.Spec.WorkloadRevision
}
