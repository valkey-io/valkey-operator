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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type noopClientProvider struct{}

func (noopClientProvider) ForCluster(context.Context, *valkeyiov1alpha1.ValkeyCluster) (valkey.DialFunc, error) {
	return func(context.Context, string) (vclient.Client, error) { return nil, nil }, nil
}

func (noopClientProvider) ForNode(context.Context, *valkeyiov1alpha1.ValkeyNode) (vclient.Client, error) {
	return nil, nil
}

func TestHandleUnchangedValkeyNodeUnreachableLiveConfig(t *testing.T) {
	ctx := context.Background()
	r := &ValkeyClusterReconciler{}

	makeNode := func(specCfg map[string]string, applied []valkeyiov1alpha1.AppliedLiveConfigEntry, condReason string) *valkeyiov1alpha1.ValkeyNode {
		return &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "c-0-0", Namespace: "ns", Generation: 2},
			Spec:       valkeyiov1alpha1.ValkeyNodeSpec{Config: specCfg},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{
				ObservedGeneration: 2,
				Ready:              true,
				PodIP:              "10.0.0.1",
				AppliedLiveConfig:  applied,
				Conditions: []metav1.Condition{{
					Type:   valkeyiov1alpha1.ValkeyNodeConditionLiveConfigApplied,
					Status: metav1.ConditionFalse,
					Reason: condReason,
				}},
			},
		}
	}

	connDown := &valkey.ClusterState{}
	connDown.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)

	cmdFailed := &valkey.ClusterState{}
	cmdFailed.NoteIncompleteForTesting("10.0.0.1", "node-0", "CLUSTER INFO")

	steadyCfg := map[string]string{"maxmemory": "100mb", "maxmemory-policy": "allkeys-lru"}
	steadyApplied := configEntries(steadyCfg)

	for _, tc := range []struct {
		name  string
		node  *valkeyiov1alpha1.ValkeyNode
		state *valkey.ClusterState
		want  nodeResult
	}{
		{
			name:  "unreachable pod with desired live config already applied does not block walk",
			node:  makeNode(steadyCfg, steadyApplied, valkeyiov1alpha1.ValkeyNodeReasonApplyFailed),
			state: connDown,
			want:  nodeUnchanged,
		},
		{
			name: "unreachable pod with removed key already reset to default does not block walk",
			node: makeNode(
				map[string]string{},
				[]valkeyiov1alpha1.AppliedLiveConfigEntry{{Name: "maxmemory", Value: liveConfigDefaults["maxmemory"]}},
				valkeyiov1alpha1.ValkeyNodeReasonApplyFailed,
			),
			state: connDown,
			want:  nodeUnchanged,
		},
		{
			name:  "unreachable pod with pending live config value edit still waits",
			node:  makeNode(map[string]string{"maxmemory": "200mb", "maxmemory-policy": "allkeys-lru"}, steadyApplied, valkeyiov1alpha1.ValkeyNodeReasonApplyFailed),
			state: connDown,
			want:  nodeRequeued,
		},
		{
			name:  "unreachable pod with pending removed-key reset still waits",
			node:  makeNode(map[string]string{}, steadyApplied, valkeyiov1alpha1.ValkeyNodeReasonApplyFailed),
			state: connDown,
			want:  nodeRequeued,
		},
		{
			name:  "reachable pod rejecting CONFIG SET still waits",
			node:  makeNode(steadyCfg, steadyApplied, valkeyiov1alpha1.ValkeyNodeReasonApplyFailed),
			state: &valkey.ClusterState{},
			want:  nodeRequeued,
		},
		{
			name:  "unreachable pod with authentication failure still waits",
			node:  makeNode(steadyCfg, steadyApplied, valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed),
			state: connDown,
			want:  nodeRequeued,
		},
		{
			name:  "pod that failed a cluster command rather than connection still waits",
			node:  makeNode(steadyCfg, steadyApplied, valkeyiov1alpha1.ValkeyNodeReasonApplyFailed),
			state: cmdFailed,
			want:  nodeRequeued,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.handleUnchangedValkeyNode(ctx, tc.node, tc.state)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestReconcileUnreachableNodeReportsUnreachableInsteadOfUpdatingNodes(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))

	type fixtureOpts struct {
		clusterShards    int32
		clusterImage     string
		nodeImage        string
		unreachableNodes map[string]bool
		notReadyNodes    map[string]bool
	}

	newFixture := func(t *testing.T, state *valkey.ClusterState, opts fixtureOpts) (*ValkeyClusterReconciler, *valkeyiov1alpha1.ValkeyCluster) {
		t.Helper()
		if opts.clusterShards == 0 {
			opts.clusterShards = 2
		}
		if opts.clusterImage == "" {
			opts.clusterImage = "valkey/valkey:9.0.0"
		}
		if opts.nodeImage == "" {
			opts.nodeImage = opts.clusterImage
		}
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "c",
				Namespace:  "ns",
				UID:        "cluster-uid",
				Generation: 1,
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           opts.clusterShards,
				ReplicasPerShard: 1,
				Image:            opts.clusterImage,
				Config: map[string]string{
					"maxmemory":        "100mb",
					"maxmemory-policy": "allkeys-lru",
				},
			},
		}
		setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonTopologyComplete, "All nodes joined cluster", metav1.ConditionTrue)

		ips := map[string]string{
			"c-0-0": "10.0.0.1",
			"c-0-1": "10.0.0.2",
			"c-1-0": "10.0.0.3",
			"c-1-1": "10.0.0.4",
		}
		ids := map[string]string{
			"c-0-0": "p0-id",
			"c-0-1": "r0-id",
			"c-1-0": "p1-id",
			"c-1-1": "r1-id",
		}
		r := &ValkeyClusterReconciler{
			Scheme:        scheme,
			Recorder:      events.NewFakeRecorder(32),
			ValkeyClients: noopClientProvider{},
		}
		nodeCluster := cluster.DeepCopy()
		nodeCluster.Spec.Image = opts.nodeImage
		applied := configEntries(liveConfigToApply(cluster.Spec.Config))
		objs := make([]client.Object, 0, 5)
		objs = append(objs, cluster)
		for shard := range 2 {
			for nodeIdx := range 2 {
				n := buildClusterValkeyNode(nodeCluster, shard, nodeIdx)
				n.Generation = 1
				require.NoError(t, controllerutil.SetControllerReference(cluster, n, scheme))
				require.NoError(t, r.setDesiredConfigRevision(ctx, n, nil, ""))
				require.NoError(t, setDesiredWorkloadRevision(n))
				n.Status = valkeyiov1alpha1.ValkeyNodeStatus{
					ObservedGeneration: 1,
					Ready:              !opts.notReadyNodes[n.Name],
					PodIP:              ips[n.Name],
					ClusterNodeID:      ids[n.Name],
					AppliedLiveConfig:  applied,
				}
				if opts.unreachableNodes[n.Name] {
					n.Status.Conditions = []metav1.Condition{{
						Type:               valkeyiov1alpha1.ValkeyNodeConditionLiveConfigApplied,
						Status:             metav1.ConditionFalse,
						Reason:             valkeyiov1alpha1.ValkeyNodeReasonApplyFailed,
						Message:            "CONFIG SET: dial tcp " + ips[n.Name] + ":6379: i/o timeout",
						ObservedGeneration: 1,
					}}
				} else {
					n.Status.Conditions = []metav1.Condition{{
						Type:               valkeyiov1alpha1.ValkeyNodeConditionLiveConfigApplied,
						Status:             metav1.ConditionTrue,
						Reason:             valkeyiov1alpha1.ValkeyNodeReasonApplied,
						ObservedGeneration: 1,
					}}
				}
				objs = append(objs, n)
			}
		}

		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).
			WithObjects(objs...).
			Build()
		r.Client = c
		r.APIReader = c
		r.clusterStateFunc = func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			return state
		}
		return r, cluster
	}

	fullTable := func(selfLine string, others ...string) string {
		out := selfLine + "\n"
		for _, o := range others {
			out += o + "\n"
		}
		return out
	}

	shard1State := func() (*valkey.ShardState, *valkey.NodeState, *valkey.NodeState) {
		p1 := &valkey.NodeState{Id: "p1-id", Address: "10.0.0.3", Flags: valkey.FlagMyself | valkey.FlagMaster, Info: map[string]string{"role": "master"}}
		p1.SetClusterNodesForTesting(fullTable(
			"p1-id 10.0.0.3:6379@16379 myself,master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"r0-id 10.0.0.2:6379@16379 slave p0-id 0 0 1 connected",
		))
		r1 := &valkey.NodeState{Id: "r1-id", Address: "10.0.0.4", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
		r1.SetClusterNodesForTesting(fullTable(
			"r1-id 10.0.0.4:6379@16379 myself,slave p1-id 0 0 2 connected",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"r0-id 10.0.0.2:6379@16379 slave p0-id 0 0 1 connected",
		))
		return &valkey.ShardState{
			Id:        "shard-1",
			PrimaryId: "p1-id",
			Slots:     []valkey.SlotsRange{{Start: 8192, End: 16383}},
			Nodes:     []*valkey.NodeState{p1, r1},
		}, p1, r1
	}

	t.Run("unreachable shard keeps Progressing=False, sets Degraded, and names unreachable nodes on Ready", func(t *testing.T) {
		s1, _, _ := shard1State()
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{s1}}
		state.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)
		state.NoteIncompleteForTesting("10.0.0.2", "", valkey.FailedConnection)

		r, cluster := newFixture(t, state, fixtureOpts{unreachableNodes: map[string]bool{"c-0-0": true, "c-0-1": true}})
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}})
		require.NoError(t, err)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))

		unreach := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)
		require.NotNil(t, unreach)
		assert.Equal(t, metav1.ConditionTrue, unreach.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary, unreach.Reason)

		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary, ready.Reason)
		assert.Contains(t, ready.Message, "10.0.0.1")

		degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, degraded)
		assert.Equal(t, metav1.ConditionTrue, degraded.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary, degraded.Reason)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State)

		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionFalse, prog.Status)
		assert.NotEqual(t, valkeyiov1alpha1.ReasonUpdatingNodes, prog.Reason)
	})

	t.Run("single unreachable replica keeps Progressing=False and reports NodeQueryFailed", func(t *testing.T) {
		p0 := &valkey.NodeState{Id: "p0-id", Address: "10.0.0.1", Flags: valkey.FlagMyself | valkey.FlagMaster, Info: map[string]string{"role": "master"}}
		p0.SetClusterNodesForTesting(fullTable(
			"p0-id 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191",
			"r0-id 10.0.0.2:6379@16379 slave p0-id 0 0 1 connected",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "p0-id", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{p0}},
				s1,
			},
		}
		state.NoteIncompleteForTesting("10.0.0.2", "", valkey.FailedConnection)

		r, cluster := newFixture(t, state, fixtureOpts{unreachableNodes: map[string]bool{"c-0-1": true}})
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}})
		require.NoError(t, err)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))

		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonNodeQueryFailed, ready.Reason)
		assert.Contains(t, ready.Message, "10.0.0.2")
		assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State)

		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionFalse, prog.Status)
	})

	t.Run("single unreachable primary with reachable replica does not report UpdatingNodes in steady state", func(t *testing.T) {
		r0 := &valkey.NodeState{Id: "r0-id", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
		r0.SetClusterNodesForTesting(fullTable(
			"r0-id 10.0.0.2:6379@16379 myself,slave p0-id 0 0 1 connected",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{r0}},
				s1,
			},
		}
		state.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)

		r, cluster := newFixture(t, state, fixtureOpts{unreachableNodes: map[string]bool{"c-0-0": true}})
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}})
		require.NoError(t, err)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))

		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary, ready.Reason)
		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionFalse, prog.Status)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State)
	})

	t.Run("unplanned primary crash with Ready=false keeps Reconciling rather than Progressing=False", func(t *testing.T) {
		r0 := &valkey.NodeState{Id: "r0-id", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "down"}}
		r0.SetClusterNodesForTesting(fullTable(
			"r0-id 10.0.0.2:6379@16379 myself,slave p0-id 0 0 1 connected",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{r0}},
				s1,
			},
		}
		state.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)

		r, cluster := newFixture(t, state, fixtureOpts{notReadyNodes: map[string]bool{"c-0-0": true}})
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}})
		require.NoError(t, err)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))

		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionTrue, prog.Status, "crashed pod recovery must stay Progressing=True")
		assert.Equal(t, valkeyiov1alpha1.ClusterStateReconciling, got.Status.State)
	})

	t.Run("scale-out while an unrelated replica is unreachable still reports MissingShards and Progressing=True", func(t *testing.T) {
		p0 := &valkey.NodeState{Id: "p0-id", Address: "10.0.0.1", Flags: valkey.FlagMyself | valkey.FlagMaster, Info: map[string]string{"role": "master"}}
		p0.SetClusterNodesForTesting(fullTable(
			"p0-id 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191",
			"r0-id 10.0.0.2:6379@16379 slave p0-id 0 0 1 connected",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "p0-id", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{p0}},
				s1,
			},
		}
		state.NoteIncompleteForTesting("10.0.0.2", "", valkey.FailedConnection)

		r, cluster := newFixture(t, state, fixtureOpts{
			clusterShards:    3,
			unreachableNodes: map[string]bool{"c-0-1": true},
		})
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}})
		require.NoError(t, err)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))

		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, valkeyiov1alpha1.ReasonMissingShards, ready.Reason)
		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionTrue, prog.Status)
	})

	t.Run("single unreachable primary with pending image roll still reports UpdatingNodes", func(t *testing.T) {
		r0 := &valkey.NodeState{Id: "r0-id", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
		r0.SetClusterNodesForTesting(fullTable(
			"r0-id 10.0.0.2:6379@16379 myself,slave p0-id 0 0 1 connected",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{r0}},
				s1,
			},
		}
		state.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)

		r, cluster := newFixture(t, state, fixtureOpts{
			clusterImage:     "valkey/valkey:9.1.2",
			nodeImage:        "valkey/valkey:9.0.0",
			unreachableNodes: map[string]bool{"c-0-0": true},
		})
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}})
		require.NoError(t, err)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))

		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, valkeyiov1alpha1.ReasonUpdatingNodes, ready.Reason)
		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionTrue, prog.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonUpdatingNodes, prog.Reason)
	})

	t.Run("skipped shard with pending live config change keeps Progressing=True", func(t *testing.T) {
		r0 := &valkey.NodeState{Id: "r0-id", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
		r0.SetClusterNodesForTesting(fullTable(
			"r0-id 10.0.0.2:6379@16379 myself,slave p0-id 0 0 1 connected",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{r0}},
				s1,
			},
		}
		state.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)

		r, cluster := newFixture(t, state, fixtureOpts{unreachableNodes: map[string]bool{"c-0-0": true}})
		// Simulate a maxmemory edit that reached c-0-0's spec (ObservedGeneration == Generation,
		// Ready == true) while its status.appliedLiveConfig still holds the old value.
		vn := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: "c-0-0", Namespace: cluster.Namespace}, vn))
		vn.Status.AppliedLiveConfig = configEntries(map[string]string{"maxmemory": "50mb"})
		require.NoError(t, r.Status().Update(ctx, vn))

		// shardNeedsNodeWork itself must detect the pending live config on the skipped shard.
		nodes := &valkeyiov1alpha1.ValkeyNodeList{}
		require.NoError(t, r.List(ctx, nodes, client.InNamespace(cluster.Namespace)))
		needsWork, err := r.anyShardNeedsNodeWork(ctx, cluster, nodes, state, "")
		require.NoError(t, err)
		assert.True(t, needsWork, "skipped shard with unapplied live config must still need node work")

		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}})
		require.NoError(t, err)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))

		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionTrue, prog.Status, "unfinished live config edit must keep Progressing=True")
		assert.Equal(t, valkeyiov1alpha1.ClusterStateReconciling, got.Status.State)
	})

	t.Run("recovered connectivity clears unreachable Degraded condition even while an image roll is pending", func(t *testing.T) {
		r0 := &valkey.NodeState{Id: "r0-id", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
		r0.SetClusterNodesForTesting(fullTable(
			"r0-id 10.0.0.2:6379@16379 myself,slave p0-id 0 0 1 connected",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		unreachableState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{r0}},
				s1,
			},
		}
		unreachableState.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)

		r, cluster := newFixture(t, unreachableState, fixtureOpts{unreachableNodes: map[string]bool{"c-0-0": true}})
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}

		// Pass 1: steady-state unreachable primary sets Degraded=True/SlotsHeldForUnreachablePrimary.
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))
		deg := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, deg)
		assert.Equal(t, valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary, deg.Reason)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State)

		// Pass 2: connectivity returns (every pod answers) while an image update starts rolling.
		p0 := &valkey.NodeState{Id: "p0-id", Address: "10.0.0.1", Flags: valkey.FlagMyself | valkey.FlagMaster, Info: map[string]string{"role": "master"}}
		p0.SetClusterNodesForTesting(fullTable(
			"p0-id 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191",
			"r0-id 10.0.0.2:6379@16379 slave p0-id 0 0 1 connected",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		healthyState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "p0-id", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{p0, r0}},
				s1,
			},
		}
		r.clusterStateFunc = func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			return healthyState
		}
		got.Spec.Image = "valkey/valkey:9.1.2"
		require.NoError(t, r.Update(ctx, got))

		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))

		assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable))
		assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded), "recovered connectivity must clear unreachable Degraded before early UpdatingNodes return")
		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionTrue, prog.Status)
		assert.Equal(t, valkeyiov1alpha1.ReasonUpdatingNodes, prog.Reason)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateReconciling, got.Status.State)
	})

	t.Run("semantically equal resource quantities do not trigger UpdatingNodes when steady-state unreachable", func(t *testing.T) {
		r0 := &valkey.NodeState{Id: "r0-id", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
		r0.SetClusterNodesForTesting(fullTable(
			"r0-id 10.0.0.2:6379@16379 myself,slave p0-id 0 0 1 connected",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{r0}},
				s1,
			},
		}
		state.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)

		r, cluster := newFixture(t, state, fixtureOpts{unreachableNodes: map[string]bool{"c-0-0": true}})

		// Cluster specifies 1024Mi while stored ValkeyNodes hold canonical 1Gi.
		cluster.Spec.Resources = corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1024Mi")},
		}
		require.NoError(t, r.Update(ctx, cluster))
		nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
		require.NoError(t, r.List(ctx, nodeList, client.InNamespace(cluster.Namespace)))
		for i := range nodeList.Items {
			vn := &nodeList.Items[i]
			vn.Spec.Resources = corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			}
			// Keep workloadRevision in sync with the updated Resources spec.
			require.NoError(t, setDesiredWorkloadRevision(vn))
			require.NoError(t, r.Update(ctx, vn))
		}

		require.NoError(t, r.List(ctx, nodeList, client.InNamespace(cluster.Namespace)))
		needsWork, err := r.anyShardNeedsNodeWork(ctx, cluster, nodeList, state, "")
		require.NoError(t, err)
		assert.False(t, needsWork, "1024Mi and 1Gi are semantically equal and must not trigger UpdatingNodes")

		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}})
		require.NoError(t, err)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary, ready.Reason)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State)
	})

	t.Run("steady-state unreachable preserves Degraded owned by another step such as UsersACLUnresolved", func(t *testing.T) {
		r0 := &valkey.NodeState{Id: "r0-id", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
		r0.SetClusterNodesForTesting(fullTable(
			"r0-id 10.0.0.2:6379@16379 myself,slave p0-id 0 0 1 connected",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{r0}},
				s1,
			},
		}
		state.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)

		r, cluster := newFixture(t, state, fixtureOpts{unreachableNodes: map[string]bool{"c-0-0": true}})
		// Seed a last-good internal ACL Secret and add a user whose Secret is missing
		// so reconcileUsers keeps the fallback aclfile and reports UsersACLUnresolved.
		aclSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      getInternalSecretName(cluster.Name),
				Namespace: cluster.Namespace,
			},
			Data: map[string][]byte{aclFilename: []byte("user default on nopass ~* &* +@all\n")},
		}
		require.NoError(t, controllerutil.SetControllerReference(cluster, aclSecret, r.Scheme))
		require.NoError(t, r.Create(ctx, aclSecret))
		cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
			Users: []valkeyiov1alpha1.ACLUserSpec{{
				Name: "bob",
				Password: &valkeyiov1alpha1.ACLUserPassword{
					Type:   valkeyiov1alpha1.ACLPasswordTypeSecret,
					Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: "missing-bob-pw", Keys: []string{"password"}},
				},
			}},
		}
		require.NoError(t, r.Update(ctx, cluster))
		// Keep ValkeyNode specs in sync with the ACL change so no roll is pending.
		nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
		require.NoError(t, r.List(ctx, nodeList, client.InNamespace(cluster.Namespace)))
		for i := range nodeList.Items {
			vn := &nodeList.Items[i]
			desired := buildClusterValkeyNode(cluster, i/2, i%2)
			require.NoError(t, r.setDesiredConfigRevision(ctx, desired, vn, ""))
			require.NoError(t, setDesiredWorkloadRevision(desired))
			vn.Spec = desired.Spec
			require.NoError(t, r.Update(ctx, vn))
		}

		recorder := r.Recorder.(*events.FakeRecorder)
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}
		aclWarnings := 0
		for range 3 {
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			for {
				select {
				case ev := <-recorder.Events:
					if strings.Contains(ev, valkeyiov1alpha1.ReasonUsersACLUnresolved) {
						aclWarnings++
					}
				default:
					goto drained
				}
			}
		drained:
		}

		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary, ready.Reason)
		deg := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, deg)
		assert.Equal(t, valkeyiov1alpha1.ReasonUsersACLUnresolved, deg.Reason, "steady-state unreachable must not overwrite Degraded owned by another step")
		assert.Equal(t, 1, aclWarnings, "UsersACLUnresolved warning must fire once across 3 passes, not repeat every pass")
	})

	t.Run("unreachable Degraded clears when node goes NotReady while still unreachable", func(t *testing.T) {
		r0 := &valkey.NodeState{Id: "r0-id", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
		r0.SetClusterNodesForTesting(fullTable(
			"r0-id 10.0.0.2:6379@16379 myself,slave p0-id 0 0 1 connected",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		unreachableState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{r0}},
				s1,
			},
		}
		unreachableState.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)

		r, cluster := newFixture(t, unreachableState, fixtureOpts{unreachableNodes: map[string]bool{"c-0-0": true}})
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}

		// Pass 1: steady-state unreachable sets Degraded=SlotsHeldForUnreachablePrimary.
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))
		deg := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, deg)
		assert.Equal(t, valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary, deg.Reason)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateDegraded, got.Status.State)

		// Pass 2: c-0-0 goes Ready=false while still unreachable in the scrape.
		// Pass is no longer steady-state unreachable, so the unreachable Degraded must clear.
		vn := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: "c-0-0", Namespace: cluster.Namespace}, vn))
		vn.Status.Ready = false
		require.NoError(t, r.Status().Update(ctx, vn))

		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(cluster), got))

		assert.NotNil(t, meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable))
		assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded), "leaving steady-state unreachable must clear unreachable Degraded")
		prog := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		require.NotNil(t, prog)
		assert.Equal(t, metav1.ConditionTrue, prog.Status)
		assert.Equal(t, valkeyiov1alpha1.ClusterStateReconciling, got.Status.State)
	})

	t.Run("resolved ACLApplyFailed is replaced by unreachable Degraded while active ACLApplyFailed is preserved", func(t *testing.T) {
		r0 := &valkey.NodeState{Id: "r0-id", Address: "10.0.0.2", Flags: valkey.FlagMyself | valkey.FlagSlave, Info: map[string]string{"role": "slave", "master_link_status": "up"}}
		r0.SetClusterNodesForTesting(fullTable(
			"r0-id 10.0.0.2:6379@16379 myself,slave p0-id 0 0 1 connected",
			"p0-id 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191",
			"p1-id 10.0.0.3:6379@16379 master - 0 0 2 connected 8192-16383",
			"r1-id 10.0.0.4:6379@16379 slave p1-id 0 0 2 connected",
		))
		s1, _, _ := shard1State()
		unreachableState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{Id: "shard-0", PrimaryId: "", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}}, Nodes: []*valkey.NodeState{r0}},
				s1,
			},
		}
		unreachableState.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)

		r, cluster := newFixture(t, unreachableState, fixtureOpts{unreachableNodes: map[string]bool{"c-0-0": true}})
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}

		// Seed Degraded=ACLApplyFailed with an active ACL failure on c-1-0.
		got := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		setCondition(got, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonACLApplyFailed, "ACL not applied on c-1-0", metav1.ConditionTrue)
		require.NoError(t, r.Status().Update(ctx, got))

		n10 := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Name: "c-1-0", Namespace: cluster.Namespace}, n10))
		n10.Status.Conditions = []metav1.Condition{{
			Type:   valkeyiov1alpha1.ValkeyNodeConditionACLApplied,
			Status: metav1.ConditionFalse,
			Reason: valkeyiov1alpha1.ValkeyNodeReasonApplyFailed,
		}}
		require.NoError(t, r.Status().Update(ctx, n10))

		// Pass 1: ACLApplyFailed is still active on c-1-0, so Degraded preserves it.
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		deg := meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, deg)
		assert.Equal(t, valkeyiov1alpha1.ReasonACLApplyFailed, deg.Reason)

		// Pass 2: c-1-0 recovers ACLApplied=True while c-0-0 stays unreachable.
		// The stale ACLApplyFailed must be replaced by the active unreachable reason.
		n10.Status.Conditions = []metav1.Condition{{
			Type:   valkeyiov1alpha1.ValkeyNodeConditionACLApplied,
			Status: metav1.ConditionTrue,
			Reason: "ACLApplied",
		}}
		require.NoError(t, r.Status().Update(ctx, n10))

		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, req.NamespacedName, got))
		deg = meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, deg)
		assert.Equal(t, valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary, deg.Reason)
	})
}
