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
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// systemPasswordsFromFilesOnly runs the test as the manager does with
// --system-passwords-in-env=false.
func systemPasswordsFromFilesOnly(t *testing.T) {
	t.Helper()
	previous := SystemPasswordsInEnv
	SystemPasswordsInEnv = false
	t.Cleanup(func() { SystemPasswordsInEnv = previous })
}

func podContainers(pts corev1.PodTemplateSpec) []corev1.Container {
	return append(append([]corev1.Container{}, pts.Spec.InitContainers...), pts.Spec.Containers...)
}

func containerEnv(t *testing.T, pts corev1.PodTemplateSpec, container string) map[string]corev1.EnvVar {
	t.Helper()
	for _, c := range pts.Spec.Containers {
		if c.Name != container {
			continue
		}
		env := map[string]corev1.EnvVar{}
		for _, e := range c.Env {
			env[e.Name] = e
		}
		return env
	}
	require.Failf(t, "container not found", "%s", container)
	return nil
}

func exporterNode(cluster string) *valkeyiov1alpha1.ValkeyNode {
	node := newTestValkeyNode("mynode", "test-ns")
	if cluster != "" {
		node.Labels = map[string]string{LabelCluster: cluster}
	}
	node.Spec.Exporter.Enabled = new(true)
	return node
}

func TestPodHasNoSecretEnvWithoutSystemPasswordsInEnv(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	for _, tc := range []struct {
		name string
		tls  *valkeyiov1alpha1.NodeTLSSpec
	}{
		{"plain", nil},
		{"TLS", &valkeyiov1alpha1.NodeTLSSpec{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := exporterNode("mycluster")
			node.Spec.TLS = tc.tls
			pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
			require.NoError(t, err)

			for _, c := range podContainers(pts) {
				assert.Empty(t, c.EnvFrom, "container %s", c.Name)
				for _, e := range c.Env {
					if e.ValueFrom != nil {
						assert.Nil(t, e.ValueFrom.SecretKeyRef, "container %s env %s", c.Name, e.Name)
					}
					assert.NotContains(t, []string{"PRIMARY_AUTH", "VALKEYCLI_USER", "VALKEYCLI_AUTH", "REDIS_PASSWORD"}, e.Name)
				}
			}

			server := pts.Spec.Containers[0]
			require.Equal(t, serverContainerName, server.Name)
			assert.Contains(t, strings.Join(server.Command, "\n"), systemPasswordMountPath+"/"+replicationUser,
				"the server still reads the replication password from the mounted file")
			assert.True(t, containerMounts(server, systemPasswordMountPath))
			assert.False(t, containerMounts(server, exporterPasswordMountPath), "the exporter password is not mounted into the server")

			exporter := pts.Spec.Containers[1]
			require.Equal(t, metricsExporterContainerName, exporter.Name)
			env := containerEnv(t, pts, metricsExporterContainerName)
			assert.Equal(t, "/etc/valkey/exporter-password/passwords.json", env["REDIS_PASSWORD_FILE"].Value)
			assert.Equal(t, exporterUser, env["REDIS_USER"].Value)
			assert.True(t, containerMounts(exporter, exporterPasswordMountPath))
			assert.False(t, containerMounts(exporter, systemPasswordMountPath), "the other system passwords are not mounted into the exporter")

			var volume *corev1.Volume
			for i := range pts.Spec.Volumes {
				if pts.Spec.Volumes[i].Name == exporterPasswordVolumeName {
					volume = &pts.Spec.Volumes[i]
				}
			}
			require.NotNil(t, volume)
			require.NotNil(t, volume.Secret)
			assert.Equal(t, "valkey-mycluster-exporter-password", volume.Secret.SecretName)
			assert.Equal(t, []corev1.KeyToPath{{Key: exporterPasswordFileKey, Path: exporterPasswordFileKey}}, volume.Secret.Items)
			require.NotNil(t, volume.Secret.DefaultMode)
			assert.Equal(t, int32(0444), *volume.Secret.DefaultMode)
		})
	}
}

