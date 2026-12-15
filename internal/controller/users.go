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
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	hashAnnotationKey = "valkey.io/internal-acl-hash"
	aclFilename       = "users.acl"
	passwordLength    = 26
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
			"+cluster|set-config-epoch",  // set epoch on new nodes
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

// aclOwner is what the users ACL code needs from a ValkeyCluster or a Valkey.
// Both controllers build one and share the same code to write the aclfile.
type aclOwner struct {
	rc        *resourceClient
	obj       client.Object
	name      string
	namespace string
	labels    map[string]string
	// users are the declared users, without the operator's own.
	users []valkeyiov1alpha1.ACLUserSpec
	// passwordNameField names the field that holds a user's password Secret name, for errors.
	passwordNameField string
	exporterEnabled   bool
	// rotation is nil for a kind that does not rotate its system passwords.
	rotation systemPasswordRotation
}

// systemPasswordRotation is what the system password Secret needs from the kind
// that rotates it: the observed state to step on, and where to report it.
type systemPasswordRotation interface {
	signals(ctx context.Context, secret *corev1.Secret) (systemPasswordSignals, error)
	syncExporterHold(secret *corev1.Secret, signals systemPasswordSignals)
	record(before, after *corev1.Secret)
}

// clusterPasswordRotation rotates the system passwords of a ValkeyCluster.
type clusterPasswordRotation struct {
	r       *ValkeyClusterReconciler
	cluster *valkeyiov1alpha1.ValkeyCluster
}

func (c clusterPasswordRotation) signals(ctx context.Context, secret *corev1.Secret) (systemPasswordSignals, error) {
	return c.r.systemPasswordSignals(ctx, c.cluster, secret)
}

func (c clusterPasswordRotation) syncExporterHold(secret *corev1.Secret, signals systemPasswordSignals) {
	c.r.syncExporterPasswordHold(c.cluster, secret, signals)
}

func (c clusterPasswordRotation) record(before, after *corev1.Secret) {
	c.r.recordSystemPasswordRotation(c.cluster, before, after)
}

// aclOwner returns the users ACL view of a ValkeyCluster.
func (r *ValkeyClusterReconciler) aclOwner(cluster *valkeyiov1alpha1.ValkeyCluster) *aclOwner {
	return &aclOwner{
		rc:                &resourceClient{Client: r.Client, APIReader: r.APIReader, Scheme: r.Scheme, Recorder: r.Recorder},
		obj:               cluster,
		name:              cluster.Name,
		namespace:         cluster.Namespace,
		labels:            labels(cluster),
		users:             cluster.Spec.ACLUsers(),
		passwordNameField: passwordSecretNameField(cluster),
		exporterEnabled:   cluster.Spec.ExporterEnabled(),
		rotation:          clusterPasswordRotation{r: r, cluster: cluster},
	}
}

