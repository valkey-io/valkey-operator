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
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"unicode/utf8"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	hashAnnotationKey             = "valkey.io/internal-acl-hash"
	secretHashCountsAnnotationKey = "valkey.io/internal-acl-secret-hash-counts"
	aclFilename                   = "users.acl"
	passwordLength                = 26
	// Kubernetes limits metav1.Condition.Message to 32768 bytes and
	// events.k8s.io/v1 Event.Note to 1024 bytes. Reserve room in the Degraded
	// condition for aclNotAppliedSeparator and failing node names.
	maxConditionMessageLen    = 32768
	maxUnresolvedConditionLen = 28000
	maxEventNoteLen           = 1024
	// aclRevisionUser is a disabled bookkeeping user appended to the
	// aclfile whose only password hash is the hash of the managed ACL content
	// above it. The ValkeyNode controller waits for this user to be present with
	// the current hash before reporting ACLApplied, which is how it knows the
	// running server loaded the current aclfile revision rather than a stale
	// mounted copy. Because the hash covers the whole managed ACL, it also
	// catches permission-only edits that leave user and password identities
	// unchanged. It is disabled (off), so its content-hash password is never a
	// usable credential.
	aclRevisionUser = "_operator_acl_revision"
)

var (
	operatorUser    = "_operator"
	exporterUser    = "_exporter"
	replicationUser = "_replication"
	systemUsers     = []string{operatorUser, exporterUser, replicationUser}
	systemUsersAcls = map[string]string{
		operatorUser: strings.Join([]string{
			"+@connection",               // client handshake (CLIENT TRACKING, SETINFO, AUTH, PING), and CLIENT KILL USER default when default is disabled
			"+cluster|myid",              // get node ID
			"+cluster|myshardid",         // get shard ID
			"+cluster|info",              // cluster state
			"+cluster|nodes",             // cluster topology
			"+cluster|meet",              // introduce nodes
			"+cluster|addslotsrange",     // assign slots
			"+cluster|replicate",         // set up replication
			"+cluster|forget",            // remove stale nodes
			"+cluster|failover",          // proactive failover before rolling primary
			"+cluster|getslotmigrations", // check migration status
			"+cluster|migrateslots",      // migrate slots between shards
			"+cluster|bumpepoch",         // bump config epoch before claiming slots from a dead owner
			"+cluster|set-config-epoch",  // kept for downgrade compatibility with older operators
			"+config|set",                // apply live config changes
			"+config|get",                // verify applied config / audit current state
			"+acl|load",                  // reload the aclfile live to apply ACL changes without a pod roll
			"+acl|getuser",               // read back a user's password hashes to verify the reload landed
			"+acl|users",                 // read the user set to verify membership after a reload
			"+info",                      // node info and replication status
			"+role",                      // current replication role
			"+time",                      // node clock, to age failed slot migrations
		}, " "),
		// the ACL rawstring for exporter is taken from the redis_exporter documentation: https://github.com/oliver006/redis_exporter#authenticating-with-redis
		// plus +command|info and +commandlog|len: redis_exporter probes for COMMANDLOG with COMMAND INFO (v1.89.0+) and reads COMMANDLOG LEN (Valkey 8.1+).
		// CLIENT, SLOWLOG and LATENCY grant only the subcommands the exporter calls, which keeps CLIENT KILL, SLOWLOG RESET and the like out.
		// -client follows +@connection, which grants the whole CLIENT container, and precedes the client| grants.
		// MEMORY is denied: MEMORY USAGE needs a key pattern, which this user lacks.
		exporterUser: "-@all +@connection -memory -readonly +strlen +config|get +xinfo +pfcount -quit +zcard +type +xlen -readwrite -command +command|info -client +client|list +client|setname -wait +scard +llen +hlen +get +eval -slowlog +slowlog|get +slowlog|len +commandlog|len +cluster|info +cluster|slots +cluster|nodes -hello -echo +info -latency +latency|latest +latency|histogram +scan -reset -auth -asking",

		replicationUser: strings.Join([]string{
			"-@all +psync +sync +replconf +ping", // the ACL rawstring for replication is taken from Valkey documentation: https://valkey.io/topics/acl/#acl-rules-for-sentinel-and-replicas; +sync is required for dual-channel replication
			"+cluster|syncslots",                 // required for atomic slot migration
			// Today, Atomic slot migration streams the snapshot as a command stream
			// (SELECT + type-specific write commands from the AOF-rewrite)
			"+select +@write ~* -flushall -flushdb -swapdb",
		}, " "),
	}
)

var (
	errUnknownSystemUser = errors.New("unknown system user")
	errMissingSystemUser = errors.New("missing system user")
)

func getInternalSecretName(clusterName string) string {
	return resourcePrefix + clusterName + "-acl"
}

func getSystemPasswordSecretName(clusterName string) string {
	return resourcePrefix + clusterName + "-system-passwords"
}

// operatorUserPasswordSecret returns a SecretKeySelector for the operator-managed
// "_operator" system user's password.
func operatorUserPasswordSecret(clusterName string) *corev1.SecretKeySelector {
	if clusterName == "" {
		// this can be empty only when valkeynode is created independently without ValkeyCluster CR
		return nil
	}
	return &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: getSystemPasswordSecretName(clusterName)},
		Key:                  operatorUser,
		Optional:             func(b bool) *bool { return &b }(true),
	}
}

