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
	"fmt"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	vclient "github.com/valkey-io/valkey-go"
	vmock "github.com/valkey-io/valkey-go/mock"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestSetCondition(t *testing.T) {
	g := NewWithT(t)

	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Generation = 1

	// 1. Add a new condition
	setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "reconciling", metav1.ConditionFalse)

	g.Expect(cluster.Status.Conditions).To(HaveLen(1))
	readyCond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
	g.Expect(readyCond).NotTo(BeNil())
	g.Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ReasonReconciling))
	g.Expect(readyCond.ObservedGeneration).To(Equal(int64(1)))

	// 2. Update an existing condition
	cluster.Generation = 2
	setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonClusterHealthy, "healthy", metav1.ConditionTrue)
	g.Expect(cluster.Status.Conditions).To(HaveLen(1))
	readyCond = meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
	g.Expect(readyCond).NotTo(BeNil())
	g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ReasonClusterHealthy))
	g.Expect(readyCond.ObservedGeneration).To(Equal(int64(2)))

	// 3. Add a different condition
	setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonAddingNodes, "adding nodes", metav1.ConditionTrue)
	g.Expect(cluster.Status.Conditions).To(HaveLen(2))
	progressingCond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
	g.Expect(progressingCond).NotTo(BeNil())
	g.Expect(progressingCond.Status).To(Equal(metav1.ConditionTrue))
}

func TestApplyConfigurationWarnings(t *testing.T) {
	g := NewWithT(t)

	ctx := context.Background()
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	recorder := events.NewFakeRecorder(10)
	r := &ValkeyClusterReconciler{Recorder: recorder}
	graceMessage := "spec.terminationGracePeriodSeconds (20s) is below the recommended 30s for cluster-manual-failover-timeout; SIGKILL may interrupt the graceful failover on shutdown"

	g.Expect(cluster.Status.Conditions).To(BeEmpty())

	// Add a warning and ensure the condition is updated
	r.applyConfigurationWarnings(ctx, cluster, []configWarning{{
		reason:  valkeyiov1alpha1.ReasonGracePeriodTooShort,
		message: graceMessage,
	}})

	cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionConfigurationWarning)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonGracePeriodTooShort))
	g.Expect(cond.Message).To(Equal(graceMessage))
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(<-recorder.Events).To(ContainSubstring(valkeyiov1alpha1.ReasonGracePeriodTooShort))

	// Add another warning and ensure the condition is updated with multiple warnings
	r.applyConfigurationWarnings(ctx, cluster, []configWarning{
		{reason: valkeyiov1alpha1.ReasonGracePeriodTooShort, message: graceMessage},
		{reason: valkeyiov1alpha1.ReasonUnsupportedConfigDirective, message: "directive warning"},
	})

	cond = meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionConfigurationWarning)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonMultipleConfigurationWarnings))
	g.Expect(cond.Message).To(Equal(graceMessage + "; directive warning"))
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(<-recorder.Events).To(ContainSubstring(valkeyiov1alpha1.ReasonUnsupportedConfigDirective))

	// Warnings that share the same reason should keep that reason.
	r.applyConfigurationWarnings(ctx, cluster, []configWarning{
		{reason: valkeyiov1alpha1.ReasonUnsupportedConfigDirective, message: "directive warning"},
		{reason: valkeyiov1alpha1.ReasonUnsupportedConfigDirective, message: "another directive warning"},
	})

	cond = meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionConfigurationWarning)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonUnsupportedConfigDirective))
	g.Expect(cond.Message).To(Equal("another directive warning; directive warning"))
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))

	// Reapplying the exact same warning set should keep the condition stable.
	before := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionConfigurationWarning)
	r.applyConfigurationWarnings(ctx, cluster, []configWarning{
		{reason: valkeyiov1alpha1.ReasonUnsupportedConfigDirective, message: "directive warning"},
		{reason: valkeyiov1alpha1.ReasonUnsupportedConfigDirective, message: "another directive warning"},
	})
	after := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionConfigurationWarning)
	g.Expect(after).NotTo(BeNil())
	g.Expect(after.Reason).To(Equal(before.Reason))
	g.Expect(after.Message).To(Equal(before.Message))

	// remove all warnings and ensure the condition is removed
	r.applyConfigurationWarnings(ctx, cluster, nil)
	g.Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionConfigurationWarning)).To(BeNil())
}

