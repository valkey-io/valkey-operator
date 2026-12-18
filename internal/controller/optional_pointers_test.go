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
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// storedClusterJSON is a ValkeyCluster as a client built on the value-typed
// API writes it: every optional struct is encoded as {} rather than omitted.
const storedClusterJSON = `{
  "apiVersion": "valkey.io/v1alpha1",
  "kind": "ValkeyCluster",
  "metadata": {"name": "upgrade", "namespace": "default", "uid": "1b4e28ba-2fa1-11d2-883f-0016d3cca427"},
  "spec": {
    "image": "valkey/valkey:9.0.0",
    "shards": 1,
    "replicasPerShard": 1,
    "resources": {},
    "exporter": {"resources": {}},
    "workloadType": "StatefulSet",
    "persistence": {"size": "1Gi", "reclaimPolicy": "Delete"},
    "scheduling": {
      "priorityClassName": "high",
      "node": {"spread": {"shard": {"mode": "Preferred"}, "primaries": {}, "pods": {}}},
      "zone": {"spread": {"shard": {}, "primaries": {}, "pods": {}}}
    },
    "acl": {
      "users": [
        {"name": "alice", "state": "Enabled", "password": {"type": "Any"}, "commands": {"allow": ["@read"]}, "keys": {}, "channels": {}},
        {"name": "bob", "password": {"type": "Disabled"}, "commands": {}, "keys": {"readOnly": ["cache:*"]}, "channels": {}, "permissions": "+ping"}
      ],
      "systemUsers": {"passwordRotation": {"intervalDays": 30}}
    },
    "probes": {"liveness": {}},
    "networking": {
      "discovery": {},
      "tls": {
        "certificates": {"server": {"secretName": "upgrade-tls"}},
        "clientAuth": {"mode": "Required", "ca": [{"secretName": "client-ca"}]}
      }
    },
    "podDisruptionBudget": {"mode": "Cluster"},
    "failover": {"failback": {}},
    "serviceAccountName": "valkey"
  },
  "status": {"state": "Ready", "reason": "ClusterHealthy", "message": "Cluster is healthy", "shards": 1, "readyShards": 1}
}`

// storedNodeJSON is the ValkeyNode the operator wrote for storedClusterJSON
// before the optional fields became pointers.
const storedNodeJSON = `{
  "metadata": {
    "name": "upgrade-0-1",
    "namespace": "default",
    "labels": {
      "app.kubernetes.io/component": "valkey-node",
      "app.kubernetes.io/instance": "upgrade",
      "app.kubernetes.io/managed-by": "valkey-operator",
      "app.kubernetes.io/name": "valkey",
      "app.kubernetes.io/part-of": "valkey",
      "valkey.io/cluster": "upgrade",
      "valkey.io/node-index": "1",
      "valkey.io/shard-index": "0"
    }
  },
  "spec": {
    "image": "valkey/valkey:9.0.0",
    "workloadType": "StatefulSet",
    "persistence": {
      "size": "1Gi",
      "reclaimPolicy": "Delete"
    },
    "resources": {},
    "affinity": {
      "podAntiAffinity": {
        "preferredDuringSchedulingIgnoredDuringExecution": [
          {
            "weight": 100,
            "podAffinityTerm": {
              "labelSelector": {
                "matchLabels": {
                  "valkey.io/cluster": "upgrade",
                  "valkey.io/shard-index": "0"
                }
              },
              "topologyKey": "kubernetes.io/hostname"
            }
          }
        ]
      }
    },
    "priorityClassName": "high",
    "exporter": {
      "resources": {},
      "enabled": true
    },
    "sharedConfigMapName": "valkey-upgrade",
    "usersACLSecretName": "valkey-upgrade-acl",
    "probes": {
      "liveness": {}
    },
    "tls": {
      "serverName": "valkey-upgrade.default.svc.cluster.local",
      "certificates": {
        "server": {
          "secretName": "upgrade-tls"
        },
        "trustBundle": {
          "secretName": "upgrade-trust-bundle"
        }
      },
      "clientAuth": {
        "mode": "Required",
        "certificateUser": "Disabled"
      }
    },
    "serviceAccountName": "valkey",
    "workloadRevision": "6804339676933e8f9497a2048c70e2bdb6e7fc641bc73f64f179b6340a93dfd3",
    "clusterDomain": "cluster.local"
  }
}`

// storedACL is the aclfile the operator writes for storedClusterJSON. Making
// the optional fields pointers must not change it.
var storedACL = []string{
	"user alice on nopass resetkeys +@read ",
	"user bob on resetkeys %R~cache:* +ping",
	"user default off resetkeys ~* &* +@all",
}

func decodeStoredCluster(t *testing.T) *valkeyiov1alpha1.ValkeyCluster {
	t.Helper()
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	require.NoError(t, json.Unmarshal([]byte(storedClusterJSON), cluster))
	return cluster
}

