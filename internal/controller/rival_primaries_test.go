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
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	vmock "github.com/valkey-io/valkey-go/mock"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// The #596 fixtures: shard 0 has node-index 0 at 10.0.0.1 and node-index 1 at
// 10.0.0.2; shard 1 has a primary at 10.0.1.1 and a replica at 10.0.1.2.

type nodeReplies struct{ id, shardID, info, clusterInfo, clusterNodes string }

const (
	primaryInfo       = "role:master\r\n"
	syncedReplicaInfo = "role:slave\r\nmaster_link_status:up\r\n"
)

func splitClusterInfo(state string, myEpoch int) string {
	return fmt.Sprintf("cluster_state:%s\r\ncluster_known_nodes:4\r\ncluster_size:2\r\ncluster_my_epoch:%d\r\n", state, myEpoch)
}

// clusterNodesAs renders lines as id's CLUSTER NODES reply.
func clusterNodesAs(id string, lines ...string) string {
	var b strings.Builder
	for _, l := range lines {
		fields := strings.Fields(l)
		if fields[0] == id {
			fields[2] = "myself," + fields[2]
		}
		b.WriteString(strings.Join(fields, " ") + "\n")
	}
	return b.String()
}

var shard1Lines = []string{
	"p1 10.0.1.1:6379@16379 master - 0 0 3 connected 8192-16383",
	"r1 10.0.1.2:6379@16379 slave p1 0 0 3 connected",
}

// rivalPrimariesReplies is the split from #596: the primary at isolated lost
// the cluster bus but kept its client port, and the majority promoted its
// replica at promoted. Both answer myself,master for 0-8191 in one shard.
func rivalPrimariesReplies(isolated, promoted string) map[string]nodeReplies {
	majority := append([]string{
		"new " + promoted + ":6379@16379 master - 0 0 7 connected 0-8191",
		"old " + isolated + ":6379@16379 master,fail - 0 0 2 disconnected",
	}, shard1Lines...)
	isolatedView := []string{
		"old " + isolated + ":6379@16379 master - 0 0 2 connected 0-8191",
		"new " + promoted + ":6379@16379 slave,fail? old 0 0 2 connected",
		"p1 10.0.1.1:6379@16379 master,fail? - 0 0 3 connected 8192-16383",
		"r1 10.0.1.2:6379@16379 slave,fail? p1 0 0 3 connected",
	}
	return map[string]nodeReplies{
		isolated:   {"old", "shard-0", primaryInfo, splitClusterInfo("fail", 2), clusterNodesAs("old", isolatedView...)},
		promoted:   {"new", "shard-0", primaryInfo, splitClusterInfo("ok", 7), clusterNodesAs("new", majority...)},
		"10.0.1.1": {"p1", "shard-1", primaryInfo, splitClusterInfo("ok", 3), clusterNodesAs("p1", majority...)},
		"10.0.1.2": {"r1", "shard-1", syncedReplicaInfo, splitClusterInfo("ok", 3), clusterNodesAs("r1", majority...)},
	}
}

// rolledIsolatedReplies is the cluster once the pod at isolated restarted
// empty, under a new ID, and synced as a replica of promoted.
func rolledIsolatedReplies(isolated, promoted string) map[string]nodeReplies {
	lines := append([]string{
		"new " + promoted + ":6379@16379 master - 0 0 7 connected 0-8191",
		"fresh " + isolated + ":6379@16379 slave new 0 0 7 connected",
	}, shard1Lines...)
	return map[string]nodeReplies{
		isolated:   {"fresh", "shard-0", syncedReplicaInfo, splitClusterInfo("ok", 7), clusterNodesAs("fresh", lines...)},
		promoted:   {"new", "shard-0", primaryInfo, splitClusterInfo("ok", 7), clusterNodesAs("new", lines...)},
		"10.0.1.1": {"p1", "shard-1", primaryInfo, splitClusterInfo("ok", 3), clusterNodesAs("p1", lines...)},
		"10.0.1.2": {"r1", "shard-1", syncedReplicaInfo, splitClusterInfo("ok", 3), clusterNodesAs("r1", lines...)},
	}
}

// tiedPrimariesReplies is the split with both claimants at config epoch 7.
// "new" sorts before "old", so promoted is the shard's primary.
func tiedPrimariesReplies(isolated, promoted string) map[string]nodeReplies {
	replies := rivalPrimariesReplies(isolated, promoted)
	old := replies[isolated]
	old.clusterInfo = splitClusterInfo("fail", 7)
	replies[isolated] = old
	return replies
}

// addressesEndingWith returns the fixture's pod addresses with last scraped
// last. Before #596 the last primary scraped became its shard's primary.
func addressesEndingWith(last string) []string {
	addresses := slices.DeleteFunc([]string{"10.0.0.1", "10.0.0.2", "10.0.1.1", "10.0.1.2"},
		func(a string) bool { return a == last })
	return append(addresses, last)
}

func otherShard0Address(address string) string {
	if address == "10.0.0.1" {
		return "10.0.0.2"
	}
	return "10.0.0.1"
}

