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
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// schemaBound names a location under openAPIV3Schema. withSchemaBoundsRemoved
// deletes maxLength, maximum, and maxItems there so a value stored before the
// bound existed can be written. The bounds are restored before it returns.
type schemaBound struct {
	path []string
}

func withSchemaBoundsRemoved(ctx context.Context, crdName string, bounds []schemaBound, message string, probe func() error, fn func()) {
	GinkgoHelper()
	key := client.ObjectKey{Name: crdName}
	getCRD := func(g Gomega) *unstructured.Unstructured {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
		g.Expect(k8sClient.Get(ctx, key, crd)).To(Succeed())
		return crd
	}
	setVersions := func(versions []any) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			crd := getCRD(g)
			g.Expect(unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions")).To(Succeed())
			g.Expect(k8sClient.Update(ctx, crd)).To(Succeed())
		}).WithTimeout(30 * time.Second).Should(Succeed())
	}

	saved, _, err := unstructured.NestedSlice(getCRD(Default).Object, "spec", "versions")
	Expect(err).NotTo(HaveOccurred())
	relaxed, _, err := unstructured.NestedSlice(getCRD(Default).Object, "spec", "versions")
	Expect(err).NotTo(HaveOccurred())
	for _, bound := range bounds {
		path := append([]string{"schema", "openAPIV3Schema"}, bound.path...)
		removed := 0
		for i := range relaxed {
			version, ok := relaxed[i].(map[string]any)
			Expect(ok).To(BeTrue())
			removed += dropSchemaBounds(version, path)
		}
		Expect(removed).To(BeNumerically(">", 0), "no maxLength, maximum, or maxItems at %v", bound.path)
	}

	setVersions(relaxed)
	defer func() {
		setVersions(saved)
		Eventually(probe).WithTimeout(30 * time.Second).Should(MatchError(ContainSubstring(message)))
	}()
	Eventually(probe).WithTimeout(30 * time.Second).Should(Succeed())
	fn()
}

// dropSchemaBounds deletes maxLength, maximum, and maxItems at path and
// returns how many keys it deleted.
func dropSchemaBounds(obj map[string]any, path []string) int {
	cur := obj
	for _, step := range path {
		next, ok := cur[step].(map[string]any)
		if !ok {
			return 0
		}
		cur = next
	}
	removed := 0
	for _, key := range []string{"maxLength", "maximum", "maxItems"} {
		if _, ok := cur[key]; ok {
			delete(cur, key)
			removed++
		}
	}
	return removed
}

func boundsCluster(name string) *valkeyiov1alpha1.ValkeyCluster {
	return &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1},
	}
}

// emptyImageCluster sends image as an empty string. The typed client's
// omitempty tag would drop Image: "" and the API server would treat the field
// as unset.
func emptyImageCluster(name string) *unstructured.Unstructured {
	raw := fmt.Sprintf(`{"apiVersion":"valkey.io/v1alpha1","kind":"ValkeyCluster","metadata":{"name":%q,"namespace":"default"},"spec":{"shards":1,"image":""}}`, name)
	obj := &unstructured.Unstructured{}
	if err := json.Unmarshal([]byte(raw), &obj.Object); err != nil {
		panic(err)
	}
	return obj
}

func expectInvalidField(err error, field string) {
	GinkgoHelper()
	Expect(err).To(HaveOccurred())
	Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got %v", err)
	Expect(err.Error()).To(ContainSubstring(field))
}

var _ = Describe("OpenAPI bounds", func() {
	ctx := context.Background()

	DescribeTable("rejects a create past the bound",
		func(obj client.Object, field string) {
			expectInvalidField(k8sClient.Create(ctx, obj), field)
		},
		Entry("an image of 1025 characters", func() client.Object {
			cluster := boundsCluster("bounds-image-long")
			cluster.Spec.Image = new(strings.Repeat("a", 1025))
			return cluster
		}(), "spec.image"),
		Entry("an empty image", emptyImageCluster("bounds-image-empty"), "spec.image"),
		Entry("a priorityClassName of 254 characters", func() client.Object {
			cluster := boundsCluster("bounds-priority")
			cluster.Spec.Scheduling = &valkeyiov1alpha1.SchedulingSpec{
				PriorityClassName: new(strings.Repeat("a", 254)),
			}
			return cluster
		}(), "spec.scheduling.priorityClassName"),
		Entry("16385 shards", func() client.Object {
			cluster := boundsCluster("bounds-shards")
			cluster.Spec.Shards = 16385
			return cluster
		}(), "spec.shards"),
	)

	// Kubernetes 1.31 and 1.32 validate .status with OpenAPI and the whole
	// object with CEL, both without ratcheting. The status write below checks
	// that spec maxLength does not run on /status there.
	It("keeps a stored spec.image longer than 1024 characters", func() {
		const name = "stored-long-image"
		cluster := boundsCluster(name)
		cluster.Spec.Image = new(strings.Repeat("a", 1025))
		probe := func() error {
			probeCluster := cluster.DeepCopy()
			probeCluster.Name = name + "-probe"
			return k8sClient.Create(ctx, probeCluster, client.DryRunAll)
		}
		withSchemaBoundsRemoved(ctx, clustersCRD, []schemaBound{{
			path: []string{"properties", "spec", "properties", "image"},
		}}, "spec.image", probe, func() {
			Expect(k8sClient.Create(ctx, cluster.DeepCopy())).To(Succeed())
		})
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cluster) })

		get := func() *valkeyiov1alpha1.ValkeyCluster {
			GinkgoHelper()
			stored := &valkeyiov1alpha1.ValkeyCluster{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: "default"}, stored)).To(Succeed())
			return stored
		}

		By("accepting a status write")
		stored := get()
		stored.Status.State = ptr.To(valkeyiov1alpha1.ClusterStateReady)
		stored.Status.Shards = ptr.To[int32](1)
		Expect(k8sClient.Status().Update(ctx, stored)).To(Succeed())
		Expect(ptr.Deref(get().Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady))

		By("accepting a spec.shards update that leaves spec.image alone")
		stored = get()
		stored.Spec.Shards = 2
		Expect(k8sClient.Update(ctx, stored)).To(Succeed())

		By("rejecting a different image that is still over 1024 characters")
		stored = get()
		stored.Spec.Image = new(strings.Repeat("b", 1025))
		expectInvalidField(k8sClient.Update(ctx, stored), "spec.image")
	})
})
