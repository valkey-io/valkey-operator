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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	valkeyiov1beta1 "github.com/valkey-io/valkey-operator/api/v1beta1"
)

var _ = Describe("v1beta1 storage", func() {
	ctx := context.Background()

	createBeta := func(name string, spec valkeyiov1alpha1.ValkeyClusterSpec) error {
		obj := &valkeyiov1beta1.ValkeyCluster{}
		obj.Name = name
		obj.Namespace = "default"
		obj.Spec = spec
		err := k8sClient.Create(ctx, obj)
		if err == nil {
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, obj) })
		}
		return err
	}

	It("keeps a stored spec.replicas when status is written", func() {
		const name = "v1beta1-stored-replicas"
		withDeprecatedFieldRulesRemoved(ctx, func() {
			u := &unstructured.Unstructured{}
			u.SetAPIVersion("valkey.io/v1alpha1")
			u.SetKind("ValkeyCluster")
			u.SetName(name)
			u.SetNamespace("default")
			Expect(unstructured.SetNestedMap(u.Object, map[string]any{"shards": int64(1), "replicas": int64(1)}, "spec")).To(Succeed())
			Expect(k8sClient.Create(ctx, u)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, u) })
		})

		stored := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, stored)).To(Succeed())
		Expect(stored.GetReplicasPerShard()).To(Equal(int32(1)))
		stored.Status.State = new(valkeyiov1alpha1.ClusterStateReady)
		Expect(k8sClient.Status().Update(ctx, stored)).To(Succeed())

		for _, version := range []string{"valkey.io/v1alpha1", "valkey.io/v1beta1"} {
			got := &unstructured.Unstructured{}
			got.SetAPIVersion(version)
			got.SetKind("ValkeyCluster")
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, got)).To(Succeed())
			replicas, found, err := unstructured.NestedInt64(got.Object, "spec", "replicas")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), version)
			Expect(replicas).To(Equal(int64(1)), version)
		}

		again := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, again)).To(Succeed())
		Expect(again.GetReplicasPerShard()).To(Equal(int32(1)))
	})

	It("keeps a stored spec.users when status is written", func() {
		const name = "v1beta1-stored-users"
		withDeprecatedFieldRulesRemoved(ctx, func() {
			u := &unstructured.Unstructured{}
			u.SetAPIVersion("valkey.io/v1alpha1")
			u.SetKind("ValkeyCluster")
			u.SetName(name)
			u.SetNamespace("default")
			Expect(unstructured.SetNestedMap(u.Object, map[string]any{
				"shards": int64(1),
				"users":  []any{map[string]any{"name": "alice", "nopass": true}},
			}, "spec")).To(Succeed())
			Expect(k8sClient.Create(ctx, u)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, u) })
		})

		stored := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, stored)).To(Succeed())
		stored.Status.State = new(valkeyiov1alpha1.ClusterStateReady)
		Expect(k8sClient.Status().Update(ctx, stored)).To(Succeed())

		got := &unstructured.Unstructured{}
		got.SetAPIVersion("valkey.io/v1beta1")
		got.SetKind("ValkeyCluster")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, got)).To(Succeed())
		users, found, err := unstructured.NestedSlice(got.Object, "spec", "users")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(users).To(HaveLen(1))
		Expect(users[0].(map[string]any)["name"]).To(Equal("alice"))
	})

	It("rejects a new spec.replicas and accepts replicasPerShard", func() {
		err := createBeta("v1beta1-reject-replicas", valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:   1,
			Replicas: 1, //nolint:staticcheck // legacy spec.replicas
		})
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
		Expect(err.Error()).To(ContainSubstring(replicasRejectMessage))

		Expect(createBeta("v1beta1-replicas-per-shard", valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           1,
			ReplicasPerShard: new(int32(1)),
		})).To(Succeed())
	})
})
