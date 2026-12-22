/*
Copyright 2025 Valkey Contributors.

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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// TestReplaceSupersededPodWhileSyncing covers the one case where a pod that is
// not Ready on a superseded revision must still be left alone: it is loading a
// dataset and will turn Ready on its own, after which the StatefulSet rolls it.
func TestReplaceSupersededPodWhileSyncing(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	node := newTestValkeyNode("c-0-0", "ns")
	node.Labels = map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "0"}
	// The status IP is stale: the pod has come back at another one.
	node.Status.PodIP = "10.0.0.1"

	ctrl := true
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-0", Namespace: "ns", UID: "sts-uid", Generation: 2},
		Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2, UpdateRevision: "new"},
	}
	labels := valkeyNodeLabels(node)
	labels[appsv1.StatefulSetRevisionLabel] = "old"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "valkey-c-0-0-0", Namespace: "ns", UID: "pod-uid", Labels: labels,
			OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: sts.Name, UID: sts.UID, Controller: &ctrl}},
		},
		Status: corev1.PodStatus{PodIP: "10.0.0.2", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}},
	}
	require.True(t, podSupersededAndStuck(pod, sts), "fixture must be a superseded, stuck pod")
	var probedIP string

	// newReconciler seeds the fake API with the pod in a given server
	// container state and answers INFO with the given result.
	newReconciler := func(info string, infoErr error, server corev1.ContainerState) (*ValkeyNodeReconciler, client.Client) {
		p := pod.DeepCopy()
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "server", State: server}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(p).Build()
		return &ValkeyNodeReconciler{
			Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8),
			nodeInfoFunc: func(_ context.Context, n *valkeyiov1alpha1.ValkeyNode) (string, error) {
				probedIP = n.Status.PodIP
				return info, infoErr
			},
		}, c
	}
	podExists := func(c client.Client) bool {
		err := c.Get(context.Background(), client.ObjectKeyFromObject(pod), &corev1.Pod{})
		return !apierrors.IsNotFound(err)
	}

	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	crashLooping := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	pullFailed := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}

	t.Run("loading an RDB is deferred, not deleted", func(t *testing.T) {
		r, c := newReconciler("# Persistence\r\nloading:1\r\n", nil, running)
		err := r.replaceSupersededPod(context.Background(), node, sts)
		assert.ErrorIs(t, err, errTransientRequeue)
		assert.True(t, podExists(c))
	})

	t.Run("receiving a sync from the primary is deferred, not deleted", func(t *testing.T) {
		r, c := newReconciler("# Replication\r\nmaster_sync_in_progress:1\r\n", nil, running)
		err := r.replaceSupersededPod(context.Background(), node, sts)
		assert.ErrorIs(t, err, errTransientRequeue)
		assert.True(t, podExists(c))
	})

	t.Run("a crash-looping container that cannot answer INFO is deleted", func(t *testing.T) {
		r, c := newReconciler("", errors.New("connection refused"), crashLooping)
		require.NoError(t, r.replaceSupersededPod(context.Background(), node, sts))
		assert.False(t, podExists(c))
	})

	t.Run("a container that never pulled is deleted", func(t *testing.T) {
		r, c := newReconciler("", errors.New("connection refused"), pullFailed)
		require.NoError(t, r.replaceSupersededPod(context.Background(), node, sts))
		assert.False(t, podExists(c))
	})

	t.Run("a running container that cannot answer INFO is deferred, not deleted", func(t *testing.T) {
		// The server is up but the read failed: state unknown, so wait.
		r, c := newReconciler("", errors.New("i/o timeout"), running)
		err := r.replaceSupersededPod(context.Background(), node, sts)
		assert.ErrorIs(t, err, errTransientRequeue)
		assert.True(t, podExists(c))
	})

	t.Run("a pod that answered and is not syncing is deleted", func(t *testing.T) {
		r, c := newReconciler("# Persistence\r\nloading:0\r\n", nil, running)
		require.NoError(t, r.replaceSupersededPod(context.Background(), node, sts))
		assert.False(t, podExists(c))
	})

	t.Run("INFO is read at the pod's current IP, not the stale status IP", func(t *testing.T) {
		// replaceSupersededPod runs before updateStatus refreshes Status.PodIP,
		// so it must probe the pod IP just read.
		r, _ := newReconciler("# Persistence\r\nloading:1\r\n", nil, running)
		err := r.replaceSupersededPod(context.Background(), node, sts)
		assert.ErrorIs(t, err, errTransientRequeue)
		assert.Equal(t, "10.0.0.2", probedIP)
		assert.Equal(t, "10.0.0.1", node.Status.PodIP, "the node itself is left untouched")
	})
}

// TestReconcileRefreshesStatusOnTransientRequeue verifies issue #764: when
// ValkeyNodeReconciler defers on errTransientRequeue (either from
// replaceSupersededPod while a superseded pod is syncing/unreachable or from a
// ConfigMap patch conflict), status.podIP, status.podName and status.role still
// refresh from the live pod while Ready stays False.
func TestReconcileRefreshesStatusOnTransientRequeue(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	newBaseFixture := func(t *testing.T) (*valkeyiov1alpha1.ValkeyCluster, *valkeyiov1alpha1.ValkeyNode, *corev1.ConfigMap, *appsv1.StatefulSet) {
		t.Helper()
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
		}
		node := newTestValkeyNode("c-0-1", "ns")
		node.UID = "node-uid"
		node.Generation = 2
		node.Labels = map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "1"}
		node.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: valkeyiov1alpha1.GroupVersion.String(),
			Kind:       "ValkeyCluster",
			Name:       cluster.Name,
			UID:        cluster.UID,
			Controller: new(true),
		}}
		node.Spec.SharedConfigMapName = "valkey-c"
		node.Spec.WorkloadType = valkeyiov1alpha1.WorkloadTypeStatefulSet
		node.Spec.Config = map[string]string{"maxmemory-policy": "allkeys-lru"}
		pinned := renderPinnedConfig(node)
		node.Spec.ConfigRevision = pinnedConfigRevision(pinned)
		node.Status.ObservedGeneration = 1
		node.Status.PodName = "valkey-c-0-1-0"
		node.Status.PodIP = "10.0.0.1"
		node.Status.Role = RoleReplica
		node.Status.ClusterNodeID = "old-node-id"
		node.Status.DataVolumeUID = "old-pod-uid"

		desiredSTS, err := buildValkeyNodeStatefulSet(node)
		require.NoError(t, err)
		node.Spec.WorkloadRevision = podTemplateRollHash(desiredSTS.Spec.Template)

		// Rebuild desiredSTS after setting WorkloadRevision (unchanged template).
		desiredSTS, err = buildValkeyNodeStatefulSet(node)
		require.NoError(t, err)
		desiredSTS.UID = "sts-uid"
		desiredSTS.Generation = 2
		desiredSTS.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: valkeyiov1alpha1.GroupVersion.String(),
			Kind:       "ValkeyNode",
			Name:       node.Name,
			UID:        node.UID,
			Controller: new(true),
		}}
		desiredSTS.Status = appsv1.StatefulSetStatus{
			ObservedGeneration: 2,
			Replicas:           1,
			UpdatedReplicas:    0,
			CurrentRevision:    "old",
			UpdateRevision:     "new",
		}

		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodeConfigMapName(node.Name),
				Namespace: node.Namespace,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: valkeyiov1alpha1.GroupVersion.String(),
					Kind:       "ValkeyNode",
					Name:       node.Name,
					UID:        node.UID,
					Controller: new(true),
				}},
			},
			Data: map[string]string{
				configRevisionFileKey(node.Spec.ConfigRevision): pinned,
				configRevisionFileKey("000000000000"):           "old\n",
				liveConfigFileKey:                               "",
			},
		}
		return cluster, node, cm, desiredSTS
	}

	t.Run("superseded pod syncing refreshes pod status without advancing generation", func(t *testing.T) {
		cluster, node, cm, sts := newBaseFixture(t)
		podLabels := valkeyNodeLabels(node)
		podLabels[appsv1.StatefulSetRevisionLabel] = "old"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "valkey-c-0-1-0", Namespace: "ns", UID: "pod-uid", Labels: podLabels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       "StatefulSet",
					Name:       sts.Name,
					UID:        sts.UID,
					Controller: new(true),
				}},
			},
			Status: corev1.PodStatus{
				PodIP:             "10.0.0.2",
				ContainerStatuses: []corev1.ContainerStatus{{Name: serverContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
				Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
			},
		}
		require.True(t, podSupersededAndStuck(pod, sts))

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(node, sts, pod).
			WithObjects(cluster, node, cm, sts, pod).
			Build()
		configClientCalled := false
		r := &ValkeyNodeReconciler{
			Client:    c,
			APIReader: c,
			Scheme:    scheme,
			Recorder:  events.NewFakeRecorder(8),
			nodeInfoFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) (string, error) {
				return "# Replication\r\nmaster_sync_in_progress:1\r\n", nil
			},
			newConfigClient: func(_ context.Context, _ *ValkeyNodeReconciler, _ *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				configClientCalled = true
				return nil, errors.New("should not be called")
			},
		}

		res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: node.Name, Namespace: node.Namespace}})
		require.NoError(t, err)
		assert.Equal(t, time.Second, res.RequeueAfter)
		assert.False(t, configClientCalled, "applyLiveSettings must be skipped on transient requeue")

		// Superseded syncing pod was NOT deleted, and old config revisions were NOT pruned.
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(pod), &corev1.Pod{}))
		var gotCM corev1.ConfigMap
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(cm), &gotCM))
		assert.Contains(t, gotCM.Data, configRevisionFileKey("000000000000"), "pruneConfigRevisions must be skipped on transient requeue")

		// Status refreshed to the live pod's new IP without advancing ObservedGeneration.
		var got valkeyiov1alpha1.ValkeyNode
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(node), &got))
		assert.Equal(t, int64(1), got.Status.ObservedGeneration)
		assert.Equal(t, "10.0.0.2", got.Status.PodIP)
		assert.Equal(t, "valkey-c-0-1-0", got.Status.PodName)
		assert.Empty(t, got.Status.Role)
		assert.Equal(t, "pod-uid", got.Status.DataVolumeUID)
		assert.Empty(t, got.Status.ClusterNodeID)
		readyCond := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		require.NotNil(t, readyCond)
		assert.Equal(t, metav1.ConditionFalse, readyCond.Status)
		assert.Equal(t, valkeyiov1alpha1.ValkeyNodeReasonPodNotReady, readyCond.Reason)
		assert.Equal(t, int64(1), readyCond.ObservedGeneration)
	})

	t.Run("ConfigMap patch conflict refreshes status without flapping Ready=True or advancing generation", func(t *testing.T) {
		cluster, node, cm, sts := newBaseFixture(t)
		priorTransition := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
		node.Status.Conditions = []metav1.Condition{{
			Type:               valkeyiov1alpha1.ValkeyNodeConditionReady,
			Status:             metav1.ConditionTrue,
			Reason:             valkeyiov1alpha1.ValkeyNodeReasonPodRunning,
			Message:            "Pod is running and ready",
			LastTransitionTime: priorTransition,
			ObservedGeneration: 1,
		}}
		// Force ensureNodeConfig to attempt a Patch (which our interceptor fails with Conflict).
		cm.Data[liveConfigFileKey] = "stale\n"
		// Pod is ready and rolled out on updateRevision.
		sts.Status.UpdatedReplicas = 1
		sts.Status.CurrentRevision = "new"
		podLabels := valkeyNodeLabels(node)
		podLabels[appsv1.StatefulSetRevisionLabel] = "new"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "valkey-c-0-1-0", Namespace: "ns", UID: "pod-uid", Labels: podLabels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       "StatefulSet",
					Name:       sts.Name,
					UID:        sts.UID,
					Controller: new(true),
				}},
			},
			Status: corev1.PodStatus{
				PodIP: "10.0.0.2",
				Conditions: []corev1.PodCondition{
					{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(node, sts, pod).
			WithObjects(cluster, node, cm, sts, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.ConfigMap); ok {
						return apierrors.NewConflict(corev1.Resource("configmaps"), obj.GetName(), errors.New("stale"))
					}
					return inner.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		var resolvedIP string
		configClientCalled := false
		r := &ValkeyNodeReconciler{
			Client:    c,
			APIReader: c,
			Scheme:    scheme,
			Recorder:  events.NewFakeRecorder(8),
			resolveRoleFunc: func(_ context.Context, n *valkeyiov1alpha1.ValkeyNode) string {
				resolvedIP = n.Status.PodIP
				return RolePrimary
			},
			resolveClusterNodeIDFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) string {
				return "primary-id"
			},
			newConfigClient: func(_ context.Context, _ *ValkeyNodeReconciler, _ *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				configClientCalled = true
				return nil, errors.New("should not be called")
			},
		}

		res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: node.Name, Namespace: node.Namespace}})
		require.NoError(t, err)
		assert.Equal(t, time.Second, res.RequeueAfter)
		assert.Equal(t, "10.0.0.2", resolvedIP)
		assert.False(t, configClientCalled, "applyLiveSettings must be skipped on transient requeue")

		var got valkeyiov1alpha1.ValkeyNode
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(node), &got))
		assert.Equal(t, int64(1), got.Status.ObservedGeneration)
		assert.Equal(t, "10.0.0.2", got.Status.PodIP)
		assert.Equal(t, "valkey-c-0-1-0", got.Status.PodName)
		assert.Equal(t, RolePrimary, got.Status.Role)
		assert.Equal(t, "primary-id", got.Status.ClusterNodeID)
		assert.Equal(t, "pod-uid", got.Status.DataVolumeUID)
		readyCond := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		require.NotNil(t, readyCond)
		assert.Equal(t, metav1.ConditionTrue, readyCond.Status)
		assert.Equal(t, valkeyiov1alpha1.ValkeyNodeReasonPodRunning, readyCond.Reason)
		assert.True(t, priorTransition.Equal(&readyCond.LastTransitionTime))
	})

	t.Run("ConfigMap patch conflict preserves prior non-PodNotReady Ready=False reason", func(t *testing.T) {
		cluster, node, cm, sts := newBaseFixture(t)
		node.Status.Conditions = []metav1.Condition{{
			Type:               valkeyiov1alpha1.ValkeyNodeConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             valkeyiov1alpha1.ValkeyNodeReasonConfigMapError,
			Message:            "previous configmap error",
			ObservedGeneration: 1,
		}}
		cm.Data[liveConfigFileKey] = "stale\n"
		podLabels := valkeyNodeLabels(node)
		podLabels[appsv1.StatefulSetRevisionLabel] = "old"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "valkey-c-0-1-0", Namespace: "ns", UID: "pod-uid", Labels: podLabels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       "StatefulSet",
					Name:       sts.Name,
					UID:        sts.UID,
					Controller: new(true),
				}},
			},
			Status: corev1.PodStatus{
				PodIP:      "10.0.0.2",
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(node, sts, pod).
			WithObjects(cluster, node, cm, sts, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.ConfigMap); ok {
						return apierrors.NewConflict(corev1.Resource("configmaps"), obj.GetName(), errors.New("stale"))
					}
					return inner.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		r := &ValkeyNodeReconciler{
			Client:    c,
			APIReader: c,
			Scheme:    scheme,
			Recorder:  events.NewFakeRecorder(8),
		}

		res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: node.Name, Namespace: node.Namespace}})
		require.NoError(t, err)
		assert.Equal(t, time.Second, res.RequeueAfter)

		var got valkeyiov1alpha1.ValkeyNode
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(node), &got))
		assert.Equal(t, "10.0.0.2", got.Status.PodIP)
		readyCond := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		require.NotNil(t, readyCond)
		assert.Equal(t, metav1.ConditionFalse, readyCond.Status)
		assert.Equal(t, valkeyiov1alpha1.ValkeyNodeReasonConfigMapError, readyCond.Reason)
	})

	t.Run("Service error is preserved when combined with transient requeue", func(t *testing.T) {
		cluster, node, cm, sts := newBaseFixture(t)
		node.Spec.Service = &valkeyiov1alpha1.ValkeyNodeServiceSpec{}
		cm.Data[liveConfigFileKey] = "stale\n"
		sts.Status.UpdatedReplicas = 1
		sts.Status.CurrentRevision = "new"
		podLabels := valkeyNodeLabels(node)
		podLabels[appsv1.StatefulSetRevisionLabel] = "new"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "valkey-c-0-1-0", Namespace: "ns", UID: "pod-uid", Labels: podLabels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       "StatefulSet",
					Name:       sts.Name,
					UID:        sts.UID,
					Controller: new(true),
				}},
			},
			Status: corev1.PodStatus{
				PodIP: "10.0.0.2",
				Conditions: []corev1.PodCondition{
					{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(node, sts, pod).
			WithObjects(cluster, node, cm, sts, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*corev1.Service); ok {
						return errors.New("service boom")
					}
					return inner.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.ConfigMap); ok {
						return apierrors.NewConflict(corev1.Resource("configmaps"), obj.GetName(), errors.New("stale"))
					}
					return inner.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		r := &ValkeyNodeReconciler{
			Client:    c,
			APIReader: c,
			Scheme:    scheme,
			Recorder:  events.NewFakeRecorder(8),
			resolveRoleFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
		}

		res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: node.Name, Namespace: node.Namespace}})
		require.NoError(t, err)
		assert.Equal(t, time.Second, res.RequeueAfter)

		var got valkeyiov1alpha1.ValkeyNode
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(node), &got))
		assert.Equal(t, "10.0.0.2", got.Status.PodIP)
		readyCond := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		require.NotNil(t, readyCond)
		assert.Equal(t, metav1.ConditionFalse, readyCond.Status)
		assert.Equal(t, valkeyiov1alpha1.ValkeyNodeReasonServiceError, readyCond.Reason)
	})
}
