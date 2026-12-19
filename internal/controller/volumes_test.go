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
	"fmt"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestUserVolumes(t *testing.T) {
	c := containersCluster("extras", []corev1.Container{{Name: "server", VolumeMounts: []corev1.VolumeMount{{Name: "config", MountPath: "/extra"}}}})
	c.Spec.Volumes = []corev1.Volume{
		{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}, DefaultMode: new(int32(0440))}}},
		{Name: "creds", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "my-secret"}}},
		{Name: "projected", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "another-secret"}}}}}}},
	}
	original := c.DeepCopy()
	n := buildClusterValkeyNode(c, 0, 0)
	require.Equal(t, c.Spec.Volumes, n.Spec.Volumes)
	require.True(t, nodeSpecReferencesSecret(n, "my-secret"))
	require.True(t, nodeSpecReferencesSecret(n, "another-secret"))
	require.False(t, nodeSpecReferencesSecret(n, "unused"))
	sts, err := buildValkeyNodeStatefulSet(n)
	require.NoError(t, err)
	dep, err := buildValkeyNodeDeployment(n)
	require.NoError(t, err)
	pod := sts.Spec.Template.Spec
	require.Equal(t, pod.Volumes, dep.Spec.Template.Spec.Volumes)
	require.Contains(t, pod.Containers[0].VolumeMounts, c.Spec.Containers[0].VolumeMounts[0])
	extra := pod.Volumes[len(pod.Volumes)-3:]
	require.Equal(t, "config", extra[0].Name)
	require.Equal(t, new(int32(0440)), extra[0].ConfigMap.DefaultMode)
	require.Equal(t, new(int32(0644)), extra[1].Secret.DefaultMode)
	require.Equal(t, new(int32(0644)), extra[2].Projected.DefaultMode)
	require.Equal(t, original.Spec.Volumes, n.Spec.Volumes)
}

func TestStorageVolumeSecretReferences(t *testing.T) {
	ref := &corev1.LocalObjectReference{Name: "credentials"}
	for driver, source := range map[string]corev1.VolumeSource{
		"CSI":        {CSI: &corev1.CSIVolumeSource{NodePublishSecretRef: ref}},
		"AzureFile":  {AzureFile: &corev1.AzureFileVolumeSource{SecretName: ref.Name}},
		"CephFS":     {CephFS: &corev1.CephFSVolumeSource{SecretRef: ref}},
		"Cinder":     {Cinder: &corev1.CinderVolumeSource{SecretRef: ref}},
		"FlexVolume": {FlexVolume: &corev1.FlexVolumeSource{SecretRef: ref}},
		"ISCSI":      {ISCSI: &corev1.ISCSIVolumeSource{SecretRef: ref}},
		"RBD":        {RBD: &corev1.RBDVolumeSource{SecretRef: ref}},
		"ScaleIO":    {ScaleIO: &corev1.ScaleIOVolumeSource{SecretRef: ref}},
		"StorageOS":  {StorageOS: &corev1.StorageOSVolumeSource{SecretRef: ref}},
	} {
		t.Run(driver, func(t *testing.T) {
			node := newTestValkeyNode("storage", "default")
			node.Spec.Volumes = []corev1.Volume{{Name: "extra", VolumeSource: source}}
			pod := corev1.PodSpec{Volumes: node.Spec.Volumes}
			require.True(t, nodeSpecReferencesSecret(node, ref.Name))
			require.True(t, podReferencesSecret(&pod, ref.Name))
			require.False(t, nodeSpecReferencesSecret(node, "unused"))
			require.False(t, podReferencesSecret(&pod, "unused"))
		})
	}
	require.False(t, storageVolumeReferencesSecret(&corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{}}, ref.Name))
}

var _ = Describe("user volume admission and defaulting", func() {
	It("rejects managed names, duplicates and more than ten entries on clusters and nodes", func() {
		check := func(volumes []corev1.Volume) {
			c := containersCluster("bad-volumes", nil)
			n := containersNode("bad-volumes", nil)
			c.Spec.Volumes, n.Spec.Volumes = volumes, volumes
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, c))).To(BeTrue(), "cluster: %v", volumes)
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, n))).To(BeTrue(), "node: %v", volumes)
		}
		for _, name := range []string{"data", "scripts", "valkey-conf", "users-acl", "tls-certs", "system-passwords", "init-conf"} {
			check([]corev1.Volume{{Name: name}})
		}
		check([]corev1.Volume{{Name: "same"}, {Name: "same"}})
		many := make([]corev1.Volume, 11)
		for i := range many {
			many[i].Name = fmt.Sprintf("extra-%d", i)
		}
		check(many)
	})
	It("matches the API server defaults without changing the source spec", func() {
		items := []corev1.DownwardAPIVolumeFile{
			{Path: "pod", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}},
			{Path: "memory", ResourceFieldRef: &corev1.ResourceFieldSelector{ContainerName: "server", Resource: "limits.memory"}},
		}
		sources := []corev1.VolumeSource{
			{},
			{HostPath: &corev1.HostPathVolumeSource{Path: "/example"}},
			{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}}},
			{Secret: &corev1.SecretVolumeSource{SecretName: "creds"}},
			{DownwardAPI: &corev1.DownwardAPIVolumeSource{Items: items}},
			{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
				{DownwardAPI: &corev1.DownwardAPIProjection{Items: items}},
				{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}},
			}}},
			{Image: &corev1.ImageVolumeSource{Reference: "registry.example.org/modules:latest"}},
			{Image: &corev1.ImageVolumeSource{Reference: "registry.example.org/modules:1"}},
			{Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			}}}},
			{ISCSI: &corev1.ISCSIVolumeSource{TargetPortal: "127.0.0.1:3260", IQN: "iqn.2026-01.org.example:test"}},
			{RBD: &corev1.RBDVolumeSource{CephMonitors: []string{"monitor"}, RBDImage: "disk"}},
			{AzureDisk: &corev1.AzureDiskVolumeSource{DiskName: "disk", DataDiskURI: "https://example.blob.core.windows.net/disks/test.vhd"}},
			{ScaleIO: &corev1.ScaleIOVolumeSource{Gateway: "gateway", System: "system", SecretRef: &corev1.LocalObjectReference{Name: "key"}, VolumeName: "disk"}},
		}
		for i, source := range sources {
			n := newTestValkeyNode(fmt.Sprintf("user-vol-%d", i), "default")
			n.Spec.ConfigRevision = testConfigRevision
			n.Spec.Volumes = []corev1.Volume{{Name: "extra", VolumeSource: source}}
			original := n.DeepCopy()
			dep, err := buildValkeyNodeDeployment(n)
			Expect(err).NotTo(HaveOccurred())
			vols := dep.Spec.Template.Spec.Volumes
			expected := dep.Spec.Template.DeepCopy()
			// Submit the original, un-defaulted volume so the API server is the oracle.
			vols[len(vols)-1] = *n.Spec.Volumes[0].DeepCopy()
			Expect(k8sClient.Create(ctx, dep, client.DryRunAll)).To(Succeed(), "source %d", i)
			// A zero resource divisor can round-trip as the equivalent quantity "0".
			Expect(podTemplateWouldRoll(dep.Spec.Template, *expected)).To(BeFalse(), "source %d", i)
			Expect(n.Spec.Volumes).To(Equal(original.Spec.Volumes))
		}
	})
})
