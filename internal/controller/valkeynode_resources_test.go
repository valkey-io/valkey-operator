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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func getEnvVar(t *testing.T, envVars []corev1.EnvVar, name string) *corev1.EnvVar {
	t.Helper()
	for i := range envVars {
		if envVars[i].Name == name {
			return &envVars[i]
		}
	}
	require.Failf(t, "env var not found", "expected env var %q to be present", name)
	return nil
}

func hasEnvVar(envVars []corev1.EnvVar, name string) bool {
	for i := range envVars {
		if envVars[i].Name == name {
			return true
		}
	}
	return false
}

func newTestValkeyNode(name, namespace string) *valkeyv1.ValkeyNode {
	return &valkeyv1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: valkeyv1.ValkeyNodeSpec{
			Image:               "valkey/valkey:9.0.0",
			SharedConfigMapName: "valkey-config",
			// Off by default here so the exporter-agnostic cases assert on the
			// server container alone. A nil Enabled means enabled.
			Exporter: valkeyv1.ExporterSpec{Enabled: new(false)},
		},
	}
}

func TestValkeyNodeResourceName(t *testing.T) {
	node := newTestValkeyNode("mycluster-0-0", "default")
	got := valkeyNodeResourceName(node)
	assert.Equal(t, "valkey-mycluster-0-0", got)
}

func TestValkeyNodeResourceName_Simple(t *testing.T) {
	node := newTestValkeyNode("foo", "ns1")
	assert.Equal(t, "valkey-foo", valkeyNodeResourceName(node))
}

func TestBuildValkeyNodePodTemplateSpec(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.ConfigRevision = "0123456789ab"
	lbls := valkeyNodeLabels(node)
	pts, err := buildValkeyNodePodTemplateSpec(node, lbls)
	require.NoError(t, err)

	// Verify labels on pod template
	assert.Equal(t, lbls, pts.Labels)

	// Verify single container
	require.Len(t, pts.Spec.Containers, 1, "should have 1 container when exporter is disabled")

	c := pts.Spec.Containers[0]

	// Container name
	assert.Equal(t, "server", c.Name)

	// Image
	assert.Equal(t, "valkey/valkey:9.0.0", c.Image)

	// Command: a standalone node starts the server without primary-handoff.sh.
	// The shell reads the replication password at process start. Kubelet must
	// not expand it, or a rotation would stay on the value from the last
	// container start.
	assert.Equal(t, []string{shellPath, "-c", replicationAuthShell(false), "valkey-server", "/config/valkey.conf",
		"--cluster-announce-ip", "$(POD_IP)",
		"--primaryuser", replicationUser}, c.Command)
	assert.NotContains(t, strings.Join(c.Command, "\n"), primaryHandoffScriptKey)
	assert.NotContains(t, c.Command, "$(PRIMARY_AUTH)")
	assert.Contains(t, strings.Join(c.Command, "\n"), systemPasswordMountPath)

	// Env
	require.Len(t, c.Env, 2)
	assert.Equal(t, "POD_IP", c.Env[0].Name)
	assert.Equal(t, "status.podIP", c.Env[0].ValueFrom.FieldRef.FieldPath)
	assert.Equal(t, "PRIMARY_AUTH", c.Env[1].Name)
	assert.Equal(t, getSystemPasswordSecretName(node.Labels[LabelCluster]), c.Env[1].ValueFrom.SecretKeyRef.Name)

	// Ports
	require.Len(t, c.Ports, 2)
	assert.Equal(t, "client", c.Ports[0].Name)
	assert.Equal(t, int32(DefaultPort), c.Ports[0].ContainerPort)
	assert.Equal(t, "cluster-bus", c.Ports[1].Name)
	assert.Equal(t, int32(DefaultClusterBusPort), c.Ports[1].ContainerPort)

	// StartupProbe
	require.NotNil(t, c.StartupProbe)
	assert.Equal(t, int32(5), c.StartupProbe.InitialDelaySeconds)
	assert.Equal(t, int32(5), c.StartupProbe.PeriodSeconds)
	assert.Equal(t, int32(20), c.StartupProbe.FailureThreshold)
	assert.Equal(t, int32(5), c.StartupProbe.TimeoutSeconds)
	assert.Contains(t, c.StartupProbe.Exec.Command, "/scripts/liveness-check.sh 4")

	// LivenessProbe
	require.NotNil(t, c.LivenessProbe)
	assert.Zero(t, c.LivenessProbe.InitialDelaySeconds)
	assert.Equal(t, int32(5), c.LivenessProbe.PeriodSeconds)
	assert.Equal(t, int32(5), c.LivenessProbe.FailureThreshold)
	assert.Equal(t, int32(5), c.LivenessProbe.TimeoutSeconds)
	assert.Contains(t, c.LivenessProbe.Exec.Command, "/scripts/liveness-check.sh 4")

	// ReadinessProbe
	require.NotNil(t, c.ReadinessProbe)
	assert.Zero(t, c.ReadinessProbe.InitialDelaySeconds)
	assert.Equal(t, int32(5), c.ReadinessProbe.PeriodSeconds)
	assert.Equal(t, int32(5), c.ReadinessProbe.FailureThreshold)
	assert.Equal(t, int32(2), c.ReadinessProbe.TimeoutSeconds)
	assert.Contains(t, c.ReadinessProbe.Exec.Command, "/scripts/readiness-check.sh 1")

	// VolumeMounts: scripts + valkey-conf + /data (emptyDir fallback when no persistence) + init output
	require.Len(t, c.VolumeMounts, 4)
	assert.Equal(t, "scripts", c.VolumeMounts[0].Name)
	assert.Equal(t, "/scripts", c.VolumeMounts[0].MountPath)
	assert.Equal(t, "valkey-conf", c.VolumeMounts[1].Name)
	assert.Equal(t, "/config", c.VolumeMounts[1].MountPath)
	assert.True(t, c.VolumeMounts[1].ReadOnly, "valkey-conf mount should be read-only")
	assert.Equal(t, dataVolumeName, c.VolumeMounts[2].Name)
	assert.Equal(t, dataMountPath, c.VolumeMounts[2].MountPath)
	assert.False(t, c.VolumeMounts[2].ReadOnly, "/data must be writable for nodes.conf")
	assert.Equal(t, initVolumeName, c.VolumeMounts[3].Name)
	assert.Equal(t, initMountPath, c.VolumeMounts[3].MountPath)

	// Volumes: scripts + valkey-conf + /data emptyDir + init output emptyDir
	require.Len(t, pts.Spec.Volumes, 4)
	assert.Equal(t, "scripts", pts.Spec.Volumes[0].Name)
	assert.Equal(t, "valkey-config", pts.Spec.Volumes[0].ConfigMap.Name)
	assert.Equal(t, int32(0755), *pts.Spec.Volumes[0].ConfigMap.DefaultMode)
	assert.Equal(t, []corev1.KeyToPath{
		{Key: readinessScriptKey, Path: readinessScriptKey},
		{Key: livenessScriptKey, Path: livenessScriptKey},
		{Key: initScriptKey, Path: initScriptKey},
		{Key: primaryHandoffScriptKey, Path: primaryHandoffScriptKey},
	}, pts.Spec.Volumes[0].ConfigMap.Items, "scripts mount the script keys only")
	assert.Equal(t, "valkey-conf", pts.Spec.Volumes[1].Name)
	assert.Equal(t, nodeConfigMapName("mynode"), pts.Spec.Volumes[1].ConfigMap.Name)
	assert.Equal(t, []corev1.KeyToPath{
		{Key: configRevisionFileKey(node.Spec.ConfigRevision), Path: "valkey.conf"},
		{Key: "live.conf", Path: "live.conf"},
	}, pts.Spec.Volumes[1].ConfigMap.Items)
	assert.Equal(t, dataVolumeName, pts.Spec.Volumes[2].Name)
	require.NotNil(t, pts.Spec.Volumes[2].EmptyDir, "/data should default to emptyDir when persistence is not configured")
	assert.Nil(t, pts.Spec.Volumes[2].PersistentVolumeClaim, "/data should not be a PVC when persistence is unset")
	assert.Equal(t, initVolumeName, pts.Spec.Volumes[3].Name)
}

func TestBuildValkeyNodePodTemplateSpec_WithoutPersistence_DataIsEmptyDir(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")

	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	var dataVol *corev1.Volume
	for i := range pts.Spec.Volumes {
		if pts.Spec.Volumes[i].Name == dataVolumeName {
			dataVol = &pts.Spec.Volumes[i]
			break
		}
	}
	require.NotNil(t, dataVol, "/data volume must exist even without persistence (PSS-restricted / readOnlyRootFilesystem support)")
	require.NotNil(t, dataVol.EmptyDir, "/data should be an emptyDir when persistence is not configured")
	assert.Nil(t, dataVol.PersistentVolumeClaim)

	server := pts.Spec.Containers[0]
	var dataMount *corev1.VolumeMount
	for i := range server.VolumeMounts {
		if server.VolumeMounts[i].Name == dataVolumeName {
			dataMount = &server.VolumeMounts[i]
			break
		}
	}
	require.NotNil(t, dataMount, "server container must mount /data")
	assert.Equal(t, dataMountPath, dataMount.MountPath)
	assert.False(t, dataMount.ReadOnly)
}

func TestBuildValkeyNodePodTemplateSpec_InitContainer(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")

	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	require.Len(t, pts.Spec.InitContainers, 1)
	ic := pts.Spec.InitContainers[0]
	assert.Equal(t, "server-init", ic.Name)
	assert.Equal(t, initContainerCommand("/scripts/init.sh"), ic.Command)
	assert.Equal(t, "valkey/valkey:9.0.0", ic.Image)
	assert.Equal(t, corev1.PullIfNotPresent, ic.ImagePullPolicy)
	assert.Equal(t, corev1.TerminationMessagePathDefault, ic.TerminationMessagePath)
	assert.Equal(t, corev1.TerminationMessageReadFile, ic.TerminationMessagePolicy)
	assert.Equal(t, pts.Spec.Containers[0].VolumeMounts, ic.VolumeMounts)
	assert.Equal(t, pts.Spec.Containers[0].Env, ic.Env)

	var initVol *corev1.Volume
	for i := range pts.Spec.Volumes {
		if pts.Spec.Volumes[i].Name == initVolumeName {
			initVol = &pts.Spec.Volumes[i]
		}
	}
	require.NotNil(t, initVol, "init-conf volume must exist")
	assert.NotNil(t, initVol.EmptyDir, "init-conf should be an emptyDir")

	assert.Contains(t, pts.Spec.Containers[0].VolumeMounts,
		corev1.VolumeMount{Name: initVolumeName, MountPath: initMountPath},
		"server container must mount the init container's output directory")
}

func TestBuildValkeyNodePodTemplateSpec_InitContainerFollowsServerPatches(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
	}
	securityContext := &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		ReadOnlyRootFilesystem:   new(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	node.Spec.Containers = []corev1.Container{
		{Name: "server", Image: "custom-valkey:latest", SecurityContext: securityContext},
	}

	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	require.Len(t, pts.Spec.InitContainers, 1)
	ic := pts.Spec.InitContainers[0]
	assert.Equal(t, "custom-valkey:latest", ic.Image)
	assert.Equal(t, corev1.PullAlways, ic.ImagePullPolicy)
	assert.Equal(t, node.Spec.Resources, ic.Resources, "matching the server keeps the pod's QoS class")
	assert.Equal(t, securityContext, ic.SecurityContext, "restricted PSA checks init containers too")
}

