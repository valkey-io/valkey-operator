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
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	valkeyiov1beta1 "github.com/valkey-io/valkey-operator/api/v1beta1"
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
	It("checks volume names, sources and list bounds on clusters and nodes", func() {
		check := func(valid bool, volumes ...corev1.Volume) {
			GinkgoHelper()
			c := containersCluster("check-volumes", nil)
			n := containersNode("check-volumes", nil)
			c.Spec.Volumes, n.Spec.Volumes = volumes, volumes
			for _, obj := range []client.Object{c, n} {
				err := k8sClient.Create(ctx, obj, client.DryRunAll)
				if valid {
					Expect(err).NotTo(HaveOccurred())
				} else {
					Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%T: %v, %v", obj, volumes, err)
				}
			}
		}
		for _, name := range []string{"data", "scripts", "valkey-conf", "users-acl", "tls-certs", "system-passwords", "init-conf", "", "Cache_Volume", "-a", "a-", strings.Repeat("a", 64)} {
			check(false, corev1.Volume{Name: name})
		}
		check(true, corev1.Volume{Name: "cache-volume"}, corev1.Volume{Name: strings.Repeat("a", 63)})
		check(false, corev1.Volume{Name: "same"}, corev1.Volume{Name: "same"})
		many := make([]corev1.Volume, 11)
		for i := range many {
			many[i].Name = fmt.Sprintf("extra-%d", i)
			many[i].EmptyDir = &corev1.EmptyDirVolumeSource{}
		}
		check(true, many[:10]...)
		check(false, many...)
		mixed := corev1.Volume{Name: "mixed"}
		mixed.EmptyDir = &corev1.EmptyDirVolumeSource{}
		mixed.ConfigMap = &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}}
		check(false, mixed)
		projected := corev1.Volume{Name: "projected"}
		projected.Projected = &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{}}}
		check(false, projected)
		projected.Projected.Sources[0].ConfigMap = &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}}
		check(true, projected)
		projected.Projected.Sources[0].DownwardAPI = &corev1.DownwardAPIProjection{}
		check(false, projected)
	})

	It("preserves ephemeral PVC metadata from both cluster versions through the node", func() {
		claim := &corev1.PersistentVolumeClaimTemplate{}
		claim.Labels = map[string]string{"example.org/team": "cache"}
		claim.Annotations = map[string]string{"example.org/area": "backend"}
		claim.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
		claim.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}
		for _, beta := range []bool{false, true} {
			c := containersCluster("claim-metadata", nil)
			c.Spec.Volumes = []corev1.Volume{{Name: "scratch", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: claim.DeepCopy()}}}}
			if beta {
				b := &valkeyiov1beta1.ValkeyCluster{ObjectMeta: c.ObjectMeta, Spec: c.Spec}
				Expect(k8sClient.Create(ctx, b, client.DryRunAll)).To(Succeed())
				c.Spec = b.Spec
			} else {
				Expect(k8sClient.Create(ctx, c, client.DryRunAll)).To(Succeed())
			}
			n := buildClusterValkeyNode(c, 0, 0)
			n.Spec.ConfigRevision = testConfigRevision
			Expect(k8sClient.Create(ctx, n, client.DryRunAll)).To(Succeed())
			result := n.Spec.Volumes[0].Ephemeral.VolumeClaimTemplate
			Expect(result.Labels).To(Equal(claim.Labels))
			Expect(result.Annotations).To(Equal(claim.Annotations))
		}
	})

	It("holds a dropped emptyDir mode on both create and update before rolling", func() {
		for _, kind := range []valkeyiov1alpha1.WorkloadType{valkeyiov1alpha1.WorkloadTypeDeployment, valkeyiov1alpha1.WorkloadTypeStatefulSet} {
			n := newTestValkeyNode("mode-"+strings.ToLower(string(kind)), "default")
			n.Spec.WorkloadType = kind
			n.Spec.ConfigRevision = testConfigRevision
			n.Spec.Volumes = []corev1.Volume{{Name: "extra", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			Expect(checkVolumeAdmission(ctx, k8sClient, n)).To(Succeed())
			n.Spec.Volumes[0].EmptyDir.Mode = new(int32(0700))
			Expect(checkVolumeAdmission(ctx, k8sClient, n)).To(MatchError(ContainSubstring("unsupported volume settings")))
			n.Spec.Volumes[0].EmptyDir.Mode = nil
			var obj client.Object
			var err error
			if kind == valkeyiov1alpha1.WorkloadTypeDeployment {
				obj, err = buildValkeyNodeDeployment(n)
			} else {
				obj, err = buildValkeyNodeStatefulSet(n)
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, obj)).To(Succeed()) })
			n.Spec.Volumes[0].EmptyDir.Mode = new(int32(0700))
			Expect(checkVolumeAdmission(ctx, k8sClient, n)).To(MatchError(ContainSubstring("unsupported volume settings")))
		}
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
			{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
				{PodCertificate: &corev1.PodCertificateProjection{SignerName: "example.org/test", KeyType: "ECDSAP256", CredentialBundlePath: "bundle.pem"}},
				{PodCertificate: &corev1.PodCertificateProjection{SignerName: "example.org/test", KeyType: "ECDSAP256", CredentialBundlePath: "short.pem", MaxExpirationSeconds: new(int32(7200))}},
			}}},
			{Image: &corev1.ImageVolumeSource{Reference: "not an image"}},
			{Image: &corev1.ImageVolumeSource{Reference: "registry.example.org/modules"}},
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
