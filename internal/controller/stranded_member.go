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
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

const (
	// replaceStrandedAnnotation is the internal one-shot handoff annotation
	// ValkeyCluster sets on a ValkeyNode when a StatefulSet member stranded on
	// a lost node is safe to replace. Its value names the stranded pod UID,
	// the lost Kubernetes Node name (re-checked uncached before deletion), and,
	// for persistent members, the stranded PVC UID.
	replaceStrandedAnnotation = "valkey.io/replace-stranded-pod"

	replaceStrandedRequeue = time.Second

	// defaultNodeUnreachableToleration matches Kubernetes' default
	// DefaultTolerationSeconds admission plugin (300s).
	defaultNodeUnreachableToleration = 300 * time.Second

	// maxTolerationSeconds caps seconds-to-time.Duration conversions so
	// oversized toleration values cannot overflow int64 nanoseconds.
	maxTolerationSeconds = math.MaxInt64 / int64(time.Second)

	annSelectedNode = "volume.kubernetes.io/selected-node"
)

type nodeLossToleration struct {
	known            bool
	wait             time.Duration
	toleratesForever bool
}

type replaceStrandedToken struct {
	podUID      types.UID
	nodeName    string
	pvcUID      types.UID
	unreachable nodeLossToleration
	notReady    nodeLossToleration
}

func (t replaceStrandedToken) tolerationForStatus(readyStatus corev1.ConditionStatus) nodeLossToleration {
	if readyStatus == corev1.ConditionFalse {
		return t.notReady
	}
	return t.unreachable
}

func formatTolerationValue(tol nodeLossToleration) string {
	if tol.toleratesForever {
		return "inf"
	}
	return strconv.FormatInt(int64(tol.wait/time.Second), 10)
}

func parseTolerationValue(v string) (nodeLossToleration, bool) {
	if v == "inf" {
		return nodeLossToleration{known: true, toleratesForever: true}, true
	}
	secs, err := strconv.ParseInt(v, 10, 64)
	if err != nil || secs < 0 {
		return nodeLossToleration{}, false
	}
	secs = min(secs, maxTolerationSeconds)
	return nodeLossToleration{known: true, wait: time.Duration(secs) * time.Second}, true
}

func formatReplaceStrandedTokenForPod(ctx context.Context, pod *corev1.Pod, nodeName string, pvcUID types.UID) string {
	unreachWait, unreachInf := podNodeLossToleration(ctx, pod, corev1.ConditionUnknown)
	notReadyWait, notReadyInf := podNodeLossToleration(ctx, pod, corev1.ConditionFalse)
	return formatReplaceStrandedTokenWithTolerations(
		pod.UID,
		nodeName,
		pvcUID,
		nodeLossToleration{known: true, wait: unreachWait, toleratesForever: unreachInf},
		nodeLossToleration{known: true, wait: notReadyWait, toleratesForever: notReadyInf},
	)
}

func formatReplaceStrandedTokenWithTolerations(
	podUID types.UID,
	nodeName string,
	pvcUID types.UID,
	unreachable, notReady nodeLossToleration,
) string {
	var b strings.Builder
	b.WriteString("pod=")
	b.WriteString(string(podUID))
	b.WriteString(",node=")
	b.WriteString(nodeName)
	if pvcUID != "" {
		b.WriteString(",pvc=")
		b.WriteString(string(pvcUID))
	}
	if unreachable.known {
		b.WriteString(",unreach=")
		b.WriteString(formatTolerationValue(unreachable))
	}
	if notReady.known {
		b.WriteString(",notready=")
		b.WriteString(formatTolerationValue(notReady))
	}
	return b.String()
}

func parseReplaceStrandedToken(raw string) (replaceStrandedToken, bool) {
	var tok replaceStrandedToken
	for part := range strings.SplitSeq(raw, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok || v == "" {
			continue
		}
		switch k {
		case "pod":
			tok.podUID = types.UID(v)
		case "node":
			tok.nodeName = v
		case "pvc":
			tok.pvcUID = types.UID(v)
		case "unreach":
			tol, ok := parseTolerationValue(v)
			if !ok {
				return replaceStrandedToken{}, false
			}
			tok.unreachable = tol
		case "notready":
			tol, ok := parseTolerationValue(v)
			if !ok {
				return replaceStrandedToken{}, false
			}
			tok.notReady = tol
		}
	}
	if tok.podUID == "" || tok.nodeName == "" {
		return replaceStrandedToken{}, false
	}
	return tok, true
}

