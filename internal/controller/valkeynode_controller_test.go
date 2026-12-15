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
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	testutils "github.com/valkey-io/valkey-operator/test/utils"
)

// testParentRefs returns a ValkeyCluster controller ownerReference, so the
// ValkeyNode controller reconciles the node. envtest has no garbage collector,
// so the owner does not have to exist.
func testParentRefs() []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion: valkeyiov1alpha1.GroupVersion.String(),
		Kind:       "ValkeyCluster",
		Name:       "parent-cluster",
		UID:        "parent-uid",
		Controller: new(true),
	}}
}

var _ = Describe("ValkeyNode Controller", func() {
	Context("When reconciling a resource", func() {
		const resourceName = "test-valkeynode"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}
		statefulSetName := types.NamespacedName{
			Name:      "valkey-" + resourceName,
			Namespace: "default",
		}
		nodeConfigName := types.NamespacedName{
			Name:      nodeConfigMapName(resourceName),
			Namespace: "default",
		}
		secretName := types.NamespacedName{
			Name:      getInternalSecretName(resourceName),
			Namespace: "default",
		}
		cleanupManagedPVC := func() {
			pvcName := types.NamespacedName{Name: statefulSetName.Name + "-data", Namespace: statefulSetName.Namespace}
			pvc := &corev1.PersistentVolumeClaim{}
			if err := k8sClient.Get(ctx, pvcName, pvc); err == nil {
				if len(pvc.Finalizers) > 0 {
					pvc.Finalizers = nil
					Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
				}
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pvc))).To(Succeed())
				Eventually(func() bool {
					return apierrors.IsNotFound(k8sClient.Get(ctx, pvcName, &corev1.PersistentVolumeClaim{}))
				}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())
			}
		}
		recreateNode := func(spec valkeyiov1alpha1.ValkeyNodeSpec) {
			node := &valkeyiov1alpha1.ValkeyNode{}
			if err := k8sClient.Get(ctx, typeNamespacedName, node); err == nil {
				node.Finalizers = nil
				Expect(k8sClient.Update(ctx, node)).To(Succeed())
				Expect(k8sClient.Delete(ctx, node)).To(Succeed())
				Eventually(func() bool {
					return apierrors.IsNotFound(k8sClient.Get(ctx, typeNamespacedName, &valkeyiov1alpha1.ValkeyNode{}))
				}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())
			}

			node = &valkeyiov1alpha1.ValkeyNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName,
					Namespace: "default",
					Labels: map[string]string{
						LabelCluster: resourceName,
					},
					OwnerReferences: testParentRefs(),
				},
				Spec: spec,
			}
			if spec.ConfigRevision == "" {
				withParentFields(node)
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
		}

		BeforeEach(func() {
			By("creating the custom resource for the Kind ValkeyNode")
			node := &valkeyiov1alpha1.ValkeyNode{}
			err := k8sClient.Get(ctx, typeNamespacedName, node)
			if err != nil && apierrors.IsNotFound(err) {
				resource := &valkeyiov1alpha1.ValkeyNode{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: "default",
						Labels: map[string]string{
							LabelCluster: resourceName,
						},
						OwnerReferences: testParentRefs(),
					},
					Spec: valkeyiov1alpha1.ValkeyNodeSpec{
						SharedConfigMapName: testSharedConfigMapName,
						ConfigRevision:      testConfigRevision,
						WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
					},
				}
				Expect(k8sClient.Create(ctx, withParentFields(resource))).To(Succeed())
			}
			By("creating the ACL secret")
			secret := &corev1.Secret{}
			err = k8sClient.Get(ctx, secretName, secret)
			if err != nil && apierrors.IsNotFound(err) {
				secret = &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      getInternalSecretName(resourceName),
						Namespace: "default",
					},
					Type: AclSecretType,
				}
				Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			}
		})

		AfterEach(func() {
			// Delete owned resources explicitly — envtest does not run garbage collection.
			for _, name := range []types.NamespacedName{nodeConfigName} {
				cm := &corev1.ConfigMap{}
				if err := k8sClient.Get(ctx, name, cm); err == nil {
					Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
					Eventually(func() bool {
						return apierrors.IsNotFound(k8sClient.Get(ctx, name, &corev1.ConfigMap{}))
					}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())
				}
			}
			sts := &appsv1.StatefulSet{}
			if err := k8sClient.Get(ctx, statefulSetName, sts); err == nil {
				Expect(k8sClient.Delete(ctx, sts)).To(Succeed())
				Eventually(func() bool {
					return apierrors.IsNotFound(k8sClient.Get(ctx, statefulSetName, &appsv1.StatefulSet{}))
				}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())
			}
			cleanupManagedPVC()

			node := &valkeyiov1alpha1.ValkeyNode{}
			if err := k8sClient.Get(ctx, typeNamespacedName, node); err == nil {
				node.Finalizers = nil
				Expect(k8sClient.Update(ctx, node)).To(Succeed())
				Expect(k8sClient.Delete(ctx, node)).To(Succeed())
				Eventually(func() bool {
					return apierrors.IsNotFound(k8sClient.Get(ctx, typeNamespacedName, &valkeyiov1alpha1.ValkeyNode{}))
				}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())
			}

			secret := &corev1.Secret{}
			if err := k8sClient.Get(ctx, secretName, secret); err == nil {
				Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
				Eventually(func() bool {
					return apierrors.IsNotFound(k8sClient.Get(ctx, secretName, &corev1.Secret{}))
				}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())
			}
		})

		It("should create the node ConfigMap and StatefulSet on first reconcile", func() {
			By("Reconciling the created resource")
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("verifying the node ConfigMap holds the pinned revision and live.conf")
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			nodeCM := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, nodeConfigName, nodeCM)).To(Succeed())
			Expect(nodeCM.Data).To(HaveKey(configRevisionFileKey(node.Spec.ConfigRevision)))
			Expect(nodeCM.Data).To(HaveKey(liveConfigFileKey))
			Expect(metav1.IsControlledBy(nodeCM, node)).To(BeTrue())

			By("verifying the StatefulSet was created with correct labels")
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", resourceName))
			Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue("app.kubernetes.io/component", "valkey-node"))
		})

		It("applies podMetadata to the pod template and keeps it out of the selector", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				PodMetadata: &valkeyiov1alpha1.EmbeddedObjectMetadata{
					Labels:      map[string]valkeyiov1alpha1.LabelValue{"team": "data"},
					Annotations: map[string]string{"example.com/owner": "data"},
				},
			})
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			By("creating the StatefulSet with the pod metadata")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue("team", "data"))
			Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue(LabelCluster, resourceName))
			Expect(sts.Spec.Template.Annotations).To(HaveKeyWithValue("example.com/owner", "data"))
			Expect(sts.Spec.Selector.MatchLabels).NotTo(HaveKey("team"))
			selector := sts.Spec.Selector.DeepCopy()

			By("changing a pod label, which the immutable selector must not follow")
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			node.Spec.PodMetadata.Labels["team"] = "platform"
			Expect(setDesiredWorkloadRevision(node)).To(Succeed())
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue("team", "platform"))
			Expect(sts.Spec.Selector).To(Equal(selector))

			By("leaving the StatefulSet alone on a no-op reconcile")
			updatedResourceVersion := sts.ResourceVersion
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.ResourceVersion).To(Equal(updatedResourceVersion))
		})

		It("should not update the StatefulSet on reconciles when nothing changed", func() {
			// Count StatefulSet Updates since a no-op Update does not bump resourceVersion.
			withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			stsUpdates := 0
			r := &ValkeyNodeReconciler{
				Client: interceptor.NewClient(withWatch, interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if _, ok := obj.(*appsv1.StatefulSet); ok {
							stsUpdates++
						}
						return c.Update(ctx, obj, opts...)
					},
				}),
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			By("creating the StatefulSet on first reconcile")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			createdResourceVersion := sts.ResourceVersion

			// The API server fills in defaults (podManagementPolicy,
			// updateStrategy, imagePullPolicy, ...) when the StatefulSet is
			// stored. The desired spec must carry the same values, or every
			// reconcile sees a difference and sends an Update.
			By("reconciling again without any spec change")
			for range 3 {
				_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
				Expect(err).NotTo(HaveOccurred())
			}

			Expect(stsUpdates).To(BeZero(), "a reconcile with no changes must not send a StatefulSet Update")
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.ResourceVersion).To(Equal(createdResourceVersion),
				"a reconcile with no changes must not write the StatefulSet")
		})

		It("should set Ready=false with PodNotReady condition when no pod exists", func() {
			By("Reconciling the created resource")
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("checking the ValkeyNode status reflects no running pod")
			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())

			expectNodeReady(updated, false)
			Expect(updated.Status.PodName).To(BeEmpty())

			readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPodNotReady))
		})

		It("should reconcile the StatefulSet and set Ready=false when the Service name is taken", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Service:             &valkeyiov1alpha1.ValkeyNodeServiceSpec{},
			})
			foreign := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: statefulSetName.Name, Namespace: statefulSetName.Namespace},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{"app": "mine"},
					Ports:    []corev1.ServicePort{{Name: appName, Port: DefaultPort}},
				},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, foreign) }()

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).To(MatchError(ContainSubstring("is not owned by ValkeyNode")))

			Expect(k8sClient.Get(ctx, statefulSetName, &appsv1.StatefulSet{})).To(Succeed())

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			expectNodeReady(updated, false)
			readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPodNotReady))

			got := &corev1.Service{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), got)).To(Succeed())
			Expect(got.OwnerReferences).To(BeEmpty())
		})

		It("should apply live config and ACL when the Service name is taken and the pod is up", func() {
			const aclSecret = "taken-service-acl"
			const aclFile = "user alice on #aaa ~* +@all\n"
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Service:             &valkeyiov1alpha1.ValkeyNodeServiceSpec{},
				UsersACLSecretName:  aclSecret,
				Config:              map[string]string{"maxmemory-policy": "allkeys-lru"},
			})
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: aclSecret, Namespace: "default"},
				Data:       map[string][]byte{aclFilename: []byte(aclFile)},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, secret) }()

			foreign := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: statefulSetName.Name, Namespace: statefulSetName.Namespace},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{"app": "mine"},
					Ports:    []corev1.ServicePort{{Name: appName, Port: DefaultPort}},
				},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, foreign) }()

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			// The pod exists before the StatefulSet, so creating it needs a matching Spec.WorkloadRevision.
			Expect(setDesiredWorkloadRevision(node)).To(Succeed())
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName + "-pod",
					Namespace: "default",
					Labels:    valkeyNodeLabels(node),
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "valkey/valkey:9.0.0"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, pod) }()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
			pod.Status.PodIP = "10.0.0.8"
			pod.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			fake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
			r := &ValkeyNodeReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
				resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
					return RolePrimary
				},
				newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
					return fake, nil
				},
			}
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))
			Expect(fake.aclLoads).To(Equal(1))
			Expect(fake.params).To(Equal(map[string]string{"maxmemory-policy": "allkeys-lru"}))

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			expectNodeReady(updated, false)
			readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPodNotReady))
			aclCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
			Expect(aclCond).NotTo(BeNil())
			Expect(aclCond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should apply live config and ACL when the node's ConfigMap name is taken and the pod is up", func() {
			const aclSecret = "taken-configmap-acl"
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				UsersACLSecretName:  aclSecret,
				Config:              map[string]string{"maxmemory-policy": "allkeys-lru"},
			})
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: aclSecret, Namespace: "default"},
				Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@all\n")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, secret) }()

			foreign := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: nodeConfigName.Name, Namespace: nodeConfigName.Namespace},
				Data:       map[string]string{"readiness-check.sh": "echo ok"},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName + "-cm-pod",
					Namespace: "default",
					Labels:    valkeyNodeLabels(node),
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "valkey/valkey:9.0.0"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, pod) }()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
			pod.Status.PodIP = "10.0.0.10"
			pod.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			fake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
			r := &ValkeyNodeReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
				resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
					return RolePrimary
				},
				newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
					return fake, nil
				},
			}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).To(MatchError(ContainSubstring("is not owned by ValkeyNode")))
			Expect(fake.aclLoads).To(Equal(1))
			Expect(fake.params).To(Equal(map[string]string{"maxmemory-policy": "allkeys-lru"}))

			got := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, nodeConfigName, got)).To(Succeed())
			Expect(got.Data).To(Equal(foreign.Data))
			Expect(k8sClient.Get(ctx, statefulSetName, &appsv1.StatefulSet{})).NotTo(Succeed())

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			expectNodeReady(updated, false)
			readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonConfigMapError))
			aclCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
			Expect(aclCond).NotTo(BeNil())
			Expect(aclCond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should apply ACL when every node ConfigMap patch fails and the pod is up", func() {
			const aclSecret = "failing-configmap-acl"
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				UsersACLSecretName:  aclSecret,
				Config:              map[string]string{"maxmemory-policy": "allkeys-lru"},
			})
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: aclSecret, Namespace: "default"},
				Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@all\n")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, secret) }()

			By("storing the node's ConfigMap without live.conf, so every reconcile patches it")
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: nodeConfigName.Name, Namespace: nodeConfigName.Namespace, Labels: valkeyNodeLabels(node)},
				Data:       map[string]string{configRevisionFileKey(node.Spec.ConfigRevision): renderPinnedConfig(node)},
			}
			Expect(controllerutil.SetControllerReference(node, cm, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName + "-cm-fail-pod",
					Namespace: "default",
					Labels:    valkeyNodeLabels(node),
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "valkey/valkey:9.0.0"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, pod) }()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
			pod.Status.PodIP = "10.0.0.11"
			pod.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			cmPatches := 0
			fake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
			r := &ValkeyNodeReconciler{
				Client: interceptor.NewClient(withWatch, interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*corev1.ConfigMap); ok {
							cmPatches++
							return apierrors.NewRequestEntityTooLargeError("limit is 1048576")
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}),
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
				resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
					return RolePrimary
				},
				newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
					return fake, nil
				},
			}
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).To(MatchError(ContainSubstring("limit is 1048576")))
			Expect(cmPatches).To(Equal(2), "ensureNodeConfig and the live.conf write after the status update")
			Expect(fake.params).To(Equal(map[string]string{"maxmemory-policy": "allkeys-lru"}))
			Expect(fake.aclLoads).To(Equal(1), "a failed live.conf write must not skip the ACL")

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonConfigMapError))
			aclCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
			Expect(aclCond).NotTo(BeNil())
			Expect(aclCond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should reload ACL after the Secret changes while the Service name stays taken", func() {
			const aclSecret = "taken-service-acl-retry"
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Service:             &valkeyiov1alpha1.ValkeyNodeServiceSpec{},
				UsersACLSecretName:  aclSecret,
			})
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: aclSecret, Namespace: "default"},
				Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@all\n")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, secret) }()

			foreign := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: statefulSetName.Name, Namespace: statefulSetName.Namespace},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{"app": "mine"},
					Ports:    []corev1.ServicePort{{Name: appName, Port: DefaultPort}},
				},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, foreign) }()

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			// The pod exists before the StatefulSet, so creating it needs a matching Spec.WorkloadRevision.
			Expect(setDesiredWorkloadRevision(node)).To(Succeed())
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName + "-acl-retry-pod",
					Namespace: "default",
					Labels:    valkeyNodeLabels(node),
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "valkey/valkey:9.0.0"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, pod) }()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
			pod.Status.PodIP = "10.0.0.9"
			pod.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			fake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
			r := &ValkeyNodeReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
				resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
					return RolePrimary
				},
				newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
					return fake, nil
				},
			}

			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))
			Expect(fake.aclLoads).To(Equal(1))

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			expectNodeReady(updated, false)

			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
			secret.Data[aclFilename] = []byte("user bob on #bbb ~* +@all\n")
			Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			fake.aclOnLoad = map[string][]string{"bob": {"bbb"}}

			result, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))
			Expect(fake.aclLoads).To(Equal(2))

			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			expectNodeReady(updated, false)
			readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPodNotReady))
			aclCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
			Expect(aclCond).NotTo(BeNil())
			Expect(aclCond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should not apply live config or ACL when the Service name is taken and the pod is not up", func() {
			const aclSecret = "taken-service-acl-down"
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Service:             &valkeyiov1alpha1.ValkeyNodeServiceSpec{},
				UsersACLSecretName:  aclSecret,
				Config:              map[string]string{"maxmemory-policy": "allkeys-lru"},
			})
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: aclSecret, Namespace: "default"},
				Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@all\n")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, secret) }()

			foreign := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: statefulSetName.Name, Namespace: statefulSetName.Namespace},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{"app": "mine"},
					Ports:    []corev1.ServicePort{{Name: appName, Port: DefaultPort}},
				},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, foreign) }()

			called := false
			r := &ValkeyNodeReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
				newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
					called = true
					return &fakeConfigClient{}, nil
				},
			}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).To(MatchError(ContainSubstring("is not owned by ValkeyNode")))
			Expect(called).To(BeFalse())

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			expectNodeReady(updated, false)
			readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPodNotReady))
		})

		// startedServer marks the node's StatefulSet rolled out to rev-1 and
		// gives it a pod on rev-1 at ip whose containers are not ready, with the
		// server container in the given state, as when a replica syncs again
		// after its server restarted.
		startedServer := func(node *valkeyiov1alpha1.ValkeyNode, ip string, server corev1.ContainerStatus) *corev1.Pod {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas = 1
			sts.Status.UpdatedReplicas = 1
			sts.Status.CurrentRevision = "rev-1"
			sts.Status.UpdateRevision = "rev-1"
			Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())

			labels := valkeyNodeLabels(node)
			labels[appsv1.StatefulSetRevisionLabel] = "rev-1"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: statefulSetName.Name + "-0", Namespace: "default", Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainerName, Image: "valkey/valkey:9.0.0"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod) })
			server.Name = serverContainerName
			pod.Status.PodIP = ip
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionFalse}}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{server}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			return pod
		}
		runningServer := func(started bool) corev1.ContainerStatus {
			return corev1.ContainerStatus{
				State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(time.Now().Add(-time.Minute))}},
				Started: new(started),
			}
		}

		It("applies live config, ACL and the replication password to a started server whose containers are not ready", func() {
			const aclSecret = "started-server-acl"
			replicationHash := systemPasswordDigest([]byte("re-new"))
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				UsersACLSecretName:  aclSecret,
				Config:              map[string]string{"maxmemory-policy": "allkeys-lru"},
			})
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: aclSecret, Namespace: "default"},
				Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@all\nuser " + replicationUser + " on #" + replicationHash + " +psync +replconf +ping\n")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, secret) }()
			By("rotating the replication password, so the previous one is still accepted")
			passwords := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: getSystemPasswordSecretName(resourceName), Namespace: "default"},
				Data: map[string][]byte{
					replicationUser: []byte("re-new"),
					systemPasswordPreviousKey(replicationUser): []byte("re-old"),
				},
			}
			Expect(k8sClient.Create(ctx, passwords)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, passwords) }()

			fake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}, replicationUser: {replicationHash}}}
			r := &ValkeyNodeReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
				newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
					return fake, nil
				},
			}
			By("creating the StatefulSet")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.aclLoads).To(BeZero())

			By("running a started server that its readiness check holds not ready")
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			pod := startedServer(node, "10.0.0.13", runningServer(true))
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(10 * time.Second))
			Expect(fake.aclLoads).To(Equal(1))
			Expect(fake.params).To(Equal(map[string]string{"primaryauth": "re-new"}), "the replication password is the last CONFIG SET")

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			Expect(nodeReady(updated)).To(BeFalse())
			readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPodNotReady))
			aclCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
			Expect(aclCond).NotTo(BeNil())
			Expect(aclCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(updated.Status.AppliedLiveConfig).To(Equal([]valkeyiov1alpha1.AppliedLiveConfigEntry{{Name: "maxmemory-policy", Value: "allkeys-lru"}}))
			Expect(updated.Status.AppliedReplicationPasswordHash).To(Equal(systemPasswordDigest([]byte("re-new"))))

			By("finishing the rotation, which drops the previous password")
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(passwords), passwords)).To(Succeed())
			delete(passwords.Data, systemPasswordPreviousKey(replicationUser))
			Expect(k8sClient.Update(ctx, passwords)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.params).NotTo(HaveKey("primaryauth"), "the server keeps the password it was given")

			By("restarting the server, which may read a stale password file, while it is still not ready")
			pod.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.Now()
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.params).To(Equal(map[string]string{"primaryauth": "re-new"}))
		})

		It("does not dial a server that has not started, or one on a replaced revision", func() {
			const aclSecret = "unstarted-server-acl"
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				UsersACLSecretName:  aclSecret,
				Config:              map[string]string{"maxmemory-policy": "allkeys-lru"},
			})
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: aclSecret, Namespace: "default"},
				Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@all\n")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, secret) }()

			dials := 0
			r := &ValkeyNodeReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
				newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
					dials++
					return &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}, nil
				},
			}
			reconcileNotReady := func() {
				GinkgoHelper()
				result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(10 * time.Second))
			}
			By("creating the StatefulSet")
			reconcileNotReady()

			By("running a server container that has not passed its startup probe")
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			pod := startedServer(node, "10.0.0.14", runningServer(false))
			reconcileNotReady()
			Expect(dials).To(BeZero())

			By("leaving the server container waiting to restart")
			pod.Status.ContainerStatuses[0] = corev1.ContainerStatus{
				Name:    serverContainerName,
				State:   corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				Started: new(false),
			}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			reconcileNotReady()
			Expect(dials).To(BeZero())

			By("starting the server on a revision the StatefulSet has replaced")
			pod.Labels[appsv1.StatefulSetRevisionLabel] = "rev-0"
			Expect(k8sClient.Update(ctx, pod)).To(Succeed())
			pod.Status.ContainerStatuses[0] = runningServer(true)
			pod.Status.ContainerStatuses[0].Name = serverContainerName
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			reconcileNotReady()
			Expect(dials).To(BeZero())

			By("moving the started server to the rolled-out revision")
			pod.Labels[appsv1.StatefulSetRevisionLabel] = "rev-1"
			Expect(k8sClient.Update(ctx, pod)).To(Succeed())
			reconcileNotReady()
			Expect(dials).NotTo(BeZero())

			By("recording another IP than the pod has")
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			Expect(r.serverUp(ctx, node)).To(BeTrue())
			node.Status.PodIP = "10.0.0.99"
			Expect(r.serverUp(ctx, node)).To(BeFalse())
		})

		It("applies the ACL to a started server whose containers are not ready when the Service name is taken", func() {
			const aclSecret = "taken-service-started-acl"
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Service:             &valkeyiov1alpha1.ValkeyNodeServiceSpec{},
				UsersACLSecretName:  aclSecret,
			})
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: aclSecret, Namespace: "default"},
				Data:       map[string][]byte{aclFilename: []byte("user alice on #aaa ~* +@all\n")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, secret) }()
			foreign := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: statefulSetName.Name, Namespace: statefulSetName.Namespace},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{"app": "mine"},
					Ports:    []corev1.ServicePort{{Name: appName, Port: DefaultPort}},
				},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, foreign) }()

			fake := &fakeConfigClient{aclOnLoad: map[string][]string{"alice": {"aaa"}}}
			r := &ValkeyNodeReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(100),
				newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
					return fake, nil
				},
			}
			By("creating the StatefulSet")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).To(MatchError(ContainSubstring("is not owned by ValkeyNode")))
			Expect(fake.aclLoads).To(BeZero())

			By("running a started server that its readiness check holds not ready")
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			startedServer(node, "10.0.0.15", runningServer(true))
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))
			Expect(fake.aclLoads).To(Equal(1))

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			Expect(nodeReady(updated)).To(BeFalse())
			aclCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
			Expect(aclCond).NotTo(BeNil())
			Expect(aclCond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should surface pending PVC status before the pod is ready when persistence is enabled", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size: resource.MustParse("10Gi"),
				},
			})

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			expectNodeReady(updated, false)

			readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPersistentVolumeClaimPending))
			Expect(readyCond.Message).To(ContainSubstring("PersistentVolumeClaim"))

			pvcCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionPersistentVolumeClaimReady)
			Expect(pvcCond).NotTo(BeNil())
			Expect(pvcCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(pvcCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPersistentVolumeClaimPending))
			Expect(pvcCond.Message).To(ContainSubstring("PersistentVolumeClaim"))
		})

		It("should reject adding persistence after creation", func() {
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			node.Spec.Persistence = &valkeyiov1alpha1.PersistenceSpec{
				Size: resource.MustParse("10Gi"),
			}

			err := k8sClient.Update(ctx, node)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("persistence cannot be added after creation"))
		})

		It("should requeue after 10 seconds when node is not ready", func() {
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(10 * time.Second))
		})

		It("should not update the StatefulSet on a second reconcile when nothing has changed", func() {
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			By("first reconcile creates the StatefulSet")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("capturing ResourceVersion after first reconcile")
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			rvAfterFirst := sts.ResourceVersion

			By("second reconcile with no changes")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("verifying ResourceVersion is unchanged")
			sts2 := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, statefulSetName, sts2)).To(Succeed())
			Expect(sts2.ResourceVersion).To(Equal(rvAfterFirst), "StatefulSet should not be updated when nothing changed")
		})

		It("should settle when serviceAccountName is set", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				ServiceAccountName:  "my-sa",
			})
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.Spec.Template.Spec.DeprecatedServiceAccount).To(Equal("my-sa"),
				"the API server mirrors serviceAccountName into the deprecated field")

			By("matching the observed template hash to the desired workload revision")
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			desiredRev, err := computeWorkloadRevision(node)
			Expect(err).NotTo(HaveOccurred())
			Expect(podTemplateRollHash(sts.Spec.Template)).To(Equal(desiredRev))

			By("leaving the StatefulSet alone on a no-op reconcile")
			rvAfterFirst := sts.ResourceVersion
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.ResourceVersion).To(Equal(rvAfterFirst))
		})

		for _, kind := range []valkeyiov1alpha1.WorkloadType{valkeyiov1alpha1.WorkloadTypeStatefulSet, valkeyiov1alpha1.WorkloadTypeDeployment} {
			It("should settle a "+string(kind)+" with user httpGet and grpc handlers that leave API-defaulted fields out", func() {
				exporterGet := func() *corev1.HTTPGetAction { return &corev1.HTTPGetAction{Port: intstr.FromInt32(9121)} }
				recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
					SharedConfigMapName: testSharedConfigMapName,
					WorkloadType:        kind,
					ServiceAccountName:  "my-sa",
					Probes: &valkeyiov1alpha1.ProbesSpec{
						Liveness: &valkeyiov1alpha1.LivenessProbeSpec{Mode: new(valkeyiov1alpha1.LivenessProbeModeDisabled)},
					},
					Containers: []corev1.Container{
						{
							Name:          serverContainerName,
							LivenessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: exporterGet()}},
							Lifecycle:     &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{HTTPGet: exporterGet()}},
						},
						{
							Name:           "sidecar",
							Image:          "busybox:1.37",
							LivenessProbe:  &corev1.Probe{ProbeHandler: corev1.ProbeHandler{GRPC: &corev1.GRPCAction{Port: 9000}}},
							ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: exporterGet()}},
							Lifecycle: &corev1.Lifecycle{
								PostStart: &corev1.LifecycleHandler{HTTPGet: exporterGet()},
								PreStop:   &corev1.LifecycleHandler{HTTPGet: exporterGet()},
							},
						},
					},
				})
				if kind == valkeyiov1alpha1.WorkloadTypeDeployment {
					DeferCleanup(func() {
						deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: statefulSetName.Name, Namespace: statefulSetName.Namespace}}
						Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, deploy))).To(Succeed())
					})
				}
				node := &valkeyiov1alpha1.ValkeyNode{}
				Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
				Expect(setDesiredWorkloadRevision(node)).To(Succeed())
				Expect(k8sClient.Update(ctx, node)).To(Succeed())

				withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
				Expect(err).NotTo(HaveOccurred())
				workloadUpdates := 0
				r := &ValkeyNodeReconciler{
					Client: interceptor.NewClient(withWatch, interceptor.Funcs{
						Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
							switch obj.(type) {
							case *appsv1.StatefulSet, *appsv1.Deployment:
								workloadUpdates++
							}
							return c.Update(ctx, obj, opts...)
						},
					}),
					Scheme:   k8sClient.Scheme(),
					Recorder: events.NewFakeRecorder(100),
				}
				_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
				Expect(err).NotTo(HaveOccurred())

				By("matching the stored template to the built one")
				Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
				stored, err := observedPodTemplate(ctx, k8sClient, node)
				Expect(err).NotTo(HaveOccurred())
				Expect(stored).NotTo(BeNil())
				desired, err := buildNodePodTemplate(node)
				Expect(err).NotTo(HaveOccurred())
				Expect(stored.Spec).To(Equal(desired.Spec))
				Expect(podTemplateWouldRoll(*stored, desired)).To(BeFalse())
				Expect(podTemplateRollHash(*stored)).To(Equal(node.Spec.WorkloadRevision))

				By("sending no workload Update on later reconciles")
				for range 3 {
					_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
					Expect(err).NotTo(HaveOccurred())
				}
				Expect(workloadUpdates).To(BeZero())
			})
		}

		It("should create a PVC before reconciling the StatefulSet when persistence is enabled", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size: resource.MustParse("10Gi"),
				},
			})

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: statefulSetName.Name + "-data", Namespace: statefulSetName.Namespace}, pvc)).To(Succeed())
			Expect(pvc.Spec.Resources.Requests).To(HaveKey(corev1.ResourceStorage))
			Expect(pvc.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse("10Gi")))
			Expect(pvc.OwnerReferences).To(BeEmpty(), "PVCs should not be tied to ValkeyNode garbage collection")
		})

		It("should add a finalizer when persistence reclaim policy is Delete", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size:          resource.MustParse("10Gi"),
					ReclaimPolicy: new(valkeyiov1alpha1.PersistenceReclaimPolicyDelete),
				},
			})

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			Expect(updated.Finalizers).To(ContainElement("valkey.io/persistent-volume-cleanup"))
		})

		It("should delete the managed PVC before allowing ValkeyNode deletion when reclaim policy is Delete", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size:          resource.MustParse("10Gi"),
					ReclaimPolicy: new(valkeyiov1alpha1.PersistenceReclaimPolicyDelete),
				},
			})

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: statefulSetName.Name, Namespace: statefulSetName.Namespace},
			}
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			Expect(k8sClient.Delete(ctx, node)).To(Succeed())

			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(2 * time.Second))

			Eventually(func() bool {
				pvc := &corev1.PersistentVolumeClaim{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: statefulSetName.Name + "-data", Namespace: statefulSetName.Namespace}, pvc)
				if apierrors.IsNotFound(err) {
					return true
				}
				return err == nil && pvc.DeletionTimestamp != nil
			}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())

			Eventually(func() bool {
				deletedSTS := &appsv1.StatefulSet{}
				return apierrors.IsNotFound(k8sClient.Get(ctx, statefulSetName, deletedSTS))
			}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())

			nodeDuringDelete := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, nodeDuringDelete)).To(Succeed())
			Expect(nodeDuringDelete.Finalizers).To(ContainElement(persistentVolumeCleanupFinalizer))

			pvc := &corev1.PersistentVolumeClaim{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: statefulSetName.Name + "-data", Namespace: statefulSetName.Namespace}, pvc); err == nil {
				pvc.Finalizers = nil
				Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pvc))).To(Succeed())
				Eventually(func() bool {
					return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: statefulSetName.Name + "-data", Namespace: statefulSetName.Namespace}, &corev1.PersistentVolumeClaim{}))
				}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())
			}

			Eventually(func() bool {
				_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
				deletedNode := &valkeyiov1alpha1.ValkeyNode{}
				return apierrors.IsNotFound(k8sClient.Get(ctx, typeNamespacedName, deletedNode))
			}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())

		})

		It("should not fail when persistence size changes before the PVC is bound", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size: resource.MustParse("10Gi"),
				},
			})

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			node.Spec.Persistence.Size = resource.MustParse("20Gi")
			Expect(k8sClient.Update(ctx, node)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: statefulSetName.Name + "-data", Namespace: statefulSetName.Namespace}, pvc)).To(Succeed())
			Expect(pvc.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse("10Gi")))
		})

		It("should ignore shrink requests when the existing PVC is already larger", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size: resource.MustParse("10Gi"),
				},
			})

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())

			pvc := buildValkeyNodePVC(node)
			cleanupManagedPVC()
			pvc.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("20Gi")
			Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pvc.Name, Namespace: pvc.Namespace}, pvc)).To(Succeed())
			pvc.Status.Phase = corev1.ClaimBound
			pvc.Status.Capacity = corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("20Gi"),
			}
			Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			Expect(r.ensurePersistentVolumeClaim(ctx, node)).To(Succeed())

			updatedPVC := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pvc.Name, Namespace: pvc.Namespace}, updatedPVC)).To(Succeed())
			Expect(updatedPVC.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse("20Gi")))
		})

		It("should surface resize progress when the PVC is still expanding", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size: resource.MustParse("20Gi"),
				},
			})

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())

			pvc := buildValkeyNodePVC(node)
			cleanupManagedPVC()
			Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pvc.Name, Namespace: pvc.Namespace}, pvc)).To(Succeed())
			pvc.Status.Phase = corev1.ClaimBound
			pvc.Status.Capacity = corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("10Gi"),
			}
			pvc.Status.AllocatedResourceStatuses = map[corev1.ResourceName]corev1.ClaimResourceStatus{
				corev1.ResourceStorage: corev1.PersistentVolumeClaimNodeResizePending,
			}
			Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			sizeCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionPersistentVolumeClaimSizeReady)
			Expect(sizeCond).NotTo(BeNil())
			Expect(sizeCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(sizeCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPersistentVolumeClaimResizePending))
			Expect(sizeCond.Message).To(ContainSubstring("filesystem resize"))
		})

		It("should surface resize failures when the PVC cannot expand further", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size: resource.MustParse("20Gi"),
				},
			})

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())

			pvc := buildValkeyNodePVC(node)
			cleanupManagedPVC()
			Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pvc.Name, Namespace: pvc.Namespace}, pvc)).To(Succeed())
			pvc.Status.Phase = corev1.ClaimBound
			pvc.Status.Capacity = corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("10Gi"),
			}
			pvc.Status.AllocatedResourceStatuses = map[corev1.ResourceName]corev1.ClaimResourceStatus{
				corev1.ResourceStorage: corev1.PersistentVolumeClaimControllerResizeInfeasible,
			}
			Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			sizeCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionPersistentVolumeClaimSizeReady)
			Expect(sizeCond).NotTo(BeNil())
			Expect(sizeCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(sizeCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPersistentVolumeClaimResizeInfeasible))
			Expect(sizeCond.Message).To(ContainSubstring("cannot be satisfied"))
		})

		It("should reject shrinking persistence size after creation", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size: resource.MustParse("20Gi"),
				},
			})

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			node.Spec.Persistence.Size = resource.MustParse("10Gi")

			err := k8sClient.Update(ctx, node)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("persistence.size may only be expanded"))
		})

		It("should reject changing persistence storage class after creation", func() {
			storageClassName := "gp3"
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Persistence: &valkeyiov1alpha1.PersistenceSpec{
					Size:             resource.MustParse("20Gi"),
					StorageClassName: &storageClassName,
				},
			})

			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			otherStorageClassName := "standard"
			node.Spec.Persistence.StorageClassName = &otherStorageClassName

			err := k8sClient.Update(ctx, node)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("persistence.storageClassName is immutable"))
		})

		It("stamps spec.configRevision on the StatefulSet pod template", func() {
			By("recreating the ValkeyNode with SharedConfigMapName and ConfigRevision set (simulating a cluster-managed node)")
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				SharedConfigMapName: "ext-config",
				Config:              map[string]string{"appendfsync": "everysec"},
			})
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			revA := node.Spec.ConfigRevision

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			By("reconciling to create the StatefulSet")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("verifying the StatefulSet pod template carries the config revision")
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(mountedConfigRevision(&sts.Spec.Template.Spec)).To(Equal(revA))
			Expect(sts.Spec.Template.Annotations).NotTo(HaveKey("valkey.io/config-hash"))

			By("changing a restart-only key without a new config revision")
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			node.Spec.Config["appendfsync"] = "always"
			Expect(setDesiredWorkloadRevision(node)).To(Succeed())
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(mountedConfigRevision(&sts.Spec.Template.Spec)).To(Equal(revA),
				"only the parent's config revision moves the template")

			By("setting a new config revision")
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			revB := withParentFields(node).Spec.ConfigRevision
			Expect(revB).NotTo(Equal(revA))
			Expect(setDesiredWorkloadRevision(node)).To(Succeed())
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(mountedConfigRevision(&sts.Spec.Template.Spec)).To(Equal(revB),
				"a new config revision must reach the template to roll the pod")
		})

		It("rejects a ValkeyNode without the fields its parent sets", func() {
			node := &valkeyiov1alpha1.ValkeyNode{
				ObjectMeta: metav1.ObjectMeta{Name: "no-parent-fields", Namespace: "default"},
				Spec:       valkeyiov1alpha1.ValkeyNodeSpec{WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet},
			}
			err := k8sClient.Create(ctx, node)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
			Expect(err.Error()).To(ContainSubstring("sharedConfigMapName"))
			Expect(err.Error()).To(ContainSubstring("configRevision"))
		})

		It("rejects a spec.config key that is not lowercase", func() {
			node := &valkeyiov1alpha1.ValkeyNode{
				ObjectMeta: metav1.ObjectMeta{Name: "upper-config-key", Namespace: "default"},
				Spec: valkeyiov1alpha1.ValkeyNodeSpec{
					ConfigRevision:      testConfigRevision,
					SharedConfigMapName: testSharedConfigMapName,
					WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
					Config:              map[string]string{"MAXMEMORY": "40mb"},
				},
			}
			err := k8sClient.Create(ctx, node)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
			Expect(err.Error()).To(ContainSubstring("spec.config keys must be lowercase"))
		})

		It("rejects a spec.configRevision that is not 12 lowercase hex characters", func() {
			for _, rev := range []string{"../Not_Hex!", "ABCDEF012345", "0123456789a", "0123456789abc"} {
				node := &valkeyiov1alpha1.ValkeyNode{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-config-revision", Namespace: "default"},
					Spec: valkeyiov1alpha1.ValkeyNodeSpec{
						ConfigRevision: rev,
						WorkloadType:   valkeyiov1alpha1.WorkloadTypeStatefulSet,
					},
				}
				err := k8sClient.Create(ctx, node)
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%q: got %v", rev, err)
				Expect(err.Error()).To(ContainSubstring("configRevision"))
			}
		})

		It("should defer rolling template updates for cluster-owned nodes until Spec.WorkloadRevision matches", func() {
			By("recreating a cluster-owned ValkeyNode with matching WorkloadRevision")
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Image:               "valkey/valkey:9.0.0",
			})
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			rev, err := computeWorkloadRevision(node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.WorkloadRevision = rev
			Expect(k8sClient.Update(ctx, node)).To(Succeed())

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			By("creating the StatefulSet on first reconcile")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("valkey/valkey:9.0.0"))
			initialGen := sts.Generation

			By("changing Spec.Image without advancing WorkloadRevision")
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			node.Spec.Image = "valkey/valkey:9.0.1"
			// Keep Spec.WorkloadRevision on the old value so the gate blocks.
			Expect(k8sClient.Update(ctx, node)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("StatefulSet template must stay on the old image")
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("valkey/valkey:9.0.0"))
			Expect(sts.Generation).To(Equal(initialGen))

			By("node is marked WorkloadRollPending awaiting Spec.WorkloadRevision")
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			pending := testutils.FindCondition(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionWorkloadRollPending)
			Expect(pending).NotTo(BeNil())
			Expect(pending.Status).To(Equal(metav1.ConditionTrue))
			Expect(pending.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonAwaitingWorkloadRevision))

			By("advancing Spec.WorkloadRevision to the new template hash")
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			newRev, err := computeWorkloadRevision(node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.WorkloadRevision = newRev
			Expect(k8sClient.Update(ctx, node)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("StatefulSet template advances to the new image and pending clears")
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("valkey/valkey:9.0.1"))
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			Expect(testutils.FindCondition(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionWorkloadRollPending)).To(BeNil())
		})

		It("keeps the StatefulSet and reports InvalidPodTemplate until the probe patch is fixed", func() {
			withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			stsUpdates := 0
			recorder := events.NewFakeRecorder(10)
			r := &ValkeyNodeReconciler{
				Client: interceptor.NewClient(withWatch, interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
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
					return RolePrimary
				},
			}

			By("creating the StatefulSet, whose pod then runs")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			template := sts.Spec.Template.DeepCopy()
			generation := sts.Generation
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName + "-template-pod",
					Namespace: "default",
					Labels:    valkeyNodeLabels(node),
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainerName, Image: "valkey/valkey:9.0.0"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, pod) }()
			pod.Status.PodIP = "10.0.0.12"
			pod.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			By("disabling liveness with a livenessProbe patch that sets only timings")
			node.Spec.Probes = &valkeyiov1alpha1.ProbesSpec{Liveness: &valkeyiov1alpha1.LivenessProbeSpec{Mode: new(valkeyiov1alpha1.LivenessProbeModeDisabled)}}
			node.Spec.Containers = []corev1.Container{{Name: serverContainerName, LivenessProbe: &corev1.Probe{FailureThreshold: 10}}}
			Expect(setDesiredWorkloadRevision(node)).To(Succeed())
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			for range 2 {
				result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(30 * time.Second))
			}

			const noHandler = `container "server" livenessProbe has no handler`
			Expect(stsUpdates).To(BeZero(), "before Kubernetes 1.34 the API server accepts the template, and the roll deletes the pod")
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(sts.Generation).To(Equal(generation))
			Expect(podTemplateRollHash(sts.Spec.Template)).To(Equal(podTemplateRollHash(*template)))
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			readyCond := testutils.FindCondition(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonInvalidPodTemplate))
			Expect(readyCond.Message).To(Equal(noHandler))
			expectNodeReady(node, false)
			Expect(node.Status.ObservedGeneration).To(Equal(node.Generation))
			Expect(node.Status.PodIP).To(Equal("10.0.0.12"), "the status keeps following the pod, which still serves")
			Expect(recorder.Events).To(HaveLen(1), "one event for the problem, not one per reconcile")
			Expect(<-recorder.Events).To(Equal("Warning InvalidPodTemplate Pod template not applied: " + noHandler))

			By("giving the livenessProbe patch a handler")
			node.Spec.Containers[0].LivenessProbe.Exec = &corev1.ExecAction{Command: []string{"/bin/sh", "-c", "valkey-cli ping"}}
			Expect(setDesiredWorkloadRevision(node)).To(Succeed())
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			Expect(stsUpdates).To(Equal(1))
			Expect(k8sClient.Get(ctx, statefulSetName, sts)).To(Succeed())
			Expect(podTemplateRollHash(sts.Spec.Template)).To(Equal(node.Spec.WorkloadRevision))
			Expect(sts.Spec.Template.Spec.Containers[0].LivenessProbe.Exec.Command).To(ContainElement("valkey-cli ping"))
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			readyCond = testutils.FindCondition(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPodNotReady), "the rolled StatefulSet has not finished in envtest")
		})

		It("creates no StatefulSet for a new node whose probe patch adds a second handler", func() {
			recreateNode(valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				Containers: []corev1.Container{{Name: serverContainerName, LivenessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(DefaultPort)}},
				}}},
			})
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(10),
			}

			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, statefulSetName, &appsv1.StatefulSet{}))).To(BeTrue())
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			readyCond := testutils.FindCondition(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonInvalidPodTemplate))
			Expect(readyCond.Message).To(Equal(`container "server" livenessProbe has 2 handlers (exec, tcpSocket)`))
		})
	})

	Context("When WorkloadType is Deployment", func() {
		const resourceName = "test-valkeynode-deploy"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}
		childName := types.NamespacedName{
			Name:      "valkey-" + resourceName,
			Namespace: "default",
		}
		nodeConfigName := types.NamespacedName{
			Name:      nodeConfigMapName(resourceName),
			Namespace: "default",
		}
		secretName := types.NamespacedName{
			Name:      getInternalSecretName(resourceName),
			Namespace: "default",
		}

		BeforeEach(func() {
			node := &valkeyiov1alpha1.ValkeyNode{}
			err := k8sClient.Get(ctx, typeNamespacedName, node)
			if err != nil && apierrors.IsNotFound(err) {
				Expect(k8sClient.Create(ctx, withParentFields(&valkeyiov1alpha1.ValkeyNode{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: "default",
						Labels: map[string]string{
							LabelCluster: resourceName,
						},
						OwnerReferences: testParentRefs(),
					},
					Spec: valkeyiov1alpha1.ValkeyNodeSpec{
						SharedConfigMapName: testSharedConfigMapName,
						ConfigRevision:      testConfigRevision,
						WorkloadType:        valkeyiov1alpha1.WorkloadTypeDeployment,
						// Keep the pod to the server container so the assertions
						// below are about the workload, not the exporter.
						Exporter: valkeyiov1alpha1.ExporterSpec{Enabled: new(false)},
					},
				}))).To(Succeed())
			}
			secret := &corev1.Secret{}
			err = k8sClient.Get(ctx, secretName, secret)
			if err != nil && apierrors.IsNotFound(err) {
				secret = &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: getInternalSecretName(resourceName), Namespace: "default"},
					Type:       AclSecretType,
				}
				Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			}
		})

		AfterEach(func() {
			for _, name := range []types.NamespacedName{nodeConfigName} {
				cm := &corev1.ConfigMap{}
				if err := k8sClient.Get(ctx, name, cm); err == nil {
					Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
				}
			}
			deploy := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, childName, deploy); err == nil {
				Expect(k8sClient.Delete(ctx, deploy)).To(Succeed())
			}
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			Expect(k8sClient.Delete(ctx, node)).To(Succeed())
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, secretName, secret)).To(Succeed())
			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
		})

		It("should create a Deployment and no StatefulSet", func() {
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("verifying a Deployment was created with correct labels")
			deploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, childName, deploy)).To(Succeed())
			Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", resourceName))

			By("verifying no StatefulSet was created")
			sts := &appsv1.StatefulSet{}
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, childName, sts))).To(BeTrue())
		})

		It("should propagate Spec.Image changes to the Deployment on subsequent reconciles", func() {
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			By("first reconcile creates the Deployment")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("verifying the initial image is the default")
			initialDeploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, childName, initialDeploy)).To(Succeed())
			Expect(initialDeploy.Spec.Template.Spec.Containers).To(HaveLen(1))
			Expect(initialDeploy.Spec.Template.Spec.Containers[0].Image).NotTo(Equal("valkey/valkey:8.0.0"))

			By("updating the ValkeyNode image and Spec.WorkloadRevision, as ValkeyCluster does")
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			node.Spec.Image = "valkey/valkey:8.0.0"
			Expect(setDesiredWorkloadRevision(node)).To(Succeed())
			Expect(k8sClient.Update(ctx, node)).To(Succeed())

			By("second reconcile should propagate the image change")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			deploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, childName, deploy)).To(Succeed())
			Expect(deploy.Spec.Template.Spec.Containers).To(HaveLen(1))
			Expect(deploy.Spec.Template.Spec.Containers[0].Image).To(Equal("valkey/valkey:8.0.0"))
		})

		It("stamps spec.configRevision on the Deployment pod template", func() {
			By("recreating the ValkeyNode with SharedConfigMapName and ConfigRevision set")
			node := &valkeyiov1alpha1.ValkeyNode{}
			if err := k8sClient.Get(ctx, typeNamespacedName, node); err == nil {
				node.Finalizers = nil
				Expect(k8sClient.Update(ctx, node)).To(Succeed())
				Expect(k8sClient.Delete(ctx, node)).To(Succeed())
				Eventually(func() bool {
					return apierrors.IsNotFound(k8sClient.Get(ctx, typeNamespacedName, &valkeyiov1alpha1.ValkeyNode{}))
				}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())
			}
			Expect(k8sClient.Create(ctx, withParentFields(&valkeyiov1alpha1.ValkeyNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName,
					Namespace: "default",
					Labels: map[string]string{
						LabelCluster: resourceName,
					},
					OwnerReferences: testParentRefs(),
				},
				Spec: valkeyiov1alpha1.ValkeyNodeSpec{
					WorkloadType:        valkeyiov1alpha1.WorkloadTypeDeployment,
					SharedConfigMapName: "ext-config",
					Config:              map[string]string{"appendfsync": "everysec"},
				},
			}))).To(Succeed())
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			revA := node.Spec.ConfigRevision

			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}

			By("reconciling to create the Deployment")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("verifying the Deployment pod template carries the config revision")
			deploymentName := types.NamespacedName{Name: "valkey-" + resourceName, Namespace: "default"}
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, deploymentName, dep)).To(Succeed())
			Expect(mountedConfigRevision(&dep.Spec.Template.Spec)).To(Equal(revA))

			By("setting a new config revision")
			updated := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			updated.Spec.Config["appendfsync"] = "always"
			revB := withParentFields(updated).Spec.ConfigRevision
			Expect(setDesiredWorkloadRevision(updated)).To(Succeed())
			Expect(k8sClient.Update(ctx, updated)).To(Succeed())

			By("reconciling after the revision change")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("verifying the annotation moved to the new revision, causing a rolling update")
			dep2 := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, deploymentName, dep2)).To(Succeed())
			Expect(mountedConfigRevision(&dep2.Spec.Template.Spec)).To(Equal(revB),
				"a new config revision must reach the template to roll the pod")
		})

		It("keeps the Deployment while a probe patch adds a second handler", func() {
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(10),
			}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			deploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, childName, deploy)).To(Succeed())
			generation := deploy.Generation

			By("patching an httpGet handler into the readiness probe")
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			node.Spec.Containers = []corev1.Container{{Name: serverContainerName, ReadinessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/ready", Port: intstr.FromInt32(8080)}},
			}}}
			Expect(setDesiredWorkloadRevision(node)).To(Succeed())
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))

			Expect(k8sClient.Get(ctx, childName, deploy)).To(Succeed())
			Expect(deploy.Generation).To(Equal(generation))
			Expect(k8sClient.Get(ctx, typeNamespacedName, node)).To(Succeed())
			readyCond := testutils.FindCondition(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonInvalidPodTemplate))
			Expect(readyCond.Message).To(Equal(`container "server" readinessProbe has 2 handlers (exec, httpGet)`))
		})
	})

	Context("When WorkloadType is unsupported", func() {
		It("should return an error", func() {
			r := &ValkeyNodeReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(100),
			}
			node := &valkeyiov1alpha1.ValkeyNode{
				Spec: valkeyiov1alpha1.ValkeyNodeSpec{SharedConfigMapName: testSharedConfigMapName, ConfigRevision: testConfigRevision, WorkloadType: "DaemonSet"},
			}
			Expect(r.ensureWorkload(context.Background(), node)).To(MatchError(ContainSubstring("unsupported workload type")))
		})
	})

})

