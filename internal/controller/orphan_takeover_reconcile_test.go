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
	"fmt"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// newOrphanReconcileFixture adds a second shard to the orphan fixture. Its
// replica can hold the node-update phase while shard 0 waits for recovery.
func newOrphanReconcileFixture(t *testing.T, persistent bool, annotation string, holdRoll, unschedulable, staleAddress bool) *orphanTakeoverFixture {
	t.Helper()
	f := newOrphanTakeoverFixture(t, persistent, annotation, nil)
	f.cluster.Spec.Shards = 2
	f.cluster.Spec.ReplicasPerShard = new(int32(1))
	f.cluster.Spec.Image = new("valkey/valkey:9.0.0")
	f.cluster.Spec.WorkloadType = new(valkeyiov1alpha1.WorkloadTypeStatefulSet)

	replica := f.state.Shards[0].Nodes[0]
	replica.ShardId = "s0"
	replica.Port = DefaultPort
	replica.ClusterInfo["cluster_size"] = "2"
	primary := &valkey.NodeState{
		Id: "p2", Address: "10.0.1.1", Port: DefaultPort, ShardId: "s1", Client: f.client,
		ClusterInfo: map[string]string{"cluster_size": "2"},
	}
	primary.SetClusterNodesForTesting("p2 10.0.1.1:6379@16379 myself,master - 0 0 1 connected 8192-16383\n")
	f.state.Shards = append(f.state.Shards, &valkey.ShardState{
		Id: "s1", PrimaryId: "p2", Slots: []valkey.SlotsRange{{Start: 8192, End: 16383}}, Nodes: []*valkey.NodeState{primary},
	})
	if staleAddress {
		replica.SetClusterNodesForTesting("p1 10.0.0.1:6379@16379 master,fail - 0 0 1 connected 0-8191\n" +
			"r1 10.0.0.2:6379@16379 myself,slave p1 0 0 1 connected\n" +
			"p2 10.0.1.9:6379@16379 master,fail? - 0 0 1 disconnected 8192-16383\n")
	}

	scheme := f.reconciler.Client.Scheme()
	objects := []client.Object{f.cluster}
	for shard := range 2 {
		for index := range 2 {
			node := buildClusterValkeyNode(f.cluster, shard, index)
			node.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node))
			require.NoError(t, setDesiredWorkloadRevision(node))
			require.NoError(t, controllerutil.SetControllerReference(f.cluster, node, scheme))
			setNodeReady(node, true)
			switch {
			case shard == 0 && index == 0:
				node.Status.PodIP = "10.0.0.1"
				setNodeReady(node, false)
			case shard == 0 && index == 1:
				node.Status.PodIP = replica.Address
			case shard == 1 && index == 0:
				node.Status.PodIP = primary.Address
			case shard == 1 && index == 1:
				setNodeReady(node, !holdRoll)
			}
			objects = append(objects, node)
		}
	}
	if unschedulable {
		objects = append(objects, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "c-0-0-0", Namespace: f.cluster.Namespace, Labels: map[string]string{LabelCluster: f.cluster.Name, LabelShardIndex: "0"}},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "volume cannot be attached",
			}}},
		})
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).Build()
	pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
		t.Error("unexpected Valkey connection; the reconcile must use the supplied snapshot")
		return nil, errors.New("unexpected dial")
	})
	t.Cleanup(pool.Close)
	f.reconciler = &ValkeyClusterReconciler{
		Client: cl, APIReader: cl, Scheme: scheme, Recorder: events.NewFakeRecorder(100),
		ValkeyClients: NewClientProvider(cl, cl, pool),
		clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			return f.state
		},
	}
	return f
}

