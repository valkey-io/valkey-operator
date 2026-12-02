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
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
)

const serverContainerName = "server"

// valkeyNodeResourceName returns the name used for resources
// owned by the given ValkeyNode.
func valkeyNodeResourceName(node *valkeyiov1alpha1.ValkeyNode) string {
	return resourcePrefix + node.Name
}

// valkeyNodeLabels returns the standard Kubernetes recommended labels for
// child resources of the given ValkeyNode.
func valkeyNodeLabels(node *valkeyiov1alpha1.ValkeyNode) map[string]string {
	l := baseLabels(node.Name, "valkey-node")
	for _, key := range []string{
		LabelCluster,
		LabelShardIndex,
		LabelNodeIndex,
	} {
		if v, ok := node.Labels[key]; ok {
			l[key] = v
		}
	}
	return l
}

// usesPrimaryHandoffScript reports whether the server container of the node starts
// through primary-handoff.sh: a cluster member without persistence. /data is then
// an emptyDir that outlives a restart of the container while the dataset does
// not, and the script holds the server back until a crashed primary's replica
// has been promoted, then drops the node identity, so that the replica keeps
// the data instead of full-syncing from a primary that came back empty.
//
// Membership is read from the cluster label rather than the owner reference:
// the cluster controller computes the workload revision of a node it builds
// before the reference is set, and both controllers must build the same
// template or they roll the node against each other.
func usesPrimaryHandoffScript(node *valkeyiov1alpha1.ValkeyNode) bool {
	return node.Spec.Persistence == nil && node.Labels[LabelCluster] != ""
}

// serverCommand returns the command of the server container: a shell that
// reads the replication password when the process starts, then starts the
// server, through primary-handoff.sh where usesPrimaryHandoffScript.
func serverCommand(node *valkeyiov1alpha1.ValkeyNode, announceArgs []string) []string {
	args := make([]string, 0, 7+len(announceArgs))
	args = append(args, shellPath, "-c", replicationAuthShell(usesPrimaryHandoffScript(node)), "valkey-server", "/config/valkey.conf")
	args = append(args, announceArgs...)
	return append(args, "--primaryuser", replicationUser)
}

// configOrDefault reads a directive the user may have set in spec.config.
func configOrDefault(node *valkeyiov1alpha1.ValkeyNode, key, def string) string {
	if v, ok := node.Spec.Config[key]; ok && v != "" {
		return v
	}
	return def
}

// buildRestoreInitContainers returns the two init containers that seed a
// shard's first node from a snapshot: a fetch on the backup image that stages
// this shard's RDB under the data dir, and an install on the server image
// that asks the cluster whether the shard's slots are already served and, if
// not, moves the file into place. See scripts/restore-*.sh.
func buildRestoreInitContainers(node *valkeyiov1alpha1.ValkeyNode) []corev1.Container {
	restore := node.Spec.RestoreFrom
	clusterName := node.Labels[LabelCluster]

	layoutEnv := []corev1.EnvVar{
		{Name: "DATA_DIR", Value: dataMountPath},
		{Name: "RESTORE_SHARD_INDEX", Value: node.Labels[LabelShardIndex]},
		{Name: "RESTORE_DBFILENAME", Value: configOrDefault(node, "dbfilename", "dump.rdb")},
		{Name: "RESTORE_APPENDONLY", Value: configOrDefault(node, "appendonly", "no")},
		{Name: "RESTORE_APPENDDIRNAME", Value: configOrDefault(node, "appenddirname", "appendonlydir")},
		{Name: "RESTORE_APPENDFILENAME", Value: configOrDefault(node, "appendfilename", "appendonly.aof")},
	}
	fetchEnv := append(s3Env(restore.Storage.S3),
		corev1.EnvVar{Name: "RESTORE_BUCKET", Value: restore.Storage.S3.Bucket},
		corev1.EnvVar{Name: "RESTORE_PATH", Value: restore.Path},
		corev1.EnvVar{Name: "RESTORE_EXPECTED_SHARDS", Value: strconv.Itoa(int(restore.Shards))},
	)
	fetchEnv = append(fetchEnv, layoutEnv...)

	installEnv := append([]corev1.EnvVar{
		{Name: "VALKEY_HOST", Value: headlessServiceName(clusterName)},
		{Name: "VALKEY_PORT", Value: strconv.Itoa(DefaultPort)},
	}, layoutEnv...)
	if secret := operatorUserPasswordSecret(clusterName); secret != nil {
		installEnv = append(installEnv,
			corev1.EnvVar{Name: "VALKEY_USER", Value: operatorUser},
			corev1.EnvVar{Name: "VALKEYCLI_AUTH", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: secret}})
	}
	mounts := []corev1.VolumeMount{
		{Name: dataVolumeName, MountPath: dataMountPath},
		{Name: scriptsVolumeName, MountPath: "/scripts", ReadOnly: true},
	}
	installMounts := mounts
	if node.Spec.TLS != nil {
		installEnv = append(installEnv, corev1.EnvVar{Name: envValkeyTLSArgs, Value: valkeyCLITLSArgs(node.Spec.TLS)})
		installMounts = append(append([]corev1.VolumeMount{}, mounts...),
			corev1.VolumeMount{Name: tlsVolumeName, MountPath: tlsCertMountPath, ReadOnly: true})
	}

	return []corev1.Container{
		{
			Name:                     "restore-fetch",
			Image:                    backupImage(restore.Image),
			ImagePullPolicy:          corev1.PullIfNotPresent,
			Command:                  []string{"sh", "/scripts/restore-fetch.sh"},
			Env:                      fetchEnv,
			VolumeMounts:             mounts,
			TerminationMessagePath:   corev1.TerminationMessagePathDefault,
			TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		},
		{
			Name:                     "restore-install",
			Image:                    effectiveImage(node.Spec.Image),
			ImagePullPolicy:          corev1.PullIfNotPresent,
			Command:                  []string{"sh", "/scripts/restore-install.sh"},
			Env:                      installEnv,
			VolumeMounts:             installMounts,
			TerminationMessagePath:   corev1.TerminationMessagePathDefault,
			TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		},
	}
}

