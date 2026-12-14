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
	"fmt"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

// generateMetricsExporterContainerDef generates the container definition for the metrics exporter sidecar.
func generateMetricsExporterContainerDef(exporter valkeyiov1alpha1.ExporterSpec, clusterName string, tlsSpec *valkeyiov1alpha1.NodeTLSSpec) corev1.Container {
	exporterImage := DefaultExporterImage
	if image := ptr.Deref(exporter.Image, ""); image != "" {
		exporterImage = image
	}

	scheme := "valkey"
	if tlsSpec != nil {
		scheme = "valkeys"
	}

	env := []corev1.EnvVar{
		{Name: "REDIS_ADDR", Value: fmt.Sprintf("%s://localhost:%d", scheme, DefaultPort)},
		{Name: "REDIS_USER", Value: exporterUser},
	}
	var volumeMounts []corev1.VolumeMount
	switch {
	case SystemPasswordsInEnv:
		env = append(env, corev1.EnvVar{
			Name: "REDIS_PASSWORD",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: getSystemPasswordSecretName(clusterName),
					},
					Key: exporterUser,
				},
			},
		})
	case clusterName != "":
		// Read once at process start, as REDIS_PASSWORD is.
		env = append(env, corev1.EnvVar{
			Name:  "REDIS_PASSWORD_FILE",
			Value: exporterPasswordMountPath + "/" + exporterPasswordFileKey,
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      exporterPasswordVolumeName,
			MountPath: exporterPasswordMountPath,
			ReadOnly:  true,
		})
	}
	// Each sidecar reads only its own server; /scrape would send these
	// credentials to any target a caller names.
	env = append(env, corev1.EnvVar{Name: "REDIS_EXPORTER_DISABLE_SCRAPE_ENDPOINT", Value: "true"})

	if tlsSpec != nil {
		env = append(env, corev1.EnvVar{
			Name:  "REDIS_EXPORTER_TLS_CA_CERT_FILE",
			Value: nodeServerCAPath(tlsSpec),
		})
		if tlsSpec.RequiresClientCertificate() {
			env = append(env,
				corev1.EnvVar{
					Name:  "REDIS_EXPORTER_TLS_CLIENT_CERT_FILE",
					Value: fmt.Sprintf("%s/%s", tlsCertMountPath, tlsSecretKeyCert),
				},
				corev1.EnvVar{
					Name:  "REDIS_EXPORTER_TLS_CLIENT_KEY_FILE",
					Value: fmt.Sprintf("%s/%s", tlsCertMountPath, tlsSecretKeyKey),
				},
			)
		}
		if tlsSpec.ServerName != "" {
			env = append(env, corev1.EnvVar{
				Name:  "REDIS_EXPORTER_TLS_SERVER_NAME",
				Value: tlsSpec.ServerName,
			})
		}
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      tlsVolumeName,
			MountPath: tlsCertMountPath,
			ReadOnly:  true,
		})
	}

	return corev1.Container{
		Name:         metricsExporterContainerName,
		Image:        exporterImage,
		Env:          env,
		Args:         exporter.Args,
		VolumeMounts: volumeMounts,
		Ports: []corev1.ContainerPort{
			{
				Name:          "metrics",
				ContainerPort: DefaultExporterPort,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		LivenessProbe: &corev1.Probe{
			InitialDelaySeconds: 10,
			PeriodSeconds:       10,
			TimeoutSeconds:      3,
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path: "/health",
					Port: intstr.FromInt(DefaultExporterPort),
				},
			},
		},
		ReadinessProbe: &corev1.Probe{
			InitialDelaySeconds: 5,
			PeriodSeconds:       1,
			TimeoutSeconds:      3,
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path: "/health",
					Port: intstr.FromInt(DefaultExporterPort),
				},
			},
		},
		Resources:       exporter.Resources,
		SecurityContext: exporter.SecurityContext,
	}
}