// TestBuildValkeyNodePodTemplateSpec_InitContainerSeesServerEnvAndMounts
// covers the env and mounts added after the base container is built. A later
// init.sh that needs one of them must not have to change the pod template.
func TestBuildValkeyNodePodTemplateSpec_InitContainerSeesServerEnvAndMounts(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Labels = map[string]string{LabelCluster: "mycluster"}
	node.Spec.UsersACLSecretName = "users-acl-secret"
	node.Spec.TLS = &valkeyv1.NodeTLSSpec{
		Certificates: valkeyv1.NodeTLSCertificates{
			Server: valkeyv1.NodeCertificateRef{SecretName: "tls-secret"},
		},
	}
	node.Spec.Containers = []corev1.Container{
		{Name: "server", Env: []corev1.EnvVar{{Name: "MY_VAR", Value: "example"}}},
	}

	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	server := pts.Spec.Containers[0]
	ic := pts.Spec.InitContainers[0]
	assert.Equal(t, server.Env, ic.Env)
	assert.Equal(t, server.EnvFrom, ic.EnvFrom)
	assert.Equal(t, server.VolumeMounts, ic.VolumeMounts)
	for _, path := range []string{dataMountPath, tlsCertMountPath, "/config/users", initMountPath} {
		assert.True(t, slices.ContainsFunc(ic.VolumeMounts, func(m corev1.VolumeMount) bool { return m.MountPath == path }),
			"init container must mount %s", path)
	}
	for _, name := range []string{"MY_VAR", "VALKEY_TLS_ARGS", "VALKEYCLI_AUTH"} {
		assert.True(t, hasEnvVar(ic.Env, name), "init container must have env %s", name)
	}
}

func TestBuildValkeyNodeWorkloads_HaveInitContainer(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")

	dep, err := buildValkeyNodeDeployment(node)
	require.NoError(t, err)
	require.Len(t, dep.Spec.Template.Spec.InitContainers, 1)
	assert.Equal(t, "server-init", dep.Spec.Template.Spec.InitContainers[0].Name)

	sts, err := buildValkeyNodeStatefulSet(node)
	require.NoError(t, err)
	require.Len(t, sts.Spec.Template.Spec.InitContainers, 1)
	assert.Equal(t, "server-init", sts.Spec.Template.Spec.InitContainers[0].Name)
}

// TestInitContainerCommand runs the init container's command against a
// temporary script path.
func TestInitContainerCommand(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "init.sh")
	run := func() (string, int) {
		cmd := initContainerCommand(script)
		out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput()
		if exitErr, ok := err.(*exec.ExitError); ok {
			return string(out), exitErr.ExitCode()
		}
		require.NoError(t, err)
		return string(out), 0
	}

	require.NoError(t, os.WriteFile(script, []byte("echo ran\nexit 3\n"), 0o644))
	out, code := run()
	assert.Equal(t, 3, code, "a present script runs and its exit code stands")
	assert.Contains(t, out, "ran")
}

func TestBuildValkeyNodePodTemplateSpec_PreStopHook(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Labels = map[string]string{LabelCluster: "cluster", LabelShardIndex: "0", LabelNodeIndex: "0"}

	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	server := pts.Spec.Containers[0]
	require.NotNil(t, server.Lifecycle)
	require.NotNil(t, server.Lifecycle.PreStop)
	require.NotNil(t, server.Lifecycle.PreStop.Exec)
	assert.Equal(t, preStopCommand("/scripts/prestop-failover.sh"), server.Lifecycle.PreStop.Exec.Command)
	for _, volume := range pts.Spec.Volumes {
		if volume.Name == scriptsVolumeName {
			require.NotNil(t, volume.ConfigMap)
			assert.Contains(t, volume.ConfigMap.Items, corev1.KeyToPath{Key: preStopScriptKey, Path: preStopScriptKey})
			return
		}
	}
	t.Fatal("missing scripts volume")
}

func TestBuildValkeyNodePodTemplateSpec_UserPreStopReplacesDefault(t *testing.T) {
	build := func(lifecycle *corev1.Lifecycle) *corev1.Lifecycle {
		node := newTestValkeyNode("mynode", "test-ns")
		node.Spec.Containers = []corev1.Container{{Name: serverContainerName, Lifecycle: lifecycle}}
		pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
		require.NoError(t, err)
		return pts.Spec.Containers[0].Lifecycle
	}

	t.Run("a sleep handler is kept on its own", func(t *testing.T) {
		got := build(&corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: 5}}})
		require.NotNil(t, got)
		require.NotNil(t, got.PreStop)
		assert.Nil(t, got.PreStop.Exec, "a hook may carry one handler only")
		assert.Equal(t, int64(5), got.PreStop.Sleep.Seconds)
	})

	t.Run("an exec handler replaces the default command", func(t *testing.T) {
		got := build(&corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}})
		require.NotNil(t, got)
		assert.Equal(t, []string{"true"}, got.PreStop.Exec.Command)
	})

	t.Run("only the last server patch counts, as in the merge", func(t *testing.T) {
		node := newTestValkeyNode("mynode", "test-ns")
		node.Spec.Containers = []corev1.Container{
			{Name: serverContainerName, Lifecycle: &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: 5}}}},
			{Name: serverContainerName, Env: []corev1.EnvVar{{Name: "X", Value: "1"}}},
		}
		pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
		require.NoError(t, err)
		got := pts.Spec.Containers[0].Lifecycle
		require.NotNil(t, got)
		require.NotNil(t, got.PreStop)
		assert.Equal(t, preStopCommand("/scripts/prestop-failover.sh"), got.PreStop.Exec.Command)
	})

	t.Run("a postStart-only patch keeps the default preStop", func(t *testing.T) {
		got := build(&corev1.Lifecycle{PostStart: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}})
		require.NotNil(t, got)
		require.NotNil(t, got.PreStop)
		assert.Equal(t, preStopCommand("/scripts/prestop-failover.sh"), got.PreStop.Exec.Command)
		assert.NotNil(t, got.PostStart)
	})
}

func TestPreStopCommand(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "prestop-failover.sh")
	run := func() (string, int) {
		cmd := preStopCommand(script)
		out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput()
		if exitErr, ok := err.(*exec.ExitError); ok {
			return string(out), exitErr.ExitCode()
		}
		require.NoError(t, err)
		return string(out), 0
	}

	_, code := run()
	assert.Equal(t, 0, code, "a ConfigMap without the script skips the hook")

	require.NoError(t, os.WriteFile(script, []byte("echo ran\n"), 0o644))
	out, code := run()
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "ran")
}

func TestInitScript(t *testing.T) {
	out, err := exec.Command("sh", filepath.Join("scripts", "init.sh")).CombinedOutput()
	require.NoError(t, err, "init.sh must succeed: %s", out)
}

// TestDockerignoreIncludesScripts guards the image build: .dockerignore
// excludes everything by default, and a script missing from the build context
// is missing from the embed FS, so the operator panics at startup.
func TestDockerignoreIncludesScripts(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".dockerignore"))
	require.NoError(t, err)

	entries, err := os.ReadDir("scripts")
	require.NoError(t, err)
	for _, e := range entries {
		path := "internal/controller/scripts/" + e.Name()
		assert.True(t, dockerContextIncludes(t, string(data), path),
			"%s is embedded but excluded from the image build by .dockerignore", path)
	}

	// A later rule that excludes a script again must be caught: in
	// .dockerignore the last matching rule wins.
	reExcluded := string(data) + "\ninternal/controller/scripts/init.sh\n"
	assert.False(t, dockerContextIncludes(t, reExcluded, "internal/controller/scripts/init.sh"))
}

// dockerContextIncludes reports whether path survives the .dockerignore rules,
// using the matcher Docker uses for the build context.
func dockerContextIncludes(t *testing.T, dockerignore, path string) bool {
	t.Helper()
	patterns, err := ignorefile.ReadAll(strings.NewReader(dockerignore))
	require.NoError(t, err)
	pm, err := patternmatcher.New(patterns)
	require.NoError(t, err)
	excluded, err := pm.MatchesOrParentMatches(path)
	require.NoError(t, err)
	return !excluded
}

func TestBuildValkeyNodeDeployment(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	dep, err := buildValkeyNodeDeployment(node)
	require.NoError(t, err)

	assert.Equal(t, "valkey-mynode", dep.Name)
	assert.Equal(t, "test-ns", dep.Namespace)
	require.NotNil(t, dep.Spec.Replicas)
	assert.Equal(t, int32(1), *dep.Spec.Replicas)

	// Verify labels
	assert.Equal(t, "valkey", dep.Labels["app.kubernetes.io/name"])
	assert.Equal(t, "mynode", dep.Labels["app.kubernetes.io/instance"])
	assert.Equal(t, "valkey-operator", dep.Labels["app.kubernetes.io/managed-by"])

	// Verify selector matches template labels
	assert.Equal(t, dep.Spec.Selector.MatchLabels, dep.Spec.Template.Labels)

	// Verify the template has the right container
	require.Len(t, dep.Spec.Template.Spec.Containers, 1)
	assert.Equal(t, "server", dep.Spec.Template.Spec.Containers[0].Name)
}

func TestBuildValkeyNodeStatefulSet(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	ss, err := buildValkeyNodeStatefulSet(node)
	require.NoError(t, err)

	assert.Equal(t, "valkey-mynode", ss.Name)
	assert.Equal(t, "test-ns", ss.Namespace)
	assert.Equal(t, "valkey-mynode", ss.Spec.ServiceName, "standalone ServiceName should match resource name")
	require.NotNil(t, ss.Spec.Replicas)
	assert.Equal(t, int32(1), *ss.Spec.Replicas)

	// Verify labels
	assert.Equal(t, "valkey", ss.Labels["app.kubernetes.io/name"])
	assert.Equal(t, "mynode", ss.Labels["app.kubernetes.io/instance"])
	assert.Equal(t, "valkey-operator", ss.Labels["app.kubernetes.io/managed-by"])

	// Verify selector matches template labels
	assert.Equal(t, ss.Spec.Selector.MatchLabels, ss.Spec.Template.Labels)

	// Verify the template has the right container
	require.Len(t, ss.Spec.Template.Spec.Containers, 1)
	assert.Equal(t, "server", ss.Spec.Template.Spec.Containers[0].Name)
}

// maxUnavailable is defaulted by Kubernetes 1.35 and later and dropped by
// servers without the feature, so the desired spec follows the observed one.
func TestMatchServerDefaultedMaxUnavailable(t *testing.T) {
	one, two := intstr.FromInt32(1), intstr.FromInt32(2)
	withMaxUnavailable := func(v *intstr.IntOrString) *appsv1.StatefulSetSpec {
		return &appsv1.StatefulSetSpec{UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
			Type:          appsv1.RollingUpdateStatefulSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{MaxUnavailable: v},
		}}
	}
	for _, tt := range []struct {
		name              string
		observed, desired *appsv1.StatefulSetSpec
		want              *intstr.IntOrString
	}{
		{"a server that defaults it gets the default", withMaxUnavailable(&one), withMaxUnavailable(nil), &one},
		{"a value changed on the observed object is set back to the default", withMaxUnavailable(&two), withMaxUnavailable(nil), &one},
		{"a server without the feature leaves it unset", withMaxUnavailable(nil), withMaxUnavailable(nil), nil},
		{"an observed object without rollingUpdate leaves it unset", &appsv1.StatefulSetSpec{}, withMaxUnavailable(nil), nil},
		{"a value the desired spec sets is kept", withMaxUnavailable(&one), withMaxUnavailable(&two), &two},
	} {
		t.Run(tt.name, func(t *testing.T) {
			matchServerDefaultedMaxUnavailable(tt.desired, tt.observed)
			assert.Equal(t, tt.want, tt.desired.UpdateStrategy.RollingUpdate.MaxUnavailable)
		})
	}

	// The built StatefulSet leaves it unset, for servers without the feature.
	ss, err := buildValkeyNodeStatefulSet(newTestValkeyNode("mynode", "test-ns"))
	require.NoError(t, err)
	require.NotNil(t, ss.Spec.UpdateStrategy.RollingUpdate)
	assert.Nil(t, ss.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable)
}

