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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	testutils "github.com/valkey-io/valkey-operator/test/utils"
)

var _ = Describe("Roll of a Ready pod the operator cannot reach", func() {
	ctx := context.Background()

	var (
		// Each spec gets its own cluster: envtest has no garbage collector to
		// remove the last one's ConfigMap.
		specs        int
		resourceName string
		key          types.NamespacedName
		reconciler   *ValkeyClusterReconciler
		cluster      *valkeyiov1alpha1.ValkeyCluster
	)

	getNode := func(nodeIndex int) *valkeyiov1alpha1.ValkeyNode {
		GinkgoHelper()
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: valkeyNodeName(resourceName, 0, nodeIndex), Namespace: "default"}, node)).To(Succeed())
		return node
	}
	// setStatus records the node's pod and readiness. nodeReady is the
	// ValkeyNode's Ready condition; serverReady is the pod's server container.
	setStatus := func(nodeIndex int, podIP string, nodeReady, serverReady bool) {
		GinkgoHelper()
		node := getNode(nodeIndex)
		pod := &corev1.Pod{}
		podKey := types.NamespacedName{Name: node.Name + "-0", Namespace: "default"}
		if err := k8sClient.Get(ctx, podKey, pod); apierrors.IsNotFound(err) {
			pod = &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainerName, Image: "valkey"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod) })
		} else {
			Expect(err).NotTo(HaveOccurred())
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
	setRevision := func(nodeIndex int, revision string) {
		GinkgoHelper()
		node := getNode(nodeIndex)
		node.Spec.WorkloadRevision = revision
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
	}

	BeforeEach(func() {
		specs++
		resourceName = fmt.Sprintf("unreachable-roll-%d", specs)
		key = types.NamespacedName{Name: resourceName, Namespace: "default"}
		cluster = &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: ptr.To[int32](1)},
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

		// envtest has no Valkey to dial: the scrape reaches neither pod.
		scraped := &valkey.ClusterState{}
		scraped.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)
		scraped.NoteIncompleteForTesting("10.0.0.2", "", valkey.FailedConnection)
		reconciler = &ValkeyClusterReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			Recorder:      events.NewFakeRecorder(200),
			ValkeyClients: testValkeyClients(k8sClient),
			clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
				return scraped
			},
		}

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		setStatus(0, "10.0.0.1", true, true)
		setStatus(1, "10.0.0.2", true, true)
	})

	It("holds the roll and names the node, and rolls it once its server is not ready", func() {
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		setRevision(0, "stale")
		setRevision(1, "stale")

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		progressing := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		Expect(progressing).NotTo(BeNil())
		Expect(progressing.Reason).To(Equal(valkeyiov1alpha1.ReasonUpdatingNodes))
		Expect(progressing.Message).To(Equal("Updating ValkeyNodes: the roll of shard 0 node " + valkeyNodeName(resourceName, 0, 1) +
			" (role unknown) is waiting, the operator cannot reach its pod, whose server container is ready"))
		Expect(getNode(0).Spec.WorkloadRevision).To(Equal("stale"))
		Expect(getNode(1).Spec.WorkloadRevision).To(Equal("stale"))

		By("holding while the ValkeyNode is not Ready but its server container is, as with an unready sidecar")
		setStatus(1, "10.0.0.2", false, true)
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(getNode(1).Spec.WorkloadRevision).To(Equal("stale"))
		Expect(getNode(0).Spec.WorkloadRevision).To(Equal("stale"))

		By("rolling a pod whose server container is not ready, as a crash-looping one")
		setStatus(1, "10.0.0.2", false, false)
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(getNode(1).Spec.WorkloadRevision).NotTo(Equal("stale"))
		Expect(getNode(0).Spec.WorkloadRevision).To(Equal("stale"))
	})

	It("walks on past the held node to roll a member of its shard whose server is not ready", func() {
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		setRevision(0, "stale")
		setRevision(1, "stale")
		// Index order walks 0-1 first: it holds, and 0-0 crash-loops behind it.
		setStatus(0, "10.0.0.1", false, false)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(getNode(1).Spec.WorkloadRevision).To(Equal("stale"))
		Expect(getNode(0).Spec.WorkloadRevision).NotTo(Equal("stale"))
		updated := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		progressing := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
		Expect(progressing).NotTo(BeNil())
		Expect(progressing.Message).To(Equal("Updating ValkeyNodes: the roll of shard 0 node " + valkeyNodeName(resourceName, 0, 1) +
			" (role unknown) is waiting, the operator cannot reach its pod, whose server container is ready"))
	})

	It("lets a WorkloadRevision backfill through, since the pod does not restart", func() {
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		current := getNode(1).Spec.WorkloadRevision
		setRevision(1, "stale")
		// The workload already runs the current template.
		observed := map[string]observedWorkloadTemplate{valkeyNodeName(resourceName, 0, 1): {hash: current}}
		state := &valkey.ClusterState{}
		state.NoteIncompleteForTesting("10.0.0.2", "", valkey.FailedConnection)

		result, err := reconciler.reconcileValkeyNode(ctx, cluster, 0, 1, state, observed, "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(nodeRequeued))
		Expect(getNode(1).Spec.WorkloadRevision).To(Equal(current))
	})
})