func TestReconcileOrphanTakeoverDuringNodeUpdate(t *testing.T) {
	for _, tt := range []struct {
		name          string
		persistent    bool
		unschedulable bool
		// staleRevision names the shard 1 ValkeyNodes left on an earlier
		// workloadRevision, so the walk rolls them. Without any, c-1-1 is
		// not Ready.
		staleRevision []string
		// syncedReplica adds shard 1's replica to the scrape with its link up,
		// so the walk fails shard 1's primary over before rolling it.
		syncedReplica bool
	}{
		{name: "unready replica in another shard", persistent: true},
		{name: "unschedulable primary and unready replica in another shard", persistent: true, unschedulable: true},
		{name: "without persistence, unready replica in another shard"},
		{name: "without persistence, unschedulable primary and unready replica in another shard", unschedulable: true},
		{name: "without persistence, roll under way in another shard", staleRevision: []string{"c-1-0", "c-1-1"}},
		{name: "without persistence, another shard's primary roll on hold", staleRevision: []string{"c-1-0"}},
		{name: "without persistence, another shard's primary roll after a failover", staleRevision: []string{"c-1-0"}, syncedReplica: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			annotation, readyReason, readyMessage := "", valkeyiov1alpha1.ReasonUpdatingNodes, "Updating ValkeyNodes"
			if tt.persistent {
				annotation, readyReason, readyMessage = "p1", valkeyiov1alpha1.ReasonReconciling, "Waiting for topology after manual takeover"
			}
			f := newOrphanReconcileFixture(t, tt.persistent, annotation, len(tt.staleRevision) == 0, tt.unschedulable, true)
			for _, name := range tt.staleRevision {
				node := &valkeyiov1alpha1.ValkeyNode{}
				require.NoError(t, f.reconciler.Get(ctx, client.ObjectKey{Namespace: f.cluster.Namespace, Name: name}, node))
				node.Spec.WorkloadRevision = "prior-revision"
				require.NoError(t, f.reconciler.Update(ctx, node))
			}
			if tt.syncedReplica {
				r2 := &valkey.NodeState{
					Id: "r2", Address: "10.0.1.2", Port: DefaultPort, ShardId: "s1", Client: f.client,
					Info: map[string]string{"master_link_status": "up"}, ClusterInfo: map[string]string{"cluster_size": "2"},
				}
				r2.SetClusterNodesForTesting("r2 10.0.1.2:6379@16379 myself,slave p2 0 0 1 connected\n")
				f.state.Shards[1].Nodes = append(f.state.Shards[1].Nodes, r2)
			}
			// A graceful failover without quorum polls until its timeout, long
			// enough for the dead primary to come back.
			failedOver := false
			origFailover := proactiveFailoverFn
			proactiveFailoverFn = func(context.Context, events.EventRecorder, *valkeyiov1alpha1.ValkeyCluster, *valkey.ShardState, []*valkey.NodeState) error {
				failedOver = true
				return fmt.Errorf("failover to 10.0.1.2 timed out after %s", proactiveFailoverTimeout)
			}
			t.Cleanup(func() { proactiveFailoverFn = origFailover })
			if !tt.persistent {
				f.client.beforeCall = func() {
					assert.False(t, failedOver, "the takeover must act on this pass's scrape, before the walk's proactive failover")
				}
			}
			key := client.ObjectKeyFromObject(f.cluster)
			result, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			assert.Equal(t, 2*time.Second, result.RequeueAfter)
			assert.Equal(t, 1, f.client.takeovers, "the takeover must not wait for the node walk or the scheduling report")
			assert.Equal(t, []string{"CLUSTER FAILOVER TAKEOVER"}, f.client.commands, "the takeover must precede stale address repair")
			stored := &valkeyiov1alpha1.ValkeyCluster{}
			require.NoError(t, f.reconciler.Get(ctx, key, stored))
			assert.NotContains(t, stored.Annotations, forceTakeoverAnnotation)
			ready := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionReady)
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Equal(t, readyReason, ready.Reason)
			assert.Equal(t, readyMessage, ready.Message)
			if !tt.persistent {
				progressing := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
				require.NotNil(t, progressing)
				assert.Equal(t, metav1.ConditionTrue, progressing.Status)
				assert.Equal(t, valkeyiov1alpha1.ReasonUpdatingNodes, progressing.Reason)
				assert.Equal(t, readyMessage, progressing.Message)
			}
		})
	}
}

// TestReconcileNoFailoverReplicaWithQuorum covers a replica that Valkey's own
// election skips because it reports nofailover, in a cluster that keeps
// failover quorum, while a replica in another shard holds the node walk.
func TestReconcileNoFailoverReplicaWithQuorum(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		name := "without persistence, taken over on the first pass"
		if persistent {
			name = "with persistence, left to Valkey"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newOrphanReconcileFixture(t, persistent, "", true, false, false)
			key := client.ObjectKeyFromObject(f.cluster)
			stored := &valkeyiov1alpha1.ValkeyCluster{}
			require.NoError(t, f.reconciler.Get(ctx, key, stored))
			stored.Spec.Shards = 3
			require.NoError(t, f.reconciler.Update(ctx, stored))

			// A third shard keeps two of the three primaries reachable.
			f.state.Shards[0].Nodes[0].SetClusterNodesForTesting("p1 10.0.0.1:6379@16379 master,fail - 0 0 1 connected 0-5460\n" +
				"r1 10.0.0.2:6379@16379 myself,slave,nofailover p1 0 0 1 connected\n")
			p3 := &valkey.NodeState{Id: "p3", Address: "10.0.2.1", Port: DefaultPort, ShardId: "s2", Client: f.client, ClusterInfo: map[string]string{}}
			p3.SetClusterNodesForTesting("p3 10.0.2.1:6379@16379 myself,master - 0 0 1 connected 5461-8191\n")
			shards := append(f.state.Shards, &valkey.ShardState{
				Id: "s2", PrimaryId: "p3", Slots: []valkey.SlotsRange{{Start: 5461, End: 8191}}, Nodes: []*valkey.NodeState{p3},
			})
			for _, shard := range shards {
				for _, node := range shard.Nodes {
					node.ClusterInfo["cluster_size"] = "3"
				}
			}
			f.state = &valkey.ClusterState{Shards: shards}
			require.True(t, f.state.HasFailoverQuorum())
			require.Len(t, orphansToTakeOver(f.state), 1)

			result, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			assert.Equal(t, 2*time.Second, result.RequeueAfter)
			if persistent {
				assert.Zero(t, f.client.takeovers, "with persistence and quorum, the operator does not take over")
				return
			}
			assert.Equal(t, 1, f.client.takeovers, "a nofailover replica must not wait for the node walk")
			assert.Equal(t, []string{"CLUSTER FAILOVER TAKEOVER"}, f.client.commands)
		})
	}
}

