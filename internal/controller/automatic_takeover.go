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
	"reflect"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

const automaticTakeoverLabel = "valkey.io/automatic-takeover"

// TakeoverTrigger is a signal the operator can verify independently of a timeout.
type TakeoverTrigger string

const (
	PrimaryIdentityChanged TakeoverTrigger = "primary-id-changed"
	VolumeReplaced         TakeoverTrigger = "volume-replaced"
	NodeOutOfService       TakeoverTrigger = "node-out-of-service"
	RestartLoop            TakeoverTrigger = "restart-loop"
)

// Each annotation enables one rule and specifies how long its evidence must
// remain present. Omitted rules are disabled.
var takeoverRules = []TakeoverTrigger{PrimaryIdentityChanged, VolumeReplaced, NodeOutOfService, RestartLoop}

func takeoverPolicy(cluster *valkeyv1.ValkeyCluster) (map[TakeoverTrigger]time.Duration, error) {
	policy := make(map[TakeoverTrigger]time.Duration)
	for _, rule := range takeoverRules {
		key := "valkey.io/takeover-" + string(rule)
		value, exists := cluster.Annotations[key]
		if !exists || value == "disabled" {
			continue
		}
		delay, err := time.ParseDuration(value)
		if err != nil || delay < 0 || delay%time.Second != 0 {
			return nil, fmt.Errorf("%s must be disabled or a non-negative duration in whole seconds", key)
		}
		policy[rule] = delay
	}
	return policy, nil
}

func (r *ValkeyClusterReconciler) automaticTakeoverEnabled(cluster *valkeyv1.ValkeyCluster) bool {
	if cluster.Spec.Persistence == nil || cluster.Labels[automaticTakeoverLabel] != annotationTrueValue {
		return false
	}
	policy, err := takeoverPolicy(cluster)
	return err == nil && len(policy) > 0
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
			VolumeUID: member.Status.DataVolumeUID, Host: pod.Spec.NodeName,
		})
	}
	slices.SortFunc(primaries, func(a, b valkeyv1.TakeoverPrimary) int { return cmp.Compare(a.NodeID, b.NodeID) })
	return r.patchTakeoverPrimaries(ctx, cluster, primaries)
}

