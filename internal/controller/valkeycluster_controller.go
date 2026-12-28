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
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// DefaultImage and DefaultExporterImage are used where a spec leaves the image
// empty. The manager sets them from its required image flags.
var (
	DefaultImage         string
	DefaultExporterImage string
)

const (
	DefaultPort           = 6379
	DefaultClusterBusPort = 16379
	DefaultExporterPort   = 9121

	// AclSecretType is the Secret type used for operator-managed ACL Secrets.
	AclSecretType = corev1.SecretType("valkey.io/acl")

	// Error messages
	statusUpdateFailedMsg = "failed to update status"
)

// ValkeyClusterReconciler reconciles a ValkeyCluster object
type ValkeyClusterReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  events.EventRecorder
	// ValkeyClients hands out pooled Valkey clients. SetupWithManager
	// requires it.
	ValkeyClients ClientProvider
	// Only suppresses duplicate recovery warnings; authorization lives in the API.
	takeoverWarnings sync.Map // client.ObjectKey -> [32]byte
	// What the last TakeoverWaitingForSync Warnings covered; see warnTakeoverWaits.
	takeoverSyncWaits sync.Map // client.ObjectKey -> [32]byte
	// What the last NodesUnreachable Warning covered; see lastUnreachableWarning.
	unreachableWarnings sync.Map // client.ObjectKey -> nodesUnreachableWarning
	// The last rival-primaries message; see reportRivalPrimaries.
	rivalPrimaryWarnings sync.Map // client.ObjectKey -> string

	// clusterStateFunc stands in for the scrape of the running cluster. It is
	// nil in production; tests set it, since envtest has no Valkey to dial.
	clusterStateFunc func(ctx context.Context, nodes *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState
}

const forceTakeoverAnnotation = "valkey.io/force-takeover"

// scrapeClusterState returns the observed cluster state, from the test hook when
// one is set and from the nodes otherwise.
func (r *ValkeyClusterReconciler) scrapeClusterState(ctx context.Context, nodes *valkeyiov1alpha1.ValkeyNodeList, dial valkey.DialFunc) *valkey.ClusterState {
	if r.clusterStateFunc != nil {
		return r.clusterStateFunc(ctx, nodes)
	}
	return valkey.GetClusterState(ctx, nodeAddresses(nodes), DefaultPort, dial)
}

// +kubebuilder:rbac:groups=valkey.io,resources=valkeyclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=valkey.io,resources=valkeyclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=valkey.io,resources=valkeyclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=valkey.io,resources=valkeynodes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/status,verbs=get;patch
// +kubebuilder:rbac:groups="apps",resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete

// Reconcile is the main reconciliation loop. On each invocation it drives the
// cluster one step closer to the desired state described by the ValkeyCluster
// spec. The pipeline runs in the following order:
//
//   - Ensure the headless Service exists (upsertService).
//   - Ensure PodDisruptionBudget exists (reconcilePodDisruptionBudget).
//   - Ensure internal ACL users are configured (reconcileUsersAcl).
//   - Keep each Secret left under its legacy name equal to its replacement
//     while the cluster's workloads still read it, then delete it
//     (retireLegacySecrets).
//   - Ensure the ConfigMap with valkey.conf and health-check scripts exists
//     (upsertConfigMap).
//   - Build the Valkey cluster state by connecting to each node and scraping
//     CLUSTER INFO / CLUSTER NODES.
//   - Stop if a Ready node rejects the operator's password
//     (nodesRejectingOperator), so the steps below never act on a partial
//     scrape.
//   - Without persistence, promote each orphaned replica Valkey cannot elect
//     with CLUSTER FAILOVER TAKEOVER, then requeue (promoteOrphanedReplicas).
//     A replica that has not finished its sync waits while the primary's
//     member can still restart with its data, for at most as long as
//     primary-handoff.sh waits for the hand-off (takeoverWaitsForSync). The
//     wait holds the node walk in every shard. This comes before the node
//     walk, which can wait at a member of another shard that is not Ready or
//     mid-roll. When every TAKEOVER fails, the walk runs, and the steps after
//     it wait for the next pass to retry.
//   - Ensure one ValkeyNode per (shard, node) pair exists, creating missing
//     nodes and propagating spec changes one at a time in shard order with
//     replicas updated before the primary (reconcileValkeyNodes). A shard whose
//     primary cannot be identified has its roll skipped; other shards still roll,
//     and once none is mid-roll the phases below run to repair it. A member
//     whose pod cannot be scheduled holds the roll at its shard: the phases
//     below run up to replication, other than slot assignment, and the pass
//     then reports the pod as unschedulable.
//   - Handle orphaned replicas with native failover where possible. Persistent
//     clusters without quorum require valkey.io/force-takeover before the
//     operator issues CLUSTER FAILOVER TAKEOVER (promoteOrphanedReplicas).
//     The approval is a person's call, so the replica's sync is not checked.
//   - Forget stale nodes that no longer have a backing ValkeyNode.
//   - MEET: batch-introduce all isolated pending nodes to the cluster via
//     CLUSTER MEET. Requeue to let gossip propagate.
//   - Assign slots: batch-assign hash-slot ranges to all primary-labeled
//     pending nodes via CLUSTER ADDSLOTSRANGE.
//   - Replicate: batch-attach all replica-labeled pending nodes to their
//     matching primaries via CLUSTER REPLICATE.
//   - Scale-in: if the cluster has more shards than desired, drain slots
//     from excess shards via CLUSTER MIGRATESLOTS and delete their
//     ValkeyNodes once fully drained.
//   - Verify that the expected number of shards and replicas exist.
//   - Verify that all 16384 hash slots are assigned.
//   - If everything is healthy, mark the cluster Ready and requeue after 30s
//     for periodic health checks.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/reconcile
func (r *ValkeyClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) { //nolint:gocyclo
	log := logf.FromContext(ctx)
	log.V(1).Info("reconcile...")

	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	if err := r.Get(ctx, req.NamespacedName, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			r.takeoverWarnings.Delete(req.NamespacedName)
			r.takeoverSyncWaits.Delete(req.NamespacedName)
			r.unreachableWarnings.Delete(req.NamespacedName)
			r.rivalPrimaryWarnings.Delete(req.NamespacedName)
			deleteClusterMetrics(req.Name, req.Namespace)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Every status write below sends status.failback whole, so take it from
	// the stored object before the first one rather than from the cache.
	r.refreshFailbackStatus(ctx, cluster)

	// During deletion (e.g. a foreground cascading delete, where the garbage
	// collector removes dependents before the cluster itself) reconciling would
	// recreate the very children being deleted and deadlock the delete
	if !cluster.DeletionTimestamp.IsZero() {
		r.takeoverWarnings.Delete(req.NamespacedName)
		r.takeoverSyncWaits.Delete(req.NamespacedName)
		r.unreachableWarnings.Delete(req.NamespacedName)
		r.rivalPrimaryWarnings.Delete(req.NamespacedName)
		return ctrl.Result{}, nil
	}

	initClusterMetrics(req.Name, req.Namespace)

	// A paused cluster gets its ValkeyNodes marked and its condition set, and
	// nothing else: no owned object is written and no command is sent.
	if reconciliationPaused(cluster) {
		if err := r.reconcilePaused(ctx, cluster); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: pausedRequeue}, nil
	}
	if resumed, err := r.resumeIfPaused(ctx, cluster); err != nil {
		return ctrl.Result{}, err
	} else if resumed {
		// Node status stayed frozen while paused. Give node controllers a turn
		// to refresh pod IPs and readiness before the cluster scrapes them.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	if err := r.upsertService(ctx, cluster); err != nil {
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonServiceError, err.Error(), metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, nil)
		return ctrl.Result{}, err
	}

	if err := r.reconcilePodDisruptionBudget(ctx, cluster); err != nil {
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonPodDisruptionBudgetError, err.Error(), metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, nil)
		return ctrl.Result{}, err
	}

	// Per-user Secret resolution failures must not stop topology work or block
	// changes to other users. reconcileUsersAcl already wrote the aclfile
	// (reusing previous password hashes for existing broken users and omitting
	// new ones), so those failures are reported on Degraded and the reconcile
	// carries on; see reportUsersACLUnresolved. Any other ACL failure (such as
	// an API error writing the internal ACL Secret) still returns here.
	aclErr := r.reconcileUsersAcl(ctx, cluster)
	// Returns before nodesRejectingOperator, so a refusal is not also
	// reported as OperatorAuthenticationFailed.
	if reportSystemPasswordSecretMissing(cluster, aclErr) {
		_ = r.updateStatus(ctx, cluster, nil)
		return ctrl.Result{RequeueAfter: authRetryInterval}, nil
	}
	var unresolved *userSecretUnresolvedError
	if aclErr != nil && !errors.As(aclErr, &unresolved) {
		// An ACL error that is not a per-user Secret resolution failure stops
		// reconciliation. Leave any prior UsersACLUnresolved Degraded intact so
		// a transient API failure (such as a 409 conflict on Secret update)
		// does not clear the condition and re-emit the warning on the next pass.
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonUsersAclError, aclErr.Error(), metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, nil)
		return ctrl.Result{}, aclErr
	}
	r.reportUsersACLUnresolved(ctx, cluster, aclErr)

	// Logged, not returned: a failure here must not stop the reconcile,
	// since that would also stop the nodes rolling off the legacy Secrets. It
	// is tried again on the next reconcile.
	if err := r.retireLegacySecrets(ctx, cluster); err != nil {
		log.Error(err, "failed to retire the legacy Secrets")
	}

	if err := r.upsertConfigMap(ctx, cluster); err != nil {
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonConfigMapError, err.Error(), metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, nil)
		return ctrl.Result{}, err
	}

	// Written before any ValkeyNode references it, so a pod never starts
	// against a trust bundle volume that does not exist yet.
	trustBundle, err := r.reconcileTrustBundle(ctx, cluster)
	if err != nil {
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonTrustBundleError, err.Error(), metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, nil)
		return ctrl.Result{}, err
	}
	configWarnings := make([]configWarning, 0, 2)
	// Surface a ConfigurationWarning condition when an explicit
	// terminationGracePeriodSeconds is too short for the graceful failover on
	// SIGTERM to finish before SIGKILL. The value is honoured; the operator does
	// not silently override it. The condition is idempotent, so the event fires
	// only when the cluster first enters the warning state.
	rec := recommendedGracePeriodSeconds(cluster)
	if g := cluster.Spec.TerminationGracePeriodSeconds; g != nil && *g < rec {
		msg := fmt.Sprintf("spec.terminationGracePeriodSeconds (%ds) is below the recommended %ds for cluster-manual-failover-timeout; SIGKILL may interrupt the graceful failover on shutdown", *g, rec)
		configWarnings = append(configWarnings, configWarning{
			reason:  valkeyiov1alpha1.ReasonGracePeriodTooShort,
			message: msg,
		})
	}
	configWarnings = append(configWarnings, startupProbeConfigWarnings(cluster)...)
	configWarnings = append(configWarnings, r.serviceAccountConfigWarnings(ctx, cluster)...)
	configWarnings = append(configWarnings, versionGateConfigWarnings(cluster)...)
	configWarnings = append(configWarnings, deprecatedFieldConfigWarnings(cluster)...)
	r.applyConfigurationWarnings(ctx, cluster, configWarnings)

	// Soft guard: TLS with IP announce (including default IP). Non-blocking.
	if cluster.GetTLS() != nil && !cluster.PrefersHostnameAnnounce() {
		msg := "networking.tls is set with preferredEndpointType IP (default when discovery is omitted); clients that re-dial announced pod IPs after CLUSTER SLOTS often fail certificate name checks. Prefer networking.discovery.preferredEndpointType Hostname and cert SANs for pod FQDNs under the headless Service"
		if !meta.IsStatusConditionTrue(cluster.Status.Conditions, valkeyiov1alpha1.ConditionTLSEndpointWarning) {
			log.Info("TLS enabled with IP endpoint announce", "preferredEndpointType", cluster.GetPreferredEndpointType())
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, valkeyiov1alpha1.ReasonTLSWithIPAnnounce, "ReconcileValkeyCluster", "%s", msg)
		}
		setCondition(cluster, valkeyiov1alpha1.ConditionTLSEndpointWarning, valkeyiov1alpha1.ReasonTLSWithIPAnnounce, msg, metav1.ConditionTrue)
	} else {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionTLSEndpointWarning)
	}

	nodes := &valkeyiov1alpha1.ValkeyNodeList{}
	if err := r.List(ctx, nodes, client.InNamespace(cluster.Namespace), client.MatchingLabels(map[string]string{LabelCluster: cluster.Name})); err != nil {
		log.Error(err, "failed to list ValkeyNodes")
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonValkeyNodeListError, err.Error(), metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, nil)
		return ctrl.Result{}, err
	}

	// One cluster-state snapshot per reconcile, shared throughout reconcile
	dial, err := r.ValkeyClients.ForCluster(ctx, cluster)
	if err != nil {
		log.Error(err, "failed to retrieve system user password")
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonSystemUsersAclError, err.Error(), metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, nil)
		return ctrl.Result{}, err
	}
	// Before the scrape, so a gate is earned only by a server container that
	// was already ready when its INFO was read.
	readyBefore := r.readyServerContainers(ctx, nodes)
	state := r.scrapeClusterState(ctx, nodes, dial)
	trackFailback(cluster, state, nodes, nowFn())

	// A node that rejects the operator's password is missing from state, so
	// the steps below would act on a partial view and blame the topology.
	if rejecting := nodesRejectingOperator(nodes); len(rejecting) > 0 {
		r.reportOperatorLockout(cluster, rejecting)
		// The scrape is partial here, so no gate can be earned. A nil state
		// still clears the gate of a pod whose server container restarted,
		// which reads only the pod's own status.
		if _, err := r.syncInitialSyncGates(ctx, nodes, nil, nil); err != nil {
			log.Error(err, "failed to update the initial sync readiness gate")
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, valkeyiov1alpha1.ReasonInitialSyncGateFailed, "SetReadinessGate",
				"%s", initialSyncGateFailedMessage(err))
		}
		// The partial scrape would zero the shard counts; keep the last ones.
		_ = r.updateStatus(ctx, cluster, nil)
		return ctrl.Result{RequeueAfter: authRetryInterval}, nil
	}
	if c := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded); c != nil &&
		c.Reason == valkeyiov1alpha1.ReasonOperatorAuthenticationFailed {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	}
	// Before the manual takeover, whose Degraded comes first when both apply.
	rivalReason, rivalMsg := r.reportRivalPrimaries(ctx, cluster, state, nodes)

	orphanCandidates := orphansToTakeOver(state)
	manualTakeover := cluster.Spec.Persistence != nil && !state.HasFailoverQuorum()
	if manualTakeover {
		stabilizeManualTakeoverReplicas(state, orphanCandidates)
	}
	awaitingManualTakeover := manualTakeover && len(orphanCandidates) > 0
	if cluster.Spec.Persistence != nil {
		if err := r.pruneRecoveredForceTakeoverIDs(ctx, cluster, state); err != nil {
			return ctrl.Result{}, fmt.Errorf("clear recovered takeover approvals: %w", err)
		}
	}
	if awaitingManualTakeover {
		noteReplacementPrimaries(state, orphanCandidates)
		r.setAwaitingManualTakeover(cluster, nodes, orphanCandidates)
	} else {
		r.clearAwaitingManualTakeover(cluster)
	}

	// Before the walk, which returns early on many paths. A failure leaves
	// each gate as it is until a later pass (initialSyncGateFailedMessage).
	gatesPending, gateErr := r.syncInitialSyncGates(ctx, nodes, state, readyBefore)
	if gateErr != nil {
		log.Error(gateErr, "failed to update the initial sync readiness gate")
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, valkeyiov1alpha1.ReasonInitialSyncGateFailed, "SetReadinessGate",
			"%s", initialSyncGateFailedMessage(gateErr))
	}

	// Without persistence the takeover cannot wait for the walk, which can stop
	// in another shard for as long as a member there is stuck: once
	// primary-handoff.sh stops waiting, a crashed primary restarts with its old
	// identity and its replica full-syncs from it. Going first also acts on a
	// fresh scrape: the walk can spend a proactive failover's timeout, and a
	// primary that comes back meanwhile must not be taken over. A takeover
	// that waits for its replica's sync returns here too, so it holds the walk,
	// for at most the hand-off window.
	takeoverFailed := false
	if cluster.Spec.Persistence == nil {
		window := primaryHandoffWait(cluster.Spec.Config)
		candidates, waiting := r.takeoverWaitsForSync(ctx, nodes, orphanCandidates, readyBefore, window)
		r.warnTakeoverWaits(cluster, nodes, waiting, window)
		if _, handled := r.promoteOrphanedReplicas(ctx, cluster, state, nodes, candidates); handled || len(waiting) > 0 {
			message := takeoverWaitMessage(nodes, waiting, window)
			setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonUpdatingNodes, message, metav1.ConditionFalse)
			setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonUpdatingNodes, message, metav1.ConditionTrue)
			_ = r.updateStatus(ctx, cluster, state)
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		// Any TAKEOVER that ran failed. The next pass retries here, on its
		// own scrape, so a failure does not hold the walk.
		takeoverFailed = len(candidates) > 0
	}

	// Reattach any replica still following a demoted or dead primary in a shard
	// that already has a live slot-owning primary, and heal any peer still
	// listing a live replica as a master at a higher config epoch. Running and
	// requeuing before the roll walk ensures stranded sibling replicas switch
	// over well before cluster-node-timeout triggers a phantom 0-slot failover
	// election, and prevents the walk from acting on a pre-reattach snapshot
	// where the reattaching replica still looks synced.
	reattached := r.reattachStrandedReplicas(ctx, cluster, state)
	healedGhosts := r.healGhostReplicaEpochs(ctx, cluster, state)
	if reattached > 0 || healedGhosts > 0 {
		if !awaitingManualTakeover {
			setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Waiting for replica topology to converge", metav1.ConditionFalse)
		}
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "Reconciling replica topology", metav1.ConditionTrue)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}

	rollSkipped := false
	// A held roll requeues like any roll in progress; only the message says
	// which shard is waiting and why. It comes up as a typed error so the
	// walk can stop at that node the way it stops at one mid-roll.
	var deferred *rollDeferredError
	var requeue bool
	if initialSyncGateHoldsWalk(gateErr) {
		// A pod the walk replaced now might never become Ready, so the walk
		// stops at the pods already replaced. The steps below still run, as
		// for a skipped roll.
		rollSkipped = true
		reportInitialSyncGateHold(cluster, gateErr)
	} else {
		requeue, err = r.reconcileValkeyNodes(ctx, cluster, nodes, state, trustBundle)
	}
	if errors.As(err, &deferred) {
		err = nil
	}
	rollHeld := errors.Is(err, errRollHeldUnschedulable)
	if errors.Is(err, errShardRollSkipped) || rollHeld {
		// A shard's roll was skipped because its primary is not identifiable,
		// or held at a member whose pod cannot be scheduled, as opposed to a
		// node being mid-roll, which still requeues below. Only the steps
		// further down can repair an unidentifiable primary, or join and attach
		// the nodes a held shard has rolled, so continue through them rather
		// than returning here. Set the conditions now, since a step below may
		// return before the Ready gate at the end.
		rollSkipped = true
		if errors.Is(err, errSlotOwnershipConflict) {
			setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonSlotOwnershipConflict, rivalMsg, metav1.ConditionFalse)
			setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonSlotOwnershipConflict, rivalMsg, metav1.ConditionTrue)
		} else {
			setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonUpdatingNodes, "Updating ValkeyNodes", metav1.ConditionFalse)
			setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonUpdatingNodes, "Updating ValkeyNodes", metav1.ConditionTrue)
		}
	} else if err != nil {
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonValkeyNodeError, err.Error(), metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{}, err
	} else if requeue {
		if manualTakeover {
			if hasAuthorizedOrphan(cluster, orphanCandidates) {
				result, _ := r.promoteOrphanedReplicas(ctx, cluster, state, nodes, orphanCandidates)
				_ = r.updateStatus(ctx, cluster, state)
				return result, nil
			}
			if healed, _ := r.healStaleAddressPeers(ctx, cluster, state); healed > 0 {
				r.recordStaleAddressesHealed(cluster, healed)
				reportStaleAddressHold(cluster, state)
				_ = r.updateStatus(ctx, cluster, state)
				return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
			}
		}
		// An unschedulable pod is reported first, whether the roll is under
		// way or deferred. When a primary's roll is deferred, the pod belongs
		// to a later shard or sits outside the shard loop: one in the
		// primary's shard or an earlier shard would have made the walk return
		// errRollHeldUnschedulable instead. A roll held at a Ready pod the
		// operator cannot reach takes precedence over an unschedulable member
		// of the same shard.
		if result, handled, err := r.handlePodSchedulingIssues(ctx, cluster, state); err != nil {
			setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonValkeyNodeError, err.Error(), metav1.ConditionFalse)
			_ = r.updateStatus(ctx, cluster, state)
			return ctrl.Result{}, err
		} else if handled {
			return result, nil
		}
		msg := "Updating ValkeyNodes"
		if deferred != nil {
			msg = fmt.Sprintf("%s: %s", msg, deferred.Error())
		}
		if !awaitingManualTakeover {
			setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonUpdatingNodes, msg, metav1.ConditionFalse)
		}
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonUpdatingNodes, msg, metav1.ConditionTrue)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}

	// A TAKEOVER that failed before the walk holds the steps below until the
	// next pass retries it: TAKEOVER before FORGET.
	if takeoverFailed {
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}

	// Promote replicas of dead primaries when quorum is lost.
	// TAKEOVER before FORGET so slots remain continuously owned.
	orphanResult, handled := r.promoteOrphanedReplicas(ctx, cluster, state, nodes, orphanCandidates)
	if handled {
		// Persist the manual-recovery condition and any other conditions set above.
		_ = r.updateStatus(ctx, cluster, state)
		return orphanResult, nil
	}

	// Re-introduce members whose addresses changed to every node whose table
	// still lists an old one, as after a full restart with persistence
	// (#275). Must run before forgetStaleNodes: such an entry can be flagged
	// fail, and CLUSTER FORGET would ban the reachable node from rejoining
	// for a minute. If every MEET fails, the steps below run, failback aside,
	// but the cluster does not read Ready while a stale entry remains.
	healed, staleAddresses := r.healStaleAddressPeers(ctx, cluster, state)
	if staleAddresses && !rollSkipped {
		// Set before the steps below: several of them end the pass without
		// setting Ready, which would leave an earlier Ready=True in place. A
		// skipped roll or a held walk set Ready False at detection, and keeps
		// its reason whether or not a MEET went out.
		reportStaleAddressHold(cluster, state)
	}
	if healed > 0 {
		r.recordStaleAddressesHealed(cluster, healed)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}

	r.forgetStaleNodes(ctx, cluster, state, nodes)

	// --- Phase 1: MEET all isolated nodes in one batch ---
	// A node with cluster_known_nodes <= 1 hasn't been introduced to the
	// cluster yet. CLUSTER MEET is idempotent and has no ordering
	// dependencies, so we issue it for every isolated pending node in a
	// single reconcile pass. Phase 2 refuses to assign slots to isolated
	// nodes, so every node is guaranteed to pass through here first.
	// After MEET, we requeue to let gossip propagate before proceeding
	// to slot assignment or replication.
	{
		met, err := r.meetIsolatedNodes(ctx, cluster, state)
		if err != nil {
			setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonNodeAddFailed, err.Error(), metav1.ConditionTrue)
			_ = r.updateStatus(ctx, cluster, state)
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		if met > 0 {
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "ClusterMeetBatch", "ClusterMeet", "Introduced %d isolated node(s) to the cluster", met)
			setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonAddingNodes, "Introducing nodes to cluster", metav1.ConditionTrue)
			setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Cluster is Reconciling", metav1.ConditionFalse)
			_ = r.updateStatus(ctx, cluster, state)
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
	}

	// --- Phase 1b: Merge disjoint cluster partitions ---
	// If reachable nodes of this cluster form multiple disjoint membership
	// partitions (for example after CLUSTER MEET handshakes timed out during a
	// transient cluster-bus block), re-introduce them via bidirectional MEET.
	if result, handled := r.reconcileSplitPartitions(ctx, cluster, state); handled {
		return result, nil
	}

	// --- Phase 2: Assign slots to all primary-labeled pending nodes ---
	// Slot assignment (CLUSTER ADDSLOTSRANGE) makes a pending node a
	// slot-owning primary. During scale-out (no unassigned slots), this
	// is a no-op; new primaries stay in PendingNodes until the rebalancer
	// migrates slots to them. A roll held at an unschedulable pod skips it:
	// the primaries up so far may not be all of them, and the free slots
	// would be split among those alone.
	if len(state.PendingNodes) > 0 && !rollHeld {
		assigned, err := r.assignSlotsToPendingPrimaries(ctx, cluster, state, nodes)
		if err != nil {
			setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonNodeAddFailed, err.Error(), metav1.ConditionTrue)
			_ = r.updateStatus(ctx, cluster, state)
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		if assigned > 0 {
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "PrimariesCreated", "AssignSlots", "Assigned slots to %d new primary node(s)", assigned)
			setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonAddingNodes, "Assigning slots to primaries", metav1.ConditionTrue)
			setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Cluster is Reconciling", metav1.ConditionFalse)
			_ = r.updateStatus(ctx, cluster, state)
			// Requeue so that the next reconcile sees the newly-created shards
			// in state.Shards, which replicas need for their lookup.
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
	}

	// --- Phase 3: REPLICATE all replica-labeled pending nodes ---
	// Replicas attach to their shard's primary in state.Shards, or during
	// scale-out to the new slot-less primary in PendingNodes via
	// findPendingShardPrimary. CLUSTER REPLICATE for different replicas targets
	// different primaries, so they can all be issued in one pass.
	if len(state.PendingNodes) > 0 {
		replicated, err := r.replicatePendingReplicas(ctx, cluster, state, nodes)
		if err != nil {
			setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonNodeAddFailed, err.Error(), metav1.ConditionTrue)
			_ = r.updateStatus(ctx, cluster, state)
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		if replicated > 0 {
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "ReplicasAttached", "CreateReplica", "Attached %d replica node(s)", replicated)
			setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonAddingNodes, "Attaching replicas", metav1.ConditionTrue)
			setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Cluster is Reconciling", metav1.ConditionFalse)
			_ = r.updateStatus(ctx, cluster, state)
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
	}

	// Build the effective shard list: state.Shards plus any pending primaries
	// that are scale-out leaders. During scale-out, GetClusterState places
	// new slot-less primaries in PendingNodes because it can't distinguish
	// them from unreplicated replicas. We use pod labels to identify them
	// and include them as empty shards for health checks and rebalancing.
	allShards := effectiveShards(state, nodes)

	// Handle scale-in: drain excess shards and clean up leftover ValkeyNodes.
	// This runs before pod scheduling checks so that excess shard pods from a
	// prior scale-up don't block scale-down when they can't be scheduled. A
	// held roll skips it: it can drain slots into, or delete replicas of, the
	// shard that is a member short.
	if !rollHeld {
		if result, requeue := r.handleScaleIn(ctx, cluster, state, nodes); requeue {
			// handleScaleIn only sets conditions, so persist them here.
			_ = r.updateStatus(ctx, cluster, state)
			return result, nil
		}
	}

	if result, handled, err := r.handlePodSchedulingIssues(ctx, cluster, state); err != nil {
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonValkeyNodeError, err.Error(), metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{}, err
	} else if handled {
		return result, nil
	}

	// Check cluster status
	if len(allShards) < int(cluster.Spec.Shards) {
		log.V(1).Info("missing shards, requeue..")
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "WaitingForShards", "CheckShards", "%d of %d shards exist", len(allShards), cluster.Spec.Shards)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonMissingShards, "Waiting for all shards to be created", metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "Creating shards", metav1.ConditionTrue)
		setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonMissingShards, "Waiting for shards", metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	for _, shard := range allShards {
		if len(shard.Nodes) < (1 + int(cluster.GetReplicasPerShard())) {
			log.V(1).Info("missing replicas, requeue..")
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "WaitingForReplicas", "CheckReplicas", "Shard has %d of %d nodes", len(shard.Nodes), 1+int(cluster.GetReplicasPerShard()))
			setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonMissingReplicas, "Waiting for all replicas to be created", metav1.ConditionFalse)
			setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "Creating replicas", metav1.ConditionTrue)
			setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonMissingReplicas, "Waiting for replicas", metav1.ConditionFalse)
			_ = r.updateStatus(ctx, cluster, state)
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
	}

	// Check if all slots are assigned
	unassignedSlots := state.GetUnassignedSlots()
	allSlotsAssigned := len(unassignedSlots) == 0
	if !allSlotsAssigned {
		log.V(1).Info("slots are not assigned, requeue..", "unassignedSlots", unassignedSlots)
		setCondition(cluster, valkeyiov1alpha1.ConditionSlotsAssigned, valkeyiov1alpha1.ReasonSlotsUnassigned, "Waiting for slots to be assigned", metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Waiting for all slots to be assigned", metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "Waiting for slots to be assigned", metav1.ConditionTrue)
		setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonSlotsUnassigned, "Waiting for slots to be assigned", metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}

	// Check that all replicas have their replication link up (master_link_status:up).
	// before marking the cluster Ready, we need to make sure all replicas are in sync with their primary.
	for _, shard := range allShards {
		for _, node := range shard.Nodes {
			if !node.IsReplicationInSync() {
				log.V(1).Info("replica not yet in sync, requeue..", "address", node.Address)
				setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Waiting for replicas to sync with primary", metav1.ConditionFalse)
				setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "Waiting for replica sync", metav1.ConditionTrue)
				_ = r.updateStatus(ctx, cluster, state)
				return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
			}
		}
	}

	// --- Rebalance slots across primaries (scale-out) ---
	// After all shards are healthy and all slots are assigned, check if
	// the slot distribution is uneven (e.g. a new shard was added with
	// zero slots). rebalanceSlots picks a single src→dst move per
	// reconcile and migrates up to rebalanceSlotBatchSize slots at a
	// time using CLUSTER MIGRATESLOTS (atomic migration, requires
	// Valkey >= 9.0). Each pass requeues so the next reconcile
	// re-evaluates cluster state with fresh topology before continuing.
	move, err := r.rebalanceSlots(ctx, cluster, allShards)
	if err != nil {
		log.Error(err, "slot rebalancing failed")
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "SlotRebalanceFailed", "RebalanceSlots", "Slot rebalancing failed: %v", err)
		setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonRebalanceFailed, err.Error(), metav1.ConditionTrue)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Cluster is Reconciling", metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonRebalancingSlots, "Rebalancing slots across primaries", metav1.ConditionTrue)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	if move != nil {
		// Clear any stale Degraded condition from earlier phases (e.g.
		// NodeAddFailed set when replicas couldn't attach to primaries
		// that hadn't received slots yet during scale-out). A users ACL
		// failure is not stale: only the ACL step clears it. Nor is a
		// failed migration: this pass may be its retry, which can fail
		// again; the healthy branch clears it once the slots are balanced.
		removeConditionUnlessReason(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded,
			valkeyiov1alpha1.ReasonUsersACLUnresolved, valkeyiov1alpha1.ReasonRebalanceFailed,
			valkeyiov1alpha1.ReasonStalePrimaryClaimsSlots, valkeyiov1alpha1.ReasonSlotOwnershipConflict)
		// Name the shard receiving this batch. With more than one shard
		// under its share, the name changes as each one fills.
		msg := "Rebalancing slots across primaries"
		if _, dstShard := nodeRoleAndShard(move.Dst.Address, nodes); dstShard >= 0 {
			msg = fmt.Sprintf("Rebalancing slots onto shard %d", dstShard)
		}
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, msg, metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonRebalancingSlots, msg, metav1.ConditionTrue)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}

	// A shard's roll was skipped or held, or a failed gate write held the
	// walk. Conditions were set at detection; persist them and requeue so the
	// next pass re-evaluates.
	if rollSkipped {
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}

	switch {
	case staleAddresses:
		// Every MEET the heal sent failed: a node still lists a member at an
		// old address, and can redirect clients for the member's slots there.
		// Ready and Progressing have been held since the heal.
	case gatesPending:
		const waiting = "Waiting for cluster pods to become Ready"
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, waiting, metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, waiting, metav1.ConditionTrue)
	default:
		// The cluster is otherwise healthy: fail back one shard whose quiet period
		// has ended, then re-read the topology.
		for _, f := range cluster.Status.Failback {
			if r.maybeFailback(ctx, cluster, state, nodes, int(f.Shard), false) {
				// Surface a lost write so a failed attempt cannot skip backoff.
				if err := r.updateStatus(ctx, cluster, state); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
			}
		}

		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonClusterHealthy, "Cluster is healthy", metav1.ConditionTrue)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconcileComplete, "No changes needed", metav1.ConditionFalse)
	}
	// A node whose ACL the operator cannot apply leaves the declared users out of
	// Valkey while every other check passes, so the cluster would otherwise read
	// as fully healthy with an ACL that is not in effect.
	//
	// Degraded is cleared only in the healthy branch. Removing it first and
	// setting it again would hand SetStatusCondition an absent condition every
	// reconcile, which resets LastTransitionTime and loses when the failure
	// actually started.
	//
	// An aclfile written while one or more user Secrets are unresolved is
	// already on Degraded (reportUsersACLUnresolved) and stays there: the nodes
	// load the assembled aclfile (with broken existing users keeping their last
	// hashes and broken new users omitted), so they report ACLApplied, but the
	// unresolved users' Secret passwords are not in effect. A node that cannot
	// load that aclfile is named in the same message.
	failed := nodesWithFailedACL(nodes)
	switch {
	case aclErr != nil:
		if len(failed) > 0 {
			base := truncateToMaxBytes(aclErr.Error(), maxUnresolvedConditionLen)
			msg := truncateToMaxBytes(base+aclNotAppliedSeparator+strings.Join(failed, ", "), maxConditionMessageLen)
			setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonUsersACLUnresolved,
				msg, metav1.ConditionTrue)
		}
	case len(failed) > 0:
		setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonACLApplyFailed,
			fmt.Sprintf("ACL not applied on %s", strings.Join(failed, ", ")), metav1.ConditionTrue)
	case rivalMsg != "":
		// reportRivalPrimaries leaves Degraded to a SplitClusterBlocked, which may have cleared since.
		setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, rivalReason, rivalMsg, metav1.ConditionTrue)
	default:
		meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		if !gatesPending && !staleAddresses {
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "ClusterReady", "ReconcileCluster", "Cluster ready: shards %d, replicasPerShard %d", cluster.Spec.Shards, cluster.GetReplicasPerShard())
		}
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonTopologyComplete, "All nodes joined cluster", metav1.ConditionTrue)
	setCondition(cluster, valkeyiov1alpha1.ConditionSlotsAssigned, valkeyiov1alpha1.ReasonAllSlotsAssigned, "All slots assigned", metav1.ConditionTrue)

	if err := r.updateStatus(ctx, cluster, state); err != nil {
		log.Error(err, statusUpdateFailedMsg)
		return ctrl.Result{}, err
	}

	log.V(1).Info("reconcile done")
	if staleAddresses {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	if gatesPending {
		log.V(1).Info("cluster pod readiness pending, rechecking", "after", initialSyncGateRecheck)
		return ctrl.Result{RequeueAfter: initialSyncGateRecheck}, nil
	}
	return ctrl.Result{RequeueAfter: failbackRequeueAfter(cluster, 30*time.Second)}, nil
}