func TestSystemPasswordsInEnvIsTheDefaultPodTemplate(t *testing.T) {
	require.True(t, SystemPasswordsInEnv)
	node := exporterNode("mycluster")
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	server := containerEnv(t, pts, serverContainerName)
	for name, key := range map[string]string{"PRIMARY_AUTH": replicationUser, "VALKEYCLI_AUTH": operatorUser} {
		require.NotNil(t, server[name].ValueFrom, name)
		assert.Equal(t, "valkey-mycluster-system-passwords", server[name].ValueFrom.SecretKeyRef.Name)
		assert.Equal(t, key, server[name].ValueFrom.SecretKeyRef.Key)
	}
	assert.Equal(t, operatorUser, server["VALKEYCLI_USER"].Value)

	exporter := containerEnv(t, pts, metricsExporterContainerName)
	require.NotNil(t, exporter["REDIS_PASSWORD"].ValueFrom)
	assert.Equal(t, exporterUser, exporter["REDIS_PASSWORD"].ValueFrom.SecretKeyRef.Key)
	assert.NotContains(t, exporter, "REDIS_PASSWORD_FILE")
	for _, v := range pts.Spec.Volumes {
		assert.NotEqual(t, exporterPasswordVolumeName, v.Name)
	}
	assert.False(t, containerMounts(pts.Spec.Containers[1], exporterPasswordMountPath))
}

// A ValkeyNode outside a cluster has no system users, so its exporter gets no
// password file and its pod waits on no Secret.
func TestStandaloneNodeExporterHasNoPasswordFile(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	node := exporterNode("")
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	exporter := containerEnv(t, pts, metricsExporterContainerName)
	assert.NotContains(t, exporter, "REDIS_PASSWORD_FILE")
	assert.NotContains(t, exporter, "REDIS_PASSWORD")
	for _, v := range pts.Spec.Volumes {
		assert.NotEqual(t, exporterPasswordVolumeName, v.Name)
	}
}

func TestExporterPasswordFileMapsTheAddressesTheExporterLooksUp(t *testing.T) {
	content, err := exporterPasswordFile([]byte(`p"w\`))
	require.NoError(t, err)
	var targets map[string]string
	require.NoError(t, json.Unmarshal(content, &targets))
	assert.Equal(t, map[string]string{
		"redis://_exporter@localhost:6379":  `p"w\`,
		"rediss://_exporter@localhost:6379": `p"w\`,
		"redis://_exporter@127.0.0.1:6379":  `p"w\`,
		"rediss://_exporter@127.0.0.1:6379": `p"w\`,
		"redis://_exporter@[::1]:6379":      `p"w\`,
		"rediss://_exporter@[::1]:6379":     `p"w\`,
	}, targets)

	again, err := exporterPasswordFile([]byte(`p"w\`))
	require.NoError(t, err)
	assert.Equal(t, content, again, "the same password renders the same bytes, so a steady Secret is not rewritten")
}

func exporterPasswordFixture(t *testing.T, exporterEnabled bool, objects ...client.Object) (*ValkeyClusterReconciler, *valkeyiov1alpha1.ValkeyCluster, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "ns", UID: "c1-uid"},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Exporter: &valkeyiov1alpha1.ExporterSpec{Enabled: &exporterEnabled}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1.Pod{}).
		WithObjects(append([]client.Object{cluster}, objects...)...).Build()
	return &ValkeyClusterReconciler{Client: c, Scheme: scheme, APIReader: c}, cluster, c
}

func systemPasswordsWith(exporterPassword string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: getSystemPasswordSecretName("c1"), Namespace: "ns"},
		Data: map[string][]byte{
			operatorUser:    []byte("op"),
			replicationUser: []byte("re"),
			exporterUser:    []byte(exporterPassword),
		},
	}
}

func storedExporterPassword(t *testing.T, c client.Client) (*corev1.Secret, bool) {
	t.Helper()
	secret := &corev1.Secret{}
	err := c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: getExporterPasswordSecretName("c1")}, secret)
	if client.IgnoreNotFound(err) != nil {
		require.NoError(t, err)
	}
	return secret, err == nil
}

// exporterPasswordFileChangedAt moves the time the exporter password Secret
// last changed, as if the test had waited.
func exporterPasswordFileChangedAt(t *testing.T, c client.Client, at time.Time) {
	t.Helper()
	secret, found := storedExporterPassword(t, c)
	require.True(t, found)
	secret.Annotations = map[string]string{annotationExporterPasswordFileSince: at.Format(time.RFC3339Nano)}
	require.NoError(t, c.Update(context.Background(), secret))
}