func TestBuildValkeyNodeStatefulSet_ClusterOwnedUsesHeadlessServiceName(t *testing.T) {
	node := newTestValkeyNode("mycluster-0-0", "test-ns")
	node.Labels = map[string]string{LabelCluster: "mycluster"}
	ss, err := buildValkeyNodeStatefulSet(node)
	require.NoError(t, err)
	assert.Equal(t, headlessServiceName("mycluster"), ss.Spec.ServiceName)
}

func TestValkeyAnnounceArgsAndEnv(t *testing.T) {
	t.Run("default IP", func(t *testing.T) {
		node := newTestValkeyNode("n", "ns")
		args, env := valkeyAnnounceArgsAndEnv(node)
		assert.Equal(t, []string{"--cluster-announce-ip", "$(POD_IP)"}, args)
		require.Len(t, env, 1)
		assert.Equal(t, "POD_IP", env[0].Name)
	})
	t.Run("Hostname FQDN", func(t *testing.T) {
		node := newTestValkeyNode("mycluster-0-0", "ns")
		node.Labels = map[string]string{LabelCluster: "mycluster"}
		node.Spec.PreferredEndpointType = valkeyv1.PreferredEndpointTypeHostname
		node.Spec.ClusterDomain = "example.local"
		args, env := valkeyAnnounceArgsAndEnv(node)
		assert.Equal(t, []string{
			"--cluster-announce-hostname",
			"$(POD_NAME).valkey-mycluster.ns.svc.example.local",
		}, args)
		require.Len(t, env, 1)
		assert.Equal(t, "POD_NAME", env[0].Name)
	})
}

func TestHeadlessServiceFQDN(t *testing.T) {
	assert.Equal(t, "valkey-c.default.svc.cluster.local", headlessServiceFQDN("c", "default", ""))
	assert.Equal(t, "valkey-c.ns.svc.corp.local", headlessServiceFQDN("c", "ns", "corp.local"))
	assert.Equal(t, "valkey-c.ns.svc.corp.local", headlessServiceFQDN("c", "ns", "corp.local."))
}

func TestStatefulSetAfterServiceNameChange(t *testing.T) {
	node := newTestValkeyNode("mycluster-0-0", "ns")
	node.Labels = map[string]string{LabelCluster: "mycluster"}
	desired, err := buildValkeyNodeStatefulSet(node)
	require.NoError(t, err)
	require.Equal(t, headlessServiceName("mycluster"), desired.Spec.ServiceName)

	observed := desired.DeepCopy()
	observed.Spec.ServiceName = "valkey-mycluster-0-0" // pre-migration value
	observed.Spec.Template.Annotations = map[string]string{"observed": "template"}
	observed.UID = "observed-uid"
	observed.ResourceVersion = "99"

	// Desired template differs (would be a real roll if applied now).
	desired.Spec.Template.Annotations = map[string]string{"desired": "template"}

	out := statefulSetAfterServiceNameChange(desired, observed)
	assert.Equal(t, desired.Spec.ServiceName, out.Spec.ServiceName)
	assert.Equal(t, observed.Spec.Template.Annotations, out.Spec.Template.Annotations)
	assert.Empty(t, out.ResourceVersion)
	assert.Empty(t, string(out.UID))
	// Must not carry the desired template that would bypass WorkloadRevision.
	assert.NotEqual(t, desired.Spec.Template.Annotations, out.Spec.Template.Annotations)
}

func TestRefuseDesiredSTSCreate(t *testing.T) {
	node := newTestValkeyNode("c-0-0", "ns")
	pod := &corev1.Pod{}
	hash := "abc"

	t.Run("missing STS with existing pod and WR mismatch", func(t *testing.T) {
		assert.True(t, refuseDesiredSTSCreate(node, pod, hash))
	})
	t.Run("WR matches", func(t *testing.T) {
		n := node.DeepCopy()
		n.Spec.WorkloadRevision = hash
		assert.False(t, refuseDesiredSTSCreate(n, pod, hash))
	})
	t.Run("no pod is first create", func(t *testing.T) {
		assert.False(t, refuseDesiredSTSCreate(node, nil, hash))
	})
}

func TestBuildClusterValkeyNode_DiscoveryPrimitives(t *testing.T) {
	base := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"},
		Spec:       valkeyv1.ValkeyClusterSpec{Shards: 1, ReplicasPerShard: new(int32(0))},
	}

	t.Run("default IP leaves PreferredEndpointType empty and still sets ClusterDomain", func(t *testing.T) {
		n := buildClusterValkeyNode(base, 0, 0)
		assert.Empty(t, n.Spec.PreferredEndpointType)
		assert.Equal(t, valkeyv1.DefaultClusterDomain, n.Spec.ClusterDomain)
		assert.Equal(t, "c", n.Labels[LabelCluster])
		assert.Nil(t, n.Spec.Service)
	})

	t.Run("IP with custom ClusterDomain still sets ClusterDomain", func(t *testing.T) {
		c := base.DeepCopy()
		c.Spec.Networking = &valkeyv1.NetworkingSpec{ClusterDomain: new("corp.local")}
		n := buildClusterValkeyNode(c, 0, 0)
		assert.Empty(t, n.Spec.PreferredEndpointType)
		assert.Equal(t, "corp.local", n.Spec.ClusterDomain)
	})

	t.Run("Hostname sets PreferredEndpointType and ClusterDomain", func(t *testing.T) {
		c := base.DeepCopy()
		c.Spec.Networking = &valkeyv1.NetworkingSpec{
			ClusterDomain: new("example.local"),
			Discovery: &valkeyv1.DiscoverySpec{
				PreferredEndpointType: new(valkeyv1.PreferredEndpointTypeHostname),
			},
		}
		n := buildClusterValkeyNode(c, 0, 0)
		assert.Equal(t, valkeyv1.PreferredEndpointTypeHostname, n.Spec.PreferredEndpointType)
		assert.Equal(t, "example.local", n.Spec.ClusterDomain)
		assert.Nil(t, n.Spec.Service)
	})

	t.Run("perNodeServices is copied onto the node", func(t *testing.T) {
		c := base.DeepCopy()
		c.Spec.Networking = &valkeyv1.NetworkingSpec{PerNodeServices: &valkeyv1.PerNodeServicesSpec{}}
		n := buildClusterValkeyNode(c, 1, 2)
		assert.NotNil(t, n.Spec.Service)
		assert.Equal(t, "valkey-c-1-2", valkeyNodeResourceName(n))
	})
}

func TestBuildValkeyNodePVC(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	storageClassName := "gp3"
	node.Spec.Persistence = &valkeyv1.PersistenceSpec{
		Size:             resource.MustParse("10Gi"),
		StorageClassName: &storageClassName,
	}

	pvc := buildValkeyNodePVC(node)
	require.NotNil(t, pvc)
	assert.Equal(t, "valkey-mynode-data", pvc.Name)
	assert.Equal(t, "test-ns", pvc.Namespace)
	assert.Equal(t, resource.MustParse("10Gi"), pvc.Spec.Resources.Requests[corev1.ResourceStorage])
	require.NotNil(t, pvc.Spec.StorageClassName)
	assert.Equal(t, "gp3", *pvc.Spec.StorageClassName)
	require.Len(t, pvc.Spec.AccessModes, 1)
	assert.Equal(t, corev1.ReadWriteOnce, pvc.Spec.AccessModes[0])
}

func TestBuildValkeyNodePodTemplateSpec_WithExporter(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Exporter = valkeyv1.ExporterSpec{
		Enabled: new(true),
	}
	lbls := valkeyNodeLabels(node)
	pts, err := buildValkeyNodePodTemplateSpec(node, lbls)
	require.NoError(t, err)

	require.Len(t, pts.Spec.Containers, 2, "should have 2 containers when exporter is enabled")
	assert.Equal(t, "server", pts.Spec.Containers[0].Name)
	assert.Equal(t, "metrics-exporter", pts.Spec.Containers[1].Name)

	// Verify default exporter image
	assert.Equal(t, DefaultExporterImage, pts.Spec.Containers[1].Image)

	// Verify exporter port
	require.Len(t, pts.Spec.Containers[1].Ports, 1)
	assert.Equal(t, "metrics", pts.Spec.Containers[1].Ports[0].Name)
	assert.Equal(t, int32(DefaultExporterPort), pts.Spec.Containers[1].Ports[0].ContainerPort)

	// Verify exporter probes
	require.NotNil(t, pts.Spec.Containers[1].LivenessProbe)
	require.NotNil(t, pts.Spec.Containers[1].ReadinessProbe)
}

func TestBuildValkeyNodePodTemplateSpec_WithExporterCustomImage(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Exporter = valkeyv1.ExporterSpec{
		Enabled: new(true),
		Image:   new("my-exporter:v2.0.0"),
	}
	lbls := valkeyNodeLabels(node)
	pts, err := buildValkeyNodePodTemplateSpec(node, lbls)
	require.NoError(t, err)

	require.Len(t, pts.Spec.Containers, 2)
	assert.Equal(t, "my-exporter:v2.0.0", pts.Spec.Containers[1].Image)
}

// A ValkeyNode runs the sidecar only on an explicit enabled: true. The default
// is resolved at the cluster level; a standalone node must not gain a sidecar
// whose _exporter credentials nothing provisions.
func TestBuildValkeyNodePodTemplateSpec_ExporterUnsetOmitsSidecar(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Exporter = valkeyv1.ExporterSpec{}
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	require.Len(t, pts.Spec.Containers, 1)
	assert.Equal(t, "server", pts.Spec.Containers[0].Name)
}

func TestBuildValkeyNodePodTemplateSpec_Scheduling(t *testing.T) {
	nodeSelector := map[string]string{
		"disktype": "ssd",
		"region":   "us-east-1",
	}
	affinity := &corev1.Affinity{
		PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
				{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app.kubernetes.io/instance": "mynode",
						},
					},
					TopologyKey: "kubernetes.io/hostname",
				},
			},
		},
	}
	tolerations := []corev1.Toleration{
		{
			Key:      "dedicated",
			Operator: corev1.TolerationOpEqual,
			Value:    "valkey",
			Effect:   corev1.TaintEffectNoSchedule,
		},
	}

	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.NodeSelector = nodeSelector
	node.Spec.Affinity = affinity
	node.Spec.Tolerations = tolerations
	node.Spec.PriorityClassName = "high-priority"

	lbls := valkeyNodeLabels(node)
	pts, err := buildValkeyNodePodTemplateSpec(node, lbls)
	require.NoError(t, err)

	assert.Equal(t, nodeSelector, pts.Spec.NodeSelector, "node selector should pass through")
	assert.Equal(t, affinity, pts.Spec.Affinity, "affinity should pass through")
	assert.Equal(t, tolerations, pts.Spec.Tolerations, "tolerations should pass through")
	assert.Equal(t, "high-priority", pts.Spec.PriorityClassName, "priorityClassName should pass through")
}

