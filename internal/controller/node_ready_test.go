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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// readyCondition is the Ready condition a test stores when it fakes a node
// the controllers read. Reason and message match a pod that is or is not ready.
func readyCondition(status metav1.ConditionStatus) metav1.Condition {
	reason := valkeyiov1alpha1.ValkeyNodeReasonPodNotReady
	message := "Pod is not ready"
	if status == metav1.ConditionTrue {
		reason = valkeyiov1alpha1.ValkeyNodeReasonPodRunning
		message = "Pod is running and ready"
	}
	return metav1.Condition{
		Type:    valkeyiov1alpha1.ValkeyNodeConditionReady,
		Status:  status,
		Reason:  reason,
		Message: message,
	}
}

// setNodeReady stores the Ready condition and status.ready together, which is
// what a reconciled node looks like. Readers under test use the condition.
func setNodeReady(node *valkeyiov1alpha1.ValkeyNode, ready bool) {
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&node.Status.Conditions, readyCondition(status))
	setDeprecatedReady(&node.Status, ready)
}

// expectNodeReady checks the Ready condition and that status.ready still
// matches it, so a downgraded operator would read the same value.
func expectNodeReady(node *valkeyiov1alpha1.ValkeyNode, ready bool, extra ...any) {
	GinkgoHelper()
	if ready {
		Expect(nodeReady(node)).To(BeTrue(), extra...)
		Expect(deprecatedReady(&node.Status)).To(BeTrue(), extra...)
		return
	}
	Expect(nodeReady(node)).To(BeFalse(), extra...)
	Expect(deprecatedReady(&node.Status)).To(BeFalse(), extra...)
}
