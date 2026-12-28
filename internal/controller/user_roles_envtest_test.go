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
	"os"
	"path/filepath"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

var _ = Describe("user ClusterRoles in config/rbac", func() {
	DescribeTable("let a bound user read ValkeyNodes but not write them",
		func(role string, clusterVerbs []string) {
			ctx := context.Background()
			raw, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "valkeycluster_"+role+"_role.yaml"))
			Expect(err).NotTo(HaveOccurred())
			obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(raw, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			cr := obj.(*rbacv1.ClusterRole)
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, cr) })

			user := "user-roles-" + role
			binding := &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: user},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: cr.Name},
				Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, binding) })

			allowed := func(g Gomega, verb, resource, subresource string) bool {
				sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
					User: user,
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Namespace: "default", Verb: verb, Group: valkeyiov1alpha1.GroupVersion.Group,
						Resource: resource, Subresource: subresource,
					},
				}}
				g.Expect(k8sClient.Create(ctx, sar)).To(Succeed())
				return sar.Status.Allowed
			}

			Eventually(allowed).WithArguments("get", "valkeyclusters", "").Should(BeTrue(), "get valkeyclusters")
			for _, verb := range []string{"list", "watch", "create", "update", "patch", "delete", "deletecollection"} {
				Expect(allowed(Default, verb, "valkeyclusters", "")).To(Equal(slices.Contains(clusterVerbs, verb)), verb+" valkeyclusters")
			}
			Expect(allowed(Default, "get", "valkeyclusters", "status")).To(BeTrue(), "get valkeyclusters/status")
			for _, verb := range []string{"get", "list", "watch"} {
				Expect(allowed(Default, verb, "valkeynodes", "")).To(BeTrue(), verb+" valkeynodes")
			}
			Expect(allowed(Default, "get", "valkeynodes", "status")).To(BeTrue(), "get valkeynodes/status")
			for _, verb := range []string{"create", "update", "patch", "delete", "deletecollection"} {
				Expect(allowed(Default, verb, "valkeynodes", "")).To(BeFalse(), verb+" valkeynodes")
			}
			for _, resource := range []string{"valkeyclusters", "valkeynodes"} {
				for _, verb := range []string{"update", "patch"} {
					Expect(allowed(Default, verb, resource, "status")).To(BeFalse(), verb+" "+resource+"/status")
				}
			}
		},
		Entry("viewer", "viewer", []string{"get", "list", "watch"}),
		Entry("editor", "editor", []string{"get", "list", "watch", "create", "update", "patch", "delete"}),
		Entry("admin", "admin", []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}),
	)
})