type podSchedulingIssue struct {
	podName string
	message string
}

func (r *ValkeyClusterReconciler) handlePodSchedulingIssues(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) (ctrl.Result, bool, error) {
	issue, err := r.findPodSchedulingIssue(ctx, cluster)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if issue == nil {
		removeConditionIfReason(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonPodUnschedulable)
		removeConditionIfReason(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonPodUnschedulable)
		return ctrl.Result{}, false, nil
	}

	message := fmt.Sprintf("Pod %s is unschedulable", issue.podName)
	if issue.message != "" {
		message = fmt.Sprintf("%s: %s", message, issue.message)
	}
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "PodUnschedulable", "SchedulePod", "%s", message)
	ready := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
	if ready == nil || ready.Reason != valkeyiov1alpha1.ReasonAwaitingManualTakeover {
		setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonPodUnschedulable, message, metav1.ConditionTrue)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonPodUnschedulable, message, metav1.ConditionFalse)
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "Waiting for unschedulable pods to be scheduled", metav1.ConditionTrue)
	if err := r.updateStatus(ctx, cluster, state); err != nil {
		return ctrl.Result{}, false, err
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, true, nil
}

func (r *ValkeyClusterReconciler) findPodSchedulingIssue(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (*podSchedulingIssue, error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(map[string]string{LabelCluster: cluster.Name})); err != nil {
		return nil, fmt.Errorf("list Valkey pods: %w", err)
	}

	desiredShards := int(cluster.Spec.Shards)
	for i := range pods.Items {
		if label, ok := pods.Items[i].Labels[LabelShardIndex]; ok {
			si, err := strconv.Atoi(label)
			if err == nil && si >= desiredShards {
				continue
			}
		}
		if issue := podSchedulingIssueForPod(&pods.Items[i]); issue != nil {
			return issue, nil
		}
	}
	return nil, nil
}

func podSchedulingIssueForPod(pod *corev1.Pod) *podSchedulingIssue {
	if pod.DeletionTimestamp != nil {
		return nil
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled &&
			condition.Status == corev1.ConditionFalse &&
			condition.Reason == corev1.PodReasonUnschedulable {
			return &podSchedulingIssue{
				podName: pod.Name,
				message: condition.Message,
			}
		}
	}
	return nil
}

func headlessServiceName(clusterName string) string {
	return resourcePrefix + clusterName
}

// Create or update a headless service (client connects to pods directly)
func (r *ValkeyClusterReconciler) upsertService(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) error {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      headlessServiceName(cluster.Name),
			Namespace: cluster.Namespace,
		},
	}
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		// SetControllerReference already rejects another controller. This
		// error names the ValkeyNode. A free name is still created.
		// Another cluster object with the same name is not enough.
		if ref := metav1.GetControllerOfNoCopy(svc); ref != nil && ref.Kind == "ValkeyNode" {
			return fmt.Errorf("service %s/%s is owned by ValkeyNode %s", svc.Namespace, svc.Name, ref.Name)
		}
		svc.Labels = labels(cluster)
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		// ClusterIP is immutable after creation; preserve the existing value on updates.
		if svc.Spec.ClusterIP == "" {
			svc.Spec.ClusterIP = "None"
		}
		svc.Spec.Selector = map[string]string{LabelCluster: cluster.Name}
		// Protocol and TargetPort are API-server defaults; set them explicitly
		// so the rebuilt slice deep-equals the stored one and CreateOrUpdate
		// stops updating the Service on every reconcile (#315).
		svc.Spec.Ports = []corev1.ServicePort{{
			Name:       appName,
			Port:       DefaultPort,
			Protocol:   corev1.ProtocolTCP,
			TargetPort: intstr.FromInt32(DefaultPort),
		}}
		return controllerutil.SetControllerReference(cluster, svc, r.Scheme)
	})
	if err != nil {
		r.Recorder.Eventf(cluster, svc, corev1.EventTypeWarning, "ServiceUpdateFailed", "UpdateService", "Failed to upsert Service: %v", err)
		return err
	}
	if result == controllerutil.OperationResultCreated {
		r.Recorder.Eventf(cluster, svc, corev1.EventTypeNormal, "ServiceCreated", "CreateService", "Created headless Service")
	}
	return nil
}

// reconcileValkeyNodes ensures every (shard, nodeIndex) pair has a ValkeyNode CR.
// Each ValkeyNode manages exactly one Pod (Replicas=1) and is named
// deterministically:
//
//	<cluster>-<N>-<M>
//
// where N is the shard index and M is the node index (0 = initial primary,
// 1+ = replicas). It iterates shards in ascending order and nodes replica-first within each
// shard, using observed cluster state to identify the actual primary. At most one spec update is issued per reconcile.
// Once a node is updated or found not-ready after a prior update,
// the function returns (true, nil) so the caller requeues before advancing to the next node.
// A member whose server container is ready does not roll while another member
// of its shard has not settled (settlingShardMember), whichever comes first in
// the walk; the walk goes on to that member, which may still roll.
// A member whose pod the scheduler cannot place does not stop the walk in its
// shard, nor does a member held past it: the members after it, and those before
// it whose server container is ready, roll only if they hold no data
// (memberHoldsData) or replicaMayRollPastUnschedulable lets them through, the
// next shard is not started, and the function returns errRollHeldUnschedulable.
//
// For a 3-shard cluster with 2 replicas per shard, this produces 9 ValkeyNodes:
//
//	mycluster-0-0, mycluster-0-1, mycluster-0-2,
//	mycluster-1-0, mycluster-1-1, mycluster-1-2,
//	mycluster-2-0, mycluster-2-1, mycluster-2-2.
//
// clusterState is the reconcile's single observed-topology snapshot (see Reconcile).
// It drives replica-first ordering and proactive failover. It is safe to reuse
// across the loop: after an update we requeue immediately, re-scraping fresh
// state before any further rolls.
func (r *ValkeyClusterReconciler) reconcileValkeyNodes(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, nodes *valkeyiov1alpha1.ValkeyNodeList, clusterState *valkey.ClusterState, trustBundle string) (bool, error) {
	log := logf.FromContext(ctx)

	nodesPerShard := 1 + int(cluster.GetReplicasPerShard())
	totalCreated := 0

	observedTemplates, err := r.observedWorkloadTemplates(ctx, nodes)
	if err != nil {
		return false, err
	}

	// Set when a shard's roll is skipped; reported to the caller after the loop.
	// A tie outranks an unidentifiable primary, as its reason is more specific.
	var skipped error

	for shardIndex := range int(cluster.Spec.Shards) {
		if err := shardRollSkip(clusterState, shardIndex, nodesPerShard, nodes); err != nil {
			// Skip this shard only, never the whole reconcile: the later phases
			// (MEET/ADDSLOTSRANGE/REPLICATE, forgetStaleNodes, handleScaleIn,
			// rebalance) are what make an unidentifiable primary identifiable
			// again. The nodeDeferred and nodeRequeued cases below still return,
			// as those wait on a roll already under way.
			log.Info("skipping the roll of a shard", "shardIndex", shardIndex, "reason", err.Error())
			if !errors.Is(skipped, errSlotOwnershipConflict) {
				skipped = err
			}
			continue
		}
		requeue, created, err := r.reconcileShardValkeyNodes(ctx, cluster, shardIndex, nodesPerShard, nodes, clusterState, observedTemplates, trustBundle)
		totalCreated += created
		if err != nil || requeue {
			return requeue, err
		}
		// Every member of the shard is settled. When the roll moved its primary
		// away and node-index 0 has synced, hand it back now. The roll does not
		// wait for that sync: the next pass that finds it synced fails back.
		if r.maybeFailback(ctx, cluster, clusterState, nodes, shardIndex, true) {
			return true, nil
		}
	}

	if totalCreated > 0 {
		log.V(1).Info("created ValkeyNodes", "count", totalCreated)
	}
	return false, skipped
}

// shardRollSkip returns why the walk skips the shard's roll.
func shardRollSkip(clusterState *valkey.ClusterState, shardIndex, nodesPerShard int, nodes *valkeyiov1alpha1.ValkeyNodeList) error {
	if clusterState == nil {
		return nil
	}
	// If rolls are in progress but the primary of an active shard cannot be
	// identified from cluster state, skip it rather than roll in an unknown order.
	// New shards (not yet in the topology) are exempt — they need creation, not rolling.
	// A shard whose pods were all dropped from the scrape is not new while one
	// that replied, even with an error, still serves slots.
	// A primary on an excess node-index is identified: every in-spec node is a
	// replica, and scale-in needs one of them synced before it can fail over.
	if primaryNodeIndexForShard(shardIndex, nodesPerShard, nodes, clusterState) < 0 &&
		!shardPrimaryOnExcessNode(shardIndex, nodesPerShard, nodes, clusterState) &&
		(shardExistsInTopology(clusterState, shardIndex, nodes) || shardUnreadableButServing(clusterState, shardIndex, nodes)) {
		return errShardRollSkipped
	}
	// Rolling either claimant could lose the writes Valkey keeps.
	if ownershipTied(clusterState, shardIndex, nodes) {
		return errSlotOwnershipConflict
	}
	return nil
}

// reconcileShardValkeyNodes walks one shard's members replica-first.
func (r *ValkeyClusterReconciler) reconcileShardValkeyNodes(
	ctx context.Context,
	cluster *valkeyiov1alpha1.ValkeyCluster,
	shardIndex, nodesPerShard int,
	nodes *valkeyiov1alpha1.ValkeyNodeList,
	clusterState *valkey.ClusterState,
	observedTemplates map[string]observedWorkloadTemplate,
	trustBundle string,
) (requeue bool, created int, err error) {
	// Iterate nodes replica-first: use observed cluster state to identify the
	// actual primary (which may differ from node-index=0 after a failover)
	// and place it last.
	unschedulable := false
	// The first serving member whose roll waits for another member to settle.
	var waiting *rollDeferredError
	// The first member whose roll waits because its pod is Ready and the
	// operator cannot reach it.
	var unreachable *rollDeferredError
	// The first replica whose roll waits because it is the shard's only
	// synced replica; later replicas still get visited so missing replica
	// ValkeyNodes are created or broken replicas can roll, while the
	// primary is held until the replica roll can finish.
	var deferredReplica *rollDeferredError
	primaryIdx := primaryNodeIndexForShard(shardIndex, nodesPerShard, nodes, clusterState)
	for _, nodeIndex := range replicaFirstNodeOrder(shardIndex, nodesPerShard, nodes, clusterState) {
		if deferredReplica != nil && nodeIndex == primaryIdx {
			break
		}
		result, nodeErr := r.reconcileValkeyNode(ctx, cluster, shardIndex, nodeIndex, nodes, clusterState, observedTemplates, trustBundle, unschedulable)
		var deferred *rollDeferredError
		if errors.As(nodeErr, &deferred) {
			nodeErr = nil
		}
		if nodeErr != nil {
			return false, created, nodeErr
		}
		switch result {
		case nodeDeferred:
			if deferred.role == roleUnknown {
				// Walk on: a later member may still roll, such as one whose server
				// is not ready and may need this roll to recover.
				if unreachable == nil {
					unreachable = deferred
				}
				continue
			}
			if deferred.role == RoleReplica {
				if deferredReplica == nil {
					deferredReplica = deferred
				}
				continue
			}
			return true, created, r.deferRoll(ctx, cluster, nodes, clusterState, deferred)
		case nodeUnschedulable:
			unschedulable = true
		case nodeHeld:
			// Walk on: a later member that holds no data may carry the
			// term that keeps out the pod the scheduler cannot place, and
			// a missing one still has to be created. The hold can come
			// from settlingShardMember's direct read while the cache still
			// shows the stuck member Ready, so the pass ends held too.
			unschedulable = true
		case nodeWaiting:
			// Walk on to the member it waits for, which may need this roll
			// to recover, such as from a crash-looping pod template.
			if waiting == nil {
				waiting = deferred
			}
		case nodeRequeued:
			if unschedulable {
				return false, created, errRollHeldUnschedulable
			}
			if unreachable != nil {
				return true, created, r.deferRoll(ctx, cluster, nodes, clusterState, unreachable)
			}
			if deferredReplica != nil {
				return true, created, r.deferRoll(ctx, cluster, nodes, clusterState, deferredReplica)
			}
			if waiting != nil {
				return true, created, r.deferRoll(ctx, cluster, nodes, clusterState, waiting)
			}
			return true, created, nil
		case nodeCreated:
			created++
		}
	}
	if unreachable != nil {
		return true, created, r.deferRoll(ctx, cluster, nodes, clusterState, unreachable)
	}
	if unschedulable {
		return false, created, errRollHeldUnschedulable
	}
	if deferredReplica != nil {
		return true, created, r.deferRoll(ctx, cluster, nodes, clusterState, deferredReplica)
	}
	if waiting != nil {
		return true, created, r.deferRoll(ctx, cluster, nodes, clusterState, waiting)
	}
	return false, created, nil
}

