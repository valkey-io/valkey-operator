//go:build e2e
// +build e2e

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

package e2e

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/controller"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	"github.com/valkey-io/valkey-operator/test/utils"
)

// Recovery from cluster states the operator has to repair on its own, without a
// spec change or manual intervention.
var _ = Describe("ValkeyCluster recovery", Label("ValkeyCluster", "recovery", "spec-update"), func() {
	// The clusters declare an open default user, so valkey-cli runs as it with
	// no password. The connect timeout bounds a stale MOVED redirect pointing at
	// a terminated pod.
	cliOpts := utils.ValkeyCLIOptions{ConnectTimeoutSeconds: 2}

	// podFor returns the pod name for a (shard, node) position.
	podFor := func(cluster string, shard, node int) string {
		return fmt.Sprintf("valkey-%s-%d-%d-0", cluster, shard, node)
	}

	// roleOf reads the ValkeyNode's reported role. Status.Role is maintained by
	// the RolePoller, so callers poll rather than read once.
	roleOf := func(cluster string, shard, node int) (string, error) {
		GinkgoHelper()
		n, err := utils.GetValkeyNodeStatus(fmt.Sprintf("%s-%d-%d", cluster, shard, node))
		if err != nil {
			return "", err
		}
		return n.Status.Role, nil
	}

	// dbsizeOf reads the key count of one node.
	dbsizeOf := func(g Gomega, pod string) int {
		out, err := utils.ValkeyCLI(pod, cliOpts, "DBSIZE")
		g.Expect(err).NotTo(HaveOccurred())
		n, err := strconv.Atoi(strings.TrimSpace(out))
		g.Expect(err).NotTo(HaveOccurred(), out)
		return n
	}

	applyCluster := func(manifest string) {
		GinkgoHelper()
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
	}

	waitForReady := func(cluster string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			cr, err := utils.GetValkeyClusterStatus(cluster)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady),
				"cluster state: %s, reason: %s", ptr.Deref(cr.Status.State, ""), ptr.Deref(cr.Status.Reason, ""))
		}).Should(Succeed())
	}

	deleteCluster := func(cluster string) {
		cmd := exec.Command("kubectl", "delete", "valkeycluster", cluster, "--ignore-not-found=true", "--wait=false")
		_, _ = utils.Run(cmd)
	}

	// collectOnFailure gathers operator logs and the events of the namespace
	// holding the cluster's pods, plus each Valkey server's own view and log.
	collectOnFailure := func(cluster string) {
		if !CurrentSpecReport().Failed() {
			return
		}
		utils.CollectDebugInfo("default")
		utils.CollectDebugInfo(namespace)
		utils.CollectValkeyDebugInfo(cluster, cliOpts)
	}

	// A replica scale-down removes the highest node-index on every shard. When one
	// shard's primary has failed over onto that index, completing the scale-down
	// means removing the node currently serving it. That one shard's remediation
	// must not hold back the others: the shards whose primary did not move still
	// scale down, so the cluster settles at two nodes per shard.
	Context("when one shard's primary sits on a node the new replica count removes", Label("replica-scale-down"), func() {
		const clusterName = "valkeycluster-replica-scaledown-e2e"
		const keyPrefix = "e2e:scaledown"
		const seedKeys = 500

		AfterEach(func() {
			collectOnFailure(clusterName)
			deleteCluster(clusterName)
		})

		It("scales every shard down even though one shard's primary is out of range", func() {
			By("creating a 3-shard cluster with 2 replicas, so node-index 2 exists on each shard")
			applyCluster(fmt.Sprintf(`apiVersion: valkey.io/v1alpha1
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
  replicasPerShard: 2
`, clusterName))

			By("waiting for the cluster to become Ready")
			waitForReady(clusterName)

			By("seeding keys across all shards so the scale-down can be checked for data loss")
			Eventually(func(g Gomega) {
				g.Expect(utils.WriteValkeyKeys(podFor(clusterName, 0, 0), keyPrefix, seedKeys, cliOpts)).To(Succeed())
			}).Should(Succeed())

			By("failing over only shard 0 to node-index 2, moving its primary off index 0")
			// A graceful CLUSTER FAILOVER on the index-2 replica promotes it and
			// holds writes until it has caught up, so no keys are lost.
			_, err := utils.ValkeyCLI(podFor(clusterName, 0, 2), cliOpts, "CLUSTER", "FAILOVER")
			Expect(err).NotTo(HaveOccurred())

			By("waiting for shard 0's node-index 2 to report primary")
			Eventually(func(g Gomega) {
				role, err := roleOf(clusterName, 0, 2)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(role).To(Equal("primary"), "shard 0 node-index 2 should be primary")
			}).Should(Succeed())

			By("scaling replicas from 2 to 1, which puts shard 0's primary out of range")
			cmd := exec.Command("kubectl", "patch", "valkeycluster", clusterName,
				"--type=merge", "-p", `{"spec":{"replicasPerShard":1}}`)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("waiting for the whole cluster to return to Ready with two nodes per shard")
			Eventually(func(g Gomega) {
				cr, err := utils.GetValkeyClusterStatus(clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady),
					"cluster state: %s, reason: %s", ptr.Deref(cr.Status.State, ""), ptr.Deref(cr.Status.Reason, ""))

				nodes, err := utils.GetValkeyClusterNodes(clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(nodes.Items).To(HaveLen(3*2),
					"all three shards should scale down to two nodes")
			}).Should(Succeed())

			By("confirming the operator failed shard 0 over")
			// Events are published asynchronously, so they can trail Ready.
			Eventually(func(g Gomega) {
				normalEvents, _, err := utils.GetEvents(clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(normalEvents).To(HaveKey("FailoverCompleted"))
			}).Should(Succeed())

			By("confirming shard 0 recovered a primary on a remaining node")
			Eventually(func(g Gomega) {
				role0, err := roleOf(clusterName, 0, 0)
				g.Expect(err).NotTo(HaveOccurred())
				role1, err := roleOf(clusterName, 0, 1)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect([]string{role0, role1}).To(ContainElement("primary"),
					"one of shard 0's remaining nodes should be promoted")
			}).Should(Succeed())

			By("verifying no keys were lost")
			// Shard 1's node 0 is an untouched primary; -c redirects from there
			// read every shard's keys, including shard 0's handed-off slots.
			Eventually(func(g Gomega) {
				found, err := utils.CountValkeyKeys(podFor(clusterName, 1, 0), keyPrefix, seedKeys, cliOpts)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(found).To(Equal(seedKeys),
					"keys should survive the scale-down")
			}).Should(Succeed())
		})
	})

	// A primary drained to zero slots stays a primary and keeps its replica,
	// since the operator sets cluster-allow-replica-migration no. A scale-in
	// reverted right after its drain leaves such a shard behind. The operator
	// treats it as an empty shard: the status names it, and the rebalancer
	// moves slots onto it as it does for a new shard.
	Context("when a shard's primary owns no slots but keeps its replica", Label("empty-shard"), func() {
		const clusterName = "valkeycluster-empty-shard-e2e"
		const keyPrefix = "e2e:emptyshard"
		const seedKeys = 300

		AfterEach(func() {
			collectOnFailure(clusterName)
			deleteCluster(clusterName)
		})

		// shell runs a script in the server container of pod with the probe
		// credentials unset, so valkey-cli uses the declared open default user.
		shell := func(pod, script string) (string, error) {
			return utils.Run(exec.Command("kubectl", "exec", pod, "-c", "server", "--",
				"sh", "-c", "unset VALKEYCLI_USER VALKEYCLI_AUTH REDISCLI_AUTH; "+script))
		}

		// slotsOf reads the node's own CLUSTER NODES. It returns the slots the
		// node owns and the IDs of the other primaries that own slots and are
		// not failing.
		slotsOf := func(g Gomega, pod string) (owned []int, primaries []string) {
			out, err := shell(pod, "valkey-cli CLUSTER NODES")
			g.Expect(err).NotTo(HaveOccurred())
			nodes := valkey.ParseClusterNodes(out)
			self := valkey.FindMyself(nodes)
			g.Expect(self).NotTo(BeNil(), "no own line in CLUSTER NODES of %s", pod)
			for _, r := range self.Slots {
				for slot := r.Start; slot <= r.End; slot++ {
					owned = append(owned, slot)
				}
			}
			for _, node := range nodes {
				if node.IsPrimary() && !node.IsMyself() && !node.IsFailing() && len(node.Slots) > 0 {
					primaries = append(primaries, node.Id)
				}
			}
			return owned, primaries
		}

		It("names the shard and rebalances slots back onto it", func() {
			primary := podFor(clusterName, 3, 0)
			replica := podFor(clusterName, 3, 1)

			By("creating a 4-shard cluster with 1 replica")
			applyCluster(fmt.Sprintf(`apiVersion: valkey.io/v1alpha1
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
  shards: 4
  replicasPerShard: 1
`, clusterName))

			By("waiting for the cluster to become Ready")
			waitForReady(clusterName)

			By("seeding keys across all shards")
			Eventually(func(g Gomega) {
				g.Expect(utils.WriteValkeyKeys(podFor(clusterName, 0, 0), keyPrefix, seedKeys, cliOpts)).To(Succeed())
			}).Should(Succeed())

			By("draining shard 3's primary by hand while the operator is paused")
			withOperatorPaused(func() {
				// CLUSTER MIGRATESLOTS, the command the operator's own drain
				// sends, moves the node's slots to the other primaries. Unlike
				// valkey-cli --cluster rebalance, it needs neither every node to
				// agree on the slot map first nor a replica ack for each slot. A
				// move fails on its own while its destination does not yet know
				// this node or see it owning the slots, so the slots still owned
				// are sent again; while a move runs, the node rejects the resend.
				Eventually(func(g Gomega) {
					owned, primaries := slotsOf(g, primary)
					if len(owned) > 0 {
						g.Expect(primaries).NotTo(BeEmpty(), "%s sees no other primary to move its slots to", primary)
						args := []string{"valkey-cli", "-e", "CLUSTER", "MIGRATESLOTS"}
						for i, id := range primaries {
							part := owned[i*len(owned)/len(primaries) : (i+1)*len(owned)/len(primaries)]
							if len(part) == 0 {
								continue
							}
							args = append(args, "SLOTSRANGE")
							for _, r := range valkey.SlotsToRanges(part) {
								args = append(args, strconv.Itoa(r.Start), strconv.Itoa(r.End))
							}
							args = append(args, "NODE", id)
						}
						out, err := shell(primary, strings.Join(args, " "))
						g.Expect(err).NotTo(HaveOccurred(), out)
					}
					g.Expect(owned).To(BeEmpty(), "%s still owns slots", primary)
					info, err := shell(primary, "valkey-cli INFO replication")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(info).To(ContainSubstring("role:master"))
					g.Expect(info).To(ContainSubstring("connected_slaves:1"))
					info, err = shell(replica, "valkey-cli INFO replication")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(info).To(ContainSubstring("master_link_status:up"))
				}).Should(Succeed())
			})

			By("waiting for the status to name the shard being refilled")
			// Shard 3 is the only shard under its share, so every batch
			// goes to it and the message names it throughout.
			Eventually(func(g Gomega) {
				cr, err := utils.GetValkeyClusterStatus(clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				ready := utils.FindCondition(cr.Status.Conditions, valkeyiov1alpha1.ConditionReady)
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring("Rebalancing slots onto shard 3"))
			}, 2*time.Minute).Should(Succeed())

			By("waiting for the cluster to return to Ready with slots back on shard 3")
			waitForReady(clusterName)
			Eventually(func(g Gomega) {
				owned, _ := slotsOf(g, primary)
				g.Expect(len(owned)).To(BeNumerically(">=", 4095))
			}).Should(Succeed())

			By("verifying no keys were lost")
			Eventually(func(g Gomega) {
				found, err := utils.CountValkeyKeys(podFor(clusterName, 0, 0), keyPrefix, seedKeys, cliOpts)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(found).To(Equal(seedKeys))
			}).Should(Succeed())
		})
	})

	// Two of three primaries are lost one after another. Depending on timing,
	// the second dies before or after the first shard is recovered, so quorum is
	// either lost or already restored when it is detected. The replicas have
	// native failover disabled, so every promotion is the operator's: a shard
	// that recovered on its own once quorum returned would hide one the operator
	// stranded.
	Context("when primaries are lost one after another", Label("quorum-loss"), func() {
		const clusterName = "valkeycluster-quorum-loss-e2e"
		// Shards 0 and 1 lose their primaries; shard 2's stays up and reports
		// the failures.
		lostShards := []int{0, 1}

		AfterEach(func() {
			collectOnFailure(clusterName)
			deleteCluster(clusterName)
		})

		It("promotes the orphaned replicas and serves all slots again", func() {
			By("creating a 3-shard cluster with 1 replica and no persistence (native failover disabled)")
			applyCluster(fmt.Sprintf(`apiVersion: valkey.io/v1alpha1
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
  config:
    cluster-replica-no-failover: "yes"
`, clusterName))

			By("waiting for the cluster to become Ready")
			waitForReady(clusterName)

			By("confirming the primaries are at node-index 0")
			// The scenario deletes node-index 0 of each lost shard, so a primary
			// that has moved would make the deletion target a replica instead.
			for _, shard := range lostShards {
				Eventually(func(g Gomega) {
					role, err := roleOf(clusterName, shard, 0)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(role).To(Equal("primary"))
				}).Should(Succeed())
			}

			By("confirming the replicas report native failover disabled")
			for _, shard := range lostShards {
				out, err := utils.ValkeyCLI(podFor(clusterName, shard, 1), cliOpts, "CLUSTER", "NODES")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(MatchRegexp(`(?m)^\S+ \S+ myself,\S*nofailover\s`), "replica of shard %d does not report nofailover", shard)
			}

			By("stopping the primaries from handing off on SIGTERM")
			// The operator sets shutdown-on-sigterm failover, so a terminating
			// primary hands the shard to its replica. "now" skips that wait, and
			// "nosave" suppresses any final RDB.
			for _, shard := range lostShards {
				_, err := utils.ValkeyCLI(podFor(clusterName, shard, 0), cliOpts,
					"CONFIG", "SET", "shutdown-on-sigterm", `"nosave now"`)
				Expect(err).NotTo(HaveOccurred())
			}
			firstId, err := utils.ValkeyCLI(podFor(clusterName, lostShards[0], 0), cliOpts, "CLUSTER", "MYID")
			Expect(err).NotTo(HaveOccurred())
			firstId = strings.TrimSpace(firstId)

			By("force-deleting the first primary pod")
			forceDelete := func(pod string) {
				GinkgoHelper()
				_, err := utils.Run(exec.Command("kubectl", "delete", "pod", pod, "--force", "--grace-period=0"))
				Expect(err).NotTo(HaveOccurred())
			}
			forceDelete(podFor(clusterName, lostShards[0], 0))

			By("waiting until the first primary is failed or already replaced")
			// Deleting the second primary only once the first is down makes the
			// failures land in different scrapes. A promotion that restores
			// quorum must then not strand the shard detected after it.
			Eventually(func(g Gomega) {
				if role, err := roleOf(clusterName, lostShards[0], 1); err == nil && role == "primary" {
					return
				}
				out, err := utils.ValkeyCLI(podFor(clusterName, 2, 0), cliOpts, "CLUSTER", "NODES")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(MatchRegexp(`(?m)^`+firstId+` \S+ (\S+,)?fail\??(,|\s)`), "shard 2 does not report the first primary failed yet")
			}).Should(Succeed())

			By("force-deleting the second primary pod")
			forceDelete(podFor(clusterName, lostShards[1], 0))

			By("waiting for the orphaned replicas to be promoted")
			// With native failover disabled, each shard recovers only through
			// the operator's takeover, whether or not quorum holds at the time.
			Eventually(func(g Gomega) {
				for _, shard := range lostShards {
					role, err := roleOf(clusterName, shard, 1)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(role).To(Equal("primary"),
						"shard %d replica should be promoted", shard)
				}
			}).Should(Succeed())

			By("waiting for the cluster to become Ready again")
			waitForReady(clusterName)

			By("verifying the whole keyspace is served")
			// Data could be lost here (no persistence, and the primaries were
			// killed without a hand-off), so slot coverage is what recovery means.
			Eventually(func(g Gomega) {
				out, err := utils.ValkeyCLI(podFor(clusterName, 2, 0), cliOpts, "CLUSTER", "INFO")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring("cluster_state:ok"))
				g.Expect(out).To(ContainSubstring("cluster_slots_ok:16384"))
			}).Should(Succeed())
		})
	})

	// Without persistence the server container of a crashed primary restarts in
	// place with its emptyDir, reloads nodes.conf and would come back as the
	// same node with an empty dataset, and its replica would full-sync to
	// nothing. The start script drops that identity instead, so the replica is
	// promoted and keeps the shard's data, and the restarted node rejoins as its
	// replica.
	Context("when a primary's server crashes without persistence", Label("primary-crash"), func() {
		const clusterName = "valkeycluster-primary-crash-e2e"
		const keyPrefix = "e2e:crash"
		const seedKeys = 60

		AfterEach(func() {
			collectOnFailure(clusterName)
			deleteCluster(clusterName)
		})

		// restartsOf reads the restart count of the server container of a pod.
		restartsOf := func(g Gomega, pod string) int {
			out, err := utils.Run(exec.Command("kubectl", "get", "pod", pod, "-o",
				`jsonpath={.status.containerStatuses[?(@.name=="server")].restartCount}`))
			g.Expect(err).NotTo(HaveOccurred())
			n, err := strconv.Atoi(strings.TrimSpace(out))
			g.Expect(err).NotTo(HaveOccurred(), out)
			return n
		}

		It("keeps the shard's data and rejoins the restarted node as a replica", func() {
			primary := podFor(clusterName, 0, 0)
			replica := podFor(clusterName, 0, 1)

			By("creating a 3-shard cluster with 1 replica and no persistence")
			applyCluster(fmt.Sprintf(`apiVersion: valkey.io/v1alpha1
kind: ValkeyCluster
metadata:
  name: %s
spec:
  shards: 3
  replicasPerShard: 1
  acl:
    users:
      - name: default
        password:
          type: Any
        permissions: "~* &* +@all"
  config:
    enable-debug-command: local
`, clusterName))

			By("waiting for the cluster to become Ready")
			waitForReady(clusterName)

			By("seeding keys across all shards")
			// Few enough writes that no default save rule fires: a snapshot
			// would mask the empty restart this test is about.
			Eventually(func(g Gomega) {
				g.Expect(utils.WriteValkeyKeys(primary, keyPrefix, seedKeys, cliOpts)).To(Succeed())
			}).Should(Succeed())

			By("recording shard 0's key count once the replica has it")
			var keysBefore, restartsBefore int
			Eventually(func(g Gomega) {
				keysBefore = dbsizeOf(g, primary)
				g.Expect(keysBefore).To(BeNumerically(">", 0))
				g.Expect(dbsizeOf(g, replica)).To(Equal(keysBefore))
				restartsBefore = restartsOf(g, primary)
			}).Should(Succeed())

			By("crashing shard 0's primary server")
			// The connection dies with the server, so the command itself fails.
			_, _ = utils.ValkeyCLI(primary, cliOpts, "DEBUG", "SEGFAULT")

			By("waiting for the server container to restart in place")
			Eventually(func(g Gomega) {
				g.Expect(restartsOf(g, primary)).To(BeNumerically(">", restartsBefore))
			}, 2*time.Minute).Should(Succeed())

			By("waiting for the cluster to return to Ready")
			waitForReady(clusterName)

			By("verifying the former replica is the primary and kept every key")
			Eventually(func(g Gomega) {
				role, err := roleOf(clusterName, 0, 1)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(role).To(Equal("primary"))
				g.Expect(dbsizeOf(g, replica)).To(Equal(keysBefore))
			}).Should(Succeed())

			By("verifying the restarted node rejoined as its replica with the same keys")
			Eventually(func(g Gomega) {
				role, err := roleOf(clusterName, 0, 0)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(role).To(Equal("replica"))
				g.Expect(dbsizeOf(g, primary)).To(Equal(keysBefore))
			}).Should(Succeed())

			By("verifying no keys were lost")
			Eventually(func(g Gomega) {
				found, err := utils.CountValkeyKeys(podFor(clusterName, 1, 0), keyPrefix, seedKeys, cliOpts)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(found).To(Equal(seedKeys))
			}).Should(Succeed())
		})
	})

	// When every primary is lost at once, the recreated primary pods start
	// before any replica is promoted, so no primary is reachable when the
	// operator introduces them to the cluster. They must still join the existing
	// cluster, not form a separate one around one of themselves, and be attached
	// as replicas of the promoted primaries.
	Context("when every primary is lost at once", Label("all-primaries-lost"), func() {
		const clusterName = "valkeycluster-all-primaries-lost-e2e"
		const shards = 3
		const keyCount = 150
		const keyPrefix = "e2e:allprimaries"

		AfterEach(func() {
			collectOnFailure(clusterName)
			deleteCluster(clusterName)
		})

		It("re-forms one cluster when every primary's StatefulSet is deleted at once", func() {
			By("creating a 3-shard cluster with 1 replica and no persistence")
			// A long cluster-node-timeout delays the replica promotions well past
			// the recreated pods' start, so they are introduced to the cluster
			// while no primary is reachable.
			applyCluster(fmt.Sprintf(`apiVersion: valkey.io/v1alpha1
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
  shards: %d
  replicasPerShard: 1
  config:
    cluster-node-timeout: "60000"
`, clusterName, shards))

			By("waiting for the cluster to become Ready")
			waitForReady(clusterName)

			By("finding each shard's primary and replica")
			// The scenario deletes node-index 0 of each shard, so confirm that
			// it holds the primary.
			primaries := make([]string, shards)
			replicas := make([]string, shards)
			for shard := range shards {
				primaries[shard], replicas[shard] = podFor(clusterName, shard, 0), podFor(clusterName, shard, 1)
				Eventually(func(g Gomega) {
					role, err := roleOf(clusterName, shard, 0)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(role).To(Equal("primary"))
				}).Should(Succeed())
			}

			By("writing test keys across the cluster")
			Eventually(func(g Gomega) {
				g.Expect(utils.WriteValkeyKeys(primaries[0], keyPrefix, keyCount, cliOpts)).To(Succeed())
			}).Should(Succeed())

			By("waiting for every replica to hold its primary's keys")
			Eventually(func(g Gomega) {
				for shard := range shards {
					primaryKeys, err := utils.ValkeyCLI(primaries[shard], cliOpts, "DBSIZE")
					g.Expect(err).NotTo(HaveOccurred(), primaryKeys)
					replicaKeys, err := utils.ValkeyCLI(replicas[shard], cliOpts, "DBSIZE")
					g.Expect(err).NotTo(HaveOccurred(), replicaKeys)
					g.Expect(strings.TrimSpace(primaryKeys)).NotTo(Equal("0"), "shard %d got none of the test keys", shard)
					g.Expect(replicaKeys).To(Equal(primaryKeys), "shard %d's replica is not in sync", shard)
				}
			}).Should(Succeed())

			By("stopping the primaries from handing off on SIGTERM")
			// With the operator's shutdown-on-sigterm failover, a terminating
			// primary can hand its slots to its replica before it exits, leaving
			// a reachable primary to introduce the recreated pods to.
			for _, pod := range primaries {
				out, err := utils.ValkeyCLI(pod, cliOpts, "CONFIG", "SET", "shutdown-on-sigterm", `"nosave now"`)
				Expect(err).NotTo(HaveOccurred(), out)
			}

			By("deleting every primary's StatefulSet at once")
			jsonpath := func(pod, path string) string {
				out, err := utils.Run(exec.Command("kubectl", "get", "pod", pod, "-o", "jsonpath="+path))
				Expect(err).NotTo(HaveOccurred())
				return strings.TrimSpace(out)
			}
			replicaIDs := make([]string, 0, shards)
			for _, pod := range replicas {
				out, err := utils.ValkeyCLI(pod, cliOpts, "CLUSTER", "MYID")
				Expect(err).NotTo(HaveOccurred(), out)
				replicaIDs = append(replicaIDs, strings.TrimSpace(out))
			}
			oldUIDs := make(map[string]string, shards)
			var statefulSets []string
			for _, pod := range primaries {
				oldUIDs[pod] = jsonpath(pod, "{.metadata.uid}")
				sts := jsonpath(pod, `{.metadata.ownerReferences[?(@.kind=="StatefulSet")].name}`)
				Expect(sts).NotTo(BeEmpty(), "pod %s has no StatefulSet owner", pod)
				statefulSets = append(statefulSets, sts)
			}
			for _, sts := range statefulSets {
				_, err := utils.Run(exec.Command("kubectl", "delete", "statefulset", sts, "--wait=false"))
				Expect(err).NotTo(HaveOccurred())
			}

			By("waiting for the primary pods to be recreated")
			// The status still reads Ready right after the deletion, so wait for
			// the replacement pods before waiting for Ready.
			Eventually(func(g Gomega) {
				for _, pod := range primaries {
					out, err := utils.Run(exec.Command("kubectl", "get", "pod", pod, "-o",
						`jsonpath={.metadata.uid} {.status.containerStatuses[?(@.name=="server")].ready}`))
					g.Expect(err).NotTo(HaveOccurred())
					fields := strings.Fields(out)
					g.Expect(fields).To(HaveLen(2), "pod %s has no server container status yet", pod)
					g.Expect(fields[0]).NotTo(Equal(oldUIDs[pod]), "pod %s has not been recreated yet", pod)
					g.Expect(fields[1]).To(Equal("true"), "pod %s is not ready", pod)
				}
			}, 5*time.Minute, 2*time.Second).Should(Succeed())

			By("checking the recreated pods join the existing cluster before any replica is promoted")
			// The scenario under test needs every primary to be down when the
			// recreated pods are MEETed. If a replica wins the race, the test
			// would pass without exercising it, so stop instead. A recreated pod
			// that knows a surviving replica joined the existing cluster rather
			// than only meeting the other recreated pods.
			Eventually(func(g Gomega) {
				for _, pod := range replicas {
					info, err := utils.ValkeyCLI(pod, cliOpts, "INFO", "replication")
					g.Expect(err).NotTo(HaveOccurred(), info)
					if strings.Contains(info, "role:master") {
						StopTrying(fmt.Sprintf("replica %s was promoted before every recreated pod joined the cluster; "+
							"raise cluster-node-timeout", pod)).Now()
					}
				}
				for _, pod := range primaries {
					nodes, err := utils.ValkeyCLI(pod, cliOpts, "CLUSTER", "NODES")
					g.Expect(err).NotTo(HaveOccurred(), nodes)
					g.Expect(replicaIDs).To(ContainElement(Satisfy(func(id string) bool {
						return strings.Contains(nodes, id)
					})), "pod %s has not joined the existing cluster yet", pod)
				}
			}, time.Minute, time.Second).Should(Succeed())

			By("waiting for the cluster to become Ready again")
			Eventually(func(g Gomega) {
				cr, err := utils.GetValkeyClusterStatus(clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady),
					"cluster state: %s, reason: %s: %s", ptr.Deref(cr.Status.State, ""), ptr.Deref(cr.Status.Reason, ""), ptr.Deref(cr.Status.Message, ""))
				g.Expect(ptr.Deref(cr.Status.ReadyShards, 0)).To(Equal(int32(shards)))
			}, 8*time.Minute, 5*time.Second).Should(Succeed(), "cluster did not recover after every primary was replaced")

			By("verifying every node is in the same cluster")
			Eventually(func(g Gomega) {
				for _, pod := range append(append([]string{}, primaries...), replicas...) {
					info, err := utils.ValkeyCLI(pod, cliOpts, "CLUSTER", "INFO")
					g.Expect(err).NotTo(HaveOccurred(), info)
					g.Expect(info).To(ContainSubstring("cluster_state:ok"), "pod %s", pod)
					g.Expect(info).To(ContainSubstring(fmt.Sprintf("cluster_known_nodes:%d", 2*shards)), "pod %s", pod)
				}
			}).Should(Succeed())

			By("verifying every test key survived")
			// The original replicas were never deleted; -c follows redirects
			// from there to whichever node now serves each shard.
			Eventually(func(g Gomega) {
				found, err := utils.CountValkeyKeys(replicas[0], keyPrefix, keyCount, cliOpts)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(found).To(Equal(keyCount), "test keys were lost after every primary was replaced")
			}, time.Minute).Should(Succeed())
		})
	})

	// A primary deleted during a scale-out leaves its replicas following it
	// until one is promoted. The new shards' primaries join in that window and
	// must not be given the deleted primary's slots: with higher config epochs
	// they would win them from the replica, which holds every key.
	Context("when a primary is deleted during a scale-out", Label("scale-out-primary-deleted"), func() {
		const clusterName = "valkeycluster-scaleout-delete-e2e"
		const keyCount = 300
		const keyPrefix = "e2e:scaleoutdelete"

		AfterEach(func() {
			collectOnFailure(clusterName)
			deleteCluster(clusterName)
		})

		It("keeps the deleted primary's keys for its promoted replica", func() {
			By("creating a 1-shard cluster with 2 replicas and no persistence")
			// A long cluster-node-timeout delays the replica promotion well past
			// the new shards' start, so they join while the primary is gone.
			applyCluster(fmt.Sprintf(`apiVersion: valkey.io/v1alpha1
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
  replicasPerShard: 2
  config:
    cluster-node-timeout: "60000"
`, clusterName))

			By("waiting for the cluster to become Ready")
			waitForReady(clusterName)

			primary := podFor(clusterName, 0, 0)
			replicas := []string{podFor(clusterName, 0, 1), podFor(clusterName, 0, 2)}
			Eventually(func(g Gomega) {
				role, err := roleOf(clusterName, 0, 0)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(role).To(Equal("primary"))
			}).Should(Succeed())

			By("writing test keys")
			Eventually(func(g Gomega) {
				g.Expect(utils.WriteValkeyKeys(primary, keyPrefix, keyCount, cliOpts)).To(Succeed())
			}).Should(Succeed())

			By("waiting for both replicas to hold every key")
			Eventually(func(g Gomega) {
				for _, pod := range replicas {
					out, err := utils.ValkeyCLI(pod, cliOpts, "DBSIZE")
					g.Expect(err).NotTo(HaveOccurred(), out)
					g.Expect(strings.TrimSpace(out)).To(Equal(strconv.Itoa(keyCount)), "replica %s is not in sync", pod)
				}
			}).Should(Succeed())

			By("stopping the primary from handing off on SIGTERM")
			// A hand-off would leave a reachable primary owning the slots, and the
			// window under test would not open.
			out, err := utils.ValkeyCLI(primary, cliOpts, "CONFIG", "SET", "shutdown-on-sigterm", `"nosave now"`)
			Expect(err).NotTo(HaveOccurred(), out)

			replicaIDs := make([]string, 0, len(replicas))
			for _, pod := range replicas {
				out, err := utils.ValkeyCLI(pod, cliOpts, "CLUSTER", "MYID")
				Expect(err).NotTo(HaveOccurred(), out)
				replicaIDs = append(replicaIDs, strings.TrimSpace(out))
			}

			By("scaling out to 4 shards and force-deleting the primary pod")
			const shards = 4
			_, err = utils.Run(exec.Command("kubectl", "patch", "valkeycluster", clusterName, "--type=merge",
				"-p", fmt.Sprintf(`{"spec":{"shards":%d}}`, shards)))
			Expect(err).NotTo(HaveOccurred())
			_, err = utils.Run(exec.Command("kubectl", "delete", "pod", primary, "--grace-period=0", "--force"))
			Expect(err).NotTo(HaveOccurred())

			By("checking the new shards' primaries join before a replica is promoted")
			// The scenario needs the new primaries in the cluster while the
			// deleted primary's replicas still follow it. If a replica wins the
			// race, the test would pass without exercising it, so stop instead.
			Eventually(func(g Gomega) {
				for shard := 1; shard < shards; shard++ {
					nodes, err := utils.ValkeyCLI(podFor(clusterName, shard, 0), cliOpts, "CLUSTER", "NODES")
					g.Expect(err).NotTo(HaveOccurred(), nodes)
					g.Expect(replicaIDs).To(ContainElement(Satisfy(func(id string) bool {
						return strings.Contains(nodes, id)
					})), "shard %d's primary has not joined the cluster yet", shard)
				}
				// Read the roles after the joins, so a replica still following
				// here was not promoted before any of them.
				for _, pod := range replicas {
					info, err := utils.ValkeyCLI(pod, cliOpts, "INFO", "replication")
					g.Expect(err).NotTo(HaveOccurred(), info)
					if strings.Contains(info, "role:master") {
						StopTrying(fmt.Sprintf("replica %s was promoted before the new shards joined the cluster; "+
							"raise cluster-node-timeout", pod)).Now()
					}
				}
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("waiting for the cluster to become Ready with 4 shards")
			Eventually(func(g Gomega) {
				cr, err := utils.GetValkeyClusterStatus(clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady),
					"cluster state: %s, reason: %s: %s", ptr.Deref(cr.Status.State, ""), ptr.Deref(cr.Status.Reason, ""), ptr.Deref(cr.Status.Message, ""))
				g.Expect(ptr.Deref(cr.Status.ReadyShards, 0)).To(Equal(int32(shards)))
			}, 8*time.Minute, 5*time.Second).Should(Succeed(), "cluster did not recover from the deleted primary")

			By("verifying every test key survived")
			// The replicas were never deleted; -c follows redirects from there
			// to whichever shard now serves each key.
			Eventually(func(g Gomega) {
				found, err := utils.CountValkeyKeys(replicas[0], keyPrefix, keyCount, cliOpts)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(found).To(Equal(keyCount), "test keys were lost after the primary was deleted during the scale-out")
			}, time.Minute).Should(Succeed())
		})
	})

	// Scale-in drains an excess shard before deleting it. When the shard's
	// primary crashes during the drain, its replica holds the only other copy of
	// the slots that have not moved yet. The operator keeps the replica, which is
	// promoted, and the drain continues from it.
	Context("when an excess shard's primary crashes during scale-in", Label("scale-in-crash"), func() {
		const clusterName = "valkeycluster-scale-in-crash-e2e"
		const keyPrefix = "e2e:scalein-crash"
		const seedKeys = 60

		AfterEach(func() {
			collectOnFailure(clusterName)
			deleteCluster(clusterName)
		})

		It("keeps the shard's replica, drains from it and loses no keys", func() {
			primary := podFor(clusterName, 2, 0)
			replica := podFor(clusterName, 2, 1)

			By("creating a 3-shard cluster with 1 replica and no persistence")
			applyCluster(fmt.Sprintf(`apiVersion: valkey.io/v1alpha1
kind: ValkeyCluster
metadata:
  name: %s
spec:
  shards: 3
  replicasPerShard: 1
  acl:
    users:
      - name: default
        password:
          type: Any
        permissions: "~* &* +@all"
  config:
    enable-debug-command: local
`, clusterName))

			By("waiting for the cluster to become Ready")
			waitForReady(clusterName)

			By("seeding keys across all shards")
			// Few enough writes that no default save rule fires: a snapshot
			// would mask the empty restart this test is about.
			Eventually(func(g Gomega) {
				g.Expect(utils.WriteValkeyKeys(podFor(clusterName, 0, 0), keyPrefix, seedKeys, cliOpts)).To(Succeed())
			}).Should(Succeed())

			By("waiting for shard 2's replica to hold the shard's keys")
			var replicaIP string
			Eventually(func(g Gomega) {
				keys := dbsizeOf(g, primary)
				g.Expect(keys).To(BeNumerically(">", 0))
				g.Expect(dbsizeOf(g, replica)).To(Equal(keys))
				out, err := utils.Run(exec.Command("kubectl", "get", "pod", replica, "-o", "jsonpath={.status.podIP}"))
				g.Expect(err).NotTo(HaveOccurred())
				replicaIP = strings.TrimSpace(out)
				g.Expect(replicaIP).NotTo(BeEmpty())
			}).Should(Succeed())

			By("crashing shard 2's primary server")
			// The connection dies with the server, so the command itself fails.
			_, _ = utils.ValkeyCLI(primary, cliOpts, "DEBUG", "SEGFAULT")

			By("scaling in to 2 shards while the primary is down")
			// The restarted container waits at least one cluster-node-timeout
			// for the replica hand-off, so the first scale-in reconcile cannot
			// reach the primary.
			_, err := utils.Run(exec.Command("kubectl", "patch", "valkeycluster", clusterName,
				"--type=merge", "-p", `{"spec":{"shards":2}}`))
			Expect(err).NotTo(HaveOccurred())

			By("verifying the drain continues from the promoted replica")
			// The primary is down from before the scale-in, so the first batch
			// already comes from the replica. Later batches may be folded into
			// that first event.
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "get", "events", "--field-selector",
					fmt.Sprintf("reason=SlotsDraining,involvedObject.name=%s", clusterName),
					"-o", "jsonpath={.items[*].message}"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring(fmt.Sprintf("from %s to", replicaIP)))
			}, 5*time.Minute).Should(Succeed())

			By("waiting for shard 2's ValkeyNodes to be deleted")
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "get", "valkeynodes", "-l",
					fmt.Sprintf("valkey.io/cluster=%s,valkey.io/shard-index=2", clusterName), "-o", "name"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(out)).To(BeEmpty())
			}, 5*time.Minute).Should(Succeed())

			By("waiting for the cluster to return to Ready")
			waitForReady(clusterName)

			By("verifying no keys were lost")
			Eventually(func(g Gomega) {
				found, err := utils.CountValkeyKeys(podFor(clusterName, 0, 0), keyPrefix, seedKeys, cliOpts)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(found).To(Equal(seedKeys))
			}).Should(Succeed())
		})
	})

	// A Deployment creates the replacement of a deleted pod at once, while the
	// old pod runs its preStop hook and shutdown. For that time two pods carry
	// the node's labels, and the old primary still serves with all the slots.
	// The operator keeps it in the topology until it exits, attaches the
	// replacements to it, and lets the shutdown failover hand the slots and
	// the data to a synced replacement.
	Context("when a Deployment replaces pods that are still terminating", Label("terminating-pods"), func() {
		const clusterName = "valkeycluster-terminating-pods-e2e"
		const keyPrefix = "e2e:terminating"
		const seedKeys = 300

		AfterEach(func() {
			collectOnFailure(clusterName)
			deleteCluster(clusterName)
		})

		type pod struct {
			name, ip    string
			terminating bool
		}
		// podsAt lists the pods of a (shard, node) position.
		podsAt := func(g Gomega, shard, node int) []pod {
			out, err := utils.Run(exec.Command("kubectl", "get", "pods",
				"-l", fmt.Sprintf("%s=%s,%s=%d,%s=%d", controller.LabelCluster, clusterName, controller.LabelShardIndex, shard, controller.LabelNodeIndex, node),
				"-o", `jsonpath={range .items[*]}{.metadata.name} {.status.podIP} {.metadata.deletionTimestamp}{"\n"}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			var pods []pod
			for _, line := range utils.GetNonEmptyLines(out) {
				fields := strings.Fields(line)
				p := pod{name: fields[0], terminating: len(fields) > 2}
				if len(fields) > 1 {
					p.ip = fields[1]
				}
				pods = append(pods, p)
			}
			return pods
		}
		// livePod returns the one pod of a position that is not terminating.
		livePod := func(g Gomega, shard, node int) pod {
			var live []pod
			for _, p := range podsAt(g, shard, node) {
				if !p.terminating {
					live = append(live, p)
				}
			}
			g.Expect(live).To(HaveLen(1))
			return live[0]
		}
		podReady := func(g Gomega, name string) bool {
			out, err := utils.Run(exec.Command("kubectl", "get", "pod", name,
				"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out) == "True"
		}
		deletePod := func(name string) {
			GinkgoHelper()
			_, err := utils.Run(exec.Command("kubectl", "delete", "pod", name, "--wait=false"))
			Expect(err).NotTo(HaveOccurred())
		}
		replication := func(g Gomega, podName string) string {
			out, err := utils.ValkeyCLI(podName, cliOpts, "INFO", "replication")
			g.Expect(err).NotTo(HaveOccurred())
			return out
		}

		It("attaches the replacements to the terminating primary and keeps the data", func() {
			By("creating a one-shard Deployment cluster whose pods take a minute to terminate")
			applyCluster(fmt.Sprintf(`apiVersion: valkey.io/v1alpha1
kind: ValkeyCluster
metadata:
  name: %s
spec:
  shards: 1
  replicasPerShard: 1
  exporter:
    enabled: false
  acl:
    users:
      - name: default
        password:
          type: Any
        permissions: "+@all ~* &*"
  workloadType: Deployment
  terminationGracePeriodSeconds: 90
  containers:
    - name: server
      lifecycle:
        preStop:
          exec:
            command: ["sleep", "60"]
`, clusterName))

			By("waiting for the cluster to become Ready")
			waitForReady(clusterName)
			var primaryPos, replicaPos int
			Eventually(func(g Gomega) {
				role, err := roleOf(clusterName, 0, 0)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(role).To(BeElementOf("primary", "replica"))
				if role == "primary" {
					primaryPos, replicaPos = 0, 1
				} else {
					primaryPos, replicaPos = 1, 0
				}
			}).Should(Succeed())
			var primary, replica pod
			Eventually(func(g Gomega) {
				primary = livePod(g, 0, primaryPos)
				replica = livePod(g, 0, replicaPos)
				g.Expect(replication(g, replica.name)).To(ContainSubstring("master_link_status:up"))
			}).Should(Succeed())

			By("seeding keys")
			Eventually(func(g Gomega) {
				g.Expect(utils.WriteValkeyKeys(primary.name, keyPrefix, seedKeys, cliOpts)).To(Succeed())
			}).Should(Succeed())

			By("deleting the replica pod and waiting for its replacement to answer")
			deletePod(replica.name)
			var newReplica pod
			Eventually(func(g Gomega) {
				newReplica = livePod(g, 0, replicaPos)
				g.Expect(newReplica.name).NotTo(Equal(replica.name))
				g.Expect(podReady(g, newReplica.name)).To(BeTrue())
			}, 2*time.Minute).Should(Succeed())

			By("deleting the primary pod while the old one keeps serving through its preStop")
			deletePod(primary.name)
			var newPrimaryPod pod
			Eventually(func(g Gomega) {
				newPrimaryPod = livePod(g, 0, primaryPos)
				g.Expect(newPrimaryPod.name).NotTo(Equal(primary.name))
				g.Expect(newPrimaryPod.ip).NotTo(BeEmpty())
			}).Should(Succeed())

			By("verifying the node status keeps the terminating primary and both replacements follow it")
			Eventually(func(g Gomega) {
				n, err := utils.GetValkeyNodeStatus(fmt.Sprintf("%s-0-%d", clusterName, primaryPos))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(n.Status.PodIP).To(Equal(newPrimaryPod.ip))
				g.Expect(n.Status.TerminatingPodIPs).To(ConsistOf(primary.ip))
				for _, p := range []pod{newReplica, newPrimaryPod} {
					info := replication(g, p.name)
					g.Expect(info).To(ContainSubstring("role:slave"))
					g.Expect(info).To(ContainSubstring("master_host:" + primary.ip))
				}
			}, time.Minute).Should(Succeed())

			By("waiting for the old pods to exit and the cluster to return to Ready")
			Eventually(func(g Gomega) {
				for _, pos := range []int{0, 1} {
					for _, p := range podsAt(g, 0, pos) {
						g.Expect(p.terminating).To(BeFalse(), "%s is still terminating", p.name)
					}
				}
			}, 4*time.Minute).Should(Succeed())
			waitForReady(clusterName)

			By("verifying the slots and the keys stayed in the shard")
			Eventually(func(g Gomega) {
				found, err := utils.CountValkeyKeys(newReplica.name, keyPrefix, seedKeys, cliOpts)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(found).To(Equal(seedKeys))
			}).Should(Succeed())
		})
	})
})
