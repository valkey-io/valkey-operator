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
	"fmt"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// nowFn is the clock failback reads; tests replace it.
var nowFn = time.Now

// failbackCandidate looks at shard shardIndex. displaced is true when its
// primary is known and is not the node-index 0 member. shard is the observed
// shard and target the node-index 0 member when that member is a Ready
// ValkeyNode and a synced replica of the primary. targetNode identifies its
// Kubernetes workload. Both targets are nil when the member is ineligible.
func failbackCandidate(state *valkey.ClusterState, shardIndex int, nodes *valkeyiov1alpha1.ValkeyNodeList) (
	shard *valkey.ShardState, target *valkey.NodeState, targetNode *valkeyiov1alpha1.ValkeyNode, displaced bool,
) {
	if state == nil {
		return nil, nil, nil, false
	}
	_, primaryIP := findShardPrimary(state, shardIndex, nodes)
	if primaryIP == "" {
		return nil, nil, nil, false
	}
	si := strconv.Itoa(shardIndex)
	idx := slices.IndexFunc(nodes.Items, func(n valkeyiov1alpha1.ValkeyNode) bool {
		return n.Labels[LabelShardIndex] == si && n.Labels[LabelNodeIndex] == "0"
	})
	if idx >= 0 && nodes.Items[idx].Status.PodIP == primaryIP {
		return nil, nil, nil, false
	}
	shard = state.FindShardForAddress(primaryIP)
	if idx < 0 || shard == nil {
		return shard, nil, nil, true
	}
	node0 := &nodes.Items[idx]
	if !nodeReady(node0) || node0.Status.PodIP == "" {
		return shard, nil, nil, true
	}
	for _, replica := range shard.GetSyncedReplicas(state) {
		// The shard groups members by CLUSTER MYSHARDID, so also check that
		// node-index 0 replicates the current primary and not a former one.
		if replica.Address == node0.Status.PodIP && replica.PrimaryIdFromSelf() == shard.PrimaryId {
			return shard, replica, node0, true
		}
	}
	return shard, nil, nil, true
}

func findFailbackStatus(cluster *valkeyiov1alpha1.ValkeyCluster, shardIndex int) *valkeyiov1alpha1.ShardFailbackStatus {
	for i := range cluster.Status.Failback {
		if int(cluster.Status.Failback[i].Shard) == shardIndex {
			return &cluster.Status.Failback[i]
		}
	}
	return nil
}

func removeFailbackStatus(cluster *valkeyiov1alpha1.ValkeyCluster, shardIndex int) {
	cluster.Status.Failback = slices.DeleteFunc(cluster.Status.Failback, func(f valkeyiov1alpha1.ShardFailbackStatus) bool {
		return int(f.Shard) == shardIndex
	})
}

// markRollHandoff records that the operator moved shardIndex's primary away to
// roll a pod, so the shard fails back without the quiet period.
func markRollHandoff(cluster *valkeyiov1alpha1.ValkeyCluster, shardIndex int) {
	handoff := valkeyiov1alpha1.ShardFailbackStatus{Shard: int32(shardIndex), Cause: valkeyiov1alpha1.FailbackCauseRoll}
	if f := findFailbackStatus(cluster, shardIndex); f != nil {
		*f = handoff
		return
	}
	cluster.Status.Failback = append(cluster.Status.Failback, handoff)
	slices.SortFunc(cluster.Status.Failback, func(a, b valkeyiov1alpha1.ShardFailbackStatus) int { return int(a.Shard - b.Shard) })
}

// useStoredIfNewer replaces cluster with the stored object when the two are
// different versions. The cluster comes from the informer cache, which can lag
// behind the status the previous reconcile wrote. status.failback is carried
// from one reconcile to the next, so an older copy could drop a roll handoff,
// restart a quiet period or repeat a failed attempt. The whole object is
// replaced, not status.failback alone, because updateStatus locks its write to
// cluster's resourceVersion: both must come from the same read. resourceVersion
// is opaque, so it is compared for equality only. When the stored object cannot
// be read, the cached copy is kept, and that lock still rejects a status write
// based on an older version.
func (r *ValkeyClusterReconciler) useStoredIfNewer(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) {
	if r.APIReader == nil {
		return
	}
	log := logf.FromContext(ctx)
	stored := &valkeyiov1alpha1.ValkeyCluster{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(cluster), stored); err != nil {
		log.V(1).Info("could not read the stored cluster, using the cached copy", "err", err)
		return
	}
	if stored.ResourceVersion == cluster.ResourceVersion {
		return
	}
	log.V(1).Info("the cached cluster is not the stored version, using the stored one")
	*cluster = *stored
}