// deferRoll keeps the shard converging while its roll waits: it MEETs isolated
// nodes, merges split partitions and REPLICATEs pending replicas, then requeues
// and hands the reason up for the status.
func (r *ValkeyClusterReconciler) deferRoll(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, nodes *valkeyiov1alpha1.ValkeyNodeList, clusterState *valkey.ClusterState, deferred *rollDeferredError) error {
	log := logf.FromContext(ctx)
	if clusterState == nil {
		return deferred
	}
	// Manual recovery must run before MEET or replication can change
	// the data or topology the user is inspecting.
	if cluster.Spec.Persistence != nil && !clusterState.HasFailoverQuorum() && len(orphansToTakeOver(clusterState)) > 0 {
		return deferred
	}
	// Roll deferred; MEET isolated nodes, merge any split
	// partitions, and REPLICATE pending replicas so the shard can
	// converge before the next reconcile.
	met, meetErr := r.meetIsolatedNodes(ctx, cluster, clusterState)
	if meetErr != nil {
		log.Error(meetErr, "meetIsolatedNodes failed during deferred roll")
	}
	// Skip split-partition merge planning on the same pass after any
	// MEET attempt (including a partial failure after the first
	// direction succeeded) so the planner does not act on a stale
	// snapshot and bridge overlapping partitions.
	if met == 0 && meetErr == nil {
		merged, report, mergeErr := r.mergeSplitPartitions(ctx, cluster, clusterState)
		if mergeErr != nil {
			log.Error(mergeErr, "mergeSplitPartitions failed during deferred roll")
		}
		r.reportSplitClusterBlocked(ctx, cluster, report)
		if merged > 0 {
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "SplitPartitionsMerged", "ClusterMeet", "Re-introduced %d split partition(s) via CLUSTER MEET", merged)
			// Requeue for a fresh scrape after re-introducing split
			// partitions rather than running replicatePendingReplicas
			// on the pre-merge snapshot.
			return deferred
		}
	}
	if _, replErr := r.replicatePendingReplicas(ctx, cluster, clusterState, nodes); replErr != nil {
		log.Error(replErr, "replicatePendingReplicas failed during deferred roll")
	}
	// Requeue, and hand the reason up for the status.
	return deferred
}

// nodeResult describes the outcome of reconciling a single ValkeyNode.
type nodeResult int

const (
	nodeUnchanged     nodeResult = iota // no spec change, node is ready
	nodeRequeued                        // spec updated or not ready, caller should requeue
	nodeCreated                         // new ValkeyNode was created
	nodeDeferred                        // roll deferred: no synced replica, or the pod is serving but unreachable
	nodeUnschedulable                   // not ready because the scheduler cannot place its pod
	nodeHeld                            // holds data, so it does not roll past an unschedulable member
	nodeWaiting                         // serving, so it does not roll while another member of its shard settles
)

// reconcileValkeyNode reconciles a single ValkeyNode for (shardIndex, nodeIndex).
// Returns a nodeResult signaling the outcome or required next action.
// observedTemplates is the reconcileValkeyNodes snapshot so WorkloadRevision,
// config revision and failover decisions stay consistent for the whole pass.
// pastUnschedulable is set past a member of the shard whose pod cannot be
// scheduled. A member that holds data and needs its pod replaced then returns
// nodeHeld instead of rolling, unless replicaMayRollPastUnschedulable lets it
// through.
func (r *ValkeyClusterReconciler) reconcileValkeyNode(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, shardIndex, nodeIndex int, nodes *valkeyiov1alpha1.ValkeyNodeList, clusterState *valkey.ClusterState, observedTemplates map[string]observedWorkloadTemplate, trustBundle string, pastUnschedulable bool) (nodeResult, error) {
	log := logf.FromContext(ctx)

	desired := buildClusterValkeyNode(cluster, shardIndex, nodeIndex)
	withTrustBundle(desired, trustBundle)

	node := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      desired.Name,
			Namespace: desired.Namespace,
		},
	}

	// Load current node (if any) for the config revision and failover decisions.
	current := &valkeyiov1alpha1.ValkeyNode{}
	currentExists := true
	if err := r.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
		if !apierrors.IsNotFound(err) {
			return nodeUnchanged, err
		}
		currentExists = false
	}

	observed := observedTemplates[desired.Name]
	var existing *valkeyiov1alpha1.ValkeyNode
	if currentExists {
		existing = current
	}
	if err := r.setDesiredConfigRevision(ctx, desired, existing, observed.configRevision); err != nil {
		return nodeUnchanged, err
	}
	if err := setDesiredWorkloadRevision(desired); err != nil {
		return nodeUnchanged, err
	}

	observedHash := observed.hash
	// Proactive failover only when the Spec update implies a real pod template
	// change, not pure WorkloadRevision backfill when the observed template
	// already matches.
	needsFailover := currentExists && needsProactiveFailoverForRoll(current, desired, observedHash)

	// The walk puts the shard's primary last, and the primary can move between
	// passes, so the member the last pass rolled can come later in this walk.
	if needsFailover {
		serving, err := r.serverContainerReady(ctx, current)
		if err != nil {
			return nodeUnchanged, err
		}
		if serving {
			settling, unschedulable, err := r.settlingShardMember(ctx, cluster, shardIndex, current.Name)
			if err != nil {
				return nodeUnchanged, err
			}
			if settling != "" {
				return nodeWaiting, &rollDeferredError{shardIndex: shardIndex, node: current.Name, cause: settling + " of its shard has not settled"}
			}
			pastUnschedulable = pastUnschedulable || unschedulable
		}
	}

	// A member that holds no data rolls anyway: it may carry the required term
	// that keeps out the pod the scheduler cannot place.
	if pastUnschedulable && needsFailover && memberHoldsData(current, clusterState) {
		if err := r.replicaMayRollPastUnschedulable(ctx, cluster, shardIndex, current, desired, clusterState); err != nil {
			log.V(1).Info("ValkeyNode holds data, not rolling it past an unschedulable member", "name", current.Name, "reason", err.Error())
			return nodeHeld, nil
		}
	}

	deferred, err := r.maybeProactiveFailoverBeforeRoll(ctx, cluster, clusterState, shardIndex, nodes, current, desired, needsFailover, pastUnschedulable)
	if err != nil {
		return nodeUnchanged, err
	}
	if deferred != nil {
		return nodeDeferred, deferred
	}

	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, node, func() error {
		node.Labels = desired.Labels
		node.Spec = desired.Spec
		return controllerutil.SetControllerReference(cluster, node, r.Scheme)
	})
	if err != nil {
		r.Recorder.Eventf(cluster, node, corev1.EventTypeWarning, "ValkeyNodeFailed", "ReconcileValkeyNode", "Failed to reconcile ValkeyNode: %v", err)
		return nodeUnchanged, err
	}
	switch result {
	case controllerutil.OperationResultCreated:
		r.Recorder.Eventf(cluster, node, corev1.EventTypeNormal, "ValkeyNodeCreated", "CreateValkeyNode", "Created ValkeyNode for shard %d node %d", shardIndex, nodeIndex)
		return nodeCreated, nil
	case controllerutil.OperationResultUpdated:
		// A spec change was applied (including WorkloadRevision advances). Requeue
		// so the node settles before the next one (one-at-a-time rolling update).
		log.V(1).Info("updated ValkeyNode, waiting for it to become ready", "name", node.Name)
		r.Recorder.Eventf(cluster, node, corev1.EventTypeNormal, "ValkeyNodeUpdated", "UpdateValkeyNode", "Updated ValkeyNode %s", node.Name)
		return nodeRequeued, nil
	case controllerutil.OperationResultNone:
		return r.handleUnchangedValkeyNode(ctx, node)
	default:
		log.V(1).Info("unexpected CreateOrUpdate result", "result", result, "name", node.Name)
	}
	return nodeUnchanged, nil
}

// nodeWorkloadRolledOut reports whether node's own StatefulSet or Deployment
// has finished rolling out to its current spec and pod runs that revision.
// Returns false if the workload does not exist yet or is still rolling out.
func nodeWorkloadRolledOut(ctx context.Context, reader client.Reader, node *valkeyiov1alpha1.ValkeyNode, pod *corev1.Pod) (bool, error) {
	key := client.ObjectKey{Name: valkeyNodeResourceName(node), Namespace: node.Namespace}
	switch node.Spec.WorkloadType {
	case valkeyiov1alpha1.WorkloadTypeDeployment:
		dep := &appsv1.Deployment{}
		if err := reader.Get(ctx, key, dep); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		replicas := int32(1)
		if dep.Spec.Replicas != nil {
			replicas = *dep.Spec.Replicas
		}
		return dep.Status.ObservedGeneration >= dep.Generation &&
			dep.Status.UpdatedReplicas >= replicas &&
			dep.Status.Replicas == dep.Status.UpdatedReplicas, nil
	default:
		sts := &appsv1.StatefulSet{}
		if err := reader.Get(ctx, key, sts); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		replicas := int32(1)
		if sts.Spec.Replicas != nil {
			replicas = *sts.Spec.Replicas
		}
		return sts.Status.ObservedGeneration >= sts.Generation &&
			sts.Status.UpdatedReplicas >= replicas &&
			sts.Status.UpdateRevision != "" &&
			pod.Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.UpdateRevision, nil
	}
}

// nodeSurvivingSyncedCopy reports whether node can be counted as a surviving
// synced copy for another member's roll. It rejects nodes with an unobserved
// spec update, pods that are gone, terminating, or replaced at a different IP,
// and non-Ready nodes whose own workload rollout is not confirmed complete.
func nodeSurvivingSyncedCopy(ctx context.Context, reader client.Reader, node *valkeyiov1alpha1.ValkeyNode, scrapedIP string) (bool, error) {
	if node.Status.ObservedGeneration > 0 && node.Generation != node.Status.ObservedGeneration {
		return false, nil
	}
	var pod *corev1.Pod
	if reader != nil && node.Status.PodName != "" {
		fresh := &corev1.Pod{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: node.Status.PodName}, fresh); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		if fresh.DeletionTimestamp != nil || fresh.Status.PodIP != scrapedIP {
			return false, nil
		}
		pod = fresh
	}
	if nodeReady(node) {
		return true, nil
	}
	if reader == nil || pod == nil {
		return false, nil
	}
	readyCond := meta.FindStatusCondition(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
	if readyCond == nil || readyCond.Reason != valkeyiov1alpha1.ValkeyNodeReasonPodNotReady || !serverRunningAndReady(pod) {
		return false, nil
	}
	return nodeWorkloadRolledOut(ctx, reader, node, pod)
}

// keptSyncedReplicas filters synced replicas to in-spec kept nodes
// (node-index < nodesPerShard when nodesPerShard > 0) that are confirmed
// surviving copies via an uncached read when a client is available. Passing
// nodesPerShard == 0 skips the in-spec index bound so a simultaneous scale-in
// to 0 replicas and roll can still fail over onto an existing synced replica.
// When excludeCurrent is true, current's own address is omitted so callers can
// count surviving sibling copies independently of current's own generation or
// readiness state.
func (r *ValkeyClusterReconciler) keptSyncedReplicas(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, shardIndex, nodesPerShard int, replicas []*valkey.NodeState, fallbackNodes *valkeyiov1alpha1.ValkeyNodeList, current *valkeyiov1alpha1.ValkeyNode, excludeCurrent bool) ([]*valkey.NodeState, error) {
	reader := r.uncachedReader()
	nodes := fallbackNodes
	if reader != nil {
		fresh := &valkeyiov1alpha1.ValkeyNodeList{}
		if err := reader.List(ctx, fresh, client.InNamespace(cluster.Namespace),
			client.MatchingLabels{LabelCluster: cluster.Name, LabelShardIndex: strconv.Itoa(shardIndex)}); err != nil {
			return nil, err
		}
		nodes = fresh
	}
	var kept []*valkey.NodeState
	for _, rep := range replicas {
		if excludeCurrent && current != nil && rep.Address == current.Status.PodIP {
			continue
		}
		if nodes == nil {
			kept = append(kept, rep)
			continue
		}
		idx := slices.IndexFunc(nodes.Items, func(n valkeyiov1alpha1.ValkeyNode) bool {
			return n.Status.PodIP == rep.Address
		})
		if idx < 0 {
			continue
		}
		node := &nodes.Items[idx]
		if nodesPerShard > 0 {
			nodeIndex, err := strconv.Atoi(node.Labels[LabelNodeIndex])
			if err != nil || nodeIndex < 0 || nodeIndex >= nodesPerShard {
				continue
			}
		}
		ok, err := nodeSurvivingSyncedCopy(ctx, reader, node, rep.Address)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		kept = append(kept, rep)
	}
	return kept, nil
}

// maybeProactiveFailoverBeforeRoll runs proactive failover when rolling a
// primary and gates a roll when it would leave a shard with
// replicasPerShard >= 2 without another synced kept replica. It returns why
// the roll has to wait when the primary lacks enough synced replicas, the
// failover did not complete, the replica is the shard's only synced replica
// (unless cleared to roll past an unschedulable member), or the operator
// cannot reach the node's pod while its server container is ready, and nil
// when the roll may proceed.
func (r *ValkeyClusterReconciler) maybeProactiveFailoverBeforeRoll(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, clusterState *valkey.ClusterState, shardIndex int, nodes *valkeyiov1alpha1.ValkeyNodeList, current, desired *valkeyiov1alpha1.ValkeyNode, rolling, pastUnschedulable bool) (*rollDeferredError, error) {
	log := logf.FromContext(ctx)
	if clusterState == nil || !rolling {
		return nil, nil
	}
	requiredReplicas := int(cluster.GetReplicasPerShard())
	nodesPerShard := 1 + requiredReplicas
	primaryWaits := func(cause string) *rollDeferredError {
		return &rollDeferredError{shardIndex: shardIndex, role: RolePrimary, node: current.Name, cause: cause}
	}
	shard, replicas := findFailoverShard(clusterState, current.Status.PodIP)
	if shard != nil {
		keepLimit := nodesPerShard
		if requiredReplicas == 0 {
			keepLimit = 0
		}
		replicas, err := r.keptSyncedReplicas(ctx, cluster, shardIndex, keepLimit, replicas, nodes, current, false)
		if err != nil {
			return nil, err
		}
		if len(replicas) == 0 {
			if requiredReplicas == 0 {
				return nil, nil
			}
			log.Info("primary has no synced replicas, deferring roll",
				"name", current.Name, "address", current.Status.PodIP,
				"shardNodes", len(shard.Nodes),
				"shardId", shard.Id)
			return primaryWaits("the shard has no synced replica to fail over to"), nil
		}
		if requiredReplicas >= 2 && len(replicas) < 2 {
			log.Info("primary has only one synced replica, waiting for another to sync before failing over",
				"name", current.Name, "address", current.Status.PodIP,
				"syncedReplicas", len(replicas),
				"shardId", shard.Id)
			return primaryWaits("the shard has only 1 synced replica; waiting for another replica to sync before failing over"), nil
		}
		log.Info("proactive failover before rolling primary",
			"name", current.Name, "address", current.Status.PodIP,
			"syncedReplicas", len(replicas))
		if err := proactiveFailoverFn(ctx, r.Recorder, cluster, shard, replicas); err != nil {
			// Do not authorize the Spec update (and pod roll) until failover succeeds
			// or the primary no longer needs failover (checked on next reconcile).
			log.Info("proactive failover did not complete, deferring roll",
				"name", current.Name, "err", err)
			return primaryWaits(fmt.Sprintf("the proactive failover to a synced replica did not complete (%v)", err)), nil
		}
		if current.Labels[LabelNodeIndex] == "0" {
			markRollHandoff(cluster, shardIndex)
		}
		return nil, nil
	}
	if requiredReplicas == 0 {
		return nil, nil
	}
	// findFailoverShard returned nil for one of four reasons:
	// 1. Node is the shard primary but has no synced replicas: wait for replica to rejoin
	// 2. Node is in a shard and is a replica: wait if rolling it would drop the
	//    last synced kept replica of a shard with replicasPerShard >= 2
	// 3. The scrape could not dial the node: wait while its server container
	//    is ready, as its role is unknown (holdUnreachableReadyRoll)
	// 4. Node isn't in any shard (isolated): safe to roll
	serverReady := func() (bool, error) { return r.serverContainerReady(ctx, current) }
	hold, err := holdUnreachableReadyRoll(current, clusterState, serverReady, func() (*valkeyiov1alpha1.ValkeyNodeList, error) {
		members := &valkeyiov1alpha1.ValkeyNodeList{}
		err := r.List(ctx, members, client.InNamespace(cluster.Namespace),
			client.MatchingLabels{LabelCluster: cluster.Name, LabelShardIndex: strconv.Itoa(shardIndex)})
		return members, err
	})
	if err != nil {
		return nil, err
	}
	if hold {
		log.Info("cannot reach pod whose server container is ready, deferring its roll", "name", current.Name, "address", current.Status.PodIP)
		return &rollDeferredError{shardIndex: shardIndex, role: roleUnknown, node: current.Name, cause: "the operator cannot reach its pod, whose server container is ready"}, nil
	}
	shardInState := clusterState.FindShardForAddress(current.Status.PodIP)
	if shardInState != nil && shardInState.GetPrimaryNode() != nil && shardInState.GetPrimaryNode().Address == current.Status.PodIP {
		log.Info("primary has no synced replicas, deferring roll",
			"name", current.Name, "address", current.Status.PodIP,
			"shardNodes", len(shardInState.Nodes),
			"shardId", shardInState.Id)
		return primaryWaits("the shard has no synced replica to fail over to"), nil
	}
	if requiredReplicas >= 2 && shardInState != nil {
		synced := shardInState.GetSyncedReplicas(clusterState)
		currentSynced := slices.ContainsFunc(synced, func(rep *valkey.NodeState) bool {
			return rep.Address == current.Status.PodIP
		})
		if currentSynced {
			others, err := r.keptSyncedReplicas(ctx, cluster, shardIndex, nodesPerShard, synced, nodes, current, true)
			if err != nil {
				return nil, err
			}
			if len(others) == 0 {
				if pastUnschedulable || (desired != nil && r.replicaMayRollPastUnschedulable(ctx, cluster, shardIndex, current, desired, clusterState) == nil) {
					return nil, nil
				}
				log.Info("replica is the shard's only synced replica, deferring roll",
					"name", current.Name, "address", current.Status.PodIP,
					"shardNodes", len(shardInState.Nodes),
					"shardId", shardInState.Id)
				return &rollDeferredError{
					shardIndex: shardIndex,
					role:       RoleReplica,
					node:       current.Name,
					cause:      "the shard has no other synced replica",
				}, nil
			}
		}
	}
	return nil, nil
}

// handleUnchangedValkeyNode waits until a settled node is Ready before advancing.
func (r *ValkeyClusterReconciler) handleUnchangedValkeyNode(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (nodeResult, error) {
	log := logf.FromContext(ctx)
	if !specObserved(node) {
		log.V(1).Info("ValkeyNode spec not yet observed by controller, waiting",
			"name", node.Name,
			"generation", node.Generation,
			"observedGeneration", node.Status.ObservedGeneration)
		return nodeRequeued, nil
	}
	if !nodeReady(node) {
		// No spec change, but the node hasn't reached Ready yet (e.g.
		// still starting after a prior update). Unlike Updated above, we
		// only wait when not-ready; a ready unchanged node is safe to
		// advance past.
		if unschedulablePod(ctx, r.Client, node) != nil {
			log.V(1).Info("ValkeyNode pod is unschedulable, moving on in its shard", "name", node.Name)
			return nodeUnschedulable, nil
		}
		log.V(1).Info("ValkeyNode not yet ready, waiting", "name", node.Name)
		return nodeRequeued, nil
	}
	if c := meta.FindStatusCondition(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionLiveConfigApplied); c != nil && c.Status == metav1.ConditionFalse {
		log.V(1).Info("ValkeyNode live config not yet applied, waiting", "name", node.Name)
		return nodeRequeued, nil
	}
	return nodeUnchanged, nil
}

// specObserved reports whether the ValkeyNode controller has observed node's
// latest spec. A node it has not written status for yet counts as observed, so
// callers also check its Ready condition.
func specObserved(node *valkeyiov1alpha1.ValkeyNode) bool {
	return node.Status.ObservedGeneration == 0 || node.Generation == node.Status.ObservedGeneration
}

// settlingShardMember returns the name of a member of the shard, other than
// self, that has not settled. When every other member has settled, it returns
// "" and whether one of them is not Ready because its pod is unschedulable. A
// member has settled once its ValkeyNode controller has observed its latest
// spec and it is Ready with its server container ready on a pod that is not
// terminating (livePod), its pod is unschedulable, or its workload runs the
// template its spec asks for and its server container is ready on a pod that
// workload has rolled out (workloadRolledOut), as when only a sidecar or a
// config error keeps it not Ready. A template a member has yet to apply
// (templatePending) does not count when self has one too: the two would wait
// for each other, and neither would get the spec that fixes them. Only the
// members the spec asks for count, and a missing one does not. Everything is
// read through the APIReader, since right after a pass rolls a member the cache
// can still show it Ready on its previous generation or miss a workload it has
// just recreated. A member that cannot be read has not settled.
func (r *ValkeyClusterReconciler) settlingShardMember(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, shardIndex int, self string) (string, bool, error) {
	reader := r.uncachedReader()
	members := &valkeyiov1alpha1.ValkeyNodeList{}
	if err := reader.List(ctx, members, client.InNamespace(cluster.Namespace),
		client.MatchingLabels{LabelCluster: cluster.Name, LabelShardIndex: strconv.Itoa(shardIndex)}); err != nil {
		return "", false, fmt.Errorf("listing the shard's ValkeyNodes: %w", err)
	}
	byName := make(map[string]*valkeyiov1alpha1.ValkeyNode, len(members.Items))
	for i := range members.Items {
		byName[members.Items[i].Name] = &members.Items[i]
	}
	selfPending := false
	if n := byName[self]; n != nil {
		var err error
		if selfPending, _, err = templatePending(ctx, reader, n); err != nil {
			return "", false, fmt.Errorf("reading the workload of %s: %w", self, err)
		}
	}
	unschedulable := false
	for nodeIndex := range 1 + int(cluster.GetReplicasPerShard()) {
		name := valkeyNodeName(cluster.Name, shardIndex, nodeIndex)
		n := byName[name]
		if name == self || n == nil {
			continue
		}
		if !specObserved(n) {
			return name, false, nil
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: n.Namespace, Name: n.Status.PodName}}
		live := func() bool {
			up, err := livePod(ctx, reader, pod, serverRunningAndReady)
			return err == nil && up != nil
		}
		if nodeReady(n) {
			// Ready can lag a pod a drain or a delete has just made terminate.
			if !live() {
				return name, false, nil
			}
			continue
		}
		if unschedulablePod(ctx, reader, n) != nil {
			unschedulable = true
			continue
		}
		if n.Status.PodName == "" {
			return name, false, nil
		}
		pending, missing, err := templatePending(ctx, reader, n)
		if err != nil || pending && !selfPending {
			return name, false, nil
		}
		if missing {
			// No rollout to check, only the pod the workload left behind.
			if !live() {
				return name, false, nil
			}
			continue
		}
		if serving, err := workloadRolledOut(ctx, reader, n, pod, serverRunningAndReady); err != nil || !serving {
			return name, false, nil
		}
	}
	return "", unschedulable, nil
}

// templatePending reports whether n has a template left to apply, so it can
// restart by itself: its workload is missing, or does not run the template its
// spec asks for, as after a failed StatefulSet write. Without a
// Spec.WorkloadRevision, n applies no template to a workload it has
// (workloadRevisionAllows).
func templatePending(ctx context.Context, reader client.Reader, n *valkeyiov1alpha1.ValkeyNode) (pending, missing bool, err error) {
	template, err := observedPodTemplate(ctx, reader, n)
	if err != nil {
		return false, false, err
	}
	if template == nil {
		return true, true, nil
	}
	return n.Spec.WorkloadRevision != "" && podTemplateRollHash(*template) != n.Spec.WorkloadRevision, false, nil
}

// observedWorkloadTemplate is what the parent reads from a node's observed
// StatefulSet or Deployment template.
type observedWorkloadTemplate struct {
	// hash is podTemplateRollHash of the template.
	hash string
	// configRevision is the pinned config revision the template references.
	configRevision string
}

// observedWorkloadTemplates returns each cluster node's observed workload
// template summary. Nodes without a workload are absent.
func (r *ValkeyClusterReconciler) observedWorkloadTemplates(ctx context.Context, nodes *valkeyiov1alpha1.ValkeyNodeList) (map[string]observedWorkloadTemplate, error) {
	out := make(map[string]observedWorkloadTemplate, len(nodes.Items))
	for i := range nodes.Items {
		n := &nodes.Items[i]
		template, err := observedPodTemplate(ctx, r.Client, n)
		if err != nil {
			return nil, err
		}
		if template == nil {
			continue
		}
		out[n.Name] = observedWorkloadTemplate{
			hash:           podTemplateRollHash(*template),
			configRevision: mountedConfigRevision(&template.Spec),
		}
	}
	return out, nil
}

