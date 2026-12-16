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
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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