var _ = Describe("isWorkloadRolledOut", func() {
	const ns = "default"
	ctx := context.Background()

	makeReconciler := func() *ValkeyNodeReconciler {
		return &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
			// Leave APIReader nil so the test uses the cached client (simpler for envtest)
		}
	}

	makeNode := func(name string, wt valkeyiov1alpha1.WorkloadType) *valkeyiov1alpha1.ValkeyNode {
		return &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       valkeyiov1alpha1.ValkeyNodeSpec{SharedConfigMapName: testSharedConfigMapName, ConfigRevision: testConfigRevision, WorkloadType: wt},
		}
	}

	// missingPod is a pod the API server does not have, as when the cache still
	// holds a pod that was deleted.
	missingPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "isrolled-missing", Namespace: ns}}

	// podOnRevision creates the node's pod on revision with ContainersReady set as given.
	podOnRevision := func(name, revision string, containersReady bool) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{appsv1.StatefulSetRevisionLabel: revision}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)) })
		status := corev1.ConditionFalse
		if containersReady {
			status = corev1.ConditionTrue
		}
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: status}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		return pod
	}

	Context("StatefulSet workload", func() {
		const nodeName = "isrolled-sts"
		stsName := types.NamespacedName{Name: "valkey-" + nodeName, Namespace: ns}
		node := makeNode(nodeName, valkeyiov1alpha1.WorkloadTypeStatefulSet)

		It("returns false when the StatefulSet does not exist", func() {
			r := makeReconciler()
			rolled, err := r.isWorkloadRolledOut(ctx, node, missingPod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeFalse())
		})

		It("returns false when ObservedGeneration < Generation", func() {
			r := makeReconciler()
			replicas := int32(1)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: stsName.Name, Namespace: stsName.Namespace},
				Spec: appsv1.StatefulSetSpec{
					Replicas: &replicas,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": nodeName}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": nodeName}},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sts)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, sts) }()

			// Leave Status.ObservedGeneration at 0 while Generation > 0
			rolled, err := r.isWorkloadRolledOut(ctx, node, missingPod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeFalse())
		})

		It("returns false when CurrentRevision != UpdateRevision", func() {
			r := makeReconciler()
			replicas := int32(1)
			stsName2 := types.NamespacedName{Name: "valkey-" + nodeName + "-rev", Namespace: ns}
			node2 := makeNode(nodeName+"-rev", valkeyiov1alpha1.WorkloadTypeStatefulSet)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: stsName2.Name, Namespace: stsName2.Namespace},
				Spec: appsv1.StatefulSetSpec{
					Replicas: &replicas,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": node2.Name}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": node2.Name}},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sts)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, sts) }()

			// Re-Get to ensure we have the latest ResourceVersion before status update
			Expect(k8sClient.Get(ctx, stsName2, sts)).To(Succeed())
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas = 1
			sts.Status.ReadyReplicas = 1
			sts.Status.CurrentRevision = "old-rev"
			sts.Status.UpdateRevision = "new-rev"
			Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())

			rolled, err := r.isWorkloadRolledOut(ctx, node2, missingPod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeFalse())
		})

		It("returns false when a recreated StatefulSet still runs the adopted pod", func() {
			// A new StatefulSet starts with currentRevision == updateRevision, so
			// only UpdatedReplicas shows the adopted pod is on an older revision.
			r := makeReconciler()
			replicas := int32(1)
			stsNameAdopt := types.NamespacedName{Name: "valkey-" + nodeName + "-adopt", Namespace: ns}
			nodeAdopt := makeNode(nodeName+"-adopt", valkeyiov1alpha1.WorkloadTypeStatefulSet)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: stsNameAdopt.Name, Namespace: stsNameAdopt.Namespace},
				Spec: appsv1.StatefulSetSpec{
					Replicas: &replicas,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": nodeAdopt.Name}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": nodeAdopt.Name}},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sts)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, sts) }()

			Expect(k8sClient.Get(ctx, stsNameAdopt, sts)).To(Succeed())
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas = 1
			sts.Status.ReadyReplicas = 1
			sts.Status.UpdatedReplicas = 0
			sts.Status.CurrentRevision = "rev-new"
			sts.Status.UpdateRevision = "rev-new"
			Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())

			rolled, err := r.isWorkloadRolledOut(ctx, nodeAdopt, missingPod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeFalse())
		})

		It("returns true when fully rolled out", func() {
			r := makeReconciler()
			replicas := int32(1)
			stsName3 := types.NamespacedName{Name: "valkey-" + nodeName + "-done", Namespace: ns}
			node3 := makeNode(nodeName+"-done", valkeyiov1alpha1.WorkloadTypeStatefulSet)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: stsName3.Name, Namespace: stsName3.Namespace},
				Spec: appsv1.StatefulSetSpec{
					Replicas: &replicas,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": node3.Name}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": node3.Name}},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sts)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, sts) }()

			Expect(k8sClient.Get(ctx, stsName3, sts)).To(Succeed())
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas = 1
			sts.Status.ReadyReplicas = 1
			sts.Status.UpdatedReplicas = 1
			sts.Status.CurrentRevision = "rev-1"
			sts.Status.UpdateRevision = "rev-1"
			Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())

			pod := podOnRevision(stsName3.Name+"-0", "rev-1", true)
			rolled, err := r.isWorkloadRolledOut(ctx, node3, pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeTrue())
		})

		It("returns true while the readiness gate holds the replaced pod unready", func() {
			// ReadyReplicas and currentRevision wait for Pod Ready, which waits
			// for the initial sync gate the cluster controller sets after attach.
			r := makeReconciler()
			replicas := int32(1)
			stsNameGate := types.NamespacedName{Name: "valkey-" + nodeName + "-gate", Namespace: ns}
			nodeGate := makeNode(nodeName+"-gate", valkeyiov1alpha1.WorkloadTypeStatefulSet)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: stsNameGate.Name, Namespace: stsNameGate.Namespace},
				Spec: appsv1.StatefulSetSpec{
					Replicas: &replicas,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": nodeGate.Name}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": nodeGate.Name}},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sts)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, sts) }()

			Expect(k8sClient.Get(ctx, stsNameGate, sts)).To(Succeed())
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas = 1
			sts.Status.ReadyReplicas = 0
			sts.Status.UpdatedReplicas = 1
			sts.Status.CurrentRevision = "rev-1"
			sts.Status.UpdateRevision = "rev-2"
			Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())

			pod := podOnRevision(stsNameGate.Name+"-0", "rev-2", true)
			rolled, err := r.isWorkloadRolledOut(ctx, nodeGate, pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeTrue())
		})

		It("returns false when the direct read disagrees with a cached ready pod", func() {
			r := makeReconciler()
			replicas := int32(1)
			stsNameStale := types.NamespacedName{Name: "valkey-" + nodeName + "-stale", Namespace: ns}
			nodeStale := makeNode(nodeName+"-stale", valkeyiov1alpha1.WorkloadTypeStatefulSet)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: stsNameStale.Name, Namespace: stsNameStale.Namespace},
				Spec: appsv1.StatefulSetSpec{
					Replicas: &replicas,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": nodeStale.Name}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": nodeStale.Name}},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sts)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, sts) }()
			Expect(k8sClient.Get(ctx, stsNameStale, sts)).To(Succeed())
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas = 1
			sts.Status.UpdatedReplicas = 1
			sts.Status.CurrentRevision = "rev-1"
			sts.Status.UpdateRevision = "rev-2"
			Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())

			By("the replacement's containers are not ready yet, though the cached copy says they are")
			pod := podOnRevision(stsNameStale.Name+"-0", "rev-2", false)
			cached := pod.DeepCopy()
			cached.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}}
			rolled, err := r.isWorkloadRolledOut(ctx, nodeStale, cached)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeFalse())

			By("the cached pod was deleted")
			rolled, err = r.isWorkloadRolledOut(ctx, nodeStale, missingPod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeFalse())

			By("the ready pod is on another revision")
			pod.Labels[appsv1.StatefulSetRevisionLabel] = "rev-1"
			Expect(k8sClient.Update(ctx, pod)).To(Succeed())
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			rolled, err = r.isWorkloadRolledOut(ctx, nodeStale, pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeFalse())
		})
	})

	Context("Deployment workload", func() {
		const nodeName = "isrolled-deploy"
		node := makeNode(nodeName, valkeyiov1alpha1.WorkloadTypeDeployment)

		It("returns false when ObservedGeneration < Generation", func() {
			r := makeReconciler()
			replicas := int32(1)
			dep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "valkey-" + nodeName, Namespace: ns},
				Spec: appsv1.DeploymentSpec{
					Replicas: &replicas,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": nodeName}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": nodeName}},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, dep)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, dep) }()

			// Status.ObservedGeneration stays at 0
			rolled, err := r.isWorkloadRolledOut(ctx, node, missingPod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeFalse())
		})

		It("returns true when fully rolled out", func() {
			r := makeReconciler()
			replicas := int32(1)
			depName := "valkey-" + nodeName + "-done"
			node2 := makeNode(nodeName+"-done", valkeyiov1alpha1.WorkloadTypeDeployment)
			dep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: depName, Namespace: ns},
				Spec: appsv1.DeploymentSpec{
					Replicas: &replicas,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": node2.Name}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": node2.Name}},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, dep)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, dep) }()

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: depName, Namespace: ns}, dep)).To(Succeed())
			dep.Status.ObservedGeneration = dep.Generation
			dep.Status.Replicas = 1
			dep.Status.UpdatedReplicas = 1
			dep.Status.ReadyReplicas = 1
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())

			pod := podOnRevision(depName+"-abc12", "", true)
			rolled, err := r.isWorkloadRolledOut(ctx, node2, pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeTrue())
		})

		It("returns false until the new pod exists, and true while the readiness gate holds it", func() {
			r := makeReconciler()
			replicas := int32(1)
			depName := "valkey-" + nodeName + "-gate"
			nodeGate := makeNode(nodeName+"-gate", valkeyiov1alpha1.WorkloadTypeDeployment)
			dep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: depName, Namespace: ns},
				Spec: appsv1.DeploymentSpec{
					Replicas: &replicas,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": nodeGate.Name}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": nodeGate.Name}},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, dep)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, dep) }()

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: depName, Namespace: ns}, dep)).To(Succeed())
			dep.Status.ObservedGeneration = dep.Generation
			dep.Status.Replicas = 1
			dep.Status.UpdatedReplicas = 0
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
			rolled, err := r.isWorkloadRolledOut(ctx, nodeGate, missingPod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeFalse())

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: depName, Namespace: ns}, dep)).To(Succeed())
			dep.Status.UpdatedReplicas = 1
			dep.Status.ReadyReplicas = 0
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
			rolled, err = r.isWorkloadRolledOut(ctx, nodeGate, missingPod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeFalse(), "the cached pod is gone")

			pod := podOnRevision(depName+"-def34", "", true)
			rolled, err = r.isWorkloadRolledOut(ctx, nodeGate, pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolled).To(BeTrue())
		})
	})
})

