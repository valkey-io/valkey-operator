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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	vmock "github.com/valkey-io/valkey-go/mock"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type stubClusterClients struct{}

func (stubClusterClients) ForCluster(context.Context, *valkeyiov1alpha1.ValkeyCluster) (valkey.DialFunc, error) {
	return func(context.Context, string) (vclient.Client, error) { return nil, nil }, nil
}

func (stubClusterClients) ForNode(context.Context, *valkeyiov1alpha1.ValkeyNode) (vclient.Client, error) {
	return nil, nil
}

func TestNodesWithClusterStateFail(t *testing.T) {
	nodes := &valkeyiov1alpha1.ValkeyNodeList{
		Items: []valkeyiov1alpha1.ValkeyNode{
			{ObjectMeta: metav1.ObjectMeta{Name: "c-0-0"}, Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.1"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "c-1-0"}, Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.2"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "c-2-0"}, Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.3"}},
		},
	}

	t.Run("all ok returns nil", func(t *testing.T) {
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Nodes: []*valkey.NodeState{
					{Address: "10.0.0.1", ClusterInfo: map[string]string{"cluster_state": "ok"}},
					{Address: "10.0.0.2", ClusterInfo: map[string]string{"cluster_state": "ok"}},
				},
			}},
		}
		assert.Empty(t, nodesWithClusterStateFail(state, nodes))
	})

	t.Run("omitted cluster_state is not treated as fail", func(t *testing.T) {
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Nodes: []*valkey.NodeState{
					{Address: "10.0.0.1", ClusterInfo: map[string]string{"cluster_size": "3"}},
					{Address: "10.0.0.2"},
				},
			}},
		}
		assert.Empty(t, nodesWithClusterStateFail(state, nodes))
	})

	t.Run("reports sorted ValkeyNode names and falls back to address or unknown", func(t *testing.T) {
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Nodes: []*valkey.NodeState{
					{Address: "10.0.0.3", ClusterInfo: map[string]string{"cluster_state": "FAIL"}},
					{Address: "10.0.0.1", ClusterInfo: map[string]string{"cluster_state": "fail"}},
					{Address: "10.0.0.2", ClusterInfo: map[string]string{"cluster_state": "ok"}},
					{ClusterInfo: map[string]string{"cluster_state": "fail"}},
				},
			}},
			PendingNodes: []*valkey.NodeState{
				{Address: "10.0.0.99", ClusterInfo: map[string]string{"cluster_state": "fail"}},
			},
		}
		assert.Equal(t, []string{"10.0.0.99", "c-0-0", "c-2-0", "unknown"}, nodesWithClusterStateFail(state, nodes))
	})
}

