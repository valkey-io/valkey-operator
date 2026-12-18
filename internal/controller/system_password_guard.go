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
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// errSystemPasswordSecretMissing is a refused regeneration of a system
// password that a running server still holds.
var errSystemPasswordSecretMissing = errors.New("system password secret missing")

// systemPasswordAuthTimeout caps each direct AUTH probe against a running
// server pod when the system passwords Secret and aclfile disagree, and
// systemPasswordAuthBudget caps the whole probe pass across all pods so a
// large unreachable cluster cannot starve other ValkeyClusters on the worker.
const (
	systemPasswordAuthTimeout = 5 * time.Second
	systemPasswordAuthBudget  = 10 * time.Second
	maxConcurrentAuthProbes   = 16
	maxAuthProbeBytes         = 4096
)

// systemPasswordHolders returns the cluster's pods with a running server
// container (sorted by pod name) and reports whether an exporter container is
// running. A running server holds an ACL built from the current _operator and
// _replication passwords, and a running exporter read _exporter at start and
// keeps it. A container that starts later reads the Secret and the aclfile as
// they are then. Terminating pods still count.
func (r *ValkeyClusterReconciler) systemPasswordHolders(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (serverPods []*corev1.Pod, exporterRunning bool, err error) {
	pods, err := r.uncachedClusterPods(ctx, cluster)
	if err != nil {
		return nil, false, err
	}
	for i := range pods {
		hasServer := false
		for _, status := range pods[i].Status.ContainerStatuses {
			if status.State.Running == nil {
				continue
			}
			switch status.Name {
			case serverContainerName:
				hasServer = true
			case metricsExporterContainerName:
				exporterRunning = true
			}
		}
		if hasServer {
			serverPods = append(serverPods, &pods[i])
		}
	}
	slices.SortFunc(serverPods, func(a, b *corev1.Pod) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return serverPods, exporterRunning, nil
}

// missingServerPasswordKeys returns the _operator and _replication keys the
// Secret lacks or holds empty. Generating either while a server runs would
// lock the operator or the replicas out of that server.
func missingServerPasswordKeys(secret *corev1.Secret) []string {
	var missing []string
	for _, user := range []string{operatorUser, replicationUser} {
		if len(secret.Data[user]) == 0 {
			missing = append(missing, user)
		}
	}
	return missing
}

// unmatchedServerPasswordKeys returns the _operator and _replication keys
// whose password the cluster's aclfile does not accept: a backup from before
// a rotation, a hand edit, or a stale aclfile. The aclfile is what the servers
// load, and the operator adds a password to it before it becomes current, so a
// password the operator wrote always matches in steady state. A cluster with
// no aclfile yet has nothing to match.
func (r *ValkeyClusterReconciler) unmatchedServerPasswordKeys(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, secret *corev1.Secret) ([]string, string, error) {
	aclSecret, err := r.operatorSecret(ctx, cluster, getInternalSecretName(cluster.Name), legacyInternalSecretName(cluster.Name))
	if err != nil || aclSecret == nil || len(aclSecret.Data[aclFilename]) == 0 {
		return nil, "", err
	}
	accepted := desiredUserPasswordHashes(string(aclSecret.Data[aclFilename]))
	var unmatched []string
	for _, user := range []string{operatorUser, replicationUser} {
		hashes, ok := accepted[user]
		password := secret.Data[user]
		if ok && len(password) > 0 && !slices.Contains(hashes, systemPasswordDigest(password)) {
			unmatched = append(unmatched, user)
		}
	}
	return unmatched, aclSecret.Name, nil
}

type authProbeOutcome int

const (
	authProbeAccepted authProbeOutcome = iota
	authProbeRejected
	authProbeUnreachable
)

// probeServerAuth opens a single fresh TCP/TLS connection to addr and sends
// raw RESP `AUTH <user> <password>` commands for each (user, password) pair in
// users. It does not use the connection pool and sends no HELLO/CLIENT
// commands, so it works for restricted system users like _replication whose
// ACL starts with -@all. On a TLS client-certificate refusal under Optional or
// Disabled clientAuth, it retries once with fallbackCfg.
func probeServerAuth(ctx context.Context, addr string, tlsCfg, fallbackCfg *tls.Config, users []string, passwords map[string]string) map[string]error {
	results, err := probeServerAuthOnce(ctx, addr, tlsCfg, users, passwords)
	if err != nil && fallbackCfg != nil && clientCertificateRefused(err) {
		results, _ = probeServerAuthOnce(ctx, addr, fallbackCfg, users, passwords)
	}
	return results
}

func probeServerAuthOnce(ctx context.Context, addr string, tlsCfg *tls.Config, users []string, passwords map[string]string) (map[string]error, error) {
	probeCtx, cancel := context.WithTimeout(ctx, systemPasswordAuthTimeout)
	defer cancel()

	var (
		conn net.Conn
		err  error
	)
	netDialer := &net.Dialer{Timeout: systemPasswordAuthTimeout}
	if tlsCfg != nil {
		conn, err = (&tls.Dialer{NetDialer: netDialer, Config: tlsCfg}).DialContext(probeCtx, "tcp", addr)
	} else {
		conn, err = netDialer.DialContext(probeCtx, "tcp", addr)
	}
	if err != nil {
		results := make(map[string]error, len(users))
		for _, u := range users {
			results[u] = err
		}
		return results, err
	}
	defer func() { _ = conn.Close() }()

	if deadline, ok := probeCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	reader := bufio.NewReader(io.LimitReader(conn, maxAuthProbeBytes))
	results := make(map[string]error, len(users))
	var firstTransportErr error
	for idx, user := range users {
		pw := passwords[user]
		cmd := fmt.Sprintf("*3\r\n$4\r\nAUTH\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(user), user, len(pw), pw)
		if _, err := conn.Write([]byte(cmd)); err != nil {
			if idx == 0 {
				firstTransportErr = err
			}
			for _, rem := range users[idx:] {
				results[rem] = err
			}
			return results, firstTransportErr
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			if idx == 0 {
				firstTransportErr = err
			}
			for _, rem := range users[idx:] {
				results[rem] = err
			}
			return results, firstTransportErr
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "+OK":
			results[user] = nil
		case strings.HasPrefix(line, "-"):
			results[user] = errors.New(strings.TrimPrefix(line, "-"))
		default:
			// Abort on an unexpected/multi-line reply so leftover bytes cannot
			// desynchronize subsequent AUTH commands on this connection.
			unexpectedErr := fmt.Errorf("unexpected AUTH reply: %q", line)
			for _, rem := range users[idx:] {
				results[rem] = unexpectedErr
			}
			return results, nil
		}
	}
	return results, nil
}

func (r *ValkeyClusterReconciler) probeServerPods(
	ctx context.Context,
	cluster *valkeyiov1alpha1.ValkeyCluster,
	tlsCfg, fallbackCfg *tls.Config,
	unmatched []string,
	passwords map[string]string,
	serverPods []*corev1.Pod,
) []map[string]error {
	probePassCtx, cancel := context.WithTimeout(ctx, systemPasswordAuthBudget)
	defer cancel()

	perPod := make([]map[string]error, len(serverPods))
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxConcurrentAuthProbes)
	for i, pod := range serverPods {
		select {
		case sem <- struct{}{}:
		case <-probePassCtx.Done():
			res := make(map[string]error, len(unmatched))
			for _, user := range unmatched {
				res[user] = probePassCtx.Err()
			}
			perPod[i] = res
			continue
		}
		wg.Add(1)
		go func(idx int, p *corev1.Pod) {
			defer wg.Done()
			defer func() { <-sem }()
			if r.systemPasswordAuthFunc != nil {
				res := make(map[string]error, len(unmatched))
				for _, user := range unmatched {
					res[user] = r.systemPasswordAuthFunc(probePassCtx, cluster, p, user, passwords[user])
				}
				perPod[idx] = res
				return
			}
			if p.Status.PodIP == "" {
				res := make(map[string]error, len(unmatched))
				for _, user := range unmatched {
					res[user] = errors.New("pod has no IP")
				}
				perPod[idx] = res
				return
			}
			addr := net.JoinHostPort(p.Status.PodIP, strconv.Itoa(DefaultPort))
			perPod[idx] = probeServerAuth(probePassCtx, addr, tlsCfg, fallbackCfg, unmatched, passwords)
		}(i, pod)
	}
	wg.Wait()
	return perPod
}

// verifyUnmatchedPasswordsAgainstServers probes every running server pod with a
// fresh AUTH command for each unmatched key in secret.
//
//   - If every running server accepts every unmatched key, the Secret is right
//     and the aclfile is stale: returns nil so reconcile rewrites the aclfile.
//   - If every running server rejects every failing key with WRONGPASS, returns
//     a refusal naming both causes (stale Secret or servers started on an older
//     aclfile).
//   - On mixed answers or unreachable pods, returns a refusal naming the pods
//     on each side so the reconcile retries in 10s.
func (r *ValkeyClusterReconciler) verifyUnmatchedPasswordsAgainstServers(
	ctx context.Context,
	cluster *valkeyiov1alpha1.ValkeyCluster,
	secret *corev1.Secret,
	aclSecretName string,
	unmatched []string,
	serverPods []*corev1.Pod,
) error {
	passwords := make(map[string]string, len(unmatched))
	for _, user := range unmatched {
		passwords[user] = string(secret.Data[user])
	}

	var tlsCfg, fallbackCfg *tls.Config
	if r.systemPasswordAuthFunc == nil {
		tlsSpec := nodeTLSFromCluster(cluster)
		if key, tlsOn := tlsConfigKeyFor(cluster.Namespace, tlsSpec); tlsOn {
			var err error
			tlsCfg, fallbackCfg, _, err = getTLSConfigWithFallback(ctx, r.uncachedReader(), key.secretName, key.serverName, cluster.Namespace, key.clientCert, !key.clientCert)
			if err != nil {
				podNames := make([]string, len(serverPods))
				for i, p := range serverPods {
					podNames[i] = p.Name
				}
				return r.refuseSystemPasswords(cluster, fmt.Sprintf("%s holds %s passwords that do not match the aclfile and the running servers could not be tested (TLS config: %v; unreachable: %s)",
					secret.Name, strings.Join(unmatched, ", "), err, strings.Join(podNames, ", ")))
			}
		}
	}

	perPod := r.probeServerPods(ctx, cluster, tlsCfg, fallbackCfg, unmatched, passwords, serverPods)

	log := logf.FromContext(ctx)
	outcomes := make(map[string]map[string]authProbeOutcome, len(unmatched))
	for _, user := range unmatched {
		outcomes[user] = make(map[string]authProbeOutcome, len(serverPods))
	}
	for i, pod := range serverPods {
		perUserErr := perPod[i]
		for _, user := range unmatched {
			err := perUserErr[user]
			switch {
			case err == nil:
				outcomes[user][pod.Name] = authProbeAccepted
			case valkey.IsWrongPass(err):
				outcomes[user][pod.Name] = authProbeRejected
			default:
				outcomes[user][pod.Name] = authProbeUnreachable
				log.V(1).Info("system password AUTH probe inconclusive", "pod", pod.Name, "user", user, "error", err)
			}
		}
	}

	var failedUsers []string
	allRejected := true
	for _, user := range unmatched {
		userAllAccepted := true
		for _, pod := range serverPods {
			o := outcomes[user][pod.Name]
			if o != authProbeAccepted {
				userAllAccepted = false
			}
		}
		if !userAllAccepted {
			failedUsers = append(failedUsers, user)
			for _, pod := range serverPods {
				if outcomes[user][pod.Name] != authProbeRejected {
					allRejected = false
				}
			}
		}
	}
	if len(failedUsers) == 0 {
		log.Info("running servers accepted system passwords despite aclfile mismatch; accepting Secret",
			"secret", secret.Name, "users", unmatched, "servers", len(serverPods))
		return nil
	}

	if allRejected {
		podNames := make([]string, len(serverPods))
		for i, p := range serverPods {
			podNames[i] = p.Name
		}
		if aclSecretName == "" {
			aclSecretName = getInternalSecretName(cluster.Name)
		}
		deleteTarget := aclSecretName
		legacyName := legacyInternalSecretName(cluster.Name)
		if legacyName != aclSecretName {
			legacy := &corev1.Secret{}
			if err := r.uncachedReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: legacyName}, legacy); err == nil {
				deleteTarget = fmt.Sprintf("%s and %s", aclSecretName, legacyName)
			}
		}
		return r.refuseSystemPasswords(cluster, fmt.Sprintf("%s holds %s passwords that do not match the aclfile and were tested and rejected by every running server (%s); restore a copy taken after the last rotation, rebuild the Secret from the files mounted in a running server, or if the servers started before the aclfile was written, delete %s, wait for the operator to rebuild %s from the Secret, and then restart the pods one at a time",
			secret.Name, strings.Join(failedUsers, ", "), strings.Join(podNames, ", "), deleteTarget, aclSecretName))
	}

	return r.refuseSystemPasswords(cluster, fmt.Sprintf("%s holds %s passwords that do not match the aclfile; live AUTH check was inconclusive (%s)",
		secret.Name, strings.Join(failedUsers, ", "), formatAuthProbeSummary(failedUsers, serverPods, outcomes)))
}