// TestNodesWithFailedACL pins the distinction the cluster status depends on:
// a failed apply is surfaced, propagation is not. Reporting propagation would
// take the cluster out of healthy on every routine ACL edit, since it is the
// normal state until the mounted aclfile catches up. A node rejecting the
// operator's password is reported separately, before the topology checks.
func TestNodesWithFailedACL(t *testing.T) {
	g := NewWithT(t)

	node := func(name, reason string, status metav1.ConditionStatus) valkeyiov1alpha1.ValkeyNode {
		n := valkeyiov1alpha1.ValkeyNode{}
		n.Name = name
		meta.SetStatusCondition(&n.Status.Conditions, metav1.Condition{
			Type:   valkeyiov1alpha1.ValkeyNodeConditionACLApplied,
			Status: status,
			Reason: reason,
		})
		return n
	}

	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		node("applied", valkeyiov1alpha1.ValkeyNodeReasonApplied, metav1.ConditionTrue),
		node("propagating", valkeyiov1alpha1.ValkeyNodeReasonPendingPropagation, metav1.ConditionFalse),
		node("broken", valkeyiov1alpha1.ValkeyNodeReasonApplyFailed, metav1.ConditionFalse),
		node("locked-out-b", valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed, metav1.ConditionFalse),
		node("locked-out-a", valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed, metav1.ConditionFalse),
		node("locked-out-not-ready", valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed, metav1.ConditionFalse),
		{}, // no ACLApplied condition at all
		node("locked-out-bool-only", valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed, metav1.ConditionFalse),
	}}
	for i := range nodes.Items {
		name := nodes.Items[i].Name
		setNodeReady(&nodes.Items[i], name != "locked-out-not-ready" && name != "locked-out-bool-only")
	}
	// The bool alone must not make a node count as Ready.
	setDeprecatedReady(&nodes.Items[len(nodes.Items)-1].Status, true)

	g.Expect(nodesWithFailedACL(nodes)).To(Equal([]string{"broken"}))
	// Sorted, so the cluster message does not change with the cache's order. A
	// node that is not Ready is not re-checked, so its condition may be stale.
	g.Expect(nodesRejectingOperator(nodes)).To(Equal([]string{"locked-out-a", "locked-out-b"}))
	g.Expect(nodesRejectingOperator(&valkeyiov1alpha1.ValkeyNodeList{})).To(BeEmpty())
	g.Expect(nodesWithFailedACL(&valkeyiov1alpha1.ValkeyNodeList{})).To(BeEmpty())
}

func TestApplyNodesUnreachable(t *testing.T) {
	g := NewWithT(t)

	ctx := context.Background()
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	cluster.Generation = 3
	recorder := events.NewFakeRecorder(10)
	recorder.Verbose = true
	r := &ValkeyClusterReconciler{Client: unreachableTestClient(t, unreachableTestNode("c-0-0", "10.0.0.4", true, "")), Recorder: recorder}

	r.applyNodesUnreachable(ctx, cluster, &valkey.ClusterState{})
	g.Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)).To(BeNil())

	state := &valkey.ClusterState{}
	state.NoteIncompleteForTesting("10.0.0.4", "abc", "CLUSTER NODES")
	r.applyNodesUnreachable(ctx, cluster, state)

	cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonNodeQueryFailed))
	g.Expect(cond.Message).To(Equal("could not query 10.0.0.4 (id abc, CLUSTER NODES failed)"))
	g.Expect(cond.ObservedGeneration).To(Equal(int64(3)))
	g.Eventually(recorder.Events).Should(Receive(Equal("Warning NodeQueryFailed QueryNodes could not query 10.0.0.4 (id abc, CLUSTER NODES failed)")),
		"the NodesUnreachable Warning was not emitted")

	// The same pod on the next pass must not raise another event.
	r.applyNodesUnreachable(ctx, cluster, state)
	g.Expect(recorder.Events).To(BeEmpty())

	r.applyNodesUnreachable(ctx, cluster, &valkey.ClusterState{})
	g.Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)).To(BeNil())

	r.applyNodesUnreachable(ctx, cluster, state)
	before := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)
	g.Expect(before).NotTo(BeNil())
	kept := *before
	// A pass that did not scrape, such as a paused one, leaves it as it is.
	r.applyNodesUnreachable(ctx, cluster, nil)
	g.Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)).To(Equal(&kept))
}

// A primary whose CLUSTER INFO failed while its replica still follows it is
// named once, with the command that failed.
func TestNodesUnreachableFromAScrape(t *testing.T) {
	g := NewWithT(t)
	ctrl := gomock.NewController(t)
	blob := func(s string) vclient.ValkeyResult { return vmock.Result(vmock.ValkeyBlobString(s)) }
	scrape := func(results ...vclient.ValkeyResult) vclient.Client {
		c := vmock.NewClient(ctrl)
		c.EXPECT().
			DoMulti(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(results)
		return c
	}
	clients := map[string]vclient.Client{
		"10.0.0.1:6379": scrape(blob("abc"), blob("shard-1"), blob("role:master\r\n"),
			vmock.Result(vmock.ValkeyError("BUSY Valkey is busy running a script")),
			blob("abc 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n")),
		"10.0.0.2:6379": scrape(blob("def"), blob("shard-1"), blob("role:slave\r\nmaster_link_status:up\r\n"),
			blob("cluster_known_nodes:2\r\ncluster_size:1\r\n"),
			blob("def 10.0.0.2:6379@16379 myself,slave abc 0 0 1 connected\n"+
				"abc 10.0.0.1:6379@16379 master,fail? - 0 0 1 connected 0-16383\n")),
	}
	dial := func(_ context.Context, address string) (vclient.Client, error) { return clients[address], nil }
	state := valkey.GetClusterState(context.Background(), []string{"10.0.0.1", "10.0.0.2"}, 6379, dial)

	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	r := &ValkeyClusterReconciler{Client: unreachableTestClient(t), Recorder: events.NewFakeRecorder(10)}
	r.applyNodesUnreachable(context.Background(), cluster, state)

	cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary))
	g.Expect(cond.Message).To(Equal("slots stay assigned to primary abc at 10.0.0.1 (CLUSTER INFO failed); a replica still follows it"))
}

