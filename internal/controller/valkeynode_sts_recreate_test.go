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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestOrphanAndRecreateStatefulSetAlreadyExistsThenAbsent(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	ctrl := true
	node := newTestValkeyNode("c-0-0", "ns")
	node.UID = "node-uid"
	node.Labels = map[string]string{LabelCluster: "c"}
	node.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "ValkeyCluster",
		Controller: &ctrl,
	}}
	node.Spec.WorkloadRevision = "stale"

	desired, err := buildValkeyNodeStatefulSet(node)
	require.NoError(t, err)
	desired.Spec.Template.Annotations = map[string]string{"desired": "template"}

	observed := desired.DeepCopy()
	observed.Spec.ServiceName = "valkey-c-0-0"
	observed.Spec.Template.Annotations = map[string]string{"observed": "template"}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      observed.Name + "-0",
			Namespace: observed.Namespace,
		},
	}
	require.True(t, refuseDesiredSTSCreate(node, pod, podTemplateRollHash(desired.Spec.Template)))

	creates := 0
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*appsv1.StatefulSet); !ok {
					return inner.Create(ctx, obj, opts...)
				}
				creates++
				if creates == 1 {
					return apierrors.NewAlreadyExists(appsv1.Resource("statefulsets"), obj.GetName())
				}
				return inner.Create(ctx, obj, opts...)
			},
		}).
		Build()

	r := &ValkeyNodeReconciler{
		Client:    c,
		APIReader: c,
		Scheme:    scheme,
		Recorder:  events.NewFakeRecorder(8),
	}

	got, err := r.orphanAndRecreateStatefulSet(context.Background(), node, observed, desired)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, 2, creates)
	assert.Equal(t, desired.Spec.ServiceName, got.Spec.ServiceName)
	assert.Equal(t, observed.Spec.Template.Annotations, got.Spec.Template.Annotations)
	assert.NotEqual(t, desired.Spec.Template.Annotations, got.Spec.Template.Annotations)

	stored := &appsv1.StatefulSet{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(desired), stored))
	assert.Equal(t, desired.Spec.ServiceName, stored.Spec.ServiceName)
	assert.Equal(t, observed.Spec.Template.Annotations, stored.Spec.Template.Annotations)
	assert.NotEqual(t, desired.Spec.Template.Annotations, stored.Spec.Template.Annotations)
}

func TestOrphanAndRecreateStatefulSetRejectsOversizedMergedAnnotationsBeforeDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))

	node := newTestValkeyNode("c-0-0", "ns")
	node.UID = "node-uid"
	node.Labels = map[string]string{LabelCluster: "c"}
	node.Spec.WorkloadMetadata = &valkeyiov1alpha1.EmbeddedObjectMetadata{
		Annotations: map[string]string{"example.com/desired": strings.Repeat("d", apivalidation.TotalAnnotationSizeLimitB/2)},
	}

	desired, err := buildValkeyNodeStatefulSet(node)
	require.NoError(t, err)

	observed := desired.DeepCopy()
	observed.Spec.ServiceName = "valkey-c-0-0"
	observed.Annotations = map[string]string{
		"example.com/external": strings.Repeat("e", apivalidation.TotalAnnotationSizeLimitB/2),
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(observed).
		Build()

	r := &ValkeyNodeReconciler{
		Client:    c,
		APIReader: c,
		Scheme:    scheme,
		Recorder:  events.NewFakeRecorder(8),
	}

	got, err := r.orphanAndRecreateStatefulSet(context.Background(), node, observed, desired)
	require.Error(t, err)
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), "annotations")

	// Existing StatefulSet must remain untouched with its external annotation intact.
	retained := &appsv1.StatefulSet{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(observed), retained))
	assert.Equal(t, observed.Spec.ServiceName, retained.Spec.ServiceName)
	assert.Equal(t, observed.Annotations, retained.Annotations)
}

func TestEnsureStatefulSetServiceNameChange(t *testing.T) {
	const legacyServiceName = "valkey-c-0-0"

	setup := func(t *testing.T, templateChanged, authorised bool) (*ValkeyNodeReconciler, client.Client, *valkeyiov1alpha1.ValkeyNode, *appsv1.StatefulSet) {
		t.Helper()
		scheme := runtime.NewScheme()
		require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
		require.NoError(t, appsv1.AddToScheme(scheme))
		require.NoError(t, corev1.AddToScheme(scheme))

		node := newTestValkeyNode("c-0-0", "ns")
		node.UID = "node-uid"
		node.Labels = map[string]string{LabelCluster: "c"}
		node.Spec.ConfigRevision = "aaaaaaaaaaaa"
		node.OwnerReferences = testParentRefs()

		desired, err := buildValkeyNodeStatefulSet(node)
		require.NoError(t, err)
		desired.Spec.Template.Annotations = buildPodTemplateAnnotations(node)
		require.NotEqual(t, legacyServiceName, desired.Spec.ServiceName)

		node.Spec.WorkloadRevision = "stale"
		if authorised {
			node.Spec.WorkloadRevision = podTemplateRollHash(desired.Spec.Template)
		}

		observed := desired.DeepCopy()
		observed.Spec.ServiceName = legacyServiceName
		if templateChanged {
			observed.Spec.Template.Annotations = map[string]string{"example.com/changed": "old"}
		}

		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(node, observed).
			WithStatusSubresource(&valkeyiov1alpha1.ValkeyNode{}).
			Build()
		r := &ValkeyNodeReconciler{
			Client:    c,
			APIReader: c,
			Scheme:    scheme,
			Recorder:  events.NewFakeRecorder(16),
		}
		return r, c, node, desired
	}

	stored := func(t *testing.T, c client.Client, desired *appsv1.StatefulSet) *appsv1.StatefulSet {
		t.Helper()
		sts := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(desired), sts))
		return sts
	}

	t.Run("unauthorised template roll leaves the legacy StatefulSet in place", func(t *testing.T) {
		r, c, node, desired := setup(t, true, false)
		require.NoError(t, r.ensureStatefulSet(context.Background(), node))

		sts := stored(t, c, desired)
		assert.Equal(t, legacyServiceName, sts.Spec.ServiceName)
		assert.Equal(t, map[string]string{"example.com/changed": "old"}, sts.Spec.Template.Annotations)

		got := &valkeyiov1alpha1.ValkeyNode{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(node), got))
		assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionWorkloadRollPending))
	})

	t.Run("authorised template roll recreates and applies the desired template", func(t *testing.T) {
		r, c, node, desired := setup(t, true, true)
		require.NoError(t, r.ensureStatefulSet(context.Background(), node))

		sts := stored(t, c, desired)
		assert.Equal(t, desired.Spec.ServiceName, sts.Spec.ServiceName)
		assert.Equal(t, desired.Spec.Template.Annotations, sts.Spec.Template.Annotations)
	})

	t.Run("no template roll recreates with the observed template", func(t *testing.T) {
		r, c, node, desired := setup(t, false, false)
		require.NoError(t, r.ensureStatefulSet(context.Background(), node))

		sts := stored(t, c, desired)
		assert.Equal(t, desired.Spec.ServiceName, sts.Spec.ServiceName)
		assert.Equal(t, desired.Spec.Template.Annotations, sts.Spec.Template.Annotations)
	})
}