// setUpReplicaGate makes c-0-0, the dead primary's ValkeyNode, record
// recordedID as its node ID, and gives the replica c-0-1 a pod that lists the
// initial sync gate, with gate as its value when set, or with preGate, a pod
// from before the gate existed, which lists none.
func setUpReplicaGate(t *testing.T, f *orphanTakeoverFixture, recordedID string, gate *corev1.ConditionStatus, preGate bool) {
	t.Helper()
	ctx := context.Background()
	for name, update := range map[string]func(*valkeyiov1alpha1.ValkeyNodeStatus){
		"c-0-0": func(s *valkeyiov1alpha1.ValkeyNodeStatus) { s.ClusterNodeID = recordedID },
		"c-0-1": func(s *valkeyiov1alpha1.ValkeyNodeStatus) { s.PodName = "valkey-c-0-1-0" },
	} {
		node := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, f.reconciler.Get(ctx, client.ObjectKey{Namespace: f.cluster.Namespace, Name: name}, node))
		update(&node.Status)
		require.NoError(t, f.reconciler.Status().Update(ctx, node))
	}
	pod := gatePod("valkey-c-0-1-0", "10.0.0.2", gate)
	if preGate {
		pod.Spec.ReadinessGates = nil
	}
	status := pod.Status
	require.NoError(t, f.reconciler.Create(ctx, pod))
	pod.Status = status
	require.NoError(t, f.reconciler.Status().Update(ctx, pod))
}