func (r *ValkeyClusterReconciler) createSystemUsersAcl(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (string, error) {
	log := logf.FromContext(ctx)
	log.V(1).Info("getting system users secret: " + cluster.Name)
	// Every reconcile, including one where the Secret is already complete.
	// Rotation is decided here. A Get that finds the Secret and returns
	// would leave the passwords in place forever.
	systemUserSecret, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	if err != nil {
		log.Error(err, "failed to reconcile system user secret")
		return "", err
	}

	var systemsAcls strings.Builder
	if err := validateSystemUserPasswordSecret(systemUserSecret.Data, cluster); err != nil && !errors.Is(err, errMissingSystemUser) {
		// Unknown key, from a hand edit or a user removed between versions.
		log.Error(err, "error validating system user secret")
	}

	for _, user := range systemUsers {
		if user == exporterUser && !cluster.Spec.ExporterEnabled() {
			continue
		}
		passwordHashes := systemUserPasswordHashes(systemUserSecret.Data, user)
		userAcl := valkeyiov1alpha1.ACLUserSpec{
			Name: user,
			ACLPermissions: valkeyiov1alpha1.ACLPermissions{
				RawAcl: new(systemUsersAcls[user]),
			},
		}
		fmt.Fprintf(&systemsAcls, "%s\n", buildUserAcl(userAcl, passwordHashes))
	}

	return systemsAcls.String(), nil
}

// defaultUser is the name of Valkey's built-in user.
const defaultUser = "default"

// disabledDefaultUser is written to the aclfile when the cluster declares no
// default user. Valkey's stock default is `on nopass +@all`, and a client that
// never authenticates, or whose certificate names no ACL user, is logged in as
// it. Any declared default, in any form, is used exactly as written instead.
//
// Being off is what locks clients out: an off user cannot be authenticated as.
// It keeps every permission because Valkey still runs internal work as default
// and checks its permissions: AOF loading drops transactions default may not
// run (valkey-io/valkey#3983), and Valkey 9.0.0 slot migrations need
// cluster|syncslots (valkey-io/valkey#2783).
var disabledDefaultUser = valkeyiov1alpha1.ACLUserSpec{
	Name:     defaultUser,
	State:    new(valkeyiov1alpha1.ACLUserStateDisabled),
	Password: &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeDisabled)},
	ACLPermissions: valkeyiov1alpha1.ACLPermissions{
		RawAcl: new("~* &* +@all"),
	},
}

// managedUsers returns the users the aclfile manages: the declared users, plus
// a disabled default user when none is declared.
func managedUsers(cluster *valkeyiov1alpha1.ValkeyCluster) []valkeyiov1alpha1.ACLUserSpec {
	users := cluster.Spec.ACLUsers()
	if !slices.ContainsFunc(users, func(u valkeyiov1alpha1.ACLUserSpec) bool { return u.Name == defaultUser }) {
		users = append(users, *disabledDefaultUser.DeepCopy())
	}
	return users
}

const systemPasswordRotationHeldSuffix = "; system password rotation is held"