func formatAuthProbeSummary(failedUsers []string, serverPods []*corev1.Pod, outcomes map[string]map[string]authProbeOutcome) string {
	formatUser := func(user string) string {
		var accepted, rejected, unreachable []string
		for _, pod := range serverPods {
			switch outcomes[user][pod.Name] {
			case authProbeAccepted:
				accepted = append(accepted, pod.Name)
			case authProbeRejected:
				rejected = append(rejected, pod.Name)
			default:
				unreachable = append(unreachable, pod.Name)
			}
		}
		var parts []string
		if len(accepted) > 0 {
			parts = append(parts, "accepted by "+strings.Join(accepted, ", "))
		}
		if len(rejected) > 0 {
			parts = append(parts, "rejected by "+strings.Join(rejected, ", "))
		}
		if len(unreachable) > 0 {
			parts = append(parts, "unreachable: "+strings.Join(unreachable, ", "))
		}
		return strings.Join(parts, "; ")
	}
	if len(failedUsers) == 1 {
		return formatUser(failedUsers[0])
	}
	perUser := make([]string, 0, len(failedUsers))
	for _, user := range failedUsers {
		perUser = append(perUser, fmt.Sprintf("%s: %s", user, formatUser(user)))
	}
	return strings.Join(perUser, " | ")
}

