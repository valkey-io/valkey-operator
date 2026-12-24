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
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// podAppliedKeys are directives the operator passes as valkey-server flags
// rather than writing to valkey.conf. See valkeyNodeContainers in
// valkeynode_resources.go. A command-line flag overrides the file, so a user
// value for one of these is overridden the same way a base-config key is.
// They are not in getClusterBaseConfig, so they must be listed here explicitly.
var podAppliedKeys = []string{
	"cluster-announce-hostname",
	"cluster-announce-ip",
	"primaryauth",
	"primaryuser",
}

// reservedKeyAliases maps each alias Valkey accepts for an operator-owned key to that key.
// Valkey reads an alias as the key it names, so a user value under the alias is overridden the same way.
// In Valkey's src/config.c, the alias is the second argument of the key's create*Config call.
var reservedKeyAliases = map[string]string{
	"cluster-slave-validity-factor": "cluster-replica-validity-factor",
	"masterauth":                    "primaryauth",
	"masteruser":                    "primaryuser",
}

// ownedKeysImage is new enough that no operator-owned directive is version-gated out of the base config.
const ownedKeysImage = "valkey/valkey:9.1.0"

// operatorOwnedKeys returns every directive the operator owns.
// That is the union of the base config across every branch that adds a key, and the pod-applied flags.
// Each branch matters on its own, because a key emitted only on that branch would otherwise take a user value when the branch is off.
// TLS off is how a user could move or close the port the operator connects to.
// The branches are TLS off, server TLS, TLS with a client certificate user, and hostname announce off and on.
func operatorOwnedKeys() []string {
	server := valkeyiov1alpha1.NodeTLSCertificates{
		Server: valkeyiov1alpha1.NodeCertificateRef{SecretName: "certs"},
	}
	seen := map[string]struct{}{}
	for _, tls := range []*valkeyiov1alpha1.NodeTLSSpec{
		nil,
		{Certificates: server},
		{Certificates: server, ClientAuth: &valkeyiov1alpha1.NodeTLSClientAuthSpec{
			Mode:            valkeyiov1alpha1.TLSAuthClientsRequired,
			CertificateUser: valkeyiov1alpha1.TLSAuthClientsUserURI,
		}},
	} {
		for _, hostnameAnnounce := range []bool{false, true} {
			for key := range getClusterBaseConfig(tls, hostnameAnnounce, ownedKeysImage) {
				seen[key] = struct{}{}
			}
		}
	}
	for _, key := range podAppliedKeys {
		seen[key] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// TestReservedConfigKeysMatchBaseConfig pins ReservedConfigKeys to what the operator actually writes, plus the aliases of those keys.
// Without this, adding a directive to getClusterBaseConfig would silently reintroduce the bug.
// The new key would be accepted in spec.config and then overwritten, with nothing telling the user.
func TestReservedConfigKeysMatchBaseConfig(t *testing.T) {
	owned := operatorOwnedKeys()
	want := slices.Clone(owned)
	for alias, key := range reservedKeyAliases {
		require.Contains(t, owned, key, "%s is listed as an alias of %s, which the operator does not set", alias, key)
		want = append(want, alias)
	}
	slices.Sort(want)
	reserved := slices.Clone(valkeyiov1alpha1.ReservedConfigKeys)
	slices.Sort(reserved)

	assert.Equal(t, want, reserved,
		"ReservedConfigKeys is out of sync with the operator's base config and reservedKeyAliases. "+
			"Update ReservedConfigKeys in api/v1alpha1/valkeycluster_types.go and the XValidation rules on ValkeyClusterSpec.Config and ValkeyNodeSpec, which cannot reference it. "+
			"For a new key, also check Valkey's src/config.c for an alias.")
}

// TestReservedConfigKeysCoverStandaloneBaseConfig checks that a node with cluster mode off writes no key a user could also set.
// The standalone base config is a subset of the cluster one today, and this keeps a key added only to it from being accepted in spec.config.
func TestReservedConfigKeysCoverStandaloneBaseConfig(t *testing.T) {
	server := valkeyiov1alpha1.NodeTLSCertificates{
		Server: valkeyiov1alpha1.NodeCertificateRef{SecretName: "certs"},
	}
	for _, tls := range []*valkeyiov1alpha1.NodeTLSSpec{
		nil,
		{Certificates: server},
		{Certificates: server, ClientAuth: &valkeyiov1alpha1.NodeTLSClientAuthSpec{
			Mode:            valkeyiov1alpha1.TLSAuthClientsRequired,
			CertificateUser: valkeyiov1alpha1.TLSAuthClientsUserURI,
		}},
	} {
		base := getStandaloneBaseConfig(tls, ownedKeysImage)
		assert.Equal(t, "no", base["cluster-enabled"], "the standalone base config states the mode")
		for key := range base {
			assert.Contains(t, valkeyiov1alpha1.ReservedConfigKeys, key,
				"getStandaloneBaseConfig writes %s, which ReservedConfigKeys does not list", key)
		}
	}
}

// TestReservedConfigKeysMatchCELRule checks the hand-maintained CEL literals against ReservedConfigKeys.
// The rules live in marker strings, so the compiler cannot catch a mismatch and the lists would drift silently.
func TestReservedConfigKeysMatchCELRule(t *testing.T) {
	reserved := slices.Clone(valkeyiov1alpha1.ReservedConfigKeys)
	slices.Sort(reserved)

	for _, tc := range []struct{ field, file string }{
		{field: "ValkeyClusterSpec.Config", file: "../../api/v1alpha1/valkeycluster_types.go"},
		{field: "ValkeyNodeSpec", file: "../../api/v1alpha1/valkeynode_types.go"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			source, err := os.ReadFile(tc.file)
			require.NoError(t, err)

			const marker = ".all(key, !(key.lowerAscii() in ["
			start := strings.Index(string(source), marker)
			require.NotEqual(t, -1, start, "CEL rule for spec.config not found")

			rest := string(source)[start+len(marker):]
			end := strings.Index(rest, "]")
			require.NotEqual(t, -1, end, "CEL rule key list is not terminated")

			list := rest[:end]
			inRule := make([]string, 0, strings.Count(list, ",")+1)
			for entry := range strings.SplitSeq(list, ",") {
				inRule = append(inRule, strings.Trim(strings.TrimSpace(entry), "'"))
			}
			slices.Sort(inRule)

			assert.Equal(t, reserved, inRule,
				"the CEL rule on %s does not list the same keys as ReservedConfigKeys", tc.field)
		})
	}
}

// TestReservedConfigKeysAreLowercase guards the CEL comparison, which lowercases the user's key before testing membership.
// An uppercase entry in the list could therefore never match.
func TestReservedConfigKeysAreLowercase(t *testing.T) {
	for _, key := range valkeyiov1alpha1.ReservedConfigKeys {
		assert.Equal(t, strings.ToLower(key), key, "ReservedConfigKeys entries must be lowercase")
	}
}
