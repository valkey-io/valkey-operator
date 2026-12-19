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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

func TestInitSecretRetirementAndTLS(t *testing.T) {
	ctx := t.Context()
	cluster := trustTestCluster("client-ca")
	bundle := getTrustBundleSecretName(cluster.Name)
	cluster.Spec.InitContainers = []corev1.Container{{Name: "prepare", Image: "busybox:1.37", EnvFrom: []corev1.EnvFromSource{{
		SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: bundle}, Optional: new(true)},
	}}}}
	cluster.Spec.Containers = []corev1.Container{{Name: "sidecar", EnvFrom: []corev1.EnvFromSource{{
		SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "legacy"}},
	}}}}
	r, _, _ := newTrustReconciler(t)
	inUse, err := r.secretsInUse(ctx, cluster, bundle, "legacy", "unused")
	require.NoError(t, err)
	require.Equal(t, map[string]bool{bundle: true, "legacy": true}, inUse, "pending references must count before any node is written")

	node := buildClusterValkeyNode(cluster, 0, 0)
	r, c, _ := newTrustReconciler(t, node, caSecret("client-ca", selfSignedCAPEM(t)))
	name, err := r.reconcileTrustBundle(ctx, cluster)
	require.NoError(t, err)
	require.Empty(t, name, "a user reference cannot supply a missing server root")
	require.NoError(t, c.Create(ctx, caSecret("server-tls", selfSignedCAPEM(t))))
	r.Client = refusingClient{Client: c, err: apierrors.NewRequestEntityTooLargeError("too large")}
	name, err = r.reconcileTrustBundle(ctx, cluster)
	require.NoError(t, err)
	require.Empty(t, name, "a refused first write must not introduce a required projection")
	r.Client = c
	name, err = r.reconcileTrustBundle(ctx, cluster)
	require.NoError(t, err)
	require.Equal(t, bundle, name)
	require.NoError(t, c.Delete(ctx, node))
	cluster.Spec.Networking.TLS.ClientAuth.CA = nil
	require.NoError(t, r.retireTrustBundle(ctx, cluster))
	_, exists := trustSecret(t, c)
	require.True(t, exists, "the desired cluster reference still needs this Secret")
	cluster.Spec.InitContainers = nil
	require.NoError(t, r.retireTrustBundle(ctx, cluster))
	_, exists = trustSecret(t, c)
	require.False(t, exists)
}
