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
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	vclient "github.com/valkey-io/valkey-go"
	vmock "github.com/valkey-io/valkey-go/mock"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	testutils "github.com/valkey-io/valkey-operator/test/utils"
)

// rackTerm keeps a shard's members on different racks, as in the
// podAntiAffinity recipe in docs/valkeycluster.md.
func rackTerm(cluster string) corev1.PodAffinityTerm {
	return corev1.PodAffinityTerm{
		TopologyKey:    "topology.example.com/rack",
		LabelSelector:  &metav1.LabelSelector{MatchLabels: map[string]string{LabelCluster: cluster}},
		MatchLabelKeys: []string{LabelShardIndex},
	}
}

func hasRequiredAntiAffinity(node *valkeyiov1alpha1.ValkeyNode) bool {
	a := node.Spec.Affinity
	return a != nil && a.PodAntiAffinity != nil && len(a.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0
}

// unschedulableRollFixture runs full reconciles of a cluster with three
// members per shard and a required rack term against a scrape the spec sets.
// Each Valkey client it hands out records the commands it gets and answers OK,
// or an empty list to CLUSTER GETSLOTMIGRATIONS.
type unschedulableRollFixture struct {
	name    string
	key     types.NamespacedName
	r       *ValkeyClusterReconciler
	mock    *gomock.Controller
	scraped *valkey.ClusterState
	calls   []string
	term    corev1.PodAffinityTerm // the required term relax switches to its preferred form
}

func newUnschedulableRollFixture(ctx context.Context, name string, shards int32) *unschedulableRollFixture {
	GinkgoHelper()
	f := &unschedulableRollFixture{name: name, key: types.NamespacedName{Name: name, Namespace: "default"}, scraped: &valkey.ClusterState{}, term: rackTerm(name)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           shards,
			ReplicasPerShard: new(int32(2)),
			WorkloadType:     new(valkeyiov1alpha1.WorkloadTypeStatefulSet),
			Scheduling: &valkeyiov1alpha1.SchedulingSpec{Affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{rackTerm(name)},
			}}},
		},
	}
	Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
	DeferCleanup(func() {
		nodes := &valkeyiov1alpha1.ValkeyNodeList{}
		_ = k8sClient.List(ctx, nodes, client.InNamespace("default"), client.MatchingLabels{LabelCluster: name})
		for i := range nodes.Items {
			_ = k8sClient.Delete(ctx, &nodes.Items[i])
		}
		pods := &corev1.PodList{}
		_ = k8sClient.List(ctx, pods, client.InNamespace("default"), client.MatchingLabels{LabelCluster: name})
		for i := range pods.Items {
			_ = k8sClient.Delete(ctx, &pods.Items[i], client.GracePeriodSeconds(0))
		}
		_ = k8sClient.Delete(ctx, cluster)
	})
	f.mock = gomock.NewController(GinkgoT())
	f.r = &ValkeyClusterReconciler{
		Client:        k8sClient,
		APIReader:     k8sClient,
		Scheme:        k8sClient.Scheme(),
		Recorder:      events.NewFakeRecorder(200),
		ValkeyClients: testValkeyClients(k8sClient),
		clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			return f.scraped
		},
	}
	return f
}

func (f *unschedulableRollFixture) reconcile(ctx context.Context) {
	GinkgoHelper()
	_, err := f.r.Reconcile(ctx, reconcile.Request{NamespacedName: f.key})
	Expect(err).NotTo(HaveOccurred())
}

// require replaces the cluster's required anti-affinity terms with terms, the
// first of which relax switches to its preferred form. Called before the
// first reconcile, the members start with them.
func (f *unschedulableRollFixture) require(ctx context.Context, terms ...corev1.PodAffinityTerm) {
	GinkgoHelper()
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
	cluster.Spec.Scheduling.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: terms,
	}}
	Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
	f.term = terms[0]
}

// relax switches the required term to its preferred form.
func (f *unschedulableRollFixture) relax(ctx context.Context) {
	GinkgoHelper()
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
	cluster.Spec.Scheduling.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{Weight: 100, PodAffinityTerm: f.term}},
	}}
	Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
}

func (f *unschedulableRollFixture) node(ctx context.Context, shard, index int) *valkeyiov1alpha1.ValkeyNode {
	GinkgoHelper()
	n := &valkeyiov1alpha1.ValkeyNode{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: valkeyNodeName(f.name, shard, index), Namespace: "default"}, n)).To(Succeed())
	return n
}

// whyHeld returns why the walk holds member index of shard 0, which holds
// data, past the shard's unschedulable member, or nil when it may roll.
func (f *unschedulableRollFixture) whyHeld(ctx context.Context, index int) error {
	GinkgoHelper()
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
	return f.r.replicaMayRollPastUnschedulable(ctx, cluster, 0, f.node(ctx, 0, index), buildClusterValkeyNode(cluster, 0, index), f.scraped)
}

// generations returns each member's metadata.generation, which moves only
// when the cluster controller writes its spec.
func (f *unschedulableRollFixture) generations(ctx context.Context) map[string]int64 {
	GinkgoHelper()
	nodes := &valkeyiov1alpha1.ValkeyNodeList{}
	Expect(k8sClient.List(ctx, nodes, client.InNamespace("default"), client.MatchingLabels{LabelCluster: f.name})).To(Succeed())
	out := make(map[string]int64, len(nodes.Items))
	for _, n := range nodes.Items {
		out[n.Name] = n.Generation
	}
	return out
}

// setStatus writes what the ValkeyNode controller reports for the member's pod.
// A member with a pod IP gets a pod running at that IP with its containers
// ready; one without keeps the pod it has.
func (f *unschedulableRollFixture) setStatus(ctx context.Context, shard, index int, ready bool, ip string) {
	GinkgoHelper()
	n := f.node(ctx, shard, index)
	setNodeReady(n, ready)
	n.Status.PodIP = ip
	n.Status.PodName = valkeyNodeResourceName(n) + "-0"
	n.Status.ObservedGeneration = n.Generation
	Expect(k8sClient.Status().Update(ctx, n)).To(Succeed())
	if ip != "" {
		runningPod(ctx, n, ip)
	}
}

// podOf returns the node's pod.
func podOf(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) *corev1.Pod {
	GinkgoHelper()
	pod := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: valkeyNodeResourceName(node) + "-0", Namespace: node.Namespace}, pod)).To(Succeed())
	return pod
}

// pendingPod replaces the node's pod with one the scheduler has not tried yet.
func pendingPod(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) *corev1.Pod {
	GinkgoHelper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(node) + "-0", Namespace: node.Namespace, Labels: valkeyNodeLabels(node)},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: DefaultImage}}},
	}
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))).To(Succeed())
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	return pod
}