// refusingReader fails every read: a test gives it to a reconciler that must
// not go past its cache.
type refusingReader struct{}

func (refusingReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("read past the cache")
}

func (refusingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("list past the cache")
}

func TestExporterPasswordSecretIsNotCreatedWithSystemPasswordsInEnv(t *testing.T) {
	ctx := context.Background()
	r, cluster, c := exporterPasswordFixture(t, true)
	// No Secret is the usual case here, so the API server is not asked.
	r.APIReader = refusingReader{}
	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, systemPasswordsWith("ex-1")))
	_, found := storedExporterPassword(t, c)
	assert.False(t, found)

	cutover := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	from, available, err := r.exporterPasswordCurrentFrom(ctx, cluster, systemPasswordsWith("ex-1"), cutover, cutover.Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, from.Equal(cutover))
	assert.True(t, available)
}

func TestExporterPasswordSecretFollowsTheExporterPassword(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	ctx := context.Background()
	r, cluster, c := exporterPasswordFixture(t, true)

	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, systemPasswordsWith("ex-1")))
	created, found := storedExporterPassword(t, c)
	require.True(t, found)
	assert.True(t, metav1.IsControlledBy(created, cluster), "the Secret is removed with the cluster")
	assert.Equal(t, labels(cluster), created.Labels)
	want, err := exporterPasswordFile([]byte("ex-1"))
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{exporterPasswordFileKey: want}, created.Data)
	assert.NotContains(t, created.Annotations, annotationExporterPasswordFileSince,
		"a Secret that was only created has no earlier content to wait out")

	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, systemPasswordsWith("ex-1")))
	steady, _ := storedExporterPassword(t, c)
	assert.Equal(t, created.ResourceVersion, steady.ResourceVersion, "a steady Secret is not written again")

	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, systemPasswordsWith("ex-2")))
	rotated, _ := storedExporterPassword(t, c)
	want, err = exporterPasswordFile([]byte("ex-2"))
	require.NoError(t, err)
	assert.Equal(t, want, rotated.Data[exporterPasswordFileKey])
	assert.NotEqual(t, created.ResourceVersion, rotated.ResourceVersion)
	_, err = time.Parse(time.RFC3339Nano, rotated.Annotations[annotationExporterPasswordFileSince])
	require.NoError(t, err, "a changed Secret says when it changed")

	// Pods that still mount the file after the flag is turned back on keep
	// reading the current password.
	SystemPasswordsInEnv = true
	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, systemPasswordsWith("ex-3")))
	kept, found := storedExporterPassword(t, c)
	require.True(t, found)
	want, err = exporterPasswordFile([]byte("ex-3"))
	require.NoError(t, err)
	assert.Equal(t, want, kept.Data[exporterPasswordFileKey])
}

func TestExporterPasswordSecretGetsAReadableTimeBack(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	ctx := context.Background()
	cutover := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	r, cluster, c := exporterPasswordFixture(t, true)
	passwords := systemPasswordsWith("ex-1")
	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, passwords))
	secret, _ := storedExporterPassword(t, c)
	secret.Annotations = map[string]string{annotationExporterPasswordFileSince: "yesterday"}
	require.NoError(t, c.Update(ctx, secret))

	before := time.Now()
	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, passwords))
	repaired, _ := storedExporterPassword(t, c)
	since, err := time.Parse(time.RFC3339Nano, repaired.Annotations[annotationExporterPasswordFileSince])
	require.NoError(t, err)
	assert.False(t, since.Before(before.Truncate(time.Second)))
	assert.Equal(t, secret.Data, repaired.Data)

	// The time is fixed again, so an exporter started after it counts as
	// caught up.
	later := time.Now().Add(time.Hour)
	from, available, err := r.exporterPasswordCurrentFrom(ctx, cluster, passwords, cutover, later)
	require.NoError(t, err)
	assert.True(t, available)
	assert.True(t, from.Equal(since), "got %s, want %s", from, since)

	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, passwords))
	steady, _ := storedExporterPassword(t, c)
	assert.Equal(t, repaired.ResourceVersion, steady.ResourceVersion, "a repaired Secret is not written again")
}

