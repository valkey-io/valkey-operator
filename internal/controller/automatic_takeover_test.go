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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// The lost primary is member 1, after a previous failover. Its replacement
// starts at a different IP with no slots and cannot yet earn PodReady.
func automaticFixture(t *testing.T, trigger TakeoverTrigger) *orphanTakeoverFixture {
	t.Helper()
	f := newOrphanTakeoverFixture(t, true, "unrelated", nil)
	c := f.cluster
	c.Spec.Shards = 1
	c.Spec.ReplicasPerShard = new(int32(1))
	c.Spec.Image = new("valkey/valkey:9.0.0")
	c.Spec.WorkloadType = new(valkeyv1.WorkloadTypeStatefulSet)
	c.Labels = map[string]string{automaticTakeoverLabel: "true"}
	c.Status.TakeoverPrimaries = []valkeyv1.TakeoverPrimary{{
		NodeID: "p1", ValkeyNode: "c-0-1", Host: "worker", VolumeUID: "v1", ReplicationID: "stream",
	}}
	replica := f.candidates[0].replica
	replica.SetClusterNodesForTesting("p1 10.0.0.1:6379@16379 master,fail? - 0 0 1 disconnected 0-16383\n" +
		"r1 10.0.0.2:6379@16379 myself,slave p1 0 0 1 connected\n")
	replica.ClusterInfo = map[string]string{"cluster_size": "1", "cluster_state": "fail", "cluster_slots_assigned": "16384"}
	replica.Info = map[string]string{"run_id": "server", "master_replid": "stream", "slave_repl_offset": "100",
		"master_host": "10.0.0.1", "master_port": "6379",
		"master_link_status": "down", "master_link_down_since_seconds": "10", "loading": "0", "master_sync_in_progress": "0"}
	scheme := f.reconciler.Client.Scheme()
	node := func(i int, id, ip string) *valkeyv1.ValkeyNode {
		n := buildClusterValkeyNode(c, 0, i)
		n.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(n))
		require.NoError(t, setDesiredWorkloadRevision(n))
		require.NoError(t, controllerutil.SetControllerReference(c, n, scheme))
		n.Status.PodIP, n.Status.ClusterNodeID, n.Status.PodName = ip, id, valkeyNodeResourceName(n)+"-0"
		setNodeReady(n, true)
		return n
	}
	target := node(0, replica.Id, replica.Address)
	targetPod := gatePod(target.Status.PodName, replica.Address, new(corev1.ConditionTrue))
	targetPod.Status.Conditions = append(targetPod.Status.Conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	old := node(1, "new", "10.0.0.3")
	old.Status.DataVolumeUID = "v1"
	primaryPod := gatePod(old.Status.PodName, old.Status.PodIP, nil)
	primaryPod.Spec.NodeName = "worker"
	pvc := buildValkeyNodePVC(old)
	pvc.UID, pvc.Status.Phase = "v1", corev1.ClaimBound
	for member, pod := range map[*valkeyv1.ValkeyNode]*corev1.Pod{target: targetPod, old: primaryPod} {
		pod.OwnerReferences = []metav1.OwnerReference{{Kind: "StatefulSet", Name: valkeyNodeResourceName(member), Controller: new(true)}}
		pod.Spec.Volumes = []corev1.Volume{{Name: dataVolumeName, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: valkeyNodePVCName(member)},
		}}}
	}
	host := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}
	if trigger == NodeOutOfService {
		host.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeOutOfService, Effect: corev1.TaintEffectNoExecute}}
		host.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
		old.Status.ClusterNodeID, old.Status.PodIP = "p1", ""
		setNodeReady(old, false)
		primaryPod.Spec.NodeName = ""
		primaryPod.Status = corev1.PodStatus{Phase: corev1.PodPending}
	} else {
		if trigger == VolumeReplaced {
			old.Status.DataVolumeUID, pvc.UID = "v2", "v2"
		}
		replacement := orphanTestNode("new", "new 10.0.0.3:6379@16379 myself,master - 0 0 0 connected")
		replacement.Port = 6379
		replacement.Info, replacement.Address, replacement.Client = map[string]string{"loading": "0"}, old.Status.PodIP, f.client
		f.state.PendingNodes = []*valkey.NodeState{replacement}
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c, target, old, targetPod, primaryPod, pvc, host).
		WithStatusSubresource(c, target).Build()
	pool := valkey.NewPool(valkey.DefaultIdleTTL, vclient.NewClient)
	t.Cleanup(pool.Close)
	f.reconciler = &ValkeyClusterReconciler{Client: cl, APIReader: cl, Scheme: scheme, Recorder: events.NewFakeRecorder(100),
		ValkeyClients:     NewClientProvider(cl, cl, pool),
		AutomaticTakeover: TakeoverPolicy{trigger: 0},
		clusterStateFunc:  func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState { return f.state },
	}
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(c), c))
	require.NoError(t, cl.List(t.Context(), f.nodes))
	return f
}

