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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// testNow is the time pickPods runs at in these tests.
var testNow = time.Unix(1000, 0)

// podAt returns a Ready pod created at the given second with the given IP,
// its containers ready. A terminating pod is inside its grace period at
// testNow.
func podAt(name string, created int, ip string, terminating bool) corev1.Pod {
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(time.Unix(int64(created), 0))},
		Status: corev1.PodStatus{
			PodIP: ip,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "server", Ready: true}, {Name: "metrics-exporter", Ready: true}},
		},
	}
	if terminating {
		pod.DeletionTimestamp = &metav1.Time{Time: testNow.Add(20 * time.Second)}
	}
	return pod
}

// onLostNode returns the pod as the node lifecycle controller leaves one whose
// node stopped heartbeating: Ready flipped to False with no reason, while the
// kubelet's ContainersReady and container statuses still say ready.
func onLostNode(pod corev1.Pod) corev1.Pod {
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionFalse},
		{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
	}
	return pod
}

// sidecarExited returns the pod as the kubelet reports it when a sidecar
// without a preStop has exited during termination while the server still
// answers its probe: the pod is not Ready, the server container is.
func sidecarExited(pod corev1.Pod) corev1.Pod {
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: "ContainersNotReady"},
		{Type: corev1.ContainersReady, Status: corev1.ConditionFalse, Reason: "ContainersNotReady"},
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "server", Ready: true}, {Name: "metrics-exporter", Ready: false}}
	return pod
}

// serverHung returns the pod with its server container failing its probe.
func serverHung(pod corev1.Pod) corev1.Pod {
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: "ContainersNotReady"},
		{Type: corev1.ContainersReady, Status: corev1.ConditionFalse, Reason: "ContainersNotReady"},
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "server", Ready: false}, {Name: "metrics-exporter", Ready: true}}
	return pod
}

// pastDeadline returns the pod with its deletion deadline well behind testNow,
// as a pod whose kubelet stopped acting on it after the deletion.
func pastDeadline(pod corev1.Pod) corev1.Pod {
	pod.DeletionTimestamp = &metav1.Time{Time: testNow.Add(-2 * terminatingPodSlack)}
	return pod
}