func TestExporterPasswordSecretNeedsTheExporter(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	r, cluster, c := exporterPasswordFixture(t, false)
	require.NoError(t, r.reconcileExporterPasswordSecret(context.Background(), cluster, systemPasswordsWith("")))
	_, found := storedExporterPassword(t, c)
	assert.False(t, found)
}

func TestExporterPasswordSecretOfAnotherOwnerIsLeftAlone(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: getExporterPasswordSecretName("c1"), Namespace: "ns"},
		Data:       map[string][]byte{"other": []byte("data")},
	}
	r, cluster, c := exporterPasswordFixture(t, true, foreign)
	err := r.reconcileExporterPasswordSecret(context.Background(), cluster, systemPasswordsWith("ex-1"))
	require.ErrorContains(t, err, "does not control it")
	stored, _ := storedExporterPassword(t, c)
	assert.Equal(t, foreign.Data, stored.Data)
}

func TestExporterPasswordCurrentFrom(t *testing.T) {
	cutover := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	now := cutover.Add(time.Hour)
	current, err := exporterPasswordFile([]byte("ex-new"))
	require.NoError(t, err)
	stale, err := exporterPasswordFile([]byte("ex-old"))
	require.NoError(t, err)
	fileSecret := func(content []byte, since time.Time) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: getExporterPasswordSecretName("c1"), Namespace: "ns",
				Annotations: map[string]string{annotationExporterPasswordFileSince: since.Format(time.RFC3339Nano)},
			},
			Data: map[string][]byte{exporterPasswordFileKey: content},
		}
	}
	for _, tc := range []struct {
		name      string
		inEnv     bool
		file      *corev1.Secret
		want      time.Time
		available bool
	}{
		{"environment only", true, nil, cutover, true},
		{"file expected but missing", false, nil, now, false},
		{"file holds the old password", false, fileSecret(stale, cutover), now, false},
		{"file changed after the cutover", false, fileSecret(current, cutover.Add(10*time.Minute)), cutover.Add(10 * time.Minute), true},
		{"file changed within the grace", false, fileSecret(current, now.Add(-time.Minute)), now.Add(-time.Minute), false},
		{"file changed before the cutover", false, fileSecret(current, cutover.Add(-time.Minute)), cutover, true},
		{"file left from before the flag was turned back on", true, fileSecret(current, cutover.Add(10*time.Minute)), cutover.Add(10 * time.Minute), true},
		{"file as it was created", false, func() *corev1.Secret {
			s := fileSecret(current, cutover)
			s.Annotations = nil
			return s
		}(), cutover, true},
		{"file without a readable time", false, func() *corev1.Secret {
			s := fileSecret(current, cutover)
			s.Annotations[annotationExporterPasswordFileSince] = "yesterday"
			return s
		}(), now, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := SystemPasswordsInEnv
			SystemPasswordsInEnv = tc.inEnv
			t.Cleanup(func() { SystemPasswordsInEnv = previous })
			var objects []client.Object
			if tc.file != nil {
				objects = append(objects, tc.file)
			}
			r, cluster, _ := exporterPasswordFixture(t, true, objects...)
			got, available, err := r.exporterPasswordCurrentFrom(context.Background(), cluster, systemPasswordsWith("ex-new"), cutover, now)
			require.NoError(t, err)
			assert.True(t, tc.want.Equal(got), "got %s, want %s", got, tc.want)
			assert.Equal(t, tc.available, available)
		})
	}
}

