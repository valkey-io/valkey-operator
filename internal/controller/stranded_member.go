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
	// replaceStrandedAnnotation hands a stranded member from ValkeyCluster to
	// ValkeyNode: pod=<uid>,node=<name>[,pvc=<uid>],unreach=<secs|inf>,notready=<secs|inf>.
	// The tolerations are the pod's, for re-checking the Node once the pod is gone.
	replaceStrandedAnnotation = "valkey.io/replace-stranded-pod"
	replaceStrandedRequeue    = time.Second
	// maxTolerationSeconds keeps toleration seconds from overflowing a time.Duration.
	maxTolerationSeconds = math.MaxInt64 / int64(time.Second)
	annSelectedNode      = "volume.kubernetes.io/selected-node"
)

type replaceStrandedToken struct {
	podUID, pvcUID    types.UID
	nodeName          string
	unreach, notReady string // seconds, "inf", or "" when absent
}

func formatReplaceStrandedToken(ctx context.Context, pod *corev1.Pod, nodeName string, pvcUID types.UID) string {
	token := "pod=" + string(pod.UID) + ",node=" + nodeName
	if pvcUID != "" {
		token += ",pvc=" + string(pvcUID)
	}
	unreach, notReady := nodeLossTolerations(ctx, pod)
	return token + ",unreach=" + unreach + ",notready=" + notReady
}

func parseReplaceStrandedToken(raw string) (replaceStrandedToken, bool) {
	var tok replaceStrandedToken
	for part := range strings.SplitSeq(raw, ",") {
		k, v, _ := strings.Cut(part, "=")
		if v == "" {
			continue
		}
		switch k {
		case "pod":
			tok.podUID = types.UID(v)
		case "node":
			tok.nodeName = v
		case "pvc":
			tok.pvcUID = types.UID(v)
		case "unreach", "notready":
			if _, ok := tolerationSeconds(v); !ok && v != "inf" {
				return replaceStrandedToken{}, false
			}
			if k == "unreach" {
				tok.unreach = v
			} else {
				tok.notReady = v
			}
		}
	}
	return tok, tok.podUID != "" && tok.nodeName != ""
}

func tolerationSeconds(v string) (time.Duration, bool) {
	secs, err := strconv.ParseInt(v, 10, 64)
	return time.Duration(min(secs, maxTolerationSeconds)) * time.Second, err == nil && secs >= 0
}

// nodeLossTolerations returns how long pod tolerates its Node being
// unreachable (Ready Unknown) and not ready (Ready False), in seconds or
// "inf". As in taint eviction, only the first matching NoExecute toleration
// counts, and without one the 300s DefaultTolerationSeconds adds applies.
func nodeLossTolerations(ctx context.Context, pod *corev1.Pod) (unreach, notReady string) {
	tolerates := func(key string) string {
		taint := &corev1.Taint{Key: key, Effect: corev1.TaintEffectNoExecute}
		i := slices.IndexFunc(pod.Spec.Tolerations, func(t corev1.Toleration) bool {
			return t.ToleratesTaint(logf.FromContext(ctx), taint, false)
		})
		switch {
		case i < 0:
			return "300"
		case pod.Spec.Tolerations[i].TolerationSeconds == nil:
			return "inf"
		}
		return strconv.FormatInt(min(max(*pod.Spec.Tolerations[i].TolerationSeconds, 0), maxTolerationSeconds), 10)
	}
	return tolerates(corev1.TaintNodeUnreachable), tolerates(corev1.TaintNodeNotReady)
}