// observedPodTemplate returns the pod template of a node's workload, or nil when
// the workload does not exist.
func observedPodTemplate(ctx context.Context, reader client.Reader, node *valkeyiov1alpha1.ValkeyNode) (*corev1.PodTemplateSpec, error) {
	key := client.ObjectKey{Name: valkeyNodeResourceName(node), Namespace: node.Namespace}
	switch node.Spec.WorkloadType {
	case valkeyiov1alpha1.WorkloadTypeDeployment:
		dep := &appsv1.Deployment{}
		if err := reader.Get(ctx, key, dep); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		return &dep.Spec.Template, nil
	default:
		// StatefulSet or empty (CRD default).
		sts := &appsv1.StatefulSet{}
		if err := reader.Get(ctx, key, sts); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		return &sts.Spec.Template, nil
	}
}

const (
	// gracePeriodBufferSeconds is added on top of cluster-manual-failover-timeout
	// so the SIGTERM-triggered failover has headroom to finish before SIGKILL.
	gracePeriodBufferSeconds = 10
	// defaultFailoverTimeoutSeconds mirrors the Valkey default for
	// cluster-manual-failover-timeout (5000ms).
	defaultFailoverTimeoutSeconds = 5
	// defaultGracePeriodSeconds mirrors the Kubernetes default
	// terminationGracePeriodSeconds.
	defaultGracePeriodSeconds = 30
)

// failoverTimeoutSeconds returns cluster-manual-failover-timeout in whole
// seconds (rounded up), or the Valkey default when unset or unparseable.
func failoverTimeoutSeconds(config map[string]string) int64 {
	v, ok := config["cluster-manual-failover-timeout"]
	if !ok {
		return defaultFailoverTimeoutSeconds
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || ms <= 0 {
		return defaultFailoverTimeoutSeconds
	}
	return (ms + 999) / 1000
}

// recommendedGracePeriodSeconds is the smallest terminationGracePeriodSeconds
// that lets a SIGTERM-triggered failover finish before SIGKILL.
func recommendedGracePeriodSeconds(cluster *valkeyiov1alpha1.ValkeyCluster) int64 {
	return failoverTimeoutSeconds(cluster.Spec.Config) + gracePeriodBufferSeconds
}

// effectiveGracePeriodSeconds is the grace period the operator applies to the
// Valkey pods: the user's value when set, otherwise a safe default that is at
// least the Kubernetes default and the recommended minimum.
func effectiveGracePeriodSeconds(cluster *valkeyiov1alpha1.ValkeyCluster) int64 {
	if cluster.Spec.TerminationGracePeriodSeconds != nil {
		return *cluster.Spec.TerminationGracePeriodSeconds
	}
	if rec := recommendedGracePeriodSeconds(cluster); rec > defaultGracePeriodSeconds {
		return rec
	}
	return defaultGracePeriodSeconds
}

// nodeTLSFromCluster resolves the cluster's TLS intent into the node's TLS
// view.
func nodeTLSFromCluster(cluster *valkeyiov1alpha1.ValkeyCluster) *valkeyiov1alpha1.NodeTLSSpec {
	tlsSpec := cluster.GetTLS()
	if tlsSpec == nil {
		return nil
	}
	return &valkeyiov1alpha1.NodeTLSSpec{
		ServerName: tlsServerName(ptr.Deref(tlsSpec.ServerName, ""), cluster.Name, cluster.Namespace, cluster.GetClusterDomain()),
		Certificates: valkeyiov1alpha1.NodeTLSCertificates{
			Server: valkeyiov1alpha1.NodeCertificateRef{
				SecretName: tlsSpec.Certificates.Server.SecretName,
			},
		},
		ClientAuth: &valkeyiov1alpha1.NodeTLSClientAuthSpec{
			Mode:            tlsSpec.ClientAuthMode(),
			CertificateUser: tlsSpec.ClientAuthCertificateUser(),
		},
	}
}

// serviceAccountConfigWarnings checks whether the explicitly requested ServiceAccount exists.
func (r *ValkeyClusterReconciler) serviceAccountConfigWarnings(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) []configWarning {
	sa := ptr.Deref(cluster.Spec.ServiceAccountName, "")
	if sa == "" {
		return nil
	}
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: sa}, &corev1.ServiceAccount{})
	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err):
		return []configWarning{{
			reason:  valkeyiov1alpha1.ReasonServiceAccountNotFound,
			message: fmt.Sprintf("ServiceAccount %q does not exist; Pods will fail to create until it is created", sa),
		}}
	default:
		logf.FromContext(ctx).V(1).Info("could not verify ServiceAccount", "serviceAccount", sa, "err", err)
		return []configWarning{{
			reason:  valkeyiov1alpha1.ReasonServiceAccountLookupFailed,
			message: fmt.Sprintf("could not verify ServiceAccount %q exists: %v", sa, err),
		}}
	}
}

// buildClusterValkeyNode constructs the ValkeyNode CR for a given (shard, node) position.
func buildClusterValkeyNode(cluster *valkeyiov1alpha1.ValkeyCluster, shardIndex int, nodeIndex int) *valkeyiov1alpha1.ValkeyNode {
	// Start with recommended k8s labels; instance is the cluster name and component is "valkey-node".
	l := baseLabels(cluster.Name, "valkey-node")
	// Inherit user-defined labels from the parent cluster at lower priority.
	for k, v := range cluster.Labels {
		if _, exists := l[k]; !exists {
			l[k] = v
		}
	}
	// Operator-specific labels always take precedence.
	l[LabelCluster] = cluster.Name
	l[LabelShardIndex] = strconv.Itoa(shardIndex)
	l[LabelNodeIndex] = strconv.Itoa(nodeIndex)

	var scheduling valkeyiov1alpha1.SchedulingSpec
	if cluster.Spec.Scheduling != nil {
		scheduling = *cluster.Spec.Scheduling
	}

	// Only set the field when it differs from the Kubernetes default, so existing
	// clusters that resolve to the default keep a nil value and are not rolled on
	// operator upgrade.
	// Store the user's value verbatim when set, so an explicit change (including
	// back to the Kubernetes default) always propagates to the pod. When unset,
	// only populate the field if the derived default deviates from the Kubernetes
	// pod default, so existing clusters that resolve to the default are not rolled
	// on operator upgrade.
	var gracePeriod *int64
	if cluster.Spec.TerminationGracePeriodSeconds != nil {
		g := *cluster.Spec.TerminationGracePeriodSeconds
		gracePeriod = &g
	} else if d := effectiveGracePeriodSeconds(cluster); d != defaultGracePeriodSeconds {
		gracePeriod = &d
	}

	// Curate node-axis scheduling primitives from node.spread, merged with the
	// user's escape-hatch passthrough. Preserve nil when nothing is curated.
	shardMode, primariesMode, podsMode := effectiveNodeSpread(cluster.Spec.Scheduling)
	affinity := withNodeShardAntiAffinity(scheduling.Affinity, cluster.Name, shardIndex, shardMode)
	topologySpreadConstraints := scheduling.TopologySpreadConstraints
	if curated := nodeSpreadTSCs(cluster.Name, nodeIndex, primariesMode, podsMode); len(curated) > 0 {
		topologySpreadConstraints = append(
			append([]corev1.TopologySpreadConstraint{}, topologySpreadConstraints...),
			curated...,
		)
	}

	zoneShardMode, zonePrimariesMode, zonePodsMode := effectiveZoneSpread(cluster.Spec.Scheduling)
	if curated := zoneSpreadTSCs(cluster.Name, shardIndex, nodeIndex, zoneShardMode, zonePrimariesMode, zonePodsMode); len(curated) > 0 {
		topologySpreadConstraints = append(
			append([]corev1.TopologySpreadConstraint{}, topologySpreadConstraints...),
			curated...,
		)
	}

	// Pin the pod to its deterministic zone, ANDed with the user's passthrough
	// nodeSelector. Kubernetes ANDs nodeSelector with any nodeAffinity the user
	// supplies, so the escape hatch is left verbatim.
	nodeSelector := withZonePin(scheduling.NodeSelector, zoneForPod(effectiveZonePinning(cluster.Spec.Scheduling), shardIndex, nodeIndex))

	// Resolve the cluster-level exporter default (nil means enabled) into an
	// explicit true; a ValkeyNode runs the sidecar only then. Disabled stays
	// nil: old operators omitted false, so an explicit false would make
	// nodeRequiresRoll fail over upgraded clusters over a no-op spec diff.
	var exporter valkeyiov1alpha1.ExporterSpec
	if cluster.Spec.Exporter != nil {
		exporter = *cluster.Spec.Exporter
	}
	exporter.Enabled = nil
	if cluster.Spec.ExporterEnabled() {
		enabled := true
		exporter.Enabled = &enabled
	}
	// An empty image means the default; keep it off the node spec.
	if ptr.Deref(exporter.Image, "") == "" {
		exporter.Image = nil
	}

	// Hostname announce only when discovery selects Hostname. ClusterDomain is
	// always written so node TLS ServerName matches the one ForCluster dials with.
	var preferredEndpoint valkeyiov1alpha1.PreferredEndpointType
	if cluster.PrefersHostnameAnnounce() {
		preferredEndpoint = valkeyiov1alpha1.PreferredEndpointTypeHostname
	}
	clusterDomain := cluster.GetClusterDomain()

	return &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      valkeyNodeName(cluster.Name, shardIndex, nodeIndex),
			Namespace: cluster.Namespace,
			Labels:    l,
		},
		Spec: valkeyiov1alpha1.ValkeyNodeSpec{
			Image:                         ptr.Deref(cluster.Spec.Image, ""),
			ImagePullSecrets:              cluster.Spec.ImagePullSecrets,
			WorkloadType:                  ptr.Deref(cluster.Spec.WorkloadType, ""),
			Persistence:                   cluster.Spec.Persistence,
			Resources:                     cluster.Spec.Resources,
			NodeSelector:                  nodeSelector,
			Affinity:                      affinity,
			Tolerations:                   scheduling.Tolerations,
			PriorityClassName:             ptr.Deref(scheduling.PriorityClassName, ""),
			TopologySpreadConstraints:     topologySpreadConstraints,
			Exporter:                      exporter,
			Containers:                    cluster.Spec.Containers,
			Probes:                        cluster.Spec.Probes,
			SharedConfigMapName:           GetSharedConfigMapName(cluster.Name),
			UsersACLSecretName:            getInternalSecretName(cluster.Name),
			TLS:                           nodeTLSFromCluster(cluster),
			Config:                        cluster.Spec.Config,
			PodSecurityContext:            cluster.Spec.PodSecurityContext,
			ServiceAccountName:            ptr.Deref(cluster.Spec.ServiceAccountName, ""),
			PodMetadata:                   cluster.Spec.PodMetadata,
			TerminationGracePeriodSeconds: gracePeriod,
			PreferredEndpointType:         preferredEndpoint,
			ClusterDomain:                 clusterDomain,
			Service:                       nodeServiceFromCluster(cluster),
		},
	}
}

// nodeServiceFromCluster copies the cluster opt-in onto the node.
// Nil clears it. The cluster writes one node spec per reconcile, so turning
// the field off removes Services one node at a time.
func nodeServiceFromCluster(cluster *valkeyiov1alpha1.ValkeyCluster) *valkeyiov1alpha1.ValkeyNodeServiceSpec {
	if !cluster.PerNodeServicesEnabled() {
		return nil
	}
	return &valkeyiov1alpha1.ValkeyNodeServiceSpec{}
}

// nodeAddresses returns the pod IPs of every node that has one. Nodes still
// waiting for an IP are skipped: there is nothing to dial.
func nodeAddresses(nodes *valkeyiov1alpha1.ValkeyNodeList) []string {
	ips := []string{}
	for _, node := range nodes.Items {
		if node.Status.PodIP == "" {
			continue
		}
		ips = append(ips, node.Status.PodIP)
	}
	return ips
}

// healStaleAddressPeers re-introduces reachable cluster members to nodes whose
// gossip tables still point at addresses the members no longer hold.
//
// When every pod restarts at the same time (full Kubernetes cluster restart,
// node pool replacement) with persistence enabled, each node comes back with
// a new pod IP but a nodes.conf listing its peers' old IPs. A single restarted
// member is re-discovered through the survivors, but with no survivors there
// is no gossip path at all: every node keeps dialing dead addresses, all peers
// stay fail?/fail, and the cluster never re-forms on its own (#275).
//
// The operator knows both sides — the current address of every member (scraped
// via ValkeyNode pod IPs) and each node's stale view (CLUSTER NODES) — so it
// re-introduces the reachable member to the viewer with CLUSTER MEET. The
// handshake carries the member's node ID; since the ID is already known, the
// viewer rebinds the existing entry to the new address.
//
// A node that flags its entry fail? or fail is skipped once another node got
// a MEET for the same member in the pass: gossip from that node carries the
// new address to it (see FindStaleAddressPeers). Without the skip a full
// N-node restart whose tables flag every peer would issue ~N² MEETs in one
// pass — needless churn on a large cluster. Gossip moves no other entry, so
// each other node that lists a member at an old address gets its own MEET in
// the same pass. The handshake also registers the viewer's current address on
// the target. The cluster does not read Ready while FindStaleAddressPeers
// finds a pair, even on a pass where every MEET fails.
//
// Returns the number of MEETs issued, and whether FindStaleAddressPeers found
// any pair; failures are logged and skipped (and don't count as met) so one
// unreachable node doesn't block healing the rest.
func (r *ValkeyClusterReconciler) healStaleAddressPeers(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) (healed int, stale bool) {
	log := logf.FromContext(ctx)
	met := map[string]bool{}
	pairs := state.FindStaleAddressPeers()
	for _, pair := range pairs {
		viewer, reachable := pair.Viewer, pair.Reachable
		if pair.Failing && met[reachable.Id] {
			continue
		}
		log.Info("re-introducing peer whose address changed",
			"viewer", viewer.Address, "peer", reachable.Address, "peerId", reachable.Id)
		if err := viewer.Client.Do(ctx, viewer.Client.B().ClusterMeet().Ip(reachable.Address).Port(int64(reachable.Port)).Build()).Error(); err != nil {
			log.Error(err, "CLUSTER MEET failed", "from", viewer.Address, "to", reachable.Address)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ClusterMeetFailed", "ClusterMeet", "CLUSTER MEET %v -> %v failed: %v", viewer.Address, reachable.Address, err)
			continue
		}
		met[reachable.Id] = true
		healed++
	}
	return healed, len(pairs) > 0
}

func (r *ValkeyClusterReconciler) recordStaleAddressesHealed(cluster *valkeyiov1alpha1.ValkeyCluster, healed int) {
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "StaleAddressesHealed", "ClusterMeet", "Re-introduced %d peer link(s) whose addresses changed", healed)
}

// announcedClientKeys set the address a node gives clients in place of its own
// IP, the first to clients that connect over IPv4 and the second over IPv6.
// They are reserved although the operator leaves them unset: spec.config
// reaches every node unchanged, so one value would make every node announce
// the same client address. They stay reserved until the operator passes each
// node its own announced address.
var announcedClientKeys = []string{"cluster-announce-client-ipv4", "cluster-announce-client-ipv6"}

// reportStaleAddressHold sets Ready and Progressing while the heal finds a
// stale peer entry. The one of announcedClientKeys for the IP family of the
// pod IPs the scrape dials replaces each member's pod IP in every table,
// where no MEET changes it, so Progressing names that key when a spec.config
// stored before the keys were reserved still sets it.
func reportStaleAddressHold(cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) {
	msg := "Re-introducing peers with changed addresses"
	if nodes := state.AllNodes(); len(nodes) > 0 {
		key := announcedClientKeys[0]
		if net.ParseIP(nodes[0].Address).To4() == nil {
			key = announcedClientKeys[1]
		}
		if _, ok := cluster.Spec.Config[key]; ok {
			msg += fmt.Sprintf("; spec.config sets %s: a client address announced for the pods' IP family replaces each member's pod IP in every table, "+
				"so this repeats until spec.config drops that key (see Reserved keys in docs/valkeycluster.md)", key)
		}
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, msg, metav1.ConditionTrue)
	if ready := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady); ready == nil || ready.Reason != valkeyiov1alpha1.ReasonAwaitingManualTakeover {
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Cluster is Reconciling", metav1.ConditionFalse)
	}
}

// findMeetTarget picks the best node to MEET all isolated nodes against.
// Priority:
//  1. a reachable shard primary, it owns slots and is an established cluster
//     member even if cluster_known_nodes is 1 (e.g. a single-node cluster
//     being scaled up)
//  2. a shard member whose failure is not confirmed, e.g. a replica when every
//     primary is down, since an isolated seed would start a separate cluster
//  3. any shard member: it just answered the operator, so a peer's failure
//     report is likely stale, and it is still in the cluster that owns the
//     slots
//  4. a non-isolated pending node from a previous MEET batch
//  5. the first isolated node as a bootstrap seed when every single node is
//     isolated (fresh bootstrap, first reconcile)
func findMeetTarget(state *valkey.ClusterState, isolated []*valkey.NodeState) *valkey.NodeState {
	var healthy, member *valkey.NodeState
	for _, shard := range state.Shards {
		p := shard.GetPrimaryNode()
		if p != nil && len(p.GetSlots()) > 0 && !state.IsNodeFailedByMajority(p.Id) {
			return p
		}
		for _, n := range shard.Nodes {
			if member == nil {
				member = n
			}
			if healthy == nil && !state.IsNodeFailedByMajority(n.Id) {
				healthy = n
			}
		}
	}
	if healthy != nil {
		return healthy
	}
	if member != nil {
		return member
	}
	for _, node := range state.PendingNodes {
		if node.HasConfirmedPeer() && !state.HasExternalPeer(node) {
			return node
		}
	}
	return isolated[0]
}

// meetIsolatedNodes issues CLUSTER MEET for every isolated pending node
// (cluster_known_nodes <= 1). Phase 2 (assignSlotsToPendingPrimaries)
// refuses to assign slots to isolated nodes, so every node is guaranteed
// to pass through this function before receiving slots or replicating.
//
// Isolated nodes join at their default configEpoch (0) so the operator does
// not pre-assign a higher epoch to a node that will replicate an existing
// shard. Valkey's own configEpoch collision rule can still bump a fresh node
// above an epoch-0 primary before CLUSTER REPLICATE (because a new node is
// initially a master); healGhostReplicaEpochs handles any resulting stale
// ghost-master entry. When a primary later claims slots that peers still list
// under a dead owner, assignSlotsToPendingPrimaries bumps its epoch with
// CLUSTER BUMPEPOCH right before CLUSTER ADDSLOTSRANGE.
//
// MEET is idempotent and has no ordering dependencies, so all isolated nodes
// can be introduced in a single pass. We pick a single "meet target" node
// and MEET all others against it:
//
//   - If any non-isolated node exists (shard primary with cluster_known_nodes
//     > 1, or a pending node from a previous MEET batch), use it as the
//     target so new nodes join the existing cluster.
//   - If all nodes are isolated (fresh bootstrap), use the first isolated
//     node as a bootstrap seed. All others MEET this seed, and gossip
//     propagates the full topology from there.
//
// Returns the number of nodes that were MEET'd.
func (r *ValkeyClusterReconciler) meetIsolatedNodes(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) (int, error) {
	log := logf.FromContext(ctx)

	var isolated []*valkey.NodeState
	for _, node := range state.PendingNodes {
		if node.IsIsolated() {
			isolated = append(isolated, node)
		}
	}
	if len(isolated) == 0 {
		return 0, nil
	}

	// Find a well-connected node to MEET all isolated nodes against.
	// Falls back to an isolated node as a bootstrap seed if every node
	// is isolated (fresh bootstrap).
	meetTarget := findMeetTarget(state, isolated)

	// Exclude the meet target from the MEET loop during bootstrap.
	if meetTarget == isolated[0] {
		isolated = isolated[1:]
	}

	met := 0
	for _, node := range isolated {
		// Bidirectional MEET: the isolated node MEETs the target, AND the
		// target MEETs the isolated node. Bidirectional MEET avoids the
		// fragmentation problem where one-way MEET + slow gossip creates
		// subclusters: by having the target actively reach out, the new
		// node is guaranteed to appear in the target's node table
		// immediately, not after gossip propagation.
		log.V(1).Info("meet node", "node", node.Address, "target", meetTarget.Address)
		if err := node.Client.Do(ctx, node.Client.B().ClusterMeet().Ip(meetTarget.Address).Port(int64(meetTarget.Port)).Build()).Error(); err != nil {
			log.Error(err, "CLUSTER MEET failed", "from", node.Address, "to", meetTarget.Address)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ClusterMeetFailed", "ClusterMeet", "CLUSTER MEET %v -> %v failed: %v", node.Address, meetTarget.Address, err)
			return met, err
		}
		if err := meetTarget.Client.Do(ctx, meetTarget.Client.B().ClusterMeet().Ip(node.Address).Port(int64(node.Port)).Build()).Error(); err != nil {
			log.Error(err, "CLUSTER MEET failed", "from", meetTarget.Address, "to", node.Address)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ClusterMeetFailed", "ClusterMeet", "CLUSTER MEET %v -> %v failed: %v", meetTarget.Address, node.Address, err)
			return met, err
		}
		met++
	}
	return met, nil
}

// reconcileSplitPartitions runs mergeSplitPartitions and updates cluster status
// when a merge was attempted, blocked, or failed.
func (r *ValkeyClusterReconciler) reconcileSplitPartitions(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) (ctrl.Result, bool) {
	merged, report, err := r.mergeSplitPartitions(ctx, cluster, state)
	blockedMsg := r.reportSplitClusterBlocked(ctx, cluster, report)
	if err != nil {
		// Preserve Degraded=SplitClusterBlocked when another partition is
		// blocked so subsequent passes do not treat the unchanged block as new
		// and repeat its Warning event; mergeSplitPartitions already emitted a
		// ClusterMeetFailed warning for the command error.
		if blockedMsg == "" {
			setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonNodeAddFailed, err.Error(), metav1.ConditionTrue)
		}
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, true
	}
	if merged > 0 {
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "SplitPartitionsMerged", "ClusterMeet", "Re-introduced %d split partition(s) via CLUSTER MEET", merged)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "Re-introducing split cluster partitions", metav1.ConditionTrue)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Cluster is Reconciling", metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, true
	}
	if blockedMsg != "" {
		setCondition(cluster, valkeyiov1alpha1.ConditionClusterFormed, valkeyiov1alpha1.ReasonSplitClusterBlocked, blockedMsg, metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonSplitClusterBlocked, blockedMsg, metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonSplitClusterBlocked, blockedMsg, metav1.ConditionFalse)
		_ = r.updateStatus(ctx, cluster, state)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, true
	}
	return ctrl.Result{}, false
}

func splitClusterBlockedMessage(report valkey.SplitPartitionReport) string {
	switch {
	case report.ConflictingPartitions > 0 && report.ExternalPeerPartitions > 0:
		return fmt.Sprintf("Cannot auto-merge split cluster partitions: %d partition(s) have overlapping slot ownership and %d are blocked by active peer(s) outside this cluster; manual intervention required",
			report.ConflictingPartitions, report.ExternalPeerPartitions)
	case report.ConflictingPartitions > 0:
		return fmt.Sprintf("Cannot auto-merge split cluster partitions: %d partition(s) have overlapping slot ownership; manual intervention required",
			report.ConflictingPartitions)
	case report.ExternalPeerPartitions > 0:
		return fmt.Sprintf("Cannot auto-merge split cluster partitions: %d partition(s) are blocked by active peer(s) outside this cluster; manual intervention required",
			report.ExternalPeerPartitions)
	default:
		return ""
	}
}

// reportSplitClusterBlocked reflects refused split-partition merges on
// Degraded, emitting one Info log and Warning event when the block first
// appears or changes and logging subsequent passes at V(1). Clears Degraded
// when a previous SplitClusterBlocked condition resolves.
func (r *ValkeyClusterReconciler) reportSplitClusterBlocked(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, report valkey.SplitPartitionReport) string {
	var previous metav1.Condition
	if found := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded); found != nil {
		previous = *found
	}
	wasBlocked := previous.Status == metav1.ConditionTrue && previous.Reason == valkeyiov1alpha1.ReasonSplitClusterBlocked
	msg := splitClusterBlockedMessage(report)
	if msg == "" {
		if wasBlocked {
			meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
		}
		return ""
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonSplitClusterBlocked, msg, metav1.ConditionTrue)
	if wasBlocked && previous.Message == msg {
		logf.FromContext(ctx).V(1).Info("split cluster auto-merge still blocked",
			"conflictingPartitions", report.ConflictingPartitions,
			"externalPeerPartitions", report.ExternalPeerPartitions)
		return msg
	}
	logf.FromContext(ctx).Info("skipping auto-merge for split cluster partition(s)",
		"conflictingPartitions", report.ConflictingPartitions,
		"externalPeerPartitions", report.ExternalPeerPartitions)
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, valkeyiov1alpha1.ReasonSplitClusterBlocked, "MergeSplitPartitions", "%s", msg)
	return msg
}

