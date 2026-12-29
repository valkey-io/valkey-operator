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
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

func expectDuplicateValue(err error, field string) {
	GinkgoHelper()
	expectInvalidField(err, field+"[1]")
	Expect(err.Error()).To(ContainSubstring("Duplicate value"))
}

func rackSpread(action corev1.UnsatisfiableConstraintAction) corev1.TopologySpreadConstraint {
	return corev1.TopologySpreadConstraint{
		MaxSkew:           1,
		TopologyKey:       "example.com/rack",
		WhenUnsatisfiable: action,
	}
}

func aclUserCluster(name string, mutate func(*valkeyiov1alpha1.ACLUserSpec)) *valkeyiov1alpha1.ValkeyCluster {
	cluster := boundsCluster(name)
	user := boundedUser("alice")
	mutate(&user)
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
	return cluster
}

var _ = Describe("List types", func() {
	ctx := context.Background()

	DescribeTable("rejects a repeated entry",
		func(obj client.Object, field string) {
			expectDuplicateValue(k8sClient.Create(ctx, obj, client.DryRunAll), field)
		},
		Entry("imagePullSecrets with the same name", func() client.Object {
			cluster := boundsCluster("dup-pull-secrets")
			cluster.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "regcred"}, {Name: "regcred"}}
			return cluster
		}(), "spec.imagePullSecrets"),
		Entry("topologySpreadConstraints with the same topologyKey and whenUnsatisfiable", func() client.Object {
			cluster := boundsCluster("dup-spread")
			cluster.Spec.Scheduling = &valkeyiov1alpha1.SchedulingSpec{
				TopologySpreadConstraints: []corev1.TopologySpreadConstraint{
					rackSpread(corev1.DoNotSchedule),
					rackSpread(corev1.DoNotSchedule),
				},
			}
			return cluster
		}(), "spec.scheduling.topologySpreadConstraints"),
		Entry("password.secret.keys", aclUserCluster("dup-secret-keys", func(u *valkeyiov1alpha1.ACLUserSpec) {
			u.Password.Secret.Keys = []string{"k", "k"}
		}), "spec.acl.users[0].password.secret.keys"),
		Entry("commands.allow", aclUserCluster("dup-allow", func(u *valkeyiov1alpha1.ACLUserSpec) {
			u.Commands = &valkeyiov1alpha1.CommandsAclSpec{Allow: []string{"get", "get"}}
		}), "spec.acl.users[0].commands.allow"),
		Entry("commands.deny", aclUserCluster("dup-deny", func(u *valkeyiov1alpha1.ACLUserSpec) {
			u.Commands = &valkeyiov1alpha1.CommandsAclSpec{Deny: []string{"@admin", "@admin"}}
		}), "spec.acl.users[0].commands.deny"),
		Entry("keys.readWrite", aclUserCluster("dup-rw", func(u *valkeyiov1alpha1.ACLUserSpec) {
			u.Keys = &valkeyiov1alpha1.KeysAclSpec{ReadWrite: []string{"app:*", "app:*"}}
		}), "spec.acl.users[0].keys.readWrite"),
		Entry("keys.readOnly", aclUserCluster("dup-ro", func(u *valkeyiov1alpha1.ACLUserSpec) {
			u.Keys = &valkeyiov1alpha1.KeysAclSpec{ReadOnly: []string{"app:*", "app:*"}}
		}), "spec.acl.users[0].keys.readOnly"),
		Entry("keys.writeOnly", aclUserCluster("dup-wo", func(u *valkeyiov1alpha1.ACLUserSpec) {
			u.Keys = &valkeyiov1alpha1.KeysAclSpec{WriteOnly: []string{"app:*", "app:*"}}
		}), "spec.acl.users[0].keys.writeOnly"),
		Entry("channels.patterns", aclUserCluster("dup-chan", func(u *valkeyiov1alpha1.ACLUserSpec) {
			u.Channels = &valkeyiov1alpha1.ChannelsAclSpec{Patterns: []string{"news.*", "news.*"}}
		}), "spec.acl.users[0].channels.patterns"),
	)

	It("accepts topologySpreadConstraints that share a topologyKey with different whenUnsatisfiable", func() {
		cluster := boundsCluster("spread-same-key")
		cluster.Spec.Scheduling = &valkeyiov1alpha1.SchedulingSpec{
			TopologySpreadConstraints: []corev1.TopologySpreadConstraint{
				rackSpread(corev1.DoNotSchedule),
				rackSpread(corev1.ScheduleAnyway),
			},
		}
		Expect(k8sClient.Create(ctx, cluster, client.DryRunAll)).To(Succeed())
	})
})
