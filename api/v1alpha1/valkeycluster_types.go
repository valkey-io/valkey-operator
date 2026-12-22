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

package v1alpha1

import (
	"encoding/json"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
)

// ClusterState represents the high-level state of the ValkeyCluster.
// +kubebuilder:validation:Enum=Initializing;Reconciling;Ready;Degraded;Failed
type ClusterState string

const (
	// ClusterStateInitializing indicates the cluster is being created for the first time.
	ClusterStateInitializing ClusterState = "Initializing"
	// ClusterStateReconciling indicates the cluster is being updated.
	ClusterStateReconciling ClusterState = "Reconciling"
	// ClusterStateReady indicates the cluster is healthy and serving traffic.
	ClusterStateReady ClusterState = "Ready"
	// ClusterStateDegraded indicates the cluster is partially functional.
	ClusterStateDegraded ClusterState = "Degraded"
	// ClusterStateFailed indicates the cluster has failed and cannot recover.
	ClusterStateFailed ClusterState = "Failed"
)

// ClusterStates lists all possible ValkeyCluster states.
var ClusterStates = []ClusterState{
	ClusterStateInitializing,
	ClusterStateReconciling,
	ClusterStateReady,
	ClusterStateDegraded,
	ClusterStateFailed,
}

// PDBMode selects how the operator manages PodDisruptionBudgets for the cluster.
// Additional values may be added in future versions; clients MUST handle unknown
// values gracefully by falling back to default behaviour.
// +kubebuilder:validation:Enum=Cluster;Disabled
type PDBMode string

const (
	// PDBModeCluster manages one cluster-wide PDB with maxUnavailable: 1.
	PDBModeCluster PDBMode = "Cluster"
	// PDBModeDisabled manages no PDB.
	PDBModeDisabled PDBMode = "Disabled"
)

// PodDisruptionBudgetConfig configures operator-managed PodDisruptionBudgets.
type PodDisruptionBudgetConfig struct {
	// Mode selects the PDB strategy. Defaults to Cluster.
	// +default="Cluster"
	// +optional
	Mode *PDBMode `json:"mode,omitempty"`
}

// UnmarshalJSON accepts both the current object form and the legacy
// string form ("Managed"/"Disabled"). It exists only so objects still stored
// under the old string form decode instead of failing the whole informer list
// decode during an operator upgrade. Removable at v1beta1.
func (c *PodDisruptionBudgetConfig) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		switch s {
		case "Managed":
			*c = PodDisruptionBudgetConfig{Mode: new(PDBModeCluster)}
		case "Disabled":
			*c = PodDisruptionBudgetConfig{Mode: new(PDBModeDisabled)}
		default:
			*c = PodDisruptionBudgetConfig{Mode: new(PDBMode(s))}
		}
		return nil
	}
	type alias PodDisruptionBudgetConfig
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*c = PodDisruptionBudgetConfig(a)
	return nil
}

