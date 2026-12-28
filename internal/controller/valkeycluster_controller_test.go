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
	"crypto/sha256"
	stderrors "errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	testutils "github.com/valkey-io/valkey-operator/test/utils"
)

var _ = Describe("ValkeyCluster Controller", func() {
	Context("When a primary's roll is held for a synced replica", func() {
		const resourceName = "held-roll"
		ctx := context.Background()
		key := types.NamespacedName{Name: resourceName, Namespace: "default"}

		It("names the waiting shard in the UpdatingNodes message and writes the status at most once per reconcile", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
				Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(1))},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			DeferCleanup(func() {
				nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
				_ = k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: resourceName})
				for i := range nodeList.Items {
					_ = k8sClient.Delete(ctx, &nodeList.Items[i])
				}
				_ = k8sClient.Delete(ctx, cluster)
			})

			// Every status write on the cluster is counted, whichever verb it uses.
			writes := 0
			counting := countingStatusClient{Client: k8sClient, writes: &writes}
			// envtest has no Valkey to dial. The scrape first sees nothing, and
			// then shard 2 with a primary at 10.0.0.1 whose only replica is not synced.
			scraped := &valkey.ClusterState{}
			reconciler := &ValkeyClusterReconciler{
				Client:        counting,
				APIReader:     k8sClient,
				Scheme:        k8sClient.Scheme(),
				Recorder:      events.NewFakeRecorder(200),
				ValkeyClients: testValkeyClients(k8sClient),
				clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
					return scraped
				},
			}
			reconcileOnce := func() {
				GinkgoHelper()
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
			}
			condition := func(condType string) *metav1.Condition {
				GinkgoHelper()
				updated := &valkeyiov1alpha1.ValkeyCluster{}
				Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
				return testutils.FindCondition(updated.Status.Conditions, condType)
			}
			primaryName := valkeyNodeName(resourceName, 2, 0)

			By("creating the nodes, then marking them ready with shard 2's primary at 10.0.0.1")
			reconcileOnce()
			nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
			Expect(k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: resourceName})).To(Succeed())
			Expect(nodeList.Items).To(HaveLen(6))
			for i := range nodeList.Items {
				node := &nodeList.Items[i]
				setNodeReady(node, true)
				node.Status.ObservedGeneration = node.Generation
				if node.Name == primaryName {
					node.Status.PodIP = "10.0.0.1"
				}
				Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			}
			// The primary needs a roll that changes its pod: an older workload revision.
			primary := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: primaryName, Namespace: "default"}, primary)).To(Succeed())
			primary.Spec.WorkloadRevision = "stale"
			Expect(k8sClient.Update(ctx, primary)).To(Succeed())
			scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{{
				Id:        "shard-2",
				PrimaryId: "p",
				Slots:     []valkey.SlotsRange{{Start: 10923, End: 16383}},
				Nodes: []*valkey.NodeState{
					{Address: "10.0.0.1", Id: "p", Flags: valkey.FlagMaster},
					{Address: "10.0.0.2", Id: "r", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "down"}},
				},
			}}}

			By("reporting a Pending pod first, with one status write and none on the retry")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName + "-pending", Namespace: "default", Labels: map[string]string{LabelCluster: resourceName}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: DefaultImage}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status.Conditions = []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/1 nodes are available",
			}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			writes = 0
			reconcileOnce()
			Expect(writes).To(BeNumerically("<=", 1), "the pod check is the only status write on a held roll")
			degraded := condition(valkeyiov1alpha1.ConditionDegraded)
			Expect(degraded).NotTo(BeNil())
			Expect(degraded.Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
			Expect(condition(valkeyiov1alpha1.ConditionProgressing).Reason).To(Equal(valkeyiov1alpha1.ReasonReconciling))
			writes = 0
			reconcileOnce()
			Expect(writes).To(Equal(0), "an unchanged status is not written again")

			By("naming the waiting shard once the pod is gone")
			Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
			writes = 0
			reconcileOnce()
			Expect(writes).To(BeNumerically("<=", 1))
			want := "Updating ValkeyNodes: the roll of shard 2 primary " + primaryName + " is waiting, the shard has no synced replica to fail over to"
			progressing := condition(valkeyiov1alpha1.ConditionProgressing)
			Expect(progressing).NotTo(BeNil())
			Expect(progressing.Status).To(Equal(metav1.ConditionTrue))
			Expect(progressing.Reason).To(Equal(valkeyiov1alpha1.ReasonUpdatingNodes), "a held roll is still a roll in progress")
			Expect(progressing.Message).To(Equal(want))
			ready := condition(valkeyiov1alpha1.ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Message).To(Equal(want))
			Expect(condition(valkeyiov1alpha1.ConditionDegraded)).To(BeNil(), "the pod problem went away with the pod")
			writes = 0
			reconcileOnce()
			Expect(writes).To(Equal(0), "the same held roll is not written again")
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: primaryName, Namespace: "default"}, primary)).To(Succeed())
			Expect(primary.Spec.WorkloadRevision).To(Equal("stale"), "the primary was not rolled while it waited")
		})
	})

	Context("When a node rejects the operator's password", func() {
		const resourceName = "operator-lockout"
		ctx := context.Background()
		key := types.NamespacedName{Name: resourceName, Namespace: "default"}

		It("reports the lockout as Degraded before the topology checks, and clears it once the node accepts the password", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
				Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: new(int32(1))},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			DeferCleanup(func() {
				nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
				_ = k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: resourceName})
				for i := range nodeList.Items {
					_ = k8sClient.Delete(ctx, &nodeList.Items[i])
				}
				_ = k8sClient.Delete(ctx, cluster)
			})

			// A locked-out node fails the scrape, so the scrape sees nothing.
			reconciler := &ValkeyClusterReconciler{
				Client:        k8sClient,
				APIReader:     k8sClient,
				Scheme:        k8sClient.Scheme(),
				Recorder:      events.NewFakeRecorder(200),
				ValkeyClients: testValkeyClients(k8sClient),
				clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
					return &valkey.ClusterState{}
				},
			}
			reconcileOnce := func() {
				GinkgoHelper()
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
			}
			condition := func(condType string) *metav1.Condition {
				GinkgoHelper()
				updated := &valkeyiov1alpha1.ValkeyCluster{}
				Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
				return testutils.FindCondition(updated.Status.Conditions, condType)
			}
			setACLApplied := func(reason string, status metav1.ConditionStatus) {
				GinkgoHelper()
				node := &valkeyiov1alpha1.ValkeyNode{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: valkeyNodeName(resourceName, 0, 1), Namespace: "default"}, node)).To(Succeed())
				setNodeReady(node, true)
				meta.SetStatusCondition(&node.Status.Conditions, metav1.Condition{
					Type: valkeyiov1alpha1.ValkeyNodeConditionACLApplied, Status: status, Reason: reason, Message: "test",
				})
				Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			}

			By("creating the nodes, then marking the replica as rejecting the operator's password")
			reconcileOnce()
			setACLApplied(valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed, metav1.ConditionFalse)

			By("reporting the lockout, not missing shards")
			reconcileOnce()
			degraded := condition(valkeyiov1alpha1.ConditionDegraded)
			Expect(degraded).NotTo(BeNil())
			Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
			Expect(degraded.Reason).To(Equal(valkeyiov1alpha1.ReasonOperatorAuthenticationFailed))
			Expect(degraded.Message).To(ContainSubstring(valkeyNodeName(resourceName, 0, 1) + " rejects the _operator password"))
			Expect(degraded.Message).To(ContainSubstring(getSystemPasswordSecretName(resourceName)))
			Expect(condition(valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonOperatorAuthenticationFailed))
			Expect(condition(valkeyiov1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))

			By("clearing Degraded once the node accepts the password")
			setACLApplied(valkeyiov1alpha1.ValkeyNodeReasonApplied, metav1.ConditionTrue)
			reconcileOnce()
			Expect(condition(valkeyiov1alpha1.ConditionDegraded)).To(BeNil())
			Expect(condition(valkeyiov1alpha1.ConditionReady).Reason).NotTo(Equal(valkeyiov1alpha1.ReasonOperatorAuthenticationFailed))
		})
	})

	Context("When a node still lists a moved primary at its old address", func() {
		const resourceName = "stale-peer-address"
		ctx := context.Background()
		key := types.NamespacedName{Name: resourceName, Namespace: "default"}

		It("re-introduces the primary to every node that lists the old address before reporting Ready", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
				Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 3},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			DeferCleanup(func() {
				nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
				_ = k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: resourceName})
				for i := range nodeList.Items {
					_ = k8sClient.Delete(ctx, &nodeList.Items[i])
				}
				_ = k8sClient.Delete(ctx, cluster)
			})

			// After a full restart p1 answers at 10.0.0.2 while p0 and p2 still
			// list it at 10.0.9.9, p0 with fail? and p2 without a flag. Valkey
			// ignores a gossiped address for a peer it does not flag, so p0
			// learning the new address does not move p2's entry.
			tables := []string{
				"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5461\n" +
					"p1 10.0.9.9:6379@16379 master,fail? - 0 0 2 connected 5462-10922\n" +
					"p2 10.0.0.3:6379@16379 master - 0 0 3 connected 10923-16383\n",
				"p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 5462-10922\n" +
					"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-5461\n" +
					"p2 10.0.0.3:6379@16379 master - 0 0 3 connected 10923-16383\n",
				"p2 10.0.0.3:6379@16379 myself,master - 0 0 3 connected 10923-16383\n" +
					"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-5461\n" +
					"p1 10.0.9.9:6379@16379 master - 0 0 2 connected 5462-10922\n",
			}
			slots := []valkey.SlotsRange{{Start: 0, End: 5461}, {Start: 5462, End: 10922}, {Start: 10923, End: 16383}}
			clients := []*takeoverClient{{}, {}, {}}
			scrape := func() *valkey.ClusterState { return scrapePrimaries(tables, slots, clients) }
			// envtest has no Valkey to dial. The scrape first sees nothing, so
			// the first reconcile only creates the nodes.
			scraped := &valkey.ClusterState{}
			reconciler := &ValkeyClusterReconciler{
				Client:        k8sClient,
				APIReader:     k8sClient,
				Scheme:        k8sClient.Scheme(),
				Recorder:      events.NewFakeRecorder(200),
				ValkeyClients: testValkeyClients(k8sClient),
				clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
					return scraped
				},
			}
			reconcileOnce := func() reconcile.Result {
				GinkgoHelper()
				result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
				return result
			}
			condition := func(condType string) *metav1.Condition {
				GinkgoHelper()
				updated := &valkeyiov1alpha1.ValkeyCluster{}
				Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
				return testutils.FindCondition(updated.Status.Conditions, condType)
			}
			// sent returns the commands each primary received since the last call.
			sent := func() [][]string {
				commands := make([][]string, len(clients))
				for i, c := range clients {
					commands[i], c.commands = c.commands, nil
				}
				return commands
			}

			By("creating the nodes, then marking them ready at 10.0.0.1, 10.0.0.2 and 10.0.0.3")
			reconcileOnce()
			for i := range tables {
				node := &valkeyiov1alpha1.ValkeyNode{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: valkeyNodeName(resourceName, i, 0), Namespace: "default"}, node)).To(Succeed())
				setNodeReady(node, true)
				node.Status.ObservedGeneration = node.Generation
				node.Status.PodIP = fmt.Sprintf("10.0.0.%d", i+1)
				Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			}

			By("re-introducing p1 to p0, and in the same pass to p2, whose unflagged entry gossip does not move")
			scraped = scrape()
			Expect(reconcileOnce().RequeueAfter).To(Equal(2 * time.Second))
			Expect(sent()).To(Equal([][]string{{"CLUSTER MEET 10.0.0.2 6379"}, nil, {"CLUSTER MEET 10.0.0.2 6379"}}))
			Expect(condition(valkeyiov1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))
			Expect(condition(valkeyiov1alpha1.ConditionProgressing).Message).To(Equal("Re-introducing peers with changed addresses"))

			By("re-introducing p1 to p2 again while its entry still lists the old address")
			tables[0] = strings.Replace(tables[0], "10.0.9.9:6379@16379 master,fail?", "10.0.0.2:6379@16379 master", 1)
			scraped = scrape()
			Expect(reconcileOnce().RequeueAfter).To(Equal(2 * time.Second))
			Expect(sent()).To(Equal([][]string{nil, nil, {"CLUSTER MEET 10.0.0.2 6379"}}))
			Expect(condition(valkeyiov1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))

			By("reporting Ready once every table lists p1 at 10.0.0.2")
			tables[2] = strings.Replace(tables[2], "10.0.9.9", "10.0.0.2", 1)
			scraped = scrape()
			reconcileOnce()
			Expect(sent()).To(Equal([][]string{nil, nil, nil}))
			ready := condition(valkeyiov1alpha1.ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			Expect(ready.Reason).To(Equal(valkeyiov1alpha1.ReasonClusterHealthy))
		})
	})

	Context("When every MEET to a node that lists a moved primary at its old address fails", func() {
		const resourceName = "stale-peer-meet-fails"
		ctx := context.Background()
		key := types.NamespacedName{Name: resourceName, Namespace: "default"}

		It("keeps Ready False and checks again in 2 s", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
				Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 2},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			DeferCleanup(func() {
				nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
				_ = k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: resourceName})
				for i := range nodeList.Items {
					_ = k8sClient.Delete(ctx, &nodeList.Items[i])
				}
				_ = k8sClient.Delete(ctx, cluster)
			})

			// p0 lists p1 at its pre-restart IP and refuses CLUSTER MEET, as a
			// node does while it loads its data.
			tables := []string{
				"p0 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-8191\n" +
					"p1 10.0.9.9:6379@16379 master,fail? - 0 0 2 connected 8192-16383\n",
				"p1 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 8192-16383\n" +
					"p0 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n",
			}
			slots := []valkey.SlotsRange{{Start: 0, End: 8191}, {Start: 8192, End: 16383}}
			clients := []*takeoverClient{{err: stderrors.New("LOADING Valkey is loading the dataset in memory")}, {}}
			scrape := func() *valkey.ClusterState { return scrapePrimaries(tables, slots, clients) }
			scraped := &valkey.ClusterState{}
			recorder := events.NewFakeRecorder(200)
			reconciler := &ValkeyClusterReconciler{
				Client:        k8sClient,
				APIReader:     k8sClient,
				Scheme:        k8sClient.Scheme(),
				Recorder:      recorder,
				ValkeyClients: testValkeyClients(k8sClient),
				clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
					return scraped
				},
			}
			reconcileOnce := func() reconcile.Result {
				GinkgoHelper()
				result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
				return result
			}
			condition := func(condType string) *metav1.Condition {
				GinkgoHelper()
				updated := &valkeyiov1alpha1.ValkeyCluster{}
				Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
				return testutils.FindCondition(updated.Status.Conditions, condType)
			}

			By("creating the nodes, then marking them ready at 10.0.0.1 and 10.0.0.2")
			reconcileOnce()
			for i := range tables {
				node := &valkeyiov1alpha1.ValkeyNode{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: valkeyNodeName(resourceName, i, 0), Namespace: "default"}, node)).To(Succeed())
				setNodeReady(node, true)
				node.Status.ObservedGeneration = node.Generation
				node.Status.PodIP = fmt.Sprintf("10.0.0.%d", i+1)
				Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			}
			collectEvents(recorder)

			By("holding Ready while p0 refuses the MEET")
			scraped = scrape()
			Expect(reconcileOnce().RequeueAfter).To(Equal(2 * time.Second))
			Expect(clients[0].commands).To(Equal([]string{"CLUSTER MEET 10.0.0.2 6379"}))
			Expect(condition(valkeyiov1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))
			Expect(condition(valkeyiov1alpha1.ConditionProgressing).Message).To(Equal("Re-introducing peers with changed addresses"))
			recorded := collectEvents(recorder)
			Expect(filterEvents(recorded, "ClusterMeetFailed")).To(HaveLen(1))
			Expect(filterEvents(recorded, "ClusterReady")).To(BeEmpty())

			By("reporting Ready once p0 lists p1 at 10.0.0.2")
			tables[0] = strings.Replace(tables[0], "10.0.9.9:6379@16379 master,fail?", "10.0.0.2:6379@16379 master", 1)
			scraped = scrape()
			reconcileOnce()
			Expect(condition(valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonClusterHealthy))
			Expect(filterEvents(collectEvents(recorder), "ClusterReady")).To(HaveLen(1))

			By("dropping Ready when a failed MEET to an isolated node ends the pass after the heal")
			// p0 lists p1 at the old IP again and still refuses the MEET, and
			// n2, which knows no peers, refuses CLUSTER MEET too.
			tables[0] = strings.Replace(tables[0], "10.0.0.2:6379@16379 master", "10.0.9.9:6379@16379 master,fail?", 1)
			scraped = scrape()
			isolated := &takeoverClient{err: stderrors.New("connection reset by peer")}
			scraped.PendingNodes = []*valkey.NodeState{{
				Id: "n2", Address: "10.0.0.3", Port: DefaultPort, Client: isolated,
				ClusterInfo: map[string]string{"cluster_known_nodes": "1"},
			}}
			Expect(reconcileOnce().RequeueAfter).To(Equal(2 * time.Second))
			Expect(isolated.commands).To(ContainElement("CLUSTER MEET 10.0.0.1 6379"))
			Expect(condition(valkeyiov1alpha1.ConditionDegraded).Reason).To(Equal(valkeyiov1alpha1.ReasonNodeAddFailed))
			ready := condition(valkeyiov1alpha1.ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(valkeyiov1alpha1.ReasonReconciling))
			Expect(condition(valkeyiov1alpha1.ConditionProgressing).Message).To(Equal("Re-introducing peers with changed addresses"))

			By("keeping a held walk's reason while p0 still refuses the MEET")
			// The API server refuses the read of node 0's pod for the initial
			// sync gate, which holds the walk and sets Ready False with
			// InitialSyncGateFailed before the heal.
			withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			reconciler.Client = interceptor.NewClient(withWatch, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						return errors.NewForbidden(corev1.Resource("pods"), key.Name, stderrors.New("cannot get pods"))
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: valkeyNodeName(resourceName, 0, 0), Namespace: "default"}, node)).To(Succeed())
			node.Status.PodName = "valkey-" + node.Name + "-0"
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			clients[0].commands = nil
			scraped = scrape()
			Expect(reconcileOnce().RequeueAfter).To(Equal(2 * time.Second))
			Expect(clients[0].commands).To(Equal([]string{"CLUSTER MEET 10.0.0.2 6379"}))
			ready = condition(valkeyiov1alpha1.ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(valkeyiov1alpha1.ReasonInitialSyncGateFailed))
			Expect(condition(valkeyiov1alpha1.ConditionProgressing).Reason).To(Equal(valkeyiov1alpha1.ReasonInitialSyncGateFailed))

			By("keeping a held walk's reason when p0 accepts the MEET")
			clients[0].err = nil
			clients[0].commands = nil
			collectEvents(recorder)
			scraped = scrape()
			Expect(reconcileOnce().RequeueAfter).To(Equal(2 * time.Second))
			Expect(clients[0].commands).To(Equal([]string{"CLUSTER MEET 10.0.0.2 6379"}))
			Expect(filterEvents(collectEvents(recorder), "StaleAddressesHealed")).To(HaveLen(1))
			ready = condition(valkeyiov1alpha1.ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(valkeyiov1alpha1.ReasonInitialSyncGateFailed))
			Expect(condition(valkeyiov1alpha1.ConditionProgressing).Reason).To(Equal(valkeyiov1alpha1.ReasonInitialSyncGateFailed))

			By("keeping a skipped roll's reason when p0 accepts the MEET")
			// The gate's pod read works again. p1's shard owns no slots and the
			// scrape names no primary for it, so the walk can't identify one and
			// skips its roll, setting Ready False with UpdatingNodes.
			reconciler.Client = k8sClient
			clients[0].commands = nil
			scraped = scrape()
			scraped.Shards[1].Slots = nil
			scraped.Shards[1].PrimaryId = ""
			Expect(reconcileOnce().RequeueAfter).To(Equal(2 * time.Second))
			Expect(clients[0].commands).To(Equal([]string{"CLUSTER MEET 10.0.0.2 6379"}))
			ready = condition(valkeyiov1alpha1.ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(valkeyiov1alpha1.ReasonUpdatingNodes))
			Expect(condition(valkeyiov1alpha1.ConditionProgressing).Reason).To(Equal(valkeyiov1alpha1.ReasonUpdatingNodes))
		})
	})

	Context("When reconciling a resource", func() {
		const resourceName = "test-resource"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default", // TODO(user):Modify as needed
		}
		valkeycluster := &valkeyiov1alpha1.ValkeyCluster{}

		BeforeEach(func() {
			By("creating the custom resource for the Kind ValkeyCluster")
			err := k8sClient.Get(ctx, typeNamespacedName, valkeycluster)
			if err != nil && errors.IsNotFound(err) {
				resource := &valkeyiov1alpha1.ValkeyCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: "default",
					},
					Spec: valkeyiov1alpha1.ValkeyClusterSpec{
						Shards:           3,
						ReplicasPerShard: new(int32(1)),
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			// TODO(user): Cleanup logic after each test, like removing the resource instance.
			resource := &valkeyiov1alpha1.ValkeyCluster{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance ValkeyCluster")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
		It("should successfully reconcile the resource", func() {
			By("Reconciling the created resource")
			fakeRecorder := events.NewFakeRecorder(100)
			controllerReconciler := &ValkeyClusterReconciler{
				Client:        k8sClient,
				APIReader:     k8sClient,
				Scheme:        k8sClient.Scheme(),
				Recorder:      fakeRecorder,
				ValkeyClients: testValkeyClients(k8sClient),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// Check status conditions
			updatedValkeyCluster := &valkeyiov1alpha1.ValkeyCluster{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updatedValkeyCluster)).To(Succeed())
			Expect(updatedValkeyCluster.Status.Conditions).ToNot(BeEmpty())

			// Verify that the Ready condition is set to False initially
			readyCondition := testutils.FindCondition(updatedValkeyCluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
			Expect(readyCondition).NotTo(BeNil())
			Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))

			// Verify that the Progressing condition is set to True
			progressingCondition := testutils.FindCondition(updatedValkeyCluster.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
			Expect(progressingCondition).NotTo(BeNil())
			Expect(progressingCondition.Status).To(Equal(metav1.ConditionTrue))

			// Verify that events were recorded
			By("Verifying that events were recorded")
			events := collectEvents(fakeRecorder)
			Expect(events).ToNot(BeEmpty())
			Expect(events).To(ContainElement(ContainSubstring("ServiceCreated")))
			Expect(events).To(ContainElement(ContainSubstring("ConfigMapCreated")))
			Expect(events).To(ContainElement(ContainSubstring("ValkeyNodeCreated")))

		})
	})

	Context("When the ValkeyCluster specifies a missing ServiceAccountName", func() {
		const resourceName = "missing-sa-cluster"
		ctx := context.Background()
		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		It("should emit a ConfigurationWarning condition", func() {
			By("creating a ValkeyCluster with a missing ServiceAccountName")
			resource := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName,
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:             3,
					ReplicasPerShard:   new(int32(1)),
					ServiceAccountName: new("missing-sa"),
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			defer func() {
				Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
			}()

			fakeRecorder := events.NewFakeRecorder(100)
			controllerReconciler := &ValkeyClusterReconciler{
				Client:        k8sClient,
				APIReader:     k8sClient,
				Scheme:        k8sClient.Scheme(),
				Recorder:      fakeRecorder,
				ValkeyClients: testValkeyClients(k8sClient),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// Check status conditions for ConfigurationWarning
			updatedValkeyCluster := &valkeyiov1alpha1.ValkeyCluster{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updatedValkeyCluster)).To(Succeed())

			warningCond := testutils.FindCondition(updatedValkeyCluster.Status.Conditions, valkeyiov1alpha1.ConditionConfigurationWarning)
			Expect(warningCond).NotTo(BeNil(), "ConfigurationWarning condition should be set")
			Expect(warningCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(warningCond.Reason).To(Equal(valkeyiov1alpha1.ReasonServiceAccountNotFound))
			Expect(warningCond.Message).To(ContainSubstring("ServiceAccount \"missing-sa\" does not exist"))
		})
	})

	Context("When the ServiceAccount lookup fails", func() {
		It("reports an advisory ServiceAccountLookupFailed warning", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "sa-lookup-failed", Namespace: "default"},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards: 1, ReplicasPerShard: new(int32(0)), ServiceAccountName: new("valkey-sa"),
				},
			}
			r := &ValkeyClusterReconciler{APIReader: errorReader{err: stderrors.New("connection refused")}}

			warnings := r.serviceAccountConfigWarnings(ctx, cluster)

			Expect(warnings).To(HaveLen(1))
			Expect(warnings[0].reason).To(Equal(valkeyiov1alpha1.ReasonServiceAccountLookupFailed))
			Expect(warnings[0].message).To(ContainSubstring(`could not verify ServiceAccount "valkey-sa" exists`))
		})
	})

	Context("When the ValkeyCluster is being deleted", func() {
		const resourceName = "deleting-resource"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		It("should not create child resources while deletion is in progress", func() {
			By("creating a ValkeyCluster held under deletion by a finalizer")
			resource := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:       resourceName,
					Namespace:  "default",
					Finalizers: []string{"test.valkey.io/block-deletion"},
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           3,
					ReplicasPerShard: new(int32(1)),
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			DeferCleanup(func() {
				latest := &valkeyiov1alpha1.ValkeyCluster{}
				Expect(k8sClient.Get(ctx, typeNamespacedName, latest)).To(Succeed())
				latest.Finalizers = nil
				Expect(k8sClient.Update(ctx, latest)).To(Succeed())
			})
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())

			By("reconciling the deleting resource")
			controllerReconciler := &ValkeyClusterReconciler{
				Client:        k8sClient,
				APIReader:     k8sClient,
				Scheme:        k8sClient.Scheme(),
				Recorder:      events.NewFakeRecorder(100),
				ValkeyClients: testValkeyClients(k8sClient),
			}
			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.IsZero()).To(BeTrue())

			By("verifying no child resources were created")
			svc := &corev1.Service{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: headlessServiceName(resourceName), Namespace: "default"}, svc)
			Expect(errors.IsNotFound(err)).To(BeTrue(), "headless Service should not be created for a deleting cluster")

			node := &valkeyiov1alpha1.ValkeyNode{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: valkeyNodeName(resourceName, 0, 0), Namespace: "default"}, node)
			Expect(errors.IsNotFound(err)).To(BeTrue(), "ValkeyNode should not be created for a deleting cluster")
		})
	})
})