func (r *ValkeyClusterReconciler) reconcileUsersAcl(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) error {
	log := logf.FromContext(ctx)

	// Read the current internal ACL Secret first so any user whose password
	// Secret cannot be resolved keeps its last password hashes while every
	// other user and permission change still takes effect.
	existingAclSecret, err := r.operatorSecret(ctx, cluster, getInternalSecretName(cluster.Name), legacyInternalSecretName(cluster.Name))
	if err != nil {
		log.Error(err, "failed to fetch internal acl secret")
		return err
	}
	existingHashes := storedUserSecretHashes(existingAclSecret)

	// Sort users for consistency in hash calculations
	users := managedUsers(cluster)
	slices.SortFunc(users, func(a, b valkeyiov1alpha1.ACLUserSpec) int {
		return strings.Compare(a.Name, b.Name)
	})

	// Process each user independently, reusing previous password hashes for
	// existing users whose Secret/key is unresolved and omitting new ones.
	var usersAcls strings.Builder
	secretHashCounts, legacyUsers, unresolvedErr, fatalErr := r.buildUsersAcls(ctx, cluster, users, existingHashes, &usersAcls)

	// A new _operator or _replication password is written only when the
	// aclfile accepting it is written next. A fatal (non-per-user) error skips
	// writing the aclfile, so hold server password generation then and hold any
	// system-password rotation step until the aclfile can be rebuilt; per-user
	// unresolved errors still write the aclfile below.
	if fatalErr != nil {
		missing, err := r.systemServerPasswordsMissing(ctx, cluster)
		if err != nil {
			return err
		}
		if missing {
			return fatalErr
		}
		// Still reconcile the system-passwords Secret so non-server changes
		// (such as enabling the exporter) reach it, while holding any rotation
		// step until the aclfile can be rebuilt.
		_, rotationHeld, err := r.reconcileSystemUsersPasswordSecret(ctx, cluster, true)
		if err != nil {
			log.Error(err, "failed to generate system users ACL")
			return err
		}
		if rotationHeld {
			return fmt.Errorf("%w%s", fatalErr, systemPasswordRotationHeldSuffix)
		}
		return fatalErr
	}

	systemUsersAcl, err := r.createSystemUsersAcl(ctx, cluster)
	if err != nil {
		log.Error(err, "failed to generate system users ACL")
		return err
	}
	// append system users ACL
	fmt.Fprintf(&usersAcls, "%s\n", systemUsersAcl)

	// Append the revision user last, so its password hash covers every
	// managed entry above. A node reports ACLApplied only once this user loads
	// with this exact hash, which confirms the running server holds the current
	// aclfile revision. Because the hash covers the whole managed ACL, a
	// permission-only edit (unchanged users and passwords) still changes this
	// user's hash and is detected. See aclRevisionUser and aclObservablyInSync.
	//
	// This is the only place the internal ACL Secret's aclfile is assembled,
	// and the revision user must be present in every version written here. Any
	// future code path that writes aclFilename without appending it would leave
	// a stale revision on disk: aclObservablyInSync would then never match, and
	// every node would report ACLApplied=False forever. Keep aclfile assembly in
	// this one function.
	revisionHash := fmt.Sprintf("%x", sha256.Sum256([]byte(usersAcls.String())))
	fmt.Fprintf(&usersAcls, "user %s off resetchannels -@all #%s\n", aclRevisionUser, revisionHash)
	usersAclsBytes := []byte(usersAcls.String())
	aclHash := fmt.Sprintf("%x", sha256.Sum256(usersAclsBytes))

	secretHashMetaJSON, err := marshalSecretHashMetadata(aclSecretHashMetadata{
		ACLHash: aclHash,
		Counts:  secretHashCounts,
		Legacy:  legacyUsers,
	})
	if err != nil {
		return fmt.Errorf("marshaling user secret hash metadata: %w", err)
	}

	// update the internal ACL secret with the generated users ACLs
	err = r.upsertInternalAclSecret(ctx, cluster, existingAclSecret, usersAclsBytes, secretHashMetaJSON)
	if err != nil {
		log.Error(err, "failed to reconcile users ACL")
		return err
	}
	// Return any per-user resolution errors so Reconcile reports them on
	// Degraded while letting topology work and applied ACL changes proceed.
	return unresolvedErr
}

// aclSecretHashMetadata binds each user's confirmed Secret-fetched password
// hash count to the exact sha256 of users.acl. Checking ACLHash detects a
// rollback to an older operator (which rewrites users.acl and hashAnnotationKey
// while leaving secretHashCountsAnnotationKey untouched). Legacy lists users
// whose unannotated/mismatched legacy ACL line was preserved verbatim without
// promoting ambiguous leading hashes into confirmed Counts.
type aclSecretHashMetadata struct {
	ACLHash string         `json:"aclHash"`
	Counts  map[string]int `json:"counts,omitempty"`
	Legacy  []string       `json:"legacy,omitempty"`
}

// marshalSecretHashMetadata encodes aclSecretHashMetadata as compact JSON
// without HTML escaping so metadata stays small and never exposes password
// hashes in Secret annotations.
func marshalSecretHashMetadata(meta aclSecretHashMetadata) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(meta); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

type parsedUserACL struct {
	hashes []string
	line   string
}

type storedSecretHashes struct {
	// annotated reports whether secretHashCountsAnnotationKey was present,
	// parsed cleanly, and matched sha256(secret.Data[aclFilename]). When true,
	// counts[user] is the exact confirmed count of Secret-fetched hashes for
	// that user, and legacy marks users whose pre-upgrade/post-rollback line is
	// still preserved verbatim until their Secret resolves. When false, any
	// existing enabled user line with leading hashes is preserved verbatim in
	// legacy mode rather than guessing which leading hashes came from a Secret.
	annotated bool
	counts    map[string]int
	legacy    map[string]struct{}
	parsed    map[string]parsedUserACL
}

type storedUserRecovery struct {
	hashes     []string
	legacyLine string
}

// storedUserSecretHashes parses previously written password hashes and, when
// present and matching sha256(users.acl), their confirmed per-user Secret hash
// counts from secret.
func storedUserSecretHashes(secret *corev1.Secret) storedSecretHashes {
	if secret == nil {
		return storedSecretHashes{}
	}
	data := secret.Data[aclFilename]
	actualACLHash := fmt.Sprintf("%x", sha256.Sum256(data))
	res := storedSecretHashes{
		parsed: parseExistingUserACLs(string(data)),
	}
	if raw, ok := secret.Annotations[secretHashCountsAnnotationKey]; ok {
		var meta aclSecretHashMetadata
		if err := json.Unmarshal([]byte(raw), &meta); err == nil && meta.ACLHash == actualACLHash {
			res.annotated = true
			res.counts = meta.Counts
			if len(meta.Legacy) > 0 {
				res.legacy = make(map[string]struct{}, len(meta.Legacy))
				for _, u := range meta.Legacy {
					res.legacy[u] = struct{}{}
				}
			}
		}
	}
	return res
}

