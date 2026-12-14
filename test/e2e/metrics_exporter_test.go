//go:build e2e
// +build e2e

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

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/test/utils"
	"k8s.io/utils/ptr"
)

var _ = Describe("Valkey Metrics Exporter", func() {
	AfterEach(func() {
		specReport := CurrentSpecReport()
		if specReport.Failed() {
			utils.CollectDebugInfo(namespace)
		}
	})

	Context("Metrics Exporter Enabled", func() {
		It("should deploy ValkeyCluster with metrics exporter sidecar by default", func() {
			valkeyName := "valkeycluster-with-exporter"
			// Create a basic ValkeyCluster YAML (exporter enabled by default)
			valkeyYaml := fmt.Sprintf(`
apiVersion: valkey.io/v1alpha1
kind: ValkeyCluster
metadata:
  name: %s
spec:
  acl:
    users:
      - name: default
        password:
          type: Any
        permissions: "~* &* +@all"
  shards: 1
  replicasPerShard: 0
  exporter:
    enabled: true
    resources:
      requests:
        memory: "32Mi"
        cpu: "10m"
      limits:
        memory: "64Mi"
        cpu: "50m"
`, valkeyName)

			// Create temporary YAML file
			manifestFile := filepath.Join(os.TempDir(), fmt.Sprintf("%s.yaml", valkeyName))
			err := os.WriteFile(manifestFile, []byte(valkeyYaml), 0644)
			Expect(err).NotTo(HaveOccurred(), "Failed to write manifest file")
			defer func() {
				Expect(os.Remove(manifestFile)).To(Succeed())
			}()

			By("Applying the ValkeyCluster CR with default exporter settings")
			cmd := exec.Command("kubectl", "apply", "-f", manifestFile)
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("Failed to apply ValkeyCluster: %s", output))

			By("waiting for ValkeyNodes to be created")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "valkeynodes", "-l", "valkey.io/cluster="+valkeyName)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "ValkeyNodes not found")
				g.Expect(out).To(ContainSubstring(valkeyName))
			}).Should(Succeed())

			By("Verifying pod has 2 containers (server and metrics-exporter)")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods", "-l", "valkey.io/cluster=" + valkeyName,
					"-o", "jsonpath={.items[0].spec.containers[*].name}",
				}
				cmd := exec.Command("kubectl", args...)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get pod containers")
				containers := strings.Fields(out)
				g.Expect(containers).To(HaveLen(2), "Expected 2 containers in pod")
				g.Expect(containers).To(ContainElement("server"), "Should have server container")
				g.Expect(containers).To(ContainElement("metrics-exporter"), "Should have metrics-exporter container")
			}).Should(Succeed())

			By("Verifying metrics-exporter container uses correct image")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods", "-l", "valkey.io/cluster=" + valkeyName,
					"-o", "jsonpath={.items[0].spec.containers[?(@.name=='metrics-exporter')].image}",
				}
				cmd := exec.Command("kubectl", args...)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get exporter image")
				g.Expect(out).To(ContainSubstring("redis_exporter"), "Should use redis_exporter image")
			}).Should(Succeed())

			By("Verifying metrics-exporter container has correct port")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods", "-l", "valkey.io/cluster=" + valkeyName,
					"-o", "jsonpath={.items[0].spec.containers[?(@.name=='metrics-exporter')].ports[0].containerPort}",
				}
				cmd := exec.Command("kubectl", args...)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get exporter port")
				g.Expect(out).To(Equal("9121"), "Exporter should expose port 9121")
			}).Should(Succeed())

			By("Verifying resource requests are set correctly")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods", "-l", "valkey.io/cluster=" + valkeyName,
					"-o", "jsonpath={.items[0].spec.containers[?(@.name=='metrics-exporter')].resources.requests.memory}",
				}
				cmd := exec.Command("kubectl", args...)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get memory request")
				g.Expect(out).To(Equal("32Mi"), "Memory request should be 32Mi")
			}).Should(Succeed())

			By("Verifying resource limits are set correctly")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods", "-l", "valkey.io/cluster=" + valkeyName,
					"-o", "jsonpath={.items[0].spec.containers[?(@.name=='metrics-exporter')].resources.limits.memory}",
				}
				cmd := exec.Command("kubectl", args...)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get memory limit")
				g.Expect(out).To(Equal("64Mi"), "Memory limit should be 64Mi")
			}).Should(Succeed())

			By("Waiting for pod to be running")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods", "-l", "valkey.io/cluster=" + valkeyName,
					"-o", "jsonpath={.items[0].status.phase}",
				}
				cmd := exec.Command("kubectl", args...)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get pod status")
				g.Expect(out).To(Equal("Running"), "Pod should be running")
			}).Should(Succeed())

			By("Verifying both containers are ready")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods", "-l", "valkey.io/cluster=" + valkeyName,
					"-o", "jsonpath={.items[0].status.containerStatuses[*].ready}",
				}
				cmd := exec.Command("kubectl", args...)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get container ready statuses")
				readyStatuses := strings.Fields(out)
				g.Expect(readyStatuses).To(HaveLen(2), "Should have 2 container statuses")
				for _, status := range readyStatuses {
					g.Expect(status).To(Equal("true"), "All containers should be ready")
				}
			}).Should(Succeed())

			By("Waiting for the ValkeyCluster to reach Ready state")
			Eventually(func(g Gomega) {
				cr, err := utils.GetValkeyClusterStatus(valkeyName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady))
			}).Should(Succeed())

			By("Getting pod IP for metrics verification")
			var podIP string
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", "-l", "valkey.io/cluster="+valkeyName,
					"-o", "jsonpath={.items[0].status.podIP}")
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get pod IP")
				g.Expect(out).NotTo(BeEmpty(), "Pod IP should not be empty")
				podIP = out
			}).Should(Succeed())

			By("Creating a curl pod to test metrics")
			curlPodName := "curl-metrics-" + valkeyName
			_, _ = utils.Run(exec.Command("kubectl", "delete", "pod", curlPodName, "--ignore-not-found=true", "--wait=true", "--timeout=30s"))
			cmd = exec.Command("kubectl", "run", curlPodName, "--image=curlimages/curl:latest", "--restart=Never",
				"--overrides",
				`{
					"spec": {
						"containers": [{
							"name": "curl",
							"image": "curlimages/curl:latest",
							"command": ["/bin/sh", "-c"],
							"args": ["sleep 3600"],
							"securityContext": {
								"readOnlyRootFilesystem": true,
								"allowPrivilegeEscalation": false,
								"capabilities": {
									"drop": ["ALL"]
								},
								"runAsNonRoot": true,
								"runAsUser": 1000,
								"seccompProfile": {
									"type": "RuntimeDefault"
								}
							}
						}]
					}
				}`)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create curl pod")
			defer func() {
				cmd := exec.Command("kubectl", "delete", "pod", curlPodName, "--ignore-not-found=true", "--wait=false")
				_, _ = utils.Run(cmd)
			}()

			By("Waiting for the curl pod to be running")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods", curlPodName,
					"-o", "jsonpath={.status.phase}",
				}
				cmd := exec.Command("kubectl", args...)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get curl pod status")
				g.Expect(out).To(Equal("Running"), "Curl pod should be running")
			}).Should(Succeed())

			By("verifying common Valkey metrics are exposed")
			Eventually(func(g Gomega) {
				url := fmt.Sprintf("http://%s:9121/metrics", podIP)
				cmd := exec.Command("kubectl", "exec", curlPodName, "--", "curl", "-s", url)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get metrics")
				// Check that redis_up is 1 (indicating successful connection)
				g.Expect(out).To(MatchRegexp(`redis_up\s+1`), "redis_up should be 1 (healthy)")
				// Verify essential Prometheus metrics are present
				g.Expect(out).To(ContainSubstring("redis_up"), "Should contain redis_up metric")
				g.Expect(out).To(ContainSubstring("# HELP"), "Should contain Prometheus HELP comments")
				g.Expect(out).To(ContainSubstring("# TYPE"), "Should contain Prometheus TYPE comments")
				// Verify presence of common metrics
				expectedMetrics := []string{
					"redis_connected_clients",
					"redis_memory_used_bytes",
					"redis_commands_processed_total",
				}
				for _, metric := range expectedMetrics {
					g.Expect(out).To(ContainSubstring(metric), fmt.Sprintf("Should contain metric: %s", metric))
				}
			}).Should(Succeed())

			By("verifying the exporter reads COMMANDLOG without ACL denials")
			Eventually(func(g Gomega) {
				url := fmt.Sprintf("http://%s:9121/metrics", podIP)
				cmd := exec.Command("kubectl", "exec", curlPodName, "--",
					"curl", "-s", url)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get metrics")
				g.Expect(out).To(ContainSubstring("redis_commandlog_slow_length"),
					"Should contain COMMANDLOG metrics")

				cmd = exec.Command("kubectl", "get", "pods",
					"-l", "valkey.io/cluster="+valkeyName,
					"-o", "jsonpath={.items[0].metadata.name}")
				podName, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get pod name")
				cmd = exec.Command("kubectl", "exec", strings.TrimSpace(podName),
					"-c", "server", "--", "valkey-cli", "INFO", "errorstats")
				stats, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get errorstats")
				g.Expect(stats).To(ContainSubstring("# Errorstats"))
				g.Expect(stats).NotTo(ContainSubstring("errorstat_NOPERM"),
					"The _exporter ACL refused a command the exporter sends")
			}).Should(Succeed())

			By("Verifying /health endpoint is accessible")
			Eventually(func(g Gomega) {
				url := fmt.Sprintf("http://%s:9121/health", podIP)
				cmd := exec.Command("kubectl", "exec", curlPodName, "--", "curl", "-s", url)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Health endpoint should be accessible")
				g.Expect(out).NotTo(BeEmpty(), "Health endpoint should return a response")
			}).Should(Succeed())

			By("verifying the /scrape endpoint is disabled")
			Eventually(func(g Gomega) {
				url := fmt.Sprintf("http://%s:9121/scrape?target=redis://%s:6379", podIP, podIP)
				cmd := exec.Command("kubectl", "exec", curlPodName, "--",
					"curl", "-s", "-o", "/dev/null", "-w", "%{http_code}", url)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to call /scrape")
				g.Expect(out).To(Equal("404"), "/scrape should be off by default")
			}).Should(Succeed())

			By("Cleaning up test resources")
			cmd = exec.Command("kubectl", "delete", "valkeycluster", valkeyName, "--ignore-not-found=true")
			_, _ = utils.Run(cmd)
		})
	})

	Context("Metrics Exporter Disabled", Label("metrics-exporter", "disabled"), func() {
		It("should deploy ValkeyCluster without metrics exporter when disabled", func() {
			valkeyName := "valkeycluster-no-exporter"
			// Create ValkeyCluster YAML with exporter explicitly disabled
			valkeyYaml := fmt.Sprintf(`
apiVersion: valkey.io/v1alpha1
kind: ValkeyCluster
metadata:
  name: %s
spec:
  acl:
    users:
      - name: default
        password:
          type: Any
        permissions: "~* &* +@all"
  shards: 1
  replicasPerShard: 0
  exporter:
    enabled: false
`, valkeyName)

			// Create temporary YAML file
			manifestFile := filepath.Join(os.TempDir(), fmt.Sprintf("%s.yaml", valkeyName))
			err := os.WriteFile(manifestFile, []byte(valkeyYaml), 0644)
			Expect(err).NotTo(HaveOccurred(), "Failed to write manifest file")
			defer func() {
				Expect(os.Remove(manifestFile)).To(Succeed())
			}()

			By("Applying the ValkeyCluster CR with exporter disabled")
			cmd := exec.Command("kubectl", "apply", "-f", manifestFile)
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("Failed to apply ValkeyCluster: %s", output))

			By("Waiting for ValkeyNodes to be created")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "valkeynodes", "-l", "valkey.io/cluster="+valkeyName)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "ValkeyNodes not found")
				g.Expect(out).To(ContainSubstring(valkeyName))
			}).Should(Succeed())

			By("Verifying the exporter user password is not created")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "secret", "valkey-"+valkeyName+"-system-passwords",
					"-o", "jsonpath={.data._exporter}",
				)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "system user password secret not found")
				g.Expect(out).To(Equal(""), "_exporter password is created")
			}).Should(Succeed())

			By("Verifying pod has only 1 container (server)")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods", "-l", "valkey.io/cluster=" + valkeyName,
					"-o", "jsonpath={.items[0].spec.containers[*].name}",
				}
				cmd := exec.Command("kubectl", args...)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get pod containers")
				containers := strings.Fields(out)
				g.Expect(containers).To(HaveLen(1), "Expected only 1 container in pod")
				g.Expect(containers[0]).To(Equal("server"), "Should only have server container")
			}).Should(Succeed())

			By("Verifying metrics-exporter container is NOT present")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods", "-l", "valkey.io/cluster=" + valkeyName,
					"-o", "jsonpath={.items[0].spec.containers[*].name}",
				}
				cmd := exec.Command("kubectl", args...)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to get pod containers")
				g.Expect(out).NotTo(ContainSubstring("metrics-exporter"), "Should NOT have metrics-exporter container")
			}).Should(Succeed())

			By("Waiting for pod to be running")
			Eventually(func(g Gomega) {
				args := []string{
					"get", "pods",
					"-l", fmt.Sprintf("valkey.io/cluster=%s", valkeyName),
					"-o", "go-template={{ range .items }}{{ range .status.conditions }}" +
						"{{ if and (eq .type \"Ready\") (eq .status \"True\")}}" +
						"{{ $.metadata.name}} {{ \"\\n\" }}" +
						"{{ end }}{{ end }}{{ end }}",
				}
				cmd := exec.Command("kubectl", args...)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				podStatuses := utils.GetNonEmptyLines(output)
				g.Expect(podStatuses).To(HaveLen(1), "Expected Pod to be ready")
			}).Should(Succeed())

			By("verifying created users")
			verifyCreatedUsers := func(g Gomega) {
				clusterFqdn := fmt.Sprintf("valkey-%s.default.svc.cluster.local", valkeyName)
				curlPodName := "curl-metrics-" + valkeyName
				_, _ = utils.Run(exec.Command("kubectl", "delete", "pod", curlPodName, "--ignore-not-found=true", "--wait=true", "--timeout=30s"))
				cmd := exec.Command("kubectl", "run", curlPodName,
					fmt.Sprintf("--image=%s", valkeyClientImage), "--restart=Never", "--",
					"valkey-cli", "-c", "-h", clusterFqdn, "ACL", "LIST")
				_, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())

				cmd = exec.Command("kubectl", "wait", "pod/"+curlPodName,
					"--for=jsonpath={.status.phase}=Succeeded", "--timeout=30s")
				_, err = utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())

				cmd = exec.Command("kubectl", "logs", curlPodName)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())

				cmd = exec.Command("kubectl", "delete", "pod", curlPodName,
					"--wait=true", "--timeout=30s")
				_, err = utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(output).NotTo(ContainSubstring("user _exporter"))
			}
			Eventually(verifyCreatedUsers).Should(Succeed())

			By("Cleaning up test resources")
			cmd = exec.Command("kubectl", "delete", "valkeycluster", valkeyName, "--ignore-not-found=true")
			_, _ = utils.Run(cmd)
		})
	})
})
