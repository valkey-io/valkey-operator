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

package v1alpha1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An unset required field stays out of the encoding, so the API server
// reports it as missing instead of validating a zero value.
func TestRequiredFieldsOmitZeroValue(t *testing.T) {
	tests := []struct {
		name  string
		obj   any
		field string
	}{
		{"ValkeyCluster.Spec", ValkeyCluster{}, "spec"},
		{"ValkeyClusterSpec.Shards", ValkeyClusterSpec{}, "shards"},
		{"ZonePinning.Zones", ZonePinning{}, "zones"},
		{"TLSSpec.Certificates", TLSSpec{}, "certificates"},
		{"TLSCertificates.Server", TLSCertificates{}, "server"},
		{"CertificateSource.SecretName", CertificateSource{}, "secretName"},
		{"ShardFailbackStatus.Cause", ShardFailbackStatus{}, "cause"},
		{"ACLUserSpec.Name", ACLUserSpec{}, "name"},
		{"UserAclSpec.Name", UserAclSpec{}, "name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.obj)
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(data, &fields))
			assert.NotContains(t, fields, tt.field)
		})
	}
}