var _ = Describe("ValkeyNode updateStatus", func() {
	var (
		node *valkeyiov1alpha1.ValkeyNode
		r    *ValkeyNodeReconciler
		ctx  context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		node = &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "updatestatus-test",
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				ConfigRevision:      testConfigRevision,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
			},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		r = &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
		}
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, node)).To(Succeed())
	})

	It("should set Ready=false with PodNotReady condition when no pod exists", func() {
		_, err := r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())

		expectNodeReady(updated, false)
		readyCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonPodNotReady))
	})

	It("should not write status when nothing has changed between calls", func() {
		By("calling updateStatus to establish baseline status")
		_, err := r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		rvAfterFirst := updated.ResourceVersion

		By("calling updateStatus again with no state change")
		_, err = r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())

		updated2 := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated2)).To(Succeed())
		Expect(updated2.ResourceVersion).To(Equal(rvAfterFirst), "status write should be skipped when nothing changed")
	})
})

var _ = Describe("ValkeyNode updateStatus role", func() {
	var (
		ctx  context.Context
		node *valkeyiov1alpha1.ValkeyNode
	)

	// seedReadyWorkload creates a rolled-out StatefulSet and a Ready pod matching
	// the node's selector so updateStatus computes Ready=true and reaches the role branch.
	seedReadyWorkload := func(node *valkeyiov1alpha1.ValkeyNode) {
		replicas := int32(1)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(node), Namespace: node.Namespace},
			Spec: appsv1.StatefulSetSpec{
				Replicas: &replicas,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": node.Name}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": node.Name}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sts)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(Succeed())
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.Replicas = 1
		sts.Status.ReadyReplicas = 1
		sts.Status.UpdatedReplicas = 1
		sts.Status.CurrentRevision = "rev-1"
		sts.Status.UpdateRevision = "rev-1"
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())

		podLabels := valkeyNodeLabels(node)
		podLabels[appsv1.StatefulSetRevisionLabel] = "rev-1"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      node.Name + "-pod",
				Namespace: node.Namespace,
				Labels:    podLabels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
		pod.Status.PodIP = "10.0.0.1"
		pod.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		node = &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "role-test",
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    "role-test-cluster",
					LabelShardIndex: "0",
					LabelNodeIndex:  "0",
				},
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{SharedConfigMapName: testSharedConfigMapName, ConfigRevision: testConfigRevision, WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
	})

	AfterEach(func() {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
		_ = k8sClient.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(node), Namespace: node.Namespace}})
		_ = k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: node.Name + "-pod", Namespace: node.Namespace}})
	})

	It("sets Role from the resolver when the pod is ready", func() {
		seedReadyWorkload(node)
		r := &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
			resolveRoleFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
		}

		failed, err := r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(failed).To(BeFalse())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		expectNodeReady(updated, true)
		Expect(updated.Status.Role).To(Equal(RolePrimary))
	})

	It("records the cluster node ID and data volume UID, and drops the ID when the volume changes", func() {
		seedReadyWorkload(node)
		r := &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
			resolveRoleFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) string {
				return RoleReplica
			},
			resolveClusterNodeIDFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) string {
				return "id-1"
			},
		}
		podKey := types.NamespacedName{Name: node.Name + "-pod", Namespace: node.Namespace}
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())

		_, err := r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())
		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.Status.ClusterNodeID).To(Equal("id-1"))
		Expect(updated.Status.DataVolumeUID).To(Equal(string(pod.UID)))

		By("keeping both while the pod is missing")
		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{}))
		}).Should(BeTrue())
		_, err = r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.Status.ClusterNodeID).To(Equal("id-1"))
		Expect(updated.Status.DataVolumeUID).To(Equal(string(pod.UID)))

		By("replacing the pod with an unready one of a new UID")
		replacement := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace, Labels: pod.Labels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "valkey/valkey:9.0.0"}}},
		}
		Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
		Expect(replacement.UID).NotTo(Equal(pod.UID))

		_, err = r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.Status.ClusterNodeID).To(BeEmpty())
		Expect(updated.Status.DataVolumeUID).To(Equal(string(replacement.UID)))
	})

	It("reports Ready from the containers while the readiness gate is false", func() {
		seedReadyWorkload(node)
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: node.Name + "-pod", Namespace: node.Namespace}, pod)).To(Succeed())
		pod.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionFalse},
			{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			{Type: initialSyncGate, Status: corev1.ConditionFalse},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		r := &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
			resolveRoleFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) string {
				return RoleReplica
			},
		}
		_, err := r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		expectNodeReady(updated, true, "the walk must reach a pod whose gate it has not set yet")
		Expect(updated.Status.Role).To(Equal(RoleReplica))
	})

	It("keeps resolving Role while the workload is mid-roll, but reports Ready=false", func() {
		seedReadyWorkload(node)

		By("advancing the StatefulSet to a new revision the pods are not on yet")
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: valkeyNodeResourceName(node), Namespace: node.Namespace}, sts)).To(Succeed())
		// The StatefulSet controller writes both in one status update.
		sts.Status.UpdateRevision = "rev-2"
		sts.Status.UpdatedReplicas = 0
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())

		r := &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
			resolveRoleFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
		}

		_, err := r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		expectNodeReady(updated, false, "an unfinished rollout must not report Ready")
		Expect(updated.Status.Role).To(Equal(RolePrimary),
			"a serving pod's role must survive its workload rolling")
	})

	It("does not move Ready LastTransitionTime when the Service error stays", func() {
		seedReadyWorkload(node)
		r := &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
			resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
		}
		serviceErr := fmt.Errorf("service default/valkey-role-test exists and is not owned by ValkeyNode role-test")

		_, err := r.updateStatus(ctx, node, serviceErr)
		Expect(err).NotTo(HaveOccurred())

		stored := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), stored)).To(Succeed())
		readyCond := testutils.FindCondition(stored.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonServiceError))
		readyCond.LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
		Expect(k8sClient.Status().Update(ctx, stored)).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), stored)).To(Succeed())
		readyCond = testutils.FindCondition(stored.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		transitionTime := readyCond.LastTransitionTime
		resourceVersion := stored.ResourceVersion

		_, err = r.updateStatus(ctx, node, serviceErr)
		Expect(err).NotTo(HaveOccurred())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		expectNodeReady(updated, false)
		Expect(updated.Status.Role).To(Equal(RolePrimary))
		updatedCond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		Expect(updatedCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(updatedCond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonServiceError))
		Expect(updatedCond.LastTransitionTime.Time).To(BeTemporally("==", transitionTime.Time))
		Expect(updated.ResourceVersion).To(Equal(resourceVersion))
	})

	It("keeps the last-known Role and signals failure when the resolver returns empty on a ready pod", func() {
		seedReadyWorkload(node)

		By("seeding a known role via a successful resolve")
		r := &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
			resolveRoleFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
		}
		_, err := r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())

		By("resolving empty (transient INFO failure) on the next call")
		r.resolveRoleFunc = func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) string {
			return ""
		}
		failed, err := r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(failed).To(BeTrue())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.Status.Role).To(Equal(RolePrimary), "last-known role must not be blanked on transient failure")
	})

	It("clears Role when the pod does not exist", func() {
		By("seeding Status.Role directly")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
		node.Status.Role = RolePrimary
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		r := &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
		}
		failed, err := r.updateStatus(ctx, node, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(failed).To(BeFalse())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		expectNodeReady(updated, false)
		Expect(updated.Status.Role).To(BeEmpty())
	})
})