func TestPickPods(t *testing.T) {
	t.Run("the replacement is current and the old pod is terminating, whatever the list order", func(t *testing.T) {
		for _, pods := range [][]corev1.Pod{
			{podAt("old", 100, "10.0.0.1", true), podAt("new", 200, "10.0.0.2", false)},
			{podAt("new", 200, "10.0.0.2", false), podAt("old", 100, "10.0.0.1", true)},
		} {
			current, terminating := pickPods(pods, testNow)
			require.NotNil(t, current)
			assert.Equal(t, "new", current.Name)
			assert.Equal(t, []string{"10.0.0.1"}, terminatingPodIPs(terminating))
		}
	})

	for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
		t.Run("a newer "+string(phase)+" pod does not replace the running pod", func(t *testing.T) {
			running := podAt("running", 100, "10.0.0.1", false)
			running.Status.Phase = corev1.PodRunning
			finished := podAt("finished", 200, "10.0.0.2", false)
			finished.Status.Phase = phase
			finished.Status.Conditions = nil
			finished.Status.ContainerStatuses = nil

			current, terminating := pickPods([]corev1.Pod{running, finished}, testNow)
			require.NotNil(t, current)
			assert.Equal(t, running.Name, current.Name)
			assert.Empty(t, terminating)

			current, terminating = pickPods([]corev1.Pod{finished}, testNow)
			require.NotNil(t, current)
			assert.Equal(t, finished.Name, current.Name, "a finished-only pod is still reported")
			assert.Empty(t, terminating)
		})
	}

	t.Run("a replacement deleted in its turn joins the terminating pods, newest first", func(t *testing.T) {
		// The original primary keeps serving through its preStop while the
		// first replacement is deleted too and a second one starts. Both
		// terminating pods stay visible, so the primary is still scraped.
		current, terminating := pickPods([]corev1.Pod{
			podAt("old", 100, "10.0.0.1", true), podAt("first", 200, "10.0.0.2", true), podAt("second", 300, "10.0.0.3", false),
		}, testNow)
		assert.Equal(t, "second", current.Name)
		assert.Equal(t, []string{"10.0.0.2", "10.0.0.1"}, terminatingPodIPs(terminating))
	})

	t.Run("a terminating pod on its own is current", func(t *testing.T) {
		current, terminating := pickPods([]corev1.Pod{podAt("old", 100, "10.0.0.1", true)}, testNow)
		require.NotNil(t, current)
		assert.Equal(t, "old", current.Name)
		assert.Empty(t, terminating)
	})

	t.Run("the newest of two live pods is current and the other is not terminating", func(t *testing.T) {
		current, terminating := pickPods([]corev1.Pod{podAt("a", 100, "10.0.0.1", false), podAt("b", 200, "10.0.0.2", false)}, testNow)
		assert.Equal(t, "b", current.Name)
		assert.Empty(t, terminating)
	})

	t.Run("a terminating pod on a lost node is not counted next to a replacement", func(t *testing.T) {
		current, terminating := pickPods([]corev1.Pod{onLostNode(podAt("old", 100, "10.0.0.1", true)), podAt("new", 200, "10.0.0.2", false)}, testNow)
		assert.Equal(t, "new", current.Name)
		assert.Empty(t, terminating)
	})

	t.Run("a terminating pod whose server stopped answering is not counted either", func(t *testing.T) {
		current, terminating := pickPods([]corev1.Pod{serverHung(podAt("old", 100, "10.0.0.1", true)), podAt("new", 200, "10.0.0.2", false)}, testNow)
		assert.Equal(t, "new", current.Name)
		assert.Empty(t, terminating)
	})

	t.Run("a terminating pod whose sidecar exited still counts while its server answers", func(t *testing.T) {
		// The exporter has no preStop, so it exits at once and the pod's own
		// Ready condition goes False for the whole termination.
		current, terminating := pickPods([]corev1.Pod{sidecarExited(podAt("old", 100, "10.0.0.1", true)), podAt("new", 200, "10.0.0.2", false)}, testNow)
		assert.Equal(t, "new", current.Name)
		assert.Equal(t, []string{"10.0.0.1"}, terminatingPodIPs(terminating))
	})

	t.Run("a terminating pod on a lost node is still current on its own", func(t *testing.T) {
		current, terminating := pickPods([]corev1.Pod{onLostNode(podAt("old", 100, "10.0.0.1", true))}, testNow)
		require.NotNil(t, current)
		assert.Equal(t, "old", current.Name)
		assert.Empty(t, terminating)
	})

	t.Run("an older terminating pod that answers is kept while a newer one on a lost node is dropped", func(t *testing.T) {
		current, terminating := pickPods([]corev1.Pod{
			podAt("old", 100, "10.0.0.1", true), onLostNode(podAt("first", 200, "10.0.0.2", true)), podAt("second", 300, "10.0.0.3", false),
		}, testNow)
		assert.Equal(t, "second", current.Name)
		assert.Equal(t, []string{"10.0.0.1"}, terminatingPodIPs(terminating))
	})

	t.Run("a terminating pod well past its deletion deadline is not counted", func(t *testing.T) {
		// A drain deleted the pod and its node went away before it exited:
		// the sidecar had already left, so nobody flips Ready any more.
		current, terminating := pickPods([]corev1.Pod{pastDeadline(sidecarExited(podAt("old", 100, "10.0.0.1", true))), podAt("new", 200, "10.0.0.2", false)}, testNow)
		assert.Equal(t, "new", current.Name)
		assert.Empty(t, terminating)
	})

	t.Run("a pod not Ready only for a readiness gate is not taken for a lost node", func(t *testing.T) {
		pod := podAt("old", 100, "10.0.0.1", true)
		pod.Status.Conditions[0] = corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: podReasonReadinessGatesNotReady}
		current, terminating := pickPods([]corev1.Pod{pod, podAt("new", 200, "10.0.0.2", false)}, testNow)
		assert.Equal(t, "new", current.Name)
		assert.Equal(t, []string{"10.0.0.1"}, terminatingPodIPs(terminating))
	})

	t.Run("a terminating pod without an IP is nothing to dial", func(t *testing.T) {
		current, terminating := pickPods([]corev1.Pod{podAt("old", 100, "", true), podAt("new", 200, "10.0.0.2", false)}, testNow)
		assert.Equal(t, "new", current.Name)
		assert.Empty(t, terminating)
	})

	t.Run("no terminating pod gives a nil list, as the API returns it", func(t *testing.T) {
		_, terminating := pickPods([]corev1.Pod{podAt("new", 200, "10.0.0.2", false)}, testNow)
		assert.Nil(t, terminatingPodIPs(terminating))
	})

	t.Run("no pod", func(t *testing.T) {
		current, terminating := pickPods(nil, testNow)
		assert.Nil(t, current)
		assert.Empty(t, terminating)
	})
}