// forUser returns how to recover an unresolved user from the stored aclfile:
//   - confirmed Secret hashes (from meta.Counts), allowing current spec
//     permissions to apply while keeping previous Secret passwords; or
//   - the user's existing aclfile line verbatim when the stored aclfile lacks
//     matching count metadata (upgrade from an older operator or rollback) or
//     when the user is still in meta.Legacy, so neither working passwords are
//     dropped nor ambiguous legacy hashes are promoted into confirmed Counts.
func (s storedSecretHashes) forUser(user valkeyiov1alpha1.ACLUserSpec) storedUserRecovery {
	entry, ok := s.parsed[user.Name]
	if !ok || len(entry.hashes) == 0 {
		return storedUserRecovery{}
	}
	if s.annotated {
		if _, isLegacy := s.legacy[user.Name]; isLegacy {
			return storedUserRecovery{legacyLine: entry.line}
		}
		count := s.counts[user.Name]
		if count <= 0 {
			return storedUserRecovery{}
		}
		hashes := entry.hashes
		if len(hashes) > count {
			hashes = hashes[:count]
		}
		return storedUserRecovery{hashes: hashes}
	}
	return storedUserRecovery{legacyLine: entry.line}
}

// isASCIISpace reports whether r is ASCII whitespace, matching Valkey's
// aclfile tokenization and the CRD username pattern ^[^\s]+$ (which admits
// non-ASCII spaces such as U+00A0 inside usernames).
func isASCIISpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	default:
		return false
	}
}

// parseExistingUserACLs extracts each enabled user's leading #<64-hex>
// password hashes and full line from an existing operator-generated aclfile.
// fetchUserPasswords only fetches Secret passwords for enabled ("on") users,
// and buildUserAcl writes those hashes immediately after "on", so scanning
// stops at the first token that is not a pre-hashed password.
func parseExistingUserACLs(aclFile string) map[string]parsedUserACL {
	out := map[string]parsedUserACL{}
	for line := range strings.SplitSeq(aclFile, "\n") {
		trimmed := strings.TrimRight(line, "\r")
		fields := strings.FieldsFunc(trimmed, isASCIISpace)
		if len(fields) < 4 || fields[0] != "user" || fields[2] != "on" {
			continue
		}
		var hashes []string
		for _, f := range fields[3:] {
			hash, ok := preHashedPassword([]byte(f))
			if !ok {
				break
			}
			hashes = append(hashes, hash)
		}
		if len(hashes) > 0 {
			out[fields[1]] = parsedUserACL{
				hashes: hashes,
				line:   trimmed,
			}
		}
	}
	return out
}

// buildUsersAcls writes an ACL line for each user to acl and returns the count
// of confirmed Secret-backed password hashes written for each enabled Secret
// user, plus any unresolved users whose legacy unannotated ACL line was kept
// verbatim. Users whose password Secret or key cannot be resolved reuse their
// confirmed previous Secret hashes (with current spec permissions) if present,
// keep their legacy line verbatim if the prior ACL Secret lacked matching count
// metadata, or are left out if absent — except default, which fails closed as
// disabledDefaultUser so Valkey never falls back to its built-in "on nopass ~*
// &* +@all" user. All per-user failures are collected into unresolvedErr; any
// other error (such as a Kubernetes API failure) stops immediately and is
// returned as fatalErr.
func (r *ValkeyClusterReconciler) buildUsersAcls(
	ctx context.Context,
	cluster *valkeyiov1alpha1.ValkeyCluster,
	users []valkeyiov1alpha1.ACLUserSpec,
	existingHashes storedSecretHashes,
	acl *strings.Builder,
) (secretHashCounts map[string]int, legacyUsers []string, unresolvedErr, fatalErr error) {
	nameField := passwordSecretNameField(cluster)
	secretHashCounts = map[string]int{}
	var unresolved []*userSecretUnresolvedError
	for _, user := range users {
		passwords, err := fetchUserPasswords(ctx, user, nameField, r.APIReader, cluster.Namespace)
		if err != nil {
			if uErr, ok := errors.AsType[*userSecretUnresolvedError](err); ok {
				recovery := existingHashes.forUser(user)
				switch {
				case len(recovery.hashes) > 0:
					uErr.Outcome = outcomePasswordsKept
					fmt.Fprintf(acl, "%s\n", buildUserAcl(user, recovery.hashes))
					secretHashCounts[user.Name] = len(recovery.hashes)
				case recovery.legacyLine != "":
					uErr.Outcome = outcomeLineKept
					fmt.Fprintf(acl, "%s\n", recovery.legacyLine)
					legacyUsers = append(legacyUsers, user.Name)
				case user.Name == defaultUser:
					uErr.Outcome = outcomeDefaultDisabled
					fmt.Fprintf(acl, "%s\n", buildUserAcl(disabledDefaultUser, nil))
				default:
					uErr.Outcome = outcomeLeftOut
				}
				unresolved = append(unresolved, uErr)
				continue
			}
			return nil, nil, nil, fmt.Errorf("user %s: %w", user.Name, err)
		}
		if len(passwords) > 0 {
			secretHashCounts[user.Name] = len(passwords)
		}
		fmt.Fprintf(acl, "%s\n", buildUserAcl(user, passwords))
	}
	if len(unresolved) > 0 {
		return secretHashCounts, legacyUsers, &usersACLUnresolvedError{errs: unresolved}, nil
	}
	return secretHashCounts, legacyUsers, nil, nil
}