func valkeyNodePVCName(node *valkeyiov1alpha1.ValkeyNode) string {
	return valkeyNodeResourceName(node) + "-data"
}

func buildValkeyNodePVC(node *valkeyiov1alpha1.ValkeyNode) *corev1.PersistentVolumeClaim {
	if node.Spec.Persistence == nil {
		return nil
	}

	labels := valkeyNodeLabels(node)
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      valkeyNodePVCName(node),
			Namespace: node.Namespace,
			Labels:    labels,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: node.Spec.Persistence.Size,
				},
			},
			StorageClassName: node.Spec.Persistence.StorageClassName,
		},
	}
}

// mergePatchContainers applies a strategic merge patch to base containers using
// patches as the patch source. Containers are matched by name; any patch
// container whose name matches a base container is merged into it, while patch
// containers with new names are appended in patch-list order.
func mergePatchContainers(base, patches []corev1.Container) ([]corev1.Container, error) {
	var output []corev1.Container

	patchByName := make(map[string]corev1.Container, len(patches))
	for _, c := range patches {
		patchByName[c.Name] = c
	}

	for _, c := range base {
		patch, ok := patchByName[c.Name]
		if !ok {
			output = append(output, c)
			continue
		}
		// A patch env var replaces the base one of the same name. A merge
		// would keep the base valueFrom next to a patch value, or the reverse,
		// and the API rejects an env var with both.
		if len(patch.Env) > 0 {
			c.Env = slices.DeleteFunc(slices.Clone(c.Env), func(e corev1.EnvVar) bool {
				return slices.ContainsFunc(patch.Env, func(p corev1.EnvVar) bool { return p.Name == e.Name })
			})
		}
		baseBytes, err := json.Marshal(c)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal JSON for container %s: %w", c.Name, err)
		}
		patchBytes, err := json.Marshal(patch)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal JSON for patch container %s: %w", c.Name, err)
		}
		merged, err := strategicpatch.StrategicMergePatch(baseBytes, patchBytes, corev1.Container{})
		if err != nil {
			return nil, fmt.Errorf("failed to generate merge patch for container %s: %w", c.Name, err)
		}
		var result corev1.Container
		if err := json.Unmarshal(merged, &result); err != nil {
			return nil, fmt.Errorf("failed to unmarshal merged container %s: %w", c.Name, err)
		}
		output = append(output, result)
		delete(patchByName, c.Name)
	}

	// Append any patch containers that did not match a base container, in
	// the original patch-list order.
	for _, c := range patches {
		if _, remaining := patchByName[c.Name]; remaining {
			output = append(output, c)
		}
	}

	return output, nil
}

