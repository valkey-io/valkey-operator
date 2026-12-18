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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vmock "github.com/valkey-io/valkey-go/mock"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/events"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// relatedRecorder records each event's related object. The events broadcaster
// keys a series on it and ignores the note, and events.FakeRecorder drops it.
type relatedRecorder struct {
	related []runtime.Object
	actions []string
}

func (r *relatedRecorder) Eventf(_, related runtime.Object, _, _, action, _ string, _ ...any) {
	r.related = append(r.related, related)
	r.actions = append(r.actions, action)
}

func nodeWithIP(name, ip string) valkeyiov1alpha1.ValkeyNode {
	n := valkeyiov1alpha1.ValkeyNode{ObjectMeta: metav1.ObjectMeta{Name: name}}
	n.Status.PodIP = ip
	return n
}

func TestValkeyNodeForAddress(t *testing.T) {
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		nodeWithIP("c-0-0", "10.0.0.1"), nodeWithIP("c-1-0", "10.0.0.2"), nodeWithIP("c-2-0", ""),
	}}
	got, ok := valkeyNodeForAddress(nodes, "10.0.0.2").(*valkeyiov1alpha1.ValkeyNode)
	require.True(t, ok)
	assert.Equal(t, "c-1-0", got.Name)
	// A miss must be an untyped nil. A nil *ValkeyNode inside the interface
	// passes the recorder's related != nil check and panics in GetReference.
	for name, got := range map[string]runtime.Object{
		"unknown IP":    valkeyNodeForAddress(nodes, "10.0.0.9"),
		"empty address": valkeyNodeForAddress(nodes, ""),
		"nil list":      valkeyNodeForAddress(nil, "10.0.0.1"),
	} {
		assert.True(t, got == nil, "%s: want an untyped nil, got %#v", name, got)
	}
}

// TestRelatedNilDoesNotPanicRealRecorder sends events through client-go's real
// recorder, which the fakes do not, with a related object that misses.
func TestRelatedNilDoesNotPanicRealRecorder(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	broadcaster := events.NewBroadcaster(&events.EventSinkImpl{Interface: kubefake.NewClientset().EventsV1()})
	defer broadcaster.Shutdown()
	recorder := broadcaster.NewRecorder(scheme, "test")

	cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"}}
	require.NotPanics(t, func() {
		recorder.Eventf(cluster, valkeyNodeForAddress(nil, "10.0.0.1"), "Normal", "Reason", "Action", "note")
	})
}

// TestRebalanceGossipWaitEventNamesWaitingNode: the wait names a different
// node from pass to pass, so each must get its own event series.
func TestRebalanceGossipWaitEventNamesWaitingNode(t *testing.T) {
	server := newMigrationStateServer(t, func() [][]string { return nil })
	src, dst := rebalanceFixture(t, server)
	knowDestination(src) // the destination is the node still waiting
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		nodeWithIP("c-0-0", src.Nodes[0].Address), nodeWithIP("c-1-0", "10.0.0.2"),
	}}

	recorder := &relatedRecorder{}
	r := &ValkeyClusterReconciler{Recorder: recorder}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 2

	_, err := r.rebalanceSlots(context.Background(), cluster, nodes, []*valkey.ShardState{src, dst})
	require.NoError(t, err)
	require.Len(t, recorder.related, 1)
	got, ok := recorder.related[0].(*valkeyiov1alpha1.ValkeyNode)
	require.True(t, ok, "related must be the waiting ValkeyNode, got %T", recorder.related[0])
	assert.Equal(t, "c-1-0", got.Name)
}

// TestClusterMeetFailedEventNamesNodeRunningMeet: two failed MEETs name
// different node pairs, so each must go to the series of the node that ran it.
func TestClusterMeetFailedEventNamesNodeRunningMeet(t *testing.T) {
	ctrl := gomock.NewController(t)
	targetClient := vmock.NewClient(ctrl)
	isolatedClient := vmock.NewClient(ctrl)
	target := &valkey.NodeState{Id: "t", Address: "10.0.0.1", Port: 6379, Flags: valkey.FlagMaster, Client: targetClient,
		ClusterInfo: map[string]string{"cluster_known_nodes": "3"}}
	target.SetClusterNodesForTesting("t 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
		"x 10.0.0.9:6379@16379 master - 0 0 2 connected\n")
	isolated := isolatedNodeState("i", "10.0.0.2", isolatedClient)
	state := &valkey.ClusterState{
		Shards:       []*valkey.ShardState{{Id: "s", PrimaryId: "t", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}}, Nodes: []*valkey.NodeState{target}}},
		PendingNodes: []*valkey.NodeState{isolated},
	}
	isolatedClient.EXPECT().Do(gomock.Any(), vmock.Match("CLUSTER", "MEET", "10.0.0.1", "6379")).
		Return(vmock.Result(vmock.ValkeyError("ERR boom")))
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		nodeWithIP("c-0-0", "10.0.0.1"), nodeWithIP("c-1-0", "10.0.0.2"),
	}}

	recorder := &relatedRecorder{}
	r := &ValkeyClusterReconciler{Recorder: recorder}
	_, err := r.meetIsolatedNodes(context.Background(), &valkeyiov1alpha1.ValkeyCluster{}, nodes, state)
	require.Error(t, err)
	require.Len(t, recorder.related, 1)
	got, ok := recorder.related[0].(*valkeyiov1alpha1.ValkeyNode)
	require.True(t, ok, "related must be the ValkeyNode that ran the MEET, got %T", recorder.related[0])
	assert.Equal(t, "c-1-0", got.Name)
}

// TestRebalanceOwnershipWaitHasOwnAction: both gossip waits relate to the
// destination when the destination is the node that does not know the source,
// so only a distinct action keeps the ownership wait out of the "learn node"
// series.
func TestRebalanceOwnershipWaitHasOwnAction(t *testing.T) {
	server := newMigrationStateServer(t, func() [][]string { return nil })
	src, dst := rebalanceFixture(t, server)
	knowDestination(src)
	knowSourceWithoutSlots(dst) // both know each other; the destination has not seen the slots

	recorder := &relatedRecorder{}
	r := &ValkeyClusterReconciler{Recorder: recorder}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 2

	_, err := r.rebalanceSlots(context.Background(), cluster, nil, []*valkey.ShardState{src, dst})
	require.NoError(t, err)
	require.Equal(t, []string{"AwaitSlotOwnership"}, recorder.actions)
}