func (r *ValkeyNodeReconciler) nodeAPIReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// reconcileStrandedReplacement runs the ValkeyNode side of stranded-member
// replacement when replaceStrandedAnnotation is present.
//
// When ReplaceStrandedMembers is false, any pending token is withdrawn without
// deleting the PVC or pod (restoring StatefulSet replicas to 1 first if needed)
// so turning off the flag stops in-flight replacements immediately.
func (r *ValkeyNodeReconciler) reconcileStrandedReplacement(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (bool, ctrl.Result, error) {
	raw, ok := node.Annotations[replaceStrandedAnnotation]
	if !ok {
		return false, ctrl.Result{}, nil
	}
	tok, valid := parseReplaceStrandedToken(raw)
	if !r.ReplaceStrandedMembers || !valid || effectiveWorkloadType(node.Spec.WorkloadType) != valkeyiov1alpha1.WorkloadTypeStatefulSet {
		// If the flag was disabled after a persistent replacement's PVC delete
		// was already accepted by the API server, keep STS at 0 without issuing
		// any further deletes until the terminating PVC is gone so STS does not
		// recreate a pod against a deleting claim.
		if valid && tok.pvcUID != "" && effectiveWorkloadType(node.Spec.WorkloadType) == valkeyiov1alpha1.WorkloadTypeStatefulSet {
			pvc, err := r.getStrandedPVC(ctx, node)
			if err != nil {
				return true, ctrl.Result{}, err
			}
			if pvc != nil && pvc.UID == tok.pvcUID && !pvc.DeletionTimestamp.IsZero() {
				return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
			}
		}
		if err := r.setStatefulSetReplicas(ctx, node, 1); err != nil {
			return true, ctrl.Result{}, err
		}
		if err := r.clearReplaceStrandedAnnotation(ctx, node); err != nil {
			return true, ctrl.Result{}, err
		}
		return false, ctrl.Result{}, nil
	}
	if tok.pvcUID == "" {
		return r.reconcileStrandedEphemeral(ctx, node, tok)
	}
	return r.reconcileStrandedPersistent(ctx, node, tok)
}

// reconcileStrandedPersistent scales the 1-replica StatefulSet to 0 and waits
// until the StatefulSet controller observes that generation, then re-checks
// the Kubernetes Node uncached and Valkey state before force-deleting the pod
// and again before deleting the PVC, both with UID + ResourceVersion
// preconditions, preventing a pvc-protection race or deleting data after a pod
// schedules or a node recovers. If a re-check fails once the PVC is already
// deleting, it holds replicas at 0 and waits for the pod instead of forcing it,
// recording a MemberOnLostNode Warning event on the ValkeyNode while it waits.
// Once the stranded PVC is gone it recreates a fresh PVC, restores replicas to
// 1 without bypassing WorkloadRevision roll gating, and clears the annotation.
func (r *ValkeyNodeReconciler) reconcileStrandedPersistent(
	ctx context.Context,
	node *valkeyiov1alpha1.ValkeyNode,
	tok replaceStrandedToken,
) (bool, ctrl.Result, error) {
	pvc, err := r.getStrandedPVC(ctx, node)
	if err != nil {
		return true, ctrl.Result{}, err
	}
	pod, err := r.getStatefulSetPod(ctx, node)
	if err != nil {
		return true, ctrl.Result{}, err
	}

	if pvc == nil || pvc.UID != tok.pvcUID {
		return r.finishStrandedPersistentReplacement(ctx, node, pod, tok)
	}

	// Strict one-shot recovery guard: if the original pod recovered under a
	// different UID, OR a previously Pending pod was scheduled onto a node
	// (same UID, no DeletionTimestamp, non-empty Spec.NodeName) before the PVC
	// began deleting, restore STS to 1 and clear the annotation with zero deletes.
	if pvc.DeletionTimestamp.IsZero() && pod != nil &&
		(pod.UID != tok.podUID || (pod.DeletionTimestamp.IsZero() && pod.Spec.NodeName != "")) {
		logf.FromContext(ctx).Info("stranded pod recovered before replacement; restoring StatefulSet and clearing replace annotation",
			"pod", pod.Name, "expectedUID", tok.podUID, "actualUID", pod.UID, "nodeName", pod.Spec.NodeName)
		return r.abortStrandedReplacement(ctx, node)
	}

	// Wait until the StatefulSet is scaled to 0 AND its controller has observed
	// the scale-down generation so it cannot recreate a pod against the deleting PVC.
	waitingForScaleDown, err := r.ensureStatefulSetObservedZero(ctx, node)
	if err != nil {
		return true, ctrl.Result{}, err
	}
	if waitingForScaleDown {
		return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
	}

	// Immediately before deleting, re-read the Node uncached AND re-scrape
	// Valkey cluster state so a host that came back Ready or a Valkey process
	// still alive on the cluster bus (e.g. kubelet down while containers keep
	// running) stops the replacement without touching the PVC or pod. A pod
	// that still carries the token UID gets the same checks while its PVC is
	// already deleting.
	tokenPod := pod != nil && pod.UID == tok.podUID
	if pvc.DeletionTimestamp.IsZero() || tokenPod {
		stranded, err := r.confirmStillStranded(ctx, node, tok, pod)
		if err != nil {
			return true, ctrl.Result{}, err
		}
		if !stranded && !pvc.DeletionTimestamp.IsZero() {
			// A deleting claim cannot be kept, so hold the StatefulSet at 0 and
			// wait for the pod to go without forcing it.
			logf.FromContext(ctx).Info("stranded member no longer confirmed while its PVC is deleting; holding StatefulSet at 0 without force-deleting the pod",
				"pod", pod.Name, "pvc", pvc.Name)
			r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "MemberOnLostNode", "HoldStrandedReplacement",
				"Holding the StatefulSet at 0 until pod %s is gone: PVC %s is already deleting, and Node %s or Valkey no longer confirms the member is stranded, so the pod is not force-deleted",
				pod.Name, pvc.Name, tok.nodeName)
			return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
		}
		if !stranded {
			logf.FromContext(ctx).Info("stranded member no longer confirmed before deletion; restoring StatefulSet and clearing replace annotation",
				"node", tok.nodeName, "pvc", pvc.Name)
			return r.abortStrandedReplacement(ctx, node)
		}
	}

	aborted, err := r.deleteStrandedPVCAndPod(ctx, node, pvc, pod, tok)
	if err != nil {
		if apierrors.IsConflict(err) {
			logf.FromContext(ctx).Info("stranded pod or PVC changed concurrently; re-reading before replacement",
				"pod", statefulSetPodName(node), "pvc", pvc.Name)
			return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
		}
		return true, ctrl.Result{}, err
	}
	if aborted {
		logf.FromContext(ctx).Info("stranded member no longer confirmed after pod delete and before PVC deletion; restoring StatefulSet and clearing replace annotation",
			"node", tok.nodeName, "pvc", pvc.Name)
		return r.abortStrandedReplacement(ctx, node)
	}
	return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
}

func (r *ValkeyNodeReconciler) abortStrandedReplacement(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (bool, ctrl.Result, error) {
	if err := r.setStatefulSetReplicas(ctx, node, 1); err != nil {
		return true, ctrl.Result{}, err
	}
	if err := r.clearReplaceStrandedAnnotation(ctx, node); err != nil {
		return true, ctrl.Result{}, err
	}
	return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
}

// confirmNodeStillLostUncached performs an uncached Get on tok.nodeName right
// before destructive deletion. Returns false (abort) when the node is Ready,
// lacks a Ready condition, has not passed toleration, or RBAC forbids reading it.
func (r *ValkeyNodeReconciler) confirmNodeStillLostUncached(ctx context.Context, vn *valkeyiov1alpha1.ValkeyNode, tok replaceStrandedToken, pod *corev1.Pod) (bool, error) {
	k8sNode := &corev1.Node{}
	if err := r.nodeAPIReader().Get(ctx, client.ObjectKey{Name: tok.nodeName}, k8sNode); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if apierrors.IsForbidden(err) {
			if r.Recorder != nil && vn != nil {
				r.Recorder.Eventf(vn, nil, corev1.EventTypeWarning, valkeyiov1alpha1.ReasonNodeLookupForbidden, "ConfirmStrandedNode",
					"cannot inspect Node %s before replacement (RBAC forbidden); aborting replacement", tok.nodeName)
			}
			return false, nil
		}
		return false, fmt.Errorf("re-check Node %s before replacement: %w", tok.nodeName, err)
	}
	return isKubernetesNodeLost(ctx, k8sNode, pod, &tok, nowFn()), nil
}

