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
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testPrimaryIP    = "10.0.0.1"
	strandedPodIP    = "10.0.0.2"
	strandedToken    = "pod=pod-uid-1,node=dead-node,pvc=pvc-uid-1,unreach=300,notready=300"
	ephemeralToken   = "pod=pod-uid-1,node=dead-node,unreach=300,notready=300"
	failedMemberLine = "r1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected"
)

// strandedFixture is a one-shard cluster whose replica c-0-1 is stranded: its
// pod has been Terminating for two minutes on dead-node, which has not been
// Ready for ten. A persistent member's PVC is bound to a PV pinned there, and
// its StatefulSet is already scaled to 0 and observed.
type strandedFixture struct {
	t               *testing.T
	cluster         *valkeyiov1alpha1.ValkeyCluster
	primary, member *valkeyiov1alpha1.ValkeyNode
	pod             *corev1.Pod
	pvc             *corev1.PersistentVolumeClaim
	pv              *corev1.PersistentVolume
	node            *corev1.Node
	sts             *appsv1.StatefulSet

	api                    client.WithWatch
	podDeletes, pvcDeletes []client.DeleteOptions
	onPodDelete            func(ctx context.Context, c client.WithWatch)
	scrapes                [][]string
}

func newStrandedFixture(t *testing.T, persistent bool) *strandedFixture {
	sc := "openebs-lvmpv"
	f := &strandedFixture{t: t, cluster: &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid", Generation: 1},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: ptr.To[int32](1), Image: ptr.To("valkey/valkey:9.1.2")},
	}}
	replicas := int32(1)
	if persistent {
		replicas = 0
		f.cluster.Spec.Persistence = &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc}
	}
	f.primary = f.valkeyNode("0", "0", testPrimaryIP)
	setNodeReady(f.primary, true)
	f.member = f.valkeyNode("0", "1", "")
	f.pod = terminatingPod(f.member, "pod-uid-1", strandedPodIP)
	f.node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "dead-node"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: corev1.ConditionUnknown, LastTransitionTime: metav1.NewTime(nowFn().Add(-10 * time.Minute)),
	}}}}
	f.sts = &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(f.member), Namespace: "ns", Generation: 2},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
		Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
	}
	if persistent {
		f.pvc = &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: valkeyNodePVCName(f.member), Namespace: "ns", UID: "pvc-uid-1",
				Annotations: map[string]string{annSelectedNode: "dead-node"}},
			Spec:   corev1.PersistentVolumeClaimSpec{StorageClassName: &sc, VolumeName: "pv-1"},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		f.pv = &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-1"}, Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "local.csi.openebs.io", VolumeHandle: "pv-1"}},
			NodeAffinity:           pinnedTo("openebs.io/nodename", "dead-node"),
		}}
	}
	return f
}

func (f *strandedFixture) valkeyNode(shard, index, podIP string) *valkeyiov1alpha1.ValkeyNode {
	name := f.cluster.Name + "-" + shard + "-" + index
	return &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: f.cluster.Namespace, UID: types.UID("uid-" + name),
			Labels:          map[string]string{LabelCluster: f.cluster.Name, LabelShardIndex: shard, LabelNodeIndex: index},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(f.cluster, valkeyiov1alpha1.GroupVersion.WithKind("ValkeyCluster"))},
		},
		Spec:   valkeyiov1alpha1.ValkeyNodeSpec{Image: ptr.Deref(f.cluster.Spec.Image, ""), Persistence: f.cluster.Spec.Persistence.DeepCopy()},
		Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: podIP},
	}
}

// terminatingPod is vn's StatefulSet pod, Terminating for two minutes on dead-node.
func terminatingPod(vn *valkeyiov1alpha1.ValkeyNode, uid types.UID, ip string) *corev1.Pod {
	deleted := metav1.NewTime(nowFn().Add(-2 * time.Minute))
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(vn), UID: "sts-uid"}}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: statefulSetPodName(vn), Namespace: vn.Namespace, UID: uid, Labels: valkeyNodeLabels(vn),
			OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			DeletionTimestamp: &deleted, Finalizers: []string{"test/hold"},
		},
		Spec:   corev1.PodSpec{NodeName: "dead-node"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip},
	}
}

// pendingStrandedPod is vn's StatefulSet pod, Pending because no node can take it.
func pendingStrandedPod(vn *valkeyiov1alpha1.ValkeyNode, tolerations ...corev1.Toleration) *corev1.Pod {
	pod := terminatingPod(vn, "pod-uid-1", "")
	pod.DeletionTimestamp, pod.Finalizers, pod.Spec.NodeName, pod.Spec.Tolerations = nil, nil, "", tolerations
	pod.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
	}}}
	return pod
}

func pinnedTo(key, value string) *corev1.VolumeNodeAffinity {
	return &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{Key: key, Operator: corev1.NodeSelectorOpIn, Values: []string{value}}},
	}}}}
}

func unreachableFor(secs int64) corev1.Toleration {
	return corev1.Toleration{Key: corev1.TaintNodeUnreachable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &secs}
}

var notReadyForever = corev1.Toleration{Key: corev1.TaintNodeNotReady, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute}

