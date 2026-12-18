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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	vclient "github.com/valkey-io/valkey-go"
	"github.com/valkey-io/valkey-go/mock"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// orphanTestNode builds a scraped node of a 3-primary cluster. lines is its own
// CLUSTER NODES view; the first line is its myself entry.
func orphanTestNode(id string, lines ...string) *valkey.NodeState {
	n := &valkey.NodeState{Id: id, Address: "10.0.0." + id, ClusterInfo: map[string]string{"cluster_size": "3"}}
	view := ""
	for _, line := range lines {
		view += line + "\n"
	}
	n.SetClusterNodesForTesting(view)
	return n
}

// TestOrphansToTakeOver covers which dead primaries' replicas are promoted with
// TAKEOVER, with and without failover quorum.
func TestOrphansToTakeOver(t *testing.T) {
	// The flags on the orphaned replica's own CLUSTER NODES entry. Valkey adds
	// nofailover when native failover is disabled on the node.
	const failoverEnabled, failoverDisabled = "myself,slave", "myself,slave,nofailover"

	// Shards 0 and 1 lost their primaries; shard 2's primary reports both failed.
	quorumLost := func() *valkey.ClusterState {
		return &valkey.ClusterState{Shards: []*valkey.ShardState{
			{Id: "s0", Nodes: []*valkey.NodeState{orphanTestNode("r0", "r0 10.0.0.r0:6379@16379 myself,slave p0 0 0 1 connected")}},
			{Id: "s1", Nodes: []*valkey.NodeState{orphanTestNode("r1", "r1 10.0.0.r1:6379@16379 myself,slave p1 0 0 1 connected")}},
			{Id: "s2", PrimaryId: "p2", Slots: []valkey.SlotsRange{{Start: 10923, End: 16383}}, Nodes: []*valkey.NodeState{
				orphanTestNode("p2", "p2 10.0.0.p2:6379@16379 myself,master - 0 0 1 connected 10923-16383",
					"p0 10.0.0.p0:6379@16379 master,fail? - 0 0 1 connected 0-5460",
					"p1 10.0.0.p1:6379@16379 master,fail? - 0 0 1 connected 5461-10922"),
			}},
		}}
	}

	// Only shard 0 lost its primary; shards 1 and 2 hold quorum. failFlag is how
	// the two reachable primaries see p0, replicaFlags how r0 sees itself.
	quorumHeld := func(failFlag, replicaFlags string) *valkey.ClusterState {
		p0 := "p0 10.0.0.p0:6379@16379 master," + failFlag + " - 0 0 1 connected 0-5460"
		return &valkey.ClusterState{Shards: []*valkey.ShardState{
			{Id: "s0", Nodes: []*valkey.NodeState{orphanTestNode("r0", "r0 10.0.0.r0:6379@16379 "+replicaFlags+" p0 0 0 1 connected")}},
			{Id: "s1", PrimaryId: "p1", Slots: []valkey.SlotsRange{{Start: 5461, End: 10922}}, Nodes: []*valkey.NodeState{
				orphanTestNode("p1", "p1 10.0.0.p1:6379@16379 myself,master - 0 0 1 connected 5461-10922", p0),
			}},
			{Id: "s2", PrimaryId: "p2", Slots: []valkey.SlotsRange{{Start: 10923, End: 16383}}, Nodes: []*valkey.NodeState{
				orphanTestNode("p2", "p2 10.0.0.p2:6379@16379 myself,master - 0 0 1 connected 10923-16383", p0),
			}},
		}}
	}

	// pairs lists each candidate as "primary/replica", in order.
	pairs := func(orphans []orphan) []string {
		out := make([]string, 0, len(orphans))
		for _, o := range orphans {
			out = append(out, o.primaryId+"/"+o.replica.Id)
		}
		return out
	}

	t.Run("without quorum, lists every dead primary in a stable order", func(t *testing.T) {
		// Every candidate is listed, so a replica whose TAKEOVER fails does not
		// hold back the others.
		assert.Equal(t, []string{"p0/r0", "p1/r1"}, pairs(orphansToTakeOver(quorumLost())))
	})

	t.Run("with quorum, leaves the shard to native failover", func(t *testing.T) {
		assert.Empty(t, orphansToTakeOver(quorumHeld("fail", failoverEnabled)))
	})

	t.Run("with quorum, takes over when the replica has failover disabled", func(t *testing.T) {
		assert.Equal(t, []string{"p0/r0"}, pairs(orphansToTakeOver(quorumHeld("fail", failoverDisabled))))
	})

	t.Run("with quorum, reads nofailover from the replica's own entry", func(t *testing.T) {
		// p1 sees r0 as nofailover, but r0 itself does not report it, so
		// native failover can still promote r0.
		state := quorumHeld("fail", failoverEnabled)
		state.Shards[1].Nodes[0] = orphanTestNode("p1", "p1 10.0.0.p1:6379@16379 myself,master - 0 0 1 connected 5461-10922",
			"p0 10.0.0.p0:6379@16379 master,fail - 0 0 1 connected 0-5460",
			"r0 10.0.0.r0:6379@16379 slave,nofailover p0 0 0 1 connected")
		assert.Empty(t, orphansToTakeOver(state))
	})

	t.Run("with quorum, waits for a confirmed failure before taking over", func(t *testing.T) {
		// Only one of the two reachable primaries suspects p0, short of the
		// size/2+1 that Valkey needs to mark it failed.
		state := quorumHeld("fail", failoverDisabled)
		state.Shards[2].Nodes[0] = orphanTestNode("p2", "p2 10.0.0.p2:6379@16379 myself,master - 0 0 1 connected 10923-16383")
		state.Shards[1].Nodes[0] = orphanTestNode("p1", "p1 10.0.0.p1:6379@16379 myself,master - 0 0 1 connected 5461-10922",
			"p0 10.0.0.p0:6379@16379 master,fail? - 0 0 1 connected 0-5460")
		assert.Empty(t, orphansToTakeOver(state))
	})

	t.Run("a primary that answered before a later command failed counts toward quorum", func(t *testing.T) {
		// CLUSTER INFO failed after MYID, so p0 is not in the topology, and its
		// replica still has a stale fail?. p0's own table lists its slots.
		state := quorumLost()
		state.NoteIncompleteForTesting("10.0.0.p0", "p0", "CLUSTER INFO", valkey.SlotsRange{Start: 0, End: 5460})
		assert.True(t, state.HasFailoverQuorum())
		assert.Empty(t, orphansToTakeOver(state))
	})

	t.Run("never takes over a primary that answered before a later command failed", func(t *testing.T) {
		// Its CLUSTER NODES failed, so it does not count toward quorum, and the
		// other dead primary is still taken over.
		state := quorumLost()
		state.NoteIncompleteForTesting("10.0.0.p0", "p0", "CLUSTER NODES")
		assert.False(t, state.HasFailoverQuorum())
		assert.Equal(t, []string{"p1/r1"}, pairs(orphansToTakeOver(state)))
	})

	t.Run("never takes over a primary the operator reached", func(t *testing.T) {
		// p0 answered the scrape, here as a slotless pending node so the
		// served-shard rule does not apply; its replica's stale flag must not
		// trigger a takeover, even though quorum is short.
		state := quorumLost()
		state.Shards[0] = &valkey.ShardState{Id: "s0", Nodes: []*valkey.NodeState{
			orphanTestNode("r0", "r0 10.0.0.r0:6379@16379 myself,slave p0 0 0 1 connected",
				"p0 10.0.0.p0:6379@16379 master,fail? - 0 0 1 connected"),
		}}
		state.Shards = state.Shards[:1]
		state.PendingNodes = []*valkey.NodeState{
			orphanTestNode("p0", "p0 10.0.0.p0:6379@16379 myself,master - 0 0 1 connected"),
		}
		assert.Empty(t, orphansToTakeOver(state))
	})

	t.Run("skips a shard already served by a promoted replica", func(t *testing.T) {
		// r0 took over shard 0 on an earlier reconcile; its sibling r0b has not
		// learned that yet and still names the dead p0. Only shard 1 is left.
		state := quorumLost()
		state.Shards[0] = &valkey.ShardState{Id: "s0", PrimaryId: "r0", Slots: []valkey.SlotsRange{{Start: 0, End: 5460}}, Nodes: []*valkey.NodeState{
			orphanTestNode("r0", "r0 10.0.0.r0:6379@16379 myself,master - 0 0 2 connected 0-5460",
				"p0 10.0.0.p0:6379@16379 master,fail - 0 0 1 connected",
				"p1 10.0.0.p1:6379@16379 master,fail? - 0 0 1 connected 5461-10922"),
			orphanTestNode("r0b", "r0b 10.0.0.r0b:6379@16379 myself,slave p0 0 0 1 connected"),
		}}
		state.Shards = state.Shards[:2]
		assert.Equal(t, []string{"p1/r1"}, pairs(orphansToTakeOver(state)))
	})

	t.Run("does nothing when no primary is reported failed", func(t *testing.T) {
		state := quorumHeld("fail", failoverDisabled)
		state.Shards[1].Nodes[0] = orphanTestNode("p1", "p1 10.0.0.p1:6379@16379 myself,master - 0 0 1 connected 5461-10922")
		state.Shards[2].Nodes[0] = orphanTestNode("p2", "p2 10.0.0.p2:6379@16379 myself,master - 0 0 1 connected 10923-16383")
		assert.Empty(t, orphansToTakeOver(state))
	})
}

