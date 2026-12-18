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
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// desiredUserPasswordHashes parses the aclfile the ValkeyCluster controller
// builds into each user's SHA-256 password hashes, keyed by username. The file
// is a sequence of "user <name> on #<hash> ... " lines (see buildUserAcl), so
// the hashes are the '#'-prefixed tokens.
//
// Hashes are sorted and deduplicated. Order is not guaranteed by either side,
// and Valkey keeps a user's passwords as a set: pointing two Secret keys at the
// same password yields a repeated hash in the file but a single one back from
// ACL GETUSER, which would otherwise never compare equal.
func desiredUserPasswordHashes(aclFile string) map[string][]string {
	out := map[string][]string{}
	for line := range strings.SplitSeq(aclFile, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "user" {
			continue
		}
		hashes := []string{}
		for _, f := range fields[2:] {
			if h, ok := strings.CutPrefix(f, "#"); ok {
				hashes = append(hashes, h)
			}
		}
		out[fields[1]] = normalizeHashes(hashes)
	}
	return out
}

// normalizeHashes sorts and deduplicates password hashes so both sides of the
// comparison are in the same shape.
func normalizeHashes(hashes []string) []string {
	slices.Sort(hashes)
	return slices.Compact(hashes)
}

// aclObservablyInSync reports whether the ACL the cluster controller wrote is
// loaded on the server, by comparing the set of users and each user's password
// hashes.
//
// Permissions are not compared field by field. ACL GETUSER returns Valkey's
// normalized rendering of the rules, while the operator only holds the aclfile
// text, so comparing the two directly would mean reimplementing Valkey's own
// ACL parser and keeping it in step with the server. Instead the aclfile carries
// a revision user (see aclRevisionUser): a disabled user whose only
// password hash is the hash of the whole managed ACL. It is compared here like
// any other user, so an edit that changes only permissions still changes the
// revision hash and reads as out of sync until the running server loads the
// current revision. That closes the window where a permission-only change would
// otherwise read as applied while a stale mounted aclfile was still in effect.
func aclObservablyInSync(ctx context.Context, c valkeyConfigClient, desired map[string][]string) (bool, error) {
	actualUsers, err := c.UserNames(ctx)
	if err != nil {
		return false, err
	}
	serverUsers := slices.Sorted(slices.Values(actualUsers))
	// Valkey always keeps a `default` user of its own, and ACL LOAD cannot
	// remove it. The cluster controller always writes `default` now, but an
	// aclfile written by an older operator may not; then ignore the server's
	// copy, otherwise the sets never match and the node loops forever reporting
	// the ACL as not yet loaded.
	if _, managed := desired[defaultUser]; !managed {
		serverUsers = slices.DeleteFunc(serverUsers, func(u string) bool { return u == defaultUser })
	}
	if !slices.Equal(serverUsers, slices.Sorted(maps.Keys(desired))) {
		// A user was added or removed and the server has not picked it up yet.
		return false, nil
	}
	for _, user := range slices.Sorted(maps.Keys(desired)) {
		actual, err := c.UserPasswordHashes(ctx, user)
		if err != nil {
			return false, err
		}
		if !slices.Equal(actual, desired[user]) {
			return false, nil
		}
	}
	return true, nil
}

// applyLiveACL reloads the mounted aclfile into the running server so ACL
// changes take effect without a pod roll, and reports whether the desired
// passwords are loaded yet.
//
// The aclfile is mounted read-only from the Secret, so ACL SAVE is neither
// available nor needed: the Secret the cluster controller writes is what a
// restarting pod loads. That leaves ACL LOAD as the live path, with one catch.
// The projected volume is refreshed lazily by kubelet, so a LOAD fired right
// after the Secret changes can read the pre-update file and silently no-op.
//
// The reload is therefore unconditional: the operator cannot read the pod's copy
// of the file, so before a LOAD it has no way to know whether the mounted file
// is current. A repeated LOAD is idempotent and cheap, and it is what makes
// every kind of change converge, including permission edits and removed users,
// once the volume catches up.
//
// The returned bool reports whether the load took: aclObservablyInSync compares
// the user set, their password hashes, and the revision user whose hash
// covers the whole managed ACL. A True result therefore means the current
// revision is loaded, permissions included, not only that users and passwords
// match. With it comes that revision, which the node publishes so the cluster
// controller knows which ACL every node is running.
// servingTargets returns node followed by a shallow copy for each distinct
// serving terminating pod IP so live ACL, replication-password, and trust
// bundle updates reach every serving pod belonging to the ValkeyNode.
func servingTargets(node *valkeyiov1alpha1.ValkeyNode) []*valkeyiov1alpha1.ValkeyNode {
	targets := make([]*valkeyiov1alpha1.ValkeyNode, 0, 1+len(node.Status.TerminatingPodIPs))
	targets = append(targets, node)
	seen := make([]string, 0, 1+len(node.Status.TerminatingPodIPs))
	if node.Status.PodIP != "" {
		seen = append(seen, node.Status.PodIP)
	}
	for _, ip := range node.Status.TerminatingPodIPs {
		if ip == "" || slices.Contains(seen, ip) {
			continue
		}
		seen = append(seen, ip)
		peer := node.DeepCopy()
		peer.Status.PodIP = ip
		targets = append(targets, peer)
	}
	return targets
}