func reconcileTakeover(t *testing.T, f *orphanTakeoverFixture) *valkeyv1.ValkeyCluster {
	t.Helper()
	key := client.ObjectKeyFromObject(f.cluster)
	_, err := f.reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	stored := &valkeyv1.ValkeyCluster{}
	require.NoError(t, f.reconciler.Get(t.Context(), key, stored))
	return stored
}

func TestRememberTakeoverPrimaries(t *testing.T) {
	f := automaticFixture(t, PrimaryIdentityChanged)
	ctx := t.Context()
	p := f.state.PendingNodes[0]
	p.SetClusterNodesForTesting("new 10.0.0.3:6379@16379 myself,master - 0 0 1 connected 0-16383")
	p.ClusterInfo = map[string]string{"cluster_state": "ok"}
	p.Info["master_replid"] = "new-stream"
	healthy := &valkey.ClusterState{Shards: []*valkey.ShardState{{PrimaryId: p.Id, Nodes: []*valkey.NodeState{p}}}}
	pod := &corev1.Pod{}
	require.NoError(t, f.reconciler.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "valkey-c-0-1-0"}, pod))
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	require.NoError(t, f.reconciler.Status().Update(ctx, pod))

	require.NoError(t, f.reconciler.rememberPrimaries(ctx, f.cluster, healthy, f.nodes))
	assert.Equal(t, []valkeyv1.TakeoverPrimary{{
		NodeID: "new", ValkeyNode: "c-0-1", Host: "worker", VolumeUID: "v1", ReplicationID: "new-stream",
	}}, f.cluster.Status.TakeoverPrimaries)
	version := f.cluster.ResourceVersion
	require.NoError(t, f.reconciler.rememberPrimaries(ctx, f.cluster, healthy, f.nodes))
	assert.Equal(t, version, f.cluster.ResourceVersion)

	stale := f.cluster.DeepCopy()
	require.NoError(t, f.reconciler.consumePrimary(ctx, f.cluster, p.Id))
	require.Error(t, f.reconciler.consumePrimary(ctx, stale, p.Id), "two operators cannot claim the same primary")
	delete(f.cluster.Labels, automaticTakeoverLabel)
	require.NoError(t, f.reconciler.rememberPrimaries(ctx, f.cluster, healthy, f.nodes))
	assert.Empty(t, f.cluster.Status.TakeoverPrimaries)
}

func TestReconcileAutomaticTakeover(t *testing.T) {
	for _, trigger := range []TakeoverTrigger{PrimaryIdentityChanged, VolumeReplaced, NodeOutOfService} {
		t.Run(string(trigger), func(t *testing.T) {
			f := automaticFixture(t, trigger)
			// Exactly at the minimum for this signal. The others have longer waits.
			f.reconciler.AutomaticTakeover = TakeoverPolicy{PrimaryIdentityChanged: time.Hour, VolumeReplaced: time.Hour, NodeOutOfService: time.Hour}
			f.reconciler.AutomaticTakeover[trigger] = 10 * time.Second
			f.client.beforeCall = func() {
				c := &valkeyv1.ValkeyCluster{}
				require.NoError(t, f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.cluster), c))
				assert.Empty(t, c.Status.TakeoverPrimaries)
				assert.Equal(t, "unrelated", c.Annotations[forceTakeoverAnnotation])
			}
			stored := reconcileTakeover(t, f)
			require.Equal(t, 1, f.client.takeovers)
			require.NotNil(t, stored.Status.State)
			assert.Equal(t, valkeyv1.ClusterStateReconciling, *stored.Status.State)
			assert.Equal(t, "Waiting for topology after automatic takeover", meta.FindStatusCondition(stored.Status.Conditions, valkeyv1.ConditionReady).Message)
			assert.Empty(t, stored.Status.TakeoverPrimaries)
			assert.Equal(t, "unrelated", stored.Annotations[forceTakeoverAnnotation])
		})
	}
}

