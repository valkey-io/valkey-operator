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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

func TestRoleUndeterminedErrorNamesTheSkippedShards(t *testing.T) {
	assert.Equal(t, "shard 2: primary not identifiable from cluster state",
		(&roleUndeterminedError{shards: []int{2}}).Error())
	assert.Equal(t, "shards 0 and 2: primaries not identifiable from cluster state",
		(&roleUndeterminedError{shards: []int{0, 2}}).Error())
	assert.Equal(t, "shards 0, 1 and 2: primaries not identifiable from cluster state",
		(&roleUndeterminedError{shards: []int{0, 1, 2}}).Error())

	err := error(&roleUndeterminedError{shards: []int{1}})
	assert.ErrorIs(t, err, errShardRollSkipped)
	assert.NotErrorIs(t, err, errSlotOwnershipConflict)
	err = &roleUndeterminedError{shards: []int{1}, tied: true}
	assert.ErrorIs(t, err, errSlotOwnershipConflict, "a tie in another shard outranks it")
	assert.ErrorIs(t, err, errShardRollSkipped)
}

func TestWarnRoleUndeterminedWarnsWhenAShardIsFirstSkipped(t *testing.T) {
	recorder := events.NewFakeRecorder(16)
	r := &ValkeyClusterReconciler{Recorder: recorder}
	cluster := &valkeyv1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	skip := func(shards ...int) error { return &roleUndeterminedError{shards: shards} }

	steps := []struct {
		name    string
		err     error
		requeue bool
		warns   bool
	}{
		{"shard 0 is first skipped", skip(0), false, true},
		{"shard 0 is still skipped", skip(0), false, false},
		{"shard 2 joins it", skip(0, 2), false, true},
		{"shard 0 recovers", skip(2), false, false},
		{"shard 0 is skipped again", skip(0, 2), false, true},
		{"a walk that stops at a roll under way", nil, true, false},
		{"a walk held at an unschedulable pod", errRollHeldUnschedulable, false, false},
		{"still skipped after a partial walk", skip(0, 2), false, false},
		{"a full walk skips nothing", nil, false, false},
		{"shard 2 is skipped after a full walk", skip(2), false, true},
		{"a tie is the only skip", errSlotOwnershipConflict, false, false},
		{"shard 2 is skipped after the tie", skip(2), false, true},
	}
	for _, step := range steps {
		r.warnRoleUndetermined(cluster, step.err, step.requeue)
		got := drainEvents(recorder)
		if !step.warns {
			assert.Empty(t, got, step.name)
			continue
		}
		require.Len(t, got, 1, step.name)
		assert.True(t, strings.HasPrefix(got[0], "Warning "+valkeyv1.ReasonRoleUndetermined+" "), "%s: %s", step.name, got[0])
		assert.Contains(t, got[0], step.err.Error(), step.name)
	}
}