// SchedulingSpec groups pod placement configuration for the cluster's pods.
// These fields are rendered onto each ValkeyNode workload the cluster creates.
type SchedulingSpec struct {
	// Tolerations to apply to the pods
	// +kubebuilder:validation:MaxItems=100
	// +listType=atomic
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// NodeSelector to apply to the pods
	// +kubebuilder:validation:MaxProperties=128
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Affinity to apply to the pods. Kubernetes ANDs nodeAffinity with
	// NodeSelector rather than one overriding the other: a node must satisfy
	// both for the pod to be scheduled there.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// TopologySpreadConstraints to apply to the pods
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=topologyKey
	// +listMapKey=whenUnsatisfiable
	// +optional
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`

	// PriorityClassName is the name of an existing PriorityClass applied to
	// every pod in the cluster, protecting them from eviction under resource
	// pressure. Pod priority is a scheduling concern (preemption, scheduling-queue
	// order), so it lives alongside the other placement fields.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	PriorityClassName *string `json:"priorityClassName,omitempty"`

	// Node groups scheduling constraints on the node axis
	// (topologyKey kubernetes.io/hostname). When unset, every node spread is
	// Disabled and no scheduling primitives are emitted.
	// +optional
	Node *NodeScheduling `json:"node,omitempty"`

	// Zone groups scheduling constraints on the zone axis
	// (topologyKey topology.kubernetes.io/zone). When unset, every zone spread is
	// Disabled and no scheduling primitives are emitted.
	// +optional
	Zone *ZoneScheduling `json:"zone,omitempty"`
}

// SpreadMode selects the strength of a spread constraint.
// +kubebuilder:validation:Enum=Disabled;Preferred;Required
type SpreadMode string

const (
	// SpreadDisabled emits no scheduling primitive for the dimension.
	SpreadDisabled SpreadMode = "Disabled"
	// SpreadPreferred is best-effort: it biases placement but can never leave a
	// pod unschedulable.
	SpreadPreferred SpreadMode = "Preferred"
	// SpreadRequired is a hard constraint: a pod that cannot satisfy it stays
	// Pending.
	SpreadRequired SpreadMode = "Required"
)

// SpreadConstraint configures one spread dimension.
type SpreadConstraint struct {
	// Mode selects the strength of the constraint. When unset, the dimension's
	// documented default applies.
	// +optional
	Mode *SpreadMode `json:"mode,omitempty"`
}

// NodeSpread controls how the cluster's pods are distributed across nodes
// (topologyKey kubernetes.io/hostname).
type NodeSpread struct {
	// Shard keeps pods of the same shard on distinct nodes, rendered as pod
	// anti-affinity. Defaults to Disabled when unset.
	// +optional
	Shard *SpreadConstraint `json:"shard,omitempty"`

	// Primaries balances each shard's node-index-0 pod across nodes, rendered as
	// a topology spread constraint.
	// Defaults to Disabled when unset.
	// +optional
	Primaries *SpreadConstraint `json:"primaries,omitempty"`

	// Pods balances all of the cluster's pods across nodes, rendered as a
	// topology spread constraint. Defaults to Disabled when unset. Enabling this
	// alongside an explicit primaries spread of the same strength is rejected
	// (only one topology spread constraint per strength is permitted per node).
	// +optional
	Pods *SpreadConstraint `json:"pods,omitempty"`
}

// NodeScheduling groups scheduling constraints on the node axis
// (topologyKey kubernetes.io/hostname).
type NodeScheduling struct {
	// Spread distributes the cluster's pods across nodes.
	// +optional
	Spread *NodeSpread `json:"spread,omitempty"`
}

// ZoneSpread controls how the cluster's pods are distributed across zones
// (topologyKey topology.kubernetes.io/zone). Every dimension renders as a
// topology spread constraint — balancing, not anti-affinity — so zone shard
// members may share a zone when the shard is larger than the zone count.
type ZoneSpread struct {
	// Shard balances the pods of each shard across zones, rendered as a topology
	// spread constraint. Defaults to Disabled when unset.
	// +optional
	Shard *SpreadConstraint `json:"shard,omitempty"`

	// Primaries balances each shard's node-index-0 pod across zones, rendered as
	// a topology spread constraint. Defaults to Disabled when unset.
	// +optional
	Primaries *SpreadConstraint `json:"primaries,omitempty"`

	// Pods balances all of the cluster's pods across zones, rendered as a
	// topology spread constraint. Defaults to Disabled when unset. Enabling this
	// alongside an explicit shard or primaries spread of the same strength is
	// rejected (only one topology spread constraint per strength is permitted per
	// zone).
	// +optional
	Pods *SpreadConstraint `json:"pods,omitempty"`
}

// ZoneScheduling groups scheduling constraints on the zone axis
// (topologyKey topology.kubernetes.io/zone).
type ZoneScheduling struct {
	// Spread distributes the cluster's pods across zones.
	// +optional
	Spread *ZoneSpread `json:"spread,omitempty"`

	// Pinning assigns every pod a deterministic zone by round-robin over an
	// ordered zone list. Mutually exclusive with any non-Disabled Spread field
	// on this axis: pinning already fixes each pod's zone, so a zone spread
	// constraint can only contradict it. Unset means no pinning.
	// +optional
	Pinning *ZonePinning `json:"pinning,omitempty"`
}

// ZonePinning assigns every pod a deterministic zone. Rendered as a
// topology.kubernetes.io/zone entry in the pod's nodeSelector, which Kubernetes
// ANDs with any affinity the user supplies through the escape hatch.
// +kubebuilder:validation:XValidation:rule="self.zones.all(z, self.zones.exists_one(y, y == z))",message="zone.pinning.zones entries must be unique: a repeated zone silently biases the round-robin",fieldPath=".zones",reason="FieldValueForbidden"
type ZonePinning struct {
	// Zones is the ordered round-robin sequence. A pod's zone is
	// zones[(shardIndex + nodeIndex) % len(zones)], so each shard's pods walk
	// the list from a different starting point, and while there are at least
	// as many zones as shards, primaries land in distinct zones as a side
	// effect. When replicasPerShard+1 exceeds the zone count, some members of
	// a shard necessarily share a zone.
	//
	// Adding shards or replicas never moves an existing pod, because a pod's
	// indices never change. Changing this list would move nearly all of them,
	// so it is immutable while set: remove pinning, reconcile, then re-add it
	// with the new sequence. On a cluster with persistence, note that zonal
	// volumes cannot follow a pod to a new zone.
	//
	// The list is ordered, so it is atomic rather than a set: a set list is
	// unordered under server-side apply, which would scramble the assignment.
	// Uniqueness is enforced by CEL for the same reason.
	//
	// Each entry must be a valid Kubernetes label value, because it is rendered
	// as the value of a topology.kubernetes.io/zone nodeSelector entry. Without
	// that constraint an entry such as "eu-west-1a!" is accepted here and then
	// rejected when the StatefulSet is created, surfacing on the ValkeyNode
	// rather than on the ValkeyCluster the user edited.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	// +listType=atomic
	// +required
	Zones []string `json:"zones,omitempty"`
}

// ReservedConfigKeys are the directives the operator sets itself, and the aliases Valkey accepts for them.
// cluster-announce-client-ipv4 and -ipv6 are reserved too, although the operator leaves them unset:
// spec.config reaches every node, and each node needs its own client address.
// A user value for one of these in spec.config is refused rather than silently dropped.
//
// The list also has to match the CEL rule on ValkeyClusterSpec.Config, which cannot reference a Go value.
var ReservedConfigKeys = []string{
	"aclfile",
	"cluster-allow-replica-migration",
	"cluster-announce-client-ipv4",
	"cluster-announce-client-ipv6",
	"cluster-announce-hostname",
	"cluster-announce-ip",
	"cluster-config-file",
	"cluster-enabled",
	"cluster-preferred-endpoint-type",
	"cluster-replica-validity-factor",
	"cluster-slave-validity-factor",
	"dir",
	"masterauth",
	"masteruser",
	"port",
	"primaryauth",
	"primaryuser",
	"protected-mode",
	"shutdown-on-sigterm",
	"tls-auth-clients",
	"tls-auth-clients-user",
	"tls-ca-cert-file",
	"tls-cert-file",
	"tls-cluster",
	"tls-key-file",
	"tls-port",
	"tls-replication",
}

// ValkeyClusterSpec defines the desired state of ValkeyCluster.
// +kubebuilder:validation:XValidation:rule="!(has(self.persistence) && self.workloadType == 'Deployment')",message="persistence requires workloadType StatefulSet",fieldPath=".persistence",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="!(has(self.users) && size(self.users) > 0 && has(self.acl) && has(self.acl.users) && size(self.acl.users) > 0)",message="spec.users is deprecated and cannot be combined with spec.acl.users: move every user to spec.acl.users",fieldPath=".acl.users",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="!(has(self.replicas) && has(self.replicasPerShard))",message="spec.replicas is deprecated and cannot be combined with spec.replicasPerShard: remove spec.replicas (set it to null) in the same update",fieldPath=".replicasPerShard",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="has(oldSelf.bootstrap) || !has(self.bootstrap)",message="bootstrap cannot be added after creation",fieldPath=".bootstrap",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.bootstrap) || has(self.bootstrap)",message="bootstrap cannot be removed once set",fieldPath=".bootstrap",reason="FieldValueForbidden"
//
// A new or changed spec.replicas or spec.users is rejected. optionalOldSelf runs the rule on create, where any value is new. An unchanged stored value stays valid. Clearing spec.replicas requires replicasPerShard equal to that stored count, and an unset replicasPerShard counts as 0. Clearing spec.users requires every legacy user name on spec.acl.users.
// +kubebuilder:validation:XValidation:rule="(!has(self.replicas) && (!oldSelf.hasValue() || !has(oldSelf.value().replicas) || oldSelf.value().replicas == (has(self.replicasPerShard) ? self.replicasPerShard : 0))) || (has(self.replicas) && oldSelf.hasValue() && has(oldSelf.value().replicas) && self.replicas == oldSelf.value().replicas)",optionalOldSelf=true,message="spec.replicas is deprecated and cannot be added or changed: set spec.replicasPerShard to the stored spec.replicas and remove spec.replicas in the same update. An absent spec.replicasPerShard counts as 0",fieldPath=".replicas",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="((!has(self.users) || size(self.users) == 0) && (!oldSelf.hasValue() || !has(oldSelf.value().users) || size(oldSelf.value().users) == 0 || (has(self.acl) && has(self.acl.users) && oldSelf.value().users.all(u, self.acl.users.exists(a, a.name == u.name))))) || (oldSelf.hasValue() && has(oldSelf.value().users) && has(self.users) && self.users == oldSelf.value().users)",optionalOldSelf=true,message="spec.users is deprecated and cannot be added or changed: move every user name to spec.acl.users and remove spec.users in the same update",fieldPath=".users",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.persistence) || has(self.persistence)",message="persistence cannot be removed once set",fieldPath=".persistence",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="has(oldSelf.persistence) || !has(self.persistence)",message="persistence cannot be added after creation",fieldPath=".persistence",reason="FieldValueForbidden"
//
// A TLS pod listens and replicates over TLS only, so a running cluster cannot
// roll between TLS and plaintext.
// +kubebuilder:validation:XValidation:rule="!(has(oldSelf.networking) && has(oldSelf.networking.tls)) || (has(self.networking) && has(self.networking.tls))",message="networking.tls cannot be removed once set: create a new cluster without TLS and move the data",fieldPath=".networking",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="(has(oldSelf.networking) && has(oldSelf.networking.tls)) || !(has(self.networking) && has(self.networking.tls))",message="networking.tls cannot be added after creation: create a new cluster with TLS and move the data",fieldPath=".networking",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="!has(self.persistence) || !has(oldSelf.persistence) || quantity(string(self.persistence.size)).compareTo(quantity(string(oldSelf.persistence.size))) >= 0",message="persistence.size may only be expanded",fieldPath=".persistence.size",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="!has(self.persistence) || !has(oldSelf.persistence) || ((!has(self.persistence.storageClassName) && !has(oldSelf.persistence.storageClassName)) || (has(self.persistence.storageClassName) && has(oldSelf.persistence.storageClassName) && self.persistence.storageClassName == oldSelf.persistence.storageClassName))",message="persistence.storageClassName is immutable",fieldPath=".persistence.storageClassName",reason="FieldValueForbidden"
//
// node.spread: reject primaries and pods both Required (they would render duplicate hostname DoNotSchedule constraints).
// +kubebuilder:validation:XValidation:rule="!has(self.scheduling) || !has(self.scheduling.node) || !has(self.scheduling.node.spread) || !( ((has(self.scheduling.node.spread.primaries) && has(self.scheduling.node.spread.primaries.mode)) ? self.scheduling.node.spread.primaries.mode : 'Disabled') == 'Required' && ((has(self.scheduling.node.spread.pods) && has(self.scheduling.node.spread.pods.mode)) ? self.scheduling.node.spread.pods.mode : 'Disabled') == 'Required' )",message="node.spread.primaries and node.spread.pods cannot both be Required: they render duplicate kubernetes.io/hostname DoNotSchedule topology spread constraints",fieldPath=".scheduling.node.spread",reason="FieldValueForbidden"
//
// node.spread: reject primaries and pods both Preferred (they would render duplicate hostname ScheduleAnyway constraints).
// +kubebuilder:validation:XValidation:rule="!has(self.scheduling) || !has(self.scheduling.node) || !has(self.scheduling.node.spread) || !( ((has(self.scheduling.node.spread.primaries) && has(self.scheduling.node.spread.primaries.mode)) ? self.scheduling.node.spread.primaries.mode : 'Disabled') == 'Preferred' && ((has(self.scheduling.node.spread.pods) && has(self.scheduling.node.spread.pods.mode)) ? self.scheduling.node.spread.pods.mode : 'Disabled') == 'Preferred' )",message="node.spread.primaries and node.spread.pods cannot both be Preferred: they render duplicate kubernetes.io/hostname ScheduleAnyway topology spread constraints (set one to Disabled or Required)",fieldPath=".scheduling.node.spread",reason="FieldValueForbidden"
//
// node.spread: reject a user hostname DoNotSchedule TSC that collides with a Required primaries/pods spread.
// +kubebuilder:validation:XValidation:rule="!has(self.scheduling) || !has(self.scheduling.topologySpreadConstraints) || !self.scheduling.topologySpreadConstraints.exists(c, c.topologyKey == 'kubernetes.io/hostname' && c.whenUnsatisfiable == 'DoNotSchedule') || !has(self.scheduling.node) || !has(self.scheduling.node.spread) || !( ((has(self.scheduling.node.spread.primaries) && has(self.scheduling.node.spread.primaries.mode)) ? self.scheduling.node.spread.primaries.mode : 'Disabled') == 'Required' || ((has(self.scheduling.node.spread.pods) && has(self.scheduling.node.spread.pods.mode)) ? self.scheduling.node.spread.pods.mode : 'Disabled') == 'Required' )",message="a topologySpreadConstraints entry on kubernetes.io/hostname with whenUnsatisfiable DoNotSchedule collides with node.spread.primaries or node.spread.pods set to Required, which render the same hostname DoNotSchedule constraint: set that node.spread mode to Disabled, or remove the passthrough constraint",fieldPath=".scheduling.topologySpreadConstraints",reason="FieldValueForbidden"
//
// node.spread: reject a user hostname ScheduleAnyway TSC that collides with a Preferred primaries/pods spread.
// +kubebuilder:validation:XValidation:rule="!has(self.scheduling) || !has(self.scheduling.topologySpreadConstraints) || !self.scheduling.topologySpreadConstraints.exists(c, c.topologyKey == 'kubernetes.io/hostname' && c.whenUnsatisfiable == 'ScheduleAnyway') || !has(self.scheduling.node) || !has(self.scheduling.node.spread) || !( ((has(self.scheduling.node.spread.primaries) && has(self.scheduling.node.spread.primaries.mode)) ? self.scheduling.node.spread.primaries.mode : 'Disabled') == 'Preferred' || ((has(self.scheduling.node.spread.pods) && has(self.scheduling.node.spread.pods.mode)) ? self.scheduling.node.spread.pods.mode : 'Disabled') == 'Preferred' )",message="a topologySpreadConstraints entry on kubernetes.io/hostname with whenUnsatisfiable ScheduleAnyway collides with node.spread.primaries or node.spread.pods set to Preferred, which render the same hostname ScheduleAnyway constraint: set that node.spread mode to Disabled or Required, or remove the passthrough constraint",fieldPath=".scheduling.topologySpreadConstraints",reason="FieldValueForbidden"
//
// zone.spread: reject more than one of shard/primaries/pods Required (they would render duplicate zone DoNotSchedule constraints).
// +kubebuilder:validation:XValidation:rule="!has(self.scheduling) || !has(self.scheduling.zone) || !has(self.scheduling.zone.spread) || !( (((has(self.scheduling.zone.spread.shard) && has(self.scheduling.zone.spread.shard.mode)) ? self.scheduling.zone.spread.shard.mode : 'Disabled') == 'Required' && ((has(self.scheduling.zone.spread.primaries) && has(self.scheduling.zone.spread.primaries.mode)) ? self.scheduling.zone.spread.primaries.mode : 'Disabled') == 'Required') || (((has(self.scheduling.zone.spread.shard) && has(self.scheduling.zone.spread.shard.mode)) ? self.scheduling.zone.spread.shard.mode : 'Disabled') == 'Required' && ((has(self.scheduling.zone.spread.pods) && has(self.scheduling.zone.spread.pods.mode)) ? self.scheduling.zone.spread.pods.mode : 'Disabled') == 'Required') || (((has(self.scheduling.zone.spread.primaries) && has(self.scheduling.zone.spread.primaries.mode)) ? self.scheduling.zone.spread.primaries.mode : 'Disabled') == 'Required' && ((has(self.scheduling.zone.spread.pods) && has(self.scheduling.zone.spread.pods.mode)) ? self.scheduling.zone.spread.pods.mode : 'Disabled') == 'Required') )",message="at most one of zone.spread.shard, zone.spread.primaries, zone.spread.pods may be Required: they render duplicate topology.kubernetes.io/zone DoNotSchedule topology spread constraints",fieldPath=".scheduling.zone.spread",reason="FieldValueForbidden"
//
// zone.spread: reject more than one of shard/primaries/pods Preferred (they would render duplicate zone ScheduleAnyway constraints).
// +kubebuilder:validation:XValidation:rule="!has(self.scheduling) || !has(self.scheduling.zone) || !has(self.scheduling.zone.spread) || !( (((has(self.scheduling.zone.spread.shard) && has(self.scheduling.zone.spread.shard.mode)) ? self.scheduling.zone.spread.shard.mode : 'Disabled') == 'Preferred' && ((has(self.scheduling.zone.spread.primaries) && has(self.scheduling.zone.spread.primaries.mode)) ? self.scheduling.zone.spread.primaries.mode : 'Disabled') == 'Preferred') || (((has(self.scheduling.zone.spread.shard) && has(self.scheduling.zone.spread.shard.mode)) ? self.scheduling.zone.spread.shard.mode : 'Disabled') == 'Preferred' && ((has(self.scheduling.zone.spread.pods) && has(self.scheduling.zone.spread.pods.mode)) ? self.scheduling.zone.spread.pods.mode : 'Disabled') == 'Preferred') || (((has(self.scheduling.zone.spread.primaries) && has(self.scheduling.zone.spread.primaries.mode)) ? self.scheduling.zone.spread.primaries.mode : 'Disabled') == 'Preferred' && ((has(self.scheduling.zone.spread.pods) && has(self.scheduling.zone.spread.pods.mode)) ? self.scheduling.zone.spread.pods.mode : 'Disabled') == 'Preferred') )",message="at most one of zone.spread.shard, zone.spread.primaries, zone.spread.pods may be Preferred: they render duplicate topology.kubernetes.io/zone ScheduleAnyway topology spread constraints (set one to Disabled or Required)",fieldPath=".scheduling.zone.spread",reason="FieldValueForbidden"
//
// zone.spread: reject a user zone DoNotSchedule TSC that collides with a Required shard/primaries/pods spread.
// +kubebuilder:validation:XValidation:rule="!has(self.scheduling) || !has(self.scheduling.topologySpreadConstraints) || !self.scheduling.topologySpreadConstraints.exists(c, c.topologyKey == 'topology.kubernetes.io/zone' && c.whenUnsatisfiable == 'DoNotSchedule') || !has(self.scheduling.zone) || !has(self.scheduling.zone.spread) || !( ((has(self.scheduling.zone.spread.shard) && has(self.scheduling.zone.spread.shard.mode)) ? self.scheduling.zone.spread.shard.mode : 'Disabled') == 'Required' || ((has(self.scheduling.zone.spread.primaries) && has(self.scheduling.zone.spread.primaries.mode)) ? self.scheduling.zone.spread.primaries.mode : 'Disabled') == 'Required' || ((has(self.scheduling.zone.spread.pods) && has(self.scheduling.zone.spread.pods.mode)) ? self.scheduling.zone.spread.pods.mode : 'Disabled') == 'Required' )",message="a topologySpreadConstraints entry on topology.kubernetes.io/zone with whenUnsatisfiable DoNotSchedule collides with zone.spread.shard, primaries, or pods set to Required, which render the same zone DoNotSchedule constraint: set that zone.spread mode to Disabled, or remove the passthrough constraint",fieldPath=".scheduling.topologySpreadConstraints",reason="FieldValueForbidden"
//
// zone.spread: reject a user zone ScheduleAnyway TSC that collides with a Preferred shard/primaries/pods spread.
// +kubebuilder:validation:XValidation:rule="!has(self.scheduling) || !has(self.scheduling.topologySpreadConstraints) || !self.scheduling.topologySpreadConstraints.exists(c, c.topologyKey == 'topology.kubernetes.io/zone' && c.whenUnsatisfiable == 'ScheduleAnyway') || !has(self.scheduling.zone) || !has(self.scheduling.zone.spread) || !( ((has(self.scheduling.zone.spread.shard) && has(self.scheduling.zone.spread.shard.mode)) ? self.scheduling.zone.spread.shard.mode : 'Disabled') == 'Preferred' || ((has(self.scheduling.zone.spread.primaries) && has(self.scheduling.zone.spread.primaries.mode)) ? self.scheduling.zone.spread.primaries.mode : 'Disabled') == 'Preferred' || ((has(self.scheduling.zone.spread.pods) && has(self.scheduling.zone.spread.pods.mode)) ? self.scheduling.zone.spread.pods.mode : 'Disabled') == 'Preferred' )",message="a topologySpreadConstraints entry on topology.kubernetes.io/zone with whenUnsatisfiable ScheduleAnyway collides with zone.spread.shard, primaries, or pods set to Preferred, which render the same zone ScheduleAnyway constraint: set that zone.spread mode to Disabled or Required, or remove the passthrough constraint",fieldPath=".scheduling.topologySpreadConstraints",reason="FieldValueForbidden"
//
// zone.pinning: reject pinning combined with any non-Disabled zone spread (pinning already fixes each pod's zone).
// +kubebuilder:validation:XValidation:rule="!has(self.scheduling) || !has(self.scheduling.zone) || !has(self.scheduling.zone.pinning) || !has(self.scheduling.zone.spread) || ( ((has(self.scheduling.zone.spread.shard) && has(self.scheduling.zone.spread.shard.mode)) ? self.scheduling.zone.spread.shard.mode : 'Disabled') == 'Disabled' && ((has(self.scheduling.zone.spread.primaries) && has(self.scheduling.zone.spread.primaries.mode)) ? self.scheduling.zone.spread.primaries.mode : 'Disabled') == 'Disabled' && ((has(self.scheduling.zone.spread.pods) && has(self.scheduling.zone.spread.pods.mode)) ? self.scheduling.zone.spread.pods.mode : 'Disabled') == 'Disabled' )",message="zone.pinning cannot be combined with a non-Disabled zone.spread.shard, primaries, or pods: pinning already assigns every pod a fixed zone, which a zone spread constraint can contradict",fieldPath=".scheduling.zone.pinning",reason="FieldValueForbidden"
//
// zone.pinning: the zone list is immutable while set (changing it reassigns nearly every pod); removal and re-adding are allowed.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.scheduling) || !has(oldSelf.scheduling.zone) || !has(oldSelf.scheduling.zone.pinning) || !has(self.scheduling) || !has(self.scheduling.zone) || !has(self.scheduling.zone.pinning) || self.scheduling.zone.pinning.zones == oldSelf.scheduling.zone.pinning.zones",message="zone.pinning.zones is immutable while set: changing it reassigns nearly every pod. Remove zone.pinning, reconcile, then re-add it with the new list",fieldPath=".scheduling.zone.pinning.zones",reason="FieldValueForbidden"
//
// zone.pinning: reject a passthrough nodeSelector that sets the zone key the pinning render owns.
// +kubebuilder:validation:XValidation:rule="!has(self.scheduling) || !has(self.scheduling.zone) || !has(self.scheduling.zone.pinning) || !has(self.scheduling.nodeSelector) || !('topology.kubernetes.io/zone' in self.scheduling.nodeSelector)",message="scheduling.nodeSelector cannot set topology.kubernetes.io/zone while zone.pinning is set: pinning renders that key itself, and the curated value would overwrite yours",fieldPath=".scheduling.nodeSelector",reason="FieldValueForbidden"
//
// discovery: Hostname announce needs stable StatefulSet pod names.
// +kubebuilder:validation:XValidation:rule="!has(self.networking) || !has(self.networking.discovery) || !has(self.networking.discovery.preferredEndpointType) || self.networking.discovery.preferredEndpointType != 'Hostname' || !has(self.workloadType) || self.workloadType == 'StatefulSet'",message="networking.discovery.preferredEndpointType Hostname requires workloadType StatefulSet (or omit workloadType for the StatefulSet default)",fieldPath=".networking.discovery.preferredEndpointType",reason="FieldValueForbidden"
type ValkeyClusterSpec struct {

	// Override the default Valkey image
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Image *string `json:"image,omitempty"`

	// ImagePullSecrets is a list of references to Secrets in the same namespace used for
	// pulling any of the images (Valkey server, metrics exporter, and any additional
	// containers) from private registries.
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// The number of shards groups. Each shard group contains one primary and N replicas.
	// The maximum is 16384, the hash slot count. A shard with no slots is never
	// Ready, and status.failback stores at most one entry per shard.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16384
	Shards int32 `json:"shards,omitempty"`

	// Deprecated: use replicasPerShard, which has the same meaning. A spec
	// cannot set both. A new or changed value is rejected. Removing it
	// requires replicasPerShard set to this same count in that update.
	// An unset replicasPerShard counts as 0.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// The number of replicas in each shard, in addition to its primary.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ReplicasPerShard *int32 `json:"replicasPerShard,omitempty"`

	// Override resource requirements for the Valkey container in each pod
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Scheduling groups pod placement configuration (affinity, node selector,
	// tolerations, topology spread constraints, priority class) for the
	// cluster's pods.
	// +optional
	Scheduling *SchedulingSpec `json:"scheduling,omitempty"`

	// Metrics exporter options
	// +default={"enabled": true}
	// +optional
	Exporter *ExporterSpec `json:"exporter,omitempty"`

	// WorkloadType specifies whether ValkeyNodes create StatefulSets or Deployments.
	// +default="StatefulSet"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="workloadType is immutable",reason="FieldValueForbidden"
	// +optional
	WorkloadType *WorkloadType `json:"workloadType,omitempty"`

	// Persistence defines durable storage that is propagated to each ValkeyNode.
	// +optional
	Persistence *PersistenceSpec `json:"persistence,omitempty"`

	// Bootstrap seeds this cluster from an existing Valkey/Redis Cluster. The
	// new nodes join the source cluster as replicas of its primaries and are
	// promoted at cutover. Set it at creation only.
	// +kubebuilder:validation:XValidation:rule="self.source == oldSelf.source",message="bootstrap.source is immutable",fieldPath=".source",reason="FieldValueForbidden"
	// +kubebuilder:validation:XValidation:rule="self.stage == oldSelf.stage || oldSelf.stage == 'Bootstrap' || (oldSelf.stage == 'Cutover' && self.stage == 'Complete')",message="bootstrap.stage can only move forward: Bootstrap, Cutover, Complete",fieldPath=".stage",reason="FieldValueForbidden"
	// +optional
	Bootstrap *BootstrapSpec `json:"bootstrap,omitempty"`

	// Valkey users managed by the operator.
	//
	// Deprecated: use spec.acl.users. A new or changed value is rejected.
	// Removing it requires every user name on spec.acl.users in that update.
	//
	// +listType=map
	// +listMapKey=name
	// +optional
	Users []UserAclSpec `json:"users,omitempty"`

	// ACL configures the Valkey access control the operator manages.
	// +optional
	ACL *ACLSpec `json:"acl,omitempty"`

	// Additional containers or overrides for existing containers, applied using strategic merge patch
	// +kubebuilder:validation:MaxItems=10
	// +listType=map
	// +listMapKey=name
	// +optional
	// +kubebuilder:validation:XValidation:rule="!self.exists(c, c.name == 'server-init')",message="container name 'server-init' is reserved for the operator-managed init container",reason="FieldValueForbidden"
	Containers []corev1.Container `json:"containers,omitempty"`

	// Probes tunes the startup, liveness and readiness probes of the server
	// container. Unset fields keep the operator defaults, and a change rolls
	// the pods. spec.containers patches are applied afterwards.
	// +optional
	Probes *ProbesSpec `json:"probes,omitempty"`

	// The operator sets the reserved keys itself, apart from the client announce addresses.
	// A user value would be overridden, and the user would get no signal.
	// The client announce addresses need a different value on each node, which spec.config cannot express.
	// Keys are compared in lowercase, because Valkey ignores key case.
	// Valkey trims and unquotes keys, so the format rule stops " port" from bypassing the reserved list.
	// MaxProperties is high on purpose.
	// The API server costs the rules below against the largest map the schema allows, so they need a bound.
	// Raising a bound later is compatible. Lowering it is not.

	// Config holds additional Valkey configuration parameters.
	// Keys the operator owns are rejected. See docs/valkeycluster.md for the list.
	// Keys may contain only lowercase letters, digits, '.', '_' and '-'.
	// An unchanged stored value stays valid.
	// +kubebuilder:validation:MaxProperties=1000
	// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || (self.all(key, !(key.lowerAscii() in ['aclfile','cluster-allow-replica-migration','cluster-announce-client-ipv4','cluster-announce-client-ipv6','cluster-announce-hostname','cluster-announce-ip','cluster-config-file','cluster-enabled','cluster-preferred-endpoint-type','cluster-replica-validity-factor','cluster-slave-validity-factor','dir','masterauth','masteruser','port','primaryauth','primaryuser','protected-mode','shutdown-on-sigterm','tls-auth-clients','tls-auth-clients-user','tls-ca-cert-file','tls-cert-file','tls-cluster','tls-key-file','tls-port','tls-replication'])))",optionalOldSelf=true,message="spec.config must not set operator-owned keys: the operator sets these itself, or reserves them because each node needs its own value. A user value would be ignored, would break its connection to the nodes, or would send clients to the wrong node. See docs/valkeycluster.md for the full list"
	// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || (self.all(key, key.matches('^[a-z0-9._-]+$')))",optionalOldSelf=true,message="spec.config keys may contain only lowercase letters, digits, '.', '_' and '-'. Valkey unquotes and trims keys, so quoted or padded keys are rejected. The operator matches keys as written, so they must be lowercase"
	// +optional
	Config map[string]string `json:"config,omitempty"`

	// TerminationGracePeriodSeconds is the pod termination grace period for the
	// Valkey nodes. It must give the graceful CLUSTER FAILOVER triggered on
	// SIGTERM (shutdown-on-sigterm) enough time to hand the shard off to a
	// replica before SIGKILL. When unset, the operator derives a safe default
	// from cluster-manual-failover-timeout. A value below that derived minimum
	// is honoured but reported as a warning.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`

	// Networking groups how clients and peers reach cluster nodes (TLS,
	// in-cluster discovery announce, per-node Services, and later external access).
	// +optional
	Networking *NetworkingSpec `json:"networking,omitempty"`

	// PodDisruptionBudget configures the operator-managed PodDisruptionBudget(s)
	// for this cluster. When unset, the operator applies the default (Cluster) mode.
	// +optional
	PodDisruptionBudget *PodDisruptionBudgetConfig `json:"podDisruptionBudget,omitempty"`

	// Override the PodSecurityContext applied to each ValkeyNode pod of the cluster.
	// When set, this overrides the default PodSecurityContext.
	// +optional
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`

	// ServiceAccountName specifies the name of the ServiceAccount to use for
	// ValkeyCluster pods. If unset, the namespace's default ServiceAccount is used.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ServiceAccountName *string `json:"serviceAccountName,omitempty"`

	// PodMetadata adds labels and annotations to every Valkey pod of the cluster.
	// They are not part of the workload selector, so they can be changed at any
	// time; a change rolls the pods. Keys the operator sets itself are rejected.
	// +optional
	PodMetadata *EmbeddedObjectMetadata `json:"podMetadata,omitempty"`

	// Failover configures how the operator moves the primary role between the
	// members of a shard.
	// +optional
	Failover *FailoverSpec `json:"failover,omitempty"`
}

// FailbackMode selects whether the operator fails a shard back to its
// node-index 0 member. Additional values may be added in future versions;
// clients must handle unknown values by falling back to Disabled.
// +kubebuilder:validation:Enum=Enabled;Disabled
type FailbackMode string

const (
	// FailbackEnabled fails each shard back to its node-index 0 member.
	FailbackEnabled FailbackMode = "Enabled"
	// FailbackDisabled leaves the primary wherever the last failover put it.
	FailbackDisabled FailbackMode = "Disabled"
)

// FailoverSpec configures how the operator moves the primary role
// between the members of a shard.
type FailoverSpec struct {
	// Failback returns each shard's primary role to its node-index 0 member
	// after a failover moved it away.
	// +optional
	Failback *FailbackSpec `json:"failback,omitempty"`
}

// FailbackSpec configures primary failback.
//
// A shard fails back with a graceful CLUSTER FAILOVER sent to its node-index 0
// member once that member is a Ready replica in sync with the primary. When the
// operator moved the primary itself to roll a pod, the shard fails back as soon
// as the rolled member has synced, while the roll goes on. After any other
// failover it waits until the member has stayed synced for QuietPeriodSeconds
// and the rest of the cluster is healthy.
type FailbackSpec struct {
	// Mode turns failback on or off. Defaults to Disabled.
	// +optional
	Mode *FailbackMode `json:"mode,omitempty"`

	// QuietPeriodSeconds is how long the node-index 0 member has to stay a
	// synced replica before the shard fails back to it after a failover the
	// operator did not start. It keeps a member that keeps restarting from
	// taking the primary role back each time it comes up, and it is also the
	// wait after a failed attempt. Defaults to 300.
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=86400
	// +optional
	QuietPeriodSeconds *int32 `json:"quietPeriodSeconds,omitempty"`
}

const defaultFailbackQuietPeriodSeconds = 300

// FailbackEnabled reports whether the operator fails shards back to their
// node-index 0 member. Only Enabled opts in.
func (s ValkeyClusterSpec) FailbackEnabled() bool {
	return s.Failover != nil && s.Failover.Failback != nil && ptr.Deref(s.Failover.Failback.Mode, "") == FailbackEnabled
}

// FailbackQuietPeriodSeconds returns spec.failover.failback.quietPeriodSeconds,
// or its default when unset.
func (s ValkeyClusterSpec) FailbackQuietPeriodSeconds() int32 {
	if s.Failover == nil || s.Failover.Failback == nil || s.Failover.Failback.QuietPeriodSeconds == nil {
		return defaultFailbackQuietPeriodSeconds
	}
	return *s.Failover.Failback.QuietPeriodSeconds
}

// PreferredEndpointType mirrors valkey's cluster-preferred-endpoint-type directive.
// +kubebuilder:validation:Enum=IP;Hostname
type PreferredEndpointType string

const (
	// PreferredEndpointTypeIP announces pod IPs (default).
	PreferredEndpointTypeIP PreferredEndpointType = "IP"
	// PreferredEndpointTypeHostname announces stable per-pod DNS names under the
	// cluster headless Service.
	PreferredEndpointTypeHostname PreferredEndpointType = "Hostname"

	// DefaultClusterDomain matches kubelet --cluster-domain when the CR omits
	// networking.clusterDomain. Announce and TLS FQDNs have no trailing dot.
	DefaultClusterDomain = "cluster.local"
)

// NetworkingSpec groups connectivity configuration for the cluster.
type NetworkingSpec struct {
	// ClusterDomain is the DNS suffix kubelet publishes Service DNS under
	// (kubelet --cluster-domain). Used when building Hostname announce FQDNs
	// and the default TLS ServerName. Must match the cluster. Default cluster.local.
	// +default="cluster.local"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*\.?$`
	// +optional
	ClusterDomain *string `json:"clusterDomain,omitempty"`

	// Discovery configures in-cluster endpoint announcement after CLUSTER SLOTS.
	// +optional
	Discovery *DiscoverySpec `json:"discovery,omitempty"`

	// TLS configuration for the cluster.
	// +optional
	TLS *TLSSpec `json:"tls,omitempty"`

	// PerNodeServices opts in to one ClusterIP Service per node.
	// Omit it to create none. Each Service selects that one pod.
	// Announce settings are unchanged.
	// +optional
	PerNodeServices *PerNodeServicesSpec `json:"perNodeServices,omitempty"`
}

