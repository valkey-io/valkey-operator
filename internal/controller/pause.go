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
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// pausedRequeue is how often a paused object is looked at again, so that a
// resume is picked up even if the annotation change itself is missed.
const pausedRequeue = 30 * time.Second

// reconciliationPaused reports whether obj carries the pause annotation with
// the exact value "true". Any other value, or no annotation, means running.
func reconciliationPaused(obj metav1.Object) bool {
	return annotationTrue(obj, valkeyiov1alpha1.AnnotationPauseReconciliation)
}

func (r *ValkeyClusterReconciler) listOwnedValkeyNodes(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) ([]*valkeyiov1alpha1.ValkeyNode, error) {
	nodes := &valkeyiov1alpha1.ValkeyNodeList{}
	if err := r.List(ctx, nodes, client.InNamespace(cluster.Namespace), client.MatchingLabels{LabelCluster: cluster.Name}); err != nil {
		return nil, err
	}
	return ownedValkeyNodes(cluster, nodes), nil
}

// syncNodePause sets the pause annotation on every non-deleting ValkeyNode of
// the cluster while the cluster is paused, and removes it from all of them,
// including one a human set by hand, once the cluster runs again. It is the
// one write the operator makes to a paused cluster's objects: the ValkeyNode
// controller reads its own annotation, so the nodes need not look up their
// parent.
func (r *ValkeyClusterReconciler) syncNodePause(ctx context.Context, owned []*valkeyiov1alpha1.ValkeyNode, paused bool) error {
	for _, node := range owned {
		if !node.DeletionTimestamp.IsZero() {
			continue
		}
		var err error
		if paused {
			err = r.patchNodeAnnotations(ctx, node, map[string]string{valkeyiov1alpha1.AnnotationPauseReconciliation: annotationTrueValue}, nil)
		} else {
			err = r.patchNodeAnnotations(ctx, node, nil, []string{valkeyiov1alpha1.AnnotationPauseReconciliation})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// reconcilePaused handles a paused cluster: it marks the ValkeyNodes, sets
// the ReconciliationPaused condition with an event on the transition, and
// changes nothing else.
func (r *ValkeyClusterReconciler) reconcilePaused(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) error {
	owned, err := r.listOwnedValkeyNodes(ctx, cluster)
	if err != nil {
		return err
	}
	if err := r.syncNodePause(ctx, owned, true); err != nil {
		return err
	}
	if meta.IsStatusConditionTrue(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused) {
		// Rebuild gauge values from saved status after an operator restart.
		updateClusterMetrics(cluster)
		return nil
	}
	// Re-read without cache before emitting the transition event: patching
	// ValkeyNodes above triggers Owns(ValkeyNode) reconciles that can arrive
	// before the informer cache observes the status write.
	live := &valkeyiov1alpha1.ValkeyCluster{}
	if err := r.uncachedReader().Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return client.IgnoreNotFound(err)
	}
	if live.UID != cluster.UID || !live.DeletionTimestamp.IsZero() || !reconciliationPaused(live) {
		return nil
	}
	cluster.Status.Conditions = live.Status.Conditions
	if meta.IsStatusConditionTrue(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused) {
		updateClusterMetrics(cluster)
		return nil
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionReconciliationPaused, valkeyiov1alpha1.ReasonPauseAnnotationSet,
		"The "+valkeyiov1alpha1.AnnotationPauseReconciliation+" annotation is set to \"true\"; the operator changes nothing until it is removed",
		metav1.ConditionTrue)
	if err := r.updateStatus(ctx, cluster, nil); err != nil {
		return err
	}
	logf.FromContext(ctx).Info("Paused reconciliation of ValkeyCluster", "annotation", valkeyiov1alpha1.AnnotationPauseReconciliation)
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "ReconciliationPaused", "PauseReconciliation",
		"Reconciliation paused by the %s annotation", valkeyiov1alpha1.AnnotationPauseReconciliation)
	return nil
}

// resumeIfPaused undoes a pause once the annotation is gone: it gates normal
// cluster reconciliation until every non-deleting owned ValkeyNode's status
// matches its current pod, persisting Resuming before removing any active node
// pause annotation so a mid-resume retry never bypasses the gate. When stop is
// true, Reconcile should return requeue without running normal work. Once the
// gate passes, it removes ReconciliationPaused with an optimistic-lock status
// patch, emits ReconciliationResumed once, and returns stop=false so normal
// reconciliation proceeds.
func (r *ValkeyClusterReconciler) resumeIfPaused(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (stop bool, requeue time.Duration, err error) {
	ownedNodes, err := r.listOwnedValkeyNodes(ctx, cluster)
	if err != nil {
		return false, 0, err
	}
	anyNodePaused := false
	for _, node := range ownedNodes {
		if node.DeletionTimestamp.IsZero() && reconciliationPaused(node) {
			anyNodePaused = true
			break
		}
	}
	cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
	if cond == nil && !anyNodePaused {
		// Clear any stray non-"true" pause annotation on owned nodes.
		if err := r.syncNodePause(ctx, ownedNodes, false); err != nil {
			return false, 0, err
		}
		return false, 0, nil
	}
	// Re-read the cluster without cache before inspecting or changing the
	// resume condition or emitting ReconciliationResumed: an Owns(ValkeyNode)
	// watch event triggered right after a status write, re-pause, or delete
	// can arrive before the informer cache observes it.
	live := &valkeyiov1alpha1.ValkeyCluster{}
	if err := r.uncachedReader().Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		if apierrors.IsNotFound(err) {
			return true, 0, nil
		}
		return false, 0, err
	}
	if live.UID != cluster.UID || !live.DeletionTimestamp.IsZero() {
		return true, 0, nil
	}
	cluster.Status.Conditions = live.Status.Conditions
	if reconciliationPaused(live) {
		if err := r.reconcilePaused(ctx, live); err != nil {
			return false, 0, err
		}
		return true, pausedRequeue, nil
	}
	liveCond := meta.FindStatusCondition(live.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
	if liveCond == nil && !anyNodePaused {
		if err := r.syncNodePause(ctx, ownedNodes, false); err != nil {
			return false, 0, err
		}
		return false, 0, nil
	}

	stale, err := r.nodesStaleForResume(ctx, cluster, ownedNodes)
	if err != nil {
		return false, 0, err
	}
	if stale {
		// Persist Resuming before clearing node pause annotations so a failed
		// retry cannot bypass the gate after the annotation is gone.
		if liveCond == nil || liveCond.Status != metav1.ConditionFalse || liveCond.Reason != valkeyiov1alpha1.ReasonResuming {
			setCondition(cluster, valkeyiov1alpha1.ConditionReconciliationPaused, valkeyiov1alpha1.ReasonResuming,
				"Waiting for ValkeyNode status to refresh after pause", metav1.ConditionFalse)
			if err := r.updateStatus(ctx, cluster, nil); err != nil {
				return false, 0, err
			}
		}
		if err := r.syncNodePause(ctx, ownedNodes, false); err != nil {
			return false, 0, err
		}
		return true, time.Second, nil
	}

	if err := r.syncNodePause(ctx, ownedNodes, false); err != nil {
		return false, 0, err
	}
	if liveCond == nil {
		return false, 0, nil
	}
	// Commit condition removal with live's ResourceVersion precondition so a
	// concurrent re-pause or delete conflicts instead of letting this pass
	// run normal cluster work.
	patchBase := live.DeepCopy()
	meta.RemoveStatusCondition(&live.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
	if err := r.Status().Patch(ctx, live, client.MergeFromWithOptions(patchBase, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, 0, err
	}
	cluster.Status.Conditions = live.Status.Conditions
	logf.FromContext(ctx).Info("Resumed reconciliation of ValkeyCluster")
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "ReconciliationResumed", "PauseReconciliation", "Reconciliation resumed")
	return false, 0, nil
}

// nodesStaleForResume reports whether any non-deleting owned ValkeyNode's
// status still lags behind its current pod in the live pod list: either
// status.podName or status.podIP disagrees with the pod, or the node reads
// Ready=True while its pod is not ready. Readiness is checked only in that
// direction, since a node can be not ready for reasons the pod does not show.
// A pod that is gone or Pending reads "" on both sides and does not block
// resume once the node reflects it.
func (r *ValkeyClusterReconciler) nodesStaleForResume(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, ownedNodes []*valkeyiov1alpha1.ValkeyNode) (bool, error) {
	if len(ownedNodes) == 0 {
		return false, nil
	}
	pods := &corev1.PodList{}
	if err := r.uncachedReader().List(ctx, pods, client.InNamespace(cluster.Namespace), client.MatchingLabels{LabelCluster: cluster.Name}); err != nil {
		return false, err
	}
	for _, node := range ownedNodes {
		if !node.DeletionTimestamp.IsZero() {
			continue
		}
		pod := podForValkeyNode(node, pods.Items)
		podName := ""
		podIP := ""
		podIsReady := false
		if pod != nil {
			podName = pod.Name
			podIP = pod.Status.PodIP
			// ValkeyNode computes Ready from ContainersReady on a non-terminating
			// pod rather than PodReady so a pod waiting on initialSyncGate (which
			// only the cluster controller clears) does not deadlock resume.
			podIsReady = pod.DeletionTimestamp.IsZero() && (podContainersReady(pod) || podReady(pod))
		}
		if node.Status.PodIP != podIP || node.Status.PodName != podName {
			return true, nil
		}
		if nodeReady(node) && !podIsReady {
			return true, nil
		}
	}
	return false, nil
}

// podForValkeyNode returns the pod matching valkeyNodeLabels(node) from pods,
// using the same deterministic selection order as ValkeyNodeReconciler.getPod.
func podForValkeyNode(node *valkeyiov1alpha1.ValkeyNode, pods []corev1.Pod) *corev1.Pod {
	want := valkeyNodeLabels(node)
	var matched []corev1.Pod
	for i := range pods {
		if labelsMatch(pods[i].Labels, want) {
			matched = append(matched, pods[i])
		}
	}
	return selectNodePod(matched)
}

// selectNodePod picks the active pod for a ValkeyNode deterministically when
// more than one matches its labels: non-terminating pods beat terminating ones,
// then newer CreationTimestamp, then lexicographically smaller Name.
func selectNodePod(pods []corev1.Pod) *corev1.Pod {
	if len(pods) == 0 {
		return nil
	}
	best := &pods[0]
	for i := 1; i < len(pods); i++ {
		cand := &pods[i]
		bestLive := best.DeletionTimestamp.IsZero()
		candLive := cand.DeletionTimestamp.IsZero()
		if candLive != bestLive {
			if candLive {
				best = cand
			}
			continue
		}
		if !cand.CreationTimestamp.Equal(&best.CreationTimestamp) {
			if cand.CreationTimestamp.After(best.CreationTimestamp.Time) {
				best = cand
			}
			continue
		}
		if cmp.Compare(cand.Name, best.Name) < 0 {
			best = cand
		}
	}
	return best
}

func labelsMatch(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}