// scrapedState is the shard primary p0 reporting every slot, plus the given
// lines of its CLUSTER NODES table.
func scrapedState(lines ...string) *valkey.ClusterState {
	p0 := &valkey.NodeState{Id: "p0", Address: testPrimaryIP}
	p0.SetClusterNodesForTesting(strings.Join(append([]string{"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383"}, lines...), "\n"))
	return &valkey.ClusterState{Shards: []*valkey.ShardState{{
		Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: valkey.TotalSlots - 1}}, Nodes: []*valkey.NodeState{p0},
	}}}
}

// answeringState is a scrape the stranded member answered.
func answeringState() *valkey.ClusterState {
	state := scrapedState("r1 10.0.0.2:6379@16379 slave p0 0 0 1 connected")
	r1 := &valkey.NodeState{Id: "r1", Address: strandedPodIP}
	r1.SetClusterNodesForTesting("r1 10.0.0.2:6379@16379 myself,slave p0 0 0 1 connected")
	state.Shards[0].Nodes = append(state.Shards[0].Nodes, r1)
	return state
}

func (f *strandedFixture) objects() []client.Object {
	return slices.DeleteFunc([]client.Object{f.cluster, f.primary, f.member, f.pod, f.pvc, f.pv, f.node, f.sts},
		func(o client.Object) bool { return reflect.ValueOf(o).IsNil() })
}

func newStrandedTestScheme(t *testing.T) *runtime.Scheme {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{valkeyiov1alpha1.AddToScheme, appsv1.AddToScheme, corev1.AddToScheme, policyv1.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	return scheme
}

// nodeReconciler returns a ValkeyNodeReconciler on a fake API holding the
// fixture. The API records each pod and PVC delete and, as the API server
// does, bumps a StatefulSet's generation when its spec is patched. scrape
// returns the scrape's state, the failed member by default.
func (f *strandedFixture) nodeReconciler(replace bool, scrape func(call int) *valkey.ClusterState) *ValkeyNodeReconciler {
	f.api = fake.NewClientBuilder().
		WithScheme(newStrandedTestScheme(f.t)).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}, &appsv1.StatefulSet{}, &corev1.Node{}).
		WithObjects(f.objects()...).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				o := (&client.DeleteOptions{}).ApplyOptions(opts)
				switch obj.(type) {
				case *corev1.Pod:
					f.podDeletes = append(f.podDeletes, *o)
					if f.onPodDelete != nil {
						f.onPodDelete(ctx, c)
					}
				case *corev1.PersistentVolumeClaim:
					f.pvcDeletes = append(f.pvcDeletes, *o)
				}
				return c.Delete(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				if sts, ok := obj.(*appsv1.StatefulSet); ok {
					sts.Generation++
					return c.Update(ctx, sts)
				}
				return nil
			},
		}).
		Build()
	return &ValkeyNodeReconciler{
		Client: f.api, APIReader: f.api, Scheme: f.api.Scheme(), Recorder: events.NewFakeRecorder(16), ReplaceStrandedMembers: replace,
		strandedClusterStateFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyCluster, addresses []string) (*valkey.ClusterState, error) {
			f.scrapes = append(f.scrapes, addresses)
			if scrape == nil {
				return scrapedState(failedMemberLine), nil
			}
			return scrape(len(f.scrapes)), nil
		},
	}
}

func (f *strandedFixture) reconcileNode(r *ValkeyNodeReconciler) (ctrl.Result, error) {
	return r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.member)})
}

// state returns the StatefulSet's replicas and whether the member still has its token.
func (f *strandedFixture) state() (int32, bool) {
	ctx := context.Background()
	sts, vn := &appsv1.StatefulSet{}, &valkeyiov1alpha1.ValkeyNode{}
	require.NoError(f.t, f.api.Get(ctx, client.ObjectKeyFromObject(f.sts), sts))
	require.NoError(f.t, f.api.Get(ctx, client.ObjectKeyFromObject(f.member), vn))
	_, token := vn.Annotations[replaceStrandedAnnotation]
	return *sts.Spec.Replicas, token
}

func (f *strandedFixture) setNode(status corev1.ConditionStatus) {
	ctx := context.Background()
	node := &corev1.Node{}
	require.NoError(f.t, f.api.Get(ctx, client.ObjectKeyFromObject(f.node), node))
	node.Status.Conditions[0].Status = status
	require.NoError(f.t, f.api.Status().Update(ctx, node))
}

// requireForced checks a delete was preconditioned on uid and a
// resourceVersion and, for a pod, had no grace period.
func requireForced(t *testing.T, o client.DeleteOptions, uid types.UID, pod bool) {
	t.Helper()
	p := o.Preconditions
	require.True(t, p != nil && p.UID != nil && p.ResourceVersion != nil, "delete preconditions %+v", p)
	assert.Equal(t, uid, *p.UID)
	assert.NotEmpty(t, *p.ResourceVersion)
	if pod {
		require.NotNil(t, o.GracePeriodSeconds)
		assert.Zero(t, *o.GracePeriodSeconds)
	}
}

func (f *strandedFixture) removeFinalizers(objs ...client.Object) {
	for _, obj := range objs {
		require.NoError(f.t, f.api.Get(context.Background(), client.ObjectKeyFromObject(obj), obj))
		obj.SetFinalizers(nil)
		require.NoError(f.t, f.api.Update(context.Background(), obj))
	}
}

