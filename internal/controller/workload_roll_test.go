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
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPodTemplateRollHashStable(t *testing.T) {
	tmpl := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      map[string]string{"app": "valkey"},
			Annotations: map[string]string{"valkey.io/config-hash": "abc"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "server",
				Image: "valkey/valkey:9.0.0",
				Env:   []corev1.EnvVar{{Name: "A", Value: "1"}},
			}},
		},
	}
	h1 := podTemplateRollHash(tmpl)
	h2 := podTemplateRollHash(tmpl)
	assert.Equal(t, h1, h2)
	assert.Len(t, h1, 64)
}

func TestPodTemplateWouldRoll(t *testing.T) {
	base := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "valkey"}},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "server", Image: "valkey/valkey:9.0.0"}},
		},
	}
	same := base.DeepCopy()
	assert.False(t, podTemplateWouldRoll(base, *same))

	changed := base.DeepCopy()
	changed.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "REPRO_MARKER", Value: "v2"}}
	assert.True(t, podTemplateWouldRoll(base, *changed))
	assert.NotEqual(t, podTemplateRollHash(base), podTemplateRollHash(*changed))
}

// The API server mirrors serviceAccountName into the deprecated serviceAccount
// field on read; a template built without it must still compare equal.
func TestPodTemplateIgnoresDeprecatedServiceAccount(t *testing.T) {
	desired := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			ServiceAccountName: "my-sa",
			Containers:         []corev1.Container{{Name: "server", Image: "valkey/valkey:9.0.0"}},
		},
	}
	observed := desired.DeepCopy()
	observed.Spec.DeprecatedServiceAccount = "my-sa"

	assert.False(t, podTemplateWouldRoll(*observed, desired))
	assert.Equal(t, podTemplateRollHash(desired), podTemplateRollHash(*observed))
}

func TestHasKnownParent(t *testing.T) {
	ref := func(apiVersion, kind string, controller *bool) metav1.OwnerReference {
		return metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: "p", UID: "1", Controller: controller}
	}
	tests := []struct {
		name string
		refs []metav1.OwnerReference
		want bool
	}{
		{name: "no owner", want: false},
		{name: "ValkeyCluster controller", refs: []metav1.OwnerReference{ref("valkey.io/v1alpha1", "ValkeyCluster", new(true))}, want: true},
		{name: "ValkeyCluster not controller", refs: []metav1.OwnerReference{ref("valkey.io/v1alpha1", "ValkeyCluster", new(false))}, want: false},
		{name: "ValkeyCluster controller nil", refs: []metav1.OwnerReference{ref("valkey.io/v1alpha1", "ValkeyCluster", nil)}, want: false},
		{name: "other kind", refs: []metav1.OwnerReference{ref("apps/v1", "StatefulSet", new(true))}, want: false},
		{name: "ValkeyCluster in another group", refs: []metav1.OwnerReference{ref("example.com/v1", "ValkeyCluster", new(true))}, want: false},
		{name: "Valkey is not a known parent yet", refs: []metav1.OwnerReference{ref("valkey.io/v1alpha1", "Valkey", new(true))}, want: false},
		{
			name: "ValkeyCluster controller next to another owner",
			refs: []metav1.OwnerReference{
				ref("v1", "ConfigMap", nil),
				ref("valkey.io/v1alpha1", "ValkeyCluster", new(true)),
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &valkeyiov1alpha1.ValkeyNode{ObjectMeta: metav1.ObjectMeta{OwnerReferences: tt.refs}}
			assert.Equal(t, tt.want, hasKnownParent(node))
		})
	}
}

func TestWorkloadRevisionAllows(t *testing.T) {
	node := &valkeyiov1alpha1.ValkeyNode{}
	assert.False(t, workloadRevisionAllows(node, "abc"))

	node.Spec.WorkloadRevision = "abc"
	assert.True(t, workloadRevisionAllows(node, "abc"))
	assert.False(t, workloadRevisionAllows(node, "def"))
	assert.False(t, workloadRevisionAllows(node, ""))
}