// PerNodeServicesSpec is empty. Presence turns per-node Services on.
type PerNodeServicesSpec struct{}

// DiscoverySpec configures how nodes announce themselves for in-cluster clients.
type DiscoverySpec struct {
	// PreferredEndpointType selects IP (default) or Hostname announcement.
	// Hostname uses per-pod DNS under the cluster headless Service
	// (<pod>.<headless>.<namespace>.svc.<clusterDomain>) and requires
	// workloadType StatefulSet (or the default).
	// +default="IP"
	// +optional
	PreferredEndpointType *PreferredEndpointType `json:"preferredEndpointType,omitempty"`
}

// TLSAuthClients controls how Valkey treats incoming client TLS certificates.
// API enum values are mapped to Valkey `tls-auth-clients` directive values.
// +kubebuilder:validation:Enum=Required;Optional;Disabled
type TLSAuthClients string

const (
	// TLSAuthClientsOptional accepts both authenticated and unauthenticated clients.
	// Maps to `tls-auth-clients optional`.
	TLSAuthClientsOptional TLSAuthClients = "Optional"
	// TLSAuthClientsRequired enforces mTLS - clients must present a certificate
	// signed by the configured CA. Maps to `tls-auth-clients yes`.
	TLSAuthClientsRequired TLSAuthClients = "Required"
	// TLSAuthClientsDisabled disables client certificate processing entirely.
	// Maps to `tls-auth-clients no`.
	TLSAuthClientsDisabled TLSAuthClients = "Disabled"
)

