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
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

var _ = Describe("Pause reconciliation", func() {
	ctx := context.Background()
	pauseOn := map[string]string{valkeyiov1alpha1.AnnotationPauseReconciliation: "true"}
	gaugeValue := func(gauge prometheus.Gauge) float64 {
		var metric dto.Metric
		Expect(gauge.Write(&metric)).To(Succeed())
		return metric.GetGauge().GetValue()
	}

	deleteNode := func(key types.NamespacedName) {
		node := &valkeyiov1alpha1.ValkeyNode{}
		if err := k8sClient.Get(ctx, key, node); err == nil {
			node.Finalizers = nil
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
		}
	}

	It("leaves a paused cluster alone, marks its nodes, and clears the marks on resume", func() {
		key := types.NamespacedName{Name: "paused-cluster", Namespace: "default"}
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Annotations: pauseOn},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(1))},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		cluster.Status.Shards = new(int32(3))
		cluster.Status.ReadyShards = new(int32(3))
		cluster.Status.State = new(valkeyiov1alpha1.ClusterStateReady)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonClusterHealthy, "Cluster is healthy", metav1.ConditionTrue)
		Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())
		nodeKey := types.NamespacedName{Name: "paused-cluster-0-0", Namespace: "default"}
		owned := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: nodeKey.Name, Namespace: nodeKey.Namespace,
				Labels: map[string]string{LabelCluster: key.Name}},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{SharedConfigMapName: testSharedConfigMapName, ConfigRevision: testConfigRevision, WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet},
		}
		Expect(controllerutil.SetControllerReference(cluster, owned, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, owned)).To(Succeed())
		By("adding a standalone node that carries the cluster label but no owner reference")
		strayKey := types.NamespacedName{Name: "paused-cluster-stray", Namespace: "default"}
		Expect(k8sClient.Create(ctx, &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: strayKey.Name, Namespace: strayKey.Namespace,
				Labels: map[string]string{LabelCluster: key.Name}},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{SharedConfigMapName: testSharedConfigMapName, ConfigRevision: testConfigRevision, WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet},
		})).To(Succeed())
		DeferCleanup(func() {
			deleteNode(nodeKey)
			deleteNode(strayKey)
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}))).To(Succeed())
		})

		recorder := events.NewFakeRecorder(100)
		r := &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      recorder,
			ValkeyClients: testValkeyClients(k8sClient),
		}

		By("reconciling the paused cluster twice")
		for i := range 2 {
			if i == 1 {
				// A restarted operator has no metric series even though the pause
				// condition is already present in the API server.
				deleteClusterMetrics(key.Name, key.Namespace)
			}
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(pausedRequeue))
		}
		Expect(gaugeValue(clusterShards.WithLabelValues(key.Name, key.Namespace))).To(Equal(float64(3)))
		Expect(gaugeValue(clusterShardsReady.WithLabelValues(key.Name, key.Namespace))).To(Equal(float64(3)))
		Expect(gaugeValue(clusterStateInfo.WithLabelValues(key.Name, key.Namespace, string(valkeyiov1alpha1.ClusterStateReady)))).To(Equal(float64(1)))
		Expect(recorder.Events).To(HaveLen(1))
		Expect(<-recorder.Events).To(ContainSubstring("ReconciliationPaused"))

		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonPauseAnnotationSet))

		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, nodeKey, node)).To(Succeed())
		Expect(node.Annotations).To(HaveKeyWithValue(valkeyiov1alpha1.AnnotationPauseReconciliation, "true"))
		stray := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, strayKey, stray)).To(Succeed())
		Expect(stray.Annotations).NotTo(HaveKey(valkeyiov1alpha1.AnnotationPauseReconciliation))

		By("checking nothing else was created")
		nodes := &valkeyiov1alpha1.ValkeyNodeList{}
		Expect(k8sClient.List(ctx, nodes, client.InNamespace("default"), client.MatchingLabels{LabelCluster: key.Name})).To(Succeed())
		Expect(nodes.Items).To(HaveLen(2))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
			types.NamespacedName{Name: headlessServiceName(key.Name), Namespace: key.Namespace}, &corev1.Service{}))).To(BeTrue())

		By("resuming with a value that is not exactly \"true\"")
		cluster.Annotations[valkeyiov1alpha1.AnnotationPauseReconciliation] = "True"
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx,
			types.NamespacedName{Name: headlessServiceName(key.Name), Namespace: key.Namespace}, &corev1.Service{})).To(Succeed(),
			"node with no pod has empty IP and not Ready, so resume gate passes immediately")

		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)).To(BeNil())
		Expect(k8sClient.Get(ctx, nodeKey, node)).To(Succeed())
		Expect(node.Annotations).NotTo(HaveKey(valkeyiov1alpha1.AnnotationPauseReconciliation))
		Expect(recorder.Events).To(Receive(ContainSubstring("ReconciliationResumed")))
	})

	It("holds resume in Resuming until every owned ValkeyNode's status.podIP and status.podName match its pod", func() {
		key := types.NamespacedName{Name: "resume-ip-gate", Namespace: "default"}
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Annotations: pauseOn},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

		makeNodeAndPod := func(name, nodeIP, podIP string) (*valkeyiov1alpha1.ValkeyNode, *corev1.Pod) {
			node := &valkeyiov1alpha1.ValkeyNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: key.Namespace,
					Labels: map[string]string{
						LabelCluster:    key.Name,
						LabelShardIndex: "0",
						LabelNodeIndex:  name[len(name)-1:],
					},
				},
				Spec: valkeyiov1alpha1.ValkeyNodeSpec{
					SharedConfigMapName: testSharedConfigMapName,
					ConfigRevision:      testConfigRevision,
					WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				},
			}
			Expect(controllerutil.SetControllerReference(cluster, node, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			node.Status.PodName = "valkey-" + name + "-0"
			node.Status.PodIP = nodeIP
			setNodeReady(node, true)
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "valkey-" + name + "-0",
					Namespace: key.Namespace,
					Labels:    valkeyNodeLabels(node),
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: serverContainerName, Image: "valkey/valkey:9.0.0"}},
				},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status.PodIP = podIP
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			return node, pod
		}

		node0, pod0 := makeNodeAndPod("resume-ip-gate-0-0", "10.0.0.1", "10.0.0.2")
		node1, pod1 := makeNodeAndPod("resume-ip-gate-0-1", "10.0.0.3", "10.0.0.4")
		// A stray unowned ValkeyNode with a stale IP must never block resume.
		stray := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "resume-ip-gate-stray",
				Namespace: key.Namespace,
				Labels:    map[string]string{LabelCluster: key.Name},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				ConfigRevision:      testConfigRevision,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
			},
		}
		Expect(k8sClient.Create(ctx, stray)).To(Succeed())
		stray.Status.PodIP = "10.9.9.9"
		Expect(k8sClient.Status().Update(ctx, stray)).To(Succeed())

		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod0))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod1))).To(Succeed())
			deleteNode(client.ObjectKeyFromObject(node0))
			deleteNode(client.ObjectKeyFromObject(node1))
			deleteNode(client.ObjectKeyFromObject(stray))
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			}))).To(Succeed())
		})

		var scrapeCalls atomic.Int32
		var scrapedIPs []string
		recorder := events.NewFakeRecorder(100)
		r := &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      recorder,
			ValkeyClients: testValkeyClients(k8sClient),
			clusterStateFunc: func(_ context.Context, nodes *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
				scrapeCalls.Add(1)
				scrapedIPs = make([]string, 0, len(nodes.Items))
				for i := range nodes.Items {
					scrapedIPs = append(scrapedIPs, nodes.Items[i].Status.PodIP)
				}
				return &valkey.ClusterState{}
			},
		}

		By("pausing the cluster")
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(pausedRequeue))
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationPaused")))

		By("removing the pause annotation while both owned nodes still hold pre-pause PodIPs")
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		delete(cluster.Annotations, valkeyiov1alpha1.AnnotationPauseReconciliation)
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

		for range 2 {
			res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(time.Second))
		}
		Expect(scrapeCalls.Load()).To(BeZero(), "scrape must not run while Resuming")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
			types.NamespacedName{Name: headlessServiceName(key.Name), Namespace: key.Namespace}, &corev1.Service{}))).To(BeTrue(),
			"normal cluster work must stay held while status.podIP lags")

		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonResuming))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node0), node0)).To(Succeed())
		Expect(node0.Annotations).NotTo(HaveKey(valkeyiov1alpha1.AnnotationPauseReconciliation))
		Expect(drainEvents(recorder)).To(BeEmpty(), "ReconciliationResumed waits for the gate to pass")

		By("refreshing only 1 of 2 owned nodes keeps the cluster in Resuming")
		node0.Status.PodIP = "10.0.0.2"
		Expect(k8sClient.Status().Update(ctx, node0)).To(Succeed())
		res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(time.Second))
		Expect(scrapeCalls.Load()).To(BeZero())
		Expect(drainEvents(recorder)).To(BeEmpty())

		By("refreshing the second owned node releases the gate and scrapes the refreshed IPs")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node1), node1)).To(Succeed())
		node1.Status.PodIP = "10.0.0.4"
		Expect(k8sClient.Status().Update(ctx, node1)).To(Succeed())

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)).To(BeNil())
		Expect(k8sClient.Get(ctx,
			types.NamespacedName{Name: headlessServiceName(key.Name), Namespace: key.Namespace}, &corev1.Service{})).To(Succeed())
		Expect(scrapeCalls.Load()).To(Equal(int32(1)))
		Expect(scrapedIPs).To(ContainElements("10.0.0.2", "10.0.0.4"))
		Expect(scrapedIPs).NotTo(ContainElements("10.0.0.1", "10.0.0.3"))
		evts := drainEvents(recorder)
		resumedCount := 0
		for _, e := range evts {
			if strings.Contains(e, "ReconciliationResumed") {
				resumedCount++
			}
		}
		Expect(resumedCount).To(Equal(1))
	})

	It("gates readiness only when a node reads Ready=True for an unready pod, without deadlocking on initialSyncGate", func() {
		key := types.NamespacedName{Name: "resume-ready-gate", Namespace: "default"}
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Annotations: pauseOn},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		nodeKey := types.NamespacedName{Name: "resume-ready-gate-0-0", Namespace: "default"}
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodeKey.Name,
				Namespace: nodeKey.Namespace,
				Labels: map[string]string{
					LabelCluster:    key.Name,
					LabelShardIndex: "0",
					LabelNodeIndex:  "0",
				},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				ConfigRevision:      testConfigRevision,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
			},
		}
		Expect(controllerutil.SetControllerReference(cluster, node, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		node.Status.PodName = "valkey-" + nodeKey.Name + "-0"
		node.Status.PodIP = "10.0.0.5"
		setNodeReady(node, true)
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valkey-" + nodeKey.Name + "-0",
				Namespace: key.Namespace,
				Labels:    valkeyNodeLabels(node),
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: serverContainerName, Image: "valkey/valkey:9.0.0"}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.0.0.5"
		pod.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.ContainersReady, Status: corev1.ConditionFalse},
			{Type: corev1.PodReady, Status: corev1.ConditionFalse},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod))).To(Succeed())
			deleteNode(nodeKey)
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			}))).To(Succeed())
		})

		recorder := events.NewFakeRecorder(100)
		r := &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      recorder,
			ValkeyClients: testValkeyClients(k8sClient),
			clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
				return &valkey.ClusterState{}
			},
		}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationPaused")))

		By("resuming while the pod is unready and the node still reads Ready=True")
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		delete(cluster.Annotations, valkeyiov1alpha1.AnnotationPauseReconciliation)
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(time.Second))
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonResuming))

		By("clearing the gate once the node updates Ready=False while the pod stays unready")
		Expect(k8sClient.Get(ctx, nodeKey, node)).To(Succeed())
		setNodeReady(node, false)
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)).To(BeNil())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationResumed")))

		By("re-pausing while Resuming returns cleanly to PauseAnnotationSet")
		Expect(k8sClient.Get(ctx, nodeKey, node)).To(Succeed())
		setNodeReady(node, true)
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cluster.Annotations = map[string]string{valkeyiov1alpha1.AnnotationPauseReconciliation: "true"}
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_ = drainEvents(recorder)

		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		delete(cluster.Annotations, valkeyiov1alpha1.AnnotationPauseReconciliation)
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(time.Second))

		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cluster.Annotations = map[string]string{valkeyiov1alpha1.AnnotationPauseReconciliation: "true"}
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(pausedRequeue))
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cond = meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonPauseAnnotationSet))
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationPaused")))

		By("resuming when pod has ContainersReady=True and PodReady=False (initialSyncGate pending)")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
		pod.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			{Type: corev1.PodReady, Status: corev1.ConditionFalse},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		delete(cluster.Annotations, valkeyiov1alpha1.AnnotationPauseReconciliation)
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)).To(BeNil())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationResumed")))

		By("checking Ready=False on a node whose pod is Ready does not block resume")
		cluster.Annotations = map[string]string{valkeyiov1alpha1.AnnotationPauseReconciliation: "true"}
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationPaused")))

		Expect(k8sClient.Get(ctx, nodeKey, node)).To(Succeed())
		setNodeReady(node, false)
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		delete(cluster.Annotations, valkeyiov1alpha1.AnnotationPauseReconciliation)
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)).To(BeNil())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationResumed")))
	})

	It("holds resume when a pod is deleted while its node still holds an IP, and passes once cleared or Pending", func() {
		key := types.NamespacedName{Name: "resume-deleted-pod", Namespace: "default"}
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Annotations: pauseOn},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		nodeKey := types.NamespacedName{Name: "resume-deleted-pod-0-0", Namespace: "default"}
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodeKey.Name,
				Namespace: nodeKey.Namespace,
				Labels: map[string]string{
					LabelCluster:    key.Name,
					LabelShardIndex: "0",
					LabelNodeIndex:  "0",
				},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				ConfigRevision:      testConfigRevision,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
			},
		}
		Expect(controllerutil.SetControllerReference(cluster, node, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		node.Status.PodName = "valkey-" + nodeKey.Name + "-0"
		node.Status.PodIP = "10.0.0.9"
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		DeferCleanup(func() {
			deleteNode(nodeKey)
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			}))).To(Succeed())
		})

		recorder := events.NewFakeRecorder(100)
		r := &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      recorder,
			ValkeyClients: testValkeyClients(k8sClient),
			clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
				return &valkey.ClusterState{}
			},
		}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationPaused")))

		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		delete(cluster.Annotations, valkeyiov1alpha1.AnnotationPauseReconciliation)
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(time.Second))
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonResuming))

		By("clearing node status.podIP with a Pending pod under a new PodName still holds on PodName mismatch")
		pendingPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valkey-" + nodeKey.Name + "-new",
				Namespace: key.Namespace,
				Labels:    valkeyNodeLabels(node),
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: serverContainerName, Image: "valkey/valkey:9.0.0"}},
			},
		}
		Expect(k8sClient.Create(ctx, pendingPod)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pendingPod))).To(Succeed()) })

		Expect(k8sClient.Get(ctx, nodeKey, node)).To(Succeed())
		node.Status.PodIP = ""
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(time.Second), "stale status.podName must still hold resume even when both PodIPs are empty")
		Expect(drainEvents(recorder)).To(BeEmpty())

		By("updating node status.podName to match the Pending pod releases the gate")
		Expect(k8sClient.Get(ctx, nodeKey, node)).To(Succeed())
		node.Status.PodName = pendingPod.Name
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)).To(BeNil())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationResumed")))
	})

	It("skips terminating ValkeyNodes and handles hand-paused nodes, terminating pods, and lagged cluster cache safely", func() {
		key := types.NamespacedName{Name: "resume-edge-cases", Namespace: "default"}
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonClusterHealthy, "Healthy", metav1.ConditionTrue)
		Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())

		// A terminating owned ValkeyNode with stale status.podIP must NOT
		// deadlock resume because reconcileDeletion never runs updateStatus.
		termNodeKey := types.NamespacedName{Name: "resume-edge-cases-0-1", Namespace: "default"}
		termNode := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:       termNodeKey.Name,
				Namespace:  termNodeKey.Namespace,
				Finalizers: []string{"test.valkey.io/hold-deletion"},
				Labels:     map[string]string{LabelCluster: key.Name, LabelShardIndex: "0", LabelNodeIndex: "1"},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				ConfigRevision:      testConfigRevision,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
			},
		}
		Expect(controllerutil.SetControllerReference(cluster, termNode, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, termNode)).To(Succeed())
		termNode.Status.PodName = "valkey-resume-edge-cases-0-1-0"
		termNode.Status.PodIP = "10.0.0.99"
		setNodeReady(termNode, true)
		Expect(k8sClient.Status().Update(ctx, termNode)).To(Succeed())
		Expect(k8sClient.Delete(ctx, termNode)).To(Succeed())

		// A hand-paused ValkeyNode whose pod changed IP must still trigger the
		// Resuming gate even when the cluster itself has no ReconciliationPaused
		// condition yet.
		handNodeKey := types.NamespacedName{Name: "resume-edge-cases-0-0", Namespace: "default"}
		handNode := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:        handNodeKey.Name,
				Namespace:   handNodeKey.Namespace,
				Annotations: pauseOn,
				Labels:      map[string]string{LabelCluster: key.Name, LabelShardIndex: "0", LabelNodeIndex: "0"},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				ConfigRevision:      testConfigRevision,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
			},
		}
		Expect(controllerutil.SetControllerReference(cluster, handNode, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, handNode)).To(Succeed())
		handNode.Status.PodName = "valkey-resume-edge-cases-0-0-0"
		handNode.Status.PodIP = "10.0.0.10"
		setNodeReady(handNode, true)
		Expect(k8sClient.Status().Update(ctx, handNode)).To(Succeed())

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valkey-resume-edge-cases-0-0-0",
				Namespace: key.Namespace,
				Labels:    valkeyNodeLabels(handNode),
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: serverContainerName, Image: "valkey/valkey:9.0.0"}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.0.0.11"
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod))).To(Succeed())
			deleteNode(handNodeKey)
			deleteNode(termNodeKey)
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			}))).To(Succeed())
		})

		recorder := events.NewFakeRecorder(100)
		r := &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      recorder,
			ValkeyClients: testValkeyClients(k8sClient),
			clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
				return &valkey.ClusterState{}
			},
		}

		By("unpausing a hand-paused node with a stale IP enters Resuming")
		stop, requeue, err := r.resumeIfPaused(ctx, cluster.DeepCopy())
		Expect(err).NotTo(HaveOccurred())
		Expect(stop).To(BeTrue())
		Expect(requeue).To(Equal(time.Second))
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonResuming))

		By("refreshing the non-deleting node clears Resuming even while the terminating node still holds a stale IP")
		Expect(k8sClient.Get(ctx, handNodeKey, handNode)).To(Succeed())
		handNode.Status.PodIP = "10.0.0.11"
		Expect(k8sClient.Status().Update(ctx, handNode)).To(Succeed())
		stop, requeue, err = r.resumeIfPaused(ctx, cluster.DeepCopy())
		Expect(err).NotTo(HaveOccurred())
		Expect(stop).To(BeFalse())
		Expect(requeue).To(BeZero())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationResumed")))

		By("lagged cache reading ReconciliationPaused after API removal syncs live conditions without duplicating ReconciliationResumed")
		staleCluster := cluster.DeepCopy()
		staleCluster.Status.Conditions = nil
		setCondition(staleCluster, valkeyiov1alpha1.ConditionReconciliationPaused, valkeyiov1alpha1.ReasonResuming, "Waiting", metav1.ConditionFalse)
		stop, requeue, err = r.resumeIfPaused(ctx, staleCluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(stop).To(BeFalse())
		Expect(requeue).To(BeZero())
		Expect(meta.FindStatusCondition(staleCluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)).To(BeNil())
		Expect(meta.IsStatusConditionTrue(staleCluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)).To(BeTrue(),
			"live conditions must be preserved rather than overwritten with stale cache conditions")
		Expect(drainEvents(recorder)).To(BeEmpty())

		By("concurrent re-pause on the API server prevents a lagged resume pass from proceeding")
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cluster.Annotations = map[string]string{valkeyiov1alpha1.AnnotationPauseReconciliation: "true"}
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		laggedUnpaused := cluster.DeepCopy()
		delete(laggedUnpaused.Annotations, valkeyiov1alpha1.AnnotationPauseReconciliation)
		setCondition(laggedUnpaused, valkeyiov1alpha1.ConditionReconciliationPaused, valkeyiov1alpha1.ReasonResuming, "Waiting", metav1.ConditionFalse)
		stop, requeue, err = r.resumeIfPaused(ctx, laggedUnpaused)
		Expect(err).NotTo(HaveOccurred())
		Expect(stop).To(BeTrue())
		Expect(requeue).To(Equal(pausedRequeue))
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)).To(BeTrue())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("ReconciliationPaused")))
	})

	It("selectNodePod prefers non-terminating pods deterministically and treats terminating pods as not ready", func() {
		now := metav1.Now()
		older := metav1.NewTime(now.Add(-time.Minute))
		terminating := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-a", CreationTimestamp: now, DeletionTimestamp: &now},
		}
		liveOlder := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-b", CreationTimestamp: older},
		}
		liveNewer := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-c", CreationTimestamp: now},
		}
		picked := selectNodePod([]corev1.Pod{terminating, liveOlder, liveNewer})
		Expect(picked).NotTo(BeNil())
		Expect(picked.Name).To(Equal("pod-c"))

		pickedReverse := selectNodePod([]corev1.Pod{liveNewer, liveOlder, terminating})
		Expect(pickedReverse).NotTo(BeNil())
		Expect(pickedReverse.Name).To(Equal("pod-c"))
	})

	It("refreshes stale PodIP and PodName on ValkeyNode Reconcile early-return paths so resume does not deadlock", func() {
		clusterKey := types.NamespacedName{Name: "resume-early-return", Namespace: "default"}
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterKey.Name, Namespace: clusterKey.Namespace, Annotations: pauseOn},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

		nodeKey := types.NamespacedName{Name: "resume-early-return-0-0", Namespace: "default"}
		node := withParentFields(&valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodeKey.Name,
				Namespace: nodeKey.Namespace,
				Labels: map[string]string{
					LabelCluster:    clusterKey.Name,
					LabelShardIndex: "0",
					LabelNodeIndex:  "0",
				},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				WorkloadType:     valkeyiov1alpha1.WorkloadTypeStatefulSet,
				WorkloadRevision: "old-rev",
			},
		})
		Expect(controllerutil.SetControllerReference(cluster, node, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		node.Status.PodName = "valkey-" + nodeKey.Name + "-old"
		node.Status.PodIP = "10.0.0.20"
		setNodeReady(node, true)
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valkey-" + nodeKey.Name + "-0",
				Namespace: nodeKey.Namespace,
				Labels:    valkeyNodeLabels(node),
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: serverContainerName, Image: "valkey/valkey:9.0.0"}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.0.0.21"
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionFalse}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod))).To(Succeed())
			deleteNode(nodeKey)
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterKey.Name, Namespace: clusterKey.Namespace},
			}))).To(Succeed())
		})

		clusterRecorder := events.NewFakeRecorder(100)
		cr := &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      clusterRecorder,
			ValkeyClients: testValkeyClients(k8sClient),
			clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
				return &valkey.ClusterState{}
			},
		}

		By("pausing and then starting resume while the node holds a stale PodIP")
		_, err := cr.Reconcile(ctx, reconcile.Request{NamespacedName: clusterKey})
		Expect(err).NotTo(HaveOccurred())
		_ = drainEvents(clusterRecorder)

		Expect(k8sClient.Get(ctx, clusterKey, cluster)).To(Succeed())
		delete(cluster.Annotations, valkeyiov1alpha1.AnnotationPauseReconciliation)
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		res, err := cr.Reconcile(ctx, reconcile.Request{NamespacedName: clusterKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(time.Second))
		Expect(k8sClient.Get(ctx, clusterKey, cluster)).To(Succeed())
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonResuming))

		By("driving ValkeyNode Reconcile through refuseDesiredSTSCreate errTransientRequeue")
		nr := &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
		}
		nodeRes, err := nr.Reconcile(ctx, reconcile.Request{NamespacedName: nodeKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(nodeRes.RequeueAfter).To(Equal(time.Second))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
			types.NamespacedName{Name: "valkey-" + nodeKey.Name, Namespace: nodeKey.Namespace}, &appsv1.StatefulSet{}))).To(BeTrue(),
			"refuseDesiredSTSCreate must return early without creating the StatefulSet")

		Expect(k8sClient.Get(ctx, nodeKey, node)).To(Succeed())
		Expect(node.Status.PodIP).To(Equal("10.0.0.21"))
		Expect(node.Status.PodName).To(Equal(pod.Name))
		Expect(nodeReady(node)).To(BeFalse())

		By("verifying resumeIfPaused now completes without manual node status edits")
		Expect(k8sClient.Get(ctx, clusterKey, cluster)).To(Succeed())
		stop, requeue, err := cr.resumeIfPaused(ctx, cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(stop).To(BeFalse())
		Expect(requeue).To(BeZero())
		Expect(k8sClient.Get(ctx, clusterKey, cluster)).To(Succeed())
		Expect(meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)).To(BeNil())
		Expect(drainEvents(clusterRecorder)).To(ContainElement(ContainSubstring("ReconciliationResumed")))
	})

	It("skips a paused ValkeyNode without creating its workload", func() {
		key := types.NamespacedName{Name: "paused-node", Namespace: "default"}
		Expect(k8sClient.Create(ctx, &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Annotations: pauseOn, OwnerReferences: testParentRefs()},
			Spec:       valkeyiov1alpha1.ValkeyNodeSpec{SharedConfigMapName: testSharedConfigMapName, ConfigRevision: testConfigRevision, WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet},
		})).To(Succeed())
		DeferCleanup(func() { deleteNode(key) })

		r := &ValkeyNodeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100)}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(pausedRequeue))

		Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
			types.NamespacedName{Name: "valkey-" + key.Name, Namespace: key.Namespace}, &appsv1.StatefulSet{}))).To(BeTrue())
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, key, node)).To(Succeed())
		Expect(node.Finalizers).To(BeEmpty())
		Expect(node.Status).To(Equal(valkeyiov1alpha1.ValkeyNodeStatus{}))
	})
	It("maintains persistence finalizers before pausing a node", func() {
		key := types.NamespacedName{Name: "paused-persistent-node", Namespace: "default"}
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Annotations: pauseOn, OwnerReferences: testParentRefs()},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				ConfigRevision:      testConfigRevision,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size: resource.MustParse("1Gi"), ReclaimPolicy: new(valkeyiov1alpha1.PersistenceReclaimPolicyDelete),
				},
			},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { deleteNode(key) })
		r := &ValkeyNodeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100)}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(time.Second))
		Expect(k8sClient.Get(ctx, key, node)).To(Succeed())
		Expect(node.Finalizers).To(ContainElement(persistentVolumeCleanupFinalizer))

		res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(pausedRequeue))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
			types.NamespacedName{Name: "valkey-" + key.Name, Namespace: key.Namespace}, &appsv1.StatefulSet{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, key, node)).To(Succeed())
		Expect(node.Status).To(Equal(valkeyiov1alpha1.ValkeyNodeStatus{}))
	})

	It("returns only an error when pause propagation fails", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "pause-error", Namespace: "default", Annotations: pauseOn},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, cluster)).To(Succeed()) })
		withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		r := &ValkeyClusterReconciler{Client: interceptor.NewClient(withWatch, interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return fmt.Errorf("pause propagation failed")
			},
		})}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).To(MatchError("pause propagation failed"))
		Expect(res.RequeueAfter).To(BeZero())
	})

	It("keeps reconciling a sibling cluster in the same namespace", func() {
		r := &ValkeyClusterReconciler{
			Client: k8sClient, APIReader: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100),
		}
		for _, paused := range []bool{true, false} {
			name := "pause-sibling"
			annotations := map[string]string{}
			if paused {
				name = "pause-neighbor"
				annotations = pauseOn
			}
			cluster := &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Annotations: annotations},
				Spec: valkeyiov1alpha1.ValkeyClusterSpec{
					Shards: 1,
					ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
						Name:     "app",
						Password: &valkeyiov1alpha1.ACLUserPassword{Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: new("pause-app-password")}},
					}}},
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, cluster)).To(Succeed()) })
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
			service := &corev1.Service{}
			key := types.NamespacedName{Name: headlessServiceName(name), Namespace: "default"}
			if paused {
				Expect(err).NotTo(HaveOccurred())
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, service))).To(BeTrue())
			} else {
				// The sibling reaches ACL resolution after creating its Service;
				// a missing app password stops it before any Valkey connection.
				Expect(err).To(HaveOccurred())
				Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
			}
		}
	})

})