// The parent can advance Spec.WorkloadRevision after a reconcile has read the
// node. The gate decides on that read, so the roll waits for the reconcile the
// spec change enqueues, and the rest of the reconcile keeps one generation.
func TestWorkloadRevisionSetMidReconcileAppliesOnTheNextReconcile(t *testing.T) {
	for _, workloadType := range []valkeyiov1alpha1.WorkloadType{
		valkeyiov1alpha1.WorkloadTypeStatefulSet,
		valkeyiov1alpha1.WorkloadTypeDeployment,
	} {
		t.Run(string(workloadType), func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))

			node := newTestValkeyNode("c-0-0", "ns")
			node.Labels = map[string]string{LabelCluster: "c"}
			node.Spec.ConfigRevision = "aaaaaaaaaaaa"
			node.Spec.WorkloadType = workloadType
			node.Spec.WorkloadRevision = "stale"
			node.OwnerReferences = testParentRefs()

			var observed client.Object
			if workloadType == valkeyiov1alpha1.WorkloadTypeDeployment {
				dep, err := buildValkeyNodeDeployment(node)
				require.NoError(t, err)
				dep.Spec.Template.Annotations = map[string]string{"example.com/changed": "old"}
				observed = dep
			} else {
				sts, err := buildValkeyNodeStatefulSet(node)
				require.NoError(t, err)
				sts.Spec.Template.Annotations = map[string]string{"example.com/changed": "old"}
				observed = sts
			}

			desiredHash, err := computeWorkloadRevision(node)
			require.NoError(t, err)
			advanced := node.DeepCopy()
			advanced.Spec.WorkloadRevision = desiredHash

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(advanced, observed).
				WithStatusSubresource(&valkeyiov1alpha1.ValkeyNode{}).
				Build()
			recorder := events.NewFakeRecorder(16)
			r := &ValkeyNodeReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: recorder}

			require.NoError(t, r.ensureWorkload(ctx, node))
			assert.Empty(t, filterEvents(drainEvents(recorder), "WorkloadRollDeferred"), "the stored spec already allows the roll")
			assert.Equal(t, "stale", node.Spec.WorkloadRevision, "the reconcile keeps the spec it read")
			tmpl, err := observedPodTemplate(ctx, c, node)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"example.com/changed": "old"}, tmpl.Annotations, "the roll waits for the next reconcile")
			stored := &valkeyiov1alpha1.ValkeyNode{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(node), stored))
			assert.False(t, meta.IsStatusConditionTrue(stored.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionWorkloadRollPending), "the stored spec already allows the roll")

			require.NoError(t, r.ensureWorkload(ctx, stored))
			tmpl, err = observedPodTemplate(ctx, c, stored)
			require.NoError(t, err)
			assert.Equal(t, desiredHash, podTemplateRollHash(*tmpl), "the next reconcile applies the roll")
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(node), stored))
			assert.False(t, meta.IsStatusConditionTrue(stored.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionWorkloadRollPending))
		})
	}
}

func TestComputeWorkloadRevisionStable(t *testing.T) {
	node := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "n", Namespace: "ns"},
		Spec: valkeyiov1alpha1.ValkeyNodeSpec{
			Image:        "valkey/valkey:9.0.0",
			WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
		},
	}
	h1, err := computeWorkloadRevision(node)
	require.NoError(t, err)
	h2, err := computeWorkloadRevision(node)
	require.NoError(t, err)
	assert.Equal(t, h1, h2)

	node.Spec.Image = "valkey/valkey:9.0.1"
	h3, err := computeWorkloadRevision(node)
	require.NoError(t, err)
	assert.NotEqual(t, h1, h3)
}

// TestComputeWorkloadRevisionIgnoresScripts guards the reason the scripts
// live in a ConfigMap: changing one must not roll pods.
func TestComputeWorkloadRevisionIgnoresScripts(t *testing.T) {
	node := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "n", Namespace: "ns"},
		Spec: valkeyiov1alpha1.ValkeyNodeSpec{
			Image:        "valkey/valkey:9.0.0",
			WorkloadType: valkeyiov1alpha1.WorkloadTypeStatefulSet,
		},
	}
	before, err := computeWorkloadRevision(node)
	require.NoError(t, err)

	original := scriptsHash
	t.Cleanup(func() { scriptsHash = original })
	scriptsHash = "changed"
	after, err := computeWorkloadRevision(node)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a scripts hash change must not change the pod template")

	tmpl, err := buildNodePodTemplate(node)
	require.NoError(t, err)
	data, err := json.Marshal(tmpl)
	require.NoError(t, err)
	entries, err := scripts.ReadDir("scripts")
	require.NoError(t, err)
	for _, e := range entries {
		body, err := scripts.ReadFile("scripts/" + e.Name())
		require.NoError(t, err)
		// Search for the body as json.Marshal escapes it, newlines included.
		encoded, err := json.Marshal(string(body))
		require.NoError(t, err)
		assert.NotContains(t, string(data), strings.Trim(string(encoded), `"`), "%s contents must stay out of the pod template", e.Name())
	}
}