// scrapeWith runs the real scrape against pods that give replies.
func scrapeWith(ctrl *gomock.Controller, replies map[string]nodeReplies, addresses []string) *valkey.ClusterState {
	blob := func(s string) vclient.ValkeyResult { return vmock.Result(vmock.ValkeyBlobString(s)) }
	dial := func(_ context.Context, address string) (vclient.Client, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		r, ok := replies[host]
		if !ok {
			return nil, fmt.Errorf("unexpected dial %s", address)
		}
		c := vmock.NewClient(ctrl)
		c.EXPECT().
			DoMulti(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return([]vclient.ValkeyResult{blob(r.id), blob(r.shardID), blob(r.info), blob(r.clusterInfo), blob(r.clusterNodes)})
		return c, nil
	}
	return valkey.GetClusterState(context.Background(), addresses, DefaultPort, dial)
}

// splitFixture returns a reconciler over a fake client with the fixture's
// ValkeyNodes, the 10.0.0.x pods in shard splitShard and the 10.0.1.x pods in
// the other.
func splitFixture(t *testing.T, splitShard int) (*ValkeyClusterReconciler, *valkeyv1.ValkeyNodeList) {
	t.Helper()
	mk := func(shard, index int, ip string) *valkeyv1.ValkeyNode {
		n := newTestValkeyNode(valkeyNodeName("split", shard, index), "ns")
		n.Labels = map[string]string{
			LabelCluster:    "split",
			LabelShardIndex: strconv.Itoa(shard),
			LabelNodeIndex:  strconv.Itoa(index),
		}
		n.Status.PodIP = ip
		return n
	}
	other := 1 - splitShard
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme)
	nodes := &valkeyv1.ValkeyNodeList{}
	for _, n := range []*valkeyv1.ValkeyNode{mk(splitShard, 0, "10.0.0.1"), mk(splitShard, 1, "10.0.0.2"), mk(other, 0, "10.0.1.1"), mk(other, 1, "10.0.1.2")} {
		builder = builder.WithObjects(n)
		nodes.Items = append(nodes.Items, *n)
	}
	return &ValkeyClusterReconciler{Client: builder.Build(), Recorder: events.NewFakeRecorder(32)}, nodes
}

func splitCluster(shards, replicasPerShard int32) *valkeyv1.ValkeyCluster {
	return &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "split", Namespace: "ns"},
		Spec:       valkeyv1.ValkeyClusterSpec{Shards: shards, ReplicasPerShard: new(replicasPerShard)},
	}
}

// The role poller named each claimant a replica in turn, about every 5 s.
func TestObservedRoleOfASplitShardDoesNotDependOnScrapeOrder(t *testing.T) {
	for _, isolated := range []string{"10.0.0.1", "10.0.0.2"} {
		promoted := otherShard0Address(isolated)
		for _, last := range []string{isolated, promoted} {
			t.Run(fmt.Sprintf("isolated %s, %s scraped last", isolated, last), func(t *testing.T) {
				state := scrapeWith(gomock.NewController(t), rivalPrimariesReplies(isolated, promoted), addressesEndingWith(last))
				assert.Equal(t, RolePrimary, observedRoleForAddress(state, promoted))
				assert.NotEqual(t, RolePrimary, observedRoleForAddress(state, isolated))
			})
		}
	}
}

// replicasPerShard 1 -> 0 while the split holds, as in jdheyburn's comment on
// #596, where scale-in deleted the serving primary without a failover.
func TestScaleInDoesNotDeleteTheServingPrimaryOfASplitShard(t *testing.T) {
	for _, tc := range []struct {
		name           string
		isolatedIndex  int
		wantExcessGone bool
		wantDeferred   bool
	}{
		// No kept node is a synced replica, so the serving primary has to wait.
		{"the serving primary is on the excess node-index", 0, false, true},
		{"the isolated primary is on the excess node-index", 1, true, false},
	} {
		isolated := []string{"10.0.0.1", "10.0.0.2"}[tc.isolatedIndex]
		promoted := otherShard0Address(isolated)
		for _, last := range []string{isolated, promoted} {
			t.Run(fmt.Sprintf("%s, %s scraped last", tc.name, last), func(t *testing.T) {
				failovers, restore := stubFailoverCounter()
				t.Cleanup(restore)
				r, nodes := splitFixture(t, 0)
				cluster := splitCluster(2, 0)

				state := scrapeWith(gomock.NewController(t), rivalPrimariesReplies(isolated, promoted), addressesEndingWith(last))
				_, deferred, _, err := r.deleteExcessValkeyNodes(context.Background(), cluster, state, nodes)
				require.NoError(t, err)

				err = r.Get(context.Background(), client.ObjectKey{Name: "split-0-1", Namespace: "ns"}, &valkeyv1.ValkeyNode{})
				if tc.wantExcessGone {
					assert.True(t, k8serrors.IsNotFound(err), "the isolated primary serves nothing, so its excess node goes: %v", err)
				} else {
					assert.NoError(t, err, "the serving primary's ValkeyNode must not be deleted while no kept replica is synced")
				}
				assert.Equal(t, tc.wantDeferred, deferred)
				assert.Zero(t, *failovers, "neither claimant is a synced replica the other can fail over to")
			})
		}
	}
}