var _ = Describe("setLiveConfigFailed", func() {
	var (
		node *valkeyiov1alpha1.ValkeyNode
		r    *ValkeyNodeReconciler
		ctx  context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		node = &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "setcond-test",
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				ConfigRevision:      testConfigRevision,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
			},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		r = &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
		}
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, node)).To(Succeed())
	})

	It("does not write status when the condition is unchanged", func() {
		By("setting LiveConfigApplied=False for the first time")
		Expect(r.setLiveConfigFailed(ctx, node, "ApplyFailed", "ERR unknown option")).To(Succeed())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		rvAfterFirst := updated.ResourceVersion

		By("setting the identical condition again")
		Expect(r.setLiveConfigFailed(ctx, node, "ApplyFailed", "ERR unknown option")).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.ResourceVersion).To(Equal(rvAfterFirst), "status write should be skipped when the condition is unchanged")
	})

	It("does not write status when only the local port changes", func() {
		By("setting LiveConfigApplied=False with a first failure message")
		Expect(r.setLiveConfigFailed(ctx, node, "ApplyFailed", "read tcp 10.244.2.13:60104->10.244.2.15:6379: read: connection reset by peer")).To(Succeed())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		rvAfterFirst := updated.ResourceVersion

		By("failing again with the same error shape but a different local port")
		Expect(r.setLiveConfigFailed(ctx, node, "ApplyFailed", "read tcp 10.244.2.13:34552->10.244.2.15:6379: read: connection reset by peer")).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.ResourceVersion).To(Equal(rvAfterFirst), "changing only the local port must not rewrite status")
	})

	It("writes status when the message changes beyond the local address", func() {
		firstMessage := "read tcp 10.244.2.13:60104->10.244.2.15:6379: read: connection reset by peer"
		Expect(r.setLiveConfigFailed(ctx, node, "ApplyFailed", firstMessage)).To(Succeed())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		rvBefore := updated.ResourceVersion

		for _, message := range []string{
			"write tcp 10.244.2.13:60104->10.244.2.15:6379: write: broken pipe",
			"write tcp 10.244.2.13:60104->10.244.2.16:6379: write: broken pipe",
		} {
			Expect(r.setLiveConfigFailed(ctx, node, "ApplyFailed", message)).To(Succeed())

			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
			Expect(updated.ResourceVersion).NotTo(Equal(rvBefore), "a message change beyond the local address must be written")
			cond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionLiveConfigApplied)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Message).To(Equal(message))
			rvBefore = updated.ResourceVersion
		}
	})
})

