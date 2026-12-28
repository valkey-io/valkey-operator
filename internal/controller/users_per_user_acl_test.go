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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

func perUserACLSpec(name, secretName string, keys []string, allow []string, raw string) valkeyiov1alpha1.ACLUserSpec {
	u := valkeyiov1alpha1.ACLUserSpec{
		Name: name,
		Password: &valkeyiov1alpha1.ACLUserPassword{
			Secret: &valkeyiov1alpha1.PasswordSecretSpec{
				Name: new(secretName),
				Keys: keys,
			},
		},
	}
	if len(allow) > 0 {
		u.Commands = &valkeyiov1alpha1.CommandsAclSpec{Allow: allow}
	}
	if raw != "" {
		u.RawAcl = new(raw)
	}
	return u
}

func aclLineForUser(aclFile, username string) (string, bool) {
	prefix := "user " + username + " "
	for line := range strings.SplitSeq(aclFile, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line, true
		}
	}
	return "", false
}

// Missing Secret for an existing user reuses that user's password hashes,
// applies that user's permission changes, and applies changes to other users.
func TestPerUserACLReusesExistingUserHashesAndAppliesOtherChanges(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read", "@connection"}, ""),
			perUserACLSpec("bob", "bob-pw", []string{"current", "previous"}, []string{"@read", "@connection"}, ""),
		},
	}
	aliceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("alice-current")},
	}
	bobSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
		Data: map[string][]byte{
			"current":  []byte("bob-current"),
			"previous": []byte("bob-previous"),
		},
	}
	r, c := newMigrationReconciler(t, cluster, aliceSecret, bobSecret)

	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	// Delete bob's Secret, tighten bob's permissions, expand alice's
	// permissions, and add carol whose Secret exists.
	require.NoError(t, c.Delete(ctx, bobSecret))
	carolSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "carol-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("carol-current")},
	}
	require.NoError(t, c.Create(ctx, carolSecret))

	cluster.Spec.ACL.Users = []valkeyiov1alpha1.ACLUserSpec{
		perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read", "@write", "@connection"}, ""),
		perUserACLSpec("bob", "bob-pw", []string{"current", "previous"}, []string{"@connection"}, ""),
		perUserACLSpec("carol", "carol-pw", []string{"current"}, []string{"@read", "@connection"}, ""),
	}

	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)
	assert.Equal(t, "user bob: Secret bob-pw not found (previous passwords kept)", err.Error())

	aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	acl := string(aclSecret.Data[aclFilename])

	bobLine, found := aclLineForUser(acl, "bob")
	require.True(t, found, "existing broken user must stay in aclfile")
	assert.Contains(t, bobLine, "#"+hashOf("bob-current"))
	assert.Contains(t, bobLine, "#"+hashOf("bob-previous"))
	assert.Contains(t, bobLine, "+@connection")
	assert.NotContains(t, bobLine, "+@read", "permission edits for broken user must still apply")

	aliceLine, found := aclLineForUser(acl, "alice")
	require.True(t, found)
	assert.Contains(t, aliceLine, "#"+hashOf("alice-current"))
	assert.Contains(t, aliceLine, "+@write", "permission edits for other users must apply")

	carolLine, found := aclLineForUser(acl, "carol")
	require.True(t, found, "new user with valid Secret must be added")
	assert.Contains(t, carolLine, "#"+hashOf("carol-current"))
}

// Missing Secret for a new user leaves that user out while applying changes to
// other users.
func TestPerUserACLOmitsNewBrokenUserAndAppliesOtherUsers(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read", "@connection"}, ""),
		},
	}
	aliceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("alice-current")},
	}
	r, c := newMigrationReconciler(t, cluster, aliceSecret)
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	carolSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "carol-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("carol-current")},
	}
	require.NoError(t, c.Create(ctx, carolSecret))

	// Add bob (missing Secret), add carol (valid Secret), and grant alice +@write.
	cluster.Spec.ACL.Users = []valkeyiov1alpha1.ACLUserSpec{
		perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read", "@write", "@connection"}, ""),
		perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read", "@connection"}, ""),
		perUserACLSpec("carol", "carol-pw", []string{"current"}, []string{"@read", "@connection"}, ""),
	}

	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)
	assert.Equal(t, "user bob: Secret bob-pw not found (left out)", err.Error())

	aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	acl := string(aclSecret.Data[aclFilename])

	_, bobFound := aclLineForUser(acl, "bob")
	assert.False(t, bobFound, "new user with missing Secret must be omitted")

	aliceLine, found := aclLineForUser(acl, "alice")
	require.True(t, found)
	assert.Contains(t, aliceLine, "+@write")

	carolLine, found := aclLineForUser(acl, "carol")
	require.True(t, found)
	assert.Contains(t, carolLine, "#"+hashOf("carol-current"))
}