func TestRivalPrimariesNamesTheClaimantsAndTheirEpochs(t *testing.T) {
	for _, tc := range []struct {
		name            string
		replies         func(isolated, promoted string) map[string]nodeReplies
		reason, message string
	}{
		{"a stale claimant", rivalPrimariesReplies, valkeyv1.ReasonStalePrimaryClaimsSlots,
			"old at 10.0.0.1 claims the slots of shard 0 with config epoch 2, below the epoch 7 of its primary new at 10.0.0.2"},
		{"tied claimants", tiedPrimariesReplies, valkeyv1.ReasonSlotOwnershipConflict,
			"new at 10.0.0.2 and old at 10.0.0.1 claim the slots of shard 0 with the same config epoch 7, so its roll and scale-in wait"},
		{"a healed split", rolledIsolatedReplies, "", ""},
	} {
		for _, last := range []string{"10.0.0.1", "10.0.0.2"} {
			t.Run(fmt.Sprintf("%s, %s scraped last", tc.name, last), func(t *testing.T) {
				_, nodes := splitFixture(t, 0)
				state := scrapeWith(gomock.NewController(t), tc.replies("10.0.0.1", "10.0.0.2"), addressesEndingWith(last))
				reason, message := rivalPrimaries(state, nodes)
				assert.Equal(t, tc.reason, reason)
				assert.Equal(t, tc.message, message)
			})
		}
	}
}

func TestReportRivalPrimariesWarnsOncePerChange(t *testing.T) {
	r, nodes := splitFixture(t, 0)
	recorder := r.Recorder.(*events.FakeRecorder)
	cluster := splitCluster(2, 1)
	ctrl := gomock.NewController(t)
	report := func(replies func(isolated, promoted string) map[string]nodeReplies) {
		t.Helper()
		r.reportRivalPrimaries(context.Background(), cluster, scrapeWith(ctrl, replies("10.0.0.1", "10.0.0.2"), addressesEndingWith("10.0.0.1")), nodes)
	}
	degradedReason := func() string {
		if c := meta.FindStatusCondition(cluster.Status.Conditions, valkeyv1.ConditionDegraded); c != nil && c.Status == metav1.ConditionTrue {
			return c.Reason
		}
		return ""
	}

	report(rivalPrimariesReplies)
	assert.Equal(t, valkeyv1.ReasonStalePrimaryClaimsSlots, degradedReason())
	assert.Len(t, drainEvents(recorder), 1)

	setCondition(cluster, valkeyv1.ConditionDegraded, valkeyv1.ReasonNodeAddFailed, "a later step failed", metav1.ConditionTrue)
	report(rivalPrimariesReplies)
	assert.Equal(t, valkeyv1.ReasonStalePrimaryClaimsSlots, degradedReason())
	assert.Empty(t, drainEvents(recorder), "the same claims are no new Warning, even after another reason held Degraded")

	report(tiedPrimariesReplies)
	assert.Equal(t, valkeyv1.ReasonSlotOwnershipConflict, degradedReason())
	assert.Len(t, drainEvents(recorder), 1)

	report(rolledIsolatedReplies)
	assert.Empty(t, degradedReason())
	assert.Empty(t, drainEvents(recorder))

	setCondition(cluster, valkeyv1.ConditionDegraded, valkeyv1.ReasonRebalanceFailed, "a migration failed", metav1.ConditionTrue)
	report(rolledIsolatedReplies)
	assert.Equal(t, valkeyv1.ReasonRebalanceFailed, degradedReason(), "only the Degraded it set is its to clear")
}

// Each pass calls the reporters in Reconcile's order: the users ACL before the
// scrape, split partitions after it.
func TestRivalClaimsLeaveDegradedToReportersThatWarnWhenItChanges(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		reason string
		pass   func(r *ValkeyClusterReconciler, cluster *valkeyv1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyv1.ValkeyNodeList)
	}{
		{"an unresolved users ACL", valkeyv1.ReasonUsersACLUnresolved,
			func(r *ValkeyClusterReconciler, cluster *valkeyv1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyv1.ValkeyNodeList) {
				r.reportUsersACLUnresolved(ctx, cluster, errors.New("user app: Secret app-pass not found"))
				r.reportRivalPrimaries(ctx, cluster, state, nodes)
			}},
		{"a blocked split", valkeyv1.ReasonSplitClusterBlocked,
			func(r *ValkeyClusterReconciler, cluster *valkeyv1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyv1.ValkeyNodeList) {
				r.reportRivalPrimaries(ctx, cluster, state, nodes)
				r.reportSplitClusterBlocked(ctx, cluster, valkey.SplitPartitionReport{ConflictingPartitions: 1})
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, nodes := splitFixture(t, 0)
			cluster := splitCluster(2, 1)
			state := scrapeWith(gomock.NewController(t), rivalPrimariesReplies("10.0.0.1", "10.0.0.2"), addressesEndingWith("10.0.0.1"))
			for range 3 {
				tc.pass(r, cluster, state, nodes)
			}

			degraded := meta.FindStatusCondition(cluster.Status.Conditions, valkeyv1.ConditionDegraded)
			require.NotNil(t, degraded)
			assert.Equal(t, tc.reason, degraded.Reason)
			warnings := map[string]int{}
			for _, e := range drainEvents(r.Recorder.(*events.FakeRecorder)) {
				if fields := strings.Fields(e); fields[0] == corev1.EventTypeWarning {
					warnings[fields[1]]++
				}
			}
			assert.Equal(t, map[string]int{tc.reason: 1, valkeyv1.ReasonStalePrimaryClaimsSlots: 1}, warnings)
		})
	}
}