func TestStrandedReplacementPersistentFlow(t *testing.T) {
	f := newStrandedFixture(t, true)
	f.member.Annotations = map[string]string{replaceStrandedAnnotation: strandedToken}
	f.member.Spec.WorkloadRevision = "old-rev-not-matching-desired" // a deferred pod template roll
	one := int32(1)
	f.sts.Spec.Replicas, f.sts.Generation, f.sts.Status.ObservedGeneration = &one, 1, 1
	f.sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: "server", Image: "valkey/valkey:9.0.0"}}
	f.pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}
	r := f.nodeReconciler(true, nil)
	reconcile := func() {
		t.Helper()
		res, err := f.reconcileNode(r)
		require.NoError(t, err)
		assert.Positive(t, res.RequeueAfter)
	}

	// Nothing is deleted until the StatefulSet controller has seen the scale to 0.
	reconcile()
	reconcile()
	sts := &appsv1.StatefulSet{}
	require.NoError(t, f.api.Get(context.Background(), client.ObjectKeyFromObject(f.sts), sts))
	assert.Equal(t, int32(0), *sts.Spec.Replicas)
	assert.Equal(t, int64(2), sts.Generation)
	assert.Empty(t, f.podDeletes)
	assert.Empty(t, f.pvcDeletes)

	sts.Status.ObservedGeneration = sts.Generation
	require.NoError(t, f.api.Status().Update(context.Background(), sts))
	reconcile()
	require.Len(t, f.podDeletes, 1)
	require.Len(t, f.pvcDeletes, 1)
	requireForced(t, f.podDeletes[0], "pod-uid-1", true)
	requireForced(t, f.pvcDeletes[0], "pvc-uid-1", false)
	_, token := f.state()
	assert.True(t, token, "the token stays while the PVC is deleting")

	f.removeFinalizers(f.pod, f.pvc)
	reconcile()
	recreated := &corev1.PersistentVolumeClaim{}
	require.NoError(t, f.api.Get(context.Background(), client.ObjectKeyFromObject(f.pvc), recreated))
	assert.NotEqual(t, types.UID("pvc-uid-1"), recreated.UID)
	require.NoError(t, f.api.Get(context.Background(), client.ObjectKeyFromObject(f.sts), sts))
	assert.Equal(t, "valkey/valkey:9.0.0", sts.Spec.Template.Spec.Containers[0].Image, "restoring the replica must not apply a deferred roll")
	replicas, token := f.state()
	assert.Equal(t, int32(1), replicas)
	assert.False(t, token)
}

func TestStrandedReplacementEphemeralFlow(t *testing.T) {
	f := newStrandedFixture(t, false)
	f.member.Annotations = map[string]string{replaceStrandedAnnotation: ephemeralToken}
	r := f.nodeReconciler(true, nil)
	_, err := f.reconcileNode(r)
	require.NoError(t, err)
	require.Len(t, f.podDeletes, 1)
	requireForced(t, f.podDeletes[0], "pod-uid-1", true)
	replicas, token := f.state()
	assert.Equal(t, int32(1), replicas, "an ephemeral member's StatefulSet is not scaled")
	assert.True(t, token, "the token stays until the pod leaves the cache")

	f.removeFinalizers(f.pod)
	_, err = f.reconcileNode(r)
	require.NoError(t, err)
	_, token = f.state()
	assert.False(t, token)
}

func TestStrandedReplacementKeepsThePVCOfAPodScheduledMeanwhile(t *testing.T) {
	f := newStrandedFixture(t, true)
	f.member.Annotations = map[string]string{replaceStrandedAnnotation: strandedToken}
	f.pod = pendingStrandedPod(f.member)
	f.pod.ResourceVersion = "100"
	f.node = nil
	f.onPodDelete = func(ctx context.Context, c client.WithWatch) {
		pod := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(f.pod), pod))
		pod.Spec.NodeName, pod.Status.Phase = "healthy-node", corev1.PodRunning
		require.NoError(t, c.Update(ctx, pod))
	}
	r := f.nodeReconciler(true, nil)

	// The scheduler binds the pod before the delete, which fails its resourceVersion precondition.
	res, err := f.reconcileNode(r)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	require.Len(t, f.podDeletes, 1)
	requireForced(t, f.podDeletes[0], "pod-uid-1", true)
	assert.Equal(t, "100", *f.podDeletes[0].Preconditions.ResourceVersion)
	assert.Empty(t, f.pvcDeletes)

	_, err = f.reconcileNode(r)
	require.NoError(t, err)
	assert.Len(t, f.podDeletes, 1, "the scheduled pod is not deleted again")
	assert.Empty(t, f.pvcDeletes)
	replicas, token := f.state()
	assert.Equal(t, int32(1), replicas)
	assert.False(t, token)
}

