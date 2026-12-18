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
	"strconv"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// memberIndex matches Valkey cluster members to ValkeyNodes. A recorded
// Status.ClusterNodeID always wins; Status.PodIP keys only ValkeyNodes with no
// recorded ID. A key held by two ValkeyNodes resolves to neither, and a pod IP
// counts as held by every ValkeyNode that shows it, recorded or not.
type memberIndex struct {
	state *valkey.ClusterState
	nodes *valkeyiov1alpha1.ValkeyNodeList

	byID      map[string]*valkeyiov1alpha1.ValkeyNode
	byIP      map[string]*valkeyiov1alpha1.ValkeyNode
	nodeViews map[string]valkey.NodeView
}

// newMemberIndex builds the index over nodes.Items, which must not change
// afterwards: the lookup maps point into it.
func newMemberIndex(state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) *memberIndex {
	x := &memberIndex{state: state, nodes: nodes}
	x.byID = uniqueIndex(nodes, func(n *valkeyiov1alpha1.ValkeyNode) string {
		return n.Status.ClusterNodeID
	})
	// Duplicates are found over every pod IP before recorded nodes' entries
	// are dropped, so an IP a recorded node also shows resolves to nothing.
	x.byIP = uniqueIndex(nodes, func(n *valkeyiov1alpha1.ValkeyNode) string {
		return n.Status.PodIP
	})
	for ip, n := range x.byIP {
		if n.Status.ClusterNodeID != "" {
			delete(x.byIP, ip)
		}
	}
	return x
}

// uniqueIndex maps each non-empty key to its ValkeyNode, dropping keys that
// more than one ValkeyNode produces.
func uniqueIndex(nodes *valkeyiov1alpha1.ValkeyNodeList, key func(*valkeyiov1alpha1.ValkeyNode) string) map[string]*valkeyiov1alpha1.ValkeyNode {
	out := make(map[string]*valkeyiov1alpha1.ValkeyNode)
	dup := make(map[string]bool)
	for i := range nodes.Items {
		n := &nodes.Items[i]
		k := key(n)
		if k == "" {
			continue
		}
		if _, seen := out[k]; seen {
			dup[k] = true
			continue
		}
		out[k] = n
	}
	for k := range dup {
		delete(out, k)
	}
	return out
}

// nodeFor returns the ValkeyNode for member m: by recorded node ID, else by
// pod IP among ValkeyNodes with no recorded ID.
func (x *memberIndex) nodeFor(m *valkey.NodeState) *valkeyiov1alpha1.ValkeyNode {
	if n, ok := x.byID[m.Id]; ok {
		return n
	}
	return x.byIP[m.Address]
}

// nodeForID returns the ValkeyNode that records id, or nil.
func (x *memberIndex) nodeForID(id string) *valkeyiov1alpha1.ValkeyNode {
	return x.byID[id]
}

// idOf returns the cluster node ID of n: the recorded one, else the ID of the
// scraped member that resolves to n by pod IP, else "".
func (x *memberIndex) idOf(n *valkeyiov1alpha1.ValkeyNode) string {
	if n.Status.ClusterNodeID != "" {
		return n.Status.ClusterNodeID
	}
	if x.state == nil || n.Status.PodIP == "" {
		return ""
	}
	for _, m := range x.state.AllNodes() {
		if m.Address == n.Status.PodIP && x.nodeFor(m) == n {
			return m.Id
		}
	}
	return ""
}

// memberOf returns the scraped member whose ID is idOf(n), or nil.
func (x *memberIndex) memberOf(n *valkeyiov1alpha1.ValkeyNode) *valkey.NodeState {
	id := x.idOf(n)
	if x.state == nil || id == "" {
		return nil
	}
	return x.state.FindNodeById(id)
}

// roleAndShard reads the labels of the ValkeyNode for m: node-index 0 is the
// primary, 1+ are replicas. It returns ("", -1) when there is no match or the
// labels are missing or invalid.
func (x *memberIndex) roleAndShard(m *valkey.NodeState) (string, int) {
	nodeIndex := x.nodeIndexOf(m)
	if nodeIndex < 0 {
		return "", -1
	}
	shardIndex, err := strconv.Atoi(x.nodeFor(m).Labels[LabelShardIndex])
	if err != nil {
		return "", -1
	}
	if nodeIndex == 0 {
		return RolePrimary, shardIndex
	}
	return RoleReplica, shardIndex
}

// nodeIndexOf returns the node-index label of the ValkeyNode for m, or -1
// when there is no match or the label is missing, invalid or negative.
func (x *memberIndex) nodeIndexOf(m *valkey.NodeState) int {
	n := x.nodeFor(m)
	if n == nil {
		return -1
	}
	i, err := strconv.Atoi(n.Labels[LabelNodeIndex])
	if err != nil || i < 0 {
		return -1
	}
	return i
}

// views returns state.NodeViews(), computed once. It is empty without state.
func (x *memberIndex) views() map[string]valkey.NodeView {
	if x.nodeViews == nil {
		if x.state == nil {
			x.nodeViews = map[string]valkey.NodeView{}
		} else {
			x.nodeViews = x.state.NodeViews()
		}
	}
	return x.nodeViews
}

// shardNodes returns the ValkeyNodes whose shard-index label is shardIndex.
func (x *memberIndex) shardNodes(shardIndex int) []*valkeyiov1alpha1.ValkeyNode {
	si := strconv.Itoa(shardIndex)
	var out []*valkeyiov1alpha1.ValkeyNode
	for i := range x.nodes.Items {
		if x.nodes.Items[i].Labels[LabelShardIndex] == si {
			out = append(out, &x.nodes.Items[i])
		}
	}
	return out
}
