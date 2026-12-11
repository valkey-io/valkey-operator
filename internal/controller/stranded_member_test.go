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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newStrandedTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func stsOwnerRef(stsName string) []metav1.OwnerReference {
	ctrlTrue := true
	return []metav1.OwnerReference{{
		APIVersion: appsv1.SchemeGroupVersion.String(),
		Kind:       "StatefulSet",
		Name:       stsName,
		UID:        types.UID("uid-" + stsName),
		Controller: &ctrlTrue,
	}}
}

const testPrimaryIP = "10.0.0.1"

func formatReplaceStrandedToken(podUID types.UID, nodeName string, pvcUID types.UID) string {
	def := nodeLossToleration{known: true, wait: defaultNodeUnreachableToleration}
	return formatReplaceStrandedTokenWithTolerations(podUID, nodeName, pvcUID, def, def)
}

func newDeadReplicaClusterState(deadReplicaIP string) *valkey.ClusterState {
	p0 := &valkey.NodeState{Id: "p0", Address: testPrimaryIP}
	lines := "p0 " + testPrimaryIP + ":6379@16379 myself,master - 0 0 1 connected 0-16383\n"
	if deadReplicaIP != "" {
		lines += "r1 " + deadReplicaIP + ":6379@16379 slave,fail p0 0 0 1 disconnected\n"
	}
	p0.SetClusterNodesForTesting(lines)
	return &valkey.ClusterState{
		Shards: []*valkey.ShardState{{
			Id:        "s0",
			PrimaryId: "p0",
			Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
			Nodes:     []*valkey.NodeState{p0},
		}},
	}
}

func newTestPrimaryValkeyNode(cluster *valkeyiov1alpha1.ValkeyCluster) *valkeyiov1alpha1.ValkeyNode {
	ctrlTrue := true
	return &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cluster.Name + "-0-0",
			Namespace: cluster.Namespace,
			UID:       "vn-primary-uid",
			Labels: map[string]string{
				LabelCluster:    cluster.Name,
				LabelShardIndex: "0",
				LabelNodeIndex:  "0",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: valkeyiov1alpha1.GroupVersion.String(),
				Kind:       "ValkeyCluster",
				Name:       cluster.Name,
				UID:        cluster.UID,
				Controller: &ctrlTrue,
			}},
		},
		Status: valkeyiov1alpha1.ValkeyNodeStatus{
			Conditions: []metav1.Condition{readyCondition(metav1.ConditionTrue)},
			PodIP:      testPrimaryIP,
		},
	}
}

func TestValkeyNodeReconcilerReplaceStrandedPersistent(t *testing.T) {
	ctx := context.Background()
	scheme := newStrandedTestScheme(t)

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
	}
	primaryVN := newTestPrimaryValkeyNode(cluster)
	ctrlTrue := true
	sc := "openebs-lvmpv"
	node := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "c-0-1",
			Namespace: "ns",
			UID:       "vn-uid",
			Labels: map[string]string{
				LabelCluster:    "c",
				LabelShardIndex: "0",
				LabelNodeIndex:  "1",
			},
			Annotations: map[string]string{
				replaceStrandedAnnotation: formatReplaceStrandedToken("pod-uid-1", "dead-node", "pvc-uid-1"),
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: valkeyiov1alpha1.GroupVersion.String(),
				Kind:       "ValkeyCluster",
				Name:       cluster.Name,
				UID:        cluster.UID,
				Controller: &ctrlTrue,
			}},
		},
		Spec: valkeyiov1alpha1.ValkeyNodeSpec{
			Image:            "valkey/valkey:9.1.2",
			WorkloadType:     valkeyiov1alpha1.WorkloadTypeStatefulSet,
			WorkloadRevision: "old-rev-not-matching-desired", // simulates a deferred pod-template roll
			Persistence: &valkeyiov1alpha1.PersistenceSpec{
				Size:             resource.MustParse("10Gi"),
				StorageClassName: &sc,
				ReclaimPolicy:    valkeyiov1alpha1.PersistenceReclaimPolicyRetain,
			},
		},
		Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
	}

	replicasOne := int32(1)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 1},
		Spec: appsv1.StatefulSetSpec{
			Replicas:    &replicasOne,
			ServiceName: "valkey-c",
			Selector:    &metav1.LabelSelector{MatchLabels: valkeyNodeLabels(node)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: valkeyNodeLabels(node)},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "server", Image: "valkey/valkey:9.0.0"}},
				},
			},
		},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 1},
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "valkey-c-0-1-data",
			Namespace:  "ns",
			UID:        "pvc-uid-1",
			Finalizers: []string{"kubernetes.io/pvc-protection"},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &sc,
			VolumeName:       "pv-1",
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}

	now := metav1.Now()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "valkey-c-0-1-0",
			Namespace:         "ns",
			UID:               "pod-uid-1",
			Labels:            valkeyNodeLabels(node),
			OwnerReferences:   stsOwnerRef(sts.Name),
			DeletionTimestamp: &now,
			Finalizers:        []string{"test/hold"},
		},
		Spec:   corev1.PodSpec{NodeName: "dead-node"},
		Status: corev1.PodStatus{PodIP: "10.0.0.2"},
	}

	var deletedPVCUID types.UID
	var deletedPVCRV string
	var deletedPodUID types.UID
	var deletedPodRV string
	var deletedPodGrace *int64

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(node, sts).
		WithObjects(cluster, primaryVN, node, sts, pvc, pod).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				err := cl.Patch(ctx, obj, patch, opts...)
				// Simulate Kubernetes incrementing Generation when STS spec changes.
				if err == nil {
					if s, ok := obj.(*appsv1.StatefulSet); ok {
						s.Generation++
						_ = cl.Update(ctx, s)
					}
				}
				return err
			},
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				delOpts := &client.DeleteOptions{}
				for _, o := range opts {
					o.ApplyToDelete(delOpts)
				}
				switch obj.(type) {
				case *corev1.PersistentVolumeClaim:
					if delOpts.Preconditions != nil {
						if delOpts.Preconditions.UID != nil {
							deletedPVCUID = *delOpts.Preconditions.UID
						}
						if delOpts.Preconditions.ResourceVersion != nil {
							deletedPVCRV = *delOpts.Preconditions.ResourceVersion
						}
					}
				case *corev1.Pod:
					if delOpts.Preconditions != nil {
						if delOpts.Preconditions.UID != nil {
							deletedPodUID = *delOpts.Preconditions.UID
						}
						if delOpts.Preconditions.ResourceVersion != nil {
							deletedPodRV = *delOpts.Preconditions.ResourceVersion
						}
					}
					deletedPodGrace = delOpts.GracePeriodSeconds
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	r := &ValkeyNodeReconciler{
		Client:                 c,
		APIReader:              c,
		Scheme:                 scheme,
		Recorder:               events.NewFakeRecorder(16),
		ReplaceStrandedMembers: true,
		strandedClusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyCluster, []string) (*valkey.ClusterState, error) {
			return newDeadReplicaClusterState("10.0.0.2"), nil
		},
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}

	// Pass 1: scales StatefulSet to 0 before touching PVC or Pod.
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)

	gotSTS := &appsv1.StatefulSet{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
	require.NotNil(t, gotSTS.Spec.Replicas)
	assert.Equal(t, int32(0), *gotSTS.Spec.Replicas)
	assert.Equal(t, int64(2), gotSTS.Generation)
	assert.Empty(t, deletedPVCUID, "must not delete PVC before STS is scaled to 0")
	assert.Empty(t, deletedPodUID, "must not delete Pod before STS is scaled to 0")

	// Pass 2 (ObservedGeneration still 1 < Generation 2): must keep waiting so
	// the StatefulSet controller cannot race and recreate a pod against the PVC.
	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	assert.Empty(t, deletedPVCUID, "must wait for STS ObservedGeneration >= Generation before deleting PVC")
	assert.Empty(t, deletedPodUID, "must wait for STS ObservedGeneration >= Generation before deleting Pod")

	// Simulate StatefulSet controller observing Generation 2.
	gotSTS.Status.ObservedGeneration = gotSTS.Generation
	require.NoError(t, c.Status().Update(ctx, gotSTS))

	// Pass 3: force-deletes Pod (grace=0, UID+RV preconditions) and deletes PVC (UID+RV preconditions).
	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	assert.Equal(t, types.UID("pvc-uid-1"), deletedPVCUID)
	assert.NotEmpty(t, deletedPVCRV, "PVC delete must pass ResourceVersion precondition")
	assert.Equal(t, types.UID("pod-uid-1"), deletedPodUID)
	assert.NotEmpty(t, deletedPodRV, "Pod delete must pass ResourceVersion precondition")
	require.NotNil(t, deletedPodGrace)
	assert.Equal(t, int64(0), *deletedPodGrace)

	// Annotation must remain while PVC is still terminating (pvc-protection finalizer).
	gotNode := &valkeyiov1alpha1.ValkeyNode{}
	require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
	assert.NotEmpty(t, gotNode.Annotations[replaceStrandedAnnotation])

	// Simulate Kubernetes removing finalizers once the force-deleted pod disappears.
	currentPod := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), currentPod))
	currentPod.Finalizers = nil
	require.NoError(t, c.Update(ctx, currentPod))

	currentPVC := &corev1.PersistentVolumeClaim{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc), currentPVC))
	currentPVC.Finalizers = nil
	require.NoError(t, c.Update(ctx, currentPVC))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{})))

	// Pass 4: PVC is gone -> recreates fresh PVC, restores STS replicas to 1 (without applying
	// the unauthorized template roll), and clears the replace annotation.
	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)

	recreatedPVC := &corev1.PersistentVolumeClaim{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc), recreatedPVC))
	assert.NotEqual(t, types.UID("pvc-uid-1"), recreatedPVC.UID)

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
	require.NotNil(t, gotSTS.Spec.Replicas)
	assert.Equal(t, int32(1), *gotSTS.Spec.Replicas)
	assert.Equal(t, "valkey/valkey:9.0.0", gotSTS.Spec.Template.Spec.Containers[0].Image,
		"restoring STS replicas must not bypass WorkloadRevision roll gating")

	require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
	assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
}