// getNodeLost reads the Node and reports whether it is lost: deleted, tainted
// out of service, or Ready Unknown or False for longer than the toleration of
// that status. An "inf" or missing toleration never runs out.
func getNodeLost(ctx context.Context, reader client.Reader, name, unreach, notReady string, now time.Time) (lost, forbidden bool, err error) {
	node := &corev1.Node{}
	switch err := reader.Get(ctx, client.ObjectKey{Name: name}, node); {
	case apierrors.IsNotFound(err):
		return true, false, nil
	case apierrors.IsForbidden(err):
		return false, true, nil
	case err != nil:
		return false, false, fmt.Errorf("get Node %s: %w", name, err)
	}
	if slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool {
		return t.Key == corev1.TaintNodeOutOfService && t.Effect == corev1.TaintEffectNoExecute
	}) {
		return true, false, nil
	}
	i := slices.IndexFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool { return c.Type == corev1.NodeReady })
	if i < 0 || node.Status.Conditions[i].Status == corev1.ConditionTrue || node.Status.Conditions[i].LastTransitionTime.IsZero() {
		return false, false, nil
	}
	ready := node.Status.Conditions[i]
	tolerated := unreach
	if ready.Status == corev1.ConditionFalse {
		tolerated = notReady
	}
	wait, ok := tolerationSeconds(tolerated)
	return ok && !now.Before(ready.LastTransitionTime.Add(wait)), false, nil
}

// reconcileStrandedReplacement carries out a replaceStrandedAnnotation token:
// it force-deletes the stranded pod and, for a persistent member, deletes and
// recreates its PVC, re-checking the Node and Valkey right before each delete.
// With the flag off, or a token it cannot use, it withdraws the token and
// deletes nothing, and the rest of the reconcile runs.
func (r *ValkeyNodeReconciler) reconcileStrandedReplacement(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (bool, ctrl.Result, error) {
	raw, ok := node.Annotations[replaceStrandedAnnotation]
	if !ok {
		return false, ctrl.Result{}, nil
	}
	tok, valid := parseReplaceStrandedToken(raw)
	valid = valid && effectiveWorkloadType(node.Spec.WorkloadType) == valkeyiov1alpha1.WorkloadTypeStatefulSet
	var pvc *corev1.PersistentVolumeClaim
	if valid && tok.pvcUID != "" && node.Spec.Persistence != nil {
		pvc = &corev1.PersistentVolumeClaim{}
		err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: valkeyNodePVCName(node)}, pvc)
		if client.IgnoreNotFound(err) != nil {
			return true, ctrl.Result{}, err
		}
		if err != nil || pvc.UID != tok.pvcUID {
			pvc = nil
		}
	}
	if !r.ReplaceStrandedMembers || !valid {
		// A claim whose delete was accepted cannot be kept: hold at 0 until it is gone.
		if pvc != nil && !pvc.DeletionTimestamp.IsZero() {
			return strandedResult(ctx, nil)
		}
		if err := r.withdrawStrandedToken(ctx, node); err != nil {
			return true, ctrl.Result{}, err
		}
		return false, ctrl.Result{}, nil
	}
	pod, err := statefulSetPod(ctx, r.APIReader, node)
	switch {
	case err != nil:
		return true, ctrl.Result{}, err
	case pvc != nil:
		return r.replaceStrandedPVC(ctx, node, tok, pod, pvc)
	case pod != nil && pod.UID == tok.podUID:
		stranded, err := r.confirmStillStranded(ctx, node, tok, pod)
		if err == nil && stranded {
			err = r.forceDeletePod(ctx, pod)
		} else if err == nil {
			err = r.withdrawStrandedToken(ctx, node)
		}
		return strandedResult(ctx, err)
	case tok.pvcUID == "":
		// The token stays until the cache drops the pod, so ValkeyCluster cannot mark it again.
		if cached, err := statefulSetPod(ctx, r.Client, node); err != nil || (cached != nil && cached.UID == tok.podUID) {
			return strandedResult(ctx, err)
		}
	default:
		if err := r.ensurePersistentVolumeClaim(ctx, node); err != nil {
			return true, ctrl.Result{}, err
		}
	}
	return strandedResult(ctx, r.withdrawStrandedToken(ctx, node))
}

