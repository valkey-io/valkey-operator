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
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: 1},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		cluster.Status.Shards = 3
		cluster.Status.ReadyShards = 3
		cluster.Status.State = valkeyiov1alpha1.ClusterStateReady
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
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(time.Second))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
			types.NamespacedName{Name: headlessServiceName(key.Name), Namespace: key.Namespace}, &corev1.Service{}))).To(BeTrue(), "resume yields before normal cluster work")

		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cond = meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonPauseAnnotationNotSet))
		Expect(k8sClient.Get(ctx, nodeKey, node)).To(Succeed())
		Expect(node.Annotations).NotTo(HaveKey(valkeyiov1alpha1.AnnotationPauseReconciliation))
		Expect(recorder.Events).To(Receive(ContainSubstring("ReconciliationResumed")))

		By("reconciling again: no second resume, the pass carries on")
		events := len(recorder.Events)
		res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(Equal(time.Second))
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cond = meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		for len(recorder.Events) > events {
			Expect(<-recorder.Events).NotTo(ContainSubstring("ReconciliationResumed"))
		}

		By("pausing again from the False condition")
		cluster.Annotations[valkeyiov1alpha1.AnnotationPauseReconciliation] = "true"
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(pausedRequeue))
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		cond = meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonPauseAnnotationSet))
		Expect(recorder.Events).To(Receive(ContainSubstring("ReconciliationPaused")))
	})

	It("reports a cluster that is not paused as False on its first status write", func() {
		key := types.NamespacedName{Name: "never-paused", Namespace: "default"}
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards: 1,
				ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
					Name:     "app",
					Password: &valkeyiov1alpha1.ACLUserPassword{Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: "never-paused-password"}},
				}}},
			},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, cluster))).To(Succeed())
		})
		recorder := events.NewFakeRecorder(100)
		r := &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      recorder,
			ValkeyClients: testValkeyClients(k8sClient),
		}

		By("reconciling a cluster that has never been paused")
		// The missing app password stops the pass at ACL resolution; the error
		// path still writes status, which is where the condition lands.
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).To(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		ready := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Reason).To(Equal(valkeyiov1alpha1.ReasonUsersAclError))
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonPauseAnnotationNotSet))
		for len(recorder.Events) > 0 {
			event := <-recorder.Events
			Expect(event).NotTo(ContainSubstring("ReconciliationPaused"))
			Expect(event).NotTo(ContainSubstring("ReconciliationResumed"))
		}

		By("keeping the saved status of a cluster that predates the False report")
		// An operator upgrade: saved status, no pause condition yet. The pass
		// fails ACL resolution as before, which is unrelated to the pause
		// report: the stored shard count stays, the False condition lands with
		// it, and no resume event fires.
		upgradeKey := types.NamespacedName{Name: "upgraded-cluster", Namespace: "default"}
		upgraded := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: upgradeKey.Name, Namespace: upgradeKey.Namespace},
			Spec:       *cluster.Spec.DeepCopy(),
		}
		*upgraded.Spec.ACL.Users[0].Password.Secret = valkeyiov1alpha1.PasswordSecretSpec{Name: "upgraded-password"}
		Expect(k8sClient.Create(ctx, upgraded)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, upgraded))).To(Succeed())
		})
		upgraded.Status.Shards = 1
		Expect(k8sClient.Status().Update(ctx, upgraded)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: upgradeKey})
		Expect(err).To(HaveOccurred())
		Expect(k8sClient.Get(ctx, upgradeKey, upgraded)).To(Succeed())
		Expect(upgraded.Status.Shards).To(Equal(int32(1)))
		cond = meta.FindStatusCondition(upgraded.Status.Conditions, valkeyiov1alpha1.ConditionReconciliationPaused)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonPauseAnnotationNotSet))
		for len(recorder.Events) > 0 {
			event := <-recorder.Events
			Expect(event).NotTo(ContainSubstring("ReconciliationPaused"))
			Expect(event).NotTo(ContainSubstring("ReconciliationResumed"))
		}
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
					Size: resource.MustParse("1Gi"), ReclaimPolicy: valkeyiov1alpha1.PersistenceReclaimPolicyDelete,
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
						Password: &valkeyiov1alpha1.ACLUserPassword{Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: "pause-app-password"}},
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
