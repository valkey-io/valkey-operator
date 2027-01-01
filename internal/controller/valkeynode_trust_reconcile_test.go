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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// The applied ACL revision is recorded, and the trust bundle reloaded, only
// once the node's ACL is confirmed loaded: never under a stale or failed ACL
// load. A failed reload is reported as TrustBundleApplied=False and retried at
// a fixed cadence, not returned as an error. These run the whole Reconcile, so
// moving either step ahead of the ACL check fails them.
var _ = Describe("ValkeyNode trust bundle reload ordering", func() {
	const (
		aclSecret = "trust-order-acl"
		revision  = "aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000"
	)
	var (
		ctx  context.Context
		node *valkeyiov1alpha1.ValkeyNode
		r    *ValkeyNodeReconciler
		req  reconcile.Request
	)
	desired := map[string][]string{"alice": {"aaa"}, aclRevisionUser: {revision}}

	// markRolledOut reports the StatefulSet as rolled out at its current
	// generation, as the StatefulSet controller would.
	markRolledOut := func() {
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: valkeyNodeResourceName(node)}, sts)).To(Succeed())
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.UpdatedReplicas, sts.Status.AvailableReplicas = 1, 1, 1, 1
		sts.Status.CurrentRevision, sts.Status.UpdateRevision = "rev-1", "rev-1"
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
	}
	// runToLive runs Reconcile against a node whose workload envtest reports as
	// rolled out with a Ready pod, with cfg standing in for the Valkey server.
	runToLive := func(cfg *fakeConfigClient) (reconcile.Result, error) {
		r = &ValkeyNodeReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(100),
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
				return cfg, nil
			},
			resolveRoleFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) string { return RolePrimary },
			nodeInfoFunc:    func(context.Context, *valkeyiov1alpha1.ValkeyNode) (string, error) { return "", nil },
		}
		req = reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)}

		// The first pass creates the StatefulSet; mark it rolled out and give it
		// a Ready pod, as the StatefulSet controller and kubelet would.
		_, _ = r.Reconcile(ctx, req)
		markRolledOut()
		labels := valkeyNodeLabels(node)
		labels[appsv1.StatefulSetRevisionLabel] = "rev-1"
		labels[appsv1.StatefulSetRevisionLabel] = "rev-1"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(node) + "-0", Namespace: node.Namespace, Labels: labels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "valkey/valkey:9.0.0"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.0.0.9"
		pod.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		return r.Reconcile(ctx, req)
	}
	// reconcileToLive is runToLive for a node that ends Ready, so the pass
	// reaches the live steps.
	reconcileToLive := func(cfg *fakeConfigClient) (reconcile.Result, error) {
		result, err := runToLive(cfg)
		got := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, req.NamespacedName, got)).To(Succeed())
		expectNodeReady(got, true, "the pass must reach the live steps for this test to mean anything")
		return result, err
	}
	reloaded := func(cfg *fakeConfigClient) bool { return cfg.params["tls-ca-cert-file"] != "" }
	current := func() *valkeyiov1alpha1.ValkeyNode {
		got := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), got)).To(Succeed())
		return got
	}
	appliedRevision := func() string { return current().Status.AppliedACLRevision }
	trustCondition := func() *metav1.Condition {
		return meta.FindStatusCondition(current().Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionTrustBundleApplied)
	}

	BeforeEach(func() {
		ctx = context.Background()
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: aclSecret, Namespace: "default"},
			Data: map[string][]byte{aclFilename: fmt.Appendf(nil,
				"user alice on #aaa ~* +@all\nuser %s off resetchannels -@all #%s\n", aclRevisionUser, revision)},
		}))).To(Succeed())
		node = &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName:    "trust-order-",
				Namespace:       "default",
				OwnerReferences: testParentRefs(),
			},
			Spec: valkeyiov1alpha1.ValkeyNodeSpec{
				SharedConfigMapName: testSharedConfigMapName,
				ConfigRevision:      testConfigRevision,
				WorkloadType:        valkeyiov1alpha1.WorkloadTypeStatefulSet,
				UsersACLSecretName:  aclSecret,
				TLS: &valkeyiov1alpha1.NodeTLSSpec{
					ServerName: "localhost",
					Certificates: valkeyiov1alpha1.NodeTLSCertificates{
						Server:      valkeyiov1alpha1.NodeCertificateRef{SecretName: "trust-order-server"},
						TrustBundle: &valkeyiov1alpha1.NodeTrustBundleRef{SecretName: "trust-order-bundle"},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, withParentFields(node))).To(Succeed())
	})

	AfterEach(func() {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
		_ = k8sClient.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(node), Namespace: node.Namespace}})
		_ = k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(node) + "-0", Namespace: node.Namespace}})
	})

	It("neither records nor reloads while the mounted ACL is stale", func() {
		cfg := &fakeConfigClient{aclHashes: map[string][]string{"alice": {"old"}}}
		_, err := reconcileToLive(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.aclLoads).To(BeNumerically(">", 0), "the ACL load ran")
		Expect(reloaded(cfg)).To(BeFalse(), "no reload under a stale ACL")
		Expect(appliedRevision()).To(BeEmpty())
		Expect(trustCondition()).To(BeNil())
	})

	It("neither records nor reloads when the ACL load fails", func() {
		cfg := &fakeConfigClient{aclErr: fmt.Errorf("boom")}
		_, err := reconcileToLive(cfg)
		Expect(err).To(HaveOccurred())
		Expect(reloaded(cfg)).To(BeFalse())
		Expect(appliedRevision()).To(BeEmpty())
		Expect(trustCondition()).To(BeNil())
	})

	It("records the revision and reloads once the ACL is confirmed loaded", func() {
		cfg := &fakeConfigClient{aclHashes: map[string][]string{"alice": {"old"}}, aclOnLoad: desired}
		_, err := reconcileToLive(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.params).To(HaveKeyWithValue("tls-ca-cert-file", "/tls/ca.crt"))
		Expect(appliedRevision()).To(Equal(revision))
		cond := trustCondition()
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonApplied))
	})

	It("records the revision and reloads while the per-node Service name is taken", func() {
		node.Spec.Service = &valkeyiov1alpha1.ValkeyNodeServiceSpec{}
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
		taken := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(node), Namespace: node.Namespace},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{"app": "mine"},
				Ports:    []corev1.ServicePort{{Name: appName, Port: DefaultPort}},
			},
		}
		Expect(k8sClient.Create(ctx, taken)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, taken) }()

		cfg := &fakeConfigClient{aclHashes: map[string][]string{"alice": {"old"}}, aclOnLoad: desired}
		result, err := runToLive(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(30 * time.Second))
		expectNodeReady(current(), false)
		Expect(cfg.params).To(HaveKeyWithValue("tls-ca-cert-file", "/tls/ca.crt"))
		Expect(appliedRevision()).To(Equal(revision))
		cond := trustCondition()
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	})

	It("loads the ACL and trust bundle while a multiline setting holds the ConfigMap", func() {
		cfg := &fakeConfigClient{aclHashes: map[string][]string{"alice": {"old"}}}
		_, err := reconcileToLive(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(reloaded(cfg)).To(BeFalse())

		// An older operator could leave a running pod with a multiline spec.
		latest := current()
		latest.Spec.Config = map[string]string{"save": "60 1\n", "maxmemory": "100mb"}
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		cfg.aclOnLoad = desired
		_, err = r.Reconcile(ctx, req)
		Expect(err).To(MatchError(ContainSubstring("spec.config")))
		got := current()
		Expect(meta.FindStatusCondition(got.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)).
			To(HaveField("Reason", valkeyiov1alpha1.ValkeyNodeReasonConfigMapError))
		Expect(got.Status.AppliedLiveConfig).To(BeEmpty())
		Expect(meta.IsStatusConditionFalse(got.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionLiveConfigApplied)).To(BeTrue())
		Expect(got.Status.AppliedACLRevision).To(Equal(revision))
		Expect(reloaded(cfg)).To(BeTrue())
	})

	It("reports a failed reload and retries it at a fixed cadence", func() {
		cfg := &fakeConfigClient{aclHashes: map[string][]string{"alice": {"old"}}, aclOnLoad: desired, err: fmt.Errorf("CONFIG SET refused")}
		result, err := reconcileToLive(cfg)
		Expect(err).NotTo(HaveOccurred(), "an error would put the node on exponential backoff")
		Expect(result.RequeueAfter).To(Equal(10 * time.Second))
		Expect(appliedRevision()).To(Equal(revision), "the ACL revision does not depend on the reload")
		cond := trustCondition()
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ValkeyNodeReasonApplyFailed))
		Expect(cond.Message).To(ContainSubstring("CONFIG SET refused"))

		By("recovering once the bundle loads")
		cfg.err = nil
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(trustCondition().Status).To(Equal(metav1.ConditionTrue))
	})

	It("clears the condition once the trust bundle is removed", func() {
		cfg := &fakeConfigClient{aclHashes: map[string][]string{"alice": {"old"}}, aclOnLoad: desired}
		_, err := reconcileToLive(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(trustCondition()).NotTo(BeNil())

		latest := current()
		latest.Spec.TLS.Certificates.TrustBundle = nil
		Expect(setDesiredWorkloadRevision(latest)).To(Succeed())
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		_, _ = r.Reconcile(ctx, req) // updates the StatefulSet template
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: valkeyNodeResourceName(node)}, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Volumes).To(ContainElement(SatisfyAll(
			HaveField("Name", tlsVolumeName),
			HaveField("Projected", BeNil()),
		)))
		markRolledOut()
		delete(cfg.params, "tls-ca-cert-file")
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		expectNodeReady(current(), true, "the pass must reach the live steps for this test to mean anything")
		Expect(reloaded(cfg)).To(BeFalse(), "no reload without a trust bundle")
		Expect(trustCondition()).To(BeNil())
	})
})
