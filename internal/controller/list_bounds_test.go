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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

func repeatStrings(n int, value string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = value
	}
	return out
}

// distinctStrings returns n distinct values, so a list-type=set field is
// rejected for its bound rather than for a repeat.
func distinctStrings(n int, prefix string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%d", prefix, i)
	}
	return out
}

func boundedUser(name string) valkeyiov1alpha1.ACLUserSpec {
	return valkeyiov1alpha1.ACLUserSpec{
		Name: name,
		Password: &valkeyiov1alpha1.ACLUserPassword{
			Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: new("pw")},
		},
	}
}

func manyUsers(n int) []valkeyiov1alpha1.ACLUserSpec {
	users := make([]valkeyiov1alpha1.ACLUserSpec, n)
	for i := range users {
		users[i] = boundedUser(fmt.Sprintf("u%d", i))
	}
	return users
}

func tolerations(n int, prefix string) []corev1.Toleration {
	out := make([]corev1.Toleration, n)
	for i := range out {
		out[i] = corev1.Toleration{Key: fmt.Sprintf("%s%d", prefix, i)}
	}
	return out
}

var _ = Describe("OpenAPI list bounds", func() {
	ctx := context.Background()

	DescribeTable("rejects a create one past the bound",
		func(obj client.Object, field string) {
			expectInvalidField(k8sClient.Create(ctx, obj), field)
		},
		Entry("17 imagePullSecrets", func() client.Object {
			cluster := boundsCluster("bounds-pull-secrets")
			secrets := make([]corev1.LocalObjectReference, 17)
			for i := range secrets {
				secrets[i].Name = fmt.Sprintf("s%d", i)
			}
			cluster.Spec.ImagePullSecrets = secrets
			return cluster
		}(), "spec.imagePullSecrets"),
		Entry("11 containers", func() client.Object {
			cluster := boundsCluster("bounds-containers")
			containers := make([]corev1.Container, 11)
			for i := range containers {
				containers[i].Name = fmt.Sprintf("c%d", i)
			}
			cluster.Spec.Containers = containers
			return cluster
		}(), "spec.containers"),
		Entry("101 tolerations", func() client.Object {
			cluster := boundsCluster("bounds-tolerations")
			cluster.Spec.Scheduling = &valkeyiov1alpha1.SchedulingSpec{Tolerations: tolerations(101, "k")}
			return cluster
		}(), "spec.scheduling.tolerations"),
		Entry("17 topologySpreadConstraints", func() client.Object {
			cluster := boundsCluster("bounds-spread")
			constraints := make([]corev1.TopologySpreadConstraint, 17)
			for i := range constraints {
				constraints[i] = corev1.TopologySpreadConstraint{
					MaxSkew:           1,
					TopologyKey:       fmt.Sprintf("example.com/k%d", i),
					WhenUnsatisfiable: corev1.DoNotSchedule,
				}
			}
			cluster.Spec.Scheduling = &valkeyiov1alpha1.SchedulingSpec{TopologySpreadConstraints: constraints}
			return cluster
		}(), "spec.scheduling.topologySpreadConstraints"),
		Entry("65 exporter args", func() client.Object {
			cluster := boundsCluster("bounds-args-count")
			cluster.Spec.Exporter = &valkeyiov1alpha1.ExporterSpec{Args: repeatStrings(65, "a")}
			return cluster
		}(), "spec.exporter.args"),
		Entry("an exporter arg of 4097 characters", func() client.Object {
			cluster := boundsCluster("bounds-args-length")
			cluster.Spec.Exporter = &valkeyiov1alpha1.ExporterSpec{Args: []string{strings.Repeat("a", 4097)}}
			return cluster
		}(), "spec.exporter.args"),
		Entry("257 acl users", func() client.Object {
			cluster := boundsCluster("bounds-acl-users")
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: manyUsers(257)}
			return cluster
		}(), "spec.acl.users"),
		Entry("permissions of 8193 characters", func() client.Object {
			cluster := boundsCluster("bounds-permissions")
			user := boundedUser("alice")
			user.RawAcl = new(strings.Repeat("a", 8193))
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].permissions"),
		Entry("9 password secret keys", func() client.Object {
			cluster := boundsCluster("bounds-secret-keys")
			user := boundedUser("alice")
			user.Password.Secret.Keys = distinctStrings(9, "k")
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].password.secret.keys"),
		Entry("a password secret key of 254 characters", func() client.Object {
			cluster := boundsCluster("bounds-secret-key-length")
			user := boundedUser("alice")
			user.Password.Secret.Keys = []string{strings.Repeat("a", 254)}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].password.secret.keys"),
		Entry("1025 commands.allow entries", func() client.Object {
			cluster := boundsCluster("bounds-allow-count")
			user := boundedUser("alice")
			user.Commands = &valkeyiov1alpha1.CommandsAclSpec{Allow: distinctStrings(1025, "c")}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].commands.allow"),
		Entry("a commands.allow entry of 257 characters", func() client.Object {
			cluster := boundsCluster("bounds-allow-length")
			user := boundedUser("alice")
			user.Commands = &valkeyiov1alpha1.CommandsAclSpec{Allow: []string{strings.Repeat("a", 257)}}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].commands.allow"),
		Entry("1025 commands.deny entries", func() client.Object {
			cluster := boundsCluster("bounds-deny-count")
			user := boundedUser("alice")
			user.Commands = &valkeyiov1alpha1.CommandsAclSpec{Deny: distinctStrings(1025, "c")}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].commands.deny"),
		Entry("a commands.deny entry of 257 characters", func() client.Object {
			cluster := boundsCluster("bounds-deny-length")
			user := boundedUser("alice")
			user.Commands = &valkeyiov1alpha1.CommandsAclSpec{Deny: []string{strings.Repeat("a", 257)}}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].commands.deny"),
		Entry("129 keys.readWrite entries", func() client.Object {
			cluster := boundsCluster("bounds-rw-count")
			user := boundedUser("alice")
			user.Keys = &valkeyiov1alpha1.KeysAclSpec{ReadWrite: distinctStrings(129, "a")}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].keys.readWrite"),
		Entry("a keys.readWrite entry of 1025 characters", func() client.Object {
			cluster := boundsCluster("bounds-rw-length")
			user := boundedUser("alice")
			user.Keys = &valkeyiov1alpha1.KeysAclSpec{ReadWrite: []string{strings.Repeat("a", 1025)}}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].keys.readWrite"),
		Entry("129 keys.readOnly entries", func() client.Object {
			cluster := boundsCluster("bounds-ro-count")
			user := boundedUser("alice")
			user.Keys = &valkeyiov1alpha1.KeysAclSpec{ReadOnly: distinctStrings(129, "a")}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].keys.readOnly"),
		Entry("a keys.readOnly entry of 1025 characters", func() client.Object {
			cluster := boundsCluster("bounds-ro-length")
			user := boundedUser("alice")
			user.Keys = &valkeyiov1alpha1.KeysAclSpec{ReadOnly: []string{strings.Repeat("a", 1025)}}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].keys.readOnly"),
		Entry("129 keys.writeOnly entries", func() client.Object {
			cluster := boundsCluster("bounds-wo-count")
			user := boundedUser("alice")
			user.Keys = &valkeyiov1alpha1.KeysAclSpec{WriteOnly: distinctStrings(129, "a")}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].keys.writeOnly"),
		Entry("a keys.writeOnly entry of 1025 characters", func() client.Object {
			cluster := boundsCluster("bounds-wo-length")
			user := boundedUser("alice")
			user.Keys = &valkeyiov1alpha1.KeysAclSpec{WriteOnly: []string{strings.Repeat("a", 1025)}}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].keys.writeOnly"),
		Entry("129 channels.patterns entries", func() client.Object {
			cluster := boundsCluster("bounds-chan-count")
			user := boundedUser("alice")
			user.Channels = &valkeyiov1alpha1.ChannelsAclSpec{Patterns: distinctStrings(129, "a")}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].channels.patterns"),
		Entry("a channels.patterns entry of 1025 characters", func() client.Object {
			cluster := boundsCluster("bounds-chan-length")
			user := boundedUser("alice")
			user.Channels = &valkeyiov1alpha1.ChannelsAclSpec{Patterns: []string{strings.Repeat("a", 1025)}}
			cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{user}}
			return cluster
		}(), "spec.acl.users[0].channels.patterns"),
	)

	It("keeps a stored scheduling.tolerations list longer than 100", func() {
		const name = "stored-tolerations"
		cluster := boundsCluster(name)
		cluster.Spec.Scheduling = &valkeyiov1alpha1.SchedulingSpec{Tolerations: tolerations(101, "k")}
		probe := func() error {
			probeCluster := cluster.DeepCopy()
			probeCluster.Name = name + "-probe"
			return k8sClient.Create(ctx, probeCluster, client.DryRunAll)
		}
		withSchemaBoundsRemoved(ctx, clustersCRD, []schemaBound{{
			path: []string{"properties", "spec", "properties", "scheduling", "properties", "tolerations"},
		}}, "spec.scheduling.tolerations", probe, func() {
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
		stored.Status.State = new(valkeyiov1alpha1.ClusterStateReady)
		stored.Status.Shards = new(int32(1))
		Expect(k8sClient.Status().Update(ctx, stored)).To(Succeed())

		By("accepting a spec.shards update that leaves scheduling.tolerations alone")
		stored = get()
		stored.Spec.Shards = 2
		Expect(k8sClient.Update(ctx, stored)).To(Succeed())

		By("rejecting another tolerations list that is still over 100")
		stored = get()
		stored.Spec.Scheduling.Tolerations = tolerations(101, "n")
		expectInvalidField(k8sClient.Update(ctx, stored), "spec.scheduling.tolerations")
	})

	It("rejects the ValkeyNode create for shard 0 node 0 when exporter.args is over 64", func() {
		const name = "stored-exporter-args"
		cluster := boundsCluster(name)
		cluster.Spec.Exporter = &valkeyiov1alpha1.ExporterSpec{Args: repeatStrings(65, "a")}
		probe := func() error {
			probeCluster := cluster.DeepCopy()
			probeCluster.Name = name + "-probe"
			return k8sClient.Create(ctx, probeCluster, client.DryRunAll)
		}
		withSchemaBoundsRemoved(ctx, clustersCRD, []schemaBound{{
			path: []string{"properties", "spec", "properties", "exporter", "properties", "args"},
		}}, "spec.exporter.args", probe, func() {
			Expect(k8sClient.Create(ctx, cluster.DeepCopy())).To(Succeed())
		})
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cluster) })

		stored := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: "default"}, stored)).To(Succeed())
		node := buildClusterValkeyNode(stored, 0, 0)
		// The parent sets ConfigRevision before create. An empty one fails the
		// required check, so the rejection under test is the copied exporter.args.
		node.Spec.ConfigRevision = testConfigRevision
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
		expectInvalidField(k8sClient.Create(ctx, node), "spec.exporter.args")
	})
})