func TestReconcileHoldsReadyWhileClusterStateFail(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))

	newReconciler := func(t *testing.T, shards int32, alreadyFormed bool, stateFn func() *valkey.ClusterState) (*ValkeyClusterReconciler, *valkeyiov1alpha1.ValkeyCluster, *events.FakeRecorder) {
		t.Helper()
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "c",
				Namespace:  "ns",
				UID:        "cluster-uid",
				Generation: 1,
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           shards,
				ReplicasPerShard: 0,
				Image:            "valkey/valkey:9.0.0",
			},
		}
		if alreadyFormed {
			setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonTopologyComplete, "All nodes joined cluster", metav1.ConditionTrue)
		}
		rec := events.NewFakeRecorder(32)
		r := &ValkeyClusterReconciler{
			Scheme:        scheme,
			Recorder:      rec,
			ValkeyClients: stubClusterClients{},
		}
		objs := make([]client.Object, 0, 1+int(shards))
		objs = append(objs, cluster)
		for s := range int(shards) {
			n := buildClusterValkeyNode(cluster, s, 0)
			n.Generation = 1
			require.NoError(t, controllerutil.SetControllerReference(cluster, n, scheme))
			require.NoError(t, r.setDesiredConfigRevision(ctx, n, nil, ""))
			require.NoError(t, setDesiredWorkloadRevision(n))
			n.Status = valkeyiov1alpha1.ValkeyNodeStatus{
				ObservedGeneration: 1,
				Ready:              true,
				PodIP:              "10.0.0." + string(rune('1'+s)),
				ClusterNodeID:      "p" + string(rune('0'+s)),
			}
			objs = append(objs, n)
		}
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).
			WithObjects(objs...).
			Build()
		r.Client = c
		r.APIReader = c
		r.clusterStateFunc = func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			return stateFn()
		}
		return r, cluster, rec
	}

	t.Run("Case 3: fresh single-node cluster stays Reconciling with Ready=False until cluster_state:ok", func(t *testing.T) {
		clusterState := "fail"
		r, cluster, rec := newReconciler(t, 1, false, func() *valkey.ClusterState {
			p0 := &valkey.NodeState{
				Id:          "p0",
				Address:     "10.0.0.1",
				Flags:       valkey.FlagMyself | valkey.FlagMaster,
				Info:        map[string]string{"role": "master"},
				ClusterInfo: map[string]string{"cluster_state": clusterState, "cluster_known_nodes": "1", "cluster_size": "1"},
			}
			p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
			return &valkey.ClusterState{
				Shards: []*valkey.ShardState{{
					Id:        "shard-0",
					PrimaryId: "p0",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes:     []*valkey.NodeState{p0},
				}},
			}
		})

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Second, res.RequeueAfter, "must recheck quickly while cluster_state:fail")

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, ready.Reason)
		assert.Contains(t, ready.Message, "c-0-0")
		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionTrue, prog.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, prog.Reason)
		assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded))
		assert.Equal(t, valkeyiov1alpha1.ClusterStateReconciling, got.Status.State)
		assert.Equal(t, int32(0), got.Status.ReadyShards, "shard reporting cluster_state:fail must not count as ready")
		for _, ev := range recorderEvents(rec) {
			assert.NotContains(t, ev, "ClusterReady", "must not emit ClusterReady while cluster_state:fail")
		}

		// Once Valkey transitions to cluster_state:ok, Ready flips to True and emits ClusterReady.
		clusterState = "ok"
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		ready = meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionTrue, ready.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterHealthy, ready.Reason)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateReady, got.Status.State)
		assert.Equal(t, int32(1), got.Status.ReadyShards)
		assert.True(t, slices.ContainsFunc(recorderEvents(rec), func(ev string) bool {
			return strings.Contains(ev, "ClusterReady")
		}), "expected ClusterReady event after transition to cluster_state:ok")
	})

	t.Run("Case 1: formed cluster partition sets Degraded and Ready=False with ReadyShards=0 and recovers on ok", func(t *testing.T) {
		cs := "fail"
		r, cluster, _ := newReconciler(t, 3, true, func() *valkey.ClusterState {
			mkNode := func(id, ip string) *valkey.NodeState {
				return &valkey.NodeState{
					Id:          id,
					Address:     ip,
					Flags:       valkey.FlagMyself | valkey.FlagMaster,
					Info:        map[string]string{"role": "master"},
					ClusterInfo: map[string]string{"cluster_state": cs, "cluster_known_nodes": "3", "cluster_size": "3"},
				}
			}
			p0, p1, p2 := mkNode("p0", "10.0.0.1"), mkNode("p1", "10.0.0.2"), mkNode("p2", "10.0.0.3")
			p0.SetClusterNodesForTesting(
				"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460\n" +
					"p1 10.0.0.2:6379@16379 master,fail? - 0 0 2 disconnected 5461-10922\n" +
					"p2 10.0.0.3:6379@16379 master,fail? - 0 0 3 disconnected 10923-16383\n",
			)
			p1.SetClusterNodesForTesting(
				"p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 5461-10922\n" +
					"p0 10.0.0.1:6379@16379 master,fail - 0 0 1 disconnected 0-5460\n" +
					"p2 10.0.0.3:6379@16379 master - 0 0 3 connected 10923-16383\n",
			)
			p2.SetClusterNodesForTesting(
				"p2 10.0.0.3:6379@16379 myself,master - 0 0 3 connected 10923-16383\n" +
					"p0 10.0.0.1:6379@16379 master,fail - 0 0 1 disconnected 0-5460\n" +
					"p1 10.0.0.2:6379@16379 master - 0 0 2 connected 5461-10922\n",
			)
			return &valkey.ClusterState{
				Shards: []*valkey.ShardState{
					{Id: "shard-0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 5460}}, Nodes: []*valkey.NodeState{p0}},
					{Id: "shard-1", PrimaryId: "p1", Slots: []valkey.SlotsRange{{Start: 5461, End: 10922}}, Nodes: []*valkey.NodeState{p1}},
					{Id: "shard-2", PrimaryId: "p2", Slots: []valkey.SlotsRange{{Start: 10923, End: 16383}}, Nodes: []*valkey.NodeState{p2}},
				},
			}
		})

		// Even with an ACLApplyFailed node, ClusterStateFailed takes precedence in Degraded/status.reason.
		n0 := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: "c-0-0", Namespace: "ns"}, n0))
		n0.Status.Conditions = []metav1.Condition{{
			Type:   valkeyiov1alpha1.ValkeyNodeConditionACLApplied,
			Status: metav1.ConditionFalse,
			Reason: valkeyiov1alpha1.ValkeyNodeReasonApplyFailed,
		}}
		require.NoError(t, r.Status().Update(ctx, n0))

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Second, res.RequeueAfter)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, ready.Reason)
		assert.Equal(t, "Valkey reports cluster_state:fail on c-0-0, c-1-0, c-2-0", ready.Message)

		degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, degraded)
		assert.Equal(t, metav1.ConditionTrue, degraded.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, degraded.Reason)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, got.Status.Reason)
		assert.Equal(t, int32(0), got.Status.ReadyShards)

		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionFalse, prog.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, prog.Reason)

		// Clear ACL failure and recover cluster_state:ok.
		n0.Status.Conditions = nil
		require.NoError(t, r.Status().Update(ctx, n0))
		cs = "ok"
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		assert.Equal(t, valkeyiov1alpha1.ClusterStateReady, got.Status.State)
		assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded))
		assert.Equal(t, int32(2), got.Status.ReadyShards, "p1 and p2 are healthy while p0 is still marked fail by majority")
	})

	t.Run("Case 2: minority node reporting cluster_state:fail drops Ready to False and ReadyShards to 2", func(t *testing.T) {
		r, cluster, _ := newReconciler(t, 3, true, func() *valkey.ClusterState {
			mkNode := func(id, ip, cs string) *valkey.NodeState {
				return &valkey.NodeState{
					Id:          id,
					Address:     ip,
					Flags:       valkey.FlagMyself | valkey.FlagMaster,
					Info:        map[string]string{"role": "master"},
					ClusterInfo: map[string]string{"cluster_state": cs, "cluster_known_nodes": "3", "cluster_size": "3"},
				}
			}
			p0 := mkNode("p0", "10.0.0.1", "fail")
			p1 := mkNode("p1", "10.0.0.2", "ok")
			p2 := mkNode("p2", "10.0.0.3", "ok")
			// Realistic minority view: p0 only flags peers as pfail (fail?).
			p0.SetClusterNodesForTesting(
				"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460\n" +
					"p1 10.0.0.2:6379@16379 master,fail? - 0 0 2 disconnected 5461-10922\n" +
					"p2 10.0.0.3:6379@16379 master,fail? - 0 0 3 disconnected 10923-16383\n",
			)
			p1.SetClusterNodesForTesting(
				"p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 5461-10922\n" +
					"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-5460\n" +
					"p2 10.0.0.3:6379@16379 master - 0 0 3 connected 10923-16383\n",
			)
			p2.SetClusterNodesForTesting(
				"p2 10.0.0.3:6379@16379 myself,master - 0 0 3 connected 10923-16383\n" +
					"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-5460\n" +
					"p1 10.0.0.2:6379@16379 master - 0 0 2 connected 5461-10922\n",
			)
			return &valkey.ClusterState{
				Shards: []*valkey.ShardState{
					{Id: "shard-0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 5460}}, Nodes: []*valkey.NodeState{p0}},
					{Id: "shard-1", PrimaryId: "p1", Slots: []valkey.SlotsRange{{Start: 5461, End: 10922}}, Nodes: []*valkey.NodeState{p1}},
					{Id: "shard-2", PrimaryId: "p2", Slots: []valkey.SlotsRange{{Start: 10923, End: 16383}}, Nodes: []*valkey.NodeState{p2}},
				},
			}
		})

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Second, res.RequeueAfter)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, ready.Reason)
		assert.Equal(t, "Valkey reports cluster_state:fail on c-0-0", ready.Message)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State)
		assert.Equal(t, int32(2), got.Status.ReadyShards)
	})

	t.Run("gatesPending with cluster_state:fail on formed cluster preserves non-empty Degraded message", func(t *testing.T) {
		r, cluster, _ := newReconciler(t, 1, true, func() *valkey.ClusterState {
			p0 := &valkey.NodeState{
				Id:          "p0",
				Address:     "10.0.0.1",
				Flags:       valkey.FlagMyself | valkey.FlagMaster,
				Info:        map[string]string{"role": "master"},
				ClusterInfo: map[string]string{"cluster_state": "fail", "cluster_known_nodes": "1", "cluster_size": "1"},
			}
			p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
			return &valkey.ClusterState{
				Shards: []*valkey.ShardState{
					{Id: "shard-0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}}, Nodes: []*valkey.NodeState{p0}},
				},
			}
		})

		// Attach a Pod with the initial-sync readiness gate still unset so gatesPending is true
		// even though all ValkeyNodes are Ready.
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valkey-c-0-0-0",
				Namespace: cluster.Namespace,
				Labels: map[string]string{
					LabelCluster:    cluster.Name,
					LabelShardIndex: "0",
					LabelNodeIndex:  "0",
				},
			},
			Spec: corev1.PodSpec{
				ReadinessGates: []corev1.PodReadinessGate{{ConditionType: initialSyncGate}},
			},
			Status: corev1.PodStatus{
				PodIP: "10.0.0.1",
				Conditions: []corev1.PodCondition{
					{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
					{Type: corev1.PodReady, Status: corev1.ConditionFalse},
				},
			},
		}
		require.NoError(t, r.Create(ctx, pod))
		vn := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: "c-0-0", Namespace: cluster.Namespace}, vn))
		vn.Status.PodName = pod.Name
		require.NoError(t, r.Status().Update(ctx, vn))

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Second, res.RequeueAfter)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, ready.Reason)
		assert.Equal(t, "Valkey reports cluster_state:fail on c-0-0", ready.Message)
		degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, degraded)
		assert.Equal(t, metav1.ConditionTrue, degraded.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, degraded.Reason)
		assert.Equal(t, "Valkey reports cluster_state:fail on c-0-0", degraded.Message)
		assert.Equal(t, "Valkey reports cluster_state:fail on c-0-0", got.Status.Message)
	})

	t.Run("automatic TAKEOVER exit clears stale Ready=True when orphaned replica reports cluster_state:fail", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		replicaClient := vmock.NewClient(mockCtrl)
		// Simulate TAKEOVER failing so promoteOrphanedReplicas still returns handled=true.
		replicaClient.EXPECT().
			Do(gomock.Any(), vmock.Match("CLUSTER", "FAILOVER", "TAKEOVER")).
			Return(vmock.ErrorResult(errors.New("ERR takeover rejected")))

		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "c-takeover",
				Namespace:  "ns",
				UID:        "cluster-takeover-uid",
				Generation: 1,
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: 1,
				Image:            "valkey/valkey:9.0.0",
			},
		}
		setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonTopologyComplete, "All nodes joined cluster", metav1.ConditionTrue)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonClusterHealthy, "Cluster is healthy", metav1.ConditionTrue)

		r := &ValkeyClusterReconciler{
			Scheme:        scheme,
			Recorder:      events.NewFakeRecorder(16),
			ValkeyClients: stubClusterClients{},
		}
		n0 := buildClusterValkeyNode(cluster, 0, 0)
		n0.Generation = 1
		require.NoError(t, controllerutil.SetControllerReference(cluster, n0, scheme))
		require.NoError(t, r.setDesiredConfigRevision(ctx, n0, nil, ""))
		require.NoError(t, setDesiredWorkloadRevision(n0))
		n0.Status = valkeyiov1alpha1.ValkeyNodeStatus{ObservedGeneration: 1, Ready: true, PodIP: "10.0.0.1", ClusterNodeID: "dead-p0"}

		n1 := buildClusterValkeyNode(cluster, 0, 1)
		n1.Generation = 1
		require.NoError(t, controllerutil.SetControllerReference(cluster, n1, scheme))
		require.NoError(t, r.setDesiredConfigRevision(ctx, n1, nil, ""))
		require.NoError(t, setDesiredWorkloadRevision(n1))
		n1.Status = valkeyiov1alpha1.ValkeyNodeStatus{ObservedGeneration: 1, Ready: true, PodIP: "10.0.0.2", ClusterNodeID: "r0"}

		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).
			WithObjects(cluster, n0, n1).
			Build()
		r.Client = c
		r.APIReader = c
		r.clusterStateFunc = func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			r0 := &valkey.NodeState{
				Id:          "r0",
				Address:     "10.0.0.2",
				Flags:       valkey.FlagMyself | valkey.FlagSlave,
				Client:      replicaClient,
				Info:        map[string]string{"role": "slave", "master_link_status": "down", "server_time_usec": "1760000120000000"},
				ClusterInfo: map[string]string{"cluster_state": "fail", "cluster_known_nodes": "2", "cluster_size": "1"},
			}
			r0.SetClusterNodesForTesting(
				"r0 10.0.0.2:6379@16379 myself,slave dead-p0 0 0 1 connected\n" +
					"dead-p0 10.0.0.1:6379@16379 master,fail? - 1760000000000 0 1 disconnected 0-16383\n",
			)
			return &valkey.ClusterState{
				Shards: []*valkey.ShardState{
					{Id: "shard-0", PrimaryId: "", Slots: nil, Nodes: []*valkey.NodeState{r0}},
				},
			}
		}

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Second, res.RequeueAfter)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, ready.Reason)
		assert.Equal(t, "Valkey reports cluster_state:fail on c-takeover-0-1", ready.Message)
		degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, degraded)
		assert.Equal(t, metav1.ConditionTrue, degraded.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, degraded.Reason)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State)
	})

	t.Run("missing user Secret with fallback aclfile keeps UsersACLUnresolved on Degraded and warns once during cluster_state:fail", func(t *testing.T) {
		r, cluster, rec := newReconciler(t, 1, true, func() *valkey.ClusterState {
			p0 := &valkey.NodeState{
				Id:          "p0",
				Address:     "10.0.0.1",
				Flags:       valkey.FlagMyself | valkey.FlagMaster,
				Info:        map[string]string{"role": "master"},
				ClusterInfo: map[string]string{"cluster_state": "fail", "cluster_known_nodes": "1", "cluster_size": "1"},
			}
			p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
			return &valkey.ClusterState{
				Shards: []*valkey.ShardState{{
					Id:        "shard-0",
					PrimaryId: "p0",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes:     []*valkey.NodeState{p0},
				}},
			}
		})

		// Seed a fallback internal aclfile and a declared user whose password Secret is missing.
		require.NoError(t, r.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      getInternalSecretName(cluster.Name),
				Namespace: cluster.Namespace,
			},
			Data: map[string][]byte{aclFilename: []byte("user default on nopass ~* &* +@all\n")},
		}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}
		live := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, live))
		live.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
			Users: []valkeyiov1alpha1.ACLUserSpec{{
				Name: "app",
				Password: &valkeyiov1alpha1.ACLUserPassword{
					Secret: &valkeyiov1alpha1.PasswordSecretSpec{
						Name: "missing-user-secret",
						Keys: []string{"password"},
					},
				},
			}},
		}
		require.NoError(t, r.Update(ctx, live))

		for pass := 1; pass <= 3; pass++ {
			res, err := r.Reconcile(ctx, req)
			require.NoError(t, err, "pass %d", pass)
			assert.Equal(t, 2*time.Second, res.RequeueAfter, "pass %d", pass)

			got := &valkeyiov1alpha1.ValkeyCluster{}
			require.NoError(t, r.Get(ctx, req.NamespacedName, got))
			ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
			require.NotNil(t, ready, "pass %d", pass)
			assert.Equal(t, metav1.ConditionFalse, ready.Status, "pass %d", pass)
			assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, ready.Reason, "pass %d", pass)

			degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
			require.NotNil(t, degraded, "pass %d", pass)
			assert.Equal(t, metav1.ConditionTrue, degraded.Status, "pass %d", pass)
			assert.Equal(t, valkeyiov1alpha1.ReasonUsersACLUnresolved, degraded.Reason, "pass %d", pass)
			assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State, "pass %d", pass)
		}

		unresolvedWarnings := 0
		for _, ev := range recorderEvents(rec) {
			if strings.Contains(ev, "UsersACLUnresolved") {
				unresolvedWarnings++
			}
		}
		assert.Equal(t, 1, unresolvedWarnings, "UsersACLUnresolved must warn once, not on every reconcile while cluster_state:fail")

		// Once the missing user Secret appears, UsersACLResolved fires and Degraded switches to ClusterStateFailed.
		require.NoError(t, r.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "missing-user-secret",
				Namespace: cluster.Namespace,
			},
			Data: map[string][]byte{"password": []byte("super-secret-password")},
		}))
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, degraded)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, degraded.Reason)
		assert.True(t, slices.ContainsFunc(recorderEvents(rec), func(ev string) bool {
			return strings.Contains(ev, "UsersACLResolved")
		}), "expected UsersACLResolved event once the Secret is restored")
	})

	t.Run("transient MissingReplicas followed by cluster_state:fail still marks running cluster Degraded", func(t *testing.T) {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "c-transient",
				Namespace:  "ns",
				UID:        "cluster-transient-uid",
				Generation: 1,
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: 1,
				Image:            "valkey/valkey:9.0.0",
			},
		}
		setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonTopologyComplete, "All nodes joined cluster", metav1.ConditionTrue)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonClusterHealthy, "Cluster is healthy", metav1.ConditionTrue)

		r := &ValkeyClusterReconciler{
			Scheme:        scheme,
			Recorder:      events.NewFakeRecorder(16),
			ValkeyClients: stubClusterClients{},
		}
		n0 := buildClusterValkeyNode(cluster, 0, 0)
		n0.Generation = 1
		require.NoError(t, controllerutil.SetControllerReference(cluster, n0, scheme))
		require.NoError(t, r.setDesiredConfigRevision(ctx, n0, nil, ""))
		require.NoError(t, setDesiredWorkloadRevision(n0))
		n0.Status = valkeyiov1alpha1.ValkeyNodeStatus{ObservedGeneration: 1, Ready: true, PodIP: "10.0.0.1", ClusterNodeID: "p0"}

		n1 := buildClusterValkeyNode(cluster, 0, 1)
		n1.Generation = 1
		require.NoError(t, controllerutil.SetControllerReference(cluster, n1, scheme))
		require.NoError(t, r.setDesiredConfigRevision(ctx, n1, nil, ""))
		require.NoError(t, setDesiredWorkloadRevision(n1))
		n1.Status = valkeyiov1alpha1.ValkeyNodeStatus{ObservedGeneration: 1, Ready: true, PodIP: "10.0.0.2", ClusterNodeID: "r0"}

		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).
			WithObjects(cluster, n0, n1).
			Build()
		r.Client = c
		r.APIReader = c

		includeReplica := false
		cs := "ok"
		r.clusterStateFunc = func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			p0 := &valkey.NodeState{
				Id:          "p0",
				Address:     "10.0.0.1",
				Flags:       valkey.FlagMyself | valkey.FlagMaster,
				Info:        map[string]string{"role": "master"},
				ClusterInfo: map[string]string{"cluster_state": cs, "cluster_known_nodes": "2", "cluster_size": "1"},
			}
			p0.SetClusterNodesForTesting("p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")
			shardNodes := []*valkey.NodeState{p0}
			if includeReplica {
				r0 := &valkey.NodeState{
					Id:          "r0",
					Address:     "10.0.0.2",
					Flags:       valkey.FlagMyself | valkey.FlagSlave,
					Info:        map[string]string{"role": "slave", "master_link_status": "up"},
					ClusterInfo: map[string]string{"cluster_state": cs, "cluster_known_nodes": "2", "cluster_size": "1"},
				}
				r0.SetClusterNodesForTesting("r0 10.0.0.2:6379@16379 myself,slave p0 0 0 1 connected\n")
				shardNodes = append(shardNodes, r0)
			}
			return &valkey.ClusterState{
				Shards: []*valkey.ShardState{{
					Id:        "shard-0",
					PrimaryId: "p0",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes:     shardNodes,
				}},
			}
		}

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}

		// Pass 1: replica missing resets ClusterFormed=False/MissingReplicas.
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		formed := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionClusterFormed)
		require.NotNil(t, formed)
		assert.Equal(t, metav1.ConditionFalse, formed.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonMissingReplicas, formed.Reason)

		// Pass 2: replica is back, but Valkey reports cluster_state:fail.
		// The running cluster must report Degraded/ClusterStateFailed, not Progressing/Reconciling.
		includeReplica = true
		cs = "fail"
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Second, res.RequeueAfter)

		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, ready.Reason)

		degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, degraded)
		assert.Equal(t, metav1.ConditionTrue, degraded.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, degraded.Reason)

		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionFalse, prog.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonClusterStateFailed, prog.Reason)

		formed = meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionClusterFormed)
		require.NotNil(t, formed)
		assert.Equal(t, metav1.ConditionTrue, formed.Status)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State)

		// Pass 3 (reverse transition): primary reports cluster_state:ok while
		// the replica is missing again. The early MissingReplicas return must
		// clear the expired Degraded/ClusterStateFailed condition.
		includeReplica = false
		cs = "ok"
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded), "expired ClusterStateFailed must clear before MissingReplicas early return")
		ready = meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, valkeyiov1alpha1.ReasonMissingReplicas, ready.Reason)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateReconciling, got.Status.State)
	})
}

