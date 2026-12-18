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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// failFirstReader fails its first Get, as a brief API server outage would.
type failFirstReader struct {
	client.Reader
	failed bool
}

func (r *failFirstReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if !r.failed {
		r.failed = true
		return errors.New("unavailable")
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

var _ = Describe("ValkeyCluster updateStatus", func() {
	ctx := context.Background()

	stateGauge := func(c *valkeyiov1alpha1.ValkeyCluster, state valkeyiov1alpha1.ClusterState) float64 {
		GinkgoHelper()
		var m dto.Metric
		Expect(clusterStateInfo.WithLabelValues(c.Name, c.Namespace, string(state)).Write(&m)).To(Succeed())
		return m.GetGauge().GetValue()
	}

	newReconciler := func() *ValkeyClusterReconciler {
		return &ValkeyClusterReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(10)}
	}

	// create makes a cluster whose status says Degraded=UsersACLUnresolved,
	// and returns it as a reconcile would have read it.
	create := func(name string) *valkeyiov1alpha1.ValkeyCluster {
		GinkgoHelper()
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cluster) })
		setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonUsersACLUnresolved, "users ACL unresolved", metav1.ConditionTrue)
		cluster.Status.State = valkeyiov1alpha1.ClusterStateDegraded
		Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())
		read := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), read)).To(Succeed())
		return read
	}

	It("does not put back conditions a later reconcile removed", func() {
		stale := create("status-stale-reconcile")
		key := client.ObjectKeyFromObject(stale)

		By("a later reconcile resolving the ACL")
		later := stale.DeepCopy()
		meta.RemoveStatusCondition(&later.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		setCondition(later, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonClusterHealthy, "healthy", metav1.ConditionTrue)
		Expect(newReconciler().updateStatus(ctx, later, nil)).To(Succeed())

		By("a reconcile that started from the earlier read writing its status")
		setCondition(stale, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "reconciling", metav1.ConditionTrue)
		err := newReconciler().updateStatus(ctx, stale, nil)
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "got %v", err)

		got := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)).To(BeNil())
		Expect(meta.IsStatusConditionTrue(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)).To(BeTrue())
		Expect(got.Status.State).To(Equal(valkeyiov1alpha1.ClusterStateReady))

		By("the metrics still reporting the status the API server holds")
		Expect(stateGauge(got, valkeyiov1alpha1.ClusterStateReady)).To(Equal(float64(1)))
		Expect(stateGauge(got, valkeyiov1alpha1.ClusterStateDegraded)).To(Equal(float64(0)))
	})

	It("writes repeatedly within one reconcile", func() {
		cluster := create("status-same-reconcile")
		key := client.ObjectKeyFromObject(cluster)
		r := newReconciler()

		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "reconciling", metav1.ConditionTrue)
		Expect(r.updateStatus(ctx, cluster, nil)).To(Succeed())

		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "reconciling", metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonClusterHealthy, "healthy", metav1.ConditionTrue)
		Expect(r.updateStatus(ctx, cluster, nil)).To(Succeed())

		got := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(got.Status.Conditions, valkeyiov1alpha1.ConditionReady)).To(BeTrue())
		Expect(meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)).To(BeNil())
		Expect(got.Status.State).To(Equal(valkeyiov1alpha1.ClusterStateReady))
	})

	// startFrom returns a reconciler whose cache holds cached, whatever the
	// API server has stored since. A nil cached is a cache that has caught up.
	startFrom := func(cached *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) *ValkeyClusterReconciler {
		r := newReconciler()
		r.Recorder = events.NewFakeRecorder(100)
		r.ValkeyClients = testValkeyClients(k8sClient)
		r.clusterStateFunc = func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState { return state }
		if cached != nil {
			r.Client = &failbackCachedClient{Client: k8sClient, cached: cached}
		}
		return r
	}

	// get returns the cluster the API server holds.
	get := func(key client.ObjectKey) *valkeyiov1alpha1.ValkeyCluster {
		GinkgoHelper()
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		return cluster
	}

	deleteNodes := func(key client.ObjectKey) {
		Expect(k8sClient.DeleteAllOf(ctx, &valkeyiov1alpha1.ValkeyNode{}, client.InNamespace(key.Namespace), client.MatchingLabels{LabelCluster: key.Name})).To(Succeed())
	}

	// moveOn stores a newer version of read: a replica more, and a shard the
	// operator moved to roll a pod and then failed to fail back.
	moveOn := func(read *valkeyiov1alpha1.ValkeyCluster) *valkeyiov1alpha1.ValkeyCluster {
		GinkgoHelper()
		stored := read.DeepCopy()
		stored.Spec.ReplicasPerShard = 1
		Expect(k8sClient.Update(ctx, stored)).To(Succeed())
		attempted := metav1.NewTime(time.Unix(1760000000, 0))
		stored.Status.Failback = []valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseRoll, LastAttemptTime: &attempted}}
		Expect(k8sClient.Status().Update(ctx, stored)).To(Succeed())
		return get(client.ObjectKeyFromObject(read))
	}

	// reconcileLogged runs one reconcile and returns its result and its log,
	// V(1) included.
	reconcileLogged := func(r *ValkeyClusterReconciler, key client.ObjectKey) (reconcile.Result, string) {
		GinkgoHelper()
		var out strings.Builder
		logCtx := logf.IntoContext(ctx, zap.New(zap.WriteTo(&out), zap.UseDevMode(true)))
		result, err := r.Reconcile(logCtx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return result, out.String()
	}

	const (
		adopted = "using the stored one"
		// waitingForShards is how a pass that created the ValkeyNodes ends.
		waitingForShards = 2 * time.Second
	)

	It("reconciles the stored cluster when the cached one is stale", func() {
		stale := create("status-stale-start")
		key := client.ObjectKeyFromObject(stale)
		DeferCleanup(deleteNodes, key)
		stored := moveOn(stale)

		result, log := reconcileLogged(startFrom(stale, &valkey.ClusterState{}), key)
		Expect(result).To(Equal(reconcile.Result{RequeueAfter: waitingForShards}), "the pass must run to its usual end")
		Expect(log).To(ContainSubstring(adopted))

		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: valkeyNodeName(key.Name, 0, 1)}, &valkeyiov1alpha1.ValkeyNode{})).To(Succeed(), "the pass must act on the stored spec")
		got := get(key)
		Expect(meta.IsStatusConditionTrue(got.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)).To(BeTrue(), "the status write must not conflict")
		Expect(got.Status.Failback).To(Equal(stored.Status.Failback))
	})

	It("reconciles from a read that matches the stored version", func() {
		read := create("status-current-start")
		key := client.ObjectKeyFromObject(read)
		DeferCleanup(deleteNodes, key)

		result, log := reconcileLogged(startFrom(read, &valkey.ClusterState{}), key)
		Expect(result).To(Equal(reconcile.Result{RequeueAfter: waitingForShards}))
		Expect(log).NotTo(ContainSubstring(adopted))

		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: valkeyNodeName(key.Name, 0, 0)}, &valkeyiov1alpha1.ValkeyNode{})).To(Succeed())
		Expect(meta.IsStatusConditionTrue(get(key).Status.Conditions, valkeyiov1alpha1.ConditionProgressing)).To(BeTrue(), "the pass must write its status")
	})

	DescribeTable("reconciles the cached cluster when the stored one cannot be read",
		func(name string, hasReader bool) {
			stale := create(name)
			key := client.ObjectKeyFromObject(stale)
			DeferCleanup(deleteNodes, key)
			stored := moveOn(stale)

			r := startFrom(stale, &valkey.ClusterState{})
			r.APIReader = nil
			if hasReader {
				r.APIReader = &failFirstReader{Reader: k8sClient}
			}
			result, log := reconcileLogged(r, key)
			Expect(result).To(Equal(reconcile.Result{RequeueAfter: waitingForShards}))
			Expect(log).NotTo(ContainSubstring(adopted))

			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: valkeyNodeName(key.Name, 0, 0)}, &valkeyiov1alpha1.ValkeyNode{})).To(Succeed(), "the pass must go on")
			err := k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: valkeyNodeName(key.Name, 0, 1)}, &valkeyiov1alpha1.ValkeyNode{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the pass must act on the cached spec, got %v", err)
			Expect(get(key).ResourceVersion).To(Equal(stored.ResourceVersion), "the lock must reject the status of an older version")
		},
		Entry("without an API reader", "status-no-reader", false),
		Entry("when the read fails", "status-failed-read", true),
	)

	// displacedShard creates a cluster with failback enabled whose only shard
	// has its primary on node-index 1, with node-index 0 a Ready, synced
	// replica. It returns the cluster's key and the state a scrape reads.
	displacedShard := func(name string) (client.ObjectKey, *valkey.ClusterState) {
		GinkgoHelper()
		cluster := create(name)
		key := client.ObjectKeyFromObject(cluster)
		DeferCleanup(deleteNodes, key)
		cluster.Spec.ReplicasPerShard = 1
		cluster.Spec.Failover = &valkeyiov1alpha1.FailoverSpec{Failback: &valkeyiov1alpha1.FailbackSpec{Mode: valkeyiov1alpha1.FailbackEnabled}}
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

		// The first reconcile creates the ValkeyNodes.
		_, err := startFrom(nil, &valkey.ClusterState{}).Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		ips := []string{"10.0.0.1", "10.0.0.2"}
		for i, ip := range ips {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", key.Name, i), Namespace: key.Namespace},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainerName, Image: DefaultImage}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, pod)
			pod.Status.PodIP = ip
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: valkeyNodeName(key.Name, 0, i)}, node)).To(Succeed())
			setNodeReady(node, true)
			node.Status.ObservedGeneration = node.Generation
			node.Status.PodName, node.Status.PodIP = pod.Name, ip
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		}
		state := failbackState(ips[1], "up")
		state.Shards[0].Nodes[0].SetClusterNodesForTesting("primary 10.0.0.2:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
			"replica 10.0.0.1:6379@16379 slave primary 0 0 1 connected\n")
		return key, state
	}

	It("records a failed failback and waits out its backoff when reconciles start from stale reads", func() {
		key, state := displacedShard("status-failback-backoff")

		attempts := 0
		origFailback := failbackFn
		DeferCleanup(func() { failbackFn = origFailback })
		failbackFn = func(context.Context, events.EventRecorder, *valkeyiov1alpha1.ValkeyCluster, *valkey.ShardState, *valkey.NodeState) error {
			attempts++
			return errors.New("timed out")
		}
		reconcileFrom := func(cached *valkeyiov1alpha1.ValkeyCluster) {
			GinkgoHelper()
			_, err := startFrom(cached, state).Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}

		By("a reconcile whose cache has not seen the roll handoff attempting the failback and recording that it failed")
		stale := get(key)
		handoff := stale.DeepCopy()
		handoff.Status.Failback = []valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseRoll}}
		Expect(k8sClient.Status().Update(ctx, handoff)).To(Succeed())
		reconcileFrom(stale)
		Expect(attempts).To(Equal(1))
		recorded := get(key).Status.Failback
		Expect(recorded).To(HaveLen(1))
		Expect(recorded[0].LastAttemptTime).NotTo(BeNil(), "the attempt must be recorded")

		By("the next reconciles waiting for the quiet period, with the cache still behind and then caught up")
		reconcileFrom(stale)
		reconcileFrom(nil)
		Expect(attempts).To(Equal(1))
		got := get(key).Status.Failback
		Expect(got).To(HaveLen(1))
		Expect(got[0].LastAttemptTime).To(Equal(recorded[0].LastAttemptTime))
	})

	It("keeps a failed failback's backoff when the cluster is edited during the attempt", func() {
		key, state := displacedShard("status-failback-edited")
		handoff := get(key)
		handoff.Status.Failback = []valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseRoll}}
		Expect(k8sClient.Status().Update(ctx, handoff)).To(Succeed())
		before := get(key)

		attempts := 0
		now := time.Unix(1760000000, 0)
		origNow, origFailback := nowFn, failbackFn
		DeferCleanup(func() { nowFn, failbackFn = origNow, origFailback })
		nowFn = func() time.Time { return now }
		failbackFn = func(context.Context, events.EventRecorder, *valkeyiov1alpha1.ValkeyCluster, *valkey.ShardState, *valkey.NodeState) error {
			attempts++
			edited := get(key)
			edited.Annotations = map[string]string{"example.com/edited": "true"}
			Expect(k8sClient.Update(ctx, edited)).To(Succeed())
			return errors.New("timed out")
		}
		reconcileAt := func(at time.Time) {
			GinkgoHelper()
			now = at
			_, err := startFrom(nil, state).Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}

		By("the attempt failing while an annotation is added")
		attempted := now
		reconcileAt(attempted)
		Expect(attempts).To(Equal(1))
		got := get(key)
		Expect(got.Annotations).To(HaveKey("example.com/edited"))
		Expect(got.Status.Failback).To(HaveLen(1))
		Expect(got.Status.Failback[0].LastAttemptTime).NotTo(BeNil(), "the attempt must be recorded")
		Expect(got.Status.Failback[0].LastAttemptTime.Time).To(BeTemporally("==", attempted))
		Expect(got.Status.Conditions).To(Equal(before.Status.Conditions), "the rejected conditions must not be written")

		By("the next reconciles waiting for the quiet period")
		quiet := time.Duration(got.Spec.FailbackQuietPeriodSeconds()) * time.Second
		reconcileAt(attempted.Add(time.Second))
		reconcileAt(attempted.Add(quiet - time.Second))
		Expect(attempts).To(Equal(1))
	})

	older, attempt, newer := metav1.NewTime(time.Unix(1760000000, 0)), metav1.NewTime(time.Unix(1760000100, 0)), metav1.NewTime(time.Unix(1760000200, 0))
	DescribeTable("merges a failed attempt's time into the stored failback entry on a conflict",
		func(name string, stored, want []valkeyiov1alpha1.ShardFailbackStatus) {
			cluster := create(name)
			key := client.ObjectKeyFromObject(cluster)
			cluster.Status.Failback = []valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseRoll}}
			Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())
			pass := get(key)

			By("another writer changing the entry after the pass read it")
			other := pass.DeepCopy()
			other.Status.Failback = stored
			Expect(k8sClient.Status().Update(ctx, other)).To(Succeed())
			before := get(key)
			Expect(before.ResourceVersion).NotTo(Equal(pass.ResourceVersion))

			By("the pass writing the status of its failed attempt")
			pass.Status.Failback[0].LastAttemptTime = attempt.DeepCopy()
			setCondition(pass, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "reconciling", metav1.ConditionTrue)
			err := newReconciler().updateStatus(ctx, pass, nil)
			Expect(apierrors.IsConflict(err)).To(BeTrue(), "got %v", err)

			got := get(key)
			Expect(got.Status.Failback).To(BeComparableTo(want))
			Expect(got.Status.Conditions).To(Equal(before.Status.Conditions), "the rejected conditions must not be written")
			if len(want) == 0 || !want[0].LastAttemptTime.Equal(&attempt) {
				Expect(got.ResourceVersion).To(Equal(before.ResourceVersion), "nothing must be written")
			}
		},
		Entry("leaves an entry that is gone removed", "status-attempt-gone", nil, nil),
		Entry("leaves an entry with another cause alone", "status-attempt-cause",
			[]valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseUnplanned}},
			[]valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseUnplanned}}),
		Entry("keeps a newer attempt", "status-attempt-newer",
			[]valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseRoll, LastAttemptTime: &newer}},
			[]valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseRoll, LastAttemptTime: &newer}}),
		Entry("replaces an older attempt and nothing else", "status-attempt-older",
			[]valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseRoll, ReplicaSyncedTime: &older, LastAttemptTime: &older}},
			[]valkeyiov1alpha1.ShardFailbackStatus{{Shard: 0, Cause: valkeyiov1alpha1.FailbackCauseRoll, ReplicaSyncedTime: &older, LastAttemptTime: &attempt}}),
	)
})