// errorReader implements client.Reader and returns the configured error from
// each API read, allowing tests to exercise transient lookup failures.
type errorReader struct {
	err error
}

func (r errorReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

func (r errorReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return r.err
}

var _ client.Reader = errorReader{}

var _ = Describe("ValkeyCluster config hash propagation", func() {
	ctx := context.Background()

	It("should set spec.configRevision on ValkeyNodes and keep it when only a live key changes", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "config-hash-test",
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: new(int32(0)),
				Config:           map[string]string{"maxmemory": "100mb"},
			},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		defer func() {
			nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
			_ = k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: cluster.Name})
			for i := range nodeList.Items {
				_ = k8sClient.Delete(ctx, &nodeList.Items[i])
			}
			_ = k8sClient.Delete(ctx, cluster)
			cm := &corev1.ConfigMap{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: GetSharedConfigMapName(cluster.Name), Namespace: cluster.Namespace}, cm); err == nil {
				_ = k8sClient.Delete(ctx, cm)
			}
			secret := &corev1.Secret{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: getInternalSecretName(cluster.Name), Namespace: cluster.Namespace}, secret); err == nil {
				_ = k8sClient.Delete(ctx, secret)
			}
		}()

		r := &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      events.NewFakeRecorder(100),
			ValkeyClients: testValkeyClients(k8sClient),
		}

		By("reconciling to create the ConfigMap and ValkeyNodes")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())

		By("checking the cluster ConfigMap holds the scripts and no valkey.conf")
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: GetSharedConfigMapName(cluster.Name), Namespace: cluster.Namespace}, cm)).To(Succeed())
		Expect(cm.Data).To(HaveKey(initScriptKey))
		Expect(cm.Data).NotTo(HaveKey(configFileKey))

		By("capturing each ValkeyNode's config revision and authorized WorkloadRevision")
		// The pinned config excludes live-settable keys so that changes to
		// those keys do not trigger a pod roll.
		nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
		Expect(k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: cluster.Name})).To(Succeed())
		Expect(nodeList.Items).NotTo(BeEmpty())
		initialHashes := map[string]string{}
		initialRevisions := map[string]string{}
		for i := range nodeList.Items {
			n := &nodeList.Items[i]
			Expect(n.Spec.ConfigRevision).To(Equal(pinnedConfigRevision(renderPinnedConfig(n))),
				"ValkeyNode %s must be created with the desired config revision", n.Name)
			Expect(n.Spec.WorkloadRevision).NotTo(BeEmpty(),
				"ValkeyNode %s must be created with an authorized WorkloadRevision", n.Name)
			initialHashes[n.Name] = n.Spec.ConfigRevision
			initialRevisions[n.Name] = n.Spec.WorkloadRevision
		}

		By("updating the cluster config with a live-settable key (maxmemory)")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.Config["maxmemory"] = "200mb"
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

		By("reconciling after the config change")
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())

		By("verifying config revision and WorkloadRevision are unchanged (maxmemory is live-settable, no pod roll)")
		updatedNodeList := &valkeyiov1alpha1.ValkeyNodeList{}
		Expect(k8sClient.List(ctx, updatedNodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: cluster.Name})).To(Succeed())
		Expect(updatedNodeList.Items).NotTo(BeEmpty())
		for i := range updatedNodeList.Items {
			n := &updatedNodeList.Items[i]
			Expect(n.Spec.ConfigRevision).To(Equal(initialHashes[n.Name]),
				"ValkeyNode %s config revision must not change for live-settable key changes", n.Name)
			Expect(n.Spec.WorkloadRevision).To(Equal(initialRevisions[n.Name]),
				"ValkeyNode %s WorkloadRevision must not change for live-settable key changes (a change would roll the pod)", n.Name)
		}
	})
})

// staleConfigMapClient wraps a client.Client and always reports ConfigMaps as
// NotFound on Get, simulating the read-after-write staleness of the cached
// controller-runtime client used in production (mgr.GetClient()): immediately
// after a ConfigMap is created, the informer cache has not yet observed it, so
// a Get returns NotFound. Writes and all non-ConfigMap reads pass through.
type staleConfigMapClient struct {
	client.Client
}

func (c staleConfigMapClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.ConfigMap); ok {
		return errors.NewNotFound(corev1.Resource("configmaps"), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

var _ = Describe("ValkeyCluster config hash on first reconcile", func() {
	ctx := context.Background()

	It("creates ValkeyNodes with the config hash even when the ConfigMap is not yet visible to the client cache", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "config-hash-stale-test",
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: new(int32(0)),
				Config:           map[string]string{"maxmemory": "100mb"},
			},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		defer func() {
			nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
			_ = k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: cluster.Name})
			for i := range nodeList.Items {
				_ = k8sClient.Delete(ctx, &nodeList.Items[i])
			}
			_ = k8sClient.Delete(ctx, cluster)
			cm := &corev1.ConfigMap{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: GetSharedConfigMapName(cluster.Name), Namespace: cluster.Namespace}, cm); err == nil {
				_ = k8sClient.Delete(ctx, cm)
			}
			secret := &corev1.Secret{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: getInternalSecretName(cluster.Name), Namespace: cluster.Namespace}, secret); err == nil {
				_ = k8sClient.Delete(ctx, secret)
			}
		}()

		r := &ValkeyClusterReconciler{
			Client:        staleConfigMapClient{Client: k8sClient},
			APIReader:     staleConfigMapClient{Client: k8sClient},
			Scheme:        k8sClient.Scheme(),
			Recorder:      events.NewFakeRecorder(100),
			ValkeyClients: testValkeyClients(staleConfigMapClient{Client: k8sClient}),
		}

		By("reconciling with a client that cannot yet see the freshly created ConfigMap")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())

		By("reading the scripts ConfigMap the operator created")
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: GetSharedConfigMapName(cluster.Name), Namespace: cluster.Namespace}, cm)).To(Succeed())
		Expect(cm.Data).To(HaveKey(initScriptKey))

		By("verifying every ValkeyNode was created with an authorized WorkloadRevision and a mounted config revision")
		nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
		Expect(k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: cluster.Name})).To(Succeed())
		Expect(nodeList.Items).NotTo(BeEmpty())
		for i := range nodeList.Items {
			n := &nodeList.Items[i]
			Expect(n.Spec.WorkloadRevision).NotTo(BeEmpty())
			tmpl, err := buildNodePodTemplate(n)
			Expect(err).NotTo(HaveOccurred())
			Expect(n.Spec.ConfigRevision).NotTo(BeEmpty())
			Expect(mountedConfigRevision(&tmpl.Spec)).To(Equal(n.Spec.ConfigRevision),
				"ValkeyNode %s pod template must mount its config revision even when the ConfigMap is not yet visible in the cache", n.Name)
		}
	})
})