// takeoverClient counts CLUSTER FAILOVER TAKEOVER commands and answers OK, or
// with err when it is set.
type takeoverClient struct {
	vclient.Client
	takeovers  int
	commands   []string
	err        error
	beforeCall func()
}

// B returns a builder; the zero value builds commands without a connection.
func (c *takeoverClient) B() vclient.Builder { return vclient.Builder{} }

func (c *takeoverClient) Do(_ context.Context, cmd vclient.Completed) vclient.ValkeyResult {
	c.commands = append(c.commands, strings.Join(cmd.Commands(), " "))
	if strings.Join(cmd.Commands(), " ") == "CLUSTER FAILOVER TAKEOVER" {
		c.takeovers++
		if c.beforeCall != nil {
			c.beforeCall()
		}
	}
	if c.err != nil {
		return mock.ErrorResult(c.err)
	}
	return vclient.ValkeyResult{}
}

type orphanTakeoverFixture struct {
	reconciler *ValkeyClusterReconciler
	cluster    *valkeyiov1alpha1.ValkeyCluster
	state      *valkey.ClusterState
	nodes      *valkeyiov1alpha1.ValkeyNodeList
	candidates []orphan
	client     *takeoverClient
}

// newOrphanTakeoverFixture builds a one-shard cluster with an unreachable primary.
func newOrphanTakeoverFixture(t *testing.T, persistent bool, annotation string, takeoverErr error) *orphanTakeoverFixture {
	t.Helper()
	vc := &takeoverClient{err: takeoverErr}
	replica := &valkey.NodeState{Id: "r1", Address: "10.0.0.2", Client: vc, ClusterInfo: map[string]string{"cluster_size": "1"}}
	replica.SetClusterNodesForTesting("p1 10.0.0.1:6379@16379 master,fail - 0 0 1 connected 0-16383\n" +
		"r1 10.0.0.2:6379@16379 myself,slave p1 0 0 1 connected\n")
	state := &valkey.ClusterState{Shards: []*valkey.ShardState{{PrimaryId: "p1", Nodes: []*valkey.NodeState{replica}}}}
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "c", Namespace: "ns", UID: "uid", Annotations: map[string]string{},
	}}
	if persistent {
		cluster.Spec.Persistence = &valkeyiov1alpha1.PersistenceSpec{}
	}
	if annotation != "" {
		cluster.Annotations[forceTakeoverAnnotation] = annotation
	}
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{{
		ObjectMeta: metav1.ObjectMeta{Name: "c-0-1", Namespace: "ns", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"}},
		Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
	}}}
	scheme := runtime.NewScheme()
	assert.NoError(t, clientgoscheme.AddToScheme(scheme))
	assert.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).Build()
	r := &ValkeyClusterReconciler{Client: cl, Recorder: events.NewFakeRecorder(8)}
	return &orphanTakeoverFixture{
		reconciler: r,
		cluster:    cluster,
		state:      state,
		nodes:      nodes,
		candidates: orphansToTakeOver(state),
		client:     vc,
	}
}