// TLSAuthClientsUser controls how Valkey maps an authenticated client
// certificate to an ACL user. It mirrors the Valkey `tls-auth-clients-user` directive.
// +kubebuilder:validation:Enum=CN;URI;Disabled
type TLSAuthClientsUser string

const (
	// TLSAuthClientsUserCN maps the certificate's Common Name (CN) to an
	// ACL username. Pair with `clientAuth.mode: Required` to enforce mTLS.
	// Requires Valkey >= 9.0.
	TLSAuthClientsUserCN TLSAuthClientsUser = "CN"
	// TLSAuthClientsUserURI maps the first URI from the certificate's
	// Subject Alternative Name (SAN) that matches a Valkey ACL username.
	// Requires Valkey >= 9.1.
	TLSAuthClientsUserURI TLSAuthClientsUser = "URI"
	// TLSAuthClientsUserDisabled disables certificate-to-user mapping (default).
	TLSAuthClientsUserDisabled TLSAuthClientsUser = "Disabled"
)

// TLSClientAuthSpec configures client certificate authentication for incoming
// TLS connections.
// +kubebuilder:validation:XValidation:rule="!(has(self.mode) && self.mode == 'Disabled' && has(self.certificateUser) && self.certificateUser != 'Disabled')",message="certificateUser has no effect when mode=Disabled: Valkey ignores client certificates in that mode",fieldPath=".certificateUser",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="!(has(self.mode) && self.mode == 'Disabled' && has(self.ca) && size(self.ca) > 0)",message="ca has no effect when mode=Disabled: Valkey ignores client certificates in that mode",fieldPath=".ca",reason="FieldValueForbidden"
type TLSClientAuthSpec struct {
	// Mode controls whether clients must authenticate with a TLS certificate.
	// `Required` enforces mTLS, `Optional` allows both authenticated and
	// unauthenticated clients, and `Disabled` turns client certificate processing
	// off entirely.
	// Defaults to `Optional`.
	// +default="Optional"
	// +optional
	Mode *TLSAuthClients `json:"mode,omitempty"`

	// CertificateUser configures how Valkey maps an authenticated client
	// certificate to an ACL user. Set to `CN` to use the certificate's Common Name
	// (requires Valkey >= 9.0), or `URI` to use the first matching URI from the
	// certificate's Subject Alternative Name (SAN) (requires Valkey >= 9.1).
	// Defaults to `Disabled`, which leaves the directive unset.
	// +default="Disabled"
	// +optional
	CertificateUser *TLSAuthClientsUser `json:"certificateUser,omitempty"`

	// CA lists additional trust roots for verifying client certificates, for
	// clients whose certificates are issued by a different CA than the server
	// certificate. Each entry names a Secret or a ConfigMap, and the key in it
	// holding the roots (default `ca.crt`) as PEM certificates or a SPIFFE
	// trust bundle.
	//
	// The operator merges the server secret's `ca.crt` with the roots under
	// each entry's key, in list order and without duplicates, into the
	// operator-managed `valkey-<cluster>-tls-trust` Secret, and nodes verify clients
	// and peers against that bundle. The server root always stays in the
	// bundle, since peers present the server certificate on the cluster bus
	// and replication links.
	//
	// The operator re-reads these sources on every reconcile, and nodes reload
	// a changed bundle live, without a restart. SPIRE's
	// bundle ConfigMap can be referenced as is, with its key (`bundle.spiffe`
	// or `bundle.crt`).
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	CA []TrustSource `json:"ca,omitempty"`
}

