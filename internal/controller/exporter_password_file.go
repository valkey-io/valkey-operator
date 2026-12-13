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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

const (
	// exporterPasswordVolumeName mounts valkey-<cluster>-exporter-password
	// into the exporter container, and into no other.
	exporterPasswordVolumeName = "exporter-password"
	exporterPasswordMountPath  = "/etc/valkey/exporter-password"
	exporterPasswordFileKey    = "passwords.json"

	// annotationExporterPasswordFileSince is when the content of the exporter
	// password Secret last changed. An exporter that starts within
	// systemPasswordCutoverGrace of it can still read the file as it was. A
	// Secret created while no pod mounts it has no earlier content a pod
	// could read, so it has no time.
	annotationExporterPasswordFileSince = "valkey.io/exporter-password-file-since"
)

func getExporterPasswordSecretName(clusterName string) string {
	return resourcePrefix + clusterName + "-exporter-password"
}

// exporterReadsPasswordFile reports whether the exporter sidecar of a node
// takes its password from the mounted file. A node outside a cluster has no
// system users, so it has no file either.
func exporterReadsPasswordFile(exporter valkeyiov1alpha1.ExporterSpec, clusterName string) bool {
	return !SystemPasswordsInEnv && clusterName != "" && exporter.Enabled != nil && *exporter.Enabled
}

// exporterPasswordVolume is 0444 for the same reason the system-password
// volume is: the operator sets no fsGroup.
func exporterPasswordVolume(clusterName string) corev1.Volume {
	mode := int32(0444)
	return corev1.Volume{
		Name: exporterPasswordVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  getExporterPasswordSecretName(clusterName),
				Items:       []corev1.KeyToPath{{Key: exporterPasswordFileKey, Path: exporterPasswordFileKey}},
				DefaultMode: &mode,
			},
		},
	}
}

// exporterPasswordHosts are the names of the pod's own server an exporter can
// be pointed at: localhost, which REDIS_ADDR has, and the loopback addresses,
// which spec.exporter.args can name with --redis.addr.
var exporterPasswordHosts = []string{"localhost", "127.0.0.1", "[::1]"}

// exporterPasswordFile renders password as a redis_exporter password file: a
// JSON object from target address to password. The exporter looks the target
// up as its address with valkey:// rewritten to redis:// (valkeys:// to
// rediss://) and REDIS_USER added, so both forms are listed for each host and
// a TLS change does not change the file.
func exporterPasswordFile(password []byte) ([]byte, error) {
	targets := map[string]string{}
	for _, host := range exporterPasswordHosts {
		target := fmt.Sprintf("%s@%s:%d", exporterUser, host, DefaultPort)
		targets["redis://"+target] = string(password)
		targets["rediss://"+target] = string(password)
	}
	return json.Marshal(targets)
}

// reconcileExporterPasswordSecret keeps valkey-<cluster>-exporter-password in
// step with the _exporter password. It creates the Secret only when exporters
// read the file. From then on it is updated for as long as the exporter is
// enabled and removed with the cluster, so a pod that still mounts it during
// a roll in either direction keeps starting.
func (r *ValkeyClusterReconciler) reconcileExporterPasswordSecret(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, systemPasswords *corev1.Secret) error {
	if !cluster.Spec.ExporterEnabled() {
		return nil
	}
	secret, err := r.exporterPasswordSecret(ctx, cluster)
	if err != nil {
		return err
	}
	if secret == nil && SystemPasswordsInEnv {
		return nil
	}
	password := systemPasswords.Data[exporterUser]
	if len(password) == 0 {
		return fmt.Errorf("%s has no %s password", systemPasswords.Name, exporterUser)
	}
	content, err := exporterPasswordFile(password)
	if err != nil {
		return err
	}
	if secret == nil {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      getExporterPasswordSecretName(cluster.Name),
				Namespace: cluster.Namespace,
				Labels:    labels(cluster),
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{exporterPasswordFileKey: content},
		}
		// A pod that already mounts the Secret had one that is now gone
		// and may still read that file, so the new one counts as changed.
		mounted, err := r.exporterPasswordSecretMounted(ctx, cluster)
		if err != nil {
			return err
		}
		if mounted {
			secret.Annotations = map[string]string{annotationExporterPasswordFileSince: time.Now().Format(time.RFC3339Nano)}
		}
		if err := controllerutil.SetControllerReference(cluster, secret, r.Scheme); err != nil {
			return err
		}
		return r.Create(ctx, secret)
	}
	if !metav1.IsControlledBy(secret, cluster) {
		return fmt.Errorf("secret %s exists but this cluster does not control it", secret.Name)
	}
	// A time that cannot be read is replaced: with it no exporter would ever
	// count as caught up.
	_, _, sinceErr := exporterPasswordFileSince(secret)
	if sinceErr == nil && bytes.Equal(secret.Data[exporterPasswordFileKey], content) {
		return nil
	}
	secret.Data = map[string][]byte{exporterPasswordFileKey: content}
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	secret.Annotations[annotationExporterPasswordFileSince] = time.Now().Format(time.RFC3339Nano)
	return r.Update(ctx, secret)
}

