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
	valkeyiov1beta1 "github.com/valkey-io/valkey-operator/api/v1beta1"
)

func containersCluster(name string, containers []corev1.Container) *valkeyiov1alpha1.ValkeyCluster {
	return &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, Containers: containers},
	}
}

func containersClusterV1Beta1(name string, containers []corev1.Container) *valkeyiov1beta1.ValkeyCluster {
	return &valkeyiov1beta1.ValkeyCluster{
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

	DescribeTable("rejects operator mount paths on server and metrics-exporter",
		func(containerName, mountPath string) {
			containers := []corev1.Container{{
				Name: containerName,
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "init-conf",
					MountPath: mountPath,
				}},
			}}
			wantMsg := fmt.Sprintf("volumeMount path %s is reserved for the operator on container %s", mountPath, containerName)

			err := k8sClient.Create(ctx, containersCluster("containers-mp-a", containers))
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
			Expect(err.Error()).To(ContainSubstring(wantMsg))

			err = k8sClient.Create(ctx, containersClusterV1Beta1("containers-mp-b", containers))
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
			Expect(err.Error()).To(ContainSubstring(wantMsg))

			err = k8sClient.Create(ctx, containersNode("containers-mp-n", containers))
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
			Expect(err.Error()).To(ContainSubstring(fmt.Sprintf("volumeMount path %s is reserved for the operator on server or metrics-exporter", mountPath)))
		},
		Entry("server /data", "server", "/data"),
		Entry("server /data/ trailing slash", "server", "/data/"),
		Entry("server /data/sub", "server", "/data/sub"),
		Entry("server /scripts", "server", "/scripts"),
		Entry("server /scripts/init.sh", "server", "/scripts/init.sh"),
		Entry("server /config", "server", "/config"),
		Entry("server /config/users", "server", "/config/users"),
		Entry("server /config/users/users.acl", "server", "/config/users/users.acl"),
		Entry("server /init", "server", "/init"),
		Entry("server /init/valkey.conf", "server", "/init/valkey.conf"),
		Entry("server /tls", "server", "/tls"),
		Entry("server /tls/ca.crt", "server", "/tls/ca.crt"),
		Entry("server /etc/valkey/system-passwords", "server", "/etc/valkey/system-passwords"),
		Entry("server /etc/valkey/system-passwords/operator", "server", "/etc/valkey/system-passwords/operator"),
		Entry("server root /", "server", "/"),
		Entry("server parent /etc", "server", "/etc"),
		Entry("server parent /etc/", "server", "/etc/"),
		Entry("server parent /etc/valkey", "server", "/etc/valkey"),
		Entry("server parent /etc/valkey/", "server", "/etc/valkey/"),
		Entry("metrics-exporter /data", "metrics-exporter", "/data"),
		Entry("metrics-exporter /etc/valkey", "metrics-exporter", "/etc/valkey"),
		Entry("metrics-exporter /tls", "metrics-exporter", "/tls"),
		Entry("metrics-exporter /tls/ca.crt", "metrics-exporter", "/tls/ca.crt"),
		Entry("metrics-exporter /etc/valkey/system-passwords", "metrics-exporter", "/etc/valkey/system-passwords"),
	)

	DescribeTable("rejects non-clean or relative mount paths on server and metrics-exporter",
		func(containerName, mountPath string) {
			containers := []corev1.Container{{
				Name: containerName,
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "init-conf",
					MountPath: mountPath,
				}},
			}}
			wantMsg := fmt.Sprintf("volumeMount path %s on container %s must be a clean absolute path", mountPath, containerName)

			err := k8sClient.Create(ctx, containersCluster("containers-dirty-a", containers))
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
			Expect(err.Error()).To(ContainSubstring(wantMsg))

			err = k8sClient.Create(ctx, containersNode("containers-dirty-n", containers))
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
			Expect(err.Error()).To(ContainSubstring(fmt.Sprintf("volumeMount path %s on server or metrics-exporter must be a clean absolute path", mountPath)))
		},
		Entry("server double slash //data", "server", "//data"),
		Entry("server inner double slash", "server", "/etc//valkey/system-passwords"),
		Entry("server dot segment /./data", "server", "/./data"),
		Entry("server dotdot traversal /tmp/../data", "server", "/tmp/../data"),
		Entry("server trailing dot /custom/.", "server", "/custom/."),
		Entry("server trailing dotdot /custom/..", "server", "/custom/.."),
		Entry("server relative path", "server", "data"),
		Entry("metrics-exporter dotdot traversal", "metrics-exporter", "/tmp/../tls"),
	)

	It("reports the offending mountPath when an earlier mount is valid", func() {
		reserved := []corev1.Container{{
			Name: "server",
			VolumeMounts: []corev1.VolumeMount{
				{Name: "extra", MountPath: "/custom"},
				{Name: "init-conf", MountPath: "/data/sub"},
			},
		}}
		err := k8sClient.Create(ctx, containersClusterV1Beta1("containers-multi-reserved", reserved))
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
		Expect(err.Error()).To(ContainSubstring("volumeMount path /data/sub is reserved for the operator on container server"))

		dirty := []corev1.Container{{
			Name: "metrics-exporter",
			VolumeMounts: []corev1.VolumeMount{
				{Name: "extra", MountPath: "/custom"},
				{Name: "init-conf", MountPath: "/tmp/../tls"},
			},
		}}
		err = k8sClient.Create(ctx, containersNode("containers-multi-dirty", dirty))
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
		Expect(err.Error()).To(ContainSubstring("volumeMount path /tmp/../tls on server or metrics-exporter must be a clean absolute path"))
	})

	It("accepts non-reserved paths on server and metrics-exporter, and any path on sidecars", func() {
		containers := []corev1.Container{
			{
				Name: "server",
				VolumeMounts: []corev1.VolumeMount{
					{Name: "extra", MountPath: "/data2"},
					{Name: "extra", MountPath: "/config-extra"},
					{Name: "extra", MountPath: "/scripts-custom"},
					{Name: "extra", MountPath: "/init-extra"},
					{Name: "extra", MountPath: "/tls-extra"},
					{Name: "extra", MountPath: "/etc/ssl/certs/custom.crt"},
					{Name: "extra", MountPath: "/etc/valkey/custom.conf"},
					{Name: "extra", MountPath: "/var/log/valkey/.hidden"},
				},
			},
			{
				Name: "metrics-exporter",
				VolumeMounts: []corev1.VolumeMount{
					{Name: "extra", MountPath: "/etc/valkey/system-passwords-extra"},
				},
			},
			{
				Name:  "my-sidecar",
				Image: "busybox:latest",
				VolumeMounts: []corev1.VolumeMount{
					{Name: "data", MountPath: "/data"},
					{Name: "tls", MountPath: "/tls"},
					{Name: "cfg", MountPath: "/config/users"},
					{Name: "pw", MountPath: "/etc/valkey/system-passwords"},
				},
			},
		}
		c := containersClusterV1Beta1("containers-allowed-c", containers)
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		Expect(k8sClient.Delete(ctx, c)).To(Succeed())

		n := containersNode("containers-allowed-n", containers)
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		Expect(k8sClient.Delete(ctx, n)).To(Succeed())
	})

	It("allows sidecars at the mount limit on both the cluster and a newly created node", func() {
		sidecar := corev1.Container{Name: "backup", Image: "busybox:latest"}
		for i := range 128 {
			sidecar.VolumeMounts = append(sidecar.VolumeMounts, corev1.VolumeMount{
				Name: "data", MountPath: fmt.Sprintf("/data/%d", i),
			})
		}
		c := containersCluster("mount-limit-c", []corev1.Container{sidecar})
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, c) })
		n := containersNode("mount-limit-n", c.Spec.Containers)
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, n) })

		sidecar.VolumeMounts = append(sidecar.VolumeMounts, corev1.VolumeMount{Name: "data", MountPath: "/extra"})
		err := k8sClient.Create(ctx, containersNode("over-limit", []corev1.Container{sidecar}))
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
		Expect(err.Error()).To(ContainSubstring("128"))
	})
})