// TrustSource references CA certificates held in a Secret or a ConfigMap.
// Exactly one of secretName and configMapName must be set.
// +kubebuilder:validation:ExactlyOneOf=secretName;configMapName
type TrustSource struct {
	// SecretName is the name of a Secret holding the roots. The Secret type
	// does not matter.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SecretName *string `json:"secretName,omitempty"`

	// ConfigMapName is the name of a ConfigMap holding the roots, as SPIRE and
	// trust-manager publish bundles.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ConfigMapName *string `json:"configMapName,omitempty"`

	// Key is the key holding the roots. Defaults to `ca.crt`. Its contents are
	// either PEM certificates or a SPIFFE trust bundle (a JWK Set, as SPIRE
	// publishes under `bundle.spiffe`); the operator tells them apart by their
	// content and, for a SPIFFE bundle, uses the `x5c` certificate of every
	// key whose `use` is `x509-svid`.
	// +default="ca.crt"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	// +optional
	Key *string `json:"key,omitempty"`
}

// EffectiveMode returns mode, defaulting to Optional when unset.
func (s *TLSClientAuthSpec) EffectiveMode() TLSAuthClients {
	if s == nil || ptr.Deref(s.Mode, "") == "" {
		return TLSAuthClientsOptional
	}
	return *s.Mode
}

// EffectiveCertificateUser returns certificateUser, defaulting to Disabled when unset.
func (s *TLSClientAuthSpec) EffectiveCertificateUser() TLSAuthClientsUser {
	if s == nil || ptr.Deref(s.CertificateUser, "") == "" {
		return TLSAuthClientsUserDisabled
	}
	return *s.CertificateUser
}

// TLSSpec defines the TLS configuration for ValkeyCluster.
type TLSSpec struct {
	// ServerName is the hostname used for TLS verification when the operator
	// connects to a node by pod IP. When unset, the operator uses
	// valkey-<name>.<namespace>.svc.<clusterDomain> (default cluster.local).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="must be a valid DNS-1123 subdomain (lowercase alphanumerics, '-' and '.', starting and ending with an alphanumeric)"
	ServerName *string `json:"serverName,omitempty"`

	// Certificates holds the certificate slots used by the cluster.
	// +required
	Certificates TLSCertificates `json:"certificates,omitzero"`

	// ClientAuth configures client certificate authentication. When omitted,
	// mode defaults to `Optional` and certificateUser defaults to `Disabled`.
	// +optional
	ClientAuth *TLSClientAuthSpec `json:"clientAuth,omitempty"`
}