// A missing key in an existing Secret is handled identically to a missing
// Secret: existing users keep their last hashes with updated permissions, new
// users are omitted, and other users still update.
func TestPerUserACLMissingKeyHandledSameAsMissingSecret(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read"}, ""),
			perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read"}, ""),
		},
	}
	aliceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("alice-current")},
	}
	bobSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("bob-current")},
	}
	daveSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "dave-pw", Namespace: "ns"},
		Data:       map[string][]byte{"other": []byte("dave-other")},
	}
	r, c := newMigrationReconciler(t, cluster, aliceSecret, bobSecret, daveSecret)
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	// Break bob by asking for a missing key "previous", add new user dave
	// whose Secret lacks "current", and update alice's permissions.
	cluster.Spec.ACL.Users = []valkeyiov1alpha1.ACLUserSpec{
		perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read", "@write"}, ""),
		perUserACLSpec("bob", "bob-pw", []string{"current", "previous"}, []string{"@connection"}, ""),
		perUserACLSpec("dave", "dave-pw", []string{"current"}, []string{"@read"}, ""),
	}

	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)
	assert.Equal(t, "user bob: Secret bob-pw has no key previous (previous passwords kept); user dave: Secret dave-pw has no key current (left out)", err.Error())

	aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	acl := string(aclSecret.Data[aclFilename])

	bobLine, found := aclLineForUser(acl, "bob")
	require.True(t, found, "existing user with missing key reuses previous hashes")
	assert.Contains(t, bobLine, "#"+hashOf("bob-current"))
	assert.Contains(t, bobLine, "+@connection")
	assert.NotContains(t, bobLine, "+@read")

	_, daveFound := aclLineForUser(acl, "dave")
	assert.False(t, daveFound, "new user with missing key is omitted")

	aliceLine, found := aclLineForUser(acl, "alice")
	require.True(t, found)
	assert.Contains(t, aliceLine, "+@write")
}

// Removing a user takes effect immediately while another user's Secret is
// missing.
func TestPerUserACLRemovesUserWhileAnotherSecretIsMissing(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read"}, ""),
			perUserACLSpec("carol", "carol-pw", []string{"current"}, []string{"@read"}, ""),
		},
	}
	bobSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("bob-current")},
	}
	carolSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "carol-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("carol-current")},
	}
	r, c := newMigrationReconciler(t, cluster, bobSecret, carolSecret)
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	// Break bob's Secret and remove carol from spec.
	require.NoError(t, c.Delete(ctx, bobSecret))
	cluster.Spec.ACL.Users = []valkeyiov1alpha1.ACLUserSpec{
		perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read"}, ""),
	}

	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)
	assert.Equal(t, "user bob: Secret bob-pw not found (previous passwords kept)", err.Error())

	aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	acl := string(aclSecret.Data[aclFilename])

	_, carolFound := aclLineForUser(acl, "carol")
	assert.False(t, carolFound, "removed user must be dropped even while bob's Secret is missing")

	bobLine, bobFound := aclLineForUser(acl, "bob")
	require.True(t, bobFound, "bob keeps authenticating with reused hash")
	assert.Contains(t, bobLine, "#"+hashOf("bob-current"))
}