func TestBuildValkeyNodePodTemplateSpec_PriorityClassNameDefaultsEmpty(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")

	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	assert.Empty(t, pts.Spec.PriorityClassName, "priorityClassName should be unset by default")
}

func TestBuildValkeyNodePodTemplateSpec_TopologySpreadConstraintsVerbatim(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Labels = map[string]string{LabelCluster: "mycluster", LabelShardIndex: "2"}
	node.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{
		{
			MaxSkew:           1,
			TopologyKey:       "kubernetes.io/hostname",
			WhenUnsatisfiable: corev1.DoNotSchedule,
			LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"app": "custom"}},
		},
	}

	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	// Rendered exactly as authored: no cluster or shard-index injection.
	assert.Equal(t, node.Spec.TopologySpreadConstraints, pts.Spec.TopologySpreadConstraints,
		"user TopologySpreadConstraints must pass through verbatim")
}

func TestBuildValkeyNodePodTemplateSpec_Resources(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}

	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Resources = resources

	lbls := valkeyNodeLabels(node)
	pts, err := buildValkeyNodePodTemplateSpec(node, lbls)
	require.NoError(t, err)

	require.Len(t, pts.Spec.Containers, 1)
	assert.Equal(t, resources, pts.Spec.Containers[0].Resources, "resource requirements should pass through")
}

func TestRenderPinnedConfig_WithPersistence(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Persistence = &valkeyv1.PersistenceSpec{Size: resource.MustParse("5Gi")}

	conf := renderPinnedConfig(node)
	assert.Contains(t, conf, "dir /data")
	assert.Contains(t, conf, "cluster-config-file /data/nodes.conf")
}

func TestRenderPinnedConfig_WithManagedConfig(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Persistence = &valkeyv1.PersistenceSpec{Size: resource.MustParse("5Gi")}
	node.Spec.UsersACLSecretName = "mynode-users"
	node.Spec.TLS = &valkeyv1.NodeTLSSpec{
		Certificates: valkeyv1.NodeTLSCertificates{
			Server: valkeyv1.NodeCertificateRef{SecretName: "tls-secret"},
		},
	}

	conf := renderPinnedConfig(node)
	assert.Contains(t, conf, "aclfile /config/users/users.acl")
	assert.Contains(t, conf, "dir /data")
	assert.Contains(t, conf, "cluster-config-file /data/nodes.conf")
	assert.Contains(t, conf, "tls-port 6379")
	assert.Contains(t, conf, "port 0")
}

func TestRenderPinnedConfig_WithClientCertAuth(t *testing.T) {
	for _, tc := range []struct {
		name            string
		authClients     valkeyv1.TLSAuthClients
		authClientsUser valkeyv1.TLSAuthClientsUser
		image           string
		want            []string
		notWant         []string
	}{
		{
			name:            "required with CN mapping",
			authClients:     valkeyv1.TLSAuthClientsRequired,
			authClientsUser: valkeyv1.TLSAuthClientsUserCN,
			want:            []string{"tls-auth-clients yes", "tls-auth-clients-user CN"},
		},
		{
			name:            "required with URI mapping",
			authClients:     valkeyv1.TLSAuthClientsRequired,
			authClientsUser: valkeyv1.TLSAuthClientsUserURI,
			image:           "valkey/valkey:9.1.0",
			want:            []string{"tls-auth-clients yes", "tls-auth-clients-user URI"},
		},
		{
			name:            "disabled drops client certificate processing",
			authClients:     valkeyv1.TLSAuthClientsDisabled,
			authClientsUser: valkeyv1.TLSAuthClientsUserDisabled,
			want:            []string{"tls-auth-clients no"},
			notWant:         []string{"tls-auth-clients-user"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := newTestValkeyNode("mynode", "test-ns")
			if tc.image != "" {
				node.Spec.Image = tc.image
			}
			node.Spec.TLS = &valkeyv1.NodeTLSSpec{
				Certificates: valkeyv1.NodeTLSCertificates{
					Server: valkeyv1.NodeCertificateRef{SecretName: "tls-secret"},
				},
				ClientAuth: &valkeyv1.NodeTLSClientAuthSpec{
					Mode:            tc.authClients,
					CertificateUser: tc.authClientsUser,
				},
			}

			conf := renderPinnedConfig(node)
			for _, want := range tc.want {
				assert.Contains(t, conf, want)
			}
			for _, notWant := range tc.notWant {
				assert.NotContains(t, conf, notWant)
			}
		})
	}
}

func TestBuildValkeyNodePodTemplateSpec_ConfigMapNames(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns") // SharedConfigMapName = "valkey-config"
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)
	assert.Equal(t, "valkey-config", pts.Spec.Volumes[0].ConfigMap.Name)
	assert.Equal(t, nodeConfigMapName("mynode"), pts.Spec.Volumes[1].ConfigMap.Name)
}

func TestBuildValkeyNodePodTemplateSpec_WithPersistence(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Persistence = &valkeyv1.PersistenceSpec{Size: resource.MustParse("5Gi")}

	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	require.Len(t, pts.Spec.Volumes, 4)
	var dataVol *corev1.Volume
	for i := range pts.Spec.Volumes {
		if pts.Spec.Volumes[i].Name == dataVolumeName {
			dataVol = &pts.Spec.Volumes[i]
		}
	}
	require.NotNil(t, dataVol, "data volume must be present")
	require.NotNil(t, dataVol.PersistentVolumeClaim, "with persistence the data volume must be a PVC")
	require.Nil(t, dataVol.EmptyDir, "with persistence the data volume must not be an emptyDir")
	assert.Equal(t, "valkey-mynode-data", dataVol.PersistentVolumeClaim.ClaimName)

	server := pts.Spec.Containers[0]
	require.Len(t, server.VolumeMounts, 4)
	var dataMount *corev1.VolumeMount
	for i := range server.VolumeMounts {
		if server.VolumeMounts[i].Name == dataVolumeName {
			dataMount = &server.VolumeMounts[i]
		}
	}
	require.NotNil(t, dataMount, "server container must mount /data")
	assert.Equal(t, dataMountPath, dataMount.MountPath)
}

// clusterMember labels the node as buildClusterValkeyNode does.
func clusterMember(node *valkeyv1.ValkeyNode) *valkeyv1.ValkeyNode {
	node.Labels = map[string]string{LabelCluster: "c", LabelShardIndex: "0", LabelNodeIndex: "0"}
	return node
}

func TestBuildContainersDef_ClusterNodeWithoutPersistenceStartsThroughPrimaryHandoffScript(t *testing.T) {
	node := clusterMember(newTestValkeyNode("mynode", "test-ns"))
	containers, err := buildContainersDef(node)
	require.NoError(t, err)
	require.Len(t, containers, 1)
	assert.Equal(t, []string{shellPath, "-c", replicationAuthShell(true), "valkey-server", "/config/valkey.conf",
		"--cluster-announce-ip", "$(POD_IP)",
		"--primaryuser", replicationUser}, containers[0].Command)
	// The startup probe allows for the replica hand-off wait of up to 300s.
	assert.Equal(t, int32(80), containers[0].StartupProbe.FailureThreshold)
}

func TestStartupFailureThreshold(t *testing.T) {
	// A cluster-node-timeout in the config must not change the probe, since
	// that would roll the pod on a change of the value.
	node := clusterMember(newTestValkeyNode("mynode", "test-ns"))
	node.Spec.Config = map[string]string{"cluster-node-timeout": "200000"}
	containers, err := buildContainersDef(node)
	require.NoError(t, err)
	assert.Equal(t, int32(80), containers[0].StartupProbe.FailureThreshold)
	node.Spec.Persistence = &valkeyv1.PersistenceSpec{Size: resource.MustParse("5Gi")}
	containers, err = buildContainersDef(node)
	require.NoError(t, err)
	assert.Equal(t, int32(20), containers[0].StartupProbe.FailureThreshold)
}

func TestBuildContainersDef_PersistentClusterNodeSkipsPrimaryHandoffScript(t *testing.T) {
	node := clusterMember(newTestValkeyNode("mynode", "test-ns"))
	node.Spec.Persistence = &valkeyv1.PersistenceSpec{Size: resource.MustParse("5Gi")}
	containers, err := buildContainersDef(node)
	require.NoError(t, err)
	require.Len(t, containers, 1)
	assert.Equal(t, []string{shellPath, "-c", replicationAuthShell(false), "valkey-server", "/config/valkey.conf",
		"--cluster-announce-ip", "$(POD_IP)",
		"--primaryuser", replicationUser}, containers[0].Command)
	assert.Equal(t, int32(20), containers[0].StartupProbe.FailureThreshold)
}

func TestBuildValkeyNodePodTemplateSpec_InitialSyncGate(t *testing.T) {
	member := clusterMember(newTestValkeyNode("mynode", "test-ns"))
	pts, err := buildValkeyNodePodTemplateSpec(member, valkeyNodeLabels(member))
	require.NoError(t, err)
	assert.Equal(t, []corev1.PodReadinessGate{{ConditionType: initialSyncGate}}, pts.Spec.ReadinessGates)

	// A standalone ValkeyNode has no cluster controller to set the gate, even
	// when it carries the cluster label.
	standalone := newTestValkeyNode("mynode", "test-ns")
	standalone.Labels = map[string]string{LabelCluster: "mynode"}
	pts, err = buildValkeyNodePodTemplateSpec(standalone, valkeyNodeLabels(standalone))
	require.NoError(t, err)
	assert.Empty(t, pts.Spec.ReadinessGates)
}

func TestBuildContainersDef_DefaultImage(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Image = ""
	containers, err := buildContainersDef(node)
	require.NoError(t, err)
	require.Len(t, containers, 1)
	assert.Equal(t, DefaultImage, containers[0].Image)
}

func TestMergePatchContainers(t *testing.T) {
	t.Run("patch overrides image of existing container", func(t *testing.T) {
		base := []corev1.Container{{Name: "server", Image: "old:1.0"}}
		patches := []corev1.Container{{Name: "server", Image: "new:2.0"}}
		out, err := mergePatchContainers(base, patches)
		require.NoError(t, err)
		require.Len(t, out, 1)
		assert.Equal(t, "new:2.0", out[0].Image)
	})

	t.Run("unknown patch container is appended", func(t *testing.T) {
		base := []corev1.Container{{Name: "server", Image: "img:1.0"}}
		patches := []corev1.Container{{Name: "sidecar", Image: "side:1.0"}}
		out, err := mergePatchContainers(base, patches)
		require.NoError(t, err)
		require.Len(t, out, 2)
		assert.Equal(t, "server", out[0].Name)
		assert.Equal(t, "sidecar", out[1].Name)
	})

	t.Run("nil patches returns base unchanged", func(t *testing.T) {
		base := []corev1.Container{{Name: "server", Image: "img:1.0"}}
		out, err := mergePatchContainers(base, nil)
		require.NoError(t, err)
		require.Len(t, out, 1)
		assert.Equal(t, "server", out[0].Name)
	})

	t.Run("patch env var replaces the base one of the same name", func(t *testing.T) {
		secretRef := func(name, key string) *corev1.EnvVarSource {
			return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key}}
		}
		baseEnv := []corev1.EnvVar{
			{Name: "KEEP", Value: "1"},
			{Name: "VALKEYCLI_USER", Value: "_operator"},
			{Name: "VALKEYCLI_AUTH", ValueFrom: secretRef("system", "_operator")},
		}
		base := []corev1.Container{{Name: "server", Env: baseEnv}}
		patches := []corev1.Container{{Name: "server", Env: []corev1.EnvVar{
			{Name: "VALKEYCLI_USER", ValueFrom: secretRef("users", "name")},
			{Name: "VALKEYCLI_AUTH", Value: "literal"},
		}}}
		out, err := mergePatchContainers(base, patches)
		require.NoError(t, err)
		require.Len(t, out, 1)
		assert.ElementsMatch(t, []corev1.EnvVar{
			{Name: "KEEP", Value: "1"},
			{Name: "VALKEYCLI_USER", ValueFrom: secretRef("users", "name")},
			{Name: "VALKEYCLI_AUTH", Value: "literal"},
		}, out[0].Env)
		assert.Len(t, base[0].Env, 3, "base env must not be modified")
		assert.Equal(t, baseEnv[1], corev1.EnvVar{Name: "VALKEYCLI_USER", Value: "_operator"})
	})
}