// confirmStillStranded runs the checks every replacement delete needs right
// before it: the Node is still lost, and Valkey still confirms the member
// failed and owns no slots. The Node is read again after the scrape, which can
// wait out a dial timeout on the stranded member's own address, so the delete
// acts on a current Node.
func (r *ValkeyNodeReconciler) confirmStillStranded(
	ctx context.Context,
	node *valkeyiov1alpha1.ValkeyNode,
	tok replaceStrandedToken,
	pod *corev1.Pod,
) (bool, error) {
	log := logf.FromContext(ctx)
	stillLost, err := r.confirmNodeStillLostUncached(ctx, node, tok, pod)
	if err != nil || !stillLost {
		if err == nil {
			log.Info("stranded member's node is no longer lost", "node", tok.nodeName)
		}
		return false, err
	}
	stillDead, err := r.confirmValkeyMemberStillDead(ctx, node, pod)
	if err != nil || !stillDead {
		if err == nil {
			log.Info("valkey no longer confirms the stranded member failed with no slots", "node", tok.nodeName)
		}
		return false, err
	}
	stillLost, err = r.confirmNodeStillLostUncached(ctx, node, tok, pod)
	if err == nil && !stillLost {
		log.Info("stranded member's node recovered during the valkey scrape", "node", tok.nodeName)
	}
	return stillLost, err
}

// confirmValkeyMemberStillDead scrapes the cluster's Valkey nodes right before
// destructive replacement and verifies the shard still has a reachable
// slot-owning primary, this member owns no slots, it did not answer the scrape,
// and surviving peers flag it "fail". Fails closed when Valkey state cannot be
// verified.
func (r *ValkeyNodeReconciler) confirmValkeyMemberStillDead(
	ctx context.Context,
	node *valkeyiov1alpha1.ValkeyNode,
	pod *corev1.Pod,
) (bool, error) {
	clusterName := node.Labels[LabelCluster]
	if clusterName == "" {
		return false, nil
	}
	shardIndex, err := strconv.Atoi(node.Labels[LabelShardIndex])
	if err != nil {
		return false, nil
	}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: clusterName}, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get owning ValkeyCluster %s before replacement: %w", clusterName, err)
	}
	var siblings valkeyiov1alpha1.ValkeyNodeList
	if err := r.List(ctx, &siblings, client.InNamespace(node.Namespace), client.MatchingLabels{LabelCluster: clusterName}); err != nil {
		return false, fmt.Errorf("list ValkeyNodes for cluster %s before replacement: %w", clusterName, err)
	}
	addresses := nodeAddresses(&siblings)
	if pod != nil && pod.Status.PodIP != "" && !slices.Contains(addresses, pod.Status.PodIP) {
		addresses = append(addresses, pod.Status.PodIP)
	}
	state, err := r.scrapeStrandedClusterState(ctx, cluster, addresses)
	if err != nil {
		return false, err
	}
	in := strandedEvalInput{
		cluster:    cluster,
		nodes:      &siblings,
		state:      state,
		vn:         node,
		pod:        pod,
		shardIndex: shardIndex,
	}
	_, _, _, ok := checkStrandedValkeySafety(in, "")
	return ok, nil
}

func (r *ValkeyNodeReconciler) scrapeStrandedClusterState(
	ctx context.Context,
	cluster *valkeyiov1alpha1.ValkeyCluster,
	addresses []string,
) (*valkey.ClusterState, error) {
	if r.strandedClusterStateFunc != nil {
		return r.strandedClusterStateFunc(ctx, cluster, addresses)
	}
	if r.ValkeyClients == nil {
		return nil, fmt.Errorf("valkey client provider unavailable for stranded replacement verification")
	}
	dial, err := r.ValkeyClients.ForCluster(ctx, cluster)
	if err != nil {
		return nil, fmt.Errorf("build valkey dialer for cluster %s: %w", cluster.Name, err)
	}
	return valkey.GetClusterState(ctx, addresses, DefaultPort, dial), nil
}

func (r *ValkeyNodeReconciler) finishStrandedPersistentReplacement(
	ctx context.Context,
	node *valkeyiov1alpha1.ValkeyNode,
	pod *corev1.Pod,
	tok replaceStrandedToken,
) (bool, ctrl.Result, error) {
	if pod != nil && tok.podUID != "" && pod.UID == tok.podUID {
		stranded, err := r.confirmStillStranded(ctx, node, tok, pod)
		if err != nil {
			return true, ctrl.Result{}, err
		}
		if !stranded {
			logf.FromContext(ctx).Info("stranded member no longer confirmed before finishing pod cleanup; restoring StatefulSet and clearing replace annotation",
				"node", tok.nodeName, "pod", pod.Name)
			return r.abortStrandedReplacement(ctx, node)
		}
		if err := r.forceDeletePod(ctx, pod, tok.podUID); err != nil {
			if apierrors.IsConflict(err) {
				logf.FromContext(ctx).Info("stranded pod changed concurrently while finishing replacement; re-reading",
					"pod", pod.Name)
				return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
			}
			return true, ctrl.Result{}, err
		}
		return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
	}
	if err := r.ensurePersistentVolumeClaim(ctx, node); err != nil {
		return true, ctrl.Result{}, err
	}
	if err := r.setStatefulSetReplicas(ctx, node, 1); err != nil {
		return true, ctrl.Result{}, err
	}
	if err := r.clearReplaceStrandedAnnotation(ctx, node); err != nil {
		return true, ctrl.Result{}, err
	}
	return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
}

