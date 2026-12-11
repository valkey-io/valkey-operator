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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

var _ = Describe("ValkeyClusterSpec networking.tls CEL validation", func() {
	var ctx context.Context

	BeforeEach(func() { ctx = context.Background() })

	tlsSpec := func(secretName string) *valkeyiov1alpha1.TLSSpec {
		return &valkeyiov1alpha1.TLSSpec{Certificates: valkeyiov1alpha1.TLSCertificates{
			Server: valkeyiov1alpha1.CertificateSource{SecretName: secretName},
		}}
	}
	// create admits a cluster with the given networking and deletes it at the
	// end of the spec.
	create := func(name string, networking *valkeyiov1alpha1.NetworkingSpec) {
		GinkgoHelper()
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, Networking: networking},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cluster) })
	}
	update := func(name string, mutate func(*valkeyiov1alpha1.ValkeyCluster)) error {
		GinkgoHelper()
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, cluster)).To(Succeed())
		mutate(cluster)
		return k8sClient.Update(ctx, cluster)
	}
	expectInvalid := func(err error, message string) {
		GinkgoHelper()
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got %v", err)
		Expect(err.Error()).To(ContainSubstring(message))
	}

	const added = "networking.tls cannot be added after creation"
	const removed = "networking.tls cannot be removed once set"

	It("rejects adding networking.tls to a cluster created without networking", func() {
		create("tls-add-no-networking", nil)
		expectInvalid(update("tls-add-no-networking", func(c *valkeyiov1alpha1.ValkeyCluster) {
			c.Spec.Networking = &valkeyiov1alpha1.NetworkingSpec{TLS: tlsSpec("server-tls")}
		}), added)
	})

	It("rejects adding networking.tls to a cluster with other networking settings", func() {
		create("tls-add-networking", &valkeyiov1alpha1.NetworkingSpec{ClusterDomain: new("cluster.local")})
		expectInvalid(update("tls-add-networking", func(c *valkeyiov1alpha1.ValkeyCluster) {
			c.Spec.Networking.TLS = tlsSpec("server-tls")
		}), added)
	})

	It("rejects removing networking.tls", func() {
		create("tls-remove", &valkeyiov1alpha1.NetworkingSpec{TLS: tlsSpec("server-tls")})
		expectInvalid(update("tls-remove", func(c *valkeyiov1alpha1.ValkeyCluster) {
			c.Spec.Networking.TLS = nil
		}), removed)
	})

	It("rejects removing networking with TLS in it", func() {
		create("tls-remove-networking", &valkeyiov1alpha1.NetworkingSpec{TLS: tlsSpec("server-tls")})
		expectInvalid(update("tls-remove-networking", func(c *valkeyiov1alpha1.ValkeyCluster) {
			c.Spec.Networking = nil
		}), removed)
	})

	It("accepts moving the server certificate to another Secret", func() {
		create("tls-move-secret", &valkeyiov1alpha1.NetworkingSpec{TLS: tlsSpec("server-tls")})
		Expect(update("tls-move-secret", func(c *valkeyiov1alpha1.ValkeyCluster) {
			c.Spec.Networking.TLS.Certificates.Server.SecretName = "server-tls-2"
		})).To(Succeed())
	})

	It("accepts other changes to a cluster without TLS", func() {
		create("tls-none-update", nil)
		Expect(update("tls-none-update", func(c *valkeyiov1alpha1.ValkeyCluster) {
			c.Spec.ReplicasPerShard = ptr.To[int32](1)
			c.Spec.Networking = &valkeyiov1alpha1.NetworkingSpec{ClusterDomain: new("cluster.local")}
		})).To(Succeed())
	})
})
