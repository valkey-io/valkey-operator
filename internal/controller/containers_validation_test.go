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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

	It("rejects invalid init containers on clusters and nodes", func() {
		const image = "busybox:1.37"
		check := func(message string, entries ...corev1.Container) {
			GinkgoHelper()
			sidecar := []corev1.Container{{Name: "logger", Image: image}}
			c := containersCluster("init-bad", sidecar)
			n := containersNode("init-bad", sidecar)
			c.Spec.InitContainers, n.Spec.InitContainers = entries, entries
			err := k8sClient.Create(ctx, c)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "cluster: %v", err)
			Expect(err.Error()).To(ContainSubstring(message))
			err = k8sClient.Create(ctx, n)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "node: %v", err)
			Expect(err.Error()).To(ContainSubstring(message))
		}
		for _, name := range []string{"server", "metrics-exporter"} {
			check("reserved container names", corev1.Container{Name: name, Image: image})
		}
		check("must not match regular container names", corev1.Container{Name: "logger", Image: image})
		check("command and args are managed", corev1.Container{Name: "server-init", Command: []string{"true"}})
		check("command and args are managed", corev1.Container{Name: "server-init", Args: []string{"other.sh"}})
		check("must omit restartPolicy", corev1.Container{Name: "setup", Image: image, RestartPolicy: new(corev1.ContainerRestartPolicyAlways)})
		check("must specify an image", corev1.Container{Name: "setup"})
		for _, name := range []string{"", "Prep", "with_space", "-start", "end-", strings.Repeat("a", 64)} {
			check("must be DNS labels", corev1.Container{Name: name, Image: image})
		}
		check("must omit restartPolicyRules", corev1.Container{Name: "setup", Image: image, RestartPolicyRules: []corev1.ContainerRestartRule{{Action: corev1.ContainerRestartRuleActionRestart}}})
		for _, entry := range []corev1.Container{
			{Name: "setup", Image: image, LivenessProbe: &corev1.Probe{}},
			{Name: "setup", Image: image, ReadinessProbe: &corev1.Probe{}},
			{Name: "setup", Image: image, StartupProbe: &corev1.Probe{}},
			{Name: "setup", Image: image, Lifecycle: &corev1.Lifecycle{}},
			{Name: "server-init", Lifecycle: &corev1.Lifecycle{}},
		} {
			check("must omit probes and lifecycle hooks", entry)
		}
		tooMany := make([]corev1.Container, 11)
		for i := range tooMany {
			tooMany[i] = corev1.Container{Name: fmt.Sprintf("step-%d", i), Image: image}
		}
		check("must have at most 10 items", tooMany...)
	})

	It("rounds init resources like the workload API without modifying the node", func() {
		n := containersNode("init-precision", nil)
		for _, name := range []string{"server-init", "prepare"} {
			n.Spec.InitContainers = append(n.Spec.InitContainers, corev1.Container{Name: name, Image: "busybox:1.37", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0.1m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1.1m")},
			}})
		}
		original := n.DeepCopy()
		dep, err := buildValkeyNodeDeployment(n)
		Expect(err).NotTo(HaveOccurred())
		expected := dep.Spec.Template.DeepCopy()
		for i := range dep.Spec.Template.Spec.InitContainers {
			dep.Spec.Template.Spec.InitContainers[i].Resources = *n.Spec.InitContainers[i].Resources.DeepCopy()
		}
		Expect(k8sClient.Create(ctx, dep, client.DryRunAll)).To(Succeed())
		Expect(podTemplateWouldRoll(dep.Spec.Template, *expected)).To(BeFalse())
		Expect(n.Spec.InitContainers).To(Equal(original.Spec.InitContainers))
	})

	It("rejects duplicate names on both the cluster map and the atomic node list", func() {
		setup := corev1.Container{Name: "setup", Image: "busybox:1.37"}
		c := containersCluster("init-dup", nil)
		n := containersNode("init-dup", nil)
		c.Spec.InitContainers = []corev1.Container{setup, setup}
		n.Spec.InitContainers = c.Spec.InitContainers
		Expect(k8sClient.Create(ctx, c)).To(MatchError(ContainSubstring("Duplicate value")))
		Expect(k8sClient.Create(ctx, n)).To(MatchError(ContainSubstring("initContainers must have unique names")))
	})
})