// deleteStrandedPVCAndPod force-deletes the stranded pod first with UID and
// ResourceVersion preconditions, re-checks the Node and Valkey, and then
// deletes the stranded PVC with UID and ResourceVersion preconditions. Deleting
// the pod first ensures that if a Pending pod gets scheduled concurrently
// (bumping its ResourceVersion without changing its UID), the 409 Conflict
// aborts before touching the PVC. Returns aborted=true if either re-check fails
// between the pod delete and the PVC delete.
func (r *ValkeyNodeReconciler) deleteStrandedPVCAndPod(
	ctx context.Context,
	node *valkeyiov1alpha1.ValkeyNode,
	pvc *corev1.PersistentVolumeClaim,
	pod *corev1.Pod,
	tok replaceStrandedToken,
) (bool, error) {
	deletedPod := false
	if pod != nil && tok.podUID != "" && pod.UID == tok.podUID {
		if err := r.forceDeletePod(ctx, pod, tok.podUID); err != nil {
			return false, err
		}
		deletedPod = true
	}
	if pvc.DeletionTimestamp.IsZero() {
		if deletedPod {
			stranded, err := r.confirmStillStranded(ctx, node, tok, pod)
			if err != nil {
				return false, err
			}
			if !stranded {
				return true, nil
			}
		}
		if pvc.ResourceVersion == "" {
			return false, fmt.Errorf("delete stranded PVC %s: missing resourceVersion", pvc.Name)
		}
		uid := tok.pvcUID
		rv := pvc.ResourceVersion
		if err := r.Delete(ctx, pvc, client.Preconditions{
			UID:             &uid,
			ResourceVersion: &rv,
		}); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("delete stranded PVC %s: %w", pvc.Name, err)
		}
	}
	return false, nil
}

func (r *ValkeyNodeReconciler) reconcileStrandedEphemeral(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, tok replaceStrandedToken) (bool, ctrl.Result, error) {
	pod, err := r.getStatefulSetPod(ctx, node)
	if err != nil {
		return true, ctrl.Result{}, err
	}
	if pod != nil && pod.UID == tok.podUID {
		stranded, err := r.confirmStillStranded(ctx, node, tok, pod)
		if err != nil {
			return true, ctrl.Result{}, err
		}
		if !stranded {
			if err := r.clearReplaceStrandedAnnotation(ctx, node); err != nil {
				return true, ctrl.Result{}, err
			}
			return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
		}
		if err := r.forceDeletePod(ctx, pod, tok.podUID); err != nil {
			if apierrors.IsConflict(err) {
				logf.FromContext(ctx).Info("stranded ephemeral pod changed concurrently; re-reading before replacement",
					"pod", pod.Name)
				return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
			}
			return true, ctrl.Result{}, err
		}
		// Keep the annotation until the deleted pod is gone from the informer
		// cache so ValkeyCluster cannot double-trigger on a stale Pod list.
		return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
	}
	// Wait for the informer cache to observe the pod deletion before clearing
	// the annotation so ValkeyCluster does not re-trigger on a stale cached Pod.
	cachedPod, err := r.getCachedStatefulSetPod(ctx, node)
	if err != nil {
		return true, ctrl.Result{}, err
	}
	if cachedPod != nil && cachedPod.UID == tok.podUID {
		return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
	}
	if err := r.clearReplaceStrandedAnnotation(ctx, node); err != nil {
		return true, ctrl.Result{}, err
	}
	return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
}