func desiredUpgradeNode(t *testing.T, cluster *valkeyiov1alpha1.ValkeyCluster) *valkeyiov1alpha1.ValkeyNode {
	t.Helper()
	node := buildClusterValkeyNode(cluster, 0, 1)
	withTrustBundle(node, "upgrade-trust-bundle")
	require.NoError(t, setDesiredWorkloadRevision(node))
	return node
}

func renderACL(cluster *valkeyiov1alpha1.ValkeyCluster) []string {
	users := managedUsers(cluster)
	lines := make([]string, 0, len(users))
	for _, u := range users {
		lines = append(lines, buildUserAcl(u, []string{"hash"}))
	}
	return lines
}

// An optional field that is unset, set to its zero value, or stored as {} must
// render the same ValkeyNode, pod template hash and aclfile as before the
// fields became pointers, so an operator upgrade neither writes the node nor
// rolls its pod.
func TestOptionalPointerFieldsRenderStoredNode(t *testing.T) {
	stored := &valkeyiov1alpha1.ValkeyNode{}
	require.NoError(t, json.Unmarshal([]byte(storedNodeJSON), stored))

	tests := []struct {
		name   string
		mutate func(c *valkeyiov1alpha1.ValkeyCluster)
	}{
		{
			name:   "stored with empty objects",
			mutate: func(*valkeyiov1alpha1.ValkeyCluster) {},
		},
		{
			name: "empty objects unset",
			mutate: func(c *valkeyiov1alpha1.ValkeyCluster) {
				c.Spec.Exporter = nil
				c.Spec.Scheduling.Node.Spread.Primaries = nil
				c.Spec.Scheduling.Node.Spread.Pods = nil
				c.Spec.Scheduling.Zone.Spread = nil
				for i := range c.Spec.ACL.Users {
					u := &c.Spec.ACL.Users[i]
					if ptr.Deref(u.Commands, valkeyiov1alpha1.CommandsAclSpec{}).Allow == nil {
						u.Commands = nil
					}
					if ptr.Deref(u.Keys, valkeyiov1alpha1.KeysAclSpec{}).ReadOnly == nil {
						u.Keys = nil
					}
					u.Channels = nil
				}
			},
		},
		{
			name: "zero values set",
			mutate: func(c *valkeyiov1alpha1.ValkeyCluster) {
				c.Spec.Exporter.Image = new("")
				c.Spec.Scheduling.Node.Spread.Primaries.Mode = new(valkeyiov1alpha1.SpreadMode(""))
				c.Spec.Scheduling.Zone.Spread.Pods.Mode = new(valkeyiov1alpha1.SpreadMode(""))
				c.Spec.Networking.ClusterDomain = new("")
				c.Spec.Networking.Discovery.PreferredEndpointType = new(valkeyiov1alpha1.PreferredEndpointType(""))
				c.Spec.Networking.TLS.ServerName = new("")
				c.Spec.Networking.TLS.ClientAuth.CertificateUser = new(valkeyiov1alpha1.TLSAuthClientsUser(""))
				c.Spec.Failover.Failback.Mode = new(valkeyiov1alpha1.FailbackMode(""))
				c.Spec.ACL.Users[0].RawAcl = new("")
				c.Spec.ACL.Users[1].State = new(valkeyiov1alpha1.ACLUserState(""))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := decodeStoredCluster(t)
			tt.mutate(cluster)
			desired := desiredUpgradeNode(t, cluster)

			// CreateOrUpdate compares with equality.Semantic.DeepEqual.
			assert.True(t, equality.Semantic.DeepEqual(stored.Spec, desired.Spec),
				"node spec differs from the stored one")
			assert.Equal(t, stored.Labels, desired.Labels)
			assert.Equal(t, stored.Spec.WorkloadRevision, desired.Spec.WorkloadRevision)
			assert.Equal(t, storedACL, renderACL(cluster))
			assert.False(t, cluster.Spec.FailbackEnabled())
		})
	}
}