// exporterPasswordSecretMounted reports whether a pod of the cluster mounts
// the exporter password Secret.
func (r *ValkeyClusterReconciler) exporterPasswordSecretMounted(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (bool, error) {
	pods := &corev1.PodList{}
	if err := r.uncachedReader().List(ctx, pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(map[string]string{LabelCluster: cluster.Name})); err != nil {
		return false, err
	}
	for i := range pods.Items {
		for _, volume := range pods.Items[i].Spec.Volumes {
			if volume.Name == exporterPasswordVolumeName {
				return true, nil
			}
		}
	}
	return false, nil
}

// exporterPasswordFileSince returns when the content of the exporter password
// Secret last changed. changed is false for a Secret that has no time: no pod
// can have read anything but its current content.
func exporterPasswordFileSince(secret *corev1.Secret) (since time.Time, changed bool, err error) {
	value, changed := secret.Annotations[annotationExporterPasswordFileSince]
	if !changed {
		return time.Time{}, false, nil
	}
	since, err = time.Parse(time.RFC3339Nano, value)
	return since, true, err
}

// exporterPasswordSecret returns the exporter password Secret, or nil when
// there is none. A Secret created in the previous pass may not be in the
// cache yet, so a miss there is checked against the API server. Only file
// mode creates the Secret: with the passwords in the environment a miss in
// the cache is the usual case and is taken as it is.
func (r *ValkeyClusterReconciler) exporterPasswordSecret(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (*corev1.Secret, error) {
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: getExporterPasswordSecretName(cluster.Name)}
	secret := &corev1.Secret{}
	err := r.Get(ctx, key, secret)
	if apierrors.IsNotFound(err) && !SystemPasswordsInEnv {
		err = r.uncachedReader().Get(ctx, key, secret)
	}
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return secret, nil
}

// exporterPasswordCurrentFrom returns the time from which the current
// _exporter password is what a starting exporter is given. With the password
// only in the environment that is the cutover. Once the password file's Secret
// exists, a pod may read it, so the time is no earlier than that Secret's last
// change. A Secret with no time was created while no pod mounted it and has
// not changed since, so it leaves the time at the cutover. While the Secret does not
// hold the current password the time is now, so that no running exporter
// counts as caught up.
//
// available is false while an exporter that starts now could still read the
// old password: the Secret does not hold the current one, or it changed less
// than systemPasswordCutoverGrace ago. One that is not running does not count
// as caught up until then.
func (r *ValkeyClusterReconciler) exporterPasswordCurrentFrom(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, systemPasswords *corev1.Secret, cutover, now time.Time) (from time.Time, available bool, err error) {
	if !cluster.Spec.ExporterEnabled() {
		return cutover, true, nil
	}
	secret, err := r.exporterPasswordSecret(ctx, cluster)
	if err != nil {
		return cutover, false, err
	}
	if secret == nil {
		if SystemPasswordsInEnv {
			return cutover, true, nil
		}
		return now, false, nil
	}
	content, err := exporterPasswordFile(systemPasswords.Data[exporterUser])
	if err != nil {
		return cutover, false, err
	}
	if !bytes.Equal(secret.Data[exporterPasswordFileKey], content) {
		return now, false, nil
	}
	since, changed, err := exporterPasswordFileSince(secret)
	if err != nil {
		return now, false, nil
	}
	if changed && since.After(cutover) {
		return since, !now.Before(since.Add(systemPasswordCutoverGrace)), nil
	}
	return cutover, true, nil
}