func TestNodesUnreachableMessage(t *testing.T) {
	down := func(address string) valkey.IncompleteScrape {
		return valkey.IncompleteScrape{Address: address, Failed: "connection"}
	}
	for _, tc := range []struct {
		name       string
		held       []valkey.HeldPrimary
		incomplete []valkey.IncompleteScrape
		reason     string
		message    string
	}{
		{
			name: "pods sorted by address, each with what failed",
			incomplete: []valkey.IncompleteScrape{
				{Address: "10.0.0.2", Id: "bbb", Failed: "CLUSTER NODES"},
				down("10.0.0.10"),
				{Address: "10.0.0.1", Id: "aaa", Failed: "CLUSTER INFO"},
			},
			reason:  valkeyiov1alpha1.ReasonNodeQueryFailed,
			message: "could not query 10.0.0.1 (id aaa, CLUSTER INFO failed), 10.0.0.10 (connection failed), 10.0.0.2 (id bbb, CLUSTER NODES failed)",
		},
		{
			name: "each held primary once, with what failed at its pod",
			held: []valkey.HeldPrimary{{Id: "p1", Host: "10.0.0.1", ReplicaFollows: true}, {Id: "p2", Host: "10.0.0.2", ReplicaFollows: true}},
			incomplete: []valkey.IncompleteScrape{
				down("10.0.0.1"),
				{Address: "10.0.0.2", Id: "p2", Failed: "CLUSTER INFO"},
				{Address: "10.0.0.5", Id: "r3", Failed: "CLUSTER NODES"},
			},
			reason: valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary,
			message: "slots stay assigned to primaries p1 at 10.0.0.1 (connection failed), p2 at 10.0.0.2 (CLUSTER INFO failed); " +
				"replicas still follow them; could not query 10.0.0.5 (id r3, CLUSTER NODES failed)",
		},
		{
			name:       "a held primary no replica follows",
			held:       []valkey.HeldPrimary{{Id: "ghi", Host: "10.0.0.3"}},
			incomplete: []valkey.IncompleteScrape{{Address: "10.0.0.3", Id: "ghi", Failed: "CLUSTER INFO"}},
			reason:     valkeyiov1alpha1.ReasonNodeQueryFailed,
			message:    "slots stay assigned to primary ghi at 10.0.0.3 (CLUSTER INFO failed)",
		},
		{
			name:    "a followed primary whose pod is gone",
			held:    []valkey.HeldPrimary{{Id: "ghi", Host: "10.0.0.9", ReplicaFollows: true}},
			reason:  valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary,
			message: "slots stay assigned to primary ghi at 10.0.0.9; a replica still follows it",
		},
		{
			name:    "a followed primary no table gives an address",
			held:    []valkey.HeldPrimary{{Id: "ghi", ReplicaFollows: true}},
			reason:  valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary,
			message: "slots stay assigned to primary ghi; a replica still follows it",
		},
		{
			name:       "a new pod at a held primary's address is named on its own",
			held:       []valkey.HeldPrimary{{Id: "ghi", Host: "10.0.0.3", ReplicaFollows: true}},
			incomplete: []valkey.IncompleteScrape{{Address: "10.0.0.3", Id: "new", Failed: "CLUSTER INFO"}},
			reason:     valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary,
			message:    "slots stay assigned to primary ghi at 10.0.0.3; a replica still follows it; could not query 10.0.0.3 (id new, CLUSTER INFO failed)",
		},
		{
			name:       "more pods than it names",
			incomplete: []valkey.IncompleteScrape{down("10.0.1.5"), down("10.0.1.4"), down("10.0.1.3"), down("10.0.1.2"), down("10.0.1.1")},
			reason:     valkeyiov1alpha1.ReasonNodeQueryFailed,
			message: "could not query 10.0.1.1 (connection failed), 10.0.1.2 (connection failed), 10.0.1.3 (connection failed), " +
				"10.0.1.4 (connection failed), and 1 more",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, message := nodesUnreachable(tc.held, tc.incomplete)
			if reason != tc.reason || message != tc.message {
				t.Fatalf("got %s %q, want %s %q", reason, message, tc.reason, tc.message)
			}
		})
	}
}

// The Warning follows only a pod or primary that warrants one appearing, or
// their reason changing, not every change of the message.
func TestNodesUnreachableWarnsOnlyForANewAddressOrReason(t *testing.T) {
	g := NewWithT(t)

	ctx := context.Background()
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	recorder := events.NewFakeRecorder(10)
	ready := []*valkeyiov1alpha1.ValkeyNode{unreachableTestNode("c-0-0", "10.0.0.1", true, ""), unreachableTestNode("c-0-1", "10.0.0.12", true, "")}
	for i := 1; i <= 5; i++ {
		ready = append(ready, unreachableTestNode(fmt.Sprintf("c-1-%d", i), fmt.Sprintf("10.0.1.%d", i), true, ""))
	}
	r := &ValkeyClusterReconciler{Client: unreachableTestClient(t, ready...), Recorder: recorder}

	dropped := func(scrapes ...valkey.IncompleteScrape) *valkey.ClusterState {
		state := &valkey.ClusterState{}
		for _, s := range scrapes {
			state.NoteIncompleteForTesting(s.Address, s.Id, s.Failed, s.Slots...)
		}
		return state
	}
	refused := func(address string) valkey.IncompleteScrape {
		return valkey.IncompleteScrape{Address: address, Failed: "CLUSTER MYID"}
	}
	replica := &valkey.NodeState{Address: "10.0.0.2", Id: "def"}
	replica.SetClusterNodesForTesting("def 10.0.0.2:6379@16379 myself,slave abc 0 0 1 connected\n" +
		"abc 10.0.0.1:6379@16379 master - 0 0 1 connected 0-16383\n")
	held := &valkey.ClusterState{Shards: []*valkey.ShardState{{Id: "shard-0", Nodes: []*valkey.NodeState{replica}}}}
	held.NoteIncompleteForTesting("10.0.0.1", "", "CLUSTER MYID")
	many := dropped(refused("10.0.1.1"), refused("10.0.1.2"), refused("10.0.1.3"), refused("10.0.1.4"), refused("10.0.1.5"))

	for _, step := range []struct {
		name  string
		state *valkey.ClusterState
		warns bool
	}{
		{"a Ready pod refuses CLUSTER MYID", dropped(refused("10.0.0.12")), true},
		{"the same pod fails another command", dropped(valkey.IncompleteScrape{Address: "10.0.0.12", Id: "xyz", Failed: "CLUSTER NODES"}), false},
		{"a second Ready pod refuses CLUSTER MYID", dropped(refused("10.0.0.12"), refused("10.0.0.1")), true},
		{"the first pod answers again", dropped(refused("10.0.0.1")), false},
		{"a replica still follows the primary at that address", held, true},
		{"no replica follows it any more", dropped(refused("10.0.0.1")), true},
		{"more pods than the message names", many, true},
		{"the same pods again", many, false},
	} {
		r.applyNodesUnreachable(ctx, cluster, step.state)
		if step.warns {
			g.Expect(recorder.Events).To(Receive(), "%s: no Warning", step.name)
		}
		g.Expect(recorder.Events).To(BeEmpty(), "%s: unexpected Warning", step.name)
	}
}