func TestValkeyNodeReconcilerReplaceStrandedEphemeralAndStaleUID(t *testing.T) {
	ctx := context.Background()
	scheme := newStrandedTestScheme(t)

	ctrlTrue := true
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
	}

	t.Run("ephemeral StatefulSet pod (empty default workloadType) is force-deleted directly without scaling STS to 0", func(t *testing.T) {
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c-0-1",
				Namespace: "ns",
				UID:       "vn-uid",
				Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{
					replaceStrandedAnnotation: formatReplaceStrandedToken("pod-eph-1", "dead-node", ""),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: "", // defaults to StatefulSet
			},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
		}
		primaryVN := newTestPrimaryValkeyNode(cluster)
		replicasOne := int32(1)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1"},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicasOne},
		}
		now := metav1.Now()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "valkey-c-0-1-0",
				Namespace:         "ns",
				UID:               "pod-eph-1",
				Labels:            valkeyNodeLabels(node),
				OwnerReferences:   stsOwnerRef(sts.Name),
				DeletionTimestamp: &now,
				Finalizers:        []string{"test/hold"},
			},
			Status: corev1.PodStatus{PodIP: "10.0.0.2"},
		}

		var deletedPodUID types.UID
		var deletedPodRV string
		var deletedPodGrace *int64
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node).
			WithObjects(cluster, primaryVN, node, sts, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					delOpts := &client.DeleteOptions{}
					for _, o := range opts {
						o.ApplyToDelete(delOpts)
					}
					if _, ok := obj.(*corev1.Pod); ok {
						if delOpts.Preconditions != nil {
							if delOpts.Preconditions.UID != nil {
								deletedPodUID = *delOpts.Preconditions.UID
							}
							if delOpts.Preconditions.ResourceVersion != nil {
								deletedPodRV = *delOpts.Preconditions.ResourceVersion
							}
						}
						deletedPodGrace = delOpts.GracePeriodSeconds
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()

		r := &ValkeyNodeReconciler{
			Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			strandedClusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyCluster, []string) (*valkey.ClusterState, error) {
				return newDeadReplicaClusterState("10.0.0.2"), nil
			},
		}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		// Pass 1: force-deletes pod and keeps annotation while pod is still in cache.
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Positive(t, res.RequeueAfter)

		assert.Equal(t, types.UID("pod-eph-1"), deletedPodUID)
		assert.NotEmpty(t, deletedPodRV, "ephemeral pod delete must pass ResourceVersion precondition")
		require.NotNil(t, deletedPodGrace)
		assert.Equal(t, int64(0), *deletedPodGrace)

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas, "ephemeral replacement must not scale STS to 0")

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotEmpty(t, gotNode.Annotations[replaceStrandedAnnotation], "annotation stays until pod disappears from cache")

		// Simulate Kubernetes removing the force-deleted pod from etcd/cache.
		currentPod := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), currentPod))
		currentPod.Finalizers = nil
		require.NoError(t, c.Update(ctx, currentPod))

		// Pass 2: pod is gone -> annotation clears.
		res, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Positive(t, res.RequeueAfter)
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})

	t.Run("recovered Pending pod keeping the same UID aborts, restores STS=1, and clears annotation", func(t *testing.T) {
		sc := "openebs-lvmpv"
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c-0-1",
				Namespace: "ns",
				UID:       "vn-uid",
				Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{
					replaceStrandedAnnotation: formatReplaceStrandedToken("same-pod-uid", "recovered-node", "pvc-uid-1"),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size:             resource.MustParse("10Gi"),
					StorageClassName: &sc,
				},
			},
		}
		// Simulate Pass 1 already scaled STS to 0 before the node recovered and
		// kube-scheduler bound the same Pending pod onto it.
		replicasZero := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicasZero},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 1},
		}
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-data", Namespace: "ns", UID: "pvc-uid-1"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		// Same UID, no DeletionTimestamp, now bound to the recovered node.
		scheduledPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "valkey-c-0-1-0",
				Namespace:       "ns",
				UID:             "same-pod-uid",
				Labels:          valkeyNodeLabels(node),
				OwnerReferences: stsOwnerRef(sts.Name),
			},
			Spec:   corev1.PodSpec{NodeName: "recovered-node"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}

		deletes := 0
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			WithObjects(cluster, node, sts, pvc, scheduledPod).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()

		r := &ValkeyNodeReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Zero(t, deletes, "must not delete PVC or pod when a previously Pending pod scheduled onto a recovered node")

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas, "abort path must restore STS replicas from 0 back to 1")

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})

	t.Run("malformed tokens missing pod or node are rejected", func(t *testing.T) {
		_, ok := parseReplaceStrandedToken("pvc=pvc-uid-only")
		assert.False(t, ok, "token without pod UID must be rejected")
		_, ok = parseReplaceStrandedToken("pod=pod-uid-only")
		assert.False(t, ok, "token without node name must be rejected")
	})

	t.Run("flag off on ValkeyNodeReconciler stops in-flight replacement, restores STS=1, and clears annotation", func(t *testing.T) {
		sc := "openebs-lvmpv"
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c-0-1",
				Namespace: "ns",
				UID:       "vn-uid",
				Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{
					replaceStrandedAnnotation: formatReplaceStrandedToken("pod-uid-1", "dead-node", "pvc-uid-1"),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence:  &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc},
			},
		}
		replicasZero := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicasZero},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
		}
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-data", Namespace: "ns", UID: "pvc-uid-1"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		deletes := 0
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			WithObjects(cluster, node, sts, pvc).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()

		r := &ValkeyNodeReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: false}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Zero(t, deletes, "must not delete PVC or pod when --replace-stranded-members is false")

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas)

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})

	t.Run("node returning Ready before PVC delete aborts uncached, restores STS=1, and clears annotation", func(t *testing.T) {
		sc := "openebs-lvmpv"
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c-0-1",
				Namespace: "ns",
				UID:       "vn-uid",
				Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{
					replaceStrandedAnnotation: formatReplaceStrandedToken("pod-pending-1", "recovered-node", "pvc-uid-1"),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence:  &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc},
			},
		}
		replicasZero := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicasZero},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
		}
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-data", Namespace: "ns", UID: "pvc-uid-1"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		// Pod is still Pending (not yet scheduled), but its Node just came back Ready=True!
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "valkey-c-0-1-0",
				Namespace:       "ns",
				UID:             "pod-pending-1",
				Labels:          valkeyNodeLabels(node),
				OwnerReferences: stsOwnerRef(sts.Name),
			},
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		}
		recoveredNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "recovered-node"},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		}
		deletes := 0
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			WithObjects(cluster, node, sts, pvc, pod, recoveredNode).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()

		r := &ValkeyNodeReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Zero(t, deletes, "must abort PVC/pod delete when uncached Node re-check shows Ready=True")

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas)

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})

	t.Run("concurrently scheduled Pending pod conflicts on ResourceVersion precondition, preserves PVC, re-reads current pod, and aborts", func(t *testing.T) {
		sc := "openebs-lvmpv"
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c-0-1",
				Namespace: "ns",
				UID:       "vn-uid",
				Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{
					replaceStrandedAnnotation: formatReplaceStrandedToken("pod-pending-1", "dead-node", "pvc-uid-1"),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence:  &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc},
			},
		}
		replicasZero := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicasZero},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
		}
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-data", Namespace: "ns", UID: "pvc-uid-1"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "valkey-c-0-1-0",
				Namespace:       "ns",
				UID:             "pod-pending-1",
				ResourceVersion: "100",
				Labels:          valkeyNodeLabels(node),
				OwnerReferences: stsOwnerRef(sts.Name),
			},
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		}

		primaryVN := newTestPrimaryValkeyNode(cluster)
		pvcDeletes := 0
		podDeleteAttempts := 0
		var seenPodRV string
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			WithObjects(cluster, primaryVN, node, sts, pvc, pod). // no dead-node object -> NotFound
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					delOpts := &client.DeleteOptions{}
					for _, o := range opts {
						o.ApplyToDelete(delOpts)
					}
					switch target := obj.(type) {
					case *corev1.PersistentVolumeClaim:
						pvcDeletes++
					case *corev1.Pod:
						podDeleteAttempts++
						require.NotNil(t, delOpts.Preconditions)
						require.NotNil(t, delOpts.Preconditions.UID)
						require.NotNil(t, delOpts.Preconditions.ResourceVersion)
						assert.Equal(t, types.UID("pod-pending-1"), *delOpts.Preconditions.UID)
						assert.Equal(t, "100", *delOpts.Preconditions.ResourceVersion, "must pass the pre-binding ResourceVersion")
						seenPodRV = *delOpts.Preconditions.ResourceVersion
						// Simulate kube-scheduler concurrently binding the Pending pod onto a
						// healthy node (same UID, new ResourceVersion), then delegate DELETE
						// to the fake client so its real ResourceVersion precondition rejects it.
						current := &corev1.Pod{}
						require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(target), current))
						current.Spec.NodeName = "healthy-node"
						current.Status.Phase = corev1.PodRunning
						require.NoError(t, cl.Update(ctx, current))
						return cl.Delete(ctx, obj, opts...)
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()

		r := &ValkeyNodeReconciler{
			Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			strandedClusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyCluster, []string) (*valkey.ClusterState, error) {
				return newDeadReplicaClusterState(""), nil
			},
		}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}

		// Pass 1: pod Delete conflicts on ResourceVersion -> requeues without touching PVC.
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Positive(t, res.RequeueAfter)
		assert.Equal(t, 1, podDeleteAttempts)
		assert.NotEmpty(t, seenPodRV)
		assert.Zero(t, pvcDeletes, "must not delete PVC when pod delete hits 409 Conflict")

		// Pass 2: re-reads current pod (now bound to healthy-node) -> aborts, restores STS=1, clears annotation.
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 1, podDeleteAttempts, "must not retry pod delete after re-reading scheduled pod")
		assert.Zero(t, pvcDeletes, "PVC must survive untouched after pod recovery")

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas)

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})

	for _, phase := range []corev1.PodPhase{corev1.PodRunning, corev1.PodPending} {
		t.Run("stale pod UID on a recovered "+string(phase)+" pod aborts with zero deletes and clears annotation", func(t *testing.T) {
			sc := "openebs-lvmpv"
			node := &valkeyiov1alpha1.ValkeyNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "c-0-1",
					Namespace: "ns",
					UID:       "vn-uid",
					Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
					Annotations: map[string]string{
						replaceStrandedAnnotation: formatReplaceStrandedToken("old-pod-uid", "dead-node", "pvc-uid-1"),
					},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: valkeyiov1alpha1.GroupVersion.String(),
						Kind:       "ValkeyCluster",
						Name:       cluster.Name,
						UID:        cluster.UID,
						Controller: &ctrlTrue,
					}},
				},
				Spec: valkeyiov1alpha1.ValkeyNodeSpec{
					Image:        "valkey/valkey:9.1.2",
					WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
					Persistence: &valkeyiov1alpha1.PersistenceSpec{
						Size:             resource.MustParse("10Gi"),
						StorageClassName: &sc,
					},
				},
			}
			replicasOne := int32(1)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1"},
				Spec:       appsv1.StatefulSetSpec{Replicas: &replicasOne},
			}
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-data", Namespace: "ns", UID: "pvc-uid-1"},
				Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}
			recoveredPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "valkey-c-0-1-0",
					Namespace:       "ns",
					UID:             "new-pod-uid",
					Labels:          valkeyNodeLabels(node),
					OwnerReferences: stsOwnerRef(sts.Name),
				},
				Status: corev1.PodStatus{Phase: phase},
			}

			deletes := 0
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(node).
				WithObjects(cluster, node, sts, pvc, recoveredPod).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deletes++
						return cl.Delete(ctx, obj, opts...)
					},
				}).
				Build()

			r := &ValkeyNodeReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Zero(t, deletes, "must not delete anything when pod already recovered under a new UID")

			gotSTS := &appsv1.StatefulSet{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
			assert.Equal(t, int32(1), *gotSTS.Spec.Replicas)

			gotNode := &valkeyiov1alpha1.ValkeyNode{}
			require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
			assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
		})
	}
}