var _ = Describe("setACLCondition", func() {
	var (
		node *valkeyiov1alpha1.ValkeyNode
		r    *ValkeyNodeReconciler
		ctx  context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		node = &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "setaclcond-test",
				Namespace: "default",
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				ConfigRevision:      testConfigRevision,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
			},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		r = &ValkeyNodeReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100),
		}
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, node)).To(Succeed())
	})

	It("does not write status when only the local port changes", func() {
		By("setting ACLApplied=False with a first failure message")
		Expect(r.setACLCondition(ctx, node, metav1.ConditionFalse, "ApplyFailed", "read tcp 10.244.2.13:60104->10.244.2.15:6379: read: connection reset by peer")).To(Succeed())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		rvAfterFirst := updated.ResourceVersion

		By("failing again with the same error shape but a different local port")
		Expect(r.setACLCondition(ctx, node, metav1.ConditionFalse, "ApplyFailed", "read tcp 10.244.2.13:34552->10.244.2.15:6379: read: connection reset by peer")).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.ResourceVersion).To(Equal(rvAfterFirst), "changing only the local port must not rewrite status")
	})

	It("writes status when the message changes beyond the local address", func() {
		firstMessage := "read tcp 10.244.2.13:60104->10.244.2.15:6379: read: connection reset by peer"
		Expect(r.setACLCondition(ctx, node, metav1.ConditionFalse, "ApplyFailed", firstMessage)).To(Succeed())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		rvBefore := updated.ResourceVersion

		for _, message := range []string{
			"write tcp 10.244.2.13:60104->10.244.2.15:6379: write: broken pipe",
			"write tcp 10.244.2.13:60104->10.244.2.16:6379: write: broken pipe",
		} {
			Expect(r.setACLCondition(ctx, node, metav1.ConditionFalse, "ApplyFailed", message)).To(Succeed())

			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
			Expect(updated.ResourceVersion).NotTo(Equal(rvBefore), "a message change beyond the local address must be written")
			cond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Message).To(Equal(message))
			rvBefore = updated.ResourceVersion
		}
	})

	It("writes status when the reason changes", func() {
		By("setting ACLApplied=False with ApplyFailed")
		Expect(r.setACLCondition(ctx, node, metav1.ConditionFalse, "ApplyFailed", "boom")).To(Succeed())

		updated := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		rvAfterFirst := updated.ResourceVersion

		By("transitioning to PendingPropagation, which must reach status")
		Expect(r.setACLCondition(ctx, node, metav1.ConditionFalse, "PendingPropagation", "waiting")).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), updated)).To(Succeed())
		Expect(updated.ResourceVersion).NotTo(Equal(rvAfterFirst), "a reason change must still be written")
		cond := testutils.FindCondition(updated.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("PendingPropagation"))
	})
})

