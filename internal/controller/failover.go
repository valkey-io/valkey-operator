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

// proactiveFailover issues CLUSTER FAILOVER to the best synced replica in shard,
// then polls until the replica reports role:master or the timeout is reached.
// shard must be non-nil; replicas must be non-empty.
func proactiveFailover(ctx context.Context, recorder events.EventRecorder, cluster *valkeyiov1alpha1.ValkeyCluster, shard *valkey.ShardState, replicas []*valkey.NodeState) error {
	// Fail over to the most caught-up replica (highest replication offset). A
	// graceful CLUSTER FAILOVER holds writes on the primary until the target
	// replica catches up, so promoting the furthest-ahead one minimises that
	// write pause and the exposure if the primary dies mid-failover.
	return handOver(ctx, recorder, cluster, shard, valkey.HighestOffsetReplica(replicas), proactiveHandoff)
}

// failbackFn is what failback calls; tests swap it for a stub.
var failbackFn = func(ctx context.Context, recorder events.EventRecorder, cluster *valkeyiov1alpha1.ValkeyCluster, shard *valkey.ShardState, target *valkey.NodeState) error {
	return handOver(ctx, recorder, cluster, shard, target, failbackHandoff)
}

// handOver issues CLUSTER FAILOVER to target, a synced replica in shard, then
// polls until it reports role:master or the timeout is reached.
func handOver(ctx context.Context, recorder events.EventRecorder, cluster *valkeyiov1alpha1.ValkeyCluster, shard *valkey.ShardState, target *valkey.NodeState, h handoff) error {
	log := logf.FromContext(ctx)
	primaryAddress := shard.GetPrimaryNode().Address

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
			info, err := target.Client.Do(ctx, target.Client.B().Info().Section("replication").Build()).ToString()
			if err != nil {
				log.V(1).Info("failed to query INFO replication during failover poll", "target", target.Address, "err", err)
				continue
			}
			role := parseValkeyRole(info)
			if role == RolePrimary {
				recorder.Eventf(cluster, nil, corev1.EventTypeNormal, h.completed, h.action, "Failover completed: %s is now primary in shard %s", target.Address, shard.Id)
				log.Info("graceful failover completed", "type", h.kind, "newPrimary", target.Address, "shard", shard.Id)
				failoversTotal.WithLabelValues(cluster.Name, cluster.Namespace, h.kind.String()).Inc()
				return nil
			}
		}
	}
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