func TestStrandedReplacementRechecksBeforeEachDelete(t *testing.T) {
	ctx := context.Background()
	scheme := newStrandedTestScheme(t)
	ctrlTrue := true
	sc := "openebs-lvmpv"
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
	}
	newNode := func(token string, persistent bool) *valkeyiov1alpha1.ValkeyNode {
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "c-0-1",
				Namespace:   "ns",
				UID:         "vn-uid",
				Labels:      map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{replaceStrandedAnnotation: token},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
			},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
		}
		if persistent {
			node.Spec.Persistence = &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc}
		}
		return node
	}
	newSTS := func(replicas int32) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
		}
	}
	newPod := func(node *valkeyiov1alpha1.ValkeyNode, nodeName string) *corev1.Pod {
		now := metav1.Now()
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "valkey-c-0-1-0",
				Namespace:         "ns",
				UID:               "pod-uid-1",
				Labels:            valkeyNodeLabels(node),
				OwnerReferences:   stsOwnerRef("valkey-c-0-1"),
				DeletionTimestamp: &now,
				Finalizers:        []string{"test/hold"},
			},
			Spec:   corev1.PodSpec{NodeName: nodeName},
			Status: corev1.PodStatus{PodIP: "10.0.0.2"},
		}
	}
	newPVC := func(deleting bool) *corev1.PersistentVolumeClaim {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-data", Namespace: "ns", UID: "pvc-uid-1"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		if deleting {
			now := metav1.Now()
			pvc.DeletionTimestamp = &now
			pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}
		}
		return pvc
	}
	newK8sNode := func(name string, ready corev1.ConditionStatus) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
				Type:               corev1.NodeReady,
				Status:             ready,
				LastTransitionTime: metav1.NewTime(nowFn().Add(-10 * time.Minute)),
			}}},
		}
	}
	answeringReplicaState := func() *valkey.ClusterState {
		state := newDeadReplicaClusterState("10.0.0.2")
		r1 := &valkey.NodeState{Id: "r1", Address: "10.0.0.2"}
		r1.SetClusterNodesForTesting("r1 10.0.0.2:6379@16379 myself,slave p0 0 0 1 connected\n")
		state.Shards[0].Nodes = append(state.Shards[0].Nodes, r1)
		return state
	}
	type deleteCounts struct{ pods, pvcs int }
	countDeletes := func(counts *deleteCounts) interceptor.Funcs {
		return interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				switch obj.(type) {
				case *corev1.Pod:
					counts.pods++
				case *corev1.PersistentVolumeClaim:
					counts.pvcs++
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}
	}

	t.Run("ephemeral pod is not force-deleted when its Node recovers during the Valkey scrape", func(t *testing.T) {
		node := newNode(formatReplaceStrandedToken("pod-uid-1", "flaky-node", ""), false)
		flaky := newK8sNode("flaky-node", corev1.ConditionUnknown)
		var counts deleteCounts
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, flaky).
			WithObjects(cluster, newTestPrimaryValkeyNode(cluster), node, newSTS(1), newPod(node, "flaky-node"), flaky).
			WithInterceptorFuncs(countDeletes(&counts)).
			Build()
		r := &ValkeyNodeReconciler{
			Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			strandedClusterStateFunc: func(ctx context.Context, _ *valkeyiov1alpha1.ValkeyCluster, _ []string) (*valkey.ClusterState, error) {
				// The scrape waits on the stranded member's address while the Node comes back.
				n := &corev1.Node{}
				require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "flaky-node"}, n))
				n.Status.Conditions[0].Status = corev1.ConditionTrue
				require.NoError(t, c.Status().Update(ctx, n))
				return newDeadReplicaClusterState("10.0.0.2"), nil
			},
		}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Zero(t, counts.pods, "must re-read the Node after the scrape and keep a pod whose Node recovered")

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})

	for _, tc := range []struct {
		name          string
		k8sNode       *corev1.Node // nil: the Node was deleted
		state         func() *valkey.ClusterState
		wantPodDelete bool
	}{
		{"the Node and Valkey still confirm it", nil, func() *valkey.ClusterState { return newDeadReplicaClusterState("10.0.0.2") }, true},
		{"its Node recovered", newK8sNode("dead-node", corev1.ConditionTrue), func() *valkey.ClusterState { return newDeadReplicaClusterState("10.0.0.2") }, false},
		{"its Valkey process answers the scrape", nil, answeringReplicaState, false},
	} {
		t.Run("pod whose PVC is already deleting is force-deleted only when "+tc.name, func(t *testing.T) {
			node := newNode(formatReplaceStrandedToken("pod-uid-1", "dead-node", "pvc-uid-1"), true)
			sts := newSTS(0)
			objs := []client.Object{cluster, newTestPrimaryValkeyNode(cluster), node, sts, newPVC(true), newPod(node, "dead-node")}
			if tc.k8sNode != nil {
				objs = append(objs, tc.k8sNode)
			}
			var counts deleteCounts
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(node, sts).
				WithObjects(objs...).
				WithInterceptorFuncs(countDeletes(&counts)).
				Build()
			rec := events.NewFakeRecorder(8)
			r := &ValkeyNodeReconciler{
				Client: c, APIReader: c, Scheme: scheme, Recorder: rec, ReplaceStrandedMembers: true,
				strandedClusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyCluster, []string) (*valkey.ClusterState, error) {
					return tc.state(), nil
				},
			}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
			res, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Positive(t, res.RequeueAfter)
			assert.Zero(t, counts.pvcs, "a PVC that is already deleting gets no second delete")
			if tc.wantPodDelete {
				assert.Equal(t, 1, counts.pods)
				assert.Empty(t, rec.Events, "a pod that is force-deleted is not held")
			} else {
				assert.Zero(t, counts.pods, "must not force-delete the pod when a re-check fails")
				select {
				case ev := <-rec.Events:
					assert.Contains(t, ev, "Warning MemberOnLostNode")
					assert.Contains(t, ev, "valkey-c-0-1-0")
					assert.Contains(t, ev, "valkey-c-0-1-data")
					assert.Contains(t, ev, "dead-node")
				default:
					t.Fatal("expected a MemberOnLostNode warning event saying why the StatefulSet is held at 0")
				}
			}

			gotSTS := &appsv1.StatefulSet{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
			assert.Equal(t, int32(0), *gotSTS.Spec.Replicas, "replicas stay at 0 while the old PVC is deleting")

			gotNode := &valkeyiov1alpha1.ValkeyNode{}
			require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
			assert.Contains(t, gotNode.Annotations, replaceStrandedAnnotation)
		})
	}

	t.Run("PVC is kept when the shard primary stops answering between the pod delete and the PVC delete", func(t *testing.T) {
		node := newNode(formatReplaceStrandedToken("pod-uid-1", "dead-node", "pvc-uid-1"), true)
		sts := newSTS(0)
		var counts deleteCounts
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			WithObjects(cluster, newTestPrimaryValkeyNode(cluster), node, sts, newPVC(false), newPod(node, "dead-node")).
			WithInterceptorFuncs(countDeletes(&counts)).
			Build()
		scrapes := 0
		r := &ValkeyNodeReconciler{
			Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			strandedClusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyCluster, []string) (*valkey.ClusterState, error) {
				scrapes++
				if scrapes == 1 {
					return newDeadReplicaClusterState("10.0.0.2"), nil
				}
				state := &valkey.ClusterState{}
				state.NoteIncompleteForTesting(testPrimaryIP, "", valkey.FailedConnection)
				return state, nil
			},
		}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 1, counts.pods)
		assert.Equal(t, 2, scrapes, "must scrape again after the pod delete")
		assert.Zero(t, counts.pvcs, "must keep the PVC once the shard has no reachable primary")

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas)

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})

	t.Run("PVC is not deleted while the cache has not seen the StatefulSet yet", func(t *testing.T) {
		node := newNode(formatReplaceStrandedToken("pod-uid-1", "dead-node", "pvc-uid-1"), true)
		// The StatefulSet was just created with one replica: the API has it,
		// the informer cache does not yet.
		sts := newSTS(1)
		sts.Generation, sts.Status.ObservedGeneration = 1, 1
		var counts deleteCounts
		cached := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node).
			WithObjects(cluster, newTestPrimaryValkeyNode(cluster), node, newPVC(false)).
			WithInterceptorFuncs(countDeletes(&counts)).
			Build()
		current := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(cluster, newTestPrimaryValkeyNode(cluster), node, newPVC(false), sts).
			Build()
		r := &ValkeyNodeReconciler{
			Client: cached, APIReader: current, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			strandedClusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyCluster, []string) (*valkey.ClusterState, error) {
				return newDeadReplicaClusterState("10.0.0.2"), nil
			},
		}
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		require.NoError(t, err)
		assert.Positive(t, res.RequeueAfter)
		assert.Zero(t, counts.pvcs, "must wait for the StatefulSet the API reports instead of reading the cache's absence as gone")
		assert.Zero(t, counts.pods)
	})

	t.Run("abort restores one replica while the cache has not seen the scale-down", func(t *testing.T) {
		node := newNode(formatReplaceStrandedToken("pod-uid-1", "dead-node", "pvc-uid-1"), true)
		// The last pass scaled the StatefulSet to 0, and the Pending pod has
		// since been scheduled onto a healthy node.
		sts := newSTS(0)
		pod := newPod(node, "healthy-node")
		pod.DeletionTimestamp, pod.Finalizers = nil, nil
		var counts deleteCounts
		current := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			WithObjects(cluster, node, sts, newPVC(false), pod).
			WithInterceptorFuncs(countDeletes(&counts)).
			Build()
		// The informer cache still holds the StatefulSet at one replica.
		cached := interceptor.NewClient(current, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := cl.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if s, ok := obj.(*appsv1.StatefulSet); ok {
					one := int32(1)
					s.Spec.Replicas = &one
				}
				return nil
			},
		})
		r := &ValkeyNodeReconciler{
			Client: cached, APIReader: current, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Zero(t, counts.pods)
		assert.Zero(t, counts.pvcs)

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, current.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas, "must restore the replica the API holds at 0, not trust the cache's stale count")

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, current.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})
}