// A #<hash> inside the free-text permissions field comes after non-hash rules
// and must not be reused as a Secret password hash.
func TestPerUserACLDoesNotReuseHashFromPermissions(t *testing.T) {
	ctx := context.Background()
	permHash := hashOf("sneaky-perm-password")

	t.Run("existing Secret user drops removed permissions hash while reusing Secret hash", func(t *testing.T) {
		cluster := migrationCluster()
		cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
			Users: []valkeyiov1alpha1.ACLUserSpec{
				perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read"}, "#"+permHash),
			},
		}
		bobSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
			Data:       map[string][]byte{"current": []byte("bob-secret-pw")},
		}
		r, c := newMigrationReconciler(t, cluster, bobSecret)
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		// Verify permHash was present in the initial aclfile after +@read.
		aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
		require.True(t, ok)
		initialBob, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "bob")
		require.True(t, found)
		require.Contains(t, initialBob, "#"+permHash)

		// Delete bob's Secret and remove #<permHash> from permissions.
		require.NoError(t, c.Delete(ctx, bobSecret))
		cluster.Spec.ACL.Users = []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read"}, ""),
		}

		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)

		aclSecret, ok = getSecret(t, c, getInternalSecretName(cluster.Name))
		require.True(t, ok)
		bobLine, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "bob")
		require.True(t, found)
		assert.Contains(t, bobLine, "#"+hashOf("bob-secret-pw"), "real Secret hash is reused")
		assert.NotContains(t, bobLine, "#"+permHash, "#<hash> from permissions must not be reused as a password")
	})

	t.Run("user without Secret hashes does not pick up a #<hash> from permissions", func(t *testing.T) {
		cluster := migrationCluster()
		// Start with password type Any (nopass) and a #<hash> inside permissions.
		cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
			Users: []valkeyiov1alpha1.ACLUserSpec{{
				Name:           "bob",
				Password:       &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeAny)},
				ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: new("+@read #" + permHash)},
			}},
		}
		r, c := newMigrationReconciler(t, cluster)
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		// Switch bob to a missing Secret and clean permissions.
		cluster.Spec.ACL.Users = []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read"}, ""),
		}
		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)

		aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
		require.True(t, ok)
		_, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "bob")
		assert.False(t, found, "user with no prior Secret hashes must be omitted rather than reusing a permissions #<hash>")
	})

	t.Run("Secret user with leading #<hash> in raw permissions and no structured rules does not reuse removed permissions hash", func(t *testing.T) {
		cluster := migrationCluster()
		cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
			Users: []valkeyiov1alpha1.ACLUserSpec{
				perUserACLSpec("bob", "bob-pw", []string{"current"}, nil, "#"+permHash+" +@read"),
			},
		}
		bobSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
			Data:       map[string][]byte{"current": []byte("bob-secret-pw")},
		}
		r, c := newMigrationReconciler(t, cluster, bobSecret)
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		// Delete bob's Secret and remove #<permHash> from raw permissions.
		require.NoError(t, c.Delete(ctx, bobSecret))
		cluster.Spec.ACL.Users = []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("bob", "bob-pw", []string{"current"}, nil, "+@read"),
		}
		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)

		aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
		require.True(t, ok)
		bobLine, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "bob")
		require.True(t, found)
		assert.Contains(t, bobLine, "#"+hashOf("bob-secret-pw"))
		assert.NotContains(t, bobLine, "#"+permHash, "removed leading #<hash> in raw permissions must not be reused")
	})

	t.Run("Disabled user with leading #<hash> in raw permissions does not promote it to a Secret password", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			user valkeyiov1alpha1.ACLUserSpec
		}{
			{
				name: "state Disabled",
				user: valkeyiov1alpha1.ACLUserSpec{
					Name:           "bob",
					State:          new(valkeyiov1alpha1.ACLUserStateDisabled),
					Password:       &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeDisabled)},
					ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: new("#" + permHash + " +@read")},
				},
			},
			{
				name: "password type Disabled",
				user: valkeyiov1alpha1.ACLUserSpec{
					Name:           "bob",
					Password:       &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeDisabled)},
					ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: new("#" + permHash + " +@read")},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cluster := migrationCluster()
				cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{Users: []valkeyiov1alpha1.ACLUserSpec{tc.user}}
				r, c := newMigrationReconciler(t, cluster)
				require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

				cluster.Spec.ACL.Users = []valkeyiov1alpha1.ACLUserSpec{
					perUserACLSpec("bob", "bob-pw", []string{"current"}, nil, "+@read"),
				}
				err := r.reconcileUsersAcl(ctx, cluster)
				var unresolved *userSecretUnresolvedError
				require.ErrorAs(t, err, &unresolved)

				aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
				require.True(t, ok)
				_, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "bob")
				assert.False(t, found, "user with no prior Secret hashes must be omitted rather than promoting a raw permissions #<hash>")
			})
		}
	})

	t.Run("parseExistingUserACLs unit cases", func(t *testing.T) {
		h1 := hashOf("pw1")
		h2 := hashOf("pw2")
		acl := strings.Join([]string{
			"user alice on #" + h1 + " #" + h2 + " ~app:* +@read #" + permHash,
			"user bob off #" + h1 + " +@connection #" + permHash,
			"user carol on nopass #" + permHash + " +@read",
			"user dave on +@read #" + permHash,
			"user erin on #not-a-64-hex-hash #" + h1 + " +@read",
		}, "\n")
		got := parseExistingUserACLs(acl)
		assert.Equal(t, []string{h1, h2}, got["alice"].hashes)
		assert.NotContains(t, got, "bob", "disabled (off) users never hold operator-fetched Secret hashes")
		assert.NotContains(t, got, "carol")
		assert.NotContains(t, got, "dave")
		assert.NotContains(t, got, "erin")
	})
}