type fakeConfigClient struct {
	params map[string]string
	err    error

	// aclHashes is the server's current user -> password hashes, as ACL USERS
	// and ACL GETUSER would report them.
	aclHashes map[string][]string
	// aclOnLoad is what an ACL LOAD converges the server to. Leaving it nil
	// models a mounted aclfile that has not caught up yet, so the LOAD is a
	// no-op.
	aclOnLoad map[string][]string
	aclLoads  int
	aclErr    error

	// enabled is each user's on/off state, as ACL GETUSER flags report it.
	// enabledOnLoad, when set, replaces it on ACL LOAD.
	enabled       map[string]bool
	enabledOnLoad map[string]bool
	// killed records the users whose connections CLIENT KILL USER closed.
	killed  []string
	killErr error
}

func (f *fakeConfigClient) UserEnabled(_ context.Context, username string) (bool, error) {
	if f.aclErr != nil {
		return false, f.aclErr
	}
	return f.enabled[username], nil
}

func (f *fakeConfigClient) KillUserClients(_ context.Context, username string) error {
	if f.killErr != nil {
		return f.killErr
	}
	f.killed = append(f.killed, username)
	return nil
}

func (f *fakeConfigClient) SetConfig(_ context.Context, params map[string]string) error {
	f.params = params
	return f.err
}

