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
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// initialSyncGate is the readiness gate on a cluster member's pod. The cluster
// controller sets it once the pod holds its shard's data: it owns slots, or it
// is a replica whose full sync has finished. Pod Ready includes the gate, so
// the PodDisruptionBudget does not count a replacement replica before it has
// the data, and a drain cannot evict the primary it is still copying from.
// The node walk reads ContainersReady (podContainersReady), so it never waits
// on the gate it is responsible for.
const initialSyncGate corev1.PodConditionType = "valkey.io/initial-sync-complete"

// initialSyncGateRecheck is how soon the cluster reconciles again while a
// member's readiness gate or PodReady condition is still pending.
const initialSyncGateRecheck = 5 * time.Second

// usesInitialSyncGate reports whether the node's pod carries initialSyncGate:
// a member the cluster controller built, which has all three cluster labels.
// A standalone ValkeyNode, even one with the cluster label, has no controller
// to set the gate. Membership is read from labels rather than the owner
// reference, as in usesPrimaryHandoffScript, so both controllers build the
// same pod template.
func usesInitialSyncGate(node *valkeyiov1alpha1.ValkeyNode) bool {
	return node.Labels[LabelCluster] != "" && node.Labels[LabelShardIndex] != "" && node.Labels[LabelNodeIndex] != ""
}

// gateVerdict is what one scrape says about a node's initialSyncGate.
type gateVerdict int

const (
	// gateKeep: no evidence either way, so the pod keeps its current value.
	gateKeep gateVerdict = iota
	// gateSet: the node holds its shard's data.
	gateSet
	// gateClear: the node is loading a dataset or receiving a full sync.
	gateClear
)

// initialSyncVerdict decides a node's gate from this pass's scrape, with the
// condition reason and message to record. A replica whose link drops keeps a
// gate it already has, since it still holds the data. A load or a full sync
// clears it, since the node is replacing its dataset, for example after a
// restart with an empty one.
func initialSyncVerdict(n *valkey.NodeState, newShardPrimary bool) (gateVerdict, string, string) {
	if n == nil {
		return gateKeep, "", ""
	}
	if n.Info["loading"] == "1" {
		return gateClear, "Loading", "The server is loading its dataset"
	}
	if n.Info["master_sync_in_progress"] == "1" {
		return gateClear, "FullSyncInProgress", "The replica is receiving a full sync from its primary"
	}
	if n.IsPrimary() {
		if len(n.GetSlots()) > 0 {
			return gateSet, "OwnsSlots", "The primary owns slots"
		}
		if newShardPrimary {
			return gateSet, "NewShardPrimary", "The primary of a shard that is not in the cluster yet has no data to copy"
		}
		return gateKeep, "", ""
	}
	if n.Info["master_link_status"] == "up" {
		return gateSet, "ReplicaSynced", "The replica finished its full sync from its primary"
	}
	return gateKeep, "", ""
}

// newShardPrimaries returns the pod IPs of node-index 0 members whose shard is
// not in the topology yet. Such a primary has nothing to copy, so its gate is
// set before it receives slots, which covers both cluster creation and
// scale-out. It returns nothing unless the scrape reached every member with a
// pod IP: a member the scrape missed may be what puts the shard in the
// topology.
func newShardPrimaries(state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) map[string]bool {
	if state == nil {
		return nil
	}
	for i := range nodes.Items {
		if ip := nodes.Items[i].Status.PodIP; ip != "" && !state.HasAddress(ip) {
			return nil
		}
	}
	primaries := map[string]bool{}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if n.Labels[LabelNodeIndex] != "0" || n.Status.PodIP == "" {
			continue
		}
		shardIndex, err := strconv.Atoi(n.Labels[LabelShardIndex])
		if err != nil || shardExistsInTopology(state, shardIndex, nodes) {
			continue
		}
		primaries[n.Status.PodIP] = true
	}
	return primaries
}