// updateStatus sets NodesUnreachable from the pass's scrape. A pass with no
// scrape leaves it as it is, and one where every pod answered removes it.
func TestUpdateStatusSetsNodesUnreachableFromTheScrape(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	cl := fake.NewClientBuilder().WithScheme(unreachableTestScheme(t)).
		WithObjects(cluster, unreachableTestPod("c-0-0-0", "10.0.0.4", true)).WithStatusSubresource(cluster).Build()
	r := &ValkeyClusterReconciler{Client: cl, Recorder: events.NewFakeRecorder(10)}

	state := &valkey.ClusterState{}
	state.NoteIncompleteForTesting("10.0.0.4", "", "connection")
	g.Expect(r.updateStatus(ctx, cluster, state)).To(Succeed())
	stored := &valkeyiov1alpha1.ValkeyCluster{}
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(cluster), stored)).To(Succeed())
	cond := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Message).To(Equal("could not query 10.0.0.4 (connection failed)"))
	kept := *cond

	g.Expect(r.updateStatus(ctx, cluster, nil)).To(Succeed())
	stored = &valkeyiov1alpha1.ValkeyCluster{}
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(cluster), stored)).To(Succeed())
	g.Expect(meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)).To(Equal(&kept))

	g.Expect(r.updateStatus(ctx, cluster, &valkey.ClusterState{})).To(Succeed())
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(cluster), stored)).To(Succeed())
	g.Expect(meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)).To(BeNil())
}

// A status write triggers the next reconcile, which can read a cached cluster
// whose status does not have the condition the last one wrote yet. That pass
// must not repeat the Warning. After a restart, the stored condition stands in.
func TestNodesUnreachableWarnsOnceWhenTheCachedStatusIsStale(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	scheme := runtime.NewScheme()
	g.Expect(valkeyiov1alpha1.AddToScheme(scheme)).To(Succeed())
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()

	// ghi's pod and ValkeyNode are gone while its replica still follows it.
	replica := &valkey.NodeState{Address: "10.0.0.2", Id: "def"}
	replica.SetClusterNodesForTesting("def 10.0.0.2:6379@16379 myself,slave ghi 0 0 1 connected\n" +
		"ghi 10.0.0.9:6379@16379 master,fail - 0 0 1 connected 0-16383\n")
	state := &valkey.ClusterState{Shards: []*valkey.ShardState{{Id: "shard-0", Nodes: []*valkey.NodeState{replica}}}}

	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	stale := cluster.DeepCopy()
	recorder := events.NewFakeRecorder(10)
	r := &ValkeyClusterReconciler{Client: cl, Recorder: recorder}

	r.applyNodesUnreachable(ctx, cluster, state)
	g.Expect(recorder.Events).To(Receive(ContainSubstring(valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary)))
	r.applyNodesUnreachable(ctx, stale, state)
	g.Expect(recorder.Events).To(BeEmpty(), "the next reconcile read a stale cached status and warned again")

	restarted := &ValkeyClusterReconciler{Client: cl, Recorder: recorder}
	restarted.applyNodesUnreachable(ctx, cluster, state)
	g.Expect(recorder.Events).To(BeEmpty(), "a restarted operator warned again for what the stored condition shows")
}

