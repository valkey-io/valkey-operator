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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

func trustTestNode(trustBundle string) *valkeyv1.ValkeyNode {
	node := newTestValkeyNode("mynode", "test-ns")
	enabled := true
	node.Spec.Exporter.Enabled = &enabled
	node.Spec.TLS = &valkeyv1.NodeTLSSpec{
		Certificates: valkeyv1.NodeTLSCertificates{
			Server: valkeyv1.NodeCertificateRef{SecretName: "server-tls"},
		},
		ClientAuth: &valkeyv1.NodeTLSClientAuthSpec{Mode: valkeyv1.TLSAuthClientsRequired},
	}
	if trustBundle != "" {
		node.Spec.TLS.Certificates.TrustBundle = &valkeyv1.NodeTrustBundleRef{SecretName: trustBundle}
	}
	return node
}

func envValue(t *testing.T, c corev1.Container, name string) string {
	t.Helper()
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value
		}
	}
	t.Fatalf("container %s has no env %s", c.Name, name)
	return ""
}

func tlsCertsVolume(t *testing.T, pts corev1.PodTemplateSpec) corev1.Volume {
	t.Helper()
	for _, v := range pts.Spec.Volumes {
		if v.Name == tlsVolumeName {
			return v
		}
	}
	t.Fatal("no tls-certs volume")
	return corev1.Volume{}
}

func TestBuildValkeyNodePodTemplateSpec_TrustBundle(t *testing.T) {
	t.Run("without a trust bundle the server secret is mounted as is", func(t *testing.T) {
		node := trustTestNode("")
		pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
		require.NoError(t, err)

		vol := tlsCertsVolume(t, pts)
		require.NotNil(t, vol.Secret)
		assert.Nil(t, vol.Projected)
		assert.Equal(t, "server-tls", vol.Secret.SecretName)
		assert.Contains(t, envValue(t, pts.Spec.Containers[0], "VALKEY_TLS_ARGS"), "--cacert /tls/ca.crt")
		assert.Equal(t, "/tls/ca.crt", envValue(t, pts.Spec.Containers[1], "REDIS_EXPORTER_TLS_CA_CERT_FILE"))
	})

	t.Run("with a trust bundle ca.crt comes from the bundle", func(t *testing.T) {
		node := trustTestNode("valkey-c-tls-trust")
		pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
		require.NoError(t, err)

		vol := tlsCertsVolume(t, pts)
		assert.Nil(t, vol.Secret)
		require.NotNil(t, vol.Projected)
		require.NotNil(t, vol.Projected.DefaultMode, "API-server default is mirrored so the template does not diff")
		assert.Equal(t, corev1.ProjectedVolumeSourceDefaultMode, *vol.Projected.DefaultMode)

		paths := map[string]string{}
		for _, src := range vol.Projected.Sources {
			require.NotNil(t, src.Secret)
			for _, item := range src.Secret.Items {
				paths[item.Path] = src.Secret.Name + "/" + item.Key
			}
		}
		assert.Equal(t, map[string]string{
			"tls.crt":       "server-tls/tls.crt",
			"tls.key":       "server-tls/tls.key",
			"ca.crt":        "valkey-c-tls-trust/ca.crt",
			"server-ca.crt": "server-tls/ca.crt",
		}, paths)
	})

	t.Run("with a trust bundle probes and the exporter still verify the server root", func(t *testing.T) {
		node := trustTestNode("valkey-c-tls-trust")
		pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
		require.NoError(t, err)

		server := pts.Spec.Containers[0]
		assert.Contains(t, envValue(t, server, "VALKEY_TLS_ARGS"), "--cacert /tls/server-ca.crt")
		assert.Contains(t, envValue(t, server, "VALKEY_TLS_ARGS"), "--cert /tls/tls.crt --key /tls/tls.key")
		assert.Equal(t, "/tls/server-ca.crt", envValue(t, pts.Spec.Containers[1], "REDIS_EXPORTER_TLS_CA_CERT_FILE"))
	})

	t.Run("the pinned config does not change", func(t *testing.T) {
		without, with := trustTestNode(""), trustTestNode("valkey-c-tls-trust")

		assert.Equal(t, renderPinnedConfig(without), renderPinnedConfig(with))
		assert.Contains(t, renderPinnedConfig(with), "tls-ca-cert-file /tls/ca.crt")
	})
}

func TestReloadTrustBundle(t *testing.T) {
	ctx := context.Background()
	reconciler := func(cfg *fakeConfigClient, opened *int) *ValkeyNodeReconciler {
		return &ValkeyNodeReconciler{
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyv1.ValkeyNode) (valkeyConfigClient, error) {
				*opened++
				return cfg, nil
			},
		}
	}

	t.Run("re-sets tls-ca-cert-file to its unchanged path", func(t *testing.T) {
		cfg, opened := &fakeConfigClient{}, 0
		reloaded, err := reconciler(cfg, &opened).reloadTrustBundle(ctx, trustTestNode("valkey-c-tls-trust"))
		require.NoError(t, err)
		assert.True(t, reloaded)
		assert.Equal(t, map[string]string{"tls-ca-cert-file": "/tls/ca.crt"}, cfg.params)
	})

	t.Run("leaves a node without a trust bundle alone", func(t *testing.T) {
		cfg, opened := &fakeConfigClient{}, 0
		plain := trustTestNode("")
		plain.Spec.TLS = nil
		for _, node := range []*valkeyv1.ValkeyNode{trustTestNode(""), plain} {
			reloaded, err := reconciler(cfg, &opened).reloadTrustBundle(ctx, node)
			require.NoError(t, err)
			assert.False(t, reloaded)
		}
		assert.Zero(t, opened, "no connection is opened")
	})

	t.Run("returns a CONFIG SET failure", func(t *testing.T) {
		cfg, opened := &fakeConfigClient{err: errors.New("boom")}, 0
		reloaded, err := reconciler(cfg, &opened).reloadTrustBundle(ctx, trustTestNode("valkey-c-tls-trust"))
		require.Error(t, err)
		assert.False(t, reloaded)
	})
}