var _ = Describe("pod scheduling issue handling", func() {
	ctx := context.Background()

	It("sets the cluster degraded when a Valkey pod is unschedulable", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-unschedulable-status-test",
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: new(int32(1)),
			},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, cluster)
		})

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-unschedulable-status-test-0",
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster: cluster.Name,
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "server",
					Image: DefaultImage,
				}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, pod)
		})

		pod.Status.Conditions = []corev1.PodCondition{{
			Type:    corev1.PodScheduled,
			Status:  corev1.ConditionFalse,
			Reason:  corev1.PodReasonUnschedulable,
			Message: "0/1 nodes are available: pod topology spread constraints not satisfied",
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		fakeRecorder := events.NewFakeRecorder(100)
		reconciler := &ValkeyClusterReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  fakeRecorder,
		}

		result, handled, err := reconciler.handlePodSchedulingIssues(ctx, cluster, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(result.RequeueAfter).To(Equal(10 * time.Second))

		updated := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), updated)).To(Succeed())
		Expect(ptr.Deref(updated.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateDegraded))
		Expect(ptr.Deref(updated.Status.Reason, "")).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
		Expect(ptr.Deref(updated.Status.Message, "")).To(ContainSubstring("pod topology spread constraints not satisfied"))

		degraded := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		Expect(degraded).NotTo(BeNil())
		Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
		Expect(degraded.Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))

		events := collectEvents(fakeRecorder)
		Expect(events).To(ContainElement(ContainSubstring("Warning")))
		Expect(events).To(ContainElement(ContainSubstring(valkeyiov1alpha1.ReasonPodUnschedulable)))
		Expect(events).To(ContainElement(ContainSubstring("pod topology spread constraints not satisfied")))
	})

	It("clears stale unschedulable Ready and Degraded conditions when scheduling resolves", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-scheduling-resolved-test",
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: new(int32(1)),
			},
		}
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonPodUnschedulable, "Pod is unschedulable", metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonPodUnschedulable, "Pod is unschedulable", metav1.ConditionTrue)

		reconciler := &ValkeyClusterReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(100),
		}

		result, handled, err := reconciler.handlePodSchedulingIssues(ctx, cluster, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(handled).To(BeFalse())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(testutils.FindCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)).To(BeNil())
		Expect(testutils.FindCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)).To(BeNil())
	})

	It("ignores pods that are already scheduled", func() {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "scheduled-pod"},
			Status: corev1.PodStatus{
				Conditions: []corev1.PodCondition{{
					Type:   corev1.PodScheduled,
					Status: corev1.ConditionTrue,
				}},
			},
		}

		Expect(podSchedulingIssueForPod(pod)).To(BeNil())
	})
})

var _ = Describe("reconcileUsersAcl", func() {
	Context("When reconciling ACL secrets", func() {
		It("should return an error when a user references a missing password secret", func() {
			ctx := context.Background()
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "acl-missing-secret-test",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           1,
					ReplicasPerShard: new(int32(0)),
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()
			cluster.Spec.Users = []valkeyiov1alpha1.UserAclSpec{ //nolint:staticcheck // legacy spec.users
				{
					Name:    "testuser",
					Enabled: true,
					PasswordSecret: valkeyiov1alpha1.PasswordSecretSpec{
						Name: new("nonexistent-secret"),
						Keys: []string{"password"},
					},
				},
			}

			reconciler := &ValkeyClusterReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
			}

			err := reconciler.reconcileUsersAcl(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("testuser"))
		})

		It("should create the internal ACL secret with the ACL secret type", func() {
			ctx := context.Background()
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "acl-type-test",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           1,
					ReplicasPerShard: new(int32(0)),
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()
			cluster.Spec.Users = []valkeyiov1alpha1.UserAclSpec{ //nolint:staticcheck // legacy spec.users
				{
					Name:       "testuser",
					Enabled:    true,
					NoPassword: true,
					ACLPermissions: valkeyiov1alpha1.ACLPermissions{
						RawAcl: new("+@all"),
					},
				},
			}

			reconciler := &ValkeyClusterReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
			}

			err := reconciler.reconcileUsersAcl(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())

			internalSecret := &corev1.Secret{}
			secretName := types.NamespacedName{
				Name:      getInternalSecretName(cluster.Name),
				Namespace: cluster.Namespace,
			}
			Expect(k8sClient.Get(ctx, secretName, internalSecret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, internalSecret) }()

			Expect(internalSecret.Type).To(Equal(AclSecretType))
		})

		// declaredUserLines reconciles the cluster's users and returns the
		// aclfile lines for the declared (non-system) users.
		declaredUserLines := func(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) []string {
			// A new spec.users is rejected. The function reads the object it is
			// given, so store the cluster without that field and put it back.
			legacy := cluster.Spec.Users //nolint:staticcheck // legacy spec.users
			cluster.Spec.Users = nil     //nolint:staticcheck // legacy spec.users
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			cluster.Spec.Users = legacy //nolint:staticcheck // legacy spec.users
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, cluster) })

			reconciler := &ValkeyClusterReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
			}
			Expect(reconciler.reconcileUsersAcl(ctx, cluster)).To(Succeed())

			internalSecret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      getInternalSecretName(cluster.Name),
				Namespace: cluster.Namespace,
			}, internalSecret)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, internalSecret) })

			var lines []string
			for line := range strings.SplitSeq(string(internalSecret.Data[aclFilename]), "\n") {
				if strings.HasPrefix(line, "user ") && !strings.HasPrefix(line, "user _") {
					lines = append(lines, line)
				}
			}
			return lines
		}

		It("renders users from spec.acl.users", func() {
			ctx := context.Background()
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "acl-new-field-test", Namespace: "default"},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards: 1,
					ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
						Name:           "bob",
						Password:       &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeAny)},
						ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: new("+@all")},
					}}},
				},
			}

			Expect(declaredUserLines(ctx, cluster)).To(Equal([]string{
				"user bob on nopass +@all",
				"user default off ~* &* +@all",
			}))
		})

		It("disables default when no user is declared", func() {
			ctx := context.Background()
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "acl-default-undeclared", Namespace: "default"},
				Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
			}

			Expect(declaredUserLines(ctx, cluster)).To(Equal([]string{"user default off ~* &* +@all"}))
		})

		It("uses a declared default exactly as written, in either field", func() {
			ctx := context.Background()
			current := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "acl-default-declared", Namespace: "default"},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards: 1,
					ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
						Name:           "default",
						Password:       &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeAny)},
						ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: new("~* &* +@all")},
					}}},
				},
			}
			legacy := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "acl-default-declared-legacy", Namespace: "default"},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards: 1,
					Users: []valkeyiov1alpha1.UserAclSpec{ //nolint:staticcheck // legacy spec.users
						{Name: "default", Enabled: true, NoPassword: true, ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: new("~* &* +@all")}},
					},
				},
			}

			Expect(declaredUserLines(ctx, current)).To(Equal([]string{"user default on nopass ~* &* +@all"}))
			Expect(declaredUserLines(ctx, legacy)).To(Equal([]string{"user default on nopass ~* &* +@all"}))
		})

		It("adds no second default when the declared one is disabled", func() {
			ctx := context.Background()
			stateDisabled := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "acl-default-state-disabled", Namespace: "default"},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards: 1,
					ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
						Name:           "default",
						State:          new(valkeyiov1alpha1.ACLUserStateDisabled),
						Password:       &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeAny)},
						ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: new("~* &* +@all")},
					}}},
				},
			}
			passwordDisabled := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "acl-default-password-disabled", Namespace: "default"},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards: 1,
					ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
						Name:           "default",
						Password:       &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeDisabled)},
						ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: new("+@read")},
					}}},
				},
			}

			Expect(declaredUserLines(ctx, stateDisabled)).To(Equal([]string{"user default off nopass ~* &* +@all"}))
			Expect(declaredUserLines(ctx, passwordDisabled)).To(Equal([]string{"user default on +@read"}))
		})

		It("renders the same aclfile for spec.users and the equivalent spec.acl.users", func() {
			ctx := context.Background()
			perms := valkeyiov1alpha1.ACLPermissions{RawAcl: new("+@read")}
			legacy := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "acl-parity-legacy", Namespace: "default"},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards: 1,
					Users: []valkeyiov1alpha1.UserAclSpec{ //nolint:staticcheck // legacy spec.users
						{Name: "carol", Enabled: true, ResetPass: true, ACLPermissions: perms},
						{Name: "bob", Enabled: true, NoPassword: true, ACLPermissions: perms},
					},
				},
			}
			current := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "acl-parity-current", Namespace: "default"},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards: 1,
					ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{
						{Name: "carol", Password: &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeDisabled)}, ACLPermissions: perms},
						{Name: "bob", Password: &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeAny)}, ACLPermissions: perms},
					}},
				},
			}

			legacyLines := declaredUserLines(ctx, legacy)
			Expect(legacyLines).To(Equal([]string{
				"user bob on nopass +@read",
				"user carol on +@read",
				"user default off ~* &* +@all",
			}))
			Expect(declaredUserLines(ctx, current)).To(Equal(legacyLines))
			Expect(current.Spec.ACL.Users[0].Name).To(Equal("carol"), "reconcile must not reorder spec.acl.users")
		})

		It("should be able to create the internal ACL secret when unknown system user is present", func() {
			unknownUser := "_unknown"
			ctx := context.Background()
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "acl-unknown-system-user-test",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           1,
					ReplicasPerShard: new(int32(0)),
					Exporter: &valkeyiov1alpha1.ExporterSpec{
						Enabled: new(false),
					},
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      getSystemPasswordSecretName(cluster.Name),
					Namespace: "default",
				},
				Type: AclSecretType,
				StringData: map[string]string{
					unknownUser: "",
				},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, secret) }()

			reconciler := &ValkeyClusterReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
			}
			err := reconciler.reconcileUsersAcl(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())

			systemSecret := &corev1.Secret{}
			systemSecretName := types.NamespacedName{
				Name:      getSystemPasswordSecretName(cluster.Name),
				Namespace: cluster.Namespace,
			}
			Expect(k8sClient.Get(ctx, systemSecretName, systemSecret)).To(Succeed())
			Expect(systemSecret.Data).To(HaveKey(operatorUser))
			Expect(systemSecret.Data).To(HaveKey(replicationUser))
			Expect(systemSecret.Data).To(HaveKey(unknownUser))

			aclSecret := &corev1.Secret{}
			secretName := types.NamespacedName{
				Name:      getInternalSecretName(cluster.Name),
				Namespace: cluster.Namespace,
			}
			Expect(k8sClient.Get(ctx, secretName, aclSecret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, aclSecret) }()
			acl := string(aclSecret.Data[aclFilename])
			nilPassword := fmt.Sprintf("%x", sha256.Sum256(nil))

			Expect(acl).To(ContainSubstring("user _operator on"))
			Expect(acl).To(ContainSubstring("user _replication on"))
			Expect(acl).NotTo(ContainSubstring("user " + unknownUser))

			// assert that the generated password for users are not nil/empty string
			Expect(acl).NotTo(ContainSubstring(nilPassword))

			// The revision user is appended last, disabled, and its only
			// password is the hash of every managed entry above it.
			revisionPrefix := "user " + aclRevisionUser + " off"
			Expect(acl).To(ContainSubstring(revisionPrefix))
			idx := strings.Index(acl, revisionPrefix)
			Expect(idx).To(BeNumerically(">", 0), "the revision user must come after the managed users")
			managed := acl[:idx]
			Expect(acl).To(ContainSubstring(fmt.Sprintf("#%x", sha256.Sum256([]byte(managed)))),
				"its password must be the hash of the managed ACL above it")
		})

		It("should update the system user secret when spec.exporter is enabled after cluster creation", func() {
			ctx := context.Background()
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "acl-system-user-reconciliation-test",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           1,
					ReplicasPerShard: new(int32(0)),
					Exporter: &valkeyiov1alpha1.ExporterSpec{
						Enabled: new(false),
					},
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()

			reconciler := &ValkeyClusterReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
			}

			err := reconciler.reconcileUsersAcl(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())

			systemUsersSecret := &corev1.Secret{}
			secretName := types.NamespacedName{
				Name:      getSystemPasswordSecretName(cluster.Name),
				Namespace: cluster.Namespace,
			}
			Expect(k8sClient.Get(ctx, secretName, systemUsersSecret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, systemUsersSecret) }()
			Expect(systemUsersSecret.Data).NotTo(HaveKey(exporterUser))

			cluster.Spec.Exporter.Enabled = new(true)
			Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
			err = reconciler.reconcileUsersAcl(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, secretName, systemUsersSecret)).To(Succeed())
			Expect(systemUsersSecret.Data).To(HaveKey(exporterUser))
		})
	})
})

var _ = Describe("updateStatus", func() {
	var (
		cluster *valkeyiov1alpha1.ValkeyCluster
		r       *ValkeyClusterReconciler
		ctx     context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		cluster = &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards: 1,
			},
		}
		// In a real scenario, the reconciler would be created with a real client,
		// but for this focused unit test, we can use a fake client if needed,
		// or pass nil if the tested function doesn't use the client.
		// For updateStatus, we need a client to Get the current object.
		// The envtest client is used here.
		r = &ValkeyClusterReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(100),
		}

		// Create the cluster object in the fake client
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, cluster)).To(Succeed())
	})

	It("should set state to Ready when Ready condition is True", func() {
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:   valkeyiov1alpha1.ConditionReady,
			Status: metav1.ConditionTrue,
			Reason: valkeyiov1alpha1.ReasonClusterHealthy,
		})

		err := r.updateStatus(ctx, cluster, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(ptr.Deref(cluster.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady))
		Expect(ptr.Deref(cluster.Status.Reason, "")).To(Equal(valkeyiov1alpha1.ReasonClusterHealthy))
	})

	It("should set state to Degraded when Degraded condition is True", func() {
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:   valkeyiov1alpha1.ConditionDegraded,
			Status: metav1.ConditionTrue,
			Reason: valkeyiov1alpha1.ReasonNodeAddFailed,
		})
		// A degraded cluster can still be progressing
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:   valkeyiov1alpha1.ConditionProgressing,
			Status: metav1.ConditionTrue,
			Reason: valkeyiov1alpha1.ReasonAddingNodes,
		})

		err := r.updateStatus(ctx, cluster, nil)
		Expect(err).NotTo(HaveOccurred())
		// Degraded takes precedence over Progressing
		Expect(ptr.Deref(cluster.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateDegraded))
		Expect(ptr.Deref(cluster.Status.Reason, "")).To(Equal(valkeyiov1alpha1.ReasonNodeAddFailed))
	})

	It("should set state to Reconciling when Progressing is True and shards > 0", func() {
		// First set the cluster to Initializing
		cluster.Status.State = new(valkeyiov1alpha1.ClusterStateInitializing)
		cluster.Status.Shards = new(int32(1)) // Simulate that the cluster is not new
		Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())

		// Now set the Progressing condition
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:   valkeyiov1alpha1.ConditionProgressing,
			Status: metav1.ConditionTrue,
			Reason: valkeyiov1alpha1.ReasonReconciling,
		})

		err := r.updateStatus(ctx, cluster, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(ptr.Deref(cluster.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReconciling))
		Expect(ptr.Deref(cluster.Status.Reason, "")).To(Equal(valkeyiov1alpha1.ReasonReconciling))
	})

	It("should set state to Initializing when Progressing is True and shards = 0", func() {
		cluster.Status.Shards = new(int32(0)) // This is a new cluster
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:   valkeyiov1alpha1.ConditionProgressing,
			Status: metav1.ConditionTrue,
			Reason: valkeyiov1alpha1.ReasonInitializing,
		})

		err := r.updateStatus(ctx, cluster, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(ptr.Deref(cluster.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReconciling))
		Expect(ptr.Deref(cluster.Status.Reason, "")).To(Equal(valkeyiov1alpha1.ReasonInitializing))
	})

})