// replaceStrandedPVC deletes the stranded pod and then its PVC, once the
// StatefulSet controller has seen the scale to 0 so no pod can start against
// the claim. A pod that came back, or was scheduled, before the PVC began
// deleting aborts the replacement.
func (r *ValkeyNodeReconciler) replaceStrandedPVC(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, tok replaceStrandedToken, pod *corev1.Pod, pvc *corev1.PersistentVolumeClaim) (bool, ctrl.Result, error) {
	deleting := !pvc.DeletionTimestamp.IsZero()
	tokenPod := pod != nil && pod.UID == tok.podUID
	if !deleting && pod != nil && (!tokenPod || (pod.DeletionTimestamp.IsZero() && pod.Spec.NodeName != "")) {
		logf.FromContext(ctx).Info("stranded pod recovered before replacement; restoring StatefulSet and clearing replace annotation",
			"pod", pod.Name, "expectedUID", tok.podUID, "actualUID", pod.UID, "nodeName", pod.Spec.NodeName)
		return strandedResult(ctx, r.withdrawStrandedToken(ctx, node))
	}
	if sts, patched, err := r.setStatefulSetReplicas(ctx, node, 0); err != nil || patched || (sts != nil && sts.Status.ObservedGeneration < sts.Generation) {
		return strandedResult(ctx, err)
	}
	if deleting && !tokenPod {
		return strandedResult(ctx, nil)
	}
	stranded, err := r.confirmStillStranded(ctx, node, tok, pod)
	if err != nil {
		return strandedResult(ctx, err)
	}
	if !stranded && deleting {
		r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "MemberOnLostNode", "HoldStrandedReplacement",
			"Holding the StatefulSet at 0 until pod %s is gone: PVC %s is already deleting, and Node %s or Valkey no longer confirms the member is stranded, so the pod is not force-deleted",
			pod.Name, pvc.Name, tok.nodeName)
		return strandedResult(ctx, nil)
	}
	if stranded && tokenPod {
		// The pod goes first: a Pending pod scheduled meanwhile fails its
		// resourceVersion precondition before the PVC is touched.
		if err := r.forceDeletePod(ctx, pod); err != nil || deleting {
			return strandedResult(ctx, err)
		}
		if stranded, err = r.confirmStillStranded(ctx, node, tok, pod); err != nil {
			return strandedResult(ctx, err)
		}
	}
	if !stranded {
		return strandedResult(ctx, r.withdrawStrandedToken(ctx, node))
	}
	rv := pvc.ResourceVersion
	if err := r.Delete(ctx, pvc, client.Preconditions{UID: &tok.pvcUID, ResourceVersion: &rv}); client.IgnoreNotFound(err) != nil {
		return strandedResult(ctx, fmt.Errorf("delete stranded PVC %s: %w", pvc.Name, err))
	}
	return strandedResult(ctx, nil)
}

// strandedResult requeues the next replacement step. Only a delete
// precondition can conflict: the pod or PVC changed, so read it again.
func strandedResult(ctx context.Context, err error) (bool, ctrl.Result, error) {
	if apierrors.IsConflict(err) {
		logf.FromContext(ctx).Info("stranded pod or PVC changed concurrently; re-reading before replacement")
		err = nil
	}
	if err != nil {
		return true, ctrl.Result{}, err
	}
	return true, ctrl.Result{RequeueAfter: replaceStrandedRequeue}, nil
}

// confirmStillStranded re-checks, right before a delete, that the Node is
// still lost and Valkey still proves the member failed with no slots. The
// Node is read again after the scrape, which can wait out a dial timeout.
func (r *ValkeyNodeReconciler) confirmStillStranded(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, tok replaceStrandedToken, pod *corev1.Pod) (bool, error) {
	if lost, err := r.nodeStillLost(ctx, node, tok, pod); err != nil || !lost {
		return false, err
	}
	if dead, err := r.valkeyMemberStillDead(ctx, node, pod); err != nil || !dead {
		return false, err
	}
	return r.nodeStillLost(ctx, node, tok, pod)
}