// A zero value set on an optional field renders the same ValkeyNode as the
// field left unset.
func TestOptionalPointerZeroValuesMatchUnset(t *testing.T) {
	unset := &valkeyiov1alpha1.ValkeyCluster{
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:              1,
			Scheduling:          &valkeyiov1alpha1.SchedulingSpec{Node: &valkeyiov1alpha1.NodeScheduling{}},
			Persistence:         &valkeyiov1alpha1.PersistenceSpec{},
			PodDisruptionBudget: &valkeyiov1alpha1.PodDisruptionBudgetConfig{},
			ACL: &valkeyiov1alpha1.ACLSpec{
				SystemUsers: &valkeyiov1alpha1.SystemUsersSpec{PasswordRotation: &valkeyiov1alpha1.SystemPasswordRotationSpec{}},
			},
		},
	}
	unset.Name, unset.Namespace = "zero", "default"
	zero := unset.DeepCopy()
	zero.Spec.Image = new("")
	zero.Spec.ReplicasPerShard = new(int32(0))
	zero.Spec.WorkloadType = new(valkeyiov1alpha1.WorkloadType(""))
	zero.Spec.ServiceAccountName = new("")
	zero.Spec.Exporter = &valkeyiov1alpha1.ExporterSpec{Image: new("")}
	zero.Spec.Scheduling.PriorityClassName = new("")
	zero.Spec.Scheduling.Node.Spread = &valkeyiov1alpha1.NodeSpread{Shard: &valkeyiov1alpha1.SpreadConstraint{}}
	zero.Spec.PodDisruptionBudget.Mode = new(valkeyiov1alpha1.PDBMode(""))
	zero.Spec.ACL.SystemUsers.PasswordRotation.IntervalDays = new(int32(0))

	want := desiredUpgradeNode(t, unset)
	got := desiredUpgradeNode(t, zero)
	assert.True(t, equality.Semantic.DeepEqual(want.Spec, got.Spec), "node spec differs")
	assert.Equal(t, want.Spec.WorkloadRevision, got.Spec.WorkloadRevision)
	assert.Equal(t, unset.GetReplicasPerShard(), zero.GetReplicasPerShard())
	assert.Equal(t, unset.Spec.SystemPasswordRotationInterval(), zero.Spec.SystemPasswordRotationInterval())

	unsetJSON, err := json.Marshal(want.Spec)
	require.NoError(t, err)
	zeroJSON, err := json.Marshal(got.Spec)
	require.NoError(t, err)
	assert.JSONEq(t, string(unsetJSON), string(zeroJSON))

	ca := valkeyiov1alpha1.TrustSource{SecretName: new("client-ca")}
	caZero := valkeyiov1alpha1.TrustSource{SecretName: new("client-ca"), ConfigMapName: new(""), Key: new("")}
	assert.Equal(t, trustSourceKey(ca), trustSourceKey(caZero))

	// The CRD enums reject "" for these, so the node copies them as stored;
	// an empty value still renders as unset.
	zeroPolicy := want.DeepCopy()
	zeroPolicy.Spec.Persistence = &valkeyiov1alpha1.PersistenceSpec{ReclaimPolicy: new(valkeyiov1alpha1.PersistenceReclaimPolicy(""))}
	assert.Equal(t, persistenceReclaimPolicy(want), persistenceReclaimPolicy(zeroPolicy))

	unsetProbe := want.DeepCopy()
	unsetProbe.Spec.Probes = &valkeyiov1alpha1.ProbesSpec{Liveness: &valkeyiov1alpha1.LivenessProbeSpec{}}
	zeroProbe := want.DeepCopy()
	zeroProbe.Spec.Probes = &valkeyiov1alpha1.ProbesSpec{Liveness: &valkeyiov1alpha1.LivenessProbeSpec{Mode: new(valkeyiov1alpha1.LivenessProbeMode(""))}}
	_, wantLiveness, _ := serverProbes(unsetProbe)
	_, gotLiveness, _ := serverProbes(zeroProbe)
	assert.Equal(t, wantLiveness, gotLiveness)
}

// The status omits an empty reason or message, as it did before the fields
// became pointers, so a reconcile does not patch an unchanged status.
func TestNonZeroPtr(t *testing.T) {
	assert.Nil(t, nonZeroPtr(int32(0)))
	assert.Nil(t, nonZeroPtr(""))
	assert.Equal(t, new(int32(2)), nonZeroPtr(int32(2)))
	assert.Equal(t, new("Cluster is healthy"), nonZeroPtr("Cluster is healthy"))
}

// A status stored before the fields became pointers is not written again when
// nothing changed. The CRD defaults shards and readyShards to 0, so a stored
// status holds them even at zero, while an empty reason or message is omitted.
func TestUpdateStatusLeavesStoredStatusUnchanged(t *testing.T) {
	tests := []struct {
		name   string
		status string
		ready  string
		state  *valkey.ClusterState
	}{
		{
			name:   "healthy",
			status: `{"state":"Ready","reason":"ClusterHealthy","message":"Cluster is healthy","shards":1,"readyShards":0}`,
			ready:  "Cluster is healthy",
			state:  &valkey.ClusterState{Shards: []*valkey.ShardState{{Id: "s0"}}},
		},
		{
			name:   "zero counts and no message",
			status: `{"state":"Ready","reason":"ClusterHealthy","shards":0,"readyShards":0}`,
			state:  &valkey.ClusterState{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored := decodeStoredCluster(t)
			stored.Status = valkeyiov1alpha1.ValkeyClusterStatus{}
			require.NoError(t, json.Unmarshal([]byte(tt.status), &stored.Status))
			stored.Status.Conditions = []metav1.Condition{{
				Type: valkeyiov1alpha1.ConditionReady, Status: metav1.ConditionTrue,
				Reason: valkeyiov1alpha1.ReasonClusterHealthy, Message: tt.ready,
				LastTransitionTime: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)),
			}}
			scheme := runtime.NewScheme()
			require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(stored).WithObjects(stored).Build()
			writes := 0
			r := &ValkeyClusterReconciler{Client: countingStatusClient{Client: c, writes: &writes}}

			require.NoError(t, r.updateStatus(context.Background(), stored.DeepCopy(), tt.state))
			assert.Zero(t, writes, "an unchanged status is not written")
		})
	}
}