func TestStrandedReplacementChecksBeforeEachDelete(t *testing.T) {
	type outcome struct {
		podDeletes, pvcDeletes, scrapes int
		replicas                        int32
		token                           bool
	}
	scheduledPod := func(f *strandedFixture) {
		f.pod.DeletionTimestamp, f.pod.Finalizers, f.pod.Spec.NodeName = nil, nil, "healthy-node"
	}
	deletingPVC := func(f *strandedFixture) {
		f.pvc.DeletionTimestamp, f.pvc.Finalizers = &metav1.Time{Time: nowFn()}, []string{"kubernetes.io/pvc-protection"}
	}
	for _, tc := range []struct {
		name        string
		ephemeral   bool
		flagOff     bool
		setup       func(*strandedFixture)
		scrape      func(f *strandedFixture, call int) *valkey.ClusterState
		staleSTS    func(*appsv1.StatefulSet) error // turns the cached StatefulSet stale
		unscrapable bool
		want        outcome
		event, err  bool
	}{
		{name: "withdraws the token with the flag off", flagOff: true, want: outcome{replicas: 1}},
		{name: "holds at 0 with the flag off while the PVC is already deleting", flagOff: true, setup: deletingPVC, want: outcome{token: true}},
		{
			name: "aborts when the pod came back under a new UID",
			setup: func(f *strandedFixture) {
				f.pod = pendingStrandedPod(f.member)
				f.pod.UID = "new-pod-uid"
			},
			want: outcome{replicas: 1},
		},
		{name: "aborts when the Pending pod was scheduled", setup: scheduledPod, want: outcome{replicas: 1}},
		{
			name: "aborts when the Node is Ready again",
			setup: func(f *strandedFixture) {
				f.pod = pendingStrandedPod(f.member)
				f.node.Status.Conditions[0].Status = corev1.ConditionTrue
			},
			want: outcome{replicas: 1},
		},
		{name: "aborts when Valkey still reaches the member", scrape: func(*strandedFixture, int) *valkey.ClusterState { return answeringState() }, want: outcome{scrapes: 1, replicas: 1}},
		{
			name: "aborts when the Node comes back during the scrape", ephemeral: true,
			scrape: func(f *strandedFixture, _ int) *valkey.ClusterState {
				f.setNode(corev1.ConditionTrue)
				return scrapedState(failedMemberLine)
			},
			want: outcome{scrapes: 1, replicas: 1},
		},
		{
			name:  "force-deletes the pod of a PVC already deleting once the Node and Valkey confirm it",
			setup: deletingPVC, want: outcome{podDeletes: 1, scrapes: 1, token: true},
		},
		{
			name: "holds at 0 without forcing the pod when a re-check fails after the PVC began deleting",
			setup: func(f *strandedFixture) {
				deletingPVC(f)
				f.node.Status.Conditions[0].Status = corev1.ConditionTrue
			},
			want: outcome{token: true}, event: true,
		},
		{
			name: "keeps the PVC when the shard primary stops answering after the pod delete",
			scrape: func(_ *strandedFixture, call int) *valkey.ClusterState {
				if call == 1 {
					return scrapedState(failedMemberLine)
				}
				state := &valkey.ClusterState{}
				state.NoteIncompleteForTesting(testPrimaryIP, "", valkey.FailedConnection)
				return state
			},
			want: outcome{podDeletes: 1, scrapes: 2, replicas: 1},
		},
		{
			name: "waits for a PVC already deleting once its pod is gone",
			setup: func(f *strandedFixture) {
				deletingPVC(f)
				f.pod = nil
				f.node.Status.Conditions[0].Status = corev1.ConditionTrue
			},
			want: outcome{token: true},
		},
		{
			name: "re-checks the Node before deleting the pod of a PVC that is gone",
			setup: func(f *strandedFixture) {
				f.pvc, f.pv = nil, nil
				f.node.Status.Conditions[0].Status = corev1.ConditionTrue
			},
			want: outcome{replicas: 1},
		},
		{name: "fails closed when the Valkey scrape cannot be built", unscrapable: true, want: outcome{token: true}, err: true},
		{
			name: "keeps the PVC of a pod gone from a Node its token tolerates forever",
			setup: func(f *strandedFixture) {
				f.pod = nil
				f.member.Annotations[replaceStrandedAnnotation] = strings.Replace(strandedToken, "unreach=300", "unreach=inf", 1)
			},
			want: outcome{replicas: 1},
		},
		{name: "deletes the PVC of a pod gone from a Node past its token's toleration", setup: func(f *strandedFixture) { f.pod = nil }, want: outcome{pvcDeletes: 1, scrapes: 1, token: true}},
		{
			name: "waits for a StatefulSet the cache has not seen yet",
			setup: func(f *strandedFixture) {
				one := int32(1)
				f.sts.Spec.Replicas, f.sts.Generation, f.sts.Status.ObservedGeneration = &one, 1, 1
			},
			staleSTS: func(sts *appsv1.StatefulSet) error {
				return apierrors.NewNotFound(appsv1.Resource("statefulsets"), sts.Name)
			},
			want: outcome{token: true},
		},
		{
			name: "restores the replica the API holds at 0 while the cache shows 1", setup: scheduledPod,
			staleSTS: func(sts *appsv1.StatefulSet) error {
				one := int32(1)
				sts.Spec.Replicas = &one
				return nil
			},
			want: outcome{replicas: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrandedFixture(t, !tc.ephemeral)
			f.member.Annotations = map[string]string{replaceStrandedAnnotation: strandedToken}
			if tc.ephemeral {
				f.member.Annotations[replaceStrandedAnnotation] = ephemeralToken
			}
			if tc.setup != nil {
				tc.setup(f)
			}
			var scrape func(int) *valkey.ClusterState
			if tc.scrape != nil {
				scrape = func(call int) *valkey.ClusterState { return tc.scrape(f, call) }
			}
			r := f.nodeReconciler(!tc.flagOff, scrape)
			if tc.staleSTS != nil {
				r.Client = interceptor.NewClient(f.api, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						err := c.Get(ctx, key, obj, opts...)
						if sts, ok := obj.(*appsv1.StatefulSet); ok && err == nil {
							return tc.staleSTS(sts)
						}
						return err
					},
				})
			}
			if tc.unscrapable {
				r.strandedClusterStateFunc, r.ValkeyClients = nil, NewClientProvider(f.api, f.api, nil)
			}

			res, err := f.reconcileNode(r)
			if tc.err {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			got := outcome{podDeletes: len(f.podDeletes), pvcDeletes: len(f.pvcDeletes), scrapes: len(f.scrapes)}
			got.replicas, got.token = f.state()
			assert.Equal(t, tc.want, got)
			if got.token && !tc.err {
				assert.Positive(t, res.RequeueAfter)
			}
			if f.pod != nil && f.pod.Status.PodIP != "" {
				for _, addresses := range f.scrapes {
					assert.Contains(t, addresses, strandedPodIP, "the scrape includes the pod's own address")
				}
			}
			held := slices.ContainsFunc(drainEvents(r.Recorder.(*events.FakeRecorder)), func(e string) bool {
				return strings.HasPrefix(e, "Warning MemberOnLostNode") && strings.Contains(e, statefulSetPodName(f.member)) &&
					strings.Contains(e, valkeyNodePVCName(f.member)) && strings.Contains(e, "dead-node")
			})
			assert.Equal(t, tc.event, held)
		})
	}
}

