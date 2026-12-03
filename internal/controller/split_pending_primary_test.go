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
	"slices"
	"strconv"
	"strings"
	"testing"

	vclient "github.com/valkey-io/valkey-go"
	vmock "github.com/valkey-io/valkey-go/mock"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// Peer tables for the scale-out primary "new" in splitPendingPrimaryFixture.
const (
	// Its MEET target, "dead" at 10.0.0.7, was deleted with its shard before
	// gossip spread. "new" can only flag it fail?: with no slots and no live
	// peer, it cannot promote that to fail.
	deadMeetTarget = "dead 10.0.0.7:6379@16379 master,fail? - 0 0 0 connected\n"
	// Its MEET target, "stray" at 10.0.0.8, is alive but not a cluster member.
	strayMeetTarget = "stray 10.0.0.8:6379@16379 master - 0 0 0 connected\n"
	// "new" joined: it knows both members and they list it.
	joinedPeers = "abc 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n" +
		"ghi 10.0.0.2:6379@16379 master - 0 0 2 connected 8192-12287\n"
)

// splitPendingPrimaryFixture scrapes a cluster of two primaries that lost a
// third shard's slots (12288-16383), and a scale-out primary "new" whose
// table lists itself and peers. The members list "new" only when
// knownByMembers is set. With withUnlisted, a second scale-out primary
// "unlisted" knows only the live stray, and no member lists it. commands
// records every non-scrape command per address.
func splitPendingPrimaryFixture(t *testing.T, peers string, knownByMembers, withUnlisted bool) (*valkey.ClusterState, *valkeyiov1alpha1.ValkeyNodeList, map[string][]string) {
	t.Helper()
	ctrl := gomock.NewController(t)
	commands := map[string][]string{}
	blob := func(s string) vclient.ValkeyResult { return vmock.Result(vmock.ValkeyBlobString(s)) }
	node := func(address, id, shardID, clusterInfo, table string) vclient.Client {
		c := vmock.NewClient(ctrl)
		c.EXPECT().
			DoMulti(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return([]vclient.ValkeyResult{blob(id), blob(shardID), blob("role:master\r\n"), blob(clusterInfo), blob(table)}).
			AnyTimes()
		c.EXPECT().Do(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, cmd vclient.Completed) vclient.ValkeyResult {
				commands[address] = append(commands[address], strings.Join(cmd.Commands(), " "))
				return vmock.Result(vmock.ValkeyString("OK"))
			}).AnyTimes()
		return c
	}
	members := "abc 10.0.0.1:6379@16379 master - 0 0 1 connected 0-8191\n" +
		"ghi 10.0.0.2:6379@16379 master - 0 0 2 connected 8192-12287\n"
	memberInfo := "cluster_known_nodes:2\r\ncluster_size:2\r\ncluster_current_epoch:2\r\n"
	if knownByMembers {
		members += "new 10.0.0.9:6379@16379 master - 0 0 0 connected\n"
		memberInfo = "cluster_known_nodes:3\r\ncluster_size:2\r\ncluster_current_epoch:2\r\n"
	}
	newInfo := "cluster_known_nodes:" + strconv.Itoa(1+strings.Count(peers, "\n")) +
		"\r\ncluster_size:0\r\ncluster_current_epoch:0\r\n"
	clients := map[string]vclient.Client{
		"10.0.0.1:6379": node("10.0.0.1:6379", "abc", "shard-a", memberInfo,
			strings.Replace(members, "abc 10.0.0.1:6379@16379 master", "abc 10.0.0.1:6379@16379 myself,master", 1)),
		"10.0.0.2:6379": node("10.0.0.2:6379", "ghi", "shard-b", memberInfo,
			strings.Replace(members, "ghi 10.0.0.2:6379@16379 master", "ghi 10.0.0.2:6379@16379 myself,master", 1)),
		// The scale-out primary of shard 2.
		"10.0.0.9:6379": node("10.0.0.9:6379", "new", "shard-n", newInfo,
			"new 10.0.0.9:6379@16379 myself,master - 0 0 0 connected\n"+peers),
	}
	addresses := []string{"10.0.0.1", "10.0.0.2", "10.0.0.9"}
	if withUnlisted {
		// The scale-out primary of shard 3.
		clients["10.0.0.10:6379"] = node("10.0.0.10:6379", "unlisted", "shard-u",
			"cluster_known_nodes:2\r\ncluster_size:0\r\ncluster_current_epoch:0\r\n",
			"unlisted 10.0.0.10:6379@16379 myself,master - 0 0 0 connected\n"+strayMeetTarget)
		addresses = append(addresses, "10.0.0.10")
	}
	dial := func(_ context.Context, address string) (vclient.Client, error) { return clients[address], nil }
	state := valkey.GetClusterState(context.Background(), addresses, 6379, dial)

	valkeyNode := func(ip string, shard int) valkeyiov1alpha1.ValkeyNode {
		return valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{LabelShardIndex: strconv.Itoa(shard), LabelNodeIndex: "0"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: ip},
		}
	}
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		valkeyNode("10.0.0.1", 0), valkeyNode("10.0.0.2", 1), valkeyNode("10.0.0.9", 2),
	}}
	wantPending := 1
	if withUnlisted {
		nodes.Items = append(nodes.Items, valkeyNode("10.0.0.10", 3))
		wantPending = 2
	}
	if len(state.PendingNodes) != wantPending || state.PendingNodes[0].Id != "new" {
		t.Fatalf("pending nodes = %v, want %d scale-out primaries, \"new\" first", state.PendingNodes, wantPending)
	}
	return state, nodes, commands
}