// A terminating primary that still serves beside its replacement stays the
// shard's primary for the cluster controller: it is scraped, found, and the
// replacements are attached to it rather than handed its slots.
func TestTerminatingPodIsStillTheShardPrimary(t *testing.T) {
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"}},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.11", TerminatingPodIPs: []string{"10.0.0.21", "10.0.0.1"}}},
		{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"}},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.12"}},
	}}
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{{Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
			Nodes: []*valkey.NodeState{{Id: "p0", Address: "10.0.0.1", Flags: valkey.FlagMaster}}}},
		PendingNodes: []*valkey.NodeState{
			{Id: "n11", Address: "10.0.0.11", Flags: valkey.FlagMaster},
			{Id: "n12", Address: "10.0.0.12", Flags: valkey.FlagMaster},
		},
	}

	assert.ElementsMatch(t, []string{"10.0.0.11", "10.0.0.21", "10.0.0.1", "10.0.0.12"}, nodeAddresses(nodes))

	id, ip := findShardPrimary(state, 0, nodes)
	assert.Equal(t, "p0", id)
	assert.Equal(t, "10.0.0.1", ip, "the address to reach the primary at is the terminating pod's, even behind a newer one")
	assert.True(t, shardExistsInTopology(state, 0, nodes))
	assert.Equal(t, 0, nodeIndexForAddress("10.0.0.1", nodes))
	role, shard := nodeRoleAndShard("10.0.0.1", nodes)
	assert.Equal(t, RolePrimary, role)
	assert.Equal(t, 0, shard)
	assert.True(t, isMemberAddress(nodes.Items, state, "10.0.0.1"), "a failing entry for the terminating pod is not forgotten while it answers")
	assert.False(t, isMemberAddress(nodes.Items, state, "10.0.0.21"), "a terminating pod that stopped answering is forgotten, pod object or not")
	assert.True(t, isMemberAddress(nodes.Items, state, "10.0.0.12"), "a node's own pod is never forgotten on its address")
	assert.False(t, isMemberAddress(nodes.Items, state, ""))
	assert.False(t, hasNodeWithPodIP(nodes.Items, "10.0.0.1"), "the plain pod IP match stays on the current pod")
}