func TestBuildContainersDef_WithContainerPatches(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Containers = []corev1.Container{
		{Name: "server", Image: "custom-valkey:latest"},
		{Name: "extra", Image: "busybox:latest"},
	}
	containers, err := buildContainersDef(node)
	require.NoError(t, err)

	require.Len(t, containers, 2)
	assert.Equal(t, "server", containers[0].Name)
	assert.Equal(t, "custom-valkey:latest", containers[0].Image)
	assert.Equal(t, "extra", containers[1].Name)
}

func TestBuildValkeyNodePodTemplateSpec_WithContainerPatches(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.Containers = []corev1.Container{
		{Name: "metrics-exporter", Image: "custom-exporter:v2.0"},
	}
	node.Spec.Exporter = valkeyv1.ExporterSpec{Enabled: new(true)}
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	require.Len(t, pts.Spec.Containers, 2)
	var exporterContainer *corev1.Container
	for i := range pts.Spec.Containers {
		if pts.Spec.Containers[i].Name == "metrics-exporter" {
			exporterContainer = &pts.Spec.Containers[i]
		}
	}
	require.NotNil(t, exporterContainer, "metrics-exporter container should exist")
	assert.Equal(t, "custom-exporter:v2.0", exporterContainer.Image)
}

func TestParseValkeyRole(t *testing.T) {
	tests := []struct {
		name     string
		info     string
		expected string
	}{
		{
			name:     "master maps to primary",
			info:     "# Replication\r\nrole:master\r\nconnected_slaves:0\r\n",
			expected: RolePrimary,
		},
		{
			name:     "slave maps to replica",
			info:     "# Replication\r\nrole:slave\r\nmaster_host:10.0.0.1\r\n",
			expected: RoleReplica,
		},
		{
			name:     "unknown role returns empty",
			info:     "# Replication\r\nrole:sentinel\r\n",
			expected: "",
		},
		{
			name:     "missing role returns empty",
			info:     "# Replication\r\nconnected_slaves:0\r\n",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, parseValkeyRole(tt.info))
		})
	}
}

func TestParseClusterEnabled(t *testing.T) {
	tests := []struct {
		name     string
		info     string
		expected bool
	}{
		{"enabled", "# Cluster\r\ncluster_enabled:1\r\n", true},
		{"disabled", "# Cluster\r\ncluster_enabled:0\r\n", false},
		{"absent", "# Replication\r\nrole:master\r\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, parseClusterEnabled(tt.info))
		})
	}
}

func TestParseClusterNodesRole(t *testing.T) {
	tests := []struct {
		name         string
		clusterNodes string
		expected     string
		expectedID   string
	}{
		{
			// A real primary owns a slot range.
			name:         "myself master owning slots is primary",
			clusterNodes: "76dcce4b40c3114323dd077db7aa98151222b9a0 10.244.1.3:6379@16379 myself,master - 0 0 1 connected 5462-10922\n",
			expected:     RolePrimary,
			expectedID:   "76dcce4b40c3114323dd077db7aa98151222b9a0",
		},
		{
			// Regression (issue #261 follow-up): a just-restarted replica reports
			// myself,master for a few seconds before re-establishing replication,
			// but owns no slots — it must still resolve to replica.
			name:         "myself master owning no slots is replica (restart transient)",
			clusterNodes: "37349cd33fe18465f36b46f09e392f6bb90688e1 10.244.2.6:6379@16379 myself,master - 0 0 1 connected\n",
			expected:     RoleReplica,
			expectedID:   "37349cd33fe18465f36b46f09e392f6bb90688e1",
		},
		{
			// Scale-out: a new shard's primary has joined the cluster but has no
			// slots yet. Indistinguishable from the restart transient above, so it
			// resolves to replica — documented behaviour, not an oversight.
			name:         "myself master before slot assignment is replica (scale-out)",
			clusterNodes: "76dcce4b40c3114323dd077db7aa98151222b9a0 10.244.1.3:6379@16379 myself,master - 0 0 0 connected\n",
			expected:     RoleReplica,
			expectedID:   "76dcce4b40c3114323dd077db7aa98151222b9a0",
		},
		{
			// ...and flips to primary as soon as CLUSTER ADDSLOTSRANGE lands, even
			// for a single slot.
			name:         "myself master becomes primary once it owns a slot",
			clusterNodes: "76dcce4b40c3114323dd077db7aa98151222b9a0 10.244.1.3:6379@16379 myself,master - 0 0 1 connected 0\n",
			expected:     RolePrimary,
			expectedID:   "76dcce4b40c3114323dd077db7aa98151222b9a0",
		},
		{
			name:         "myself slave is replica",
			clusterNodes: "37349cd33fe18465f36b46f09e392f6bb90688e1 10.244.2.6:6379@16379 myself,slave 76dcce4b40c3114323dd077db7aa98151222b9a0 0 0 1 connected\n",
			expected:     RoleReplica,
			expectedID:   "37349cd33fe18465f36b46f09e392f6bb90688e1",
		},
		{
			name: "picks the myself line among peers",
			clusterNodes: "76dcce4b40c3114323dd077db7aa98151222b9a0 10.244.1.3:6379@16379 master - 0 0 1 connected 5462-10922\n" +
				"37349cd33fe18465f36b46f09e392f6bb90688e1 10.244.2.6:6379@16379 myself,slave 76dcce4b40c3114323dd077db7aa98151222b9a0 0 0 1 connected\n",
			expected:   RoleReplica,
			expectedID: "37349cd33fe18465f36b46f09e392f6bb90688e1",
		},
		{
			// A master mid-reshard holds only a migration marker, no owned
			// range. HasSlotAssignment counts the marker, so it stays primary
			// and matches what GetClusterState reports.
			name:         "myself master holding only a migration marker is primary",
			clusterNodes: "76dcce4b40c3114323dd077db7aa98151222b9a0 10.244.1.3:6379@16379 myself,master - 0 0 1 connected [5461-<-37349cd33fe18465f36b46f09e392f6bb90688e1]\n",
			expected:     RolePrimary,
			expectedID:   "76dcce4b40c3114323dd077db7aa98151222b9a0",
		},
		{
			name:         "verbatim string prefix on a myself first line",
			clusterNodes: "txt:76dcce4b40c3114323dd077db7aa98151222b9a0 10.244.1.3:6379@16379 myself,master - 0 0 1 connected 0-5461\n",
			expected:     RolePrimary,
			expectedID:   "76dcce4b40c3114323dd077db7aa98151222b9a0",
		},
		{
			name:         "no myself line returns empty",
			clusterNodes: "76dcce4b40c3114323dd077db7aa98151222b9a0 10.244.1.3:6379@16379 master - 0 0 1 connected 5462-10922\n",
			expected:     "",
			expectedID:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			role, id := parseClusterNodesRole(tt.clusterNodes)
			assert.Equal(t, tt.expected, role)
			assert.Equal(t, tt.expectedID, id)
		})
	}
}

func TestBuildExporterContainer(t *testing.T) {
	t.Run("default image", func(t *testing.T) {
		exporter := valkeyv1.ExporterSpec{Enabled: new(true)}
		c := generateMetricsExporterContainerDef(exporter, "", nil)
		assert.Equal(t, DefaultExporterImage, c.Image)
		assert.Equal(t, "metrics-exporter", c.Name)
	})

	t.Run("custom image", func(t *testing.T) {
		exporter := valkeyv1.ExporterSpec{Enabled: new(true), Image: new("custom:1.0")}
		c := generateMetricsExporterContainerDef(exporter, "", nil)
		assert.Equal(t, "custom:1.0", c.Image)
	})

	t.Run("custom resources", func(t *testing.T) {
		resources := corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("100m"),
			},
		}
		exporter := valkeyv1.ExporterSpec{Enabled: new(true), Resources: resources}
		c := generateMetricsExporterContainerDef(exporter, "", nil)
		assert.Equal(t, resources, c.Resources)
	})

	t.Run("env contains valkey addr", func(t *testing.T) {
		exporter := valkeyv1.ExporterSpec{Enabled: new(true)}
		c := generateMetricsExporterContainerDef(exporter, "", nil)
		redisAddr := getEnvVar(t, c.Env, "REDIS_ADDR")
		assert.Equal(t, "valkey://localhost:6379", redisAddr.Value)
		assert.Empty(t, c.Args)
		assert.Empty(t, c.VolumeMounts)
	})

	t.Run("disables the scrape endpoint", func(t *testing.T) {
		exporter := valkeyv1.ExporterSpec{Enabled: new(true)}
		c := generateMetricsExporterContainerDef(exporter, "", nil)
		disable := getEnvVar(t, c.Env, "REDIS_EXPORTER_DISABLE_SCRAPE_ENDPOINT")
		assert.Equal(t, "true", disable.Value)
		assert.Empty(t, c.Args)
	})

	t.Run("env contains valkeys addr with tls", func(t *testing.T) {
		exporter := valkeyv1.ExporterSpec{Enabled: new(true)}
		tlsSpec := &valkeyv1.NodeTLSSpec{
			Certificates: valkeyv1.NodeTLSCertificates{
				Server: valkeyv1.NodeCertificateRef{SecretName: "my-tls-secret"},
			},
		}

		c := generateMetricsExporterContainerDef(exporter, "mycluster", tlsSpec)
		redisAddr := getEnvVar(t, c.Env, "REDIS_ADDR")
		assert.Equal(t, "valkeys://localhost:6379", redisAddr.Value)
		tlsCaCertFile := getEnvVar(t, c.Env, "REDIS_EXPORTER_TLS_CA_CERT_FILE")
		assert.Equal(t, fmt.Sprintf("%s/%s", tlsCertMountPath, tlsSecretKeyCA), tlsCaCertFile.Value)
		assert.False(t, hasEnvVar(c.Env, "REDIS_EXPORTER_TLS_SERVER_NAME"))
		assert.Len(t, c.VolumeMounts, 1)
		assert.Equal(t, tlsVolumeName, c.VolumeMounts[0].Name)
		assert.Equal(t, tlsCertMountPath, c.VolumeMounts[0].MountPath)
	})

	t.Run("presents a client certificate when client auth is required", func(t *testing.T) {
		exporter := valkeyv1.ExporterSpec{Enabled: new(true)}
		tlsSpec := &valkeyv1.NodeTLSSpec{
			Certificates: valkeyv1.NodeTLSCertificates{
				Server: valkeyv1.NodeCertificateRef{SecretName: "my-tls-secret"},
			},
			ClientAuth: &valkeyv1.NodeTLSClientAuthSpec{Mode: valkeyv1.TLSAuthClientsRequired},
		}

		c := generateMetricsExporterContainerDef(exporter, "mycluster", tlsSpec)
		assert.Equal(t, tlsCertMountPath+"/"+tlsSecretKeyCert,
			getEnvVar(t, c.Env, "REDIS_EXPORTER_TLS_CLIENT_CERT_FILE").Value)
		assert.Equal(t, tlsCertMountPath+"/"+tlsSecretKeyKey,
			getEnvVar(t, c.Env, "REDIS_EXPORTER_TLS_CLIENT_KEY_FILE").Value)
	})

	t.Run("env contains tls server name when set", func(t *testing.T) {
		exporter := valkeyv1.ExporterSpec{Enabled: new(true)}
		tlsSpec := &valkeyv1.NodeTLSSpec{
			ServerName: "custom.example",
			Certificates: valkeyv1.NodeTLSCertificates{
				Server: valkeyv1.NodeCertificateRef{SecretName: "my-tls-secret"},
			},
		}

		c := generateMetricsExporterContainerDef(exporter, "mycluster", tlsSpec)
		assert.Equal(t, "custom.example", getEnvVar(t, c.Env, "REDIS_EXPORTER_TLS_SERVER_NAME").Value)
	})

	t.Run("args set from spec", func(t *testing.T) {
		exporter := valkeyv1.ExporterSpec{Enabled: new(true), Args: []string{"-append-instance-role-label"}}
		c := generateMetricsExporterContainerDef(exporter, "", nil)
		assert.Equal(t, []string{"-append-instance-role-label"}, c.Args)
	})

	t.Run("security context passthrough", func(t *testing.T) {
		sc := &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false),
			ReadOnlyRootFilesystem:   new(true),
			RunAsNonRoot:             new(true),
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
			},
		}
		exporter := valkeyv1.ExporterSpec{Enabled: new(true), SecurityContext: sc}
		c := generateMetricsExporterContainerDef(exporter, "", nil)
		assert.Equal(t, sc, c.SecurityContext, "SecurityContext should pass through verbatim")
	})

	t.Run("nil security context is noop", func(t *testing.T) {
		exporter := valkeyv1.ExporterSpec{Enabled: new(true)}
		c := generateMetricsExporterContainerDef(exporter, "", nil)
		assert.Nil(t, c.SecurityContext, "omitting SecurityContext must leave container SecurityContext nil")
	})
}