// keepFailbackAttempts stores the failed attempt times in cluster's
// status.failback after updateStatus lost its write to a conflict.
// LastAttemptTime is the failback's backoff: without it a roll handoff skips
// the quiet period again, and the next reconcile retries at once. The failed
// attempt stays true whatever changed the cluster meanwhile, and the time only
// ever moves forward, on an entry that is still stored with the same cause, so
// this cannot undo another writer. Nothing else from the rejected status is
// written, as it may be older than what is stored.
//
// The removal of an entry after a successful failback is not carried over. The
// next reconcile's trackFailback drops the entry of a shard whose primary is
// its node-index 0 member before anything acts on it, and maybeFailback does
// not send a failover for such a shard.
//
// It tries once. If that write fails too, the attempt is not recorded.
func (r *ValkeyClusterReconciler) keepFailbackAttempts(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) {
	attempted := func(f valkeyiov1alpha1.ShardFailbackStatus) bool { return f.LastAttemptTime != nil }
	if r.APIReader == nil || !slices.ContainsFunc(cluster.Status.Failback, attempted) {
		return
	}
	log := logf.FromContext(ctx)
	stored := &valkeyiov1alpha1.ValkeyCluster{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(cluster), stored); err != nil {
		log.V(1).Info("could not read the stored cluster, failback attempt times not kept", "err", err)
		return
	}
	patch := client.MergeFromWithOptions(stored.DeepCopy(), client.MergeFromWithOptimisticLock{})
	changed := false
	for _, f := range cluster.Status.Failback {
		if !attempted(f) {
			continue
		}
		s := findFailbackStatus(stored, int(f.Shard))
		if s == nil || s.Cause != f.Cause {
			continue
		}
		// Stored times have whole seconds, so compare those.
		if s.LastAttemptTime != nil && s.LastAttemptTime.Unix() >= f.LastAttemptTime.Unix() {
			continue
		}
		s.LastAttemptTime = f.LastAttemptTime.DeepCopy()
		changed = true
	}
	if !changed {
		return
	}
	if err := r.Status().Patch(ctx, stored, patch); err != nil {
		log.V(1).Info("failback attempt times not kept", "err", err)
	}
}

// failbackDue reports whether f's shard may fail back now, and otherwise when
// the quiet period ends (zero while there is nothing to wait for).
func failbackDue(cluster *valkeyiov1alpha1.ValkeyCluster, f *valkeyiov1alpha1.ShardFailbackStatus, now time.Time) (bool, time.Time) {
	if f.ReplicaSyncedTime == nil {
		return false, time.Time{}
	}
	if canFailbackDuringRoll(f) {
		return true, time.Time{}
	}
	since := f.ReplicaSyncedTime.Time
	if f.LastAttemptTime != nil && f.LastAttemptTime.After(since) {
		since = f.LastAttemptTime.Time
	}
	due := since.Add(time.Duration(cluster.Spec.FailbackQuietPeriodSeconds()) * time.Second)
	if now.Before(due) {
		return false, due
	}
	return true, time.Time{}
}

// A rolling handoff bypasses the quiet period only on its first attempt.
func canFailbackDuringRoll(f *valkeyiov1alpha1.ShardFailbackStatus) bool {
	return f.Cause == valkeyiov1alpha1.FailbackCauseRoll && f.LastAttemptTime == nil
}

// restartedSince reports whether node's server started after since, which a
// restart between two reconciles leaves as the only trace. An unreadable
// uptime counts as no restart.
func restartedSince(node *valkey.NodeState, since, now time.Time) bool {
	uptime, err := strconv.ParseInt(node.Info["uptime_in_seconds"], 10, 64)
	return err == nil && now.Add(-time.Duration(uptime)*time.Second).After(since)
}

// trackFailback refreshes status.failback from the observed state: it adds the
// shards whose primary moved away from node-index 0, drops the ones that are
// back, and starts or clears each shard's quiet period clock. A shard whose
// primary is unknown keeps its entry with the clock cleared. It then sets the
// PrimaryDisplaced condition.
func trackFailback(cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList, now time.Time) {
	if state == nil {
		for i := range cluster.Status.Failback {
			cluster.Status.Failback[i].ReplicaSyncedTime = nil
		}
	} else {
		for shardIndex := range int(cluster.Spec.Shards) {
			if _, ip := findShardPrimary(state, shardIndex, nodes); ip == "" {
				// Nothing can be confirmed about node-index 0 either, so its
				// clock starts over once the primary is known again.
				if f := findFailbackStatus(cluster, shardIndex); f != nil {
					f.ReplicaSyncedTime = nil
				}
				continue
			}
			_, target, _, displaced := failbackCandidate(state, shardIndex, nodes)
			if !displaced {
				removeFailbackStatus(cluster, shardIndex)
				continue
			}
			f := findFailbackStatus(cluster, shardIndex)
			if f == nil {
				cluster.Status.Failback = append(cluster.Status.Failback, valkeyiov1alpha1.ShardFailbackStatus{Shard: int32(shardIndex), Cause: valkeyiov1alpha1.FailbackCauseUnplanned})
				f = &cluster.Status.Failback[len(cluster.Status.Failback)-1]
			}
			switch {
			case target == nil:
				f.ReplicaSyncedTime = nil
			case f.ReplicaSyncedTime == nil || restartedSince(target, f.ReplicaSyncedTime.Time, now):
				f.ReplicaSyncedTime = &metav1.Time{Time: now}
			}
		}
	}
	// Shards removed by a scale-in have nothing left to fail back.
	cluster.Status.Failback = slices.DeleteFunc(cluster.Status.Failback, func(f valkeyiov1alpha1.ShardFailbackStatus) bool {
		return f.Shard >= cluster.Spec.Shards
	})
	slices.SortFunc(cluster.Status.Failback, func(a, b valkeyiov1alpha1.ShardFailbackStatus) int { return int(a.Shard - b.Shard) })

	if len(cluster.Status.Failback) == 0 || (!cluster.Spec.FailbackEnabled() && !usesPrimaryPlacement(cluster.Spec.Scheduling)) {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionPrimaryDisplaced)
		return
	}
	f := &cluster.Status.Failback[0]
	what := fmt.Sprintf("The primary of shard %d is not its node-index 0 member", f.Shard)
	if n := len(cluster.Status.Failback); n > 1 {
		what = fmt.Sprintf("The primaries of %d shards, starting with shard %d, are not their node-index 0 member", n, f.Shard)
	}
	reason, message := valkeyiov1alpha1.ReasonFailbackWaitingForCluster, what+": failback waits for the cluster to be healthy"
	switch due, at := failbackDue(cluster, f, now); {
	case !cluster.Spec.FailbackEnabled():
		reason, message = valkeyiov1alpha1.ReasonFailbackDisabled, what+" and failback is disabled"
	case f.ReplicaSyncedTime == nil:
		reason, message = valkeyiov1alpha1.ReasonFailbackWaitingForReplica, what+": failback waits for that member to be a Ready replica in sync with the primary"
	case !due:
		reason, message = valkeyiov1alpha1.ReasonFailbackWaitingForQuietPeriod, what+": failback waits for the quiet period to end at "+at.UTC().Format(time.RFC3339)
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionPrimaryDisplaced, reason, message, metav1.ConditionTrue)
}