type trackingAPIReader struct {
	client.Reader
	nodeGets, pvGets int
	nodeErr, pvErr   error
}

func (r *trackingAPIReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch obj.(type) {
	case *corev1.Node:
		r.nodeGets++
		if r.nodeErr != nil {
			return r.nodeErr
		}
	case *corev1.PersistentVolume:
		r.pvGets++
		if r.pvErr != nil {
			return r.pvErr
		}
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func newStrandedClusterReconciler(t *testing.T, replace bool, objs ...client.Object) (client.Client, *trackingAPIReader, *ValkeyClusterReconciler) {
	scheme := newStrandedTestScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}, &corev1.Node{}).
		WithObjects(objs...).
		Build()
	reader := &trackingAPIReader{Reader: c}
	return c, reader, &ValkeyClusterReconciler{Client: c, APIReader: reader, Scheme: scheme, Recorder: events.NewFakeRecorder(16), ReplaceStrandedMembers: replace}
}

func TestReconcileStrandedMembers(t *testing.T) {
	forbidden := func(kind, name string) error { return apierrors.NewForbidden(corev1.Resource(kind), name, nil) }
	// The zone is named like the lost Node, so only its key keeps the PV from counting as pinned.
	zonal := func(f *strandedFixture) { f.pv.Spec.NodeAffinity = pinnedTo(corev1.LabelTopologyZone, "dead-node") }
	pendingZonal := func(f *strandedFixture) {
		f.pod = pendingStrandedPod(f.member)
		zonal(f)
	}
	nodeReady := func(f *strandedFixture) { f.node.Status.Conditions[0].Status = corev1.ConditionTrue }
	for _, tc := range []struct {
		name             string
		ephemeral        bool
		flagOff          bool
		setup            func(*strandedFixture)
		state            *valkey.ClusterState
		nodeErr, pvErr   error
		token            string
		reason, message  string
		nodeGets, pvGets int
	}{
		{name: "marks a persistent member whose Node stayed not Ready past the pod's toleration", token: strandedToken, nodeGets: 1, pvGets: 1},
		{
			name: "reads nothing with the flag off and clears a stale condition", flagOff: true,
			setup: func(f *strandedFixture) {
				setCondition(f.cluster, valkeyiov1alpha1.ConditionMemberOnLostNode, valkeyiov1alpha1.ReasonMemberOwnsSlots, "stale", metav1.ConditionTrue)
			},
		},
		{name: "marks an ephemeral member without reading a PV", ephemeral: true, token: ephemeralToken, nodeGets: 1},
		{name: "waits for the pod's deletion deadline", setup: func(f *strandedFixture) { f.pod.DeletionTimestamp = &metav1.Time{Time: nowFn().Add(20 * time.Second)} }},
		{
			name: "waits out a Pending pod's first unreachable toleration",
			setup: func(f *strandedFixture) {
				ignored := corev1.Toleration{Key: corev1.TaintNodeUnreachable, Operator: corev1.TolerationOpEqual, Value: "ignored", Effect: corev1.TaintEffectNoExecute}
				f.pod = pendingStrandedPod(f.member, notReadyForever, unreachableFor(60), ignored)
				f.node.Status.Conditions[0].LastTransitionTime = metav1.NewTime(nowFn().Add(-30 * time.Second))
			},
			nodeGets: 1, pvGets: 1,
		},
		{
			name: "marks a Pending pod once that toleration has passed",
			setup: func(f *strandedFixture) {
				f.pod = pendingStrandedPod(f.member, notReadyForever, unreachableFor(60))
				f.node.Status.Conditions[0].LastTransitionTime = metav1.NewTime(nowFn().Add(-90 * time.Second))
			},
			token:    "pod=pod-uid-1,node=dead-node,pvc=pvc-uid-1,unreach=60,notready=inf",
			nodeGets: 1, pvGets: 1,
		},
		{
			name: "marks a Pending pod whose Node was deleted, whatever it tolerates",
			setup: func(f *strandedFixture) {
				f.pod = pendingStrandedPod(f.member, corev1.Toleration{Key: corev1.TaintNodeUnreachable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute})
				f.node = nil
			},
			token:    "pod=pod-uid-1,node=dead-node,pvc=pvc-uid-1,unreach=inf,notready=300",
			nodeGets: 1, pvGets: 1,
		},
		{
			name: "reads nothing for a Pending pod whose PVC names no selected node",
			setup: func(f *strandedFixture) {
				f.pod = pendingStrandedPod(f.member)
				delete(f.pvc.Annotations, annSelectedNode)
				f.pv.Spec.NodeAffinity = pinnedTo("csi.example.com/node", "i-0123456789abcdef0")
			},
		},
		{
			name: "leaves a pod alone whose wildcard toleration has no seconds",
			setup: func(f *strandedFixture) {
				f.pod.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
				f.node.Status.Conditions[0].LastTransitionTime = metav1.NewTime(nowFn().Add(-2 * time.Hour))
			},
			nodeGets: 1,
		},
		{
			name: "reports a Pending pod's zonal PV once its selected node is deleted",
			setup: func(f *strandedFixture) {
				pendingZonal(f)
				f.node = nil
			},
			reason: valkeyiov1alpha1.ReasonVolumeNotNodeLocal, message: "is not pinned", nodeGets: 1, pvGets: 1,
		},
		{
			name: "stays quiet about a Pending pod's zonal PV while its selected node is Ready",
			setup: func(f *strandedFixture) {
				pendingZonal(f)
				nodeReady(f)
			},
			nodeGets: 1, pvGets: 1,
		},
		{
			name: "reports a Pending pod's zonal PV as NodeLookupForbidden when its selected node cannot be read", setup: pendingZonal,
			nodeErr: forbidden("nodes", "dead-node"), reason: valkeyiov1alpha1.ReasonNodeLookupForbidden, message: "cannot inspect Node", nodeGets: 1, pvGets: 1,
		},
		{
			name: "judges a Node whose Ready is False by the not-ready toleration",
			setup: func(f *strandedFixture) {
				f.pod.Spec.Tolerations = []corev1.Toleration{notReadyForever, unreachableFor(60)}
				f.node.Status.Conditions[0].Status = corev1.ConditionFalse
			},
			nodeGets: 1,
		},
		{
			name: "leaves a pod alone through a NotReady blip under the default toleration",
			setup: func(f *strandedFixture) {
				f.node.Status.Conditions[0] = corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(nowFn().Add(-15 * time.Second))}
			},
			nodeGets: 1,
		},
		{
			name: "marks a member at once on an out-of-service Node",
			setup: func(f *strandedFixture) {
				f.node.Status.Conditions[0].LastTransitionTime = metav1.NewTime(nowFn().Add(-5 * time.Second))
				f.node.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeOutOfService, Value: "nodeshutdown", Effect: corev1.TaintEffectNoExecute}}
			},
			token: strandedToken, nodeGets: 1, pvGets: 1,
		},
		{name: "does not count a Node without a Ready condition as lost", setup: func(f *strandedFixture) { f.node.Status.Conditions = nil }, nodeGets: 1},
		{
			name: "blocks a shard without a reachable primary",
			state: func() *valkey.ClusterState {
				r0 := &valkey.NodeState{Id: "r0", Address: testPrimaryIP}
				r0.SetClusterNodesForTesting("r0 10.0.0.1:6379@16379 myself,slave p0 0 0 1 connected\n" +
					"p0 10.0.0.5:6379@16379 master,fail - 0 0 1 disconnected 0-16383\n" + failedMemberLine)
				return &valkey.ClusterState{Shards: []*valkey.ShardState{{Id: "s0", Nodes: []*valkey.NodeState{r0}}}}
			}(),
			reason: valkeyiov1alpha1.ReasonMemberOwnsSlots, message: "no reachable slot-owning primary", nodeGets: 1, pvGets: 1,
		},
		{
			name: "blocks a member a peer lists with slots under its hostname, in IP mode too",
			setup: func(f *strandedFixture) {
				f.member.Spec.PreferredEndpointType = valkeyiov1alpha1.PreferredEndpointTypeIP
			},
			state:  scrapedState("p1 :0@0,valkey-c-0-1-0.valkey-c.ns.svc.cluster.local,human-name master,fail,noaddr - 0 0 2 disconnected 8192-16383"),
			reason: valkeyiov1alpha1.ReasonMemberOwnsSlots, message: "member still owns slots", nodeGets: 1, pvGets: 1,
		},
		{name: "blocks a zonal PV on a lost Node", setup: zonal, reason: valkeyiov1alpha1.ReasonVolumeNotNodeLocal, message: "is not pinned", nodeGets: 1, pvGets: 1},
		{
			name: "reads no PV for a pod terminating on a Ready Node",
			setup: func(f *strandedFixture) {
				zonal(f)
				nodeReady(f)
			},
			nodeGets: 1,
		},
		{name: "does not replace a member without a bound PVC as ephemeral", setup: func(f *strandedFixture) { f.pvc.Status.Phase = corev1.ClaimLost }, nodeGets: 1},
		{name: "ignores a pod its StatefulSet does not control", setup: func(f *strandedFixture) { f.pod.OwnerReferences = nil }},
		{
			name: "reports NodeLookupForbidden when the PV cannot be read", pvErr: forbidden("persistentvolumes", "pv-1"),
			reason: valkeyiov1alpha1.ReasonNodeLookupForbidden, message: "cannot inspect PersistentVolume", nodeGets: 1, pvGets: 1,
		},
		{
			name: "reports NodeLookupForbidden when the Node cannot be read", nodeErr: forbidden("nodes", "dead-node"),
			reason: valkeyiov1alpha1.ReasonNodeLookupForbidden, message: "cannot inspect Node", nodeGets: 1,
		},
		{name: "waits while Valkey still reaches the member", state: answeringState(), nodeGets: 1, pvGets: 1},
		{
			name: "waits while the member answered before a later command failed",
			state: func() *valkey.ClusterState {
				state := scrapedState(failedMemberLine)
				state.NoteIncompleteForTesting(strandedPodIP, "r1", "CLUSTER INFO")
				return state
			}(),
			nodeGets: 1, pvGets: 1,
		},
		{name: "waits while a peer flags the member only fail?", state: scrapedState("r1 10.0.0.2:6379@16379 slave,fail? p0 0 0 1 connected"), nodeGets: 1, pvGets: 1},
		{name: "waits until every scraped peer flags a Terminating member fail", state: scrapedState(), nodeGets: 1, pvGets: 1},
		{
			name: "blocks a PV whose affinity lists two nodes",
			setup: func(f *strandedFixture) {
				f.pv.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0].Values = []string{"dead-node", "other-node"}
			},
			reason: valkeyiov1alpha1.ReasonVolumeNotNodeLocal, message: "is not pinned", nodeGets: 1, pvGets: 1,
		},
		{
			name: "blocks a PV with a second node selector term",
			setup: func(f *strandedFixture) {
				terms := &f.pv.Spec.NodeAffinity.Required.NodeSelectorTerms
				*terms = append(*terms, pinnedTo("openebs.io/nodename", "other-node").Required.NodeSelectorTerms...)
			},
			reason: valkeyiov1alpha1.ReasonVolumeNotNodeLocal, message: "is not pinned", nodeGets: 1, pvGets: 1,
		},
		{
			name: "blocks an NFS PV even with single-node affinity",
			setup: func(f *strandedFixture) {
				f.pv.Spec.PersistentVolumeSource = corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: "nfs.example.com", Path: "/exports/valkey"}}
				f.pv.Spec.NodeAffinity = pinnedTo(corev1.LabelHostname, "dead-node")
			},
			reason: valkeyiov1alpha1.ReasonVolumeNotNodeLocal, message: "is not pinned", nodeGets: 1, pvGets: 1,
		},
		{
			name:   "blocks while a slot owner has neither address nor hostname",
			state:  scrapedState(failedMemberLine, "mystery :0@0 master,fail,noaddr - 0 0 2 disconnected 8192-16383"),
			reason: valkeyiov1alpha1.ReasonMemberOwnsSlots, message: "unidentifiable slot owner", nodeGets: 1, pvGets: 1,
		},
		{
			name:  "blocks a Pending pod, which has no IP, while slots have no owner",
			setup: func(f *strandedFixture) { f.pod = pendingStrandedPod(f.member) },
			state: func() *valkey.ClusterState {
				p0 := &valkey.NodeState{Id: "p0", Address: testPrimaryIP}
				p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" + failedMemberLine)
				return &valkey.ClusterState{Shards: []*valkey.ShardState{{
					Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{p0},
				}}}
			}(),
			reason: valkeyiov1alpha1.ReasonMemberOwnsSlots, message: "unassigned slots", nodeGets: 1, pvGets: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrandedFixture(t, !tc.ephemeral)
			if tc.setup != nil {
				tc.setup(f)
			}
			c, reader, r := newStrandedClusterReconciler(t, !tc.flagOff, f.objects()...)
			reader.nodeErr, reader.pvErr = tc.nodeErr, tc.pvErr
			state := tc.state
			if state == nil {
				state = scrapedState(failedMemberLine)
			}
			nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*f.primary, *f.member}}

			triggered, err := r.reconcileStrandedMembers(context.Background(), f.cluster, nodes, state)
			require.NoError(t, err)
			vn := &valkeyiov1alpha1.ValkeyNode{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(f.member), vn))
			assert.Equal(t, tc.token, vn.Annotations[replaceStrandedAnnotation])
			assert.Equal(t, tc.token != "", triggered)
			assert.Equal(t, [2]int{tc.nodeGets, tc.pvGets}, [2]int{reader.nodeGets, reader.pvGets}, "Node and PV reads")
			emitted := drainEvents(r.Recorder.(*events.FakeRecorder))
			cond := meta.FindStatusCondition(f.cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
			if tc.reason == "" {
				assert.Nil(t, cond)
			} else if assert.NotNil(t, cond) {
				assert.Equal(t, tc.reason, cond.Reason)
				assert.Contains(t, cond.Message, "c-0-1 on node dead-node: ")
				assert.Contains(t, cond.Message, tc.message)
				assert.Contains(t, emitted, "Warning MemberOnLostNode "+cond.Message)
			}
			if tc.token != "" {
				want := "Replacing stranded member c-0-1 (pod valkey-c-0-1-0) on lost node dead-node; shard 0 primary is p0 (10.0.0.1)"
				if !tc.ephemeral {
					want = strings.Replace(want, "(pod valkey-c-0-1-0)", "(pod valkey-c-0-1-0, pvc valkey-c-0-1-data, pv pv-1)", 1)
				}
				assert.Contains(t, emitted, "Warning MemberReplacedOnLostNode "+want)
			}
		})
	}
}