func TestStrandedNodeLossTolerationUsesFirstMatch(t *testing.T) {
	ctx := context.Background()
	unreachable := func(secs int64) corev1.Toleration {
		return corev1.Toleration{
			Key:               corev1.TaintNodeUnreachable,
			Operator:          corev1.TolerationOpExists,
			Effect:            corev1.TaintEffectNoExecute,
			TolerationSeconds: &secs,
		}
	}
	wildcard := corev1.Toleration{Operator: corev1.TolerationOpExists}
	notReadyForever := corev1.Toleration{Key: corev1.TaintNodeNotReady, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute}
	for _, tc := range []struct {
		name        string
		tolerations []corev1.Toleration
		wantWait    time.Duration
		wantForever bool
	}{
		{"a wildcard without seconds listed first tolerates forever", []corev1.Toleration{wildcard, unreachable(60)}, 0, true},
		{"the first of two finite matches wins", []corev1.Toleration{unreachable(600), unreachable(60)}, 600 * time.Second, false},
		{"a finite match listed before a wildcard wins", []corev1.Toleration{unreachable(60), wildcard}, 60 * time.Second, false},
		{"a toleration for another taint is skipped", []corev1.Toleration{notReadyForever, unreachable(60)}, 60 * time.Second, false},
		{"no match falls back to the default", nil, defaultNodeUnreachableToleration, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{Tolerations: tc.tolerations}}
			wait, forever := podNodeLossToleration(ctx, pod, corev1.ConditionUnknown)
			assert.Equal(t, tc.wantForever, forever)
			assert.Equal(t, tc.wantWait, wait)
		})
	}
}

// trackingAPIReader wraps a client.Reader to count Node and PersistentVolume
// Get calls and optionally inject errors (such as 403 Forbidden).
type trackingAPIReader struct {
	client.Reader
	nodeGets int
	pvGets   int
	nodeErr  error
	pvErr    error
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

func newStrandedClusterFixture(t *testing.T, persistent bool, epType valkeyiov1alpha1.PreferredEndpointType) (
	*valkeyiov1alpha1.ValkeyCluster,
	*valkeyiov1alpha1.ValkeyNode,
	*valkeyiov1alpha1.ValkeyNode,
	*corev1.Pod,
	*corev1.PersistentVolumeClaim,
	*corev1.PersistentVolume,
	*corev1.Node,
) {
	t.Helper()
	ctrlTrue := true
	sc := "openebs-lvmpv"
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid", Generation: 1},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           1,
			ReplicasPerShard: 1,
			Image:            "valkey/valkey:9.1.2",
			WorkloadType:     valkeyiov1alpha1.WorkloadTypeStatefulSet,
		},
	}
	if persistent {
		cluster.Spec.Persistence = &valkeyiov1alpha1.PersistenceSpec{
			Size:             resource.MustParse("20Gi"),
			StorageClassName: &sc,
			ReclaimPolicy:    valkeyiov1alpha1.PersistenceReclaimPolicyRetain,
		}
	}
	if epType != "" {
		cluster.Spec.Networking = &valkeyiov1alpha1.NetworkingSpec{
			Discovery: &valkeyiov1alpha1.DiscoverySpec{PreferredEndpointType: epType},
		}
	}

	makeVN := func(name, shard, idx, podName, podIP string, ready bool) *valkeyiov1alpha1.ValkeyNode {
		vn := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "ns",
				UID:       types.UID("uid-" + name),
				Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: shard, LabelNodeIndex: idx},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:                 cluster.Spec.Image,
				WorkloadType:          valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence:           cluster.Spec.Persistence.DeepCopy(),
				PreferredEndpointType: epType,
			},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{
				PodName: podName,
				PodIP:   podIP,
			},
		}
		setNodeReady(vn, ready)
		return vn
	}

	vn0 := makeVN("c-0-0", "0", "0", "valkey-c-0-0-0", "10.0.0.1", true)
	vn1 := makeVN("c-0-1", "0", "1", "valkey-c-0-1-0", "10.0.0.2", false)

	delTime := metav1.NewTime(nowFn().Add(-2 * time.Minute))
	grace := int64(30)
	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "valkey-c-0-1-0",
			Namespace:         "ns",
			UID:               "pod-uid-1",
			Labels:            valkeyNodeLabels(vn1),
			OwnerReferences:   stsOwnerRef("valkey-c-0-1"),
			DeletionTimestamp: &delTime,
			Finalizers:        []string{"test/hold"},
		},
		Spec: corev1.PodSpec{
			NodeName:                      "dead-node-1",
			TerminationGracePeriodSeconds: &grace,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "10.0.0.2",
		},
	}

	var pvc1 *corev1.PersistentVolumeClaim
	var pv1 *corev1.PersistentVolume
	if persistent {
		pvc1 = &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valkey-c-0-1-data",
				Namespace: "ns",
				UID:       "pvc-uid-1",
				Annotations: map[string]string{
					annSelectedNode: "dead-node-1",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				StorageClassName: &sc,
				VolumeName:       "pv-1",
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		pv1 = &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-1"},
			Spec: corev1.PersistentVolumeSpec{
				StorageClassName: sc,
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver:       "local.csi.openebs.io",
						VolumeHandle: "pv-1",
					},
				},
				NodeAffinity: &corev1.VolumeNodeAffinity{
					Required: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      "openebs.io/nodename",
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"dead-node-1"},
							}},
						}},
					},
				},
			},
		}
	}

	k8sNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "dead-node-1"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{
				Type:               corev1.NodeReady,
				Status:             corev1.ConditionUnknown,
				LastTransitionTime: metav1.NewTime(nowFn().Add(-10 * time.Minute)),
			}},
		},
	}

	return cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode
}

func TestReconcileStrandedMembersFlagOffAndPersistentTrigger(t *testing.T) {
	ctx := context.Background()
	scheme := newStrandedTestScheme(t)

	healthyState := func() *valkey.ClusterState {
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
				"r1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected\n",
		)
		return &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id:        "s0",
				PrimaryId: "p0",
				Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes:     []*valkey.NodeState{p0},
			}},
		}
	}

	t.Run("flag off makes zero Node or PV API calls, clears stale MemberOnLostNode, and does not annotate", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		setCondition(cluster, valkeyiov1alpha1.ConditionMemberOnLostNode, valkeyiov1alpha1.ReasonMemberOwnsSlots, "stale", metav1.ConditionTrue)
		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}

		r := &ValkeyClusterReconciler{
			Client:                 baseClient,
			APIReader:              reader,
			Scheme:                 scheme,
			Recorder:               events.NewFakeRecorder(16),
			ReplaceStrandedMembers: false,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}
		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.False(t, triggered)
		assert.Zero(t, reader.nodeGets, "must not read Nodes when flag is off")
		assert.Zero(t, reader.pvGets, "must not read PVs when flag is off")
		assert.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode))

		gotVN := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(vn1), gotVN))
		assert.NotContains(t, gotVN.Annotations, replaceStrandedAnnotation)
	})

	t.Run("flag on triggers replacement for persistent Terminating pod with openebs.io/nodename and Retain policy", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		cluster.Spec.WorkloadType = "" // also exercises default empty WorkloadType -> StatefulSet
		vn1.Spec.WorkloadType = ""
		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}
		rec := events.NewFakeRecorder(16)

		r := &ValkeyClusterReconciler{
			Client:                 baseClient,
			APIReader:              reader,
			Scheme:                 scheme,
			Recorder:               rec,
			ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}
		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.True(t, triggered)
		assert.Equal(t, 1, reader.nodeGets)
		assert.Equal(t, 1, reader.pvGets)

		gotVN := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(vn1), gotVN))
		assert.Equal(t, formatReplaceStrandedToken("pod-uid-1", "dead-node-1", "pvc-uid-1"), gotVN.Annotations[replaceStrandedAnnotation])

		select {
		case ev := <-rec.Events:
			assert.Contains(t, ev, "MemberReplacedOnLostNode")
			assert.Contains(t, ev, "valkey-c-0-1-data")
			assert.Contains(t, ev, "pv-1")
			assert.Contains(t, ev, "dead-node-1")
			assert.Contains(t, ev, "p0")
		default:
			t.Fatal("expected MemberReplacedOnLostNode warning event")
		}
	})
}