// replicasPerShard 1 -> 0 while the claimants tie: the operator cannot tell
// which one Valkey keeps, so neither may go.
func TestScaleInHoldsAShardWhoseClaimantsTie(t *testing.T) {
	for _, isolatedIndex := range []int{0, 1} {
		isolated := []string{"10.0.0.1", "10.0.0.2"}[isolatedIndex]
		t.Run(fmt.Sprintf("the isolated claimant at node-index %d", isolatedIndex), func(t *testing.T) {
			failovers, restore := stubFailoverCounter()
			t.Cleanup(restore)
			r, nodes := splitFixture(t, 0)
			cluster := splitCluster(2, 0)

			state := scrapeWith(gomock.NewController(t), tiedPrimariesReplies(isolated, otherShard0Address(isolated)), addressesEndingWith(isolated))
			_, deferred, _, err := r.deleteExcessValkeyNodes(context.Background(), cluster, state, nodes)
			require.NoError(t, err)

			assert.True(t, deferred)
			assert.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: "split-0-1", Namespace: "ns"}, &valkeyv1.ValkeyNode{}))
			assert.Zero(t, *failovers)
			progressing := meta.FindStatusCondition(cluster.Status.Conditions, valkeyv1.ConditionProgressing)
			require.NotNil(t, progressing)
			assert.Contains(t, progressing.Message, "same config epoch")
		})
	}
}

func TestDrainSkipsAShardWhoseClaimantsTie(t *testing.T) {
	for _, tc := range []struct {
		name       string
		splitShard int
	}{
		{"the tied shard is the excess one", 1},
		{"the tied shard is the only destination", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, nodes := splitFixture(t, tc.splitShard)
			// The mock clients expect only the scrape, so a drain command fails the test.
			state := scrapeWith(gomock.NewController(t), tiedPrimariesReplies("10.0.0.1", "10.0.0.2"), addressesEndingWith("10.0.0.1"))
			drained, err := r.drainExcessShards(context.Background(), splitCluster(1, 0), state, nodes)
			require.NoError(t, err)
			assert.False(t, drained)
		})
	}
}

// A stale claim leaves the cluster Ready, since its primary is known. A tie does
// not: the shard's roll and scale-in wait.
func TestReconcileReportsRivalClaimsOnTheConditions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies func(isolated, promoted string) map[string]nodeReplies
		ready   metav1.ConditionStatus
		reason  string
		// Degraded's reason from the previous pass.
		previous string
	}{
		{"a stale claim", rivalPrimariesReplies, metav1.ConditionTrue, valkeyv1.ReasonStalePrimaryClaimsSlots, ""},
		{"tied claims", tiedPrimariesReplies, metav1.ConditionFalse, valkeyv1.ReasonSlotOwnershipConflict, ""},
		{"a stale claim once a blocked split clears", rivalPrimariesReplies, metav1.ConditionTrue, valkeyv1.ReasonStalePrimaryClaimsSlots,
			valkeyv1.ReasonSplitClusterBlocked},
		{"tied claims once a blocked split clears", tiedPrimariesReplies, metav1.ConditionFalse, valkeyv1.ReasonSlotOwnershipConflict,
			valkeyv1.ReasonSplitClusterBlocked},
		{"tied claims once a failed rebalance clears", tiedPrimariesReplies, metav1.ConditionFalse, valkeyv1.ReasonSlotOwnershipConflict,
			valkeyv1.ReasonRebalanceFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, valkeyv1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			require.NoError(t, policyv1.AddToScheme(scheme))
			cluster := &valkeyv1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "split", Namespace: "ns", UID: "uid-split"},
				Spec: valkeyv1.ValkeyClusterSpec{
					Shards:           2,
					ReplicasPerShard: new(int32(1)),
					Image:            new("valkey/valkey:9.0.0"),
					WorkloadType:     new(valkeyv1.WorkloadTypeStatefulSet),
				},
			}
			if tc.previous != "" {
				setCondition(cluster, valkeyv1.ConditionDegraded, tc.previous, "from the previous pass", metav1.ConditionTrue)
			}
			// Seed stale False topology conditions to confirm both healthy and
			// rollSkipped passes refresh ClusterFormed and SlotsAssigned once
			// shard, replica, and slot checks pass.
			setCondition(cluster, valkeyv1.ConditionClusterFormed, valkeyv1.ReasonMissingReplicas, "Waiting for replicas", metav1.ConditionFalse)
			setCondition(cluster, valkeyv1.ConditionSlotsAssigned, valkeyv1.ReasonSlotsUnassigned, "Waiting for slots to be assigned", metav1.ConditionFalse)
			objects := make([]client.Object, 0, 5)
			objects = append(objects, cluster)
			for i, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.1.1", "10.0.1.2"} {
				node := buildClusterValkeyNode(cluster, i/2, i%2)
				node.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node))
				require.NoError(t, setDesiredWorkloadRevision(node))
				require.NoError(t, controllerutil.SetControllerReference(cluster, node, scheme))
				setNodeReady(node, true)
				node.Status.PodIP = ip
				objects = append(objects, node)
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithStatusSubresource(&valkeyv1.ValkeyCluster{}, &valkeyv1.ValkeyNode{}).Build()
			pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
				return nil, errors.New("unexpected dial")
			})
			t.Cleanup(pool.Close)
			ctrl := gomock.NewController(t)
			recorder := events.NewFakeRecorder(64)
			r := &ValkeyClusterReconciler{
				Client:        cl,
				APIReader:     cl,
				Scheme:        scheme,
				Recorder:      recorder,
				ValkeyClients: NewClientProvider(cl, cl, pool),
				clusterStateFunc: func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
					return scrapeWith(ctrl, tc.replies("10.0.0.1", "10.0.0.2"), addressesEndingWith("10.0.0.1"))
				},
			}

			_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
			require.NoError(t, err)

			got := &valkeyv1.ValkeyCluster{}
			require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(cluster), got))
			degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionDegraded)
			require.NotNil(t, degraded)
			assert.Equal(t, tc.reason, degraded.Reason)
			ready := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionReady)
			require.NotNil(t, ready)
			assert.Equal(t, tc.ready, ready.Status, "Ready is %s: %s", ready.Reason, ready.Message)
			if tc.ready == metav1.ConditionFalse {
				assert.Equal(t, tc.reason, ready.Reason)
			}
			formed := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionClusterFormed)
			require.NotNil(t, formed)
			assert.Equal(t, metav1.ConditionTrue, formed.Status)
			assert.Equal(t, valkeyv1.ReasonTopologyComplete, formed.Reason)
			slots := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionSlotsAssigned)
			require.NotNil(t, slots)
			assert.Equal(t, metav1.ConditionTrue, slots.Status)
			assert.Equal(t, valkeyv1.ReasonAllSlotsAssigned, slots.Reason)

			evts := drainEvents(recorder)
			assert.Contains(t, evts, "Warning "+tc.reason+" "+degraded.Message)
			if tc.ready == metav1.ConditionFalse {
				for _, e := range evts {
					assert.NotContains(t, e, "ClusterReady", "a held roll must not emit ClusterReady")
				}
			}
		})
	}
}

