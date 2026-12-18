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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// WorkloadType specifies the type of workload to create for the ValkeyNode.
// +kubebuilder:validation:Enum=StatefulSet;Deployment
type WorkloadType string

const (
	// WorkloadTypeStatefulSet creates a ValkeyNode that will be a StatefulSet.
	WorkloadTypeStatefulSet WorkloadType = "StatefulSet"
	// WorkloadTypeDeployment creates a ValkeyNode that will be a Deployment.
	WorkloadTypeDeployment WorkloadType = "Deployment"
)

// ValkeyNodeSpec defines the desired state of ValkeyNode.
// +kubebuilder:validation:XValidation:rule="!(has(self.persistence) && self.workloadType == 'Deployment')",message="persistence requires workloadType StatefulSet",fieldPath=".persistence",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.persistence) || has(self.persistence)",message="persistence cannot be removed once set",fieldPath=".persistence",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="has(oldSelf.persistence) || !has(self.persistence)",message="persistence cannot be added after creation",fieldPath=".persistence",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="!has(self.persistence) || !has(oldSelf.persistence) || quantity(string(self.persistence.size)).compareTo(quantity(string(oldSelf.persistence.size))) >= 0",message="persistence.size may only be expanded",fieldPath=".persistence.size",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="!has(self.persistence) || !has(oldSelf.persistence) || ((!has(self.persistence.storageClassName) && !has(oldSelf.persistence.storageClassName)) || (has(self.persistence.storageClassName) && has(oldSelf.persistence.storageClassName) && self.persistence.storageClassName == oldSelf.persistence.storageClassName))",message="persistence.storageClassName is immutable",fieldPath=".persistence.storageClassName",reason="FieldValueForbidden"
type ValkeyNodeSpec struct {
	// Image is the Valkey container image to use.
	// +optional
	Image string `json:"image,omitempty"`

	// ImagePullSecrets is a list of references to Secrets used for pulling the pod's
	// images from private registries.
	// +listType=atomic
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// WorkloadType specifies whether to create a StatefulSet or Deployment.
	// This field is immutable after creation.
	// +default="StatefulSet"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="workloadType is immutable",reason="FieldValueForbidden"
	// +optional
	WorkloadType WorkloadType `json:"workloadType,omitempty"`

	// Persistence defines durable storage for the ValkeyNode.
	// +optional
	Persistence *PersistenceSpec `json:"persistence,omitempty"`

	// Resources defines the resource requirements for the Valkey container.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// NodeSelector defines the node selection constraints.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Affinity defines the pod affinity/anti-affinity rules.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// Tolerations defines the pod tolerations.
	// +listType=atomic
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// PriorityClassName is the name of an existing PriorityClass applied to
	// the pod, protecting it from eviction under resource pressure.
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// TopologySpreadConstraints defines pod topology spread constraints applied
	// to the ValkeyNode workload. The operator augments these constraints with
	// shard-aware selectors derived from node labels.
	// +listType=atomic
	// +optional
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`

	// Exporter defines the metrics exporter sidecar configuration.
	// +optional
	Exporter ExporterSpec `json:"exporter,omitempty"`

	// SharedConfigMapName names the ConfigMap the parent shares with its
	// nodes. It holds the probe, init and primary handoff scripts. A pod does
	// not start until all four script keys are present.
	// +required
	// +kubebuilder:validation:MinLength=1
	SharedConfigMapName string `json:"sharedConfigMapName,omitempty"`

	// UsersACLSecretName is the name of the Secret containing the ACL user
	// file. When set, mounts a users-acl volume from this Secret so the
	// container can load aclfile /config/users/users.acl.
	// +optional
	UsersACLSecretName string `json:"usersACLSecretName,omitempty"`

	// CEL cannot correlate items in this atomic list. Use explicit indices
	// up to MaxItems because the cost estimator loses the list bound on
	// oldSelf.value(). Separate rules identify the changed container even
	// when another container has a grandfathered mount.

	// Containers allows patching the default containers via a strategic merge
	// patch. Existing containers (e.g. "server", "metrics-exporter") are merged
	// by name; any container name not present in the defaults is appended.
	// Mounts on server and metrics-exporter must use clean absolute paths.
	// They cannot replace or shadow operator mounts, including /data.
	// Each container accepts up to 128 mounts with paths up to 4096 characters.
	// +kubebuilder:validation:MaxItems=10
	// +listType=atomic
	// +optional
	// +kubebuilder:validation:XValidation:rule="!self.exists(c, c.name == 'server-init')",message="container name 'server-init' is reserved for the operator-managed init container",reason="FieldValueForbidden"
	// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || !self.exists(c, c.name == 'server' && has(c.volumeMounts) && !(oldSelf.hasValue() && self.exists_one(n, n.name == 'server') && [0,1,2,3,4,5,6,7,8,9].exists(i, i < size(oldSelf.value()) && oldSelf.value()[i].name == 'server' && has(oldSelf.value()[i].volumeMounts) && oldSelf.value()[i].volumeMounts == c.volumeMounts)) && c.volumeMounts.exists(m, m.mountPath in ['/', '/etc', '/etc/', '/etc/valkey', '/etc/valkey/'] || ['/data', '/scripts', '/config', '/init', '/tls', '/etc/valkey/system-passwords'].exists(d, m.mountPath == d || m.mountPath.startsWith(d + '/'))))",optionalOldSelf=true,message="volumeMounts on 'server' cannot use paths reserved for the operator (/, /etc, /etc/valkey, /data, /scripts, /config, /init, /tls, /etc/valkey/system-passwords)",messageExpression="'volumeMount path ' + self.map(c, c.name == 'server' && has(c.volumeMounts), c.volumeMounts.map(m, m.mountPath in ['/', '/etc', '/etc/', '/etc/valkey', '/etc/valkey/'] || ['/data', '/scripts', '/config', '/init', '/tls', '/etc/valkey/system-passwords'].exists(d, m.mountPath == d || m.mountPath.startsWith(d + '/')), m.mountPath)).filter(paths, size(paths) > 0)[0][0] + ' is reserved for the operator on container server'",reason="FieldValueForbidden"
	// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || !self.exists(c, c.name == 'metrics-exporter' && has(c.volumeMounts) && !(oldSelf.hasValue() && self.exists_one(n, n.name == 'metrics-exporter') && [0,1,2,3,4,5,6,7,8,9].exists(i, i < size(oldSelf.value()) && oldSelf.value()[i].name == 'metrics-exporter' && has(oldSelf.value()[i].volumeMounts) && oldSelf.value()[i].volumeMounts == c.volumeMounts)) && c.volumeMounts.exists(m, m.mountPath in ['/', '/etc', '/etc/', '/etc/valkey', '/etc/valkey/'] || ['/data', '/scripts', '/config', '/init', '/tls', '/etc/valkey/system-passwords'].exists(d, m.mountPath == d || m.mountPath.startsWith(d + '/'))))",optionalOldSelf=true,message="volumeMounts on 'metrics-exporter' cannot use paths reserved for the operator (/, /etc, /etc/valkey, /data, /scripts, /config, /init, /tls, /etc/valkey/system-passwords)",messageExpression="'volumeMount path ' + self.map(c, c.name == 'metrics-exporter' && has(c.volumeMounts), c.volumeMounts.map(m, m.mountPath in ['/', '/etc', '/etc/', '/etc/valkey', '/etc/valkey/'] || ['/data', '/scripts', '/config', '/init', '/tls', '/etc/valkey/system-passwords'].exists(d, m.mountPath == d || m.mountPath.startsWith(d + '/')), m.mountPath)).filter(paths, size(paths) > 0)[0][0] + ' is reserved for the operator on container metrics-exporter'",reason="FieldValueForbidden"
	// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || !self.exists(c, c.name == 'server' && has(c.volumeMounts) && !(oldSelf.hasValue() && self.exists_one(n, n.name == 'server') && [0,1,2,3,4,5,6,7,8,9].exists(i, i < size(oldSelf.value()) && oldSelf.value()[i].name == 'server' && has(oldSelf.value()[i].volumeMounts) && oldSelf.value()[i].volumeMounts == c.volumeMounts)) && c.volumeMounts.exists(m, !(m.mountPath.startsWith('/') && !m.mountPath.contains('//') && !m.mountPath.contains('/./') && !m.mountPath.contains('/../') && !m.mountPath.endsWith('/.') && !m.mountPath.endsWith('/..'))))",optionalOldSelf=true,message="volumeMounts on 'server' must use clean absolute paths without '//', '.' or '..' segments",messageExpression="'volumeMount path ' + self.map(c, c.name == 'server' && has(c.volumeMounts), c.volumeMounts.map(m, !(m.mountPath.startsWith('/') && !m.mountPath.contains('//') && !m.mountPath.contains('/./') && !m.mountPath.contains('/../') && !m.mountPath.endsWith('/.') && !m.mountPath.endsWith('/..')), m.mountPath)).filter(paths, size(paths) > 0)[0][0] + ' on container server must be a clean absolute path'",reason="FieldValueInvalid"
	// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || !self.exists(c, c.name == 'metrics-exporter' && has(c.volumeMounts) && !(oldSelf.hasValue() && self.exists_one(n, n.name == 'metrics-exporter') && [0,1,2,3,4,5,6,7,8,9].exists(i, i < size(oldSelf.value()) && oldSelf.value()[i].name == 'metrics-exporter' && has(oldSelf.value()[i].volumeMounts) && oldSelf.value()[i].volumeMounts == c.volumeMounts)) && c.volumeMounts.exists(m, !(m.mountPath.startsWith('/') && !m.mountPath.contains('//') && !m.mountPath.contains('/./') && !m.mountPath.contains('/../') && !m.mountPath.endsWith('/.') && !m.mountPath.endsWith('/..'))))",optionalOldSelf=true,message="volumeMounts on 'metrics-exporter' must use clean absolute paths without '//', '.' or '..' segments",messageExpression="'volumeMount path ' + self.map(c, c.name == 'metrics-exporter' && has(c.volumeMounts), c.volumeMounts.map(m, !(m.mountPath.startsWith('/') && !m.mountPath.contains('//') && !m.mountPath.contains('/./') && !m.mountPath.contains('/../') && !m.mountPath.endsWith('/.') && !m.mountPath.endsWith('/..')), m.mountPath)).filter(paths, size(paths) > 0)[0][0] + ' on container metrics-exporter must be a clean absolute path'",reason="FieldValueInvalid"
	Containers []corev1.Container `json:"containers,omitempty"`

	// Probes tunes the probes of the server container. The ValkeyCluster
	// controller copies it from the cluster's spec.probes.
	// +optional
	Probes *ProbesSpec `json:"probes,omitempty"`

	// TLS configuration for the node
	// +optional
	TLS *NodeTLSSpec `json:"tls,omitempty"`

	// Config is the user-facing Valkey configuration, copied verbatim from the
	// owning cluster's Spec.Config. The controller applies the subset of these
	// keys that are live-settable (see the operator's allowlist) via CONFIG SET;
	// the rest take effect on the next pod roll. Keys are lowercase, as the
	// cluster's are. An unchanged stored value stays valid.
	// +kubebuilder:validation:MaxProperties=1000
	// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || (self.all(key, key == key.lowerAscii()))",optionalOldSelf=true,message="spec.config keys must be lowercase"
	// +optional
	Config map[string]string `json:"config,omitempty"`

	// Override the PodSecurityContext applied to the ValkeyNode pod.
	// When set, this overrides the default PodSecurityContext.
	// +optional
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`

	// ServiceAccountName is the name of the Kubernetes ServiceAccount used by
	// the ValkeyNode pod.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// PodMetadata adds labels and annotations to the ValkeyNode pod.
	// +optional
	PodMetadata *EmbeddedObjectMetadata `json:"podMetadata,omitempty"`

	// TerminationGracePeriodSeconds is the pod termination grace period, set by
	// the ValkeyCluster controller so the graceful CLUSTER FAILOVER on SIGTERM
	// can complete before SIGKILL.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`

	// WorkloadRevision is a hash of the fully built pod template the ValkeyCluster
	// controller authorizes this node to apply. The ValkeyCluster controller sets
	// it when advancing a roll. The ValkeyNode controller applies a rolling
	// StatefulSet/Deployment template update only when the template it builds
	// hashes to this value. A ValkeyNode without a ValkeyCluster parent is not
	// reconciled.
	// +optional
	WorkloadRevision string `json:"workloadRevision,omitempty"`

	// ConfigRevision names the pinned config revision the pod template
	// references: the first 12 hex characters of the SHA-256 of the rendered
	// restart-only config. The parent sets it. It stays at the observed workload's
	// revision while only live-settable keys differ, so those changes roll
	// nothing. The node writes the key valkey-<rev>.conf in its ConfigMap
	// valkey-<node> only when its own spec renders to this revision. A node
	// stored before the field existed has none until its parent sets it.
	// +required
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{12}$`
	ConfigRevision string `json:"configRevision,omitempty"`

	// PreferredEndpointType is set by the ValkeyCluster controller from
	// spec.networking.discovery. PreferredEndpointTypeHostname switches announce
	// flags and managed config to hostname mode. Empty means IP announce.
	// +optional
	PreferredEndpointType PreferredEndpointType `json:"preferredEndpointType,omitempty"`

	// ClusterDomain is set by the ValkeyCluster controller from
	// spec.networking.clusterDomain for TLS ServerName and Hostname FQDNs.
	// +optional
	ClusterDomain string `json:"clusterDomain,omitempty"`

	// Service is set by the ValkeyCluster controller from
	// spec.networking.perNodeServices. When set, this node has one ClusterIP
	// Service. Unset means no Service.
	// +optional
	Service *ValkeyNodeServiceSpec `json:"service,omitempty"`
}

// ValkeyNodeServiceSpec is empty. Presence turns the node's ClusterIP Service on.
type ValkeyNodeServiceSpec struct{}

// NodeTLSSpec is the node's own TLS API. It deliberately does not reuse the
// ValkeyCluster TLSSpec: the cluster API expresses user intent whereas this
// API is the resolved view the node controller renders into valkey.conf and
// volume mounts.
type NodeTLSSpec struct {
	// ServerName is the hostname used for TLS verification when connecting
	// to the pod IP. For cluster-owned nodes this is
	// spec.networking.tls.serverName, or
	// valkey-<cluster>.<ns>.svc.<clusterDomain> if that is unset. When this
	// field is empty on a node with the valkey.io/cluster label, the node
	// controller verifies against that default name.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="must be a valid DNS-1123 subdomain (lowercase alphanumerics, '-' and '.', starting and ending with an alphanumeric)"
	ServerName string `json:"serverName,omitempty"`

	// Certificates holds the certificate slots mounted into the node pod.
	// +required
	Certificates NodeTLSCertificates `json:"certificates"`

	// ClientAuth is the resolved client certificate authentication settings
	// rendered into `tls-auth-clients` and `tls-auth-clients-user`. For
	// cluster-owned nodes the ValkeyCluster controller copies
	// spec.networking.tls.clientAuth here.
	// +optional
	ClientAuth *NodeTLSClientAuthSpec `json:"clientAuth,omitempty"`
}

// NodeTLSClientAuthSpec is the resolved client certificate authentication for
// a ValkeyNode. Client trust roots are not listed here: the ValkeyCluster
// controller merges spec.networking.tls.clientAuth.ca into a Secret and
// references it from certificates.trustBundle.
// +kubebuilder:validation:XValidation:rule="!(has(self.mode) && self.mode == 'Disabled' && has(self.certificateUser) && self.certificateUser != 'Disabled')",message="certificateUser has no effect when mode=Disabled: Valkey ignores client certificates in that mode",fieldPath=".certificateUser",reason="FieldValueForbidden"
type NodeTLSClientAuthSpec struct {
	// Mode controls whether clients must authenticate with a TLS certificate.
	// Maps to `tls-auth-clients`. Defaults to `Optional`.
	// +default="Optional"
	// +optional
	Mode TLSAuthClients `json:"mode,omitempty"`

	// CertificateUser configures how Valkey maps an authenticated client
	// certificate to an ACL user. Maps to `tls-auth-clients-user`. Defaults to
	// `Disabled`, which leaves the directive unset.
	// +default="Disabled"
	// +optional
	CertificateUser TLSAuthClientsUser `json:"certificateUser,omitempty"`
}

// EffectiveMode returns mode, defaulting to Optional when unset.
func (s *NodeTLSClientAuthSpec) EffectiveMode() TLSAuthClients {
	if s == nil || s.Mode == "" {
		return TLSAuthClientsOptional
	}
	return s.Mode
}

// EffectiveCertificateUser returns certificateUser, defaulting to Disabled when unset.
func (s *NodeTLSClientAuthSpec) EffectiveCertificateUser() TLSAuthClientsUser {
	if s == nil || s.CertificateUser == "" {
		return TLSAuthClientsUserDisabled
	}
	return s.CertificateUser
}

// ClientAuthMode returns the effective client-auth mode for t.
func (t *NodeTLSSpec) ClientAuthMode() TLSAuthClients {
	if t == nil {
		return TLSAuthClientsOptional
	}
	return t.ClientAuth.EffectiveMode()
}

// ClientAuthCertificateUser returns the effective certificate-to-user mapping for t.
func (t *NodeTLSSpec) ClientAuthCertificateUser() TLSAuthClientsUser {
	if t == nil {
		return TLSAuthClientsUserDisabled
	}
	return t.ClientAuth.EffectiveCertificateUser()
}

// RequiresClientCertificate reports whether TLS clients must present a certificate.
func (t *NodeTLSSpec) RequiresClientCertificate() bool {
	return t.ClientAuthMode() == TLSAuthClientsRequired
}

// NodeTLSCertificates groups the certificate slots for a ValkeyNode.
type NodeTLSCertificates struct {
	// Server is the node identity presented to clients and peers, and the
	// trust root for the node. The referenced secret must contain `ca.crt`,
	// `tls.crt` and `tls.key`.
	// +required
	Server NodeCertificateRef `json:"server"`

	// TrustBundle, when set, replaces the server secret's `ca.crt` as the
	// trust root Valkey verifies clients and peers against
	// (`tls-ca-cert-file`). It must therefore include the root the server
	// certificate chains to. The node reloads it live when its contents
	// change, once its ACL is confirmed loaded. Probes and the metrics exporter
	// keep verifying the server against the server secret's `ca.crt`.
	// +optional
	TrustBundle *NodeTrustBundleRef `json:"trustBundle,omitempty"`
}

// NodeTrustBundleRef references a Secret holding PEM CA certificates under key
// `ca.crt`.
type NodeTrustBundleRef struct {
	// SecretName is the name of the secret.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretName string `json:"secretName"`
}

// NodeCertificateRef references a certificate and its private key held in a
// Secret. It is deliberately a ref and not a source: the cluster-level
// CertificateSource is a union that grows a cert-manager arm, whereas the
// ValkeyCluster controller resolves any such source to a Secret before writing
// the ValkeyNode, so this side only ever names something the node can mount.
type NodeCertificateRef struct {
	// SecretName is the name of the secret.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretName string `json:"secretName"`
}

// ValkeyNodeStatus defines the observed state of ValkeyNode.
type ValkeyNodeStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// It corresponds to the ValkeyNode's generation, which is updated on mutation
	// of the spec field.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether the ValkeyNode is ready to serve traffic.
	//
	// Deprecated: read the Ready condition. The operator still writes this
	// field so that an older operator reads it after a downgrade.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// PodName is the name of the pod created by the workload.
	// +optional
	PodName string `json:"podName,omitempty"`

	// PodIP is the IP address of the pod.
	// +optional
	PodIP string `json:"podIP,omitempty"`

	// Role is the Valkey replication role of this node (primary or replica).
	// +optional
	Role string `json:"role,omitempty"`

	// ClusterNodeID is the Valkey cluster node ID from the node's own CLUSTER
	// NODES. It is empty in standalone mode, before the pod's first ready read,
	// and once the data volume is replaced or its PVC is missing, until the next
	// read. Without persistence, a missing pod leaves it unchanged.
	// +optional
	ClusterNodeID string `json:"clusterNodeID,omitempty"`

	// DataVolumeUID is the UID of the object holding /data: the PVC with
	// persistence, the pod without. It is empty while the PVC is missing. Without
	// persistence, a missing pod leaves it unchanged.
	// +optional
	DataVolumeUID string `json:"dataVolumeUID,omitempty"`

	// Conditions represent the current state of the ValkeyNode.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// AppliedACLRevision is the revision of the operator-managed aclfile that
	// the running server was last confirmed to hold, recorded as ACLApplied
	// becomes True.
	// +optional
	AppliedACLRevision string `json:"appliedACLRevision,omitempty"`

	// AppliedReplicationPasswordHash is the sha256 of the replication password
	// the running server was last given with CONFIG SET primaryauth.
	// +optional
	AppliedReplicationPasswordHash string `json:"appliedReplicationPasswordHash,omitempty"`

	// ReplicationPasswordAppliedTime is when that CONFIG SET was sent. A server
	// container that started after it may hold an older password from the file.
	// +optional
	ReplicationPasswordAppliedTime *metav1.Time `json:"replicationPasswordAppliedTime,omitempty"`

	// AppliedLiveConfig holds the live-settable settings the server last accepted
	// through CONFIG SET. It retains defaults for settings removed from spec.config
	// so they can be reapplied if the server restarts with a stale live.conf.
	// +listType=map
	// +listMapKey=name
	// +optional
	AppliedLiveConfig []AppliedLiveConfigEntry `json:"appliedLiveConfig,omitempty"`
}

// AppliedLiveConfigEntry is one live-settable directive the server accepted.
type AppliedLiveConfigEntry struct {
	// Name is the directive name.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Value is the directive's value.
	// +required
	Value string `json:"value"`
}

const (
	// ValkeyNodeConditionReady indicates the ValkeyNode is ready.
	ValkeyNodeConditionReady = "Ready"
	// ValkeyNodeConditionPersistentVolumeClaimReady indicates the managed PVC is ready.
	ValkeyNodeConditionPersistentVolumeClaimReady = "PersistentVolumeClaimReady"
	// ValkeyNodeConditionPersistentVolumeClaimSizeReady indicates the managed PVC has satisfied the requested size.
	ValkeyNodeConditionPersistentVolumeClaimSizeReady = "PersistentVolumeClaimSizeReady"
	// ValkeyNodeConditionLiveConfigApplied indicates that the live-settable subset
	// of Spec.Config has been successfully applied via CONFIG SET. The cluster
	// controller blocks one-at-a-time progress until this condition is True.
	ValkeyNodeConditionLiveConfigApplied = "LiveConfigApplied"
	// ValkeyNodeConditionACLApplied indicates that the ACL the cluster controller
	// wrote to the mounted Secret, for spec.acl.users (or the deprecated
	// spec.users) and the system users, is loaded on the server. It is applied via
	// ACL LOAD without a pod roll, so ACL never enters Spec.WorkloadRevision. True
	// means the desired user set, their password hashes, and the current ACL
	// revision are loaded, confirmed by a bookkeeping revision user whose password is
	// a hash of the managed ACL (see aclRevisionUser); permission-only edits are
	// therefore honoured too.
	ValkeyNodeConditionACLApplied = "ACLApplied"
	// ValkeyNodeConditionTrustBundleApplied indicates that the server has
	// reloaded the mounted trust bundle (Spec.TLS.Certificates.TrustBundle) as
	// its tls-ca-cert-file. The bundle is reloaded live, without a pod roll,
	// once ACLApplied is True. A failed reload leaves the server on the roots it
	// last loaded and is retried at a fixed interval. The condition is absent on
	// a node without a trust bundle.
	ValkeyNodeConditionTrustBundleApplied = "TrustBundleApplied"
	// ValkeyNodeReasonApplied, ValkeyNodeReasonPendingPropagation and
	// ValkeyNodeReasonApplyFailed are the reasons ACLApplied, LiveConfigApplied
	// and TrustBundleApplied carry. The distinction matters to anything aggregating
	// them: propagation is the normal state after an edit and clears itself once
	// the mounted file catches up, while a failed apply does not clear on its own.
	ValkeyNodeReasonApplied            = "Applied"
	ValkeyNodeReasonPendingPropagation = "PendingPropagation"
	ValkeyNodeReasonApplyFailed        = "ApplyFailed"
	// ValkeyNodeReasonAuthenticationFailed is the ACLApplied and
	// LiveConfigApplied reason when the node rejects the operator's _operator
	// password (WRONGPASS), so the operator can neither apply nor check either.
	// It clears on the next node reconcile after the node accepts the password
	// again; the operator does not change the password itself.
	ValkeyNodeReasonAuthenticationFailed = "AuthenticationFailed"
	// ValkeyNodeConditionWorkloadRollPending indicates a rolling pod-template update
	// is intentionally deferred: the desired template differs from the observed
	// one, and Spec.WorkloadRevision has not yet authorized that template. Status True means
	// waiting for the ValkeyCluster controller to advance Spec.WorkloadRevision
	// (one node at a time today). Expected staging, not an error.
	ValkeyNodeConditionWorkloadRollPending = "WorkloadRollPending"
	// ValkeyNodeConditionDefaultUserSessionsOpen indicates that connections may
	// be logged in as the default user. It is True while default is enabled, and
	// stays True after an ACL LOAD turns default off until the operator has closed
	// those connections with CLIENT KILL USER default: ACL LOAD copies the new
	// rules into the existing user, so a connection authenticated while default
	// was on keeps its access. False means they have been closed. The condition
	// is absent on a node that has never been seen with default enabled. It is
	// not part of Ready.
	ValkeyNodeConditionDefaultUserSessionsOpen = "DefaultUserSessionsOpen"
	// ValkeyNodeReasonDefaultUserEnabled is the DefaultUserSessionsOpen=True
	// reason while default is enabled.
	ValkeyNodeReasonDefaultUserEnabled = "DefaultUserEnabled"
	// ValkeyNodeReasonCloseFailed is the DefaultUserSessionsOpen=True reason when
	// default is off but closing its connections failed. It is retried.
	ValkeyNodeReasonCloseFailed = "CloseFailed"
	// ValkeyNodeReasonSessionsClosed is the DefaultUserSessionsOpen=False reason
	// once the connections logged in as default have been closed.
	ValkeyNodeReasonSessionsClosed = "SessionsClosed"
)

const (
	// ValkeyNodeReasonPodRunning indicates the pod is running.
	ValkeyNodeReasonPodRunning = "PodRunning"
	// ValkeyNodeReasonPodNotReady indicates the pod is not ready.
	ValkeyNodeReasonPodNotReady = "PodNotReady"
	// ValkeyNodeReasonServiceError indicates the per-node Service could not be created or updated.
	ValkeyNodeReasonServiceError = "ServiceError"
	// ValkeyNodeReasonConfigMapError indicates the node's config ConfigMap
	// could not be written, or exists and is not owned by the node.
	ValkeyNodeReasonConfigMapError = "ConfigMapError"
	// ValkeyNodeReasonConfigRevisionMismatch indicates spec.configRevision is
	// not in the node's ConfigMap and the node's spec does not render to it.
	ValkeyNodeReasonConfigRevisionMismatch = "ConfigRevisionMismatch"
	// ValkeyNodeReasonInvalidPodTemplate indicates a container probe in the
	// node's pod template, after the spec.containers patches, has no handler
	// or more than one, so the node keeps its current workload.
	ValkeyNodeReasonInvalidPodTemplate = "InvalidPodTemplate"
	// ValkeyNodeReasonAwaitingWorkloadRevision indicates a pod-template change is
	// ready but blocked until Spec.WorkloadRevision matches the desired template hash.
	ValkeyNodeReasonAwaitingWorkloadRevision = "AwaitingWorkloadRevision"
	// ValkeyNodeReasonNoParent indicates the node has no known parent controller,
	// so the operator does not create or update anything for it.
	ValkeyNodeReasonNoParent = "NoParent"
	// ValkeyNodeReasonPersistentVolumeClaimPending indicates the managed PVC is not ready yet.
	ValkeyNodeReasonPersistentVolumeClaimPending = "PersistentVolumeClaimPending"
	// ValkeyNodeReasonPersistentVolumeClaimBound indicates the managed PVC is bound and ready to use.
	ValkeyNodeReasonPersistentVolumeClaimBound = "PersistentVolumeClaimBound"
	// ValkeyNodeReasonPersistentVolumeClaimSizeSatisfied indicates the PVC capacity matches the requested size.
	ValkeyNodeReasonPersistentVolumeClaimSizeSatisfied = "PersistentVolumeClaimSizeSatisfied"
	// ValkeyNodeReasonPersistentVolumeClaimResizePending indicates the PVC is waiting for filesystem or controller-side expansion to finish.
	ValkeyNodeReasonPersistentVolumeClaimResizePending = "PersistentVolumeClaimResizePending"
	// ValkeyNodeReasonPersistentVolumeClaimResizeInProgress indicates the PVC is actively expanding.
	ValkeyNodeReasonPersistentVolumeClaimResizeInProgress = "PersistentVolumeClaimResizeInProgress"
	// ValkeyNodeReasonPersistentVolumeClaimResizeInfeasible indicates the PVC resize cannot complete without operator action.
	ValkeyNodeReasonPersistentVolumeClaimResizeInfeasible = "PersistentVolumeClaimResizeInfeasible"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ValkeyNode is the Schema for the valkeynodes API.
// ValkeyNode is an internal CRD. Users should not create ValkeyNodes directly.
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status",description="Whether the node is ready"
// +kubebuilder:printcolumn:name="Role",type="string",JSONPath=".status.role",description="Valkey replication role"
// +kubebuilder:printcolumn:name="Pod",type="string",JSONPath=".status.podName",description="Pod name"
// +kubebuilder:printcolumn:name="IP",type="string",JSONPath=".status.podIP",description="Pod IP",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Time since creation"
type ValkeyNode struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec ValkeyNodeSpec `json:"spec"`

	// +optional
	Status ValkeyNodeStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ValkeyNodeList contains a list of ValkeyNode.
type ValkeyNodeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ValkeyNode `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ValkeyNode{}, &ValkeyNodeList{})
		return nil
	})
}