func TestReconcileStrandedMembersEphemeralAndPending(t *testing.T) {
	ctx := context.Background()
	scheme := newStrandedTestScheme(t)

	healthyState := func() *valkey.ClusterState {
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
				"r1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected\n",
		)
		return &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id:        "s0",
				PrimaryId: "p0",
				Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes:     []*valkey.NodeState{p0},
			}},
		}
	}

	t.Run("ephemeral Terminating past grace on NotReady node writes pod-only token with 0 PV calls", func(t *testing.T) {
		cluster, vn0, vn1, pod1, _, _, k8sNode := newStrandedClusterFixture(t, false, "")
		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, k8sNode).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}

		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: reader, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}
		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.True(t, triggered)
		assert.Equal(t, 1, reader.nodeGets)
		assert.Zero(t, reader.pvGets)

		gotVN := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(vn1), gotVN))
		assert.Equal(t, formatReplaceStrandedToken("pod-uid-1", "dead-node-1", ""), gotVN.Annotations[replaceStrandedAnnotation])
	})

	t.Run("Terminating pod whose grace period has not expired makes 0 Node/PV calls", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		future := metav1.NewTime(nowFn().Add(20 * time.Second))
		pod1.DeletionTimestamp = &future

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}

		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: reader, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}
		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.False(t, triggered)
		assert.Zero(t, reader.nodeGets)
		assert.Zero(t, reader.pvGets)
	})

	makePendingPod := func(vn *valkeyiov1alpha1.ValkeyNode, tolerations ...corev1.Toleration) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "valkey-c-0-1-0",
				Namespace:       "ns",
				UID:             "pod-pending-1",
				Labels:          valkeyNodeLabels(vn),
				OwnerReferences: stsOwnerRef("valkey-c-0-1"),
			},
			Spec: corev1.PodSpec{Tolerations: tolerations},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{{
					Type:    corev1.PodScheduled,
					Status:  corev1.ConditionFalse,
					Reason:  corev1.PodReasonUnschedulable,
					Message: "0/3 nodes are available: 1 node(s) had untolerated taint {node.kubernetes.io/unreachable: }, 2 node(s) didn't match PersistentVolume's node affinity.",
				}},
			},
		}
	}

	t.Run("Pending pod respects unreachable toleration without being overridden by not-ready toleration", func(t *testing.T) {
		cluster, vn0, vn1, _, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		vn1.Status.PodIP = ""
		tol60 := int64(60)
		// Infinite not-ready toleration + 60s unreachable toleration + non-matching OpEqual value.
		pendingPod := makePendingPod(vn1,
			corev1.Toleration{Key: corev1.TaintNodeNotReady, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
			corev1.Toleration{Key: corev1.TaintNodeUnreachable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &tol60},
			corev1.Toleration{Key: corev1.TaintNodeUnreachable, Operator: corev1.TolerationOpEqual, Value: "ignored", Effect: corev1.TaintEffectNoExecute},
		)
		// Node is Ready=Unknown for 30s (< 60s unreachable toleration).
		k8sNode.Status.Conditions[0].LastTransitionTime = metav1.NewTime(nowFn().Add(-30 * time.Second))

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pendingPod, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.False(t, triggered, "must wait while Unknown duration is under 60s unreachable toleration")

		// At 90s (> 60s unreachable toleration), replacement triggers despite infinite not-ready toleration.
		k8sNode.Status.Conditions[0].LastTransitionTime = metav1.NewTime(nowFn().Add(-90 * time.Second))
		require.NoError(t, baseClient.Status().Update(ctx, k8sNode))
		triggered, err = r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.True(t, triggered)

		gotVN := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(vn1), gotVN))
		assert.Equal(t, formatReplaceStrandedTokenForPod(ctx, pendingPod, "dead-node-1", "pvc-uid-1"), gotVN.Annotations[replaceStrandedAnnotation])
		assert.Contains(t, gotVN.Annotations[replaceStrandedAnnotation], "unreach=60,notready=inf")
	})

	t.Run("Pending pod on deleted Node (NotFound) replaces immediately", func(t *testing.T) {
		cluster, vn0, vn1, _, pvc1, pv1, _ := newStrandedClusterFixture(t, true, "")
		vn1.Status.PodIP = ""
		pendingPod := makePendingPod(vn1, corev1.Toleration{
			Key:      corev1.TaintNodeUnreachable,
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		})

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pendingPod, pvc1, pv1). // no Node object -> NotFound
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.True(t, triggered)
	})

	t.Run("Pending pod with opaque CSI topology value (not matching selected-node or hostname) is never treated as a deleted node", func(t *testing.T) {
		cluster, vn0, vn1, _, pvc1, pv1, _ := newStrandedClusterFixture(t, true, "")
		vn1.Status.PodIP = ""
		delete(pvc1.Annotations, annSelectedNode)
		pv1.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0] = corev1.NodeSelectorRequirement{
			Key:      "csi.example.com/node",
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{"i-0123456789abcdef0"}, // opaque instance ID, not a K8s Node name
		}
		pendingPod := makePendingPod(vn1)

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pendingPod, pvc1, pv1).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: reader, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.False(t, triggered, "must not treat an opaque CSI topology value as a deleted K8s Node")
		assert.Zero(t, reader.nodeGets, "must not query Node for an unverified CSI topology value")
		assert.Zero(t, reader.pvGets, "must not query PV when PVC lacks a verified selected-node name")
		assert.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode))
	})

	t.Run("Pending pod with static local PV on kubernetes.io/hostname and no selected-node is never treated as a deleted node", func(t *testing.T) {
		cluster, vn0, vn1, _, pvc1, pv1, _ := newStrandedClusterFixture(t, true, "")
		vn1.Status.PodIP = ""
		delete(pvc1.Annotations, annSelectedNode)
		// Node metadata.name is "node-abc-123" while its kubernetes.io/hostname
		// label is "worker-short-name"; looking up Get(Node{"worker-short-name"})
		// would return 404 even though the real Node is healthy.
		pv1.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0] = corev1.NodeSelectorRequirement{
			Key:      corev1.LabelHostname,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{"worker-short-name"},
		}
		healthyNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "node-abc-123",
				Labels: map[string]string{corev1.LabelHostname: "worker-short-name"},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		}
		pendingPod := makePendingPod(vn1)

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pendingPod, pvc1, pv1, healthyNode).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: reader, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.False(t, triggered, "must not treat an unverified kubernetes.io/hostname label as a deleted K8s Node")
		assert.Zero(t, reader.nodeGets, "must not look up an unverified hostname label as a Node name")
		assert.Zero(t, reader.pvGets, "must skip PV lookup without a verified node name")
		assert.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode))
	})

	t.Run("wildcard toleration prevents replacing pod on existing NotReady node", func(t *testing.T) {
		cluster, vn0, vn1, _, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		vn1.Status.PodIP = ""
		pendingPod := makePendingPod(vn1, corev1.Toleration{Operator: corev1.TolerationOpExists})
		k8sNode.Status.Conditions[0].LastTransitionTime = metav1.NewTime(nowFn().Add(-2 * time.Hour))

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pendingPod, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.False(t, triggered, "wildcard {Operator: Exists} with nil TolerationSeconds tolerates node loss forever")
	})

	for _, tc := range []struct {
		name       string
		nodeGone   bool
		nodeErr    error
		wantReason string
	}{
		{name: "is reported once its selected node is deleted", nodeGone: true, wantReason: valkeyiov1alpha1.ReasonVolumeNotNodeLocal},
		{name: "stays quiet while its selected node is Ready"},
		{
			name:       "reports NodeLookupForbidden when its selected node cannot be read",
			nodeErr:    apierrors.NewForbidden(corev1.Resource("nodes"), "dead-node-1", nil),
			wantReason: valkeyiov1alpha1.ReasonNodeLookupForbidden,
		},
	} {
		t.Run("Pending pod with a zonal PV "+tc.name, func(t *testing.T) {
			cluster, vn0, vn1, _, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
			vn1.Status.PodIP = ""
			pv1.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0] = corev1.NodeSelectorRequirement{
				Key:      corev1.LabelTopologyZone,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"us-west-2a"},
			}
			objs := []client.Object{cluster, vn0, vn1, makePendingPod(vn1), pvc1, pv1}
			if !tc.nodeGone {
				k8sNode.Status.Conditions[0].Status = corev1.ConditionTrue
				objs = append(objs, k8sNode)
			}
			baseClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(cluster, vn0, vn1).
				WithObjects(objs...).
				Build()
			rec := events.NewFakeRecorder(8)
			r := &ValkeyClusterReconciler{
				Client: baseClient, APIReader: &trackingAPIReader{Reader: baseClient, nodeErr: tc.nodeErr}, Scheme: scheme,
				Recorder: rec, ReplaceStrandedMembers: true,
			}
			nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

			triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
			require.NoError(t, err)
			assert.False(t, triggered, "a volume that is not node-local is never replaced")
			cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
			if tc.wantReason == "" {
				assert.Nil(t, cond, "an Unschedulable pod on a healthy node is a scheduling issue, not MemberOnLostNode")
				return
			}
			require.NotNil(t, cond)
			assert.Equal(t, tc.wantReason, cond.Reason)
			assert.Contains(t, cond.Message, "dead-node-1")
			select {
			case ev := <-rec.Events:
				assert.Contains(t, ev, "MemberOnLostNode")
				assert.Contains(t, ev, "dead-node-1")
			default:
				t.Fatal("expected MemberOnLostNode warning event")
			}
		})
	}

	t.Run("brief NotReady blip during routine pod termination does not wipe local PVC", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		k8sNode.Status.Conditions[0].Status = corev1.ConditionFalse
		// Node flipped Ready=False only 15s ago (< 300s toleration).
		k8sNode.Status.Conditions[0].LastTransitionTime = metav1.NewTime(nowFn().Add(-15 * time.Second))

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: reader, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.False(t, triggered, "must not replace a Terminating pod during a brief NotReady blip")
		assert.Zero(t, reader.pvGets)
	})

	t.Run("node tainted with node.kubernetes.io/out-of-service triggers replacement immediately", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		k8sNode.Status.Conditions[0].LastTransitionTime = metav1.NewTime(nowFn().Add(-5 * time.Second))
		k8sNode.Spec.Taints = []corev1.Taint{{
			Key:    corev1.TaintNodeOutOfService,
			Value:  "nodeshutdown",
			Effect: corev1.TaintEffectNoExecute,
		}}

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.True(t, triggered, "out-of-service taint must trigger without waiting for tolerationSeconds")
	})

	t.Run("node with no Ready condition is not treated as lost", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		k8sNode.Status.Conditions = nil

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, healthyState())
		require.NoError(t, err)
		assert.False(t, triggered)
	})
}