// Declaring default with an unresolved Secret must fail closed as
// disabledDefaultUser whenever no prior Secret hashes exist, so Valkey never
// falls back to its built-in open "user default on nopass ~* &* +@all".
func TestPerUserACLDefaultUserFailsClosedWhenUnresolved(t *testing.T) {
	ctx := context.Background()

	t.Run("brand-new cluster with unresolved default fails closed", func(t *testing.T) {
		cluster := migrationCluster()
		cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
			Users: []valkeyiov1alpha1.ACLUserSpec{
				perUserACLSpec("default", "default-pw", []string{"current"}, []string{"@read"}, ""),
			},
		}
		r, c := newMigrationReconciler(t, cluster)

		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)
		assert.Equal(t, "user default: Secret default-pw not found (disabled)", err.Error())

		aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
		require.True(t, ok)
		defaultLine, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "default")
		require.True(t, found, "default must not be omitted from users.acl")
		assert.Equal(t, buildUserAcl(disabledDefaultUser, nil), defaultLine)
	})

	t.Run("existing cluster switching default from nopass to unresolved Secret fails closed", func(t *testing.T) {
		cluster := migrationCluster()
		cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
			Users: []valkeyiov1alpha1.ACLUserSpec{{
				Name:           "default",
				Password:       &valkeyiov1alpha1.ACLUserPassword{Type: new(valkeyiov1alpha1.ACLPasswordTypeAny)},
				ACLPermissions: valkeyiov1alpha1.ACLPermissions{RawAcl: new("~* &* +@all")},
			}},
		}
		r, c := newMigrationReconciler(t, cluster)
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		cluster.Spec.ACL.Users = []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("default", "default-pw", []string{"current"}, []string{"@read"}, ""),
		}
		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)

		aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
		require.True(t, ok)
		defaultLine, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "default")
		require.True(t, found)
		assert.Equal(t, buildUserAcl(disabledDefaultUser, nil), defaultLine)
	})

	t.Run("existing Secret-backed default reuses previous hashes when Secret disappears", func(t *testing.T) {
		cluster := migrationCluster()
		cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
			Users: []valkeyiov1alpha1.ACLUserSpec{
				perUserACLSpec("default", "default-pw", []string{"current"}, []string{"@read", "@connection"}, ""),
			},
		}
		defaultSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "default-pw", Namespace: "ns"},
			Data:       map[string][]byte{"current": []byte("def-pass")},
		}
		r, c := newMigrationReconciler(t, cluster, defaultSecret)
		require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

		require.NoError(t, c.Delete(ctx, defaultSecret))
		cluster.Spec.ACL.Users = []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("default", "default-pw", []string{"current"}, []string{"@connection"}, ""),
		}
		err := r.reconcileUsersAcl(ctx, cluster)
		var unresolved *userSecretUnresolvedError
		require.ErrorAs(t, err, &unresolved)

		aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
		require.True(t, ok)
		defaultLine, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "default")
		require.True(t, found)
		assert.Contains(t, defaultLine, "user default on #"+hashOf("def-pass"))
		assert.Contains(t, defaultLine, "+@connection")
		assert.NotContains(t, defaultLine, "+@read")
	})
}

// A transient API error on one user must stop reconcileUsersAcl without
// rewriting the aclfile, even when another user has a missing Secret.
func TestPerUserACLMixedUnresolvedAndFatalErrorDoesNotRewriteACL(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read"}, ""),
			perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read"}, ""),
		},
	}
	aliceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("alice-current")},
	}
	bobSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("bob-current")},
	}
	r, c := newMigrationReconciler(t, cluster, aliceSecret, bobSecret)
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	beforeSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	beforeACL := string(beforeSecret.Data[aclFilename])

	// Delete alice-pw (NotFound) and inject a fatal API error on bob-pw.
	require.NoError(t, c.Delete(ctx, aliceSecret))
	cluster.Spec.ACL.Users[0].Commands.Allow = []string{"@connection"}
	r.APIReader = getErrorReader{Reader: c, secretName: "bob-pw"}

	err := r.reconcileUsersAcl(ctx, cluster)
	require.ErrorContains(t, err, "api unavailable")
	var unresolved *userSecretUnresolvedError
	assert.False(t, errors.As(err, &unresolved))

	afterSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	assert.Equal(t, beforeACL, string(afterSecret.Data[aclFilename]), "aclfile must not be rewritten on fatal API read error")
}