func (r *ValkeyNodeReconciler) nodeStillLost(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, tok replaceStrandedToken, pod *corev1.Pod) (bool, error) {
	unreach, notReady := tok.unreach, tok.notReady
	if pod != nil {
		unreach, notReady = nodeLossTolerations(ctx, pod)
	}
	lost, forbidden, err := getNodeLost(ctx, r.APIReader, tok.nodeName, unreach, notReady, nowFn())
	if forbidden {
		r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, valkeyiov1alpha1.ReasonNodeLookupForbidden, "ConfirmStrandedNode",
			"cannot inspect Node %s before replacement (RBAC forbidden); aborting replacement", tok.nodeName)
	} else if err == nil && !lost {
		logf.FromContext(ctx).Info("stranded member's node is no longer lost", "node", tok.nodeName)
	}
	return lost, err
}

// valkeyMemberStillDead scrapes the cluster's members and the pod's own
// address, and fails closed when the scrape cannot prove the member is safe
// to replace.
func (r *ValkeyNodeReconciler) valkeyMemberStillDead(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, pod *corev1.Pod) (bool, error) {
	clusterName := node.Labels[LabelCluster]
	shardIndex, err := strconv.Atoi(node.Labels[LabelShardIndex])
	if clusterName == "" || err != nil {
		return false, nil
	}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: clusterName}, cluster); err != nil {
		return false, client.IgnoreNotFound(fmt.Errorf("get owning ValkeyCluster %s before replacement: %w", clusterName, err))
	}
	siblings := &valkeyiov1alpha1.ValkeyNodeList{}
	if err := r.List(ctx, siblings, client.InNamespace(node.Namespace), client.MatchingLabels{LabelCluster: clusterName}); err != nil {
		return false, fmt.Errorf("list ValkeyNodes for cluster %s before replacement: %w", clusterName, err)
	}
	addresses := nodeAddresses(siblings)
	if pod != nil && pod.Status.PodIP != "" && !slices.Contains(addresses, pod.Status.PodIP) {
		addresses = append(addresses, pod.Status.PodIP)
	}
	state, err := r.scrapeStrandedClusterState(ctx, cluster, addresses)
	if err != nil {
		return false, err
	}
	_, _, _, dead := checkStrandedValkeySafety(strandedEvalInput{cluster: cluster, vn: node, pod: pod, nodes: siblings, state: state, shardIndex: shardIndex}, "")
	if !dead {
		logf.FromContext(ctx).Info("valkey no longer confirms the stranded member failed with no slots", "node", node.Name)
	}
	return dead, nil
}

func (r *ValkeyNodeReconciler) scrapeStrandedClusterState(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, addresses []string) (*valkey.ClusterState, error) {
	if r.strandedClusterStateFunc != nil {
		return r.strandedClusterStateFunc(ctx, cluster, addresses)
	}
	dial, err := r.ValkeyClients.ForCluster(ctx, cluster)
	if err != nil {
		return nil, fmt.Errorf("build valkey dialer for cluster %s: %w", cluster.Name, err)
	}
	return valkey.GetClusterState(ctx, addresses, DefaultPort, dial), nil
}

// statefulSetPod returns the node's StatefulSet pod, or nil when there is none.
func statefulSetPod(ctx context.Context, reader client.Reader, node *valkeyiov1alpha1.ValkeyNode) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: statefulSetPodName(node)}, pod); err != nil || !isStatefulSetPod(pod, node) {
		return nil, client.IgnoreNotFound(err)
	}
	return pod, nil
}

func (r *ValkeyNodeReconciler) forceDeletePod(ctx context.Context, pod *corev1.Pod) error {
	uid, rv := pod.UID, pod.ResourceVersion
	if err := r.Delete(ctx, pod, client.GracePeriodSeconds(0), client.Preconditions{UID: &uid, ResourceVersion: &rv}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("force-delete stranded pod %s: %w", pod.Name, err)
	}
	return nil
}

