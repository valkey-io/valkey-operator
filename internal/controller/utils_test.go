/*
Copyright 2025 Valkey Contributors.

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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestLabels(t *testing.T) {
	testLabels := map[string]string{
		"app": "user-label",
	}
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-resource",
			Namespace: "default",
			Labels:    testLabels,
		},
	}
	result := labels(cluster)
	if testLabels["app"] != result["app"] {
		t.Errorf("Expected %v, got %v", testLabels["app"], result["app"])
	}
	if result["app.kubernetes.io/name"] != appName {
		t.Errorf("Expected %v, got %v", appName, result["app.kubernetes.io/name"])
	}
	if result["app.kubernetes.io/instance"] != "test-resource" {
		t.Errorf("Expected %v, got %v", "test-resource", result["app.kubernetes.io/instance"])
	}
	result["app.kubernetes.io/component"] = "metrics"
	if result["app.kubernetes.io/component"] != "metrics" {
		t.Errorf("Expected %v, got %v", "metrics", result["app.kubernetes.io/component"])
	}
	result2 := labels(cluster)
	if result2["app.kubernetes.io/component"] != "valkey-cluster" {
		t.Errorf("Expected %v, got %v", "valkey-cluster", result2["app.kubernetes.io/component"])
	}
}

func TestAnnotations(t *testing.T) {
	testAnnotations := map[string]string{
		"app": "user-annotation",
	}
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-resource",
			Namespace:   "default",
			Annotations: testAnnotations,
		},
	}
	result := annotations(cluster)
	if testAnnotations["app"] != result["app"] {
		t.Errorf("Expected %v, got %v", testAnnotations["app"], result["app"])
	}
}

func TestConfigMapName(t *testing.T) {
	testMapName := "valkey-test-resource"
	result := GetSharedConfigMapName("test-resource")
	if result != testMapName {
		t.Errorf("Expected '%v', got '%v'", testMapName, result)
	}
}

func TestNodeRoleAndShard(t *testing.T) {
	nodes := &valkeyv1.ValkeyNodeList{
		Items: []valkeyv1.ValkeyNode{
			{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						LabelShardIndex: "0",
						LabelNodeIndex:  "0",
					},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.1"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						LabelShardIndex: "1",
						LabelNodeIndex:  "2",
					},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
			},
		},
	}

	role, shard := nodeRoleAndShard("10.0.0.1", nodes)
	assert.Equal(t, RolePrimary, role) // nodeIndex 0 = primary
	assert.Equal(t, 0, shard)

	role, shard = nodeRoleAndShard("10.0.0.2", nodes)
	assert.Equal(t, RoleReplica, role) // nodeIndex 2 = replica
	assert.Equal(t, 1, shard)

	role, shard = nodeRoleAndShard("10.0.0.99", nodes)
	assert.Equal(t, "", role)
	assert.Equal(t, -1, shard)
}

func TestReplicaFirstNodeOrder(t *testing.T) {
	nodes := &valkeyv1.ValkeyNodeList{
		Items: []valkeyv1.ValkeyNode{
			{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						LabelShardIndex: "0",
						LabelNodeIndex:  "0",
					},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.1"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						LabelShardIndex: "0",
						LabelNodeIndex:  "1",
					},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						LabelShardIndex: "0",
						LabelNodeIndex:  "2",
					},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.3"},
			},
		},
	}

	clusterStateWithPrimary := func(primaryID string) *valkey.ClusterState {
		return &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-0",
					PrimaryId: primaryID,
					Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.1", Id: "node-0"},
						{Address: "10.0.0.2", Id: "node-1"},
						{Address: "10.0.0.3", Id: "node-2"},
					},
				},
			},
		}
	}

	t.Run("nil clusterState returns descending order", func(t *testing.T) {
		order := replicaFirstNodeOrder(0, 3, nodes, nil)
		assert.Equal(t, []int{2, 1, 0}, order)
	})

	t.Run("primary at index 0 is placed last", func(t *testing.T) {
		order := replicaFirstNodeOrder(0, 3, nodes, clusterStateWithPrimary("node-0"))
		assert.Equal(t, []int{1, 2, 0}, order)
	})

	t.Run("primary at non-zero index is placed last (post-failover)", func(t *testing.T) {
		order := replicaFirstNodeOrder(0, 3, nodes, clusterStateWithPrimary("node-1"))
		assert.Equal(t, []int{0, 2, 1}, order)
	})

	t.Run("primary IP not in nodes list returns descending order", func(t *testing.T) {
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-0",
					PrimaryId: "node-x",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes: []*valkey.NodeState{
						{Address: "10.9.9.9", Id: "node-x"},
					},
				},
			},
		}
		order := replicaFirstNodeOrder(0, 3, nodes, state)
		assert.Equal(t, []int{2, 1, 0}, order)
	})

	t.Run("correct shard is used when multiple shards present", func(t *testing.T) {
		multiShardNodes := &valkeyv1.ValkeyNodeList{
			Items: []valkeyv1.ValkeyNode{
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							LabelShardIndex: "0",
							LabelNodeIndex:  "0",
						},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							LabelShardIndex: "0",
							LabelNodeIndex:  "1",
						},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							LabelShardIndex: "1",
							LabelNodeIndex:  "0",
						},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.1.0.1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							LabelShardIndex: "1",
							LabelNodeIndex:  "1",
						},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.1.0.2"},
				},
			},
		}
		// Shard 1's primary is at node-index 1 (post-failover on shard 1).
		// Shard 0's primary is at node-index 0 — but we're asking about shard 1,
		// so shard 0 nodes must not affect the result.
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-0",
					PrimaryId: "s0-node-0",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 8191}},
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.1", Id: "s0-node-0"},
						{Address: "10.0.0.2", Id: "s0-node-1"},
					},
				},
				{
					Id:        "shard-1",
					PrimaryId: "s1-node-1",
					Slots:     []valkey.SlotsRange{{Start: 8192, End: 16383}},
					Nodes: []*valkey.NodeState{
						{Address: "10.1.0.1", Id: "s1-node-0"},
						{Address: "10.1.0.2", Id: "s1-node-1"},
					},
				},
			},
		}
		// Querying shard 1 with nodesPerShard=2: node-index 1 is the primary,
		// so it is placed last → [0, 1].
		order := replicaFirstNodeOrder(1, 2, multiShardNodes, state)
		assert.Equal(t, []int{0, 1}, order)
	})
}

func TestPrimaryNodeIndexForShard(t *testing.T) {
	nodes := &valkeyv1.ValkeyNodeList{
		Items: []valkeyv1.ValkeyNode{
			{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.1"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.2"},
			},
		},
	}

	clusterStateWithPrimary := func(primaryID string) *valkey.ClusterState {
		return &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-0",
					PrimaryId: primaryID,
					Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes: []*valkey.NodeState{
						{Address: "10.0.0.1", Id: "node-0"},
						{Address: "10.0.0.2", Id: "node-1"},
					},
				},
			},
		}
	}

	t.Run("primary at index 0 returns 0", func(t *testing.T) {
		assert.Equal(t, 0, primaryNodeIndexForShard(0, 2, nodes, clusterStateWithPrimary("node-0")))
	})

	t.Run("primary at index 1 returns 1 (post-failover)", func(t *testing.T) {
		assert.Equal(t, 1, primaryNodeIndexForShard(0, 2, nodes, clusterStateWithPrimary("node-1")))
	})

	t.Run("nil clusterState returns -1", func(t *testing.T) {
		assert.Equal(t, -1, primaryNodeIndexForShard(0, 2, nodes, nil))
	})

	t.Run("shard not in topology returns -1", func(t *testing.T) {
		// clusterState has no shards with slots, so findShardPrimary returns ""
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{}}
		assert.Equal(t, -1, primaryNodeIndexForShard(0, 2, nodes, state))
	})

	t.Run("primary IP not in nodes list returns -1", func(t *testing.T) {
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        "shard-0",
					PrimaryId: "node-x",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes:     []*valkey.NodeState{{Address: "10.9.9.9", Id: "node-x"}},
				},
			},
		}
		assert.Equal(t, -1, primaryNodeIndexForShard(0, 2, nodes, state))
	})

	t.Run("primary index out of range returns -1", func(t *testing.T) {
		// nodesPerShard=1 but primary resolves to index 1 — out of range
		assert.Equal(t, -1, primaryNodeIndexForShard(0, 1, nodes, clusterStateWithPrimary("node-1")))
	})
}

func TestBuildClusterValkeyNodeLabels(t *testing.T) {
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mycluster",
			Namespace: "default",
			Labels: map[string]string{
				"custom-label": "custom-value",
				// Attempt to override a recommended label via the cluster; should be ignored.
				"app.kubernetes.io/name": "should-be-ignored",
			},
		},
	}

	node := buildClusterValkeyNode(cluster, 1, 2)

	// Recommended k8s labels.
	assert.Equal(t, appName, node.Labels["app.kubernetes.io/name"])
	assert.Equal(t, "mycluster", node.Labels["app.kubernetes.io/instance"])
	assert.Equal(t, "valkey-node", node.Labels["app.kubernetes.io/component"])
	assert.Equal(t, appName, node.Labels["app.kubernetes.io/part-of"])
	assert.Equal(t, "valkey-operator", node.Labels["app.kubernetes.io/managed-by"])

	// Operator-specific labels.
	assert.Equal(t, "mycluster", node.Labels[LabelCluster])
	assert.Equal(t, "1", node.Labels[LabelShardIndex])
	assert.Equal(t, "2", node.Labels[LabelNodeIndex])

	// User-defined labels are inherited from the parent cluster.
	assert.Equal(t, "custom-value", node.Labels["custom-label"])

	// Recommended labels cannot be overridden by user-defined cluster labels.
	assert.Equal(t, appName, node.Labels["app.kubernetes.io/name"])
}

func TestBuildClusterValkeyNodeImagePullSecrets(t *testing.T) {
	secrets := []corev1.LocalObjectReference{{Name: "registrycredential"}}
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec:       valkeyv1.ValkeyClusterSpec{ImagePullSecrets: secrets},
	}

	node := buildClusterValkeyNode(cluster, 0, 0)
	assert.Equal(t, secrets, node.Spec.ImagePullSecrets, "imagePullSecrets should propagate cluster -> node")

	// Absent on the cluster -> absent on the node.
	bare := buildClusterValkeyNode(&valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c2", Namespace: "default"},
	}, 0, 0)
	assert.Empty(t, bare.Spec.ImagePullSecrets)
}

// TestBuildClusterValkeyNodePodSecurityContext verifies that
// cluster.Spec.PodSecurityContext is propagated to the per-shard
// ValkeyNode so the node controller can render it onto the pod.
func TestBuildClusterValkeyNodePodSecurityContext(t *testing.T) {
	fsGroup := int64(56849)
	psc := &corev1.PodSecurityContext{
		FSGroup:      &fsGroup,
		RunAsNonRoot: new(true),
	}
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec:       valkeyv1.ValkeyClusterSpec{PodSecurityContext: psc},
	}

	node := buildClusterValkeyNode(cluster, 0, 0)
	assert.Equal(t, psc, node.Spec.PodSecurityContext, "podSecurityContext should propagate cluster -> node")

	// Absent on the cluster -> absent on the node.
	bare := buildClusterValkeyNode(&valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c2", Namespace: "default"},
	}, 0, 0)
	assert.Nil(t, bare.Spec.PodSecurityContext)
}

func TestBuildClusterValkeyNodeServiceAccountName(t *testing.T) {
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec:       valkeyv1.ValkeyClusterSpec{ServiceAccountName: new("custom-sa")},
	}

	node := buildClusterValkeyNode(cluster, 0, 0)
	assert.Equal(t, "custom-sa", node.Spec.ServiceAccountName, "serviceAccountName should propagate cluster -> node")

	// Absent on the cluster -> absent on the node.
	bare := buildClusterValkeyNode(&valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c2", Namespace: "default"},
	}, 0, 0)
	assert.Equal(t, "", bare.Spec.ServiceAccountName)
}

func TestBuildClusterValkeyNodePodMetadata(t *testing.T) {
	podMetadata := &valkeyv1.EmbeddedObjectMetadata{
		Labels:      map[string]valkeyv1.LabelValue{"team": "data"},
		Annotations: map[string]string{"example.com/scrape": "true"},
	}
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec:       valkeyv1.ValkeyClusterSpec{PodMetadata: podMetadata},
	}

	node := buildClusterValkeyNode(cluster, 0, 0)
	assert.Equal(t, podMetadata, node.Spec.PodMetadata, "podMetadata should propagate cluster -> node")

	bare := buildClusterValkeyNode(&valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c2", Namespace: "default"},
	}, 0, 0)
	assert.Nil(t, bare.Spec.PodMetadata)
}

func TestTLSServerName(t *testing.T) {
	assert.Equal(t, "custom.example", tlsServerName("custom.example", "foo", "valkey", ""))
	assert.Equal(t, "valkey-foo.valkey.svc.cluster.local", tlsServerName("", "foo", "valkey", ""))
	assert.Equal(t, "valkey-foo.valkey.svc.corp.local", tlsServerName("", "foo", "valkey", "corp.local"))
	assert.Equal(t, "valkey-foo.valkey.svc.corp.local", tlsServerName("", "foo", "valkey", "corp.local."))
}

func TestNodeTLSServerName(t *testing.T) {
	tests := []struct {
		name          string
		labels        map[string]string
		serverName    string
		clusterDomain string
		want          string
	}{
		{
			name:       "spec serverName wins",
			labels:     map[string]string{LabelCluster: "foo"},
			serverName: "custom.example",
			want:       "custom.example",
		},
		{
			// A node created by v0.6.0 has neither field set.
			name:   "cluster node without serverName or clusterDomain",
			labels: map[string]string{LabelCluster: "foo"},
			want:   "valkey-foo.valkey.svc.cluster.local",
		},
		{
			name:          "cluster node with clusterDomain",
			labels:        map[string]string{LabelCluster: "foo"},
			clusterDomain: "corp.local",
			want:          "valkey-foo.valkey.svc.corp.local",
		},
		{
			name: "standalone node",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &valkeyv1.ValkeyNode{
				ObjectMeta: metav1.ObjectMeta{Name: "foo-0-0", Namespace: "valkey", Labels: tt.labels},
				Spec: valkeyv1.ValkeyNodeSpec{
					ClusterDomain: tt.clusterDomain,
					TLS:           &valkeyv1.NodeTLSSpec{ServerName: tt.serverName},
				},
			}
			assert.Equal(t, tt.want, nodeTLSServerName(node))
		})
	}
}

func nodeWithPodIP(name, podIP string) valkeyv1.ValkeyNode {
	return valkeyv1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Status:     valkeyv1.ValkeyNodeStatus{PodIP: podIP},
	}
}

// TestHasNodeWithPodIP covers the address match forgetStaleNodes uses to decide
// whether a failing CLUSTER NODES entry still belongs to a known ValkeyNode.
// A `noaddr` entry has no host, and a ValkeyNode whose pod has no IP yet has
// none either; matching those two against each other would skip CLUSTER FORGET
// for an unrelated node.
func TestHasNodeWithPodIP(t *testing.T) {
	tests := []struct {
		name  string
		nodes []valkeyv1.ValkeyNode
		podIP string
		want  bool
	}{
		{
			name:  "empty host does not match a node without a pod IP",
			nodes: []valkeyv1.ValkeyNode{nodeWithPodIP("node-0-0", "")},
			podIP: "",
			want:  false,
		},
		{
			name:  "matching IP",
			nodes: []valkeyv1.ValkeyNode{nodeWithPodIP("node-0-0", "10.0.0.1")},
			podIP: "10.0.0.1",
			want:  true,
		},
		{
			name:  "non-matching IP",
			nodes: []valkeyv1.ValkeyNode{nodeWithPodIP("node-0-0", "10.0.0.1")},
			podIP: "10.0.0.2",
			want:  false,
		},
		{
			name:  "empty host does not match a node that has a pod IP",
			nodes: []valkeyv1.ValkeyNode{nodeWithPodIP("node-0-0", "10.0.0.1")},
			podIP: "",
			want:  false,
		},
		{
			name: "matches one node among several",
			nodes: []valkeyv1.ValkeyNode{
				nodeWithPodIP("node-0-0", ""),
				nodeWithPodIP("node-0-1", "10.0.0.1"),
				nodeWithPodIP("node-1-0", "10.0.0.2"),
			},
			podIP: "10.0.0.2",
			want:  true,
		},
		{
			name:  "no nodes",
			nodes: nil,
			podIP: "10.0.0.1",
			want:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, hasNodeWithPodIP(tt.nodes, tt.podIP))
		})
	}
}

func TestShardExistsInTopology_MovedReplicaIgnored(t *testing.T) {
	nodes := &valkeyv1.ValkeyNodeList{
		Items: []valkeyv1.ValkeyNode{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "cluster-0-0",
					Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.10"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "cluster-0-1",
					Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.11"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "cluster-1-0",
					Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "0"},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.20"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "cluster-1-1",
					Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "1"},
				},
				Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.21"},
			},
		},
	}

	// Shard 0's replica (10.0.0.11) was moved to shard 1's primary (10.0.0.20),
	// while shard 0's wiped primary (10.0.0.10) has no slots in topology.
	stateMoved := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{
				PrimaryId: "p1",
				Slots:     []valkey.SlotsRange{{Start: 5461, End: 10922}},
				Nodes: []*valkey.NodeState{
					{Id: "p1", Address: "10.0.0.20"},
					{Id: "r1", Address: "10.0.0.21"},
					{Id: "r0", Address: "10.0.0.11"},
				},
			},
		},
	}
	assert.False(t, shardExistsInTopology(stateMoved, 0, nodes), "replica moved to another shard must not count as shard 0 existing")
	assert.True(t, shardExistsInTopology(stateMoved, 1, nodes), "shard 1 still exists in topology")

	// Destination shard already failed over: shard 1's primary is cluster-1-1 (node-index=1),
	// cluster-1-0 rejoined as its replica, and shard 0's replica (10.0.0.11) was moved under it.
	stateMovedFailedOverDest := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{
				PrimaryId: "r1",
				Slots:     []valkey.SlotsRange{{Start: 5461, End: 10922}},
				Nodes: []*valkey.NodeState{
					{Id: "r1", Address: "10.0.0.21"},
					{Id: "p1", Address: "10.0.0.20"},
					{Id: "r0", Address: "10.0.0.11"},
				},
			},
		},
	}
	assert.False(t, shardExistsInTopology(stateMovedFailedOverDest, 0, nodes), "replica moved to a failed-over shard must not count as shard 0 existing")
	assert.True(t, shardExistsInTopology(stateMovedFailedOverDest, 1, nodes), "failed-over shard 1 still exists in topology")

	// Mid-failover: shard 0's old primary is gone (not in nodes), its replica is still in shard 0's topology entry.
	stateMidFailover := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{
				PrimaryId: "old-p0",
				Slots:     []valkey.SlotsRange{{Start: 0, End: 5460}},
				Nodes: []*valkey.NodeState{
					{Id: "old-p0", Address: "10.0.0.99"},
					{Id: "r0", Address: "10.0.0.11"},
				},
			},
		},
	}
	assert.True(t, shardExistsInTopology(stateMidFailover, 0, nodes), "mid-failover replica must still report shard 0 exists")

	// Promoted moved replica (node-index=1): shard 0 is live on cluster-0-0, while
	// cluster-0-1 was moved to shard 1 and promoted alongside cluster-1-1.
	statePromotedMoved := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{
				PrimaryId: "p0",
				Slots:     []valkey.SlotsRange{{Start: 0, End: 5460}},
				Nodes: []*valkey.NodeState{
					{Id: "p0", Address: "10.0.0.10"},
				},
			},
			{
				PrimaryId: "r0",
				Slots:     []valkey.SlotsRange{{Start: 5461, End: 10922}},
				Nodes: []*valkey.NodeState{
					{Id: "r0", Address: "10.0.0.11"},
					{Id: "r1", Address: "10.0.0.21"},
				},
			},
		},
	}
	assert.True(t, shardExistsInTopology(statePromotedMoved, 1, nodes), "shard 1 must still exist when a moved replica was promoted on it")

	// Promoted moved former primary (node-index=0): shard 0 failed over to cluster-0-1,
	// while cluster-0-0 (keeping node-index=0) was moved to shard 1 and promoted alongside cluster-1-1.
	statePromotedMovedNodeZero := &valkey.ClusterState{
		Shards: []*valkey.ShardState{
			{
				PrimaryId: "r0",
				Slots:     []valkey.SlotsRange{{Start: 0, End: 5460}},
				Nodes: []*valkey.NodeState{
					{Id: "r0", Address: "10.0.0.11"},
				},
			},
			{
				PrimaryId: "p0",
				Slots:     []valkey.SlotsRange{{Start: 5461, End: 10922}},
				Nodes: []*valkey.NodeState{
					{Id: "p0", Address: "10.0.0.10"},
					{Id: "r1", Address: "10.0.0.21"},
				},
			},
		},
	}
	assert.True(t, shardExistsInTopology(statePromotedMovedNodeZero, 1, nodes), "shard 1 must still exist when a moved node-index=0 replica was promoted on it")
}

func TestShardExistsInTopology_PromotedMovedFailSafe(t *testing.T) {
	t.Run("unmapped primary on another shard fails safe", func(t *testing.T) {
		nodes := &valkeyv1.ValkeyNodeList{
			Items: []valkeyv1.ValkeyNode{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-1",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.11"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-1-1",
						Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.21"},
				},
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					PrimaryId: "p0",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 5460}},
					Nodes: []*valkey.NodeState{
						{Id: "p0", Address: "10.0.0.99"}, // unmapped in nodes
					},
				},
				{
					PrimaryId: "r0",
					Slots:     []valkey.SlotsRange{{Start: 5461, End: 10922}},
					Nodes: []*valkey.NodeState{
						{Id: "r0", Address: "10.0.0.11"},
						{Id: "r1", Address: "10.0.0.21"},
					},
				},
			},
		}
		assert.True(t, shardExistsInTopology(state, 1, nodes), "shard 1 must still exist when shard 0's primary is unmapped")
	})

	t.Run("partial scrape leaves shard 0 node absent from shards", func(t *testing.T) {
		nodes := &valkeyv1.ValkeyNodeList{
			Items: []valkeyv1.ValkeyNode{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-0",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.10"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-1",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.11"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-1-1",
						Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.21"},
				},
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					PrimaryId: "p0",
					Slots:     []valkey.SlotsRange{{Start: 5461, End: 10922}},
					Nodes: []*valkey.NodeState{
						{Id: "p0", Address: "10.0.0.10"},
						{Id: "r1", Address: "10.0.0.21"},
					},
				},
			},
		}
		assert.True(t, shardExistsInTopology(state, 1, nodes), "shard 1 must still exist when another shard 0 node is absent from state.Shards")
	})

	t.Run("pending shard 0 node without PodIP fails safe", func(t *testing.T) {
		nodes := &valkeyv1.ValkeyNodeList{
			Items: []valkeyv1.ValkeyNode{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-0",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.10"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-1",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: ""},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-1-1",
						Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.21"},
				},
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					PrimaryId: "p0",
					Slots:     []valkey.SlotsRange{{Start: 5461, End: 10922}},
					Nodes: []*valkey.NodeState{
						{Id: "p0", Address: "10.0.0.10"},
						{Id: "r1", Address: "10.0.0.21"},
					},
				},
			},
		}
		assert.True(t, shardExistsInTopology(state, 1, nodes), "shard 1 must still exist when another shard 0 node has no PodIP")
	})

	t.Run("mid-failover shard 0 without primary still counts label occurrence", func(t *testing.T) {
		nodes := &valkeyv1.ValkeyNodeList{
			Items: []valkeyv1.ValkeyNode{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-0",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.10"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-1",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.11"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-1-1",
						Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.21"},
				},
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					PrimaryId: "",
					Slots:     []valkey.SlotsRange{{Start: 0, End: 5460}},
					Nodes: []*valkey.NodeState{
						{Id: "r0", Address: "10.0.0.11"},
					},
				},
				{
					PrimaryId: "p0",
					Slots:     []valkey.SlotsRange{{Start: 5461, End: 10922}},
					Nodes: []*valkey.NodeState{
						{Id: "p0", Address: "10.0.0.10"},
						{Id: "r1", Address: "10.0.0.21"},
					},
				},
			},
		}
		assert.True(t, shardExistsInTopology(state, 1, nodes), "shard 1 must still exist while shard 0 is mid-failover with no primary")
	})

	t.Run("wiped shard 0 primary in PendingNodes fails safe", func(t *testing.T) {
		nodes := &valkeyv1.ValkeyNodeList{
			Items: []valkeyv1.ValkeyNode{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-0",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.10"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-1",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.11"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-1-1",
						Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.21"},
				},
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					PrimaryId: "r0",
					Slots:     []valkey.SlotsRange{{Start: 5461, End: 10922}},
					Nodes: []*valkey.NodeState{
						{Id: "r0", Address: "10.0.0.11"},
						{Id: "r1", Address: "10.0.0.21"},
					},
				},
			},
			PendingNodes: []*valkey.NodeState{
				{Id: "p0-new", Address: "10.0.0.10"},
			},
		}
		assert.True(t, shardExistsInTopology(state, 1, nodes), "shard 1 must still exist when wiped shard 0 primary sits in PendingNodes")
	})

	t.Run("chained replica move still ignores shard 0 replica under shard 1", func(t *testing.T) {
		nodes := &valkeyv1.ValkeyNodeList{
			Items: []valkeyv1.ValkeyNode{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-0",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.10"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-0-1",
						Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.11"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-1-0",
						Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "0"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.20"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-1-1",
						Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.21"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-2-0",
						Labels: map[string]string{LabelShardIndex: "2", LabelNodeIndex: "0"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.30"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "cluster-2-1",
						Labels: map[string]string{LabelShardIndex: "2", LabelNodeIndex: "1"},
					},
					Status: valkeyv1.ValkeyNodeStatus{PodIP: "10.0.0.31"},
				},
			},
		}
		state := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					PrimaryId: "p1",
					Slots:     []valkey.SlotsRange{{Start: 5461, End: 10922}},
					Nodes: []*valkey.NodeState{
						{Id: "p1", Address: "10.0.0.20"},
						{Id: "r0", Address: "10.0.0.11"},
					},
				},
				{
					PrimaryId: "p2",
					Slots:     []valkey.SlotsRange{{Start: 10923, End: 16383}},
					Nodes: []*valkey.NodeState{
						{Id: "p2", Address: "10.0.0.30"},
						{Id: "r2", Address: "10.0.0.31"},
						{Id: "r1", Address: "10.0.0.21"},
					},
				},
			},
			PendingNodes: []*valkey.NodeState{
				{Id: "p0-new", Address: "10.0.0.10"},
			},
		}
		assert.False(t, shardExistsInTopology(state, 0, nodes), "chained move must not block shard 0 recovery")
		assert.True(t, shardExistsInTopology(state, 1, nodes), "shard 1 still exists in topology")
		assert.True(t, shardExistsInTopology(state, 2, nodes), "shard 2 still exists in topology")
	})
}

// A pod that refused CLUSTER MYID gives no id this pass. Its ValkeyNode's
// recorded node ID says which node it is, more reliably than the address the
// peers list: after a restart they can still list the node at its old pod IP,
// and its current pod IP can still carry a stale entry for another node.
func TestShardUnreadableButServingGoesByTheRecordedNodeID(t *testing.T) {
	member := func(nodeIndex, podIP, recorded string) valkeyv1.ValkeyNode {
		return valkeyv1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: nodeIndex}},
			Status:     valkeyv1.ValkeyNodeStatus{PodIP: podIP, ClusterNodeID: recorded},
		}
	}
	stateWithPeerTable := func(table string) *valkey.ClusterState {
		peer := &valkey.NodeState{Address: "10.0.1.1", Id: "node-2", Flags: valkey.FlagMaster}
		peer.SetClusterNodesForTesting("node-2 10.0.1.1:6379@16379 myself,master - 0 0 2 connected 8192-16383\n" + table)
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{{
			Id: "shard-1", PrimaryId: "node-2", Slots: []valkey.SlotsRange{{Start: 8192, End: 16383}}, Nodes: []*valkey.NodeState{peer},
		}}}
		state.NoteIncompleteForTesting("10.0.0.2", "", "CLUSTER MYID")
		return state
	}

	t.Run("its recorded node ID still owns slots at the pod IP it had before", func(t *testing.T) {
		state := stateWithPeerTable("promoted 10.0.0.9:6379@16379 master - 0 0 3 connected 0-8191\n")
		nodes := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{member("1", "10.0.0.2", "promoted")}}
		assert.True(t, shardUnreadableButServing(state, 0, nodes))
	})

	t.Run("its recorded node ID owns no slots, whatever a stale entry at its pod IP says", func(t *testing.T) {
		state := stateWithPeerTable("old 10.0.0.2:6379@16379 master - 0 0 1 connected 0-8191\n" +
			"new 10.0.0.9:6379@16379 master - 0 0 4 connected\n")
		nodes := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{member("0", "10.0.0.2", "new")}}
		assert.False(t, shardUnreadableButServing(state, 0, nodes))
	})

	t.Run("with no recorded node ID, an ID that answered elsewhere is not the pod at its old address", func(t *testing.T) {
		// "moved" answered CLUSTER MYID at 10.0.0.7, another shard's pod, then
		// failed CLUSTER INFO. Peers still list it at 10.0.0.2.
		state := stateWithPeerTable("moved 10.0.0.2:6379@16379 master - 0 0 3 connected 0-8191\n")
		state.NoteIncompleteForTesting("10.0.0.7", "moved", "CLUSTER INFO")
		nodes := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{member("0", "10.0.0.2", "")}}
		assert.False(t, shardUnreadableButServing(state, 0, nodes))
	})
}

func TestHoldUnreachableReadyRoll(t *testing.T) {
	member := func(nodeIndex, podIP string) valkeyv1.ValkeyNode {
		return valkeyv1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: "c-0-" + nodeIndex, Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: nodeIndex}},
			Status:     valkeyv1.ValkeyNodeStatus{PodIP: podIP},
		}
	}
	slotShard := func(primaryIP string, slots []valkey.SlotsRange) *valkey.ShardState {
		return &valkey.ShardState{Id: "s", PrimaryId: "p", Slots: slots, Nodes: []*valkey.NodeState{
			{Address: primaryIP, Id: "p", Flags: valkey.FlagMaster},
		}}
	}
	allSlots := []valkey.SlotsRange{{Start: 0, End: 16383}}

	tests := []struct {
		name        string
		serverReady bool
		podIP       string
		noted       map[string]string // pod IP -> Failed
		shards      []*valkey.ShardState
		want        bool
	}{
		{name: "all members unreachable and serving", serverReady: true, podIP: "10.0.0.1",
			noted: map[string]string{"10.0.0.1": valkey.FailedConnection, "10.0.0.2": valkey.FailedConnection}, want: true},
		{name: "server container not ready, as when crash-looping", serverReady: false, podIP: "10.0.0.1",
			noted: map[string]string{"10.0.0.1": valkey.FailedConnection, "10.0.0.2": valkey.FailedConnection}, want: false},
		{name: "reached by the scrape", serverReady: true, podIP: "10.0.0.1",
			noted: map[string]string{"10.0.0.2": valkey.FailedConnection}, want: false},
		{name: "replied with a command error", serverReady: true, podIP: "10.0.0.1",
			noted: map[string]string{"10.0.0.1": "CLUSTER MYID"}, want: false},
		{name: "another member is the slot-owning primary", serverReady: true, podIP: "10.0.0.1",
			noted: map[string]string{"10.0.0.1": valkey.FailedConnection}, shards: []*valkey.ShardState{slotShard("10.0.0.2", allSlots)}, want: false},
		{name: "another member is a slot-less primary", serverReady: true, podIP: "10.0.0.1",
			noted: map[string]string{"10.0.0.1": valkey.FailedConnection}, shards: []*valkey.ShardState{slotShard("10.0.0.2", nil)}, want: true},
		{name: "the slot-owning primary is outside the shard", serverReady: true, podIP: "10.0.0.1",
			noted: map[string]string{"10.0.0.1": valkey.FailedConnection, "10.0.0.2": valkey.FailedConnection}, shards: []*valkey.ShardState{slotShard("10.0.0.9", allSlots)}, want: true},
		{name: "no pod IP", serverReady: true, podIP: "",
			noted: map[string]string{"10.0.0.2": valkey.FailedConnection}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := member("0", tt.podIP)
			members := &valkeyv1.ValkeyNodeList{Items: []valkeyv1.ValkeyNode{node, member("1", "10.0.0.2")}}
			state := &valkey.ClusterState{Shards: tt.shards}
			for ip, failed := range tt.noted {
				state.NoteIncompleteForTesting(ip, "", failed)
			}
			hold, err := holdUnreachableReadyRoll(&node, state,
				func() (bool, error) { return tt.serverReady, nil },
				func() (*valkeyv1.ValkeyNodeList, error) { return members, nil })
			assert.NoError(t, err)
			assert.Equal(t, tt.want, hold)
		})
	}

	node := member("0", "10.0.0.1")
	state := &valkey.ClusterState{}
	state.NoteIncompleteForTesting("10.0.0.1", "", valkey.FailedConnection)
	_, err := holdUnreachableReadyRoll(&node, state,
		func() (bool, error) { return false, errors.New("boom") },
		func() (*valkeyv1.ValkeyNodeList, error) { return nil, nil })
	assert.Error(t, err, "a failed pod read is returned")
}