func TestReconcileStrandedMembersSafetyBlocksAndConditions(t *testing.T) {
	ctx := context.Background()
	scheme := newStrandedTestScheme(t)

	t.Run("blocks and sets MemberOnLostNode when shard has no reachable primary", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		r0 := &valkey.NodeState{Id: "r0", Address: "10.0.0.1"}
		r0.SetClusterNodesForTesting(
			"r0 10.0.0.1:6379@16379 myself,slave p1 0 0 1 connected\n" +
				"p1 10.0.0.2:6379@16379 master,fail? - 0 0 1 disconnected 0-16383\n",
		)
		orphanState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{Id: "s0", Nodes: []*valkey.NodeState{r0}}},
		}

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, orphanState)
		require.NoError(t, err)
		assert.False(t, triggered)

		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonMemberOwnsSlots, cond.Reason)
		assert.Contains(t, cond.Message, "dead-node-1")
	})

	t.Run("blocks when peer lists member as owning slots by announced hostname (even mid-roll to IP mode)", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, valkeyiov1alpha1.PreferredEndpointTypeIP)
		fqdn1 := "valkey-c-0-1-0.valkey-c.ns.svc.cluster.local"
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379,valkey-c-0-0-0.valkey-c.ns.svc.cluster.local myself,master - 0 0 1 connected 0-8191\n" +
				"p1 :0@0," + fqdn1 + ",human-name master,fail,noaddr - 0 0 2 disconnected 8192-16383\n",
		)
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}},
				Nodes: []*valkey.NodeState{p0},
			}},
		}

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, state)
		require.NoError(t, err)
		assert.False(t, triggered)
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
		require.NotNil(t, cond)
		assert.Equal(t, valkeyiov1alpha1.ReasonMemberOwnsSlots, cond.Reason)
		assert.Contains(t, cond.Message, "dead-node-1")
	})

	t.Run("blocks with node name when PV is zonal/network-attached on a dead node", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		pv1.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0] = corev1.NodeSelectorRequirement{
			Key:      corev1.LabelTopologyZone,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{"us-west-2a"},
		}
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0},
			}},
		}

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, state)
		require.NoError(t, err)
		assert.False(t, triggered)
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
		require.NotNil(t, cond)
		assert.Equal(t, valkeyiov1alpha1.ReasonVolumeNotNodeLocal, cond.Reason)
		assert.Contains(t, cond.Message, "dead-node-1")
	})

	t.Run("Terminating pod on a Ready node makes 0 PV calls and sets no MemberOnLostNode", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		k8sNode.Status.Conditions[0].Status = corev1.ConditionTrue
		pv1.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0] = corev1.NodeSelectorRequirement{
			Key:      corev1.LabelTopologyZone,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{"us-west-2a"},
		}
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0},
			}},
		}

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: reader, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, state)
		require.NoError(t, err)
		assert.False(t, triggered)
		assert.Equal(t, 1, reader.nodeGets)
		assert.Zero(t, reader.pvGets, "must check Node Ready before inspecting PV on Terminating pod")
		assert.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode))
	})

	t.Run("persistent Terminating pod with unbound PVC does not fall back to ephemeral force-delete", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		pvc1.Status.Phase = corev1.ClaimLost
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0},
			}},
		}

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, state)
		require.NoError(t, err)
		assert.False(t, triggered, "must not fall back to ephemeral replacement when PVC is not Bound")
	})

	t.Run("ignores non-StatefulSet-owned pod carrying matching labels", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, false, "")
		pod1.OwnerReferences = nil // rogue pod not controlled by valkey-c-0-1 StatefulSet
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0},
			}},
		}

		objs := []client.Object{cluster, vn0, vn1, pod1, k8sNode}
		if pvc1 != nil {
			objs = append(objs, pvc1, pv1)
		}
		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(objs...).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: reader, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, state)
		require.NoError(t, err)
		assert.False(t, triggered)
		assert.Zero(t, reader.nodeGets)
	})

	for _, forbiddenOn := range []string{"pv", "node"} {
		t.Run("degrades cleanly on 403 Forbidden from "+forbiddenOn+" lookup (namespace-scoped RBAC)", func(t *testing.T) {
			cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
			p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
			p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
			state := &valkey.ClusterState{
				Shards: []*valkey.ShardState{{
					Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes: []*valkey.NodeState{p0},
				}},
			}

			baseClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(cluster, vn0, vn1).
				WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
				Build()
			reader := &trackingAPIReader{Reader: baseClient}
			if forbiddenOn == "pv" {
				reader.pvErr = apierrors.NewForbidden(corev1.Resource("persistentvolumes"), "pv-1", nil)
			} else {
				reader.nodeErr = apierrors.NewForbidden(corev1.Resource("nodes"), "dead-node-1", nil)
			}
			r := &ValkeyClusterReconciler{
				Client: baseClient, APIReader: reader, Scheme: scheme,
				Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			}
			nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

			triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, state)
			require.NoError(t, err)
			assert.False(t, triggered)
			cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
			require.NotNil(t, cond)
			assert.Equal(t, valkeyiov1alpha1.ReasonNodeLookupForbidden, cond.Reason)
			assert.Contains(t, cond.Message, "dead-node-1")
		})
	}
}

func TestReconcileStrandedMembersOnePerShardParallelAcrossShards(t *testing.T) {
	ctx := context.Background()
	scheme := newStrandedTestScheme(t)
	ctrlTrue := true

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid", Generation: 1},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           2,
			ReplicasPerShard: 2,
			Image:            "valkey/valkey:9.1.2",
			WorkloadType:     valkeyiov1alpha1.WorkloadTypeStatefulSet,
		},
	}
	makeVN := func(name, shard, idx, podIP string, ready bool) *valkeyiov1alpha1.ValkeyNode {
		vn := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "ns",
				UID:       types.UID("uid-" + name),
				Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: shard, LabelNodeIndex: idx},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec:   valkeyiov1alpha1.ValkeyNodeSpec{Image: cluster.Spec.Image, WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodName: "valkey-" + name + "-0", PodIP: podIP},
		}
		setNodeReady(vn, ready)
		return vn
	}

	vn00 := makeVN("c-0-0", "0", "0", "10.0.0.1", true)
	vn01 := makeVN("c-0-1", "0", "1", "10.0.0.2", false)
	vn02 := makeVN("c-0-2", "0", "2", "10.0.0.3", false)
	vn10 := makeVN("c-1-0", "1", "0", "10.0.1.1", true)
	vn11 := makeVN("c-1-1", "1", "1", "10.0.1.2", false)
	vn12 := makeVN("c-1-2", "1", "2", "10.0.1.3", true)

	delTime := metav1.NewTime(nowFn().Add(-2 * time.Minute))
	makeDeadPod := func(vn *valkeyiov1alpha1.ValkeyNode, uid types.UID, nodeName string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "valkey-" + vn.Name + "-0",
				Namespace:         "ns",
				UID:               uid,
				Labels:            valkeyNodeLabels(vn),
				OwnerReferences:   stsOwnerRef("valkey-" + vn.Name),
				DeletionTimestamp: &delTime,
				Finalizers:        []string{"test/hold"},
			},
			Spec:   corev1.PodSpec{NodeName: nodeName},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: vn.Status.PodIP},
		}
	}

	p01 := makeDeadPod(vn01, "pod-01", "dead-node")
	p02 := makeDeadPod(vn02, "pod-02", "dead-node")
	p11 := makeDeadPod(vn11, "pod-11", "dead-node")

	deadNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "dead-node"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{
				Type:               corev1.NodeReady,
				Status:             corev1.ConditionUnknown,
				LastTransitionTime: metav1.NewTime(nowFn().Add(-10 * time.Minute)),
			}},
		},
	}

	p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
	p0.SetClusterNodesForTesting(
		"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
			"p1 10.0.1.1:6379@16379 master - 0 0 1 connected 8192-16383\n" +
			"r01 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected\n" +
			"r02 10.0.0.3:6379@16379 slave,fail p0 0 0 1 disconnected\n" +
			"r11 10.0.1.2:6379@16379 slave,fail p1 0 0 1 disconnected\n",
	)
	p1 := &valkey.NodeState{Id: "p1", Address: "10.0.1.1"}
	p1.SetClusterNodesForTesting(
		"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n" +
			"p1 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 8192-16383\n" +
			"r01 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected\n" +
			"r02 10.0.0.3:6379@16379 slave,fail p0 0 0 1 disconnected\n" +
			"r11 10.0.1.2:6379@16379 slave,fail p1 0 0 1 disconnected\n",
	)
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{p0}},
			{Id: "s1", PrimaryId: "p1", Slots: []valkey.SlotsRange{{Start: 8192, End: 16383}}, Nodes: []*valkey.NodeState{p1}},
		},
	}

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster, vn00, vn01, vn02, vn10, vn11, vn12).
		WithObjects(cluster, vn00, vn01, vn02, vn10, vn11, vn12, p01, p02, p11, deadNode).
		Build()

	r := &ValkeyClusterReconciler{
		Client: baseClient, APIReader: baseClient, Scheme: scheme,
		Recorder: events.NewFakeRecorder(16), ReplaceStrandedMembers: true,
	}
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn00, *vn01, *vn02, *vn10, *vn11, *vn12}}

	triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, state)
	require.NoError(t, err)
	assert.True(t, triggered)

	getAnn := func(vn *valkeyiov1alpha1.ValkeyNode) string {
		out := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(vn), out))
		return out.Annotations[replaceStrandedAnnotation]
	}

	assert.Equal(t, formatReplaceStrandedToken("pod-01", "dead-node", ""), getAnn(vn01), "first stranded member in shard 0 should be marked")
	assert.Empty(t, getAnn(vn02), "second stranded member in shard 0 must wait for the first (1-per-shard cap)")
	assert.Equal(t, formatReplaceStrandedToken("pod-11", "dead-node", ""), getAnn(vn11), "shard 1 should proceed in parallel with shard 0")
}

func TestValkeyClusterReconcilerStrandedMemberThroughReconcile(t *testing.T) {
	ctx := context.Background()
	scheme := newStrandedTestScheme(t)
	require.NoError(t, policyv1.AddToScheme(scheme))

	healthyState := func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
				"r1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected\n",
		)
		return &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0},
			}},
		}
	}

	t.Run("Reconcile triggers replacement and requeues when enabled", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}

		r := &ValkeyClusterReconciler{
			Client:                 baseClient,
			APIReader:              reader,
			Scheme:                 scheme,
			Recorder:               events.NewFakeRecorder(16),
			ValkeyClients:          NewClientProvider(baseClient, baseClient, nil),
			ReplaceStrandedMembers: true,
			clusterStateFunc:       healthyState,
		}

		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		require.NoError(t, err)
		assert.Positive(t, res.RequeueAfter)

		gotVN := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(vn1), gotVN))
		assert.Equal(t, formatReplaceStrandedToken("pod-uid-1", "dead-node-1", "pvc-uid-1"), gotVN.Annotations[replaceStrandedAnnotation])
	})

	t.Run("paused cluster makes zero Node/PV calls and triggers no replacement", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		cluster.Annotations = map[string]string{valkeyiov1alpha1.AnnotationPauseReconciliation: "true"}

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		reader := &trackingAPIReader{Reader: baseClient}

		r := &ValkeyClusterReconciler{
			Client:                 baseClient,
			APIReader:              reader,
			Scheme:                 scheme,
			Recorder:               events.NewFakeRecorder(16),
			ValkeyClients:          NewClientProvider(baseClient, baseClient, nil),
			ReplaceStrandedMembers: true,
			clusterStateFunc:       healthyState,
		}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		require.NoError(t, err)
		assert.Zero(t, reader.nodeGets)
		assert.Zero(t, reader.pvGets)

		gotVN := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(vn1), gotVN))
		assert.NotContains(t, gotVN.Annotations, replaceStrandedAnnotation)
	})
}

