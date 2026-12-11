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

import "k8s.io/utils/ptr"

// ACLSpec holds the cluster's ACL configuration.
type ACLSpec struct {
	// Users managed by the operator
	// +kubebuilder:validation:MaxItems=256
	// +listType=map
	// +listMapKey=name
	// +optional
	Users []ACLUserSpec `json:"users,omitempty"`

	// SystemUsers configures the operator's internal users (_operator,
	// _replication, _exporter).
	// +optional
	SystemUsers *SystemUsersSpec `json:"systemUsers,omitempty"`
}

// SystemUsersSpec configures the operator's internal users.
type SystemUsersSpec struct {
	// PasswordRotation turns on rotation of the passwords the operator
	// generates for its internal users. Unset leaves those passwords
	// unchanged.
	// +optional
	PasswordRotation *SystemPasswordRotationSpec `json:"passwordRotation,omitempty"`
}

// DefaultSystemPasswordRotationDays is the intervalDays the API server fills
// in when systemUsers.passwordRotation is set without it. It must match the
// +kubebuilder:default on IntervalDays.
const DefaultSystemPasswordRotationDays = 30

// SystemPasswordRotationSpec configures rotation of the internal users'
// passwords. Every node accepts the new password before any client uses it,
// and the previous one stays accepted until every client has switched.
type SystemPasswordRotationSpec struct {
	// IntervalDays is how many days a password stays current before the
	// operator generates the next one. The first rotation happens one
	// interval after rotation is turned on.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3650
	// +kubebuilder:default=30
	// +optional
	IntervalDays *int32 `json:"intervalDays,omitempty"`
}

// ACLUserState selects whether a user can authenticate.
// Values may be added in future versions.
// +kubebuilder:validation:Enum=Enabled;Disabled
type ACLUserState string

const (
	// ACLUserStateEnabled renders the user as on.
	ACLUserStateEnabled ACLUserState = "Enabled"
	// ACLUserStateDisabled renders the user as off; existing connections stay authenticated.
	ACLUserStateDisabled ACLUserState = "Disabled"
)

// ACLPasswordType selects how a user authenticates with a password.
// Values may be added in future versions.
// +kubebuilder:validation:Enum=Secret;Any;Disabled
type ACLPasswordType string

const (
	// ACLPasswordTypeSecret accepts the passwords referenced by secret.
	ACLPasswordTypeSecret ACLPasswordType = "Secret"
	// ACLPasswordTypeAny accepts any password (Valkey nopass).
	ACLPasswordTypeAny ACLPasswordType = "Any"
	// ACLPasswordTypeDisabled accepts no password (Valkey resetpass). The user can still
	// authenticate with a TLS client certificate (tls-auth-clients-user).
	ACLPasswordTypeDisabled ACLPasswordType = "Disabled"
)

// ACLUserPassword configures password authentication for a user.
// +kubebuilder:validation:XValidation:message="secret is only used when type is Secret",rule="!has(self.secret) || !has(self.type) || self.type == 'Secret'",fieldPath=".secret",reason="FieldValueForbidden"
type ACLUserPassword struct {
	// How the user authenticates with a password
	// +kubebuilder:default=Secret
	// +optional
	Type *ACLPasswordType `json:"type,omitempty"`

	// Reference information to a Secret containing user passwords
	// +optional
	Secret *PasswordSecretSpec `json:"secret,omitempty"`
}

// ACLPermissions holds the command, key and channel rules of an ACL entry.
type ACLPermissions struct {
	// Valkey command categories, commands, and subcommands restrictions for this user
	// +optional
	Commands *CommandsAclSpec `json:"commands,omitempty"`

	// Key restrictions
	// +optional
	Keys *KeysAclSpec `json:"keys,omitempty"`

	// Channel restrictions
	// +optional
	Channels *ChannelsAclSpec `json:"channels,omitempty"`

	// Raw ACL for (additional) permissions. Appended to anything generated.
	// +kubebuilder:validation:MaxLength=8192
	// +kubebuilder:validation:Pattern=`^[^\r\n]*\n?$`
	// +optional
	RawAcl *string `json:"permissions,omitempty"`
}

