//go:build e2e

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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/test/utils"
)

// A user whose password Secret is missing must not stop topology work or block
// ACL changes for other users. Existing broken users keep their previous
// password hashes, new broken users are omitted, Degraded names each broken
// user, and other user additions, edits, and removals apply live on the nodes.
var _ = Describe("ValkeyCluster users ACL", Ordered, Label("ValkeyCluster", "ACL"), func() {
	const (
		clusterName = "valkeycluster-users-secret"
		aliceSecret = "users-secret-alice-pw"
		bobSecret   = "users-secret-bob-pw"
		carolSecret = "users-secret-carol-pw"
	)

	manifest := func(shards int, users string) string {
		return fmt.Sprintf(`apiVersion: valkey.io/v1alpha1
kind: ValkeyCluster
metadata:
  name: %s
spec:
  shards: %d
  replicasPerShard: 0
  acl:
    users:
%s`, clusterName, shards, users)
	}
	userBlock := func(name, secret string) string {
		return fmt.Sprintf(`      - name: %s
        password:
          secret:
            name: %s
            keys: [current]
        commands:
          allow: ["@read", "@connection"]
`, name, secret)
	}
	apply := func(body string) {
		file := filepath.Join(os.TempDir(), clusterName+".yaml")
		Expect(os.WriteFile(file, []byte(body), 0644)).To(Succeed())
		defer os.Remove(file)
		_, err := utils.Run(exec.Command("kubectl", "apply", "-f", file))
		Expect(err).NotTo(HaveOccurred(), "Failed to apply ValkeyCluster CR")
	}
	clusterStatus := func(g Gomega) (*valkeyiov1alpha1.ValkeyCluster, *metav1.Condition) {
		cr, err := utils.GetValkeyClusterStatus(clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		return cr, utils.FindCondition(cr.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	}

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			utils.CollectDebugInfo(namespace)
		}
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "valkeycluster", clusterName, "--ignore-not-found=true", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "secret", aliceSecret, bobSecret, carolSecret, "--ignore-not-found=true"))
	})

	It("keeps scaling out while a user password Secret is missing", func() {
		By("creating a cluster with one user whose Secret exists")
		_, _ = utils.Run(exec.Command("kubectl", "delete", "valkeycluster", clusterName, "--ignore-not-found=true"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "secret", aliceSecret, bobSecret, carolSecret, "--ignore-not-found=true"))
		_, err := utils.Run(exec.Command("kubectl", "create", "secret", "generic", aliceSecret, "--from-literal=current=alice-current"))
		Expect(err).NotTo(HaveOccurred())
		apply(manifest(2, userBlock("alice", aliceSecret)))

		Eventually(func(g Gomega) {
			cr, _ := clusterStatus(g)
			g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady))
			g.Expect(ptr.Deref(cr.Status.ReadyShards, 0)).To(Equal(int32(2)))
		}, 10*time.Minute).Should(Succeed())

		By("scaling to 3 shards while adding a user whose Secret does not exist")
		apply(manifest(3, userBlock("alice", aliceSecret)+userBlock("bob", bobSecret)))

		By("verifying the new shard joins and the failure is reported on Degraded")
		Eventually(func(g Gomega) {
			cr, degraded := clusterStatus(g)
			g.Expect(ptr.Deref(cr.Status.ReadyShards, 0)).To(Equal(int32(3)), "the third shard must join while bob's Secret is missing")
			g.Expect(degraded).NotTo(BeNil(), "Degraded must report the unresolved user")
			g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(degraded.Reason).To(Equal(valkeyiov1alpha1.ReasonUsersACLUnresolved))
			g.Expect(degraded.Message).To(Equal(fmt.Sprintf("user bob: Secret %s not found (left out)", bobSecret)))
			g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateDegraded))
		}, 10*time.Minute).Should(Succeed())

		Eventually(func(g Gomega) {
			_, warnings, err := utils.GetEvents(clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(warnings).To(HaveKey("UsersACLUnresolved"))
		}, 2*time.Minute).Should(Succeed())

		By("verifying alice can still authenticate on the new shard with the last aclfile")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "exec", "valkey-"+clusterName+"-2-0-0", "-c", "server", "--",
				"sh", "-c", "unset REDISCLI_AUTH; VALKEYCLI_AUTH=alice-current valkey-cli --user alice PING"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("PONG"))
		}, 2*time.Minute).Should(Succeed())

		By("creating bob's Secret and verifying Degraded clears")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", bobSecret, "--from-literal=current=bob-current"))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			cr, degraded := clusterStatus(g)
			g.Expect(degraded).To(BeNil(), "Degraded must clear once the Secret exists")
			g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady))
		}, 5*time.Minute).Should(Succeed())

		Eventually(func(g Gomega) {
			normal, _, err := utils.GetEvents(clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(normal).To(HaveKey("UsersACLResolved"))
		}, 2*time.Minute).Should(Succeed())

		By("verifying bob can authenticate once the aclfile is rebuilt")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "exec", "valkey-"+clusterName+"-2-0-0", "-c", "server", "--",
				"sh", "-c", "unset REDISCLI_AUTH; VALKEYCLI_AUTH=bob-current valkey-cli --user bob PING"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("PONG"))
		}, 5*time.Minute).Should(Succeed())
	})

	It("applies other user additions, edits, and removals while one user's Secret is broken", func() {
		aliceWriteBlock := fmt.Sprintf(`      - name: alice
        password:
          secret:
            name: %s
            keys: [current]
        commands:
          allow: ["@read", "@write", "@connection"]
        keys:
          readWrite: ["app:*"]
`, aliceSecret)

		By("deleting bob's Secret while adding carol and granting write access to alice")
		_, err := utils.Run(exec.Command("kubectl", "delete", "secret", bobSecret))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", carolSecret, "--from-literal=current=carol-current"))
		Expect(err).NotTo(HaveOccurred())
		apply(manifest(3, aliceWriteBlock+userBlock("bob", bobSecret)+userBlock("carol", carolSecret)))

		By("verifying Degraded names bob and its missing Secret")
		Eventually(func(g Gomega) {
			cr, degraded := clusterStatus(g)
			g.Expect(degraded).NotTo(BeNil())
			g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(degraded.Reason).To(Equal(valkeyiov1alpha1.ReasonUsersACLUnresolved))
			g.Expect(degraded.Message).To(Equal(fmt.Sprintf("user bob: Secret %s not found (previous passwords kept)", bobSecret)))
			g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateDegraded))
		}, 5*time.Minute).Should(Succeed())

		By("verifying carol can authenticate, alice can write, and bob still authenticates on the nodes")
		Eventually(func(g Gomega) {
			for _, shard := range []int{0, 1, 2} {
				pod := fmt.Sprintf("valkey-%s-%d-0-0", clusterName, shard)
				out, err := utils.Run(exec.Command("kubectl", "exec", pod, "-c", "server", "--",
					"sh", "-c", "unset REDISCLI_AUTH; VALKEYCLI_AUTH=carol-current valkey-cli --user carol PING"))
				g.Expect(err).NotTo(HaveOccurred(), "carol must authenticate on "+pod)
				g.Expect(strings.TrimSpace(out)).To(Equal("PONG"))

				out, err = utils.Run(exec.Command("kubectl", "exec", pod, "-c", "server", "--",
					"sh", "-c", "unset REDISCLI_AUTH; VALKEYCLI_AUTH=bob-current valkey-cli --user bob PING"))
				g.Expect(err).NotTo(HaveOccurred(), "bob must keep authenticating on "+pod)
				g.Expect(strings.TrimSpace(out)).To(Equal("PONG"))
			}

			out, err := utils.Run(exec.Command("kubectl", "exec", "valkey-"+clusterName+"-0-0-0", "-c", "server", "--",
				"sh", "-c", "unset REDISCLI_AUTH; VALKEYCLI_AUTH=alice-current valkey-cli -c --user alice SET app:x 1"))
			g.Expect(err).NotTo(HaveOccurred(), "alice's permission edit must take effect")
			g.Expect(strings.TrimSpace(out)).To(Equal("OK"))
		}, 5*time.Minute).Should(Succeed())

		By("removing carol while bob's Secret is still missing")
		apply(manifest(3, aliceWriteBlock+userBlock("bob", bobSecret)))

		By("verifying carol is rejected on every node while bob still authenticates and Degraded names bob")
		Eventually(func(g Gomega) {
			for _, shard := range []int{0, 1, 2} {
				pod := fmt.Sprintf("valkey-%s-%d-0-0", clusterName, shard)
				out, err := utils.Run(exec.Command("kubectl", "exec", pod, "-c", "server", "--",
					"sh", "-c", "unset REDISCLI_AUTH; VALKEYCLI_AUTH=carol-current valkey-cli --user carol PING 2>&1 || true"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring("WRONGPASS"), "removed user carol must be rejected on "+pod)

				out, err = utils.Run(exec.Command("kubectl", "exec", pod, "-c", "server", "--",
					"sh", "-c", "unset REDISCLI_AUTH; VALKEYCLI_AUTH=bob-current valkey-cli --user bob PING"))
				g.Expect(err).NotTo(HaveOccurred(), "bob must still authenticate on "+pod)
				g.Expect(strings.TrimSpace(out)).To(Equal("PONG"))
			}

			_, degraded := clusterStatus(g)
			g.Expect(degraded).NotTo(BeNil())
			g.Expect(degraded.Reason).To(Equal(valkeyiov1alpha1.ReasonUsersACLUnresolved))
			g.Expect(degraded.Message).To(Equal(fmt.Sprintf("user bob: Secret %s not found (previous passwords kept)", bobSecret)))
		}, 5*time.Minute).Should(Succeed())

		By("recreating bob's Secret and verifying Degraded clears")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", bobSecret, "--from-literal=current=bob-current"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			cr, degraded := clusterStatus(g)
			g.Expect(degraded).To(BeNil())
			g.Expect(ptr.Deref(cr.Status.State, "")).To(Equal(valkeyiov1alpha1.ClusterStateReady))
		}, 5*time.Minute).Should(Succeed())
	})
})
