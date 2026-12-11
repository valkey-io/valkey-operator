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
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestOperatorUserPasswordSecret(t *testing.T) {
	sel := operatorUserPasswordSecret("c1")
	assert.NotNil(t, sel)
	assert.Equal(t, "valkey-c1-system-passwords", sel.Name)
	assert.Equal(t, "_operator", sel.Key)
	assert.NotNil(t, sel.Optional)
	assert.True(t, *sel.Optional)
}

var buildAclPasswords = map[string][]string{
	"alice": {"a71153805265764af6f55b4e0ce38858cde64e6e24b9a9b14e32262760572137"},
	"david": {
		"7447bd019c69af5975c54072b40f9c24d1105836cbd68408d6df7be76ac42ab1",
		"4b31cf3c1347d94fe80efb0c848579c5730d63efef2f5eaf32f78a7ca251833b",
	},
	"frank": {"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"},
}

var buildAclExpected = map[string]string{
	"alice":   "user alice on #a71153805265764af6f55b4e0ce38858cde64e6e24b9a9b14e32262760572137 ~app:* ~cache:* %R~shared:* %R~config:* %W~logs:* %W~metrics:* resetchannels &notifications:* &events:* +@read +@write +@connection -@admin -@dangerous +client|setname +debug",
	"bob":     "user bob on nopass +@all -@admin ~* &*",
	"charlie": "user charlie off nopass +@admin",
	"david":   "user david on #7447bd019c69af5975c54072b40f9c24d1105836cbd68408d6df7be76ac42ab1 #4b31cf3c1347d94fe80efb0c848579c5730d63efef2f5eaf32f78a7ca251833b +@admin",
	"edward":  "user edward on +@admin",
	"frank":   "user frank on #9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08 +@read",
}

func TestBuildAclFileContents(t *testing.T) {
	adminOnly := valkeyiov1alpha1.ACLPermissions{
		Commands: valkeyiov1alpha1.CommandsAclSpec{Allow: []string{"@admin"}},
	}
	users := []valkeyiov1alpha1.ACLUserSpec{
		{
			Name:  "alice",
			State: valkeyiov1alpha1.ACLUserStateEnabled,
			Password: &valkeyiov1alpha1.ACLUserPassword{
				Type:   valkeyiov1alpha1.ACLPasswordTypeSecret,
				Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: "alice-secret", Keys: []string{"alice"}},
			},
			ACLPermissions: legacyBuildAclUsers[0].ACLPermissions,
		},
		{
			Name:           "bob",
			Password:       &valkeyiov1alpha1.ACLUserPassword{Type: valkeyiov1alpha1.ACLPasswordTypeAny},
			ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: "+@all -@admin ~* &*"},
		},
		{
			Name:           "charlie",
			State:          valkeyiov1alpha1.ACLUserStateDisabled,
			Password:       &valkeyiov1alpha1.ACLUserPassword{Type: valkeyiov1alpha1.ACLPasswordTypeAny},
			ACLPermissions: adminOnly,
		},
		{
			Name: "david",
			Password: &valkeyiov1alpha1.ACLUserPassword{
				Secret: &valkeyiov1alpha1.PasswordSecretSpec{Keys: []string{"davidold", "davidnew"}},
			},
			ACLPermissions: adminOnly,
		},
		{
			Name:           "edward",
			Password:       &valkeyiov1alpha1.ACLUserPassword{Type: valkeyiov1alpha1.ACLPasswordTypeDisabled},
			ACLPermissions: adminOnly,
		},
		{
			// No state or password block behaves as Enabled and Secret.
			Name: "frank",
			ACLPermissions: valkeyiov1alpha1.ACLPermissions{
				Commands: valkeyiov1alpha1.CommandsAclSpec{Allow: []string{"@read"}},
			},
		},
	}

	for _, user := range users {
		acl := buildUserAcl(user, buildAclPasswords[user.Name])
		assert.Equal(t, buildAclExpected[user.Name], strings.TrimSpace(acl), user.Name)
	}
}

// Converted legacy users must render the same lines they did before
// spec.acl.users existed, so moving users between the fields changes nothing.
func TestBuildUserAclLegacyParity(t *testing.T) {
	for _, legacy := range legacyBuildAclUsers {
		acl := buildUserAcl(legacy.ToACLUser(), buildAclPasswords[legacy.Name])
		assert.Equal(t, buildAclExpected[legacy.Name], strings.TrimSpace(acl), legacy.Name)
	}
}