// systemServerPasswordsMissing reports whether reconciling the system users
// would generate _operator or _replication.
func (r *ValkeyClusterReconciler) systemServerPasswordsMissing(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (bool, error) {
	secret, err := r.operatorSecret(ctx, cluster, getSystemPasswordSecretName(cluster.Name), legacySystemPasswordSecretName(cluster.Name))
	if err != nil {
		return false, err
	}
	return secret == nil || len(missingServerPasswordKeys(secret)) > 0, nil
}

// deprecatedFieldConfigWarnings flags spec.users and spec.replicas, which
// spec.acl.users and spec.replicasPerShard replace. spec.replicas of 0 does
// not warn: the Go field is 0 when the spec omits it and when the spec sets 0.
func deprecatedFieldConfigWarnings(cluster *valkeyiov1alpha1.ValkeyCluster) []configWarning {
	var warnings []configWarning
	if len(cluster.Spec.Users) > 0 { //nolint:staticcheck // legacy spec.users
		warnings = append(warnings, configWarning{
			reason:  valkeyiov1alpha1.ReasonDeprecatedField,
			message: "spec.users is deprecated: move the users to spec.acl.users and remove spec.users in the same update, replacing enabled with state, nopass or resetpass with password.type, and passwordSecret with password.secret",
		})
	}
	if n := cluster.Spec.Replicas; n != 0 { //nolint:staticcheck // legacy spec.replicas
		warnings = append(warnings, configWarning{
			reason:  valkeyiov1alpha1.ReasonDeprecatedField,
			message: fmt.Sprintf("spec.replicas is deprecated; set spec.replicasPerShard: %d and remove spec.replicas in the same update", n),
		})
	}
	return warnings
}

// Helper for repeated actions
func appendAcl(acl *strings.Builder, permissions []string, prefix string) {
	for _, permission := range permissions {
		fmt.Fprintf(acl, " %s%s", prefix, permission)
	}
}

// Builds a user ACL string
func buildUserAcl(user valkeyiov1alpha1.ACLUserSpec, passwords []string) string {

	// Holds the ACL as we build it
	var acl strings.Builder

	// Initial acl
	fmt.Fprintf(&acl, "user %s ", user.Name)

	// Unknown states fail closed
	switch ptr.Deref(user.State, "") {
	case valkeyiov1alpha1.ACLUserStateEnabled, "":
		acl.WriteString("on")
	default:
		acl.WriteString("off")
	}

	// Password(s) should already be prefix-hashed. A fresh aclfile user has no
	// passwords and no nopass flag, so Disabled needs no directive.
	switch user.PasswordType() {
	case valkeyiov1alpha1.ACLPasswordTypeAny:
		fmt.Fprintf(&acl, " nopass")
	case valkeyiov1alpha1.ACLPasswordTypeDisabled:
	default:
		appendAcl(&acl, passwords, "#")
	}

	// Add key restrictions
	keys := ptr.Deref(user.Keys, valkeyiov1alpha1.KeysAclSpec{})
	appendAcl(&acl, keys.ReadWrite, "~")
	appendAcl(&acl, keys.ReadOnly, "%R~")
	appendAcl(&acl, keys.WriteOnly, "%W~")

	// Add channel restrictions
	channels := ptr.Deref(user.Channels, valkeyiov1alpha1.ChannelsAclSpec{})
	if len(channels.Patterns) > 0 {
		acl.WriteString(" resetchannels")
		appendAcl(&acl, channels.Patterns, "&")
	}

	// Build command ACLs
	commands := ptr.Deref(user.Commands, valkeyiov1alpha1.CommandsAclSpec{})
	appendAcl(&acl, commands.Allow, "+")
	appendAcl(&acl, commands.Deny, "-")

	// Append remaining/raw permissions
	fmt.Fprintf(&acl, " %s", ptr.Deref(user.RawAcl, ""))

	return acl.String()
}

type unresolvedOutcome int

const (
	outcomeLeftOut unresolvedOutcome = iota
	outcomePasswordsKept
	outcomeLineKept
	outcomeDefaultDisabled
)

func (o unresolvedOutcome) String() string {
	switch o {
	case outcomePasswordsKept:
		return "previous passwords kept"
	case outcomeLineKept:
		return "previous ACL line kept"
	case outcomeDefaultDisabled:
		return "disabled"
	default:
		return "left out"
	}
}

// userSecretUnresolvedError reports a user whose password the operator cannot
// read: the user names no Secret, the referenced Secret is missing, or it
// lacks a key listed in password.secret.keys. Existing users keep their last
// password hashes with current spec permissions and new users are omitted,
// while every other user change applies; the cluster controller reports each
// affected user on the Degraded condition (see reportUsersACLUnresolved).
type userSecretUnresolvedError struct {
	User   string
	Secret string
	Key    string
	// NameField is the unset field that names the Secret, when Secret is empty.
	NameField string
	Outcome   unresolvedOutcome
}

func (e *userSecretUnresolvedError) Error() string {
	var cause string
	switch {
	case e.Secret == "":
		cause = fmt.Sprintf("%s is not set", e.NameField)
	case e.Key == "":
		cause = fmt.Sprintf("Secret %s not found", e.Secret)
	default:
		cause = fmt.Sprintf("Secret %s has no key %s", e.Secret, e.Key)
	}
	return fmt.Sprintf("user %s: %s (%s)", e.User, cause, e.Outcome)
}

// usersACLUnresolvedError aggregates every per-user password resolution failure
// from a single ACL reconcile pass, in deterministic username order.
type usersACLUnresolvedError struct {
	errs []*userSecretUnresolvedError
}

func (e *usersACLUnresolvedError) Error() string {
	return e.formatBounded(maxUnresolvedConditionLen)
}

// formatBounded joins each user's resolution error with "; " while keeping the
// result within maxLen bytes, appending "; and N more" if truncated.
func (e *usersACLUnresolvedError) formatBounded(maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	var b strings.Builder
	for i, err := range e.errs {
		item := err.Error()
		sep := ""
		if i > 0 {
			sep = "; "
		}
		remaining := len(e.errs) - i - 1
		reserve := 0
		if remaining > 0 {
			reserve = len(fmt.Sprintf("; and %d more", remaining))
		}
		if i > 0 && b.Len()+len(sep)+len(item)+reserve > maxLen {
			fmt.Fprintf(&b, "; and %d more", len(e.errs)-i)
			return truncateToMaxBytes(b.String(), maxLen)
		}
		if i == 0 && len(item)+reserve > maxLen {
			if remaining > 0 {
				suffix := fmt.Sprintf("; and %d more", remaining)
				if maxLen <= len(suffix) {
					return truncateToMaxBytes(item, maxLen)
				}
				return truncateToMaxBytes(item, maxLen-len(suffix)) + suffix
			}
			return truncateToMaxBytes(item, maxLen)
		}
		b.WriteString(sep)
		b.WriteString(item)
	}
	return b.String()
}

// truncateToMaxBytes shortens s to at most maxLen bytes on a valid UTF-8 rune
// boundary, appending "..." when truncated.
func truncateToMaxBytes(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		cut := maxLen
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	cut := maxLen - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func (e *usersACLUnresolvedError) Unwrap() []error {
	out := make([]error, len(e.errs))
	for i, err := range e.errs {
		out[i] = err
	}
	return out
}

// passwordSecretNameField is the field that names a user's password Secret:
// password.secret.name, or passwordSecret.name in the deprecated spec.users.
func passwordSecretNameField(cluster *valkeyiov1alpha1.ValkeyCluster) string {
	if cluster.Spec.ACL == nil || len(cluster.Spec.ACL.Users) == 0 {
		return "passwordSecret.name"
	}
	return "password.secret.name"
}

// Fetches a Secret, and looks for referenced passwords. The API server
// requires the Secret's name, but a cluster stored before it did may lack it;
// nameField is the field the error names then.
func fetchUserPasswords(ctx context.Context, user valkeyiov1alpha1.ACLUserSpec, nameField string, apiClient client.Reader, clusterNamespace string) ([]string, error) {

	log := logf.FromContext(ctx)

	// Only enabled users authenticating with Secret passwords need them
	state := ptr.Deref(user.State, "")
	enabled := state == valkeyiov1alpha1.ACLUserStateEnabled || state == ""
	if !enabled || user.PasswordType() != valkeyiov1alpha1.ACLPasswordTypeSecret {
		return []string{}, nil
	}
	if user.Password == nil || user.Password.Secret == nil || ptr.Deref(user.Password.Secret.Name, "") == "" {
		return []string{}, &userSecretUnresolvedError{User: user.Name, NameField: nameField}
	}
	passwordSecret := *user.Password.Secret
	userSecretName := *passwordSecret.Name

	// Query API for the referenced Secret
	userSecret := &corev1.Secret{}
	if err := apiClient.Get(ctx, types.NamespacedName{
		Name:      userSecretName,
		Namespace: clusterNamespace,
	}, userSecret); err != nil {
		if !apierrors.IsNotFound(err) {
			log.Error(err, "failed to fetch acl secret")
			return []string{}, err
		}
		log.V(1).Info("Users secret not found", "userSecretName", userSecretName, "user", user.Name)

		// The Secret was not found, and this user needs a password from it
		return []string{}, &userSecretUnresolvedError{User: user.Name, Secret: userSecretName}
	}

	// Sort the password keys; default to username if no keys present
	passwordKeys := slices.Sorted(slices.Values(passwordSecret.Keys))
	if len(passwordKeys) == 0 {
		passwordKeys = []string{user.Name}
	}

	// Now that we have a secret, look for any reference keys. If empty, default to username
	passwords := []string{}
	for _, key := range passwordKeys {

		log.V(2).Info("looking for password", "user", user.Name, "secret", userSecretName, "key", key)

		// byte-string password
		password, exists := userSecret.Data[key]
		if !exists {
			log.V(1).Info("missing password key in secret", "user", user.Name, "secret", userSecretName, "key", key)
			return []string{}, &userSecretUnresolvedError{User: user.Name, Secret: userSecretName, Key: key}
		}

		// Test if the string in the Secret is a pre-hashed sha256 password
		if hash, ok := preHashedPassword(password); ok {
			passwords = append(passwords, hash)
			continue
		}

		// Otherwise, we assume a plaintext password, and we hash it before appending
		hashedPassword := fmt.Sprintf("%x", sha256.Sum256(password))
		passwords = append(passwords, hashedPassword)
	}

	return passwords, nil
}

func fetchSystemUserPassword(ctx context.Context, username string, apiClient client.Client, clusterName, clusterNamespace string) (string, error) {
	systemSecret := &corev1.Secret{}
	err := apiClient.Get(ctx, types.NamespacedName{
		Namespace: clusterNamespace,
		Name:      getSystemPasswordSecretName(clusterName),
	}, systemSecret)
	if apierrors.IsNotFound(err) {
		// The ValkeyNode controller and the role poller dial an upgraded
		// cluster before its cluster reconcile has copied the legacy Secret.
		legacyErr := apiClient.Get(ctx, types.NamespacedName{
			Namespace: clusterNamespace,
			Name:      legacySystemPasswordSecretName(clusterName),
		}, systemSecret)
		if !apierrors.IsNotFound(legacyErr) {
			err = legacyErr
		}
	}
	if err != nil {
		return "", err
	}
	return string(systemSecret.Data[username]), nil
}

// preHashedPassword reports whether password is a pre-hashed sha256 password:
// '#' followed by exactly 64 hex characters. It returns the hash lowercased,
// because Valkey rejects the whole aclfile on any other form. Any other value,
// including a 65-byte one that starts with '#', is a plaintext password.
func preHashedPassword(password []byte) (string, bool) {
	if len(password) != 65 || password[0] != '#' {
		return "", false
	}
	hash := strings.ToLower(string(password[1:]))
	if _, err := hex.DecodeString(hash); err != nil {
		return "", false
	}
	return hash, true
}

// GeneratePassword creates a random (alphanumeric) n chars long password
func generatePassword(length int) ([]byte, error) {
	const letters = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	ret := make([]byte, length)
	for i := range length {
		num, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			return nil, err
		}
		ret[i] = letters[num.Int64()]
	}
	return ret, nil
}

// validateSystemUserPasswordSecret verifies that the system user password secret
// contains exactly the expected system user entries. It rejects any unknown users
// and ensures all required system users are present.
func validateSystemUserPasswordSecret(data map[string][]byte, cluster *valkeyiov1alpha1.ValkeyCluster) error {
	// list of users need to exists in the secret (with _exporter being optional)
	u := make([]string, len(systemUsers))
	copy(u, systemUsers)
	for user := range data {
		i := slices.Index(u, user)
		if i != -1 {
			u = append(u[:i], u[i+1:]...)
		}
	}
	for _, user := range u {
		if user == exporterUser && !cluster.Spec.ExporterEnabled() {
			continue
		}
		return fmt.Errorf("%w: %s", errMissingSystemUser, user)
	}
	for user := range data {
		if !isSystemPasswordKey(user) {
			return fmt.Errorf("%w: %s", errUnknownSystemUser, user)
		}
	}
	return nil
}

func (r *ValkeyClusterReconciler) upsertSystemUsersPasswordSecret(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (*corev1.Secret, error) {
	secret, _, err := r.reconcileSystemUsersPasswordSecret(ctx, cluster, false)
	return secret, err
}

func (r *ValkeyClusterReconciler) reconcileSystemUsersPasswordSecret(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, holdRotation bool) (*corev1.Secret, bool, error) {
	log := logf.FromContext(ctx)
	var createSecret bool
	secretName := getSystemPasswordSecretName(cluster.Name)
	systemUsersSecret, err := r.operatorSecret(ctx, cluster, secretName, legacySystemPasswordSecretName(cluster.Name))
	if err != nil {
		log.Error(err, "failed to fetch system users secret")
		return nil, false, err
	}
	if systemUsersSecret == nil {
		log.V(2).Info("creating internal secret", "secretName", secretName)

		systemUsersSecret = &corev1.Secret{}
		systemUsersSecret.Type = AclSecretType
		systemUsersSecret.ObjectMeta = metav1.ObjectMeta{
			Name:      secretName,
			Namespace: cluster.Namespace,
			Labels:    labels(cluster),
		}
		// Register ownership of the new internal Secret
		if err := controllerutil.SetControllerReference(cluster, systemUsersSecret, r.Scheme); err != nil {
			log.Error(err, "Failed to grab ownership of system users secret")
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "InternalSecretsCreationFailed", "ReconcileUsers", "Failed to grab ownership of system users secret: %v", err)
			return systemUsersSecret, false, err
		}
		createSecret = true
	}
	if systemUsersSecret.Data == nil {
		systemUsersSecret.Data = make(map[string][]byte)
	}

	exporterLost, err := r.guardSystemPasswords(ctx, cluster, systemUsersSecret)
	if err != nil {
		return nil, false, err
	}

	filled := map[string]bool{}
	for _, user := range systemUsers {
		// An empty password is never valid, so it is generated like a missing one.
		if len(systemUsersSecret.Data[user]) > 0 {
			continue
		}
		if user == exporterUser && !cluster.Spec.ExporterEnabled() {
			continue
		}
		password, err := generatePassword(passwordLength)
		if err != nil {
			log.Error(err, "Failed to generate random password", "username", user)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "InternalSecretsCreationFailed", "ReconcileUsers", "Failed to generate random password: %v", err)
			return systemUsersSecret, false, err
		}
		systemUsersSecret.Data[user] = password
		filled[user] = true
	}

	beforeRotation := systemUsersSecret.DeepCopy()
	var signals systemPasswordSignals
	var skipExporterHoldSync bool
	var activeRotationHeld bool
	if holdRotation {
		skipExporterHoldSync = true
		activeRotationHeld = r.holdSystemPasswordRotation(ctx, cluster, systemUsersSecret)
	} else {
		signals, err = r.systemPasswordSignals(ctx, cluster, systemUsersSecret)
		if err == nil {
			signals.SkipNext = filled
			err = advanceSystemPasswordRotation(systemUsersSecret, cluster.Spec.ExporterEnabled(), signals)
		}
		// A held rotation has no pod state to go on, so it leaves
		// ExporterPasswordHeld as it was.
		skipExporterHoldSync = err != nil
		if skipExporterHoldSync {
			// The users and ACLs do not depend on a rotation step, so a failed
			// step holds the rotation where it was instead of failing them.
			log.Error(err, "system password rotation held")
			if r.Recorder != nil {
				r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "SystemPasswordRotationHeld", "ReconcileUsers",
					"System password rotation is held: %v", err)
			}
			systemUsersSecret = beforeRotation.DeepCopy()
		}
	}
	// A steady Secret is not written again. An Update on every reconcile
	// would change its resourceVersion and requeue the cluster forever.
	if !createSecret && len(filled) == 0 && equality.Semantic.DeepEqual(beforeRotation, systemUsersSecret) {
		if !skipExporterHoldSync {
			r.syncExporterPasswordHold(cluster, systemUsersSecret, signals)
		}
		return systemUsersSecret, activeRotationHeld, nil
	}

	if createSecret {
		err = r.Create(ctx, systemUsersSecret)
	} else {
		err = r.Update(ctx, systemUsersSecret)
	}
	if err != nil {
		return systemUsersSecret, activeRotationHeld, err
	}
	if exporterLost {
		r.warnExporterPasswordRegenerated(cluster, systemUsersSecret.Name)
	}
	// Only after a successful write, so the condition matches the stored Secret.
	if !skipExporterHoldSync {
		r.syncExporterPasswordHold(cluster, systemUsersSecret, signals)
	}
	r.recordSystemPasswordRotation(cluster, beforeRotation, systemUsersSecret)
	return systemUsersSecret, activeRotationHeld, nil
}