func TestPromoteOrphanedReplicas(t *testing.T) {
	t.Run("persistent cluster with quorum leaves recovery to Valkey", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "p1", nil)
		f.state.Shards = append(f.state.Shards,
			&valkey.ShardState{PrimaryId: "p2", Slots: []valkey.SlotsRange{{Start: 5461, End: 10922}}, Nodes: []*valkey.NodeState{orphanTestNode("p2", "p2 10.0.0.3:6379@16379 myself,master - 0 0 1 connected 5461-10922")}},
			&valkey.ShardState{PrimaryId: "p3", Slots: []valkey.SlotsRange{{Start: 10923, End: 16383}}, Nodes: []*valkey.NodeState{orphanTestNode("p3", "p3 10.0.0.4:6379@16379 myself,master - 0 0 1 connected 10923-16383")}},
		)
		assert.True(t, f.state.HasFailoverQuorum())
		_, handled := f.reconciler.promoteOrphanedReplicas(context.Background(), f.cluster, f.state, f.nodes, f.candidates)
		assert.False(t, handled)
		assert.Zero(t, f.client.takeovers)
	})

	t.Run("persistent cluster waits for explicit authorization", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "", nil)
		result, handled := f.reconciler.promoteOrphanedReplicas(context.Background(), f.cluster, f.state, f.nodes, f.candidates)
		assert.True(t, handled)
		assert.Zero(t, f.client.takeovers)
		assert.Equal(t, 30*time.Second, result.RequeueAfter)
		condition := meta.FindStatusCondition(f.cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		if assert.NotNil(t, condition) {
			assert.Equal(t, valkeyiov1alpha1.ReasonAwaitingManualTakeover, condition.Reason)
			assert.Contains(t, condition.Message, "shard 0")
			assert.Contains(t, condition.Message, "primary p1")
			assert.Contains(t, condition.Message, "replica r1")
			assert.Contains(t, condition.Message, forceTakeoverAnnotation+"=p1")
		}
		ready := meta.FindStatusCondition(f.cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		if assert.NotNil(t, ready) {
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Equal(t, valkeyiov1alpha1.ReasonAwaitingManualTakeover, ready.Reason)
		}
	})

	t.Run("one-shot annotation authorizes takeover and is cleared", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, " stale, p1 , later ", nil)
		f.client.beforeCall = func() {
			stored := &valkeyiov1alpha1.ValkeyCluster{}
			assert.NoError(t, f.reconciler.Get(context.Background(), client.ObjectKeyFromObject(f.cluster), stored))
			assert.Equal(t, "later,stale", stored.Annotations[forceTakeoverAnnotation], "consume only the failed primary ID before TAKEOVER")
		}
		_, handled := f.reconciler.promoteOrphanedReplicas(context.Background(), f.cluster, f.state, f.nodes, f.candidates)
		assert.True(t, handled)
		assert.Equal(t, 1, f.client.takeovers)
		stored := &valkeyiov1alpha1.ValkeyCluster{}
		assert.NoError(t, f.reconciler.Get(context.Background(), client.ObjectKeyFromObject(f.cluster), stored))
		assert.Equal(t, "later,stale", stored.Annotations[forceTakeoverAnnotation])
	})

	t.Run("stale annotation does not authorize a different orphan", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "stale", nil)
		_, handled := f.reconciler.promoteOrphanedReplicas(context.Background(), f.cluster, f.state, f.nodes, f.candidates)
		assert.True(t, handled)
		assert.Zero(t, f.client.takeovers)
		stored := &valkeyiov1alpha1.ValkeyCluster{}
		assert.NoError(t, f.reconciler.Get(context.Background(), client.ObjectKeyFromObject(f.cluster), stored))
		assert.Equal(t, "stale", stored.Annotations[forceTakeoverAnnotation])
	})

	t.Run("without persistence takeover remains automatic", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, false, "", nil)
		_, handled := f.reconciler.promoteOrphanedReplicas(context.Background(), f.cluster, f.state, f.nodes, f.candidates)
		assert.True(t, handled)
		assert.Equal(t, 1, f.client.takeovers)
	})

	t.Run("takeover follows primary pod running config", func(t *testing.T) {
		noPersist := map[string]string{"save": `""`, "appendonly": "no"}
		withAOF := map[string]string{"appendonly": "yes"}
		serverSpec := func(handoff bool) corev1.PodSpec {
			return corev1.PodSpec{Containers: []corev1.Container{{
				Name:    serverContainerName,
				Command: []string{shellPath, "-c", replicationAuthShell(handoff), "valkey-server", "/config/valkey.conf"},
			}}}
		}
		primaryPod := func(handoff bool) *corev1.Pod {
			return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "c-0-0-0", Namespace: "ns"}, Spec: serverSpec(handoff)}
		}
		primarySTS := func(handoff bool) *appsv1.StatefulSet {
			return &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: resourcePrefix + "c-0-0", Namespace: "ns"},
				Spec:       appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: serverSpec(handoff)}},
			}
		}
		primaryNode := func(cfg map[string]string, podName string) valkeyiov1alpha1.ValkeyNode {
			return valkeyiov1alpha1.ValkeyNode{
				ObjectMeta: metav1.ObjectMeta{Name: "c-0-0", Namespace: "ns", Generation: 2},
				Spec:       valkeyiov1alpha1.ValkeyNodeSpec{Config: cfg},
				Status:     valkeyiov1alpha1.ValkeyNodeStatus{ClusterNodeID: "p1", PodName: podName, ObservedGeneration: 2},
			}
		}
		for _, tc := range []struct {
			name       string
			clusterCfg map[string]string
			replicaID  string
			node       *valkeyiov1alpha1.ValkeyNode
			pod        *corev1.Pod
			sts        *appsv1.StatefulSet
			wantAuto   bool
		}{
			{"cluster and node disable persistence while old pod still runs without handoff", noPersist, "r1", new(primaryNode(noPersist, "c-0-0-0")), primaryPod(false), primarySTS(true), false},
			{"primary pod runs handoff even if cluster spec enables AOF", withAOF, "r1", new(primaryNode(withAOF, "c-0-0-0")), primaryPod(true), nil, true},
			{"missing pod falls back to handoff StatefulSet template", noPersist, "r1", new(primaryNode(noPersist, "")), nil, primarySTS(true), true},
			{"missing pod with persistent StatefulSet template keeps manual takeover", noPersist, "r1", new(primaryNode(noPersist, "")), nil, primarySTS(false), false},
			{"unrecorded node without pod or workload keeps manual takeover", noPersist, "", nil, nil, nil, false},
			{"deleted primary ValkeyNode on non-persistent cluster does not deadlock", noPersist, "r1", nil, nil, nil, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newOrphanTakeoverFixture(t, true, "", nil)
				f.cluster.Spec.Config = tc.clusterCfg
				f.nodes.Items[0].Status.ClusterNodeID = tc.replicaID
				if tc.node != nil {
					f.nodes.Items = append(f.nodes.Items, *tc.node)
				}
				if tc.pod != nil {
					assert.NoError(t, f.reconciler.Create(context.Background(), tc.pod))
				}
				if tc.sts != nil {
					assert.NoError(t, f.reconciler.Create(context.Background(), tc.sts))
				}
				_, handled := f.reconciler.promoteOrphanedReplicas(context.Background(), f.cluster, f.state, f.nodes, f.candidates)
				assert.True(t, handled)
				assert.Equal(t, tc.wantAuto, f.client.takeovers == 1)
			})
		}
	})

	t.Run("without persistence a failed takeover emits a Warning event", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, false, "", errors.New("connection reset"))
		recorder := events.NewFakeRecorder(8)
		f.reconciler.Recorder = recorder
		_, handled := f.reconciler.promoteOrphanedReplicas(context.Background(), f.cluster, f.state, f.nodes, f.candidates)
		assert.False(t, handled, "a failed takeover must not hold the node walk")
		assert.Equal(t, 1, f.client.takeovers)
		select {
		case event := <-recorder.Events:
			assert.Equal(t, "Warning TakeoverFailed TAKEOVER for dead primary p1 via replica r1 failed: connection reset", event)
		default:
			t.Fatal("a failed takeover must emit a Warning event")
		}
	})

	t.Run("failed takeover requires fresh approval", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "p1", errors.New("boom"))
		f.client.beforeCall = func() {
			stored := &valkeyiov1alpha1.ValkeyCluster{}
			assert.NoError(t, f.reconciler.Get(context.Background(), client.ObjectKeyFromObject(f.cluster), stored))
			assert.NotContains(t, stored.Annotations, forceTakeoverAnnotation)
		}
		_, handled := f.reconciler.promoteOrphanedReplicas(context.Background(), f.cluster, f.state, f.nodes, f.candidates)
		assert.True(t, handled)
		assert.Equal(t, 1, f.client.takeovers)
		stored := &valkeyiov1alpha1.ValkeyCluster{}
		assert.NoError(t, f.reconciler.Get(context.Background(), client.ObjectKeyFromObject(f.cluster), stored))
		assert.NotContains(t, stored.Annotations, forceTakeoverAnnotation)
		_, handled = f.reconciler.promoteOrphanedReplicas(context.Background(), f.cluster, f.state, f.nodes, f.candidates)
		assert.True(t, handled)
		assert.Equal(t, 1, f.client.takeovers, "do not repeat a failed command without fresh approval")
	})
}