func TestValkeyNodeLabels_WithClusterLabels(t *testing.T) {
	node := newTestValkeyNode("mycluster-0-0", "default")
	node.Labels = map[string]string{
		"valkey.io/cluster":     "mycluster",
		"valkey.io/shard-index": "0",
		"valkey.io/node-index":  "0",
	}
	got := valkeyNodeLabels(node)
	assert.Equal(t, "mycluster", got["valkey.io/cluster"])
	assert.Equal(t, "0", got["valkey.io/shard-index"])
	assert.Equal(t, "0", got["valkey.io/node-index"])
}

func TestValkeyNodeLabels_WithoutClusterLabels(t *testing.T) {
	node := newTestValkeyNode("standalone", "default")
	got := valkeyNodeLabels(node)
	_, hasCluster := got["valkey.io/cluster"]
	_, hasShard := got["valkey.io/shard-index"]
	_, hasNode := got["valkey.io/node-index"]
	assert.False(t, hasCluster, "should not have cluster label when not set on CR")
	assert.False(t, hasShard, "should not have shard-index label when not set on CR")
	assert.False(t, hasNode, "should not have node-index label when not set on CR")
}

func TestBuildValkeyNodePodTemplateSpec_WithACLSecret(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.UsersACLSecretName = "mynode-internal"
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	// Volumes: scripts, valkey-conf, users-acl, /data emptyDir, init output
	require.Len(t, pts.Spec.Volumes, 5)
	aclVol := pts.Spec.Volumes[2]
	assert.Equal(t, "users-acl", aclVol.Name)
	require.NotNil(t, aclVol.Secret)
	assert.Equal(t, "mynode-internal", aclVol.Secret.SecretName)
	assert.Equal(t, dataVolumeName, pts.Spec.Volumes[3].Name)
	require.NotNil(t, pts.Spec.Volumes[3].EmptyDir)

	// VolumeMounts on the server container (always Containers[0]):
	// scripts, valkey-conf, /data, init output, users-acl
	c := pts.Spec.Containers[0]
	require.Len(t, c.VolumeMounts, 5)
	assert.Equal(t, dataVolumeName, c.VolumeMounts[2].Name)
	aclMount := c.VolumeMounts[4]
	assert.Equal(t, "users-acl", aclMount.Name)
	assert.Equal(t, "/config/users", aclMount.MountPath)
	assert.True(t, aclMount.ReadOnly)
}

func TestBuildValkeyNodePodTemplateSpec_WithoutACLSecret(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	// UsersACLSecretName is intentionally empty
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	require.Len(t, pts.Spec.Volumes, 4, "scripts, valkey-conf, /data emptyDir, init output")
	require.Len(t, pts.Spec.Containers[0].VolumeMounts, 4, "scripts, valkey-conf, /data, init output")
}

func TestLivenessCheckScript(t *testing.T) {
	scriptPath := filepath.Join("scripts", "liveness-check.sh")

	tests := []struct {
		name     string
		response string
		wantErr  bool
	}{
		{name: "pong", response: "PONG", wantErr: false},
		{name: "loading", response: "LOADING 123", wantErr: false},
		{name: "masterdown", response: "MASTERDOWN Link with MASTER is down", wantErr: false},
		{name: "noauth", response: "NOAUTH Authentication required.", wantErr: false},
		{name: "error", response: "ERR something bad", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := runProbeScript(t, scriptPath, test.response); (err != nil) != test.wantErr {
				t.Fatalf("unexpected result: err=%v wantErr=%v", err, test.wantErr)
			}
		})
	}
}

func TestReadinessCheckScript(t *testing.T) {
	scriptPath := filepath.Join("scripts", "readiness-check.sh")

	tests := []struct {
		name     string
		response string
		wantErr  bool
	}{
		{name: "pong", response: "PONG", wantErr: false},
		{name: "loading", response: "LOADING 123", wantErr: true},
		{name: "masterdown", response: "MASTERDOWN Link with MASTER is down", wantErr: true},
		{name: "error", response: "ERR something bad", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := runProbeScript(t, scriptPath, test.response); (err != nil) != test.wantErr {
				t.Fatalf("unexpected result: err=%v wantErr=%v", err, test.wantErr)
			}
		})
	}
}

func TestBuildClusterValkeyNode_PropagatesSpecFields(t *testing.T) {
	storageClassName := "gp3"
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec: valkeyv1.ValkeyClusterSpec{
			Shards:           3,
			ReplicasPerShard: new(int32(1)),
			Image:            new("valkey/valkey:9.1.0"),
			WorkloadType:     new(valkeyv1.WorkloadTypeStatefulSet),
			Persistence: &valkeyv1.PersistenceSpec{
				Size:             resource.MustParse("10Gi"),
				StorageClassName: &storageClassName,
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("512Mi"),
					corev1.ResourceCPU:    resource.MustParse("250m"),
				},
			},
			Scheduling: &valkeyv1.SchedulingSpec{
				NodeSelector: map[string]string{"zone": "us-east-1a"},
				Affinity: &corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{
								{MatchExpressions: []corev1.NodeSelectorRequirement{
									{Key: "disktype", Operator: corev1.NodeSelectorOpIn, Values: []string{"ssd"}},
								}},
							},
						},
					},
				},
				Tolerations: []corev1.Toleration{
					{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "valkey", Effect: corev1.TaintEffectNoSchedule},
				},
				TopologySpreadConstraints: []corev1.TopologySpreadConstraint{
					{
						MaxSkew:           1,
						TopologyKey:       "kubernetes.io/hostname",
						WhenUnsatisfiable: corev1.DoNotSchedule,
					},
				},
				PriorityClassName: new("high-priority"),
			},
			Exporter: &valkeyv1.ExporterSpec{Enabled: new(true)},
			Containers: []corev1.Container{
				{Name: "sidecar", Image: "sidecar:latest"},
			},
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registrycredential"}},
		},
	}

	node := buildClusterValkeyNode(cluster, 1, 0)

	assert.Equal(t, ptr.Deref(cluster.Spec.Image, ""), node.Spec.Image, "Image must be propagated")
	assert.Equal(t, cluster.Spec.ImagePullSecrets, node.Spec.ImagePullSecrets, "ImagePullSecrets must be propagated")
	assert.Equal(t, ptr.Deref(cluster.Spec.WorkloadType, ""), node.Spec.WorkloadType, "WorkloadType must be propagated")
	assert.Equal(t, cluster.Spec.Persistence, node.Spec.Persistence, "Persistence must be propagated")
	assert.Equal(t, cluster.Spec.Resources, node.Spec.Resources, "Resources must be propagated")
	assert.Equal(t, cluster.Spec.Scheduling.NodeSelector, node.Spec.NodeSelector, "NodeSelector must be propagated")
	assert.Equal(t, cluster.Spec.Scheduling.Affinity, node.Spec.Affinity, "Affinity must be propagated")
	assert.Equal(t, cluster.Spec.Scheduling.Tolerations, node.Spec.Tolerations, "Tolerations must be propagated")
	assert.Equal(t, cluster.Spec.Scheduling.TopologySpreadConstraints, node.Spec.TopologySpreadConstraints, "TopologySpreadConstraints must be propagated")
	assert.Equal(t, ptr.Deref(cluster.Spec.Scheduling.PriorityClassName, ""), node.Spec.PriorityClassName, "PriorityClassName must be propagated")
	assert.Equal(t, *cluster.Spec.Exporter, node.Spec.Exporter, "Exporter must be propagated")
	assert.Equal(t, cluster.Spec.Containers, node.Spec.Containers, "Containers must be propagated")
	assert.Equal(t, GetSharedConfigMapName(cluster.Name), node.Spec.SharedConfigMapName, "SharedConfigMapName must match configmap name")
	assert.Equal(t, getInternalSecretName(cluster.Name), node.Spec.UsersACLSecretName, "UsersACLSecretName must match internal secret name")
}

func TestBuildClusterValkeyNode_NodeSpreadDefaultsRenderNothing(t *testing.T) {
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec:       valkeyv1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(1))},
	}

	node := buildClusterValkeyNode(cluster, 1, 0)
	// All spreads default Disabled → no curated primitives, and nothing set that
	// would re-render an existing cluster's pods on upgrade.
	assert.Nil(t, node.Spec.Affinity, "no scheduling config → no affinity")
	assert.Empty(t, node.Spec.TopologySpreadConstraints, "no scheduling config → no TSCs")
}