// setStatefulSetReplicas patches only spec.replicas, so a deferred pod
// template roll stays deferred. It reads the StatefulSet uncached: a cache
// that missed the last scale would skip the patch.
func (r *ValkeyNodeReconciler) setStatefulSetReplicas(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, replicas int32) (*appsv1.StatefulSet, bool, error) {
	sts := &appsv1.StatefulSet{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: valkeyNodeResourceName(node)}, sts); err != nil {
		return nil, false, client.IgnoreNotFound(err)
	}
	if sts.Spec.Replicas != nil && *sts.Spec.Replicas == replicas {
		return sts, false, nil
	}
	patch := client.MergeFrom(sts.DeepCopy())
	sts.Spec.Replicas = &replicas
	return sts, true, client.IgnoreNotFound(r.Patch(ctx, sts, patch))
}

// withdrawStrandedToken restores the StatefulSet to one replica and clears the token.
func (r *ValkeyNodeReconciler) withdrawStrandedToken(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) error {
	if _, _, err := r.setStatefulSetReplicas(ctx, node, 1); err != nil {
		return err
	}
	patch := client.MergeFrom(node.DeepCopy())
	delete(node.Annotations, replaceStrandedAnnotation)
	return client.IgnoreNotFound(r.Patch(ctx, node, patch))
}

type strandedBlock struct{ reason, message string }

// strandedEvalInput is a member and the cluster view it is checked against.
type strandedEvalInput struct {
	cluster    *valkeyiov1alpha1.ValkeyCluster
	vn         *valkeyiov1alpha1.ValkeyNode
	pod        *corev1.Pod
	nodes      *valkeyiov1alpha1.ValkeyNodeList
	state      *valkey.ClusterState
	shardIndex int
}

// strandedVolume is a stranded member's lost node and, for a persistent
// member, its node-local volume.
type strandedVolume struct {
	node            string
	pvcUID          types.UID
	pvcName, pvName string
}

type strandedDecision struct {
	vol                  strandedVolume
	primaryID, primaryIP string
	blocked              *strandedBlock
	eligible             bool
}