var _ = Describe("UpdatingNodes topology status", func() {
	ctx := context.Background()

	createCluster := func(name string) (*valkeyiov1alpha1.ValkeyCluster, *ValkeyClusterReconciler) {
		GinkgoHelper()
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           3,
				ReplicasPerShard: new(int32(0)),
			},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		r := &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      events.NewFakeRecorder(100),
			ValkeyClients: testValkeyClients(k8sClient),
		}
		return cluster, r
	}

	cleanupCluster := func(cluster *valkeyiov1alpha1.ValkeyCluster) {
		GinkgoHelper()
		nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
		_ = k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: cluster.Name})
		for i := range nodeList.Items {
			_ = k8sClient.Delete(ctx, &nodeList.Items[i])
		}
		podList := &corev1.PodList{}
		_ = k8sClient.List(ctx, podList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: cluster.Name})
		for i := range podList.Items {
			_ = k8sClient.Delete(ctx, &podList.Items[i])
		}
		_ = k8sClient.Delete(ctx, cluster)
		_ = k8sClient.Delete(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: headlessServiceName(cluster.Name), Namespace: "default"}})
		_ = k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: GetSharedConfigMapName(cluster.Name), Namespace: "default"}})
		_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: getInternalSecretName(cluster.Name), Namespace: "default"}})
	}

	createClusterPod := func(clusterName string, shard, node int, ready bool) {
		GinkgoHelper()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-%d-%d", clusterName, shard, node),
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    clusterName,
					LabelShardIndex: strconv.Itoa(shard),
					LabelNodeIndex:  strconv.Itoa(node),
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "server",
					Image: DefaultImage,
				}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		if !ready {
			return
		}
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodReady,
			Status: corev1.ConditionTrue,
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	markAllNodesReady := func(clusterName string) {
		GinkgoHelper()
		nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
		Expect(k8sClient.List(ctx, nodeList, client.InNamespace("default"), client.MatchingLabels{LabelCluster: clusterName})).To(Succeed())
		Expect(nodeList.Items).NotTo(BeEmpty())
		for i := range nodeList.Items {
			node := &nodeList.Items[i]
			setNodeReady(node, true)
			node.Status.ObservedGeneration = node.Generation
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		}
	}

	seedStaleHealthyStatus := func(cluster *valkeyiov1alpha1.ValkeyCluster) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Status.ReadyShards = new(int32(3))
		cluster.Status.Shards = new(int32(3))
		setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonTopologyComplete, "All nodes joined cluster", metav1.ConditionTrue)
		setCondition(cluster, valkeyiov1alpha1.ConditionSlotsAssigned, valkeyiov1alpha1.ReasonAllSlotsAssigned, "All slots assigned", metav1.ConditionTrue)
		Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())
	}

	bumpImage := func(cluster *valkeyiov1alpha1.ValkeyCluster) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.Image = new("valkey/valkey:9.1.0")
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
	}

	It("counts readyShards from the scrape and leaves topology conditions", func() {
		cluster, r := createCluster("roll-status-missing-primary")
		DeferCleanup(func() { cleanupCluster(cluster) })

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())
		markAllNodesReady(cluster.Name)
		seedStaleHealthyStatus(cluster)
		seededGen := cluster.Generation
		createClusterPod(cluster.Name, 1, 0, true)
		createClusterPod(cluster.Name, 2, 0, true)
		bumpImage(cluster)

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), updated)).To(Succeed())
		Expect(updated.Generation).To(BeNumerically(">", seededGen))
		// The pods would count as 2. The scrape has no shards, so the count is 0.
		Expect(ptr.Deref(updated.Status.ReadyShards, 0)).To(Equal(int32(0)))

		formed := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionClusterFormed)
		Expect(formed).NotTo(BeNil())
		Expect(formed.Status).To(Equal(metav1.ConditionTrue))
		Expect(formed.Reason).To(Equal(valkeyiov1alpha1.ReasonTopologyComplete))
		Expect(formed.ObservedGeneration).To(Equal(seededGen))

		slots := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionSlotsAssigned)
		Expect(slots).NotTo(BeNil())
		Expect(slots.Status).To(Equal(metav1.ConditionTrue))
		Expect(slots.Reason).To(Equal(valkeyiov1alpha1.ReasonAllSlotsAssigned))
		Expect(slots.ObservedGeneration).To(Equal(seededGen))

		ready := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(valkeyiov1alpha1.ReasonUpdatingNodes))

		progressing := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		Expect(progressing).NotTo(BeNil())
		Expect(progressing.Status).To(Equal(metav1.ConditionTrue))
		Expect(progressing.Reason).To(Equal(valkeyiov1alpha1.ReasonUpdatingNodes))
	})

	It("keeps ClusterFormed True when a replica Pod is Ready after failover", func() {
		cluster, r := createCluster("roll-status-replica-ready")
		DeferCleanup(func() { cleanupCluster(cluster) })

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())
		markAllNodesReady(cluster.Name)
		seedStaleHealthyStatus(cluster)
		seededGen := cluster.Generation
		createClusterPod(cluster.Name, 0, 1, true)
		createClusterPod(cluster.Name, 1, 0, true)
		createClusterPod(cluster.Name, 2, 0, true)
		bumpImage(cluster)

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), updated)).To(Succeed())
		Expect(ptr.Deref(updated.Status.ReadyShards, 0)).To(Equal(int32(0)))
		Expect(updated.Generation).To(BeNumerically(">", seededGen))

		formed := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionClusterFormed)
		Expect(formed).NotTo(BeNil())
		Expect(formed.Status).To(Equal(metav1.ConditionTrue))
		Expect(formed.Reason).To(Equal(valkeyiov1alpha1.ReasonTopologyComplete))
		Expect(formed.ObservedGeneration).To(Equal(seededGen))
	})

	It("keeps ClusterFormed True when every primary Pod is Ready during a roll", func() {
		cluster, r := createCluster("roll-status-primaries-ready")
		DeferCleanup(func() { cleanupCluster(cluster) })

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())
		markAllNodesReady(cluster.Name)
		seedStaleHealthyStatus(cluster)
		seededGen := cluster.Generation
		createClusterPod(cluster.Name, 0, 0, true)
		createClusterPod(cluster.Name, 1, 0, true)
		createClusterPod(cluster.Name, 2, 0, true)
		bumpImage(cluster)

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), updated)).To(Succeed())
		Expect(ptr.Deref(updated.Status.ReadyShards, 0)).To(Equal(int32(0)))
		Expect(updated.Generation).To(BeNumerically(">", seededGen))

		formed := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionClusterFormed)
		Expect(formed).NotTo(BeNil())
		Expect(formed.Status).To(Equal(metav1.ConditionTrue))
		Expect(formed.Reason).To(Equal(valkeyiov1alpha1.ReasonTopologyComplete))
		Expect(formed.ObservedGeneration).To(Equal(seededGen))

		ready := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(valkeyiov1alpha1.ReasonUpdatingNodes))
	})

	It("keeps SlotsAssigned when a scale-out shard has no Ready Pod", func() {
		cluster, r := createCluster("roll-status-scale-out")
		DeferCleanup(func() { cleanupCluster(cluster) })

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())
		markAllNodesReady(cluster.Name)
		seedStaleHealthyStatus(cluster)
		createClusterPod(cluster.Name, 0, 0, true)
		createClusterPod(cluster.Name, 1, 0, true)
		createClusterPod(cluster.Name, 2, 0, true)

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.Shards = 4
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

		// The first pass creates the new ValkeyNode and can record MissingShards.
		// The second pass finds that node not Ready and must not replace SlotsAssigned.
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), updated)).To(Succeed())

		slots := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionSlotsAssigned)
		Expect(slots).NotTo(BeNil())
		Expect(slots.Status).To(Equal(metav1.ConditionTrue))
		Expect(slots.Reason).To(Equal(valkeyiov1alpha1.ReasonAllSlotsAssigned))

		formed := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionClusterFormed)
		Expect(formed).NotTo(BeNil())
		Expect(formed.Reason).NotTo(Equal(valkeyiov1alpha1.ReasonUpdatingNodes))
	})

	It("does not move ClusterFormed to the new generation when a replica pod is not Ready", func() {
		cluster, r := createCluster("roll-status-replica-down")
		DeferCleanup(func() { cleanupCluster(cluster) })

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.Shards = 1
		cluster.Spec.ReplicasPerShard = new(int32(1))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())
		markAllNodesReady(cluster.Name)
		seedStaleHealthyStatus(cluster)
		seededGen := cluster.Generation
		createClusterPod(cluster.Name, 0, 0, true)
		createClusterPod(cluster.Name, 0, 1, false)
		bumpImage(cluster)

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), updated)).To(Succeed())
		Expect(updated.Generation).To(BeNumerically(">", seededGen))
		Expect(ptr.Deref(updated.Status.ReadyShards, 0)).To(Equal(int32(0)))

		formed := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionClusterFormed)
		Expect(formed).NotTo(BeNil())
		Expect(formed.Status).To(Equal(metav1.ConditionTrue))
		Expect(formed.Reason).To(Equal(valkeyiov1alpha1.ReasonTopologyComplete))
		Expect(formed.ObservedGeneration).To(Equal(seededGen))
	})

	It("counts readyShards from the scrape when the rolled pod is unschedulable", func() {
		cluster, r := createCluster("roll-status-unschedulable")
		DeferCleanup(func() { cleanupCluster(cluster) })

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())
		markAllNodesReady(cluster.Name)
		seedStaleHealthyStatus(cluster)

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      cluster.Name + "-pending",
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    cluster.Name,
					LabelShardIndex: "0",
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "server",
					Image: DefaultImage,
				}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:    corev1.PodScheduled,
			Status:  corev1.ConditionFalse,
			Reason:  corev1.PodReasonUnschedulable,
			Message: "0/1 nodes are available",
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		bumpImage(cluster)

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), updated)).To(Succeed())
		Expect(ptr.Deref(updated.Status.ReadyShards, 0)).To(Equal(int32(0)))
		Expect(ptr.Deref(updated.Status.Reason, "")).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
	})
})

var _ = Describe("EventRecorder", func() {
	var (
		r            *ValkeyClusterReconciler
		ctx          context.Context
		fakeRecorder *events.FakeRecorder
	)

	BeforeEach(func() {
		ctx = context.Background()
		fakeRecorder = events.NewFakeRecorder(100)
		r = &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      fakeRecorder,
			ValkeyClients: testValkeyClients(k8sClient),
		}
	})

	Context("When creating infrastructure resources", func() {
		It("should emit ServiceCreated event on successful service creation", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "event-test-cluster",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           3,
					ReplicasPerShard: new(int32(1)),
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()

			err := r.upsertService(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())

			events := collectEvents(fakeRecorder)
			Expect(events).To(ContainElement(ContainSubstring("ServiceCreated")))
			Expect(events).To(ContainElement(ContainSubstring("Normal")))
			Expect(events).To(ContainElement(ContainSubstring("Created headless Service")))
		})

		It("should not update the headless Service on repeated upserts", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "svc-noop-cluster",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           3,
					ReplicasPerShard: new(int32(1)),
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()

			Expect(r.upsertService(ctx, cluster)).To(Succeed())
			svc := &corev1.Service{}
			svcKey := types.NamespacedName{Name: headlessServiceName(cluster.Name), Namespace: cluster.Namespace}
			Expect(k8sClient.Get(ctx, svcKey, svc)).To(Succeed())
			createdResourceVersion := svc.ResourceVersion

			// The API server defaults the port's protocol and targetPort when
			// the Service is stored; the rebuilt ports slice must already carry
			// them or every upsert Updates the Service (#315).
			for range 3 {
				Expect(r.upsertService(ctx, cluster)).To(Succeed())
			}
			Expect(k8sClient.Get(ctx, svcKey, svc)).To(Succeed())
			Expect(svc.ResourceVersion).To(Equal(createdResourceVersion),
				"an upsert with no changes must not write the Service")
		})

		It("should emit ConfigMapCreated event on successful configmap creation", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "event-test-cluster",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           3,
					ReplicasPerShard: new(int32(1)),
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()

			Expect(r.upsertConfigMap(ctx, cluster)).To(Succeed())

			events := collectEvents(fakeRecorder)
			Expect(events).To(ContainElement(ContainSubstring("ConfigMapCreated")))
			Expect(events).To(ContainElement(ContainSubstring("Normal")))
		})

		It("should ship init.sh in the server configmap, including one created before it existed", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "init-script-cluster",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           3,
					ReplicasPerShard: new(int32(1)),
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()

			Expect(r.upsertConfigMap(ctx, cluster)).To(Succeed())
			cm := &corev1.ConfigMap{}
			cmKey := types.NamespacedName{Name: GetSharedConfigMapName(cluster.Name), Namespace: cluster.Namespace}
			Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
			Expect(cm.Data).To(HaveKey(initScriptKey))

			By("simulating a configmap written by an operator release without init.sh")
			delete(cm.Data, initScriptKey)
			cm.Annotations[scriptsHashKey] = "previous-release"
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())

			Expect(r.upsertConfigMap(ctx, cluster)).To(Succeed())
			Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
			Expect(cm.Data).To(HaveKey(initScriptKey))
			Expect(cm.Annotations).To(HaveKeyWithValue(scriptsHashKey, scriptsHash))
		})

		It("should leave a ConfigMap of the shared name that the cluster does not own", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "foreign-cm-0-0",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()

			By("standing in for node 0-0 of a cluster named foreign-cm, whose ConfigMap has the same name")
			foreign := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      GetSharedConfigMapName(cluster.Name),
					Namespace: cluster.Namespace,
					Labels:    map[string]string{LabelCluster: "foreign-cm"},
				},
				Data: map[string]string{liveConfigFileKey: "maxmemory 100mb\n"},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, foreign) })

			Expect(r.upsertConfigMap(ctx, cluster)).To(MatchError(ContainSubstring("not owned by ValkeyCluster")))
			got := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), got)).To(Succeed())
			Expect(got.Data).To(Equal(foreign.Data))
		})

	})

	Context("When reconciling cluster state", func() {
		It("should emit WaitingForShards event when shards are missing", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "shards-test-cluster",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           3,
					ReplicasPerShard: new(int32(1)),
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()

			_, err := r.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace},
			})
			Expect(err).NotTo(HaveOccurred())

			events := collectEvents(fakeRecorder)
			Expect(events).To(ContainElement(ContainSubstring("WaitingForShards")))
			Expect(events).To(ContainElement(ContainSubstring("Normal")))
		})
	})

	Context("When handling event types", func() {
		It("should emit normal events for successful operations", func() {
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "event-type-test",
					Namespace: "default",
				},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards:           3,
					ReplicasPerShard: new(int32(1)),
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cluster) }()

			Expect(r.upsertService(ctx, cluster)).To(Succeed())
			events := collectEvents(fakeRecorder)
			Expect(events).To(ContainElement(ContainSubstring("Normal")))
			Expect(events).To(ContainElement(ContainSubstring("ServiceCreated")))
		})
	})

})

// scrapePrimaries returns a scrape of one single-node shard per table. Node pN
// answers at 10.0.0.N+1 through clients[N], owns slots[N] and lists tables[N]
// as its CLUSTER NODES.
func scrapePrimaries(tables []string, slots []valkey.SlotsRange, clients []*takeoverClient) *valkey.ClusterState {
	state := &valkey.ClusterState{}
	for i := range tables {
		id := fmt.Sprintf("p%d", i)
		node := &valkey.NodeState{
			Id: id, Address: fmt.Sprintf("10.0.0.%d", i+1), Port: DefaultPort, ShardId: "shard-" + id,
			Flags: valkey.FlagMyself | valkey.FlagMaster, Client: clients[i],
		}
		node.SetClusterNodesForTesting(tables[i])
		state.Shards = append(state.Shards, &valkey.ShardState{
			Id: "shard-" + id, PrimaryId: id, Slots: slots[i : i+1], Nodes: []*valkey.NodeState{node},
		})
	}
	return state
}

