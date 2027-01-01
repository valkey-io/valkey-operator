/*
Copyright 2027 Valkey Contributors.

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
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

func (r *ValkeyClusterReconciler) automaticTakeoverEnabled(cluster *valkeyv1.ValkeyCluster) bool {
	policy := cluster.Spec.AutomaticTakeover
	return cluster.Spec.Persistence != nil && policy != nil &&
		policy.PrimaryIdentityChanged != nil && *policy.PrimaryIdentityChanged == valkeyv1.AutomaticTakeoverEnabled
}

// Remember the actual slot owners while the cluster is healthy. A ValkeyNode
// replaces status.clusterNodeID when its server returns under a new ID. At
// that point neither the old IP nor node-index 0 identifies the lost primary.
func (r *ValkeyClusterReconciler) rememberPrimaries(ctx context.Context, cluster *valkeyv1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyv1.ValkeyNodeList) error {
	if !r.automaticTakeoverEnabled(cluster) {
		return nil
	}
	members := make(map[string]*valkeyv1.ValkeyNode, len(nodes.Items))
	for i := range nodes.Items {
		node := &nodes.Items[i]
		members[node.Status.ClusterNodeID] = node
	}
	primaries := make([]valkeyv1.TakeoverPrimary, 0, len(state.Shards))
	for _, shard := range state.Shards {
		p := shard.GetPrimaryNode()
		if p == nil || len(p.GetSlots()) == 0 || p.Info["master_replid"] == "" || p.ClusterInfo["cluster_state"] != "ok" {
			continue
		}
		member := members[p.Id]
		if member == nil || !metav1.IsControlledBy(member, cluster) || member.Status.PodIP != p.Address ||
			member.Status.DataVolumeUID == "" || !nodeReady(member) {
			continue
		}
		pod := &corev1.Pod{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: member.Status.PodName}, pod); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if pod.DeletionTimestamp != nil || pod.Status.PodIP != p.Address || pod.Spec.NodeName == "" || !podReady(pod) || !memberPod(member, pod) {
			continue
		}
		primaries = append(primaries, valkeyv1.TakeoverPrimary{
			NodeID: p.Id, ValkeyNode: member.Name, ReplicationID: p.Info["master_replid"],
			VolumeUID: member.Status.DataVolumeUID,
		})
	}
	slices.SortFunc(primaries, func(a, b valkeyv1.TakeoverPrimary) int { return cmp.Compare(a.NodeID, b.NodeID) })
	return r.patchTakeoverPrimaries(ctx, cluster, primaries)
}

// Only a healthy observation can arm another attempt. A stale reconcile must
// neither restore a spent entry nor overwrite a concurrent policy change.
func (r *ValkeyClusterReconciler) patchTakeoverPrimaries(ctx context.Context, cluster *valkeyv1.ValkeyCluster, primaries []valkeyv1.TakeoverPrimary) error {
	if slices.Equal(cluster.Status.TakeoverPrimaries, primaries) {
		return nil
	}
	updated := cluster.DeepCopy()
	updated.Status.TakeoverPrimaries = primaries
	if err := r.Status().Patch(ctx, updated, client.MergeFromWithOptions(cluster, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	cluster.ResourceVersion = updated.ResourceVersion
	cluster.Status.TakeoverPrimaries = updated.Status.TakeoverPrimaries
	return nil
}

func (r *ValkeyClusterReconciler) consumePrimary(ctx context.Context, cluster *valkeyv1.ValkeyCluster, id string) error {
	remaining := slices.DeleteFunc(slices.Clone(cluster.Status.TakeoverPrimaries), func(p valkeyv1.TakeoverPrimary) bool {
		return p.NodeID == id
	})
	return r.patchTakeoverPrimaries(ctx, cluster, remaining)
}

// tryAutomaticTakeover reports whether a command was attempted. Writing a
// manual approval here could leave it valid after a restart or policy change.
func (r *ValkeyClusterReconciler) tryAutomaticTakeover(ctx context.Context, cluster *valkeyv1.ValkeyCluster, state *valkey.ClusterState, candidates []orphan, dial valkey.DialFunc) bool {
	if !r.automaticTakeoverEnabled(cluster) || len(candidates) == 0 || len(cluster.Status.TakeoverPrimaries) < len(candidates) || hasAuthorizedOrphan(cluster, candidates) {
		return false
	}
	missing := make([]string, len(candidates))
	for i, candidate := range candidates {
		missing[i] = candidate.primaryId
	}
	if !state.ConfirmsQuorumLoss(missing, int(cluster.Spec.Shards)) {
		return false
	}

	primaries := make(map[string]valkeyv1.TakeoverPrimary, len(cluster.Status.TakeoverPrimaries))
	for _, p := range cluster.Status.TakeoverPrimaries {
		primaries[p.NodeID] = p
	}
	nodes, verified := r.verifyTakeover(ctx, cluster, state, candidates, primaries)
	if !verified {
		return false
	}

	// Recheck both sides. Valkey can elect a primary during the API reads,
	// and a replacement can stop or change during the scrape.
	fresh := r.scrapeClusterState(ctx, nodes, dial)
	if !fresh.ConfirmsQuorumLoss(missing, int(cluster.Spec.Shards)) {
		return false
	}
	now := orphansToTakeOver(fresh)
	stabilizeManualTakeoverReplicas(fresh, now)
	if !slices.EqualFunc(candidates, now, sameTakeoverTarget) {
		return false
	}
	noteReplacementPrimaries(fresh, now)
	nodes, confirmed := r.verifyTakeover(ctx, cluster, fresh, now, primaries)
	if !confirmed {
		return false
	}

	current := &valkeyv1.ValkeyCluster{}
	if err := r.uncachedReader().Get(ctx, client.ObjectKeyFromObject(cluster), current); err != nil {
		logf.FromContext(ctx).Error(err, "cannot read automatic takeover policy")
		return false
	}
	if current.UID != cluster.UID || current.DeletionTimestamp != nil || reconciliationPaused(current) ||
		current.ResourceVersion != cluster.ResourceVersion || current.Generation != cluster.Generation || !r.automaticTakeoverEnabled(current) {
		return false
	}
	if err := r.consumePrimary(ctx, current, candidates[0].primaryId); err != nil {
		logf.FromContext(ctx).Error(err, "cannot claim automatic takeover")
		return false
	}
	cluster.ResourceVersion = current.ResourceVersion
	cluster.Status.TakeoverPrimaries = current.Status.TakeoverPrimaries
	now[0].automatic = true
	_, handled := r.promoteOrphanedReplicas(ctx, cluster, fresh, nodes, now)
	return handled
}

func sameTakeoverTarget(a, b orphan) bool {
	return a.primaryId == b.primaryId && a.replica.Id == b.replica.Id && a.replica.Address == b.replica.Address &&
		a.replica.Info["run_id"] == b.replica.Info["run_id"]
}

// One takeover may let Valkey elect replicas for all remaining shards.
// Check every orphan, even though we issue only the first command.
func (r *ValkeyClusterReconciler) verifyTakeover(ctx context.Context, cluster *valkeyv1.ValkeyCluster, state *valkey.ClusterState, candidates []orphan, primaries map[string]valkeyv1.TakeoverPrimary) (*valkeyv1.ValkeyNodeList, bool) {
	lost := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		// A replica still pointing at a replacement can start a full sync
		// from it at any moment, even while it reports the old stream.
		if c.replacementID != "" || !replicaCanTakeOver(c.replica, primaries[c.primaryId]) {
			return nil, false
		}
		lost[c.primaryId] = true
	}

	nodes := &valkeyv1.ValkeyNodeList{}
	if err := r.uncachedReader().List(ctx, nodes, client.InNamespace(cluster.Namespace), client.MatchingLabels{LabelCluster: cluster.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "cannot verify takeover members")
		return nil, false
	}
	members, byID := takeoverMembers(cluster, nodes, state, lost)
	if members == nil {
		return nil, false
	}

	for _, candidate := range candidates {
		p := primaries[candidate.primaryId]
		old, target := members[p.ValkeyNode], byID[candidate.replica.Id]
		if old == nil || target == nil || old == target || !nodeReady(target) ||
			(byID[p.NodeID] != nil && byID[p.NodeID] != old) ||
			old.Labels[LabelShardIndex] == "" || old.Labels[LabelShardIndex] != target.Labels[LabelShardIndex] {
			return nil, false
		}
		verified, err := r.verifyReplacement(ctx, old, target, p, candidate.replica, state)
		if err != nil {
			logf.FromContext(ctx).Error(err, "cannot verify primary replacement", "primary", p.NodeID)
			return nil, false
		}
		if !verified {
			return nil, false
		}
	}
	return nodes, true
}

// A full sync from a blank replacement may already have finished. Compare
// replication IDs as well as offsets, which only order one stream.
func replicaCanTakeOver(n *valkey.NodeState, p valkeyv1.TakeoverPrimary) bool {
	down, err := strconv.ParseInt(n.Info["master_link_down_since_seconds"], 10, 64)
	if err != nil || down < 0 {
		return false
	}
	self := n.Myself()
	return self != nil && self.Id == n.Id && self.PrimaryId == p.NodeID && !self.IsAutomaticFailoverDisabled() &&
		n.Info["run_id"] != "" && n.Info["loading"] == "0" && n.Info["master_sync_in_progress"] == "0" &&
		n.Info["master_host"] != "" && n.Info["master_port"] != "" &&
		n.Info["master_link_status"] == "down" && n.ReplicationOffset() > 0 &&
		p.ReplicationID != "" && n.Info["master_replid"] == p.ReplicationID
}

// Account for every member except a lost primary. An unreachable sibling
// may be further ahead or already serving the shard on another partition.
func takeoverMembers(cluster *valkeyv1.ValkeyCluster, nodes *valkeyv1.ValkeyNodeList, state *valkey.ClusterState, lost map[string]bool) (map[string]*valkeyv1.ValkeyNode, map[string]*valkeyv1.ValkeyNode) {
	if len(nodesRejectingOperator(nodes)) != 0 || int64(len(nodes.Items)) != int64(cluster.Spec.Shards)*(1+int64(cluster.GetReplicasPerShard())) {
		return nil, nil
	}
	seen := make(map[string]string, len(nodes.Items))
	for _, n := range state.AllNodes() {
		seen[n.Id] = n.Address
	}
	members := make(map[string]*valkeyv1.ValkeyNode, len(nodes.Items))
	byID := make(map[string]*valkeyv1.ValkeyNode, len(nodes.Items))
	for i := range nodes.Items {
		node := &nodes.Items[i]
		id := node.Status.ClusterNodeID
		if id == "" || byID[id] != nil || node.DeletionTimestamp != nil || !metav1.IsControlledBy(node, cluster) {
			return nil, nil
		}
		if !lost[id] && (seen[id] == "" || seen[id] != node.Status.PodIP) {
			return nil, nil
		}
		members[node.Name], byID[id] = node, node
	}
	return members, byID
}

func (r *ValkeyClusterReconciler) verifyReplacement(ctx context.Context, old, target *valkeyv1.ValkeyNode, p valkeyv1.TakeoverPrimary, replica *valkey.NodeState, state *valkey.ClusterState) (bool, error) {
	reader := r.uncachedReader()
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: old.Namespace, Name: target.Status.PodName}, pod); err != nil {
		return false, err
	}
	if !memberPod(target, pod) || pod.DeletionTimestamp != nil || pod.Status.PodIP != replica.Address || !podReady(pod) || !serverRunningAndReady(pod) {
		return false, nil
	}
	if podHasReadinessGate(pod, initialSyncGate) {
		if synced, _, _, _ := initialSyncGateChange(pod, replica, false, ""); !synced {
			return false, nil
		}
	}

	pvc := &corev1.PersistentVolumeClaim{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: old.Namespace, Name: valkeyNodePVCName(old)}, pvc); err != nil {
		return false, err
	}
	if pvc.DeletionTimestamp != nil || pvc.Status.Phase != corev1.ClaimBound || pvc.UID == "" || string(pvc.UID) != old.Status.DataVolumeUID {
		return false, nil
	}
	primary := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: old.Namespace, Name: valkeyNodeResourceName(old) + "-0"}, primary); err != nil {
		return false, err
	}
	if !memberPod(old, primary) {
		return false, nil
	}
	return replacementMatches(old, primary, p, state), nil
}

func replacementMatches(old *valkeyv1.ValkeyNode, primary *corev1.Pod, p valkeyv1.TakeoverPrimary, state *valkey.ClusterState) bool {
	if old.Status.ClusterNodeID == p.NodeID || !nodeReady(old) || !replacementReady(primary) ||
		primary.Name != old.Status.PodName || primary.Status.PodIP != old.Status.PodIP {
		return false
	}
	return slices.ContainsFunc(state.PendingNodes, func(node *valkey.NodeState) bool {
		self := node.Myself()
		return node.Id == old.Status.ClusterNodeID && node.Address == primary.Status.PodIP && node.Info["loading"] == "0" &&
			self != nil && self.Id == node.Id && self.IsPrimary() && !self.HasSlotAssignment()
	})
}

func replacementReady(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil || !podContainersReady(pod) || !serverRunningAndReady(pod) {
		return false
	}
	if podReady(pod) {
		return true
	}
	// A slotless replacement cannot earn the initial sync gate until it
	// joins the recovered shard. Never bypass other readiness gates.
	waitingForSync := false
	for _, gate := range pod.Spec.ReadinessGates {
		if c := podCondition(pod, gate.ConditionType); c != nil && c.Status == corev1.ConditionTrue {
			continue
		}
		if gate.ConditionType != initialSyncGate {
			return false
		}
		waitingForSync = true
	}
	return waitingForSync
}

func memberPod(member *valkeyv1.ValkeyNode, pod *corev1.Pod) bool {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "StatefulSet" || owner.Name != valkeyNodeResourceName(member) {
		return false
	}
	return slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
		return v.Name == dataVolumeName && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == valkeyNodePVCName(member)
	})
}