// reconcileStrandedMembers marks StatefulSet members stranded on lost nodes
// for replacement, at most one per shard at a time, once replacing them is
// safe. MemberOnLostNode reports the members a check blocks. With the flag
// off it reads no Node or PersistentVolume.
func (r *ValkeyClusterReconciler) reconcileStrandedMembers(
	ctx context.Context,
	cluster *valkeyiov1alpha1.ValkeyCluster,
	nodes *valkeyiov1alpha1.ValkeyNodeList,
	state *valkey.ClusterState,
) (bool, error) {
	pods := &corev1.PodList{}
	inCluster := []client.ListOption{client.InNamespace(cluster.Namespace), client.MatchingLabels{LabelCluster: cluster.Name}}
	if r.ReplaceStrandedMembers && effectiveWorkloadType(cluster.Spec.WorkloadType) == valkeyiov1alpha1.WorkloadTypeStatefulSet {
		if err := r.List(ctx, pods, inCluster...); err != nil {
			return false, fmt.Errorf("list Valkey pods: %w", err)
		}
	}
	now := nowFn()
	if !slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool {
		terminating, pending := podStranded(&p, now)
		return terminating || pending
	}) {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
		return false, nil
	}

	// Uncached, so a token written by an earlier pass counts against its shard.
	fresh := &valkeyiov1alpha1.ValkeyNodeList{}
	if err := r.uncachedReader().List(ctx, fresh, inCluster...); err != nil {
		return false, fmt.Errorf("list ValkeyNodes uncached: %w", err)
	}
	owned := ownedValkeyNodes(cluster, fresh)
	replacing := map[int]bool{}
	for _, vn := range owned {
		if _, ok := vn.Annotations[replaceStrandedAnnotation]; ok {
			if si, err := strconv.Atoi(vn.Labels[LabelShardIndex]); err == nil {
				replacing[si] = true
			}
		}
	}

	var blocked []strandedBlock
	triggered := false
	for shardIndex := range int(cluster.Spec.Shards) {
		for nodeIndex := range 1 + int(cluster.GetReplicasPerShard()) {
			i := slices.IndexFunc(owned, func(vn *valkeyiov1alpha1.ValkeyNode) bool {
				return vn.Labels[LabelShardIndex] == strconv.Itoa(shardIndex) && vn.Labels[LabelNodeIndex] == strconv.Itoa(nodeIndex)
			})
			if i < 0 {
				continue
			}
			vn := owned[i]
			if _, ok := vn.Annotations[replaceStrandedAnnotation]; ok || effectiveWorkloadType(vn.Spec.WorkloadType) != valkeyiov1alpha1.WorkloadTypeStatefulSet {
				continue
			}
			j := slices.IndexFunc(pods.Items, func(p corev1.Pod) bool { return isStatefulSetPod(&p, vn) })
			if j < 0 {
				continue
			}
			pod := &pods.Items[j]
			dec, err := r.evaluateStrandedMember(ctx, strandedEvalInput{cluster: cluster, vn: vn, pod: pod, nodes: nodes, state: state, shardIndex: shardIndex}, now)
			if err != nil {
				return false, err
			}
			if dec.blocked != nil {
				blocked = append(blocked, *dec.blocked)
			}
			if !dec.eligible || replacing[shardIndex] {
				continue
			}
			token := formatReplaceStrandedToken(ctx, pod, dec.vol.node, dec.vol.pvcUID)
			if err := r.patchNodeAnnotations(ctx, vn, map[string]string{replaceStrandedAnnotation: token}, nil); err != nil {
				return false, fmt.Errorf("mark ValkeyNode %s for stranded replacement: %w", vn.Name, err)
			}
			replacing[shardIndex], triggered = true, true
			volume := ""
			if dec.vol.pvcName != "" {
				volume = fmt.Sprintf(", pvc %s, pv %s", dec.vol.pvcName, dec.vol.pvName)
			}
			r.Recorder.Eventf(cluster, vn, corev1.EventTypeWarning, "MemberReplacedOnLostNode", "ReplaceStrandedMember",
				"Replacing stranded member %s (pod %s%s) on lost node %s; shard %d primary is %s (%s)",
				vn.Name, pod.Name, volume, dec.vol.node, shardIndex, dec.primaryID, dec.primaryIP)
		}
	}

	if len(blocked) == 0 {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
		return triggered, nil
	}
	messages := make([]string, 0, len(blocked))
	for _, b := range blocked {
		messages = append(messages, b.message)
	}
	message := strings.Join(messages, "; ")
	if c := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode); c == nil || c.Status != metav1.ConditionTrue || c.Message != message {
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "MemberOnLostNode", "CheckStrandedMembers", "%s", message)
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionMemberOnLostNode, blocked[0].reason, message, metav1.ConditionTrue)
	return triggered, nil
}

// podStranded reports whether pod is Terminating past its deletion deadline
// on a node, or Pending unschedulable.
func podStranded(pod *corev1.Pod, now time.Time) (terminating, pending bool) {
	return !pod.DeletionTimestamp.IsZero() && pod.Spec.NodeName != "" && !now.Before(pod.DeletionTimestamp.Time),
		pod.Status.Phase == corev1.PodPending && podSchedulingIssueForPod(pod) != nil
}

// evaluateStrandedMember decides whether in.pod is stranded on a lost node
// and safe to replace. A Terminating pod's node is checked before its volume,
// so one terminating on a Ready node reads no PV and reports nothing. A
// Pending pod's node is the one its PVC selected, and a volume that is not
// node-local is reported only once that node is lost: until then the pod is
// a scheduling problem.
func (r *ValkeyClusterReconciler) evaluateStrandedMember(ctx context.Context, in strandedEvalInput, now time.Time) (strandedDecision, error) {
	terminating, pending := podStranded(in.pod, now)
	var vol strandedVolume
	var volBlock *strandedBlock
	var err error
	switch {
	case terminating:
		if lost, block, err := r.strandedNodeLost(ctx, in, in.pod.Spec.NodeName, now); !lost {
			return strandedDecision{blocked: block}, err
		}
		vol, volBlock, err = r.inspectStrandedVolume(ctx, in.vn, in.pod.Spec.NodeName)
		if err != nil || volBlock != nil || (in.vn.Spec.Persistence != nil && vol.pvcUID == "") {
			return strandedDecision{blocked: volBlock}, err
		}
	case pending && in.vn.Spec.Persistence != nil:
		vol, volBlock, err = r.inspectStrandedVolume(ctx, in.vn, "")
		if err != nil || vol.node == "" {
			return strandedDecision{blocked: volBlock}, err
		}
		if lost, block, err := r.strandedNodeLost(ctx, in, vol.node, now); !lost {
			return strandedDecision{blocked: block}, err
		}
		if volBlock != nil {
			return strandedDecision{blocked: volBlock}, nil
		}
	default:
		return strandedDecision{}, nil
	}
	primaryID, primaryIP, block, ok := checkStrandedValkeySafety(in, vol.node)
	return strandedDecision{vol: vol, primaryID: primaryID, primaryIP: primaryIP, blocked: block, eligible: ok}, nil
}

