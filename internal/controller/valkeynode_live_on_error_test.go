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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	testutils "github.com/valkey-io/valkey-operator/test/utils"
)

var _ = Describe("ValkeyNode live settings on PVC and workload errors", func() {
	ctx := context.Background()

	const rolledOutRevision = "rev-1"

	markStatefulSetRolledOut := func(node *valkeyiov1alpha1.ValkeyNode) {
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: valkeyNodeResourceName(node)}, sts)).To(Succeed())
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.UpdatedReplicas, sts.Status.AvailableReplicas = 1, 1, 1, 1
		sts.Status.CurrentRevision, sts.Status.UpdateRevision = rolledOutRevision, rolledOutRevision
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
	}

	markDeploymentRolledOut := func(node *valkeyiov1alpha1.ValkeyNode) {
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: valkeyNodeResourceName(node)}, dep)).To(Succeed())
		dep.Status.ObservedGeneration = dep.Generation
		dep.Status.Replicas, dep.Status.ReadyReplicas, dep.Status.UpdatedReplicas, dep.Status.AvailableReplicas = 1, 1, 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}

	createReadyPod := func(node *valkeyiov1alpha1.ValkeyNode, name, ip string) *corev1.Pod {
		labels := valkeyNodeLabels(node)
		if node.Spec.WorkloadType == valkeyiov1alpha1.WorkloadTypeStatefulSet {
			labels[appsv1.StatefulSetRevisionLabel] = rolledOutRevision
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: node.Namespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: serverContainerName, Image: "valkey/valkey:9.0.0"}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = ip
		pod.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		return pod
	}

	cleanupNodeObjects := func(node *valkeyiov1alpha1.ValkeyNode) {
		key := types.NamespacedName{Name: valkeyNodeResourceName(node), Namespace: node.Namespace}
		_ = k8sClient.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
		_ = k8sClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
		_ = k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: nodeConfigMapName(node.Name), Namespace: node.Namespace}})
		pvc := &corev1.PersistentVolumeClaim{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: valkeyNodePVCName(node), Namespace: node.Namespace}, pvc); err == nil {
			if len(pvc.Finalizers) > 0 {
				pvc.Finalizers = nil
				_ = k8sClient.Update(ctx, pvc)
			}
			_ = k8sClient.Delete(ctx, pvc)
		}
		stored := &valkeyiov1alpha1.ValkeyNode{}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(node), stored); err == nil {
			if len(stored.Finalizers) > 0 {
				stored.Finalizers = nil
				_ = k8sClient.Update(ctx, stored)
			}
			_ = k8sClient.Delete(ctx, stored)
		}
	}

	It("applies live config and ACL and updates status while a PVC resize is refused", func() {
		const aclSecretName = "pvc-err-live-acl"
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: aclSecretName, Namespace: "default"},
			Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@all\n")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, secret) }()

		node := withParentFields(&valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pvc-err-live-0-1",
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    "pvc-err-live",
					LabelShardIndex: "0",
					LabelNodeIndex:  "1",
				},
				OwnerReferences: testParentRefs(),
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				UsersACLSecretName:  aclSecretName,
				Persistence:         &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("1Gi")},
			},
		})
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		defer cleanupNodeObjects(node)

		By("bootstrapping the PVC, StatefulSet, and a running pod")
		bootstrapFake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
		bootstrap := &ValkeyNodeReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(10),
			resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
				return RoleReplica
			},
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return bootstrapFake, nil
			},
		}
		_, err := bootstrap.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())

		pvcKey := types.NamespacedName{Name: valkeyNodePVCName(node), Namespace: node.Namespace}
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())

		markStatefulSetRolledOut(node)
		pod := createReadyPod(node, "pvc-err-live-pod", "10.0.0.41")
		defer func() { _ = k8sClient.Delete(ctx, pod) }()

		_, err = bootstrap.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())
		readyBefore := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), readyBefore)).To(Succeed())
		Expect(readyBefore.Status.Ready).To(BeTrue(), "baseline rolled-out workload must be Ready before the refused PVC update")

		By("growing persistence.size and adding a live config key while PVC Update is refused")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
		node.Spec.Persistence.Size = resource.MustParse("2Gi")
		node.Spec.Config = map[string]string{"maxmemory-policy": "allkeys-lru"}
		Expect(k8sClient.Update(ctx, node)).To(Succeed())

		withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		pvcErr := apierrors.NewForbidden(
			schema.GroupResource{Resource: "persistentvolumeclaims"},
			pvcKey.Name,
			apierrors.NewBadRequest("storageclass does not allow volume expansion"),
		)
		stsUpdates := 0
		recorder := events.NewFakeRecorder(10)
		fake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
		r := &ValkeyNodeReconciler{
			Client: interceptor.NewClient(withWatch, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						return pvcErr
					}
					if _, ok := obj.(*appsv1.StatefulSet); ok {
						stsUpdates++
					}
					return c.Update(ctx, obj, opts...)
				},
			}),
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  recorder,
			resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
				return RoleReplica
			},
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return fake, nil
			},
		}

		for range 2 {
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
			Expect(err).To(MatchError(ContainSubstring("storageclass does not allow volume expansion")))
		}

		Expect(stsUpdates).To(BeZero(), "workload reconciliation must be skipped while the PVC update fails")
		Expect(fake.params).To(Equal(map[string]string{"maxmemory-policy": "allkeys-lru"}))
		Expect(fake.aclLoads).To(Equal(2))

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.Status.Ready).To(BeFalse())
		Expect(updated.Status.ObservedGeneration).To(Equal(updated.Generation))
		Expect(updated.Status.PodIP).To(Equal("10.0.0.41"))
		Expect(updated.Status.Role).To(Equal(RoleReplica))

		readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCond.Reason).To(Equal(reasonPersistentVolumeClaimError))

		sizeCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionPersistentVolumeClaimSizeReady)
		Expect(sizeCond).NotTo(BeNil())
		Expect(sizeCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(sizeCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPersistentVolumeClaimResizePending))

		liveCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionLiveConfigApplied)
		Expect(liveCond).NotTo(BeNil())
		Expect(liveCond.Status).To(Equal(metav1.ConditionTrue))

		aclCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
		Expect(aclCond).NotTo(BeNil())
		Expect(aclCond.Status).To(Equal(metav1.ConditionTrue))

		Expect(recorder.Events).To(HaveLen(1), "one warning event for the refused PVC update, not one per retry")
		Expect(<-recorder.Events).To(ContainSubstring("Warning PersistentVolumeClaimError Failed to reconcile PersistentVolumeClaim:"))
	})

	It("requeues every 10s while waiting for aclfile propagation during a refused PVC resize", func() {
		const aclSecretName = "pvc-err-acl-prop"
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: aclSecretName, Namespace: "default"},
			Data:       map[string][]byte{aclFilename: []byte("user bob on #bbb ~* +@read\n")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, secret) }()

		node := withParentFields(&valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pvc-err-prop-0-1",
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    "pvc-err-prop",
					LabelShardIndex: "0",
					LabelNodeIndex:  "1",
				},
				OwnerReferences: testParentRefs(),
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				UsersACLSecretName:  aclSecretName,
				Persistence:         &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("1Gi")},
			},
		})
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		defer cleanupNodeObjects(node)

		bootstrap := &ValkeyNodeReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(10),
		}
		_, err := bootstrap.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())

		pvcKey := types.NamespacedName{Name: valkeyNodePVCName(node), Namespace: node.Namespace}
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())

		pod := createReadyPod(node, "pvc-err-prop-pod", "10.0.0.42")
		defer func() { _ = k8sClient.Delete(ctx, pod) }()

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
		node.Spec.Persistence.Size = resource.MustParse("2Gi")
		Expect(k8sClient.Update(ctx, node)).To(Succeed())

		withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		pvcErr := apierrors.NewForbidden(
			schema.GroupResource{Resource: "persistentvolumeclaims"},
			pvcKey.Name,
			apierrors.NewBadRequest("resize forbidden"),
		)
		// Mounted aclfile still holds the old user on the first pass.
		fake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
		r := &ValkeyNodeReconciler{
			Client: interceptor.NewClient(withWatch, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						return pvcErr
					}
					return c.Update(ctx, obj, opts...)
				},
			}),
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(10),
			resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
				return RoleReplica
			},
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return fake, nil
			},
		}

		By("first pass: stale aclfile requeues after 10s with nil error rather than riding PVC backoff")
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(10 * time.Second))
		Expect(fake.aclLoads).To(Equal(1))

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.Status.Ready).To(BeFalse())
		readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Reason).To(Equal(reasonPersistentVolumeClaimError))
		aclCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
		Expect(aclCond).NotTo(BeNil())
		Expect(aclCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(aclCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPendingPropagation))

		By("second pass: mounted aclfile catches up, ACLApplied becomes True, and PVC error returns for backoff")
		fake.aclOnLoad = map[string][]string{"bob": {"bbb"}}
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).To(MatchError(ContainSubstring("resize forbidden")))
		Expect(fake.aclLoads).To(Equal(2))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		readyCond = testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Reason).To(Equal(reasonPersistentVolumeClaimError))
		aclCond = testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
		Expect(aclCond).NotTo(BeNil())
		Expect(aclCond.Status).To(Equal(metav1.ConditionTrue))
	})

	It("applies live config and ACL while a StatefulSet update is refused", func() {
		const aclSecretName = "sts-err-live-acl"
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: aclSecretName, Namespace: "default"},
			Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@read\n")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, secret) }()

		node := withParentFields(&valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sts-err-live-0-0",
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    "sts-err-live",
					LabelShardIndex: "0",
					LabelNodeIndex:  "0",
				},
				OwnerReferences: testParentRefs(),
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				UsersACLSecretName:  aclSecretName,
			},
		})
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		defer cleanupNodeObjects(node)

		bootstrapFake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
		bootstrap := &ValkeyNodeReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(10),
			resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return bootstrapFake, nil
			},
		}
		_, err := bootstrap.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())

		markStatefulSetRolledOut(node)
		pod := createReadyPod(node, "sts-err-live-pod", "10.0.0.43")
		defer func() { _ = k8sClient.Delete(ctx, pod) }()

		_, err = bootstrap.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())
		readyBefore := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), readyBefore)).To(Succeed())
		Expect(readyBefore.Status.Ready).To(BeTrue(), "baseline rolled-out workload must be Ready before the refused StatefulSet update")

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
		node.Spec.Image = "valkey/valkey:9.0.1"
		node.Spec.Config = map[string]string{"maxmemory-policy": "volatile-lru"}
		Expect(setDesiredWorkloadRevision(node)).To(Succeed())
		Expect(k8sClient.Update(ctx, node)).To(Succeed())

		withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		webhookErr := apierrors.NewForbidden(
			schema.GroupResource{Group: "apps", Resource: "statefulsets"},
			valkeyNodeResourceName(node),
			apierrors.NewBadRequest("admission webhook denied the request"),
		)
		recorder := events.NewFakeRecorder(10)
		fake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
		r := &ValkeyNodeReconciler{
			Client: interceptor.NewClient(withWatch, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*appsv1.StatefulSet); ok {
						return webhookErr
					}
					return c.Update(ctx, obj, opts...)
				},
			}),
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  recorder,
			resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return fake, nil
			},
		}

		for range 2 {
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
			Expect(err).To(MatchError(ContainSubstring("admission webhook denied the request")))
		}

		Expect(fake.params).To(Equal(map[string]string{"maxmemory-policy": "volatile-lru"}))
		Expect(fake.aclLoads).To(Equal(2))

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.Status.Ready).To(BeFalse())
		Expect(updated.Status.PodIP).To(Equal("10.0.0.43"))
		Expect(updated.Status.Role).To(Equal(RolePrimary))

		readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Reason).To(Equal("StatefulSetError"))

		aclCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
		Expect(aclCond).NotTo(BeNil())
		Expect(aclCond.Status).To(Equal(metav1.ConditionTrue))

		Expect(recorder.Events).To(HaveLen(1), "one warning event for the refused StatefulSet update")
		Expect(<-recorder.Events).To(ContainSubstring("Warning StatefulSetError Failed to reconcile workload:"))
	})

	It("applies live config and ACL while a Deployment update is refused", func() {
		const aclSecretName = "dep-err-live-acl"
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: aclSecretName, Namespace: "default"},
			Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@read\n")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, secret) }()

		node := withParentFields(&valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dep-err-live-0-0",
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    "dep-err-live",
					LabelShardIndex: "0",
					LabelNodeIndex:  "0",
				},
				OwnerReferences: testParentRefs(),
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeDeployment,
				UsersACLSecretName:  aclSecretName,
			},
		})
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		defer cleanupNodeObjects(node)

		bootstrapFake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
		bootstrap := &ValkeyNodeReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(10),
			resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return bootstrapFake, nil
			},
		}
		_, err := bootstrap.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())

		markDeploymentRolledOut(node)
		pod := createReadyPod(node, "dep-err-live-pod", "10.0.0.44")
		defer func() { _ = k8sClient.Delete(ctx, pod) }()

		_, err = bootstrap.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())
		readyBefore := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), readyBefore)).To(Succeed())
		Expect(readyBefore.Status.Ready).To(BeTrue(), "baseline rolled-out Deployment must be Ready before the refused update")

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
		node.Spec.Image = "valkey/valkey:9.0.1"
		node.Spec.Config = map[string]string{"maxmemory-policy": "allkeys-random"}
		Expect(setDesiredWorkloadRevision(node)).To(Succeed())
		Expect(k8sClient.Update(ctx, node)).To(Succeed())

		withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		webhookErr := apierrors.NewForbidden(
			schema.GroupResource{Group: "apps", Resource: "deployments"},
			valkeyNodeResourceName(node),
			apierrors.NewBadRequest("deployment webhook denied"),
		)
		recorder := events.NewFakeRecorder(10)
		fake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
		r := &ValkeyNodeReconciler{
			Client: interceptor.NewClient(withWatch, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						return webhookErr
					}
					return c.Update(ctx, obj, opts...)
				},
			}),
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  recorder,
			resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return fake, nil
			},
		}

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).To(MatchError(ContainSubstring("deployment webhook denied")))
		Expect(fake.params).To(Equal(map[string]string{"maxmemory-policy": "allkeys-random"}))
		Expect(fake.aclLoads).To(Equal(1))

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.Status.Ready).To(BeFalse())
		readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Reason).To(Equal("DeploymentError"))

		aclCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
		Expect(aclCond).NotTo(BeNil())
		Expect(aclCond.Status).To(Equal(metav1.ConditionTrue))

		Expect(recorder.Events).To(HaveLen(1))
		Expect(<-recorder.Events).To(ContainSubstring("Warning DeploymentError Failed to reconcile workload:"))
	})

	It("does not dial the pod when a PVC error happens before any pod is up", func() {
		const aclSecretName = "pvc-err-down-acl"
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: aclSecretName, Namespace: "default"},
			Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@all\n")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, secret) }()

		node := withParentFields(&valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pvc-err-down-0-0",
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    "pvc-err-down",
					LabelShardIndex: "0",
					LabelNodeIndex:  "0",
				},
				OwnerReferences: testParentRefs(),
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				UsersACLSecretName:  aclSecretName,
				Persistence:         &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("10Gi")},
			},
		})
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		defer cleanupNodeObjects(node)

		withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		pvcErr := apierrors.NewForbidden(
			schema.GroupResource{Resource: "persistentvolumeclaims"},
			valkeyNodePVCName(node),
			apierrors.NewBadRequest("exceeded quota"),
		)
		dialed := false
		recorder := events.NewFakeRecorder(10)
		r := &ValkeyNodeReconciler{
			Client: interceptor.NewClient(withWatch, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						return pvcErr
					}
					return c.Create(ctx, obj, opts...)
				},
			}),
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  recorder,
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				dialed = true
				return &fakeConfigClient{}, nil
			},
		}

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).To(MatchError(ContainSubstring("exceeded quota")))
		Expect(dialed).To(BeFalse())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.Status.Ready).To(BeFalse())
		readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Reason).To(Equal(reasonPersistentVolumeClaimError))
		Expect(recorder.Events).To(HaveLen(1))
		Expect(<-recorder.Events).To(ContainSubstring("Warning PersistentVolumeClaimError Failed to reconcile PersistentVolumeClaim:"))
	})

	It("requeues transiently without a warning event on stale-cache conflicts for PVC and StatefulSet updates", func() {
		node := withParentFields(&valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "conflict-requeue-0-0",
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    "conflict-requeue",
					LabelShardIndex: "0",
					LabelNodeIndex:  "0",
				},
				OwnerReferences: testParentRefs(),
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence:         &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("1Gi")},
			},
		})
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		defer cleanupNodeObjects(node)

		bootstrap := &ValkeyNodeReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(10),
			resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return &fakeConfigClient{}, nil
			},
		}
		_, err := bootstrap.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())

		pvcKey := types.NamespacedName{Name: valkeyNodePVCName(node), Namespace: node.Namespace}
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())

		markStatefulSetRolledOut(node)
		pod := createReadyPod(node, "conflict-requeue-pod", "10.0.0.45")
		defer func() { _ = k8sClient.Delete(ctx, pod) }()

		_, err = bootstrap.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())

		withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())

		By("StatefulSet update conflict requeues without emitting a Warning event")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
		node.Spec.Image = "valkey/valkey:9.0.1"
		Expect(setDesiredWorkloadRevision(node)).To(Succeed())
		Expect(k8sClient.Update(ctx, node)).To(Succeed())

		stsIntercepted := false
		stsRecorder := events.NewFakeRecorder(10)
		stsReconciler := &ValkeyNodeReconciler{
			Client: interceptor.NewClient(withWatch, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*appsv1.StatefulSet); ok {
						stsIntercepted = true
						return apierrors.NewConflict(appsv1.Resource("statefulsets"), obj.GetName(), apierrors.NewBadRequest("stale"))
					}
					return c.Update(ctx, obj, opts...)
				},
			}),
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  stsRecorder,
		}
		res, err := stsReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())
		Expect(stsIntercepted).To(BeTrue())
		Expect(res.RequeueAfter).To(Equal(time.Second))
		Expect(stsRecorder.Events).To(BeEmpty())

		By("PVC update conflict requeues without emitting a Warning event")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
		node.Spec.Persistence.Size = resource.MustParse("2Gi")
		Expect(k8sClient.Update(ctx, node)).To(Succeed())

		pvcIntercepted := false
		pvcRecorder := events.NewFakeRecorder(10)
		pvcReconciler := &ValkeyNodeReconciler{
			Client: interceptor.NewClient(withWatch, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						pvcIntercepted = true
						return apierrors.NewConflict(corev1.Resource("persistentvolumeclaims"), obj.GetName(), apierrors.NewBadRequest("stale"))
					}
					return c.Update(ctx, obj, opts...)
				},
			}),
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  pvcRecorder,
		}
		res, err = pvcReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		Expect(err).NotTo(HaveOccurred())
		Expect(pvcIntercepted).To(BeTrue())
		Expect(res.RequeueAfter).To(Equal(time.Second))
		Expect(pvcRecorder.Events).To(BeEmpty())
	})
})