func (f *fakeConfigClient) LoadACL(_ context.Context) error {
	f.aclLoads++
	if f.aclErr != nil {
		return f.aclErr
	}
	if f.aclOnLoad != nil {
		f.aclHashes = f.aclOnLoad
	}
	if f.enabledOnLoad != nil {
		f.enabled = f.enabledOnLoad
	}
	return nil
}

func (f *fakeConfigClient) UserNames(_ context.Context) ([]string, error) {
	if f.aclErr != nil {
		return nil, f.aclErr
	}
	return slices.Sorted(maps.Keys(f.aclHashes)), nil
}

func (f *fakeConfigClient) UserPasswordHashes(_ context.Context, username string) ([]string, error) {
	if f.aclErr != nil {
		return nil, f.aclErr
	}
	hashes, ok := f.aclHashes[username]
	if !ok {
		return []string{}, nil
	}
	return normalizeHashes(slices.Clone(hashes)), nil
}

var _ = Describe("applyLiveACL", Label("liveacl"), func() {
	ctx := context.Background()

	// One alice password ("aaa") is what the aclfile Secret asks for, with
	// default off, at revision "rev1".
	const aclSecretName = "live-acl-users"
	const aclFileContent = "user alice on #aaa ~* +@all\nuser default off ~* &* +@all\nuser " + aclRevisionUser + " off resetchannels -@all #rev1\n"
	desiredHashes := map[string][]string{"alice": {"aaa"}, "default": {}, aclRevisionUser: {"rev1"}}
	staleHashes := map[string][]string{"alice": {"old"}}

	nodeWith := func(secretName string) *valkeyiov1alpha1.ValkeyNode {
		return &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "live-acl-node", Namespace: "default"},
			Spec:       valkeyiov1alpha1.ValkeyNodeSpec{SharedConfigMapName: testSharedConfigMapName, ConfigRevision: testConfigRevision, UsersACLSecretName: secretName},
		}
	}
	reconcilerFor := func(fake *fakeConfigClient) *ValkeyNodeReconciler {
		return &ValkeyNodeReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Recorder:  events.NewFakeRecorder(10),
			newConfigClient: func(_ context.Context, _ *ValkeyNodeReconciler, _ *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return fake, nil
			},
		}
	}
	recordRevision := func(revision string) {
		current := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeWith(aclSecretName)), current)).To(Succeed())
		current.Status.AppliedACLRevision = revision
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
	}
	recordedRevision := func() string {
		current := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeWith(aclSecretName)), current)).To(Succeed())
		return current.Status.AppliedACLRevision
	}

	readNode := func() *valkeyiov1alpha1.ValkeyNode {
		current := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeWith(aclSecretName)), current)).To(Succeed())
		return current
	}
	sessionsOpen := func() *metav1.Condition {
		return meta.FindStatusCondition(readNode().Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionDefaultUserSessionsOpen)
	}
	expectSessionsOpen := func(status metav1.ConditionStatus, reason string) {
		GinkgoHelper()
		cond := sessionsOpen()
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(status))
		Expect(cond.Reason).To(Equal(reason))
	}
	markSessionsOpen := func(status metav1.ConditionStatus, reason string) {
		current := readNode()
		meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
			Type: valkeyiov1alpha1.ValkeyNodeConditionDefaultUserSessionsOpen, Status: status, Reason: reason,
		})
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
	}

	BeforeEach(func() {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: aclSecretName, Namespace: "default"},
			Data:       map[string][]byte{aclFilename: []byte(aclFileContent)},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, secret))).To(Succeed())
		Expect(k8sClient.Create(ctx, nodeWith(aclSecretName))).To(Succeed())
	})
	AfterEach(func() {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, nodeWith(aclSecretName)))).To(Succeed())
	})

	It("does nothing when the node has no ACL secret", func() {
		fake := &fakeConfigClient{}
		synced, _, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(""))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(BeTrue())
		Expect(fake.aclLoads).To(BeZero(), "must not open a client when there is no ACL to manage")
	})

	It("treats a missing secret as nothing to apply", func() {
		fake := &fakeConfigClient{}
		synced, _, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith("does-not-exist"))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(BeTrue())
		Expect(fake.aclLoads).To(BeZero())
	})

	It("still reloads when the passwords already match, so non-password edits converge", func() {
		// A permissions-only change, or a removed user, leaves every desired
		// password hash untouched. The reload must not be skipped on that basis
		// or those edits would never reach the server.
		fake := &fakeConfigClient{aclHashes: desiredHashes}
		synced, _, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(BeTrue())
		Expect(fake.aclLoads).To(Equal(1), "the reload is unconditional")
	})

	It("reports synced once the mounted file has caught up", func() {
		fake := &fakeConfigClient{aclHashes: staleHashes, aclOnLoad: desiredHashes}
		synced, _, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(BeTrue())
		Expect(fake.aclLoads).To(Equal(1))
	})

	It("reports not synced when the mounted aclfile is still stale", func() {
		// aclOnLoad nil: the LOAD reads the pre-update file and changes nothing.
		fake := &fakeConfigClient{aclHashes: staleHashes}
		synced, _, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(BeFalse(), "a premature LOAD must not be reported as applied")
		Expect(fake.aclLoads).To(Equal(1))
	})

	It("returns an error when ACL LOAD fails", func() {
		fake := &fakeConfigClient{aclErr: fmt.Errorf("boom")}
		synced, _, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).To(HaveOccurred())
		Expect(synced).To(BeFalse())
	})

	It("closes default's connections when a load turns it off", func() {
		recordRevision("rev0")
		fake := &fakeConfigClient{
			aclHashes: desiredHashes, enabled: map[string]bool{"default": true},
			enabledOnLoad: map[string]bool{"default": false},
		}
		synced, revision, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(BeTrue())
		Expect(revision).To(Equal("rev1"))
		Expect(fake.killed).To(Equal([]string{"default"}))
		expectSessionsOpen(metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonSessionsClosed)
		Expect(recordedRevision()).To(Equal("rev0"), "the revision only records what was confirmed loaded")
	})

	It("closes them when the mounted aclfile turns default off though the Secret leaves it on", func() {
		// The kubelet refreshes the mount lazily, so a load can read a newer
		// or older file than the Secret holds. The close follows the server.
		const openSecret = "live-acl-users-open"
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: openSecret, Namespace: "default"},
			Data: map[string][]byte{aclFilename: []byte("user default on nopass ~* &* +@all\nuser " +
				aclRevisionUser + " off resetchannels -@all #rev2\n")},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, secret))).To(Succeed())
		fake := &fakeConfigClient{
			aclHashes: staleHashes, enabled: map[string]bool{"default": true},
			enabledOnLoad: map[string]bool{"default": false},
		}
		synced, _, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(openSecret))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(BeFalse(), "the mount has not caught up with the Secret")
		Expect(fake.killed).To(Equal([]string{"default"}), "the kill runs before the sync check")
		expectSessionsOpen(metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonSessionsClosed)
	})

	It("leaves default's connections alone for an ACL change while it is already off", func() {
		// Clients that have connected but not yet sent AUTH are reported as
		// default too; a rotated password must not drop them.
		fake := &fakeConfigClient{aclHashes: desiredHashes, enabled: map[string]bool{"default": false}}
		_, revision, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(revision).To(Equal("rev1"))
		Expect(fake.killed).To(BeEmpty())
		Expect(sessionsOpen()).To(BeNil(), "a node never seen with default on carries no condition")
	})

	It("leaves default's connections alone once they have been closed", func() {
		markSessionsOpen(metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonSessionsClosed)
		fake := &fakeConfigClient{aclHashes: desiredHashes, enabled: map[string]bool{"default": false}}
		_, _, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.killed).To(BeEmpty())
	})

	It("closes them when an earlier reconcile turned default off and stopped before the kill", func() {
		// An operator restart between the load and the kill: default is
		// already off before this load, and only the mark remembers it was on.
		markSessionsOpen(metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonDefaultUserEnabled)
		fake := &fakeConfigClient{aclHashes: desiredHashes, enabled: map[string]bool{"default": false}}
		_, _, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.killed).To(Equal([]string{"default"}))
		expectSessionsOpen(metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonSessionsClosed)
	})

	It("marks the node while default stays on, without a write per reconcile", func() {
		fake := &fakeConfigClient{aclHashes: desiredHashes, enabled: map[string]bool{"default": true}}
		r := reconcilerFor(fake)
		synced, _, err := r.applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(BeTrue())
		Expect(fake.killed).To(BeEmpty())
		expectSessionsOpen(metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonDefaultUserEnabled)

		before := readNode().ResourceVersion
		_, _, err = r.applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(readNode().ResourceVersion).To(Equal(before), "an unchanged mark is not rewritten")
	})

	It("keeps the close pending when the kill fails, retries it under a lagging mount, and kills once", func() {
		fake := &fakeConfigClient{
			aclHashes: staleHashes, enabled: map[string]bool{"default": true},
			enabledOnLoad: map[string]bool{"default": false}, killErr: fmt.Errorf("boom"),
		}
		r := reconcilerFor(fake)
		synced, _, err := r.applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).To(MatchError(ContainSubstring("boom")))
		Expect(synced).To(BeFalse())
		expectSessionsOpen(metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonCloseFailed)
		Expect(r.Recorder.(*events.FakeRecorder).Events).To(Receive(ContainSubstring("DefaultUserSessionsCloseFailed")))

		By("reconciling again, with default already off and the mount still stale")
		fake.killErr = nil
		synced, _, err = r.applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(BeFalse())
		Expect(fake.killed).To(Equal([]string{"default"}))
		expectSessionsOpen(metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonSessionsClosed)

		By("reconciling once the mount has caught up")
		fake.aclHashes = desiredHashes
		synced, _, err = r.applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(BeTrue())
		Expect(fake.killed).To(Equal([]string{"default"}), "the close is not repeated")
	})

	It("replaces CloseFailed when a load turns default back on before the close ran", func() {
		markSessionsOpen(metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonCloseFailed)
		fake := &fakeConfigClient{
			aclHashes: desiredHashes, enabled: map[string]bool{"default": false},
			enabledOnLoad: map[string]bool{"default": true},
		}
		_, _, err := reconcilerFor(fake).applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.killed).To(BeEmpty())
		expectSessionsOpen(metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonDefaultUserEnabled)
	})

	It("kills again when recording the close fails, so it runs at least once", func() {
		fake := &fakeConfigClient{
			aclHashes: desiredHashes, enabled: map[string]bool{"default": true},
			enabledOnLoad: map[string]bool{"default": false},
		}
		r := reconcilerFor(fake)
		failClosedWrite := true
		withWatch, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		r.Client = interceptor.NewClient(withWatch, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				if failClosedWrite && strings.Contains(string(data), valkeyiov1alpha1.ValkeyNodeReasonSessionsClosed) {
					return fmt.Errorf("status write failed")
				}
				return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		})
		_, _, err = r.applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).To(MatchError(ContainSubstring("status write failed")))
		Expect(fake.killed).To(Equal([]string{"default"}))
		expectSessionsOpen(metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonDefaultUserEnabled)

		By("reconciling again once the status write works")
		failClosedWrite = false
		_, _, err = r.applyLiveACL(ctx, nodeWith(aclSecretName))
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.killed).To(Equal([]string{"default", "default"}))
		expectSessionsOpen(metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonSessionsClosed)
	})
})