// TestReconcileTakeoverWaitsForReplicaSync covers the sync floor of the
// takeover without persistence. While c-0-0 records the dead primary's node ID,
// its pod can restart with the primary's data, so a replica that has not
// finished its sync is not promoted until the primary has been unreachable for
// the hand-off window.
func TestReconcileTakeoverWaitsForReplicaSync(t *testing.T) {
	isTrue, isFalse := corev1.ConditionTrue, corev1.ConditionFalse
	linkDown := map[string]string{"master_link_status": "down", "master_sync_in_progress": "0"}
	fullSync := map[string]string{"master_link_status": "down", "master_sync_in_progress": "1"}
	// Valkey reports how long ago the link went down once it has been up.
	wentDown := map[string]string{"master_link_status": "down", "master_sync_in_progress": "0", "master_link_down_since_seconds": "40"}
	neverUp := map[string]string{"master_link_status": "down", "master_sync_in_progress": "0", "master_link_down_since_seconds": "-1"}
	for _, tt := range []struct {
		name       string
		persistent bool
		// recordedID is c-0-0's status.clusterNodeID; the dead primary is p1.
		recordedID string
		gate       *corev1.ConditionStatus
		// preGate gives the replica a pod from before the gate existed.
		preGate bool
		// serverNotReady leaves the replica's server container not ready.
		serverNotReady bool
		// restartAfterScrape restarts the replica's server container during
		// each pass's scrape, after the pass read it as ready.
		restartAfterScrape bool
		info               map[string]string
		// unanswered is how long p1 has left r1's ping unanswered, by r1's
		// clock. Zero keeps the fixture's table, with no ping pending.
		unanswered time.Duration
		// nodeTimeout sets cluster-node-timeout in the cluster's spec.config.
		nodeTimeout string
		// newServer adds a new node at the dead primary's pod IP to the scrape.
		newServer    bool
		readyReason  string
		readyMessage string
	}{
		{name: "without persistence, a replica whose pod has no gate waits", recordedID: "p1", info: linkDown},
		{name: "without persistence, a replica whose gate is False waits", recordedID: "p1", gate: &isFalse, info: linkDown},
		{name: "without persistence, a replica receiving a full sync waits", recordedID: "p1", gate: &isTrue, info: fullSync},
		{name: "without persistence, a replica whose INFO failed waits", recordedID: "p1", gate: &isTrue},
		{name: "without persistence, a synced replica is taken over", recordedID: "p1", gate: &isTrue, info: linkDown,
			readyReason: valkeyiov1alpha1.ReasonUpdatingNodes, readyMessage: "Updating ValkeyNodes"},
		{name: "without persistence, a replica whose pod predates the gate waits while its link has never come up", recordedID: "p1", preGate: true, info: neverUp},
		{name: "without persistence, a replica whose pod predates the gate is taken over once its link has come up", recordedID: "p1", preGate: true, info: wentDown,
			readyReason: valkeyiov1alpha1.ReasonUpdatingNodes, readyMessage: "Updating ValkeyNodes"},
		{name: "without persistence, a replica whose pod predates the gate waits while its server container restarts after each scrape", recordedID: "p1", preGate: true, info: wentDown,
			restartAfterScrape: true},
		{name: "without persistence, a replica whose pod predates the gate waits while its server container is not ready", recordedID: "p1", preGate: true, info: wentDown,
			serverNotReady: true},
		{name: "without persistence, an unsynced replica is taken over once the primary's member runs a new server", recordedID: "newp1", info: linkDown, newServer: true,
			readyReason: valkeyiov1alpha1.ReasonUpdatingNodes, readyMessage: "Updating ValkeyNodes"},
		{name: "without persistence, an unsynced replica is taken over once the primary's member has a new pod", info: linkDown,
			readyReason: valkeyiov1alpha1.ReasonUpdatingNodes, readyMessage: "Updating ValkeyNodes"},
		{name: "without persistence, an unsynced replica waits while the primary has been unreachable for less than the hand-off window", recordedID: "p1", info: linkDown,
			unanswered: 89 * time.Second},
		{name: "without persistence, an unsynced replica is taken over once the primary has been unreachable for the hand-off window", recordedID: "p1", info: linkDown,
			unanswered: 90 * time.Second, readyReason: valkeyiov1alpha1.ReasonUpdatingNodes, readyMessage: "Updating ValkeyNodes"},
		{name: "without persistence, the hand-off window follows the cluster's cluster-node-timeout", recordedID: "p1", info: linkDown,
			nodeTimeout: "5000", unanswered: 30 * time.Second, readyReason: valkeyiov1alpha1.ReasonUpdatingNodes, readyMessage: "Updating ValkeyNodes"},
		{name: "with persistence, an approved takeover of an unsynced replica", persistent: true, recordedID: "p1", info: linkDown,
			readyReason: valkeyiov1alpha1.ReasonReconciling, readyMessage: "Waiting for topology after manual takeover"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			annotation := ""
			if tt.persistent {
				annotation = "p1"
			}
			f := newOrphanReconcileFixture(t, tt.persistent, annotation, true, false, false)
			replica := f.state.Shards[0].Nodes[0]
			replica.Info = tt.info
			if tt.unanswered > 0 {
				const sent = 1_760_000_000
				replica.Info = maps.Clone(tt.info)
				replica.Info["server_time_usec"] = strconv.FormatInt((sent+int64(tt.unanswered/time.Second))*1_000_000, 10)
				replica.SetClusterNodesForTesting(fmt.Sprintf("p1 10.0.0.1:6379@16379 master,fail - %d000 0 1 disconnected 0-16383\n", sent) +
					"r1 10.0.0.2:6379@16379 myself,slave p1 0 0 1 connected\n")
			}
			if tt.nodeTimeout != "" {
				stored := &valkeyiov1alpha1.ValkeyCluster{}
				require.NoError(t, f.reconciler.Get(ctx, client.ObjectKeyFromObject(f.cluster), stored))
				stored.Spec.Config = map[string]string{"cluster-node-timeout": tt.nodeTimeout}
				require.NoError(t, f.reconciler.Update(ctx, stored))
			}
			setUpReplicaGate(t, f, tt.recordedID, tt.gate, tt.preGate)
			// updateReplicaServer changes the status of the replica's server
			// container, as the kubelet does.
			updateReplicaServer := func(ctx context.Context, update func(*corev1.ContainerStatus)) {
				pod := &corev1.Pod{}
				require.NoError(t, f.reconciler.Get(ctx, client.ObjectKey{Namespace: f.cluster.Namespace, Name: "valkey-c-0-1-0"}, pod))
				update(&pod.Status.ContainerStatuses[0])
				require.NoError(t, f.reconciler.Status().Update(ctx, pod))
			}
			if tt.serverNotReady {
				updateReplicaServer(ctx, func(s *corev1.ContainerStatus) { s.Ready = false })
			}
			if tt.restartAfterScrape {
				scrape, restarts := f.reconciler.clusterStateFunc, 1
				f.reconciler.clusterStateFunc = func(ctx context.Context, nodes *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
					restarts++
					updateReplicaServer(ctx, func(s *corev1.ContainerStatus) {
						s.ContainerID = fmt.Sprintf("containerd://valkey-c-0-1-0-%d", restarts)
					})
					return scrape(ctx, nodes)
				}
			}
			if tt.newServer {
				replacement := &valkey.NodeState{Id: "newp1", Address: "10.0.0.1", Port: DefaultPort, Client: f.client, ClusterInfo: map[string]string{"cluster_known_nodes": "1", "cluster_size": "0"}}
				replacement.SetClusterNodesForTesting("newp1 10.0.0.1:6379@16379 myself,master - 0 0 0 connected\n")
				f.state.PendingNodes = []*valkey.NodeState{replacement}
			}
			waits := tt.readyMessage == ""
			passes := 1
			if waits {
				passes = 2
			}
			key := client.ObjectKeyFromObject(f.cluster)
			for range passes {
				result, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				require.NoError(t, err)
				assert.Equal(t, 2*time.Second, result.RequeueAfter)
			}
			waitEvents := filterEvents(collectEvents(f.reconciler.Recorder.(*events.FakeRecorder)), "TakeoverWaitingForSync")
			stored := &valkeyiov1alpha1.ValkeyCluster{}
			require.NoError(t, f.reconciler.Get(ctx, key, stored))
			ready := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionReady)
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			if !waits {
				assert.Equal(t, 1, f.client.takeovers)
				assert.Equal(t, []string{"CLUSTER FAILOVER TAKEOVER"}, f.client.commands)
				assert.Equal(t, tt.readyReason, ready.Reason)
				assert.Equal(t, tt.readyMessage, ready.Message)
				assert.Empty(t, waitEvents)
				return
			}
			assert.Zero(t, f.client.takeovers, "a replica that has not finished its sync must not be promoted while the primary can come back")
			assert.Empty(t, f.client.commands)
			want := "Updating ValkeyNodes: the takeover of shard 0 primary p1 is waiting for replica r1 to finish its sync, " +
				"or until the primary has been unreachable for 1m30s"
			assert.Equal(t, valkeyiov1alpha1.ReasonUpdatingNodes, ready.Reason)
			assert.Equal(t, want, ready.Message)
			progressing := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
			require.NotNil(t, progressing)
			assert.Equal(t, metav1.ConditionTrue, progressing.Status)
			assert.Equal(t, valkeyiov1alpha1.ReasonUpdatingNodes, progressing.Reason)
			assert.Equal(t, want, progressing.Message)
			assert.Equal(t, []string{"Warning TakeoverWaitingForSync TAKEOVER for dead primary p1 via replica r1 is waiting for the replica to finish its sync, " +
				"since the primary can restart with its data. It runs anyway once the primary's pod is replaced or the primary has been unreachable for 1m30s"},
				waitEvents, "one Warning event while the waiting takeovers stay the same")
		})
	}
}

