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
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// persistenceNode builds a minimal ValkeyNode for exercising the persistence
// CEL validation on ValkeyNodeSpec. An omitted workloadType leaves the field
// to its StatefulSet default.
func persistenceNode(name string, p *valkeyiov1alpha1.PersistenceSpec) *valkeyiov1alpha1.ValkeyNode {
	return &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: valkeyiov1alpha1.ValkeyNodeSpec{
			SharedConfigMapName: testSharedConfigMapName,
			ConfigRevision:      testConfigRevision,
			Persistence:         p,
		},
	}
}

var _ = Describe("ValkeyNodeSpec persistence.size CEL validation", func() {
	var ctx context.Context

	BeforeEach(func() { ctx = context.Background() })

	// create returns the API server's verdict and deletes the node at the
	// end of the spec if it was admitted.
	create := func(node *valkeyiov1alpha1.ValkeyNode) error {
		err := k8sClient.Create(ctx, node)
		if err == nil {
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, node)
			})
		}
		return err
	}

	// createRawSize creates the node with persistence.size as a bare JSON
	// integer. The x-kubernetes-int-or-string schema admits it, and the
	// typed client cannot express it: resource.Quantity always marshals to
	// a string, so the API server stores the integer and transition rules
	// see it in oldSelf.
	createRawSize := func(name string, size int64) error {
		GinkgoHelper()
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "valkey.io/v1alpha1",
			"kind":       "ValkeyNode",
			"metadata":   map[string]any{"name": name, "namespace": "default"},
			"spec": map[string]any{
				"sharedConfigMapName": testSharedConfigMapName,
				"configRevision":      testConfigRevision,
				"persistence":         map[string]any{"size": size},
			},
		}}
		err := k8sClient.Create(ctx, obj)
		if err == nil {
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, obj)
			})
		}
		return err
	}

	// patchRawSize merge-patches persistence.size with the given raw
	// value: an int64 stays an integer on the wire, a string stays a
	// string.
	patchRawSize := func(name string, size any) error {
		GinkgoHelper()
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
		raw, err := json.Marshal(map[string]any{"spec": map[string]any{"persistence": map[string]any{"size": size}}})
		Expect(err).NotTo(HaveOccurred())
		return k8sClient.Patch(ctx, node, client.RawPatch(types.MergePatchType, raw))
	}

	// labelPatch updates only the labels, mirroring the kubectl label
	// repro: the spec is untouched, so oldSelf keeps the stored integer.
	labelPatch := func(name string) error {
		GinkgoHelper()
		node := &valkeyiov1alpha1.ValkeyNode{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, node)).To(Succeed())
		return k8sClient.Patch(ctx, node, client.RawPatch(types.MergePatchType,
			[]byte(`{"metadata":{"labels":{"probe":"integer"}}}`)))
	}

	// expectInvalid requires a validation rejection, not some other error
	// such as a conflict, carrying the given rule message.
	expectInvalid := func(err error, message string) {
		GinkgoHelper()
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got %v", err)
		Expect(err.Error()).To(ContainSubstring(message))
	}

	Context("persistence.size must be greater than zero", func() {
		const message = "size must be greater than zero"

		It("rejects a size of 0", func() {
			expectInvalid(create(persistenceNode("node-size-zero", persistenceSpec("0", ""))), message)
		})

		It("rejects a zero integer size", func() {
			err := createRawSize("node-size-int-zero", 0)
			expectInvalid(err, message)
			Expect(err.Error()).NotTo(ContainSubstring("no such overload"))
		})

		It("accepts a positive size", func() {
			Expect(create(persistenceNode("node-size-positive", persistenceSpec("1Mi", "")))).To(Succeed())
		})
	})

	Context("persistence.size as a bare integer", func() {
		const message = "persistence.size may only be expanded"

		It("stores the integer and accepts an unrelated update", func() {
			Expect(createRawSize("node-size-int-update", 1073741824)).To(Succeed())

			stored := &unstructured.Unstructured{}
			stored.SetGroupVersionKind(valkeyiov1alpha1.GroupVersion.WithKind("ValkeyNode"))
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "node-size-int-update", Namespace: "default"}, stored)).To(Succeed())
			size, ok, err := unstructured.NestedInt64(stored.Object, "spec", "persistence", "size")
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
			Expect(size).To(Equal(int64(1073741824)))

			Expect(labelPatch("node-size-int-update")).To(Succeed())
		})

		It("accepts moving from an integer to the same size as a string", func() {
			Expect(createRawSize("node-size-int-to-string", 1073741824)).To(Succeed())
			Expect(patchRawSize("node-size-int-to-string", "1Gi")).To(Succeed())
		})

		It("accepts expanding an integer size", func() {
			Expect(createRawSize("node-size-int-expand", 1073741824)).To(Succeed())
			Expect(patchRawSize("node-size-int-expand", int64(2147483648))).To(Succeed())
		})

		// The rejection must come from the size rule itself. A rejection
		// that carries the CEL overload error instead means the integer
		// still reaches quantity() unchecked.
		It("rejects shrinking an integer size", func() {
			Expect(createRawSize("node-size-int-shrink", 2147483648)).To(Succeed())
			err := patchRawSize("node-size-int-shrink", 1073741824)
			expectInvalid(err, message)
			Expect(err.Error()).NotTo(ContainSubstring("no such overload"))
		})

		// The new value is the integer here, so a rule that wraps only
		// oldSelf in string() still hits quantity(int) and fails with the
		// overload error instead of the shrink message. The integer to
		// integer shrink above covers the rule that wraps only self.
		It("rejects shrinking from a string to a smaller integer", func() {
			Expect(create(persistenceNode("node-size-string-to-int", persistenceSpec("1Gi", "")))).To(Succeed())
			err := patchRawSize("node-size-string-to-int", int64(536870912))
			expectInvalid(err, message)
			Expect(err.Error()).NotTo(ContainSubstring("no such overload"))
		})
	})
})
