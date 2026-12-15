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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// Run with -race, this checks the bring-up paths of both controllers with more
// than one worker, their reconcilers sharing one manager as in production.
// envtest has no pods, so no pass dials Valkey: the client pool and the TLS
// config cache are not exercised here.
var _ = Describe("Concurrent reconcile workers", Label("concurrency"), func() {
	const (
		namespace = "concurrent-workers"
		workers   = 4
		clusters  = 3
	)

	It("brings up several clusters with four workers per controller", func() {
		ctx := context.Background()
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		}))).To(Succeed())

		gv := valkeyiov1alpha1.GroupVersion
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:  k8sClient.Scheme(),
			Metrics: metricsserver.Options{BindAddress: "0"},
			Cache:   cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}},
			Controller: config.Controller{
				GroupKindConcurrency: map[string]int{
					gv.WithKind("ValkeyCluster").GroupKind().String(): workers,
					gv.WithKind("ValkeyNode").GroupKind().String():    workers,
				},
				// The RolePoller wiring spec registers a valkeynode controller too.
				SkipNameValidation: new(true),
			},
		})
		Expect(err).NotTo(HaveOccurred())

		clients := testValkeyClients(mgr.GetClient())
		// A zero FakeRecorder drops events, so a long run never blocks on a full channel.
		Expect((&ValkeyClusterReconciler{
			Client:        mgr.GetClient(),
			Scheme:        mgr.GetScheme(),
			Recorder:      &events.FakeRecorder{},
			ValkeyClients: clients,
			// envtest has no Valkey to dial.
			clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
				return &valkey.ClusterState{}
			},
		}).SetupWithManager(mgr)).To(Succeed())
		Expect((&ValkeyNodeReconciler{
			Client:        mgr.GetClient(),
			Scheme:        mgr.GetScheme(),
			Recorder:      &events.FakeRecorder{},
			ValkeyClients: clients,
		}).SetupWithManager(mgr)).To(Succeed())

		mgrCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()
		DeferCleanup(func() {
			stop()
			<-done
			nodes := &valkeyiov1alpha1.ValkeyNodeList{}
			Expect(k8sClient.List(ctx, nodes, client.InNamespace(namespace))).To(Succeed())
			for i := range nodes.Items {
				_ = k8sClient.Delete(ctx, &nodes.Items[i])
			}
			for i := range clusters {
				_ = k8sClient.Delete(ctx, &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{
					Name: fmt.Sprintf("workers-%d", i), Namespace: namespace,
				}})
			}
		})

		for i := range clusters {
			Expect(k8sClient.Create(ctx, &valkeyiov1alpha1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("workers-%d", i), Namespace: namespace},
				Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(1))},
			})).To(Succeed())
		}

		By("waiting for every cluster's six nodes, each with its StatefulSet")
		Eventually(func(g Gomega) {
			nodes := &valkeyiov1alpha1.ValkeyNodeList{}
			g.Expect(k8sClient.List(ctx, nodes, client.InNamespace(namespace))).To(Succeed())
			g.Expect(nodes.Items).To(HaveLen(clusters * 6))
			for i := range nodes.Items {
				sts := &appsv1.StatefulSet{}
				key := types.NamespacedName{Name: valkeyNodeResourceName(&nodes.Items[i]), Namespace: namespace}
				g.Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
			}
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed())
		Expect(maxConcurrentReconciles("valkeycluster")).To(BeEquivalentTo(workers))
		Expect(maxConcurrentReconciles("valkeynode")).To(BeEquivalentTo(workers))
	})
})

// maxConcurrentReconciles reads controller-runtime's worker-count gauge for
// the named controller.
func maxConcurrentReconciles(controller string) float64 {
	GinkgoHelper()
	families, err := crmetrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, family := range families {
		if family.GetName() != "controller_runtime_max_concurrent_reconciles" {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, label := range m.GetLabel() {
				if label.GetName() == "controller" && label.GetValue() == controller {
					return m.GetGauge().GetValue()
				}
			}
		}
	}
	Fail("no controller_runtime_max_concurrent_reconciles for " + controller)
	return 0
}