func TestReportRivalPrimariesPreservesRebalanceFailedUntilRebalanceClears(t *testing.T) {
	ctx := context.Background()
	t.Run("reportRivalPrimaries leaves RebalanceFailed in place while still warning once", func(t *testing.T) {
		r, nodes := splitFixture(t, 0)
		recorder := r.Recorder.(*events.FakeRecorder)
		cluster := splitCluster(2, 1)
		setCondition(cluster, valkeyv1.ConditionDegraded, valkeyv1.ReasonRebalanceFailed, "migration failed", metav1.ConditionTrue)

		state := scrapeWith(gomock.NewController(t), tiedPrimariesReplies("10.0.0.1", "10.0.0.2"), addressesEndingWith("10.0.0.1"))
		reason, msg := r.reportRivalPrimaries(ctx, cluster, state, nodes)
		assert.Equal(t, valkeyv1.ReasonSlotOwnershipConflict, reason)
		assert.NotEmpty(t, msg)

		degraded := meta.FindStatusCondition(cluster.Status.Conditions, valkeyv1.ConditionDegraded)
		require.NotNil(t, degraded)
		assert.Equal(t, valkeyv1.ReasonRebalanceFailed, degraded.Reason)
		assert.Len(t, drainEvents(recorder), 1)
	})

	t.Run("early return before rebalance keeps RebalanceFailed instead of dropping it", func(t *testing.T) {
		scheme := runtime.NewScheme()
		require.NoError(t, valkeyv1.AddToScheme(scheme))
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, appsv1.AddToScheme(scheme))
		require.NoError(t, policyv1.AddToScheme(scheme))
		cluster := &valkeyv1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "split", Namespace: "ns", UID: "uid-split"},
			Spec: valkeyv1.ValkeyClusterSpec{
				Shards:           2,
				ReplicasPerShard: new(int32(1)),
				Image:            new("valkey/valkey:9.0.0"),
				WorkloadType:     new(valkeyv1.WorkloadTypeStatefulSet),
			},
		}
		setCondition(cluster, valkeyv1.ConditionDegraded, valkeyv1.ReasonRebalanceFailed, "migration failed", metav1.ConditionTrue)
		// Trigger an early return in reconcileValkeyNodes by leaving node 1-0 not Ready.
		objects := make([]client.Object, 0, 5)
		objects = append(objects, cluster)
		for i, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.1.1", "10.0.1.2"} {
			node := buildClusterValkeyNode(cluster, i/2, i%2)
			node.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node))
			require.NoError(t, setDesiredWorkloadRevision(node))
			require.NoError(t, controllerutil.SetControllerReference(cluster, node, scheme))
			setNodeReady(node, i != 2)
			node.Status.PodIP = ip
			objects = append(objects, node)
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
			WithStatusSubresource(&valkeyv1.ValkeyCluster{}, &valkeyv1.ValkeyNode{}).Build()
		pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
			return nil, errors.New("unexpected dial")
		})
		t.Cleanup(pool.Close)
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{
			Client:        cl,
			APIReader:     cl,
			Scheme:        scheme,
			Recorder:      events.NewFakeRecorder(64),
			ValkeyClients: NewClientProvider(cl, cl, pool),
			clusterStateFunc: func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
				return scrapeWith(ctrl, rivalPrimariesReplies("10.0.0.1", "10.0.0.2"), addressesEndingWith("10.0.0.1"))
			},
		}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		require.NoError(t, err)

		got := &valkeyv1.ValkeyCluster{}
		require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(cluster), got))
		degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionDegraded)
		require.NotNil(t, degraded)
		assert.Equal(t, valkeyv1.ReasonRebalanceFailed, degraded.Reason)
	})
}

