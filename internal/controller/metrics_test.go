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
	"maps"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// conditionSeries returns the cluster's valkey_operator_cluster_condition
// series keyed "type/status". Reading through a registry, rather than
// WithLabelValues, does not create the series it looks for.
func conditionSeries(t *testing.T, name string) map[string]float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(clusterCondition)
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	got := map[string]float64{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels[labelValkeyCluster] != name {
				continue
			}
			got[labels[labelConditionType]+"/"+labels["status"]] = m.GetGauge().GetValue()
		}
	}
	return got
}

func expectConditionSeries(t *testing.T, name string, want map[string]float64) {
	t.Helper()
	if got := conditionSeries(t, name); !maps.Equal(got, want) {
		t.Errorf("condition series = %v, want %v", got, want)
	}
}

func TestUpdateClusterMetrics_ClusterCondition(t *testing.T) {
	const name, ns = "metrics-cond-test", "default"
	const condType = valkeyiov1alpha1.ConditionSchedulingSatisfied
	initClusterMetrics(name, ns)
	defer deleteClusterMetrics(name, ns)

	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Name = name
	cluster.Namespace = ns

	updateClusterMetrics(cluster)
	expectConditionSeries(t, name, map[string]float64{})

	setCondition(cluster, condType, valkeyiov1alpha1.ReasonNoUnschedulablePods, "ok", metav1.ConditionTrue)
	updateClusterMetrics(cluster)
	expectConditionSeries(t, name, map[string]float64{
		condType + "/true": 1, condType + "/false": 0, condType + "/unknown": 0,
	})

	setCondition(cluster, condType, valkeyiov1alpha1.ReasonPodsPendingScheduling, "pending", metav1.ConditionFalse)
	updateClusterMetrics(cluster)
	expectConditionSeries(t, name, map[string]float64{
		condType + "/true": 0, condType + "/false": 1, condType + "/unknown": 0,
	})

	setCondition(cluster, condType, valkeyiov1alpha1.ReasonPodsPendingScheduling, "unknown", metav1.ConditionUnknown)
	updateClusterMetrics(cluster)
	expectConditionSeries(t, name, map[string]float64{
		condType + "/true": 0, condType + "/false": 0, condType + "/unknown": 1,
	})
}

func TestUpdateClusterMetrics_RemovedConditionDropsSeries(t *testing.T) {
	const name, ns = "metrics-cond-removed-test", "default"
	const paused = valkeyiov1alpha1.ConditionReconciliationPaused
	const satisfied = valkeyiov1alpha1.ConditionSchedulingSatisfied
	initClusterMetrics(name, ns)
	defer deleteClusterMetrics(name, ns)

	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Name = name
	cluster.Namespace = ns
	setCondition(cluster, paused, "Paused", "paused", metav1.ConditionTrue)
	setCondition(cluster, satisfied, valkeyiov1alpha1.ReasonNoUnschedulablePods, "ok", metav1.ConditionTrue)
	updateClusterMetrics(cluster)

	meta.RemoveStatusCondition(&cluster.Status.Conditions, paused)
	updateClusterMetrics(cluster)
	expectConditionSeries(t, name, map[string]float64{
		satisfied + "/true": 1, satisfied + "/false": 0, satisfied + "/unknown": 0,
	})
}

func TestDeleteClusterMetrics_DropsConditionSeries(t *testing.T) {
	const name, ns = "metrics-cond-delete-test", "default"
	initClusterMetrics(name, ns)

	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Name = name
	cluster.Namespace = ns
	setCondition(cluster, valkeyiov1alpha1.ConditionSchedulingSatisfied, valkeyiov1alpha1.ReasonNoUnschedulablePods, "ok", metav1.ConditionTrue)
	updateClusterMetrics(cluster)

	deleteClusterMetrics(name, ns)
	expectConditionSeries(t, name, map[string]float64{})
}