// ClientAuthMode returns the effective client-auth mode for t.
func (t *TLSSpec) ClientAuthMode() TLSAuthClients {
	if t == nil {
		return TLSAuthClientsOptional
	}
	return t.ClientAuth.EffectiveMode()
}

// ClientAuthCertificateUser returns the effective certificate-to-user mapping for t.
func (t *TLSSpec) ClientAuthCertificateUser() TLSAuthClientsUser {
	if t == nil {
		return TLSAuthClientsUserDisabled
	}
	return t.ClientAuth.EffectiveCertificateUser()
}

// ClientAuthCA returns the additional client trust sources for t, or nil.
func (t *TLSSpec) ClientAuthCA() []TrustSource {
	if t == nil || t.ClientAuth == nil {
		return nil
	}
	return t.ClientAuth.CA
}

// TLSCertificates groups the certificate slots for a ValkeyCluster. Today
// `server` is the only slot; the trust-source, outbound-identity and
// control-plane-identity slots land in later phases of #360.
type TLSCertificates struct {
	// Server is the node identity presented to clients and peers, and the
	// trust root for the cluster. The referenced secret must contain:
	//
	// - `ca.crt`: The certificate authority.
	// - `tls.crt`: The certificate (or a chain).
	// - `tls.key`: The private key to the first certificate in the certificate chain.
	// +required
	Server CertificateSource `json:"server,omitzero"`
}

// GetTLS returns the cluster TLS config from spec.networking.tls, or nil.
func (c *ValkeyCluster) GetTLS() *TLSSpec {
	if c == nil || c.Spec.Networking == nil {
		return nil
	}
	return c.Spec.Networking.TLS
}

// GetPreferredEndpointType returns discovery preferred endpoint type, default IP.
func (c *ValkeyCluster) GetPreferredEndpointType() PreferredEndpointType {
	if c == nil || c.Spec.Networking == nil || c.Spec.Networking.Discovery == nil ||
		ptr.Deref(c.Spec.Networking.Discovery.PreferredEndpointType, "") == "" {
		return PreferredEndpointTypeIP
	}
	return *c.Spec.Networking.Discovery.PreferredEndpointType
}

// GetClusterDomain returns networking.clusterDomain, default cluster.local.
func (c *ValkeyCluster) GetClusterDomain() string {
	if c == nil || c.Spec.Networking == nil || ptr.Deref(c.Spec.Networking.ClusterDomain, "") == "" {
		return DefaultClusterDomain
	}
	return *c.Spec.Networking.ClusterDomain
}

// GetReplicasPerShard returns spec.replicasPerShard, or the deprecated
// spec.replicas when replicasPerShard is unset. CEL rejects a spec that sets
// both, and an unset field reads as 0, so the non-zero field wins.
func (c *ValkeyCluster) GetReplicasPerShard() int32 {
	if ptr.Deref(c.Spec.ReplicasPerShard, 0) != 0 {
		return *c.Spec.ReplicasPerShard
	}
	return c.Spec.Replicas
}

// PrefersHostnameAnnounce reports whether discovery announces hostnames.
func (c *ValkeyCluster) PrefersHostnameAnnounce() bool {
	return c.GetPreferredEndpointType() == PreferredEndpointTypeHostname
}

// PerNodeServicesEnabled reports whether per-node ClusterIP Services are requested.
func (c *ValkeyCluster) PerNodeServicesEnabled() bool {
	return c != nil && c.Spec.Networking != nil && c.Spec.Networking.PerNodeServices != nil
}

// CertificateSource references a certificate and its private key. Today the
// only source is a Secret; future sources (cert-manager, operator-generated)
// are added as sibling fields forming a union where exactly one may be set.
type CertificateSource struct {
	// SecretName is the name of the secret.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretName string `json:"secretName,omitempty"`
}

type ExporterSpec struct {

	// Override the default exporter image
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Image *string `json:"image,omitempty"`

	// Override resource requirements for the exporter container in each pod
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Enable or disable the exporter sidecar container. Unset means enabled
	// on a ValkeyCluster; a ValkeyNode runs the sidecar only on an explicit
	// true, which the cluster controller propagates when enabled.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Override the SecurityContext applied to the exporter sidecar container.
	// +optional
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty"`

	// Additional cmdline arguments passed to exporter sidecar container.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=4096
	// +listType=atomic
	// +optional
	Args []string `json:"args,omitempty"`
}

// ExporterEnabled resolves the cluster-level default: a nil
// spec.exporter.enabled means enabled, so overriding any other exporter
// field keeps the sidecar.
func (s ValkeyClusterSpec) ExporterEnabled() bool {
	return s.Exporter == nil || s.Exporter.Enabled == nil || *s.Exporter.Enabled
}

// ACLUsers returns spec.acl.users when set, otherwise the converted
// spec.users. The result is a deep copy and can be modified freely.
func (s ValkeyClusterSpec) ACLUsers() []ACLUserSpec {
	if s.ACL != nil && len(s.ACL.Users) > 0 {
		users := make([]ACLUserSpec, 0, len(s.ACL.Users))
		for _, u := range s.ACL.Users {
			users = append(users, *u.DeepCopy())
		}
		return users
	}
	users := make([]ACLUserSpec, 0, len(s.Users))
	for _, u := range s.Users {
		users = append(users, u.ToACLUser())
	}
	return users
}

// SystemPasswordRotationInterval returns how long an internal user's password
// stays current, or zero when spec.acl.systemUsers.passwordRotation is unset.
func (s ValkeyClusterSpec) SystemPasswordRotationInterval() time.Duration {
	if s.ACL == nil || s.ACL.SystemUsers == nil || s.ACL.SystemUsers.PasswordRotation == nil {
		return 0
	}
	return time.Duration(ptr.Deref(s.ACL.SystemUsers.PasswordRotation.IntervalDays, 0)) * 24 * time.Hour
}

// ValkeyClusterStatus defines the observed state of ValkeyCluster.
type ValkeyClusterStatus struct {
	// State provides a high-level summary of the cluster's current state.
	// +default="Initializing"
	// +optional
	State *ClusterState `json:"state,omitempty"`

	// Reason provides a brief machine-readable explanation for the current state.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Reason *string `json:"reason,omitempty"`

	// Message provides human-readable details about the current state.
	// +kubebuilder:validation:MaxLength=32768
	// +optional
	Message *string `json:"message,omitempty"`

	// Shards represents the number of shards currently formed in the cluster.
	// +default=0
	// +optional
	Shards *int32 `json:"shards,omitempty"`

	// ReadyShards represents the number of shards that are fully healthy.
	// +default=0
	// +optional
	ReadyShards *int32 `json:"readyShards,omitempty"`

	// Conditions represent the current state of the ValkeyCluster resource.
	// Standard condition types:
	// - "Ready": the cluster is fully functional and serving traffic
	// - "Progressing": the cluster is being created, updated, or scaled
	// - "Degraded": the cluster is impaired but may be partially functional
	// Valkey-specific condition types:
	// - "ClusterFormed": all nodes have joined and meet the shard/replica layout
	// - "SlotsAssigned": all 16384 hash slots are assigned to primaries
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Failback lists the shards whose primary is away from their node-index 0
	// member, with what the operator knows about failing them back.
	// At most one entry per shard. The maximum is 16384, the hash slot count,
	// because a shard with no slots is never Ready. spec.shards uses the same maximum.
	// +kubebuilder:validation:MaxItems=16384
	// +listType=map
	// +listMapKey=shard
	// +optional
	Failback []ShardFailbackStatus `json:"failback,omitempty"`
}

// ShardFailbackStatus tracks a shard whose primary is away from its
// node-index 0 member.
type ShardFailbackStatus struct {
	// Shard is the shard index.
	// +required
	Shard int32 `json:"shard"`

	// Cause identifies what moved the primary off the node-index 0 member.
	// +required
	Cause FailbackCause `json:"cause,omitempty"`

	// ReplicaSyncedTime is when the node-index 0 member last became a Ready
	// replica in sync with the primary. Unset while it is not one.
	// +optional
	ReplicaSyncedTime *metav1.Time `json:"replicaSyncedTime,omitempty"`

	// LastAttemptTime records when the most recent unsuccessful failback
	// attempt ended. A successful failback removes the shard's entry.
	// +optional
	LastAttemptTime *metav1.Time `json:"lastAttemptTime,omitempty"`
}

// FailbackCause describes why a shard's primary moved off node-index 0.
// Additional values may be added in future versions; clients must handle
// unknown values gracefully.
// +kubebuilder:validation:Enum=Roll;Unplanned
type FailbackCause string

const (
	// FailbackCauseRoll means a proactive failover moved the primary to roll node-index 0.
	FailbackCauseRoll FailbackCause = "Roll"
	// FailbackCauseUnplanned covers other displacements.
	FailbackCauseUnplanned FailbackCause = "Unplanned"
)