var legacyBuildAclUsers = []valkeyiov1alpha1.UserAclSpec{
	{
		Name:    "alice",
		Enabled: true,
		PasswordSecret: valkeyiov1alpha1.PasswordSecretSpec{
			Name: "alice-secret",
			Keys: []string{"alice"},
		},
		NoPassword: false,
		ACLPermissions: valkeyiov1alpha1.ACLPermissions{
			Commands: valkeyiov1alpha1.CommandsAclSpec{
				Allow: []string{"@read", "@write", "@connection"},
				Deny:  []string{"@admin", "@dangerous"},
			},
			Keys: valkeyiov1alpha1.KeysAclSpec{
				ReadWrite: []string{"app:*", "cache:*"},
				ReadOnly:  []string{"shared:*", "config:*"},
				WriteOnly: []string{"logs:*", "metrics:*"},
			},
			Channels: valkeyiov1alpha1.ChannelsAclSpec{
				Patterns: []string{"notifications:*", "events:*"},
			},
			RawAcl: "+client|setname +debug",
		},
	},
	{
		Name:       "bob",
		Enabled:    true,
		NoPassword: true,
		ACLPermissions: valkeyiov1alpha1.ACLPermissions{
			RawAcl: "+@all -@admin ~* &*",
		},
	},
	{
		Name:       "charlie",
		Enabled:    false,
		NoPassword: true,
		ACLPermissions: valkeyiov1alpha1.ACLPermissions{
			Commands: valkeyiov1alpha1.CommandsAclSpec{
				Allow: []string{"@admin"},
			},
		},
	},
	{
		Name:    "david",
		Enabled: true,
		PasswordSecret: valkeyiov1alpha1.PasswordSecretSpec{
			Keys: []string{"davidold", "davidnew"},
		},
		ACLPermissions: valkeyiov1alpha1.ACLPermissions{
			Commands: valkeyiov1alpha1.CommandsAclSpec{
				Allow: []string{"@admin"},
			},
		},
	},
	{
		Name:       "edward",
		Enabled:    true,
		ResetPass:  true,
		NoPassword: true,
		ACLPermissions: valkeyiov1alpha1.ACLPermissions{
			Commands: valkeyiov1alpha1.CommandsAclSpec{
				Allow: []string{"@admin"},
			},
		},
	},
}

func TestValidateSystemUserPasswordSecret(t *testing.T) {
	userSecret := map[string][]byte{
		operatorUser:    nil,
		replicationUser: nil,
	}
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Exporter: valkeyiov1alpha1.ExporterSpec{
				Enabled: new(true),
			},
		},
	}
	err := validateSystemUserPasswordSecret(userSecret, cluster)
	if !errors.Is(err, errMissingSystemUser) {
		t.Errorf("Validate System Users Password Failed. Expected '%s', got: '%s'", errMissingSystemUser.Error(), err.Error())
	}
}

func TestValidateSystemUserPasswordSecret_UnknownUser(t *testing.T) {
	unknownUser := "_randomuser"
	userSecret := map[string][]byte{
		operatorUser:    nil,
		replicationUser: nil,
		unknownUser:     nil,
	}
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Exporter: valkeyiov1alpha1.ExporterSpec{
				Enabled: new(false),
			},
		},
	}
	err := validateSystemUserPasswordSecret(userSecret, cluster)
	if !errors.Is(err, errUnknownSystemUser) {
		t.Errorf("Validate System Users Password Failed. Expected '%s', got: '%s'", errUnknownSystemUser.Error(), err.Error())
	}
}

func TestValidateSystemUserPasswordSecret_UnknownUserAndMissingRequiredUser(t *testing.T) {
	unknownUser := "_randomuser"
	userSecret := map[string][]byte{
		unknownUser: nil,
	}
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Exporter: valkeyiov1alpha1.ExporterSpec{
				Enabled: new(false),
			},
		},
	}
	err := validateSystemUserPasswordSecret(userSecret, cluster)
	if !errors.Is(err, errMissingSystemUser) {
		t.Errorf("Validate System Users Password Failed. Expected '%s', got: '%s'", errMissingSystemUser.Error(), err.Error())
	}
}

func TestExporterUserAllowsCommandLogMetrics(t *testing.T) {
	rules := strings.Fields(systemUsersAcls[exporterUser])
	index := func(rule string) int {
		for i, r := range rules {
			if r == rule {
				return i
			}
		}
		return -1
	}

	// redis_exporter probes COMMANDLOG support with COMMAND INFO, then reads COMMANDLOG LEN.
	assert.Greater(t, index("+commandlog|len"), -1)
	// ACL rules apply left to right, so the grant must follow the blanket -command.
	assert.Greater(t, index("+command|info"), index("-command"))
	assert.Greater(t, index("-command"), -1)
}

func TestExporterUserGrantsOnlyCalledSubcommands(t *testing.T) {
	rules := strings.Fields(systemUsersAcls[exporterUser])
	index := func(rule string) int {
		for i, r := range rules {
			if r == rule {
				return i
			}
		}
		return -1
	}

	// Whole-container grants would allow CLIENT KILL, SLOWLOG RESET, LATENCY RESET and MEMORY PURGE.
	for _, container := range []string{"+client", "+slowlog", "+latency", "+memory"} {
		assert.Equal(t, -1, index(container), container)
	}

	// +@connection grants the CLIENT container, so -client must follow it.
	assert.Greater(t, index("-client"), index("+@connection"))
	assert.Greater(t, index("+@connection"), -1)

	// Each container is cleared before the subcommands the exporter calls are added back.
	for container, subcommands := range map[string][]string{
		"client":  {"list", "setname"},
		"slowlog": {"get", "len"},
		"latency": {"latest", "histogram"},
	} {
		deny := index("-" + container)
		assert.Greater(t, deny, -1, container)
		for _, sub := range subcommands {
			assert.Greater(t, index("+"+container+"|"+sub), deny, container+"|"+sub)
		}
	}

	// MEMORY USAGE needs a key pattern, which _exporter lacks, so no MEMORY subcommand is granted.
	assert.Greater(t, index("-memory"), -1)
	for _, r := range rules {
		assert.False(t, strings.HasPrefix(r, "+memory|"), r)
	}
}