// TestReplicaSynced covers when the takeover without persistence counts a
// replica as having finished its sync.
func TestReplicaSynced(t *testing.T) {
	isTrue, isFalse := corev1.ConditionTrue, corev1.ConditionFalse
	idle := map[string]string{"master_link_status": "down", "master_sync_in_progress": "0"}
	restarted := gatePod("r", "10.0.0.2", &isTrue)
	restarted.Status.ContainerStatuses[0].ContainerID = "containerd://r-2"
	// Valkey reports how long ago the link went down once it has been up.
	wentDown := map[string]string{"master_link_status": "down", "master_sync_in_progress": "0", "master_link_down_since_seconds": "40"}
	neverUp := map[string]string{"master_link_status": "down", "master_sync_in_progress": "0", "master_link_down_since_seconds": "-1"}
	member := gateMember("0", "1", "10.0.0.2", "r")
	unnamed := gateMember("0", "1", "10.0.0.2", "")
	elsewhere := gateMember("0", "1", "10.0.0.3", "r")
	// A pod from before the gate existed lists no readiness gate.
	preGatePod := func() *corev1.Pod {
		pod := gatePod("r", "10.0.0.2", nil)
		pod.Spec.ReadinessGates = nil
		return pod
	}
	// The server container gatePod gives "r" was ready before the scrape
	// (readyServerContainers).
	readyBefore := map[string]string{"r": "containerd://r-1"}
	restartedPreGate := preGatePod()
	restartedPreGate.Status.ContainerStatuses[0].ContainerID = "containerd://r-2"
	crashLoopingPreGate := preGatePod()
	crashLoopingPreGate.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	for _, tt := range []struct {
		name   string
		member valkeyiov1alpha1.ValkeyNode
		pod    *corev1.Pod
		info   map[string]string
		want   bool
	}{
		{"its pod holds the gate for the running server container", member, gatePod("r", "10.0.0.2", &isTrue), idle, true},
		{"the scrape shows a full sync the gate does not reflect yet", member, gatePod("r", "10.0.0.2", &isTrue), map[string]string{"master_sync_in_progress": "1"}, false},
		{"the scrape shows a dataset loading", member, gatePod("r", "10.0.0.2", &isTrue), map[string]string{"loading": "1"}, false},
		{"the scrape has no INFO for it", member, gatePod("r", "10.0.0.2", &isTrue), nil, false},
		{"its pod predates the gate and its link went down after coming up", member, preGatePod(), wentDown, true},
		{"its pod predates the gate and its link is up", member, preGatePod(), map[string]string{"master_link_status": "up", "master_sync_in_progress": "0"}, true},
		{"its pod predates the gate and its link has never come up", member, preGatePod(), neverUp, false},
		{"its pod predates the gate and the INFO has no link-down time", member, preGatePod(), idle, false},
		{"its pod predates the gate and the scrape shows a full sync", member, preGatePod(), map[string]string{"master_sync_in_progress": "1", "master_link_down_since_seconds": "40"}, false},
		{"its pod predates the gate and the scrape has no INFO for it", member, preGatePod(), nil, false},
		{"its pod predates the gate and its server container restarted after the scrape", member, restartedPreGate, wentDown, false},
		{"its pod predates the gate and its server container is not running", member, crashLoopingPreGate, wentDown, false},
		{"its pod has no gate yet", member, gatePod("r", "10.0.0.2", nil), idle, false},
		{"its gate is False", member, gatePod("r", "10.0.0.2", &isFalse), idle, false},
		{"the gate was earned by an earlier server container", member, restarted, idle, false},
		{"the pod under the node's name has another IP", member, gatePod("r", "10.0.0.9", &isTrue), idle, false},
		{"its pod is missing", member, nil, idle, false},
		{"its ValkeyNode has no pod yet", unnamed, gatePod("r", "10.0.0.2", &isTrue), idle, false},
		{"no ValkeyNode has its address", elsewhere, gatePod("r", "10.0.0.2", &isTrue), idle, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, clientgoscheme.AddToScheme(scheme))
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.pod != nil {
				builder = builder.WithObjects(tt.pod)
			}
			r := &ValkeyClusterReconciler{Client: builder.Build()}
			nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{tt.member}}
			assert.Equal(t, tt.want, r.replicaSynced(context.Background(), nodes, gateReplica("10.0.0.2", tt.info), readyBefore))
		})
	}
}