const (
	ConditionReady         = "Ready"
	ConditionProgressing   = "Progressing"
	ConditionDegraded      = "Degraded"
	ConditionClusterFormed = "ClusterFormed"
	ConditionSlotsAssigned = "SlotsAssigned"
	// ConditionConfigurationWarning flags a spec value the operator accepted but
	// considers risky, for example a terminationGracePeriodSeconds too short for
	// graceful failover, or a deprecated field.
	ConditionConfigurationWarning = "ConfigurationWarning"
	// ConditionTLSEndpointWarning flags TLS with IP announce (including default
	// IP). Non-blocking: Ready may stay True. Prefer Hostname announce with DNS SANs.
	ConditionTLSEndpointWarning = "TLSEndpointWarning"
	// ConditionNodesUnreachable names the pods the operator could not query
	// this pass, and the primaries whose slots stay assigned to them because
	// the operator could not reach them. Non-blocking: Ready may stay True.
	ConditionNodesUnreachable = "NodesUnreachable"
	// ConditionExporterPasswordHeld is set while _exporter.previous is still
	// accepted more than five minutes after the switch, and names the pods to
	// restart. Non-blocking: the other system passwords keep rotating.
	ConditionExporterPasswordHeld = "ExporterPasswordHeld"
	// ConditionTLSConfigured reports whether the operator-managed TLS trust
	// bundle is in place. Set only while spec.networking.tls.clientAuth.ca is
	// non-empty.
	ConditionTLSConfigured = "TLSConfigured"
	// ConditionReconciliationPaused is True while the cluster carries the
	// AnnotationPauseReconciliation annotation and the operator leaves it alone.
	ConditionReconciliationPaused = "ReconciliationPaused"

	// ConditionPrimaryDisplaced is True while a shard's primary is not its
	// node-index 0 member. The reason says what failback is waiting for.
	ConditionPrimaryDisplaced = "PrimaryDisplaced"
)

const (
	// ReasonTrustBundleReady is used with ConditionTLSConfigured=True when
	// valkey-<cluster>-tls-trust holds the server root and every clientAuth.ca root.
	ReasonTrustBundleReady = "TrustBundleReady"
	// ReasonTrustSourceNotFound is used with ConditionTLSConfigured=False when
	// a source Secret or ConfigMap, or its configured key, does not exist. The
	// trust Secret keeps its last good roots.
	ReasonTrustSourceNotFound = "TrustSourceNotFound"
	// ReasonTrustSourceInvalid is used with ConditionTLSConfigured=False when a
	// source's key holds neither PEM certificates nor a SPIFFE bundle with an
	// X.509 authority. The trust Secret keeps its last good roots.
	ReasonTrustSourceInvalid = "TrustSourceInvalid"
	// ReasonTrustBundleConflict is used with ConditionTLSConfigured=False when
	// a Secret named valkey-<cluster>-tls-trust exists but this cluster does not
	// control it. Nodes stay on the server root.
	ReasonTrustBundleConflict = "TrustBundleConflict"
	// ReasonTrustBundlePending is used with ConditionTLSConfigured=False while
	// new roots are held back until every node confirms the current ACL. The
	// trust Secret keeps its current roots meanwhile.
	ReasonTrustBundlePending = "TrustBundlePending"
	// ReasonTrustBundleRejected is used with ConditionTLSConfigured=False when
	// the API server refuses to store the trust Secret, for example because it
	// is over the size limit or an admission policy denies it. The trust Secret
	// keeps its current contents and the rest of the reconcile carries on.
	ReasonTrustBundleRejected = "TrustBundleRejected"
)

// AnnotationPauseReconciliation pauses reconciliation of a ValkeyCluster while
// its value is exactly "true". The operator copies it onto the ValkeyNodes of a
// paused cluster and removes it from them when the cluster resumes.
const AnnotationPauseReconciliation = "valkey.io/pause-reconciliation"

// ReasonPauseAnnotationSet is the reason of ConditionReconciliationPaused.
const ReasonPauseAnnotationSet = "PauseAnnotationSet"

const (
	// Common reasons for conditions
	ReasonInitializing        = "Initializing"
	ReasonReconciling         = "Reconciling"
	ReasonClusterHealthy      = "ClusterHealthy"
	ReasonServiceError        = "ServiceError"
	ReasonConfigMapError      = "ConfigMapError"
	ReasonValkeyNodeError     = "ValkeyNodeError"
	ReasonValkeyNodeListError = "ValkeyNodeListError"
	ReasonAddingNodes         = "AddingNodes"
	ReasonNodeAddFailed       = "NodeAddFailed"
	// ReasonExporterNotRestarted is used with ConditionExporterPasswordHeld.
	ReasonExporterNotRestarted          = "ExporterNotRestarted"
	ReasonMissingShards                 = "MissingShards"
	ReasonMissingReplicas               = "MissingReplicas"
	ReasonReconcileComplete             = "ReconcileComplete"
	ReasonTopologyComplete              = "TopologyComplete"
	ReasonAllSlotsAssigned              = "AllSlotsAssigned"
	ReasonSlotsUnassigned               = "SlotsUnassigned"
	ReasonGracePeriodTooShort           = "GracePeriodTooShort"
	ReasonStartupProbeTooShort          = "StartupProbeTooShort"
	ReasonPrimaryLost                   = "PrimaryLost"
	ReasonAwaitingManualTakeover        = "AwaitingManualTakeover"
	ReasonNoSlots                       = "NoSlotsAvailable"
	ReasonRebalancingSlots              = "RebalancingSlots"
	ReasonRebalanceFailed               = "RebalanceFailed"
	ReasonScaleInBlocked                = "ScaleInBlocked"
	ReasonACLApplyFailed                = "ACLApplyFailed"
	ReasonUsersAclError                 = "UsersACLError"
	ReasonSystemPasswordSecretMissing   = "SystemPasswordSecretMissing"
	ReasonUpdatingNodes                 = "UpdatingNodes"
	ReasonSystemUsersAclError           = "SystemUsersACLError"
	ReasonPodDisruptionBudgetError      = "PodDisruptionBudgetError"
	ReasonPodUnschedulable              = "PodUnschedulable"
	ReasonUnsupportedConfigDirective    = "UnsupportedConfigDirective"
	ReasonMultipleConfigurationWarnings = "MultipleConfigurationWarnings"
	// ReasonDeprecatedField is used with ConditionConfigurationWarning when the
	// spec uses a field that still works but is scheduled for removal.
	ReasonDeprecatedField               = "DeprecatedField"
	ReasonServiceAccountNotFound        = "ServiceAccountNotFound"
	ReasonServiceAccountLookupFailed    = "ServiceAccountLookupFailed"
	ReasonFailbackDisabled              = "FailbackDisabled"
	ReasonFailbackWaitingForReplica     = "FailbackWaitingForReplica"
	ReasonFailbackWaitingForQuietPeriod = "FailbackWaitingForQuietPeriod"
	ReasonFailbackWaitingForCluster     = "FailbackWaitingForCluster"
	// ReasonTLSWithIPAnnounce is used with ConditionTLSEndpointWarning when TLS
	// is enabled and preferred endpoint type is IP (default or explicit).
	ReasonTLSWithIPAnnounce = "TLSWithIPAnnounce"
	// ReasonSlotsHeldForUnreachablePrimary is used with ConditionNodesUnreachable
	// when a replica still follows a primary the operator could not reach, so
	// that primary's slots stay assigned to it. If it is down, they stay
	// unserved until a replica takes over, by Valkey's failover or a manual one.
	ReasonSlotsHeldForUnreachablePrimary = "SlotsHeldForUnreachablePrimary"
	// ReasonNodeQueryFailed is used with ConditionNodesUnreachable when the
	// operator could not query a pod: the connection failed, or a cluster
	// command returned an error or an empty reply.
	ReasonNodeQueryFailed = "NodeQueryFailed"
	// ReasonTrustBundleError is used with ConditionReady when the operator
	// cannot read a trust source or write valkey-<cluster>-tls-trust.
	ReasonTrustBundleError = "TrustBundleError"
	// ReasonOperatorAuthenticationFailed is used with ConditionDegraded, Ready
	// and Progressing when a node rejects the operator's _operator password.
	ReasonOperatorAuthenticationFailed = "OperatorAuthenticationFailed"

	// ReasonUsersACLUnresolved marks Degraded when a user's password Secret or key
	// is missing on a cluster with an aclfile. Nodes keep the last applied aclfile
	// while topology work continues.
	ReasonUsersACLUnresolved = "UsersACLUnresolved"

	// ReasonInitialSyncGateFailed names the Warning event when the operator
	// cannot write the valkey.io/initial-sync-complete readiness gate on a pod,
	// and is used with Ready and Progressing while such a failure holds the
	// node walk.
	ReasonInitialSyncGateFailed = "InitialSyncGateFailed"

	// ReasonSplitClusterBlocked is used with ConditionDegraded, Ready,
	// Progressing, and Warning events when disjoint cluster partitions cannot
	// be merged automatically because they have overlapping slot ownership or
	// active peers outside this cluster.
	ReasonSplitClusterBlocked = "SplitClusterBlocked"

	// ReasonStalePrimaryClaimsSlots is used with ConditionDegraded and Warning
	// events when a node still claims a shard's slots with a lower config epoch
	// than the shard's primary, as a primary cut off from the cluster bus does
	// once its replica is promoted. Writes it accepts are lost when it rejoins.
	ReasonStalePrimaryClaimsSlots = "StalePrimaryClaimsSlots"

	// ReasonSlotOwnershipConflict is used with ConditionDegraded, Ready,
	// Progressing, and Warning events when nodes claim a shard's slots with the
	// same config epoch, so the operator cannot tell which claim is stale. The
	// shard's roll and scale-in wait until Valkey settles it.
	ReasonSlotOwnershipConflict = "SlotOwnershipConflict"
)

