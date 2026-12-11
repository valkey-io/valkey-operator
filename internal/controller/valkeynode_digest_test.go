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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	vmock "github.com/valkey-io/valkey-go/mock"
	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func digestFixture(t *testing.T, image string) (*ValkeyNodeReconciler, *valkeyv1.ValkeyNode, *fakeConfigClient) {
	t.Helper()
	node := &valkeyv1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "node", Namespace: "ns", UID: types.UID("node-uid")},
		Spec:       valkeyv1.ValkeyNodeSpec{Image: image, UsersACLSecretName: "acl"},
		Status:     valkeyv1.ValkeyNodeStatus{AppliedACLRevision: "rev1"},
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "acl", Namespace: "ns"}, Data: map[string][]byte{
		aclFilename: []byte("user default off\nuser " + aclRevisionUser + " off #rev1\n"),
	}}
	base, _, _ := newTrustReconciler(t)
	c := fake.NewClientBuilder().WithScheme(base.Scheme).WithStatusSubresource(&valkeyv1.ValkeyNode{}).WithObjects(node, secret).Build()
	f := &fakeConfigClient{aclHashes: map[string][]string{"default": {}, aclRevisionUser: {"rev1"}}, digest: strings.Repeat("a", 64)}
	r := &ValkeyNodeReconciler{Client: c, APIReader: c, Recorder: base.Recorder,
		newConfigClient: func(context.Context, *ValkeyNodeReconciler, *valkeyv1.ValkeyNode) (valkeyConfigClient, error) {
			return f, nil
		},
	}
	return r, node, f
}

func TestACLDigestFastPath(t *testing.T) {
	ctx := context.Background()
	r, node, f := digestFixture(t, "valkey/valkey:9.2.0")
	check := func() {
		t.Helper()
		ok, rev, err := r.applyLiveACL(ctx, node)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "rev1", rev)
	}
	check()
	require.Equal(t, 1, f.aclLoads)
	require.Equal(t, 1, f.loadDigestCalls)
	require.Equal(t, 1, f.aclChecks)
	require.Equal(t, 0, f.digestCalls, "baseline digest comes atomically from LoadACLWithDigest with no pre-load read")

	check()
	assert.Equal(t, 1, f.aclLoads, "unchanged ACL skips LOAD")
	assert.Equal(t, 1, f.aclChecks, "unchanged ACL skips the per-user walk")
	assert.Equal(t, 1, f.digestCalls, "fast path checks the cached baseline with one ACL DIGEST read")

	f.digest = strings.Repeat("b", 64) // a manual permission edit leaves the revision user's hash unchanged
	check()
	assert.Equal(t, 2, f.aclLoads, "server drift must reload even when the revision user matches")
	check()
	assert.Equal(t, 2, f.aclLoads)

	node.UID = "replacement"
	check()
	assert.Equal(t, 3, f.aclLoads, "a replacement object does not reuse the old baseline")
	r.aclDigests.Clear() // controller process restart
	check()
	assert.Equal(t, 4, f.aclLoads)
	f.digestErr = errors.New("NOPERM")
	check()
	assert.Equal(t, 5, f.aclLoads, "a failed digest read invalidates the cached shortcut")
}

func TestACLDigestCachesAfterOnePassWhenLoadChangesACL(t *testing.T) {
	ctx := context.Background()
	r, node, f := digestFixture(t, "valkey/valkey:9.2.0")
	f.aclHashes = map[string][]string{"default": {}, aclRevisionUser: {"rev0"}}
	f.aclOnLoad = map[string][]string{"default": {}, aclRevisionUser: {"rev1"}}
	f.digest = strings.Repeat("a", 64)
	f.digestOnLoad = strings.Repeat("b", 64)

	ok, rev, err := r.applyLiveACL(ctx, node)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "rev1", rev)
	assert.Equal(t, 1, f.aclLoads)
	assert.Equal(t, 1, f.loadDigestCalls)
	assert.Equal(t, 0, f.digestCalls)

	// Because ACL LOAD and ACL DIGEST ran atomically, pass 1 already seeded
	// the baseline for the newly loaded digest and pass 2 hits the fast path.
	ok, rev, err = r.applyLiveACL(ctx, node)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "rev1", rev)
	assert.Equal(t, 1, f.aclLoads, "second pass should hit the fast path without a second reload")
	assert.Equal(t, 1, f.aclChecks)
	assert.Equal(t, 1, f.digestCalls)
}

func TestACLDigestFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name, image, digest string
		err                 error
		calls               bool
	}{
		{"8.0", "valkey/valkey:8.0.12", "", nil, false},
		{"8.1", "valkey/valkey:8.1.11", "", nil, false},
		{"9.0", "valkey/valkey:9.0.0", "", nil, false},
		{"release candidate", "valkey/valkey:9.2.0-rc2", "", nil, false},
		{"unknown image", "custom:unknown", "", nil, false},
		{"no permission", "valkey/valkey:9.2.0", "", errors.New("NOPERM"), true},
		{"unknown command", "valkey/valkey:9.2.0", "", errors.New("unknown subcommand"), true},
		{"read failure", "valkey/valkey:9.2.0", "", errors.New("connection closed"), true},
		{"bad digest", "valkey/valkey:9.2.0", strings.Repeat("z", 64), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, node, f := digestFixture(t, tc.image)
			f.digest, f.digestErr = tc.digest, tc.err
			for range 2 {
				ok, _, err := r.applyLiveACL(context.Background(), node)
				require.NoError(t, err)
				require.True(t, ok)
			}
			assert.Equal(t, 2, f.aclLoads)
			assert.Equal(t, 2, f.aclChecks)
			assert.Equal(t, tc.calls, f.loadDigestCalls > 0)
			_, cached := r.aclDigests.Load(client.ObjectKeyFromObject(node))
			assert.False(t, cached)
			grant := strings.Contains(systemUserAcl(operatorUser, tc.image), "+acl|digest")
			assert.Equal(t, supportsACLDigest(tc.image), grant)
		})
	}
}

func TestACLDigestWaitsForDesiredRevision(t *testing.T) {
	ctx := context.Background()
	r, node, f := digestFixture(t, "valkey/valkey:9.2.0")
	ok, _, err := r.applyLiveACL(ctx, node)
	require.NoError(t, err)
	require.True(t, ok)
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: "ns", Name: "acl"}
	require.NoError(t, r.Get(ctx, key, secret))
	secret.Data[aclFilename] = []byte("user default off\nuser " + aclRevisionUser + " off #rev2\n")
	require.NoError(t, r.Update(ctx, secret))
	ok, _, err = r.applyLiveACL(ctx, node)
	require.NoError(t, err)
	assert.False(t, ok, "an unchanged digest must not bless a stale mounted file")
	_, cached := r.aclDigests.Load(client.ObjectKeyFromObject(node))
	assert.False(t, cached, "a stale load must not cache a baseline")

	f.aclOnLoad = map[string][]string{"default": {}, aclRevisionUser: {"rev2"}}
	f.digestOnLoad = strings.Repeat("c", 64)
	ok, rev, err := r.applyLiveACL(ctx, node)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "rev2", rev)
	node.Status.AppliedACLRevision = "rev2"
	loads := f.aclLoads
	ok, _, err = r.applyLiveACL(ctx, node)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, loads, f.aclLoads)
}

func TestACLDigestRequiresARevisionMarker(t *testing.T) {
	r, node, f := digestFixture(t, "valkey/valkey:9.2.0")
	ctx := context.Background()
	secret := &corev1.Secret{}
	require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "acl"}, secret))
	secret.Data[aclFilename] = []byte("user default off\n")
	require.NoError(t, r.Update(ctx, secret))
	f.aclHashes = map[string][]string{"default": {}}
	for range 2 {
		ok, _, err := r.applyLiveACL(ctx, node)
		require.NoError(t, err)
		require.True(t, ok)
	}
	assert.Equal(t, 2, f.aclLoads)
	assert.Zero(t, f.loadDigestCalls, "legacy files without a revision marker never seed a baseline")
	assert.Zero(t, f.digestCalls, "legacy files without a revision marker never read ACL DIGEST")
}