// TestReconcileFailedTakeoverRunsTheWalk covers a TAKEOVER without persistence
// that fails: the walk still runs on that pass, while the steps after it wait
// for the next pass to retry.
func TestReconcileFailedTakeoverRunsTheWalk(t *testing.T) {
	for _, tt := range []struct {
		name string
		// staleRevision names the shard 1 ValkeyNodes left on an earlier
		// workloadRevision, so the walk rolls them.
		staleRevision []string
	}{
		{name: "the walk rolls another shard", staleRevision: []string{"c-1-1"}},
		{name: "the stale address repair after the walk waits"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			f := newOrphanReconcileFixture(t, false, "", false, false, true)
			f.client.err = errors.New("connection reset")
			for _, name := range tt.staleRevision {
				node := &valkeyiov1alpha1.ValkeyNode{}
				require.NoError(t, f.reconciler.Get(ctx, client.ObjectKey{Namespace: f.cluster.Namespace, Name: name}, node))
				node.Spec.WorkloadRevision = "prior-revision"
				require.NoError(t, f.reconciler.Update(ctx, node))
			}
			result, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.cluster)})
			require.NoError(t, err)
			assert.Equal(t, 2*time.Second, result.RequeueAfter)
			assert.Equal(t, []string{"CLUSTER FAILOVER TAKEOVER"}, f.client.commands,
				"one TAKEOVER, on this pass's scrape, and no repair after the walk")
			recorded := collectEvents(f.reconciler.Recorder.(*events.FakeRecorder))
			assert.Equal(t, []string{"Warning TakeoverFailed TAKEOVER for dead primary p1 via replica r1 failed: connection reset"},
				filterEvents(recorded, "TakeoverFailed"))
			rolled := filterEvents(recorded, "ValkeyNodeUpdated")
			if len(tt.staleRevision) == 0 {
				assert.Empty(t, rolled)
				return
			}
			assert.Equal(t, []string{"Normal ValkeyNodeUpdated Updated ValkeyNode c-1-1"}, rolled, "a failed takeover must not hold the walk")
		})
	}
}

func TestReconcileOrphanWaitDuringNodeUpdate(t *testing.T) {
	for _, tt := range []struct {
		name           string
		unschedulable  bool
		requeueAfter   time.Duration
		progressReason string
	}{
		{"unready replica", false, 2 * time.Second, valkeyiov1alpha1.ReasonUpdatingNodes},
		{"unschedulable primary", true, 10 * time.Second, valkeyiov1alpha1.ReasonReconciling},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			f := newOrphanReconcileFixture(t, true, "", true, tt.unschedulable, false)
			key := client.ObjectKeyFromObject(f.cluster)
			result, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			assert.Equal(t, tt.requeueAfter, result.RequeueAfter)
			assert.Zero(t, f.client.takeovers)

			stored := &valkeyiov1alpha1.ValkeyCluster{}
			require.NoError(t, f.reconciler.Get(ctx, key, stored))
			ready := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionReady)
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Equal(t, valkeyiov1alpha1.ReasonAwaitingManualTakeover, ready.Reason)
			progressing := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
			require.NotNil(t, progressing)
			assert.Equal(t, tt.progressReason, progressing.Reason)
		})
	}
}

func TestReconcileOrphanTakeoverWaitsForAuthentication(t *testing.T) {
	ctx := context.Background()
	f := newOrphanReconcileFixture(t, true, "p1,p2", false, false, false)
	replica := &valkeyiov1alpha1.ValkeyNode{}
	require.NoError(t, f.reconciler.Get(ctx, client.ObjectKey{Namespace: f.cluster.Namespace, Name: "c-0-1"}, replica))
	meta.SetStatusCondition(&replica.Status.Conditions, metav1.Condition{
		Type:   valkeyiov1alpha1.ValkeyNodeConditionACLApplied,
		Status: metav1.ConditionFalse,
		Reason: valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed,
	})
	require.NoError(t, f.reconciler.Status().Update(ctx, replica))

	key := client.ObjectKeyFromObject(f.cluster)
	_, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	stored := &valkeyiov1alpha1.ValkeyCluster{}
	require.NoError(t, f.reconciler.Get(ctx, key, stored))
	assert.Equal(t, "p1,p2", stored.Annotations[forceTakeoverAnnotation], "keep approvals while the topology is incomplete")
	assert.Zero(t, f.client.takeovers)
	condition := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.NotNil(t, condition)
	assert.Equal(t, valkeyiov1alpha1.ReasonOperatorAuthenticationFailed, condition.Reason)
}

