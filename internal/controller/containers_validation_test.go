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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

func containersCluster(name string, containers []corev1.Container) *valkeyiov1alpha1.ValkeyCluster {
	return &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, Containers: containers},
	}
}

func containersNode(name string, containers []corev1.Container) *valkeyiov1alpha1.ValkeyNode {
	return &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       valkeyiov1alpha1.ValkeyNodeSpec{SharedConfigMapName: testSharedConfigMapName, ConfigRevision: testConfigRevision, Containers: containers},
	}
}

var _ = Describe("containers CEL validation", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("accepts a server patch and a sidecar on a ValkeyCluster and a ValkeyNode", func() {
		containers := []corev1.Container{
			{Name: "server"},
			{Name: "my-sidecar", Image: "busybox:latest"},
		}
		c := containersCluster("containers-ok-c", containers)
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		Expect(k8sClient.Delete(ctx, c)).To(Succeed())
		n := containersNode("containers-ok-n", containers)
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		Expect(k8sClient.Delete(ctx, n)).To(Succeed())
	})

	It("rejects two ValkeyCluster containers with the same name", func() {
		containers := []corev1.Container{
			{Name: "my-sidecar", Image: "busybox:latest"},
			{Name: "my-sidecar", Image: "busybox:latest"},
		}
		err := k8sClient.Create(ctx, containersCluster("containers-dup-c", containers))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("Duplicate value"))
	})

	It("rejects a container named server-init on a ValkeyCluster and a ValkeyNode", func() {
		containers := []corev1.Container{{Name: "server-init", Image: "busybox:latest"}}
		err := k8sClient.Create(ctx, containersCluster("containers-bad-c", containers))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("container name 'server-init' is reserved"))
		err = k8sClient.Create(ctx, containersNode("containers-bad-n", containers))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("container name 'server-init' is reserved"))
	})
})

var _ = Describe("initContainers admission", func() {
	It("accepts a server-init patch and a startup step", func() {
		c := containersCluster("init-valid", nil)
		c.Spec.InitContainers = []corev1.Container{{Name: "server-init", SecurityContext: &corev1.SecurityContext{ReadOnlyRootFilesystem: new(true)}}, {Name: "setup", Image: "busybox:1.37"}}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, c)).To(Succeed()) })
		n := containersNode("init-valid", nil)
		n.Spec.InitContainers = c.Spec.InitContainers
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, n)).To(Succeed()) })
	})
	It("rejects conflicts, reserved fields and oversized lists on clusters and nodes", func() {
		tooMany := make([]corev1.Container, 11)
		for i := range tooMany {
			tooMany[i].Name = fmt.Sprintf("step-%d", i)
		}
		for _, entries := range [][]corev1.Container{
			{{Name: "server"}}, {{Name: "metrics-exporter"}}, {{Name: "logger"}},
			{{Name: "setup"}, {Name: "setup"}},
			{{Name: "server-init", Command: []string{"true"}}},
			{{Name: "server-init", Args: []string{"other.sh"}}},
			{{Name: "setup", RestartPolicy: new(corev1.ContainerRestartPolicyAlways)}}, tooMany,
		} {
			sidecar := []corev1.Container{{Name: "logger", Image: "busybox:1.37"}}
			c := containersCluster("init-bad", sidecar)
			n := containersNode("init-bad", sidecar)
			c.Spec.InitContainers, n.Spec.InitContainers = entries, entries
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, c))).To(BeTrue(), "cluster: %v", entries)
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, n))).To(BeTrue(), "node: %v", entries)
		}
	})
})