// Only a healthy observation can arm another attempt. A stale reconcile must
// neither restore a spent entry nor overwrite a concurrent policy change.
func (r *ValkeyClusterReconciler) patchTakeoverPrimaries(ctx context.Context, cluster *valkeyv1.ValkeyCluster, primaries []valkeyv1.TakeoverPrimary) error {
	if reflect.DeepEqual(cluster.Status.TakeoverPrimaries, primaries) {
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
	for _, p := range cluster.DeepCopy().Status.TakeoverPrimaries {
		primaries[p.NodeID] = p
	}
	nodes, trigger := r.verifyTakeover(ctx, cluster, state, candidates, primaries)
	if err := r.recordTakeoverEvidence(ctx, cluster, primaries, nodes != nil); err != nil {
		logf.FromContext(ctx).Error(err, "cannot record takeover evidence")
		return false
	}
	if trigger == "" {
		return false
	}

	// Recheck both sides. Valkey can elect a primary during the API reads,
	// and a pod can move or a fence can be lifted during the scrape.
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
	if err := r.recordTakeoverEvidence(ctx, cluster, primaries, nodes != nil); err != nil {
		return false
	}
	if confirmed != trigger {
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
	now[0].trigger = trigger
	_, handled := r.promoteOrphanedReplicas(ctx, cluster, fresh, nodes, now)
	return handled
}

// An unavailable view cannot extend a rule's verified waiting period.
func (r *ValkeyClusterReconciler) recordTakeoverEvidence(ctx context.Context, cluster *valkeyv1.ValkeyCluster, primaries map[string]valkeyv1.TakeoverPrimary, verified bool) error {
	observed := slices.Clone(cluster.Status.TakeoverPrimaries)
	for i := range observed {
		p := primaries[observed[i].NodeID]
		if !verified {
			p.Observations = nil
		}
		observed[i] = p
	}
	return r.patchTakeoverPrimaries(ctx, cluster, observed)
}

func sameTakeoverTarget(a, b orphan) bool {
	return a.primaryId == b.primaryId && a.replica.Id == b.replica.Id && a.replica.Address == b.replica.Address &&
		a.replica.Info["run_id"] == b.replica.Info["run_id"]
}

// One takeover may let Valkey elect replicas for all remaining shards.
// Check every orphan, even though we issue only the first command.
func (r *ValkeyClusterReconciler) verifyTakeover(ctx context.Context, cluster *valkeyv1.ValkeyCluster, state *valkey.ClusterState, candidates []orphan, primaries map[string]valkeyv1.TakeoverPrimary) (*valkeyv1.ValkeyNodeList, TakeoverTrigger) {
	lost := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		// A replica still pointing at a replacement can start a full sync
		// from it at any moment, even while it reports the old stream.
		if c.replacementID != "" || !replicaCanTakeOver(c.replica, primaries[c.primaryId]) {
			return nil, ""
		}
		lost[c.primaryId] = true
	}

	nodes := &valkeyv1.ValkeyNodeList{}
	if err := r.uncachedReader().List(ctx, nodes, client.InNamespace(cluster.Namespace), client.MatchingLabels{LabelCluster: cluster.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "cannot verify takeover members")
		return nil, ""
	}
	members, byID := takeoverMembers(cluster, nodes, state, lost)
	if members == nil {
		return nil, ""
	}

	policy, err := takeoverPolicy(cluster)
	if err != nil {
		return nil, ""
	}
	var trigger TakeoverTrigger
	eligible := true
	for i, c := range candidates {
		p := primaries[c.primaryId]
		old, target := members[p.ValkeyNode], byID[c.replica.Id]
		if old == nil || target == nil || old == target || !nodeReady(target) ||
			(byID[p.NodeID] != nil && byID[p.NodeID] != old) ||
			old.Labels[LabelShardIndex] == "" || old.Labels[LabelShardIndex] != target.Labels[LabelShardIndex] {
			return nil, ""
		}
		signals, err := r.takeoverEvidence(ctx, old, target, p, c.replica, state, policy)
		if err != nil {
			logf.FromContext(ctx).Error(err, "cannot verify automatic takeover", "primary", p.NodeID)
		}
		var matched TakeoverTrigger
		observations := make([]valkeyv1.TakeoverObservation, 0, len(policy))
		for _, reason := range takeoverRules {
			minimum, enabled := policy[reason]
			if !enabled {
				continue
			}
			evidence := signals[reason]
			if evidence == "" {
				continue
			}
			evidence += "/" + cluster.Annotations["valkey.io/takeover-"+string(reason)]
			observed := observeTakeover(p.Observations, reason, evidence, time.Now())
			observations = append(observations, observed)
			down, err := strconv.ParseInt(c.replica.Info["master_link_down_since_seconds"], 10, 64)
			if matched == "" && err == nil && down >= int64(minimum/time.Second) &&
				time.Since(observed.Since.Time) >= minimum {
				matched = reason
			}
		}
		p.Observations = observations
		primaries[c.primaryId] = p
		if matched == "" {
			eligible = false
		}
		if i == 0 {
			trigger = matched
		}
	}
	if !eligible {
		return nodes, ""
	}
	return nodes, trigger
}

// A full sync from a blank replacement may already have finished. Compare
// replication IDs as well as offsets, which only order one stream.
func replicaCanTakeOver(n *valkey.NodeState, p valkeyv1.TakeoverPrimary) bool {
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

func observeTakeover(previous []valkeyv1.TakeoverObservation, reason TakeoverTrigger, evidence string, now time.Time) valkeyv1.TakeoverObservation {
	for _, observed := range previous {
		if observed.Rule == string(reason) && observed.Evidence == evidence && observed.Since != nil {
			return observed
		}
	}
	return valkeyv1.TakeoverObservation{Rule: string(reason), Evidence: evidence, Since: new(metav1.NewTime(now.Truncate(time.Second)))}
}

func (r *ValkeyClusterReconciler) takeoverEvidence(ctx context.Context, old, target *valkeyv1.ValkeyNode, p valkeyv1.TakeoverPrimary, replica *valkey.NodeState, state *valkey.ClusterState, policy map[TakeoverTrigger]time.Duration) (map[TakeoverTrigger]string, error) {
	reader := r.uncachedReader()
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: old.Namespace, Name: target.Status.PodName}, pod); err != nil {
		return nil, err
	}
	if !memberPod(target, pod) || pod.DeletionTimestamp != nil || pod.Status.PodIP != replica.Address || !podReady(pod) || !serverRunningAndReady(pod) {
		return nil, nil
	}
	if podHasReadinessGate(pod, initialSyncGate) {
		if synced, _, _, _ := initialSyncGateChange(pod, replica, false, ""); !synced {
			return nil, nil
		}
	}

	pvc := &corev1.PersistentVolumeClaim{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: old.Namespace, Name: valkeyNodePVCName(old)}, pvc); err != nil {
		return nil, err
	}
	if pvc.DeletionTimestamp != nil || pvc.Status.Phase != corev1.ClaimBound || pvc.UID == "" || string(pvc.UID) != old.Status.DataVolumeUID {
		return nil, nil
	}
	primary := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: old.Namespace, Name: valkeyNodeResourceName(old) + "-0"}, primary); err != nil {
		return nil, err
	}
	if !memberPod(old, primary) {
		return nil, nil
	}
	signals := make(map[TakeoverTrigger]string)
	_, restartLoop := policy[RestartLoop]
	if _, outOfService := policy[NodeOutOfService]; outOfService || restartLoop {
		fence, err := r.fencedHost(ctx, primary, p.Host)
		if err != nil {
			logf.FromContext(ctx).Error(err, "cannot verify primary fencing", "primary", p.NodeID)
		}
		if fence != "" {
			signals[NodeOutOfService] = fence
			if primaryRestartLoop(primary) {
				signals[RestartLoop] = fence
			}
		}
	}
	replacement := replacementMatches(old, primary, p, state)
	if replacement {
		evidence := string(primary.UID) + "/" + old.Status.ClusterNodeID + "/" + old.Status.DataVolumeUID
		signals[PrimaryIdentityChanged] = evidence
		if old.Status.DataVolumeUID != p.VolumeUID {
			signals[VolumeReplaced] = evidence
		}
	}
	return signals, nil
}