// mergeSplitPartitions detects disjoint membership partitions among the
// cluster's reachable nodes and re-introduces non-overlapping partitions into
// the anchor partition via bidirectional CLUSTER MEET.
//
// Partitions with overlapping slot ownership or active external peers are skipped
// to avoid silently discarding writes or joining unrelated clusters, and
// partitions with an active handshake in flight are left alone until the
// handshake completes or times out.
func (r *ValkeyClusterReconciler) mergeSplitPartitions(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) (int, valkey.SplitPartitionReport, error) {
	log := logf.FromContext(ctx)
	report := state.FindSplitPartitions()
	if len(report.Merges) == 0 {
		return 0, report, nil
	}

	merged := 0
	for _, m := range report.Merges {
		if m.Anchor.Client == nil || m.Representative.Client == nil {
			continue
		}
		log.Info("re-introducing split cluster partition",
			"anchor", m.Anchor.Address, "anchorId", m.Anchor.Id,
			"representative", m.Representative.Address, "representativeId", m.Representative.Id)
		if err := m.Representative.Client.Do(ctx, m.Representative.Client.B().ClusterMeet().Ip(m.Anchor.Address).Port(int64(m.Anchor.Port)).Build()).Error(); err != nil {
			log.Error(err, "CLUSTER MEET failed", "from", m.Representative.Address, "to", m.Anchor.Address)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ClusterMeetFailed", "ClusterMeet", "CLUSTER MEET %v -> %v failed: %v", m.Representative.Address, m.Anchor.Address, err)
			return merged, report, err
		}
		if err := m.Anchor.Client.Do(ctx, m.Anchor.Client.B().ClusterMeet().Ip(m.Representative.Address).Port(int64(m.Representative.Port)).Build()).Error(); err != nil {
			log.Error(err, "CLUSTER MEET failed", "from", m.Anchor.Address, "to", m.Representative.Address)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ClusterMeetFailed", "ClusterMeet", "CLUSTER MEET %v -> %v failed: %v", m.Anchor.Address, m.Representative.Address, err)
			return merged, report, err
		}
		merged++
	}
	return merged, report, nil
}

// parseBumpEpochReply parses the simple-string reply of CLUSTER BUMPEPOCH:
// "BUMPED <epoch>" or "STILL <epoch>".
func parseBumpEpochReply(reply string) (bumped bool, epoch int64, err error) {
	status, rawEpoch, ok := strings.Cut(strings.TrimSpace(reply), " ")
	if !ok {
		return false, 0, fmt.Errorf("unexpected CLUSTER BUMPEPOCH reply %q", reply)
	}
	epoch, err = strconv.ParseInt(rawEpoch, 10, 64)
	if err != nil || epoch < 0 {
		return false, 0, fmt.Errorf("invalid CLUSTER BUMPEPOCH epoch in reply %q", reply)
	}
	switch status {
	case "BUMPED":
		return true, epoch, nil
	case "STILL":
		return false, epoch, nil
	default:
		return false, 0, fmt.Errorf("unexpected CLUSTER BUMPEPOCH status in reply %q", reply)
	}
}

// ensureEpochForSlotAssignment ensures node holds a configEpoch strictly higher
// than any listed owner of nodeRanges (and at least as high as any scraped
// cluster_current_epoch) before issuing CLUSTER ADDSLOTSRANGE.
//
// During initial cluster bootstrap (no peer lists any owner for nodeRanges and
// cluster_current_epoch is 0 across all scraped nodes), no epoch bump is needed
// and the node stays at epoch 0. Otherwise (a scraped peer lists a dead owner
// for those slots, or the cluster has already advanced past epoch 0 — so a
// peer missed by this scrape or restarting from nodes.conf may still remember
// a prior owner), CLUSTER BUMPEPOCH advances node's configEpoch so peers accept
// its ADDSLOTSRANGE announcement instead of overriding it via UPDATE messages.
//
// Returns ready=false (with nil error) if gossip has not yet delivered the
// cluster's current epoch to node or if CLUSTER BUMPEPOCH did not advance past
// the required epoch; the caller skips ADDSLOTSRANGE so a future reconcile can
// retry.
func (r *ValkeyClusterReconciler) ensureEpochForSlotAssignment(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, node *valkey.NodeState, nodeRanges []valkey.SlotsRange) (bool, error) {
	log := logf.FromContext(ctx)
	hasListedOwner, maxOwnerEpoch := state.ListedSlotOwnerMaxEpoch(nodeRanges)
	maxClusterEpoch := state.MaxCurrentEpoch()
	if !hasListedOwner && maxClusterEpoch == 0 {
		return true, nil
	}

	minPeerEpoch := max(maxClusterEpoch, maxOwnerEpoch)

	// Wait until gossip has delivered the cluster's current epoch to this node
	// before bumping. Calling CLUSTER BUMPEPOCH while node.CurrentEpoch() is
	// behind could bump it to an epoch equal to maxOwnerEpoch (e.g. 0 -> 1 when
	// the dead owner is at epoch 1), after which subsequent CLUSTER BUMPEPOCH
	// calls would return "STILL 1" because myself->configEpoch == maxEpoch.
	if node.CurrentEpoch() < minPeerEpoch {
		log.V(1).Info("deferring CLUSTER BUMPEPOCH until node learns cluster current epoch",
			"node", node.Address, "nodeCurrentEpoch", node.CurrentEpoch(),
			"maxClusterEpoch", maxClusterEpoch, "maxOwnerEpoch", maxOwnerEpoch)
		return false, nil
	}

	reply, err := node.Client.Do(ctx, node.Client.B().ClusterBumpepoch().Build()).ToString()
	if err != nil {
		return false, err
	}
	bumped, epoch, err := parseBumpEpochReply(reply)
	if err != nil {
		return false, err
	}

	// A fresh bump must strictly exceed both the highest scraped currentEpoch
	// and the highest listed owner epoch. A "STILL" reply means the node
	// already held the highest epoch it knows (for example after an earlier
	// bump whose ADDSLOTSRANGE transiently failed and was already gossiped to
	// peers), which is safe as long as it strictly beats every listed owner
	// and is at least maxClusterEpoch.
	if bumped {
		if epoch > minPeerEpoch {
			return true, nil
		}
	} else {
		if epoch > 0 && epoch > maxOwnerEpoch && epoch >= maxClusterEpoch {
			return true, nil
		}
	}

	log.Info("deferring CLUSTER ADDSLOTSRANGE; bumped epoch has not passed cluster epoch yet",
		"node", node.Address, "reply", reply,
		"maxClusterEpoch", maxClusterEpoch, "maxOwnerEpoch", maxOwnerEpoch)
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "SlotAssignmentDeferred", "AssignSlots",
		"Deferred slot assignment %s on %s: CLUSTER BUMPEPOCH returned %q (maxClusterEpoch=%d, maxOwnerEpoch=%d)",
		valkey.FormatSlotsRanges(nodeRanges), node.Address, reply, maxClusterEpoch, maxOwnerEpoch)
	return false, nil
}

// assignSlotsToPendingPrimaries assigns hash-slot ranges to non-isolated
// pending nodes whose pod labels indicate they are primaries (node index 0
// within their shard). During scale-out (no unassigned slots available) it
// returns 0 — new primaries stay in PendingNodes for the rebalancer to handle.
// If any new primary is still without a confirmed peer (isolated or still in
// an uncompleted MEET handshake), slot assignment waits so the free slot range
// is split evenly across all new primaries in one pass.
func (r *ValkeyClusterReconciler) assignSlotsToPendingPrimaries(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) (int, error) {
	log := logf.FromContext(ctx)

	// Collect primary pending nodes (node index 0 = primary), holding
	// assignment if any new primary lacks a confirmed peer:
	//  - CLUSTER INFO's cluster_known_nodes counts in-flight handshake entries,
	//    so checking only IsIsolated() would assign slots while the cluster-bus
	//    handshake is still blocked and strand the primary in its own partition
	//    if the handshake times out (#700).
	//  - If only a subset of new primaries have finished their handshakes on a
	//    pass, assigning all free slots to that subset leaves the rest to the
	//    rebalancer (which requires Valkey 9.0+). Holding until every new
	//    primary has a confirmed peer splits the range once.
	//  - Exception: when the entire expected cluster is a single node
	//    (1 shard, 0 replicas), isolation is the permanent correct state,
	//    there is nobody to MEET, so the guard is skipped.
	//  - Post-failover replacements whose shard already has a member in the
	//    topology are always skipped.
	isSingleNodeCluster := cluster.Spec.Shards == 1 && cluster.GetReplicasPerShard() == 0
	primaries := make([]*valkey.NodeState, 0, len(state.PendingNodes))
	waitingForPeer := 0
	for _, node := range state.PendingNodes {
		role, shardIndex := nodeRoleAndShard(node.Address, nodes)
		if role != RolePrimary {
			continue
		}
		if shardExistsInTopology(state, shardIndex, nodes) {
			log.V(1).Info("skipping slot assignment; shard already exists in topology (post-failover)",
				"shardIndex", shardIndex, "node", node.Address)
			continue
		}
		if !node.HasConfirmedPeer() && !isSingleNodeCluster {
			waitingForPeer++
			continue
		}
		primaries = append(primaries, node)
	}
	if len(primaries) == 0 {
		return 0, nil
	}
	if waitingForPeer > 0 {
		log.V(1).Info("deferring slot assignment while other pending primaries await a confirmed peer",
			"readyPrimaries", len(primaries), "waitingPrimaries", waitingForPeer)
		return 0, nil
	}

	slots := state.AssignableSlots()
	if len(slots) == 0 {
		// Scale-out: all slots already assigned to existing primaries, or
		// held for a primary this pass did not scrape. New primaries stay in
		// PendingNodes; the rebalancer will find them and migrate slots to
		// them.
		log.V(1).Info("no assignable slots; new primaries will receive slots via rebalance", "count", len(primaries))
		return 0, nil
	}

	unassignedSlots := 0
	for _, s := range slots {
		unassignedSlots += s.End - s.Start + 1
	}

	assigned := 0
	for i, node := range primaries {
		if len(slots) == 0 {
			break
		}

		remainingPrimaries := len(primaries) - i
		// Ceiling division to ensure all slots are distributed without remainder.
		numSlotsForNode := (unassignedSlots + remainingPrimaries - 1) / remainingPrimaries

		// Collect ranges for this node
		var nodeRanges []valkey.SlotsRange
		remaining := numSlotsForNode
		for remaining > 0 && len(slots) > 0 {
			slotStart := slots[0].Start
			take := min(slots[0].End-slots[0].Start+1, remaining)
			slotEnd := slotStart + take - 1

			nodeRanges = append(nodeRanges, valkey.SlotsRange{Start: slotStart, End: slotEnd})
			remaining -= take
			unassignedSlots -= take
			// Advance the slots list: either consume the entire first range
			// or trim its start. This avoids rebuilding the slice each iteration.
			if take == slots[0].End-slots[0].Start+1 {
				slots = slots[1:]
			} else {
				slots[0].Start = slotEnd + 1
			}
		}

		ready, err := r.ensureEpochForSlotAssignment(ctx, cluster, state, node, nodeRanges)
		if err != nil {
			log.Error(err, "CLUSTER BUMPEPOCH failed", "node", node.Address, "ranges", nodeRanges)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "SlotAssignmentFailed", "AssignSlots", "Failed to bump config epoch on %v before assigning slots %s: %v", node.Address, valkey.FormatSlotsRanges(nodeRanges), err)
			return assigned, err
		}
		if !ready {
			continue
		}

		// Issue a single CLUSTER ADDSLOTSRANGE with all ranges for this node
		cmd := node.Client.B().ClusterAddslotsrange().StartSlotEndSlot()
		for _, sr := range nodeRanges {
			cmd = cmd.StartSlotEndSlot(int64(sr.Start), int64(sr.End))
		}
		log.V(1).Info("assign slots to primary", "node", node.Address, "ranges", nodeRanges)
		if err := node.Client.Do(ctx, cmd.Build()).Error(); err != nil {
			log.Error(err, "CLUSTER ADDSLOTSRANGE failed", "node", node.Address, "ranges", nodeRanges)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "SlotAssignmentFailed", "AssignSlots", "Failed to assign slots %s to %v: %v", valkey.FormatSlotsRanges(nodeRanges), node.Address, err)
			return assigned, err
		}

		r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "PrimaryCreated", "CreatePrimary", "Created primary %v with slots %s", node.Address, valkey.FormatSlotsRanges(nodeRanges))
		assigned++
	}
	return assigned, nil
}

// errPrimaryNotReady is returned by replicateToShardPrimary when the
// primary for a shard hasn't received slots yet (e.g. during scale-out,
// while the rebalancer is still migrating slots), or when gossip hasn't
// propagated the primary's node ID to the replica yet. This is not a
// fatal error — the replica will be retried on a future reconcile.
var errPrimaryNotReady = errors.New("primary not yet in cluster state (awaiting rebalance)")

// rollDeferredError reports that the roll of a shard member is on hold: a
// primary with no synced replica or an incomplete failover, the shard's only
// synced replica when replicasPerShard >= 2, a serving node the operator
// cannot reach, or a serving node waiting for another member of its shard to
// settle. It travels up from reconcileValkeyNode so the UpdatingNodes message
// names the shard, node and cause.
type rollDeferredError struct {
	shardIndex int
	// role is RolePrimary, RoleReplica, roleUnknown when the operator cannot
	// tell, or empty when the cause does not depend on it.
	role  string
	node  string
	cause string
}

func (e *rollDeferredError) Error() string {
	member := e.role + " " + e.node
	switch e.role {
	case roleUnknown:
		member = "node " + e.node + " (role unknown)"
	case "":
		member = "node " + e.node
	}
	return fmt.Sprintf("the roll of shard %d %s is waiting, %s", e.shardIndex, member, e.cause)
}

// roleUnknown marks a rollDeferredError for a member whose role the scrape
// could not tell.
const roleUnknown = "unknown"

// errShardRollSkipped reports that at least one shard's roll was skipped because
// its primary could not be identified in the observed topology. It is not a failure:
// the reconcile continues through the phases that repair that state, and only the
// Ready condition is withheld.
var errShardRollSkipped = errors.New("shard roll skipped; primary not identifiable")

// errRollHeldUnschedulable reports that the walk stopped in a shard with a
// member the scheduler cannot place. Like errShardRollSkipped, the reconcile
// continues through the later phases, which still join and attach nodes, but
// it neither assigns free slots nor scales in.
var errRollHeldUnschedulable = errors.New("roll held; a shard member cannot be scheduled")

// unschedulablePod returns the node's pod when the scheduler has given up
// placing it for now, and nil otherwise or when the pod cannot be read.
func unschedulablePod(ctx context.Context, reader client.Reader, node *valkeyiov1alpha1.ValkeyNode) *corev1.Pod {
	if node.Status.PodName == "" {
		return nil
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: node.Status.PodName}, pod); err != nil {
		return nil
	}
	if podSchedulingIssueForPod(pod) == nil {
		return nil
	}
	return pod
}

// memberHoldsData reports whether rolling the node could take data the shard
// serves out of service. Only a pod with no IP, or one the scrape found as a
// primary without slots (never joined, or joined but not yet attached), holds
// none. A pod the scrape missed counts as holding data.
func memberHoldsData(node *valkeyiov1alpha1.ValkeyNode, state *valkey.ClusterState) bool {
	ip := node.Status.PodIP
	if ip == "" {
		return false
	}
	if state == nil {
		return true
	}
	return !slices.ContainsFunc(state.PendingNodes, func(n *valkey.NodeState) bool { return n.Address == ip })
}

// replicaMayRollPastUnschedulable returns nil when member, which holds data,
// may roll to desired past a member of its shard whose pod cannot be
// scheduled, and otherwise why it holds.
// The roll must drop a required pod anti-affinity term member carries that
// selects the stuck pod and no pod outside the shard (droppedShardTerms): that
// is the only term on a running pod the scheduler applies to other pods, so any
// other roll frees no room for the stuck pod and only takes a second member
// down. member's new pod must not carry a required term that selects the stuck
// pod either (requiredTermSelects), or the two pods keep each other out of the
// room the roll frees and one of them stays Pending. member must be a replica
// of the shard's primary, the primary must be healthy (the scrape reached it,
// it owns slots and the cluster has not failed it), and the member that cannot
// be scheduled must be the only one in the shard that is down (see memberUp).
// A second member down holds it, such as a replica rolled this way whose new
// pod cannot be scheduled either, so one such roll at most is under way. A
// member the spec asks for that has no ValkeyNode is down, and so is one this
// pass creates. The members and their pods are read through the APIReader,
// since the cache can still show a member as up after it has gone down, and a
// member that cannot be read holds the roll.
func (r *ValkeyClusterReconciler) replicaMayRollPastUnschedulable(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, shardIndex int, member, desired *valkeyiov1alpha1.ValkeyNode, state *valkey.ClusterState) error {
	if state == nil {
		return errors.New("the cluster topology is unknown")
	}
	terms := droppedShardTerms(member, desired)
	if len(terms) == 0 {
		return errors.New("its roll drops no required pod anti-affinity term of its own shard")
	}
	shard := state.FindShardForAddress(member.Status.PodIP)
	if shard == nil {
		return errors.New("the operator did not find it in a shard")
	}
	primary := shard.GetPrimaryNode()
	if primary == nil {
		return errors.New("its shard has no primary")
	}
	if primary.Address == member.Status.PodIP {
		return errors.New("it is the shard's primary")
	}
	reader := r.uncachedReader()
	members := &valkeyiov1alpha1.ValkeyNodeList{}
	if err := reader.List(ctx, members, client.InNamespace(cluster.Namespace),
		client.MatchingLabels{LabelCluster: cluster.Name, LabelShardIndex: strconv.Itoa(shardIndex)}); err != nil {
		return fmt.Errorf("listing the shard's ValkeyNodes: %w", err)
	}
	primaryID, primaryIP := findShardPrimary(state, shardIndex, members)
	if primaryID == "" {
		return fmt.Errorf("shard %d has no primary that owns slots", shardIndex)
	}
	if primaryID != shard.PrimaryId {
		return fmt.Errorf("it is not a replica of shard %d's primary", shardIndex)
	}
	if state.IsNodeFailedByMajority(primaryID) {
		return errors.New("the cluster has failed the shard's primary")
	}
	for nodeIndex := range 1 + int(cluster.GetReplicasPerShard()) {
		name := valkeyNodeName(cluster.Name, shardIndex, nodeIndex)
		if !slices.ContainsFunc(members.Items, func(n valkeyiov1alpha1.ValkeyNode) bool { return n.Name == name }) {
			return fmt.Errorf("ValkeyNode %s does not exist yet", name)
		}
	}
	synced := shard.GetSyncedReplicas(state)
	var stuck *corev1.Pod
	for i := range members.Items {
		n := &members.Items[i]
		if memberUp(ctx, reader, n, state, primaryIP, synced) {
			continue
		}
		pod := unschedulablePod(ctx, reader, n)
		if pod == nil || stuck != nil {
			return fmt.Errorf("ValkeyNode %s is down", n.Name)
		}
		stuck = pod
	}
	if stuck == nil {
		return errors.New("no member of the shard is down now")
	}
	if !slices.ContainsFunc(terms, func(s k8slabels.Selector) bool { return s.Matches(k8slabels.Set(stuck.Labels)) }) {
		return fmt.Errorf("no required pod anti-affinity term its roll drops selects pod %s", stuck.Name)
	}
	if requiredTermSelects(desired, stuck) {
		return fmt.Errorf("its new pod would carry a required pod anti-affinity term that selects pod %s", stuck.Name)
	}
	return nil
}

// memberUp reports whether a member of the shard is up. Its ValkeyNode must be
// Ready and on its latest generation, and the scrape must have reached it
// without finding it loading or in a full sync, whatever its initialSyncGate
// says, since a failed write can leave a gate this scrape would clear. Its
// pod, read through reader, must not be terminating, must have its containers
// ready and must have the address the scrape reached: until the ValkeyNode
// controller next reconciles, it can still report the member Ready after its
// pod is gone or while the pod terminates. And it must be the primary, a
// synced replica, or a pod whose initialSyncGate is set.
func memberUp(ctx context.Context, reader client.Reader, node *valkeyiov1alpha1.ValkeyNode, state *valkey.ClusterState, primaryIP string, synced []*valkey.NodeState) bool {
	ip := node.Status.PodIP
	if !nodeReady(node) || node.Status.ObservedGeneration != node.Generation || node.Status.PodName == "" {
		return false
	}
	scraped := state.AllNodes()
	i := slices.IndexFunc(scraped, func(n *valkey.NodeState) bool { return n.Address == ip })
	if i < 0 {
		return false
	}
	if verdict, _, _ := initialSyncVerdict(scraped[i], false); verdict == gateClear {
		return false
	}
	pod, err := livePod(ctx, reader, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: node.Namespace, Name: node.Status.PodName}}, podContainersReady)
	if err != nil || pod == nil || pod.Status.PodIP != ip {
		return false
	}
	if ip == primaryIP || slices.ContainsFunc(synced, func(s *valkey.NodeState) bool { return s.Address == ip }) {
		return true
	}
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == initialSyncGate && c.Status == corev1.ConditionTrue
	})
}

// replicatePendingReplicas issues CLUSTER REPLICATE for all pending nodes
// whose pod labels indicate they are replicas (node index 1+), as well as
// post-failover replacement primaries (node index 0 whose shard already has
// a member in the topology). During scale-out, replicas attach to their new
// slot-less primary before the rebalancer migrates slots onto it, so the
// replica can complete its first full sync before any keys move. Replicas whose
// primary isn't ready yet are silently skipped and retried on the next reconcile.
// Returns the number of replicas that were attached.
func (r *ValkeyClusterReconciler) replicatePendingReplicas(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) (int, error) {
	log := logf.FromContext(ctx)
	replicated := 0

	for _, node := range state.PendingNodes {
		role, shardIndex := nodeRoleAndShard(node.Address, nodes)
		// Normal replicas (node-index >= 1) always need replication.
		// Post-failover replacements (node-index=0 but shard already has
		// a member in the topology) also need replication — they were
		// skipped by assignSlotsToPendingPrimaries.
		if role == RolePrimary {
			if !shardExistsInTopology(state, shardIndex, nodes) {
				continue // genuine new primary, handled by assignSlotsToPendingPrimaries
			}
			log.V(1).Info("post-failover: attaching replacement node as replica",
				"shardIndex", shardIndex, "node", node.Address)
		}

		if err := r.replicateToShardPrimary(ctx, cluster, state, node, shardIndex, nodes); err != nil {
			if errors.Is(err, errPrimaryNotReady) {
				log.V(1).Info("skipping replica; primary not ready yet", "node", node.Address, "shard", shardIndex)
				continue
			}
			log.Error(err, "failed to replicate pending node", "node", node.Address, "shard", shardIndex)
			return replicated, err
		}
		replicated++
	}

	return replicated, nil
}

// reattachStrandedReplicas issues CLUSTER REPLICATE to any replica in a shard
// that already has a live slot-owning primary when the replica is still
// pointing at a different (demoted or dead) node ID.
//
// With cluster-allow-replica-migration disabled, Valkey only auto-switches a
// sibling replica to a newly promoted primary if the replica already knew the
// new primary was in the same shard before the failover broadcast arrived. If
// it missed that gossip update, the replica stays attached to the demoted/dead
// old primary until the old primary hits FAIL, then wins a phantom automatic
// failover for 0 slots at epoch N+1 and becomes permanently stuck as a slotless
// master in peers' tables ("Ignore stale message") once re-attached to the real
// primary at epoch N.
func (r *ValkeyClusterReconciler) reattachStrandedReplicas(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) int {
	if state == nil {
		return 0
	}
	log := logf.FromContext(ctx)
	reattached := 0
	for _, shard := range state.Shards {
		primary := shard.GetPrimaryNode()
		if primary == nil || len(shard.Slots) == 0 || state.IsNodeFailedByMajority(primary.Id) {
			continue
		}
		for _, node := range shard.Nodes {
			if node.Id == primary.Id || node.IsPrimary() {
				continue
			}
			followedID := node.PrimaryIdFromSelf()
			if followedID == "" || followedID == primary.Id {
				continue
			}
			// Only reattach when the followed node is no longer a live
			// slot-owning primary and this replica already sees primary as master.
			if followed := state.FindNodeById(followedID); followed != nil && followed.IsPrimary() && len(followed.GetSlots()) > 0 {
				continue
			}
			if state.IncompleteHasSlots(followedID) {
				continue
			}
			if !node.SeesNodeAsPrimary(primary.Id) {
				continue
			}
			log.Info("reattaching stranded replica to current shard primary",
				"replica", node.Address, "oldPrimaryId", followedID,
				"newPrimary", primary.Address, "newPrimaryId", primary.Id, "shard", shard.Id)
			if err := node.Client.Do(ctx, node.Client.B().ClusterReplicate().NodeId(primary.Id).Build()).Error(); err != nil {
				log.Error(err, "failed to reattach stranded replica", "replica", node.Address, "primaryId", primary.Id)
				r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ReplicaReattachFailed", "ReattachReplica",
					"Failed to reattach stranded replica %s to primary %s (%s): %v", node.Address, primary.Address, primary.Id, err)
				continue
			}
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "ReplicaReattached", "ReattachReplica",
				"Reattached stranded replica %s from %s to primary %s (%s)", node.Address, followedID, primary.Address, primary.Id)
			reattached++
		}
	}
	return reattached
}

