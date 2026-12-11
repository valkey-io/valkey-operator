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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

func podWithConditions(name string, conditions ...corev1.PodCondition) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.PodStatus{Conditions: conditions},
	}
}

func TestSchedulingSatisfied(t *testing.T) {
	scheduled := corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}
	unschedulable := corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
		Reason: corev1.PodReasonUnschedulable, Message: "0/3 nodes are available",
	}
	gated := corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonSchedulingGated,
	}
	schedulerError := corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
		Reason: corev1.PodReasonSchedulerError, Message: `running PreBind plugin "VolumeBinding": binding volumes: provisioning failed`,
	}
	deleting := podWithConditions("deleting", unschedulable)
	deleting.DeletionTimestamp = &metav1.Time{}

	tests := []struct {
		name    string
		pods    []corev1.Pod
		status  metav1.ConditionStatus
		reason  string
		message string
	}{
		{"no pods", nil, metav1.ConditionUnknown, valkeyiov1alpha1.ReasonPodsAwaitingScheduling, "No pods exist yet"},
		{"all scheduled", []corev1.Pod{podWithConditions("a", scheduled), podWithConditions("b", scheduled)},
			metav1.ConditionTrue, valkeyiov1alpha1.ReasonAllPodsScheduled, "All pods are scheduled"},
		{"new pod with no PodScheduled condition", []corev1.Pod{podWithConditions("a", scheduled), podWithConditions("b")},
			metav1.ConditionUnknown, valkeyiov1alpha1.ReasonPodsAwaitingScheduling, "Pod b is waiting for the scheduler"},
		{"gated pod", []corev1.Pod{podWithConditions("a", gated)},
			metav1.ConditionUnknown, valkeyiov1alpha1.ReasonPodsAwaitingScheduling, "Pod a is waiting for the scheduler"},
		{"unschedulable wins over waiting", []corev1.Pod{podWithConditions("a"), podWithConditions("b", unschedulable)},
			metav1.ConditionFalse, valkeyiov1alpha1.ReasonPodUnschedulable, "Pod b is unschedulable: 0/3 nodes are available"},
		{"scheduler error", []corev1.Pod{podWithConditions("a", scheduled), podWithConditions("b", schedulerError)},
			metav1.ConditionFalse, valkeyiov1alpha1.ReasonPodUnschedulable,
			`Pod b is unschedulable: running PreBind plugin "VolumeBinding": binding volumes: provisioning failed`},
		{"deleting pods are ignored", []corev1.Pod{podWithConditions("a", scheduled), deleting},
			metav1.ConditionTrue, valkeyiov1alpha1.ReasonAllPodsScheduled, "All pods are scheduled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, reason, message := schedulingSatisfied(tt.pods)
			assert.Equal(t, tt.status, status)
			assert.Equal(t, tt.reason, reason)
			assert.Equal(t, tt.message, message)
		})
	}
}

func TestReportSchedulingSatisfiedUnknownWhenListFails(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("cache not synced")
			},
		}).Build()
	r := &ValkeyClusterReconciler{Client: c, Scheme: scheme}
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "list-fails", Namespace: "default"}}
	setCondition(cluster, valkeyiov1alpha1.ConditionSchedulingSatisfied, valkeyiov1alpha1.ReasonPodUnschedulable, "old", metav1.ConditionFalse)

	require.Error(t, r.reportSchedulingSatisfied(context.Background(), cluster))
	cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionSchedulingSatisfied)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionUnknown, cond.Status)
	assert.Equal(t, valkeyiov1alpha1.ReasonPodListFailed, cond.Reason)
	assert.Contains(t, cond.Message, "cache not synced")
}

func TestListInScopePodsSortsByName(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
				list.(*corev1.PodList).Items = []corev1.Pod{
					podWithConditions("valkey-c-2-0"), podWithConditions("valkey-c-0-0"), podWithConditions("valkey-c-1-0"),
				}
				return nil
			},
		}).Build()
	r := &ValkeyClusterReconciler{Client: c, Scheme: scheme}
	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"}}
	cluster.Spec.Shards = 3

	pods, err := r.listInScopePods(context.Background(), cluster)
	require.NoError(t, err)
	names := make([]string, 0, len(pods))
	for i := range pods {
		names = append(names, pods[i].Name)
	}
	assert.Equal(t, []string{"valkey-c-0-0", "valkey-c-1-0", "valkey-c-2-0"}, names)
}