func usesPrimaryPlacement(s *valkeyiov1alpha1.SchedulingSpec) bool {
	if s == nil {
		return false
	}
	enabled := func(mode valkeyiov1alpha1.SpreadMode) bool {
		return mode == valkeyiov1alpha1.SpreadPreferred || mode == valkeyiov1alpha1.SpreadRequired
	}
	_, nodePrimaries, _ := effectiveNodeSpread(s)
	_, zonePrimaries, _ := effectiveZoneSpread(s)
	return (s.Node != nil && enabled(nodePrimaries)) ||
		(s.Zone != nil && (s.Zone.Pinning != nil || enabled(zonePrimaries)))
}

// maybeFailback fails shard shardIndex back to its node-index 0 member when
// its status.failback entry is due. With afterRollOnly it only acts on a shard
// the operator moved itself to roll a pod. It reports whether it sent a
// failover, successful or not, so the caller re-reads the topology before
// going on.
func (r *ValkeyClusterReconciler) maybeFailback(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList, shardIndex int, afterRollOnly bool) bool {
	if !cluster.Spec.FailbackEnabled() {
		return false
	}
	f := findFailbackStatus(cluster, shardIndex)
	if f == nil || (afterRollOnly && !canFailbackDuringRoll(f)) {
		return false
	}
	now := nowFn()
	if due, _ := failbackDue(cluster, f, now); !due {
		return false
	}
	shard, target, targetNode, displaced := failbackCandidate(state, shardIndex, nodes)
	if !displaced || target == nil {
		return false
	}
	// ValkeyNode Ready only checks the containers. Recheck the actual Pod
	// before both failback paths, including the roll walk that runs before
	// the cluster-wide readiness gate.
	if targetNode.Status.PodName == "" {
		return false
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	pod := &corev1.Pod{}
	log := logf.FromContext(ctx)
	if err := reader.Get(ctx, client.ObjectKey{Namespace: targetNode.Namespace, Name: targetNode.Status.PodName}, pod); err != nil {
		log.V(1).Info("could not read failback target pod", "err", err)
		return false
	}
	if pod.DeletionTimestamp != nil || pod.Status.PodIP != target.Address || !podReady(pod) {
		return false
	}
	log.Info("failing shard back to its node-index 0 member", "shardIndex", shardIndex, "target", target.Address, "cause", f.Cause)
	if err := failbackFn(ctx, r.Recorder, cluster, shard, target); err != nil {
		// Back off: the next attempt waits for a full quiet period, counted
		// from the failure rather than from before the handover timed out.
		log.Info("failback did not complete", "shardIndex", shardIndex, "err", err)
		f.LastAttemptTime = &metav1.Time{Time: nowFn()}
		return true
	}
	removeFailbackStatus(cluster, shardIndex)
	return true
}

// failbackRequeueAfter returns how long to wait before the earliest quiet
// period ends, capped at limit.
func failbackRequeueAfter(cluster *valkeyiov1alpha1.ValkeyCluster, limit time.Duration) time.Duration {
	if !cluster.Spec.FailbackEnabled() {
		return limit
	}
	now := nowFn()
	for i := range cluster.Status.Failback {
		if _, at := failbackDue(cluster, &cluster.Status.Failback[i], now); !at.IsZero() && at.Sub(now) < limit {
			limit = at.Sub(now) + time.Second
		}
	}
	return limit
}