// ACLUserSpec defines a Valkey ACL user.
// An unchanged stored user stays valid.
// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || ((has(self.state) && self.state == 'Disabled') || (has(self.password) && has(self.password.type) && self.password.type in ['Any', 'Disabled']) || (has(self.password) && has(self.password.secret) && has(self.password.secret.name) && size(self.password.secret.name) > 0))",optionalOldSelf=true,message="password.secret.name is required for an enabled user whose password.type is Secret, the default",fieldPath=".password.secret.name",reason="FieldValueRequired"
type ACLUserSpec struct {
	// Username
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[^\s]+$`
	// +kubebuilder:validation:XValidation:message="Username cannot start with '_'",rule="!self.startsWith('_')",reason="FieldValueForbidden"
	Name string `json:"name"`

	// Whether the user can authenticate
	// +kubebuilder:default=Enabled
	// +optional
	State *ACLUserState `json:"state,omitempty"`

	// Password authentication. An enabled user whose type is Secret, the
	// default, must name its Secret in secret.name.
	// +kubebuilder:default={}
	// +optional
	Password *ACLUserPassword `json:"password,omitempty"`

	ACLPermissions `json:",inline"`
}

// PasswordType returns the password type, treating an unset one as Secret.
func (u ACLUserSpec) PasswordType() ACLPasswordType {
	if u.Password == nil || ptr.Deref(u.Password.Type, "") == "" {
		return ACLPasswordTypeSecret
	}
	return *u.Password.Type
}

// An UserAclSpec contains user, authorization, and permissions-related configurations.
// It is the legacy spec.users entry, replaced by ACLUserSpec.
// An unchanged stored user stays valid.
// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || ((has(self.enabled) && !self.enabled) || (has(self.nopass) && self.nopass) || (has(self.resetpass) && self.resetpass) || (has(self.passwordSecret) && has(self.passwordSecret.name) && size(self.passwordSecret.name) > 0))",optionalOldSelf=true,message="passwordSecret.name is required for an enabled user without nopass or resetpass",fieldPath=".passwordSecret.name",reason="FieldValueRequired"
type UserAclSpec struct {

	// Username
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[^\s]+$`
	// +kubebuilder:validation:XValidation:message="Username cannot start with '_'",rule="!self.startsWith('_')",reason="FieldValueForbidden"
	Name string `json:"name"`

	// If the user is enabled or not
	// +kubebuilder:default=true
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Reference information to a Secret containing user passwords
	// +optional
	PasswordSecret PasswordSecretSpec `json:"passwordSecret,omitempty"`

	// Do not apply a password to this user
	// +kubebuilder:default=false
	// +optional
	NoPassword bool `json:"nopass,omitempty"`

	// Apply the resetpass flag to this user
	// +kubebuilder:default=false
	// +optional
	ResetPass bool `json:"resetpass,omitempty"`

	ACLPermissions `json:",inline"`
}

// ToACLUser converts a legacy user. resetpass takes precedence over nopass,
// and passwordSecret is kept only for the Secret type.
func (u UserAclSpec) ToACLUser() ACLUserSpec {
	out := ACLUserSpec{
		Name:           u.Name,
		State:          new(ACLUserStateEnabled),
		Password:       &ACLUserPassword{Type: new(ACLPasswordTypeSecret)},
		ACLPermissions: *u.ACLPermissions.DeepCopy(),
	}
	if !u.Enabled {
		out.State = new(ACLUserStateDisabled)
	}
	switch {
	case u.ResetPass:
		out.Password.Type = new(ACLPasswordTypeDisabled)
	case u.NoPassword:
		out.Password.Type = new(ACLPasswordTypeAny)
	}
	if *out.Password.Type == ACLPasswordTypeSecret && (ptr.Deref(u.PasswordSecret.Name, "") != "" || len(u.PasswordSecret.Keys) > 0) {
		out.Password.Secret = u.PasswordSecret.DeepCopy()
	}
	return out
}

type PasswordSecretSpec struct {

	// Name of the Secret, in the cluster's namespace, that holds the passwords.
	// Required for an enabled user that authenticates with Secret passwords.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Name *string `json:"name,omitempty"`

	// An array of keys inside the referencing Secret to find passwords; defaults to username
	// Valkey supports multiple passwords per user for rotation
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[-._a-zA-Z0-9]+$`
	// +listType=atomic
	// +optional
	Keys []string `json:"keys,omitempty"`
}

type CommandsAclSpec struct {

	// Command categories (@all, @read, @write, @admin, etc.)
	// Individual commands (get, set, ping, etc.)
	// Module commands (json.set, bf.add, etc.)
	// Subcommands (client|setname, config|get, etc.)

	// Allowed commands for this user
	// +kubebuilder:validation:MaxItems=1024
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^(@[A-Za-z]+|[A-Za-z0-9_]+(-[A-Za-z0-9_]+)*(\.[A-Za-z0-9_]+(-[A-Za-z0-9_]+)*)*(\|[A-Za-z0-9_]+(-[A-Za-z0-9_]+)*(\.[A-Za-z0-9_]+(-[A-Za-z0-9_]+)*)*)?)$`
	// +listType=atomic
	// +optional
	Allow []string `json:"allow,omitempty"`

	// Denied commands for this user
	// +kubebuilder:validation:MaxItems=1024
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^(@[A-Za-z]+|[A-Za-z0-9_]+(-[A-Za-z0-9_]+)*(\.[A-Za-z0-9_]+(-[A-Za-z0-9_]+)*)*(\|[A-Za-z0-9_]+(-[A-Za-z0-9_]+)*(\.[A-Za-z0-9_]+(-[A-Za-z0-9_]+)*)*)?)$`
	// +listType=atomic
	// +optional
	Deny []string `json:"deny,omitempty"`
}

type KeysAclSpec struct {

	// Keys on which this user can read, and write; maps to Valkey: ~pattern
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=1024
	// +kubebuilder:validation:items:Pattern=`^[^\s]+$`
	// +listType=atomic
	// +optional
	ReadWrite []string `json:"readWrite,omitempty"`

	// Keys restricted to read-only; maps to Valkey: %R~pattern
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=1024
	// +kubebuilder:validation:items:Pattern=`^[^\s]+$`
	// +listType=atomic
	// +optional
	ReadOnly []string `json:"readOnly,omitempty"`

	// Keys restricted to write-only; maps to Valkey: %W~pattern
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=1024
	// +kubebuilder:validation:items:Pattern=`^[^\s]+$`
	// +listType=atomic
	// +optional
	WriteOnly []string `json:"writeOnly,omitempty"`
}

type ChannelsAclSpec struct {

	// Pub/Sub channel patterns - maps to Valkey: &pattern
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=1024
	// +kubebuilder:validation:items:Pattern=`^[^\s]+$`
	// +listType=atomic
	// +optional
	Patterns []string `json:"patterns,omitempty"`
}