func TestBuildClusterValkeyNode_RendersExplicitNodeSpread(t *testing.T) {
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec: valkeyv1.ValkeyClusterSpec{
			Shards: 3, ReplicasPerShard: new(int32(1)),
			Scheduling: &valkeyv1.SchedulingSpec{Node: &valkeyv1.NodeScheduling{Spread: &valkeyv1.NodeSpread{
				Shard:     &valkeyv1.SpreadConstraint{Mode: new(valkeyv1.SpreadRequired)},
				Primaries: &valkeyv1.SpreadConstraint{Mode: new(valkeyv1.SpreadPreferred)},
			}}},
		},
	}

	// node-index 0 (a primary): shard anti-affinity (Required) + primaries TSC.
	primary := buildClusterValkeyNode(cluster, 1, 0)
	require.NotNil(t, primary.Spec.Affinity)
	require.Len(t, primary.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 1,
		"explicit shards Required → hard anti-affinity")
	require.Len(t, primary.Spec.TopologySpreadConstraints, 1, "primaries TSC on node-index 0")
	assert.Equal(t, "0", primary.Spec.TopologySpreadConstraints[0].LabelSelector.MatchLabels[LabelNodeIndex])

	// node-index 1 (a replica): shard anti-affinity, no primaries TSC.
	replica := buildClusterValkeyNode(cluster, 1, 1)
	require.Len(t, replica.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 1)
	assert.Empty(t, replica.Spec.TopologySpreadConstraints, "replicas carry no primaries TSC")
}

func TestBuildClusterValkeyNode_MergesCurationWithPassthrough(t *testing.T) {
	userTSC := corev1.TopologySpreadConstraint{
		MaxSkew: 1, TopologyKey: "topology.kubernetes.io/zone", WhenUnsatisfiable: corev1.ScheduleAnyway,
	}
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec: valkeyv1.ValkeyClusterSpec{
			Shards: 1, ReplicasPerShard: new(int32(0)),
			Scheduling: &valkeyv1.SchedulingSpec{
				Affinity:                  &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{}},
				TopologySpreadConstraints: []corev1.TopologySpreadConstraint{userTSC},
				Node: &valkeyv1.NodeScheduling{Spread: &valkeyv1.NodeSpread{
					Shard:     &valkeyv1.SpreadConstraint{Mode: new(valkeyv1.SpreadRequired)},
					Primaries: &valkeyv1.SpreadConstraint{Mode: new(valkeyv1.SpreadPreferred)},
				}},
			},
		},
	}

	node := buildClusterValkeyNode(cluster, 0, 0)
	// user NodeAffinity retained, shard anti-affinity added at Required strength.
	assert.NotNil(t, node.Spec.Affinity.NodeAffinity)
	assert.Len(t, node.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 1)
	// passthrough TSC first, curated primaries TSC appended after it.
	require.Len(t, node.Spec.TopologySpreadConstraints, 2)
	assert.Equal(t, "topology.kubernetes.io/zone", node.Spec.TopologySpreadConstraints[0].TopologyKey, "passthrough first")
	assert.Equal(t, "kubernetes.io/hostname", node.Spec.TopologySpreadConstraints[1].TopologyKey, "curated appended")
}

func TestBuildClusterValkeyNode_RendersExplicitZoneSpread(t *testing.T) {
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec: valkeyv1.ValkeyClusterSpec{
			Shards: 3, ReplicasPerShard: new(int32(1)),
			Scheduling: &valkeyv1.SchedulingSpec{Zone: &valkeyv1.ZoneScheduling{Spread: &valkeyv1.ZoneSpread{
				Shard:     &valkeyv1.SpreadConstraint{Mode: new(valkeyv1.SpreadRequired)},
				Primaries: &valkeyv1.SpreadConstraint{Mode: new(valkeyv1.SpreadPreferred)},
			}}},
		},
	}

	// node-index 0 (a primary): zone shard TSC + zone primaries TSC, no affinity.
	primary := buildClusterValkeyNode(cluster, 1, 0)
	assert.Nil(t, primary.Spec.Affinity, "zone axis never renders anti-affinity")
	require.Len(t, primary.Spec.TopologySpreadConstraints, 2)
	for _, tsc := range primary.Spec.TopologySpreadConstraints {
		assert.Equal(t, "topology.kubernetes.io/zone", tsc.TopologyKey)
	}
	assert.Equal(t, "1", primary.Spec.TopologySpreadConstraints[0].LabelSelector.MatchLabels[LabelShardIndex], "shard TSC first")
	assert.Equal(t, "0", primary.Spec.TopologySpreadConstraints[1].LabelSelector.MatchLabels[LabelNodeIndex], "primaries TSC second")

	// node-index 1 (a replica): zone shard TSC only.
	replica := buildClusterValkeyNode(cluster, 1, 1)
	require.Len(t, replica.Spec.TopologySpreadConstraints, 1, "replica carries only the shard TSC")
	assert.Equal(t, "1", replica.Spec.TopologySpreadConstraints[0].LabelSelector.MatchLabels[LabelShardIndex])
}

func TestBuildClusterValkeyNode_MergesNodeAndZoneCuration(t *testing.T) {
	userTSC := corev1.TopologySpreadConstraint{
		MaxSkew: 1, TopologyKey: "custom-key", WhenUnsatisfiable: corev1.ScheduleAnyway,
	}
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec: valkeyv1.ValkeyClusterSpec{
			Shards: 1, ReplicasPerShard: new(int32(0)),
			Scheduling: &valkeyv1.SchedulingSpec{
				TopologySpreadConstraints: []corev1.TopologySpreadConstraint{userTSC},
				Node: &valkeyv1.NodeScheduling{Spread: &valkeyv1.NodeSpread{
					Pods: &valkeyv1.SpreadConstraint{Mode: new(valkeyv1.SpreadRequired)},
				}},
				Zone: &valkeyv1.ZoneScheduling{Spread: &valkeyv1.ZoneSpread{
					Pods: &valkeyv1.SpreadConstraint{Mode: new(valkeyv1.SpreadPreferred)},
				}},
			},
		},
	}

	node := buildClusterValkeyNode(cluster, 0, 0)
	// passthrough first, then node curation, then zone curation.
	require.Len(t, node.Spec.TopologySpreadConstraints, 3)
	assert.Equal(t, "custom-key", node.Spec.TopologySpreadConstraints[0].TopologyKey, "passthrough first")
	assert.Equal(t, "kubernetes.io/hostname", node.Spec.TopologySpreadConstraints[1].TopologyKey, "node curation second")
	assert.Equal(t, "topology.kubernetes.io/zone", node.Spec.TopologySpreadConstraints[2].TopologyKey, "zone curation last")
}

func TestBuildValkeyNodePodTemplateSpec_ImagePullSecrets(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "registrycredential"}}
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	assert.Equal(t, node.Spec.ImagePullSecrets, pts.Spec.ImagePullSecrets, "ImagePullSecrets should be set on pod spec")
}

func runProbeScript(t *testing.T, scriptPath, response string) error {
	t.Helper()

	// Stub valkey-cli so the script uses the response we provide.
	binDir := t.TempDir()
	valkeyCli := filepath.Join(binDir, "valkey-cli")
	script := []byte("#!/bin/sh\n" +
		"echo \"${VALKEY_RESPONSE:-PONG}\"\n")
	if err := os.WriteFile(valkeyCli, script, 0o755); err != nil {
		t.Fatalf("write valkey-cli stub: %v", err)
	}

	cmd := exec.Command(scriptPath)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"VALKEY_RESPONSE="+response,
	)
	return cmd.Run()
}

func TestBuildValkeyNodePodTemplateSpec_OperatorUserProbeEnv(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Labels = map[string]string{LabelCluster: "mycluster"}
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	server := pts.Spec.Containers[0]
	envByName := map[string]corev1.EnvVar{}
	for i := range server.Env {
		envByName[server.Env[i].Name] = server.Env[i]
	}

	user, ok := envByName["VALKEYCLI_USER"]
	require.True(t, ok, "VALKEYCLI_USER env should be set")
	assert.Equal(t, "_operator", user.Value)

	e, ok := envByName["VALKEYCLI_AUTH"]
	require.True(t, ok, "VALKEYCLI_AUTH env should be set")
	require.NotNil(t, e.ValueFrom)
	require.NotNil(t, e.ValueFrom.SecretKeyRef)
	assert.Equal(t, "valkey-mycluster-system-passwords", e.ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, "_operator", e.ValueFrom.SecretKeyRef.Key)
}

// A ValkeyNode without a cluster label (e.g. a standalone node) has no
// operator-managed system-passwords Secret, so no probe auth env is injected.
func TestBuildValkeyNodePodTemplateSpec_NoOperatorUserProbeEnv(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)
	for _, e := range pts.Spec.Containers[0].Env {
		assert.NotEqual(t, "VALKEYCLI_USER", e.Name)
		assert.NotEqual(t, "VALKEYCLI_AUTH", e.Name)
	}
}

// TestProbeScriptOperatorUserArgs verifies the probe scripts authenticate as
// _operator with the mounted password file, ignore VALKEYCLI_USER and
// VALKEYCLI_AUTH from the environment, and keep the password off the command line.
func TestProbeScriptOperatorUserArgs(t *testing.T) {
	for _, name := range []string{"liveness-check.sh", "readiness-check.sh"} {
		t.Run(name, func(t *testing.T) {
			scriptPath := filepath.Join("scripts", name)
			binDir := t.TempDir()
			argsFile := filepath.Join(binDir, "args.txt")
			stub := "#!/bin/sh\nprintf '%s|%s|%s' \"${VALKEYCLI_USER:-}\" \"${VALKEYCLI_AUTH:-}\" \"$*\" > \"" + argsFile + "\"\necho PONG\n"
			require.NoError(t, os.WriteFile(filepath.Join(binDir, "valkey-cli"), []byte(stub), 0o755))
			pathEnv := "PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH")
			userEnv := []string{"VALKEYCLI_USER=alice", "VALKEYCLI_AUTH=alice-pw", "REDISCLI_AUTH=alice-pw"}
			// A pod created before the system-password mount.
			legacyEnv := []string{"VALKEY_USER=_operator", "VALKEYCLI_AUTH=env-pw"}
			run := func(passwordFile string, env []string) string {
				cmd := exec.Command(scriptPath)
				cmd.Env = append(os.Environ(), pathEnv, "VALKEY_OPERATOR_PASSWORD_FILE="+passwordFile)
				cmd.Env = append(cmd.Env, env...)
				require.NoError(t, cmd.Run())
				got, err := os.ReadFile(argsFile)
				require.NoError(t, err)
				return string(got)
			}

			// With the mounted password: _operator and the file's password, never the user's.
			passwordFile := filepath.Join(binDir, operatorUser)
			require.NoError(t, os.WriteFile(passwordFile, []byte("s3cr3t\n"), 0o644))
			got := run(passwordFile, userEnv)
			fields := strings.SplitN(got, "|", 3)
			require.Len(t, fields, 3)
			assert.Empty(t, fields[0], "VALKEYCLI_USER must not reach valkey-cli")
			assert.Equal(t, "s3cr3t", fields[1])
			assert.Contains(t, fields[2], "--user _operator")
			assert.NotContains(t, fields[2], "s3cr3t", "password must not be passed on the command line")
			assert.NotContains(t, got, "alice")

			// The file wins over the legacy pair.
			got = run(passwordFile, legacyEnv)
			assert.True(t, strings.HasPrefix(got, "|s3cr3t|"), got)

			// Without the file, the legacy pair authenticates.
			got = run(filepath.Join(binDir, "missing"), legacyEnv)
			assert.True(t, strings.HasPrefix(got, "|env-pw|"), got)
			assert.Contains(t, got, "--user _operator")

			// Without the file or VALKEY_USER: no credentials at all.
			got = run(filepath.Join(binDir, "missing"), userEnv)
			assert.Equal(t, "||", got[:2])
			assert.NotContains(t, got, "-user")
			assert.NotContains(t, got, "alice")

			// With an empty file, the legacy pair authenticates, else nothing does.
			require.NoError(t, os.WriteFile(passwordFile, nil, 0o644))
			got = run(passwordFile, legacyEnv)
			assert.True(t, strings.HasPrefix(got, "|env-pw|"), got)
			got = run(passwordFile, userEnv)
			assert.Equal(t, "||", got[:2])
			assert.NotContains(t, got, "-user")
		})
	}
}

