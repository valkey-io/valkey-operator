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
	"fmt"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A CRD can accept fields that workload admission silently drops. Check the
// actual workload kind before authorizing a different revision or failing over.
// Update against the existing object: feature gates may grandfather old fields.
func checkVolumeAdmission(ctx context.Context, c client.Client, node *valkeyiov1alpha1.ValkeyNode) error {
	var desired, current client.Object
	var want, got *corev1.PodTemplateSpec
	if node.Spec.WorkloadType == valkeyiov1alpha1.WorkloadTypeDeployment {
		dep, err := buildValkeyNodeDeployment(node)
		if err != nil {
			return err
		}
		live := &appsv1.Deployment{}
		desired, current, want, got = dep, live, &dep.Spec.Template, &live.Spec.Template
	} else {
		sts, err := buildValkeyNodeStatefulSet(node)
		if err != nil {
			return err
		}
		live := &appsv1.StatefulSet{}
		desired, current, want, got = sts, live, &sts.Spec.Template, &live.Spec.Template
	}
	want.Annotations = buildPodTemplateAnnotations(node)
	expected := want.DeepCopy()
	err := c.Get(ctx, client.ObjectKeyFromObject(desired), current)
	switch {
	case apierrors.IsNotFound(err):
		err = c.Create(ctx, desired, client.DryRunAll)
		got = want
	case err == nil:
		*got = *want
		err = c.Update(ctx, current, client.DryRunAll)
	}
	if err != nil {
		return fmt.Errorf("checking volume admission for %s: %w", node.Name, err)
	}
	for _, v := range node.Spec.Volumes {
		if !equality.Semantic.DeepEqual(volumeNamed(expected.Spec.Volumes, v.Name), volumeNamed(got.Spec.Volumes, v.Name)) {
			return fmt.Errorf("unsupported volume settings for %q: workload admission changed or removed the volume", v.Name)
		}
	}
	return nil
}

func volumeNamed(volumes []corev1.Volume, name string) *corev1.Volume {
	for i := range volumes {
		if volumes[i].Name == name {
			return &volumes[i]
		}
	}
	return nil
}