// Helper function to collect events from the fake recorder
func collectEvents(recorder *events.FakeRecorder) []string {
	eventsList := []string{}
	for {
		select {
		case event := <-recorder.Events:
			eventsList = append(eventsList, event)
		default:
			return eventsList
		}
	}
}

// Helper function to filter events by reason
func filterEvents(eventsList []string, reason string) []string {
	filtered := []string{}
	for _, event := range eventsList {
		if strings.Contains(event, reason) {
			filtered = append(filtered, event)
		}
	}
	return filtered
}

// setMemberStatus records what the ValkeyNode controller reports for the node
// named name once it has observed its spec: its Ready condition, and a pod at
// podIP whose server container is running and ready or not.
func setMemberStatus(ctx context.Context, name, podIP string, nodeReady, serverReady bool) {
	GinkgoHelper()
	node := &valkeyiov1alpha1.ValkeyNode{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainerName, Image: "valkey"}}},
	}
	if err := k8sClient.Create(ctx, pod); errors.IsAlreadyExists(err) {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
	} else {
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod) })
	}
	pod.Status.PodIP = podIP
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: serverContainerName, Ready: serverReady,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	node.Status.PodName = pod.Name
	node.Status.PodIP = podIP
	setNodeReady(node, nodeReady)
	node.Status.ObservedGeneration = node.Generation
	Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
}