func meetPendingPrimary(t *testing.T, peers string, knownByMembers bool) (int, map[string][]string) {
	t.Helper()
	state, _, commands := splitPendingPrimaryFixture(t, peers, knownByMembers, false)
	cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 3}}
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10)}
	met, err := r.meetIsolatedNodes(context.Background(), cluster, state)
	if err != nil {
		t.Fatal(err)
	}
	return met, commands
}

func assignPendingPrimary(t *testing.T, peers string, knownByMembers bool) (int, map[string][]string) {
	t.Helper()
	state, nodes, commands := splitPendingPrimaryFixture(t, peers, knownByMembers, false)
	cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 3}}
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10)}
	assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
	if err != nil {
		t.Fatal(err)
	}
	return assigned, commands
}

func sentMeet(commands map[string][]string) bool {
	return slices.ContainsFunc(commands["10.0.0.9:6379"], func(c string) bool { return strings.HasPrefix(c, "CLUSTER MEET") })
}

// A pending primary whose every known peer is failing (fail or fail?) is cut
// off from the cluster as much as one that knows no peer, so it is
// introduced again.
func TestMeetIntroducesPendingPrimaryWhosePeersAllFail(t *testing.T) {
	if met, commands := meetPendingPrimary(t, deadMeetTarget, false); met != 1 || !sentMeet(commands) {
		t.Fatalf("met %d nodes, commands %v; want the cut-off primary MEETed to the cluster", met, commands)
	}
}

// Slots given to a primary outside the cluster are owned in a cluster of its
// own, and the scale-out then waits forever for the two to know each other.
func TestAssignSlotsSkipsPendingPrimaryWhosePeersAllFail(t *testing.T) {
	if assigned, commands := assignPendingPrimary(t, deadMeetTarget, false); assigned != 0 {
		t.Fatalf("assigned slots to %d primaries (%v); want none to a primary cut off from the cluster", assigned, commands)
	}
}

// A primary MEETed to a live node outside the cluster is left alone: a MEET
// would pull that node, and any cluster it belongs to, into this one.
func TestMeetLeavesPendingPrimaryWithALivePeer(t *testing.T) {
	if met, commands := meetPendingPrimary(t, strayMeetTarget, false); met != 0 || sentMeet(commands) {
		t.Fatalf("met %d nodes, commands %v; want no MEET for a primary with a live peer", met, commands)
	}
}

// Membership runs both ways: no member lists a primary MEETed to a node
// outside the cluster, so it gets no slots.
func TestAssignSlotsSkipsPendingPrimaryNoMemberKnows(t *testing.T) {
	if assigned, commands := assignPendingPrimary(t, strayMeetTarget, false); assigned != 0 {
		t.Fatalf("assigned slots to %d primaries (%v); want none to a primary no member lists", assigned, commands)
	}
}

// A primary that knows the members and that they list has joined: it gets
// the unowned slots and no further MEET.
func TestAssignSlotsToPendingPrimaryTheMembersKnow(t *testing.T) {
	if met, commands := meetPendingPrimary(t, joinedPeers, true); met != 0 || sentMeet(commands) {
		t.Fatalf("met %d nodes, commands %v; want no MEET for a joined primary", met, commands)
	}
	assigned, commands := assignPendingPrimary(t, joinedPeers, true)
	if assigned != 1 || !slices.Contains(commands["10.0.0.9:6379"], "CLUSTER ADDSLOTSRANGE 12288 16383") {
		t.Fatalf("assigned slots to %d primaries (%v); want 12288-16383 on the joined primary", assigned, commands)
	}
}

// Primaries the cluster does not know are dropped before the slots are
// divided, so the joined primary gets every unowned slot rather than a share
// left unowned.
func TestAssignSlotsGivesEveryUnownedSlotToTheKnownPrimary(t *testing.T) {
	state, nodes, commands := splitPendingPrimaryFixture(t, joinedPeers, true, true)
	cluster := &valkeyiov1alpha1.ValkeyCluster{Spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 4}}
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(10)}
	assigned, err := r.assignSlotsToPendingPrimaries(context.Background(), cluster, state, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if assigned != 1 || !slices.Equal(commands["10.0.0.9:6379"], []string{"CLUSTER ADDSLOTSRANGE 12288 16383"}) ||
		len(commands["10.0.0.10:6379"]) != 0 {
		t.Fatalf("assigned slots to %d primaries (%v); want 12288-16383 on the joined primary and none on the one no member lists", assigned, commands)
	}
}