// valkeyAnnounceArgsAndEnv returns --cluster-announce-* flags and env for the
// server container: pod IP by default, pod FQDN under the headless Service in
// Hostname mode (STS serviceName must be that headless Service).
func valkeyAnnounceArgsAndEnv(node *valkeyiov1alpha1.ValkeyNode) ([]string, []corev1.EnvVar) {
	podIPEnv := corev1.EnvVar{
		Name: "POD_IP",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{
				FieldPath: "status.podIP",
			},
		},
	}
	if node.Spec.PreferredEndpointType != valkeyiov1alpha1.PreferredEndpointTypeHostname {
		return []string{"--cluster-announce-ip", "$(POD_IP)"}, []corev1.EnvVar{podIPEnv}
	}

	clusterName := node.Labels[LabelCluster]
	if clusterName == "" {
		return []string{"--cluster-announce-ip", "$(POD_IP)"}, []corev1.EnvVar{podIPEnv}
	}
	fqdn := "$(POD_NAME)." + headlessServiceFQDN(clusterName, node.Namespace, node.Spec.ClusterDomain)
	podNameEnv := corev1.EnvVar{
		Name: "POD_NAME",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{
				FieldPath: "metadata.name",
			},
		},
	}
	return []string{"--cluster-announce-hostname", fqdn}, []corev1.EnvVar{podNameEnv}
}

// statefulSetServiceName is the governing Service for STS pod DNS. Cluster-owned
// nodes use the shared cluster headless Service so multi 1-pod STS get per-pod
// FQDNs. Standalone nodes keep the resource name (historical behaviour).
func statefulSetServiceName(node *valkeyiov1alpha1.ValkeyNode) string {
	if clusterName := node.Labels[LabelCluster]; clusterName != "" {
		return headlessServiceName(clusterName)
	}
	return valkeyNodeResourceName(node)
}

// headlessServiceFQDN is the cluster headless Service DNS name used for Hostname
// announce. It is deliberately relative (no trailing dot): the announced name
// ends up in CLUSTER SLOTS and becomes the client's TLS SNI value, where a
// trailing dot is invalid (RFC 6066) and a poor cert SAN, so announce must match
// the default TLS ServerName (which is this name). Do not re-add the trailing
// dot on resolver grounds: the per-pod announce name (<pod>.<this>) has >=5 dots,
// so under the pod default ndots:5 it resolves absolute-first in one query; only
// short custom clusterDomains fall below the threshold and walk the search list,
// a cost accepted over breaking SNI.
func headlessServiceFQDN(clusterName, namespace, clusterDomain string) string {
	if clusterDomain == "" {
		clusterDomain = valkeyiov1alpha1.DefaultClusterDomain
	}
	domain := strings.TrimSuffix(clusterDomain, ".")
	return fmt.Sprintf("%s.%s.svc.%s", headlessServiceName(clusterName), namespace, domain)
}

// statefulSetAfterServiceNameChange builds a create-ready STS with desired
// serviceName and labels but the live pod template (and PVC templates), so a
// serviceName migration does not apply an unauthorized template roll.
func statefulSetAfterServiceNameChange(desired, live *appsv1.StatefulSet) *appsv1.StatefulSet {
	out := desired.DeepCopy()
	out.ResourceVersion = ""
	out.UID = ""
	out.Generation = 0
	out.CreationTimestamp = metav1.Time{}
	out.ManagedFields = nil
	out.Status = appsv1.StatefulSetStatus{}
	out.Spec.Template = *live.Spec.Template.DeepCopy()
	out.Spec.VolumeClaimTemplates = live.Spec.VolumeClaimTemplates
	out.Spec.ServiceName = desired.Spec.ServiceName
	return out
}

// refuseDesiredSTSCreate is true when creating the full desired STS would
// skip WorkloadRevision (STS gone after orphan, pod still running).
func refuseDesiredSTSCreate(node *valkeyiov1alpha1.ValkeyNode, pod *corev1.Pod, desiredHash string) bool {
	return pod != nil && !workloadRevisionAllows(node, desiredHash)
}

