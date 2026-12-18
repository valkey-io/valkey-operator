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
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// errSlotOwnershipConflict wraps errShardRollSkipped, so Reconcile carries on past it.
var errSlotOwnershipConflict = fmt.Errorf("%w: nodes claim a shard's slots with the same config epoch", errShardRollSkipped)

func ownershipTied(state *valkey.ClusterState, shardIndex int, nodes *valkeyiov1alpha1.ValkeyNodeList) bool {
	return slices.ContainsFunc(state.Shards, func(shard *valkey.ShardState) bool {
		return len(shard.TiedPrimaries) > 0 && shardIndexFromState(shard, nodes) == shardIndex
	})
}

// reportRivalPrimaries returns the Degraded reason and message of any rival
// claims, or two empty strings when no shard has them.
func (r *ValkeyClusterReconciler) reportRivalPrimaries(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) (string, string) {
	key := client.ObjectKeyFromObject(cluster)
	reason, message := rivalPrimaries(state, nodes)
	degraded := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	if message == "" {
		r.rivalPrimaryWarnings.Delete(key)
		if degraded != nil &&
			(degraded.Reason == valkeyiov1alpha1.ReasonStalePrimaryClaimsSlots || degraded.Reason == valkeyiov1alpha1.ReasonSlotOwnershipConflict) {
			meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		}
		return "", ""
	}
	// Their reporters warn when Degraded's reason changes (or retry until a
	// failed migration finishes), so taking it over at the top of the pass
	// would repeat their Warnings or drop RebalanceFailed on an earlier return.
	if degraded == nil ||
		(degraded.Reason != valkeyiov1alpha1.ReasonUsersACLUnresolved &&
			degraded.Reason != valkeyiov1alpha1.ReasonSplitClusterBlocked &&
			degraded.Reason != valkeyiov1alpha1.ReasonRebalanceFailed) {
		setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, reason, message, metav1.ConditionTrue)
	}
	// Kept here rather than read from Degraded, which other reasons take over.
	if previous, seen := r.rivalPrimaryWarnings.Swap(key, message); !seen || previous != message {
		logf.FromContext(ctx).Info("nodes claim the same slots", "reason", reason, "detail", message)
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, reason, "CheckSlotOwnership", "%s", message)
	}
	return reason, message
}

// restoreRivalDegraded restores an active rival-primary Degraded condition
// immediately after a higher-priority Degraded reason (such as
// SplitClusterBlocked or RebalanceFailed) clears earlier in the pass.
func restoreRivalDegraded(cluster *valkeyiov1alpha1.ValkeyCluster, reason, message string) {
	if message != "" && meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded) == nil {
		setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, reason, message, metav1.ConditionTrue)
	}
}

func rivalPrimaries(state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) (reason, message string) {
	type claimed struct {
		index int
		shard *valkey.ShardState
	}
	var shards []claimed
	for _, shard := range state.Shards {
		if len(shard.StalePrimaries) > 0 || len(shard.TiedPrimaries) > 0 {
			shards = append(shards, claimed{shardIndexFromState(shard, nodes), shard})
		}
	}
	// The scrape lists shards in no fixed order, and a changed message is a new Warning.
	slices.SortFunc(shards, func(a, b claimed) int {
		return cmp.Or(cmp.Compare(a.index, b.index), cmp.Compare(a.shard.Id, b.shard.Id))
	})
	var tied, stale []string
	for _, c := range shards {
		name := fmt.Sprintf("shard %d", c.index)
		if c.index < 0 {
			name = "shard " + c.shard.Id
		}
		primary := c.shard.GetPrimaryNode()
		if len(c.shard.TiedPrimaries) > 0 {
			claimants := []string{claimant(primary)}
			for _, n := range c.shard.TiedPrimaries {
				claimants = append(claimants, claimant(n))
			}
			tied = append(tied, fmt.Sprintf("%s claim the slots of %s with the same config epoch %d, so its roll and scale-in wait",
				strings.Join(claimants[:len(claimants)-1], ", ")+" and "+claimants[len(claimants)-1], name, primary.ConfigEpoch()))
		}
		for _, n := range c.shard.StalePrimaries {
			stale = append(stale, fmt.Sprintf("%s claims the slots of %s with config epoch %d, below the epoch %d of its primary %s",
				claimant(n), name, n.ConfigEpoch(), primary.ConfigEpoch(), claimant(primary)))
		}
	}
	// A tie decides the reason, since it holds the shard's roll and scale-in.
	switch {
	case len(tied) > 0:
		reason = valkeyiov1alpha1.ReasonSlotOwnershipConflict
	case len(stale) > 0:
		reason = valkeyiov1alpha1.ReasonStalePrimaryClaimsSlots
	default:
		return "", ""
	}
	return reason, strings.Join(append(tied, stale...), "; ")
}

func claimant(n *valkey.NodeState) string {
	return n.Id + " at " + n.Address
}