func (r *ValkeyClusterReconciler) strandedNodeLost(ctx context.Context, in strandedEvalInput, nodeName string, now time.Time) (bool, *strandedBlock, error) {
	unreach, notReady := nodeLossTolerations(ctx, in.pod)
	lost, forbidden, err := getNodeLost(ctx, r.uncachedReader(), nodeName, unreach, notReady, now)
	if forbidden {
		return false, &strandedBlock{valkeyiov1alpha1.ReasonNodeLookupForbidden,
			fmt.Sprintf("%s on node %s: cannot inspect Node (RBAC forbidden)", in.vn.Name, nodeName)}, nil
	}
	return lost, nil, err
}

// inspectStrandedVolume returns vn's bound PersistentVolume when it is pinned
// to nodeName or, for a Pending pod, to the node its PVC selected: a PV's
// affinity value, such as kubernetes.io/hostname, need not be a Node name,
// and a Get on a wrong name would look like a deleted Node.
func (r *ValkeyClusterReconciler) inspectStrandedVolume(ctx context.Context, vn *valkeyiov1alpha1.ValkeyNode, nodeName string) (strandedVolume, *strandedBlock, error) {
	if vn.Spec.Persistence == nil {
		return strandedVolume{node: nodeName}, nil, nil
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := client.IgnoreNotFound(r.Get(ctx, client.ObjectKey{Namespace: vn.Namespace, Name: valkeyNodePVCName(vn)}, pvc)); err != nil {
		return strandedVolume{}, nil, fmt.Errorf("get PVC for ValkeyNode %s: %w", vn.Name, err)
	}
	if nodeName == "" {
		nodeName = pvc.Annotations[annSelectedNode]
	}
	if pvc.Status.Phase != corev1.ClaimBound || pvc.Spec.VolumeName == "" || nodeName == "" {
		return strandedVolume{}, nil, nil
	}
	pv := &corev1.PersistentVolume{}
	switch err := r.uncachedReader().Get(ctx, client.ObjectKey{Name: pvc.Spec.VolumeName}, pv); {
	case apierrors.IsForbidden(err):
		return strandedVolume{}, &strandedBlock{valkeyiov1alpha1.ReasonNodeLookupForbidden,
			fmt.Sprintf("%s on node %s: cannot inspect PersistentVolume %s (RBAC forbidden)", vn.Name, nodeName, pvc.Spec.VolumeName)}, nil
	case err != nil:
		return strandedVolume{}, nil, client.IgnoreNotFound(fmt.Errorf("get PersistentVolume %s: %w", pvc.Spec.VolumeName, err))
	case !pvPinnedToNode(pv, nodeName):
		return strandedVolume{node: nodeName}, &strandedBlock{valkeyiov1alpha1.ReasonVolumeNotNodeLocal,
			fmt.Sprintf("%s on node %s: PersistentVolume %s is not pinned to a single node", vn.Name, nodeName, pv.Name)}, nil
	}
	return strandedVolume{node: nodeName, pvcUID: pvc.UID, pvcName: pvc.Name, pvName: pv.Name}, nil, nil
}

// pvPinnedToNode reports whether pv is a local, hostPath or CSI volume (not an
// in-tree network one such as NFS) whose required node affinity pins it to
// nodeName rather than to a zone or region.
func pvPinnedToNode(pv *corev1.PersistentVolume, nodeName string) bool {
	affinity := pv.Spec.NodeAffinity
	if affinity == nil || affinity.Required == nil || len(affinity.Required.NodeSelectorTerms) != 1 ||
		(pv.Spec.Local == nil && pv.Spec.HostPath == nil && pv.Spec.CSI == nil) {
		return false
	}
	zonal := []string{corev1.LabelTopologyZone, corev1.LabelTopologyRegion, corev1.LabelFailureDomainBetaZone, corev1.LabelFailureDomainBetaRegion}
	return slices.ContainsFunc(affinity.Required.NodeSelectorTerms[0].MatchExpressions, func(e corev1.NodeSelectorRequirement) bool {
		return e.Operator == corev1.NodeSelectorOpIn && len(e.Values) == 1 && e.Values[0] == nodeName && !slices.Contains(zonal, e.Key)
	})
}

// checkStrandedValkeySafety reports whether the scrape proves the member
// failed and owns no slots while its shard has a reachable primary, which it
// returns. A member that may own slots, or a shard without a reachable
// primary, blocks with MemberOwnsSlots; a member not yet proven failed waits
// without a block.
func checkStrandedValkeySafety(in strandedEvalInput, nodeName string) (primaryID, primaryIP string, block *strandedBlock, ok bool) {
	primaryID, primaryIP = findShardPrimary(in.state, in.shardIndex, in.nodes)
	memberIP, podName := in.vn.Status.PodIP, statefulSetPodName(in.vn)
	if in.pod != nil && in.pod.Status.PodIP != "" {
		memberIP = in.pod.Status.PodIP
	}
	if in.pod == nil && in.vn.Status.PodName != "" {
		podName = in.vn.Status.PodName
	}
	// The headless-Service name, which the member announces in Hostname mode
	// and still carries mid-roll to IP mode.
	hostname := podName + "." + headlessServiceFQDN(in.cluster.Name, in.vn.Namespace, in.vn.Spec.ClusterDomain)
	var why string
	switch {
	case primaryID == "":
		why = fmt.Sprintf("shard %d has no reachable slot-owning primary", in.shardIndex)
	case memberIP != "" && memberIP == primaryIP, in.state.PeerSeesSlotsForMember(memberIP, hostname):
		why = "member still owns slots in CLUSTER NODES"
	case in.state.HasUnidentifiableSlotOwner(memberIP == ""):
		why = "cannot confirm 0 slots while cluster has an unidentifiable slot owner"
	case memberIP == "" && len(in.state.GetUnassignedSlots()) > 0:
		why = "cannot confirm 0 slots while cluster has unassigned slots"
	default:
		// A Terminating pod's container can outlive its kubelet.
		requirePeerFail := in.pod != nil && !in.pod.DeletionTimestamp.IsZero()
		return primaryID, primaryIP, nil, in.state.IsMemberConfirmedFailed(memberIP, hostname, requirePeerFail)
	}
	return "", "", &strandedBlock{valkeyiov1alpha1.ReasonMemberOwnsSlots, fmt.Sprintf("%s on node %s: %s", in.vn.Name, nodeName, why)}, false
}

func statefulSetPodName(vn *valkeyiov1alpha1.ValkeyNode) string {
	return valkeyNodeResourceName(vn) + "-0"
}

// isStatefulSetPod reports whether pod is the ordinal-0 pod of vn's StatefulSet.
func isStatefulSetPod(pod *corev1.Pod, vn *valkeyiov1alpha1.ValkeyNode) bool {
	ref := metav1.GetControllerOfNoCopy(pod)
	return pod.Name == statefulSetPodName(vn) && ref != nil && ref.Kind == "StatefulSet" && ref.Name == valkeyNodeResourceName(vn)
}