func TestTakeoverWaitMessage(t *testing.T) {
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{gateMember("2", "1", "10.0.0.2", "r")}}
	waiting := []orphan{
		{primaryId: "p1", replica: &valkey.NodeState{Id: "r1", Address: "10.0.0.2"}},
		{primaryId: "p3", replica: &valkey.NodeState{Address: "10.0.0.4"}},
	}
	window := 90 * time.Second
	assert.Equal(t, "Updating ValkeyNodes", takeoverWaitMessage(nodes, nil, window))
	assert.Equal(t, "Updating ValkeyNodes: the takeover of shard 2 primary p1 is waiting for replica r1 to finish its sync, "+
		"or until the primary has been unreachable for 1m30s", takeoverWaitMessage(nodes, waiting[:1], window))
	assert.Equal(t, "Updating ValkeyNodes: the takeover of shard 2 primary p1 is waiting for replica r1 to finish its sync, "+
		"or until the primary has been unreachable for 1m30s, with 1 more waiting", takeoverWaitMessage(nodes, waiting, window))
	assert.Equal(t, "Updating ValkeyNodes: the takeover of primary p3 is waiting for replica 10.0.0.4 to finish its sync, "+
		"or until the primary has been unreachable for 1m30s", takeoverWaitMessage(nodes, waiting[1:], window))
}