// runningPod replaces the node's pod with one running at ip with its
// containers ready, which is what the ValkeyNode Ready condition follows.
func runningPod(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, ip string) {
	GinkgoHelper()
	pod := pendingPod(ctx, node)
	pod.Status.Phase = corev1.PodRunning
	pod.Status.PodIP = ip
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

func failScheduling(ctx context.Context, pod *corev1.Pod) {
	GinkgoHelper()
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
		Message: "0/5 nodes are available: 1 node(s) had untolerated taint(s), 4 node(s) didn't satisfy existing pods anti-affinity rules.",
	}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

func (f *unschedulableRollFixture) condition(ctx context.Context, condType string) *metav1.Condition {
	GinkgoHelper()
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
	return testutils.FindCondition(cluster.Status.Conditions, condType)
}

func (f *unschedulableRollFixture) client(who string) *vmock.Client {
	c := vmock.NewClient(f.mock)
	answer := func(cmd vclient.Completed) vclient.ValkeyResult {
		line := strings.Join(cmd.Commands(), " ")
		f.calls = append(f.calls, who+": "+line)
		if line == "CLUSTER GETSLOTMIGRATIONS" {
			return vmock.Result(vmock.ValkeyArray())
		}
		return vmock.Result(vmock.ValkeyString("OK"))
	}
	c.EXPECT().Do(gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(func(_ context.Context, cmd vclient.Completed) vclient.ValkeyResult {
		return answer(cmd)
	})
	c.EXPECT().DoMulti(gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(func(_ context.Context, cmds ...vclient.Completed) []vclient.ValkeyResult {
		results := make([]vclient.ValkeyResult, 0, len(cmds))
		for _, cmd := range cmds {
			results = append(results, answer(cmd))
		}
		return results
	})
	return c
}

// shard is a scraped shard led by a primary that owns slots.
func (f *unschedulableRollFixture) shard(id, primaryIP, who string, slots valkey.SlotsRange, replicas ...*valkey.NodeState) *valkey.ShardState {
	primary := &valkey.NodeState{Address: primaryIP, Port: DefaultPort, Id: "p-" + who, Flags: valkey.FlagMaster, Client: f.client(who)}
	return &valkey.ShardState{Id: id, PrimaryId: primary.Id, Slots: []valkey.SlotsRange{slots}, Nodes: append([]*valkey.NodeState{primary}, replicas...)}
}

func (f *unschedulableRollFixture) syncedReplica(ip, who string) *valkey.NodeState {
	return &valkey.NodeState{Address: ip, Port: DefaultPort, Id: "r-" + who, Flags: valkey.FlagSlave, Client: f.client(who),
		Info: map[string]string{"master_link_status": "up"}}
}

// pending is a scraped primary without slots: one that has not joined when it
// knows only itself, or one not yet attached as a replica.
func (f *unschedulableRollFixture) pending(ip, who string, knownNodes int) *valkey.NodeState {
	return &valkey.NodeState{Address: ip, Port: DefaultPort, Id: "n-" + who, Flags: valkey.FlagMaster, Client: f.client(who),
		ClusterInfo: map[string]string{"cluster_known_nodes": strconv.Itoa(knownNodes)}}
}

// laggingCache answers Gets of the ValkeyNodes and pods it holds, and Lists of
// ValkeyNodes, with its copies of them, as a cache that has not yet seen their
// latest state would. With noStatefulSets it finds no StatefulSet, as if each
// had just been recreated. Everything else goes to the API server.
type laggingCache struct {
	client.Client
	nodes          map[types.NamespacedName]*valkeyiov1alpha1.ValkeyNode
	pods           map[types.NamespacedName]*corev1.Pod
	noStatefulSets bool
}

func (c laggingCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch o := obj.(type) {
	case *valkeyiov1alpha1.ValkeyNode:
		if old, ok := c.nodes[key]; ok {
			old.DeepCopyInto(o)
			return nil
		}
	case *corev1.Pod:
		if old, ok := c.pods[key]; ok {
			old.DeepCopyInto(o)
			return nil
		}
	case *appsv1.StatefulSet:
		if c.noStatefulSets {
			return apierrors.NewNotFound(appsv1.Resource("statefulsets"), key.Name)
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c laggingCache) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if nodes, ok := list.(*valkeyiov1alpha1.ValkeyNodeList); ok {
		for i := range nodes.Items {
			if old, ok := c.nodes[client.ObjectKeyFromObject(&nodes.Items[i])]; ok {
				old.DeepCopyInto(&nodes.Items[i])
			}
		}
	}
	return nil
}

var _ = Describe("Rolling a shard past a member whose pod cannot be scheduled", func() {
	ctx := context.Background()
	allSlots := valkey.SlotsRange{Start: 0, End: 16383}

	It("rolls a member that never joined, leaves the primary, and joins the pods once they schedule", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-past", 1)
		f.reconcile(ctx)

		By("0-1 is the primary; 0-0 and 0-2 run but are not in the shard")
		f.setStatus(ctx, 0, 0, true, "10.0.1.10")
		f.setStatus(ctx, 0, 1, true, "10.0.1.11")
		f.setStatus(ctx, 0, 2, true, "10.0.1.12")
		s0 := f.shard("s0", "10.0.1.11", "0-1", allSlots)
		f.scraped = &valkey.ClusterState{
			Shards:       []*valkey.ShardState{s0},
			PendingNodes: []*valkey.NodeState{f.pending("10.0.1.10", "0-0", 3), f.pending("10.0.1.12", "0-2", 1)},
		}

		By("switching to the preferred form, which rolls 0-0 first")
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())
		primaryGeneration := f.node(ctx, 0, 1).Generation

		By("0-0's new pod cannot be scheduled while 0-1 and 0-2 carry the required term: 0-2 holds no data, so it rolls")
		pod := pendingPod(ctx, f.node(ctx, 0, 0))
		failScheduling(ctx, pod)
		f.setStatus(ctx, 0, 0, false, "")
		f.scraped = &valkey.ClusterState{
			Shards:       []*valkey.ShardState{s0},
			PendingNodes: []*valkey.NodeState{f.pending("10.0.1.12", "0-2", 1)},
		}
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeFalse())
		Expect(f.node(ctx, 0, 1).Generation).To(Equal(primaryGeneration), "the primary holds data")
		Expect(f.calls).To(ContainElement("0-2: CLUSTER MEET 10.0.1.11 6379"), "the phases after the walk still run")

		By("with nothing left to join, the pass ends at the unschedulable pod")
		f.setStatus(ctx, 0, 2, false, "")
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{s0}}
		f.reconcile(ctx)
		Expect(f.node(ctx, 0, 1).Generation).To(Equal(primaryGeneration))
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))

		By("once both pods schedule, the primary's roll waits for a synced replica as usual")
		Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		f.setStatus(ctx, 0, 0, true, "10.0.1.20")
		f.setStatus(ctx, 0, 2, true, "10.0.1.22")
		f.scraped = &valkey.ClusterState{
			Shards:       []*valkey.ShardState{s0},
			PendingNodes: []*valkey.NodeState{f.pending("10.0.1.20", "new 0-0", 1), f.pending("10.0.1.22", "new 0-2", 1)},
		}
		f.calls = nil
		f.reconcile(ctx)
		Expect(f.node(ctx, 0, 1).Generation).To(Equal(primaryGeneration))
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionProgressing).Message).To(ContainSubstring("the shard has no synced replica to fail over to"))
		Expect(f.calls).To(ContainElements("new 0-0: CLUSTER MEET 10.0.1.11 6379", "new 0-2: CLUSTER MEET 10.0.1.11 6379"))
	})

	It("attaches a replica waiting for CLUSTER REPLICATE while another member is unschedulable", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-attach", 1)
		f.reconcile(ctx)
		f.setStatus(ctx, 0, 0, true, "10.0.2.10")
		f.setStatus(ctx, 0, 1, true, "10.0.2.11")
		f.setStatus(ctx, 0, 2, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 2)))
		s0 := f.shard("s0", "10.0.2.11", "0-1", allSlots)
		f.scraped = &valkey.ClusterState{
			Shards:       []*valkey.ShardState{s0},
			PendingNodes: []*valkey.NodeState{f.pending("10.0.2.10", "0-0", 3)},
		}
		f.reconcile(ctx)
		Expect(f.calls).To(ContainElement("0-0: CLUSTER REPLICATE p-0-1"))

		By("once 0-0 is a replica, the pass ends at the unschedulable pod")
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.2.11", "0-1", allSlots, f.syncedReplica("10.0.2.10", "0-0")),
		}}
		f.reconcile(ctx)
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionDegraded).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
	})

	It("rolls a synced replica past an unschedulable member, but not the primary or the next shard", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-held", 2)
		f.reconcile(ctx)
		for shard := range 2 {
			for index := range 3 {
				f.setStatus(ctx, shard, index, true, fmt.Sprintf("10.0.3.%d%d", shard+1, index))
			}
		}
		shard0Slots := valkey.SlotsRange{Start: 0, End: 8191}
		s1 := f.shard("s1", "10.0.3.20", "1-0", valkey.SlotsRange{Start: 8192, End: 16383},
			f.syncedReplica("10.0.3.21", "1-1"), f.syncedReplica("10.0.3.22", "1-2"))
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.3.11", "0-1", shard0Slots, f.syncedReplica("10.0.3.10", "0-0"), f.syncedReplica("10.0.3.12", "0-2")),
			s1,
		}}
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())

		By("0-0's new pod cannot be scheduled; 0-2 is a synced replica of the healthy primary 0-1, so it rolls")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		f.setStatus(ctx, 0, 0, false, "")
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.3.11", "0-1", shard0Slots, f.syncedReplica("10.0.3.12", "0-2")),
			s1,
		}}
		expected := f.generations(ctx)
		expected[valkeyNodeName(f.name, 0, 2)]++
		f.reconcile(ctx)
		Expect(f.generations(ctx)).To(Equal(expected))
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeFalse())

		By("while 0-2's new pod starts, nothing else rolls")
		f.setStatus(ctx, 0, 2, false, "")
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{f.shard("s0", "10.0.3.11", "0-1", shard0Slots), s1}}
		for range 2 {
			f.reconcile(ctx)
			Expect(f.generations(ctx)).To(Equal(expected))
			Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
		}
		Expect(f.calls).To(BeEmpty())
	})

	It("rolls a synced replica carrying the required term past an unschedulable member while the primary is healthy", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-replica", 1)
		f.reconcile(ctx)

		By("0-0's rack is gone, so its pod cannot be scheduled; 0-1 is the primary and 0-2 a synced replica")
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		f.setStatus(ctx, 0, 1, true, "10.0.8.11")
		f.setStatus(ctx, 0, 2, true, "10.0.8.12")
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.8.11", "0-1", allSlots, f.syncedReplica("10.0.8.12", "0-2")),
		}}

		By("switching to the preferred form rolls 0-0 first; the required terms of 0-1 and 0-2 still keep its new pod out")
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		f.setStatus(ctx, 0, 0, false, "")
		primaryGeneration := f.node(ctx, 0, 1).Generation

		By("0-2 holds data, but the primary is healthy and no other member is down, so it rolls")
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeFalse())
		Expect(f.node(ctx, 0, 1).Generation).To(Equal(primaryGeneration))
		Expect(f.calls).To(BeEmpty())
	})

	It("rolls the sole synced replica when the unschedulable member comes after it in replica order", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-replica-after", 1)
		f.reconcile(ctx)

		By("0-0 is the primary, 0-1 is the sole synced replica, and 0-2's pod cannot be scheduled")
		f.setStatus(ctx, 0, 0, true, "10.0.9.10")
		f.setStatus(ctx, 0, 1, true, "10.0.9.11")
		f.setStatus(ctx, 0, 2, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 2)))
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.9.10", "0-0", allSlots, f.syncedReplica("10.0.9.11", "0-1")),
		}}
		primaryGeneration := f.node(ctx, 0, 0).Generation

		By("relaxing required anti-affinity rolls 0-1 even though replica order visits 0-1 before unschedulable 0-2")
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 1))).To(BeFalse())
		Expect(f.node(ctx, 0, 0).Generation).To(Equal(primaryGeneration))
		Expect(f.calls).To(BeEmpty())
	})

	It("holds a replica that holds data when its roll keeps every required term, as for a resources change", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-resources", 1)
		f.reconcile(ctx)

		By("0-0 is the primary, and 0-1 and 0-2 synced replicas, all with the required rack term")
		for index := range 3 {
			f.setStatus(ctx, 0, index, true, fmt.Sprintf("10.0.17.1%d", index))
		}
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.17.10", "0-0", allSlots, f.syncedReplica("10.0.17.11", "0-1"), f.syncedReplica("10.0.17.12", "0-2")),
		}}

		By("raising the CPU request rolls 0-1 first, and its new pod cannot be scheduled")
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		cluster.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		f.reconcile(ctx)
		Expect(f.node(ctx, 0, 1).Spec.Resources.Requests.Cpu().String()).To(Equal("2"))
		f.setStatus(ctx, 0, 1, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 1)))
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.17.10", "0-0", allSlots, f.syncedReplica("10.0.17.12", "0-2")),
		}}

		By("0-2's new pod would keep the same term, so rolling it frees no room for 0-1's: 0-2 keeps running, and so does the primary")
		before := f.generations(ctx)
		for range 2 {
			f.reconcile(ctx)
			Expect(f.generations(ctx)).To(Equal(before))
		}
		Expect(f.whyHeld(ctx, 2)).To(MatchError("its roll drops no required pod anti-affinity term of its own shard"))
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
		Expect(f.calls).To(BeEmpty())
	})

	DescribeTable("holds a replica that holds data when the required term its roll drops frees no room for the pod that cannot be scheduled",
		func(name string, term func(cluster string) corev1.PodAffinityTerm, why string) {
			f := newUnschedulableRollFixture(ctx, name, 1)
			f.require(ctx, term(name))
			f.reconcile(ctx)

			By("0-0's pod cannot be scheduled; 0-1 is the primary and 0-2 a synced replica")
			f.setStatus(ctx, 0, 0, false, "")
			failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
			f.setStatus(ctx, 0, 1, true, "10.0.21.11")
			f.setStatus(ctx, 0, 2, true, "10.0.21.12")
			f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
				f.shard("s0", "10.0.21.11", "0-1", allSlots, f.syncedReplica("10.0.21.12", "0-2")),
			}}

			By("switching to the preferred form rolls 0-0 first")
			f.relax(ctx)
			f.reconcile(ctx)
			Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
			f.setStatus(ctx, 0, 0, false, "")

			By("0-2 keeps running, and so does the primary")
			before := f.generations(ctx)
			for range 2 {
				f.reconcile(ctx)
				Expect(f.generations(ctx)).To(Equal(before))
			}
			Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())
			Expect(f.whyHeld(ctx, 2)).To(MatchError(ContainSubstring(why)))
			Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
			Expect(f.calls).To(BeEmpty())
		},
		Entry("one pod of the cluster per node, which the pods of the shards the roll has not reached carry too", "unsched-roll-cluster-wide",
			func(cluster string) corev1.PodAffinityTerm {
				return corev1.PodAffinityTerm{TopologyKey: corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{LabelCluster: cluster}}}
			}, "its roll drops no required pod anti-affinity term of its own shard"),
		Entry("a term that selects another member of the shard, not that pod", "unsched-roll-other-member",
			func(cluster string) corev1.PodAffinityTerm {
				term := rackTerm(cluster)
				term.LabelSelector.MatchLabels[LabelNodeIndex] = "1"
				return term
			}, "no required pod anti-affinity term its roll drops selects pod"),
	)

	It("holds a replica that holds data when its new pod would still carry a required term that selects the pod that cannot be scheduled", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-kept-term", 1)
		host := rackTerm(f.name)
		host.TopologyKey = corev1.LabelHostname
		f.require(ctx, rackTerm(f.name), host)
		f.reconcile(ctx)

		By("0-0's pod cannot be scheduled; 0-1 is the primary and 0-2 a synced replica, all with a rack and a hostname term")
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		f.setStatus(ctx, 0, 1, true, "10.0.22.11")
		f.setStatus(ctx, 0, 2, true, "10.0.22.12")
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.22.11", "0-1", allSlots, f.syncedReplica("10.0.22.12", "0-2")),
		}}

		By("dropping only the hostname term rolls 0-0 first")
		f.require(ctx, rackTerm(f.name))
		f.reconcile(ctx)
		Expect(f.node(ctx, 0, 0).Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution).To(HaveLen(1))
		f.setStatus(ctx, 0, 0, false, "")

		By("0-2's roll drops the hostname term, but its new pod would keep the rack term, which selects 0-0's pod too: 0-2 keeps running, and so does the primary")
		before := f.generations(ctx)
		for range 2 {
			f.reconcile(ctx)
			Expect(f.generations(ctx)).To(Equal(before))
		}
		Expect(f.whyHeld(ctx, 2)).To(MatchError(fmt.Sprintf("its new pod would carry a required pod anti-affinity term that selects pod %s", podOf(ctx, f.node(ctx, 0, 0)).Name)))
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
		Expect(f.calls).To(BeEmpty())

		By("switching the rack term to its preferred form as well lets 0-2 roll once 0-0 has it")
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		f.setStatus(ctx, 0, 0, false, "")
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeFalse())
		Expect(f.node(ctx, 0, 1).Generation).To(Equal(before[valkeyNodeName(f.name, 0, 1)]))
	})

	It("holds a synced replica past an unschedulable member while the cluster has failed the primary", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-failed", 1)
		f.reconcile(ctx)
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		f.setStatus(ctx, 0, 1, true, "10.0.9.11")
		f.setStatus(ctx, 0, 2, true, "10.0.9.12")

		By("0-2's table, like the rest of the cluster's, marks the primary 0-1 as failed")
		replica := f.syncedReplica("10.0.9.12", "0-2")
		replica.SetClusterNodesForTesting("r-0-2 10.0.9.12:6379@16379 myself,slave p-0-1 0 0 1 connected\n" +
			"p-0-1 10.0.9.11:6379@16379 master,fail - 0 0 1 connected 0-16383\n")
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{f.shard("s0", "10.0.9.11", "0-1", allSlots, replica)}}
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		f.setStatus(ctx, 0, 0, false, "")

		By("0-2 is not rolled")
		for range 2 {
			f.reconcile(ctx)
		}
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())
		Expect(f.whyHeld(ctx, 2)).To(MatchError("the cluster has failed the shard's primary"))
		Expect(f.calls).To(BeEmpty())
	})

	It("rolls one replica that holds data at a time, only while no other member is down", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-one", 1)
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		cluster.Spec.ReplicasPerShard = new(int32(3))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		f.reconcile(ctx)

		By("0-0's pod cannot be scheduled; 0-1 is the primary, 0-2 and 0-3 synced replicas")
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		for index := 1; index < 4; index++ {
			f.setStatus(ctx, 0, index, true, fmt.Sprintf("10.0.10.1%d", index))
		}
		scrape := func(replicas ...int) *valkey.ClusterState {
			synced := make([]*valkey.NodeState, 0, len(replicas))
			for _, index := range replicas {
				synced = append(synced, f.syncedReplica(fmt.Sprintf("10.0.10.1%d", index), fmt.Sprintf("0-%d", index)))
			}
			return &valkey.ClusterState{Shards: []*valkey.ShardState{f.shard("s0", "10.0.10.11", "0-1", allSlots, synced...)}}
		}
		f.scraped = scrape(2, 3)
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		f.setStatus(ctx, 0, 0, false, "")

		By("0-3 is not Ready, so 0-2 holds")
		f.setStatus(ctx, 0, 3, false, "10.0.10.13")
		// Deprecated status.ready is true while the Ready condition is False;
		// memberUp must follow the condition and keep counting 0-3 as down.
		n03 := f.node(ctx, 0, 3)
		setDeprecatedReady(&n03.Status, true)
		Expect(k8sClient.Status().Update(ctx, n03)).To(Succeed())
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())
		Expect(f.whyHeld(ctx, 2)).To(MatchError(fmt.Sprintf("ValkeyNode %s is down", valkeyNodeName(f.name, 0, 3))))

		By("0-3 is Ready with its initial sync gate set, but the scrape missed it, so 0-2 still holds")
		f.setStatus(ctx, 0, 3, true, "10.0.10.13")
		n03 = f.node(ctx, 0, 3)
		setDeprecatedReady(&n03.Status, false)
		Expect(k8sClient.Status().Update(ctx, n03)).To(Succeed())
		Expect(f.r.setInitialSyncGate(ctx, podOf(ctx, f.node(ctx, 0, 3)), true, "ReplicaSynced", "synced")).To(Succeed())
		f.scraped = scrape(2)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())

		By("with every other member up, 0-2 rolls")
		f.scraped = scrape(2, 3)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeFalse())

		By("0-2's new pod cannot be scheduled either, so 0-3 holds")
		f.setStatus(ctx, 0, 2, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 2)))
		f.scraped = scrape(3)
		for range 2 {
			f.reconcile(ctx)
		}
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 3))).To(BeTrue())
		Expect(f.calls).To(BeEmpty())
	})

	It("holds the next replica while the replica it rolled is still in its full sync", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-syncing", 1)
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		cluster.Spec.ReplicasPerShard = new(int32(3))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		f.reconcile(ctx)

		By("0-0's pod cannot be scheduled; 0-1 is the primary, 0-2 and 0-3 synced replicas")
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		for index := 1; index < 4; index++ {
			f.setStatus(ctx, 0, index, true, fmt.Sprintf("10.0.18.1%d", index))
		}
		scrape := func(replicas ...*valkey.NodeState) *valkey.ClusterState {
			return &valkey.ClusterState{Shards: []*valkey.ShardState{f.shard("s0", "10.0.18.11", "0-1", allSlots, replicas...)}}
		}
		f.scraped = scrape(f.syncedReplica("10.0.18.12", "0-2"), f.syncedReplica("10.0.18.13", "0-3"))
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		f.setStatus(ctx, 0, 0, false, "")
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeFalse())

		By("0-2's new pod is Ready and attached, but its link is down and its initial sync gate is not set, so 0-3 holds")
		f.setStatus(ctx, 0, 2, true, "10.0.18.22")
		replica := f.syncedReplica("10.0.18.22", "new 0-2")
		replica.Info = map[string]string{"master_link_status": "down"}
		f.scraped = scrape(replica, f.syncedReplica("10.0.18.13", "0-3"))
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 3))).To(BeTrue())
		Expect(f.whyHeld(ctx, 3)).To(MatchError(fmt.Sprintf("ValkeyNode %s is down", valkeyNodeName(f.name, 0, 2))))

		By("0-2's gate is set but this scrape finds it in a full sync, as after a failed write that should have cleared the gate, so 0-3 still holds")
		Expect(f.r.setInitialSyncGate(ctx, podOf(ctx, f.node(ctx, 0, 2)), true, "ReplicaSynced", "synced")).To(Succeed())
		replica.Info = map[string]string{"master_link_status": "down", "master_sync_in_progress": "1"}
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 3))).To(BeTrue())

		By("once the scrape no longer finds 0-2 in a full sync, 0-3 rolls on its gate, though its link is down")
		replica.Info = map[string]string{"master_link_status": "down"}
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 3))).To(BeFalse())
	})

	It("holds a replica that holds data in the pass that creates a member of its shard", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-created", 1)
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		cluster.Spec.ReplicasPerShard = new(int32(3))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		f.reconcile(ctx)

		By("0-0's pod cannot be scheduled; 0-3 is the primary, 0-1 and 0-2 synced replicas")
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		for index := 1; index < 4; index++ {
			f.setStatus(ctx, 0, index, true, fmt.Sprintf("10.0.12.1%d", index))
		}
		scrape := func(replicas ...int) *valkey.ClusterState {
			synced := make([]*valkey.NodeState, 0, len(replicas))
			for _, index := range replicas {
				synced = append(synced, f.syncedReplica(fmt.Sprintf("10.0.12.1%d", index), fmt.Sprintf("0-%d", index)))
			}
			return &valkey.ClusterState{Shards: []*valkey.ShardState{f.shard("s0", "10.0.12.13", "0-3", allSlots, synced...)}}
		}
		f.scraped = scrape(1, 2)
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		f.setStatus(ctx, 0, 0, false, "")
		primaryGeneration := f.node(ctx, 0, 3).Generation

		By("0-1's ValkeyNode is gone: the pass that creates it again does not roll 0-2")
		Expect(k8sClient.Delete(ctx, f.node(ctx, 0, 1))).To(Succeed())
		f.scraped = scrape(2)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 1))).To(BeFalse())
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())

		By("nor does the next pass, while 0-1's pod starts")
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())

		By("once 0-1 is a synced replica, 0-2 rolls")
		f.setStatus(ctx, 0, 1, true, "10.0.12.11")
		f.scraped = scrape(1, 2)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeFalse())
		Expect(f.node(ctx, 0, 3).Generation).To(Equal(primaryGeneration))
	})

	It("holds that replica too when the member the pass creates comes before the unschedulable one", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-created-first", 1)
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		cluster.Spec.ReplicasPerShard = new(int32(3))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		f.reconcile(ctx)
		for index := range 4 {
			f.setStatus(ctx, 0, index, true, fmt.Sprintf("10.0.13.1%d", index))
		}
		f.relax(ctx)

		By("0-1 has rolled to the preferred form and its new pod cannot be scheduled; 0-3 is the primary and 0-2 a synced replica")
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		_, err := f.r.reconcileValkeyNode(ctx, cluster, 0, 1, nil, nil, nil, "", false)
		Expect(err).NotTo(HaveOccurred())
		f.setStatus(ctx, 0, 1, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 1)))
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.13.13", "0-3", allSlots, f.syncedReplica("10.0.13.12", "0-2")),
		}}

		By("0-0's ValkeyNode is gone: the pass creates it before it reaches 0-1, and does not roll 0-2")
		Expect(k8sClient.Delete(ctx, f.node(ctx, 0, 0))).To(Succeed())
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())
	})

	It("holds a replica that holds data while a later member of its shard has no ValkeyNode, and creates that member", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-missing", 1)
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		cluster.Spec.ReplicasPerShard = new(int32(3))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		f.reconcile(ctx)

		By("0-0's pod cannot be scheduled; 0-3 is the primary, 0-1 and 0-2 synced replicas")
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		for index := 1; index < 4; index++ {
			f.setStatus(ctx, 0, index, true, fmt.Sprintf("10.0.14.1%d", index))
		}
		scrape := func(replicas ...int) *valkey.ClusterState {
			synced := make([]*valkey.NodeState, 0, len(replicas))
			for _, index := range replicas {
				synced = append(synced, f.syncedReplica(fmt.Sprintf("10.0.14.1%d", index), fmt.Sprintf("0-%d", index)))
			}
			return &valkey.ClusterState{Shards: []*valkey.ShardState{f.shard("s0", "10.0.14.13", "0-3", allSlots, synced...)}}
		}
		f.scraped = scrape(1, 2)
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		f.setStatus(ctx, 0, 0, false, "")
		primaryGeneration := f.node(ctx, 0, 3).Generation

		By("0-2's ValkeyNode is gone: 0-1, which comes first in the walk, does not roll, and the walk goes on to create 0-2")
		Expect(k8sClient.Delete(ctx, f.node(ctx, 0, 2))).To(Succeed())
		f.scraped = scrape(1)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 1))).To(BeTrue())
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeFalse())

		By("once 0-2 is a synced replica, 0-1 rolls")
		f.setStatus(ctx, 0, 2, true, "10.0.14.12")
		f.scraped = scrape(1, 2)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 1))).To(BeFalse())
		Expect(f.node(ctx, 0, 3).Generation).To(Equal(primaryGeneration))
	})

	It("walks on past a replica it holds and rolls a later member that holds no data", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-walk-on", 1)
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		cluster.Spec.ReplicasPerShard = new(int32(3))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		f.reconcile(ctx)

		By("0-0's pod cannot be scheduled; 0-3 is the primary, 0-1 a synced replica, and 0-2 has joined but is not attached, so it is not Ready")
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		f.setStatus(ctx, 0, 1, true, "10.0.15.11")
		f.setStatus(ctx, 0, 2, false, "10.0.15.12")
		f.setStatus(ctx, 0, 3, true, "10.0.15.13")
		f.scraped = &valkey.ClusterState{
			Shards:       []*valkey.ShardState{f.shard("s0", "10.0.15.13", "0-3", allSlots, f.syncedReplica("10.0.15.11", "0-1"))},
			PendingNodes: []*valkey.NodeState{f.pending("10.0.15.12", "0-2", 4)},
		}
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		f.setStatus(ctx, 0, 0, false, "")
		primaryGeneration := f.node(ctx, 0, 3).Generation

		By("0-1 holds while 0-2 is not Ready, and the walk goes on to roll 0-2, which holds no data")
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 1))).To(BeTrue())
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeFalse())
		Expect(f.node(ctx, 0, 3).Generation).To(Equal(primaryGeneration))
		Expect(f.calls).NotTo(ContainElement(ContainSubstring("CLUSTER FAILOVER")))
	})

	It("counts a member that went down, though the cache still shows it Ready", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-stale", 1)
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		cluster.Spec.ReplicasPerShard = new(int32(3))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		f.reconcile(ctx)
		for index := range 4 {
			f.setStatus(ctx, 0, index, true, fmt.Sprintf("10.0.16.1%d", index))
		}
		f.relax(ctx)

		By("0-0 and 0-1 have rolled to the preferred form and 0-0's new pod cannot be scheduled; 0-3 is the primary, 0-1 and 0-2 synced replicas")
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		for _, index := range []int{0, 1} {
			_, err := f.r.reconcileValkeyNode(ctx, cluster, 0, index, nil, nil, nil, "", false)
			Expect(err).NotTo(HaveOccurred())
		}
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		f.setStatus(ctx, 0, 1, true, "10.0.16.11")
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.16.13", "0-3", allSlots, f.syncedReplica("10.0.16.11", "0-1"), f.syncedReplica("10.0.16.12", "0-2")),
		}}
		primaryGeneration := f.node(ctx, 0, 3).Generation

		By("0-1's pod is lost during the pass, and its new pod cannot be scheduled either; the cache still shows 0-1 Ready on its old pod, but 0-2 holds")
		stale := f.node(ctx, 0, 1)
		stalePod := podOf(ctx, stale)
		f.r.Client = laggingCache{Client: k8sClient,
			nodes: map[types.NamespacedName]*valkeyiov1alpha1.ValkeyNode{client.ObjectKeyFromObject(stale): stale},
			pods:  map[types.NamespacedName]*corev1.Pod{client.ObjectKeyFromObject(stalePod): stalePod}}
		f.r.clusterStateFunc = func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			f.setStatus(ctx, 0, 1, false, "")
			failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 1)))
			return f.scraped
		}
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())
		Expect(f.node(ctx, 0, 3).Generation).To(Equal(primaryGeneration))
	})

	It("holds a replica while the primary's pod is going away, though its ValkeyNode still shows it Ready", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-primary-pod", 1)
		f.reconcile(ctx)

		By("0-0's pod cannot be scheduled; 0-1 is the primary and 0-2 a synced replica")
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		f.setStatus(ctx, 0, 1, true, "10.0.20.11")
		f.setStatus(ctx, 0, 2, true, "10.0.20.12")
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.20.11", "0-1", allSlots, f.syncedReplica("10.0.20.12", "0-2")),
		}}
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		f.setStatus(ctx, 0, 0, false, "")
		primaryGeneration := f.node(ctx, 0, 1).Generation

		By("0-1's pod is terminating, with its containers still ready: 0-2 holds")
		pod := podOf(ctx, f.node(ctx, 0, 1))
		pod.Finalizers = []string{"valkey.io/test-hold"}
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())

		By("once the pod is gone, 0-2 still holds")
		pod = podOf(ctx, f.node(ctx, 0, 1))
		pod.Finalizers = nil
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())

		By("and while a new pod runs at an address the scrape has not reached")
		runningPod(ctx, f.node(ctx, 0, 1), "10.0.20.21")
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())
		Expect(f.node(ctx, 0, 1).Generation).To(Equal(primaryGeneration))
	})

	It("holds a replica while the pod that could not be scheduled starts, though the cache still shows it unschedulable", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-placed", 1)
		f.reconcile(ctx)

		By("0-0's pod cannot be scheduled; 0-1 is the primary and 0-2 a synced replica")
		f.setStatus(ctx, 0, 0, false, "")
		pod := pendingPod(ctx, f.node(ctx, 0, 0))
		failScheduling(ctx, pod)
		f.setStatus(ctx, 0, 1, true, "10.0.19.11")
		f.setStatus(ctx, 0, 2, true, "10.0.19.12")
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.19.11", "0-1", allSlots, f.syncedReplica("10.0.19.12", "0-2")),
		}}
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())
		f.setStatus(ctx, 0, 0, false, "")

		By("the scheduler places 0-0's pod, which the cache has not seen yet: 0-2 holds while that pod starts")
		f.r.Client = laggingCache{Client: k8sClient, pods: map[types.NamespacedName]*corev1.Pod{client.ObjectKeyFromObject(pod): pod.DeepCopy()}}
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())
	})

	It("never rolls the primary past an unschedulable member", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-primary", 1)
		f.reconcile(ctx)
		for index := range 3 {
			f.setStatus(ctx, 0, index, true, fmt.Sprintf("10.0.11.1%d", index))
		}
		f.relax(ctx)

		By("0-0 and 0-2 have rolled to the preferred form, and 0-0's new pod cannot be scheduled")
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		for _, index := range []int{0, 2} {
			_, err := f.r.reconcileValkeyNode(ctx, cluster, 0, index, nil, nil, nil, "", false)
			Expect(err).NotTo(HaveOccurred())
		}
		f.setStatus(ctx, 0, 2, true, "10.0.11.12")
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.11.11", "0-1", allSlots, f.syncedReplica("10.0.11.12", "0-2")),
		}}

		By("the healthy primary 0-1 still carries the required term and has a synced replica, but is neither failed over nor rolled")
		primaryGeneration := f.node(ctx, 0, 1).Generation
		for range 2 {
			f.reconcile(ctx)
		}
		Expect(f.node(ctx, 0, 1).Generation).To(Equal(primaryGeneration))
		Expect(f.calls).NotTo(ContainElement(ContainSubstring("CLUSTER FAILOVER")))
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
	})

	It("does not start the next shard while a settled shard has an unschedulable member", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-next", 2)
		f.reconcile(ctx)
		for shard := range 2 {
			for index := range 3 {
				f.setStatus(ctx, shard, index, true, fmt.Sprintf("10.0.6.%d%d", shard+1, index))
			}
		}
		f.relax(ctx)

		By("shard 0 has rolled to the preferred form, then 0-0's pod is lost and the new one cannot be scheduled")
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		for index := range 3 {
			_, err := f.r.reconcileValkeyNode(ctx, cluster, 0, index, nil, nil, nil, "", false)
			Expect(err).NotTo(HaveOccurred())
		}
		f.setStatus(ctx, 0, 1, true, "10.0.6.11")
		f.setStatus(ctx, 0, 2, true, "10.0.6.12")
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{
			f.shard("s0", "10.0.6.11", "0-1", valkey.SlotsRange{Start: 0, End: 8191}, f.syncedReplica("10.0.6.12", "0-2")),
			f.shard("s1", "10.0.6.20", "1-0", valkey.SlotsRange{Start: 8192, End: 16383},
				f.syncedReplica("10.0.6.21", "1-1"), f.syncedReplica("10.0.6.22", "1-2")),
		}}

		By("shard 1 is Ready and still needs the roll, which does not start")
		before := f.generations(ctx)
		for range 2 {
			f.reconcile(ctx)
			after := f.generations(ctx)
			for index := range 3 {
				name := valkeyNodeName(f.name, 1, index)
				Expect(after[name]).To(Equal(before[name]), name)
			}
		}
		Expect(hasRequiredAntiAffinity(f.node(ctx, 1, 0))).To(BeTrue())
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
	})

	It("waits at a member whose pod the scheduler has not tried yet", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-untried", 1)
		f.reconcile(ctx)
		f.setStatus(ctx, 0, 0, true, "10.0.4.10")
		f.setStatus(ctx, 0, 1, true, "10.0.4.11")
		f.setStatus(ctx, 0, 2, true, "10.0.4.12")
		s0 := f.shard("s0", "10.0.4.11", "0-1", allSlots)
		f.scraped = &valkey.ClusterState{
			Shards:       []*valkey.ShardState{s0},
			PendingNodes: []*valkey.NodeState{f.pending("10.0.4.10", "0-0", 3), f.pending("10.0.4.12", "0-2", 1)},
		}
		f.relax(ctx)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 0))).To(BeFalse())

		pod := pendingPod(ctx, f.node(ctx, 0, 0))
		f.setStatus(ctx, 0, 0, false, "")
		f.scraped = &valkey.ClusterState{
			Shards:       []*valkey.ShardState{s0},
			PendingNodes: []*valkey.NodeState{f.pending("10.0.4.12", "0-2", 1)},
		}
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeTrue())
		Expect(f.calls).To(BeEmpty())
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionProgressing).Reason).To(Equal(valkeyiov1alpha1.ReasonUpdatingNodes))

		By("the walk moves on once the scheduler reports the pod unschedulable")
		failScheduling(ctx, pod)
		f.reconcile(ctx)
		Expect(hasRequiredAntiAffinity(f.node(ctx, 0, 2))).To(BeFalse())
	})

	It("does not hand out free slots while a member of a new cluster is unschedulable", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-slots", 2)
		f.reconcile(ctx)

		By("shard 0's first two pods have met; 0-2 cannot be scheduled and shard 1's pods are not up")
		f.setStatus(ctx, 0, 0, true, "10.0.5.10")
		f.setStatus(ctx, 0, 1, true, "10.0.5.11")
		f.setStatus(ctx, 0, 2, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 2)))
		f.scraped = &valkey.ClusterState{PendingNodes: []*valkey.NodeState{f.pending("10.0.5.10", "0-0", 2), f.pending("10.0.5.11", "0-1", 2)}}
		f.reconcile(ctx)
		Expect(f.calls).NotTo(ContainElement(HavePrefix("0-0: CLUSTER ADDSLOTSRANGE")), "0-0 would get every slot")
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
	})

	It("does not drain or delete an excess shard while the roll is held", func() {
		f := newUnschedulableRollFixture(ctx, "unsched-roll-scale-in", 2)
		f.reconcile(ctx)
		for shard := range 2 {
			for index := range 3 {
				f.setStatus(ctx, shard, index, true, fmt.Sprintf("10.0.7.%d%d", shard+1, index))
			}
		}

		By("scaling in to one shard while 0-0's pod cannot be scheduled")
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, f.key, cluster)).To(Succeed())
		cluster.Spec.Shards = 1
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		f.setStatus(ctx, 0, 0, false, "")
		failScheduling(ctx, pendingPod(ctx, f.node(ctx, 0, 0)))

		By("shard 1 owns slots and its primary and 0-1 know each other, so a drain would move them into shard 0")
		s0 := f.shard("s0", "10.0.7.11", "0-1", valkey.SlotsRange{Start: 0, End: 8191}, f.syncedReplica("10.0.7.12", "0-2"))
		s1 := f.shard("s1", "10.0.7.20", "1-0", valkey.SlotsRange{Start: 8192, End: 16383},
			f.syncedReplica("10.0.7.21", "1-1"), f.syncedReplica("10.0.7.22", "1-2"))
		peers := "p-0-1 10.0.7.11:6379@16379 %s - 0 0 1 connected 0-8191\n" +
			"p-1-0 10.0.7.20:6379@16379 %s - 0 0 2 connected 8192-16383\n"
		s0.Nodes[0].SetClusterNodesForTesting(fmt.Sprintf(peers, "myself,master", "master"))
		s1.Nodes[0].SetClusterNodesForTesting(fmt.Sprintf(peers, "master", "myself,master"))
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{s0, s1}}
		f.reconcile(ctx)
		Expect(f.calls).NotTo(ContainElement(ContainSubstring("MIGRATESLOTS")))
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))

		By("once shard 1 owns no slots, its ValkeyNodes are still kept")
		s0 = f.shard("s0", "10.0.7.11", "0-1", allSlots, f.syncedReplica("10.0.7.12", "0-2"))
		s0.Nodes[0].SetClusterNodesForTesting("p-0-1 10.0.7.11:6379@16379 myself,master - 0 0 3 connected 0-16383\n" +
			"p-1-0 10.0.7.20:6379@16379 master - 0 0 2 connected\n")
		emptied := &valkey.ShardState{Id: "s1", PrimaryId: "p-1-0", Nodes: []*valkey.NodeState{
			{Address: "10.0.7.20", Port: DefaultPort, Id: "p-1-0", Flags: valkey.FlagMaster, Client: f.client("1-0")},
			f.syncedReplica("10.0.7.21", "1-1"), f.syncedReplica("10.0.7.22", "1-2"),
		}}
		f.scraped = &valkey.ClusterState{Shards: []*valkey.ShardState{s0, emptied}}
		f.reconcile(ctx)
		for index := range 3 {
			Expect(f.node(ctx, 1, index).DeletionTimestamp).To(BeNil())
		}
		Expect(f.condition(ctx, valkeyiov1alpha1.ConditionReady).Reason).To(Equal(valkeyiov1alpha1.ReasonPodUnschedulable))
	})
})