// buildContainersDef builds the base containers definition for the ValkeyNode
// and applies any strategic merge patches from node.Spec.Containers.
func buildContainersDef(node *valkeyiov1alpha1.ValkeyNode) ([]corev1.Container, error) {
	image := DefaultImage
	if node.Spec.Image != "" {
		image = node.Spec.Image
	}

	announceArgs, announceEnv := valkeyAnnounceArgsAndEnv(node)
	startupProbe, livenessProbe, readinessProbe := serverProbes(node)

	containers := []corev1.Container{
		{
			Name:      serverContainerName,
			Image:     image,
			Resources: node.Spec.Resources,
			Command:   serverCommand(node, announceArgs),
			Env: append(announceEnv, corev1.EnvVar{
				Name: "PRIMARY_AUTH",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: getSystemPasswordSecretName(node.Labels[LabelCluster]),
						},
						Key: replicationUser,
					},
				},
			}),
			Ports: []corev1.ContainerPort{
				{
					Name:          "client",
					ContainerPort: DefaultPort,
				},
				{
					Name:          "cluster-bus",
					ContainerPort: DefaultClusterBusPort,
				},
			},
			StartupProbe:   startupProbe,
			LivenessProbe:  livenessProbe,
			ReadinessProbe: readinessProbe,
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      scriptsVolumeName,
					MountPath: scriptsMountPath,
				},
				{
					Name:      configVolumeName,
					MountPath: configMountPath,
					ReadOnly:  true,
				},
			},
		},
	}

	// /data is always mounted (PVC when persistence is set, emptyDir otherwise)
	// so the server can write nodes.conf under readOnlyRootFilesystem.
	containers[0].VolumeMounts = append(containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      dataVolumeName,
		MountPath: dataMountPath,
	}, corev1.VolumeMount{
		Name:      initVolumeName,
		MountPath: initMountPath,
	})

	if node.Spec.TLS != nil {
		containers[0].VolumeMounts = append(containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      tlsVolumeName,
			MountPath: tlsCertMountPath,
			ReadOnly:  true,
		})
		tlsArgs := fmt.Sprintf("--tls --cacert %s", nodeServerCAPath(node.Spec.TLS))
		if node.Spec.TLS.RequiresClientCertificate() {
			tlsArgs = fmt.Sprintf("%s --cert %s --key %s", tlsArgs,
				tlsCertMountPath+"/"+tlsSecretKeyCert, tlsCertMountPath+"/"+tlsSecretKeyKey)
		}
		containers[0].Env = append(containers[0].Env, corev1.EnvVar{Name: envValkeyTLSArgs, Value: tlsArgs})
	}

	// Log valkey-cli run in the pod in as _operator by default (VALKEYCLI_USER
	// needs valkey-cli 9.2+). Users may point both at their own user through
	// spec.containers: the scripts read the mounted password file instead.
	clusterName := node.Labels[LabelCluster]
	probeUserSecret := operatorUserPasswordSecret(clusterName)
	if probeUserSecret != nil && probeUserSecret.Name != "" {
		containers[0].Env = append(containers[0].Env,
			corev1.EnvVar{Name: "VALKEYCLI_USER", Value: operatorUser},
			corev1.EnvVar{Name: "VALKEYCLI_AUTH", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: probeUserSecret}},
		)
	}

	// Add exporter sidecar only on an explicit true: the sidecar needs the
	// _exporter credentials only the cluster controller provisions, so a
	// standalone node must not gain one by default.
	if node.Spec.Exporter.Enabled != nil && *node.Spec.Exporter.Enabled {
		containers = append(containers, generateMetricsExporterContainerDef(node.Spec.Exporter, node.Labels[LabelCluster], node.Spec.TLS))
	}

	merged, err := mergePatchContainers(containers, node.Spec.Containers)
	if err != nil {
		return nil, err
	}
	// Generated containers remain first; user-only sidecars are appended by
	// mergePatchContainers. Default only that generated prefix, even if a
	// user-only sidecar reuses the name of the disabled exporter.
	applyManagedContainerSecurityDefaults(merged[:len(containers)])
	applyContainerAPIDefaults(merged)
	return merged, nil
}

// Match common admission hardening defaults in the rendered workload template.
// Run after user patches so explicit settings (including privileged containers)
// are respected, and leave user-added sidecars alone.
func applyManagedContainerSecurityDefaults(containers []corev1.Container) {
	for i := range containers {
		c := &containers[i]
		sc := c.SecurityContext.DeepCopy()
		if sc == nil {
			sc = &corev1.SecurityContext{}
		}
		// Kubernetes treats SYS_ADMIN like privileged mode for privilege escalation.
		hasSysAdmin := sc.Capabilities != nil &&
			(slices.Contains(sc.Capabilities.Add, corev1.Capability("SYS_ADMIN")) ||
				slices.Contains(sc.Capabilities.Add, corev1.Capability("CAP_SYS_ADMIN")))
		if sc.AllowPrivilegeEscalation == nil && (sc.Privileged == nil || !*sc.Privileged) && !hasSysAdmin {
			sc.AllowPrivilegeEscalation = new(false)
		}
		c.SecurityContext = sc
	}
}