// getStrandedPVC reads the ValkeyNode's managed PVC directly from the apiserver
// so replacement checks and ResourceVersion preconditions act on current state.
func (r *ValkeyNodeReconciler) getStrandedPVC(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (*corev1.PersistentVolumeClaim, error) {
	if node.Spec.Persistence == nil {
		return nil, nil
	}
	pvc := &corev1.PersistentVolumeClaim{}
	key := client.ObjectKey{Namespace: node.Namespace, Name: valkeyNodePVCName(node)}
	if err := r.nodeAPIReader().Get(ctx, key, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return pvc, nil
}

// getStatefulSetPod reads the ordinal-0 pod controlled by this ValkeyNode's
// StatefulSet directly from the apiserver (uncached), or returns nil when absent.
func (r *ValkeyNodeReconciler) getStatefulSetPod(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (*corev1.Pod, error) {
	return r.getStatefulSetPodFrom(ctx, r.nodeAPIReader(), node)
}

func (r *ValkeyNodeReconciler) getCachedStatefulSetPod(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (*corev1.Pod, error) {
	return r.getStatefulSetPodFrom(ctx, r.Client, node)
}

func (r *ValkeyNodeReconciler) getStatefulSetPodFrom(ctx context.Context, reader client.Reader, node *valkeyiov1alpha1.ValkeyNode) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	key := client.ObjectKey{Namespace: node.Namespace, Name: statefulSetPodName(node)}
	if err := reader.Get(ctx, key, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !podOwnedByStatefulSetNamed(pod, valkeyNodeResourceName(node)) {
		return nil, nil
	}
	return pod, nil
}

func (r *ValkeyNodeReconciler) forceDeletePod(ctx context.Context, pod *corev1.Pod, uid types.UID) error {
	if pod.ResourceVersion == "" {
		return fmt.Errorf("force-delete stranded pod %s: missing resourceVersion", pod.Name)
	}
	grace := int64(0)
	rv := pod.ResourceVersion
	err := r.Delete(ctx, pod, &client.DeleteOptions{
		GracePeriodSeconds: &grace,
		Preconditions: &metav1.Preconditions{
			UID:             &uid,
			ResourceVersion: &rv,
		},
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("force-delete stranded pod %s: %w", pod.Name, err)
	}
	return nil
}

// ensureStatefulSetObservedZero ensures the node's StatefulSet has Replicas==0
// and its controller has observed that generation (ObservedGeneration >= Generation).
// Returns true while the caller must requeue and wait. It reads the StatefulSet
// uncached: a cache that has not seen a just-created StatefulSet would report
// it absent and let the PVC delete run while that StatefulSet starts a pod.
func (r *ValkeyNodeReconciler) ensureStatefulSetObservedZero(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (bool, error) {
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Name: valkeyNodeResourceName(node), Namespace: node.Namespace}
	if err := r.nodeAPIReader().Get(ctx, key, sts); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 0 {
		return true, r.setStatefulSetReplicas(ctx, node, 0)
	}
	return sts.Status.ObservedGeneration < sts.Generation, nil
}

// setStatefulSetReplicas patches the node's StatefulSet to the requested
// replica count without modifying its pod template. It reads the StatefulSet
// uncached: a cache that has not seen the scale to 0 would report the old
// count, skip the restore, and leave the member stopped once the annotation is
// cleared.
func (r *ValkeyNodeReconciler) setStatefulSetReplicas(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, replicas int32) error {
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Name: valkeyNodeResourceName(node), Namespace: node.Namespace}
	if err := r.nodeAPIReader().Get(ctx, key, sts); err != nil {
		return client.IgnoreNotFound(err)
	}
	if sts.Spec.Replicas != nil && *sts.Spec.Replicas == replicas {
		return nil
	}
	patch := client.MergeFrom(sts.DeepCopy())
	sts.Spec.Replicas = &replicas
	return client.IgnoreNotFound(r.Patch(ctx, sts, patch))
}

func (r *ValkeyNodeReconciler) clearReplaceStrandedAnnotation(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) error {
	if _, ok := node.Annotations[replaceStrandedAnnotation]; !ok {
		return nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	delete(node.Annotations, replaceStrandedAnnotation)
	return client.IgnoreNotFound(r.Patch(ctx, node, patch))
}

type strandedBlock struct {
	reason  string
	message string
}

type strandedEvalInput struct {
	reader     client.Reader
	cluster    *valkeyiov1alpha1.ValkeyCluster
	vn         *valkeyiov1alpha1.ValkeyNode
	pod        *corev1.Pod
	nodes      *valkeyiov1alpha1.ValkeyNodeList
	state      *valkey.ClusterState
	shardIndex int
	now        time.Time
}

type strandedVolumeInfo struct {
	pvcUID  types.UID
	pvcName string
	pvName  string
	node    string
}

type strandedDecision struct {
	eligible  bool
	nodeName  string
	vol       strandedVolumeInfo
	primaryID string
	primaryIP string
	blocked   *strandedBlock
}

// reconcileStrandedMembers detects StatefulSet members stranded on NotReady or
// deleted Kubernetes nodes and hands safe replacements off to ValkeyNode via
// replaceStrandedAnnotation.
//
// When ReplaceStrandedMembers is false it clears any stale MemberOnLostNode
// condition and makes zero Node or PersistentVolume API calls.
func (r *ValkeyClusterReconciler) reconcileStrandedMembers(
	ctx context.Context,
	cluster *valkeyiov1alpha1.ValkeyCluster,
	nodes *valkeyiov1alpha1.ValkeyNodeList,
	state *valkey.ClusterState,
) (bool, error) {
	if !r.ReplaceStrandedMembers || effectiveWorkloadType(cluster.Spec.WorkloadType) != valkeyiov1alpha1.WorkloadTypeStatefulSet {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
		return false, nil
	}

	pods := &corev1.PodList{}
	if err := r.List(ctx, pods,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels(map[string]string{LabelCluster: cluster.Name})); err != nil {
		return false, fmt.Errorf("list Valkey pods: %w", err)
	}

	now := nowFn()
	hasCandidatePod := false
	for i := range pods.Items {
		p := &pods.Items[i]
		isTerminating := !p.DeletionTimestamp.IsZero() && p.Spec.NodeName != "" && !now.Before(p.DeletionTimestamp.Time)
		isPending := p.DeletionTimestamp.IsZero() && p.Status.Phase == corev1.PodPending && podSchedulingIssueForPod(p) != nil
		if isTerminating || isPending {
			hasCandidatePod = true
			break
		}
	}
	if !hasCandidatePod {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
		return false, nil
	}

	// Read ValkeyNodes uncached only when a stranded candidate exists so
	// shardsWithActiveReplacement sees any just-written replacement token and
	// never admits a second concurrent replacement in the same shard.
	reader := r.uncachedReader()
	freshNodes := &valkeyiov1alpha1.ValkeyNodeList{}
	if err := reader.List(ctx, freshNodes,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels(map[string]string{LabelCluster: cluster.Name})); err != nil {
		return false, fmt.Errorf("list ValkeyNodes uncached: %w", err)
	}
	owned := ownedValkeyNodes(cluster, freshNodes)
	shardsReplacing := shardsWithActiveReplacement(owned)

	var blocked []strandedBlock
	triggered := 0

	for shardIndex := range int(cluster.Spec.Shards) {
		for nodeIndex := range 1 + int(cluster.GetReplicasPerShard()) {
			vn := findOwnedValkeyNode(owned, shardIndex, nodeIndex)
			if vn == nil || effectiveWorkloadType(vn.Spec.WorkloadType) != valkeyiov1alpha1.WorkloadTypeStatefulSet {
				continue
			}
			if _, replacing := vn.Annotations[replaceStrandedAnnotation]; replacing {
				continue
			}
			pod := podForValkeyNode(pods.Items, vn)
			if pod == nil {
				continue
			}

			dec, err := r.evaluateStrandedMember(ctx, strandedEvalInput{
				reader:     reader,
				cluster:    cluster,
				vn:         vn,
				pod:        pod,
				nodes:      nodes,
				state:      state,
				shardIndex: shardIndex,
				now:        now,
			})
			if err != nil {
				return false, err
			}
			if dec.blocked != nil {
				blocked = append(blocked, *dec.blocked)
				continue
			}
			if !dec.eligible || shardsReplacing[shardIndex] {
				continue
			}

			token := formatReplaceStrandedTokenForPod(ctx, pod, dec.nodeName, dec.vol.pvcUID)
			if err := r.patchNodeAnnotations(ctx, vn, map[string]string{replaceStrandedAnnotation: token}, nil); err != nil {
				return false, fmt.Errorf("mark ValkeyNode %s for stranded replacement: %w", vn.Name, err)
			}
			shardsReplacing[shardIndex] = true
			triggered++
			if dec.vol.pvcName != "" {
				r.Recorder.Eventf(cluster, vn, corev1.EventTypeWarning, "MemberReplacedOnLostNode", "ReplaceStrandedMember",
					"Replacing stranded member %s (pod %s, pvc %s, pv %s) on lost node %s; shard %d primary is %s (%s)",
					vn.Name, pod.Name, dec.vol.pvcName, dec.vol.pvName, dec.nodeName, shardIndex, dec.primaryID, dec.primaryIP)
			} else {
				r.Recorder.Eventf(cluster, vn, corev1.EventTypeWarning, "MemberReplacedOnLostNode", "ReplaceStrandedMember",
					"Replacing stranded member %s (pod %s) on lost node %s; shard %d primary is %s (%s)",
					vn.Name, pod.Name, dec.nodeName, shardIndex, dec.primaryID, dec.primaryIP)
			}
		}
	}

	r.reportBlockedStrandedMembers(cluster, blocked)
	return triggered > 0, nil
}

func shardsWithActiveReplacement(owned []*valkeyiov1alpha1.ValkeyNode) map[int]bool {
	shards := make(map[int]bool)
	for _, vn := range owned {
		if _, replacing := vn.Annotations[replaceStrandedAnnotation]; replacing {
			if si, err := strconv.Atoi(vn.Labels[LabelShardIndex]); err == nil {
				shards[si] = true
			}
		}
	}
	return shards
}

func (r *ValkeyClusterReconciler) evaluateStrandedMember(ctx context.Context, in strandedEvalInput) (strandedDecision, error) {
	isTerminating := !in.pod.DeletionTimestamp.IsZero() && in.pod.Spec.NodeName != "" && !in.now.Before(in.pod.DeletionTimestamp.Time)
	isPending := in.pod.DeletionTimestamp.IsZero() && in.pod.Status.Phase == corev1.PodPending && in.vn.Spec.Persistence != nil && podSchedulingIssueForPod(in.pod) != nil
	if !isTerminating && !isPending {
		return strandedDecision{}, nil
	}

	if isTerminating {
		return r.evaluateTerminatingMember(ctx, in)
	}
	return r.evaluatePendingMember(ctx, in)
}

// evaluateTerminatingMember checks whether the pod's scheduled node is actually
// lost BEFORE inspecting the PV, so healthy (Ready=True) nodes never emit a
// spurious MemberOnLostNode condition or trigger unnecessary PV API calls.
func (r *ValkeyClusterReconciler) evaluateTerminatingMember(ctx context.Context, in strandedEvalInput) (strandedDecision, error) {
	nodeName := in.pod.Spec.NodeName
	lost, block, err := checkKubernetesNodeLost(ctx, in, nodeName)
	if err != nil || block != nil || !lost {
		return strandedDecision{blocked: block}, err
	}

	vol, block, err := r.inspectStrandedVolume(ctx, in.reader, in.vn, nodeName)
	if err != nil || block != nil {
		return strandedDecision{blocked: block}, err
	}
	if in.vn.Spec.Persistence != nil && vol.pvcUID == "" {
		// Persistent member has no bound PVC (e.g. Lost/Unbound/NotFound):
		// do not fall back to ephemeral force-delete without proving locality.
		return strandedDecision{}, nil
	}

	primaryID, primaryIP, block, ok := checkStrandedValkeySafety(in, nodeName)
	if block != nil || !ok {
		return strandedDecision{blocked: block}, nil
	}
	return strandedDecision{
		eligible:  true,
		nodeName:  nodeName,
		vol:       vol,
		primaryID: primaryID,
		primaryIP: primaryIP,
	}, nil
}

// evaluatePendingMember resolves the node from the bound local PV, then checks
// whether that node is deleted, tainted out-of-service, or NotReady past the
// pod's toleration before checking Valkey slot safety.
func (r *ValkeyClusterReconciler) evaluatePendingMember(ctx context.Context, in strandedEvalInput) (strandedDecision, error) {
	vol, block, err := r.inspectStrandedVolume(ctx, in.reader, in.vn, "")
	if err != nil {
		return strandedDecision{}, err
	}
	if block != nil && block.reason == valkeyiov1alpha1.ReasonVolumeNotNodeLocal {
		// On a Pending pod we only report VolumeNotNodeLocal once the PVC's
		// selected node is confirmed lost; an Unschedulable zonal-PV pod on a
		// healthy cluster, or one with no verified node, is a normal
		// scheduling issue, not MemberOnLostNode.
		if vol.node == "" {
			return strandedDecision{}, nil
		}
		lost, lookupBlock, err := checkKubernetesNodeLost(ctx, in, vol.node)
		if err != nil || lookupBlock != nil || !lost {
			return strandedDecision{blocked: lookupBlock}, err
		}
		return strandedDecision{blocked: block}, nil
	}
	if block != nil {
		return strandedDecision{blocked: block}, nil
	}
	if vol.pvcUID == "" || vol.node == "" {
		return strandedDecision{}, nil
	}

	lost, block, err := checkKubernetesNodeLost(ctx, in, vol.node)
	if err != nil || block != nil || !lost {
		return strandedDecision{blocked: block}, err
	}

	primaryID, primaryIP, block, ok := checkStrandedValkeySafety(in, vol.node)
	if block != nil || !ok {
		return strandedDecision{blocked: block}, nil
	}
	return strandedDecision{
		eligible:  true,
		nodeName:  vol.node,
		vol:       vol,
		primaryID: primaryID,
		primaryIP: primaryIP,
	}, nil
}

func (r *ValkeyClusterReconciler) inspectStrandedVolume(
	ctx context.Context,
	reader client.Reader,
	vn *valkeyiov1alpha1.ValkeyNode,
	expectedNode string,
) (strandedVolumeInfo, *strandedBlock, error) {
	if vn.Spec.Persistence == nil {
		return strandedVolumeInfo{node: expectedNode}, nil, nil
	}

	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: vn.Namespace, Name: valkeyNodePVCName(vn)}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return strandedVolumeInfo{}, nil, nil
		}
		return strandedVolumeInfo{}, nil, fmt.Errorf("get PVC for ValkeyNode %s: %w", vn.Name, err)
	}
	if pvc.Status.Phase != corev1.ClaimBound || pvc.Spec.VolumeName == "" {
		return strandedVolumeInfo{}, nil, nil
	}

	verifiedNode := expectedNode
	if verifiedNode == "" {
		verifiedNode = pvc.Annotations[annSelectedNode]
	}
	if verifiedNode == "" {
		// Without pod.Spec.NodeName or volume.kubernetes.io/selected-node we
		// cannot prove a PV affinity value (such as kubernetes.io/hostname,
		// which may differ from Node.Name) is a real Kubernetes Node name, so
		// we must not risk treating a 404 lookup as a deleted node.
		return strandedVolumeInfo{}, &strandedBlock{
			reason:  valkeyiov1alpha1.ReasonVolumeNotNodeLocal,
			message: fmt.Sprintf("%s: PersistentVolume %s has no verified node name", vn.Name, pvc.Spec.VolumeName),
		}, nil
	}

	pv := &corev1.PersistentVolume{}
	if err := reader.Get(ctx, client.ObjectKey{Name: pvc.Spec.VolumeName}, pv); err != nil {
		if apierrors.IsForbidden(err) {
			return strandedVolumeInfo{}, &strandedBlock{
				reason:  valkeyiov1alpha1.ReasonNodeLookupForbidden,
				message: fmt.Sprintf("%s on node %s: cannot inspect PersistentVolume %s (RBAC forbidden)", vn.Name, verifiedNode, pvc.Spec.VolumeName),
			}, nil
		}
		if apierrors.IsNotFound(err) {
			return strandedVolumeInfo{}, nil, nil
		}
		return strandedVolumeInfo{}, nil, fmt.Errorf("get PersistentVolume %s: %w", pvc.Spec.VolumeName, err)
	}

	if !pvPinnedToNode(pv, verifiedNode) {
		return strandedVolumeInfo{node: verifiedNode}, &strandedBlock{
			reason:  valkeyiov1alpha1.ReasonVolumeNotNodeLocal,
			message: fmt.Sprintf("%s on node %s: PersistentVolume %s is not pinned to a single node", vn.Name, verifiedNode, pv.Name),
		}, nil
	}
	return strandedVolumeInfo{
		pvcUID:  pvc.UID,
		pvcName: pvc.Name,
		pvName:  pv.Name,
		node:    verifiedNode,
	}, nil, nil
}

func checkKubernetesNodeLost(ctx context.Context, in strandedEvalInput, nodeName string) (bool, *strandedBlock, error) {
	k8sNode := &corev1.Node{}
	if err := in.reader.Get(ctx, client.ObjectKey{Name: nodeName}, k8sNode); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil, nil
		}
		if apierrors.IsForbidden(err) {
			return false, &strandedBlock{
				reason:  valkeyiov1alpha1.ReasonNodeLookupForbidden,
				message: fmt.Sprintf("%s on node %s: cannot inspect Node (RBAC forbidden)", in.vn.Name, nodeName),
			}, nil
		}
		return false, nil, fmt.Errorf("get Node %s: %w", nodeName, err)
	}
	return isKubernetesNodeLost(ctx, k8sNode, in.pod, nil, in.now), nil, nil
}