// Pods the operator is rolling or still starting are not ready. A failed
// connection to one is left out of the condition, and a failed command stays
// in it without a Warning. A ready pod's failed connection stays in the
// condition without a Warning. A ready pod that refuses a command warns once,
// however the roll moves on.
func TestNodesUnreachableStaysQuietWhileTheOperatorRollsOrStartsPods(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	recorder := events.NewFakeRecorder(10)
	cl := unreachableTestClient(t,
		unreachableTestNode("c-0-0", "10.0.0.14", true, ""),
		unreachableTestNode("c-1-0", "10.0.1.12", false, ""),
		unreachableTestNode("c-2-0", "10.0.2.11", false, ""),
		unreachableTestNode("c-2-1", "10.0.2.12", false, ""),
		unreachableTestNode("c-3-0", "10.0.3.1", true, ""),
	)
	addUnreachableTestPods(t, cl,
		unreachableTestPod("c-0-0-0", "10.0.0.14", true),
		unreachableTestPod("c-1-0-0", "10.0.1.12", false),
		unreachableTestPod("c-2-0-0", "10.0.2.11", false),
		unreachableTestPod("c-2-1-0", "10.0.2.12", false),
		unreachableTestPod("c-3-0-0", "10.0.3.1", true),
	)
	r := &ValkeyClusterReconciler{Client: cl, Recorder: recorder}

	dropped := func(scrapes ...valkey.IncompleteScrape) *valkey.ClusterState {
		state := &valkey.ClusterState{}
		for _, s := range scrapes {
			state.NoteIncompleteForTesting(s.Address, s.Id, s.Failed)
		}
		return state
	}
	down := func(address string) valkey.IncompleteScrape {
		return valkey.IncompleteScrape{Address: address, Failed: valkey.FailedConnection}
	}
	refused := valkey.IncompleteScrape{Address: "10.0.0.14", Failed: "CLUSTER MYID"}
	const refusedMessage = "could not query 10.0.0.14 (CLUSTER MYID failed)"

	for _, step := range []struct {
		name    string
		state   *valkey.ClusterState
		message string
		warns   bool
	}{
		{"a new cluster's pods cannot be dialled yet", dropped(down("10.0.1.12"), down("10.0.2.11"), down("10.0.2.12")), "", false},
		{"a pod that is still starting fails a command", dropped(valkey.IncompleteScrape{Address: "10.0.1.12", Id: "n1", Failed: "CLUSTER INFO"}),
			"could not query 10.0.1.12 (id n1, CLUSTER INFO failed)", false},
		{"a Ready pod's connection fails", dropped(down("10.0.3.1")), "could not query 10.0.3.1 (connection failed)", false},
		{"a Ready pod refuses CLUSTER MYID", dropped(refused), refusedMessage, true},
		{"a Ready pod's connection fails meanwhile", dropped(refused, down("10.0.3.1")),
			"could not query 10.0.0.14 (CLUSTER MYID failed), 10.0.3.1 (connection failed)", false},
		{"the roll restarts a pod", dropped(refused, down("10.0.1.12")), refusedMessage, false},
		{"the roll moves to the next pod", dropped(refused, down("10.0.2.11")), refusedMessage, false},
		{"and the next", dropped(refused, down("10.0.2.12")), refusedMessage, false},
	} {
		r.applyNodesUnreachable(ctx, cluster, step.state)
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)
		if step.message == "" {
			g.Expect(cond).To(BeNil(), step.name)
		} else {
			g.Expect(cond).NotTo(BeNil(), step.name)
			g.Expect(cond.Message).To(Equal(step.message), step.name)
		}
		if step.warns {
			g.Expect(recorder.Events).To(Receive(), "%s: no Warning", step.name)
		}
		g.Expect(recorder.Events).To(BeEmpty(), "%s: unexpected Warning", step.name)
	}
}

// A failed connection counts only where a server is expected to answer: at a
// running pod's address, unless the pod is terminating or its server is not
// ready and still starting, or at a held primary's. The address of a pod that
// has finished, or that no pod has, is left out, whatever its ValkeyNode
// reports. A server that restarted, or that is not ready long after it started,
// stays. When the pods cannot be listed, every failed connection stays.
func TestNodesUnreachableLeavesOutAddressesNoServerIsExpectedToAnswerAt(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	finished := unreachableTestPod("c-0-2-0", "10.0.0.3", true)
	finished.Status.Phase = corev1.PodSucceeded
	evicted := unreachableTestPod("c-0-3-old", "10.0.0.6", false)
	evicted.Status.Phase = corev1.PodFailed
	// The finalizer keeps the pod after the Delete below, with a
	// deletionTimestamp and the ready status it had before its server stopped.
	terminating := unreachableTestPod("c-0-5-0", "10.0.0.7", true)
	terminating.Finalizers = []string{"test"}
	notStarted := unreachableTestPod("c-0-6-0", "10.0.0.8", false)
	notStarted.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
	restarted := unreachableTestPod("c-0-7-0", "10.0.0.10", false)
	restarted.Status.ContainerStatuses[0].RestartCount = 1
	stuck := unreachableTestPod("c-0-8-0", "10.0.0.11", false)
	stuck.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(time.Now().Add(-answerGrace - time.Second))
	// c-0-4's ValkeyNode is not Ready for a reason that says nothing about
	// reaching its server, such as a Service error.
	cl := unreachableTestClient(t, unreachableTestNode("c-0-4", "10.0.0.5", false, ""))
	addUnreachableTestPods(t, cl,
		unreachableTestPod("c-0-0-0", "10.0.0.1", true),
		unreachableTestPod("c-0-1-0", "10.0.0.2", false),
		finished,
		unreachableTestPod("c-0-4-0", "10.0.0.5", true),
		evicted,
		unreachableTestPod("c-0-3-new", "10.0.0.6", true),
		terminating, notStarted, restarted, stuck,
	)
	if err := cl.Delete(ctx, terminating); err != nil {
		t.Fatal(err)
	}
	down := func(addresses ...string) *valkey.ClusterState {
		state := &valkey.ClusterState{}
		for _, a := range addresses {
			state.NoteIncompleteForTesting(a, "", valkey.FailedConnection)
		}
		return state
	}
	condition := func() *metav1.Condition {
		return meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)
	}
	r := &ValkeyClusterReconciler{Client: cl, Recorder: events.NewFakeRecorder(10)}

	r.applyNodesUnreachable(ctx, cluster, down("10.0.0.2"))
	g.Expect(condition()).To(BeNil(), "a pod that is not ready")
	r.applyNodesUnreachable(ctx, cluster, down("10.0.0.3"))
	g.Expect(condition()).To(BeNil(), "a pod that has finished")
	r.applyNodesUnreachable(ctx, cluster, down("10.0.0.9"))
	g.Expect(condition()).To(BeNil(), "an address no pod has")

	r.applyNodesUnreachable(ctx, cluster, down("10.0.0.7"))
	g.Expect(condition()).To(BeNil(), "a ready pod that is terminating")
	r.applyNodesUnreachable(ctx, cluster, down("10.0.0.8"))
	g.Expect(condition()).To(BeNil(), "a pod whose server container has not started")

	r.applyNodesUnreachable(ctx, cluster, down("10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.5", "10.0.0.6", "10.0.0.7", "10.0.0.8", "10.0.0.9"))
	g.Expect(condition()).NotTo(BeNil())
	g.Expect(condition().Message).To(Equal("could not query 10.0.0.1 (connection failed), 10.0.0.5 (connection failed), 10.0.0.6 (connection failed)"),
		"ready pods stay, including one whose ValkeyNode is not Ready and one at the IP of an evicted pod")
	r.applyNodesUnreachable(ctx, cluster, down("10.0.0.10", "10.0.0.11"))
	g.Expect(condition()).NotTo(BeNil())
	g.Expect(condition().Message).To(Equal("could not query 10.0.0.10 (connection failed), 10.0.0.11 (connection failed)"),
		"a server that restarted stays, and so does one not ready long after it started")

	// A held primary at an address no pod has.
	replica := &valkey.NodeState{Address: "10.0.0.1", Id: "def"}
	replica.SetClusterNodesForTesting("def 10.0.0.1:6379@16379 myself,slave ghi 0 0 1 connected\n" +
		"ghi 10.0.0.9:6379@16379 master - 0 0 1 connected 0-16383\n")
	held := &valkey.ClusterState{Shards: []*valkey.ShardState{{Id: "shard-0", Nodes: []*valkey.NodeState{replica}}}}
	held.NoteIncompleteForTesting("10.0.0.9", "", valkey.FailedConnection)
	r.applyNodesUnreachable(ctx, cluster, held)
	g.Expect(condition()).NotTo(BeNil())
	g.Expect(condition().Message).To(Equal("slots stay assigned to primary ghi at 10.0.0.9 (connection failed); a replica still follows it"))

	failing := interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, pods := list.(*corev1.PodList); pods {
				return errors.New("list failed")
			}
			return c.List(ctx, list, opts...)
		},
	})
	r = &ValkeyClusterReconciler{Client: failing, Recorder: events.NewFakeRecorder(10)}
	cluster.Status.Conditions = nil
	r.applyNodesUnreachable(ctx, cluster, down("10.0.0.2"))
	g.Expect(condition()).NotTo(BeNil(), "a failed pod List dropped a failed connection")
	g.Expect(condition().Message).To(Equal("could not query 10.0.0.2 (connection failed)"))
}