// guardSystemPasswords returns errSystemPasswordSecretMissing, with a warning
// event, when the Secret lacks _operator or _replication, or holds one the
// aclfile does not accept and the running servers do not all accept on a fresh
// AUTH probe, while a server runs, or when the pods cannot be listed to tell.
// It lists the pods only when there is such a key.
//
// A lost _exporter is generated again: a running exporter's password cannot
// be read back, so a new one is the only recovery, and the exporter is the
// only client of it. exporterLost reports that an exporter runs with the lost
// password, for warnExporterPasswordRegenerated once the new one is written.
func (r *ValkeyClusterReconciler) guardSystemPasswords(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, secret *corev1.Secret) (exporterLost bool, err error) {
	missing := missingServerPasswordKeys(secret)
	unmatched, aclSecretName, err := r.unmatchedServerPasswordKeys(ctx, cluster, secret)
	if err != nil {
		return false, err
	}
	exporterMissing := cluster.Spec.ExporterEnabled() && len(secret.Data[exporterUser]) == 0
	if len(missing) == 0 && len(unmatched) == 0 && !exporterMissing {
		return false, nil
	}
	serverPods, exporterRunning, err := r.systemPasswordHolders(ctx, cluster)
	if err != nil {
		logf.FromContext(ctx).Error(err, "failed to list the cluster's pods")
		switch {
		case len(missing) > 0:
			return false, r.refuseSystemPasswords(cluster, fmt.Sprintf("%s is missing %s and the pod state could not be checked; not generating system user passwords until the pods can be listed",
				secret.Name, strings.Join(missing, ", ")))
		case len(unmatched) > 0:
			return false, r.refuseSystemPasswords(cluster, fmt.Sprintf("%s holds %s passwords that do not match the aclfile and the pod state could not be checked; not writing them until the pods can be listed",
				secret.Name, strings.Join(unmatched, ", ")))
		}
		return false, nil
	}
	if len(serverPods) > 0 {
		switch {
		case secret.ResourceVersion == "":
			return false, r.refuseSystemPasswords(cluster, fmt.Sprintf("%s does not exist while the cluster's servers run with its passwords; restore the Secret to recover the cluster",
				secret.Name))
		case len(missing) > 0:
			return false, r.refuseSystemPasswords(cluster, fmt.Sprintf("%s is missing %s while the cluster's servers run; restore the Secret to recover the cluster",
				secret.Name, strings.Join(missing, ", ")))
		case len(unmatched) > 0:
			if err := r.verifyUnmatchedPasswordsAgainstServers(ctx, cluster, secret, aclSecretName, unmatched, serverPods); err != nil {
				return false, err
			}
		}
	}
	return exporterMissing && exporterRunning, nil
}