func TestReconcileStrandedMembersReplacesOnePerShard(t *testing.T) {
	f := newStrandedFixture(t, false)
	f.cluster.Spec.Shards, f.cluster.Spec.ReplicasPerShard = 2, ptr.To[int32](2)
	earlier := "pod=earlier-pass,node=dead-node,unreach=300,notready=300"
	objs := []client.Object{f.cluster, f.node}
	cached := &valkeyiov1alpha1.ValkeyNodeList{}
	var replicas []string
	for shard := range 2 {
		for index := range 3 {
			ip := fmt.Sprintf("10.0.%d.%d", shard, index+1)
			vn := f.valkeyNode(strconv.Itoa(shard), strconv.Itoa(index), ip)
			cached.Items = append(cached.Items, *vn.DeepCopy())
			if vn.Name == "c-0-1" {
				// An earlier pass marked it; the cached list the reconcile is handed has not seen that.
				vn.Annotations = map[string]string{replaceStrandedAnnotation: earlier}
			}
			if index > 0 {
				objs = append(objs, terminatingPod(vn, types.UID("pod-"+vn.Name), ip))
				replicas = append(replicas, fmt.Sprintf("r%d%d %s:6379@16379 slave,fail p%d 0 0 1 disconnected", shard, index, ip, shard))
			}
			objs = append(objs, vn)
		}
	}
	p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
	p0.SetClusterNodesForTesting(strings.Join(append([]string{
		"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191",
		"p1 10.0.1.1:6379@16379 master - 0 0 1 connected 8192-16383",
	}, replicas...), "\n"))
	p1 := &valkey.NodeState{Id: "p1", Address: "10.0.1.1"}
	p1.SetClusterNodesForTesting(strings.Join(append([]string{
		"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
		"p1 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 8192-16383",
	}, replicas...), "\n"))
	state := &valkey.ClusterState{Shards: []*valkey.ShardState{
		{Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{p0}},
		{Id: "s1", PrimaryId: "p1", Slots: []valkey.SlotsRange{{Start: 8192, End: 16383}}, Nodes: []*valkey.NodeState{p1}},
	}}

	c, _, r := newStrandedClusterReconciler(t, true, objs...)
	triggered, err := r.reconcileStrandedMembers(context.Background(), f.cluster, cached, state)
	require.NoError(t, err)
	assert.True(t, triggered)
	token := func(name string) string {
		vn := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: name}, vn))
		return vn.Annotations[replaceStrandedAnnotation]
	}
	assert.Equal(t, earlier, token("c-0-1"))
	assert.Empty(t, token("c-0-2"), "shard 0 already has a replacement in flight")
	assert.Equal(t, "pod=pod-c-1-1,node=dead-node,unreach=300,notready=300", token("c-1-1"), "shard 1 proceeds in parallel")
	assert.Empty(t, token("c-1-2"), "one replacement per shard at a time")
}