// Disabling a broken user revokes it without needing its Secret, and
// recreating a broken user's Secret with a new password updates the aclfile.
func TestPerUserACLDisableAndPasswordRecovery(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read"}, ""),
		},
	}
	bobSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("bob-old")},
	}
	r, c := newMigrationReconciler(t, cluster, bobSecret)
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	// Delete bob's Secret; bob stays with bob-old.
	require.NoError(t, c.Delete(ctx, bobSecret))
	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)

	// Recreate bob's Secret with a new password -> aclfile updates to bob-new.
	require.NoError(t, c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("bob-new")},
	}))
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
	aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	bobLine, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "bob")
	require.True(t, found)
	assert.Contains(t, bobLine, "#"+hashOf("bob-new"))
	assert.NotContains(t, bobLine, "#"+hashOf("bob-old"))

	// Delete bob's Secret again and set state: Disabled -> clears unresolved and renders off with no hash.
	require.NoError(t, c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"}}))
	cluster.Spec.ACL.Users[0].State = new(valkeyiov1alpha1.ACLUserStateDisabled)
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
	aclSecret, ok = getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	bobLine, found = aclLineForUser(string(aclSecret.Data[aclFilename]), "bob")
	require.True(t, found)
	assert.True(t, strings.HasPrefix(bobLine, "user bob off "))
	assert.NotContains(t, bobLine, "#"+hashOf("bob-new"))
}

// Verify usersACLUnresolvedError bounds huge multi-user lists to fit condition
// and event limits cleanly.
func TestUsersACLUnresolvedErrorBounds(t *testing.T) {
	errs := make([]*userSecretUnresolvedError, 0, 120)
	for i := range 120 {
		errs = append(errs, &userSecretUnresolvedError{
			User:   fmt.Sprintf("user-%03d-%s", i, strings.Repeat("u", 80)),
			Secret: fmt.Sprintf("secret-%03d-%s", i, strings.Repeat("s", 180)),
			Key:    fmt.Sprintf("key-%03d-%s", i, strings.Repeat("k", 120)),
		})
	}
	agg := &usersACLUnresolvedError{errs: errs}
	condMsg := agg.Error()
	assert.LessOrEqual(t, len(condMsg), maxUnresolvedConditionLen)
	assert.Contains(t, condMsg, "; and ")
	assert.Contains(t, condMsg, " more")

	evMsg := agg.formatBounded(maxEventNoteLen - 64)
	assert.LessOrEqual(t, len(evMsg), maxEventNoteLen-64)
	assert.Contains(t, evMsg, "; and ")

	// Multi-byte UTF-8 truncation must preserve valid UTF-8 and never panic on small/negative maxLen.
	utf8Str := strings.Repeat("ю", 40) // 2 bytes per rune = 80 bytes
	truncated := truncateToMaxBytes(utf8Str, 10)
	assert.LessOrEqual(t, len(truncated), 10)
	assert.True(t, utf8.ValidString(truncated), "truncated string must be valid UTF-8")
	assert.Equal(t, "", truncateToMaxBytes(utf8Str, 0))
	assert.Equal(t, "", truncateToMaxBytes(utf8Str, -5))
	assert.True(t, utf8.ValidString(truncateToMaxBytes(utf8Str, 3)))
	assert.True(t, utf8.ValidString(agg.formatBounded(5)))
}

// Verify Secret annotations store only hash counts (never password hashes).
func TestPerUserACLAnnotationStoresOnlyHashCountsNotHashes(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read"}, ""),
		},
	}
	aliceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("alice-secret-password")},
	}
	r, c := newMigrationReconciler(t, cluster, aliceSecret)
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	var meta aclSecretHashMetadata
	require.NoError(t, json.Unmarshal([]byte(aclSecret.Annotations[secretHashCountsAnnotationKey]), &meta))
	assert.Equal(t, aclSecret.Annotations[hashAnnotationKey], meta.ACLHash)
	assert.Equal(t, map[string]int{"alice": 1}, meta.Counts)
	assert.Empty(t, meta.Legacy)
	for k, v := range aclSecret.Annotations {
		assert.NotContains(t, v, hashOf("alice-secret-password"), "annotation %s must not expose password hashes", k)
	}
}