func TestApplyLiveACLReturnsTheConfirmedRevision(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, valkeyv1.AddToScheme(scheme))
	acl := "user alice on #aaa ~* +@all\nuser " + aclRevisionUser + " off resetchannels -@all #rev1\n"
	node := &valkeyv1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "n", Namespace: "ns"},
		Spec:       valkeyv1.ValkeyNodeSpec{UsersACLSecretName: "acl"},
	}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "acl", Namespace: "ns"},
		Data:       map[string][]byte{aclFilename: []byte(acl)},
	}, node.DeepCopy()).Build()
	loaded := map[string][]string{"alice": {"aaa"}, aclRevisionUser: {"rev1"}}
	reconciler := func(c *fakeConfigClient) *ValkeyNodeReconciler {
		return &ValkeyNodeReconciler{
			APIReader: k,
			newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyv1.ValkeyNode) (valkeyConfigClient, error) {
				return c, nil
			},
		}
	}

	synced, revision, err := reconciler(&fakeConfigClient{aclHashes: map[string][]string{"alice": {"old"}}, aclOnLoad: loaded}).applyLiveACL(ctx, node)
	require.NoError(t, err)
	assert.True(t, synced)
	assert.Equal(t, "rev1", revision, "the revision the server was confirmed to hold")

	synced, revision, err = reconciler(&fakeConfigClient{aclHashes: map[string][]string{"alice": {"old"}}}).applyLiveACL(ctx, node)
	require.NoError(t, err)
	assert.False(t, synced)
	assert.Empty(t, revision, "no revision is reported until it is loaded")
}

// replicationRotationFixture is a TLS node mid replication password rotation,
// whose server fails CONFIG SET for each key in setErrs.
func replicationRotationFixture(t *testing.T, setErrs map[string]error) (*ValkeyNodeReconciler, client.Client, *valkeyv1.ValkeyNode, *fakeConfigClient) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, valkeyv1.AddToScheme(scheme))
	node := trustTestNode("valkey-c-tls-trust")
	node.Labels = map[string]string{LabelCluster: "c1"}
	// The server still holds the roots it last loaded; the mounted bundle has
	// moved on since.
	node.Status.Conditions = []metav1.Condition{{
		Type:               valkeyv1.ValkeyNodeConditionTrustBundleApplied,
		Status:             metav1.ConditionFalse,
		Reason:             valkeyv1.ValkeyNodeReasonApplyFailed,
		Message:            "old bundle",
		LastTransitionTime: metav1.Now(),
	}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: getSystemPasswordSecretName("c1"), Namespace: node.Namespace,
	}, Data: map[string][]byte{
		replicationUser: []byte("re-new"),
		systemPasswordPreviousKey(replicationUser): []byte("re-old"),
	}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&valkeyv1.ValkeyNode{}).WithObjects(node, secret).Build()
	cfg := &fakeConfigClient{setErrs: setErrs}
	r := &ValkeyNodeReconciler{
		Client:    k,
		APIReader: k,
		Recorder:  events.NewFakeRecorder(10),
		newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyv1.ValkeyNode) (valkeyConfigClient, error) {
			return cfg, nil
		},
	}
	return r, k, node, cfg
}

func TestApplyLiveSettingsReloadsTrustBundleWhenReplicationPasswordFails(t *testing.T) {
	ctx := context.Background()
	r, k, node, cfg := replicationRotationFixture(t, map[string]error{"primaryauth": errors.New("primaryauth refused")})

	stop, _, err := r.applyLiveSettings(ctx, node)
	assert.True(t, stop)
	require.ErrorContains(t, err, "primaryauth refused")
	assert.Equal(t, map[string]string{"tls-ca-cert-file": "/tls/ca.crt"}, cfg.params, "the trust bundle is reloaded")

	got := &valkeyv1.ValkeyNode{}
	require.NoError(t, k.Get(ctx, client.ObjectKeyFromObject(node), got))
	cond := meta.FindStatusCondition(got.Status.Conditions, valkeyv1.ValkeyNodeConditionTrustBundleApplied)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, valkeyv1.ValkeyNodeReasonApplied, cond.Reason)
}

// A failed reload retries in 10 seconds, not with error backoff, even when the
// replication password failed too.
func TestApplyLiveSettingsKeepsTrustBundleRequeueWhenBothFail(t *testing.T) {
	r, _, node, _ := replicationRotationFixture(t, map[string]error{
		"primaryauth":      errors.New("primaryauth refused"),
		"tls-ca-cert-file": errors.New("bad ca.crt"),
	})

	stop, result, err := r.applyLiveSettings(context.Background(), node)
	assert.True(t, stop)
	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, result.RequeueAfter)
}
