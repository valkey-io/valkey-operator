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
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBaseConfigGatesShutdownOnSigterm(t *testing.T) {
	for image, want := range map[string]bool{
		"":                                   true, // DefaultImage
		"valkey/valkey:9.0.0":                true,
		"valkey/valkey:9.0.0-rc1":            true,
		"valkey/valkey:9.1.0":                true,
		"valkey/valkey:9":                    true,
		"valkey/valkey:9-alpine":             true,
		"valkey/valkey:8.1.11":               false,
		"valkey/valkey:8.0.12":               false,
		"valkey/valkey:8":                    false,
		"valkey/valkey:8-alpine":             false,
		"valkey/valkey:8-bookworm@sha256:aa": false,
		"valkey/valkey:7.2.9":                false,
		"valkey-customized:1.0":              true, // below 7.2 -> treated as unknown
		"valkey/valkey:latest":               true, // no version in the tag
		"valkey/valkey@sha256:abcd0":         true,
	} {
		_, got := getBaseConfig(nil, false, image)["shutdown-on-sigterm"]
		assert.Equal(t, want, got, image)
	}
}

func TestSystemUserAclGatesRulesByVersion(t *testing.T) {
	owner := map[string]string{ // each gated rule and the system user that holds it
		"+cluster|getslotmigrations": operatorUser,
		"+cluster|migrateslots":      operatorUser,
		"+cluster|syncslots":         replicationUser,
		"+acl|digest":                operatorUser,
		"+commandlog|len":            exporterUser,
	}
	assert.Len(t, owner, len(versionGatedAclRules))
	cases := map[string][]string{ // image -> rules that must be absent
		"valkey/valkey:9.2.0":     nil,
		"valkey/valkey:9.2.0-rc2": {"+acl|digest"},
		"valkey/valkey:9.0.0":     {"+acl|digest"},
		"valkey/valkey:latest":    {"+acl|digest"},
		"valkey-customized:1.0":   {"+acl|digest"}, // below 7.2 -> treated as unknown
		"valkey/valkey:8.1.11":    {"+acl|digest", "+cluster|migrateslots", "+cluster|getslotmigrations", "+cluster|syncslots"},
		"valkey/valkey:8.0.12":    {"+acl|digest", "+cluster|migrateslots", "+cluster|getslotmigrations", "+cluster|syncslots", "+commandlog|len"},
		"valkey/valkey:8":         {"+acl|digest", "+cluster|migrateslots", "+cluster|getslotmigrations", "+cluster|syncslots", "+commandlog|len"},
		"valkey/valkey:8-alpine":  {"+acl|digest", "+cluster|migrateslots", "+cluster|getslotmigrations", "+cluster|syncslots", "+commandlog|len"},
		"valkey/valkey:7.2.9":     {"+acl|digest", "+cluster|migrateslots", "+cluster|getslotmigrations", "+cluster|syncslots", "+commandlog|len"},
	}
	for image, absent := range cases {
		for rule, user := range owner {
			got := slices.Contains(strings.Fields(systemUserAcl(user, image)), rule)
			assert.Equal(t, !slices.Contains(absent, rule), got, "%s %s %s", image, user, rule)
		}
		assert.Contains(t, strings.Fields(systemUserAcl(operatorUser, image)), "+cluster|failover", image)
	}
}