// readyServerContainers returns, for each member pod, the ID of its server
// container when that container is running and ready.
func (r *ValkeyClusterReconciler) readyServerContainers(ctx context.Context, nodes *valkeyiov1alpha1.ValkeyNodeList) map[string]string {
	ready := map[string]string{}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if !usesInitialSyncGate(node) || node.Status.PodName == "" {
			continue
		}
		pod := &corev1.Pod{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: node.Status.PodName}, pod); err != nil {
			continue
		}
		if serverRunningAndReady(pod) {
			ready[pod.Name] = serverContainerStatus(pod).ContainerID
		}
	}
	return ready
}

// syncInitialSyncGates sets initialSyncGate on each member pod from this
// pass's scrape. A node the scrape missed keeps its value. readyBefore holds
// the server containers that were ready before the scrape (see
// readyServerContainers). It reports whether any gated pod is still waiting
// for its initial sync gate or for kubelet to report PodReady.
func (r *ValkeyClusterReconciler) syncInitialSyncGates(ctx context.Context, nodes *valkeyiov1alpha1.ValkeyNodeList, state *valkey.ClusterState, readyBefore map[string]string) (bool, error) {
	scraped := map[string]*valkey.NodeState{}
	if state != nil {
		for _, n := range state.AllNodes() {
			scraped[n.Address] = n
		}
	}
	newPrimaries := newShardPrimaries(state, nodes)
	pending := false
	var errs []error
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if !usesInitialSyncGate(node) || node.Status.PodName == "" {
			continue
		}
		pod := &corev1.Pod{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: node.Status.PodName}, pod); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, err)
				pending = true
			}
			continue
		}
		// A pod from before the gate existed has no gate to set until it rolls.
		if pod.DeletionTimestamp != nil || !podHasReadinessGate(pod, initialSyncGate) {
			continue
		}
		// The scrape is keyed by the node's recorded IP. A pod under the same
		// name with another IP is a replacement the scrape does not describe.
		var scrape *valkey.NodeState
		if ip := node.Status.PodIP; ip != "" && ip == pod.Status.PodIP {
			scrape = scraped[ip]
		}
		want, write, reason, message := initialSyncGateChange(pod, scrape, newPrimaries[node.Status.PodIP], readyBefore[pod.Name])
		if write {
			if err := r.setInitialSyncGate(ctx, pod, want, reason, message); err != nil {
				errs = append(errs, err)
				pending = true
				continue
			}
			logf.FromContext(ctx).V(1).Info("initial sync gate updated", "pod", pod.Name, "ready", want, "reason", reason)
		}
		// A gate write does not update PodReady. Wait for the kubelet's
		// condition, and never use a PodReady snapshot from before a write.
		if write || !want || !podReady(pod) {
			pending = true
		}
	}
	return pending, errors.Join(errs...)
}

// initialSyncGateChange decides the pod's gate and whether to write it. A true
// gate belongs to the server container that earned it, whose ID the condition
// message records. Once that container is gone the server may have come back
// empty, so the gate is cleared. Only the container that was already running
// and ready before the scrape (readyBefore) can earn it, so a scrape cannot
// approve a container that started after it.
func initialSyncGateChange(pod *corev1.Pod, scrape *valkey.NodeState, newShardPrimary bool, readyBefore string) (bool, bool, string, string) {
	condition := podCondition(pod, initialSyncGate)
	current := condition != nil && condition.Status == corev1.ConditionTrue
	server := serverContainerStatus(pod)
	running := server != nil && server.State.Running != nil
	if current && (!running || server.ContainerID != gateContainerID(condition.Message)) {
		return false, true, "ServerRestarted", "The server container that earned the gate is gone; it is set again once the new one shows its data"
	}
	verdict, reason, message := initialSyncVerdict(scrape, newShardPrimary)
	switch verdict {
	case gateSet:
		if current || !running || !server.Ready || server.ContainerID != readyBefore {
			return current, false, "", ""
		}
		return true, true, reason, gateMessage(message, server.ContainerID)
	case gateClear:
		return false, current || condition == nil || condition.Reason != reason, reason, message
	}
	return current, false, "", ""
}

// gateContainerMarker introduces the server container ID at the end of a true
// gate's message.
const gateContainerMarker = " (server container "

// gateMessage appends the ID of the server container that earned the gate.
func gateMessage(message, containerID string) string {
	return message + gateContainerMarker + containerID + ")"
}