func TestAutomaticTakeoverWaitsForEvidence(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*orphanTakeoverFixture)
	}{
		{"operator default", func(f *orphanTakeoverFixture) { f.reconciler.AutomaticTakeover = nil }},
		{"within link downtime", func(f *orphanTakeoverFixture) {
			f.reconciler.AutomaticTakeover[PrimaryIdentityChanged] = 11 * time.Second
		}},
		{"not labelled", func(f *orphanTakeoverFixture) { delete(f.cluster.Labels, automaticTakeoverLabel) }},
		{"different trigger", func(f *orphanTakeoverFixture) {
			f.reconciler.AutomaticTakeover = TakeoverPolicy{VolumeReplaced: 0}
		}},
		{"primary still loading", func(f *orphanTakeoverFixture) { f.state.PendingNodes[0].Info["loading"] = "1" }},
		{"primary still answers", func(f *orphanTakeoverFixture) { f.state.NoteIncompleteForTesting("10.0.0.1", "p1", "CLUSTER INFO") }},
		{"new ID at unrelated address", func(f *orphanTakeoverFixture) { f.state.PendingNodes[0].Address = "10.0.0.99" }},
		{"old replication link up", func(f *orphanTakeoverFixture) { f.candidates[0].replica.Info["master_link_status"] = "up" }},
		{"unknown replication source", func(f *orphanTakeoverFixture) { delete(f.candidates[0].replica.Info, "master_host") }},
		{"never synced", func(f *orphanTakeoverFixture) { f.candidates[0].replica.Info["master_link_down_since_seconds"] = "-1" }},
		{"syncing", func(f *orphanTakeoverFixture) { f.candidates[0].replica.Info["master_sync_in_progress"] = "1" }},
		{"empty offset", func(f *orphanTakeoverFixture) { f.candidates[0].replica.Info["slave_repl_offset"] = "0" }},
		{"different stream", func(f *orphanTakeoverFixture) { f.candidates[0].replica.Info["master_replid"] = "new" }},
		{"sibling still connected", func(f *orphanTakeoverFixture) {
			sibling := orphanTestNode("r2", "r2 10.0.0.4:6379@16379 myself,slave p1 0 0 1 connected",
				"p1 10.0.0.1:6379@16379 master,fail? - 0 0 1 disconnected 0-16383")
			sibling.ClusterInfo = f.candidates[0].replica.ClusterInfo
			sibling.Info = map[string]string{"master_link_status": "up"}
			f.state.Shards[0].Nodes = append(f.state.Shards[0].Nodes, sibling)
		}},
		{"nofailover", func(f *orphanTakeoverFixture) {
			f.candidates[0].replica.SetClusterNodesForTesting("p1 10.0.0.1:6379@16379 master,fail? - 0 0 1 disconnected 0-16383\n" +
				"r1 10.0.0.2:6379@16379 myself,slave,nofailover p1 0 0 1 connected")
		}},
		{"unknown size", func(f *orphanTakeoverFixture) { delete(f.candidates[0].replica.ClusterInfo, "cluster_size") }},
		{"no previous observation", func(f *orphanTakeoverFixture) { f.cluster.Status.TakeoverPrimaries = nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := automaticFixture(t, PrimaryIdentityChanged)
			tt.change(f)
			ok := f.reconciler.tryAutomaticTakeover(t.Context(), f.cluster, f.state, f.candidates, nil)
			assert.False(t, ok)
			assert.Zero(t, f.client.takeovers)
		})
	}
}