// healGhostReplicaEpochs bumps a shard primary's configEpoch via CLUSTER
// BUMPEPOCH when any scraped peer still lists one of that primary's live
// replicas as a non-failing master with a strictly higher configEpoch.
//
// In Valkey, a peer that recorded a node as a primary in shard S at epoch E+1
// ignores subsequent replica announcements from that node in shard S at epoch E
// ("Ignore stale message") until the primary's configEpoch exceeds E+1. Bumping
// the primary once above the highest stale epoch lets gossip converge cleanly.
func (r *ValkeyClusterReconciler) healGhostReplicaEpochs(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) int {
	if state == nil {
		return 0
	}
	log := logf.FromContext(ctx)
	healed := 0
	for _, shard := range state.Shards {
		primary := shard.GetPrimaryNode()
		if primary == nil || len(shard.Slots) == 0 || state.IsNodeFailedByMajority(primary.Id) {
			continue
		}
		myself := primary.Myself()
		if myself == nil {
			continue
		}
		primaryEpoch := myself.ConfigEpoch
		var maxGhostEpoch int64
		for _, node := range shard.Nodes {
			if node.Id == primary.Id || node.IsPrimary() || node.PrimaryIdFromSelf() != primary.Id {
				continue
			}
			if found, epoch := state.GhostReplicaMaxEpoch(node.Id, primaryEpoch); found && epoch > maxGhostEpoch {
				maxGhostEpoch = epoch
			}
		}
		if maxGhostEpoch == 0 {
			continue
		}
		if primary.CurrentEpoch() < maxGhostEpoch {
			log.V(1).Info("deferring CLUSTER BUMPEPOCH on primary until it learns ghost epoch",
				"primary", primary.Address, "primaryCurrentEpoch", primary.CurrentEpoch(), "ghostEpoch", maxGhostEpoch)
			continue
		}
		reply, err := primary.Client.Do(ctx, primary.Client.B().ClusterBumpepoch().Build()).ToString()
		if err != nil {
			log.Error(err, "CLUSTER BUMPEPOCH failed while healing ghost replica", "primary", primary.Address, "shard", shard.Id)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "PrimaryEpochBumpFailed", "HealGhostReplica",
				"Failed to bump config epoch on primary %s in shard %s above stale replica master epoch %d: %v",
				primary.Address, shard.Id, maxGhostEpoch, err)
			continue
		}
		log.Info("bumped primary config epoch to clear stale ghost-master view of replica",
			"primary", primary.Address, "shard", shard.Id, "ghostEpoch", maxGhostEpoch, "reply", reply)
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "PrimaryEpochBumped", "HealGhostReplica",
			"Bumped config epoch on primary %s in shard %s (%s) above stale replica master epoch %d",
			primary.Address, shard.Id, reply, maxGhostEpoch)
		healed++
	}
	return healed
}

// findPendingShardPrimary returns the node ID and IP of a pending primary
// (node-index=0) with at least one confirmed peer for shardIndex during
// scale-out, when all slots are already assigned to other shards and the shard
// is not yet in state.Shards. Attaching replicas to that primary before
// rebalancing lets them finish their first full sync before any slots move
// onto it.
func findPendingShardPrimary(state *valkey.ClusterState, shardIndex int, nodes *valkeyiov1alpha1.ValkeyNodeList) (nodeID, ip string) {
	if shardExistsInTopology(state, shardIndex, nodes) || len(state.GetUnassignedSlots()) > 0 {
		return "", ""
	}
	for _, node := range state.PendingNodes {
		if !node.HasConfirmedPeer() {
			continue
		}
		role, si := nodeRoleAndShard(node.Address, nodes)
		if role == RolePrimary && si == shardIndex {
			return node.Id, node.Address
		}
	}
	return "", ""
}

// replicateToShardPrimary issues CLUSTER REPLICATE to attach this node as a
// replica of the primary in the same shard.
//
// The primary is found by scanning all pods in the shard against the observed
// Valkey topology (via findShardPrimary), falling back to a pending primary
// with a confirmed peer during scale-out (via findPendingShardPrimary). This
// handles the normal case (node-index=0 is the primary), the post-failover case
// (a promoted replica is the primary), and scale-out before slots are migrated.
// If no primary is found (e.g. the primary pod hasn't started yet or hasn't
// joined the cluster), we return an error and the reconciler retries on the
// next cycle.
func (r *ValkeyClusterReconciler) replicateToShardPrimary(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, node *valkey.NodeState, shardIndex int, nodes *valkeyiov1alpha1.ValkeyNodeList) error {
	log := logf.FromContext(ctx)
	primaryNodeId, primaryIP := findShardPrimary(state, shardIndex, nodes)
	if primaryNodeId == "" {
		primaryNodeId, primaryIP = findPendingShardPrimary(state, shardIndex, nodes)
	}
	if primaryNodeId == "" || primaryNodeId == node.Id {
		return fmt.Errorf("shard %d: %w", shardIndex, errPrimaryNotReady)
	}

	log.V(1).Info("add a new replica", "primary IP", primaryIP, "primary Id", primaryNodeId, "replica address", node.Address, "shardIndex", shardIndex)
	if err := node.Client.Do(ctx, node.Client.B().ClusterReplicate().NodeId(primaryNodeId).Build()).Error(); err != nil {
		// "Unknown node" means gossip hasn't propagated the primary's ID to
		// this replica yet. This is transient and will resolve on the next
		// reconcile once gossip catches up — treat it as retriable.
		if strings.Contains(err.Error(), "Unknown node") {
			log.V(1).Info("replica does not yet know primary (gossip pending); will retry", "replica", node.Address, "primaryId", primaryNodeId)
			return fmt.Errorf("shard %d: %w", shardIndex, errPrimaryNotReady)
		}
		log.Error(err, "command failed: CLUSTER REPLICATE", "nodeId", primaryNodeId)
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ReplicaCreationFailed", "CreateReplica", "Failed to create replica: %v", err)
		return err
	}
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "ReplicaCreated", "CreateReplica", "Created replica for primary %v (shard %d)", primaryNodeId, shardIndex)
	return nil
}

// promoteOrphanedReplicas handles eligible orphans. Persistent clusters without
// quorum require approval; persistent clusters with quorum are left to Valkey.
// Returns true when recovery is pending or a takeover ran. Without persistence,
// false when every TAKEOVER failed: the caller retries on the next pass.
func (r *ValkeyClusterReconciler) promoteOrphanedReplicas(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList, candidates []orphan) (ctrl.Result, bool) {
	manual := cluster.Spec.Persistence != nil
	if len(candidates) == 0 || (manual && state.HasFailoverQuorum()) {
		return ctrl.Result{}, false
	}
	log := logf.FromContext(ctx)
	for _, candidate := range candidates {
		if manual {
			if !hasTakeoverApproval(cluster.Annotations[forceTakeoverAnnotation], candidate.primaryId) {
				continue
			}
			approved, err := r.removeTakeoverApprovals(ctx, cluster, map[string]bool{candidate.primaryId: true})
			if err != nil {
				log.Error(err, "failed to consume takeover approval", "primaryId", candidate.primaryId)
				continue
			}
			if !approved {
				continue
			}
		}

		log.Info("promoting orphaned replica via TAKEOVER", "node", candidate.replica.Address, "deadPrimary", candidate.primaryId)
		if err := candidate.replica.Client.Do(ctx, candidate.replica.Client.B().ClusterFailover().Takeover().Build()).Error(); err != nil {
			log.Error(err, "CLUSTER FAILOVER TAKEOVER failed", "node", candidate.replica.Address)
			if manual {
				r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ForceTakeoverFailed", "ForceTakeover/"+candidate.primaryId+"/"+candidate.replica.Id,
					"TAKEOVER for primary %s via replica %s failed: %v. Check the topology before approving another attempt.", candidate.primaryId, candidate.replica.Id, err)
				// A lost reply can hide a promotion that restored quorum.
				r.setAwaitingManualTakeover(cluster, nodes, candidates)
				return ctrl.Result{RequeueAfter: 2 * time.Second}, true
			}
			// Each pass retries it before the node walk.
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "TakeoverFailed", "FailoverTakeover/"+candidate.primaryId+"/"+candidate.replica.Id,
				"TAKEOVER for dead primary %s via replica %s failed: %v", candidate.primaryId, candidate.replica.Id, err)
			continue
		}
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "ReplicasTakenOver", "FailoverTakeover",
			"Promoted orphaned replica via TAKEOVER for dead primary %s", candidate.primaryId)
		if manual {
			remaining := slices.DeleteFunc(slices.Clone(candidates), func(o orphan) bool {
				return o.primaryId == candidate.primaryId
			})
			if len(remaining) == 0 {
				r.clearAwaitingManualTakeover(cluster)
				setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Waiting for topology after manual takeover", metav1.ConditionFalse)
			} else {
				r.setAwaitingManualTakeover(cluster, nodes, remaining)
			}
		}
		return ctrl.Result{RequeueAfter: 2 * time.Second}, true
	}
	if !manual {
		return ctrl.Result{}, false
	}
	r.setAwaitingManualTakeover(cluster, nodes, candidates)
	if healed, _ := r.healStaleAddressPeers(ctx, cluster, state); healed > 0 {
		r.recordStaleAddressesHealed(cluster, healed)
		reportStaleAddressHold(cluster, state)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, true
	}
	// Hold later topology repairs in every shard until takeover or the
	// primary's return, preserving the slot map while approval is pending.
	return ctrl.Result{RequeueAfter: 30 * time.Second}, true
}

func (r *ValkeyClusterReconciler) clearAwaitingManualTakeover(cluster *valkeyiov1alpha1.ValkeyCluster) {
	r.takeoverWarnings.Delete(client.ObjectKeyFromObject(cluster))
	removeConditionIfReason(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonAwaitingManualTakeover)
	removeConditionIfReason(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonAwaitingManualTakeover)
}

// takeoverWarningKey tracks recovery targets, not changing replication observations.
func takeoverWarningKey(cluster *valkeyiov1alpha1.ValkeyCluster, nodes *valkeyiov1alpha1.ValkeyNodeList, candidates []orphan) [32]byte {
	items := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		_, shard := nodeRoleAndShard(candidate.replica.Address, nodes)
		replicaID := cmp.Or(candidate.replica.Id, candidate.replica.Address)
		items = append(items, fmt.Sprintf("%s/%s/%d/%s", candidate.primaryId, replicaID, shard, candidate.replacementID))
	}
	slices.Sort(items)
	return sha256.Sum256([]byte(string(cluster.UID) + "\n" + strings.Join(items, "\n")))
}

// setAwaitingManualTakeover records why a persistent orphan needs operator action.
func (r *ValkeyClusterReconciler) setAwaitingManualTakeover(cluster *valkeyiov1alpha1.ValkeyCluster, nodes *valkeyiov1alpha1.ValkeyNodeList, candidates []orphan) {
	message := manualTakeoverMessage(cluster, nodes, candidates)
	key := takeoverWarningKey(cluster, nodes, candidates)
	previous, seen := r.takeoverWarnings.Swap(client.ObjectKeyFromObject(cluster), key)
	warningChanged := !seen || previous != key
	if warningChanged {
		for _, candidate := range candidates {
			single := []orphan{candidate}
			item := manualTakeoverInstructions(cluster, nodes, single)[0]
			// The broadcaster ignores the message when grouping events.
			// Include the recovery target so changed instructions survive.
			action := fmt.Sprintf("ManualTakeover/%x", takeoverWarningKey(cluster, nodes, single))
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, valkeyiov1alpha1.ReasonAwaitingManualTakeover, action, "%s", item)
		}
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonAwaitingManualTakeover, message, metav1.ConditionTrue)
	setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonAwaitingManualTakeover, message, metav1.ConditionFalse)
}

// manualTakeoverMessage builds the condition text for orphaned shards.
func manualTakeoverMessage(cluster *valkeyiov1alpha1.ValkeyCluster, nodes *valkeyiov1alpha1.ValkeyNodeList, candidates []orphan) string {
	items := manualTakeoverInstructions(cluster, nodes, candidates)
	var message strings.Builder
	message.WriteString("Persistent primary orphaned without failover quorum. ")
	// metav1.Condition limits messages to 32768 characters. Reserve room for
	// the omitted count and keep each recovery instruction intact.
	for i, item := range items {
		if message.Len()+len(item)+2 > 32000 {
			return message.String() + fmt.Sprintf("; %d more orphaned primaries; see AwaitingManualTakeover events for recovery instructions", len(items)-i)
		}
		if i > 0 {
			message.WriteString("; ")
		}
		message.WriteString(item)
	}
	return message.String()
}

func manualTakeoverInstructions(cluster *valkeyiov1alpha1.ValkeyCluster, nodes *valkeyiov1alpha1.ValkeyNodeList, candidates []orphan) []string {
	items := make([]string, 0, len(candidates))
	requested := parseForceTakeoverIDs(cluster.Annotations[forceTakeoverAnnotation])
	for _, candidate := range candidates {
		primary, replica := orphanNames(nodes, candidate)
		details := manualTakeoverReplicaDetails(candidate.replica)
		if candidate.replacementID != "" {
			details += fmt.Sprintf(". Replica points to a different node (%s) at the primary's address. A full sync can replace its data", candidate.replacementID)
		}
		if requested[candidate.primaryId] {
			items = append(items, fmt.Sprintf("%s takeover is authorized via replica %s (%s); awaiting an attempt", primary, replica, details))
			continue
		}
		command := fmt.Sprintf("kubectl annotate valkeycluster %s -n %s %s=%s --resource-version=<resourceVersion> --overwrite", cluster.Name, cluster.Namespace, forceTakeoverAnnotation, candidate.primaryId)
		items = append(items, fmt.Sprintf("%s can be recovered by replica %s (%s); read current approvals and resourceVersion before accepting possible data loss: %s", primary, replica, details, command))
	}
	slices.Sort(items)
	if len(items) > 0 && (len(candidates) > 1 || len(requested) > 0) {
		items[len(items)-1] += ". For multiple approvals, use one comma-separated value including existing IDs; --overwrite replaces earlier approvals"
	}
	return items
}

func manualTakeoverReplicaDetails(replica *valkey.NodeState) string {
	const unknown = "unknown"
	const yes = "yes"
	offset := unknown
	if value := replica.ReplicationOffset(); value >= 0 {
		offset = strconv.FormatInt(value, 10)
	}
	syncing := unknown
	switch replica.Info["master_sync_in_progress"] {
	case "0":
		syncing = "no"
	case "1":
		syncing = yes
	}
	link := replica.Info["master_link_status"]
	if link != "up" && link != "down" {
		link = unknown
	}
	return fmt.Sprintf("offset %s, sync in progress: %s, primary link: %s", offset, syncing, link)
}

func hasTakeoverApproval(value, primaryID string) bool {
	for id := range strings.SplitSeq(value, ",") {
		if strings.TrimSpace(id) == primaryID {
			return true
		}
	}
	return false
}

// parseForceTakeoverIDs parses the comma-separated primary IDs in the annotation.
func parseForceTakeoverIDs(value string) map[string]bool {
	ids := map[string]bool{}
	for id := range strings.SplitSeq(value, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids[id] = true
		}
	}
	return ids
}

func hasAuthorizedOrphan(cluster *valkeyiov1alpha1.ValkeyCluster, candidates []orphan) bool {
	requested := parseForceTakeoverIDs(cluster.Annotations[forceTakeoverAnnotation])
	for _, candidate := range candidates {
		if requested[candidate.primaryId] {
			return true
		}
	}
	return false
}

// pruneRecoveredForceTakeoverIDs clears approvals after a scrape proves that
// the named primary is reachable again, including one that answered CLUSTER
// MYID before a later command failed, which orphansToTakeOver treats as up
// too. Missing nodes in an incomplete scrape leave their approval intact.
func (r *ValkeyClusterReconciler) pruneRecoveredForceTakeoverIDs(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) error {
	if cluster.Annotations[forceTakeoverAnnotation] == "" {
		return nil
	}
	var recovered map[string]bool
	for id := range parseForceTakeoverIDs(cluster.Annotations[forceTakeoverAnnotation]) {
		if state.NodeAnswered(id) {
			if recovered == nil {
				recovered = make(map[string]bool)
			}
			recovered[id] = true
		}
	}
	if len(recovered) == 0 {
		return nil
	}
	_, err := r.removeTakeoverApprovals(ctx, cluster, recovered)
	return err
}

// Read the current approvals and remove only the requested IDs. A concurrent
// edit must win over this patch, so callers only act after the patch succeeds.
func (r *ValkeyClusterReconciler) removeTakeoverApprovals(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, ids map[string]bool) (bool, error) {
	current := &valkeyiov1alpha1.ValkeyCluster{}
	if err := r.uncachedReader().Get(ctx, client.ObjectKeyFromObject(cluster), current); err != nil {
		return false, err
	}
	if current.UID != cluster.UID || !current.DeletionTimestamp.IsZero() || reconciliationPaused(current) {
		return false, nil
	}
	cluster.Annotations = current.Annotations
	requested := parseForceTakeoverIDs(current.Annotations[forceTakeoverAnnotation])
	remaining := make([]string, 0, len(requested))
	for id := range requested {
		if !ids[id] {
			remaining = append(remaining, id)
		}
	}
	if len(remaining) == len(requested) {
		return false, nil
	}
	updated := current.DeepCopy()
	if len(remaining) == 0 {
		delete(updated.Annotations, forceTakeoverAnnotation)
	} else {
		slices.Sort(remaining)
		updated.Annotations[forceTakeoverAnnotation] = strings.Join(remaining, ",")
	}
	if err := r.Patch(ctx, updated, client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, err
	}
	cluster.Annotations = updated.Annotations
	return true, nil
}

// orphan is an orphaned replica and the ID of its unreachable primary.
type orphan struct {
	replica       *valkey.NodeState
	primaryId     string
	replacementID string
}

// A replacement can serve the old endpoint before gossip recognizes its new
// ID. Warn about the replication source without using it to authorize takeover.
func noteReplacementPrimaries(state *valkey.ClusterState, candidates []orphan) {
	type endpoint struct {
		host string
		port int
	}
	nodeIDs := make(map[endpoint]string)
	for _, node := range state.AllNodes() {
		nodeIDs[endpoint{node.Address, node.Port}] = node.Id
	}
	for i, candidate := range candidates {
		info := candidate.replica.Info
		port, err := strconv.Atoi(info["master_port"])
		if err != nil {
			continue
		}
		if id := nodeIDs[endpoint{info["master_host"], port}]; id != "" && id != candidate.primaryId && id != candidate.replica.Id {
			candidates[i].replacementID = id
		}
	}
}

// orphansToTakeOver returns, in a stable order, the orphaned replicas to
// promote with TAKEOVER: for each qualifying unreachable primary, its most
// caught-up replica. It returns none when native failover can or will recover
// every orphaned primary.
//
// Native failover needs a majority of primaries to vote:
//   - Without quorum (a majority of primaries dead at once), no election can
//     complete, so every dead primary with a replica qualifies. One promotion
//     restores a voting primary; the remaining shards then recover natively,
//     or are taken over on a later reconcile if quorum is still short.
//   - With quorum, Valkey elects a replacement on its own, unless the replica
//     reports the nofailover flag. Such a primary qualifies once its failure
//     is confirmed (fail, or fail? from a majority of the slot-owning
//     primaries).
//
// A primary the operator itself reached in this scrape never qualifies, even
// one that answered CLUSTER MYID and then failed a later command: it is alive,
// so a peer's failure flag for it is stale or one-sided, and a takeover would
// force a needless failover that loses its unreplicated writes.
// Nor does a dead primary whose shard already has a reachable primary owning slots:
// a second takeover there would only move the slots again.
//
// Without persistence, a primary that is only partitioned can still be taken
// over: the replica claims its slots at a higher epoch, and the old primary
// demotes itself on reconnect, losing writes it accepted meanwhile.
func orphansToTakeOver(state *valkey.ClusterState) []orphan {
	var deadPrimaries []string
	for _, shard := range state.Shards {
		if shard.GetPrimaryNode() != nil && len(shard.Slots) > 0 {
			// Already served, for example by a replica promoted on an earlier
			// reconcile while its sibling replicas still name the old primary.
			continue
		}
		for _, node := range shard.Nodes {
			primaryId := node.PrimaryIdFromSelf()
			if primaryId == "-" || primaryId == "" {
				continue // node is a primary
			}
			if slices.Contains(deadPrimaries, primaryId) || !state.IsNodeFailed(primaryId) {
				continue // no viewer reports 'fail' (or 'fail?')
			}
			if state.NodeAnswered(primaryId) {
				continue // the operator reaches it, so it is not dead
			}
			deadPrimaries = append(deadPrimaries, primaryId)
		}
	}
	slices.Sort(deadPrimaries)

	quorum := state.HasFailoverQuorum()
	var orphans []orphan
	for _, primaryId := range deadPrimaries {
		replica := state.BestReplicaOf(primaryId)
		if replica == nil {
			continue
		}
		noFailover := replica.Myself().IsAutomaticFailoverDisabled()
		if !quorum || (noFailover && state.IsNodeFailedByMajority(primaryId)) {
			orphans = append(orphans, orphan{replica: replica, primaryId: primaryId})
		}
	}
	return orphans
}

// takeoverWaitsForSync splits the orphans of a cluster without persistence into
// those to take over now and those whose replica has to finish its sync first.
// Valkey accepts TAKEOVER from a replica still receiving its first full sync,
// and once the replica is promoted, a primary that restarts in place clears its
// data dir, snapshot included (primary-handoff.sh), leaving the shard with what
// the replica had copied. The wait ends once no ValkeyNode records the
// primary's node ID: without persistence a ValkeyNode drops it when its pod is
// replaced (nextClusterNodeID), and the new pod's emptyDir does not hold the
// primary's data. It also ends once the primary has left the replica's ping
// unanswered for window, the longest primary-handoff.sh holds back a
// restarted primary: one that has not answered by then may not start again at
// all, as in a crash loop or on a node that stopped responding. That clock is
// the replica's, so an operator restart keeps it and a replica restart starts
// it over. readyBefore holds the server containers that were ready before the
// scrape (see readyServerContainers).
func (r *ValkeyClusterReconciler) takeoverWaitsForSync(ctx context.Context, nodes *valkeyiov1alpha1.ValkeyNodeList, candidates []orphan, readyBefore map[string]string, window time.Duration) (ready, waiting []orphan) {
	for _, candidate := range candidates {
		if recordedBy(candidate.primaryId, nodes) == "" || r.replicaSynced(ctx, nodes, candidate.replica, readyBefore) {
			ready = append(ready, candidate)
			continue
		}
		if unanswered, ok := candidate.replica.PingUnansweredFor(candidate.primaryId); ok && unanswered >= window {
			logf.FromContext(ctx).Info("taking over an unsynced replica: the primary has been unreachable for the hand-off window",
				"deadPrimary", candidate.primaryId, "node", candidate.replica.Address, "unanswered", unanswered, "window", window)
			ready = append(ready, candidate)
			continue
		}
		waiting = append(waiting, candidate)
	}
	return ready, waiting
}

// defaultClusterNodeTimeoutMillis is Valkey's default cluster-node-timeout,
// which the operator does not set.
const defaultClusterNodeTimeoutMillis = 15000

// primaryHandoffWait is the longest primary-handoff.sh holds back a restarted
// primary for its replica: six cluster-node-timeouts from config, read as the
// script reads valkey.conf, at most primaryHandoffMaxWaitSeconds and at least
// a second.
func primaryHandoffWait(config map[string]string) time.Duration {
	ms, err := strconv.ParseUint(strings.Trim(strings.TrimSpace(config["cluster-node-timeout"]), `"'`), 10, 64)
	if err != nil {
		ms = defaultClusterNodeTimeoutMillis
	}
	seconds := min(ms, primaryHandoffMaxWaitSeconds*1000/6) * 6 / 1000
	return time.Duration(max(seconds, 1)) * time.Second
}

