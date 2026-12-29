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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// A user whose password Secret cannot be read must not stop topology work or
// freeze ACL changes for other users. Existing broken users keep their last
// password hashes with current spec permissions, new broken users are omitted
// (including on a brand-new cluster), every other user and system user change
// applies, and Degraded names each broken user. Any other ACL failure (such as
// a failed create/update of the internal ACL Secret) still blocks reconciliation.
var _ = Describe("Users ACL with an unresolvable password Secret", func() {
	const ns = "default"

	user := func(name, secret string) valkeyiov1alpha1.ACLUserSpec {
		return valkeyiov1alpha1.ACLUserSpec{
			Name:           name,
			Password:       &valkeyiov1alpha1.ACLUserPassword{Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: nonZeroPtr(secret), Keys: []string{"current"}}},
			ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: new("+@read")},
		}
	}
	passwordSecret := func(name string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			StringData: map[string]string{"current": name + "-pw"},
		}
	}
	newReconciler := func() (*ValkeyClusterReconciler, *events.FakeRecorder) {
		recorder := events.NewFakeRecorder(100)
		return &ValkeyClusterReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: k8sClient.Scheme(), Recorder: recorder, ValkeyClients: testValkeyClients(k8sClient)}, recorder
	}
	reconcileOnce := func(r *ValkeyClusterReconciler, cluster *valkeyiov1alpha1.ValkeyCluster) error {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		return err
	}
	nodeNames := func(cluster *valkeyiov1alpha1.ValkeyCluster) []string {
		nodes := &valkeyiov1alpha1.ValkeyNodeList{}
		Expect(k8sClient.List(ctx, nodes, client.InNamespace(ns), client.MatchingLabels{LabelCluster: cluster.Name})).To(Succeed())
		names := make([]string, 0, len(nodes.Items))
		for i := range nodes.Items {
			names = append(names, nodes.Items[i].Name)
		}
		return names
	}
	aclFile := func(cluster *valkeyiov1alpha1.ValkeyCluster) (string, error) {
		secret := &corev1.Secret{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: getInternalSecretName(cluster.Name), Namespace: ns}, secret); err != nil {
			return "", err
		}
		return string(secret.Data[aclFilename]), nil
	}
	degraded := func(cluster *valkeyiov1alpha1.ValkeyCluster) *metav1.Condition {
		stored := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored)).To(Succeed())
		return meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	}
	drainEvents := func(recorder *events.FakeRecorder) []string {
		var got []string
		for {
			select {
			case e := <-recorder.Events:
				got = append(got, e)
			default:
				return got
			}
		}
	}
	cleanup := func(cluster *valkeyiov1alpha1.ValkeyCluster, secrets ...string) {
		nodes := &valkeyiov1alpha1.ValkeyNodeList{}
		_ = k8sClient.List(ctx, nodes, client.InNamespace(ns), client.MatchingLabels{LabelCluster: cluster.Name})
		for i := range nodes.Items {
			_ = k8sClient.Delete(ctx, &nodes.Items[i])
		}
		_ = k8sClient.Delete(ctx, cluster)
		for _, name := range append(secrets, getInternalSecretName(cluster.Name), getSystemPasswordSecretName(cluster.Name)) {
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}})
		}
		_ = k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: GetSharedConfigMapName(cluster.Name), Namespace: ns}})
	}

	It("keeps the last aclfile and still scales out while a user Secret is missing", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "acl-unresolved", Namespace: ns},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards: 2,
				ACL:    &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user("alice", "acl-unresolved-alice")}},
			},
		}
		defer cleanup(cluster, "acl-unresolved-alice", "acl-unresolved-bob")
		Expect(k8sClient.Create(ctx, passwordSecret("acl-unresolved-alice"))).To(Succeed())
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		r, recorder := newReconciler()

		By("reconciling a cluster whose only user resolves")
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		Expect(nodeNames(cluster)).To(ConsistOf("acl-unresolved-0-0", "acl-unresolved-1-0"))
		before, err := aclFile(cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(before).To(ContainSubstring("user alice "))
		_ = drainEvents(recorder)

		// envtest runs no pods, so mark the existing nodes Ready the way a
		// running cluster would report them; otherwise the node loop waits on
		// the first node and never reaches the new shard.
		for _, name := range nodeNames(cluster) {
			node := &valkeyiov1alpha1.ValkeyNode{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, node)).To(Succeed())
			setNodeReady(node, true)
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		}

		By("adding a shard and a user whose Secret does not exist")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.Shards = 3
		cluster.Spec.ACL.Users = append(cluster.Spec.ACL.Users, user("bob", "acl-unresolved-bob"))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		Expect(reconcileOnce(r, cluster)).To(Succeed())

		By("creating the new shard's ValkeyNode anyway")
		Expect(nodeNames(cluster)).To(ContainElement("acl-unresolved-2-0"))

		By("leaving the internal ACL Secret at its last good aclfile")
		after, err := aclFile(cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(after).To(Equal(before))

		By("reporting the user, the Secret and the failure on Degraded, with an event")
		cond := degraded(cluster)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonUsersACLUnresolved))
		Expect(cond.Message).To(Equal("user bob: Secret acl-unresolved-bob not found (left out)"))
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("UsersACLUnresolved")))

		By("repeating the failure without a second event")
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		Expect(drainEvents(recorder)).NotTo(ContainElement(ContainSubstring("UsersACLUnresolved")))

		By("preserving UsersACLUnresolved without re-emitting a warning across a transient fatal ACL write failure")
		beforeTransition := cond.LastTransitionTime
		failing, _ := newReconciler()
		failing.Client = failingSecretUpdateClient{Client: k8sClient, name: getInternalSecretName(cluster.Name)}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.ACL.Users[0].Commands = &valkeyiov1alpha1.CommandsAclSpec{Allow: []string{"@read", "@write"}}
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		Expect(reconcileOnce(failing, cluster)).To(MatchError(ContainSubstring("injected update failure")))
		stillDegraded := degraded(cluster)
		Expect(stillDegraded).NotTo(BeNil())
		Expect(stillDegraded.Reason).To(Equal(valkeyiov1alpha1.ReasonUsersACLUnresolved))
		Expect(stillDegraded.LastTransitionTime).To(Equal(beforeTransition))
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		Expect(drainEvents(recorder)).NotTo(ContainElement(ContainSubstring("UsersACLUnresolved")))

		By("naming the missing key once the Secret exists without it")
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "acl-unresolved-bob", Namespace: ns},
			StringData: map[string]string{"previous": "old"},
		})).To(Succeed())
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		cond = degraded(cluster)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Message).To(Equal("user bob: Secret acl-unresolved-bob has no key current (left out)"))
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("has no key current")))

		By("rebuilding the aclfile and clearing Degraded once the key appears")
		bobSecret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "acl-unresolved-bob", Namespace: ns}, bobSecret)).To(Succeed())
		bobSecret.Data["current"] = []byte("bob-pw")
		Expect(k8sClient.Update(ctx, bobSecret)).To(Succeed())
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		rebuilt, err := aclFile(cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(rebuilt).To(ContainSubstring("user bob "))
		Expect(degraded(cluster)).To(BeNil())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("UsersACLResolved")))
	})

	It("lands system user changes in the system-passwords Secret while a user Secret is missing", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "acl-system-first", Namespace: ns},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:   1,
				Exporter: &valkeyiov1alpha1.ExporterSpec{Enabled: new(false)},
				ACL:      &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user("alice", "acl-system-first-alice")}},
			},
		}
		defer cleanup(cluster, "acl-system-first-alice", "acl-system-first-bob")
		Expect(k8sClient.Create(ctx, passwordSecret("acl-system-first-alice"))).To(Succeed())
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		r, _ := newReconciler()
		systemPasswords := func() map[string][]byte {
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: getSystemPasswordSecretName(cluster.Name), Namespace: ns}, secret)).To(Succeed())
			return secret.Data
		}

		By("reconciling with the exporter disabled, so its system user has no password yet")
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		Expect(systemPasswords()).NotTo(HaveKey(exporterUser))

		By("enabling the exporter while adding a user whose Secret does not exist")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.Exporter.Enabled = new(true)
		cluster.Spec.ACL.Users = append(cluster.Spec.ACL.Users, user("bob", "acl-system-first-bob"))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		Expect(reconcileOnce(r, cluster)).To(Succeed())

		By("writing the exporter password to both the system-passwords Secret and the aclfile while bob is omitted")
		Expect(systemPasswords()).To(HaveKey(exporterUser))
		acl, err := aclFile(cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(acl).NotTo(ContainSubstring("user bob "))
		Expect(acl).To(ContainSubstring("user " + exporterUser + " "))
		Expect(degraded(cluster)).NotTo(BeNil())

		By("adding bob to the aclfile and clearing Degraded once the user Secret resolves")
		Expect(k8sClient.Create(ctx, passwordSecret("acl-system-first-bob"))).To(Succeed())
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		acl, err = aclFile(cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(acl).To(ContainSubstring("user bob "))
		Expect(acl).To(ContainSubstring("user " + exporterUser + " "))
		Expect(degraded(cluster)).To(BeNil())
	})

	It("still returns any other ACL failure on a cluster that has an aclfile", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "acl-write-fails", Namespace: ns},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards: 1,
				ACL:    &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user("alice", "acl-write-fails-alice")}},
			},
		}
		defer cleanup(cluster, "acl-write-fails-alice", "acl-write-fails-carol")
		Expect(k8sClient.Create(ctx, passwordSecret("acl-write-fails-alice"))).To(Succeed())
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		r, _ := newReconciler()
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		before, err := aclFile(cluster)
		Expect(err).NotTo(HaveOccurred())

		By("adding a user whose Secret exists while the internal ACL Secret cannot be written")
		Expect(k8sClient.Create(ctx, passwordSecret("acl-write-fails-carol"))).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.ACL.Users = append(cluster.Spec.ACL.Users, user("carol", "acl-write-fails-carol"))
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		failing, recorder := newReconciler()
		failing.Client = failingSecretUpdateClient{Client: k8sClient, name: getInternalSecretName(cluster.Name)}
		err = reconcileOnce(failing, cluster)
		Expect(err).To(MatchError(ContainSubstring("injected update failure")))

		By("reporting the failure on Ready, not on Degraded, and leaving the aclfile as it was")
		stored := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored)).To(Succeed())
		ready := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(valkeyiov1alpha1.ReasonUsersAclError))
		Expect(meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)).To(BeNil())
		Expect(drainEvents(recorder)).NotTo(ContainElement(ContainSubstring("UsersACLUnresolved")))
		after, err := aclFile(cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(after).To(Equal(before))
	})

	It("still blocks the first reconcile on an ACL error not tied to one user", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "acl-first-err", Namespace: ns},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards: 1,
				ACL:    &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user("alice", "acl-first-err-alice")}},
			},
		}
		defer cleanup(cluster, "acl-first-err-alice")
		Expect(k8sClient.Create(ctx, passwordSecret("acl-first-err-alice"))).To(Succeed())
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		failing, _ := newReconciler()
		failing.Client = failingSecretCreateClient{Client: k8sClient, name: getInternalSecretName(cluster.Name)}

		By("returning the error and creating no ValkeyNodes when creating the internal ACL Secret fails")
		err := reconcileOnce(failing, cluster)
		Expect(err).To(MatchError(ContainSubstring("injected create failure")))
		Expect(nodeNames(cluster)).To(BeEmpty())
		_, err = aclFile(cluster)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), fmt.Sprintf("internal ACL Secret must not exist yet, got %v", err))
		stored := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored)).To(Succeed())
		ready := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(valkeyiov1alpha1.ReasonUsersAclError))
		Expect(meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)).To(BeNil())

		By("starting the cluster once the write succeeds")
		r, _ := newReconciler()
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		Expect(nodeNames(cluster)).To(ConsistOf("acl-first-err-0-0"))
	})

	It("starts a brand-new cluster without a broken user and reports Degraded", func() {
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "acl-first-broken", Namespace: ns},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards: 1,
				ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{
					user("alice", "acl-first-broken-alice"),
					user("carol", "acl-first-broken-carol"),
				}},
			},
		}
		defer cleanup(cluster, "acl-first-broken-alice", "acl-first-broken-carol")
		Expect(k8sClient.Create(ctx, passwordSecret("acl-first-broken-alice"))).To(Succeed())
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		r, recorder := newReconciler()

		By("starting the cluster with alice and without carol while carol's Secret is missing")
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		Expect(nodeNames(cluster)).To(ConsistOf("acl-first-broken-0-0"))
		acl, err := aclFile(cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(acl).To(ContainSubstring("user alice "))
		Expect(acl).NotTo(ContainSubstring("user carol "))
		cond := degraded(cluster)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(valkeyiov1alpha1.ReasonUsersACLUnresolved))
		Expect(cond.Message).To(Equal("user carol: Secret acl-first-broken-carol not found (left out)"))
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("UsersACLUnresolved")))

		By("adding carol and clearing Degraded once carol's Secret exists")
		Expect(k8sClient.Create(ctx, passwordSecret("acl-first-broken-carol"))).To(Succeed())
		Expect(reconcileOnce(r, cluster)).To(Succeed())
		acl, err = aclFile(cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(acl).To(ContainSubstring("user carol "))
		Expect(degraded(cluster)).To(BeNil())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring("UsersACLResolved")))
	})
})

// failingSecretCreateClient fails every Create of the named Secret, standing in
// for an API error while the internal ACL Secret is first created.
type failingSecretCreateClient struct {
	client.Client
	name string
}

func (c failingSecretCreateClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if secret, ok := obj.(*corev1.Secret); ok && secret.Name == c.name {
		return apierrors.NewInternalError(fmt.Errorf("injected create failure"))
	}
	return c.Client.Create(ctx, obj, opts...)
}

// failingSecretUpdateClient fails every Update of the named Secret, standing in
// for an API error while the internal ACL Secret is written.
type failingSecretUpdateClient struct {
	client.Client
	name string
}

func (c failingSecretUpdateClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if secret, ok := obj.(*corev1.Secret); ok && secret.Name == c.name {
		return apierrors.NewInternalError(fmt.Errorf("injected update failure"))
	}
	return c.Client.Update(ctx, obj, opts...)
}