func TestShardMemberCountCountsEachNodeOnce(t *testing.T) {
	// Node 0's old pod is still the primary at 10.0.0.1 and its replacement at
	// 10.0.0.4 already replicates from it. Node 1 has not joined yet.
	shard := &valkey.ShardState{Nodes: []*valkey.NodeState{
		{Address: "10.0.0.1"},
		{Address: "10.0.0.4"},
	}}
	nodes := []valkeyiov1alpha1.ValkeyNode{
		{Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.4", TerminatingPodIPs: []string{"10.0.0.1"}}},
		{Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.2"}},
	}
	assert.Equal(t, 1, shardMemberCount(shard, nodes), "a terminating pod and its replacement are one node")

	shard.Nodes = append(shard.Nodes, &valkey.NodeState{Address: "10.0.0.2"})
	assert.Equal(t, 2, shardMemberCount(shard, nodes))

	assert.Equal(t, 3, shardMemberCount(shard, nil), "without the nodes every address counts")
}

func TestExcessNodeDeletableWithTerminatingPods(t *testing.T) {
	syncedReplica := func(id, addr string) *valkey.NodeState {
		return &valkey.NodeState{
			Id:      id,
			Address: addr,
			Flags:   valkey.FlagSlave,
			Info:    map[string]string{"master_link_status": "up"},
		}
	}
	cluster := func() *valkeyiov1alpha1.ValkeyCluster {
		return &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: new(int32(1))},
		}
	}

	t.Run("hands off when excess node's terminating pod is primary and replacement is already a replica", func(t *testing.T) {
		var failoverTargets []*valkey.NodeState
		origFailover := proactiveFailoverFn
		proactiveFailoverFn = func(_ context.Context, _ events.EventRecorder, _ *valkeyiov1alpha1.ValkeyCluster, _ *valkey.ShardState, targets []*valkey.NodeState) error {
			failoverTargets = targets
			return nil
		}
		t.Cleanup(func() { proactiveFailoverFn = origFailover })

		excess := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-2", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "2"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.22", TerminatingPodIPs: []string{"10.0.0.2"}},
		}
		kept0 := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-0", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.10"},
		}
		kept1 := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.11"},
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{kept0, kept1, excess}}

		oldPrimary := &valkey.NodeState{Id: "p2", Address: "10.0.0.2", Flags: valkey.FlagMaster}
		replacement := syncedReplica("r22", "10.0.0.22")
		keptRep := syncedReplica("r0", "10.0.0.10")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p2", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{oldPrimary, replacement, keptRep},
			}},
		}

		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(8)}
		deletable := r.excessNodeDeletable(context.Background(), cluster(), state, nodes, &excess, 0, 2)
		assert.False(t, deletable, "excess node must not be deleted while its terminating pod still holds the primary")
		require.Len(t, failoverTargets, 1)
		assert.Equal(t, "10.0.0.10", failoverTargets[0].Address)
	})

	t.Run("hands off when excess node's terminating pod is primary and replacement is still pending", func(t *testing.T) {
		called := false
		origFailover := proactiveFailoverFn
		proactiveFailoverFn = func(_ context.Context, _ events.EventRecorder, _ *valkeyiov1alpha1.ValkeyCluster, _ *valkey.ShardState, _ []*valkey.NodeState) error {
			called = true
			return nil
		}
		t.Cleanup(func() { proactiveFailoverFn = origFailover })

		excess := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-2", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "2"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.22", TerminatingPodIPs: []string{"10.0.0.2"}},
		}
		kept0 := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-0", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.10"},
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{kept0, excess}}

		oldPrimary := &valkey.NodeState{Id: "p2", Address: "10.0.0.2", Flags: valkey.FlagMaster}
		keptRep := syncedReplica("r0", "10.0.0.10")
		pendingRep := &valkey.NodeState{Id: "n22", Address: "10.0.0.22", Flags: valkey.FlagMaster}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p2", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{oldPrimary, keptRep},
			}},
			PendingNodes: []*valkey.NodeState{pendingRep},
		}

		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(8)}
		deletable := r.excessNodeDeletable(context.Background(), cluster(), state, nodes, &excess, 0, 2)
		assert.False(t, deletable)
		assert.True(t, called, "must fail over the terminating primary instead of treating the node as pending")
	})

	t.Run("does not promote a terminating replica during scale-in", func(t *testing.T) {
		var failoverTargets []*valkey.NodeState
		origFailover := proactiveFailoverFn
		proactiveFailoverFn = func(_ context.Context, _ events.EventRecorder, _ *valkeyiov1alpha1.ValkeyCluster, _ *valkey.ShardState, targets []*valkey.NodeState) error {
			failoverTargets = targets
			return nil
		}
		t.Cleanup(func() { proactiveFailoverFn = origFailover })

		excess := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-2", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "2"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
		}
		kept0 := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-0", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.20", TerminatingPodIPs: []string{"10.0.0.10"}},
		}
		kept1 := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.11"},
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{kept0, kept1, excess}}

		primary := &valkey.NodeState{Id: "p2", Address: "10.0.0.2", Flags: valkey.FlagMaster}
		terminatingRep := syncedReplica("r10", "10.0.0.10")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id: "s0", PrimaryId: "p2", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
				Nodes: []*valkey.NodeState{primary, terminatingRep},
			}},
		}

		r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(8)}
		deletable := r.excessNodeDeletable(context.Background(), cluster(), state, nodes, &excess, 0, 2)
		assert.False(t, deletable)
		assert.Empty(t, failoverTargets, "must not promote a terminating replica")

		// Once a non-terminating kept replica is synced, only it is targeted.
		liveRep := syncedReplica("r11", "10.0.0.11")
		state.Shards[0].Nodes = append(state.Shards[0].Nodes, liveRep)
		deletable = r.excessNodeDeletable(context.Background(), cluster(), state, nodes, &excess, 0, 2)
		assert.False(t, deletable)
		require.Len(t, failoverTargets, 1)
		assert.Equal(t, "10.0.0.11", failoverTargets[0].Address)
	})

	t.Run("shardHasSyncedKeptReplica ignores a terminating replica", func(t *testing.T) {
		kept0 := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-0", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.10"},
		}
		kept1 := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.21", TerminatingPodIPs: []string{"10.0.0.11"}},
		}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{kept0, kept1}}

		primary := &valkey.NodeState{Id: "p0", Address: "10.0.0.10", Flags: valkey.FlagMaster}
		terminatingRep := syncedReplica("r11", "10.0.0.11")
		terminatingRep.SetClusterNodesForTesting("r11 10.0.0.11:6379@16379 myself,slave p0 0 0 1 connected\n")
		shard := &valkey.ShardState{
			Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
			Nodes: []*valkey.NodeState{primary, terminatingRep},
		}
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{shard}}

		assert.False(t, shardHasSyncedKeptReplica(state, shard, nodes, 1),
			"must not count an exiting terminating replica as a surviving scale-in backup")

		liveRep := syncedReplica("r21", "10.0.0.21")
		liveRep.SetClusterNodesForTesting("r21 10.0.0.21:6379@16379 myself,slave p0 0 0 1 connected\n")
		shard.Nodes = append(shard.Nodes, liveRep)
		assert.True(t, shardHasSyncedKeptReplica(state, shard, nodes, 1),
			"once the replacement replica is synced, the shard has a surviving backup")
	})
}