func TestReconcileOrphanWaitHealsStaleAddresses(t *testing.T) {
	for _, holdRoll := range []bool{false, true} {
		name := "without a node update in progress"
		if holdRoll {
			name = "during a node update"
		}
		t.Run(name, func(t *testing.T) {
			f := newOrphanReconcileFixture(t, true, "", holdRoll, false, true)
			key := client.ObjectKeyFromObject(f.cluster)
			result, err := f.reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			assert.Equal(t, 2*time.Second, result.RequeueAfter)
			assert.Equal(t, []string{"CLUSTER MEET 10.0.1.1 6379"}, f.client.commands)
			assert.Zero(t, f.client.takeovers, "safe address repair must not imply takeover authorization")
			stored := &valkeyiov1alpha1.ValkeyCluster{}
			require.NoError(t, f.reconciler.Get(context.Background(), key, stored))
			condition := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
			require.NotNil(t, condition)
			assert.Equal(t, valkeyiov1alpha1.ReasonAwaitingManualTakeover, condition.Reason)
			assert.Contains(t, condition.Message, forceTakeoverAnnotation+"=p1")
			ready := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionReady)
			require.NotNil(t, ready)
			assert.Equal(t, valkeyiov1alpha1.ReasonAwaitingManualTakeover, ready.Reason)
			progressing := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
			require.NotNil(t, progressing)
			assert.Equal(t, valkeyiov1alpha1.ReasonReconciling, progressing.Reason)
			assert.Equal(t, "Re-introducing peers with changed addresses", progressing.Message)
		})
	}
}

func TestPromoteOrphanedReplicasRequiresDurableAuthorization(t *testing.T) {
	ctx := context.Background()
	for _, patchErr := range []error{
		errors.New("API unavailable"),
		apierrors.NewConflict(schema.GroupResource{Group: "valkey.io", Resource: "valkeyclusters"}, "c", errors.New("resourceVersion changed")),
	} {
		t.Run(patchErr.Error(), func(t *testing.T) {
			f := newOrphanTakeoverFixture(t, true, "p1", nil)
			attempts := 0
			f.reconciler.Client = interceptor.NewClient(f.reconciler.Client.(client.WithWatch), interceptor.Funcs{
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					attempts++
					return patchErr
				},
			})
			_, handled := f.reconciler.promoteOrphanedReplicas(ctx, f.cluster, f.state, f.nodes, f.candidates, f.cluster.Spec.Persistence != nil)
			assert.True(t, handled)
			assert.Equal(t, 1, attempts)
			assert.Zero(t, f.client.takeovers, "a failed authorization patch must prevent TAKEOVER")
			stored := &valkeyiov1alpha1.ValkeyCluster{}
			require.NoError(t, f.reconciler.Get(ctx, client.ObjectKeyFromObject(f.cluster), stored))
			assert.Equal(t, "p1", stored.Annotations[forceTakeoverAnnotation])
			condition := meta.FindStatusCondition(f.cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
			require.NotNil(t, condition)
			assert.Contains(t, condition.Message, "takeover is authorized")
		})
	}

	t.Run("revoked after the initial read", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "p1", nil)
		stored := &valkeyiov1alpha1.ValkeyCluster{}
		require.NoError(t, f.reconciler.Get(ctx, client.ObjectKeyFromObject(f.cluster), stored))
		delete(stored.Annotations, forceTakeoverAnnotation)
		require.NoError(t, f.reconciler.Update(ctx, stored))
		// f.cluster retains the earlier annotation, as a reconcile racing a
		// user's revocation would. Consumption must re-read the stored approval.
		_, handled := f.reconciler.promoteOrphanedReplicas(ctx, f.cluster, f.state, f.nodes, f.candidates, f.cluster.Spec.Persistence != nil)
		assert.True(t, handled)
		assert.Zero(t, f.client.takeovers)
		assert.NotContains(t, f.cluster.Annotations, forceTakeoverAnnotation)
	})
}