func (r *ValkeyClusterReconciler) createSystemUsersAcl(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (string, error) {
	return r.aclOwner(cluster).createSystemUsersAcl(ctx)
}

func (r *ValkeyClusterReconciler) upsertSystemUsersPasswordSecret(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (*corev1.Secret, error) {
	return r.aclOwner(cluster).upsertSystemUsersPasswordSecret(ctx)
}

func (r *ValkeyClusterReconciler) reconcileUsersAcl(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) error {
	return r.aclOwner(cluster).reconcileUsersAcl(ctx)
}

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

func (o *aclOwner) createSystemUsersAcl(ctx context.Context) (string, error) {
	log := logf.FromContext(ctx)
	log.V(1).Info("getting system users secret: " + o.name)
	// Every reconcile, including one where the Secret is already complete.
	// Rotation is decided here. A Get that finds the Secret and returns
	// would leave the passwords in place forever.
	systemUserSecret, err := o.upsertSystemUsersPasswordSecret(ctx)
	if err != nil {
		log.Error(err, "failed to reconcile system user secret")
		return "", err
	}

	var systemsAcls strings.Builder
	if err := validateSystemSecretData(systemUserSecret.Data, o.exporterEnabled); err != nil && !errors.Is(err, errMissingSystemUser) {
		// Unknown key, from a hand edit or a user removed between versions.
		log.Error(err, "error validating system user secret")
	}

	for _, user := range systemUsers {
		if user == exporterUser && !o.exporterEnabled {
			continue
		}
		passwordHashes := systemUserPasswordHashes(systemUserSecret.Data, user)
		userAcl := valkeyiov1alpha1.ACLUserSpec{
			Name: user,
			ACLPermissions: valkeyiov1alpha1.ACLPermissions{
				RawAcl: systemUsersAcls[user],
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
	State:    valkeyiov1alpha1.ACLUserStateDisabled,
	Password: &valkeyiov1alpha1.ACLUserPassword{Type: valkeyiov1alpha1.ACLPasswordTypeDisabled},
	ACLPermissions: valkeyiov1alpha1.ACLPermissions{
		RawAcl: "~* &* +@all",
	},
}

// managedUsers returns the users the aclfile manages: the declared users, plus
// a disabled default user when none is declared.
func managedUsers(declared []valkeyiov1alpha1.ACLUserSpec) []valkeyiov1alpha1.ACLUserSpec {
	users := declared
	if !slices.ContainsFunc(users, func(u valkeyiov1alpha1.ACLUserSpec) bool { return u.Name == defaultUser }) {
		users = append(users, *disabledDefaultUser.DeepCopy())
	}
	return users
}

func (o *aclOwner) reconcileUsersAcl(ctx context.Context) error {

	log := logf.FromContext(ctx)

	// Sort users for consistency in hash calculations
	users := managedUsers(slices.Clone(o.users))
	slices.SortFunc(users, func(a, b valkeyiov1alpha1.ACLUserSpec) int {
		return strings.Compare(a.Name, b.Name)
	})

	// Build the system users first, so a change to them (the _exporter user
	// appearing when the exporter is enabled, for example) lands in the
	// system-passwords Secret even when a user below cannot be resolved.
	systemUsersAcl, err := o.createSystemUsersAcl(ctx)
	if err != nil {
		log.Error(err, "failed to generate system users ACL")
		return err
	}

	// Process each user, generating a complete ACL string
	var usersAcls strings.Builder
	for _, user := range users {

		// Get passwords from Secret
		passwords, err := fetchUserPasswords(ctx, user, o.passwordNameField, o.rc.APIReader, o.namespace)
		if err != nil {
			if _, ok := errors.AsType[*userSecretUnresolvedError](err); ok {
				return err // already names the user
			}
			return fmt.Errorf("user %s: %w", user.Name, err)
		}

		// Build ACL string for this user with found password(s)
		acl := buildUserAcl(user, passwords)
		fmt.Fprintf(&usersAcls, "%s\n", acl)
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

	// update the internal ACL secret with the generated users ACLs
	err = o.upsertInternalAclSecret(ctx, usersAclsBytes)
	if err != nil {
		log.Error(err, "failed to reconcile users ACL")
		return err
	}
	// All is good; The internal secret will be auto-mounted in the deployment
	return nil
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
	switch user.State {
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
	appendAcl(&acl, user.Keys.ReadWrite, "~")
	appendAcl(&acl, user.Keys.ReadOnly, "%R~")
	appendAcl(&acl, user.Keys.WriteOnly, "%W~")

	// Add channel restrictions
	if len(user.Channels.Patterns) > 0 {
		acl.WriteString(" resetchannels")
		appendAcl(&acl, user.Channels.Patterns, "&")
	}

	// Build command ACLs
	appendAcl(&acl, user.Commands.Allow, "+")
	appendAcl(&acl, user.Commands.Deny, "-")

	// Append remaining/raw permissions
	fmt.Fprintf(&acl, " %s", user.RawAcl)

	return acl.String()
}

// userSecretUnresolvedError reports a user whose password the operator cannot
// read: the user names no Secret, the referenced Secret is missing, or it
// lacks a key listed in password.secret.keys. The cluster controller keeps the
// last good aclfile and reports the user on the Degraded condition; see
// reportUsersACLUnresolved.
type userSecretUnresolvedError struct {
	User   string
	Secret string
	Key    string
	// NameField is the unset field that names the Secret, when Secret is empty.
	NameField string
}

func (e *userSecretUnresolvedError) Error() string {
	switch {
	case e.Secret == "":
		return fmt.Sprintf("user %s: %s is not set", e.User, e.NameField)
	case e.Key == "":
		return fmt.Sprintf("user %s: Secret %s not found", e.User, e.Secret)
	default:
		return fmt.Sprintf("user %s: Secret %s has no key %s", e.User, e.Secret, e.Key)
	}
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
	enabled := user.State == valkeyiov1alpha1.ACLUserStateEnabled || user.State == ""
	if !enabled || user.PasswordType() != valkeyiov1alpha1.ACLPasswordTypeSecret {
		return []string{}, nil
	}
	if user.Password == nil || user.Password.Secret == nil || user.Password.Secret.Name == "" {
		return []string{}, &userSecretUnresolvedError{User: user.Name, NameField: nameField}
	}
	passwordSecret := *user.Password.Secret
	userSecretName := passwordSecret.Name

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
			log.Error(nil, "missing password key in secret", "user", user.Name, "secret", userSecretName, "key", key)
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
	return validateSystemSecretData(data, cluster.Spec.ExporterEnabled())
}

func validateSystemSecretData(data map[string][]byte, exporterEnabled bool) error {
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
		if user == exporterUser && !exporterEnabled {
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

func (o *aclOwner) upsertSystemUsersPasswordSecret(ctx context.Context) (*corev1.Secret, error) {
	log := logf.FromContext(ctx)
	var createSecret bool
	secretName := getSystemPasswordSecretName(o.name)
	systemUsersSecret, err := o.operatorSecret(ctx, secretName, legacySystemPasswordSecretName(o.name))
	if err != nil {
		log.Error(err, "failed to fetch system users secret")
		return nil, err
	}
	if systemUsersSecret == nil {
		log.V(2).Info("creating internal secret", "secretName", secretName)

		systemUsersSecret = &corev1.Secret{}
		systemUsersSecret.Type = AclSecretType
		systemUsersSecret.ObjectMeta = metav1.ObjectMeta{
			Name:      secretName,
			Namespace: o.namespace,
			Labels:    o.labels,
		}
		// Register ownership of the new internal Secret
		if err := controllerutil.SetControllerReference(o.obj, systemUsersSecret, o.rc.Scheme); err != nil {
			log.Error(err, "Failed to grab ownership of system users secret")
			o.rc.Recorder.Eventf(o.obj, nil, corev1.EventTypeWarning, "InternalSecretsCreationFailed", "ReconcileUsers", "Failed to grab ownership of system users secret: %v", err)
			return systemUsersSecret, err
		}
		createSecret = true
	}
	if systemUsersSecret.Data == nil {
		systemUsersSecret.Data = make(map[string][]byte)
	}

	filled := map[string]bool{}
	for _, user := range systemUsers {
		if _, alreadyExist := systemUsersSecret.Data[user]; alreadyExist {
			continue
		}
		if user == exporterUser && !o.exporterEnabled {
			continue
		}
		password, err := generatePassword(passwordLength)
		if err != nil {
			log.Error(err, "Failed to generate random password", "username", user)
			o.rc.Recorder.Eventf(o.obj, nil, corev1.EventTypeWarning, "InternalSecretsCreationFailed", "ReconcileUsers", "Failed to generate random password: %v", err)
			return systemUsersSecret, err
		}
		systemUsersSecret.Data[user] = password
		filled[user] = true
	}

	beforeRotation := systemUsersSecret.DeepCopy()
	var signals systemPasswordSignals
	rotationHeld := false
	if o.rotation != nil {
		signals, err = o.rotation.signals(ctx, systemUsersSecret)
		if err == nil {
			signals.SkipNext = filled
			err = advanceSystemPasswordRotation(systemUsersSecret, o.exporterEnabled, signals)
		}
		// A held rotation has no pod state to go on, so it leaves
		// ExporterPasswordHeld as it was.
		rotationHeld = err != nil
		if rotationHeld {
			// The users and ACLs do not depend on a rotation step, so a failed
			// step holds the rotation where it was instead of failing them.
			log.Error(err, "system password rotation held")
			o.rc.Recorder.Eventf(o.obj, nil, corev1.EventTypeWarning, "SystemPasswordRotationHeld", "ReconcileUsers",
				"System password rotation is held: %v", err)
			systemUsersSecret = beforeRotation.DeepCopy()
		}
	}
	// A steady Secret is not written again. An Update on every reconcile
	// would change its resourceVersion and requeue the owner forever.
	if !createSecret && len(filled) == 0 && equality.Semantic.DeepEqual(beforeRotation, systemUsersSecret) {
		if o.rotation != nil && !rotationHeld {
			o.rotation.syncExporterHold(systemUsersSecret, signals)
		}
		return systemUsersSecret, nil
	}

	if createSecret {
		err = o.rc.Create(ctx, systemUsersSecret)
	} else {
		err = o.rc.Update(ctx, systemUsersSecret)
	}
	if err != nil {
		return systemUsersSecret, err
	}
	// Only after a successful write, so the condition matches the stored Secret.
	if o.rotation != nil {
		if !rotationHeld {
			o.rotation.syncExporterHold(systemUsersSecret, signals)
		}
		o.rotation.record(beforeRotation, systemUsersSecret)
	}
	return systemUsersSecret, nil
}

func (o *aclOwner) upsertInternalAclSecret(ctx context.Context, aclBytes []byte) error {
	log := logf.FromContext(ctx)
	aclHash := fmt.Sprintf("%x", sha256.Sum256(aclBytes))
	// An "internal" secrets object is used for synchronization
	internalSecretName := getInternalSecretName(o.name)
	internalAclSecret, err := o.operatorSecret(ctx, internalSecretName, legacyInternalSecretName(o.name))
	if err != nil {
		log.Error(err, "failed to fetch internal acl secret")
		return err
	}
	if internalAclSecret == nil {
		// Internal secret was not found.
		// Init, and add metadata to the new Secret object
		log.V(2).Info("creating internal secret", "secretName", internalSecretName)

		internalAclSecret = &corev1.Secret{}
		internalAclSecret.ObjectMeta = metav1.ObjectMeta{
			Name:      internalSecretName,
			Namespace: o.namespace,
			Labels:    o.labels,
			Annotations: map[string]string{
				hashAnnotationKey: aclHash,
			},
		}
		internalAclSecret.Data = map[string][]byte{
			aclFilename: aclBytes,
		}
		internalAclSecret.Type = AclSecretType

		// Register ownership of the new internal Secret
		if err := controllerutil.SetControllerReference(o.obj, internalAclSecret, o.rc.Scheme); err != nil {
			log.Error(err, "Failed to grab ownership of internal secret")
			o.rc.Recorder.Eventf(o.obj, nil, corev1.EventTypeWarning, "InternalSecretsCreationFailed", "ReconcileUsers", "Failed to grab ownership of internal secret: %v", err)
			return err
		}

		// Create the internal Secret
		if err := o.rc.Create(ctx, internalAclSecret); err != nil {
			log.Error(err, "Failed to create internal secret")
			o.rc.Recorder.Eventf(o.obj, nil, corev1.EventTypeWarning, "InternalSecretsCreationFailed", "ReconcileUsers", "Failed to create internal secret: %v", err)
			return err
		}

		o.rc.Recorder.Eventf(o.obj, nil, corev1.EventTypeNormal, "InternalSecretsCreated", "ReconcileUsers", "Created internal ACLs")
		return nil
	}
	// All good; new internal Secret with contents created

	// Calculate, and compare the hashes to
	// determine if anything needs updating. If the hashes are the
	// same, don't update as that would cause infinite reconciliation

	if !upsertAnnotation(internalAclSecret, hashAnnotationKey, aclHash) {
		log.V(1).Info("internal ACLs unchanged")
		return nil
	}
	// Hashes are different; Update the acl contents of the internal secret
	if internalAclSecret.Data == nil {
		internalAclSecret.Data = map[string][]byte{}
	}
	internalAclSecret.Data[aclFilename] = aclBytes

	// Update secret
	if err := o.rc.Update(ctx, internalAclSecret); err != nil {
		log.Error(err, "Failed to update internal secret")
		o.rc.Recorder.Eventf(o.obj, nil, corev1.EventTypeWarning, "InternalSecretsUpdateFailed", "ReconcileUsers", "Failed to update internal secret: %v", err)
		return err
	}

	o.rc.Recorder.Eventf(o.obj, nil, corev1.EventTypeNormal, "InternalSecretsUpdated", "ReconcileUsers", "Synchronized internal ACLs")
	return nil
}

// internalACLSecretExists reports whether the owner already has an aclfile
// in its internal ACL Secret, which is what the nodes keep running while a
// rebuild fails. A Secret whose aclfile entry is missing or empty is no
// fallback: the nodes have nothing to keep. An owner that has only the legacy
// ACL Secret gets it copied first, since that is the aclfile its nodes run and
// the one they mount once they roll onto the new name.
func (o *aclOwner) internalACLSecretExists(ctx context.Context) bool {
	secret, err := o.operatorSecret(ctx, getInternalSecretName(o.name), legacyInternalSecretName(o.name))
	if err != nil {
		logf.FromContext(ctx).Error(err, "failed to read the internal ACL Secret")
		return false
	}
	return secret != nil && len(secret.Data[aclFilename]) > 0
}

// reportUsersACLUnresolved carries the result of the ACL step on the Degraded
// condition. A nil aclErr clears the condition it set earlier, with a Normal
// event on the transition. A non-nil aclErr sets Degraded=UsersACLUnresolved
// and, when the failure first appears or changes, logs it and emits a Warning
// event. The internal ACL Secret keeps its last good aclfile, which the
// running nodes already use and new nodes mount too; the system users take
// their passwords from the system-passwords Secret, so the operator still
// reaches every node.
func reportUsersACLUnresolved(ctx context.Context, recorder events.EventRecorder, obj client.Object, conditions *[]metav1.Condition, generation int64, aclErr error) {
	// Copy the condition: SetStatusCondition updates the stored one in place.
	var previous metav1.Condition
	if found := meta.FindStatusCondition(*conditions, valkeyiov1alpha1.ConditionDegraded); found != nil {
		previous = *found
	}
	wasUnresolved := previous.Status == metav1.ConditionTrue && previous.Reason == valkeyiov1alpha1.ReasonUsersACLUnresolved
	if aclErr == nil {
		if wasUnresolved {
			meta.RemoveStatusCondition(conditions, valkeyiov1alpha1.ConditionDegraded)
			recorder.Eventf(obj, nil, corev1.EventTypeNormal, "UsersACLResolved", "ReconcileUsersACL", "Users ACL rebuilt; previously: %s", previous.Message)
		}
		return
	}
	message := aclErr.Error()
	setConditionOn(conditions, generation, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonUsersACLUnresolved, message, metav1.ConditionTrue)
	// The healthy branch may have appended the nodes that cannot apply the
	// aclfile to this message; the failure itself is unchanged then.
	if wasUnresolved && (previous.Message == message || strings.HasPrefix(previous.Message, message+aclNotAppliedSeparator)) {
		return
	}
	logf.FromContext(ctx).Error(aclErr, "users ACL not updated, nodes keep the last applied aclfile")
	recorder.Eventf(obj, nil, corev1.EventTypeWarning, "UsersACLUnresolved", "ReconcileUsersACL", "Users ACL not updated, nodes keep the last applied aclfile: %v", aclErr)
}
