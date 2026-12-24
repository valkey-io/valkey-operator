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
	// Its own CLUSTER NODES line carries the same epoch as CLUSTER INFO.
	old.clusterNodes = strings.Replace(old.clusterNodes, " 2 connected 0-8191", " 7 connected 0-8191", 1)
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
	// A reply starting with "-" is an error reply.
	blob := func(s string) vclient.ValkeyResult {
		if msg, ok := strings.CutPrefix(s, "-"); ok {
			return vmock.Result(vmock.ValkeyError(msg))
		}
		return vmock.Result(vmock.ValkeyBlobString(s))
	}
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

// A claimant whose CLUSTER MYSHARDID or CLUSTER INFO fails is dropped from the
// scrape. It still claims the slots, so the tie must hold until both are read.
func TestTieHoldsWhileAClaimantIsDroppedFromTheScrape(t *testing.T) {
	commands := map[string]func(*nodeReplies){
		"CLUSTER MYSHARDID": func(r *nodeReplies) { r.shardID = "-NOPERM no permissions" },
		"CLUSTER INFO":      func(r *nodeReplies) { r.clusterInfo = "-NOPERM no permissions" },
	}
	for command, fail := range commands {
		for _, isolatedIndex := range []int{0, 1} {
			isolated := []string{"10.0.0.1", "10.0.0.2"}[isolatedIndex]
			promoted := otherShard0Address(isolated)
			for name, dropped := range map[string]string{"isolated": isolated, "promoted": promoted} {
				t.Run(fmt.Sprintf("%s fails on the %s claimant, isolated at node-index %d", command, name, isolatedIndex), func(t *testing.T) {
					failovers, restore := stubFailoverCounter()
					t.Cleanup(restore)
					r, nodes := splitFixture(t, 0)
					cluster := splitCluster(2, 0)
					replies := tiedPrimariesReplies(isolated, promoted)
					reply := replies[dropped]
					fail(&reply)
					replies[dropped] = reply

					state := scrapeWith(gomock.NewController(t), replies, addressesEndingWith(isolated))

					assert.ErrorIs(t, shardRollSkip(state, 0, 2, nodes), errSlotOwnershipConflict)
					reason, message := r.reportRivalPrimaries(context.Background(), cluster, state, nodes)
					assert.Equal(t, valkeyv1.ReasonSlotOwnershipConflict, reason)
					full := scrapeWith(gomock.NewController(t), tiedPrimariesReplies(isolated, promoted), addressesEndingWith(isolated))
					_, want := rivalPrimaries(full, nodes)
					assert.Equal(t, want, message)

					_, deferred, _, err := r.deleteExcessValkeyNodes(context.Background(), cluster, state, nodes)
					require.NoError(t, err)
					assert.True(t, deferred)
					for _, node := range []string{"split-0-0", "split-0-1"} {
						assert.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: node, Namespace: "ns"}, &valkeyv1.ValkeyNode{}))
					}
					assert.Zero(t, *failovers)

					// The mock clients expect only the scrape, so a drain command fails the test.
					drained, err := r.drainExcessShards(context.Background(), splitCluster(1, 0), state, nodes)
					require.NoError(t, err)
					assert.False(t, drained)
				})
			}
		}
	}
}

// A dropped node with a lower config epoch is a stale claim, not a tie: it
// must not hold the roll. Nor does one that claims other slots.
func TestDroppedStaleClaimantDoesNotTie(t *testing.T) {
	_, nodes := splitFixture(t, 0)
	replies := rivalPrimariesReplies("10.0.0.1", "10.0.0.2")
	old := replies["10.0.0.1"]
	old.clusterInfo = "-NOPERM no permissions"
	replies["10.0.0.1"] = old
	// Shard 1's primary at shard 0's epoch claims other slots.
	other := replies["10.0.1.1"]
	other.clusterInfo = "-NOPERM no permissions"
	other.clusterNodes = strings.Replace(other.clusterNodes, " 3 connected 8192-16383", " 7 connected 8192-16383", 1)
	replies["10.0.1.1"] = other

	state := scrapeWith(gomock.NewController(t), replies, addressesEndingWith("10.0.0.1"))

	assert.NoError(t, shardRollSkip(state, 0, 2, nodes))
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
			assert.Contains(t, drainEvents(recorder), "Warning "+tc.reason+" "+degraded.Message)
		})
	}
}