// replicaSynced reports whether the replica has finished its sync: its pod,
// read as syncInitialSyncGates reads it, keeps initialSyncGate after this
// pass's scrape. That takes a gate its running server container earned, and
// this scrape's INFO showing no load or full sync, which the cached pod may
// not reflect yet. A pod from before the gate existed has no gate to show, and
// could not earn one while the primary is down, so for it the INFO has to show
// that a link to a primary came up since its server started (linkCameUp), and,
// as for earning a gate, come from the server container that was ready before
// the scrape (readyBefore) and still runs.
func (r *ValkeyClusterReconciler) replicaSynced(ctx context.Context, nodes *valkeyiov1alpha1.ValkeyNodeList, replica *valkey.NodeState, readyBefore map[string]string) bool {
	// The scrape keeps a node whose INFO failed, with no Info. A gate kept then
	// says nothing about a load or full sync under way now.
	if replica.Info == nil {
		return false
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Status.PodIP != replica.Address || node.Status.PodName == "" {
			continue
		}
		pod := &corev1.Pod{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: node.Status.PodName}, pod); err != nil {
			return false
		}
		// A pod under that name with another IP is a replacement the scrape
		// does not describe.
		if pod.Status.PodIP != replica.Address {
			return false
		}
		if !podHasReadinessGate(pod, initialSyncGate) {
			// The INFO describes the server container the TAKEOVER reaches
			// only if that container was ready before the scrape and still
			// runs. One that restarted comes back as the same replica with
			// only what it can reload from disk.
			server := serverContainerStatus(pod)
			if server == nil || server.State.Running == nil || server.ContainerID != readyBefore[pod.Name] {
				return false
			}
			verdict, _, _ := initialSyncVerdict(replica, false)
			return verdict != gateClear && linkCameUp(replica)
		}
		// With no ready container given, this read can only keep a gate,
		// never earn one.
		synced, _, _, _ := initialSyncGateChange(pod, replica, false, "")
		return synced
	}
	return false
}

// linkCameUp reports whether the replica's INFO shows that a link to a primary
// has been up since its server started or last became a replica: the link is
// up, or master_link_down_since_seconds counts from when a link that was up
// dropped. Valkey reports -1 there until the link first comes up, or until a
// connected link is dropped by a re-point (CLUSTER REPLICATE, or following its
// shard's new primary after a failover). A link comes up only once a full or
// partial sync has finished, but after a re-point the link to the current
// primary may never have come up, so the copy can be the earlier primary's.
// The gate is no stricter: a re-point keeps it until a full sync starts.
func linkCameUp(replica *valkey.NodeState) bool {
	if replica.Info["master_link_status"] == "up" {
		return true
	}
	since, err := strconv.ParseInt(replica.Info["master_link_down_since_seconds"], 10, 64)
	return err == nil && since >= 0
}

// warnTakeoverWaits emits a TakeoverWaitingForSync Warning event for each
// takeover that waits for its replica's sync, when the set of them changes.
func (r *ValkeyClusterReconciler) warnTakeoverWaits(cluster *valkeyiov1alpha1.ValkeyCluster, nodes *valkeyiov1alpha1.ValkeyNodeList, waiting []orphan, window time.Duration) {
	key := client.ObjectKeyFromObject(cluster)
	if len(waiting) == 0 {
		r.takeoverSyncWaits.Delete(key)
		return
	}
	targets := takeoverWarningKey(cluster, nodes, waiting)
	if previous, seen := r.takeoverSyncWaits.Swap(key, targets); seen && previous == targets {
		return
	}
	for _, candidate := range waiting {
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "TakeoverWaitingForSync", "FailoverTakeover/"+candidate.primaryId+"/"+candidate.replica.Id,
			"TAKEOVER for dead primary %s via replica %s is waiting for the replica to finish its sync, since the primary can restart with its data. "+
				"It runs anyway once the primary's pod is replaced or the primary has been unreachable for %s",
			candidate.primaryId, candidate.replica.Id, window)
	}
}

// takeoverWaitMessage is the UpdatingNodes message of a pass that takes over
// orphans without persistence. It names the first takeover that waits for its
// replica's sync and counts the others, which have their own events.
func takeoverWaitMessage(nodes *valkeyiov1alpha1.ValkeyNodeList, waiting []orphan, window time.Duration) string {
	if len(waiting) == 0 {
		return "Updating ValkeyNodes"
	}
	primary, replica := orphanNames(nodes, waiting[0])
	message := fmt.Sprintf("Updating ValkeyNodes: the takeover of %s is waiting for replica %s to finish its sync, or until the primary has been unreachable for %s",
		primary, replica, window)
	if len(waiting) > 1 {
		message += fmt.Sprintf(", with %d more waiting", len(waiting)-1)
	}
	return message
}

// orphanNames returns how messages name an orphan's primary, with its shard when
// known, and its replica.
func orphanNames(nodes *valkeyiov1alpha1.ValkeyNodeList, candidate orphan) (primary, replica string) {
	primary = "primary " + candidate.primaryId
	if _, shard := nodeRoleAndShard(candidate.replica.Address, nodes); shard >= 0 {
		primary = fmt.Sprintf("shard %d %s", shard, primary)
	}
	return primary, cmp.Or(candidate.replica.Id, candidate.replica.Address)
}

// Stabilize manual recovery instructions when replicas have equal offsets.
// Automatic recovery keeps BestReplicaOf's existing selection order.
func stabilizeManualTakeoverReplicas(state *valkey.ClusterState, candidates []orphan) {
	for i := range candidates {
		candidate := &candidates[i]
		for _, shard := range state.Shards {
			for _, node := range shard.Nodes {
				if node.PrimaryIdFromSelf() == candidate.primaryId &&
					node.ReplicationOffset() == candidate.replica.ReplicationOffset() &&
					node.Id < candidate.replica.Id {
					candidate.replica = node
				}
			}
		}
	}
}

// forgetHeld reports a failing node kept until the ValkeyNode that may bring it
// back returns. The hold has no end of its own, so it is a Warning event.
func (r *ValkeyClusterReconciler) forgetHeld(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, failing *valkey.ClusterNode, valkeyNode string) {
	logf.FromContext(ctx).V(1).Info("skipping forget; waiting for ValkeyNode",
		"address", failing.Host, "Id", failing.Id, "valkeyNode", valkeyNode)
	// The broadcaster ignores the message when grouping events. Key the
	// action by node so concurrent holds keep their own messages.
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "StaleNodeForgetHeld", "ForgetNode/"+failing.Id,
		"Not forgetting failed node %s at %s: waiting for ValkeyNode %s", failing.Id, failing.Host, valkeyNode)
}

// Check each cluster node and forget stale nodes (noaddr or status fail)
func (r *ValkeyClusterReconciler) forgetStaleNodes(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) {
	log := logf.FromContext(ctx)
	var views map[string]valkey.NodeView // built on first use
	for _, shard := range state.Shards {
		for _, node := range shard.Nodes {
			for _, failing := range node.GetFailingNodes() {
				// A noaddr entry has no address to match on, so it falls
				// through to the node ID checks below.
				if hasNodeWithPodIP(nodes.Items, failing.Host) {
					continue
				}
				// The address match above misses a reachable member whose pod IP
				// changed while this node's table still holds the old one
				// (full restart with persistence — #275). Forgetting it
				// would ban the reachable node from rejoining for a minute;
				// healStaleAddressPeers re-MEETs it instead.
				if state.FindNodeById(failing.Id) != nil {
					log.V(1).Info("skipping forget; node is alive at a new address",
						"staleAddress", failing.Host, "Id", failing.Id)
					continue
				}
				if views == nil {
					views = state.NodeViews()
				}
				if name := replicaAwaitedBy(failing.Id, views, nodes); name != "" {
					r.forgetHeld(ctx, cluster, &failing, name)
					continue
				}
				// A reachable replica still considers this failing node its
				// primary. Forgetting it from the other primaries now would
				// remove it from their node tables and prevent them from
				// voting in the auto-failover election, permanently
				// blocking the replica's promotion.
				if state.HasReplicaOf(failing.Id) {
					if cluster.Spec.Persistence != nil || state.HasFailoverQuorum() {
						log.V(1).Info("skipping forget; failover pending for node",
							"address", failing.Host, "Id", failing.Id)
						continue
					}
					log.Info("forget node despite pending replica; quorum unreachable",
						"address", failing.Host, "Id", failing.Id)
				} else if name := recordedBy(failing.Id, nodes); name != "" {
					// After the branch above: a replica that answered can take
					// over, so a recorded primary does not block that forget.
					r.forgetHeld(ctx, cluster, &failing, name)
					continue
				} else {
					log.V(1).Info("forget a failing node", "address", failing.Host, "Id", failing.Id)
				}
				if err := node.Client.Do(ctx, node.Client.B().ClusterForget().NodeId(failing.Id).Build()).Error(); err != nil {
					log.Error(err, "command failed: CLUSTER FORGET")
					r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "NodeForgetFailed", "ForgetNode", "Failed to forget node: %v", err)
				} else {
					r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "StaleNodeForgotten", "ForgetNode", "Forgot stale node %v", failing.Host)
				}
			}
		}
	}
}

// updateStatus updates the status with the current conditions and computes the Valkey Cluster state
func (r *ValkeyClusterReconciler) updateStatus(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState) error {
	log := logf.FromContext(ctx)
	// Read the stored status: a stale patch base can hide a failback clock reset.
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	current := &valkeyiov1alpha1.ValkeyCluster{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(cluster), current); err != nil {
		return err
	}

	// Snapshot for patch base and comparison
	patchBase := current.DeepCopy()
	patch := client.MergeFrom(patchBase)

	// Update shard counts. A nil state leaves the stored counts in place.
	if state != nil {
		current.Status.ReadyShards = new(r.countReadyShards(state, cluster))
		current.Status.Shards = new(int32(len(state.Shards)))
	}

	// Apply conditions and failback tracking from the in-memory cluster object
	current.Status.Conditions = cluster.Status.Conditions
	current.Status.Failback = cluster.Status.Failback
	r.applyNodesUnreachable(ctx, current, state)

	// compute Valkey Cluster state from conditions (priority order: Degraded > Ready > Progressing > Failed)
	readyCondition := meta.FindStatusCondition(current.Status.Conditions, valkeyiov1alpha1.ConditionReady)
	progressingCondition := meta.FindStatusCondition(current.Status.Conditions, valkeyiov1alpha1.ConditionProgressing)
	degradedCondition := meta.FindStatusCondition(current.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)

	switch {
	case degradedCondition != nil && degradedCondition.Status == metav1.ConditionTrue:
		current.Status.State = new(valkeyiov1alpha1.ClusterStateDegraded)
		current.Status.Reason = nonZeroPtr(degradedCondition.Reason)
		current.Status.Message = nonZeroPtr(degradedCondition.Message)
	case readyCondition != nil && readyCondition.Status == metav1.ConditionTrue:
		current.Status.State = new(valkeyiov1alpha1.ClusterStateReady)
		current.Status.Reason = nonZeroPtr(readyCondition.Reason)
		current.Status.Message = nonZeroPtr(readyCondition.Message)
	case progressingCondition != nil && progressingCondition.Status == metav1.ConditionTrue:
		current.Status.State = new(valkeyiov1alpha1.ClusterStateReconciling)
		current.Status.Reason = nonZeroPtr(progressingCondition.Reason)
		current.Status.Message = nonZeroPtr(progressingCondition.Message)
	case readyCondition != nil && readyCondition.Status == metav1.ConditionFalse:
		current.Status.State = new(valkeyiov1alpha1.ClusterStateFailed)
		current.Status.Reason = nonZeroPtr(readyCondition.Reason)
		current.Status.Message = nonZeroPtr(readyCondition.Message)
	}

	// Update Prometheus metrics
	updateClusterMetrics(current)

	if !reflect.DeepEqual(patchBase.Status, current.Status) {
		if err := r.Status().Patch(ctx, current, patch); err != nil {
			log.Error(err, statusUpdateFailedMsg)
			return err
		}
		log.V(1).Info("status updated", "state", ptr.Deref(current.Status.State, ""), "reason", ptr.Deref(current.Status.Reason, ""))
	} else {
		log.V(2).Info("status unchanged, skipping update")
	}

	// Sync back to caller so subsequent logic sees the latest state
	cluster.Status = current.Status
	cluster.ResourceVersion = current.ResourceVersion
	return nil
}

// nonZeroPtr returns nil for the zero value, so the status omits an empty
// reason or message.
func nonZeroPtr[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

// countReadyShards counts shards that have all required nodes, are healthy,
// and have all replicas in sync with their primary.
func (r *ValkeyClusterReconciler) countReadyShards(state *valkey.ClusterState, cluster *valkeyiov1alpha1.ValkeyCluster) int32 {
	var readyCount int32 = 0
	requiredNodes := 1 + int(cluster.GetReplicasPerShard())
	for _, shard := range state.Shards {
		// A shard whose primary owns no slots, drained or not yet filled,
		// serves nothing.
		if len(shard.Nodes) < requiredNodes || shard.GetPrimaryNode() == nil || len(shard.Slots) == 0 {
			continue
		}
		// Check if all nodes in this shard are healthy and in sync. Health is
		// what a majority of the peers report about the node, not what the
		// node reports about itself (its own CLUSTER NODES entry never carries
		// a failure flag) and not what any single peer reports (a node cut off
		// from the bus flags everyone, and would zero this count on its own).
		allHealthy := true
		for _, node := range shard.Nodes {
			if state.IsNodeFailedByMajority(node.Id) {
				allHealthy = false
				break
			}
			if !node.IsReplicationInSync() {
				allHealthy = false
				break
			}
		}
		if allHealthy {
			readyCount++
		}
	}
	return readyCount
}

const rebalanceSlotBatchSize = 400

// slotMigrationFailedError marks an error surfaced for a slot migration
// that failed asynchronously after CLUSTER MIGRATESLOTS accepted it.
// Callers that report drain or rebalance failures can use it to keep
// this failure class distinguishable from other errors.
type slotMigrationFailedError struct{ err error }

func (e *slotMigrationFailedError) Error() string { return e.err.Error() }
func (e *slotMigrationFailedError) Unwrap() error { return e.err }

// asyncSlotMigrationFailed builds the surfaced error for a migration the
// operator issued earlier that failed asynchronously.
func asyncSlotMigrationFailed(src, dst, message string) error {
	return &slotMigrationFailedError{err: fmt.Errorf("slot migration from %s to %s failed: %s", src, dst, message)}
}

// migrationPending reports whether a migration is still running on the
// move's source. A recent asynchronous failure of this move comes back as a
// slotMigrationFailedError, so it reaches the same Degraded and Warning path
// as a synchronous MIGRATESLOTS error instead of being re-issued every
// reconcile.
func migrationPending(ctx context.Context, move *valkey.SlotMove, ranges []valkey.SlotsRange) (bool, error) {
	inProgress, failed, err := valkey.SlotMigrationState(ctx, move.Src, ranges, move.Dst.Id)
	if err != nil {
		return false, err
	}
	if inProgress {
		return true, nil
	}
	if failed != nil {
		return false, asyncSlotMigrationFailed(move.Src.Address, move.Dst.Address, failed.Message)
	}
	return false, nil
}

// unknownPeer returns the side of the move that has not yet learned the other
// through gossip, and the node it is missing, or nil once both know each
// other. The source cannot address an unknown destination, and the
// destination refuses the handshake from an unknown source.
func unknownPeer(move *valkey.SlotMove) (node, peer *valkey.NodeState) {
	if !move.Src.KnowsNode(move.Dst.Id) {
		return move.Src, move.Dst
	}
	if !move.Dst.KnowsNode(move.Src.Id) {
		return move.Dst, move.Src
	}
	return nil, nil
}

// slotOwnershipUnseen reports whether the destination has yet to see the
// source owning every slot in the move. The destination refuses the handshake
// until it does, and gossip carries a node's slots after its ID, so a move
// that passes unknownPeer can still fail here.
func slotOwnershipUnseen(move *valkey.SlotMove) bool {
	return !move.Dst.SeesSlotsOwnedBy(move.Src.Id, move.Slots)
}

// rebalanceSlots plans one slot move and starts it. It returns the move while
// the rebalance has work left, whether this pass migrated a batch or waited
// for one in flight, and nil once the slots are balanced.
func (r *ValkeyClusterReconciler) rebalanceSlots(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, shards []*valkey.ShardState) (*valkey.SlotMove, error) {
	move, err := valkey.PlanRebalanceMove(shards, int(cluster.Spec.Shards), rebalanceSlotBatchSize)
	if err != nil || move == nil {
		return nil, err
	}

	log := logf.FromContext(ctx)
	ranges := valkey.SlotsToRanges(move.Slots)
	inProgress, err := migrationPending(ctx, move, ranges)
	if err != nil {
		return nil, err
	}
	if inProgress {
		log.V(1).Info("slot migration already in progress", "src", move.Src.Address)
		return move, nil
	}

	if node, peer := unknownPeer(move); node != nil {
		log.V(1).Info("source and destination do not yet know each other via gossip; will retry", "node", node.Address, "peer", peer.Address, "peerId", peer.Id)
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "SlotsRebalancePending", "RebalanceSlots", "Waiting for %s to learn node %s", node.Address, peer.Address)
		return move, nil
	}
	if slotOwnershipUnseen(move) {
		log.V(1).Info("destination does not yet see the source owning the slots via gossip; will retry", "src", move.Src.Address, "dst", move.Dst.Address)
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "SlotsRebalancePending", "RebalanceSlots", "Waiting for %s to learn that %s owns the slots to move", move.Dst.Address, move.Src.Address)
		return move, nil
	}

	log.V(1).Info("rebalancing slots", "src", move.Src.Address, "dst", move.Dst.Address, "slots", len(move.Slots))
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "SlotsRebalancing", "RebalanceSlots", "Moving %d slots from %s to %s", len(move.Slots), move.Src.Address, move.Dst.Address)

	if err := valkey.MigrateSlotsAtomic(ctx, move.Src, move.Dst, ranges); err != nil {
		if valkey.IsSlotsNotServedByNode(err) {
			log.V(1).Info("slots no longer served by source; will retry with fresh state", "src", move.Src.Address, "dst", move.Dst.Address)
			return move, nil
		}
		return nil, err
	}
	slotMigrationBatchesTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
	return move, nil
}

// effectiveShards returns state.Shards plus any pending primaries that are
// scale-out leaders (slot-less Valkey primaries labeled as RolePrimary). A
// pending node-index 0 pod whose shard is already in the topology replaces a
// failed primary and waits to become its replica, so it is left out.
func effectiveShards(state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) []*valkey.ShardState {
	shards := append([]*valkey.ShardState(nil), state.Shards...)
	for _, node := range state.PendingNodes {
		role, shardIndex := nodeRoleAndShard(node.Address, nodes)
		if role == RolePrimary && !shardExistsInTopology(state, shardIndex, nodes) {
			shards = append(shards, &valkey.ShardState{
				Id:        node.ShardId,
				Nodes:     []*valkey.NodeState{node},
				PrimaryId: node.Id,
			})
		}
	}
	return shards
}

// handleScaleIn drains excess shards and cleans up leftover ValkeyNodes.
// Returns (result, true) when work was done, scale-in is blocked, or an error
// occurred, and the caller should requeue instead of continuing to health
// checks.
func (r *ValkeyClusterReconciler) handleScaleIn(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) (ctrl.Result, bool) {
	log := logf.FromContext(ctx)

	drained, err := r.drainExcessShards(ctx, cluster, state, nodes)
	switch {
	case errors.Is(err, errNoDrainDestination):
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ScaleInBlocked", "ScaleIn", "Scale-in blocked: %v", err)
		setScaleInBlocked(cluster, err.Error())
		return ctrl.Result{RequeueAfter: 10 * time.Second}, true
	case errors.Is(err, errDrainDestinationsNotSynced):
		removeConditionUnlessReason(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded,
			valkeyiov1alpha1.ReasonUsersACLUnresolved, valkeyiov1alpha1.ReasonRebalanceFailed,
			valkeyiov1alpha1.ReasonStalePrimaryClaimsSlots, valkeyiov1alpha1.ReasonSlotOwnershipConflict)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Waiting for drain destination replicas to sync with primary", metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonReconciling, "Waiting for destination replica sync", metav1.ConditionTrue)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, true
	case err != nil:
		log.Error(err, "scale-in draining failed")
		// A migration that failed asynchronously after MIGRATESLOTS
		// accepted it is the same failure class as the rebalance
		// path's, so surface it with the same event; other drain
		// errors keep the DrainFailed event.
		if _, ok := errors.AsType[*slotMigrationFailedError](err); ok {
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "SlotRebalanceFailed", "ScaleIn", "Draining excess shards: %v", err)
		} else {
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "DrainFailed", "ScaleIn", "Failed to drain excess shards: %v", err)
		}
		setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonRebalanceFailed, err.Error(), metav1.ConditionTrue)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Scaling in cluster", metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonRebalancingSlots, "Rebalancing slots for scale-in", metav1.ConditionTrue)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, true
	case drained:
		// Keep a failed migration's Degraded, as the rebalance does: this
		// pass may be its retry.
		removeConditionUnlessReason(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded,
			valkeyiov1alpha1.ReasonUsersACLUnresolved, valkeyiov1alpha1.ReasonRebalanceFailed,
			valkeyiov1alpha1.ReasonStalePrimaryClaimsSlots, valkeyiov1alpha1.ReasonSlotOwnershipConflict)
		setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Scaling in cluster", metav1.ConditionFalse)
		setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonRebalancingSlots, "Rebalancing slots for scale-in", metav1.ConditionTrue)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, true
	}

	// Delete the ValkeyNodes of drained shards, and leftovers from a previous
	// scale-in where drained primaries became replicas before their
	// ValkeyNodes could be deleted.
	deleted, deferred, kept, err := r.deleteExcessValkeyNodes(ctx, cluster, state, nodes)
	if err != nil {
		log.Error(err, "failed to delete excess ValkeyNodes")
		return ctrl.Result{RequeueAfter: 2 * time.Second}, true
	}
	if len(kept) > 0 {
		setScaleInBlocked(cluster, fmt.Sprintf("Keeping the nodes of excess shards (%s) while they may still hold slots", strings.Join(kept, ", ")))
		return ctrl.Result{RequeueAfter: 10 * time.Second}, true
	}
	if deleted || deferred {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, true
	}
	return ctrl.Result{}, false
}

// setScaleInBlocked marks the cluster as not Ready while scale-in waits on
// something it cannot fix by itself.
func setScaleInBlocked(cluster *valkeyiov1alpha1.ValkeyCluster, msg string) {
	// A failed drain batch is over once scale-in is only waiting.
	removeConditionIfReason(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonRebalanceFailed)
	setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonScaleInBlocked, msg, metav1.ConditionFalse)
	setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonScaleInBlocked, msg, metav1.ConditionTrue)
}

// splitShardsForScaleIn returns the in-spec shards, emptiest first, and the
// excess shards that still own slots, both with ties in shard index order.
// Shards whose index is unknown are in neither list. PlanDrainMove sends slots
// to the first destination, so putting the emptiest first keeps them from
// being moved twice by the rebalance. The scrape lists shards in no fixed
// order; sorting by index keeps a failed move's source and destination the
// same on the next pass.
func splitShardsForScaleIn(shards []*valkey.ShardState, nodes *valkeyiov1alpha1.ValkeyNodeList, expectedShards int) (remaining, draining []*valkey.ShardState) {
	index := make(map[*valkey.ShardState]int, len(shards))
	for _, shard := range shards {
		shardIndex := shardIndexFromState(shard, nodes)
		if shardIndex < 0 {
			continue
		}
		index[shard] = shardIndex
		if shardIndex < expectedShards {
			remaining = append(remaining, shard)
		} else if len(shard.Slots) > 0 {
			draining = append(draining, shard)
		}
	}
	slices.SortFunc(remaining, func(a, b *valkey.ShardState) int {
		return cmp.Or(cmp.Compare(countSlots(a.Slots), countSlots(b.Slots)), cmp.Compare(index[a], index[b]))
	})
	slices.SortFunc(draining, func(a, b *valkey.ShardState) int {
		return cmp.Compare(index[a], index[b])
	})
	return remaining, draining
}