// ValkeyClusterDeprecationWarning is the warning header returned for a
// request to valkey.io/v1alpha1 ValkeyCluster. v1alpha1 is removed in 2.0.
const ValkeyClusterDeprecationWarning = "valkey.io/v1alpha1 ValkeyCluster is deprecated; use valkey.io/v1beta1. v1alpha1 is removed in 2.0."

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:deprecatedversion:warning="valkey.io/v1alpha1 ValkeyCluster is deprecated; use valkey.io/v1beta1. v1alpha1 is removed in 2.0."
//
// The name rules below keep the longest derived workload name within what
// Kubernetes accepts. Every ValkeyNode gets a workload named
// valkey-<name>-<shard>-<node>. With workloadType StatefulSet, Kubernetes
// stamps each pod with a controller-revision-hash label of the StatefulSet
// name plus an 11-character suffix, and label values stop at 63 characters,
// so a StatefulSet name longer than 52 never gets a pod. The rule counts the
// digits of the highest shard index (shards - 1) and node index
// (replicasPerShard), so a scale-out that pushes an index into more digits is
// rejected too. A Deployment carries no such label; there the headless Service
// valkey-<name>, a DNS label of at most 63 characters, is the limit, until the
// indexes grow enough for the ValkeyNode name <name>-<shard>-<node>, which
// every pod carries as its app.kubernetes.io/instance label value, to reach 63
// first.
//
// Kubernetes admits a dot in a custom resource name, but the headless Service
// valkey-<name> is a DNS label and cannot hold one. The dot rule rejects it at
// creation instead of leaving the cluster at ServiceError. It skips updates,
// because the name cannot change, so a cluster that already has a dotted name
// can still be updated and deleted.

// ValkeyCluster is the Schema for the valkeyclusters API
// +kubebuilder:printcolumn:name="State",type="string",JSONPath=".status.state",description="Current state of the cluster"
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.reason",description="Reason for current state"
// +kubebuilder:printcolumn:name="Paused",type="string",JSONPath=".status.conditions[?(@.type==\"ReconciliationPaused\")].status",description="True while reconciliation is paused"
// +kubebuilder:printcolumn:name="ReadyShards",type="integer",JSONPath=".status.readyShards",description="Ready shards",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Time since creation"
// +kubebuilder:validation:XValidation:rule="(has(self.spec.workloadType) && self.spec.workloadType == 'Deployment') || size(self.metadata.name) + size(string(self.spec.shards - 1)) + size(string(has(self.spec.replicasPerShard) ? self.spec.replicasPerShard : (has(self.spec.replicas) ? self.spec.replicas : 0))) <= 43",message="metadata.name is too long: the StatefulSet name valkey-<name>-<shard>-<node> must stay within 52 characters, because Kubernetes appends an 11-character controller-revision-hash to it in a pod label limited to 63 characters"
// +kubebuilder:validation:XValidation:rule="!(has(self.spec.workloadType) && self.spec.workloadType == 'Deployment') || size(self.metadata.name) <= 56",message="metadata.name is too long: the headless Service name valkey-<name> must stay within 63 characters"
// +kubebuilder:validation:XValidation:rule="!(has(self.spec.workloadType) && self.spec.workloadType == 'Deployment') || size(self.metadata.name) + size(string(self.spec.shards - 1)) + size(string(has(self.spec.replicasPerShard) ? self.spec.replicasPerShard : (has(self.spec.replicas) ? self.spec.replicas : 0))) <= 61",message="metadata.name is too long: the ValkeyNode name <name>-<shard>-<node> is the app.kubernetes.io/instance label value of its pod and must stay within 63 characters"
// +kubebuilder:validation:XValidation:rule="!has(self.spec.networking) || !has(self.spec.networking.perNodeServices) || size(self.metadata.name) + 9 + size(string(self.spec.shards - 1)) + size(string(has(self.spec.replicasPerShard) ? self.spec.replicasPerShard : (has(self.spec.replicas) ? self.spec.replicas : 0))) <= 63",message="metadata.name is too long: the per-node Service name valkey-<name>-<shard>-<node> must stay within 63 characters"
// +kubebuilder:validation:XValidation:rule="!has(self.spec.networking) || !has(self.spec.networking.tls) || !has(self.spec.networking.tls.clientAuth) || !has(self.spec.networking.tls.clientAuth.ca) || self.spec.networking.tls.clientAuth.ca.all(s, !has(s.secretName) || s.secretName != 'valkey-%s-tls-trust'.format([self.metadata.name]))",message="clientAuth.ca cannot name valkey-<name>-tls-trust: it is the operator-managed trust bundle",fieldPath=".spec.networking.tls.clientAuth.ca",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="oldSelf.hasValue() || !self.metadata.name.contains('.')",optionalOldSelf=true,message="metadata.name must not contain '.', because the headless Service name valkey-<name> is derived from it"
// +kubebuilder:validation:XValidation:rule="!has(self.spec.networking) || !has(self.spec.networking.tls) || !has(self.spec.networking.tls.clientAuth) || !has(self.spec.networking.tls.clientAuth.ca) || size(self.spec.networking.tls.clientAuth.ca) == 0 || self.spec.networking.tls.certificates.server.secretName != 'valkey-%s-tls-trust'.format([self.metadata.name])",message="certificates.server.secretName cannot be valkey-<name>-tls-trust while clientAuth.ca is set: it is the operator-managed trust bundle",fieldPath=".spec.networking.tls.certificates.server.secretName",reason="FieldValueForbidden"
type ValkeyCluster struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ValkeyCluster
	// +required
	Spec ValkeyClusterSpec `json:"spec,omitzero"`

	// status defines the observed state of ValkeyCluster
	// +default={"state": "Initializing", "readyShards": 0}
	// +optional
	Status ValkeyClusterStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ValkeyClusterList contains a list of ValkeyCluster
type ValkeyClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ValkeyCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ValkeyCluster{}, &ValkeyClusterList{})
		return nil
	})
}

// BootstrapSpec describes an existing cluster to migrate into this ValkeyCluster.
type BootstrapSpec struct {
	// Source identifies the cluster to migrate from.
	// +required
	Source BootstrapSource `json:"source,omitzero"`

	// Stage is the step the migration is in. It only moves forward, and only
	// this field moves it: the operator never cuts over or detaches the source
	// on its own.
	//
	//   - Bootstrap: the new nodes join the source as replicas and keep
	//     syncing. Nothing is promoted, and the new nodes cannot be elected
	//     primary.
	//   - Cutover: the new nodes are promoted with a graceful failover. The
	//     source nodes stay in the cluster as replicas, so you can still roll
	//     back, and they cannot be elected primary.
	//   - Complete: the operator forgets the source nodes. Shut the source
	//     down first, or a running node can rejoin.
	//
	// +default="Bootstrap"
	// +optional
	Stage *BootstrapStage `json:"stage,omitempty"`
}

// BootstrapStage is the step a bootstrap migration is in.
// +kubebuilder:validation:Enum=Bootstrap;Cutover;Complete
type BootstrapStage string

const (
	// BootstrapStageBootstrap syncs from the source without promoting anything.
	BootstrapStageBootstrap BootstrapStage = "Bootstrap"
	// BootstrapStageCutover promotes the new nodes; the source stays as replicas.
	BootstrapStageCutover BootstrapStage = "Cutover"
	// BootstrapStageComplete forgets the source nodes.
	BootstrapStageComplete BootstrapStage = "Complete"
)

// BootstrapSource locates and authenticates against the source cluster.
type BootstrapSource struct {
	// Endpoints are seed addresses (host:port) of source nodes. One reachable
	// endpoint is enough: the full topology is discovered with CLUSTER NODES.
	// List several for redundancy; they need not be on different shards.
	// +required
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MinLength=3
	// +kubebuilder:validation:items:MaxLength=261
	// +kubebuilder:validation:items:Pattern=`^([^\s:\[\]]+|\[[0-9A-Fa-f:.]+\]):([0-9]{1,4}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])$`
	Endpoints []string `json:"endpoints,omitempty"`

	// PasswordSecretRef names a Secret key holding the source cluster password.
	// It is used only to reach the source and to authenticate replication from
	// it; destination users are configured separately.
	// +optional
	PasswordSecretRef *corev1.SecretKeySelector `json:"passwordSecretRef,omitempty"`

	// TLS configures the operator's connection to a TLS-enabled source. Leave it
	// unset for a plaintext source.
	// +optional
	TLS *BootstrapSourceTLS `json:"tls,omitempty"`
}

// BootstrapSourceTLS configures TLS towards the source cluster.
type BootstrapSourceTLS struct {
	// CASecretRef names a Secret key holding the CA that signed the source's
	// certificates. When unset, the system trust store is used.
	// +optional
	CASecretRef *corev1.SecretKeySelector `json:"caSecretRef,omitempty"`
}

const (
	// ConditionBootstrapSynced is True when every new node is replicating from its
	// source primary and the cluster is ready for cutover.
	ConditionBootstrapSynced = "BootstrapSynced"
	// ConditionBootstrapFailed is True while the source cannot be bootstrapped from.
	ConditionBootstrapFailed = "BootstrapFailed"
	// ConditionBootstrapSourceDetached is False after cutover while source nodes
	// are still members of the cluster, and True once none are left.
	ConditionBootstrapSourceDetached = "BootstrapSourceDetached"

	ReasonBootstrapping          = "Bootstrapping"
	ReasonBootstrapSynced        = "BootstrapSynced"
	ReasonBootstrapSyncing       = "BootstrapSyncing"
	ReasonBootstrapSourceInvalid = "BootstrapSourceInvalid"
	ReasonBootstrapCutover       = "BootstrapCutover"
	ReasonBootstrapComplete      = "BootstrapComplete"
	ReasonSourceNodesRemain      = "SourceNodesRemain"
	ReasonSourceDetached         = "SourceDetached"
)

// CurrentStage returns the stage, Bootstrap when it is unset.
func (b *BootstrapSpec) CurrentStage() BootstrapStage {
	if b == nil || b.Stage == nil {
		return BootstrapStageBootstrap
	}
	return *b.Stage
}