func TestStrandedMemberRequiresValkeyProcessUnreachableAndFailed(t *testing.T) {
	ctx := context.Background()
	scheme := newStrandedTestScheme(t)
	ctrlTrue := true

	t.Run("cluster side skips Terminating pod whose Valkey process still answers scrape (kubelet-only failure)", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
				"r1 10.0.0.2:6379@16379 slave p0 0 0 1 connected\n",
		)
		r1 := &valkey.NodeState{Id: "r1", Address: "10.0.0.2"}
		r1.SetClusterNodesForTesting(
			"r1 10.0.0.2:6379@16379 myself,slave p0 0 0 1 connected\n" +
				"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-16383\n",
		)
		observedState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0, r1},
			}},
		}

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, observedState)
		require.NoError(t, err)
		assert.False(t, triggered, "must not replace a member whose Valkey process is still reachable")
		assert.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode))
	})

	t.Run("cluster side skips Terminating pod whose Valkey process replied before a later command failed", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		// Peers flag the member fail, but its own address answered CLUSTER MYID
		// before CLUSTER INFO failed, so the scrape dropped it.
		state := newDeadReplicaClusterState("10.0.0.2")
		state.NoteIncompleteForTesting("10.0.0.2", "r1", "CLUSTER INFO")

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, state)
		require.NoError(t, err)
		assert.False(t, triggered, "must not replace a member whose process replied to the scrape")

		gotVN := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(vn1), gotVN))
		assert.NotContains(t, gotVN.Annotations, replaceStrandedAnnotation)
	})

	for _, flags := range []string{"slave", "slave,fail?"} {
		t.Run("cluster side skips Terminating pod when peer flags it "+flags+" instead of fail", func(t *testing.T) {
			cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
			p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
			p0.SetClusterNodesForTesting(
				"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
					"r1 10.0.0.2:6379@16379 " + flags + " p0 0 0 1 connected\n",
			)
			state := &valkey.ClusterState{
				Shards: []*valkey.ShardState{{
					Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes: []*valkey.NodeState{p0},
				}},
			}

			baseClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(cluster, vn0, vn1).
				WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
				Build()
			r := &ValkeyClusterReconciler{
				Client: baseClient, APIReader: baseClient, Scheme: scheme,
				Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			}
			nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

			triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, state)
			require.NoError(t, err)
			assert.False(t, triggered, "must wait until every scraped peer confirms fail (not %s)", flags)
		})
	}

	t.Run("node side aborts PVC and pod delete when Valkey scrape shows process still alive", func(t *testing.T) {
		sc := "openebs-lvmpv"
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
		}
		primaryVN := newTestPrimaryValkeyNode(cluster)
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c-0-1",
				Namespace: "ns",
				UID:       "vn-uid",
				Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{
					replaceStrandedAnnotation: formatReplaceStrandedToken("pod-uid-1", "dead-node", "pvc-uid-1"),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence:  &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc},
			},
			// Leave ValkeyNode.Status.PodIP empty so the assertion proves
			// confirmValkeyMemberStillDead appends pod.Status.PodIP directly.
		}
		replicasZero := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicasZero},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
		}
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-data", Namespace: "ns", UID: "pvc-uid-1"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		now := metav1.Now()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "valkey-c-0-1-0",
				Namespace:         "ns",
				UID:               "pod-uid-1",
				Labels:            valkeyNodeLabels(node),
				OwnerReferences:   stsOwnerRef(sts.Name),
				DeletionTimestamp: &now,
				Finalizers:        []string{"test/hold"},
			},
			Spec:   corev1.PodSpec{NodeName: "dead-node"},
			Status: corev1.PodStatus{PodIP: "10.0.0.2"},
		}

		deletes := 0
		var scrapedAddrs []string
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			WithObjects(cluster, primaryVN, node, sts, pvc, pod). // no dead-node -> NotFound
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()

		r := &ValkeyNodeReconciler{
			Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			strandedClusterStateFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyCluster, addresses []string) (*valkey.ClusterState, error) {
				scrapedAddrs = addresses
				p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
				p0.SetClusterNodesForTesting(
					"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
						"r1 10.0.0.2:6379@16379 slave p0 0 0 1 connected\n",
				)
				r1 := &valkey.NodeState{Id: "r1", Address: "10.0.0.2"}
				r1.SetClusterNodesForTesting("r1 10.0.0.2:6379@16379 myself,slave p0 0 0 1 connected\n")
				return &valkey.ClusterState{
					Shards: []*valkey.ShardState{{
						Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
						Nodes: []*valkey.NodeState{p0, r1},
					}},
				}, nil
			},
		}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Contains(t, scrapedAddrs, "10.0.0.2", "node-side verification must include stranded pod IP in scrape")
		assert.Zero(t, deletes, "must abort PVC/pod delete when the Valkey process is still running")

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas)

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})

	t.Run("finishStrandedPersistentReplacement re-checks Node uncached before force-deleting pod when PVC disappeared", func(t *testing.T) {
		sc := "openebs-lvmpv"
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
		}
		primaryVN := newTestPrimaryValkeyNode(cluster)
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c-0-1",
				Namespace: "ns",
				UID:       "vn-uid",
				Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{
					replaceStrandedAnnotation: formatReplaceStrandedToken("pod-uid-1", "recovered-node", "pvc-uid-1"),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence:  &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc},
			},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
		}
		replicasZero := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicasZero},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
		}
		now := metav1.Now()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "valkey-c-0-1-0",
				Namespace:         "ns",
				UID:               "pod-uid-1",
				Labels:            valkeyNodeLabels(node),
				OwnerReferences:   stsOwnerRef(sts.Name),
				DeletionTimestamp: &now,
				Finalizers:        []string{"test/hold"},
			},
			Spec:   corev1.PodSpec{NodeName: "recovered-node"},
			Status: corev1.PodStatus{PodIP: "10.0.0.2"},
		}
		recoveredNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "recovered-node"},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		}

		deletes := 0
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			// PVC intentionally absent (disappeared externally while node recovered).
			WithObjects(cluster, primaryVN, node, sts, pod, recoveredNode).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()

		r := &ValkeyNodeReconciler{
			Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			strandedClusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyCluster, []string) (*valkey.ClusterState, error) {
				return newDeadReplicaClusterState("10.0.0.2"), nil
			},
		}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Zero(t, deletes, "must not force-delete pod in finishStrandedPersistentReplacement when Node recovered")

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas)

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})

	t.Run("node side fails closed when Valkey client provider is unavailable", func(t *testing.T) {
		sc := "openebs-lvmpv"
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
		}
		primaryVN := newTestPrimaryValkeyNode(cluster)
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c-0-1",
				Namespace: "ns",
				UID:       "vn-uid",
				Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{
					replaceStrandedAnnotation: formatReplaceStrandedToken("pod-uid-1", "dead-node", "pvc-uid-1"),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence:  &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc},
			},
		}
		replicasZero := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicasZero},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
		}
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-data", Namespace: "ns", UID: "pvc-uid-1"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		deletes := 0
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			WithObjects(cluster, primaryVN, node, sts, pvc).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()

		r := &ValkeyNodeReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		require.Error(t, err)
		assert.Zero(t, deletes, "must fail closed and delete nothing when Valkey state cannot be verified")
	})

	t.Run("NFS PV with single-node hostname affinity is rejected as non-local", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		pv1.Spec.PersistentVolumeSource = corev1.PersistentVolumeSource{
			NFS: &corev1.NFSVolumeSource{Server: "nfs.example.com", Path: "/exports/valkey"},
		}
		pv1.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0] = corev1.NodeSelectorRequirement{
			Key:      corev1.LabelHostname,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{"dead-node-1"},
		}

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, newDeadReplicaClusterState("10.0.0.2"))
		require.NoError(t, err)
		assert.False(t, triggered, "must not delete an NFS PVC even when it has single-node affinity")
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
		require.NotNil(t, cond)
		assert.Equal(t, valkeyiov1alpha1.ReasonVolumeNotNodeLocal, cond.Reason)
	})

	t.Run("unidentifiable noaddr slot owner without hostname blocks replacement", func(t *testing.T) {
		cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode := newStrandedClusterFixture(t, true, "")
		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
				"mystery :0@0 master,fail,noaddr - 0 0 2 disconnected 8192-16383\n" +
				"r1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected\n",
		)
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}},
				Nodes: []*valkey.NodeState{p0},
			}},
		}

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1).
			WithObjects(cluster, vn0, vn1, pod1, pvc1, pv1, k8sNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, nodes, state)
		require.NoError(t, err)
		assert.False(t, triggered, "must block when an unidentifiable noaddr entry still owns slots")
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionMemberOnLostNode)
		require.NotNil(t, cond)
		assert.Equal(t, valkeyiov1alpha1.ReasonMemberOwnsSlots, cond.Reason)
	})

	t.Run("pod-less PVC replacement preserves token toleration: infinite toleration blocks while finite toleration finishes on NotReady node", func(t *testing.T) {
		sc := "openebs-lvmpv"
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
		}
		primaryVN := newTestPrimaryValkeyNode(cluster)
		makeObjects := func(token string) (*valkeyiov1alpha1.ValkeyNode, *appsv1.StatefulSet, *corev1.PersistentVolumeClaim, *corev1.Node) {
			node := &valkeyiov1alpha1.ValkeyNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "c-0-1",
					Namespace:   "ns",
					UID:         "vn-uid",
					Labels:      map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
					Annotations: map[string]string{replaceStrandedAnnotation: token},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: valkeyiov1alpha1.GroupVersion.String(),
						Kind:       "ValkeyCluster",
						Name:       cluster.Name,
						UID:        cluster.UID,
						Controller: &ctrlTrue,
					}},
				},
				Spec: valkeyiov1alpha1.ValkeyNodeSpec{
					Image:        "valkey/valkey:9.1.2",
					WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
					Persistence:  &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc},
				},
			}
			replicasZero := int32(0)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
				Spec:       appsv1.StatefulSetSpec{Replicas: &replicasZero},
				Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
			}
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-data", Namespace: "ns", UID: "pvc-uid-1"},
				Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}
			notReadyNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "notready-node"},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{
						Type:               corev1.NodeReady,
						Status:             corev1.ConditionUnknown,
						LastTransitionTime: metav1.NewTime(nowFn().Add(-10 * time.Minute)),
					}},
				},
			}
			return node, sts, pvc, notReadyNode
		}

		// Case 1: Original pod tolerated unreachable forever (unreach=inf); after
		// Pod delete and out-of-service taint removal, PVC delete must abort.
		infToken := formatReplaceStrandedTokenWithTolerations(
			"pod-uid-1", "notready-node", "pvc-uid-1",
			nodeLossToleration{known: true, toleratesForever: true},
			nodeLossToleration{known: true, wait: defaultNodeUnreachableToleration},
		)
		node, sts, pvc, notReadyNode := makeObjects(infToken)
		deletes := 0
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			WithObjects(cluster, primaryVN, node, sts, pvc, notReadyNode).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()
		r := &ValkeyNodeReconciler{
			Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			strandedClusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyCluster, []string) (*valkey.ClusterState, error) {
				return newDeadReplicaClusterState(""), nil
			},
		}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		require.NoError(t, err)
		assert.Zero(t, deletes, "unreach=inf must block PVC delete on NotReady node when out-of-service taint is absent")

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas)

		// Case 2: Pending pod vanished when STS scaled to 0, token carries finite
		// unreach=300, and Node is NotReady for 10m -> PVC deletion finishes.
		finiteToken := formatReplaceStrandedToken("pod-uid-1", "notready-node", "pvc-uid-1")
		node2, sts2, pvc2, notReadyNode2 := makeObjects(finiteToken)
		pvcDeletes := 0
		c2 := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node2, sts2).
			WithObjects(cluster, primaryVN, node2, sts2, pvc2, notReadyNode2).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						pvcDeletes++
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()
		r2 := &ValkeyNodeReconciler{
			Client: c2, APIReader: c2, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			strandedClusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyCluster, []string) (*valkey.ClusterState, error) {
				return newDeadReplicaClusterState(""), nil
			},
		}
		_, err = r2.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node2)})
		require.NoError(t, err)
		assert.Equal(t, 1, pvcDeletes, "Pending pod disappearing during STS=0 must still finish PVC replacement using token toleration")
	})

	t.Run("node recovering between Pod delete and PVC delete aborts and keeps PVC intact", func(t *testing.T) {
		sc := "openebs-lvmpv"
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
		}
		primaryVN := newTestPrimaryValkeyNode(cluster)
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "c-0-1",
				Namespace:   "ns",
				UID:         "vn-uid",
				Labels:      map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{replaceStrandedAnnotation: formatReplaceStrandedToken("pod-uid-1", "flaky-node", "pvc-uid-1")},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence:  &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc},
			},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
		}
		replicasZero := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicasZero},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
		}
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-data", Namespace: "ns", UID: "pvc-uid-1"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		now := metav1.Now()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "valkey-c-0-1-0",
				Namespace:         "ns",
				UID:               "pod-uid-1",
				Labels:            valkeyNodeLabels(node),
				OwnerReferences:   stsOwnerRef(sts.Name),
				DeletionTimestamp: &now,
				Finalizers:        []string{"test/hold"},
			},
			Spec:   corev1.PodSpec{NodeName: "flaky-node"},
			Status: corev1.PodStatus{PodIP: "10.0.0.2"},
		}
		flakyNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "flaky-node"},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionUnknown,
					LastTransitionTime: metav1.NewTime(nowFn().Add(-10 * time.Minute)),
				}},
			},
		}

		pvcDeletes := 0
		podDeletes := 0
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts, flakyNode).
			WithObjects(cluster, primaryVN, node, sts, pvc, pod, flakyNode).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					switch obj.(type) {
					case *corev1.Pod:
						podDeletes++
						// Node flips back to Ready right after Pod delete succeeds.
						n := &corev1.Node{}
						require.NoError(t, cl.Get(ctx, client.ObjectKey{Name: "flaky-node"}, n))
						n.Status.Conditions[0].Status = corev1.ConditionTrue
						require.NoError(t, cl.Status().Update(ctx, n))
					case *corev1.PersistentVolumeClaim:
						pvcDeletes++
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()

		r := &ValkeyNodeReconciler{
			Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
			strandedClusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyCluster, []string) (*valkey.ClusterState, error) {
				return newDeadReplicaClusterState("10.0.0.2"), nil
			},
		}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 1, podDeletes)
		assert.Zero(t, pvcDeletes, "must abort PVC delete when Node recovers after Pod delete")

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(1), *gotSTS.Spec.Replicas)

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.NotContains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})

	t.Run("stale cached ValkeyNode list still respects 1-per-shard cap via uncached ValkeyNode list", func(t *testing.T) {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid", Generation: 1},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: 2,
				Image:            "valkey/valkey:9.1.2",
				WorkloadType:     valkeyiov1alpha1.WorkloadTypeStatefulSet,
			},
		}
		makeVN := func(name, idx, podIP string, ready bool) *valkeyiov1alpha1.ValkeyNode {
			vn := &valkeyiov1alpha1.ValkeyNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: "ns",
					UID:       types.UID("uid-" + name),
					Labels:    map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: idx},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: valkeyiov1alpha1.GroupVersion.String(),
						Kind:       "ValkeyCluster",
						Name:       cluster.Name,
						UID:        cluster.UID,
						Controller: &ctrlTrue,
					}},
				},
				Spec:   valkeyiov1alpha1.ValkeyNodeSpec{Image: cluster.Spec.Image, WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet},
				Status: valkeyiov1alpha1.ValkeyNodeStatus{PodName: "valkey-" + name + "-0", PodIP: podIP},
			}
			setNodeReady(vn, ready)
			return vn
		}
		vn0 := makeVN("c-0-0", "0", "10.0.0.1", true)
		vn1Stale := makeVN("c-0-1", "1", "10.0.0.2", false)
		vn1Current := vn1Stale.DeepCopy()
		vn1Current.Annotations = map[string]string{
			replaceStrandedAnnotation: formatReplaceStrandedToken("pod-01", "dead-node", ""),
		}
		vn2 := makeVN("c-0-2", "2", "10.0.0.3", false)

		delTime := metav1.NewTime(nowFn().Add(-2 * time.Minute))
		makePod := func(vn *valkeyiov1alpha1.ValkeyNode, uid types.UID) *corev1.Pod {
			return &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "valkey-" + vn.Name + "-0",
					Namespace:         "ns",
					UID:               uid,
					Labels:            valkeyNodeLabels(vn),
					OwnerReferences:   stsOwnerRef("valkey-" + vn.Name),
					DeletionTimestamp: &delTime,
					Finalizers:        []string{"test/hold"},
				},
				Spec:   corev1.PodSpec{NodeName: "dead-node"},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: vn.Status.PodIP},
			}
		}
		p1 := makePod(vn1Stale, "pod-01")
		p2 := makePod(vn2, "pod-02")
		deadNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "dead-node"},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionUnknown,
					LastTransitionTime: metav1.NewTime(nowFn().Add(-10 * time.Minute)),
				}},
			},
		}

		p0 := &valkey.NodeState{Id: "p0", Address: "10.0.0.1"}
		p0.SetClusterNodesForTesting(
			"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
				"r1 10.0.0.2:6379@16379 slave,fail p0 0 0 1 disconnected\n" +
				"r2 10.0.0.3:6379@16379 slave,fail p0 0 0 1 disconnected\n",
		)
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{p0},
			}},
		}

		// The uncached APIReader sees vn1Current with replaceStrandedAnnotation already set,
		// while the stale cached slice passed to reconcileStrandedMembers omits it.
		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(cluster, vn0, vn1Current, vn2).
			WithObjects(cluster, vn0, vn1Current, vn2, p1, p2, deadNode).
			Build()
		r := &ValkeyClusterReconciler{
			Client: baseClient, APIReader: baseClient, Scheme: scheme,
			Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: true,
		}
		staleCachedNodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*vn0, *vn1Stale, *vn2}}

		triggered, err := r.reconcileStrandedMembers(ctx, cluster, staleCachedNodes, state)
		require.NoError(t, err)
		assert.False(t, triggered, "uncached ValkeyNode list must see vn1's active token and block vn2")

		gotVN2 := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(vn2), gotVN2))
		assert.NotContains(t, gotVN2.Annotations, replaceStrandedAnnotation)
	})

	t.Run("oversized toleration seconds clamp instead of overflowing negative", func(t *testing.T) {
		huge := maxTolerationSeconds + 100
		pod := &corev1.Pod{
			Spec: corev1.PodSpec{
				Tolerations: []corev1.Toleration{{
					Key:               corev1.TaintNodeUnreachable,
					Operator:          corev1.TolerationOpExists,
					Effect:            corev1.TaintEffectNoExecute,
					TolerationSeconds: &huge,
				}},
			},
		}
		wait, inf := podNodeLossToleration(ctx, pod, corev1.ConditionUnknown)
		assert.False(t, inf)
		assert.Equal(t, time.Duration(maxTolerationSeconds)*time.Second, wait)

		tol, ok := parseTolerationValue("9223372037")
		require.True(t, ok)
		assert.Equal(t, time.Duration(maxTolerationSeconds)*time.Second, tol.wait)
	})

	t.Run("flag off keeps STS at 0 while an already-deleting PVC is terminating", func(t *testing.T) {
		sc := "openebs-lvmpv"
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
		}
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "c-0-1",
				Namespace:   "ns",
				UID:         "vn-uid",
				Labels:      map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"},
				Annotations: map[string]string{replaceStrandedAnnotation: formatReplaceStrandedToken("pod-uid-1", "dead-node", "pvc-uid-1")},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyCluster",
					Name:       cluster.Name,
					UID:        cluster.UID,
					Controller: &ctrlTrue,
				}},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				Image:        "valkey/valkey:9.1.2",
				WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence:  &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi"), StorageClassName: &sc},
			},
		}
		replicasZero := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Namespace: "ns", UID: "uid-valkey-c-0-1", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicasZero},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2},
		}
		delTime := metav1.Now()
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "valkey-c-0-1-data",
				Namespace:         "ns",
				UID:               "pvc-uid-1",
				DeletionTimestamp: &delTime,
				Finalizers:        []string{"kubernetes.io/pvc-protection"},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		deletes := 0
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(node, sts).
			WithObjects(cluster, node, sts, pvc).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()

		r := &ValkeyNodeReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8), ReplaceStrandedMembers: false}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(node)}
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Positive(t, res.RequeueAfter)
		assert.Zero(t, deletes, "must not issue any delete when flag is off")

		gotSTS := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), gotSTS))
		assert.Equal(t, int32(0), *gotSTS.Spec.Replicas, "must keep STS=0 until terminating PVC disappears")

		gotNode := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, gotNode))
		assert.Contains(t, gotNode.Annotations, replaceStrandedAnnotation)
	})
}