var (
	errNoDrainDestination         = errors.New("there is no in-spec primary to drain into")
	errDrainDestinationsNotSynced = errors.New("waiting for drain destination replicas to sync")
)

// shardHasSyncedKeptReplica reports whether shard has at least one synced
// replica that will be kept under requiredReplicas and is not failed by the
// cluster majority. Requiring one healthy kept replica (when requiredReplicas
// > 0) protects drained keys against primary loss without stalling scale-in on
// an excess replica about to be deleted or an additional replica still syncing.
func shardHasSyncedKeptReplica(state *valkey.ClusterState, shard *valkey.ShardState, nodes *valkeyiov1alpha1.ValkeyNodeList, requiredReplicas int) bool {
	if requiredReplicas <= 0 {
		return true
	}
	nodesPerShard := 1 + requiredReplicas
	for _, replica := range shard.GetSyncedReplicas(state) {
		// The shard groups members by CLUSTER MYSHARDID, so also check that
		// the replica follows this shard's current primary and not a former one.
		if replica.PrimaryIdFromSelf() != shard.PrimaryId {
			continue
		}
		if i := nodeIndexForAddress(replica.Address, nodes); i >= 0 && i < nodesPerShard {
			return true
		}
	}
	return false
}

// drainExcessShards handles scale-in by migrating slots away from shards
// whose pod shard-index >= spec.Shards, one batch per call. Their ValkeyNodes
// are deleted by deleteExcessValkeyNodes once they own no slots, and
// forgetStaleNodes then cleans up the Valkey topology.
// Returns true while a move is pending or in flight (caller should requeue).
func (r *ValkeyClusterReconciler) drainExcessShards(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) (bool, error) {
	log := logf.FromContext(ctx)
	expectedShards := int(cluster.Spec.Shards)

	// effectiveShards, not state.Shards: when a scale-out is cut short, the
	// new slot-less primaries may be the only in-spec shards left to drain into.
	remaining, draining := splitShardsForScaleIn(effectiveShards(state, nodes), nodes, expectedShards)
	if len(draining) == 0 {
		return false, nil
	}
	if len(remaining) == 0 {
		return false, fmt.Errorf("shard %s owns slots but %w", draining[0].Id, errNoDrainDestination)
	}
	// A tied shard's slots could come from, or go to, the claim Valkey drops.
	tied := func(shard *valkey.ShardState) bool { return len(shard.TiedPrimaries) > 0 }
	remaining, draining = slices.DeleteFunc(remaining, tied), slices.DeleteFunc(draining, tied)
	if len(remaining) == 0 || len(draining) == 0 {
		return false, nil
	}

	// Never drain slots onto an in-spec primary before its replicas are
	// attached and synced: a crash of that primary before its replica finishes
	// its first full sync would promote an empty replica and lose the drained
	// keys. Prefer ready destinations; if every in-spec primary is still
	// waiting on its replicas, requeue.
	requiredReplicas := int(cluster.GetReplicasPerShard())
	ready := make([]*valkey.ShardState, 0, len(remaining))
	hasPrimary := false
	hasReadyPrimary := false
	for _, shard := range remaining {
		if shard.GetPrimaryNode() == nil {
			ready = append(ready, shard)
			continue
		}
		hasPrimary = true
		if !shardHasSyncedKeptReplica(state, shard, nodes, requiredReplicas) {
			continue
		}
		hasReadyPrimary = true
		ready = append(ready, shard)
	}
	if hasPrimary && !hasReadyPrimary {
		log.V(1).Info("waiting for drain destination replicas to attach and sync")
		return false, errDrainDestinationsNotSynced
	}

	move, err := valkey.PlanDrainMove(draining[0], ready, rebalanceSlotBatchSize)
	if err != nil {
		return false, err
	}

	ranges := valkey.SlotsToRanges(move.Slots)
	inProgress, err := migrationPending(ctx, move, ranges)
	if err != nil {
		return false, err
	}
	if inProgress {
		log.V(1).Info("drain migration in progress", "src", move.Src.Address)
		return true, nil
	}

	if node, peer := unknownPeer(move); node != nil {
		log.V(1).Info("drain source and destination do not yet know each other", "node", node.Address, "peer", peer.Address)
		return true, nil
	}
	if slotOwnershipUnseen(move) {
		log.V(1).Info("drain destination does not yet see the source owning the slots", "src", move.Src.Address, "dst", move.Dst.Address)
		return true, nil
	}

	log.V(1).Info("draining slots", "src", move.Src.Address, "dst", move.Dst.Address, "slots", len(move.Slots))
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "SlotsDraining", "ScaleIn", "Moving %d slots from %s to %s", len(move.Slots), move.Src.Address, move.Dst.Address)

	if err := valkey.MigrateSlotsAtomic(ctx, move.Src, move.Dst, ranges); err != nil {
		if valkey.IsSlotsNotServedByNode(err) {
			return true, nil
		}
		return false, err
	}
	slotMigrationBatchesTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
	return true, nil
}

// deleteExcessValkeyNodes removes ValkeyNode CRs that are outside the desired
// spec: shard-index >= spec.Shards OR node-index >= 1 + replicasPerShard. An
// excess shard is deleted as a unit: all its nodes are kept, and their names
// returned, while any of them holds slots (see shardsHoldingSlots). A kept
// shard's excess node that is still its primary is not deleted, and deferred
// reports it.
func (r *ValkeyClusterReconciler) deleteExcessValkeyNodes(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) (deleted, deferred bool, kept []string, err error) {
	log := logf.FromContext(ctx)
	var holding map[int]shardHold // built on the first excess shard's node
	nodesPerShard := 1 + int(cluster.GetReplicasPerShard())
	for i := range nodes.Items {
		node := &nodes.Items[i]
		shardIndex, err := strconv.Atoi(node.Labels[LabelShardIndex])
		if err != nil {
			continue
		}
		nodeIndex, err := strconv.Atoi(node.Labels[LabelNodeIndex])
		if err != nil {
			continue
		}
		excessShard := shardIndex >= int(cluster.Spec.Shards)
		if !excessShard && nodeIndex < nodesPerShard {
			continue
		}
		// Deleting a primary that still owns slots loses their keys, and its
		// replica may hold the only other copy. Only excess shards get
		// drained, so only their nodes are guarded.
		if excessShard {
			if holding == nil {
				holding = shardsHoldingSlots(state, nodes)
			}
			if hold, ok := holding[shardIndex]; ok {
				why := "still owns slots; waiting for drain"
				switch hold {
				case holdBlind:
					why = "is kept while the scrape reaches no node"
				case holdUnseen:
					why = "has a node the scrape does not show"
				case holdUnrecorded:
					why = "has an unreachable node with no recorded ID while some slots are unassigned"
				case holdUnknownSlots:
					why = "has an unreachable node that may own slots no scraped node lists"
				case holdUnreachable:
					why = "owns slots and its primary is unreachable"
				}
				r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "ScaleInBlocked", "ScaleIn", "Keeping excess ValkeyNode %s: shard %d %s", node.Name, shardIndex, why)
				kept = append(kept, node.Name)
				continue
			}
		} else if !r.excessNodeDeletable(ctx, cluster, state, nodes, node, shardIndex, nodeIndex) {
			deferred = true
			continue
		}
		if err := r.Delete(ctx, node); err != nil {
			if !apierrors.IsNotFound(err) {
				return false, false, nil, fmt.Errorf("delete excess ValkeyNode %s: %w", node.Name, err)
			}
		} else {
			log.V(1).Info("deleted excess ValkeyNode", "name", node.Name, "shard", shardIndex, "node", nodeIndex)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "ValkeyNodeDeleted", "ScaleIn", "Deleted excess ValkeyNode %s (shard %d, node %d)", node.Name, shardIndex, nodeIndex)
			deleted = true
		}
	}
	return deleted, deferred, kept, nil
}

// excessNodeDeletable reports whether an excess node of a kept shard can be
// deleted this pass. A node that is still its shard's primary first hands the
// role to a synced replica the new count keeps, and is deleted only once a
// later scrape shows it as a replica.
func (r *ValkeyClusterReconciler) excessNodeDeletable(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList, node *valkeyiov1alpha1.ValkeyNode, shardIndex, nodeIndex int) bool {
	log := logf.FromContext(ctx)
	if ownershipTied(state, shardIndex, nodes) {
		deferExcessNodeDeletion(cluster, node, fmt.Sprintf("nodes claim the slots of shard %d with the same config epoch", shardIndex))
		return false
	}
	var shard *valkey.ShardState
	if node.Status.PodIP != "" {
		shard = state.FindShardForAddress(node.Status.PodIP)
	}
	var primary *valkey.NodeState
	if shard != nil {
		primary = shard.GetPrimaryNode()
	}
	if shard == nil && node.Status.PodIP != "" && state.HasAddress(node.Status.PodIP) {
		// It answered but is in no shard: a pending node owns no slots.
		return true
	}
	if primary == nil {
		// The scrape cannot show this node's role. Another visible primary
		// for the shard means it is not the primary.
		if shardHasOtherPrimary(state, nodes, shardIndex, node.Status.PodIP) {
			return true
		}
		deferExcessNodeDeletion(cluster, node, fmt.Sprintf("this scrape cannot tell whether it is the primary of shard %d", shardIndex))
		return false
	}
	if primary.Address != node.Status.PodIP {
		return true
	}

	nodesPerShard := 1 + int(cluster.GetReplicasPerShard())
	var targets []*valkey.NodeState
	for _, replica := range shard.GetSyncedReplicas(state) {
		if i := nodeIndexForAddress(replica.Address, nodes); i >= 0 && i < nodesPerShard {
			targets = append(targets, replica)
		}
	}
	if len(targets) == 0 {
		deferExcessNodeDeletion(cluster, node, fmt.Sprintf("it is the primary of shard %d and no kept replica is synced", shardIndex))
		return false
	}
	log.Info("failing over excess primary before deleting its ValkeyNode",
		"name", node.Name, "shard", shardIndex, "node", nodeIndex, "targets", len(targets))
	if err := proactiveFailoverFn(ctx, r.Recorder, cluster, shard, targets); err != nil {
		log.Info("failover of excess primary did not complete, deferring deletion", "name", node.Name, "err", err)
		deferExcessNodeDeletion(cluster, node, fmt.Sprintf("failover did not complete: %v", err))
		return false
	}
	// This pass's scrape predates the failover.
	return false
}

// shardHasOtherPrimary reports whether the scrape shows a primary at an address
// other than address whose ValkeyNode has shard-index shardIndex.
func shardHasOtherPrimary(state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList, shardIndex int, address string) bool {
	for _, shard := range state.Shards {
		p := shard.GetPrimaryNode()
		if p == nil || p.Address == address {
			continue
		}
		if _, idx := nodeRoleAndShard(p.Address, nodes); idx == shardIndex {
			return true
		}
	}
	return false
}

// deferExcessNodeDeletion records in the conditions why an excess node of a
// kept shard is not deleted yet.
func deferExcessNodeDeletion(cluster *valkeyiov1alpha1.ValkeyCluster, node *valkeyiov1alpha1.ValkeyNode, reason string) {
	setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonRebalancingSlots,
		fmt.Sprintf("Scale-in is waiting to delete ValkeyNode %s: %s", node.Name, reason), metav1.ConditionTrue)
	setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonReconciling, "Scaling in cluster", metav1.ConditionFalse)
}

// replicaAwaitedBy returns the name of a ValkeyNode whose recorded ID did not
// answer the scrape and is listed as a replica of the failing node ID, or "".
// That replica comes back under the same ID, and may hold the only copy of the
// failing node's slots.
func replicaAwaitedBy(failingID string, views map[string]valkey.NodeView, nodes *valkeyiov1alpha1.ValkeyNodeList) string {
	for i := range nodes.Items {
		id := nodes.Items[i].Status.ClusterNodeID
		if id == "" {
			continue
		}
		if v, ok := views[id]; ok && !v.Scraped && slices.Contains(v.PrimaryIDs, failingID) {
			return nodes.Items[i].Name
		}
	}
	return ""
}

// recordedBy returns the name of the ValkeyNode that records the failing node
// ID, or "". That node comes back under the same ID.
func recordedBy(failingID string, nodes *valkeyiov1alpha1.ValkeyNodeList) string {
	for i := range nodes.Items {
		if id := nodes.Items[i].Status.ClusterNodeID; id != "" && id == failingID {
			return nodes.Items[i].Name
		}
	}
	return ""
}

// knownIDs returns the node IDs a ValkeyNode has on firm evidence: the scraped
// node at its pod IP and its recorded ID.
func knownIDs(node *valkeyiov1alpha1.ValkeyNode, state *valkey.ClusterState) []string {
	var ids []string
	if podIP := node.Status.PodIP; podIP != "" {
		for _, n := range state.AllNodes() {
			if n.Address == podIP && n.Id != "" && !slices.Contains(ids, n.Id) {
				ids = append(ids, n.Id)
			}
		}
	}
	if id := node.Status.ClusterNodeID; id != "" && !slices.Contains(ids, id) {
		ids = append(ids, id)
	}
	return ids
}

// candidateIDs returns the node IDs a ValkeyNode may have: its known IDs and,
// until it records an ID, unscraped entries hosted at its pod IP. A recorded
// ID is on its current volume, which holds no other ID's data.
func candidateIDs(node *valkeyiov1alpha1.ValkeyNode, known []string, views map[string]valkey.NodeView) []string {
	ids := slices.Clone(known)
	podIP := node.Status.PodIP
	if podIP == "" || node.Status.ClusterNodeID != "" {
		return ids
	}
	var hosted []string
	for id, v := range views {
		if !v.Scraped && slices.Contains(v.Hosts, podIP) && !slices.Contains(ids, id) {
			hosted = append(hosted, id)
		}
	}
	slices.Sort(hosted)
	return append(ids, hosted...)
}

// shardHold is why an excess shard is kept, weakest evidence first.
type shardHold int

const (
	holdUnrecorded   shardHold = iota + 1 // an unreachable node with no recorded ID may own unassigned slots
	holdBlind                             // no node answered the scrape
	holdUnseen                            // a recorded ID is in no scraped table
	holdUnknownSlots                      // an unreachable node may own slots no table lists
	holdUnreachable                       // a slot owner did not answer
	holdAnswered                          // a slot owner answered
)

// shardsHoldingSlots maps the shard index of every ValkeyNode that may hold
// slots to why its shard is kept.
//
// A ValkeyNode holds slots when any scraped table lists one of its candidate
// IDs with slots, or one replicating a primary listed with them. The scrape is
// not one snapshot, and a stale table only delays deletion. A primary counts
// unless it is a known ID of a ValkeyNode in another shard: a replica of
// another shard's primary holds none of its own shard's data. A pod-IP match
// against the tables is enough to keep a node, not to rule a primary out. A recorded ID that no scraped table
// lists also keeps the shard: the forget hold keeps a recorded ID in the
// tables, so the scrape missed the nodes that know it. When no node answered,
// every shard is kept: a node with no recorded ID may still own slots. Such a
// node that did not answer, unless last seen as a replica, also keeps its
// shard while some slots have no owner that answered. A node learns a
// primary's slots only from that primary, so while some slot is in no table,
// an unreachable primary listed without slots may own it and keeps its shard
// too. After a drain every slot is listed under another primary.
func shardsHoldingSlots(state *valkey.ClusterState, nodes *valkeyiov1alpha1.ValkeyNodeList) map[int]shardHold {
	views := state.NodeViews()
	type member struct {
		shard      int
		recorded   string
		unrecorded bool // unreachable, with no recorded ID, and may be a primary
		candidates []string
	}
	var members []member
	shardsOfID := map[string][]int{}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		shard, err := strconv.Atoi(node.Labels[LabelShardIndex])
		if err != nil {
			continue
		}
		known := knownIDs(node, state)
		unrecorded := node.Status.ClusterNodeID == "" && mayOwnSlots(node) && !state.HasAddress(node.Status.PodIP)
		members = append(members, member{shard, node.Status.ClusterNodeID, unrecorded, candidateIDs(node, known, views)})
		for _, id := range known {
			shardsOfID[id] = append(shardsOfID[id], shard)
		}
	}

	holding := map[int]shardHold{}
	keep := func(shard int, why shardHold) {
		holding[shard] = max(holding[shard], why)
	}
	hold := func(shard int, owner valkey.NodeView) {
		if owner.Scraped {
			keep(shard, holdAnswered)
		} else {
			keep(shard, holdUnreachable)
		}
	}
	blind := len(state.AllNodes()) == 0
	unlisted := len(state.UnlistedSlots()) > 0
	unassigned := len(state.GetUnassignedSlots()) > 0
	// An ID no table lists is holdUnseen's case.
	unknownSlots := func(id string) bool {
		v, listed := views[id]
		return unlisted && listed && !v.Scraped && !v.ListedWithSlots
	}
	for _, m := range members {
		shard := m.shard
		if blind {
			keep(shard, holdBlind)
		}
		if _, seen := views[m.recorded]; m.recorded != "" && !seen {
			keep(shard, holdUnseen)
		}
		if unassigned && m.unrecorded {
			keep(shard, holdUnrecorded)
		}
		for _, id := range m.candidates {
			v := views[id]
			if v.ListedWithSlots {
				hold(shard, v)
			} else if len(v.PrimaryIDs) == 0 && unknownSlots(id) {
				keep(shard, holdUnknownSlots)
			}
			for _, p := range v.PrimaryIDs {
				primary := views[p]
				if slices.ContainsFunc(shardsOfID[p], func(s int) bool { return s != shard }) {
					continue
				}
				if primary.ListedWithSlots {
					hold(shard, primary)
				} else if unknownSlots(p) {
					keep(shard, holdUnknownSlots)
				}
			}
		}
	}
	return holding
}

// mayOwnSlots reports whether a node the scrape did not reach could be a
// primary: it has a pod IP and was not last seen as a replica. An unready pod
// has no role recorded, and after a failover a primary can be at any node
// index.
func mayOwnSlots(node *valkeyiov1alpha1.ValkeyNode) bool {
	return node.Status.PodIP != "" && node.Status.Role != RoleReplica
}

// shardIndexFromState determines the shard index for a given Valkey Cluster
// shard by matching its node addresses to ValkeyNode shard-index labels. It checks
// the primary first, falling back to any node if unavailable.
func shardIndexFromState(shard *valkey.ShardState, nodes *valkeyiov1alpha1.ValkeyNodeList) int {
	if primary := shard.GetPrimaryNode(); primary != nil {
		_, shardIndex := nodeRoleAndShard(primary.Address, nodes)
		if shardIndex >= 0 {
			return shardIndex
		}
	}
	for _, node := range shard.Nodes {
		_, shardIndex := nodeRoleAndShard(node.Address, nodes)
		if shardIndex >= 0 {
			return shardIndex
		}
	}
	return -1
}

// SetupWithManager sets up the controller with the Manager.
func (r *ValkeyClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.ValkeyClients == nil {
		return errors.New("ValkeyCluster reconciler has no ClientProvider")
	}
	r.APIReader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		For(&valkeyiov1alpha1.ValkeyCluster{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&valkeyiov1alpha1.ValkeyNode{}).
		Owns(&corev1.Secret{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		// Each node's ConfigMap is owned by the ValkeyNode. The parent reads
		// its revision keys to pick spec.configRevision.
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(nodeConfigToCluster),
			builder.WithPredicates(configRevisionKeysPredicate()),
		).
		Named("valkeycluster").
		Complete(r)
}

// nodesRejectingOperator returns the sorted names of Ready nodes that reject
// the operator's password, from their ACLApplied condition. A node that is not
// Ready is left out: its node reconcile stops before re-checking the password,
// so the condition may be stale, and the readiness checks already cover it.
func nodesRejectingOperator(nodes *valkeyiov1alpha1.ValkeyNodeList) []string {
	var rejecting []string
	for i := range nodes.Items {
		if !nodeReady(&nodes.Items[i]) {
			continue
		}
		c := meta.FindStatusCondition(nodes.Items[i].Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
		if c != nil && c.Status == metav1.ConditionFalse && c.Reason == valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed {
			rejecting = append(rejecting, nodes.Items[i].Name)
		}
	}
	slices.Sort(rejecting)
	return rejecting
}

// reportOperatorLockout sets Degraded and Ready for nodes that reject the
// operator's password, and emits a warning event when the lockout starts.
func (r *ValkeyClusterReconciler) reportOperatorLockout(cluster *valkeyiov1alpha1.ValkeyCluster, rejecting []string) {
	verb := "rejects"
	if len(rejecting) > 1 {
		verb = "reject"
	}
	msg := fmt.Sprintf("%s %s the %s password in Secret %s", strings.Join(rejecting, ", "), verb, operatorUser, getSystemPasswordSecretName(cluster.Name))
	if c := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded); c == nil ||
		c.Reason != valkeyiov1alpha1.ReasonOperatorAuthenticationFailed {
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, valkeyiov1alpha1.ReasonOperatorAuthenticationFailed, "ReconcileCluster", "%s", msg)
	}
	setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonOperatorAuthenticationFailed, msg, metav1.ConditionTrue)
	setCondition(cluster, valkeyiov1alpha1.ConditionReady, valkeyiov1alpha1.ReasonOperatorAuthenticationFailed, msg, metav1.ConditionFalse)
	setCondition(cluster, valkeyiov1alpha1.ConditionProgressing, valkeyiov1alpha1.ReasonOperatorAuthenticationFailed,
		"Waiting for every node to accept the operator password", metav1.ConditionFalse)
}

// nodesWithFailedACL returns the sorted names of nodes whose ACL the operator
// tried to apply and could not. PendingPropagation is deliberately not
// included: it is the normal state after every ACL edit and clears itself once
// the mounted aclfile catches up, so reporting it would take the cluster out of
// healthy on every routine user change.
func nodesWithFailedACL(nodes *valkeyiov1alpha1.ValkeyNodeList) []string {
	var failed []string
	for i := range nodes.Items {
		c := meta.FindStatusCondition(nodes.Items[i].Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionACLApplied)
		if c != nil && c.Status == metav1.ConditionFalse && c.Reason == valkeyiov1alpha1.ValkeyNodeReasonApplyFailed {
			failed = append(failed, nodes.Items[i].Name)
		}
	}
	slices.Sort(failed)
	return failed
}

// aclNotAppliedSeparator joins the users ACL failure and the nodes that
// cannot apply even the last aclfile in one Degraded message.
const aclNotAppliedSeparator = "; ACL not applied on "

// reportUsersACLUnresolved carries per-user Secret resolution failures from the
// ACL step on the Degraded condition. A nil aclErr clears the condition it set
// earlier, with a Normal event on the transition. A non-nil aclErr sets
// Degraded=UsersACLUnresolved and, when the failure first appears or changes,
// logs it and emits a Warning event. The internal ACL Secret has already been
// updated for every other user and system user (existing broken users keep
// their previous password hashes with current spec permissions; new broken
// users are omitted).
func (r *ValkeyClusterReconciler) reportUsersACLUnresolved(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, aclErr error) {
	// Copy the condition: SetStatusCondition updates the stored one in place.
	var previous metav1.Condition
	if found := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded); found != nil {
		previous = *found
	}
	wasUnresolved := previous.Status == metav1.ConditionTrue && previous.Reason == valkeyiov1alpha1.ReasonUsersACLUnresolved
	if aclErr == nil {
		if wasUnresolved {
			meta.RemoveStatusCondition(&cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
			note := truncateToMaxBytes("All users ACL Secrets resolved; previously: "+previous.Message, maxEventNoteLen)
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "UsersACLResolved", "ReconcileUsersACL", "%s", note)
		}
		return
	}
	message := truncateToMaxBytes(aclErr.Error(), maxUnresolvedConditionLen)
	setCondition(cluster, valkeyiov1alpha1.ConditionDegraded, valkeyiov1alpha1.ReasonUsersACLUnresolved, message, metav1.ConditionTrue)
	// The healthy branch may have appended the nodes that cannot apply the
	// aclfile to this message; the failure itself is unchanged then.
	if wasUnresolved && (previous.Message == message || strings.HasPrefix(previous.Message, message+aclNotAppliedSeparator)) {
		return
	}
	logf.FromContext(ctx).Error(aclErr, "users ACL written with unresolved user Secret(s)")
	const eventPrefix = "Users ACL written with unresolved user Secret(s): "
	eventDetail := aclErr.Error()
	if multi, ok := errors.AsType[*usersACLUnresolvedError](aclErr); ok {
		eventDetail = multi.formatBounded(maxEventNoteLen - len(eventPrefix))
	}
	note := truncateToMaxBytes(eventPrefix+eventDetail, maxEventNoteLen)
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "UsersACLUnresolved", "ReconcileUsersACL", "%s", note)
}
