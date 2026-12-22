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
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// setCondition is a helper to set a condition with ObservedGeneration
func setCondition(cluster *valkeyiov1alpha1.ValkeyCluster, condType, reason, message string, status metav1.ConditionStatus) {
	meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: cluster.Generation,
	})
}

func removeConditionIfReason(conditions *[]metav1.Condition, condType, reason string) {
	condition := meta.FindStatusCondition(*conditions, condType)
	if condition != nil && condition.Reason == reason {
		meta.RemoveStatusCondition(conditions, condType)
	}
}

// removeConditionUnlessReason removes condType unless it carries one of the
// keep reasons, whose owners clear them themselves.
func removeConditionUnlessReason(conditions *[]metav1.Condition, condType string, keep ...string) {
	condition := meta.FindStatusCondition(*conditions, condType)
	if condition != nil && !slices.Contains(keep, condition.Reason) {
		meta.RemoveStatusCondition(conditions, condType)
	}
}

// configWarning represents a configuration warning with a reason and message.
type configWarning struct {
	reason  string
	message string
}

// applyConfigurationWarnings applies configuration warnings to the ValkeyCluster status.
// It updates the ConditionConfigurationWarning condition based on the provided warnings.
// If there are no warnings, it removes the condition. If there are warnings,
// it sorts them, constructs a message, and sets the condition with the reason and message.
func (r *ValkeyClusterReconciler) applyConfigurationWarnings(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, warnings []configWarning) {
	if len(warnings) == 0 {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionConfigurationWarning)
		return
	}

	log := logf.FromContext(ctx)
	existing := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionConfigurationWarning)
	reported := ""
	if existing != nil && existing.Status == metav1.ConditionTrue {
		reported = existing.Message
	}

	slices.SortStableFunc(warnings, func(a, b configWarning) int {
		if a.reason != b.reason {
			return strings.Compare(a.reason, b.reason)
		}
		if a.message != b.message {
			return strings.Compare(a.message, b.message)
		}
		return 0
	})

	messages := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		messages = append(messages, warning.message)
		if strings.Contains(reported, warning.message) {
			continue
		}
		log.Info("configuration warning", "reason", warning.reason, "detail", warning.message)
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, warning.reason, "ReconcileValkeyCluster", "%s", warning.message)
	}

	reason := warnings[0].reason
	if slices.ContainsFunc(warnings, func(w configWarning) bool { return w.reason != reason }) {
		reason = valkeyiov1alpha1.ReasonMultipleConfigurationWarnings
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionConfigurationWarning, reason, strings.Join(messages, "; "), metav1.ConditionTrue)
}

// applyNodesUnreachable sets NodesUnreachable from this pass's scrape: the pods
// expected to answer that it could not query, and the primaries whose slots
// stay held. It removes the condition when there are neither. A nil state, from
// a pass that did not scrape, such as a paused one, leaves the condition as it
// is, like the other conditions. It does not change Ready. A Warning event
// follows only for the entries unreachableWarning picks, when one appears that
// the last pass did not have or their reason changes, so a roll or a new
// cluster stays quiet.
func (r *ValkeyClusterReconciler) applyNodesUnreachable(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) {
	if state == nil {
		return
	}
	key := client.ObjectKeyFromObject(cluster)
	held, incomplete := state.HeldPrimaries(), state.IncompleteScrapes()
	if len(incomplete) > 0 {
		pods, err := listClusterPods(ctx, r.Client, cluster.Namespace, cluster.Name)
		if err != nil {
			logf.FromContext(ctx).Error(err, "failed to list pods for NodesUnreachable; keeping every failed connection")
		} else {
			incomplete = expectedToAnswer(pods, held, incomplete, nowFn())
		}
	}
	if len(held) == 0 && len(incomplete) == 0 {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)
		r.unreachableWarnings.Delete(key)
		return
	}
	reason, message := nodesUnreachable(held, incomplete)
	nodes := &valkeyiov1alpha1.ValkeyNodeList{}
	if err := r.List(ctx, nodes, client.InNamespace(cluster.Namespace), client.MatchingLabels{LabelCluster: cluster.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list ValkeyNodes for the NodesUnreachable Warning")
		// The condition is set below without a Warning. Unless a pass already
		// covered something, an empty baseline keeps the next pass from taking
		// that condition for coverage and never sending the first Warning.
		r.unreachableWarnings.LoadOrStore(key, nodesUnreachableWarning{})
	} else {
		warning := unreachableWarning(nodes, held, incomplete)
		previous, seen := r.lastUnreachableWarning(key, cluster)
		r.unreachableWarnings.Store(key, warning)
		names := warning.names
		if previous.fromCondition {
			names = shownIn(message, names)
		}
		if len(warning.names) > 0 && (!seen || (!previous.fromCondition && previous.reason != warning.reason) ||
			hasNewName(names, previous.names)) {
			logf.FromContext(ctx).Info("nodes unreachable", "reason", warning.reason, "detail", message)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, warning.reason, "QueryNodes", "%s", message)
		}
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionNodesUnreachable, reason, message, metav1.ConditionTrue)
}