// If the internal ACL Secret is lost while a user's Secret is also broken, the
// broken user is left out (as a new user would be) while other users and system
// users are rebuilt.
func TestPerUserACLLostInternalSecretOmitsBrokenUser(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read"}, ""),
			perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read"}, ""),
		},
	}
	aliceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("alice-current")},
	}
	bobSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("bob-current")},
	}
	r, c := newMigrationReconciler(t, cluster, aliceSecret, bobSecret)
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	// Lose both bob-pw and the internal ACL Secret.
	require.NoError(t, c.Delete(ctx, bobSecret))
	require.NoError(t, c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: getInternalSecretName(cluster.Name), Namespace: "ns"}}))

	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)

	aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	acl := string(aclSecret.Data[aclFilename])
	_, aliceFound := aclLineForUser(acl, "alice")
	assert.True(t, aliceFound)
	_, bobFound := aclLineForUser(acl, "bob")
	assert.False(t, bobFound)
	assert.Contains(t, acl, "user _operator on ")
}

// On upgrade from an older operator whose internal ACL Secret lacks
// secretHashCountsAnnotationKey, unresolved users keep their existing enabled
// ACL line verbatim in Legacy without promoting ambiguous hashes into confirmed
// Counts, without dropping working passwords when password.secret.keys shrinks,
// and without stripping Secret hashes that match a new rawAcl rule. Other users
// and removals still apply, and once a legacy user's Secret resolves (or the
// user is disabled/removed), Legacy clears and confirmed Counts take over.
func TestPerUserACLLegacyUnannotatedUpgradePreservesLinesWithoutPromotingCounts(t *testing.T) {
	ctx := context.Background()
	aliceSecretHash := hashOf("alice-secret-password")
	aPrevHash := hashOf("a-previous-pw")
	zCurrHash := hashOf("z-current-pw")
	uSecretHash := hashOf("u-secret-password")
	bobSecretHash := hashOf("bob-secret-password")
	bobRawHash := hashOf("bob-raw-password")

	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read"}, ""),
			// rotating had [a-previous, z-current] before upgrade; spec now lists only z-current while Secret is missing.
			perUserACLSpec("rotating", "rotating-pw", []string{"z-current"}, []string{"@read"}, ""),
			// u had 1 Secret hash before upgrade; spec now repeats #uSecretHash in rawAcl while Secret is missing.
			perUserACLSpec("u", "u-pw", []string{"current"}, nil, "#"+uSecretHash+" +@write"),
			// bob had a Secret hash followed by a raw permissions hash before upgrade; bob-pw is missing.
			perUserACLSpec("bob", "bob-pw", []string{"current"}, nil, "+@read"),
		},
	}
	aliceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("alice-secret-password")},
	}
	// Pre-upgrade internal ACL Secret without secretHashCountsAnnotationKey.
	legacyRotatingLine := fmt.Sprintf("user rotating on #%s #%s +@read", aPrevHash, zCurrHash)
	legacyULine := fmt.Sprintf("user u on #%s +@read", uSecretHash)
	legacyBobLine := fmt.Sprintf("user bob on #%s #%s +@read", bobSecretHash, bobRawHash)
	legacyACL := strings.Join([]string{
		fmt.Sprintf("user alice on #%s +@read", aliceSecretHash),
		legacyRotatingLine,
		legacyULine,
		legacyBobLine,
		fmt.Sprintf("user removed on #%s +@read", hashOf("removed-pw")),
	}, "\n") + "\n"
	legacyACLSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      getInternalSecretName(cluster.Name),
			Namespace: "ns",
			Labels:    labels(cluster),
			Annotations: map[string]string{
				hashAnnotationKey: "legacy-hash",
			},
		},
		Type: AclSecretType,
		Data: map[string][]byte{aclFilename: []byte(legacyACL)},
	}
	r, c := newMigrationReconciler(t, cluster, aliceSecret, legacyACLSecret)

	// Pass 1 on upgrade: alice resolves, removed is deleted, and unresolved legacy
	// users stay verbatim in Legacy (never promoted into confirmed Counts).
	err := r.reconcileUsersAcl(ctx, cluster)
	var agg *usersACLUnresolvedError
	require.ErrorAs(t, err, &agg)
	require.Len(t, agg.errs, 3)
	assert.Equal(t, "user bob: Secret bob-pw not found (previous ACL line kept); user rotating: Secret rotating-pw not found (previous ACL line kept); user u: Secret u-pw not found (previous ACL line kept)", err.Error())

	aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	acl := string(aclSecret.Data[aclFilename])
	var meta aclSecretHashMetadata
	require.NoError(t, json.Unmarshal([]byte(aclSecret.Annotations[secretHashCountsAnnotationKey]), &meta))
	assert.Equal(t, aclSecret.Annotations[hashAnnotationKey], meta.ACLHash)
	assert.Equal(t, map[string]int{"alice": 1}, meta.Counts, "ambiguous legacy hashes must not be promoted into confirmed Counts")
	assert.Equal(t, []string{"bob", "rotating", "u"}, meta.Legacy)

	_, removedFound := aclLineForUser(acl, "removed")
	assert.False(t, removedFound, "user removed from spec must still be removed on upgrade")

	rotLine, found := aclLineForUser(acl, "rotating")
	require.True(t, found)
	assert.Equal(t, legacyRotatingLine, rotLine, "working z-current password must not be dropped by key-count truncation")

	uLine, found := aclLineForUser(acl, "u")
	require.True(t, found)
	assert.Equal(t, legacyULine, uLine, "stored Secret hash must not be stripped by a matching rawAcl rule")

	bobLine, found := aclLineForUser(acl, "bob")
	require.True(t, found)
	assert.Equal(t, legacyBobLine, bobLine)

	// Pass 2: another reconcile while Secrets stay missing keeps Legacy entries
	// verbatim and still does not promote them into Counts.
	cluster.Spec.ACL.Users[0].Commands.Allow = []string{"@read", "@write"}
	err = r.reconcileUsersAcl(ctx, cluster)
	require.ErrorAs(t, err, &agg)
	aclSecret, ok = getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	meta = aclSecretHashMetadata{}
	require.NoError(t, json.Unmarshal([]byte(aclSecret.Annotations[secretHashCountsAnnotationKey]), &meta))
	assert.Equal(t, map[string]int{"alice": 1}, meta.Counts)
	assert.Equal(t, []string{"bob", "rotating", "u"}, meta.Legacy)
	aliceLine, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "alice")
	require.True(t, found)
	assert.Contains(t, aliceLine, "+@write")

	// Disabling a legacy unresolved user takes effect immediately and clears it from Legacy.
	cluster.Spec.ACL.Users[2].State = new(valkeyiov1alpha1.ACLUserStateDisabled)
	err = r.reconcileUsersAcl(ctx, cluster)
	require.ErrorAs(t, err, &agg)
	require.Len(t, agg.errs, 2)
	aclSecret, ok = getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	meta = aclSecretHashMetadata{}
	require.NoError(t, json.Unmarshal([]byte(aclSecret.Annotations[secretHashCountsAnnotationKey]), &meta))
	assert.Equal(t, []string{"bob", "rotating"}, meta.Legacy)
	uLine, found = aclLineForUser(string(aclSecret.Data[aclFilename]), "u")
	require.True(t, found)
	assert.True(t, strings.HasPrefix(uLine, "user u off "))

	// Restore bob-pw with bobRawHash in permissions -> bob transitions to confirmed
	// Count=1; then delete bob-pw and remove bobRawHash -> only bobSecretHash stays.
	bobSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("bob-secret-password")},
	}
	require.NoError(t, c.Create(ctx, bobSecret))
	cluster.Spec.ACL.Users[3].RawAcl = new("#" + bobRawHash + " +@read")
	err = r.reconcileUsersAcl(ctx, cluster)
	require.ErrorAs(t, err, &agg)
	require.Len(t, agg.errs, 1)

	aclSecret, ok = getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	meta = aclSecretHashMetadata{}
	require.NoError(t, json.Unmarshal([]byte(aclSecret.Annotations[secretHashCountsAnnotationKey]), &meta))
	assert.Equal(t, map[string]int{"alice": 1, "bob": 1}, meta.Counts)
	assert.Equal(t, []string{"rotating"}, meta.Legacy)

	require.NoError(t, c.Delete(ctx, bobSecret))
	cluster.Spec.ACL.Users[3].RawAcl = new("+@write")
	err = r.reconcileUsersAcl(ctx, cluster)
	require.ErrorAs(t, err, &agg)
	aclSecret, ok = getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	bobLine, found = aclLineForUser(string(aclSecret.Data[aclFilename]), "bob")
	require.True(t, found)
	assert.Contains(t, bobLine, "#"+bobSecretHash)
	assert.Contains(t, bobLine, "+@write")
	assert.NotContains(t, bobLine, "#"+bobRawHash)
}