func TestMemberHoldsData(t *testing.T) {
	state := &valkey.ClusterState{
		Shards: []*valkey.ShardState{{
			Id: "s0", PrimaryId: "p", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
			Nodes: []*valkey.NodeState{
				{Address: "10.0.0.1", Id: "p", Flags: valkey.FlagMaster},
				{Address: "10.0.0.2", Id: "r", Flags: valkey.FlagSlave},
			},
		}},
		PendingNodes: []*valkey.NodeState{{Address: "10.0.0.3", Id: "n", Flags: valkey.FlagMaster}},
	}
	for _, tt := range []struct {
		name  string
		podIP string
		state *valkey.ClusterState
		want  bool
	}{
		{"no pod IP", "", state, false},
		{"primary without slots", "10.0.0.3", state, false},
		{"replica in a shard", "10.0.0.2", state, true},
		{"primary with slots", "10.0.0.1", state, true},
		{"pod the scrape missed", "10.0.0.4", state, true},
		{"no scrape", "10.0.0.3", nil, true},
		{"no scrape and no pod IP", "", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := &valkeyiov1alpha1.ValkeyNode{Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: tt.podIP}}
			assert.Equal(t, tt.want, memberHoldsData(node, tt.state))
		})
	}
}

// shardMember is ValkeyNode index of shard in the cluster c, with affinity.
func shardMember(shard, index int, affinity *corev1.Affinity) *valkeyiov1alpha1.ValkeyNode {
	return &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeName("c", shard, index), Namespace: "default", Labels: map[string]string{
			LabelCluster: "c", LabelShardIndex: strconv.Itoa(shard), LabelNodeIndex: strconv.Itoa(index),
		}},
		Spec: valkeyiov1alpha1.ValkeyNodeSpec{Affinity: affinity},
	}
}