// TestReconcileReportsRoleUndeterminedForASkippedShard runs Reconcile on a
// two-shard cluster whose shard 0 primary is listed at an address no
// ValkeyNode has, while shard 1 is healthy.
func TestReconcileReportsRoleUndeterminedForASkippedShard(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))
	require.NoError(t, valkeyv1.AddToScheme(scheme))

	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid", Generation: 1},
		Spec: valkeyv1.ValkeyClusterSpec{
			Shards:           2,
			ReplicasPerShard: new(int32(1)),
			Image:            new("valkey/valkey:9.0.0"),
		},
	}
	recorder := events.NewFakeRecorder(64)
	r := &ValkeyClusterReconciler{Scheme: scheme, Recorder: recorder, ValkeyClients: noopRollClients{}}
	objs := make([]client.Object, 0, 9)
	objs = append(objs, cluster)
	for shard := range 2 {
		for i := range 2 {
			n := buildClusterValkeyNode(cluster, shard, i)
			n.Generation = 1
			require.NoError(t, controllerutil.SetControllerReference(cluster, n, scheme))
			require.NoError(t, r.setDesiredConfigRevision(ctx, n, nil, ""))
			require.NoError(t, setDesiredWorkloadRevision(n))
			podIP := fmt.Sprintf("10.0.%d.%d", shard, 1+i)
			podName := valkeyNodeResourceName(n) + "-0"
			n.Status = valkeyv1.ValkeyNodeStatus{
				ObservedGeneration: 1,
				PodIP:              podIP,
				PodName:            podName,
				ClusterNodeID:      fmt.Sprintf("n%d%d", shard, i),
			}
			if shard == 0 && i == 0 {
				n.Status.ClusterNodeID = ""
			}
			setNodeReady(n, true)
			objs = append(objs, n, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: cluster.Namespace},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: podIP,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  serverContainerName,
						Ready: true,
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				},
			})
		}
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&valkeyv1.ValkeyCluster{}, &valkeyv1.ValkeyNode{}, &corev1.Pod{}).
		WithObjects(objs...).
		Build()
	r.Client = c
	r.APIReader = c

	node := func(id, address string, flags valkey.NodeFlags, line string) *valkey.NodeState {
		n := &valkey.NodeState{
			Id:          id,
			Address:     address,
			Port:        DefaultPort,
			Flags:       flags,
			Info:        map[string]string{"master_link_status": "up"},
			ClusterInfo: map[string]string{"cluster_state": "ok", "cluster_known_nodes": "4", "cluster_size": "2"},
		}
		n.SetClusterNodesForTesting(line)
		return n
	}
	// A ClusterState must not change once queried, so each pass builds a new one.
	primaryAddress := "10.0.0.9"
	r.clusterStateFunc = func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
		return &valkey.ClusterState{Shards: []*valkey.ShardState{
			{
				Id: "s0", PrimaryId: "n00", Slots: []valkey.SlotsRange{{Start: 0, End: 8191}},
				Nodes: []*valkey.NodeState{
					node("n00", primaryAddress, valkey.FlagMyself|valkey.FlagMaster, "n00 "+primaryAddress+":6379@16379 myself,master - 0 0 1 connected 0-8191\n"),
					node("n01", "10.0.0.2", valkey.FlagMyself|valkey.FlagSlave, "n01 10.0.0.2:6379@16379 myself,slave n00 0 0 1 connected\n"),
				},
			},
			{
				Id: "s1", PrimaryId: "n10", Slots: []valkey.SlotsRange{{Start: 8192, End: 16383}},
				Nodes: []*valkey.NodeState{
					node("n10", "10.0.1.1", valkey.FlagMyself|valkey.FlagMaster, "n10 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 8192-16383\n"),
					node("n11", "10.0.1.2", valkey.FlagMyself|valkey.FlagSlave, "n11 10.0.1.2:6379@16379 myself,slave n10 0 0 2 connected\n"),
				},
			},
		}}
	}

	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
	roleUndeterminedEvents := func() int {
		count := 0
		for _, e := range drainEvents(recorder) {
			if strings.Contains(e, " "+valkeyv1.ReasonRoleUndetermined+" ") {
				count++
			}
		}
		return count
	}

	for pass := range 2 {
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		got := &valkeyv1.ValkeyCluster{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, got))
		const message = "shard 0: primary not identifiable from cluster state"
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, valkeyv1.ReasonRoleUndetermined, ready.Reason)
		assert.Equal(t, message, ready.Message)
		progressing := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionProgressing)
		require.NotNil(t, progressing)
		assert.Equal(t, metav1.ConditionTrue, progressing.Status)
		assert.Equal(t, valkeyv1.ReasonRoleUndetermined, progressing.Reason)
		assert.Equal(t, message, progressing.Message)
		assert.Equal(t, 1-pass, roleUndeterminedEvents(), "pass %d: a Warning only when the shard is first skipped", pass+1)
	}

	// Once the skip clears on a full walk, the next skip warns again.
	primaryAddress = "10.0.0.1"
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	_, held := r.roleUndeterminedWarnings.Load(req.NamespacedName)
	assert.False(t, held, "a walk that skips no shard forgets the warning")
	assert.Zero(t, roleUndeterminedEvents())

	primaryAddress = "10.0.0.9"
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 1, roleUndeterminedEvents(), "the next skip warns again")
}