func (r *ValkeyNodeReconciler) applyLiveACL(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (bool, string, error) {
	if node.Spec.UsersACLSecretName == "" {
		return true, "", nil
	}

	secret := &corev1.Secret{}
	key := types.NamespacedName{Name: node.Spec.UsersACLSecretName, Namespace: node.Namespace}
	if err := r.APIReader.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			// The cluster controller owns this Secret and has not created it
			// yet. There is nothing to apply until it exists.
			return true, "", nil
		}
		return false, "", fmt.Errorf("get ACL secret %s: %w", key.Name, err)
	}
	desired := desiredUserPasswordHashes(string(secret.Data[aclFilename]))
	if len(desired) == 0 {
		return true, "", nil
	}

	targets := servingTargets(node)
	clients := make([]valkeyConfigClient, 0, len(targets))
	var firstErr error
	for _, target := range targets {
		c, err := r.newConfigClient(ctx, r, target)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		clients = append(clients, c)
	}
	if len(clients) == 0 {
		return false, "", firstErr
	}

	// Mark the node before the load while default is on on any serving pod: if
	// the load turns it off, connections logged in as default meanwhile must be
	// closed, and the mark keeps that pending through a failed kill or an
	// operator restart.
	checked := make([]valkeyConfigClient, 0, len(clients))
	anyWasOn := false
	for _, c := range clients {
		on, err := c.UserEnabled(ctx, defaultUser)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if on {
			anyWasOn = true
		}
		checked = append(checked, c)
	}
	if len(checked) == 0 {
		return false, "", firstErr
	}
	if anyWasOn {
		if err := r.setDefaultUserSessionsOpen(ctx, node, metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonDefaultUserEnabled,
			defaultUserEnabledMessage); err != nil {
			return false, "", err
		}
	}
	loaded := make([]valkeyConfigClient, 0, len(checked))
	for _, c := range checked {
		if err := c.LoadACL(ctx); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		loaded = append(loaded, c)
	}
	// Close them before the sync check, and on every server whose load
	// succeeded even when another serving pod failed to load: what the load
	// turned off is the mounted aclfile, which can lag behind the Secret the
	// check reads.
	incomplete := firstErr != nil
	if len(loaded) > 0 {
		if err := r.closeDefaultUserSessions(ctx, node, loaded, anyWasOn, incomplete); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil {
		return false, "", firstErr
	}
	for _, c := range loaded {
		synced, err := aclObservablyInSync(ctx, c, desired)
		if err != nil || !synced {
			return false, "", err
		}
	}
	return true, aclRevision(desired), nil
}

