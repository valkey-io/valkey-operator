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
	"testing"

	"github.com/stretchr/testify/require"
	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The cluster controller hashes the node it builds before the owner reference
// is set; the node controller hashes the stored node. Both must agree. The
// primary handoff script changes the command and, with an unset startup
// failureThreshold, the threshold.
func TestWorkloadRevisionParityWithPrimaryHandoffScript(t *testing.T) {
	for _, tc := range []struct {
		name                string
		probes              *valkeyv1.ProbesSpec
		persistence         *valkeyv1.PersistenceSpec
		config              map[string]string
		wantStartupFailures int32
	}{
		{"no spec.probes", nil, nil, nil, 80},
		{"startup period 10 with the threshold unset", &valkeyv1.ProbesSpec{Startup: &valkeyv1.StartupProbeSpec{PeriodSeconds: new(int32(10))}}, nil, nil, 41},
		{"persistence without snapshots or AOF", nil, &valkeyv1.PersistenceSpec{Size: resource.MustParse("1Gi")}, map[string]string{"save": `""`, "appendonly": "no"}, 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &valkeyv1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}, Spec: valkeyv1.ValkeyClusterSpec{
				Shards: 1, Probes: tc.probes, Persistence: tc.persistence, Config: tc.config,
			}}
			desired := buildClusterValkeyNode(cluster, 0, 0)
			before, err := computeWorkloadRevision(desired)
			require.NoError(t, err)
			stored := desired.DeepCopy()
			controller := true
			stored.OwnerReferences = []metav1.OwnerReference{{Kind: "ValkeyCluster", Name: "c", Controller: &controller}}
			after, err := computeWorkloadRevision(stored)
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.True(t, usesPrimaryHandoffScript(desired), "a cluster node without persistence runs the primary handoff script")
			require.Equal(t, tc.wantStartupFailures, renderedServer(t, stored).StartupProbe.FailureThreshold)
		})
	}
}