// The previous exporter password is dropped only once every exporter started
// after it could no longer read the old file.
func TestExporterHoldWaitsForThePasswordFile(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	ctx := context.Background()
	heldAt := time.Now().Add(-time.Hour)
	system := systemPasswordsWith("ex-current")
	system.Annotations = map[string]string{annotationExporterPasswordHeldSince: heldAt.Format(time.RFC3339Nano)}
	system.Data[systemPasswordPreviousKey(exporterUser)] = []byte("ex-old")
	stale, err := exporterPasswordFile([]byte("ex-old"))
	require.NoError(t, err)
	file := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: getExporterPasswordSecretName("c1"), Namespace: "ns"},
		Data:       map[string][]byte{exporterPasswordFileKey: stale},
	}
	// The exporter restarted well after the hold began, but before the file's
	// Secret was brought up to date.
	restarted := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "c1-0-0", Namespace: "ns", Labels: map[string]string{LabelCluster: "c1"}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  metricsExporterContainerName,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(heldAt.Add(systemPasswordCutoverGrace + time.Second))}},
		}}},
	}
	r, cluster, c := exporterPasswordFixture(t, true, system, restarted)
	require.NoError(t, controllerutil.SetControllerReference(cluster, file, r.Scheme))
	require.NoError(t, c.Create(ctx, file))

	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionExporterPasswordHeld)
	require.NotNil(t, cond, "the file still holds the old password")
	stored := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(system), stored))
	require.NotEmpty(t, stored.Data[systemPasswordPreviousKey(exporterUser)])

	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, stored))
	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(system), stored))
	require.NotEmpty(t, stored.Data[systemPasswordPreviousKey(exporterUser)],
		"the exporter started before the file held the current password")

	// The grace of the file's change passes, and the exporter restarts.
	exporterPasswordFileChangedAt(t, c, time.Now().Add(-systemPasswordCutoverGrace-2*time.Second))
	pod := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(restarted), pod))
	pod.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(time.Now().Add(-time.Second))
	require.NoError(t, c.Status().Update(ctx, pod))
	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(system), stored))
	require.Empty(t, stored.Data[systemPasswordPreviousKey(exporterUser)])
	require.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionExporterPasswordHeld))
}

// A file that did not exist has no old content an exporter could have read, so
// an exporter that started after the cutover's grace counts at once.
func TestExporterHoldCountsANewPasswordFileFromTheCutover(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	ctx := context.Background()
	heldAt := time.Now().Add(-time.Hour)
	system := systemPasswordsWith("ex-current")
	system.Annotations = map[string]string{annotationExporterPasswordHeldSince: heldAt.Format(time.RFC3339Nano)}
	system.Data[systemPasswordPreviousKey(exporterUser)] = []byte("ex-old")
	// The hold is left from an earlier rotation. The operator now starts
	// with the flag off, and the roll restarts the exporter within the grace
	// of the file's creation.
	rolled := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "c1-0-0", Namespace: "ns", Labels: map[string]string{LabelCluster: "c1"}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  metricsExporterContainerName,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(time.Now())}},
		}}},
	}
	r, cluster, c := exporterPasswordFixture(t, true, system, rolled)

	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, system))
	_, err := r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	stored := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(system), stored))
	require.Empty(t, stored.Data[systemPasswordPreviousKey(exporterUser)])
	require.Nil(t, meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionExporterPasswordHeld))
}

// A Secret that is deleted under running pods comes back with a time: an
// exporter that restarted on the file as the pod still had it does not count.
func TestExporterHoldOutlastsARecreatedPasswordFile(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	ctx := context.Background()
	heldAt := time.Now().Add(-time.Hour)
	system := systemPasswordsWith("ex-current")
	system.Annotations = map[string]string{annotationExporterPasswordHeldSince: heldAt.Format(time.RFC3339Nano)}
	system.Data[systemPasswordPreviousKey(exporterUser)] = []byte("ex-old")
	mounting := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "c1-0-0", Namespace: "ns", Labels: map[string]string{LabelCluster: "c1"}},
		Spec:       corev1.PodSpec{Volumes: []corev1.Volume{exporterPasswordVolume("c1")}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  metricsExporterContainerName,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(heldAt.Add(systemPasswordCutoverGrace + time.Second))}},
		}}},
	}
	r, cluster, c := exporterPasswordFixture(t, true, system, mounting)

	before := time.Now()
	require.NoError(t, r.reconcileExporterPasswordSecret(ctx, cluster, system))
	recreated, found := storedExporterPassword(t, c)
	require.True(t, found)
	since, err := time.Parse(time.RFC3339Nano, recreated.Annotations[annotationExporterPasswordFileSince])
	require.NoError(t, err, "a pod still mounts the Secret that was there before")
	assert.False(t, since.Before(before.Truncate(time.Second)))

	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	stored := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(system), stored))
	require.NotEmpty(t, stored.Data[systemPasswordPreviousKey(exporterUser)],
		"the exporter started on the file the pod still had")

	// The grace of the file's change passes, and the exporter restarts.
	exporterPasswordFileChangedAt(t, c, time.Now().Add(-systemPasswordCutoverGrace-2*time.Second))
	pod := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(mounting), pod))
	pod.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(time.Now().Add(-time.Second))
	require.NoError(t, c.Status().Update(ctx, pod))
	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(system), stored))
	require.Empty(t, stored.Data[systemPasswordPreviousKey(exporterUser)])
}

