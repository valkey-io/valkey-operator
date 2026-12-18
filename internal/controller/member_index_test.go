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

	"github.com/stretchr/testify/assert"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

func TestMemberIndexRecordedIDWinsOverPodIP(t *testing.T) {
	// c-0-0 records "x0" and has a stale pod IP equal to shard 1's primary.
	stale, owner := primaryNode(0), primaryNode(1)
	stale.Status.ClusterNodeID, stale.Status.PodIP = "x0", "10.0.0.1"
	owner.Status.ClusterNodeID = "p1"
	state := &valkey.ClusterState{Shards: []*valkey.ShardState{primaryShard(1, valkey.SlotsRange{Start: 0, End: 16383})}}
	idx := newMemberIndex(state, nodeList(stale, owner))
	assert.Equal(t, "c-1-0", idx.nodeFor(state.Shards[0].Nodes[0]).Name)
	role, shard := idx.roleAndShard(state.Shards[0].Nodes[0])
	assert.Equal(t, RolePrimary, role)
	assert.Equal(t, 1, shard)
	assert.Equal(t, "x0", idx.idOf(&idx.nodes.Items[0]))
}

func TestMemberIndexResolvesByPodIPWithoutRecords(t *testing.T) {
	state := &valkey.ClusterState{Shards: []*valkey.ShardState{primaryShard(0, valkey.SlotsRange{Start: 0, End: 16383})}}
	idx := newMemberIndex(state, nodeList(primaryNode(0), replicaNode(0)))
	assert.Equal(t, "c-0-0", idx.nodeFor(state.Shards[0].Nodes[0]).Name)
	assert.Equal(t, "p0", idx.idOf(&idx.nodes.Items[0]))
	assert.Equal(t, "", idx.idOf(&idx.nodes.Items[1])) // 10.0.1.0 is not scraped
}

func TestMemberIndexWipeWindowResolvesToNothing(t *testing.T) {
	// The node records "old"; its pod now answers as "new".
	wiped := primaryNode(3)
	wiped.Status.ClusterNodeID = "old"
	m := scrapedNode("new", "10.0.0.3", "myself,master", "-")
	idx := newMemberIndex(&valkey.ClusterState{PendingNodes: []*valkey.NodeState{m}}, nodeList(wiped))
	assert.Nil(t, idx.nodeFor(m))
	assert.Equal(t, "old", idx.idOf(&idx.nodes.Items[0]))
}

func TestMemberIndexMixedRecords(t *testing.T) {
	// c-0-0 records p0; c-0-1 has no record and resolves by IP.
	recorded, unrecorded := primaryNode(0), replicaNode(0)
	recorded.Status.ClusterNodeID = "p0"
	p0 := scrapedNode("p0", "10.0.0.0", "myself,master", "-")
	r0 := scrapedNode("r0", "10.0.1.0", "slave p0", "p0")
	zz := scrapedNode("zz", "10.0.0.0", "myself,master", "-")
	state := &valkey.ClusterState{
		Shards:       []*valkey.ShardState{{Id: "s0", PrimaryId: "p0", Nodes: []*valkey.NodeState{p0, r0}}},
		PendingNodes: []*valkey.NodeState{zz},
	}
	idx := newMemberIndex(state, nodeList(recorded, unrecorded))
	assert.Equal(t, "c-0-0", idx.nodeFor(p0).Name)
	assert.Equal(t, "c-0-1", idx.nodeFor(r0).Name)
	assert.Nil(t, idx.nodeFor(zz))
}

func TestMemberIndexDuplicateIDResolvesToNeither(t *testing.T) {
	a, b := primaryNode(0), primaryNode(1)
	a.Status.ClusterNodeID, b.Status.ClusterNodeID = "dup", "dup"
	m := scrapedNode("dup", "10.0.0.7", "myself,master", "-")
	idx := newMemberIndex(&valkey.ClusterState{PendingNodes: []*valkey.NodeState{m}}, nodeList(a, b))
	assert.Nil(t, idx.nodeFor(m))
	assert.Nil(t, idx.nodeForID("dup"))
}

func TestMemberIndexDuplicatePodIPResolvesToNeither(t *testing.T) {
	a, b := primaryNode(0), primaryNode(1)
	a.Status.PodIP, b.Status.PodIP = "10.0.0.9", "10.0.0.9"
	m := scrapedNode("m", "10.0.0.9", "myself,master", "-")
	idx := newMemberIndex(&valkey.ClusterState{PendingNodes: []*valkey.NodeState{m}}, nodeList(a, b))
	assert.Nil(t, idx.nodeFor(m))
}

func TestMemberIndexUnrecordedNodeDoesNotClaimRecordedNodesPodIP(t *testing.T) {
	// c-0-0 records "old" and its pod answers as "new"; c-1-1 has no record
	// and a stale copy of the same pod IP.
	a, b := primaryNode(0), replicaNode(1)
	a.Status.ClusterNodeID = "old"
	b.Status.PodIP = "10.0.0.0"
	m := scrapedNode("new", "10.0.0.0", "myself,master", "-")
	idx := newMemberIndex(&valkey.ClusterState{PendingNodes: []*valkey.NodeState{m}}, nodeList(a, b))
	assert.Nil(t, idx.nodeFor(m))
	role, shard := idx.roleAndShard(m)
	assert.Equal(t, "", role)
	assert.Equal(t, -1, shard)
	assert.Equal(t, "", idx.idOf(&idx.nodes.Items[1]))
}

func TestMemberIndexNilState(t *testing.T) {
	idx := newMemberIndex(nil, nodeList(primaryNode(0)))
	assert.Empty(t, idx.views())
	assert.Nil(t, idx.memberOf(&idx.nodes.Items[0]))
	assert.Equal(t, "", idx.idOf(&idx.nodes.Items[0]))
}

func TestMemberIndexLabelHelpers(t *testing.T) {
	idx := newMemberIndex(nil, nodeList(primaryNode(0), replicaNode(0), primaryNode(1)))
	assert.Len(t, idx.shardNodes(0), 2)
	assert.Empty(t, idx.shardNodes(5))
}