func TestBuildUserAclUnknownStateIsOff(t *testing.T) {
	user := valkeyiov1alpha1.ACLUserSpec{
		Name:     "alice",
		State:    "Paused",
		Password: &valkeyiov1alpha1.ACLUserPassword{Type: valkeyiov1alpha1.ACLPasswordTypeAny},
	}

	assert.Equal(t, "user alice off nopass", strings.TrimSpace(buildUserAcl(user, nil)))
}

func TestDeprecatedFieldConfigWarnings(t *testing.T) {
	legacy := []valkeyiov1alpha1.UserAclSpec{{Name: "bob", Enabled: true, NoPassword: true}}

	warnings := deprecatedFieldConfigWarnings(&valkeyiov1alpha1.ValkeyCluster{
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{Users: legacy}, //nolint:staticcheck // legacy spec.users
	})
	if assert.Len(t, warnings, 1) {
		assert.Equal(t, valkeyiov1alpha1.ReasonDeprecatedField, warnings[0].reason)
		assert.Contains(t, warnings[0].message, "spec.users is deprecated")
		assert.Contains(t, warnings[0].message, "spec.acl.users")
	}

	replicas := &valkeyiov1alpha1.ValkeyCluster{}
	replicas.Spec.Replicas = 2 //nolint:staticcheck // legacy spec.replicas
	warnings = deprecatedFieldConfigWarnings(replicas)
	if assert.Len(t, warnings, 1) {
		assert.Equal(t, valkeyiov1alpha1.ReasonDeprecatedField, warnings[0].reason)
		assert.Contains(t, warnings[0].message, "set spec.replicasPerShard: 2 and remove spec.replicas in the same update")
	}

	both := &valkeyiov1alpha1.ValkeyCluster{
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{Users: legacy}, //nolint:staticcheck // legacy spec.users
	}
	both.Spec.Replicas = 1 //nolint:staticcheck // legacy spec.replicas
	assert.Len(t, deprecatedFieldConfigWarnings(both), 2)

	assert.Empty(t, deprecatedFieldConfigWarnings(&valkeyiov1alpha1.ValkeyCluster{
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{Name: "bob"}}},
		},
	}))
	assert.Empty(t, deprecatedFieldConfigWarnings(&valkeyiov1alpha1.ValkeyCluster{
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{Users: []valkeyiov1alpha1.UserAclSpec{}}, //nolint:staticcheck // legacy spec.users
	}))
}

// The API server requires the Secret's name, but a cluster stored before it
// did keeps a user without one through validation ratcheting. The operator no
// longer reads <cluster>-users for such a user, and names the missing field.
func TestReconcileUsersAclNamesTheUnsetSecretNameField(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	newReconciler := func() *ValkeyClusterReconciler {
		fallback := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "c-users", Namespace: "ns"},
			Data:       map[string][]byte{"alice": []byte("alice-pw")},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fallback).Build()
		return &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(100)}
	}
	cluster := func(spec valkeyiov1alpha1.ValkeyClusterSpec) *valkeyiov1alpha1.ValkeyCluster {
		return &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cluster-uid"}, Spec: spec}
	}

	for desc, tc := range map[string]struct {
		spec valkeyiov1alpha1.ValkeyClusterSpec
		want string
	}{
		"spec.acl.users": {
			spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
				Name:     "alice",
				Password: &valkeyiov1alpha1.ACLUserPassword{Secret: &valkeyiov1alpha1.PasswordSecretSpec{Keys: []string{"alice"}}},
			}}}},
			want: "user alice: password.secret.name is not set",
		},
		"spec.users": {
			spec: valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, Users: []valkeyiov1alpha1.UserAclSpec{{Name: "alice", Enabled: true}}}, //nolint:staticcheck // legacy spec.users
			want: "user alice: passwordSecret.name is not set",
		},
	} {
		t.Run(desc, func(t *testing.T) {
			err := newReconciler().reconcileUsersAcl(ctx, cluster(tc.spec))
			var unresolved *userSecretUnresolvedError
			require.ErrorAs(t, err, &unresolved, "kept on the last good aclfile like a missing Secret")
			assert.EqualError(t, err, tc.want)
		})
	}

	t.Run("not for a disabled user", func(t *testing.T) {
		spec := valkeyiov1alpha1.ValkeyClusterSpec{Shards: 1, ACL: &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{{
			Name: "alice", State: valkeyiov1alpha1.ACLUserStateDisabled,
		}}}}
		require.NoError(t, newReconciler().reconcileUsersAcl(ctx, cluster(spec)))
	})
}