// applyContainerAPIDefaults fills the container fields the API server would
// otherwise default (imagePullPolicy, terminationMessagePath/Policy, port
// protocol, env fieldRef apiVersion, probe period/timeout/thresholds/scheme). The workload
// reconcilers assign the whole desired spec in their CreateOrUpdate mutate
// functions, so a field left unset here is clobbered to its zero value on
// every pass and the operator updates the workload on every reconcile even
// though nothing changed (#315). Runs after mergePatchContainers so
// user-supplied container patches are normalized the same way the API server
// would normalize them.
func applyContainerAPIDefaults(containers []corev1.Container) {
	for i := range containers {
		c := &containers[i]
		if c.ImagePullPolicy == "" {
			c.ImagePullPolicy = defaultImagePullPolicy(c.Image)
		}
		if c.TerminationMessagePath == "" {
			c.TerminationMessagePath = corev1.TerminationMessagePathDefault
		}
		if c.TerminationMessagePolicy == "" {
			c.TerminationMessagePolicy = corev1.TerminationMessageReadFile
		}
		for j := range c.Ports {
			if c.Ports[j].Protocol == "" {
				c.Ports[j].Protocol = corev1.ProtocolTCP
			}
		}
		for j := range c.Env {
			if vf := c.Env[j].ValueFrom; vf != nil && vf.FieldRef != nil && vf.FieldRef.APIVersion == "" {
				vf.FieldRef.APIVersion = "v1"
			}
		}
		applyProbeAPIDefaults(c.LivenessProbe)
		applyProbeAPIDefaults(c.ReadinessProbe)
		applyProbeAPIDefaults(c.StartupProbe)
	}
}

func applyProbeAPIDefaults(probe *corev1.Probe) {
	if probe == nil {
		return
	}
	// Match API-server Probe defaults so user-supplied container patches that
	// omit these fields do not look like perpetual pod-template drift.
	if probe.TimeoutSeconds == 0 {
		probe.TimeoutSeconds = 1
	}
	if probe.PeriodSeconds == 0 {
		probe.PeriodSeconds = 10
	}
	if probe.SuccessThreshold == 0 {
		probe.SuccessThreshold = 1
	}
	if probe.FailureThreshold == 0 {
		probe.FailureThreshold = 3
	}
	if probe.HTTPGet != nil && probe.HTTPGet.Scheme == "" {
		probe.HTTPGet.Scheme = corev1.URISchemeHTTP
	}
}

// defaultImagePullPolicy mirrors the API server's imagePullPolicy defaulting
// (SetDefaults_Container + parsers.ParseImageName): the effective tag is the
// explicit tag when present — even alongside a digest — "latest" when the
// reference has neither tag nor digest, and empty for a digest-only reference.
// The policy is Always exactly when the effective tag is "latest",
// IfNotPresent otherwise.
func defaultImagePullPolicy(image string) corev1.PullPolicy {
	name := image
	if i := strings.IndexByte(name, '@'); i >= 0 {
		name = name[:i] // strip the digest; an explicit tag before it still counts
	}
	tag := ""
	// ':' only introduces a tag after the last '/' (a registry port such as
	// "reg:5000/img" is not a tag).
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		tag = name[i+1:]
	}
	switch {
	case tag == "latest":
		return corev1.PullAlways
	case tag != "":
		return corev1.PullIfNotPresent
	case len(name) < len(image):
		// Digest-only reference (no tag): IfNotPresent.
		return corev1.PullIfNotPresent
	default:
		// No tag, no digest: the reference normalizes to :latest.
		return corev1.PullAlways
	}
}