func TestValkeyClusterReconcileReplacesStrandedMember(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%t", paused), func(t *testing.T) {
			f := newStrandedFixture(t, true)
			if paused {
				f.cluster.Annotations = map[string]string{valkeyiov1alpha1.AnnotationPauseReconciliation: "true"}
			}
			c, reader, r := newStrandedClusterReconciler(t, true, f.objects()...)
			r.ValkeyClients = NewClientProvider(c, c, nil)
			r.clusterStateFunc = func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
				return scrapedState(failedMemberLine)
			}
			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.cluster)})
			require.NoError(t, err)
			assert.Positive(t, res.RequeueAfter)
			vn := &valkeyiov1alpha1.ValkeyNode{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(f.member), vn))
			want, reads := strandedToken, [2]int{1, 1}
			if paused {
				want, reads = "", [2]int{}
			}
			assert.Equal(t, want, vn.Annotations[replaceStrandedAnnotation])
			assert.Equal(t, reads, [2]int{reader.nodeGets, reader.pvGets})
		})
	}
}

func TestStrandedTolerationsAndToken(t *testing.T) {
	wildcard := corev1.Toleration{Operator: corev1.TolerationOpExists}
	for _, tc := range []struct {
		name        string
		tolerations []corev1.Toleration
		want        string
	}{
		{"a wildcard without seconds listed first tolerates forever", []corev1.Toleration{wildcard, unreachableFor(60)}, "inf"},
		{"the first of two finite matches wins", []corev1.Toleration{unreachableFor(600), unreachableFor(60)}, "600"},
		{"a finite match listed before a wildcard wins", []corev1.Toleration{unreachableFor(60), wildcard}, "60"},
		{"a toleration for another taint is skipped", []corev1.Toleration{notReadyForever, unreachableFor(60)}, "60"},
		{"no match falls back to the default", nil, "300"},
		{"oversized seconds clamp instead of overflowing", []corev1.Toleration{unreachableFor(maxTolerationSeconds + 100)}, strconv.FormatInt(maxTolerationSeconds, 10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unreach, _ := nodeLossTolerations(context.Background(), &corev1.Pod{Spec: corev1.PodSpec{Tolerations: tc.tolerations}})
			assert.Equal(t, tc.want, unreach)
		})
	}

	wait, ok := tolerationSeconds("9223372037")
	assert.True(t, ok)
	assert.Equal(t, time.Duration(maxTolerationSeconds)*time.Second, wait, "token seconds clamp too")
	for _, raw := range []string{"pvc=pvc-uid-only", "pod=pod-uid-only"} {
		_, ok := parseReplaceStrandedToken(raw)
		assert.False(t, ok, "%q lacks the pod or the node", raw)
	}
}
