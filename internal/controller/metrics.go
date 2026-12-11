/*
Copyright 2025 Valkey Contributors.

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
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

const (
	labelValkeyCluster   = "valkey_cluster"
	labelTargetNamespace = "target_namespace"
	labelConditionType   = "type"
)

var factory = promauto.With(metrics.Registry)

var (
	clusterStateInfo = factory.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "valkey_operator_cluster_state_info",
			Help: "Information about a ValkeyCluster. Value is 1 for the current state, 0 for all others.",
		},
		[]string{labelValkeyCluster, labelTargetNamespace, "state"},
	)

	clusterShards = factory.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "valkey_operator_cluster_shards",
			Help: "Total number of shards in a ValkeyCluster.",
		},
		[]string{labelValkeyCluster, labelTargetNamespace},
	)

	clusterShardsReady = factory.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "valkey_operator_cluster_shards_ready",
			Help: "Number of ready shards in a ValkeyCluster.",
		},
		[]string{labelValkeyCluster, labelTargetNamespace},
	)

	failoversTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "valkey_operator_failovers_total",
			Help: "Total number of failover events.",
		},
		[]string{labelValkeyCluster, labelTargetNamespace, "type"},
	)

	slotMigrationBatchesTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "valkey_operator_slot_migration_batches_total",
			Help: "Total number of slot migration batches started, counted when the source node accepts CLUSTER MIGRATESLOTS.",
		},
		[]string{labelValkeyCluster, labelTargetNamespace},
	)

	roleTriggersTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "valkey_operator_role_triggers_total",
			Help: "Total number of role-change reconcile triggers raised by the role poller.",
		},
		[]string{labelValkeyCluster, labelTargetNamespace},
	)

	// A dropped trigger leaves the node stale until the backstop with nothing in
	// the logs. The channel buffers 1024 against a 5s tick, so any drop at all
	// means the ValkeyNode workqueue is not draining.
	roleTriggersDroppedTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "valkey_operator_role_triggers_dropped_total",
			Help: "Role-change reconcile triggers discarded because the event channel was full.",
		},
		[]string{labelValkeyCluster, labelTargetNamespace},
	)

	clusterCondition = factory.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "valkey_operator_cluster_condition",
			Help: "Status of a ValkeyCluster condition. 1 for the condition's current status (true/false/unknown), 0 for the others; no series while the condition is not reported.",
		},
		[]string{labelValkeyCluster, labelTargetNamespace, labelConditionType, "status"},
	)
)

// conditionTypesExported holds, per cluster, the condition types that have
// series, so a refresh deletes only the types that left status.conditions.
// Deleting every series and setting them again would let a scrape in between
// see none and reset an alert's `for:` timer.
var (
	conditionTypesMu       sync.Mutex
	conditionTypesExported = map[types.NamespacedName]sets.Set[string]{}
)

var conditionStatuses = []metav1.ConditionStatus{
	metav1.ConditionTrue,
	metav1.ConditionFalse,
	metav1.ConditionUnknown,
}

// setConditionSeries sets the three status series for one reported condition.
func setConditionSeries(name, namespace string, cond *metav1.Condition) {
	for _, s := range conditionStatuses {
		val := float64(0)
		if cond.Status == s {
			val = 1
		}
		clusterCondition.WithLabelValues(name, namespace, cond.Type, strings.ToLower(string(s))).Set(val)
	}
}

// initClusterMetrics creates empty metrics for a valkey cluster
func initClusterMetrics(name, namespace string) {
	for _, s := range valkeyiov1alpha1.ClusterStates {
		clusterStateInfo.WithLabelValues(name, namespace, string(s))
	}
	for _, s := range FailoverTypes {
		failoversTotal.WithLabelValues(name, namespace, s.String())
	}

	clusterShards.WithLabelValues(name, namespace)
	clusterShardsReady.WithLabelValues(name, namespace)
	slotMigrationBatchesTotal.WithLabelValues(name, namespace)
	roleTriggersTotal.WithLabelValues(name, namespace)
	roleTriggersDroppedTotal.WithLabelValues(name, namespace)
}

// updateClusterMetrics sets the Prometheus gauges for a ValkeyCluster.
func updateClusterMetrics(cluster *valkeyiov1alpha1.ValkeyCluster) {
	name := cluster.Name
	ns := cluster.Namespace

	// Set info gauge: 1 for current state, 0 for all others
	for _, s := range valkeyiov1alpha1.ClusterStates {
		val := float64(0)
		if cluster.Status.State == s {
			val = 1
		}
		clusterStateInfo.WithLabelValues(name, ns, string(s)).Set(val)
	}

	clusterShards.WithLabelValues(name, ns).Set(float64(cluster.Status.Shards))
	clusterShardsReady.WithLabelValues(name, ns).Set(float64(cluster.Status.ReadyShards))

	current := sets.New[string]()
	for i := range cluster.Status.Conditions {
		setConditionSeries(name, ns, &cluster.Status.Conditions[i])
		current.Insert(cluster.Status.Conditions[i].Type)
	}
	key := types.NamespacedName{Namespace: ns, Name: name}
	conditionTypesMu.Lock()
	defer conditionTypesMu.Unlock()
	for condType := range conditionTypesExported[key].Difference(current) {
		clusterCondition.DeletePartialMatch(prometheus.Labels{labelValkeyCluster: name, labelTargetNamespace: ns, labelConditionType: condType})
	}
	conditionTypesExported[key] = current
}

// deleteClusterMetrics removes all metrics for a deleted ValkeyCluster.
func deleteClusterMetrics(name, namespace string) {
	for _, s := range valkeyiov1alpha1.ClusterStates {
		clusterStateInfo.DeleteLabelValues(name, namespace, string(s))
	}
	clusterShards.DeleteLabelValues(name, namespace)
	clusterShardsReady.DeleteLabelValues(name, namespace)
	failoversTotal.DeletePartialMatch(prometheus.Labels{labelValkeyCluster: name, labelTargetNamespace: namespace})
	slotMigrationBatchesTotal.DeleteLabelValues(name, namespace)
	roleTriggersTotal.DeleteLabelValues(name, namespace)
	roleTriggersDroppedTotal.DeleteLabelValues(name, namespace)
	clusterCondition.DeletePartialMatch(prometheus.Labels{labelValkeyCluster: name, labelTargetNamespace: namespace})
	conditionTypesMu.Lock()
	delete(conditionTypesExported, types.NamespacedName{Namespace: namespace, Name: name})
	conditionTypesMu.Unlock()
}