// buildInitContainer returns the init container that runs init.sh from the
// scripts ConfigMap, when present, before the server starts. The script lives in the
// ConfigMap so changing it never changes the pod template. The container takes
// the server's image, pull policy, resources, security context, env and volume
// mounts after spec.containers patches: matching resources keeps the pod's QoS
// class, Pod Security admission checks init containers as well, and a later
// init.sh can use anything the server sees without a pod template change.
func buildInitContainer(server corev1.Container) corev1.Container {
	s := server.DeepCopy()
	c := []corev1.Container{{
		Name:            "server-init",
		Image:           s.Image,
		ImagePullPolicy: s.ImagePullPolicy,
		Command:         initContainerCommand(scriptsMountPath + "/" + initScriptKey),
		Env:             s.Env,
		EnvFrom:         s.EnvFrom,
		Resources:       s.Resources,
		SecurityContext: s.SecurityContext,
		VolumeMounts:    s.VolumeMounts,
	}}
	applyContainerAPIDefaults(c)
	return c[0]
}

// initContainerCommand runs script. The scripts volume mounts every script
// key, so a pod whose ConfigMap lacks one does not start.
func initContainerCommand(script string) []string {
	return []string{shellPath, script}
}

// buildValkeyNodePodTemplateSpec constructs a PodTemplateSpec for a single
// Valkey node.
func buildValkeyNodePodTemplateSpec(node *valkeyiov1alpha1.ValkeyNode, labels map[string]string) (corev1.PodTemplateSpec, error) {
	containers, err := buildContainersDef(node)
	if err != nil {
		return corev1.PodTemplateSpec{}, err
	}

	scriptItems := []corev1.KeyToPath{
		{Key: readinessScriptKey, Path: readinessScriptKey},
		{Key: livenessScriptKey, Path: livenessScriptKey},
		{Key: initScriptKey, Path: initScriptKey},
		{Key: primaryHandoffScriptKey, Path: primaryHandoffScriptKey},
	}
	if node.Spec.RestoreFrom != nil {
		scriptItems = append(scriptItems,
			corev1.KeyToPath{Key: restoreFetchScriptKey, Path: restoreFetchScriptKey},
			corev1.KeyToPath{Key: restoreInstallScriptKey, Path: restoreInstallScriptKey},
		)
	}

	podSpec := corev1.PodSpec{
		Containers:                    containers,
		ImagePullSecrets:              node.Spec.ImagePullSecrets,
		NodeSelector:                  node.Spec.NodeSelector,
		Affinity:                      node.Spec.Affinity,
		Tolerations:                   node.Spec.Tolerations,
		PriorityClassName:             node.Spec.PriorityClassName,
		TopologySpreadConstraints:     node.Spec.TopologySpreadConstraints,
		SecurityContext:               node.Spec.PodSecurityContext,
		TerminationGracePeriodSeconds: node.Spec.TerminationGracePeriodSeconds,
		// Fields below are set to the API server's defaults. The workload
		// reconcilers assign the whole desired spec in their CreateOrUpdate
		// mutate functions, so any field left unset here gets clobbered back
		// to its zero value on every pass, the API server re-defaults it, and
		// the operator issues an Update on every reconcile even though nothing
		// changed (#315).
		RestartPolicy: corev1.RestartPolicyAlways,
		DNSPolicy:     corev1.DNSClusterFirst,
		SchedulerName: corev1.DefaultSchedulerName,
		Volumes: []corev1.Volume{
			{
				Name: scriptsVolumeName,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: node.Spec.SharedConfigMapName,
						},
						Items:       scriptItems,
						DefaultMode: func(i int32) *int32 { return &i }(0755),
					},
				},
			},
			{
				// One volume, so kubelet swaps both files in one atomic write.
				Name: configVolumeName,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: nodeConfigMapName(node.Name),
						},
						Items: []corev1.KeyToPath{
							{Key: configRevisionFileKey(node.Spec.ConfigRevision), Path: configFileKey},
							{Key: liveConfigFileKey, Path: liveConfigFileKey},
						},
					},
				},
			},
		},
	}

	if node.Spec.UsersACLSecretName != "" {
		podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
			Name: "users-acl",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: node.Spec.UsersACLSecretName,
				},
			},
		})
		// Containers[0] is always the server container (exporter is appended after it).
		podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      "users-acl",
			MountPath: "/config/users",
			ReadOnly:  true,
		})
	}

	if node.Spec.TLS != nil {
		podSpec.Volumes = append(podSpec.Volumes, tlsVolume(node.Spec.TLS))
	}

	// The system-password files are how probes and a restarted server pick up
	// a rotation. The Secret name is fixed, so a later password change does
	// not change this pod template and does not roll the pod.
	// 0444, not 0400: the operator does not set fsGroup. A pod with
	// runAsUser and no fsGroup still has to read these files. They are
	// mounted only into this pod.
	if clusterName := node.Labels[LabelCluster]; clusterName != "" {
		mode := int32(0444)
		podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
			Name: systemPasswordVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: getSystemPasswordSecretName(clusterName),
					// The server reads _operator (probes) and _replication
					// (start). The exporter password stays in its own env var.
					Items: []corev1.KeyToPath{
						{Key: operatorUser, Path: operatorUser},
						{Key: replicationUser, Path: replicationUser},
					},
					DefaultMode: &mode,
				},
			},
		})
		podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      systemPasswordVolumeName,
			MountPath: systemPasswordMountPath,
			ReadOnly:  true,
		})
	}

	if node.Spec.ServiceAccountName != "" {
		podSpec.ServiceAccountName = node.Spec.ServiceAccountName
	}

	if usesInitialSyncGate(node) {
		podSpec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: initialSyncGate}}
	}

	// Back /data with a PVC when persistence is set; otherwise an emptyDir so
	// the cluster works on readOnlyRootFilesystem.
	dataVolume := corev1.Volume{Name: dataVolumeName}
	if node.Spec.Persistence != nil {
		dataVolume.VolumeSource = corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: valkeyNodePVCName(node),
			},
		}
	} else {
		dataVolume.VolumeSource = corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		}
	}
	podSpec.Volumes = append(podSpec.Volumes, dataVolume, corev1.Volume{
		Name:         initVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	})

	// Built last so it picks up every mount added to the server above.
	podSpec.InitContainers = []corev1.Container{buildInitContainer(podSpec.Containers[0])}

	if node.Spec.RestoreFrom != nil {
		podSpec.InitContainers = append(podSpec.InitContainers, buildRestoreInitContainers(node)...)
	}

	// Mirror the remaining API-server defaults (see the comment on the struct
	// literal above): a nil here is not "unset" once stored, it is a diff.
	if podSpec.SecurityContext == nil {
		podSpec.SecurityContext = &corev1.PodSecurityContext{}
	}
	if podSpec.TerminationGracePeriodSeconds == nil {
		podSpec.TerminationGracePeriodSeconds = func(i int64) *int64 { return &i }(corev1.DefaultTerminationGracePeriodSeconds)
	}
	for i := range podSpec.Volumes {
		if cm := podSpec.Volumes[i].ConfigMap; cm != nil && cm.DefaultMode == nil {
			cm.DefaultMode = func(i int32) *int32 { return &i }(corev1.ConfigMapVolumeSourceDefaultMode)
		}
		if sec := podSpec.Volumes[i].Secret; sec != nil && sec.DefaultMode == nil {
			sec.DefaultMode = func(i int32) *int32 { return &i }(corev1.SecretVolumeSourceDefaultMode)
		}
		if pr := podSpec.Volumes[i].Projected; pr != nil && pr.DefaultMode == nil {
			pr.DefaultMode = func(i int32) *int32 { return &i }(corev1.ProjectedVolumeSourceDefaultMode)
		}
	}

	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: podTemplateLabels(node, labels),
		},
		Spec: podSpec,
	}, nil
}