// isKubernetesNodeLost reports whether an existing Kubernetes Node is
// confirmed lost: either carrying the node.kubernetes.io/out-of-service
// NoExecute taint (immediate) or Ready != True for at least the pod's matching
// NoExecute toleration duration. When pod is nil (for example a Pending pod
// already removed during STS=0 scale-down, or a PVC conflict retry after the
// pod was deleted), it evaluates the original pod's toleration preserved in
// tok and fails closed if absent.
func isKubernetesNodeLost(ctx context.Context, k8sNode *corev1.Node, pod *corev1.Pod, tok *replaceStrandedToken, now time.Time) bool {
	if nodeHasOutOfServiceTaint(k8sNode) {
		return true
	}
	readyCond := nodeReadyCondition(k8sNode)
	if readyCond == nil || readyCond.Status == corev1.ConditionTrue || readyCond.LastTransitionTime.IsZero() {
		return false
	}
	var wait time.Duration
	var toleratesForever bool
	if pod != nil {
		wait, toleratesForever = podNodeLossToleration(ctx, pod, readyCond.Status)
	} else {
		if tok == nil {
			return false
		}
		tol := tok.tolerationForStatus(readyCond.Status)
		if !tol.known {
			return false
		}
		wait, toleratesForever = tol.wait, tol.toleratesForever
	}
	if toleratesForever || now.Before(readyCond.LastTransitionTime.Add(wait)) {
		return false
	}
	return true
}

