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
	"github.com/distribution/reference"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

// Match the API server's defaults for volumes in a workload template. Leaving
// these fields unset makes the stored template look different on every pass.
func applyVolumeAPIDefaults(volume *corev1.Volume) {
	if ptr.AllPtrFieldsNil(&volume.VolumeSource) {
		volume.EmptyDir = &corev1.EmptyDirVolumeSource{}
	}
	if cm := volume.ConfigMap; cm != nil && cm.DefaultMode == nil {
		cm.DefaultMode = new(corev1.ConfigMapVolumeSourceDefaultMode)
	}
	if sec := volume.Secret; sec != nil && sec.DefaultMode == nil {
		sec.DefaultMode = new(corev1.SecretVolumeSourceDefaultMode)
	}
	if path := volume.HostPath; path != nil && path.Type == nil {
		path.Type = new(corev1.HostPathUnset)
	}
	if image := volume.Image; image != nil && image.PullPolicy == "" {
		// Kubernetes treats a parse failure as an empty tag.
		image.PullPolicy = corev1.PullIfNotPresent
		if named, err := reference.ParseNormalizedNamed(image.Reference); err == nil {
			if tagged, ok := reference.TagNameOnly(named).(reference.Tagged); ok && tagged.Tag() == "latest" {
				image.PullPolicy = corev1.PullAlways
			}
		}
	}
	if d := volume.DownwardAPI; d != nil {
		if d.DefaultMode == nil {
			d.DefaultMode = new(corev1.DownwardAPIVolumeSourceDefaultMode)
		}
		defaultDownwardAPIItems(d.Items)
	}
	if proj := volume.Projected; proj != nil {
		if proj.DefaultMode == nil {
			proj.DefaultMode = new(corev1.ProjectedVolumeSourceDefaultMode)
		}
		for _, source := range proj.Sources {
			if source.DownwardAPI != nil {
				defaultDownwardAPIItems(source.DownwardAPI.Items)
			}
			if token := source.ServiceAccountToken; token != nil && token.ExpirationSeconds == nil {
				token.ExpirationSeconds = new(int64(3600))
			}
		}
	}
	if ephemeral := volume.Ephemeral; ephemeral != nil && ephemeral.VolumeClaimTemplate != nil {
		spec := &ephemeral.VolumeClaimTemplate.Spec
		if spec.VolumeMode == nil {
			spec.VolumeMode = new(corev1.PersistentVolumeFilesystem)
		}
		for _, resources := range []corev1.ResourceList{spec.Resources.Limits, spec.Resources.Requests} {
			for key, quantity := range resources {
				quantity.RoundUp(resource.Milli)
				resources[key] = quantity
			}
		}
	}
	defaultDiskVolumes(volume)
}

func defaultDownwardAPIItems(items []corev1.DownwardAPIVolumeFile) {
	for _, item := range items {
		if ref := item.FieldRef; ref != nil && ref.APIVersion == "" {
			ref.APIVersion = "v1"
		}
	}
}

// The API still defaults these sources even when the in-tree driver is gone.
func defaultDiskVolumes(v *corev1.Volume) {
	if scsi := v.ISCSI; scsi != nil && scsi.ISCSIInterface == "" {
		scsi.ISCSIInterface = "default"
	}
	if rbd := v.RBD; rbd != nil {
		if rbd.RBDPool == "" {
			rbd.RBDPool = "rbd"
		}
		if rbd.RadosUser == "" {
			rbd.RadosUser = "admin"
		}
		if rbd.Keyring == "" {
			rbd.Keyring = "/etc/ceph/keyring"
		}
	}
	if disk := v.AzureDisk; disk != nil {
		if disk.CachingMode == nil {
			disk.CachingMode = new(corev1.AzureDataDiskCachingReadWrite)
		}
		if disk.FSType == nil {
			disk.FSType = new("ext4")
		}
		if disk.ReadOnly == nil {
			disk.ReadOnly = new(false)
		}
		if disk.Kind == nil {
			disk.Kind = new(corev1.AzureSharedBlobDisk)
		}
	}
	if scale := v.ScaleIO; scale != nil {
		if scale.StorageMode == "" {
			scale.StorageMode = "ThinProvisioned"
		}
		if scale.FSType == "" {
			scale.FSType = "xfs"
		}
	}
}