func TestACLDigestRetriesPendingDefaultSessions(t *testing.T) {
	ctx := context.Background()
	r, node, f := digestFixture(t, "valkey/valkey:9.2.0")
	ok, _, err := r.applyLiveACL(ctx, node)
	require.NoError(t, err)
	require.True(t, ok)
	node.Status.Conditions = []metav1.Condition{{Type: valkeyv1.ValkeyNodeConditionDefaultUserSessionsOpen, Status: metav1.ConditionTrue}}
	require.NoError(t, r.Status().Update(ctx, node))
	f.killErr = errors.New("kill failed")
	ok, _, err = r.applyLiveACL(ctx, node)
	require.ErrorContains(t, err, "kill failed")
	assert.False(t, ok)
	f.killErr = nil
	ok, _, err = r.applyLiveACL(ctx, node)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, []string{defaultUser}, f.killed)
}

func TestRealLoadACLWithDigest(t *testing.T) {
	ctx := context.Background()
	digest := strings.Repeat("a", 64)
	okMsg := vmock.Result(vmock.ValkeyString("OK"))
	queuedMsg := vmock.Result(vmock.ValkeyString("QUEUED"))

	t.Run("atomic MULTI/EXEC returns digest", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mc := vmock.NewClient(ctrl)
		mc.EXPECT().DoMulti(gomock.Any(),
			vmock.Match("MULTI"),
			vmock.Match("ACL", "LOAD"),
			vmock.Match("ACL", "DIGEST"),
			vmock.Match("EXEC"),
		).Return([]vclient.ValkeyResult{
			okMsg,
			queuedMsg,
			queuedMsg,
			vmock.Result(vmock.ValkeyArray(vmock.ValkeyString("OK"), vmock.ValkeyBlobString(digest))),
		})
		rc := &realValkeyConfigClient{client: mc}
		got, err := rc.LoadACLWithDigest(ctx)
		require.NoError(t, err)
		assert.Equal(t, digest, got)
	})

	t.Run("ACL LOAD error inside EXEC is returned", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mc := vmock.NewClient(ctrl)
		mc.EXPECT().DoMulti(gomock.Any(),
			vmock.Match("MULTI"),
			vmock.Match("ACL", "LOAD"),
			vmock.Match("ACL", "DIGEST"),
			vmock.Match("EXEC"),
		).Return([]vclient.ValkeyResult{
			okMsg,
			queuedMsg,
			queuedMsg,
			vmock.Result(vmock.ValkeyArray(vmock.ValkeyError("ERR syntax error"), vmock.ValkeyBlobString(digest))),
		})
		rc := &realValkeyConfigClient{client: mc}
		got, err := rc.LoadACLWithDigest(ctx)
		require.ErrorContains(t, err, "ACL LOAD")
		assert.Empty(t, got)
	})

	t.Run("MULTI NOPERM keeps non-transacted ACL LOAD result without caching digest", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mc := vmock.NewClient(ctrl)
		mc.EXPECT().DoMulti(gomock.Any(),
			vmock.Match("MULTI"),
			vmock.Match("ACL", "LOAD"),
			vmock.Match("ACL", "DIGEST"),
			vmock.Match("EXEC"),
		).Return([]vclient.ValkeyResult{
			vmock.Result(vmock.ValkeyError("NOPERM no permissions to run 'multi'")),
			okMsg,
			vmock.Result(vmock.ValkeyBlobString(digest)),
			vmock.Result(vmock.ValkeyError("ERR EXEC without MULTI")),
		})
		rc := &realValkeyConfigClient{client: mc}
		got, err := rc.LoadACLWithDigest(ctx)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("MULTI NOPERM surfaces ACL LOAD error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mc := vmock.NewClient(ctrl)
		mc.EXPECT().DoMulti(gomock.Any(),
			vmock.Match("MULTI"),
			vmock.Match("ACL", "LOAD"),
			vmock.Match("ACL", "DIGEST"),
			vmock.Match("EXEC"),
		).Return([]vclient.ValkeyResult{
			vmock.Result(vmock.ValkeyError("NOPERM no permissions to run 'multi'")),
			vmock.Result(vmock.ValkeyError("ERR bad aclfile")),
			vmock.Result(vmock.ValkeyError("NOPERM")),
			vmock.Result(vmock.ValkeyError("ERR EXEC without MULTI")),
		})
		rc := &realValkeyConfigClient{client: mc}
		got, err := rc.LoadACLWithDigest(ctx)
		require.ErrorContains(t, err, "ACL LOAD")
		assert.Empty(t, got)
	})

	t.Run("ACL DIGEST NOPERM falls back to plain ACL LOAD", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mc := vmock.NewClient(ctrl)
		gomock.InOrder(
			mc.EXPECT().DoMulti(gomock.Any(),
				vmock.Match("MULTI"),
				vmock.Match("ACL", "LOAD"),
				vmock.Match("ACL", "DIGEST"),
				vmock.Match("EXEC"),
			).Return([]vclient.ValkeyResult{
				okMsg,
				queuedMsg,
				vmock.Result(vmock.ValkeyError("NOPERM no permissions to run 'acl|digest'")),
				vmock.Result(vmock.ValkeyError("EXECABORT Transaction discarded")),
			}),
			mc.EXPECT().Do(gomock.Any(), vmock.Match("ACL", "LOAD")).Return(okMsg),
		)
		rc := &realValkeyConfigClient{client: mc}
		got, err := rc.LoadACLWithDigest(ctx)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("EXEC NOPERM falls back to plain ACL LOAD", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mc := vmock.NewClient(ctrl)
		gomock.InOrder(
			mc.EXPECT().DoMulti(gomock.Any(),
				vmock.Match("MULTI"),
				vmock.Match("ACL", "LOAD"),
				vmock.Match("ACL", "DIGEST"),
				vmock.Match("EXEC"),
			).Return([]vclient.ValkeyResult{
				okMsg,
				queuedMsg,
				queuedMsg,
				vmock.Result(vmock.ValkeyError("EXECABORT Transaction discarded because of: NOPERM")),
			}),
			mc.EXPECT().Do(gomock.Any(), vmock.Match("ACL", "LOAD")).Return(okMsg),
		)
		rc := &realValkeyConfigClient{client: mc}
		got, err := rc.LoadACLWithDigest(ctx)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("transport error on MULTI is returned without fallback", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mc := vmock.NewClient(ctrl)
		connErr := vmock.ErrorResult(errors.New("connection reset"))
		mc.EXPECT().DoMulti(gomock.Any(),
			vmock.Match("MULTI"),
			vmock.Match("ACL", "LOAD"),
			vmock.Match("ACL", "DIGEST"),
			vmock.Match("EXEC"),
		).Return([]vclient.ValkeyResult{connErr, connErr, connErr, connErr})
		rc := &realValkeyConfigClient{client: mc}
		got, err := rc.LoadACLWithDigest(ctx)
		require.ErrorContains(t, err, "connection reset")
		assert.Empty(t, got)
	})
}