// answerGrace bounds how long a pod may go without answering before a failed
// connection to it counts: from when its server container started, and from
// its deletion deadline. A server listens within seconds of starting, before
// it loads its data, and a terminating pod is gone soon after its deadline.
// StartedAt comes from the node's clock, so clock skew moves the first bound.
const answerGrace = 30 * time.Second

// expectedToAnswer drops the failed connections at addresses where no server
// is expected to answer: no pod of the cluster that has not finished has the
// address, as for a pod the roll has just deleted; the pod that has it is
// terminating and less than answerGrace past its deletion deadline; or its
// server container is not ready and still starting. The pod's ValkeyNode
// reports it as not Ready. A held primary's address stays, as does a ready
// server's, and one that serverStarting does not count as starting, as in a
// crash loop.
func expectedToAnswer(pods []corev1.Pod, held []valkey.HeldPrimary, incomplete []valkey.IncompleteScrape, now time.Time) []valkey.IncompleteScrape {
	finished := finishedPodNames(pods)
	return slices.DeleteFunc(slices.Clone(incomplete), func(inc valkey.IncompleteScrape) bool {
		if inc.Failed != valkey.FailedConnection || slices.ContainsFunc(held, func(h valkey.HeldPrimary) bool { return h.Host == inc.Address }) {
			return false
		}
		i := slices.IndexFunc(pods, func(p corev1.Pod) bool {
			_, done := finished[p.Name]
			return !done && p.Status.PodIP == inc.Address
		})
		if i < 0 {
			return true
		}
		if deleted := pods[i].DeletionTimestamp; deleted != nil {
			return now.Before(deleted.Add(answerGrace))
		}
		return !serverRunningAndReady(&pods[i]) && serverStarting(&pods[i], now)
	})
}

// serverStarting reports whether the pod's server container is on its way to
// listening: no container of the pod has restarted or is waiting on anything
// but its creation, and the server container has not started or started less
// than answerGrace before now. A server held back by an image pull failure, a
// bad config or an init container that keeps failing is not starting.
func serverStarting(pod *corev1.Pod, now time.Time) bool {
	for _, init := range pod.Status.InitContainerStatuses {
		if init.RestartCount > 0 || !creating(init.State.Waiting) {
			return false
		}
	}
	server := serverContainerStatus(pod)
	switch {
	case server == nil:
		return true
	case server.RestartCount > 0:
		return false
	case server.State.Waiting != nil:
		return creating(server.State.Waiting)
	case server.State.Running != nil:
		return now.Sub(server.State.Running.StartedAt.Time) < answerGrace
	}
	return false
}

// creating reports whether a container is not waiting, or waits only for its
// creation or for the init containers before it.
func creating(waiting *corev1.ContainerStateWaiting) bool {
	if waiting == nil {
		return true
	}
	switch waiting.Reason {
	case "", "ContainerCreating", "PodInitializing":
		return true
	}
	return false
}

// nodesUnreachableWarning is what a NodesUnreachable Warning covers: its reason
// and the names it is about, a pod's address or a held primary's (its id when
// it has none). fromCondition marks one read back from the stored condition
// after a restart: it has no reason, and its message shows at most maxNames
// names per list, so only names this pass's message shows are compared with it.
type nodesUnreachableWarning struct {
	reason        string
	names         map[string]struct{}
	fromCondition bool
}

// unreachableWarning returns what a Warning would cover this pass: each pod
// whose ValkeyNode is Ready and that failed a command rather than the
// connection, and each held primary whose ValkeyNode is Ready, or that has no
// ValkeyNode at all, matched by its recorded node ID or else its address. A
// connection failure alone says too little, so it does not warn, nor does a
// held primary on a pod that is not Ready or cannot be dialled. The reason is
// SlotsHeldForUnreachablePrimary when a replica follows one of those
// primaries.
func unreachableWarning(nodes *valkeyiov1alpha1.ValkeyNodeList, held []valkey.HeldPrimary, incomplete []valkey.IncompleteScrape) nodesUnreachableWarning {
	warning := nodesUnreachableWarning{reason: valkeyiov1alpha1.ReasonNodeQueryFailed, names: map[string]struct{}{}}
	connectionFailed := make(map[string]struct{})
	for _, inc := range incomplete {
		if inc.Failed == valkey.FailedConnection {
			connectionFailed[inc.Address] = struct{}{}
		}
	}
	for _, inc := range incomplete {
		if _, down := connectionFailed[inc.Address]; down {
			continue
		}
		if i := nodeAtPodIP(nodes.Items, inc.Address); i >= 0 && nodeReady(&nodes.Items[i]) {
			warning.names[inc.Address] = struct{}{}
		}
	}
	for _, h := range held {
		i := slices.IndexFunc(nodes.Items, func(n valkeyiov1alpha1.ValkeyNode) bool {
			return n.Status.ClusterNodeID != "" && n.Status.ClusterNodeID == h.Id
		})
		if i < 0 {
			i = nodeAtPodIP(nodes.Items, h.Host)
		}
		if i >= 0 {
			if _, down := connectionFailed[nodes.Items[i].Status.PodIP]; down || !nodeReady(&nodes.Items[i]) {
				continue
			}
		}
		warning.names[cmp.Or(h.Host, h.Id)] = struct{}{}
		if h.ReplicaFollows {
			warning.reason = valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary
		}
	}
	return warning
}