var _ = Describe("reconcileValkeyNodes", func() {
	const clusterName = "node-reconcile-test"

	var (
		r            *ValkeyClusterReconciler
		fakeRecorder *events.FakeRecorder
		cluster      *valkeyiov1alpha1.ValkeyCluster
		testCtx      context.Context
	)

	var (
		node00   = valkeyNodeName(clusterName, 0, 0) // shard 0 primary
		node01   = valkeyNodeName(clusterName, 0, 1) // shard 0 replica
		node02   = valkeyNodeName(clusterName, 0, 2) // shard 0 second replica, with replicasPerShard 2
		node10   = valkeyNodeName(clusterName, 1, 0) // shard 1 primary
		node11   = valkeyNodeName(clusterName, 1, 1) // shard 1 replica
		allNodes = []string{node00, node01, node10, node11}
		// reconcileValkeyNodes update order: descending node index within each shard
		// means replicas are updated before the primary.
		updateOrder = []string{node01, node00, node11, node10}
	)

	BeforeEach(func() {
		testCtx = context.Background()
		fakeRecorder = events.NewFakeRecorder(100)
		r = &ValkeyClusterReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  fakeRecorder,
		}
		cluster = &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           2,
				ReplicasPerShard: new(int32(1)),
				Image:            new("valkey/valkey:9.0.0"),
				WorkloadType:     new(valkeyiov1alpha1.WorkloadTypeStatefulSet),
			},
		}
		Expect(k8sClient.Create(testCtx, cluster)).To(Succeed())
	})

	AfterEach(func() {
		nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
		Expect(k8sClient.List(testCtx, nodeList,
			client.InNamespace("default"),
			client.MatchingLabels{LabelCluster: clusterName})).To(Succeed())
		for i := range nodeList.Items {
			Expect(client.IgnoreNotFound(k8sClient.Delete(testCtx, &nodeList.Items[i]))).To(Succeed())
		}
		Expect(k8sClient.Delete(testCtx, cluster)).To(Succeed())
	})

	// setReady marks a ValkeyNode's status as ready via the status subresource.
	setReady := func(name string) {
		GinkgoHelper()
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
		setNodeReady(node, true)
		node.Status.ObservedGeneration = node.Generation
		Expect(k8sClient.Status().Update(testCtx, node)).To(Succeed())
	}

	setNotReady := func(name string) {
		GinkgoHelper()
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
		setNodeReady(node, false)
		// Deliberately does not update ObservedGeneration: simulates the pod
		// becoming not-ready while ObservedGeneration may already be stale (from
		// a prior spec update). The generation gate will fire before the Ready
		// check in that case; if generations already match, the Ready check fires.
		Expect(k8sClient.Status().Update(testCtx, node)).To(Succeed())
	}

	getResourceVersion := func(name string) string {
		GinkgoHelper()
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
		return node.ResourceVersion
	}

	getImage := func(name string) string {
		GinkgoHelper()
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
		return node.Spec.Image
	}

	// reconcileNodes lists the current ValkeyNodes and calls reconcileValkeyNodes.
	reconcileNodes := func() (bool, error) {
		GinkgoHelper()
		nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
		Expect(k8sClient.List(testCtx, nodeList,
			client.InNamespace("default"),
			client.MatchingLabels{LabelCluster: clusterName})).To(Succeed())
		return r.reconcileValkeyNodes(testCtx, cluster, nodeList, nil, "")
	}

	// reconcileNodesWithState is reconcileNodes with an observed topology snapshot, so
	// the roll guard is reachable (it short-circuits on a nil cluster state).
	reconcileNodesWithState := func(state *valkey.ClusterState) (bool, error) {
		GinkgoHelper()
		nodeList := &valkeyiov1alpha1.ValkeyNodeList{}
		Expect(k8sClient.List(testCtx, nodeList,
			client.InNamespace("default"),
			client.MatchingLabels{LabelCluster: clusterName})).To(Succeed())
		return r.reconcileValkeyNodes(testCtx, cluster, nodeList, state, "")
	}

	// setPodIP publishes a pod IP so shardExistsInTopology and findShardPrimary
	// can match this ValkeyNode against the cluster state.
	setPodIP := func(name, ip string) {
		GinkgoHelper()
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
		node.Status.PodIP = ip
		setNodeReady(node, true)
		node.Status.ObservedGeneration = node.Generation
		Expect(k8sClient.Status().Update(testCtx, node)).To(Succeed())
	}

	// setWorkload creates the node's StatefulSet with the template the
	// ValkeyNode controller renders for its spec. With rolledOut, the
	// StatefulSet has processed that spec and runs the node's pod on its
	// current revision; without, it has not processed it yet.
	setWorkload := func(name string, rolledOut bool) {
		GinkgoHelper()
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
		if node.Spec.WorkloadType == valkeyiov1alpha1.WorkloadTypeDeployment {
			dep, err := buildValkeyNodeDeployment(node)
			Expect(err).NotTo(HaveOccurred())
			dep.Spec.Template.Annotations = buildPodTemplateAnnotations(node)
			Expect(k8sClient.Create(testCtx, dep)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(testCtx, dep) })
			if rolledOut {
				dep.Status.ObservedGeneration, dep.Status.Replicas, dep.Status.UpdatedReplicas = dep.Generation, 1, 1
				Expect(k8sClient.Status().Update(testCtx, dep)).To(Succeed())
			}
			return
		}
		sts, err := buildValkeyNodeStatefulSet(node)
		Expect(err).NotTo(HaveOccurred())
		sts.Spec.Template.Annotations = buildPodTemplateAnnotations(node)
		if err := k8sClient.Create(testCtx, sts); errors.IsAlreadyExists(err) {
			Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(sts), sts)).To(Succeed())
		} else {
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = k8sClient.Delete(testCtx, sts) })
		}
		if !rolledOut {
			return
		}
		sts.Status.ObservedGeneration, sts.Status.Replicas, sts.Status.UpdatedReplicas = sts.Generation, 1, 1
		sts.Status.UpdateRevision = "rev-1"
		Expect(k8sClient.Status().Update(testCtx, sts)).To(Succeed())
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: node.Status.PodName, Namespace: "default"}, pod)).To(Succeed())
		pod.Labels = map[string]string{appsv1.StatefulSetRevisionLabel: sts.Status.UpdateRevision}
		Expect(k8sClient.Update(testCtx, pod)).To(Succeed())
	}

	// setHeld records that the node's controller has observed its spec and
	// holds it not Ready for reason without touching its workload, while its
	// pod at podIP keeps serving.
	setHeld := func(name, podIP, reason string) {
		GinkgoHelper()
		setMemberStatus(testCtx, name, podIP, false, true)
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
		meta.SetStatusCondition(&node.Status.Conditions, metav1.Condition{
			Type: valkeyiov1alpha1.ValkeyNodeConditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: reason,
		})
		Expect(k8sClient.Status().Update(testCtx, node)).To(Succeed())
	}

	// createAllNodes runs a single reconcile that creates all 4 ValkeyNode CRs.
	// On first reconcile every position is Created so the loop completes without
	// triggering an early-exit requeue.
	createAllNodes := func() {
		GinkgoHelper()
		requeue, err := reconcileNodes()
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeFalse(), "initial create pass must not requeue")
	}

	markAllReady := func() {
		GinkgoHelper()
		for _, name := range allNodes {
			setReady(name)
		}
	}

	It("does not update ValkeyNodes when spec is unchanged", func() {
		By("creating all nodes")
		createAllNodes()

		By("marking all nodes ready")
		markAllReady()

		By("recording ResourceVersions before second reconcile")
		rvs := map[string]string{}
		for _, name := range allNodes {
			rvs[name] = getResourceVersion(name)
		}

		By("reconciling with no spec change")
		requeue, err := reconcileNodes()
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeFalse())

		By("verifying no ResourceVersions changed")
		for _, name := range allNodes {
			Expect(getResourceVersion(name)).To(Equal(rvs[name]),
				"ResourceVersion of %s must not change on idempotent reconcile", name)
		}
	})

	It("propagates spec changes one node at a time in shard order (replicas before primary)", func() {
		By("creating all nodes and marking them ready")
		createAllNodes()
		markAllReady()

		By("updating cluster image to trigger a rolling update")
		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)

		for i, name := range updateOrder {
			By("reconcile: only " + name + " should be updated this pass")
			rvsBefore := map[string]string{}
			for _, n := range allNodes {
				rvsBefore[n] = getResourceVersion(n)
			}

			requeue, err := reconcileNodes()
			Expect(err).NotTo(HaveOccurred())
			Expect(requeue).To(BeTrue(), "expected requeue after updating %s", name)

			Expect(getImage(name)).To(Equal(newImage), "image of %s must be propagated", name)
			Expect(getResourceVersion(name)).NotTo(Equal(rvsBefore[name]),
				"ResourceVersion of %s must change after update", name)

			// Nodes later in the update order must not yet be touched.
			for _, other := range updateOrder[i+1:] {
				Expect(getResourceVersion(other)).To(Equal(rvsBefore[other]),
					"%s must not be updated before %s is ready", other, name)
				Expect(getImage(other)).NotTo(Equal(newImage),
					"%s must retain old image before %s is ready", other, name)
			}

			By("marking " + name + " ready to advance the rollout")
			setReady(name)
		}

		By("verifying all nodes received the new image")
		for _, name := range allNodes {
			Expect(getImage(name)).To(Equal(newImage),
				"all nodes must have the new image after full rollout: %s", name)
		}

		By("final reconcile must be idempotent once all nodes are updated and ready")
		rvsFinal := map[string]string{}
		for _, name := range allNodes {
			rvsFinal[name] = getResourceVersion(name)
		}
		requeue, err := reconcileNodes()
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeFalse())
		for _, name := range allNodes {
			Expect(getResourceVersion(name)).To(Equal(rvsFinal[name]))
		}
	})

	It("pauses rollout while an updated node is not yet ready", func() {
		By("creating all nodes and marking them ready")
		createAllNodes()
		markAllReady()

		By("updating cluster image")
		cluster.Spec.Image = new("valkey/valkey:9.1.0")

		By("first reconcile: " + node01 + " (shard 0 replica) is updated and left not-ready")
		requeue, err := reconcileNodes()
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())

		By("simulating ValkeyNode controller marking " + node01 + " not-ready after spec update")
		setNotReady(node01)

		By("recording ResourceVersions of nodes not yet updated")
		rvOthers := map[string]string{}
		for _, name := range updateOrder[1:] {
			rvOthers[name] = getResourceVersion(name)
		}

		By("reconciling while " + node01 + " is not ready (and ObservedGeneration is stale): rollout must pause")
		requeue, err = reconcileNodes()
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue(), "expected requeue while %s is not ready", node01)
		for name, rv := range rvOthers {
			Expect(getResourceVersion(name)).To(Equal(rv),
				"rollout paused: %s must not be updated while %s is not ready", name, node01)
			Expect(getImage(name)).NotTo(Equal("valkey/valkey:9.1.0"),
				"rollout paused: %s must retain the old image while %s is not ready", name, node01)
		}

		By("marking " + node01 + " ready: rollout resumes and " + node00 + " is updated next")
		setReady(node01)
		requeue, err = reconcileNodes()
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node00)).To(Equal("valkey/valkey:9.1.0"))
	})

	It("does not copy perNodeServices to later nodes while one node is not ready", func() {
		createAllNodes()
		markAllReady()

		cluster.Spec.Networking = &valkeyiov1alpha1.NetworkingSpec{
			PerNodeServices: &valkeyiov1alpha1.PerNodeServicesSpec{},
		}

		requeue, err := reconcileNodes()
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())

		serviceOf := func(name string) *valkeyiov1alpha1.ValkeyNodeServiceSpec {
			GinkgoHelper()
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
			return node.Spec.Service
		}
		Expect(serviceOf(node01)).NotTo(BeNil())
		for _, name := range []string{node00, node10, node11} {
			Expect(serviceOf(name)).To(BeNil(), name)
		}

		first := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: node01, Namespace: "default"}, first)).To(Succeed())
		setDeprecatedReady(&first.Status, false)
		first.Status.ObservedGeneration = first.Generation
		meta.SetStatusCondition(&first.Status.Conditions, metav1.Condition{
			Type:               valkeyiov1alpha1.ValkeyNodeConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             valkeyiov1alpha1.ValkeyNodeReasonServiceError,
			Message:            "service name is taken",
			ObservedGeneration: first.Generation,
		})
		Expect(k8sClient.Status().Update(testCtx, first)).To(Succeed())

		requeue, err = reconcileNodes()
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(serviceOf(node01)).NotTo(BeNil())
		for _, name := range []string{node00, node10, node11} {
			Expect(serviceOf(name)).To(BeNil(), name)
		}
	})

	It("skips only the shard whose primary is unidentifiable", func() {
		By("creating all nodes, marking them ready and publishing pod IPs")
		createAllNodes()
		setPodIP(node00, "10.0.0.1")
		setPodIP(node01, "10.0.0.2")
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")

		By("building a topology where shard 0 has no live primary and shard 1 is healthy")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-0",
					PrimaryId: "",
					Slots:     nil,
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.2", Id: "node-1", Flags: valkey.FlagSlave},
					},
				},
				{
					Id:        "shard-1",
					PrimaryId: "node-2",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes: []*valkey.NodeState{
						{Address: "10.0.1.1", Id: "node-2", Flags: valkey.FlagMaster},
						{Address: "10.0.1.2", Id: "node-3", Flags: valkey.FlagSlave},
					},
				},
			},
		}

		By("changing the image so shard 1 has a roll pending")
		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)

		// Recorded before reconciling, to detect writes to shard 0 afterwards.
		shard0Nodes := []string{node00, node01}
		shard0RVsBefore := map[string]string{}
		for _, name := range shard0Nodes {
			shard0RVsBefore[name] = getResourceVersion(name)
		}

		By("rolling a shard 1 node while shard 0 is skipped")
		// Shard 0 is visited first, so updating a shard 1 node at all proves the
		// loop continued past it rather than returning at the skip.
		requeue, err := reconcileNodesWithState(state)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node11)).To(Equal(newImage))

		By("verifying no shard 0 node was written")
		for _, name := range shard0Nodes {
			Expect(getResourceVersion(name)).To(Equal(shard0RVsBefore[name]),
				"%s must not be written while its shard's primary is unidentifiable", name)
		}
	})

	It("rolls a shard whose adopted primary owns no slots, failing it over after its replica", func() {
		By("creating all nodes, marking them ready and publishing pod IPs")
		createAllNodes()
		setPodIP(node00, "10.0.0.1")
		setPodIP(node01, "10.0.0.2")
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")

		By("building a topology where shard 0's adopted primary (node-index 1) owns no slots")
		// Putting the slot-less primary on node-index 1 ensures the roll order
		// (node00 first, then proactive failover and node01) relies on
		// findShardPrimary identifying the adopted slot-less primary rather
		// than the default index order.
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-0",
					PrimaryId: "node-1",
					Slots:     nil,
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.1", Id: "node-0", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
						{Address: "10.0.0.2", Id: "node-1", Flags: valkey.FlagMaster},
					},
				},
				{
					Id:        "shard-1",
					PrimaryId: "node-2",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes: []*valkey.NodeState{
						{Address: "10.0.1.1", Id: "node-2", Flags: valkey.FlagMaster},
						{Address: "10.0.1.2", Id: "node-3", Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}},
					},
				},
			},
		}

		origFailover := proactiveFailoverFn
		var failoverCalls []string
		proactiveFailoverFn = func(_ context.Context, _ events.EventRecorder, _ *valkeyiov1alpha1.ValkeyCluster, shard *valkey.ShardState, _ []*valkey.NodeState) error {
			failoverCalls = append(failoverCalls, shard.Id)
			return nil
		}
		DeferCleanup(func() { proactiveFailoverFn = origFailover })

		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)

		By("first pass: updates shard 0's replica (node00) without failing over")
		requeue, err := reconcileNodesWithState(state)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node00)).To(Equal(newImage))
		Expect(getImage(node01)).NotTo(Equal(newImage))
		Expect(failoverCalls).To(BeEmpty())

		By("second pass: after node00 is ready, proactively fails over shard 0 and updates node01")
		setReady(node00)
		requeue, err = reconcileNodesWithState(state)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(failoverCalls).To(Equal([]string{"shard-0"}))
		Expect(getImage(node01)).To(Equal(newImage))
	})

	// twoShardState is a topology with every listed member scraped, in which
	// shard0Primary is shard 0's primary and shard0Replicas its synced replicas.
	twoShardState := func(shard0Primary string, shard0Replicas ...string) *valkey.ClusterState {
		shard := func(id, primary string, slots valkey.SlotsRange, replicas ...string) *valkey.ShardState {
			s := &valkey.ShardState{
				Id:        id,
				PrimaryId: primary,
				Slots:     []valkey.SlotsRange{slots},
				Nodes:     []*valkey.NodeState{{Address: primary, Id: primary, Flags: valkey.FlagMaster}},
			}
			for _, replica := range replicas {
				s.Nodes = append(s.Nodes, &valkey.NodeState{Address: replica, Id: replica, Flags: valkey.FlagSlave, Info: map[string]string{"master_link_status": "up"}})
			}
			return s
		}
		return &valkey.ClusterState{Shards: []*valkey.ShardState{
			shard("shard-0", shard0Primary, valkey.SlotsRange{Start: 0, End: 8191}, shard0Replicas...),
			shard("shard-1", "10.0.1.1", valkey.SlotsRange{Start: 8192, End: 16383}, "10.0.1.2"),
		}}
	}

	It("does not roll a second member of a shard when its primary moves between passes", func() {
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", true, true)
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")
		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)

		By("rolling the replica " + node01 + " first")
		requeue, err := reconcileNodesWithState(twoShardState("10.0.0.1", "10.0.0.2"))
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node01)).To(Equal(newImage))

		// A failover the operator did not start promotes the member it just
		// rolled, so the walk now reaches node00 first.
		after := twoShardState("10.0.0.2", "10.0.0.1")
		waits := "the roll of shard 0 node " + node00 + " is waiting, " + node01 + " of its shard has not settled"
		rv := getResourceVersion(node00)
		By("not rolling " + node00 + " before " + node01 + "'s change is observed")
		requeue, err = reconcileNodesWithState(after)
		Expect(err).To(MatchError(waits))
		Expect(requeue).To(BeTrue())
		Expect(getResourceVersion(node00)).To(Equal(rv))

		By("not rolling " + node00 + " while " + node01 + "'s old pod serves and its StatefulSet has not rolled the change out")
		setMemberStatus(testCtx, node01, "10.0.0.2", false, true)
		setWorkload(node01, false)
		requeue, err = reconcileNodesWithState(after)
		Expect(err).To(MatchError(waits))
		Expect(requeue).To(BeTrue())
		Expect(getResourceVersion(node00)).To(Equal(rv))

		By("not rolling " + node00 + " while " + node01 + "'s new pod starts")
		setWorkload(node01, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", false, false)
		requeue, err = reconcileNodesWithState(after)
		Expect(err).To(MatchError(waits))
		Expect(requeue).To(BeTrue())
		Expect(getResourceVersion(node00)).To(Equal(rv))

		By("not rolling " + node00 + " when only its sidecar is not ready: its ValkeyNode is not Ready, its server container is")
		setMemberStatus(testCtx, node00, "10.0.0.1", false, true)
		rv = getResourceVersion(node00)
		requeue, err = reconcileNodesWithState(after)
		Expect(err).To(MatchError(waits))
		Expect(requeue).To(BeTrue())
		Expect(getResourceVersion(node00)).To(Equal(rv))

		By("rolling " + node00 + " once " + node01 + " is Ready")
		setMemberStatus(testCtx, node01, "10.0.0.2", true, true)
		requeue, err = reconcileNodesWithState(after)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node00)).To(Equal(newImage))
	})

	DescribeTable("does not roll a member while another reads Ready but its pod does not serve", func(terminating bool) {
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", true, terminating)
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")
		if terminating {
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: node01 + "-0", Namespace: "default"}, pod)).To(Succeed())
			pod.Finalizers = []string{"test.valkey.io/hold"}
			Expect(k8sClient.Update(testCtx, pod)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
				pod.Finalizers = nil
				Expect(k8sClient.Update(testCtx, pod)).To(Succeed())
			})
			Expect(k8sClient.Delete(testCtx, pod)).To(Succeed())
		}
		rv := getResourceVersion(node00)
		cluster.Spec.Image = new("valkey/valkey:9.1.0")

		state := twoShardState("10.0.0.2", "10.0.0.1")
		result, err := r.reconcileValkeyNode(testCtx, cluster, 0, 0, nil, state, nil, "", false)
		Expect(err).To(MatchError("the roll of shard 0 node " + node00 + " is waiting, " + node01 + " of its shard has not settled"))
		Expect(result).To(Equal(nodeWaiting))
		_, _ = reconcileNodesWithState(state)
		Expect(getResourceVersion(node00)).To(Equal(rv))
	},
		Entry("because it terminates", true),
		Entry("because its server container is not ready", false),
	)

	It("rolls a member that is not Ready while another member of its shard is not Ready either", func() {
		createAllNodes()
		setPodIP(node00, "10.0.0.1")
		setPodIP(node01, "10.0.0.2")
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")
		setNotReady(node00)
		setNotReady(node01)
		cluster.Spec.Image = new("valkey/valkey:9.1.0")

		requeue, err := reconcileNodesWithState(twoShardState("10.0.0.2", "10.0.0.1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node00)).To(Equal("valkey/valkey:9.1.0"))
	})

	DescribeTable("rolls a member in the first pass when every member serves but is not Ready, as with an unready exporter", func(kind valkeyiov1alpha1.WorkloadType, withoutRevision ...string) {
		cluster.Spec.WorkloadType = &kind
		createAllNodes()
		for _, name := range withoutRevision {
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
			node.Spec.WorkloadRevision = ""
			Expect(k8sClient.Update(testCtx, node)).To(Succeed())
		}
		setMemberStatus(testCtx, node00, "10.0.0.1", false, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", false, true)
		// The walk reaches node01 first, and both run their current revisions.
		setWorkload(node00, true)
		setWorkload(node01, true)
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")
		rv00, rv01 := getResourceVersion(node00), getResourceVersion(node01)
		cluster.Spec.Exporter = &valkeyiov1alpha1.ExporterSpec{Enabled: new(false)}

		requeue, err := reconcileNodesWithState(twoShardState("10.0.0.1", "10.0.0.2"))
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getResourceVersion(node01)).NotTo(Equal(rv01))
		Expect(getResourceVersion(node00)).To(Equal(rv00))
	},
		Entry("with workload revisions", valkeyiov1alpha1.WorkloadTypeStatefulSet),
		Entry("without workload revisions, as on nodes created before them", valkeyiov1alpha1.WorkloadTypeStatefulSet, node00, node01),
		Entry("with no workload revision on the member it waits for only", valkeyiov1alpha1.WorkloadTypeStatefulSet, node00),
		Entry("on Deployments", valkeyiov1alpha1.WorkloadTypeDeployment),
	)

	DescribeTable("does not roll a member while another may still apply the template its spec asks for", func(reason string, missing, withoutRevision bool) {
		origFailover := proactiveFailoverFn
		DeferCleanup(func() { proactiveFailoverFn = origFailover })
		failovers := 0
		proactiveFailoverFn = func(context.Context, events.EventRecorder, *valkeyiov1alpha1.ValkeyCluster, *valkey.ShardState, []*valkey.NodeState) error {
			failovers++
			return nil
		}
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", true, true)
		setWorkload(node00, true)
		setWorkload(node01, true)
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")
		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)
		_, err := reconcileNodesWithState(twoShardState("10.0.0.1", "10.0.0.2"))
		Expect(err).NotTo(HaveOccurred())
		Expect(getImage(node01)).To(Equal(newImage))

		// A write of node01's fails: its controller records the change as
		// observed and node01 as not Ready, and leaves its StatefulSet and pod on
		// the old template until the write succeeds. The primary then moves to
		// node01, which the walk fails over, since node01 still has a change to
		// apply.
		if withoutRevision {
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: node01, Namespace: "default"}, node)).To(Succeed())
			node.Spec.WorkloadRevision = ""
			Expect(k8sClient.Update(testCtx, node)).To(Succeed())
		}
		setHeld(node01, "10.0.0.2", reason)
		if missing {
			Expect(k8sClient.Delete(testCtx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "valkey-" + node01, Namespace: "default"}})).To(Succeed())
		}
		rv := getResourceVersion(node00)
		waits := "the roll of shard 0 node " + node00 + " is waiting, " + node01 + " of its shard has not settled"
		requeue, err := reconcileNodesWithState(twoShardState("10.0.0.2", "10.0.0.1"))
		Expect(err).To(MatchError(waits))
		Expect(requeue).To(BeTrue())
		Expect(getResourceVersion(node00)).To(Equal(rv))
		if !missing {
			Expect(failovers).To(Equal(1))
		}

		By("giving a new template to " + node01 + " first")
		cluster.Spec.Image = new("valkey/valkey:9.1.1")
		_, err = reconcileNodesWithState(twoShardState("10.0.0.2", "10.0.0.1"))
		Expect(err).To(MatchError(waits))
		Expect(getImage(node01)).To(Equal("valkey/valkey:9.1.1"))
		Expect(getResourceVersion(node00)).To(Equal(rv))
	},
		Entry("after a failed ConfigMap write", valkeyiov1alpha1.ValkeyNodeReasonConfigMapError, false, false),
		Entry("after a failed StatefulSet write", "StatefulSetError", false, false),
		Entry("once it can create its missing StatefulSet", "StatefulSetError", true, false),
		Entry("once it can create its missing StatefulSet, with no workload revision", "StatefulSetError", true, true),
	)

	DescribeTable("rolls one of two members that both hold an unapplied pod template, so a fix to that template can land", func(reason string, withoutWorkload ...string) {
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", true, true)
		for _, name := range []string{node00, node01} {
			if !slices.Contains(withoutWorkload, name) {
				setWorkload(name, true)
			}
		}
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")

		By("both members take a pod template that is refused, and keep their old pods")
		// Image changes stand in for a refused containers patch and its fix.
		cluster.Spec.Image = new("valkey/valkey:9.1.0")
		_, err := reconcileNodesWithState(twoShardState("10.0.0.1", "10.0.0.2"))
		Expect(err).NotTo(HaveOccurred())
		setHeld(node01, "10.0.0.2", reason)
		// The primary moves to node01 while node00's server restarts, so node00
		// takes the template too.
		setMemberStatus(testCtx, node00, "10.0.0.1", false, false)
		_, err = reconcileNodesWithState(twoShardState("10.0.0.2"))
		Expect(err).NotTo(HaveOccurred())
		Expect(getImage(node00)).To(Equal("valkey/valkey:9.1.0"))
		setHeld(node00, "10.0.0.1", reason)

		By("rolling one member once the template is fixed")
		const fixed = "valkey/valkey:9.1.1"
		cluster.Spec.Image = new(fixed)
		requeue, err := reconcileNodesWithState(twoShardState("10.0.0.2", "10.0.0.1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node00)).To(Equal(fixed))
	},
		Entry("refused by the operator's probe check", valkeyiov1alpha1.ValkeyNodeReasonInvalidPodTemplate),
		Entry("held for a config revision the node does not render", valkeyiov1alpha1.ValkeyNodeReasonConfigRevisionMismatch),
		Entry("refused by the API server in the StatefulSet", "StatefulSetError"),
		Entry("refused by the API server in the ConfigMap", valkeyiov1alpha1.ValkeyNodeReasonConfigMapError),
		Entry("refused by the API server in a StatefulSet create, leaving no StatefulSet", "StatefulSetError", node00, node01),
		Entry("with no StatefulSet for the member that rolls", "StatefulSetError", node00),
		Entry("with no StatefulSet for the member it would wait for", "StatefulSetError", node01),
	)

	It("waits for a member with a template to apply while the cache misses both StatefulSets", func() {
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", true, true)
		setWorkload(node00, true)
		setWorkload(node01, true)
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")
		cluster.Spec.Image = new("valkey/valkey:9.1.0")
		_, err := reconcileNodesWithState(twoShardState("10.0.0.1", "10.0.0.2"))
		Expect(err).NotTo(HaveOccurred())
		setHeld(node01, "10.0.0.2", "StatefulSetError")

		// The primary moves to node01, so the walk reaches node00 first.
		r.Client = laggingCache{Client: k8sClient, noStatefulSets: true}
		rv := getResourceVersion(node00)
		waits := "the roll of shard 0 node " + node00 + " is waiting, " + node01 + " of its shard has not settled"
		_, err = reconcileNodesWithState(twoShardState("10.0.0.2", "10.0.0.1"))
		Expect(err).To(MatchError(waits))
		Expect(getResourceVersion(node00)).To(Equal(rv))

		By("failing the first read of " + node01 + "'s StatefulSet")
		withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		failed := false
		r.APIReader = interceptor.NewClient(withWatch, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.StatefulSet); ok && key.Name == "valkey-"+node01 && !failed {
					failed = true
					return stderrors.New("injected StatefulSet read failure")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		_, err = reconcileNodesWithState(twoShardState("10.0.0.2", "10.0.0.1"))
		Expect(err).To(MatchError(waits))
		Expect(failed).To(BeTrue())
		Expect(getResourceVersion(node00)).To(Equal(rv))
		r.APIReader = k8sClient

		By("with no StatefulSet for " + node00 + ", and a new one for " + node01 + " that has yet to replace its pod")
		for _, name := range []string{node00, node01} {
			Expect(k8sClient.Delete(testCtx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "valkey-" + name, Namespace: "default"}})).To(Succeed())
		}
		setWorkload(node01, false)
		_, err = reconcileNodesWithState(twoShardState("10.0.0.2", "10.0.0.1"))
		Expect(err).To(MatchError(waits))
		Expect(getResourceVersion(node00)).To(Equal(rv))
	})

	It("does not roll a member while a new one that refused its pod template has no pod", func() {
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: node01, Namespace: "default"}, node)).To(Succeed())
		meta.SetStatusCondition(&node.Status.Conditions, metav1.Condition{
			Type: valkeyiov1alpha1.ValkeyNodeConditionReady, Status: metav1.ConditionFalse,
			Reason: valkeyiov1alpha1.ValkeyNodeReasonInvalidPodTemplate, Message: "refused",
		})
		node.Status.ObservedGeneration = node.Generation
		Expect(k8sClient.Status().Update(testCtx, node)).To(Succeed())
		rv := getResourceVersion(node00)
		cluster.Spec.Image = new("valkey/valkey:9.1.0")

		result, err := r.reconcileValkeyNode(testCtx, cluster, 0, 0, nil, twoShardState("10.0.0.1"), nil, "", false)
		Expect(err).To(MatchError("the roll of shard 0 node " + node00 + " is waiting, " + node01 + " of its shard has not settled"))
		Expect(result).To(Equal(nodeWaiting))
		Expect(getResourceVersion(node00)).To(Equal(rv))
	})

	It("does not wait for a member the spec asks for that has no ValkeyNode yet", func() {
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", true, true)
		// node02 is asked for from here on, and the walk creates it when it gets there.
		// The roll of node01 still waits for node02 to sync, as the shard's only
		// synced replica, so this checks the settle test alone.
		cluster.Spec.ReplicasPerShard = new(int32(2))

		settling, unschedulable, err := r.settlingShardMember(testCtx, cluster, 0, node01)
		Expect(err).NotTo(HaveOccurred())
		Expect(settling).To(BeEmpty())
		Expect(unschedulable).To(BeFalse())
	})

	It("rolls a member whose server is not ready in the pass where a serving member waits for it", func() {
		cluster.Spec.ReplicasPerShard = new(int32(2))
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", false, false)
		setPodIP(node02, "10.0.0.3")
		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)

		// node02 is the primary, so the walk reaches node00 before node01.
		requeue, err := reconcileNodesWithState(twoShardState("10.0.0.3", "10.0.0.1"))
		Expect(err).To(MatchError("the roll of shard 0 node " + node00 + " is waiting, " + node01 + " of its shard has not settled"))
		Expect(requeue).To(BeTrue())
		Expect(getImage(node00)).NotTo(Equal(newImage))
		Expect(getImage(node01)).To(Equal(newImage))
	})

	It("holds a serving member that holds data when another member's pod is unschedulable, before it in the walk too", func() {
		cluster.Spec.ReplicasPerShard = new(int32(2))
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setPodIP(node01, "10.0.0.2")
		setMemberStatus(testCtx, node02, "10.0.0.3", true, true)
		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)

		By("rolling " + node01 + " first")
		_, err := reconcileNodesWithState(twoShardState("10.0.0.1", "10.0.0.2", "10.0.0.3"))
		Expect(err).NotTo(HaveOccurred())
		Expect(getImage(node01)).To(Equal(newImage))

		By(node01 + "'s new pod cannot be scheduled, and " + node02 + " takes over, so the walk reaches " + node00 + " first")
		stuck := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: node01, Namespace: "default"}, stuck)).To(Succeed())
		pod := pendingPod(testCtx, stuck)
		DeferCleanup(func() { _ = k8sClient.Delete(testCtx, pod) })
		failScheduling(testCtx, pod)
		stuck.Status.PodName, stuck.Status.PodIP = pod.Name, ""
		setNodeReady(stuck, false)
		stuck.Status.ObservedGeneration = stuck.Generation
		Expect(k8sClient.Status().Update(testCtx, stuck)).To(Succeed())
		state := twoShardState("10.0.0.3", "10.0.0.1")

		result, err := r.reconcileValkeyNode(testCtx, cluster, 0, 0, nil, state, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeHeld))
		_, err = reconcileNodesWithState(state)
		Expect(err).To(MatchError(errRollHeldUnschedulable))

		By("ending the pass held too while the cache still shows " + node01 + " Ready")
		settled := stuck.DeepCopy()
		setNodeReady(settled, true)
		r.Client = laggingCache{Client: k8sClient, nodes: map[types.NamespacedName]*valkeyiov1alpha1.ValkeyNode{client.ObjectKeyFromObject(settled): settled}}
		_, err = reconcileNodesWithState(state)
		Expect(err).To(MatchError(errRollHeldUnschedulable))
		for _, name := range []string{node00, node02, node10, node11} {
			Expect(getImage(name)).NotTo(Equal(newImage), name)
		}
	})

	It("does not fail back or start the next shard while the cache shows the member it waits for settled", func() {
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", true, true)
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")
		cluster.Spec.Failover = &valkeyiov1alpha1.FailoverSpec{Failback: &valkeyiov1alpha1.FailbackSpec{Mode: new(valkeyiov1alpha1.FailbackEnabled)}}
		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)
		_, err := reconcileNodesWithState(twoShardState("10.0.0.1", "10.0.0.2"))
		Expect(err).NotTo(HaveOccurred())
		Expect(getImage(node01)).To(Equal(newImage))

		By("the API server shows " + node01 + "'s change unobserved while the cache shows it settled")
		key01 := types.NamespacedName{Name: node01, Namespace: "default"}
		settled := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, key01, settled)).To(Succeed())
		settled.Status.ObservedGeneration = settled.Generation
		r.Client = laggingCache{Client: k8sClient, nodes: map[types.NamespacedName]*valkeyiov1alpha1.ValkeyNode{key01: settled}}

		By("a roll handoff is due, and " + node00 + ", whose pod is Ready, is a synced replica of " + node01)
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: node00 + "-0", Namespace: "default"}, pod)).To(Succeed())
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(testCtx, pod)).To(Succeed())
		cluster.Status.Failback = []valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseRoll, ReplicaSyncedTime: new(metav1.Now())}}
		origFailback := failbackFn
		DeferCleanup(func() { failbackFn = origFailback })
		failbacks := 0
		failbackFn = func(context.Context, events.EventRecorder, *valkeyiov1alpha1.ValkeyCluster, *valkey.ShardState, *valkey.NodeState) error {
			failbacks++
			return nil
		}
		after := twoShardState("10.0.0.2", "10.0.0.1")
		after.Shards[0].Nodes[1].SetClusterNodesForTesting("10.0.0.1 10.0.0.1:6379@16379 myself,slave 10.0.0.2 0 0 1 connected\n")

		requeue, err := reconcileNodesWithState(after)
		Expect(err).To(MatchError("the roll of shard 0 node " + node00 + " is waiting, " + node01 + " of its shard has not settled"))
		Expect(requeue).To(BeTrue())
		Expect(failbacks).To(BeZero())
		for _, name := range []string{node00, node10, node11} {
			Expect(getImage(name)).NotTo(Equal(newImage), name)
		}
	})

	It("waits for a restarting member while the cache shows a stale pod of either member", func() {
		createAllNodes()
		setMemberStatus(testCtx, node00, "10.0.0.1", true, true)
		setMemberStatus(testCtx, node01, "10.0.0.2", true, true)
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")
		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)
		_, err := reconcileNodesWithState(twoShardState("10.0.0.1", "10.0.0.2"))
		Expect(err).NotTo(HaveOccurred())
		Expect(getImage(node01)).To(Equal(newImage))

		// node00's server has just recovered, but the cache still shows it not
		// ready, which would exempt node00 as if it were crash-looping.
		key00 := types.NamespacedName{Name: node00 + "-0", Namespace: "default"}
		stale := &corev1.Pod{}
		Expect(k8sClient.Get(testCtx, key00, stale)).To(Succeed())
		stale.Status.ContainerStatuses[0].Ready = false
		r.Client = laggingCache{Client: k8sClient, pods: map[types.NamespacedName]*corev1.Pod{key00: stale}}
		rv := getResourceVersion(node00)
		waits := "the roll of shard 0 node " + node00 + " is waiting, " + node01 + " of its shard has not settled"
		requeue, err := reconcileNodesWithState(twoShardState("10.0.0.2", "10.0.0.1"))
		Expect(err).To(MatchError(waits))
		Expect(requeue).To(BeTrue())
		Expect(getResourceVersion(node00)).To(Equal(rv))

		// The cache still shows node01's pod as it was while its server was ready.
		key01 := types.NamespacedName{Name: node01 + "-0", Namespace: "default"}
		cachePeerServing := func() {
			GinkgoHelper()
			old := &corev1.Pod{}
			Expect(k8sClient.Get(testCtx, key01, old)).To(Succeed())
			old.Status.ContainerStatuses[0].Ready = true
			r.Client = laggingCache{Client: k8sClient, pods: map[types.NamespacedName]*corev1.Pod{key01: old}}
		}

		By(node01 + " is Ready while its server container is not")
		setMemberStatus(testCtx, node01, "10.0.0.2", true, false)
		cachePeerServing()
		_, err = reconcileNodesWithState(twoShardState("10.0.0.2", "10.0.0.1"))
		Expect(err).To(MatchError(waits))
		Expect(getResourceVersion(node00)).To(Equal(rv))

		By(node01 + "'s StatefulSet has rolled out and its server container is not ready")
		setMemberStatus(testCtx, node01, "10.0.0.2", false, false)
		setWorkload(node01, true)
		cachePeerServing()
		_, err = reconcileNodesWithState(twoShardState("10.0.0.2", "10.0.0.1"))
		Expect(err).To(MatchError(waits))
		Expect(getResourceVersion(node00)).To(Equal(rv))
	})

	It("creates a missing in-spec node while the shard's primary sits on an excess node-index", func() {
		By("creating three nodes per shard and publishing pod IPs")
		cluster.Spec.ReplicasPerShard = new(int32(2))
		createAllNodes()
		node12 := valkeyNodeName(clusterName, 1, 2)
		for name, ip := range map[string]string{
			node00: "10.0.0.1", node01: "10.0.0.2", node02: "10.0.0.3",
			node10: "10.0.1.1", node11: "10.0.1.2", node12: "10.0.1.3",
		} {
			setPodIP(name, ip)
		}

		By("losing " + node00 + " and lowering replicasPerShard while shard 0's primary is node-index 2")
		Expect(k8sClient.Delete(testCtx, &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: node00, Namespace: "default"},
		})).To(Succeed())
		cluster.Spec.ReplicasPerShard = new(int32(1))
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-0",
					PrimaryId: "node-02",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 8191}},
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.2", Id: "node-01", Flags: valkey.FlagSlave},
						{Address: "10.0.0.3", Id: "node-02", Flags: valkey.FlagMaster},
					},
				},
				{
					Id:        "shard-1",
					PrimaryId: "node-10",
					Slots:     []valkey.SlotsRange{{Start: 8192, End: 16383}},
					Nodes: []*valkey.NodeState{
						{Address: "10.0.1.1", Id: "node-10", Flags: valkey.FlagMaster},
						{Address: "10.0.1.2", Id: "node-11", Flags: valkey.FlagSlave},
						{Address: "10.0.1.3", Id: "node-12", Flags: valkey.FlagSlave},
					},
				},
			},
		}

		By("reconciling: the primary is known, so shard 0 is not skipped")
		// Scale-in waits for a synced replica on an in-spec node-index before
		// it fails over node-index 2, so the roll must still create node-index 0.
		_, err := reconcileNodesWithState(state)
		Expect(stderrors.Is(err, errShardRollSkipped)).To(BeFalse(), "got %v", err)
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: node00, Namespace: "default"},
			&valkeyiov1alpha1.ValkeyNode{})).To(Succeed())
	})

	It("reports a skipped shard roll as errShardRollSkipped, not a requeue", func() {
		By("creating all nodes, marking them ready and publishing pod IPs")
		createAllNodes()
		setPodIP(node00, "10.0.0.1")
		setPodIP(node01, "10.0.0.2")
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")

		By("building a topology where shard 0 has no live primary and shard 1 is healthy")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-0",
					PrimaryId: "",
					Slots:     nil,
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.2", Id: "node-1", Flags: valkey.FlagSlave},
					},
				},
				{
					Id:        "shard-1",
					PrimaryId: "node-2",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes: []*valkey.NodeState{
						{Address: "10.0.1.1", Id: "node-2", Flags: valkey.FlagMaster},
						{Address: "10.0.1.2", Id: "node-3", Flags: valkey.FlagSlave},
					},
				},
			},
		}

		By("reconciling with the spec unchanged, so no node needs rolling")
		// The skip is reported as errShardRollSkipped rather than a plain
		// requeue: Reconcile needs to continue to the steps that make shard 0's
		// primary identifiable again. Returning requeue here would abort it, and
		// shard 0 would stay unidentifiable forever. A pending roll returns
		// requeue first, so this is only observable when nothing rolls.
		requeue, err := reconcileNodesWithState(state)
		Expect(stderrors.Is(err, errShardRollSkipped)).To(BeTrue(),
			"expected errShardRollSkipped, got %v (requeue=%v)", err, requeue)
		Expect(requeue).To(BeFalse())
	})

	It("does not roll a shard whose pods were all dropped while its primary's own table lists slots", func() {
		By("creating all nodes, marking them ready and publishing pod IPs")
		createAllNodes()
		setPodIP(node00, "10.0.0.1")
		setPodIP(node01, "10.0.0.2")
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")

		By("dropping shard 0's pods after failover promoted node index 1")
		// Neither pod is in the topology. The promoted primary's own table came
		// back before its CLUSTER INFO failed, so the shard is serving.
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-1",
					PrimaryId: "node-2",
					Slots:     []valkey.SlotsRange{{Start: 8192, End: 16383}},
					Nodes: []*valkey.NodeState{
						{Address: "10.0.1.1", Id: "node-2", Flags: valkey.FlagMaster},
						{Address: "10.0.1.2", Id: "node-3", Flags: valkey.FlagSlave},
					},
				},
			},
		}
		state.NoteIncompleteForTesting("10.0.0.2", "promoted", "CLUSTER INFO", valkey.SlotsRange{Start: 0, End: 8191})
		state.NoteIncompleteForTesting("10.0.0.1", "demoted", "CLUSTER INFO")

		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)
		shard0RVs := map[string]string{
			node00: getResourceVersion(node00),
			node01: getResourceVersion(node01),
		}

		By("rolling the readable shard and leaving the dropped one alone")
		requeue, err := reconcileNodesWithState(state)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node11)).To(Equal(newImage))
		for name, rv := range shard0RVs {
			Expect(getResourceVersion(name)).To(Equal(rv),
				"%s must not be rolled while its shard's pods are dropped from the scrape", name)
			Expect(getImage(name)).NotTo(Equal(newImage), name)
		}
	})

	It("does not roll a shard whose pods all failed CLUSTER NODES while a peer lists its slots", func() {
		By("creating all nodes, marking them ready and publishing pod IPs")
		createAllNodes()
		setPodIP(node00, "10.0.0.1")
		setPodIP(node01, "10.0.0.2")
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")

		By("dropping both of shard 0's pods before either returned its own table")
		// Failover promoted node index 1. Shard 1's table still lists it with
		// 0-8191, which is all that says shard 0 is serving.
		peer := &valkey.NodeState{Address: "10.0.1.1", Id: "node-2", Flags: valkey.FlagMaster}
		peer.SetClusterNodesForTesting("node-2 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 8192-16383\n" +
			"promoted 10.0.0.2:6379@16379 master - 0 0 3 connected 0-8191\n" +
			"demoted 10.0.0.1:6379@16379 slave promoted 0 0 3 connected\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-1",
					PrimaryId: "node-2",
					Slots:     []valkey.SlotsRange{{Start: 8192, End: 16383}},
					Nodes: []*valkey.NodeState{
						peer,
						{Address: "10.0.1.2", Id: "node-3", Flags: valkey.FlagSlave},
					},
				},
			},
		}
		state.NoteIncompleteForTesting("10.0.0.2", "promoted", "CLUSTER NODES")
		state.NoteIncompleteForTesting("10.0.0.1", "demoted", "CLUSTER NODES")

		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)
		shard0RVs := map[string]string{
			node00: getResourceVersion(node00),
			node01: getResourceVersion(node01),
		}

		By("rolling the readable shard and leaving the dropped one alone")
		requeue, err := reconcileNodesWithState(state)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node11)).To(Equal(newImage))
		for name, rv := range shard0RVs {
			Expect(getResourceVersion(name)).To(Equal(rv),
				"%s must not be rolled while a peer still lists its shard's slots", name)
			Expect(getImage(name)).NotTo(Equal(newImage), name)
		}
	})

	It("does not roll a shard whose pods all refuse CLUSTER MYID while a peer lists the primary's slots at its address", func() {
		By("creating all nodes, marking them ready and publishing pod IPs")
		createAllNodes()
		setPodIP(node00, "10.0.0.1")
		setPodIP(node01, "10.0.0.2")
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")

		By("both of shard 0's pods replying to CLUSTER MYID with an error, so neither gives an id")
		// Failover promoted node index 1. Shard 1's table lists the primary at
		// its pod address with 0-8191, and nothing marks it failed.
		peer := &valkey.NodeState{Address: "10.0.1.1", Id: "node-2", Flags: valkey.FlagMaster}
		peer.SetClusterNodesForTesting("node-2 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 8192-16383\n" +
			"promoted 10.0.0.2:6379@16379 master - 0 0 3 connected 0-8191\n" +
			"demoted 10.0.0.1:6379@16379 slave promoted 0 0 3 connected\n")
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-1",
					PrimaryId: "node-2",
					Slots:     []valkey.SlotsRange{{Start: 8192, End: 16383}},
					Nodes: []*valkey.NodeState{
						peer,
						{Address: "10.0.1.2", Id: "node-3", Flags: valkey.FlagSlave},
					},
				},
			},
		}
		state.NoteIncompleteForTesting("10.0.0.2", "", "CLUSTER MYID")
		state.NoteIncompleteForTesting("10.0.0.1", "", "CLUSTER MYID")

		const newImage = "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)
		shard0RVs := map[string]string{
			node00: getResourceVersion(node00),
			node01: getResourceVersion(node01),
		}

		By("rolling the readable shard and leaving the one that refused CLUSTER MYID alone")
		requeue, err := reconcileNodesWithState(state)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node11)).To(Equal(newImage))
		for name, rv := range shard0RVs {
			Expect(getResourceVersion(name)).To(Equal(rv),
				"%s must not be rolled while a peer lists a primary with slots at its shard's address", name)
			Expect(getImage(name)).NotTo(Equal(newImage), name)
		}
	})

	DescribeTable("rolls a shard whose only primary cannot be dialled or is failed while a peer still lists its slots",
		func(answered, failed, flags string) {
			By("creating one node per shard, marking them ready and publishing pod IPs")
			cluster.Spec.ReplicasPerShard = new(int32(0))
			createAllNodes()
			setPodIP(node00, "10.0.0.1")
			setPodIP(node10, "10.0.1.1")

			By("dropping shard 0's primary, which keeps its pod IP and its slots in shard 1's table")
			peer := &valkey.NodeState{Address: "10.0.1.1", Id: "node-2", Flags: valkey.FlagMaster}
			peer.SetClusterNodesForTesting("node-2 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 8192-16383\n" +
				"node-0 10.0.0.1:6379@16379 " + flags + " - 0 0 1 connected 0-8191\n")
			state := &valkey.ClusterState{
				Shards: []*valkey.ShardState{
					{
						Id:        "shard-1",
						PrimaryId: "node-2",
						Slots:     []valkey.SlotsRange{{Start: 8192, End: 16383}},
						Nodes:     []*valkey.NodeState{peer},
					},
				},
			}
			state.NoteIncompleteForTesting("10.0.0.1", answered, failed)

			By("changing the spec, as raising a memory limit to stop the crash would")
			const newImage = "valkey/valkey:9.1.0"
			cluster.Spec.Image = new(newImage)
			requeue, err := reconcileNodesWithState(state)
			Expect(err).NotTo(HaveOccurred())
			Expect(requeue).To(BeTrue())
			Expect(getImage(node00)).To(Equal(newImage),
				"a primary that is down is not serving, so it must not hold its shard's roll")
		},
		Entry("it cannot be dialled and its peers mark it failed", "", "connection", "master,fail"),
		Entry("it cannot be dialled", "", "connection", "master"),
		Entry("it answered CLUSTER MYID but its peers mark it failed", "node-0", "CLUSTER NODES", "master,fail"),
		Entry("it refused CLUSTER MYID and its peers mark it failed", "", "CLUSTER MYID", "master,fail"),
	)

	// #596: before the fix, each pass trusted whichever claimant it scraped
	// last, so a roll could restart the serving primary, or both nodes.
	DescribeTable("rolls a shard whose cut-off primary still claims its slots one node at a time, serving primary last",
		func(isolatedIndex int, isolatedScrapedLastFirst bool) {
			By("creating all nodes, marking them ready and publishing pod IPs")
			createAllNodes()
			setPodIP(node00, "10.0.0.1")
			setPodIP(node01, "10.0.0.2")
			setPodIP(node10, "10.0.1.1")
			setPodIP(node11, "10.0.1.2")
			isolated := []string{"10.0.0.1", "10.0.0.2"}[isolatedIndex]
			promoted := otherShard0Address(isolated)
			isolatedNode := valkeyNodeName(clusterName, 0, isolatedIndex)
			servingNode := valkeyNodeName(clusterName, 0, 1-isolatedIndex)

			var failedOverAtImage []string
			orig := proactiveFailoverFn
			proactiveFailoverFn = func(context.Context, events.EventRecorder, *valkeyiov1alpha1.ValkeyCluster, *valkey.ShardState, []*valkey.NodeState) error {
				failedOverAtImage = append(failedOverAtImage, getImage(servingNode))
				return nil
			}
			DeferCleanup(func() { proactiveFailoverFn = orig })

			ctrl := gomock.NewController(GinkgoT())
			split := rivalPrimariesReplies(isolated, promoted)
			first, second := addressesEndingWith(promoted), addressesEndingWith(isolated)
			if isolatedScrapedLastFirst {
				first, second = second, first
			}
			const oldImage, newImage = "valkey/valkey:9.0.0", "valkey/valkey:9.1.0"
			cluster.Spec.Image = new(newImage)

			By("rolling the cut-off primary first; it serves nothing, so it needs no failover")
			requeue, err := reconcileNodesWithState(scrapeWith(ctrl, split, first))
			Expect(err).NotTo(HaveOccurred())
			Expect(requeue).To(BeTrue())
			Expect(getImage(servingNode)).To(Equal(oldImage), "the serving primary must not roll without a failover")
			Expect(getImage(isolatedNode)).To(Equal(newImage))

			By("holding the shard on a pass that scrapes in the other order before the rolled pod restarts")
			requeue, err = reconcileNodesWithState(scrapeWith(ctrl, split, second))
			Expect(err).NotTo(HaveOccurred())
			Expect(requeue).To(BeTrue())
			Expect(getImage(servingNode)).To(Equal(oldImage), "a second node of the shard must not roll while the first is mid-roll")
			Expect(failedOverAtImage).To(BeEmpty(), "neither claimant is a synced replica to fail over to")

			By("failing over to the restarted pod once it has synced, then rolling the old serving primary")
			setReady(isolatedNode)
			requeue, err = reconcileNodesWithState(scrapeWith(ctrl, rolledIsolatedReplies(isolated, promoted), second))
			Expect(err).NotTo(HaveOccurred())
			Expect(requeue).To(BeTrue())
			Expect(failedOverAtImage).To(Equal([]string{oldImage}), "the failover must run once, before the serving primary's update")
			Expect(getImage(servingNode)).To(Equal(newImage))
		},
		Entry("cut-off primary at node-index 0, scraped last on the first pass", 0, true),
		Entry("cut-off primary at node-index 0, scraped last on the second pass", 0, false),
		Entry("cut-off primary at node-index 1, scraped last on the first pass", 1, true),
		Entry("cut-off primary at node-index 1, scraped last on the second pass", 1, false),
	)

	It("holds the roll of a shard whose claimants tie on config epoch, and rolls the next shard", func() {
		By("creating all nodes, marking them ready and publishing pod IPs")
		createAllNodes()
		setPodIP(node00, "10.0.0.1")
		setPodIP(node01, "10.0.0.2")
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")
		failovers, restore := stubFailoverCounter()
		DeferCleanup(restore)
		const oldImage, newImage = "valkey/valkey:9.0.0", "valkey/valkey:9.1.0"
		cluster.Spec.Image = new(newImage)

		requeue, err := reconcileNodesWithState(scrapeWith(gomock.NewController(GinkgoT()),
			tiedPrimariesReplies("10.0.0.1", "10.0.0.2"), addressesEndingWith("10.0.0.1")))
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeTrue())
		Expect(getImage(node00)).To(Equal(oldImage))
		Expect(getImage(node01)).To(Equal(oldImage))
		Expect(getImage(node11)).To(Equal(newImage), "shard 1 rolls while shard 0 waits")
		Expect(*failovers).To(BeZero())
	})

	It("reports a tie on config epoch as errSlotOwnershipConflict, not a requeue", func() {
		By("creating all nodes, marking them ready and publishing pod IPs")
		createAllNodes()
		setPodIP(node00, "10.0.0.1")
		setPodIP(node01, "10.0.0.2")
		setPodIP(node10, "10.0.1.1")
		setPodIP(node11, "10.0.1.2")

		requeue, err := reconcileNodesWithState(scrapeWith(gomock.NewController(GinkgoT()),
			tiedPrimariesReplies("10.0.0.1", "10.0.0.2"), addressesEndingWith("10.0.0.1")))
		Expect(stderrors.Is(err, errSlotOwnershipConflict)).To(BeTrue(), "got %v", err)
		// Reconcile carries on through the later steps as for any skipped roll.
		Expect(stderrors.Is(err, errShardRollSkipped)).To(BeTrue())
		Expect(requeue).To(BeFalse())
	})
})