func TestHasAuthorizedOrphan(t *testing.T) {
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		forceTakeoverAnnotation: "p2,p3",
	}}}
	candidates := []orphan{{primaryId: "p1"}, {primaryId: "p2"}}
	assert.True(t, hasAuthorizedOrphan(cluster, candidates))
	assert.False(t, hasAuthorizedOrphan(cluster, candidates[:1]))
}

func TestParseForceTakeoverIDs(t *testing.T) {
	assert.Equal(t, map[string]bool{"p1": true, "p2": true}, parseForceTakeoverIDs(" p1, ,p2,p1 "))
}

func TestClearRecoveredForceTakeoverIDs(t *testing.T) {
	scheme := runtime.NewScheme()
	assert.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "c", Namespace: "ns", Annotations: map[string]string{forceTakeoverAnnotation: "p1,p2"},
	}}
	r := &ValkeyClusterReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()}
	state := &valkey.ClusterState{PendingNodes: []*valkey.NodeState{{Id: "p1"}}}

	assert.NoError(t, r.pruneRecoveredForceTakeoverIDs(context.Background(), cluster, state))
	stored := &valkeyiov1alpha1.ValkeyCluster{}
	assert.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(cluster), stored))
	assert.Equal(t, "p2", stored.Annotations[forceTakeoverAnnotation])

	cluster = stored
	assert.NoError(t, r.pruneRecoveredForceTakeoverIDs(context.Background(), cluster, &valkey.ClusterState{}))
	assert.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(cluster), stored))
	assert.Equal(t, "p2", stored.Annotations[forceTakeoverAnnotation], "an incomplete scrape must preserve pending authorization")

	unreachable := &valkey.ClusterState{}
	unreachable.NoteIncompleteForTesting("10.0.0.2", "", valkey.FailedConnection)
	assert.NoError(t, r.pruneRecoveredForceTakeoverIDs(context.Background(), stored, unreachable))
	assert.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(cluster), stored))
	assert.Equal(t, "p2", stored.Annotations[forceTakeoverAnnotation], "a primary that cannot be dialled keeps its approval")

	// p2 answered CLUSTER MYID, then CLUSTER INFO failed: it is up, as
	// orphansToTakeOver sees it, so its approval goes.
	answered := &valkey.ClusterState{}
	answered.NoteIncompleteForTesting("10.0.0.2", "p2", "CLUSTER INFO")
	assert.NoError(t, r.pruneRecoveredForceTakeoverIDs(context.Background(), stored, answered))
	assert.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(cluster), stored))
	assert.NotContains(t, stored.Annotations, forceTakeoverAnnotation)
}