func TestSystemUsersAclHoldsACLDigestUntilAllNodesAre92(t *testing.T) {
	ctx := context.Background()
	clusterLabels := map[string]string{LabelCluster: "vc"}
	mkNode := func(name, image string, containers ...corev1.Container) *valkeyv1.ValkeyNode {
		return &valkeyv1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: clusterLabels},
			Spec:       valkeyv1.ValkeyNodeSpec{Image: image, Containers: containers},
		}
	}
	mkPod := func(name, image string, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: clusterLabels},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: serverContainerName, Image: image},
					{Name: metricsExporterContainerName, Image: DefaultExporterImage},
				},
			},
			Status: corev1.PodStatus{Phase: phase},
		}
	}

	for _, tc := range []struct {
		name         string
		clusterImage string
		objects      []client.Object
		wantGrant    bool
	}{
		{
			name:         "fresh 9.2 cluster with no nodes yet grants acl|digest",
			clusterImage: "valkey/valkey:9.2.0",
			wantGrant:    true,
		},
		{
			name:         "upgrade holds grant while any ValkeyNode still specifies 9.1",
			clusterImage: "valkey/valkey:9.2.0",
			objects: []client.Object{
				mkNode("vc-0-0", "valkey/valkey:9.2.0"),
				mkNode("vc-0-1", "valkey/valkey:9.1.2"),
				mkPod("vc-0-0-0", "valkey/valkey:9.2.0", corev1.PodRunning),
				mkPod("vc-0-1-0", "valkey/valkey:9.1.2", corev1.PodRunning),
			},
			wantGrant: false,
		},
		{
			name:         "upgrade holds grant while all ValkeyNodes are 9.2 but one pod still runs 9.1",
			clusterImage: "valkey/valkey:9.2.0",
			objects: []client.Object{
				mkNode("vc-0-0", "valkey/valkey:9.2.0"),
				mkNode("vc-0-1", "valkey/valkey:9.2.0"),
				mkPod("vc-0-0-0", "valkey/valkey:9.2.0", corev1.PodRunning),
				mkPod("vc-0-1-0", "valkey/valkey:9.1.2", corev1.PodRunning),
			},
			wantGrant: false,
		},
		{
			name:         "upgrade holds grant when a ValkeyNode overrides server container image to 9.1",
			clusterImage: "valkey/valkey:9.2.0",
			objects: []client.Object{
				mkNode("vc-0-0", "valkey/valkey:9.2.0", corev1.Container{Name: serverContainerName, Image: "valkey/valkey:9.1.2"}),
			},
			wantGrant: false,
		},
		{
			name:         "completed upgrade grants acl|digest once all nodes and active pods are 9.2",
			clusterImage: "valkey/valkey:9.2.0",
			objects: []client.Object{
				mkNode("vc-0-0", "valkey/valkey:9.2.0"),
				mkNode("vc-0-1", "valkey/valkey:9.2.0"),
				mkPod("vc-0-0-0", "valkey/valkey:9.2.0", corev1.PodRunning),
				mkPod("vc-0-1-0", "valkey/valkey:9.2.0", corev1.PodRunning),
				mkPod("vc-0-1-old", "valkey/valkey:9.1.2", corev1.PodFailed),
			},
			wantGrant: true,
		},
		{
			name:         "downgrade drops acl|digest before any 9.1 pod starts",
			clusterImage: "valkey/valkey:9.1.2",
			objects: []client.Object{
				mkNode("vc-0-0", "valkey/valkey:9.2.0"),
				mkPod("vc-0-0-0", "valkey/valkey:9.2.0", corev1.PodRunning),
			},
			wantGrant: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, valkeyv1.AddToScheme(scheme))
			passwords := map[string][]byte{}
			for _, user := range systemUsers {
				passwords[user] = []byte("test-password")
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: getSystemPasswordSecretName("vc"), Namespace: "ns"},
				Data:       passwords,
			}
			objs := append([]client.Object{secret}, tc.objects...)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
			r := &ValkeyClusterReconciler{Client: c, APIReader: c}
			cluster := &valkeyv1.ValkeyCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "vc", Namespace: "ns"},
				Spec:       valkeyv1.ValkeyClusterSpec{Image: tc.clusterImage},
			}
			acl, err := r.createSystemUsersAcl(ctx, cluster)
			require.NoError(t, err)
			assert.Equal(t, tc.wantGrant, strings.Contains(acl, aclDigestRule))
		})
	}
}