// expectedToAnswer bounds each pod it leaves out: a terminating pod only until
// answerGrace past its deletion deadline, and a waiting server only while it
// waits on its own creation and no init container has failed.
func TestExpectedToAnswerBoundsTerminatingAndWaitingPods(t *testing.T) {
	now := time.Now()
	waiting := func(name, ip, reason string) corev1.Pod {
		pod := unreachableTestPod(name, ip, false)
		pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}
		return *pod
	}
	terminating := func(name, ip string, deadline time.Time) corev1.Pod {
		pod := unreachableTestPod(name, ip, true)
		pod.DeletionTimestamp = &metav1.Time{Time: deadline}
		return *pod
	}
	initFailing := waiting("init-failing", "10.0.0.6", "PodInitializing")
	initFailing.Status.InitContainerStatuses = []corev1.ContainerStatus{{
		Name: "init", RestartCount: 3, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
	}}
	initRunning := waiting("init-running", "10.0.0.7", "PodInitializing")
	initRunning.Status.InitContainerStatuses = []corev1.ContainerStatus{{
		Name: "init", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
	}}
	pods := []corev1.Pod{
		terminating("deleting", "10.0.0.1", now.Add(10*time.Second)),
		terminating("stuck-deleting", "10.0.0.2", now.Add(-answerGrace-time.Second)),
		waiting("creating", "10.0.0.3", "ContainerCreating"),
		waiting("pull-failing", "10.0.0.4", "ImagePullBackOff"),
		waiting("bad-config", "10.0.0.5", "CreateContainerConfigError"),
		initFailing, initRunning,
	}
	incomplete := make([]valkey.IncompleteScrape, 0, len(pods))
	for _, p := range pods {
		incomplete = append(incomplete, valkey.IncompleteScrape{Address: p.Status.PodIP, Failed: valkey.FailedConnection})
	}
	left := expectedToAnswer(pods, nil, incomplete, now)
	kept := make([]string, 0, len(left))
	for _, inc := range left {
		kept = append(kept, inc.Address)
	}
	NewWithT(t).Expect(kept).To(ConsistOf("10.0.0.2", "10.0.0.4", "10.0.0.5", "10.0.0.6"),
		"a pod stuck terminating, a failed image pull, a bad config and a failing init container stay")
}