func replacementMatches(old *valkeyv1.ValkeyNode, primary *corev1.Pod, p valkeyv1.TakeoverPrimary, state *valkey.ClusterState) bool {
	if old.Status.ClusterNodeID == p.NodeID || !nodeReady(old) || !replacementReady(primary) ||
		primary.Name != old.Status.PodName || primary.Status.PodIP != old.Status.PodIP {
		return false
	}
	return slices.ContainsFunc(state.PendingNodes, func(n *valkey.NodeState) bool {
		self := n.Myself()
		return n.Id == old.Status.ClusterNodeID && n.Address == primary.Status.PodIP && n.Info["loading"] == "0" &&
			self != nil && self.Id == n.Id && self.IsPrimary() && !self.HasSlotAssignment()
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

// Only an explicit shutdown assertion counts. A missing Node, a failed
// heartbeat, and an unschedulable replacement are not fencing.
func (r *ValkeyClusterReconciler) fencedHost(ctx context.Context, pod *corev1.Pod, host string) (string, error) {
	if host == "" || (pod.Spec.NodeName != "" && pod.Spec.NodeName != host) || podReady(pod) {
		return "", nil
	}
	node := &corev1.Node{}
	if err := r.uncachedReader().Get(ctx, client.ObjectKey{Name: host}, node); err != nil {
		return "", err
	}
	if node.DeletionTimestamp != nil || !slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && (c.Status == corev1.ConditionFalse || c.Status == corev1.ConditionUnknown)
	}) {
		return "", nil
	}
	for _, taint := range node.Spec.Taints {
		if taint.Key == corev1.TaintNodeOutOfService && (taint.Effect == corev1.TaintEffectNoExecute || taint.Effect == corev1.TaintEffectNoSchedule) {
			return string(pod.UID) + "/" + string(node.UID) + "/" + host + "/" + nodeReadySince(node), nil
		}
	}
	return "", nil
}

// A cumulative restart count alone can describe a server that recovered.
// Require the server to be backing off after repeated failures right now.
func primaryRestartLoop(pod *corev1.Pod) bool {
	server := serverContainerStatus(pod)
	return server != nil && server.RestartCount >= 3 &&
		server.State.Waiting != nil && server.State.Waiting.Reason == "CrashLoopBackOff" &&
		server.LastTerminationState.Terminated != nil && server.LastTerminationState.Terminated.ExitCode != 0
}

func nodeReadySince(node *corev1.Node) string {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.LastTransitionTime.UTC().Format(time.RFC3339)
		}
	}
	return ""
}