func TestAutomaticTakeoverNeedsExplicitFencing(t *testing.T) {
	for _, tc := range []string{"deleted host", "heartbeat lost", "host ready", "pod moved"} {
		t.Run(tc, func(t *testing.T) {
			f := automaticFixture(t, NodeOutOfService)
			host := &corev1.Node{}
			require.NoError(t, f.reconciler.Get(t.Context(), client.ObjectKey{Name: "worker"}, host))
			switch tc {
			case "deleted host":
				require.NoError(t, f.reconciler.Delete(t.Context(), host))
			case "heartbeat lost":
				host.Spec.Taints = nil
				require.NoError(t, f.reconciler.Update(t.Context(), host))
			case "host ready":
				host.Status.Conditions[0].Status = corev1.ConditionTrue
				require.NoError(t, f.reconciler.Status().Update(t.Context(), host))
			case "pod moved":
				pod := &corev1.Pod{}
				require.NoError(t, f.reconciler.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "valkey-c-0-1-0"}, pod))
				pod.Spec.NodeName = "other"
				require.NoError(t, f.reconciler.Update(t.Context(), pod))
			}
			c := reconcileTakeover(t, f)
			assert.Zero(t, f.client.takeovers)
			assert.Len(t, c.Status.TakeoverPrimaries, 1)
			assert.Equal(t, valkeyv1.ReasonAwaitingManualTakeover, meta.FindStatusCondition(c.Status.Conditions, valkeyv1.ConditionDegraded).Reason)
		})
	}
}

func TestAutomaticTakeoverDoesNotRetry(t *testing.T) {
	for _, approval := range []string{"unrelated", "p1,unrelated"} {
		t.Run(approval, func(t *testing.T) {
			f := automaticFixture(t, PrimaryIdentityChanged)
			f.cluster.Annotations[forceTakeoverAnnotation] = approval
			require.NoError(t, f.reconciler.Update(t.Context(), f.cluster))
			f.client.err = errors.New("lost reply")
			c := reconcileTakeover(t, f)
			require.Equal(t, 1, f.client.takeovers)
			assert.Empty(t, c.Status.TakeoverPrimaries)
			assert.Equal(t, "unrelated", c.Annotations[forceTakeoverAnnotation])
			f.client.err = nil
			c = reconcileTakeover(t, f)
			assert.Equal(t, 1, f.client.takeovers)
			assert.Equal(t, valkeyv1.ReasonAwaitingManualTakeover, meta.FindStatusCondition(c.Status.Conditions, valkeyv1.ConditionDegraded).Reason)
		})
	}
}