func TestPodSupersededAndStuck(t *testing.T) {
	owner := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "valkey-node", UID: "sts-uid"},
	}
	sts := func(updateRevision string) *appsv1.StatefulSet {
		out := owner.DeepCopy()
		out.Status.UpdateRevision = updateRevision
		return out
	}
	pod := func(revision string, ready bool) *corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		controller := true
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "valkey-node-0",
				Labels: map[string]string{appsv1.StatefulSetRevisionLabel: revision},
				OwnerReferences: []metav1.OwnerReference{{
					Kind:       "StatefulSet",
					Name:       owner.Name,
					UID:        owner.UID,
					Controller: &controller,
				}},
			},
			Status: corev1.PodStatus{
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
			},
		}
	}

	t.Run("a StatefulSet status that has not caught up to the spec", func(t *testing.T) {
		// The controller mutates pods before it writes status, and it writes
		// ObservedGeneration and UpdateRevision together. A status one
		// generation behind therefore names the previous revision, and the pod
		// on the new one is the replacement it just created, not a stuck pod.
		stale := sts("old")
		stale.Generation = 2
		stale.Status.ObservedGeneration = 1
		assert.False(t, podSupersededAndStuck(pod("new", false), stale))
	})

	t.Run("not ready on a superseded revision is stuck", func(t *testing.T) {
		// The StatefulSet holds the revision that replaces this pod, and
		// OrderedReady keeps it from acting while the pod is not ready.
		assert.True(t, podSupersededAndStuck(pod("old", false), sts("new")))
	})

	t.Run("not ready on the current revision is left alone", func(t *testing.T) {
		// Deleting this one recreates the same pod and the same crash, so a
		// configuration error would become an endless restart loop.
		assert.False(t, podSupersededAndStuck(pod("new", false), sts("new")))
	})

	t.Run("ready on a superseded revision is left to the StatefulSet", func(t *testing.T) {
		// An ordinary rolling update: the StatefulSet controller is able to
		// replace a ready pod on its own.
		assert.False(t, podSupersededAndStuck(pod("old", true), sts("new")))
	})

	t.Run("a pod already terminating is left alone", func(t *testing.T) {
		terminating := pod("old", false)
		now := metav1.Now()
		terminating.DeletionTimestamp = &now
		assert.False(t, podSupersededAndStuck(terminating, sts("new")))
	})

	t.Run("no revision observed yet", func(t *testing.T) {
		// Nothing has superseded the pod, so there is nothing to unblock.
		assert.False(t, podSupersededAndStuck(pod("old", false), sts("")))
	})

	t.Run("a pod the StatefulSet has not stamped yet", func(t *testing.T) {
		// Without a revision on the pod there is nothing to call superseded,
		// so it must not be read as different from the StatefulSet's.
		noRevision := pod("", false)
		delete(noRevision.Labels, appsv1.StatefulSetRevisionLabel)
		assert.False(t, podSupersededAndStuck(noRevision, sts("new")))
	})

	t.Run("a pod this StatefulSet does not control", func(t *testing.T) {
		// getPod selects on labels alone, so a pod that merely carries them
		// must never be deleted by this controller.
		foreign := pod("old", false)
		foreign.OwnerReferences = nil
		assert.False(t, podSupersededAndStuck(foreign, sts("new")))

		otherOwner := pod("old", false)
		otherOwner.OwnerReferences[0].UID = "someone-else"
		assert.False(t, podSupersededAndStuck(otherOwner, sts("new")))
	})

	t.Run("missing pod or statefulset", func(t *testing.T) {
		assert.False(t, podSupersededAndStuck(nil, sts("new")))
		assert.False(t, podSupersededAndStuck(pod("old", false), nil))
	})
}

func TestSyncInProgress(t *testing.T) {
	assert.True(t, syncInProgress("# Persistence\r\nloading:1\r\nasync_loading:0\r\n"))
	assert.True(t, syncInProgress("# Replication\r\nrole:slave\r\nmaster_link_status:down\r\nmaster_sync_in_progress:1\r\n"))
	assert.False(t, syncInProgress("# Persistence\r\nloading:0\r\n# Replication\r\nmaster_sync_in_progress:0\r\n"))
	assert.False(t, syncInProgress(""))
}