// podTemplateLabels returns a new map so the workload selector never picks up
// user labels: the selector is immutable after creation.
func podTemplateLabels(node *valkeyiov1alpha1.ValkeyNode, selectorLabels map[string]string) map[string]string {
	var user map[string]valkeyiov1alpha1.LabelValue
	if node.Spec.PodMetadata != nil {
		user = node.Spec.PodMetadata.Labels
	}
	return withUserMetadata(user, selectorLabels)
}

// withUserMetadata returns user entries overlaid by the operator's, so an
// operator key always wins.
func withUserMetadata[V ~string](user map[string]V, operator map[string]string) map[string]string {
	out := make(map[string]string, len(user)+len(operator))
	for k, v := range user {
		out[k] = string(v)
	}
	maps.Copy(out, operator)
	return out
}

// buildValkeyNodeDeployment constructs a single-replica Deployment for a
// ValkeyNode. This is used when node.Spec.WorkloadType is Deployment.
func buildValkeyNodeDeployment(node *valkeyiov1alpha1.ValkeyNode) (*appsv1.Deployment, error) {
	labels := valkeyNodeLabels(node)
	tmpl, err := buildValkeyNodePodTemplateSpec(node, labels)
	if err != nil {
		return nil, err
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      valkeyNodeResourceName(node),
			Namespace: node.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: func(i int32) *int32 { return &i }(1),
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RecreateDeploymentStrategyType,
			},
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Template: tmpl,
			// API-server defaults, set explicitly so the desired spec equals
			// the stored one and ensureDeployment's wholesale spec assignment
			// stops producing an Update on every reconcile (#315).
			RevisionHistoryLimit:    func(i int32) *int32 { return &i }(10),
			ProgressDeadlineSeconds: func(i int32) *int32 { return &i }(600),
		},
	}, nil
}

