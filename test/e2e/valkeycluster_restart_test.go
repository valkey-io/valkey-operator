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
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	"github.com/valkey-io/valkey-operator/test/utils"
	"k8s.io/utils/ptr"
)

// Covers https://github.com/valkey-io/valkey-operator/issues/275: a
// persistent cluster whose pods all restart at once comes back with every
// pod IP changed while each node's persisted nodes.conf still holds the
// peers' old addresses. The abrupt case requires stale-address healing.
// The graceful case also allows shutdown handoffs and gossip to restore
// connectivity; both cases must recover their persisted data.
var _ = Describe("ValkeyCluster full restart recovery", Ordered, Label("ValkeyCluster", "Persistence", "RestartRecovery"), func() {
	const clusterPrefix = "cluster-persistent-restart"
	const canaryKey = "restart-canary"
	const canaryValue = "survives-full-restart"

	AfterEach(func() {
		specReport := CurrentSpecReport()
		if specReport.Failed() {
			utils.CollectDebugInfo(namespace)
		}
	})

	DescribeTable("re-forms the cluster after all pods restart simultaneously", func(abrupt bool) {
		clusterName := clusterPrefix + "-graceful"
		if abrupt {
			clusterName = clusterPrefix + "-abrupt"
		}
		podSelector := fmt.Sprintf("valkey.io/cluster=%s", clusterName)
		DeferCleanup(func() {
			// Waited and checked so an incomplete teardown fails loudly here
			// instead of silently polluting a later run with retained PVCs.
			cmd := exec.Command("kubectl", "delete", "valkeycluster", clusterName,
				"--ignore-not-found=true", "--wait=true", "--timeout=120s")
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to delete the ValkeyCluster during teardown")
			cmd = exec.Command("kubectl", "delete", "pvc",
				"-l", podSelector, "--ignore-not-found=true", "--wait=true", "--timeout=120s")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to delete the cluster's PVCs during teardown")
		})
		By("creating the persistent cluster")
		// Override the default preStop hook in the abrupt case: kubelet still
		// runs preStop on --grace-period=0 --force, so without this patch both
		// entries would perform the preStop failover handoff.
		preStopOverride := ""
		if abrupt {
			preStopOverride = `  containers:
    - name: server
      lifecycle:
        preStop:
          exec:
            command: ["true"]
`
		}
		manifest := fmt.Sprintf(`apiVersion: valkey.io/v1alpha1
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
  shards: 3
  replicasPerShard: 1
  persistence:
    size: 1Gi
  config:
    appendonly: "yes"
%s`, clusterName, preStopOverride)
		// A leftover CR or PVCs from an incomplete earlier run would seed
		// this run with old nodes.conf and canary data, so their removal
		// must complete (and be checked) before the cluster is created.
		cmd := exec.Command("kubectl", "delete", "valkeycluster", clusterName,
			"--ignore-not-found=true", "--wait=true", "--timeout=120s")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to remove a leftover ValkeyCluster CR")
		cmd = exec.Command("kubectl", "delete", "pvc",
			"-l", podSelector, "--ignore-not-found=true", "--wait=true", "--timeout=120s")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to remove leftover PVCs")

		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to create persistent ValkeyCluster CR")

		By("waiting for the cluster to reach Ready")
		verifyClusterReady := func(g Gomega) {
			cr, err := utils.GetValkeyClusterStatus(clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady))
			g.Expect(ptr.Deref(cr.Status.ReadyShards, 0)).To(Equal(int32(3)))
		}
		Eventually(verifyClusterReady, 5*time.Minute).Should(Succeed())

		By("writing a canary key")
		writeCanary := func(g Gomega) {
			cmd := exec.Command("kubectl", "exec", fmt.Sprintf("valkey-%s-0-0-0", clusterName), "-c", "server", "--",
				"sh", "-c",
				fmt.Sprintf("unset VALKEYCLI_USER VALKEYCLI_AUTH REDISCLI_AUTH; valkey-cli -c set %s %s", canaryKey, canaryValue))
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(ContainSubstring("OK"))
		}
		Eventually(writeCanary).Should(Succeed())

		// Events are matched by the CR's UID, not just its name, so
		// retained events from an earlier same-named cluster can neither
		// satisfy the heal assertion nor fail the forget assertion. The
		// pre-restart counts scope both assertions to the restart window.
		cmd = exec.Command("kubectl", "get", "valkeycluster", clusterName, "-o", "jsonpath={.metadata.uid}")
		clusterUID, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		clusterUID = strings.TrimSpace(clusterUID)
		Expect(clusterUID).NotTo(BeEmpty())

		// countEvents returns an error instead of asserting so Eventually
		// callbacks can retry a transient kubectl failure (via g.Expect)
		// rather than aborting the spec.
		countEvents := func(reason string) (int, error) {
			cmd := exec.Command("kubectl", "get", "events",
				"--field-selector", fmt.Sprintf("reason=%s,involvedObject.uid=%s", reason, clusterUID),
				"-o", "jsonpath={range .items[*]}{.metadata.name}{\"\\n\"}{end}")
			output, err := utils.Run(cmd)
			if err != nil {
				return 0, err
			}
			return len(utils.GetNonEmptyLines(output)), nil
		}
		mustCountEvents := func(reason string) int {
			count, err := countEvents(reason)
			Expect(err).NotTo(HaveOccurred())
			return count
		}
		healEventsBefore := mustCountEvents("StaleAddressesHealed")
		forgottenEventsBefore := mustCountEvents("StaleNodeForgotten")

		// getPodUIDs returns an error for the same Eventually-retry reason.
		getPodUIDs := func() ([]string, error) {
			cmd := exec.Command("kubectl", "get", "pod", "-l", podSelector,
				"-o", "jsonpath={range .items[*]}{.metadata.uid}{\"\\n\"}{end}")
			output, err := utils.Run(cmd)
			if err != nil {
				return nil, err
			}
			return utils.GetNonEmptyLines(output), nil
		}
		uidsBefore, err := getPodUIDs()
		Expect(err).NotTo(HaveOccurred())
		Expect(uidsBefore).To(HaveLen(6), "expected all 6 pods before the restart")
		oldUIDs := make(map[string]bool, len(uidsBefore))
		for _, uid := range uidsBefore {
			oldUIDs[uid] = true
		}

		By("deleting all pods at once so every pod IP changes")
		args := []string{"delete", "pod", "-l", podSelector, "--wait=false"}
		if abrupt {
			// Force-delete after the manifest override above disables the preStop handoff;
			// the runtime may still deliver SIGTERM briefly before killing the container.
			args = append(args, "--grace-period=0", "--force")
		}
		cmd = exec.Command("kubectl", args...)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to delete the cluster's pods")

		By("waiting for every pod to be replaced")
		// The recovery assertions below only prove the all-pods restart
		// scenario if every original pod is actually gone - a partial
		// restart could heal and pass them. New UIDs are the evidence.
		verifyAllPodsReplaced := func(g Gomega) {
			uids, err := getPodUIDs()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(uids).To(HaveLen(6), "expected all 6 replacement pods to exist")
			for _, uid := range uids {
				g.Expect(oldUIDs).NotTo(HaveKey(uid), "expected pod %s to have been replaced", uid)
			}
		}
		Eventually(verifyAllPodsReplaced, 3*time.Minute).Should(Succeed())

		if abrupt {
			By("waiting for the stale-address heal to re-introduce the moved members")
			verifyHealEvent := func(g Gomega) {
				count, err := countEvents("StaleAddressesHealed")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(count).To(BeNumerically(">", healEventsBefore),
					"expected a new StaleAddressesHealed event after the full restart")
			}
			Eventually(verifyHealEvent, 5*time.Minute).Should(Succeed())
		}

		By("waiting for the cluster to return to Ready without manual intervention")
		verifyClusterRecovered := func(g Gomega) {
			cr, err := utils.GetValkeyClusterStatus(clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady))
			g.Expect(ptr.Deref(cr.Status.ReadyShards, 0)).To(Equal(int32(3)))
		}
		Eventually(verifyClusterRecovered, 5*time.Minute).Should(Succeed())

		By("verifying every node lists each member at its current pod IP")
		verifyTablesCurrent := func(g Gomega) {
			nodes, err := utils.GetValkeyClusterNodes(clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			// Each entry must show the pod IP of the member with its node ID,
			// read from that member's own myself line. A restarted pod can get
			// another member's old IP, so an entry at some current pod IP can
			// still be stale.
			podIPByID := map[string]string{}
			tables := map[string][]valkey.ClusterNode{}
			for _, node := range nodes.Items {
				output, err := utils.ValkeyCLI(node.Status.PodName, utils.ValkeyCLIOptions{}, "CLUSTER", "NODES")
				g.Expect(err).NotTo(HaveOccurred())
				table := valkey.ParseClusterNodes(output)
				myself := valkey.FindMyself(table)
				g.Expect(myself).NotTo(BeNil(), "%s has no myself line", node.Status.PodName)
				podIPByID[myself.Id] = node.Status.PodIP
				tables[node.Status.PodName] = table
			}
			for _, node := range nodes.Items {
				table := tables[node.Status.PodName]
				g.Expect(table).To(HaveLen(len(nodes.Items)), "expected %s to list each member once", node.Status.PodName)
				listed := make(map[string]bool, len(table))
				for _, entry := range table {
					g.Expect(listed).NotTo(HaveKey(entry.Id), "%s lists %s twice", node.Status.PodName, entry.Id)
					listed[entry.Id] = true
					g.Expect(podIPByID).To(HaveKeyWithValue(entry.Id, entry.Host),
						"%s lists %s at %s", node.Status.PodName, entry.Id, entry.Host)
				}
			}
		}
		Eventually(verifyTablesCurrent, 30*time.Second).Should(Succeed())

		By("verifying cluster_state is ok and the canary key survived on disk")
		verifyDataSurvived := func(g Gomega) {
			cmd := exec.Command("kubectl", "exec", fmt.Sprintf("valkey-%s-0-0-0", clusterName), "-c", "server", "--",
				"sh", "-c",
				fmt.Sprintf("unset VALKEYCLI_USER VALKEYCLI_AUTH REDISCLI_AUTH; valkey-cli cluster info | head -1; valkey-cli -c get %s", canaryKey))
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(ContainSubstring("cluster_state:ok"))
			g.Expect(output).To(ContainSubstring(canaryValue))
		}
		Eventually(verifyDataSurvived).Should(Succeed())

		By("verifying no reachable member was forgotten during recovery")
		// The heal's companion guard: forgetStaleNodes must not CLUSTER
		// FORGET members whose address changed - a forget here would ban
		// the node from rejoining for 60s and fight the recovery.
		Expect(mustCountEvents("StaleNodeForgotten")).To(Equal(forgottenEventsBefore),
			"no member should be forgotten while recovering from an all-pods restart")
	},
		Entry("after zero-grace deletion without preStop", true),
		Entry("after a graceful restart with the default shutdown hooks", false),
	)

})