// A binary rollback to an older operator rewrites users.acl and hashAnnotationKey
// while leaving secretHashCountsAnnotationKey stale. On re-upgrade, ACLHash
// mismatch detection ensures users added during the rollback are not omitted
// when their Secret is missing.
func TestPerUserACLRollbackAndReupgradeDetectsStaleHashCounts(t *testing.T) {
	ctx := context.Background()
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec("alice", "alice-pw", []string{"current"}, []string{"@read"}, ""),
		},
	}
	aliceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("alice-secret-password")},
	}
	r, c := newMigrationReconciler(t, cluster, aliceSecret)
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	// Simulate rollback to an older operator that adds bob to users.acl and
	// updates hashAnnotationKey while leaving secretHashCountsAnnotationKey untouched.
	aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	bobHash := hashOf("bob-added-during-rollback")
	bobLine := fmt.Sprintf("user bob on #%s +@read", bobHash)
	rewritten := []byte(bobLine + "\n" + string(aclSecret.Data[aclFilename]))
	aclSecret.Data[aclFilename] = rewritten
	aclSecret.Annotations[hashAnnotationKey] = fmt.Sprintf("%x", sha256.Sum256(rewritten))
	require.NoError(t, c.Update(ctx, aclSecret))

	// Re-upgrade while bob's Secret is missing: stale Counts (which lack bob)
	// must be ignored because ACLHash no longer matches users.acl, so bob is
	// preserved verbatim in Legacy rather than omitted.
	cluster.Spec.ACL.Users = append(cluster.Spec.ACL.Users,
		perUserACLSpec("bob", "bob-pw", []string{"current"}, []string{"@read"}, ""),
	)
	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)
	assert.Equal(t, "bob", unresolved.User)

	aclSecret, ok = getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	gotBobLine, found := aclLineForUser(string(aclSecret.Data[aclFilename]), "bob")
	require.True(t, found, "bob added during rollback must not be omitted on re-upgrade")
	assert.Equal(t, bobLine, gotBobLine)

	var meta aclSecretHashMetadata
	require.NoError(t, json.Unmarshal([]byte(aclSecret.Annotations[secretHashCountsAnnotationKey]), &meta))
	assert.Equal(t, aclSecret.Annotations[hashAnnotationKey], meta.ACLHash)
	assert.Equal(t, map[string]int{"alice": 1}, meta.Counts)
	assert.Equal(t, []string{"bob"}, meta.Legacy)

	// Once bob-pw is restored, bob moves from Legacy to confirmed Counts.
	require.NoError(t, c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("bob-restored")},
	}))
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))
	aclSecret, ok = getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	meta = aclSecretHashMetadata{}
	require.NoError(t, json.Unmarshal([]byte(aclSecret.Annotations[secretHashCountsAnnotationKey]), &meta))
	assert.Equal(t, map[string]int{"alice": 1, "bob": 1}, meta.Counts)
	assert.Empty(t, meta.Legacy)
}