var _ = Describe("applyLiveConfig", Label("liveconfig"), func() {
	nodeWith := func(cfg map[string]string) *valkeyiov1alpha1.ValkeyNode {
		return &valkeyiov1alpha1.ValkeyNode{Spec: valkeyiov1alpha1.ValkeyNodeSpec{SharedConfigMapName: testSharedConfigMapName, ConfigRevision: testConfigRevision, Config: cfg}}
	}

	ctx := context.Background()

	It("applies only allowlisted keys", func() {
		fake := &fakeConfigClient{}
		r := &ValkeyNodeReconciler{
			newConfigClient: func(_ context.Context, _ *ValkeyNodeReconciler, _ *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return fake, nil
			},
		}
		applied, err := r.applyLiveConfig(ctx, nodeWith(map[string]string{
			"maxmemory-policy": "allkeys-lru",
			"appendonly":       "yes",
		}))
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(Equal(map[string]string{"maxmemory-policy": "allkeys-lru"}))
		Expect(fake.params).To(Equal(map[string]string{"maxmemory-policy": "allkeys-lru"}))
	})

	It("returns an error when CONFIG SET fails", func() {
		fake := &fakeConfigClient{err: fmt.Errorf("boom")}
		r := &ValkeyNodeReconciler{
			newConfigClient: func(_ context.Context, _ *ValkeyNodeReconciler, _ *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return fake, nil
			},
		}
		applied, err := r.applyLiveConfig(ctx, nodeWith(map[string]string{"maxmemory-policy": "allkeys-lru"}))
		Expect(err).To(HaveOccurred())
		Expect(applied).To(BeEmpty())
	})

	It("does not open a client when no allowlisted keys are present", func() {
		called := false
		r := &ValkeyNodeReconciler{
			newConfigClient: func(_ context.Context, _ *ValkeyNodeReconciler, _ *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				called = true
				return nil, nil
			},
		}
		applied, err := r.applyLiveConfig(ctx, nodeWith(map[string]string{"appendonly": "yes"}))
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(BeEmpty())
		Expect(called).To(BeFalse())
	})
})

var _ = Describe("ValkeyNode resolveRole dispatch", func() {
	ctx := context.Background()
	node := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "resolve-dispatch", Namespace: "default"},
	}

	It("uses the injected resolveRoleFunc when set", func() {
		r := &ValkeyNodeReconciler{
			resolveRoleFunc: func(_ context.Context, _ *valkeyiov1alpha1.ValkeyNode) string {
				return RolePrimary
			},
		}
		role, id := r.resolveRole(ctx, node)
		Expect(role).To(Equal(RolePrimary))
		Expect(id).To(BeEmpty())
	})
})

var _ = Describe("ValkeyNode Pod watch wiring", func() {
	ctx := context.Background()

	Describe("podToValkeyNode map function", func() {
		r := &ValkeyNodeReconciler{}

		It("maps a valkey pod to its owning ValkeyNode request", func() {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    "mycluster",
					LabelShardIndex: "1",
					LabelNodeIndex:  "2",
				},
			}}
			reqs := r.podToValkeyNode(ctx, pod)
			Expect(reqs).To(HaveLen(1))
			Expect(reqs[0].Name).To(Equal(valkeyNodeName("mycluster", 1, 2)))
			Expect(reqs[0].Namespace).To(Equal("default"))
		})

		It("returns no request when index labels are missing", func() {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Labels:    map[string]string{LabelCluster: "mycluster"},
			}}
			Expect(r.podToValkeyNode(ctx, pod)).To(BeEmpty())
		})

		It("returns no request when an index label is non-numeric", func() {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Labels: map[string]string{
					LabelCluster:    "mycluster",
					LabelShardIndex: "x",
					LabelNodeIndex:  "2",
				},
			}}
			Expect(r.podToValkeyNode(ctx, pod)).To(BeEmpty())
		})
	})

	Describe("valkeyPodPredicate", func() {
		p := valkeyPodPredicate()

		makePod := func(ready bool, ip string) *corev1.Pod {
			status := corev1.ConditionFalse
			if ready {
				status = corev1.ConditionTrue
			}
			return &corev1.Pod{Status: corev1.PodStatus{
				PodIP:      ip,
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
			}}
		}

		It("admits a readiness flip", func() {
			old := makePod(false, "10.0.0.1")
			neu := makePod(true, "10.0.0.1")
			Expect(p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: neu})).To(BeTrue())
		})

		It("admits a ContainersReady flip while Pod Ready waits on the readiness gate", func() {
			old := makePod(false, "10.0.0.1")
			neu := makePod(false, "10.0.0.1")
			neu.Status.Conditions = append(neu.Status.Conditions, corev1.PodCondition{Type: corev1.ContainersReady, Status: corev1.ConditionTrue})
			Expect(p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: neu})).To(BeTrue())
		})

		It("admits an IP change", func() {
			old := makePod(true, "10.0.0.1")
			neu := makePod(true, "10.0.0.2")
			Expect(p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: neu})).To(BeTrue())
		})

		It("drops a no-op status update", func() {
			old := makePod(true, "10.0.0.1")
			neu := makePod(true, "10.0.0.1")
			Expect(p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: neu})).To(BeFalse())
		})

		It("admits create and delete events", func() {
			pod := makePod(true, "10.0.0.1")
			Expect(p.Create(event.CreateEvent{Object: pod})).To(BeTrue())
			Expect(p.Delete(event.DeleteEvent{Object: pod})).To(BeTrue())
		})
	})
})