// gateContainerID returns the server container ID a gate message records, or
// "" when it records none.
func gateContainerID(message string) string {
	i := strings.LastIndex(message, gateContainerMarker)
	if i < 0 || !strings.HasSuffix(message, ")") {
		return ""
	}
	return strings.TrimSuffix(message[i+len(gateContainerMarker):], ")")
}

// serverContainerStatus returns the kubelet's status of the server container,
// or nil.
func serverContainerStatus(pod *corev1.Pod) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == serverContainerName {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

// serverRunningAndReady reports whether the pod's server container is running
// and passes its readiness probe.
func serverRunningAndReady(pod *corev1.Pod) bool {
	server := serverContainerStatus(pod)
	return server != nil && server.State.Running != nil && server.Ready
}

// serverContainerReady reports whether node's pod has a running, ready server
// container. A node without a pod, or whose pod is gone, has none. The pod is
// read through the APIReader: a cache still showing a recovered server not
// ready would let the node roll past the holds that ask for it.
func (r *ValkeyClusterReconciler) serverContainerReady(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (bool, error) {
	if node.Status.PodName == "" {
		return false, nil
	}
	pod := &corev1.Pod{}
	if err := r.uncachedReader().Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: node.Status.PodName}, pod); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return serverRunningAndReady(pod), nil
}

// initialSyncGateFailedMessage describes a failed gate write. Each gate stays
// as it was until a later pass, so a pod waiting for its gate stays not Ready
// and a pod whose gate should clear stays Ready.
func initialSyncGateFailedMessage(err error) string {
	return fmt.Sprintf("Failed to update the %s readiness gate, so a pod waiting for it stays not Ready and a pod whose gate should clear stays Ready: %v", initialSyncGate, err)
}

// initialSyncGateHoldsWalk reports whether a failed gate write holds the node
// walk: the API server refused it (403), as without patch on pods/status, or
// the pod changed under it (409). Each error joined by syncInitialSyncGates
// is checked, since apierrors stops at the first API error in a chain.
func initialSyncGateHoldsWalk(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return slices.ContainsFunc(joined.Unwrap(), initialSyncGateHoldsWalk)
	}
	return apierrors.IsForbidden(err) || apierrors.IsConflict(err)
}

// reportInitialSyncGateHold sets Ready and Progressing while a failed gate
// write holds the node walk.
func reportInitialSyncGateHold(cluster *valkeyiov1alpha1.ValkeyCluster, err error) {
	setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonInitialSyncGateFailed,
		initialSyncGateFailedMessage(err), metav1.ConditionFalse)
	setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonInitialSyncGateFailed,
		"Holding the node walk until the initial sync gate can be written", metav1.ConditionTrue)
}

// setInitialSyncGate writes initialSyncGate on the pod with a strategic merge
// patch, which replaces only that condition, so the kubelet's conditions are
// left alone. The patch carries the pod's resourceVersion: a replacement pod
// under the same name gets a conflict instead of a verdict about its
// predecessor.
func (r *ValkeyClusterReconciler) setInitialSyncGate(ctx context.Context, pod *corev1.Pod, ready bool, reason, message string) error {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	patched := pod.DeepCopy()
	condition := corev1.PodCondition{
		Type:               initialSyncGate,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}
	replaced := false
	for i := range patched.Status.Conditions {
		if patched.Status.Conditions[i].Type == initialSyncGate {
			patched.Status.Conditions[i] = condition
			replaced = true
		}
	}
	if !replaced {
		patched.Status.Conditions = append(patched.Status.Conditions, condition)
	}
	return r.Status().Patch(ctx, patched, client.StrategicMergeFrom(pod, client.MergeFromWithOptimisticLock{}))
}

// podHasReadinessGate reports whether the pod spec lists the condition as a
// readiness gate.
func podHasReadinessGate(pod *corev1.Pod, condition corev1.PodConditionType) bool {
	for _, gate := range pod.Spec.ReadinessGates {
		if gate.ConditionType == condition {
			return true
		}
	}
	return false
}

// podCondition returns the pod's condition of the given type, or nil.
func podCondition(pod *corev1.Pod, condition corev1.PodConditionType) *corev1.PodCondition {
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type == condition {
			return &pod.Status.Conditions[i]
		}
	}
	return nil
}