// Any rollSkipped path (here initialSyncGateHoldsWalk via a forbidden pod
// status patch) refreshes stale ClusterFormed and SlotsAssigned=False once
// shard, replica, and slot checks pass, preserves active Degraded reasons such
// as ACLApplyFailed, requeues on the 2s rollSkipped cadence, and does not emit
// ClusterReady.
func TestReconcileRefreshesTopologyConditionsWhenInitialSyncGateHoldsWalk(t *testing.T) {
	for _, tc := range []struct {
		name            string
		aclFailed       bool
		wantDegraded    string
		degradedComment string
	}{
		{"clears stale NodeAddFailed", false, "", "stale NodeAddFailed clears once topology and checks pass"},
		{"surfaces ACLApplyFailed", true, valkeyv1.ReasonACLApplyFailed, "active ACLApplyFailed is published even when rollSkipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, valkeyv1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			require.NoError(t, policyv1.AddToScheme(scheme))

			cluster := &valkeyv1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "gatehold", Namespace: "ns", UID: "uid-gatehold"},
				Spec: valkeyv1.ValkeyClusterSpec{
					Shards:           1,
					ReplicasPerShard: new(int32(1)),
					Image:            new("valkey/valkey:9.0.0"),
					WorkloadType:     new(valkeyv1.WorkloadTypeStatefulSet),
				},
			}
			setCondition(cluster, valkeyv1.ConditionClusterFormed, valkeyv1.ReasonMissingReplicas, "Waiting for replicas", metav1.ConditionFalse)
			setCondition(cluster, valkeyv1.ConditionSlotsAssigned, valkeyv1.ReasonSlotsUnassigned, "Waiting for slots to be assigned", metav1.ConditionFalse)
			setCondition(cluster, valkeyv1.ConditionDegraded, valkeyv1.ReasonNodeAddFailed, "stale error", metav1.ConditionTrue)

			node0 := buildClusterValkeyNode(cluster, 0, 0)
			node0.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node0))
			require.NoError(t, setDesiredWorkloadRevision(node0))
			require.NoError(t, controllerutil.SetControllerReference(cluster, node0, scheme))
			setNodeReady(node0, true)
			node0.Status.PodName = "valkey-gatehold-0-0-0"
			node0.Status.PodIP = "10.0.0.1"

			node1 := buildClusterValkeyNode(cluster, 0, 1)
			node1.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node1))
			require.NoError(t, setDesiredWorkloadRevision(node1))
			require.NoError(t, controllerutil.SetControllerReference(cluster, node1, scheme))
			setNodeReady(node1, true)
			node1.Status.PodName = "valkey-gatehold-0-1-0"
			node1.Status.PodIP = "10.0.0.2"
			if tc.aclFailed {
				meta.SetStatusCondition(&node1.Status.Conditions, metav1.Condition{
					Type:    valkeyv1.ValkeyNodeConditionACLApplied,
					Status:  metav1.ConditionFalse,
					Reason:  valkeyv1.ValkeyNodeReasonApplyFailed,
					Message: "ACL LOAD failed",
				})
			}

			pod0 := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: node0.Status.PodName, Namespace: "ns", Labels: valkeyNodeLabels(node0)},
				Spec:       corev1.PodSpec{ReadinessGates: []corev1.PodReadinessGate{{ConditionType: initialSyncGate}}},
				Status: corev1.PodStatus{
					PodIP: node0.Status.PodIP,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:        serverContainerName,
						ContainerID: "containerd://server-0",
						Ready:       true,
						State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
					Conditions: []corev1.PodCondition{
						{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
					},
				},
			}
			pod1 := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: node1.Status.PodName, Namespace: "ns", Labels: valkeyNodeLabels(node1)},
				Spec:       corev1.PodSpec{ReadinessGates: []corev1.PodReadinessGate{{ConditionType: initialSyncGate}}},
				Status: corev1.PodStatus{
					PodIP: node1.Status.PodIP,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:        serverContainerName,
						ContainerID: "containerd://server-1",
						Ready:       true,
						State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
					Conditions: []corev1.PodCondition{
						{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
					},
				},
			}

			sysPasswords := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      getSystemPasswordSecretName(cluster.Name),
					Namespace: cluster.Namespace,
				},
				Data: map[string][]byte{
					operatorUser:    []byte("op-pass"),
					replicationUser: []byte("rep-pass"),
					exporterUser:    []byte("exp-pass"),
				},
			}
			require.NoError(t, controllerutil.SetControllerReference(cluster, sysPasswords, scheme))

			baseClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(cluster, sysPasswords, node0, node1, pod0, pod1).
				WithStatusSubresource(&valkeyv1.ValkeyCluster{}, &valkeyv1.ValkeyNode{}, &corev1.Pod{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*corev1.Pod); ok && subResourceName == "status" {
							return k8serrors.NewForbidden(corev1.Resource("pods/status"), obj.GetName(), errors.New("denied"))
						}
						return c.Status().Patch(ctx, obj, patch, opts...)
					},
				}).Build()

			pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
				return nil, errors.New("unexpected dial")
			})
			t.Cleanup(pool.Close)
			recorder := events.NewFakeRecorder(64)
			r := &ValkeyClusterReconciler{
				Client:        baseClient,
				APIReader:     baseClient,
				Scheme:        scheme,
				Recorder:      recorder,
				ValkeyClients: NewClientProvider(baseClient, baseClient, pool),
				clusterStateFunc: func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
					primary := &valkey.NodeState{
						Id:      "aaa0000000000000000000000000000000000001",
						Address: "10.0.0.1",
						Flags:   valkey.FlagMyself | valkey.FlagMaster,
						Info:    map[string]string{"role": "master"},
					}
					replica := &valkey.NodeState{
						Id:      "bbb0000000000000000000000000000000000002",
						Address: "10.0.0.2",
						Flags:   valkey.FlagMyself | valkey.FlagSlave,
						Info:    map[string]string{"role": "slave", "master_link_status": "up"},
					}
					shard := &valkey.ShardState{
						Id:        "shard-0",
						PrimaryId: primary.Id,
						Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
						Nodes:     []*valkey.NodeState{primary, replica},
					}
					return &valkey.ClusterState{Shards: []*valkey.ShardState{shard}}
				},
			}

			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
			require.NoError(t, err)
			assert.Equal(t, 2*time.Second, res.RequeueAfter)

			got := &valkeyv1.ValkeyCluster{}
			require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(cluster), got))
			ready := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionReady)
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Equal(t, valkeyv1.ReasonInitialSyncGateFailed, ready.Reason)

			formed := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionClusterFormed)
			require.NotNil(t, formed)
			assert.Equal(t, metav1.ConditionTrue, formed.Status)
			assert.Equal(t, valkeyv1.ReasonTopologyComplete, formed.Reason)

			slots := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionSlotsAssigned)
			require.NotNil(t, slots)
			assert.Equal(t, metav1.ConditionTrue, slots.Status)
			assert.Equal(t, valkeyv1.ReasonAllSlotsAssigned, slots.Reason)

			degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionDegraded)
			if tc.wantDegraded == "" {
				assert.Nil(t, degraded, tc.degradedComment)
			} else {
				require.NotNil(t, degraded, tc.degradedComment)
				assert.Equal(t, tc.wantDegraded, degraded.Reason)
			}
			for _, e := range drainEvents(recorder) {
				assert.NotContains(t, e, "ClusterReady")
			}
		})
	}
}