// buildValkeyNodeStatefulSet constructs a single-replica StatefulSet for a
// ValkeyNode. This is used when node.Spec.WorkloadType is StatefulSet (the
// default).
func buildValkeyNodeStatefulSet(node *valkeyiov1alpha1.ValkeyNode) (*appsv1.StatefulSet, error) {
	labels := valkeyNodeLabels(node)
	tmpl, err := buildValkeyNodePodTemplateSpec(node, labels)
	if err != nil {
		return nil, err
	}
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      valkeyNodeResourceName(node),
			Namespace: node.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas:    func(i int32) *int32 { return &i }(1),
			ServiceName: statefulSetServiceName(node),
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Template: tmpl,
			// API-server defaults, set explicitly so the desired spec equals
			// the stored one and ensureStatefulSet's wholesale spec assignment
			// does not send an Update on every reconcile. maxUnavailable is not
			// set here since only some server versions default it; see
			// matchServerDefaultedMaxUnavailable.
			PodManagementPolicy: appsv1.OrderedReadyPodManagement,
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type: appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{
					Partition: func(i int32) *int32 { return &i }(0),
				},
			},
			RevisionHistoryLimit: func(i int32) *int32 { return &i }(10),
			PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
				WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
				WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
			},
		},
	}, nil
}

// matchServerDefaultedMaxUnavailable sets the desired maxUnavailable to its
// default, 1, only when the live StatefulSet has it: Kubernetes 1.35+ defaults
// it and older servers drop it.
func matchServerDefaultedMaxUnavailable(desired, live *appsv1.StatefulSetSpec) {
	want, have := desired.UpdateStrategy.RollingUpdate, live.UpdateStrategy.RollingUpdate
	if want == nil || want.MaxUnavailable != nil || have == nil || have.MaxUnavailable == nil {
		return
	}
	one := intstr.FromInt32(1)
	want.MaxUnavailable = &one
}

// tlsVolume is the volume mounted at tlsCertMountPath. Without a trust bundle
// it is the server secret as is. With one, it is a projection that keeps every
// path valkey.conf names: tls.crt and tls.key from the server secret, ca.crt
// from the trust bundle, and the server secret's own ca.crt moved aside to
// server-ca.crt for probes and the exporter. Keeping tls-ca-cert-file at the
// same path means the shared ConfigMap does not change when a trust bundle is
// added, so a pod that restarts before its roll still finds every file its
// config names.
func tlsVolume(tls *valkeyiov1alpha1.NodeTLSSpec) corev1.Volume {
	server := tls.Certificates.Server.SecretName
	if tls.Certificates.TrustBundle == nil {
		return corev1.Volume{
			Name: tlsVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: server},
			},
		}
	}
	return corev1.Volume{
		Name: tlsVolumeName,
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{
					{Secret: &corev1.SecretProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: server},
						Items: []corev1.KeyToPath{
							{Key: tlsSecretKeyCert, Path: tlsSecretKeyCert},
							{Key: tlsSecretKeyKey, Path: tlsSecretKeyKey},
							{Key: tlsSecretKeyCA, Path: tlsSecretKeyServerCA},
						},
					}},
					{Secret: &corev1.SecretProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: tls.Certificates.TrustBundle.SecretName},
						Items:                []corev1.KeyToPath{{Key: tlsSecretKeyCA, Path: tlsSecretKeyCA}},
					}},
				},
			},
		},
	}
}

// nodeServerCAPath is the in-pod path of the root the server certificate chains
// to, which probes and the exporter verify the server against. It is ca.crt
// unless a trust bundle has taken that path over.
func nodeServerCAPath(tls *valkeyiov1alpha1.NodeTLSSpec) string {
	if tls != nil && tls.Certificates.TrustBundle != nil {
		return tlsCertMountPath + "/" + tlsSecretKeyServerCA
	}
	return tlsCertMountPath + "/" + tlsSecretKeyCA
}