// rackTermWith is the rack term of the cluster c with change applied.
func rackTermWith(change func(*corev1.PodAffinityTerm)) corev1.PodAffinityTerm {
	term := rackTerm("c")
	change(&term)
	return term
}

// requiredTerms is an affinity with terms as its required pod anti-affinity.
func requiredTerms(terms ...corev1.PodAffinityTerm) *corev1.Affinity {
	return &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: terms}}
}

func TestDroppedShardTerms(t *testing.T) {
	rack := rackTerm("c")
	host := rackTerm("c")
	host.TopologyKey = corev1.LabelHostname
	operatorShard := withNodeShardAntiAffinity(nil, "c", 0, valkeyiov1alpha1.SpreadRequired).PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0]
	preferred := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{Weight: 100, PodAffinityTerm: rack}},
	}}
	shardOnly := []string{"0-0", "0-1", "0-2"}
	for _, tt := range []struct {
		name             string
		current, desired *corev1.Affinity
		// selects lists the pods, out of 0-0, 0-1, 0-2 and 1-0, that a term
		// 0-2's roll drops would keep out; none when no dropped term counts.
		selects []string
	}{
		{"required to preferred", requiredTerms(rack), preferred, shardOnly},
		{"affinity removed", requiredTerms(rack), nil, shardOnly},
		{"topology key changed", requiredTerms(rack), requiredTerms(host), shardOnly},
		{"one of two terms removed", requiredTerms(rack, host), requiredTerms(host), shardOnly},
		{"node.spread.shard off Required", requiredTerms(operatorShard), nil, shardOnly},
		{"namespace listed is the pod's own", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.Namespaces = []string{"default"} })), nil, shardOnly},
		{"mismatchLabelKeys leave the pod itself out", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.MismatchLabelKeys = []string{LabelNodeIndex} })), nil, []string{"0-0", "0-1"}},
		{"selects one other member of the shard", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) {
			term.LabelSelector.MatchLabels = map[string]string{LabelCluster: "c", LabelNodeIndex: "1"}
		})), nil, []string{"0-1"}},
		{"same term", requiredTerms(rack), requiredTerms(rack), nil},
		{"term added", requiredTerms(rack), requiredTerms(rack, host), nil},
		{"preferred removed", preferred, nil, nil},
		{"required pod affinity removed", &corev1.Affinity{PodAffinity: &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{rack}}}, nil, nil},
		{"no affinity", nil, nil, nil},
		{"selects every pod of the cluster", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.MatchLabelKeys = nil })), nil, nil},
		{"selects every Valkey pod", requiredTerms(corev1.PodAffinityTerm{TopologyKey: corev1.LabelHostname,
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": appName}}}), nil, nil},
		{"selects another shard", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) {
			term.LabelSelector.MatchLabels = map[string]string{LabelCluster: "c", LabelShardIndex: "1"}
			term.MatchLabelKeys = nil
		})), nil, nil},
		{"selects any shard of the cluster", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) {
			term.LabelSelector = &metav1.LabelSelector{MatchLabels: map[string]string{LabelCluster: "c"},
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: LabelShardIndex, Operator: metav1.LabelSelectorOpExists}}}
			term.MatchLabelKeys = nil
		})), nil, nil},
		{"no label selector", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.LabelSelector = nil })), nil, nil},
		{"namespace selector", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.NamespaceSelector = &metav1.LabelSelector{} })), nil, nil},
		{"another namespace listed", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.Namespaces = []string{"default", "other"} })), nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			terms := droppedShardTerms(shardMember(0, 2, tt.current), shardMember(0, 2, tt.desired))
			var selects []string
			for _, pod := range []struct{ shard, index int }{{0, 0}, {0, 1}, {0, 2}, {1, 0}} {
				podLabels := valkeyNodeLabels(shardMember(pod.shard, pod.index, nil))
				if slices.ContainsFunc(terms, func(s k8slabels.Selector) bool { return s.Matches(k8slabels.Set(podLabels)) }) {
					selects = append(selects, fmt.Sprintf("%d-%d", pod.shard, pod.index))
				}
			}
			assert.Equal(t, tt.selects, selects)
		})
	}
}