// When SplitClusterBlocked or RebalanceFailed clears on a pass that returns
// early (deferRoll, replica-sync wait, or handleScaleIn), rival-primary
// Degraded must be restored on the same pass rather than leaving Degraded
// absent for one reconcile.
func TestReconcileRestoresRivalDegradedOnEarlyReturn(t *testing.T) {
	ctx := context.Background()
	newScheme := func(t *testing.T) *runtime.Scheme {
		t.Helper()
		scheme := runtime.NewScheme()
		require.NoError(t, valkeyv1.AddToScheme(scheme))
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, appsv1.AddToScheme(scheme))
		require.NoError(t, policyv1.AddToScheme(scheme))
		return scheme
	}

	t.Run("deferRoll clears SplitClusterBlocked", func(t *testing.T) {
		scheme := newScheme(t)
		cluster := &valkeyv1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "split", Namespace: "ns", UID: "uid-split"},
			Spec: valkeyv1.ValkeyClusterSpec{
				Shards:           2,
				ReplicasPerShard: new(int32(1)),
				Image:            new("valkey/valkey:9.0.1"),
				WorkloadType:     new(valkeyv1.WorkloadTypeStatefulSet),
			},
		}
		setCondition(cluster, valkeyv1.ConditionDegraded, valkeyv1.ReasonSplitClusterBlocked, "from the previous pass", metav1.ConditionTrue)

		objects := make([]client.Object, 0, 5)
		objects = append(objects, cluster)
		for i, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.1.1", "10.0.1.2"} {
			node := buildClusterValkeyNode(cluster, i/2, i%2)
			if i == 2 {
				// Shard 1 primary still on 9.0.0 while its replica is already on
				// 9.0.1 but out of sync, so the walk defers shard 1's primary roll
				// via deferRoll after skipping tied shard 0.
				node.Spec.Image = "valkey/valkey:9.0.0"
			}
			node.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node))
			require.NoError(t, setDesiredWorkloadRevision(node))
			require.NoError(t, controllerutil.SetControllerReference(cluster, node, scheme))
			setNodeReady(node, true)
			node.Status.PodIP = ip
			objects = append(objects, node)
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
			WithStatusSubresource(&valkeyv1.ValkeyCluster{}, &valkeyv1.ValkeyNode{}).Build()
		pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
			return nil, errors.New("unexpected dial")
		})
		t.Cleanup(pool.Close)
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{
			Client:        cl,
			APIReader:     cl,
			Scheme:        scheme,
			Recorder:      events.NewFakeRecorder(64),
			ValkeyClients: NewClientProvider(cl, cl, pool),
			clusterStateFunc: func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
				replies := tiedPrimariesReplies("10.0.0.1", "10.0.0.2")
				r1 := replies["10.0.1.2"]
				r1.info = "role:slave\r\nmaster_link_status:down\r\n"
				replies["10.0.1.2"] = r1
				return scrapeWith(ctrl, replies, addressesEndingWith("10.0.0.1"))
			},
		}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		require.NoError(t, err)

		got := &valkeyv1.ValkeyCluster{}
		require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(cluster), got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, valkeyv1.ReasonUpdatingNodes, ready.Reason, "should return early via deferRoll")
		assert.Contains(t, ready.Message, "no synced replica", "should carry deferRoll's reason")
		degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionDegraded)
		require.NotNil(t, degraded, "deferRoll clearing SplitClusterBlocked must restore SlotOwnershipConflict on the same pass")
		assert.Equal(t, valkeyv1.ReasonSlotOwnershipConflict, degraded.Reason)
	})

	t.Run("reconcileSplitPartitionsWithRival clears SplitClusterBlocked before replica-sync early return", func(t *testing.T) {
		scheme := newScheme(t)
		cluster := &valkeyv1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "split", Namespace: "ns", UID: "uid-split"},
			Spec: valkeyv1.ValkeyClusterSpec{
				Shards:           2,
				ReplicasPerShard: new(int32(1)),
				Image:            new("valkey/valkey:9.0.0"),
				WorkloadType:     new(valkeyv1.WorkloadTypeStatefulSet),
			},
		}
		setCondition(cluster, valkeyv1.ConditionDegraded, valkeyv1.ReasonSplitClusterBlocked, "from the previous pass", metav1.ConditionTrue)
		setCondition(cluster, valkeyv1.ConditionClusterFormed, valkeyv1.ReasonMissingReplicas, "Waiting for replicas", metav1.ConditionFalse)
		setCondition(cluster, valkeyv1.ConditionSlotsAssigned, valkeyv1.ReasonSlotsUnassigned, "Waiting for slots to be assigned", metav1.ConditionFalse)

		objects := make([]client.Object, 0, 5)
		objects = append(objects, cluster)
		for i, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.1.1", "10.0.1.2"} {
			node := buildClusterValkeyNode(cluster, i/2, i%2)
			node.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node))
			require.NoError(t, setDesiredWorkloadRevision(node))
			require.NoError(t, controllerutil.SetControllerReference(cluster, node, scheme))
			setNodeReady(node, true)
			node.Status.PodIP = ip
			objects = append(objects, node)
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
			WithStatusSubresource(&valkeyv1.ValkeyCluster{}, &valkeyv1.ValkeyNode{}).Build()
		pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
			return nil, errors.New("unexpected dial")
		})
		t.Cleanup(pool.Close)
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{
			Client:        cl,
			APIReader:     cl,
			Scheme:        scheme,
			Recorder:      events.NewFakeRecorder(64),
			ValkeyClients: NewClientProvider(cl, cl, pool),
			clusterStateFunc: func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
				replies := tiedPrimariesReplies("10.0.0.1", "10.0.0.2")
				r1 := replies["10.0.1.2"]
				r1.info = "role:slave\r\nmaster_link_status:down\r\n"
				replies["10.0.1.2"] = r1
				return scrapeWith(ctrl, replies, addressesEndingWith("10.0.0.1"))
			},
		}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		require.NoError(t, err)

		got := &valkeyv1.ValkeyCluster{}
		require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(cluster), got))
		ready := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, valkeyv1.ReasonReconciling, ready.Reason, "should return early waiting for replica sync")
		degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionDegraded)
		require.NotNil(t, degraded, "clearing SplitClusterBlocked must restore SlotOwnershipConflict before early return")
		assert.Equal(t, valkeyv1.ReasonSlotOwnershipConflict, degraded.Reason)
		formed := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionClusterFormed)
		require.NotNil(t, formed)
		assert.Equal(t, metav1.ConditionTrue, formed.Status)
		slots := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionSlotsAssigned)
		require.NotNil(t, slots)
		assert.Equal(t, metav1.ConditionTrue, slots.Status)
	})

	t.Run("handleScaleIn clears RebalanceFailed when blocked by tied shard", func(t *testing.T) {
		scheme := newScheme(t)
		cluster := &valkeyv1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "split", Namespace: "ns", UID: "uid-split"},
			Spec: valkeyv1.ValkeyClusterSpec{
				Shards:           1,
				ReplicasPerShard: new(int32(1)),
				Image:            new("valkey/valkey:9.0.0"),
				WorkloadType:     new(valkeyv1.WorkloadTypeStatefulSet),
			},
		}
		setCondition(cluster, valkeyv1.ConditionDegraded, valkeyv1.ReasonRebalanceFailed, "previous drain failed", metav1.ConditionTrue)

		objects := make([]client.Object, 0, 5)
		objects = append(objects, cluster)
		for i, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.1.1", "10.0.1.2"} {
			node := buildClusterValkeyNode(cluster, i/2, i%2)
			node.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node))
			require.NoError(t, setDesiredWorkloadRevision(node))
			require.NoError(t, controllerutil.SetControllerReference(cluster, node, scheme))
			setNodeReady(node, true)
			node.Status.PodIP = ip
			objects = append(objects, node)
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
			WithStatusSubresource(&valkeyv1.ValkeyCluster{}, &valkeyv1.ValkeyNode{}).Build()
		pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
			return nil, errors.New("unexpected dial")
		})
		t.Cleanup(pool.Close)
		ctrl := gomock.NewController(t)
		r := &ValkeyClusterReconciler{
			Client:        cl,
			APIReader:     cl,
			Scheme:        scheme,
			Recorder:      events.NewFakeRecorder(64),
			ValkeyClients: NewClientProvider(cl, cl, pool),
			clusterStateFunc: func(context.Context, *valkeyv1.ValkeyNodeList) *valkey.ClusterState {
				return scrapeWith(ctrl, tiedPrimariesReplies("10.0.0.1", "10.0.0.2"), addressesEndingWith("10.0.0.1"))
			},
		}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		require.NoError(t, err)

		got := &valkeyv1.ValkeyCluster{}
		require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(cluster), got))
		progressing := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionProgressing)
		require.NotNil(t, progressing)
		assert.Equal(t, valkeyv1.ReasonScaleInBlocked, progressing.Reason, "should return early via handleScaleIn")
		degraded := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ConditionDegraded)
		require.NotNil(t, degraded, "handleScaleIn clearing RebalanceFailed must restore SlotOwnershipConflict on the same pass")
		assert.Equal(t, valkeyv1.ReasonSlotOwnershipConflict, degraded.Reason)
	})
}