func (r *ValkeyClusterReconciler) upsertInternalAclSecret(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, internalAclSecret *corev1.Secret, aclBytes []byte, secretHashCountsJSON string) error {
	log := logf.FromContext(ctx)
	aclHash := fmt.Sprintf("%x", sha256.Sum256(aclBytes))
	// An "internal" secrets object is used for synchronization
	internalSecretName := getInternalSecretName(cluster.Name)
	if internalAclSecret == nil {
		// Internal secret was not found.
		// Init, and add metadata to the new Secret object
		log.V(2).Info("creating internal secret", "secretName", internalSecretName)

		internalAclSecret = &corev1.Secret{}
		internalAclSecret.ObjectMeta = metav1.ObjectMeta{
			Name:      internalSecretName,
			Namespace: cluster.Namespace,
			Labels:    labels(cluster),
			Annotations: map[string]string{
				hashAnnotationKey:             aclHash,
				secretHashCountsAnnotationKey: secretHashCountsJSON,
			},
		}
		internalAclSecret.Data = map[string][]byte{
			aclFilename: aclBytes,
		}
		internalAclSecret.Type = AclSecretType

		// Register ownership of the new internal Secret
		if err := controllerutil.SetControllerReference(cluster, internalAclSecret, r.Scheme); err != nil {
			log.Error(err, "Failed to grab ownership of internal secret")
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "InternalSecretsCreationFailed", "ReconcileUsers", "Failed to grab ownership of internal secret: %v", err)
			return err
		}

		// Create the internal Secret
		if err := r.Create(ctx, internalAclSecret); err != nil {
			log.Error(err, "Failed to create internal secret")
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "InternalSecretsCreationFailed", "ReconcileUsers", "Failed to create internal secret: %v", err)
			return err
		}

		r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "InternalSecretsCreated", "ReconcileUsers", "Created internal ACLs")
		return nil
	}
	// All good; new internal Secret with contents created

	// Calculate, and compare the hashes to
	// determine if anything needs updating. If the hashes are the
	// same, don't update as that would cause infinite reconciliation

	hashChanged := upsertAnnotation(internalAclSecret, hashAnnotationKey, aclHash)
	countsChanged := upsertAnnotation(internalAclSecret, secretHashCountsAnnotationKey, secretHashCountsJSON)
	if !hashChanged && !countsChanged {
		log.V(1).Info("internal ACLs unchanged")
		return nil
	}
	// Hashes are different; Update the acl contents of the internal secret
	if internalAclSecret.Data == nil {
		internalAclSecret.Data = map[string][]byte{}
	}
	internalAclSecret.Data[aclFilename] = aclBytes

	// Update secret
	if err := r.Update(ctx, internalAclSecret); err != nil {
		log.Error(err, "Failed to update internal secret")
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "InternalSecretsUpdateFailed", "ReconcileUsers", "Failed to update internal secret: %v", err)
		return err
	}

	r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "InternalSecretsUpdated", "ReconcileUsers", "Synchronized internal ACLs")
	return nil
}