func TestManualTakeoverMessage(t *testing.T) {
	t.Run("reports replication state before approval", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "", nil)
		f.candidates[0].replica.Info = map[string]string{
			"slave_repl_offset": "18432", "master_sync_in_progress": "1", "master_link_status": "down",
		}
		message := manualTakeoverMessage(f.cluster, f.nodes, f.candidates)
		assert.Contains(t, message, "offset 18432, sync in progress: yes, primary link: down")
		assert.Contains(t, message, "shard 0 primary p1")
		assert.Contains(t, message, "force-takeover=p1")
		assert.NotContains(t, message, "--overwrite replaces")
	})
	t.Run("reports missing observations and omits unknown shard", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "", nil)
		message := manualTakeoverMessage(f.cluster, &valkeyiov1alpha1.ValkeyNodeList{}, f.candidates)
		assert.Contains(t, message, "offset unknown, sync in progress: unknown, primary link: unknown")
		assert.NotContains(t, message, "shard -1")
	})
	t.Run("zero offset is reported without implying missing data", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "", nil)
		f.candidates[0].replica.Info = map[string]string{
			"slave_repl_offset": "0", "master_sync_in_progress": "0", "master_link_status": "up",
		}
		assert.Contains(t, manualTakeoverMessage(f.cluster, f.nodes, f.candidates), "offset 0, sync in progress: no, primary link: up")
	})
	t.Run("requests fresh approval after a failed command", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "p1", errors.New("command rejected"))
		_, handled := f.reconciler.promoteOrphanedReplicas(context.Background(), f.cluster, f.state, f.nodes, f.candidates)
		assert.True(t, handled)
		condition := meta.FindStatusCondition(f.cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		if assert.NotNil(t, condition) {
			assert.Contains(t, condition.Message, "force-takeover=p1")
			assert.NotContains(t, condition.Message, "awaiting an attempt")
		}
	})
	t.Run("warns when the replication source has a different node ID", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "", nil)
		f.candidates[0].replica.Info = map[string]string{"master_host": "10.0.0.1", "master_port": "6379"}
		source := &valkey.NodeState{Id: "p1", Address: "10.0.0.1", Port: 6379}
		f.state.PendingNodes = []*valkey.NodeState{source}
		noteReplacementPrimaries(f.state, f.candidates)
		assert.NotContains(t, manualTakeoverMessage(f.cluster, f.nodes, f.candidates), "different node")
		source.Id = "new-primary"
		noteReplacementPrimaries(f.state, f.candidates)
		assert.Contains(t, manualTakeoverMessage(f.cluster, f.nodes, f.candidates), "different node (new-primary)")
	})
	t.Run("warns once about replacing multiple approvals", func(t *testing.T) {
		f := newOrphanTakeoverFixture(t, true, "", nil)
		candidates := []orphan{{primaryId: "p2", replica: f.candidates[0].replica}, f.candidates[0]}
		message := manualTakeoverMessage(f.cluster, f.nodes, candidates)
		assert.Equal(t, 1, strings.Count(message, "--overwrite replaces"))
		assert.Greater(t, strings.Index(message, "For multiple approvals"), strings.Index(message, "primary p2"))
	})
}