func nodeHasOutOfServiceTaint(node *corev1.Node) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == corev1.TaintNodeOutOfService && taint.Effect == corev1.TaintEffectNoExecute {
			return true
		}
	}
	return false
}

// checkStrandedValkeySafety verifies that the stranded member's shard has a
// reachable slot-owning primary, the member owns 0 slots, and Valkey's own
// cluster scrape confirms the member is unreachable and flagged "fail" by
// surviving peers (so a kubelet-down Node whose Valkey container is still running
// on the cluster bus is never deleted).
//
// When the member still owns slots or cluster state is unavailable it returns
// a non-nil strandedBlock (surfaced via MemberOnLostNode). When the member is
// still reachable or not yet flagged "fail" by surviving peers it returns
// ok=false with nil block so the controller quietly waits without a false
// MemberOwnsSlots warning.
func checkStrandedValkeySafety(in strandedEvalInput, nodeName string) (string, string, *strandedBlock, bool) {
	if in.state == nil {
		return "", "", &strandedBlock{
			reason:  valkeyiov1alpha1.ReasonMemberOwnsSlots,
			message: fmt.Sprintf("%s on node %s: cluster state unavailable", in.vn.Name, nodeName),
		}, false
	}
	primaryID, primaryIP := findShardPrimary(in.state, in.shardIndex, in.nodes)
	if primaryID == "" {
		return "", "", &strandedBlock{
			reason:  valkeyiov1alpha1.ReasonMemberOwnsSlots,
			message: fmt.Sprintf("%s on node %s: shard %d has no reachable slot-owning primary", in.vn.Name, nodeName, in.shardIndex),
		}, false
	}

	memberIP := ""
	if in.pod != nil {
		memberIP = in.pod.Status.PodIP
	}
	if memberIP == "" {
		memberIP = in.vn.Status.PodIP
	}
	memberHostname := memberCandidateHostname(in.cluster, in.vn, in.pod)
	if (memberIP != "" && memberIP == primaryIP) || in.state.PeerSeesSlotsForMember(memberIP, memberHostname) {
		return "", "", &strandedBlock{
			reason:  valkeyiov1alpha1.ReasonMemberOwnsSlots,
			message: fmt.Sprintf("%s on node %s: member still owns slots in CLUSTER NODES", in.vn.Name, nodeName),
		}, false
	}
	// If any peer lists a slot-owning noaddr entry without an announced
	// hostname, or an in-flight migration marker whose peer cannot be ruled out
	// against this member, fail closed.
	if in.state.HasUnidentifiableSlotOwner(memberIP == "") {
		return "", "", &strandedBlock{
			reason:  valkeyiov1alpha1.ReasonMemberOwnsSlots,
			message: fmt.Sprintf("%s on node %s: cannot confirm 0 slots while cluster has an unidentifiable slot owner", in.vn.Name, nodeName),
		}, false
	}
	// If no pod IP is known (e.g. a Pending pod whose old IP was cleared,
	// including mid-roll between IP and Hostname modes), require all 16384
	// slots to be served by reachable primaries so this member cannot own any.
	if memberIP == "" && len(in.state.GetUnassignedSlots()) > 0 {
		return "", "", &strandedBlock{
			reason:  valkeyiov1alpha1.ReasonMemberOwnsSlots,
			message: fmt.Sprintf("%s on node %s: cannot confirm 0 slots while cluster has unassigned slots", in.vn.Name, nodeName),
		}, false
	}
	// Require Valkey's own proof that the process is unreachable on the cluster
	// bus: it must not have answered this scrape, no scraped peer may see it
	// without the confirmed "fail" flag, and for a Terminating pod (whose
	// container may still be running if only kubelet failed) every scraped
	// shard peer must flag it "fail".
	requirePeerFail := in.pod != nil && !in.pod.DeletionTimestamp.IsZero()
	if !in.state.IsMemberConfirmedFailed(memberIP, memberHostname, requirePeerFail) {
		return "", "", nil, false
	}
	return primaryID, primaryIP, nil, true
}