var _ = Describe("reconcileValkeyNode", func() {
	const clusterName = "single-node-reconcile-test"

	var (
		r            *ValkeyClusterReconciler
		fakeRecorder *events.FakeRecorder
		cluster      *valkeyiov1alpha1.ValkeyCluster
		testCtx      context.Context
	)

	const (
		shardIndex = 0
		nodeIndex  = 0
	)

	BeforeEach(func() {
		testCtx = context.Background()
		fakeRecorder = events.NewFakeRecorder(100)
		r = &ValkeyClusterReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  fakeRecorder,
		}
		cluster = &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: new(int32(0)),
				Image:            new("valkey/valkey:9.0.0"),
				WorkloadType:     new(valkeyiov1alpha1.WorkloadTypeStatefulSet),
			},
		}
		Expect(k8sClient.Create(testCtx, cluster)).To(Succeed())
	})

	AfterEach(func() {
		nodeName := valkeyNodeName(clusterName, shardIndex, nodeIndex)
		node := &valkeyiov1alpha1.ValkeyNode{}
		if err := k8sClient.Get(testCtx, types.NamespacedName{Name: nodeName, Namespace: "default"}, node); err == nil {
			Expect(client.IgnoreNotFound(k8sClient.Delete(testCtx, node))).To(Succeed())
		}
		Expect(k8sClient.Delete(testCtx, cluster)).To(Succeed())
	})

	markReady := func(ready bool) {
		GinkgoHelper()
		nodeName := valkeyNodeName(clusterName, shardIndex, nodeIndex)
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: nodeName, Namespace: "default"}, node)).To(Succeed())
		setNodeReady(node, ready)
		node.Status.ObservedGeneration = node.Generation
		Expect(k8sClient.Status().Update(testCtx, node)).To(Succeed())
	}

	It("creates the ValkeyNode and emits ValkeyNodeCreated event", func() {
		result, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeCreated))

		evts := collectEvents(fakeRecorder)
		Expect(filterEvents(evts, "ValkeyNodeCreated")).To(HaveLen(1))
		Expect(evts).To(ContainElement(MatchRegexp(`Created ValkeyNode for shard \d+ node \d+`)))
	})

	It("updates the ValkeyNode spec, emits ValkeyNodeUpdated event, and signals requeue", func() {
		_, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		collectEvents(fakeRecorder) // drain creation event

		cluster.Spec.Image = new("valkey/valkey:9.1.0")
		result, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeRequeued))

		evts := collectEvents(fakeRecorder)
		Expect(filterEvents(evts, "ValkeyNodeUpdated")).To(HaveLen(1))
	})

	It("signals requeue when node is unchanged but not yet ready", func() {
		_, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		collectEvents(fakeRecorder) // drain creation event

		// The Ready condition is absent after creation, so the node is not ready.
		result, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeRequeued))
	})

	It("does not requeue when node is unchanged and ready", func() {
		_, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		collectEvents(fakeRecorder) // drain creation event

		markReady(true)

		result, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeUnchanged))
	})

	It("requeues when status.ready is true and the Ready condition is false", func() {
		_, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		collectEvents(fakeRecorder)

		nodeName := valkeyNodeName(clusterName, shardIndex, nodeIndex)
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: nodeName, Namespace: "default"}, node)).To(Succeed())
		node.Status.ObservedGeneration = node.Generation
		setDeprecatedReady(&node.Status, true)
		meta.SetStatusCondition(&node.Status.Conditions, readyCondition(metav1.ConditionFalse))
		Expect(k8sClient.Status().Update(testCtx, node)).To(Succeed())

		result, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeRequeued))
	})

	It("does not requeue when the Ready condition is true and status.ready is false", func() {
		_, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		collectEvents(fakeRecorder)

		nodeName := valkeyNodeName(clusterName, shardIndex, nodeIndex)
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: nodeName, Namespace: "default"}, node)).To(Succeed())
		node.Status.ObservedGeneration = node.Generation
		setNodeReady(node, true)
		setDeprecatedReady(&node.Status, false)
		Expect(k8sClient.Status().Update(testCtx, node)).To(Succeed())

		result, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeUnchanged))
	})

	It("signals requeue when node is unchanged but ObservedGeneration is stale", func() {
		// Create the node
		_, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())

		// Mark ready but leave ObservedGeneration at 0
		// (simulates ValkeyNode controller hasn't processed yet)
		nodeName := valkeyNodeName(clusterName, shardIndex, nodeIndex)
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: nodeName, Namespace: "default"}, node)).To(Succeed())
		setNodeReady(node, true)
		// deliberately NOT setting ObservedGeneration
		Expect(k8sClient.Status().Update(testCtx, node)).To(Succeed())

		// Because ObservedGeneration > 0 guard: newly created node with
		// ObservedGeneration=0 falls through to the Ready check, which
		// passes (Ready=true). No requeue.
		result, err := r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeUnchanged))

		// Now simulate the ValkeyNode controller having processed once
		// (ObservedGeneration=1), then a spec change bumps Generation to 2.
		// We fake this by setting ObservedGeneration=1 while Generation is
		// already 1, then updating the cluster spec to trigger an update.
		node = &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(testCtx, types.NamespacedName{Name: nodeName, Namespace: "default"}, node)).To(Succeed())
		node.Status.ObservedGeneration = node.Generation
		Expect(k8sClient.Status().Update(testCtx, node)).To(Succeed())

		// Change cluster spec to trigger an update on next reconcile
		cluster.Spec.Image = new("valkey/valkey:9.1.0")
		result, err = r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeRequeued), "should requeue after updating node")

		// Next reconcile: spec matches (OperationResultNone), but
		// Generation (2) != ObservedGeneration (1) — must requeue.
		result, err = r.reconcileValkeyNode(testCtx, cluster, shardIndex, nodeIndex, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeRequeued), "should requeue while ObservedGeneration is stale")
	})
})