func TestManualTakeoverWarningAndReadiness(t *testing.T) {
	f := newOrphanTakeoverFixture(t, true, "", nil)
	meta.SetStatusCondition(&f.cluster.Status.Conditions, metav1.Condition{
		Type: valkeyiov1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: valkeyiov1alpha1.ReasonClusterHealthy,
	})
	candidates := make([]orphan, 0, 10)
	for i := range 10 {
		candidates = append(candidates, orphan{
			primaryId: fmt.Sprintf("%040d", i),
			replica:   &valkey.NodeState{Id: strings.Repeat("r", 40), Address: "10.0.0.2"},
		})
	}
	recorder := events.NewFakeRecorder(len(candidates))
	f.reconciler.Recorder = recorder
	f.reconciler.setAwaitingManualTakeover(f.cluster, f.nodes, candidates)
	degraded := meta.FindStatusCondition(f.cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.NotNil(t, degraded)
	assert.Greater(t, len(degraded.Message), 1024, "the fixture must exceed the event limit")
	ready := meta.FindStatusCondition(f.cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, ready.Status, "manual recovery must clear a previously healthy Ready condition")
	assert.Equal(t, valkeyiov1alpha1.ReasonAwaitingManualTakeover, ready.Reason)
	for range len(candidates) {
		event := <-recorder.Events
		assert.LessOrEqual(t, len(event), 1024)
		assert.Contains(t, event, "Warning AwaitingManualTakeover")
		assert.Contains(t, event, forceTakeoverAnnotation+"=")
	}
	f.reconciler.setAwaitingManualTakeover(f.cluster, f.nodes, candidates)
	select {
	case event := <-recorder.Events:
		t.Fatalf("unchanged recovery instructions must not emit another event: %s", event)
	default:
	}
}

func TestPruneRecoveredForceTakeoverIDsRefreshesRevokedAnnotation(t *testing.T) {
	f := newOrphanTakeoverFixture(t, true, "p1,p2", nil)
	ctx := context.Background()
	stored := &valkeyiov1alpha1.ValkeyCluster{}
	require.NoError(t, f.reconciler.Get(ctx, client.ObjectKeyFromObject(f.cluster), stored))
	stored.Annotations[forceTakeoverAnnotation] = "p2"
	require.NoError(t, f.reconciler.Update(ctx, stored))
	// The initial snapshot still contains p1, but the re-read needs no patch:
	// its recovered approval was already removed by the user.
	state := &valkey.ClusterState{PendingNodes: []*valkey.NodeState{{Id: "p1"}}}
	require.NoError(t, f.reconciler.pruneRecoveredForceTakeoverIDs(ctx, f.cluster, state))
	assert.Equal(t, "p2", f.cluster.Annotations[forceTakeoverAnnotation])
	assert.False(t, hasAuthorizedOrphan(f.cluster, f.candidates), "the stale snapshot must not retain p1's authorization")
}

func TestPromoteOrphanedReplicasDoesNotReuseAuthorization(t *testing.T) {
	f := newOrphanTakeoverFixture(t, true, "p1", nil)
	ctx := context.Background()
	for range 2 {
		_, handled := f.reconciler.promoteOrphanedReplicas(ctx, f.cluster, f.state, f.nodes, f.candidates, f.cluster.Spec.Persistence != nil)
		assert.True(t, handled)
	}
	assert.Equal(t, 1, f.client.takeovers, "a stale topology must not allow a second TAKEOVER with consumed authorization")
}

func TestManualTakeoverWarningIgnoresChangingObservations(t *testing.T) {
	f := newOrphanTakeoverFixture(t, true, "", nil)
	recorder := events.NewFakeRecorder(8)
	f.reconciler.Recorder = recorder
	f.candidates[0].replica.Info = map[string]string{
		"slave_repl_offset": "100", "master_sync_in_progress": "1", "master_link_status": "down", "master_link_down_since_seconds": "10",
	}
	f.reconciler.setAwaitingManualTakeover(f.cluster, f.nodes, f.candidates)
	<-recorder.Events
	previous := manualTakeoverMessage(f.cluster, f.nodes, f.candidates)
	f.candidates[0].replica.Info["master_link_down_since_seconds"] = "40"
	assert.Equal(t, previous, manualTakeoverMessage(f.cluster, f.nodes, f.candidates))
	f.cluster.Annotations[forceTakeoverAnnotation] = "p1"
	f.candidates[0].replica.Info["slave_repl_offset"] = "200"
	f.candidates[0].replica.Info["master_sync_in_progress"] = "0"
	f.reconciler.setAwaitingManualTakeover(f.cluster, f.nodes, f.candidates)
	condition := meta.FindStatusCondition(f.cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.NotNil(t, condition)
	assert.Contains(t, condition.Message, "offset 200, sync in progress: no, primary link: down")
	select {
	case event := <-recorder.Events:
		t.Fatalf("approval or changed observations repeated a warning: %s", event)
	default:
	}
	f.candidates[0].primaryId = "another-primary"
	f.reconciler.setAwaitingManualTakeover(f.cluster, f.nodes, f.candidates)
	assert.Contains(t, <-recorder.Events, "another-primary")
}

func TestManualTakeoverStatusLimitKeepsPerShardEvents(t *testing.T) {
	f := newOrphanTakeoverFixture(t, true, "", nil)
	candidates := make([]orphan, 200)
	for i := range candidates {
		candidates[i] = orphan{primaryId: fmt.Sprintf("%040d", i), replica: f.candidates[0].replica}
	}
	recorder := events.NewFakeRecorder(len(candidates))
	f.reconciler.Recorder = recorder
	f.reconciler.setAwaitingManualTakeover(f.cluster, f.nodes, candidates)
	for _, conditionType := range []string{valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ConditionDegraded} {
		condition := meta.FindStatusCondition(f.cluster.Status.Conditions, conditionType)
		require.NotNil(t, condition)
		assert.LessOrEqual(t, len(condition.Message), 32768)
		assert.Contains(t, condition.Message, "more orphaned primaries")
	}
	for _, candidate := range candidates {
		event := <-recorder.Events
		assert.Contains(t, event, candidate.primaryId)
		assert.LessOrEqual(t, len(event), 1024)
	}
	previous := manualTakeoverMessage(f.cluster, f.nodes, candidates)
	replacement := *candidates[len(candidates)-1].replica
	replacement.Id = "replacement-replica"
	candidates[len(candidates)-1].replica = &replacement
	require.Equal(t, previous, manualTakeoverMessage(f.cluster, f.nodes, candidates), "changed candidate must be outside the shortened status")
	f.reconciler.setAwaitingManualTakeover(f.cluster, f.nodes, candidates)
	var lastEvent string
	for range candidates {
		lastEvent = <-recorder.Events
	}
	assert.Contains(t, lastEvent, "replacement-replica", "events must refresh even when shortened status is unchanged")
}

func TestReconcileOrphanTakeoverFollowsDatasetPersisted(t *testing.T) {
	for _, tc := range []struct {
		name string
		// primary is the dead primary's DatasetPersisted; "" leaves it out.
		primary       metav1.ConditionStatus
		deletePrimary bool
		reclaimDelete bool
		leftoverPVC   bool
		replicaSynced bool
		wantTakeover  bool
		wantManual    bool
	}{
		{name: "primary that does not persist takes over a synced replica before the walk",
			primary: metav1.ConditionFalse, replicaSynced: true, wantTakeover: true},
		{name: "primary that does not persist waits for the replica's sync",
			primary: metav1.ConditionFalse},
		{name: "primary that persists waits for approval",
			primary: metav1.ConditionTrue, replicaSynced: true, wantManual: true},
		{name: "primary not measured yet waits for approval",
			replicaSynced: true, wantManual: true},
		{name: "primary that refused the measurement waits for approval",
			primary: metav1.ConditionUnknown, replicaSynced: true, wantManual: true},
		{name: "deleted primary ValkeyNode with reclaimPolicy Delete takes over",
			deletePrimary: true, reclaimDelete: true, replicaSynced: true, wantTakeover: true},
		{name: "deleted primary ValkeyNode with reclaimPolicy Retain waits for approval",
			deletePrimary: true, replicaSynced: true, wantManual: true},
		{name: "deleted primary ValkeyNode whose PVC remains waits for approval",
			deletePrimary: true, reclaimDelete: true, leftoverPVC: true, replicaSynced: true, wantManual: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newOrphanReconcileFixture(t, true, "", false, false, false)
			if tc.reclaimDelete {
				f.cluster.Spec.Persistence.ReclaimPolicy = new(valkeyiov1alpha1.PersistenceReclaimPolicyDelete)
				require.NoError(t, f.reconciler.Update(ctx, f.cluster))
			}

			for _, entry := range []struct{ name, id, pod string }{
				{"c-0-0", "p1", "valkey-c-0-0-0"},
				{"c-0-1", "r1", "valkey-c-0-1-0"},
				{"c-1-0", "p2", "valkey-c-1-0-0"},
				{"c-1-1", "r2", "valkey-c-1-1-0"},
			} {
				node := &valkeyiov1alpha1.ValkeyNode{}
				require.NoError(t, f.reconciler.Get(ctx, client.ObjectKey{Namespace: f.cluster.Namespace, Name: entry.name}, node))
				if entry.name == "c-0-0" && tc.deletePrimary {
					if tc.leftoverPVC {
						require.NoError(t, f.reconciler.Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
							Name: valkeyNodePVCName(node), Namespace: node.Namespace, Labels: map[string]string{LabelCluster: f.cluster.Name},
						}}))
					}
					require.NoError(t, f.reconciler.Delete(ctx, node))
					continue
				}
				node.Status.ClusterNodeID = entry.id
				node.Status.PodName = entry.pod
				persisted := metav1.ConditionFalse
				if entry.name == "c-0-0" {
					persisted = tc.primary
				}
				if persisted != "" {
					meta.SetStatusCondition(&node.Status.Conditions, metav1.Condition{
						Type: valkeyiov1alpha1.ValkeyNodeConditionDatasetPersisted, Status: persisted, Reason: "Test",
					})
				}
				require.NoError(t, f.reconciler.Status().Update(ctx, node))
			}

			replica := f.state.Shards[0].Nodes[0]
			replica.Info = map[string]string{"master_sync_in_progress": "0", "loading": "0"}
			gateStatus := corev1.ConditionFalse
			if tc.replicaSynced {
				gateStatus = corev1.ConditionTrue
			}
			require.NoError(t, f.reconciler.Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "valkey-c-0-1-0", Namespace: f.cluster.Namespace},
				Spec: corev1.PodSpec{
					ReadinessGates: []corev1.PodReadinessGate{{ConditionType: initialSyncGate}},
					Containers:     []corev1.Container{{Name: serverContainerName}},
				},
				Status: corev1.PodStatus{
					PodIP:             replica.Address,
					Conditions:        []corev1.PodCondition{{Type: initialSyncGate, Status: gateStatus, Message: gateMessage("synced", "c-r1")}},
					ContainerStatuses: []corev1.ContainerStatus{{Name: serverContainerName, Ready: true, ContainerID: "c-r1", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
				},
			}))

			_, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.cluster)})
			require.NoError(t, err)
			assert.Equal(t, tc.wantTakeover, f.client.takeovers == 1)
			stored := &valkeyiov1alpha1.ValkeyCluster{}
			require.NoError(t, f.reconciler.Get(ctx, client.ObjectKeyFromObject(f.cluster), stored))
			degraded := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
			if tc.wantManual {
				require.NotNil(t, degraded)
				assert.Equal(t, valkeyiov1alpha1.ReasonAwaitingManualTakeover, degraded.Reason)
			} else if degraded != nil {
				assert.NotEqual(t, valkeyiov1alpha1.ReasonAwaitingManualTakeover, degraded.Reason)
			}
		})
	}
}