// warnExporterPasswordRegenerated says the running exporters fail until their
// pods restart, since they keep the password they started with.
func (r *ValkeyClusterReconciler) warnExporterPasswordRegenerated(cluster *valkeyiov1alpha1.ValkeyCluster, secretName string) {
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ExporterPasswordRegenerated", "ReconcileUsers",
		"%s was missing %s, so a new password was generated; running exporters keep the old one and report redis_up 0 until their pods restart", secretName, exporterUser)
}

// refuseSystemPasswords returns the refusal, and emits its warning when the
// cluster does not already report it: the refusal retries every 10s.
func (r *ValkeyClusterReconciler) refuseSystemPasswords(cluster *valkeyiov1alpha1.ValkeyCluster, msg string) error {
	c := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	if c == nil || c.Reason != valkeyiov1alpha1.ReasonSystemPasswordSecretMissing || c.Message != msg {
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, valkeyiov1alpha1.ReasonSystemPasswordSecretMissing, "ReconcileUsers", "%s", msg)
	}
	return &systemPasswordRefusal{msg: msg}
}

// systemPasswordRefusal is errSystemPasswordSecretMissing with its message
// alone, which Degraded and the event both carry.
type systemPasswordRefusal struct {
	msg string
}

func (e *systemPasswordRefusal) Error() string { return e.msg }

func (e *systemPasswordRefusal) Is(target error) bool {
	return target == errSystemPasswordSecretMissing
}

// reportSystemPasswordSecretMissing sets Degraded and Ready for a refused
// regeneration and returns true. Otherwise it clears the Degraded reason it
// set, and returns false.
func reportSystemPasswordSecretMissing(cluster *valkeyiov1alpha1.ValkeyCluster, aclErr error) bool {
	if !errors.Is(aclErr, errSystemPasswordSecretMissing) {
		removeConditionIfReason(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonSystemPasswordSecretMissing)
		return false
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonSystemPasswordSecretMissing, aclErr.Error(), metav1.ConditionTrue)
	setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonUsersAclError, aclErr.Error(), metav1.ConditionFalse)
	return true
}