// lastUnreachableWarning returns what the last pass for the cluster covered.
// The next reconcile can read a cached status that does not have the condition
// the last one wrote yet, so this is kept in the reconciler. After the operator
// restarts, the names in the stored condition stand in.
func (r *ValkeyClusterReconciler) lastUnreachableWarning(key client.ObjectKey, cluster *valkeyiov1alpha1.ValkeyCluster) (nodesUnreachableWarning, bool) {
	if last, ok := r.unreachableWarnings.Load(key); ok {
		return last.(nodesUnreachableWarning), true
	}
	existing := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionNodesUnreachable)
	if existing == nil || existing.Status != metav1.ConditionTrue {
		return nodesUnreachableWarning{}, false
	}
	return nodesUnreachableWarning{names: messageWords(existing.Message), fromCondition: true}, true
}

func hasNewName(names, previous map[string]struct{}) bool {
	for name := range names {
		if _, known := previous[name]; !known {
			return true
		}
	}
	return false
}

// shownIn returns the names that message shows.
func shownIn(message string, names map[string]struct{}) map[string]struct{} {
	words := messageWords(message)
	shown := make(map[string]struct{}, len(names))
	for name := range names {
		if _, ok := words[name]; ok {
			shown[name] = struct{}{}
		}
	}
	return shown
}

// nodesUnreachable returns the NodesUnreachable reason and message for the held
// primaries and the pods a pass could not query. A held primary whose pod could
// not be queried is named once, with what failed there.
func nodesUnreachable(held []valkey.HeldPrimary, incomplete []valkey.IncompleteScrape) (reason, message string) {
	named := make(map[string]struct{})
	var followed, plain []string
	for _, h := range held {
		name := h.Id
		if h.Host != "" {
			name += " at " + h.Host
			if i := slices.IndexFunc(incomplete, func(inc valkey.IncompleteScrape) bool {
				return inc.Address == h.Host && (inc.Id == h.Id || inc.Id == "")
			}); i >= 0 {
				name += " (" + incomplete[i].Failed + " failed)"
				named[h.Host] = struct{}{}
			}
		}
		if h.ReplicaFollows {
			followed = append(followed, name)
		} else {
			plain = append(plain, name)
		}
	}
	var parts []string
	if len(followed) > 0 {
		follows := "a replica still follows it"
		if len(followed) > 1 {
			follows = "replicas still follow them"
		}
		parts = append(parts, "slots stay assigned to "+primaryNames(followed)+"; "+follows)
	}
	if len(plain) > 0 {
		parts = append(parts, "slots stay assigned to "+primaryNames(plain))
	}
	names := make([]string, 0, len(incomplete))
	for _, inc := range incomplete {
		if _, ok := named[inc.Address]; ok {
			continue
		}
		detail := inc.Failed + " failed"
		if inc.Id != "" {
			detail = "id " + inc.Id + ", " + detail
		}
		names = append(names, inc.Address+" ("+detail+")")
	}
	if len(names) > 0 {
		// The pod list comes in no stable order. The same pods must give the
		// same message, or every pass rewrites the condition.
		slices.Sort(names)
		parts = append(parts, "could not query "+joinNames(names))
	}
	reason = valkeyiov1alpha1.ReasonNodeQueryFailed
	if len(followed) > 0 {
		reason = valkeyiov1alpha1.ReasonSlotsHeldForUnreachablePrimary
	}
	return reason, strings.Join(parts, "; ")
}

func primaryNames(names []string) string {
	if len(names) == 1 {
		return "primary " + names[0]
	}
	return "primaries " + joinNames(names)
}

func joinNames(names []string) string {
	const maxNames = 4
	if len(names) <= maxNames {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:maxNames], ", ") + fmt.Sprintf(", and %d more", len(names)-maxNames)
}

// messageWords splits a NodesUnreachable message at its separators, so that
// 10.0.0.1 does not match inside 10.0.0.12.
func messageWords(message string) map[string]struct{} {
	words := make(map[string]struct{})
	for _, word := range strings.FieldsFunc(message, func(r rune) bool { return strings.ContainsRune(" ,;()", r) }) {
		words[word] = struct{}{}
	}
	return words
}
