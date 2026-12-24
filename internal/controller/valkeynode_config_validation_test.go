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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// configNode builds a minimal admissible ValkeyNode carrying the given spec.config.
func configNode(name string, mode valkeyiov1alpha1.ClusterMode, config map[string]string) *valkeyiov1alpha1.ValkeyNode {
	return &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: valkeyiov1alpha1.ValkeyNodeSpec{
			SharedConfigMapName: testSharedConfigMapName,
			ConfigRevision:      testConfigRevision,
			ClusterMode:         mode,
			Config:              config,
		},
	}
}

var _ = Describe("ValkeyNode spec.config validation", func() {
	ctx := context.Background()

	// expectRejected creates the node and expects the API server to refuse it with the message.
	// A node that gets in is deleted, so one failure does not fail the specs that reuse its name.
	expectRejected := func(node *valkeyiov1alpha1.ValkeyNode, message string) {
		GinkgoHelper()
		err := k8sClient.Create(ctx, node)
		if err == nil {
			_ = k8sClient.Delete(ctx, node)
		}
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(message))
	}
	expectAdmitted := func(node *valkeyiov1alpha1.ValkeyNode) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		Expect(k8sClient.Delete(ctx, node)).To(Succeed())
	}

	Context("with clusterMode Disabled", func() {
		const disabled = valkeyiov1alpha1.ClusterModeDisabled

		It("admits tunables the operator does not own", func() {
			expectAdmitted(configNode("node-cfg-tunables", disabled, map[string]string{
				"maxmemory":      "50mb",
				"appendonly":     "yes",
				"search.timeout": "500",
			}))
		})

		It("admits an absent config", func() {
			expectAdmitted(configNode("node-cfg-absent", disabled, nil))
		})

		// The base config of a Disabled node used to leave cluster-enabled out, so this value reached the server.
		It("rejects cluster-enabled and points to the reserved key list", func() {
			node := configNode("node-cfg-mode", disabled, map[string]string{"cluster-enabled": "yes"})
			expectRejected(node, reservedKeyMessage)
			expectRejected(node, "docs/valkeycluster.md")
		})

		// Every reserved key is covered, so the node's CEL list cannot fall behind ReservedConfigKeys unnoticed.
		for i, key := range valkeyiov1alpha1.ReservedConfigKeys {
			reserved := key
			name := fmt.Sprintf("node-cfg-reserved-%d", i)

			It(fmt.Sprintf("rejects the operator-owned key %s", reserved), func() {
				expectRejected(configNode(name, disabled, map[string]string{reserved: "somevalue"}), reservedKeyMessage)
			})
		}

		DescribeTable("rejects operator-owned keys regardless of case",
			func(key string) {
				expectRejected(configNode("node-cfg-case", disabled, map[string]string{key: "yes"}), reservedKeyMessage)
			},
			Entry("mixed case", "Cluster-Enabled"),
			Entry("upper case", "PROTECTED-MODE"),
		)

		// Valkey trims and unquotes each config line, so these keys would reach it as an operator-owned key.
		DescribeTable("rejects keys Valkey would trim or unquote",
			func(key string) {
				expectRejected(configNode("node-cfg-format", disabled, map[string]string{key: "yes"}), keyFormatMessage)
			},
			Entry("double quoted", `"cluster-enabled"`),
			Entry("single quoted", `'cluster-enabled'`),
			Entry("leading space", " cluster-enabled"),
			Entry("trailing space", "cluster-enabled "),
		)

		It("rejects a reserved key added by update", func() {
			node := configNode("node-cfg-update", disabled, map[string]string{"appendonly": "yes"})
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, node)).To(Succeed())
			})

			node.Spec.Config["cluster-enabled"] = "yes"
			err := k8sClient.Update(ctx, node)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(reservedKeyMessage))
		})

		// The stored node has no config to compare with, so the unchanged-value exemption must not apply.
		It("rejects a reserved key in a config added by update", func() {
			node := configNode("node-cfg-add", disabled, nil)
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, node)).To(Succeed())
			})

			node.Spec.Config = map[string]string{"cluster-enabled": "yes"}
			err := k8sClient.Update(ctx, node)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(reservedKeyMessage))
		})
	})

	// The ValkeyCluster controller copies spec.config to each node it creates.
	// A ValkeyCluster stored before its own rules existed can still hold these keys, and its new nodes have to be admitted.
	Context("with clusterMode Enabled or unset", func() {
		DescribeTable("admits what a stored ValkeyCluster can still hold",
			func(mode valkeyiov1alpha1.ClusterMode, key string) {
				expectAdmitted(configNode("node-cfg-enabled", mode, map[string]string{key: "somevalue", "maxmemory": "50mb"}))
			},
			Entry("an operator-owned key", valkeyiov1alpha1.ClusterModeEnabled, "dir"),
			Entry("an operator-owned key with the mode unset", valkeyiov1alpha1.ClusterMode(""), "port"),
			Entry("cluster-enabled, which the base config overrides", valkeyiov1alpha1.ClusterModeEnabled, "cluster-enabled"),
			Entry("a quoted key", valkeyiov1alpha1.ClusterModeEnabled, `"port"`),
		)

		It("still rejects a key that is not lowercase", func() {
			expectRejected(configNode("node-cfg-enabled-upper", valkeyiov1alpha1.ClusterModeEnabled, map[string]string{"MAXMEMORY": "40mb"}),
				"spec.config keys must be lowercase")
		})
	})
})