func TestFetchUserPasswordsEmptySecretValue(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "cache-users", Namespace: "default"},
				Data:       map[string][]byte{"alice": tt.value},
			}
			user := valkeyiov1alpha1.ACLUserSpec{
				Name:     "alice",
				Password: &valkeyiov1alpha1.ACLUserPassword{Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: "cache-users"}},
			}
			hashes, err := fetchUserPasswords(context.Background(), user, "password.secret.name", providerTestClient(t, secret), "default")
			require.NoError(t, err)
			assert.Equal(t, []string{"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}, hashes)
		})
	}
}

func TestPreHashedPassword(t *testing.T) {
	const hash = "a71153805265764af6f55b4e0ce38858cde64e6e24b9a9b14e32262760572137"
	cases := []struct {
		name     string
		in       string
		want     string
		wantHash bool
	}{
		{"lowercase hash", "#" + hash, hash, true},
		{"uppercase hash is lowercased", "#" + strings.ToUpper(hash), hash, true},
		{"65 bytes but not hex is plaintext", "#" + strings.Repeat("z", 64), "", false},
		{"hash with trailing newline is plaintext", "#" + hash + "\n", "", false},
		{"no leading #", "x" + hash, "", false},
		{"empty", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := preHashedPassword([]byte(tc.in))
			assert.Equal(t, tc.wantHash, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestReconcileUsersAclHoldsRotationWhenUserSecretUnresolved(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))

	drainEvents := func(rec *events.FakeRecorder) []string {
		var got []string
		for {
			select {
			case e := <-rec.Events:
				got = append(got, e)
			default:
				return got
			}
		}
	}

	newCluster := func(exporterEnabled bool, rotationDays int32) *valkeyiov1alpha1.ValkeyCluster {
		acl := &valkeyiov1alpha1.ACLSpec{
			Users: []valkeyiov1alpha1.ACLUserSpec{{
				Name: "alice",
				Password: &valkeyiov1alpha1.ACLUserPassword{
					Secret: &valkeyiov1alpha1.PasswordSecretSpec{Name: "users"},
				},
			}},
		}
		if rotationDays > 0 {
			acl.SystemUsers = &valkeyiov1alpha1.SystemUsersSpec{
				PasswordRotation: &valkeyiov1alpha1.SystemPasswordRotationSpec{IntervalDays: rotationDays},
			}
		}
		return &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "ns", UID: "cluster-uid"},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Shards:   1,
				Exporter: valkeyiov1alpha1.ExporterSpec{Enabled: &exporterEnabled},
				ACL:      acl,
			},
		}
	}

	t.Run("cutover stays held until user secret is resolved", func(t *testing.T) {
		cluster := newCluster(false, 30)
		userSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "users", Namespace: "ns"},
			Data:       map[string][]byte{"alice": []byte("alice-pw")},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, userSecret).Build()
		recorder := events.NewFakeRecorder(20)
		r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: recorder}

		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		// Put the system-password Secret into cutover with previous passwords and
		// reconcile so the aclfile holds those previous hashes.
		sysSecret := &corev1.Secret{}
		sysKey := client.ObjectKey{Name: getSystemPasswordSecretName(cluster.Name), Namespace: cluster.Namespace}
		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		oldOp := []byte("op-old")
		oldRep := []byte("re-old")
		sysSecret.Data[systemPasswordPreviousKey(operatorUser)] = oldOp
		sysSecret.Data[systemPasswordPreviousKey(replicationUser)] = oldRep
		if sysSecret.Annotations == nil {
			sysSecret.Annotations = map[string]string{}
		}
		sysSecret.Annotations[annotationSystemPasswordsRotationPhase] = systemPasswordPhaseCutover
		sysSecret.Annotations[annotationSystemPasswordsCutoverAt] = time.Now().Format(time.RFC3339Nano)
		require.NoError(t, c.Update(ctx, sysSecret))
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		aclSecret := &corev1.Secret{}
		aclKey := client.ObjectKey{Name: getInternalSecretName(cluster.Name), Namespace: cluster.Namespace}
		require.NoError(t, c.Get(ctx, aclKey, aclSecret))
		aclBefore := string(aclSecret.Data[aclFilename])
		require.Contains(t, aclBefore, "#"+systemPasswordDigest(oldOp))
		require.Contains(t, aclBefore, "#"+systemPasswordDigest(oldRep))

		// Break the user Secret and advance past the cutover grace.
		require.NoError(t, c.Delete(ctx, userSecret))
		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		sysSecret.Annotations[annotationSystemPasswordsCutoverAt] = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
		require.NoError(t, c.Update(ctx, sysSecret))
		drainEvents(recorder)

		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found"+systemPasswordRotationHeldSuffix)
		r.reportUsersACLUnresolved(ctx, cluster, err)

		// Previous passwords and phase must remain untouched while the aclfile cannot be rebuilt.
		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		assert.Equal(t, oldOp, sysSecret.Data[systemPasswordPreviousKey(operatorUser)])
		assert.Equal(t, oldRep, sysSecret.Data[systemPasswordPreviousKey(replicationUser)])
		assert.Equal(t, systemPasswordPhaseCutover, sysSecret.Annotations[annotationSystemPasswordsRotationPhase])
		heldRV := sysSecret.ResourceVersion

		require.NoError(t, c.Get(ctx, aclKey, aclSecret))
		assert.Equal(t, aclBefore, string(aclSecret.Data[aclFilename]))

		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, cond)
		assert.Equal(t, valkeyiov1alpha1.ReasonUsersACLUnresolved, cond.Reason)
		assert.Equal(t, "user alice: Secret users not found"+systemPasswordRotationHeldSuffix, cond.Message)

		evts := drainEvents(recorder)
		require.Len(t, evts, 1, "expected a single UsersACLUnresolved warning, got %v", evts)
		assert.Contains(t, evts[0], "Warning UsersACLUnresolved")
		assert.Contains(t, evts[0], "Secret users not found"+systemPasswordRotationHeldSuffix)

		// A second held reconcile must not rewrite the steady system-passwords Secret
		// or emit another warning for the same outage.
		err = r.reconcileUsersAcl(ctx, cluster)
		require.ErrorAs(t, err, &unresolved)
		r.reportUsersACLUnresolved(ctx, cluster, err)
		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		assert.Equal(t, heldRV, sysSecret.ResourceVersion)
		assert.Empty(t, drainEvents(recorder), "repeated held reconciles must not duplicate warnings")

		// Restoring the user Secret lets cutover finish and updates the aclfile together.
		require.NoError(t, c.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "users", Namespace: "ns"},
			Data:       map[string][]byte{"alice": []byte("alice-pw")},
		}))
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
		r.reportUsersACLUnresolved(ctx, cluster, nil)

		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		assert.Empty(t, sysSecret.Data[systemPasswordPreviousKey(operatorUser)])
		assert.Empty(t, sysSecret.Data[systemPasswordPreviousKey(replicationUser)])
		assert.Empty(t, sysSecret.Annotations[annotationSystemPasswordsRotationPhase])
		assert.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded))

		require.NoError(t, c.Get(ctx, aclKey, aclSecret))
		assert.NotContains(t, string(aclSecret.Data[aclFilename]), "#"+systemPasswordDigest(oldOp))
		assert.NotContains(t, string(aclSecret.Data[aclFilename]), "#"+systemPasswordDigest(oldRep))
		recoveryEvts := drainEvents(recorder)
		assert.True(t, func() bool {
			for _, e := range recoveryEvts {
				if strings.Contains(e, "Normal SystemPasswordRotationFinished") {
					return true
				}
			}
			return false
		}(), "expected SystemPasswordRotationFinished after recovery, got %v", recoveryEvts)
		assert.True(t, func() bool {
			for _, e := range recoveryEvts {
				if strings.Contains(e, "Normal UsersACLResolved") {
					return true
				}
			}
			return false
		}(), "expected UsersACLResolved after recovery, got %v", recoveryEvts)
	})

	t.Run("held exporter password reports hold only once exporter pods catch up", func(t *testing.T) {
		cluster := newCluster(true, 0)
		userSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "users", Namespace: "ns"},
			Data:       map[string][]byte{"alice": []byte("alice-pw")},
		}
		heldAt := time.Now().Add(-time.Hour)
		exporterPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c1-0-0",
				Namespace: "ns",
				Labels:    map[string]string{LabelCluster: cluster.Name},
			},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: metricsExporterContainerName,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
					StartedAt: metav1.NewTime(heldAt.Add(-time.Minute)),
				}},
			}}},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1.Pod{}).
			WithObjects(cluster, userSecret, exporterPod).Build()
		recorder := events.NewFakeRecorder(20)
		r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: recorder}

		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		sysKey := client.ObjectKey{Name: getSystemPasswordSecretName(cluster.Name), Namespace: cluster.Namespace}
		sysSecret := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		oldExporter := []byte("ex-old")
		sysSecret.Data[systemPasswordPreviousKey(exporterUser)] = oldExporter
		if sysSecret.Annotations == nil {
			sysSecret.Annotations = map[string]string{}
		}
		sysSecret.Annotations[annotationExporterPasswordHeldSince] = heldAt.Format(time.RFC3339Nano)
		require.NoError(t, c.Update(ctx, sysSecret))
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		aclKey := client.ObjectKey{Name: getInternalSecretName(cluster.Name), Namespace: cluster.Namespace}
		aclSecret := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, aclKey, aclSecret))
		require.Contains(t, string(aclSecret.Data[aclFilename]), "#"+systemPasswordDigest(oldExporter))
		require.True(t, meta.IsStatusConditionTrue(cluster.Status.Conditions, valkeyiov1alpha1.ConditionExporterPasswordHeld))

		// Break the user Secret while the exporter pod is still on the old password.
		// Restoring the Secret would not release _exporter.previous yet, so no hold is reported.
		require.NoError(t, c.Delete(ctx, userSecret))
		drainEvents(recorder)

		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found")
		r.reportUsersACLUnresolved(ctx, cluster, err)

		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		assert.Equal(t, oldExporter, sysSecret.Data[systemPasswordPreviousKey(exporterUser)])
		assert.True(t, meta.IsStatusConditionTrue(cluster.Status.Conditions, valkeyiov1alpha1.ConditionExporterPasswordHeld))
		cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, cond)
		assert.Equal(t, "user alice: Secret users not found", cond.Message)
		evts := drainEvents(recorder)
		require.Len(t, evts, 1, "expected only UsersACLUnresolved warning, got %v", evts)
		assert.Contains(t, evts[0], "Warning UsersACLUnresolved")
		assert.NotContains(t, evts[0], systemPasswordRotationHeldSuffix)

		// Repeating while the exporter still has not restarted emits no extra warnings.
		err = r.reconcileUsersAcl(ctx, cluster)
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found")
		r.reportUsersACLUnresolved(ctx, cluster, err)
		assert.Empty(t, drainEvents(recorder))

		// Once the exporter pod restarts past grace, _exporter.previous is ready to release
		// but held back by the missing user Secret, so the hold is reported once.
		pod := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(exporterPod), pod))
		pod.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(heldAt.Add(systemPasswordCutoverGrace + time.Minute))
		require.NoError(t, c.Status().Update(ctx, pod))

		err = r.reconcileUsersAcl(ctx, cluster)
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found"+systemPasswordRotationHeldSuffix)
		r.reportUsersACLUnresolved(ctx, cluster, err)

		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		assert.Equal(t, oldExporter, sysSecret.Data[systemPasswordPreviousKey(exporterUser)])
		assert.True(t, meta.IsStatusConditionTrue(cluster.Status.Conditions, valkeyiov1alpha1.ConditionExporterPasswordHeld))
		cond = meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		require.NotNil(t, cond)
		assert.Equal(t, "user alice: Secret users not found"+systemPasswordRotationHeldSuffix, cond.Message)
		evts = drainEvents(recorder)
		require.Len(t, evts, 1, "expected a single UsersACLUnresolved warning when hold starts, got %v", evts)
		assert.Contains(t, evts[0], "Warning UsersACLUnresolved")
		assert.Contains(t, evts[0], systemPasswordRotationHeldSuffix)

		// Subsequent reconciles during the same outage must not repeat the warning.
		err = r.reconcileUsersAcl(ctx, cluster)
		require.ErrorAs(t, err, &unresolved)
		r.reportUsersACLUnresolved(ctx, cluster, err)
		assert.Empty(t, drainEvents(recorder))

		// Fixing the user Secret releases the held exporter password and updates the aclfile.
		require.NoError(t, c.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "users", Namespace: "ns"},
			Data:       map[string][]byte{"alice": []byte("alice-pw")},
		}))
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
		r.reportUsersACLUnresolved(ctx, cluster, nil)
		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		assert.Empty(t, sysSecret.Data[systemPasswordPreviousKey(exporterUser)])
		assert.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionExporterPasswordHeld))
		assert.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded))
		require.NoError(t, c.Get(ctx, aclKey, aclSecret))
		assert.NotContains(t, string(aclSecret.Data[aclFilename]), "#"+systemPasswordDigest(oldExporter))
	})

	t.Run("pod list error while checking held exporter does not report false hold", func(t *testing.T) {
		cluster := newCluster(true, 0)
		sysSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      getSystemPasswordSecretName(cluster.Name),
				Namespace: cluster.Namespace,
				Annotations: map[string]string{
					annotationExporterPasswordHeldSince: time.Now().Add(-time.Hour).Format(time.RFC3339Nano),
				},
			},
			Data: map[string][]byte{
				operatorUser:                            []byte("op-cur"),
				replicationUser:                         []byte("re-cur"),
				exporterUser:                            []byte("ex-cur"),
				systemPasswordPreviousKey(exporterUser): []byte("ex-old"),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, sysSecret).Build()
		recorder := events.NewFakeRecorder(20)
		r := &ValkeyClusterReconciler{
			Client:    c,
			APIReader: failingPodListReader{Reader: c, err: errors.New("pod list failed")},
			Scheme:    scheme,
			Recorder:  recorder,
		}

		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found")
		assert.Empty(t, drainEvents(recorder))

		stored := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sysSecret), stored))
		assert.Equal(t, []byte("ex-old"), stored.Data[systemPasswordPreviousKey(exporterUser)])
	})

	t.Run("missing system password keys are still filled while rotation is held", func(t *testing.T) {
		cluster := newCluster(true, 30)
		sysSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      getSystemPasswordSecretName(cluster.Name),
				Namespace: cluster.Namespace,
				Annotations: map[string]string{
					annotationSystemPasswordsRotationPhase: systemPasswordPhaseCutover,
					annotationSystemPasswordsCutoverAt:     time.Now().Add(-time.Hour).Format(time.RFC3339Nano),
				},
			},
			Data: map[string][]byte{
				operatorUser:                            []byte("op-new"),
				replicationUser:                         []byte("re-new"),
				systemPasswordPreviousKey(operatorUser): []byte("op-old"),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, sysSecret).Build()
		recorder := events.NewFakeRecorder(20)
		r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: recorder}

		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)
		assert.Contains(t, err.Error(), systemPasswordRotationHeldSuffix)

		stored := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sysSecret), stored))
		assert.NotEmpty(t, stored.Data[exporterUser], "missing _exporter key must still be filled")
		assert.Equal(t, []byte("op-old"), stored.Data[systemPasswordPreviousKey(operatorUser)], "rotation must not advance")
		assert.Equal(t, systemPasswordPhaseCutover, stored.Annotations[annotationSystemPasswordsRotationPhase])
	})

	t.Run("no rotation held notice when rotation is inactive", func(t *testing.T) {
		cluster := newCluster(false, 0)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
		recorder := events.NewFakeRecorder(20)
		r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: recorder}

		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found")
		assert.Empty(t, drainEvents(recorder))
	})

	t.Run("due rotation stays held and is reported once while user secret is unresolved", func(t *testing.T) {
		cluster := newCluster(false, 30)
		sysSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      getSystemPasswordSecretName(cluster.Name),
				Namespace: cluster.Namespace,
				Annotations: map[string]string{
					annotationSystemPasswordsCurrentSince: time.Now().Add(-40 * 24 * time.Hour).Format(time.RFC3339Nano),
				},
			},
			Data: map[string][]byte{
				operatorUser:    []byte("op-cur"),
				replicationUser: []byte("re-cur"),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, sysSecret).Build()
		recorder := events.NewFakeRecorder(20)
		r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: recorder}

		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found"+systemPasswordRotationHeldSuffix)
		r.reportUsersACLUnresolved(ctx, cluster, err)

		stored := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sysSecret), stored))
		assert.Empty(t, stored.Annotations[annotationSystemPasswordsRotationPhase])
		assert.False(t, systemPasswordHasSuffix(stored.Data, systemPasswordNextSuffix))

		evts := drainEvents(recorder)
		require.Len(t, evts, 1)
		assert.Contains(t, evts[0], "Warning UsersACLUnresolved")
		assert.Contains(t, evts[0], systemPasswordRotationHeldSuffix)

		// Repeating does not duplicate the warning.
		err = r.reconcileUsersAcl(ctx, cluster)
		require.ErrorAs(t, err, &unresolved)
		r.reportUsersACLUnresolved(ctx, cluster, err)
		assert.Empty(t, drainEvents(recorder))
	})

	t.Run("pending rotation ready to promote stays held until user secret is resolved", func(t *testing.T) {
		cluster := newCluster(false, 30)
		userSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "users", Namespace: "ns"},
			Data:       map[string][]byte{"alice": []byte("alice-pw")},
		}
		node := &valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c1-0-0",
				Namespace: "ns",
				Labels:    map[string]string{LabelCluster: cluster.Name},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, userSecret, node).Build()
		recorder := events.NewFakeRecorder(20)
		r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: recorder}

		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		sysKey := client.ObjectKey{Name: getSystemPasswordSecretName(cluster.Name), Namespace: cluster.Namespace}
		sysSecret := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		origOp := append([]byte(nil), sysSecret.Data[operatorUser]...)
		nextOp := []byte("op-next")
		nextRep := []byte("re-next")
		sysSecret.Data[systemPasswordNextKey(operatorUser)] = nextOp
		sysSecret.Data[systemPasswordNextKey(replicationUser)] = nextRep
		if sysSecret.Annotations == nil {
			sysSecret.Annotations = map[string]string{}
		}
		sysSecret.Annotations[annotationSystemPasswordsRotationPhase] = systemPasswordPhasePending
		require.NoError(t, c.Update(ctx, sysSecret))
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		// Mark the node as having loaded the ACL that includes the staged .next hashes.
		aclKey := client.ObjectKey{Name: getInternalSecretName(cluster.Name), Namespace: cluster.Namespace}
		aclSecret := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, aclKey, aclSecret))
		rev := aclRevision(desiredUserPasswordHashes(string(aclSecret.Data[aclFilename])))
		require.NotEmpty(t, rev)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(node), node))
		node.Status.AppliedACLRevision = rev
		require.NoError(t, c.Update(ctx, node))

		// Break the user Secret; promotion must stay paused.
		require.NoError(t, c.Delete(ctx, userSecret))
		drainEvents(recorder)

		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found"+systemPasswordRotationHeldSuffix)
		r.reportUsersACLUnresolved(ctx, cluster, err)

		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		assert.Equal(t, origOp, sysSecret.Data[operatorUser])
		assert.Equal(t, nextOp, sysSecret.Data[systemPasswordNextKey(operatorUser)])
		assert.Equal(t, systemPasswordPhasePending, sysSecret.Annotations[annotationSystemPasswordsRotationPhase])
		evts := drainEvents(recorder)
		require.Len(t, evts, 1)
		assert.Contains(t, evts[0], "Warning UsersACLUnresolved")
		assert.Contains(t, evts[0], systemPasswordRotationHeldSuffix)

		// Fixing the user Secret allows promotion to cutover.
		require.NoError(t, c.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "users", Namespace: "ns"},
			Data:       map[string][]byte{"alice": []byte("alice-pw")},
		}))
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
		require.NoError(t, c.Get(ctx, sysKey, sysSecret))
		assert.Equal(t, nextOp, sysSecret.Data[operatorUser])
		assert.Equal(t, origOp, sysSecret.Data[systemPasswordPreviousKey(operatorUser)])
		assert.Equal(t, systemPasswordPhaseCutover, sysSecret.Annotations[annotationSystemPasswordsRotationPhase])
	})

	t.Run("transient user secret read error holds rotation and returns error", func(t *testing.T) {
		cluster := newCluster(false, 30)
		oldOp := []byte("op-old")
		sysSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      getSystemPasswordSecretName(cluster.Name),
				Namespace: cluster.Namespace,
				Annotations: map[string]string{
					annotationSystemPasswordsRotationPhase: systemPasswordPhaseCutover,
					annotationSystemPasswordsCutoverAt:     time.Now().Add(-time.Hour).Format(time.RFC3339Nano),
				},
			},
			Data: map[string][]byte{
				operatorUser:                            []byte("op-new"),
				replicationUser:                         []byte("re-new"),
				systemPasswordPreviousKey(operatorUser): oldOp,
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, sysSecret).Build()
		apiErr := errors.New("apiserver unavailable")
		recorder := events.NewFakeRecorder(20)
		r := &ValkeyClusterReconciler{
			Client:    c,
			APIReader: failingUserSecretReader{Reader: c, secretName: "users", err: apiErr},
			Scheme:    scheme,
			Recorder:  recorder,
		}

		err := r.reconcileUsersAcl(ctx, cluster)
		require.ErrorIs(t, err, apiErr)
		var unresolved *userSecretUnresolvedError
		assert.NotErrorAs(t, err, &unresolved)
		assert.Contains(t, err.Error(), systemPasswordRotationHeldSuffix)
		assert.Empty(t, drainEvents(recorder))

		stored := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sysSecret), stored))
		assert.Equal(t, oldOp, stored.Data[systemPasswordPreviousKey(operatorUser)])
		assert.Equal(t, systemPasswordPhaseCutover, stored.Annotations[annotationSystemPasswordsRotationPhase])
	})

	t.Run("idle clock bookkeeping continues during unresolved user outage", func(t *testing.T) {
		// Enabling rotation for the first time stamps currentSince without starting rotation or warning.
		cluster := newCluster(false, 30)
		sysSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      getSystemPasswordSecretName(cluster.Name),
				Namespace: cluster.Namespace,
			},
			Data: map[string][]byte{
				operatorUser:    []byte("op-cur"),
				replicationUser: []byte("re-cur"),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, sysSecret).Build()
		recorder := events.NewFakeRecorder(20)
		r := &ValkeyClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: recorder}

		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found")

		stored := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sysSecret), stored))
		assert.NotEmpty(t, stored.Annotations[annotationSystemPasswordsCurrentSince])
		assert.Empty(t, stored.Annotations[annotationSystemPasswordsRotationPhase])
		assert.Empty(t, drainEvents(recorder))

		// A second reconcile does not rewrite the Secret once the clock is stamped.
		stampedRV := stored.ResourceVersion
		err = r.reconcileUsersAcl(ctx, cluster)
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sysSecret), stored))
		assert.Equal(t, stampedRV, stored.ResourceVersion)

		// Disabling rotation during the outage clears currentSince so re-enabling waits a full interval.
		stored.Annotations[annotationSystemPasswordsCurrentSince] = time.Now().Add(-40 * 24 * time.Hour).Format(time.RFC3339Nano)
		require.NoError(t, c.Update(ctx, stored))
		cluster.Spec.ACL.SystemUsers = nil
		err = r.reconcileUsersAcl(ctx, cluster)
		require.ErrorAs(t, err, &unresolved)
		assert.EqualError(t, err, "user alice: Secret users not found")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sysSecret), stored))
		assert.Empty(t, stored.Annotations[annotationSystemPasswordsCurrentSince])

		// Re-enabling rotation and fixing the user Secret stamps a fresh clock instead of rotating immediately.
		cluster.Spec.ACL.SystemUsers = &valkeyiov1alpha1.SystemUsersSpec{
			PasswordRotation: &valkeyiov1alpha1.SystemPasswordRotationSpec{IntervalDays: 30},
		}
		require.NoError(t, c.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "users", Namespace: "ns"},
			Data:       map[string][]byte{"alice": []byte("alice-pw")},
		}))
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sysSecret), stored))
		assert.NotEmpty(t, stored.Annotations[annotationSystemPasswordsCurrentSince])
		assert.Empty(t, stored.Annotations[annotationSystemPasswordsRotationPhase])
		assert.False(t, systemPasswordHasSuffix(stored.Data, systemPasswordNextSuffix))
	})
}

type failingUserSecretReader struct {
	client.Reader
	secretName string
	err        error
}

func (f failingUserSecretReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Secret); ok && key.Name == f.secretName {
		return f.err
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

type failingPodListReader struct {
	client.Reader
	err error
}

func (f failingPodListReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.PodList); ok {
		return f.err
	}
	return f.Reader.List(ctx, list, opts...)
}