// Admitted usernames may contain non-ASCII spaces such as U+00A0 (since the
// CRD pattern ^[^\s]+$ only excludes ASCII whitespace). Verify hash lookup
// preserves those usernames rather than splitting them with strings.Fields.
func TestPerUserACLPreservesUnicodeNonBreakingSpaceUsername(t *testing.T) {
	ctx := context.Background()
	username := "bob\u00a0smith"
	cluster := migrationCluster()
	cluster.Spec.ACL = &valkeyiov1alpha1.ACLSpec{
		Users: []valkeyiov1alpha1.ACLUserSpec{
			perUserACLSpec(username, "bob-pw", []string{"current"}, []string{"@read"}, ""),
		},
	}
	bobSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-pw", Namespace: "ns"},
		Data:       map[string][]byte{"current": []byte("bob-secret")},
	}
	r, c := newMigrationReconciler(t, cluster, bobSecret)
	require.NoError(t, r.reconcileUsersAcl(ctx, cluster))

	require.NoError(t, c.Delete(ctx, bobSecret))
	cluster.Spec.ACL.Users[0].Commands = &valkeyiov1alpha1.CommandsAclSpec{Allow: []string{"@write"}}

	err := r.reconcileUsersAcl(ctx, cluster)
	var unresolved *userSecretUnresolvedError
	require.ErrorAs(t, err, &unresolved)
	assert.Equal(t, username, unresolved.User)

	aclSecret, ok := getSecret(t, c, getInternalSecretName(cluster.Name))
	require.True(t, ok)
	line, found := aclLineForUser(string(aclSecret.Data[aclFilename]), username)
	require.True(t, found, "user with non-breaking space must retain its ACL entry")
	assert.Contains(t, line, "#"+hashOf("bob-secret"))
	assert.Contains(t, line, "+@write")
	assert.NotContains(t, line, "+@read")
}