func (r *ValkeyClusterReconciler) reportBlockedStrandedMembers(cluster *valkeyiov1alpha1.ValkeyCluster, blocked []strandedBlock) {
	if len(blocked) == 0 {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
		return
	}
	msgs := make([]string, 0, len(blocked))
	for _, b := range blocked {
		msgs = append(msgs, b.message)
	}
	combined := strings.Join(msgs, "; ")
	existing := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
	if existing == nil || existing.Status != metav1.ConditionTrue || existing.Message != combined {
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "MemberOnLostNode", "CheckStrandedMembers", "%s", combined)
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionMemberOnLostNode, blocked[0].reason, combined, metav1.ConditionTrue)
}

func findOwnedValkeyNode(owned []*valkeyiov1alpha1.ValkeyNode, shardIndex, nodeIndex int) *valkeyiov1alpha1.ValkeyNode {
	si := strconv.Itoa(shardIndex)
	ni := strconv.Itoa(nodeIndex)
	for _, vn := range owned {
		if vn.Labels[LabelShardIndex] == si && vn.Labels[LabelNodeIndex] == ni {
			return vn
		}
	}
	return nil
}

func statefulSetPodName(vn *valkeyiov1alpha1.ValkeyNode) string {
	return valkeyNodeResourceName(vn) + "-0"
}

func podOwnedByStatefulSetNamed(pod *corev1.Pod, stsName string) bool {
	ref := metav1.GetControllerOfNoCopy(pod)
	return ref != nil && ref.Kind == "StatefulSet" && ref.Name == stsName
}

func podForValkeyNode(pods []corev1.Pod, vn *valkeyiov1alpha1.ValkeyNode) *corev1.Pod {
	wantPod := statefulSetPodName(vn)
	wantSTS := valkeyNodeResourceName(vn)
	for i := range pods {
		if pods[i].Name == wantPod && podOwnedByStatefulSetNamed(&pods[i], wantSTS) {
			return &pods[i]
		}
	}
	return nil
}

func nodeReadyCondition(node *corev1.Node) *corev1.NodeCondition {
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == corev1.NodeReady {
			return &node.Status.Conditions[i]
		}
	}
	return nil
}

// podNodeLossToleration returns how long a pod tolerates its node being out of
// Ready, matching Kubernetes' NoExecute taint-eviction semantics
// (node.kubernetes.io/unreachable for Unknown, node.kubernetes.io/not-ready
// for False, including wildcard {Key: "", Operator: Exists} tolerations).
// Like the taint eviction controller (GetMatchingTolerations), only the first
// toleration that matches the taint counts: nil TolerationSeconds tolerates it
// forever, and a negative value is 0.
func podNodeLossToleration(ctx context.Context, pod *corev1.Pod, readyStatus corev1.ConditionStatus) (wait time.Duration, toleratesForever bool) {
	if pod == nil {
		return defaultNodeUnreachableToleration, false
	}
	taint := &corev1.Taint{
		Key:    corev1.TaintNodeUnreachable,
		Effect: corev1.TaintEffectNoExecute,
	}
	if readyStatus == corev1.ConditionFalse {
		taint.Key = corev1.TaintNodeNotReady
	}
	logger := logf.FromContext(ctx)
	for i := range pod.Spec.Tolerations {
		tol := &pod.Spec.Tolerations[i]
		if !tol.ToleratesTaint(logger, taint, false) {
			continue
		}
		if tol.TolerationSeconds == nil {
			return 0, true
		}
		secs := min(max(*tol.TolerationSeconds, 0), maxTolerationSeconds)
		return time.Duration(secs) * time.Second, false
	}
	return defaultNodeUnreachableToleration, false
}

// pvPinnedToNode reports whether pv uses a local-capable volume source (Local,
// HostPath, or CSI — rejecting in-tree network volumes such as NFS) and its
// required nodeAffinity pins it to the single verified Kubernetes Node name
// nodeName (from pod.Spec.NodeName for a Terminating pod, or
// volume.kubernetes.io/selected-node on the PVC for a Pending pod), rather
// than a multi-node topology such as a zone or region.
func pvPinnedToNode(pv *corev1.PersistentVolume, nodeName string) bool {
	if nodeName == "" || pv == nil || pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
		return false
	}
	if pv.Spec.Local == nil && pv.Spec.HostPath == nil && pv.Spec.CSI == nil {
		return false
	}
	terms := pv.Spec.NodeAffinity.Required.NodeSelectorTerms
	if len(terms) != 1 {
		return false
	}
	for _, expr := range terms[0].MatchExpressions {
		if expr.Operator != corev1.NodeSelectorOpIn || len(expr.Values) != 1 || expr.Values[0] == "" {
			continue
		}
		if isMultiNodeTopologyKey(expr.Key) {
			continue
		}
		if expr.Values[0] == nodeName {
			return true
		}
	}
	return false
}

func isMultiNodeTopologyKey(key string) bool {
	return slices.Contains([]string{
		corev1.LabelTopologyZone,
		corev1.LabelTopologyRegion,
		corev1.LabelFailureDomainBetaZone,
		corev1.LabelFailureDomainBetaRegion,
	}, key)
}

// memberCandidateHostname returns the deterministic headless-Service FQDN for
// this StatefulSet pod, even if Spec.PreferredEndpointType was changed away
// from Hostname during an in-progress roll.
func memberCandidateHostname(cluster *valkeyiov1alpha1.ValkeyCluster, vn *valkeyiov1alpha1.ValkeyNode, pod *corev1.Pod) string {
	podName := ""
	if pod != nil {
		podName = pod.Name
	}
	if podName == "" {
		podName = vn.Status.PodName
	}
	if podName == "" {
		podName = statefulSetPodName(vn)
	}
	return podName + "." + headlessServiceFQDN(cluster.Name, vn.Namespace, vn.Spec.ClusterDomain)
}