// closeDefaultUserSessions closes the connections still logged in as default
// once a load has left it off, while DefaultUserSessionsOpen is True.
//
// ACL LOAD copies the new default rules into the existing user, and a
// connection that logged in while default was on keeps its authenticated flag,
// so it goes on running commands with the new rules. The disabled default the
// cluster controller writes keeps every permission (see disabledDefaultUser),
// so without this such a connection keeps full access until it disconnects.
//
// The decision rests only on the server: default was on before a load (wasOn,
// or the mark left by an earlier reconcile) and is off after it. It does not
// depend on the Secret, the mounted aclfile or the recorded revision, so a
// lagging mount, a revert to an earlier aclfile, or a load interrupted by a
// restart still closes them. The mark is cleared only after a successful kill
// on every serving server with default off (and incomplete is false), and a
// failed kill is retried on the next reconcile.
//
// It does not run while default is on, or when no close is pending. Valkey
// reports clients that have connected but not yet sent AUTH as default too,
// and exposes no flag that tells the two apart, so a kill outside a pending
// close would drop them for nothing.
func (r *ValkeyNodeReconciler) closeDefaultUserSessions(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, clients []valkeyConfigClient, wasOn, incomplete bool) error {
	if !wasOn {
		// Read from the API server: a cached read that has not seen the mark
		// would skip the kill it is there to keep.
		current := &valkeyiov1alpha1.ValkeyNode{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
			return fmt.Errorf("get ValkeyNode: %w", err)
		}
		if !meta.IsStatusConditionTrue(current.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionDefaultUserSessionsOpen) {
			return nil
		}
	}
	anyOn := false
	var firstErr error
	var killErr error
	for _, c := range clients {
		on, err := c.UserEnabled(ctx, defaultUser)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if on {
			anyOn = true
			continue
		}
		if err := c.KillUserClients(ctx, defaultUser); err != nil {
			r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "DefaultUserSessionsCloseFailed", "CloseDefaultUserSessions",
				"default is disabled but closing the connections still logged in as it failed, will retry: %v", err)
			if killErr == nil {
				killErr = err
			}
		}
	}
	if killErr != nil {
		if condErr := r.setDefaultUserSessionsOpen(ctx, node, metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonCloseFailed,
			fmt.Sprintf("default is disabled but closing the connections still logged in as it failed: %v", killErr)); condErr != nil {
			return fmt.Errorf("%w (and recording it: %w)", killErr, condErr)
		}
		return killErr
	}
	if firstErr != nil {
		return firstErr
	}
	if anyOn {
		// At least one serving pod still has default on (e.g. a terminating pod
		// whose mounted aclfile lags, or a load that turned default back on),
		// so keep the mark open and replace any earlier CloseFailed.
		return r.setDefaultUserSessionsOpen(ctx, node, metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonDefaultUserEnabled,
			defaultUserEnabledMessage)
	}
	if incomplete {
		// Another serving pod failed to connect or reload, so keep the mark
		// open until every serving pod has loaded and closed default sessions.
		return nil
	}
	// If this write fails, the mark stays True and the next reconcile kills
	// again. Clearing the mark before the kill would lose the close when the
	// kill fails, so the close runs at least once rather than at most once.
	return r.setDefaultUserSessionsOpen(ctx, node, metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonSessionsClosed,
		"connections logged in as default were closed when it was turned off")
}

// defaultUserEnabledMessage is the DefaultUserSessionsOpen message for reason
// DefaultUserEnabled.
const defaultUserEnabledMessage = "default is enabled, so connections may be logged in as it"

// setDefaultUserSessionsOpen sets DefaultUserSessionsOpen. Its skip check
// reads from the API server: a stale cached copy that already shows the
// desired value would skip a write the next reconcile depends on.
func (r *ValkeyNodeReconciler) setDefaultUserSessionsOpen(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, status metav1.ConditionStatus, reason, message string) error {
	if err := r.setCondition(ctx, node, r.APIReader, valkeyiov1alpha1.ValkeyNodeConditionDefaultUserSessionsOpen, status, reason, message); err != nil {
		return fmt.Errorf("patch DefaultUserSessionsOpen condition: %w", err)
	}
	return nil
}

// setAppliedACLRevision records in status the aclfile revision the running
// server was confirmed to hold.
func (r *ValkeyNodeReconciler) setAppliedACLRevision(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, revision string) error {
	_, err := r.patchStatus(ctx, node, r.Client, func(current *valkeyiov1alpha1.ValkeyNode) bool {
		if current.Status.AppliedACLRevision == revision {
			return false
		}
		current.Status.AppliedACLRevision = revision
		return true
	})
	if err != nil {
		return fmt.Errorf("patch appliedACLRevision: %w", err)
	}
	return nil
}

// aclRevision is the revision of a managed aclfile: the hash carried by its
// revision user, which covers every other entry. It is "" for an aclfile
// without one.
func aclRevision(desired map[string][]string) string {
	if hashes := desired[aclRevisionUser]; len(hashes) == 1 {
		return hashes[0]
	}
	return ""
}