// TestBuildValkeyNodePodTemplateSpec_PodSecurityContext_Passthrough verifies
// the user-supplied PodSecurityContext is set verbatim on the pod (fixes the
// persistence + non-root + PSS-restricted permission-denied case).
func TestBuildValkeyNodePodTemplateSpec_PodSecurityContext_Passthrough(t *testing.T) {
	uid := int64(56849)
	gid := int64(56849)
	fsGroup := int64(56849)
	psc := &corev1.PodSecurityContext{
		RunAsNonRoot:   new(true),
		RunAsUser:      &uid,
		RunAsGroup:     &gid,
		FSGroup:        &fsGroup,
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}

	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.PodSecurityContext = psc
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	require.NotNil(t, pts.Spec.SecurityContext, "pod-level SecurityContext should be set")
	assert.Equal(t, psc, pts.Spec.SecurityContext, "PodSecurityContext should pass through verbatim")
}

// TestBuildValkeyNodePodTemplateSpec_PodSecurityContext_NilIsNoop confirms
// backward compatibility: omitting the field applies no security settings.
// The built template carries the empty SecurityContext the API server would
// default a stored pod template to — semantically identical to nil, and
// required so an unchanged reconcile stays a no-op (#315).
func TestBuildValkeyNodePodTemplateSpec_PodSecurityContext_NilIsNoop(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")

	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)

	assert.Equal(t, &corev1.PodSecurityContext{}, pts.Spec.SecurityContext,
		"omitting PodSecurityContext must produce the empty SecurityContext the API server defaults to")
}

func TestBuildValkeyNodePodTemplateSpec_ServiceAccountName_Passthrough(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	node.Spec.ServiceAccountName = "my-sa"

	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)
	assert.Equal(t, "my-sa", pts.Spec.ServiceAccountName, "ServiceAccountName should be set on pod spec")
	assert.Equal(t, "my-sa", pts.Spec.DeprecatedServiceAccount, "the API server stores serviceAccount beside serviceAccountName")
}

func TestBuildValkeyNodePodTemplateSpec_ServiceAccountName_EmptyIsNoop(t *testing.T) {
	node := newTestValkeyNode("mynode", "test-ns")
	pts, err := buildValkeyNodePodTemplateSpec(node, valkeyNodeLabels(node))
	require.NoError(t, err)
	assert.Empty(t, pts.Spec.ServiceAccountName, "omitting ServiceAccountName must leave the field unset so existing templates stay unchanged")
	assert.Empty(t, pts.Spec.DeprecatedServiceAccount)
}

func TestBuildNodePodTemplate_PodMetadata(t *testing.T) {
	for _, workloadType := range []valkeyv1.WorkloadType{valkeyv1.WorkloadTypeStatefulSet, valkeyv1.WorkloadTypeDeployment} {
		t.Run(string(workloadType), func(t *testing.T) {
			node := newTestValkeyNode("mycluster-0-0", "test-ns")
			node.Labels = map[string]string{LabelCluster: "mycluster"}
			node.Spec.WorkloadType = workloadType
			node.Spec.ConfigRevision = "aaaaaaaaaaaa"
			node.Spec.PodMetadata = &valkeyv1.EmbeddedObjectMetadata{
				Labels: map[string]valkeyv1.LabelValue{
					"team":       "data",
					LabelCluster: "spoofed",
				},
				Annotations: map[string]string{
					"example.com/scrape": "true",
				},
			}

			tmpl, err := buildNodePodTemplate(node)
			require.NoError(t, err)

			assert.Equal(t, "data", tmpl.Labels["team"])
			assert.Equal(t, "mycluster", tmpl.Labels[LabelCluster], "operator labels win over podMetadata")
			assert.Equal(t, "true", tmpl.Annotations["example.com/scrape"])

			var selector map[string]string
			if workloadType == valkeyv1.WorkloadTypeDeployment {
				dep, err := buildValkeyNodeDeployment(node)
				require.NoError(t, err)
				selector = dep.Spec.Selector.MatchLabels
			} else {
				sts, err := buildValkeyNodeStatefulSet(node)
				require.NoError(t, err)
				selector = sts.Spec.Selector.MatchLabels
			}
			assert.Equal(t, valkeyNodeLabels(node), selector, "podMetadata must stay out of the immutable selector")
		})
	}
}

func TestComputeWorkloadRevision_PodMetadata(t *testing.T) {
	node := newTestValkeyNode("mycluster-0-0", "test-ns")
	base, err := computeWorkloadRevision(node)
	require.NoError(t, err)

	node.Spec.PodMetadata = &valkeyv1.EmbeddedObjectMetadata{}
	empty, err := computeWorkloadRevision(node)
	require.NoError(t, err)
	assert.Equal(t, base, empty, "an empty podMetadata must not roll pods")

	node.Spec.PodMetadata.Labels = map[string]valkeyv1.LabelValue{"team": "data"}
	withLabel, err := computeWorkloadRevision(node)
	require.NoError(t, err)
	assert.NotEqual(t, base, withLabel, "a pod label change must roll pods")

	node.Spec.PodMetadata.Annotations = map[string]string{"example.com/scrape": "true"}
	withAnnotation, err := computeWorkloadRevision(node)
	require.NoError(t, err)
	assert.NotEqual(t, withLabel, withAnnotation, "a pod annotation change must roll pods")
}

// TestDefaultImagePullPolicy pins the mirror of the API server's defaulting
// rule branch by branch — a silent divergence on any of these makes that
// container churn on every reconcile (#315). Rule: the effective tag is the
// explicit tag when present (even alongside a digest), "latest" when the
// reference has neither tag nor digest, empty for digest-only; policy is
// Always exactly when the effective tag is "latest".
func TestDefaultImagePullPolicy(t *testing.T) {
	cases := []struct {
		image string
		want  corev1.PullPolicy
	}{
		{"valkey/valkey:8.0.1", corev1.PullIfNotPresent},                  // plain tag
		{"valkey/valkey:latest", corev1.PullAlways},                       // latest tag
		{"valkey/valkey", corev1.PullAlways},                              // no tag, no digest
		{"valkey/valkey@sha256:deadbeef", corev1.PullIfNotPresent},        // digest only
		{"valkey/valkey:8.0.1@sha256:deadbeef", corev1.PullIfNotPresent},  // tag + digest
		{"valkey/valkey:latest@sha256:deadbeef", corev1.PullAlways},       // latest tag wins over digest
		{"registry:5000/valkey", corev1.PullAlways},                       // registry port is not a tag
		{"registry:5000/valkey:8.0.1", corev1.PullIfNotPresent},           // registry port + tag
		{"registry:5000/valkey@sha256:deadbeef", corev1.PullIfNotPresent}, // registry port + digest
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, defaultImagePullPolicy(tc.image), "image %q", tc.image)
	}
}

func TestBuildClusterValkeyNode_RendersZonePinning(t *testing.T) {
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec: valkeyv1.ValkeyClusterSpec{
			Shards: 3, ReplicasPerShard: new(int32(1)),
			Scheduling: &valkeyv1.SchedulingSpec{
				NodeSelector: map[string]string{"node.kubernetes.io/instance-type": "m6i.xlarge"},
				Zone: &valkeyv1.ZoneScheduling{
					Pinning: &valkeyv1.ZonePinning{Zones: []string{"az1", "az2", "az3"}},
				},
			},
		},
	}

	// shard 1 + node-index 1 => (1+1) % 3 => az3.
	node := buildClusterValkeyNode(cluster, 1, 1)
	assert.Equal(t, map[string]string{
		"node.kubernetes.io/instance-type": "m6i.xlarge",
		"topology.kubernetes.io/zone":      "az3",
	}, node.Spec.NodeSelector)

	// shard 0 + node-index 0 => az1, and the user's own entry survives.
	first := buildClusterValkeyNode(cluster, 0, 0)
	assert.Equal(t, "az1", first.Spec.NodeSelector["topology.kubernetes.io/zone"])

	// The cluster's own nodeSelector is not mutated by rendering.
	assert.Equal(t, map[string]string{"node.kubernetes.io/instance-type": "m6i.xlarge"},
		cluster.Spec.Scheduling.NodeSelector)
}

func TestBuildClusterValkeyNode_NoPinningLeavesNodeSelectorNil(t *testing.T) {
	cluster := &valkeyv1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: "default"},
		Spec:       valkeyv1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: new(int32(1))},
	}

	node := buildClusterValkeyNode(cluster, 1, 0)
	assert.Nil(t, node.Spec.NodeSelector, "no pinning must leave nodeSelector nil, not an empty map")
}

func TestApplyProbeAPIDefaults(t *testing.T) {
	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{Path: "/health"},
		},
	}
	applyProbeAPIDefaults(probe)
	assert.Equal(t, int32(1), probe.TimeoutSeconds)
	assert.Equal(t, int32(10), probe.PeriodSeconds)
	assert.Equal(t, int32(1), probe.SuccessThreshold)
	assert.Equal(t, int32(3), probe.FailureThreshold)
	assert.Equal(t, corev1.URISchemeHTTP, probe.HTTPGet.Scheme)

	// Explicit values are preserved.
	custom := &corev1.Probe{TimeoutSeconds: 5, PeriodSeconds: 2, SuccessThreshold: 2, FailureThreshold: 9}
	applyProbeAPIDefaults(custom)
	assert.Equal(t, int32(5), custom.TimeoutSeconds)
	assert.Equal(t, int32(2), custom.PeriodSeconds)
	assert.Equal(t, int32(2), custom.SuccessThreshold)
	assert.Equal(t, int32(9), custom.FailureThreshold)

	noPath := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(9121)}}}
	applyProbeAPIDefaults(noPath)
	assert.Equal(t, "/", noPath.HTTPGet.Path)

	grpc := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{GRPC: &corev1.GRPCAction{Port: 9000}}}
	applyProbeAPIDefaults(grpc)
	assert.Equal(t, new(""), grpc.GRPC.Service)

	grpcSet := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{GRPC: &corev1.GRPCAction{Port: 9000, Service: new("health")}}}
	applyProbeAPIDefaults(grpcSet)
	assert.Equal(t, new("health"), grpcSet.GRPC.Service)
}

func TestApplyContainerAPIDefaultsLifecycleHTTPGet(t *testing.T) {
	containers := []corev1.Container{{
		Name: "server",
		Lifecycle: &corev1.Lifecycle{
			PostStart: &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(9121)}},
			PreStop:   &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/stop", Port: intstr.FromInt32(9121), Scheme: corev1.URISchemeHTTPS}},
		},
	}}
	applyContainerAPIDefaults(containers)
	lc := containers[0].Lifecycle
	assert.Equal(t, "/", lc.PostStart.HTTPGet.Path)
	assert.Equal(t, corev1.URISchemeHTTP, lc.PostStart.HTTPGet.Scheme)
	assert.Equal(t, "/stop", lc.PreStop.HTTPGet.Path)
	assert.Equal(t, corev1.URISchemeHTTPS, lc.PreStop.HTTPGet.Scheme)
}