func TestMaybeFailback_SuppressedDuringClusterStateFail(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	origNow := nowFn
	origFailback := failbackFn
	t.Cleanup(func() {
		nowFn = origNow
		failbackFn = origFailback
	})
	nowFn = func() time.Time { return now }

	called := false
	failbackFn = func(context.Context, events.EventRecorder, *valkeyiov1alpha1.ValkeyCluster, *valkey.ShardState, *valkey.NodeState) error {
		called = true
		return nil
	}

	cluster := failbackCluster(&valkeyiov1alpha1.FailbackSpec{QuietPeriodSeconds: new(int32(0))})
	cluster.Name = "c"
	cluster.Namespace = "ns"
	cluster.Spec.Shards = 2
	cluster.Spec.ReplicasPerShard = 1
	cluster.Status.Failback = []valkeyiov1alpha1.ShardFailbackStatus{
		{
			Shard:             0,
			Cause:             valkeyiov1alpha1.FailbackCauseRoll,
			ReplicaSyncedTime: &metav1.Time{Time: now.Add(-time.Hour)},
		},
	}

	pod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "c-0-0-0", Namespace: "ns"},
		Status: corev1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod0).Build()
	r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8)}

	nodes := &valkeyiov1alpha1.ValkeyNodeList{
		Items: []valkeyiov1alpha1.ValkeyNode{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "c-0-0",
					Namespace: "ns",
					Labels:    map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"},
				},
				Status: valkeyiov1alpha1.ValkeyNodeStatus{PodName: "c-0-0-0", PodIP: "10.0.0.1", Ready: true},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "c-0-1",
					Namespace: "ns",
					Labels:    map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"},
				},
				Status: valkeyiov1alpha1.ValkeyNodeStatus{PodName: "c-0-1-0", PodIP: "10.0.0.2", Ready: true},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "c-1-0",
					Namespace: "ns",
					Labels:    map[string]string{LabelShardIndex: "1", LabelNodeIndex: "0"},
				},
				Status: valkeyiov1alpha1.ValkeyNodeStatus{PodName: "c-1-0-0", PodIP: "10.0.1.1", Ready: true},
			},
		},
	}

	// Shard 0 is displaced (c-0-1 is primary, c-0-0 is synced replica) and both report ok,
	// while shard 1's node reports cluster_state:fail. Both roll and steady-state failback
	// must be suppressed.
	r0 := &valkey.NodeState{
		Id:          "n00",
		Address:     "10.0.0.1",
		Flags:       valkey.FlagMyself | valkey.FlagSlave,
		Info:        map[string]string{"role": "slave", "master_link_status": "up"},
		ClusterInfo: map[string]string{"cluster_state": "ok"},
	}
	r0.SetClusterNodesForTesting("n00 10.0.0.1:6379@16379 myself,slave n01 0 0 2 connected\n")
	p0 := &valkey.NodeState{
		Id:          "n01",
		Address:     "10.0.0.2",
		Flags:       valkey.FlagMyself | valkey.FlagMaster,
		Info:        map[string]string{"role": "master"},
		ClusterInfo: map[string]string{"cluster_state": "ok"},
	}
	p0.SetClusterNodesForTesting("n01 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 0-8191\n")
	p1 := &valkey.NodeState{
		Id:          "n10",
		Address:     "10.0.1.1",
		Flags:       valkey.FlagMyself | valkey.FlagMaster,
		Info:        map[string]string{"role": "master"},
		ClusterInfo: map[string]string{"cluster_state": "fail"},
	}
	p1.SetClusterNodesForTesting("n10 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 8192-16383\n")

	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{Id: "s0", PrimaryId: "n01", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{p0, r0}},
			{Id: "s1", PrimaryId: "n10", Slots: []valkey.SlotsRange{{Start: 8192, End: 16383}}, Nodes: []*valkey.NodeState{p1}},
		},
	}

	assert.False(t, r.maybeFailback(ctx, cluster, state, nodes, 0, true), "roll failback must be suppressed during cluster_state:fail")
	assert.False(t, r.maybeFailback(ctx, cluster, state, nodes, 0, false), "steady failback must be suppressed during cluster_state:fail")
	assert.False(t, called)

	// Once every scraped node reports cluster_state:ok, roll failback proceeds.
	p1.ClusterInfo["cluster_state"] = "ok"
	assert.True(t, r.maybeFailback(ctx, cluster, state, nodes, 0, true))
	assert.True(t, called)
}