func TestAutomaticTakeoverRechecks(t *testing.T) {
	t.Run("replacement at the replication endpoint", func(t *testing.T) {
		f := automaticFixture(t, PrimaryIdentityChanged)
		f.candidates[0].replica.Info["master_host"] = f.state.PendingNodes[0].Address
		c := reconcileTakeover(t, f)
		require.Zero(t, f.client.takeovers)
		assert.Len(t, c.Status.TakeoverPrimaries, 1)
		assert.Equal(t, valkeyv1.ReasonAwaitingManualTakeover, meta.FindStatusCondition(c.Status.Conditions, valkeyv1.ConditionDegraded).Reason)
	})
	t.Run("replication endpoint changed during verification", func(t *testing.T) {
		f := automaticFixture(t, VolumeReplaced)
		f.reconciler.clusterStateFunc = func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
			f.candidates[0].replica.Info["master_host"] = f.state.PendingNodes[0].Address
			return f.state
		}
		assert.False(t, f.reconciler.tryAutomaticTakeover(t.Context(), f.cluster, f.state, f.candidates, nil))
		assert.Zero(t, f.client.takeovers)
	})
	t.Run("unmet readiness gate on the replacement", func(t *testing.T) {
		f := automaticFixture(t, PrimaryIdentityChanged)
		pod := &corev1.Pod{}
		require.NoError(t, f.reconciler.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "valkey-c-0-1-0"}, pod))
		pod.Spec.ReadinessGates = append(pod.Spec.ReadinessGates, corev1.PodReadinessGate{ConditionType: "example.com/ready"})
		require.NoError(t, f.reconciler.Update(t.Context(), pod))
		assert.False(t, f.reconciler.tryAutomaticTakeover(t.Context(), f.cluster, f.state, f.candidates, nil))
		assert.Zero(t, f.client.takeovers)
	})
	t.Run("fence lifted during the second scrape", func(t *testing.T) {
		f := automaticFixture(t, NodeOutOfService)
		f.reconciler.clusterStateFunc = func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
			host := &corev1.Node{}
			require.NoError(t, f.reconciler.Get(t.Context(), client.ObjectKey{Name: "worker"}, host))
			host.Spec.Taints = nil
			require.NoError(t, f.reconciler.Update(t.Context(), host))
			return f.state
		}
		ok := f.reconciler.tryAutomaticTakeover(t.Context(), f.cluster, f.state, f.candidates, nil)
		assert.False(t, ok)
		assert.Len(t, f.cluster.Status.TakeoverPrimaries, 1)
	})
	t.Run("a ready sibling did not answer", func(t *testing.T) {
		f := automaticFixture(t, PrimaryIdentityChanged)
		sibling := f.nodes.Items[0].DeepCopy()
		sibling.Name, sibling.ResourceVersion = "c-0-2", ""
		sibling.Status.ClusterNodeID, sibling.Status.PodIP = "r2", "10.0.0.4"
		require.NoError(t, f.reconciler.Create(t.Context(), sibling))
		f.cluster.Spec.ReplicasPerShard = new(int32(2))
		require.NoError(t, f.reconciler.Update(t.Context(), f.cluster))
		f.state.NoteIncompleteForTesting(sibling.Status.PodIP, "", valkey.FailedConnection)
		ok := f.reconciler.tryAutomaticTakeover(t.Context(), f.cluster, f.state, f.candidates, nil)
		assert.False(t, ok)
	})
	t.Run("replacement stopped before the command", func(t *testing.T) {
		f := automaticFixture(t, PrimaryIdentityChanged)
		f.reconciler.clusterStateFunc = func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
			return &valkey.ClusterState{Shards: f.state.Shards}
		}
		ok := f.reconciler.tryAutomaticTakeover(t.Context(), f.cluster, f.state, f.candidates, nil)
		assert.False(t, ok)
		assert.Len(t, f.cluster.Status.TakeoverPrimaries, 1)
	})
	t.Run("policy revoked after the first scrape", func(t *testing.T) {
		f := automaticFixture(t, PrimaryIdentityChanged)
		current := f.cluster.DeepCopy()
		delete(current.Labels, automaticTakeoverLabel)
		require.NoError(t, f.reconciler.Update(t.Context(), current))
		ok := f.reconciler.tryAutomaticTakeover(t.Context(), f.cluster, f.state, f.candidates, nil)
		assert.False(t, ok)
	})
	t.Run("the replica now sees quorum", func(t *testing.T) {
		f := automaticFixture(t, PrimaryIdentityChanged)
		f.reconciler.clusterStateFunc = func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
			f.candidates[0].replica.ClusterInfo["cluster_state"] = "ok"
			return f.state
		}
		ok := f.reconciler.tryAutomaticTakeover(t.Context(), f.cluster, f.state, f.candidates, nil)
		assert.False(t, ok)
	})
	t.Run("status patch conflict", func(t *testing.T) {
		f := automaticFixture(t, PrimaryIdentityChanged)
		attempts := 0
		f.reconciler.Client = interceptor.NewClient(f.reconciler.Client.(client.WithWatch), interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, _ string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				attempts++
				c := f.cluster.DeepCopy()
				c.Annotations[valkeyv1.AnnotationPauseReconciliation] = "true"
				require.NoError(t, cl.Update(ctx, c))
				return cl.Status().Patch(ctx, obj, patch, opts...)
			},
		})
		ok := f.reconciler.tryAutomaticTakeover(t.Context(), f.cluster, f.state, f.candidates, nil)
		assert.False(t, ok)
		assert.Equal(t, 1, attempts)
		assert.Len(t, f.cluster.Status.TakeoverPrimaries, 1)
	})
}