// The scrape does not dial a node at an IP no running pod has, because its pod
// has finished or is gone, and records it as a failed connection. A node at
// the same IP as a running pod is dialled, and so is every node when the pods
// cannot be listed.
func TestScrapeDoesNotDialANodeNoRunningPodHas(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	finished := unreachableTestPod("c-0-1-0", "10.0.0.2", false)
	finished.Status.Phase = corev1.PodSucceeded
	evicted := unreachableTestPod("c-1-0-old", "10.0.1.1", false)
	evicted.Status.Phase = corev1.PodFailed
	nodes := &valkeyiov1alpha1.ValkeyNodeList{}
	for _, n := range []struct{ name, pod, ip string }{
		{"c-0-0", "c-0-0-0", "10.0.0.1"}, {"c-0-1", "c-0-1-0", "10.0.0.2"},
		// c-1-0 names its evicted pod, whose IP a running pod now has.
		{"c-1-0", "c-1-0-old", "10.0.1.1"},
		// c-2-0's pod was deleted, and its replacement has no IP yet.
		{"c-2-0", "c-2-0-0", "10.0.2.1"},
	} {
		node := unreachableTestNode(n.name, n.ip, true, "")
		node.Status.PodName = n.pod
		nodes.Items = append(nodes.Items, *node)
	}
	var mu sync.Mutex
	var dialled []string
	dial := func(_ context.Context, address string) (vclient.Client, error) {
		mu.Lock()
		defer mu.Unlock()
		dialled = append(dialled, address)
		return nil, errors.New("refused")
	}
	failedConnections := func(state *valkey.ClusterState) []string {
		var addresses []string
		for _, inc := range state.IncompleteScrapes() {
			if inc.Failed == valkey.FailedConnection {
				addresses = append(addresses, inc.Address)
			}
		}
		return addresses
	}

	cl := unreachableTestClient(t)
	addUnreachableTestPods(t, cl, unreachableTestPod("c-0-0-0", "10.0.0.1", true), finished,
		evicted, unreachableTestPod("c-1-0-new", "10.0.1.1", true), unreachableTestPod("c-2-0-0", "", false))
	r := &ValkeyClusterReconciler{Client: cl}
	state := r.scrapeClusterState(ctx, cluster, nodes, dial)
	g.Expect(dialled).To(ConsistOf("10.0.0.1:6379", "10.0.1.1:6379"))
	g.Expect(failedConnections(state)).To(ConsistOf("10.0.0.1", "10.0.0.2", "10.0.1.1", "10.0.2.1"),
		"the addresses no running pod has count as failed connections")

	dialled = nil
	r.Client = interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("list failed")
		},
	})
	r.scrapeClusterState(ctx, cluster, nodes, dial)
	g.Expect(dialled).To(ConsistOf("10.0.0.1:6379", "10.0.0.2:6379", "10.0.1.1:6379", "10.0.2.1:6379"), "a failed pod List must not hide a node")

	// The cache has not seen c-2-0-0 get its IP yet; the API server has.
	dialled = nil
	live := unreachableTestClient(t)
	for _, p := range []*corev1.Pod{finished, evicted} {
		p.ResourceVersion = ""
	}
	addUnreachableTestPods(t, live, unreachableTestPod("c-0-0-0", "10.0.0.1", true), finished,
		evicted, unreachableTestPod("c-1-0-new", "10.0.1.1", true), unreachableTestPod("c-2-0-0", "10.0.2.1", true))
	r = &ValkeyClusterReconciler{Client: cl, APIReader: live}
	r.scrapeClusterState(ctx, cluster, nodes, dial)
	g.Expect(dialled).To(ConsistOf("10.0.0.1:6379", "10.0.1.1:6379", "10.0.2.1:6379"), "a live List confirms an address before it is skipped")
}

// A held primary whose ValkeyNode, found by its recorded node ID, is not Ready
// is being rolled or restarted: it stays quiet, and the reason it gives the
// condition does not count as a reason change, also after an operator restart.
// Neither does one whose pod is Ready but cannot be dialled. Once it has no
// ValkeyNode, it is gone for good while a replica still follows it, and that
// warns.
func TestNodesUnreachableWarnsForAHeldPrimaryOnlyWhenItsValkeyNodeIsReadyOrGone(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	recorder := events.NewFakeRecorder(10)
	// ghi's pod is being recreated and has no IP yet; the peers still list ghi
	// at its old address.
	ghiNode := unreachableTestNode("c-0-0", "", false, "ghi")
	cl := unreachableTestClient(t, ghiNode, unreachableTestNode("c-1-0", "10.0.1.1", true, ""))
	r := &ValkeyClusterReconciler{Client: cl, Recorder: recorder}

	refused := valkey.IncompleteScrape{Address: "10.0.1.1", Failed: "CLUSTER MYID"}
	withHeldGhi := func(ghiPodIP string) *valkey.ClusterState {
		replica := &valkey.NodeState{Address: "10.0.0.2", Id: "def"}
		replica.SetClusterNodesForTesting("def 10.0.0.2:6379@16379 myself,slave ghi 0 0 1 connected\n" +
			"ghi 10.0.0.9:6379@16379 master - 0 0 1 connected 0-8191\n")
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{{Id: "shard-0", Nodes: []*valkey.NodeState{replica}}}}
		if ghiPodIP != "" {
			state.NoteIncompleteForTesting(ghiPodIP, "", valkey.FailedConnection)
		}
		state.NoteIncompleteForTesting(refused.Address, refused.Id, refused.Failed)
		return state
	}
	onlyRefused := &valkey.ClusterState{}
	onlyRefused.NoteIncompleteForTesting(refused.Address, refused.Id, refused.Failed)

	r.applyNodesUnreachable(ctx, cluster, onlyRefused)
	g.Expect(recorder.Events).To(Receive(ContainSubstring(valkeyiov1alpha1.ReasonNodeQueryFailed)))

	r.applyNodesUnreachable(ctx, cluster, withHeldGhi(""))
	cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)
	g.Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary))
	g.Expect(recorder.Events).To(BeEmpty(), "a primary whose ValkeyNode is not Ready warned")

	restarted := &ValkeyClusterReconciler{Client: cl, Recorder: recorder}
	restarted.applyNodesUnreachable(ctx, cluster, withHeldGhi(""))
	g.Expect(recorder.Events).To(BeEmpty(), "a restarted operator took the condition's reason for a change")

	ghiNode.Status.PodIP = "10.0.0.20"
	setNodeReady(ghiNode, true)
	g.Expect(cl.Update(ctx, ghiNode)).To(Succeed())
	addUnreachableTestPods(t, cl, unreachableTestPod("c-0-0-0", "10.0.0.20", true))
	r.applyNodesUnreachable(ctx, cluster, withHeldGhi("10.0.0.20"))
	g.Expect(recorder.Events).To(BeEmpty(), "a primary whose pod cannot be dialled warned")

	g.Expect(cl.Delete(ctx, ghiNode)).To(Succeed())
	r.applyNodesUnreachable(ctx, cluster, withHeldGhi(""))
	g.Expect(recorder.Events).To(Receive(ContainSubstring(valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary)),
		"a held primary with no ValkeyNode did not warn")
}