func TestRequiredTermSelects(t *testing.T) {
	rack := rackTerm("c")
	host := rackTerm("c")
	host.TopologyKey = corev1.LabelHostname
	operatorShard := withNodeShardAntiAffinity(nil, "c", 0, valkeyiov1alpha1.SpreadRequired).PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0]
	shard := []string{"0-0", "0-1", "0-2"}
	for _, tt := range []struct {
		name    string
		desired *corev1.Affinity
		// keeps lists the pods, out of 0-0, 0-1, 0-2, 1-0 and a 0-0 in
		// namespace other, that 0-2's pod keeps out with that affinity.
		keeps []string
	}{
		{"rack term", requiredTerms(rack), shard},
		{"hostname term", requiredTerms(host), shard},
		{"node.spread.shard: Required", requiredTerms(operatorShard), shard},
		{"one of two terms", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.LabelSelector = nil }), host), shard},
		{"one pod of the cluster per node", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.MatchLabelKeys = nil })), []string{"0-0", "0-1", "0-2", "1-0"}},
		{"mismatchLabelKeys merged for 0-2's own pod", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.MismatchLabelKeys = []string{LabelNodeIndex} })), []string{"0-0", "0-1"}},
		{"matchLabelKeys merged for 0-2's own pod", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) {
			term.MatchLabelKeys = []string{LabelShardIndex, LabelNodeIndex}
		})), []string{"0-2"}},
		{"another shard", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) {
			term.LabelSelector.MatchLabels = map[string]string{LabelCluster: "c", LabelShardIndex: "1"}
			term.MatchLabelKeys = nil
		})), []string{"1-0"}},
		{"namespace listed is the pod's own", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.Namespaces = []string{"default"} })), shard},
		{"another namespace listed", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.Namespaces = []string{"other"} })), []string{"other/0-0"}},
		{"namespace selector", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.NamespaceSelector = &metav1.LabelSelector{} })), []string{"0-0", "0-1", "0-2", "other/0-0"}},
		{"no label selector", requiredTerms(rackTermWith(func(term *corev1.PodAffinityTerm) { term.LabelSelector = nil })), nil},
		{"preferred form", &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{Weight: 100, PodAffinityTerm: rack}},
		}}, nil},
		{"required pod affinity", &corev1.Affinity{PodAffinity: &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{rack}}}, nil},
		{"no affinity", nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var keeps []string
			for _, pod := range []struct {
				namespace    string
				shard, index int
			}{{"default", 0, 0}, {"default", 0, 1}, {"default", 0, 2}, {"default", 1, 0}, {"other", 0, 0}} {
				p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: pod.namespace, Labels: valkeyNodeLabels(shardMember(pod.shard, pod.index, nil))}}
				if !requiredTermSelects(shardMember(0, 2, tt.desired), p) {
					continue
				}
				name := fmt.Sprintf("%d-%d", pod.shard, pod.index)
				if pod.namespace != "default" {
					name = pod.namespace + "/" + name
				}
				keeps = append(keeps, name)
			}
			assert.Equal(t, tt.keeps, keeps)
		})
	}
}