// An exporter that is not running reads the file when it starts, so its
// previous password stays while the file does not hold the current one.
func TestExporterHoldOutlastsAnExporterThatIsNotRunning(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	ctx := context.Background()
	heldAt := time.Now().Add(-time.Hour)
	system := systemPasswordsWith("ex-current")
	system.Annotations = map[string]string{annotationExporterPasswordHeldSince: heldAt.Format(time.RFC3339Nano)}
	system.Data[systemPasswordPreviousKey(exporterUser)] = []byte("ex-old")
	stale, err := exporterPasswordFile([]byte("ex-old"))
	require.NoError(t, err)
	file := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: getExporterPasswordSecretName("c1"), Namespace: "ns",
			Annotations: map[string]string{annotationExporterPasswordFileSince: heldAt.Format(time.RFC3339Nano)},
		},
		Data: map[string][]byte{exporterPasswordFileKey: stale},
	}
	waiting := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "c1-0-0", Namespace: "ns", Labels: map[string]string{LabelCluster: "c1"}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  metricsExporterContainerName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		}}},
	}
	r, cluster, c := exporterPasswordFixture(t, true, system, file, waiting)

	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	stored := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(system), stored))
	require.NotEmpty(t, stored.Data[systemPasswordPreviousKey(exporterUser)],
		"the exporter would start on the old password")

	// With the file up to date, the exporter reads the current password when
	// it starts.
	fresh, err := exporterPasswordFile([]byte("ex-current"))
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(file), file))
	file.Data[exporterPasswordFileKey] = fresh
	require.NoError(t, c.Update(ctx, file))
	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(system), stored))
	require.Empty(t, stored.Data[systemPasswordPreviousKey(exporterUser)])
}

// An exporter that is not running can start on the file as its pod still has
// it, so its previous password stays for the grace of the file's change.
func TestExporterHoldOutlastsAStartOnAFileThatJustChanged(t *testing.T) {
	systemPasswordsFromFilesOnly(t)
	ctx := context.Background()
	heldAt := time.Now().Add(-time.Hour)
	system := systemPasswordsWith("ex-current")
	system.Annotations = map[string]string{annotationExporterPasswordHeldSince: heldAt.Format(time.RFC3339Nano)}
	system.Data[systemPasswordPreviousKey(exporterUser)] = []byte("ex-old")
	current, err := exporterPasswordFile([]byte("ex-current"))
	require.NoError(t, err)
	file := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: getExporterPasswordSecretName("c1"), Namespace: "ns",
			Annotations: map[string]string{annotationExporterPasswordFileSince: time.Now().Add(-time.Minute).Format(time.RFC3339Nano)},
		},
		Data: map[string][]byte{exporterPasswordFileKey: current},
	}
	waiting := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "c1-0-0", Namespace: "ns", Labels: map[string]string{LabelCluster: "c1"}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  metricsExporterContainerName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		}}},
	}
	r, cluster, c := exporterPasswordFixture(t, true, system, file, waiting)

	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	stored := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(system), stored))
	require.NotEmpty(t, stored.Data[systemPasswordPreviousKey(exporterUser)],
		"the pod may still have the file as it was a minute ago")

	exporterPasswordFileChangedAt(t, c, time.Now().Add(-systemPasswordCutoverGrace-time.Second))
	_, err = r.upsertSystemUsersPasswordSecret(ctx, cluster)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(system), stored))
	require.Empty(t, stored.Data[systemPasswordPreviousKey(exporterUser)])
}