// The stored message names at most four pods. After a restart, the pods past
// that limit must not read as new on every first pass.
func TestNodesUnreachableWarnsOnceAcrossARestartForMorePodsThanTheMessageNames(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	recorder := events.NewFakeRecorder(10)
	var nodes []*valkeyiov1alpha1.ValkeyNode
	state := &valkey.ClusterState{}
	for i := 1; i <= 6; i++ {
		address := fmt.Sprintf("10.0.1.%d", i)
		nodes = append(nodes, unreachableTestNode(fmt.Sprintf("c-%d-0", i), address, true, ""))
		state.NoteIncompleteForTesting(address, "", "CLUSTER MYID")
	}
	cl := unreachableTestClient(t, nodes...)

	r := &ValkeyClusterReconciler{Client: cl, Recorder: recorder}
	r.applyNodesUnreachable(ctx, cluster, state)
	g.Expect(recorder.Events).To(Receive())
	g.Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable).Message).
		To(HaveSuffix("and 2 more"))

	restarted := &ValkeyClusterReconciler{Client: cl, Recorder: recorder}
	restarted.applyNodesUnreachable(ctx, cluster, state)
	g.Expect(recorder.Events).To(BeEmpty(), "the pods past the message's limit read as new after a restart")
	restarted.applyNodesUnreachable(ctx, cluster, state)
	g.Expect(recorder.Events).To(BeEmpty())
}

// A ValkeyNode List that fails sets the condition without a Warning. The next
// pass whose List works must still send the first Warning, and a later failure
// must not make an earlier one repeat.
func TestNodesUnreachableSendsTheFirstWarningAfterAFailedList(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	recorder := events.NewFakeRecorder(10)
	failLists := 1
	cl := fake.NewClientBuilder().WithScheme(unreachableTestScheme(t)).
		WithObjects(unreachableTestNode("c-0-0", "10.0.0.4", true, "")).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, nodes := list.(*valkeyiov1alpha1.ValkeyNodeList); nodes && failLists > 0 {
					failLists--
					return errors.New("list failed")
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	r := &ValkeyClusterReconciler{Client: cl, Recorder: recorder}
	state := &valkey.ClusterState{}
	state.NoteIncompleteForTesting("10.0.0.4", "", "CLUSTER MYID")

	r.applyNodesUnreachable(ctx, cluster, state)
	g.Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)).NotTo(BeNil())
	g.Expect(recorder.Events).To(BeEmpty())

	r.applyNodesUnreachable(ctx, cluster, state)
	g.Expect(recorder.Events).To(Receive(), "the first Warning was lost after a failed List")

	failLists = 1
	r.applyNodesUnreachable(ctx, cluster, state)
	r.applyNodesUnreachable(ctx, cluster, state)
	g.Expect(recorder.Events).To(BeEmpty(), "a failed List made the Warning repeat")
}

// unreachableTestNode is a ValkeyNode of cluster c in namespace ns.
func unreachableTestNode(name, podIP string, ready bool, recordedID string) *valkeyiov1alpha1.ValkeyNode {
	n := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{LabelCluster: "c"}},
		Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: podIP, ClusterNodeID: recordedID},
	}
	setNodeReady(n, ready)
	return n
}

// unreachableTestPod is a running pod of cluster c in namespace ns. Its
// exporter is never ready, so only the server container's readiness counts.
// unreachableTestPod returns a running pod whose server container started just
// now, so a server that is not ready is one still starting.
func unreachableTestPod(name, podIP string, serverReady bool) *corev1.Pod {
	running := &corev1.ContainerStateRunning{StartedAt: metav1.Now()}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{LabelCluster: "c"}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIP:      podIP,
			Conditions: []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionFalse}},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: serverContainerName, Ready: serverReady, State: corev1.ContainerState{Running: running}},
				{Name: "metrics-exporter", State: corev1.ContainerState{Running: running}},
			},
		},
	}
}

func addUnreachableTestPods(t *testing.T, cl client.Client, pods ...*corev1.Pod) {
	t.Helper()
	for _, p := range pods {
		if err := cl.Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
}

func unreachableTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := valkeyiov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func unreachableTestClient(t *testing.T, nodes ...*valkeyiov1alpha1.ValkeyNode) client.Client {
	t.Helper()
	scheme := unreachableTestScheme(t)
	objects := make([]client.Object, 0, len(nodes))
	for _, n := range nodes {
		objects = append(objects, n)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}