var _ = Describe("buildClusterValkeyNode config passthrough", Label("liveconfig"), func() {
	It("copies cluster Spec.Config into the built ValkeyNode spec", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default"},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: new(int32(0)),
				Config:           map[string]string{"maxmemory-policy": "allkeys-lru"},
			},
		}
		node := buildClusterValkeyNode(cluster, 0, 0)
		Expect(node.Spec.Config).To(Equal(map[string]string{"maxmemory-policy": "allkeys-lru"}))
	})
})

var _ = Describe("buildClusterValkeyNode scheduling passthrough", func() {
	It("copies cluster Spec.PriorityClassName into the built ValkeyNode spec", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default"},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: new(int32(0)),
				Scheduling: &valkeyiov1alpha1.SchedulingSpec{
					PriorityClassName: new("high-priority"),
				},
			},
		}
		node := buildClusterValkeyNode(cluster, 0, 0)
		Expect(node.Spec.PriorityClassName).To(Equal("high-priority"))
	})

	It("leaves PriorityClassName empty when the cluster does not set it", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default"},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: new(int32(0)),
			},
		}
		node := buildClusterValkeyNode(cluster, 0, 0)
		Expect(node.Spec.PriorityClassName).To(BeEmpty())
	})
})

// countingStatusClient counts status writes on ValkeyClusters, so a test can
// assert how many a reconcile issues.
type countingStatusClient struct {
	client.Client
	writes *int
}

func (c countingStatusClient) Status() client.SubResourceWriter {
	return countingStatusWriter{SubResourceWriter: c.Client.Status(), writes: c.writes}
}

type countingStatusWriter struct {
	client.SubResourceWriter
	writes *int
}

func (w countingStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if _, isCluster := obj.(*valkeyiov1alpha1.ValkeyCluster); isCluster {
		*w.writes++
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

func (w countingStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if _, isCluster := obj.(*valkeyiov1alpha1.ValkeyCluster); isCluster {
		*w.writes++
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}
