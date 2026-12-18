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
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	vclient "github.com/valkey-io/valkey-go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

const (
	// valkeyInfoRolePrefix is the key prefix in the INFO replication output.
	valkeyInfoRolePrefix = "role:"
)

// errTransientRequeue retries reconcile without marking the node failed.
var errTransientRequeue = errors.New("transient requeue")

// valkeyConfigClient is the subset of Valkey operations the ValkeyNode
// controller needs to apply config live. An interface so tests can inject a
// fake (envtest has no running Valkey server).
type valkeyConfigClient interface {
	SetConfig(ctx context.Context, params map[string]string) error
	// LoadACL reloads the mounted aclfile into the running server.
	LoadACL(ctx context.Context) error
	// UserNames returns the names of the users the server currently has.
	UserNames(ctx context.Context) ([]string, error)
	// UserPasswordHashes returns the user's currently configured password
	// hashes, sorted and deduplicated. An unknown user yields an empty slice
	// rather than an error, so a user that has not been loaded yet reads as out
	// of sync.
	UserPasswordHashes(ctx context.Context, username string) ([]string, error)
	// UserEnabled reports whether the user exists and is on. An unknown user
	// reads as not enabled.
	UserEnabled(ctx context.Context, username string) (bool, error)
	// KillUserClients closes every connection logged in as the user, other
	// than the operator's own.
	KillUserClients(ctx context.Context, username string) error
}

// realValkeyConfigClient applies CONFIG SET over a real valkey-go connection.
type realValkeyConfigClient struct {
	client vclient.Client
}

func (rc *realValkeyConfigClient) SetConfig(ctx context.Context, params map[string]string) error {
	cmd := rc.client.B().ConfigSet().ParameterValue()
	for _, param := range slices.Sorted(maps.Keys(params)) {
		cmd = cmd.ParameterValue(param, params[param])
	}
	if err := rc.client.Do(ctx, cmd.Build()).Error(); err != nil {
		return fmt.Errorf("CONFIG SET: %w", err)
	}
	return nil
}

func (rc *realValkeyConfigClient) LoadACL(ctx context.Context) error {
	if err := rc.client.Do(ctx, rc.client.B().AclLoad().Build()).Error(); err != nil {
		return fmt.Errorf("ACL LOAD: %w", err)
	}
	return nil
}

func (rc *realValkeyConfigClient) UserNames(ctx context.Context) ([]string, error) {
	users, err := rc.client.Do(ctx, rc.client.B().AclUsers().Build()).AsStrSlice()
	if err != nil {
		return nil, fmt.Errorf("ACL USERS: %w", err)
	}
	return users, nil
}

func (rc *realValkeyConfigClient) UserPasswordHashes(ctx context.Context, username string) ([]string, error) {
	m, err := rc.client.Do(ctx, rc.client.B().AclGetuser().Username(username).Build()).AsMap()
	if err != nil {
		if vclient.IsValkeyNil(err) {
			// User is not defined on the server yet.
			return []string{}, nil
		}
		return nil, fmt.Errorf("ACL GETUSER %s: %w", username, err)
	}
	passwords, ok := m["passwords"]
	if !ok {
		return []string{}, nil
	}
	hashes, err := passwords.AsStrSlice()
	if err != nil {
		return nil, fmt.Errorf("ACL GETUSER %s passwords: %w", username, err)
	}
	// Valkey keeps passwords as a set, but normalize anyway so both sides of
	// the comparison are in the same shape.
	return normalizeHashes(hashes), nil
}

func (rc *realValkeyConfigClient) UserEnabled(ctx context.Context, username string) (bool, error) {
	m, err := rc.client.Do(ctx, rc.client.B().AclGetuser().Username(username).Build()).AsMap()
	if err != nil {
		if vclient.IsValkeyNil(err) {
			return false, nil
		}
		return false, fmt.Errorf("ACL GETUSER %s: %w", username, err)
	}
	flags, ok := m["flags"]
	if !ok {
		return false, nil
	}
	fs, err := flags.AsStrSlice()
	if err != nil {
		return false, fmt.Errorf("ACL GETUSER %s flags: %w", username, err)
	}
	return slices.Contains(fs, "on"), nil
}

func (rc *realValkeyConfigClient) KillUserClients(ctx context.Context, username string) error {
	if err := rc.client.Do(ctx, rc.client.B().ClientKill().User(username).SkipmeYes().Build()).Error(); err != nil {
		return fmt.Errorf("CLIENT KILL USER %s: %w", username, err)
	}
	return nil
}

// realConfigClient returns the pooled client for the node's pod.
func realConfigClient(ctx context.Context, r *ValkeyNodeReconciler, node *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error) {
	c, err := r.ValkeyClients.ForNode(ctx, node)
	if err != nil {
		return nil, err
	}
	return &realValkeyConfigClient{client: c}, nil
}

// ValkeyNodeReconciler reconciles a ValkeyNode object
type ValkeyNodeReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Recorder  events.EventRecorder
	APIReader client.Reader
	// ValkeyClients hands out pooled Valkey clients. SetupWithManager
	// requires it.
	ValkeyClients ClientProvider

	// newConfigClient returns the pooled client for a node's pod, for live
	// config application. SetupWithManager defaults it to realConfigClient;
	// tests override it with a fake.
	newConfigClient func(ctx context.Context, r *ValkeyNodeReconciler, node *valkeyiov1alpha1.ValkeyNode) (valkeyConfigClient, error)
	// RoleEvents carries reconcile triggers from the RolePoller, which detects
	// role changes that produce no Kubernetes event (a failover between two
	// healthy pods). Events are triggers only: the reconcile re-resolves the role
	// from the node's own connection, so this controller stays the sole writer of
	// Status.Role. Leave nil to run without the poller; the backstop requeue then
	// bounds staleness on its own.
	RoleEvents <-chan event.GenericEvent
	// resolveRoleFunc, when set, overrides how resolveRole reads a node's observed
	// replication role. Tests set it to a fake (envtest has no running Valkey
	// server); when nil, resolveRole connects to the pod directly.
	resolveRoleFunc func(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) string
	// resolveClusterNodeIDFunc, when set alongside resolveRoleFunc, supplies the
	// cluster node ID that resolveRole returns; nil means "".
	resolveClusterNodeIDFunc func(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) string
	// nodeInfoFunc, when set, overrides how nodeInfo reads a node's INFO output.
	// Tests set it to a fake; when nil, nodeInfo connects to the pod directly.
	nodeInfoFunc func(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (string, error)
}

// +kubebuilder:rbac:groups=valkey.io,resources=valkeynodes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=valkey.io,resources=valkeynodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=valkey.io,resources=valkeynodes/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="apps",resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="apps",resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile moves the current state of the ValkeyNode closer to the desired state.
func (r *ValkeyNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.V(1).Info("reconciling ValkeyNode")

	node := &valkeyiov1alpha1.ValkeyNode{}
	if err := r.Get(ctx, req.NamespacedName, node); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !node.DeletionTimestamp.IsZero() {
		return r.reconcileDeletion(ctx, node)
	}
	if requeue, err := r.reconcilePersistenceFinalizer(ctx, node); err != nil {
		return ctrl.Result{}, err
	} else if requeue {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	// Paused through its own annotation, which the cluster controller sets on
	// the nodes of a paused cluster: no workload update, no CONFIG SET, no ACL
	// LOAD and no status write until it is removed.
	if reconciliationPaused(node) {
		log.V(1).Info("ValkeyNode reconciliation paused", "annotation", valkeyiov1alpha1.AnnotationPauseReconciliation)
		return ctrl.Result{RequeueAfter: pausedRequeue}, nil
	}
	if !hasKnownParent(node) {
		return r.reconcileNoParent(ctx, node)
	}
	// A node stored before spec.configRevision existed has none until the
	// parent reaches it in the upgrade roll. Its pod keeps the config it
	// booted with, so the ConfigMap and the workload are left alone.
	pinned := node.Spec.ConfigRevision != ""
	// The pinned file and live.conf go in before the workload that mounts them.
	// A ConfigMap error leaves the workload alone but not the status: the pod
	// may still serve, so its role and IP are kept current. A pod template
	// that checkPodTemplate refuses is held the same way.
	var held *readyError
	if pinned {
		held = r.ensureNodeConfigReady(ctx, node)
		if held != nil && errors.Is(held, errTransientRequeue) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
	}
	if err := r.ensurePersistentVolumeClaim(ctx, node); err != nil {
		r.setReadyCondition(ctx, node, "PersistentVolumeClaimError", err.Error())
		return ctrl.Result{}, err
	}

	// A Service error must not block the workload. updateStatus reports it
	// as Ready=False, so the cluster stops copying spec to later nodes.
	serviceErr := r.ensureNodeService(ctx, node)

	if pinned && held == nil {
		if err := r.ensureWorkload(ctx, node); err != nil && !errors.As(err, &held) {
			if errors.Is(err, errTransientRequeue) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			r.setReadyCondition(ctx, node, workloadErrorReason(node.Spec.WorkloadType), err.Error())
			return ctrl.Result{}, err
		}
		if err := r.pruneConfigRevisions(ctx, node); err != nil {
			log.Error(err, "failed to delete unused config revisions")
		}
	}

	notReady := serviceErr
	if held != nil {
		notReady = held
	}
	roleResolveFailed, err := r.updateStatus(ctx, node, notReady)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Re-read after ensureWorkload may have written WorkloadRollPending status.
	if err := r.Get(ctx, req.NamespacedName, node); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// A ConfigMap or Service error, or a held pod template, sets the Ready
	// condition False while the pod can still be up. Apply live config, ACL
	// and the trust bundle in that case, so a removed user loses access, then
	// requeue. A pod that is not up has nothing to dial, so that path returns
	// the error.
	if notReady != nil {
		up, err := r.podUp(ctx, node)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !up {
			if held != nil {
				return held.result()
			}
			return ctrl.Result{}, serviceErr
		}
	} else if !nodeReady(node) {
		log.V(1).Info("ValkeyNode not ready, requeuing")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	if stop, result, err := r.applyLiveSettings(ctx, node); stop {
		return result, err
	}
	if held != nil {
		return held.result()
	}
	if serviceErr != nil {
		log.Error(serviceErr, "per-node Service not ready, requeuing")
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// Waiting for Spec.WorkloadRevision: rely on watches when the cluster advances
	// Spec, with a long backoff so waiters do not spam the API.
	if meta.IsStatusConditionTrue(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionWorkloadRollPending) {
		log.V(1).Info("ValkeyNode awaiting Spec.WorkloadRevision, requeuing", "name", node.Name)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	log.V(1).Info("ValkeyNode reconciliation complete")
	// Backstop requeue: a self-heal net, not the primary mechanism (events do
	// the real work). Retry sooner when a ready pod's role could not be resolved.
	requeueAfter := 30 * time.Second
	if roleResolveFailed {
		requeueAfter = 10 * time.Second
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// podUp reports whether the pod's containers are ready and it has an IP.
// The Ready condition is a separate signal: a Service error sets it False
// while this pod is still up. The dial uses status.podIP from this reconcile,
// so an empty value waits.
func (r *ValkeyNodeReconciler) podUp(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (bool, error) {
	if node.Status.PodIP == "" {
		return false, nil
	}
	pod, err := r.getPod(ctx, node)
	if err != nil || pod == nil {
		return false, err
	}
	return pod.Status.PodIP != "" && podContainersReady(pod), nil
}

// applyLiveSettings runs CONFIG SET, ACL LOAD and the trust bundle reload.
// When stop is true, Reconcile returns result and err.
func (r *ValkeyNodeReconciler) applyLiveSettings(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (stop bool, result ctrl.Result, err error) {
	log := logf.FromContext(ctx)

	// Apply live config before WorkloadRollPending requeue so a node waiting on
	// Spec.WorkloadRevision can still clear LiveConfigApplied and not block
	// the cluster controller on an unrelated condition.
	applied, err := r.applyLiveConfig(ctx, node)
	if err != nil {
		log.Error(err, "failed to apply live config")
		r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "LiveConfigApplyFailed", "ApplyLiveConfig", "Failed to apply live config: %v", err)
		reason, message := liveApplyFailure(node, err)
		if condErr := r.setLiveConfigFailed(ctx, node, reason, message); condErr != nil {
			log.Error(condErr, "failed to set LiveConfigApplied condition")
		}
		// The ACL step below is not reached, so report the lockout here.
		if reason == valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed && node.Spec.UsersACLSecretName != "" {
			if condErr := r.setACLCondition(ctx, node, metav1.ConditionFalse, reason, message); condErr != nil {
				log.Error(condErr, "failed to set ACLApplied condition")
			}
		}
		result, err = liveApplyResult(reason, err)
		return true, result, err
	}
	current, condErr := r.setLiveConfigApplied(ctx, node, applied)
	if condErr != nil {
		log.Error(condErr, "failed to record applied live config")
		return true, ctrl.Result{}, condErr
	}
	// live.conf renders from status.appliedLiveConfig, so it follows the
	// status write now instead of on the next reconcile. A node without a
	// revision may still mount the valkey-<node> ConfigMap an older operator
	// wrote, so it is left alone; see Reconcile.
	// A failed write does not stop the ACL step below: the status write
	// requeues the node, and ensureNodeConfig writes live.conf again and
	// reports ConfigMapError if it still fails.
	if current.Spec.ConfigRevision != "" {
		if err := r.ensureLiveConfig(ctx, current); err != nil && !errors.Is(err, errTransientRequeue) {
			log.Error(err, "failed to write live.conf")
		}
	}

	// Apply the ACL live too, before the WorkloadRollPending requeue: ACL is no
	// longer part of the pod template (it does not enter Spec.WorkloadRevision),
	// so a node waiting on a roll must still pick up ACL edits without one.
	aclSynced, aclRevision, err := r.applyLiveACL(ctx, node)
	if err != nil {
		log.Error(err, "failed to apply live ACL")
		r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "LiveACLApplyFailed", "ApplyLiveACL", "Failed to apply live ACL: %v", err)
		reason, message := liveApplyFailure(node, err)
		if condErr := r.setACLCondition(ctx, node, metav1.ConditionFalse, reason, message); condErr != nil {
			log.Error(condErr, "failed to set ACLApplied condition")
		}
		result, err = liveApplyResult(reason, err)
		return true, result, err
	}
	if !aclSynced {
		// The reload ran, but the mounted aclfile had not caught up with the
		// Secret, so it loaded stale content. Report that rather than claiming
		// the desired passwords are loaded, and reload again on the requeue.
		log.V(1).Info("desired ACL passwords not loaded yet, waiting for the aclfile volume to propagate")
		if condErr := r.setACLCondition(ctx, node, metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonPendingPropagation,
			"Waiting for the mounted aclfile to reflect the desired ACL"); condErr != nil {
			log.Error(condErr, "failed to set ACLApplied condition")
			return true, ctrl.Result{}, condErr
		}
		return true, ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if condErr := r.setACLCondition(ctx, node, metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonApplied,
		"Desired ACL passwords are loaded"); condErr != nil {
		log.Error(condErr, "failed to set ACLApplied condition")
		return true, ctrl.Result{}, condErr
	}
	// Record which ACL revision ACLApplied=True confirmed. Whatever widens a
	// node's trust bundle can hold new roots back until every node reports the
	// current revision.
	if err := r.setAppliedACLRevision(ctx, node, aclRevision); err != nil {
		log.Error(err, "failed to record the applied ACL revision")
		return true, ctrl.Result{}, err
	}

	// Point the running server at the current replication password once the
	// cluster's aclfile accepts it (for both rotations and restarts with a
	// stale mounted password). This runs only after the ACL is loaded, so the
	// primary already accepts the password CONFIG SET installs.
	if err := r.applyReplicationPassword(ctx, node); err != nil {
		log.Error(err, "failed to set the replication password")
		r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "ReplicationPasswordApplyFailed", "ApplyReplicationPassword", "Failed to set the replication password: %v", err)
		return true, ctrl.Result{}, err
	}

	// Reload the trust bundle live as well: a changed bundle never rolls the
	// pod, and Valkey reads tls-ca-cert-file only when it starts or the TLS
	// config is set. This runs only once the ACL is confirmed loaded (the
	// not-synced case returned above). The ACL and the bundle are separate
	// mounted Secrets that the kubelet updates independently, so reloading
	// first could trust a new root while a stale ACL still lets its clients in
	// as a permissive default.
	if requeue, err := r.applyTrustBundle(ctx, node); err != nil {
		return true, ctrl.Result{}, err
	} else if requeue {
		return true, ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	return false, ctrl.Result{}, nil
}

const liveConfigAppliedMessage = "Live config applied"

// localAddr matches the local end of a net.OpError ("10.244.1.2:54034->"),
// which changes on every redial.
var localAddr = regexp.MustCompile(`\S+:\d+->`)

// shouldSkipConditionUpdate reports whether a condition is unchanged after
// ignoring the local address in network error messages. The local port can
// change on every redial, and writing each change requeues the node without
// backoff. Other message changes still update the condition. The full error
// remains available in the operator log.
func shouldSkipConditionUpdate(conditions []metav1.Condition, conditionType string, status metav1.ConditionStatus, reason, message string, observedGeneration int64) bool {
	existing := meta.FindStatusCondition(conditions, conditionType)
	return existing != nil &&
		existing.Status == status &&
		existing.Reason == reason &&
		existing.ObservedGeneration == observedGeneration &&
		localAddr.ReplaceAllString(existing.Message, "") == localAddr.ReplaceAllString(message, "")
}

// setCondition sets a condition on the node's status. It writes nothing when
// the condition is unchanged apart from the local address in a network error
// (see shouldSkipConditionUpdate). The skip check runs on the node read from
// first (see patchStatus).
func (r *ValkeyNodeReconciler) setCondition(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, first client.Reader, conditionType string, status metav1.ConditionStatus, reason, message string) error {
	_, err := r.patchStatus(ctx, node, first, func(current *valkeyiov1alpha1.ValkeyNode) bool {
		if shouldSkipConditionUpdate(current.Status.Conditions, conditionType, status, reason, message, current.Generation) {
			return false
		}
		return meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
			Type:               conditionType,
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: current.Generation,
		})
	})
	return err
}

// removeCondition removes a condition from the node's status. It writes
// nothing when the condition is already absent.
func (r *ValkeyNodeReconciler) removeCondition(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, conditionType string) error {
	_, err := r.patchStatus(ctx, node, r.Client, func(current *valkeyiov1alpha1.ValkeyNode) bool {
		return meta.RemoveStatusCondition(&current.Status.Conditions, conditionType)
	})
	return err
}

// setLiveConfigFailed sets LiveConfigApplied=False and leaves
// status.appliedLiveConfig as it was. True is set only by setLiveConfigApplied,
// which writes the values with it.
func (r *ValkeyNodeReconciler) setLiveConfigFailed(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, reason, message string) error {
	if err := r.setCondition(ctx, node, r.Client, valkeyiov1alpha1.ValkeyNodeConditionLiveConfigApplied, metav1.ConditionFalse, reason, message); err != nil {
		return fmt.Errorf("patch LiveConfigApplied condition: %w", err)
	}
	return nil
}

// liveApplyFailure is the reason and message for a failed live config or ACL
// apply: AuthenticationFailed, naming the password Secret, when the node
// rejected the operator's password, and ApplyFailed otherwise.
func liveApplyFailure(node *valkeyiov1alpha1.ValkeyNode, err error) (string, string) {
	if valkey.IsWrongPass(err) {
		return valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed,
			fmt.Sprintf("%v (the node rejects the %s password in Secret %s)", err, operatorUser, getSystemPasswordSecretName(node.Labels[LabelCluster]))
	}
	return valkeyiov1alpha1.ValkeyNodeReasonApplyFailed, err.Error()
}

// authRetryInterval is how often a node, or a cluster with a node, that
// rejects the operator's password is retried.
const authRetryInterval = 10 * time.Second

// liveApplyResult is the reconcile result for a failed live apply. A rejected
// password retries on a fixed interval: the fix is often a manual ACL LOAD,
// which no watch sees, and the cluster waits on this node's condition.
// Anything else returns err for the usual backoff.
func liveApplyResult(reason string, err error) (ctrl.Result, error) {
	if reason == valkeyiov1alpha1.ValkeyNodeReasonAuthenticationFailed {
		return ctrl.Result{RequeueAfter: authRetryInterval}, nil
	}
	return ctrl.Result{}, err
}

// setACLCondition sets the ACLApplied condition, reporting whether the ACL the
// cluster controller wrote to the mounted Secret is loaded on the server.
func (r *ValkeyNodeReconciler) setACLCondition(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, status metav1.ConditionStatus, reason, message string) error {
	if err := r.setCondition(ctx, node, r.Client, valkeyiov1alpha1.ValkeyNodeConditionACLApplied, status, reason, message); err != nil {
		return fmt.Errorf("patch ACLApplied condition: %w", err)
	}
	return nil
}

// setTrustBundleCondition sets the TrustBundleApplied condition, reporting
// whether the server has reloaded the mounted trust bundle.
func (r *ValkeyNodeReconciler) setTrustBundleCondition(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, status metav1.ConditionStatus, reason, message string) error {
	if err := r.setCondition(ctx, node, r.Client, valkeyiov1alpha1.ValkeyNodeConditionTrustBundleApplied, status, reason, message); err != nil {
		return fmt.Errorf("patch TrustBundleApplied condition: %w", err)
	}
	return nil
}

// clearTrustBundleCondition removes the TrustBundleApplied condition if
// present, so a node whose trust bundle is removed stops reporting on it. It
// no-ops (no patch) when the condition is already absent.
func (r *ValkeyNodeReconciler) clearTrustBundleCondition(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) error {
	if err := r.removeCondition(ctx, node, valkeyiov1alpha1.ValkeyNodeConditionTrustBundleApplied); err != nil {
		return fmt.Errorf("patch TrustBundleApplied condition: %w", err)
	}
	return nil
}

// setLiveConfigApplied records accepted values and returns the node as written.
// It removes the condition after a successful reset of the last managed key.
func (r *ValkeyNodeReconciler) setLiveConfigApplied(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode,
	applied map[string]string) (*valkeyiov1alpha1.ValkeyNode, error) {
	entries := configEntries(applied)
	written, err := r.patchStatus(ctx, node, r.Client, func(current *valkeyiov1alpha1.ValkeyNode) bool {
		changed := false
		condition := valkeyiov1alpha1.ValkeyNodeConditionLiveConfigApplied
		if len(specLiveKeys(current.Spec.Config)) == 0 {
			changed = meta.RemoveStatusCondition(&current.Status.Conditions, condition)
		} else if !shouldSkipConditionUpdate(current.Status.Conditions, condition,
			metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonApplied, liveConfigAppliedMessage, current.Generation) {
			changed = meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
				Type:               condition,
				Status:             metav1.ConditionTrue,
				Reason:             valkeyiov1alpha1.ValkeyNodeReasonApplied,
				Message:            liveConfigAppliedMessage,
				ObservedGeneration: current.Generation,
			})
		}
		if !slices.Equal(current.Status.AppliedLiveConfig, entries) {
			current.Status.AppliedLiveConfig = entries
			changed = true
		}
		return changed
	})
	if err != nil {
		return nil, fmt.Errorf("patch LiveConfigApplied condition: %w", err)
	}
	return written, nil
}

// setReadyCondition sets the Ready condition to False on the ValkeyNode status
// so that errors from early reconcile stages (PVC, workload creation) are
// visible on the resource.
func (r *ValkeyNodeReconciler) setReadyCondition(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, reason, message string) {
	_, err := r.patchStatus(ctx, node, r.Client, func(current *valkeyiov1alpha1.ValkeyNode) bool {
		if !meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
			Type:               valkeyiov1alpha1.ValkeyNodeConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: current.Generation,
		}) {
			return false
		}
		setDeprecatedReady(&current.Status, false)
		return true
	})
	if err != nil {
		logf.FromContext(ctx).Error(err, "failed to patch ValkeyNode Ready condition")
	}
}

// reconcileNoParent reports Ready=False with reason NoParent and changes
// nothing else. Without a parent nothing sets Spec.WorkloadRevision, so the
// node would never apply a pod template change.
func (r *ValkeyNodeReconciler) reconcileNoParent(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (ctrl.Result, error) {
	var alreadyNoParent bool
	_, err := r.patchStatus(ctx, node, r.Client, func(current *valkeyiov1alpha1.ValkeyNode) bool {
		ready := meta.FindStatusCondition(current.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
		alreadyNoParent = ready != nil && ready.Status == metav1.ConditionFalse && ready.Reason == valkeyiov1alpha1.ValkeyNodeReasonNoParent
		changed := meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
			Type:   valkeyiov1alpha1.ValkeyNodeConditionReady,
			Status: metav1.ConditionFalse,
			Reason: valkeyiov1alpha1.ValkeyNodeReasonNoParent,
			Message: fmt.Sprintf("No controller ownerReference of a known kind (%s); the operator does not create or update resources for this ValkeyNode",
				strings.Join(knownParentKinds, ", ")),
			ObservedGeneration: current.Generation,
		})
		if deprecatedReady(&current.Status) || current.Status.ObservedGeneration != current.Generation {
			setDeprecatedReady(&current.Status, false)
			current.Status.ObservedGeneration = current.Generation
			changed = true
		}
		return changed
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("patch NoParent condition: %w", err)
	}
	if !alreadyNoParent {
		r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, valkeyiov1alpha1.ValkeyNodeReasonNoParent, "CheckParent",
			"ValkeyNode has no controller ownerReference of a known kind (%s); not reconciling it", strings.Join(knownParentKinds, ", "))
	}
	return ctrl.Result{}, nil
}

func (r *ValkeyNodeReconciler) ensureWorkload(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) error {
	switch node.Spec.WorkloadType {
	case valkeyiov1alpha1.WorkloadTypeStatefulSet:
		return r.ensureStatefulSet(ctx, node)
	case valkeyiov1alpha1.WorkloadTypeDeployment:
		return r.ensureDeployment(ctx, node)
	default:
		return fmt.Errorf("unsupported workload type: %q", node.Spec.WorkloadType)
	}
}

// buildPodTemplateAnnotations returns the annotations stamped on the pod
// template, and therefore the ones that feed the WorkloadRevision roll hash:
// the user's spec.podMetadata.annotations. The pinned config revision reaches
// the template through the config volume's items, so a new one rolls the pod.
// The ACL is deliberately absent. ACL edits are applied to the running
// server live by the ValkeyNode reconciler (see applyLiveACL), so they must
// not enter the WorkloadRevision and roll the pods.
func buildPodTemplateAnnotations(node *valkeyiov1alpha1.ValkeyNode) map[string]string {
	if node.Spec.PodMetadata != nil {
		return withUserMetadata(node.Spec.PodMetadata.Annotations, nil)
	}
	return nil
}

// checkPodTemplate returns a readyError with reason InvalidPodTemplate when a
// container probe of tmpl has no handler or more than one, and emits a
// warning event unless the node already reports the same problem. Such a
// template is never written: the API server refuses it in a Deployment, and
// in a StatefulSet from Kubernetes 1.34, while earlier releases accept the
// StatefulSet, whose roll then deletes the pod and cannot create its
// replacement.
func (r *ValkeyNodeReconciler) checkPodTemplate(node *valkeyiov1alpha1.ValkeyNode, tmpl *corev1.PodTemplateSpec) error {
	problems := probeHandlerProblems(tmpl.Spec.Containers)
	if len(problems) == 0 {
		return nil
	}
	held := &readyError{reason: valkeyiov1alpha1.ValkeyNodeReasonInvalidPodTemplate, err: errors.New(strings.Join(problems, "; "))}
	if ready := meta.FindStatusCondition(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady); ready == nil ||
		ready.Reason != held.reason || ready.Message != held.Error() {
		r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, held.reason, "CheckPodTemplate", "Pod template not applied: %v", held)
	}
	return held
}

// ensureStatefulSet creates or updates the StatefulSet for the ValkeyNode.
func (r *ValkeyNodeReconciler) ensureStatefulSet(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) error {
	log := logf.FromContext(ctx)
	desired, err := buildValkeyNodeStatefulSet(node)
	if err != nil {
		return err
	}
	if err := r.checkPodTemplate(node, &desired.Spec.Template); err != nil {
		return err
	}
	desired.Spec.Template.Annotations = buildPodTemplateAnnotations(node)

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      desired.Name,
			Namespace: desired.Namespace,
		},
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(sts), sts); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		// After a failed serviceName recreate the STS is gone but the pod remains.
		// Do not Create full desired (that skips WorkloadRevision). Requeue instead.
		pod, err := r.getPod(ctx, node)
		if err != nil {
			return err
		}
		desiredHash := podTemplateRollHash(desired.Spec.Template)
		if refuseDesiredSTSCreate(node, pod, desiredHash) {
			log.Info("StatefulSet missing while pod exists; requeue without applying unauthorized template",
				"name", desired.Name, "desiredHash", desiredHash, "specRevision", node.Spec.WorkloadRevision)
			return errTransientRequeue
		}
		sts = desired.DeepCopy()
		if err := controllerutil.SetControllerReference(node, sts, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, sts); err != nil {
			return err
		}
		log.V(1).Info("created StatefulSet", "name", sts.Name)
		return r.clearWorkloadRollPending(ctx, node)
	}

	desiredHash := podTemplateRollHash(desired.Spec.Template)

	// serviceName is immutable, so changing it means an orphan delete and a
	// recreate that adopts the pod. When the template also rolls, wait for
	// WorkloadRevision first: once the old STS is gone, refuseDesiredSTSCreate
	// blocks an unauthorised create and the STS stays missing, so the cluster
	// controller cannot see the pending roll to fail over before it.
	if sts.Spec.ServiceName != desired.Spec.ServiceName {
		if podTemplateWouldRoll(sts.Spec.Template, desired.Spec.Template) {
			allowed, err := r.gateRollingWorkloadUpdate(ctx, node, desiredHash)
			if err != nil {
				return err
			}
			if !allowed {
				log.V(1).Info("deferring StatefulSet serviceName change until Spec.WorkloadRevision matches",
					"name", sts.Name, "desiredHash", desiredHash, "specRevision", node.Spec.WorkloadRevision)
				return nil
			}
		}
		recreated, err := r.orphanAndRecreateStatefulSet(ctx, node, sts, desired)
		if err != nil {
			return err
		}
		sts = recreated
	}
	// Heal drift whenever the observed template differs from desired; do not
	// skip on a stale last-applied annotation (that can hide real STS edits).
	if !podTemplateWouldRoll(sts.Spec.Template, desired.Spec.Template) {
		if err := r.syncStatefulSetWithoutRoll(ctx, node, sts, desired); err != nil {
			return err
		}
		if err := r.replaceSupersededPod(ctx, node, sts); err != nil {
			return err
		}
		return r.clearWorkloadRollPending(ctx, node)
	}

	allowed, err := r.gateRollingWorkloadUpdate(ctx, node, desiredHash)
	if err != nil {
		return err
	}
	if !allowed {
		log.V(1).Info("deferring StatefulSet template update until Spec.WorkloadRevision matches",
			"name", sts.Name, "desiredHash", desiredHash, "specRevision", node.Spec.WorkloadRevision)
		return nil
	}

	sts.Labels = desired.Labels
	sts.Spec = desired.Spec
	if err := controllerutil.SetControllerReference(node, sts, r.Scheme); err != nil {
		return err
	}
	if err := r.Update(ctx, sts); err != nil {
		return err
	}
	log.Info("updated StatefulSet pod template", "name", sts.Name, "desiredHash", desiredHash)
	r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "WorkloadRollApplied", "ApplyWorkloadRoll",
		"Applied pod template update (hash %s)", desiredHash)
	return r.clearWorkloadRollPending(ctx, node)
}

func (r *ValkeyNodeReconciler) orphanAndRecreateStatefulSet(
	ctx context.Context,
	node *valkeyiov1alpha1.ValkeyNode,
	observed, desired *appsv1.StatefulSet,
) (*appsv1.StatefulSet, error) {
	log := logf.FromContext(ctx)
	from, to := observed.Spec.ServiceName, desired.Spec.ServiceName
	log.Info("StatefulSet serviceName changed; orphan-recreating STS",
		"name", observed.Name, "from", from, "to", to)
	recreated := statefulSetAfterServiceNameChange(desired, observed)
	if err := controllerutil.SetControllerReference(node, recreated, r.Scheme); err != nil {
		return nil, err
	}
	policy := metav1.DeletePropagationOrphan
	if err := r.Delete(ctx, observed, &client.DeleteOptions{PropagationPolicy: &policy}); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
	}
	if err := r.Create(ctx, recreated); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		// Create raced with delete. Read uncached; if the name is free, Create
		// the observed-template STS already built. Do not Create full desired.
		existing := &appsv1.StatefulSet{}
		reader := client.Reader(r.Client)
		if r.APIReader != nil {
			reader = r.APIReader
		}
		getErr := reader.Get(ctx, client.ObjectKeyFromObject(recreated), existing)
		if apierrors.IsNotFound(getErr) {
			if err := r.Create(ctx, recreated); err != nil {
				if apierrors.IsAlreadyExists(err) {
					return nil, errTransientRequeue
				}
				return nil, err
			}
		} else if getErr != nil {
			return nil, getErr
		} else if existing.Spec.ServiceName != to {
			return nil, errTransientRequeue
		} else {
			recreated = existing
		}
	}
	r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "StatefulSetServiceNameChange", "EnsureStatefulSet",
		"Recreated StatefulSet %s (orphan) to change serviceName from %q to %q",
		observed.Name, from, to)
	return recreated, nil
}

// ensureDeployment creates or updates the Deployment for the ValkeyNode.
func (r *ValkeyNodeReconciler) ensureDeployment(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) error {
	log := logf.FromContext(ctx)
	desired, err := buildValkeyNodeDeployment(node)
	if err != nil {
		return err
	}
	if err := r.checkPodTemplate(node, &desired.Spec.Template); err != nil {
		return err
	}
	desired.Spec.Template.Annotations = buildPodTemplateAnnotations(node)

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      desired.Name,
			Namespace: desired.Namespace,
		},
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		dep = desired.DeepCopy()
		if err := controllerutil.SetControllerReference(node, dep, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, dep); err != nil {
			return err
		}
		log.V(1).Info("created Deployment", "name", dep.Name)
		return r.clearWorkloadRollPending(ctx, node)
	}

	desiredHash := podTemplateRollHash(desired.Spec.Template)
	if !podTemplateWouldRoll(dep.Spec.Template, desired.Spec.Template) {
		if err := r.syncDeploymentWithoutRoll(ctx, node, dep, desired); err != nil {
			return err
		}
		return r.clearWorkloadRollPending(ctx, node)
	}

	allowed, err := r.gateRollingWorkloadUpdate(ctx, node, desiredHash)
	if err != nil {
		return err
	}
	if !allowed {
		log.V(1).Info("deferring Deployment template update until Spec.WorkloadRevision matches",
			"name", dep.Name, "desiredHash", desiredHash, "specRevision", node.Spec.WorkloadRevision)
		return nil
	}

	dep.Labels = desired.Labels
	dep.Spec = desired.Spec
	if err := controllerutil.SetControllerReference(node, dep, r.Scheme); err != nil {
		return err
	}
	if err := r.Update(ctx, dep); err != nil {
		return err
	}
	log.Info("updated Deployment pod template", "name", dep.Name, "desiredHash", desiredHash)
	r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "WorkloadRollApplied", "ApplyWorkloadRoll",
		"Applied pod template update (hash %s)", desiredHash)
	return r.clearWorkloadRollPending(ctx, node)
}

// gateRollingWorkloadUpdate decides whether a rolling pod-template update may be
// applied. It applies only when Spec.WorkloadRevision matches the desired
// template hash, which the parent controller sets.
func (r *ValkeyNodeReconciler) gateRollingWorkloadUpdate(
	ctx context.Context,
	node *valkeyiov1alpha1.ValkeyNode,
	desiredHash string,
) (bool, error) {
	// Fresh read: cluster may have advanced Spec.WorkloadRevision after this reconcile started.
	fresh := &valkeyiov1alpha1.ValkeyNode{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(node), fresh); err != nil {
		return false, err
	}
	node.Spec = fresh.Spec
	if workloadRevisionAllows(fresh, desiredHash) {
		return true, nil
	}
	transitioned, err := r.markWorkloadRollPending(ctx, node, desiredHash)
	if err != nil {
		return false, err
	}
	if transitioned {
		r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "WorkloadRollDeferred", "GateWorkloadRoll",
			"Deferred pod template update (hash %s); waiting for Spec.WorkloadRevision", desiredHash)
	}
	return false, nil
}

// markWorkloadRollPending sets WorkloadRollPending=True. Returns true when newly transitioned.
func (r *ValkeyNodeReconciler) markWorkloadRollPending(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, desiredHash string) (bool, error) {
	var alreadyPending, changed bool
	_, err := r.patchStatus(ctx, node, r.Client, func(current *valkeyiov1alpha1.ValkeyNode) bool {
		alreadyPending = meta.IsStatusConditionTrue(current.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionWorkloadRollPending)
		changed = meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
			Type:               valkeyiov1alpha1.ValkeyNodeConditionWorkloadRollPending,
			Status:             metav1.ConditionTrue,
			Reason:             valkeyiov1alpha1.ValkeyNodeReasonAwaitingWorkloadRevision,
			Message:            fmt.Sprintf("desired workload template hash %s awaits Spec.WorkloadRevision (have %q)", desiredHash, current.Spec.WorkloadRevision),
			ObservedGeneration: current.Generation,
		})
		return changed
	})
	if err != nil {
		return false, fmt.Errorf("patch WorkloadRollPending condition: %w", err)
	}
	return !alreadyPending && changed, nil
}

func (r *ValkeyNodeReconciler) clearWorkloadRollPending(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) error {
	_, err := r.patchStatus(ctx, node, r.Client, func(current *valkeyiov1alpha1.ValkeyNode) bool {
		return meta.RemoveStatusCondition(&current.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionWorkloadRollPending)
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("clear WorkloadRollPending condition: %w", err)
	}
	return nil
}

// syncStatefulSetWithoutRoll updates labels, owner, and Spec when the pod
// template would not roll.
func (r *ValkeyNodeReconciler) syncStatefulSetWithoutRoll(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, sts *appsv1.StatefulSet, desired *appsv1.StatefulSet) error {
	before := sts.DeepCopy()
	matchServerDefaultedMaxUnavailable(&desired.Spec, &sts.Spec)
	sts.Labels = desired.Labels
	sts.Spec = desired.Spec
	if err := controllerutil.SetControllerReference(node, sts, r.Scheme); err != nil {
		return err
	}
	return r.maybeUpdateWorkloadWithoutRoll(ctx, sts, before.Labels, sts.Labels, before.Spec, sts.Spec, before.OwnerReferences, sts.OwnerReferences, "StatefulSet", sts.Name)
}

// syncDeploymentWithoutRoll updates labels, owner, and Spec when the pod
// template would not roll.
func (r *ValkeyNodeReconciler) syncDeploymentWithoutRoll(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, dep *appsv1.Deployment, desired *appsv1.Deployment) error {
	before := dep.DeepCopy()
	dep.Labels = desired.Labels
	dep.Spec = desired.Spec
	if err := controllerutil.SetControllerReference(node, dep, r.Scheme); err != nil {
		return err
	}
	return r.maybeUpdateWorkloadWithoutRoll(ctx, dep, before.Labels, dep.Labels, before.Spec, dep.Spec, before.OwnerReferences, dep.OwnerReferences, "Deployment", dep.Name)
}

func (r *ValkeyNodeReconciler) maybeUpdateWorkloadWithoutRoll(
	ctx context.Context,
	obj client.Object,
	beforeLabels, afterLabels map[string]string,
	beforeSpec, afterSpec any,
	beforeOwners, afterOwners []metav1.OwnerReference,
	kind, name string,
) error {
	log := logf.FromContext(ctx)
	if equality.Semantic.DeepEqual(beforeLabels, afterLabels) &&
		equality.Semantic.DeepEqual(beforeSpec, afterSpec) &&
		equality.Semantic.DeepEqual(beforeOwners, afterOwners) {
		log.V(1).Info(kind+" already matches desired (no pod template roll)", "name", name)
		return nil
	}
	if err := r.Update(ctx, obj); err != nil {
		return err
	}
	log.V(1).Info("synced "+kind+" without pod template roll", "name", name)
	return nil
}

// workloadErrorReason is the Ready reason for a failed workload write.
func workloadErrorReason(workloadType valkeyiov1alpha1.WorkloadType) string {
	switch workloadType {
	case valkeyiov1alpha1.WorkloadTypeStatefulSet:
		return "StatefulSetError"
	case valkeyiov1alpha1.WorkloadTypeDeployment:
		return "DeploymentError"
	}
	return "WorkloadError"
}

// readyError holds Ready at False with its reason while the pod may still
// serve.
type readyError struct {
	reason string
	err    error
}

func (e *readyError) Error() string { return e.err.Error() }
func (e *readyError) Unwrap() error { return e.err }

// result ends the reconcile after the status write. A config revision
// mismatch or an invalid pod template waits for the parent; any other error
// retries with backoff.
func (e *readyError) result() (ctrl.Result, error) {
	switch e.reason {
	case valkeyiov1alpha1.ValkeyNodeReasonConfigRevisionMismatch, valkeyiov1alpha1.ValkeyNodeReasonInvalidPodTemplate:
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	return ctrl.Result{}, e.err
}

// updateStatus updates the ValkeyNode status based on workload and Pod state.
// A non-nil notReady holds Ready at False. A readyError reports its own
// reason; any other error is a Service error.
func (r *ValkeyNodeReconciler) updateStatus(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, notReady error) (roleResolveFailed bool, err error) {
	log := logf.FromContext(ctx)

	// Read the PVC, pod, rollout and role once. patchStatus may apply the
	// change below more than once, and only the node it reads changes between
	// attempts.
	pvc, err := r.getPersistentVolumeClaim(ctx, node)
	if err != nil {
		return false, err
	}
	pod, terminating, err := r.getPods(ctx, node)
	if err != nil {
		return false, err
	}
	// If the pod is ready, also verify the workload rollout has completed.
	// The old pod may still be running (and ready) while the StatefulSet is rolling
	// to a new spec; we must not report Ready=true until the rollout is done so the
	// ValkeyCluster controller waits before advancing to the next node.
	ready := pod != nil && podContainersReady(pod)
	rolledOut := ready
	if ready {
		rolled, err := r.isWorkloadRolledOut(ctx, node, pod)
		if err != nil {
			return false, err
		}
		rolledOut = rolled
	}
	role := ""
	readID := ""
	volumeUID := dataVolumeUID(node, pvc, pod)
	// Without persistence the pod is the volume. A pod not found may still be
	// running where getPod no longer selects it, so the recorded ID is kept
	// until a pod with another UID shows the volume was replaced.
	volumeUnknown := node.Spec.Persistence == nil && pod == nil
	if ready {
		target := node.DeepCopy()
		target.Status.PodName = pod.Name
		target.Status.PodIP = pod.Status.PodIP
		role, readID = r.resolveRole(ctx, target)
		// Transient INFO failure on a ready pod: the last-known role is kept
		// below rather than blanking a healthy node, and a short requeue
		// retries sooner than the backstop.
		roleResolveFailed = role == ""
	}

	var changed bool
	written, err := r.patchStatus(ctx, node, r.Client, func(current *valkeyiov1alpha1.ValkeyNode) bool {
		before := current.Status.DeepCopy()

		// Always stamp the observed generation so ValkeyCluster can detect
		// whether the controller has processed the latest spec. It is the
		// generation of the spec this reconcile acted on and observed the pod
		// for, not of the node patchStatus reads: a spec changed since then is
		// not processed yet, and its own reconcile stamps it.
		current.Status.ObservedGeneration = node.Generation

		// Read the recorded values before overwriting them: the ID is kept
		// only while the volume is the one it was recorded against.
		if !volumeUnknown {
			current.Status.ClusterNodeID = nextClusterNodeID(
				current.Status.ClusterNodeID, current.Status.DataVolumeUID, volumeUID, readID)
			current.Status.DataVolumeUID = volumeUID
		}

		if node.Spec.Persistence != nil {
			pvcStatus, pvcReason, pvcMessage := pvcStatusCondition(pvc)
			meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
				Type:               valkeyiov1alpha1.ValkeyNodeConditionPersistentVolumeClaimReady,
				Status:             pvcStatus,
				Reason:             pvcReason,
				Message:            pvcMessage,
				ObservedGeneration: node.Generation,
			})
			pvcSizeStatus, pvcSizeReason, pvcSizeMessage := pvcSizeStatusCondition(node, pvc)
			meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
				Type:               valkeyiov1alpha1.ValkeyNodeConditionPersistentVolumeClaimSizeReady,
				Status:             pvcSizeStatus,
				Reason:             pvcSizeReason,
				Message:            pvcSizeMessage,
				ObservedGeneration: node.Generation,
			})
		} else {
			meta.RemoveStatusCondition(&current.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionPersistentVolumeClaimReady)
			meta.RemoveStatusCondition(&current.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionPersistentVolumeClaimSizeReady)
		}

		current.Status.TerminatingPodIPs = terminatingPodIPs(terminating)

		readyStatus := metav1.ConditionFalse
		readyReason := valkeyiov1alpha1.ValkeyNodeReasonPodNotReady
		readyMessage := "Pod does not exist yet"
		if pod == nil {
			current.Status.PodName = ""
			current.Status.PodIP = ""
			current.Status.Role = ""
			if node.Spec.Persistence != nil {
				_, readyReason, readyMessage = pvcStatusCondition(pvc)
			}
		} else {
			current.Status.PodName = pod.Name
			current.Status.PodIP = pod.Status.PodIP

			// Role follows the pod, not the rollout: a pod that is serving has a
			// resolvable role even while its workload rolls, and blanking it there
			// would drop a serving primary from role-based selection for the whole roll.
			// Only an unready pod (nothing to ask) clears it.
			if !ready {
				current.Status.Role = ""
			} else if role != "" {
				current.Status.Role = role
			}

			if ready && rolledOut {
				readyStatus = metav1.ConditionTrue
				readyReason = valkeyiov1alpha1.ValkeyNodeReasonPodRunning
				readyMessage = "Pod is running and ready"
			} else {
				readyMessage = "Pod is not ready"
				if node.Spec.Persistence != nil {
					if pvcStatus, pvcReason, pvcMessage := pvcStatusCondition(pvc); pvcStatus != metav1.ConditionTrue {
						readyReason = pvcReason
						readyMessage = pvcMessage
					}
				}
			}
		}
		// One Ready write. A readyError replaces the pod reason. ServiceError
		// replaces it only when the pod would otherwise be ready. Writing True
		// and then False would change LastTransitionTime on every reconcile.
		if notReady != nil {
			if re, ok := errors.AsType[*readyError](notReady); ok {
				readyStatus = metav1.ConditionFalse
				readyReason = re.reason
				readyMessage = re.Error()
			} else if readyStatus == metav1.ConditionTrue {
				readyStatus = metav1.ConditionFalse
				readyReason = valkeyiov1alpha1.ValkeyNodeReasonServiceError
				readyMessage = notReady.Error()
			}
		}
		setDeprecatedReady(&current.Status, readyStatus == metav1.ConditionTrue)
		meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
			Type:               valkeyiov1alpha1.ValkeyNodeConditionReady,
			Status:             readyStatus,
			Reason:             readyReason,
			Message:            readyMessage,
			ObservedGeneration: node.Generation,
		})

		changed = !reflect.DeepEqual(*before, current.Status)
		return changed
	})
	if err != nil {
		log.Error(err, "failed to update ValkeyNode status")
		return false, err
	}
	if changed {
		log.V(1).Info("status updated", "ready", nodeReady(written), "role", written.Status.Role)
	} else {
		log.V(2).Info("status unchanged, skipping update")
	}

	return roleResolveFailed, nil
}

// isWorkloadRolledOut returns true if the workload (StatefulSet or Deployment)
// has rolled out to the current spec and the pod it runs is up. The cached pod
// the caller holds is not sufficient: the old pod may still be running while
// the StatefulSet/Deployment is rolling to a new spec, and the cache can lag
// behind the direct reads here.
//
// The check uses three gates for StatefulSets:
//  1. status.observedGeneration >= metadata.generation — the STS controller has
//     processed the latest spec (and computed the new updateRevision).
//  2. every replica is on updateRevision (the rolling update has replaced the
//     pod, including after an orphan recreate).
//  3. a direct read finds the pod on updateRevision, not terminating, with its
//     containers ready.
//
// ReadyReplicas and currentRevision are not used: they follow Pod Ready, which
// waits on initialSyncGate, and the cluster controller sets that gate only
// after this node is attached.
func (r *ValkeyNodeReconciler) isWorkloadRolledOut(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, pod *corev1.Pod) (bool, error) {
	if pod == nil {
		return false, nil
	}
	// Use APIReader (direct API server read) when available so we always see the
	// latest metadata.generation, bypassing the informer cache. Without this, the
	// same reconcile that patches the STS spec would read a stale cached object
	// where ObservedGeneration == Generation (both old) and
	// currentRevision == updateRevision (both old), causing isWorkloadRolledOut
	// to incorrectly return true before the STS controller has processed the change.
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}

	switch node.Spec.WorkloadType {
	case valkeyiov1alpha1.WorkloadTypeStatefulSet:
		sts := &appsv1.StatefulSet{}
		if err := reader.Get(ctx, client.ObjectKey{Name: valkeyNodeResourceName(node), Namespace: node.Namespace}, sts); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		// Gate 1: STS controller hasn't processed the latest spec change yet.
		if sts.Status.ObservedGeneration < sts.Generation {
			return false, nil
		}
		// Gate 2: rolling update not yet complete. UpdatedReplicas counts only
		// pods on updateRevision, so it also catches an orphan recreate, where a
		// new StatefulSet starts with currentRevision == updateRevision while
		// the adopted pod still runs the old template.
		replicas := int32(1)
		if sts.Spec.Replicas != nil {
			replicas = *sts.Spec.Replicas
		}
		if sts.Status.UpdatedReplicas < replicas {
			return false, nil
		}
		ready, err := containersReadyPod(ctx, reader, pod)
		if err != nil || ready == nil {
			return false, err
		}
		return ready.Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.UpdateRevision, nil
	case valkeyiov1alpha1.WorkloadTypeDeployment:
		dep := &appsv1.Deployment{}
		if err := reader.Get(ctx, client.ObjectKey{Name: valkeyNodeResourceName(node), Namespace: node.Namespace}, dep); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if dep.Status.ObservedGeneration < dep.Generation {
			return false, nil
		}
		replicas := int32(1)
		if dep.Spec.Replicas != nil {
			replicas = *dep.Spec.Replicas
		}
		if dep.Status.UpdatedReplicas < replicas {
			return false, nil
		}
		// The Recreate strategy never runs the old and new pod together, so a
		// pod that is still ready once the replicas are updated is the new one.
		ready, err := containersReadyPod(ctx, reader, pod)
		return ready != nil, err
	default:
		return false, nil
	}
}

// containersReadyPod re-reads the pod directly and returns it when it is not
// terminating and its containers are ready, or nil. It does not wait for the
// pod's Ready condition, which also covers readiness gates. A pod the cache
// still holds after it was deleted reads as not found.
func containersReadyPod(ctx context.Context, reader client.Reader, pod *corev1.Pod) (*corev1.Pod, error) {
	fresh := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(pod), fresh); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if fresh.DeletionTimestamp != nil || !podContainersReady(fresh) {
		return nil, nil
	}
	return fresh, nil
}

// getPod returns the pod the ValkeyNode runs on, or nil when there is none.
func (r *ValkeyNodeReconciler) getPod(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (*corev1.Pod, error) {
	pod, _, err := r.getPods(ctx, node)
	return pod, err
}

// getPods lists the pods that carry the node's labels and sorts them out.
// current is the pod the node runs on: the newest pod that is neither being
// deleted nor finished, or the newest pod if none qualifies. terminating are the
// other pods that are being deleted and still answer, newest first. A
// Deployment creates the replacement before the old pod is gone, so for the
// length of the old pod's termination both exist, and the old one keeps
// serving, with the shard's slots if it is the primary. A replacement
// deleted in its turn adds a pod to the list rather than displacing the old
// one. current is nil when there is no pod.
func (r *ValkeyNodeReconciler) getPods(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (current *corev1.Pod, terminating []corev1.Pod, err error) {
	podList := &corev1.PodList{}
	if err := r.List(ctx, podList,
		client.InNamespace(node.Namespace),
		client.MatchingLabels(valkeyNodeLabels(node))); err != nil {
		return nil, nil, fmt.Errorf("listing pods for ValkeyNode %s: %w", node.Name, err)
	}
	current, terminating = pickPods(podList.Items, time.Now())
	return current, terminating, nil
}

// terminatingPodSlack is how long past its deletion deadline a terminating pod
// still counts. The kubelet kills the containers at that deadline, so a pod
// object that outlives it by more belongs to a kubelet that no longer acts on
// it. The backstop requeue applies the cutoff once it passes.
const terminatingPodSlack = 30 * time.Second

// terminatingPodServing reports whether a terminating pod should still be
// treated as serving traffic at time now.
func terminatingPodServing(p *corev1.Pod, now time.Time) bool {
	if p.DeletionTimestamp.IsZero() {
		return false
	}
	return serverContainerReady(p) && !markedNotReadyByNode(p) && !now.After(p.DeletionTimestamp.Add(terminatingPodSlack))
}

// pickPods implements getPods on a listed set of pods at time now.
func pickPods(pods []corev1.Pod, now time.Time) (current *corev1.Pod, terminating []corev1.Pod) {
	// Newest first, by name within the same second, so the choice is stable
	// across reconciles whatever order the list came in.
	slices.SortFunc(pods, func(a, b corev1.Pod) int {
		if c := b.CreationTimestamp.Compare(a.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(b.Name, a.Name)
	})
	for i := range pods {
		if pods[i].DeletionTimestamp.IsZero() && !podFinished(&pods[i]) {
			current = &pods[i]
			break
		}
	}
	if current == nil && len(pods) > 0 {
		current = &pods[0]
	}
	// A terminating pod counts only while its server still answers. The
	// kubelet keeps running the readiness probe of the server container
	// through its preStop and the shutdown wait, and PING answers through
	// both. The pod's own Ready condition is no use for that: a sidecar
	// without a preStop, the exporter by default, exits at once and takes it
	// to False. A pod whose kubelet is gone is the other case. The node
	// lifecycle controller marks the pods of a node that stopped heartbeating
	// not Ready long before the taint eviction deletes them, and such a pod
	// then stays Terminating with its old IP and stale container statuses
	// until the Node object is gone, which can take hours, so the kubelet's
	// own view cannot be trusted any more. Without these checks every
	// reconcile would wait out a dial timeout on that IP for as long. The
	// reverse case, a probe that fails while the old primary still owns its
	// slots, falls back to the behaviour without this list: the replacements
	// wait on the primary instead of being attached to it.
	for i := range pods {
		p := &pods[i]
		if p == current || p.Status.PodIP == "" || !terminatingPodServing(p, now) {
			continue
		}
		terminating = append(terminating, *p)
	}
	return current, terminating
}

// terminatingPodIPs returns the IPs of the pods in the order given, nil for
// none, so that a status without terminating pods compares equal to the one
// read back from the API, where the empty field is omitted.
func terminatingPodIPs(pods []corev1.Pod) []string {
	if len(pods) == 0 {
		return nil
	}
	ips := make([]string, 0, len(pods))
	for i := range pods {
		ips = append(ips, pods[i].Status.PodIP)
	}
	return ips
}

// podSupersededAndStuck reports whether a pod can no longer be replaced by its
// own StatefulSet, so the operator has to delete it for the rollout to finish.
//
// Node StatefulSets use OrderedReady pod management, and under that policy the
// StatefulSet controller performs no update work until the existing pod is
// Running and Ready. A pod that never becomes Ready is therefore the one thing
// blocking its own replacement: correcting the spec updates the template and
// the revision, and the pod stays on the superseded one indefinitely.
//
// Both halves of the check matter. A pod crash-looping on the revision the
// StatefulSet still wants is left alone, because recreating it yields the same
// pod and the same crash, which would turn a visible configuration error into
// an endless restart loop.
func podSupersededAndStuck(pod *corev1.Pod, sts *appsv1.StatefulSet) bool {
	if pod == nil || sts == nil || pod.DeletionTimestamp != nil {
		return false
	}
	// getPod selects on labels alone, so confirm the StatefulSet being
	// reconciled actually controls this pod before considering it for
	// deletion. A pod that merely carries the same labels is not ours.
	if !podControlledBy(pod, sts) {
		return false
	}
	// Before the StatefulSet controller has observed the template there is no
	// revision to be superseded by, and a pod it has not yet stamped cannot be
	// judged against one. A status behind the spec is the same problem one step
	// later: the controller writes ObservedGeneration and UpdateRevision in a
	// single status update, and applies it only after it has already mutated
	// pods, so a stale status names the previous revision while the pod may
	// already carry the new one. Deleting on that pairing would remove the
	// replacement the controller just created.
	if sts.Status.ObservedGeneration < sts.Generation || sts.Status.UpdateRevision == "" {
		return false
	}
	podRevision := pod.Labels[appsv1.StatefulSetRevisionLabel]
	if podRevision == "" || podRevision == sts.Status.UpdateRevision {
		return false
	}
	return !podReady(pod)
}

// nodeInfo returns the persistence and replication sections of the node's INFO,
// the two that syncInProgress reads, or an error when the pod cannot be reached.
// Tests inject nodeInfoFunc to bypass the Valkey connection.
func (r *ValkeyNodeReconciler) nodeInfo(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (string, error) {
	if r.nodeInfoFunc != nil {
		return r.nodeInfoFunc(ctx, node)
	}
	c, err := r.ValkeyClients.ForNode(ctx, node)
	if err != nil {
		return "", err
	}
	return c.Do(ctx, c.B().Info().Section("persistence", "replication").Build()).ToString()
}

// syncInProgress reports whether INFO shows the server still loading a dataset:
// loading:1 while an RDB is read into memory, master_sync_in_progress:1 while a
// replica is receiving one from its primary. Both are states a pod leaves on
// its own once the transfer completes.
func syncInProgress(info string) bool {
	for line := range strings.SplitSeq(info, "\n") {
		switch strings.TrimSpace(line) {
		case "loading:1", "master_sync_in_progress:1":
			return true
		}
	}
	return false
}

// serverContainerReady reports whether the kubelet has the pod's server
// container passing its readiness probe. A missing status counts as not
// ready.
func serverContainerReady(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == serverContainerName {
			return cs.Ready
		}
	}
	return false
}

// podReasonReadinessGatesNotReady is the reason the kubelet gives a pod that
// is not Ready only because a readiness gate is not satisfied.
const podReasonReadinessGatesNotReady = "ReadinessGatesNotReady"

// markedNotReadyByNode reports whether the pod's Ready condition was set to
// False by someone other than its kubelet. The node lifecycle controller does
// that for the pods of a node that stopped heartbeating: it flips Ready alone
// and leaves the kubelet's ContainersReady condition and container statuses
// as they were. The kubelet sets Ready to False only together with
// ContainersReady, or for a readiness gate.
func markedNotReadyByNode(pod *corev1.Pod) bool {
	var ready, containersReady *corev1.PodCondition
	for i := range pod.Status.Conditions {
		switch pod.Status.Conditions[i].Type {
		case corev1.PodReady:
			ready = &pod.Status.Conditions[i]
		case corev1.ContainersReady:
			containersReady = &pod.Status.Conditions[i]
		}
	}
	return ready != nil && ready.Status == corev1.ConditionFalse && ready.Reason != podReasonReadinessGatesNotReady &&
		containersReady != nil && containersReady.Status == corev1.ConditionTrue
}

// serverContainerRunning reports whether the kubelet has the pod's server
// container in the Running state. A missing status counts as not running.
func serverContainerRunning(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == serverContainerName {
			return cs.State.Running != nil
		}
	}
	return false
}

// podControlledBy reports whether the StatefulSet is the pod's controller.
func podControlledBy(pod *corev1.Pod, sts *appsv1.StatefulSet) bool {
	for _, ref := range pod.OwnerReferences {
		if ref.Controller != nil && *ref.Controller &&
			ref.Kind == "StatefulSet" && ref.Name == sts.Name && ref.UID == sts.UID {
			return true
		}
	}
	return false
}

// replaceSupersededPod deletes the node's pod when its StatefulSet cannot do it.
func (r *ValkeyNodeReconciler) replaceSupersededPod(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode, sts *appsv1.StatefulSet) error {
	pod, err := r.getPod(ctx, node)
	if err != nil || pod == nil {
		return err
	}
	if !podSupersededAndStuck(pod, sts) {
		return nil
	}
	// A pod restoring an RDB, or a replica receiving one from its primary, is
	// not Ready for as long as that takes, and it can sit on a superseded
	// revision the whole time. Deleting it would only throw the transfer away:
	// the StatefulSet rolls it as soon as it turns Ready anyway. Leave it to
	// finish.
	//
	// When INFO cannot be read the server's state is unknown, and deleting on
	// unknown would discard a restore over a dropped connection. The kubelet
	// settles it: a server container that is not running (crash-looping on a
	// bad config, or never pulled) is not loading anything and stays eligible.
	// A running container that will not answer is left alone and retried.
	//
	// nodeInfo dials node.Status.PodIP, which only updateStatus refreshes, and
	// Reconcile returns before updateStatus when this function defers. A pod
	// that came back at another IP would be probed at the stale one on every
	// retry and never replaced. So the probe goes to the pod just read.
	probe := node.DeepCopy()
	probe.Status.PodIP = pod.Status.PodIP
	info, err := r.nodeInfo(ctx, probe)
	switch {
	case err == nil && syncInProgress(info):
		logf.FromContext(ctx).V(1).Info("superseded pod is loading or syncing; deferring replacement", "pod", pod.Name)
		return errTransientRequeue
	case err != nil && serverContainerRunning(pod):
		logf.FromContext(ctx).Info("superseded pod is running but INFO failed; deferring replacement", "pod", pod.Name, "error", err.Error())
		return errTransientRequeue
	}
	podRevision := pod.Labels[appsv1.StatefulSetRevisionLabel]
	// getPod reads from the informer cache, so the decision above is made on a
	// snapshot that can already be stale. Delete addresses the pod by name, so
	// without a precondition a replacement created in that window would be the
	// one removed. A UID mismatch fails the request instead, and the next
	// reconcile judges the pod that actually exists.
	if err := r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); err != nil {
		if apierrors.IsConflict(err) {
			return nil
		}
		return client.IgnoreNotFound(err)
	}
	logf.FromContext(ctx).Info("deleted a pod its StatefulSet could not replace",
		"pod", pod.Name, "podRevision", podRevision, "updateRevision", sts.Status.UpdateRevision)
	r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "SupersededPodDeleted", "ReplaceSupersededPod",
		"Deleted pod %s: not ready and left on superseded revision %s", pod.Name, podRevision)
	return nil
}

// dataVolumeUID returns the UID of the object holding /data: the PVC with
// persistence, the pod without. It is "" when that object is nil.
func dataVolumeUID(node *valkeyiov1alpha1.ValkeyNode, pvc *corev1.PersistentVolumeClaim, pod *corev1.Pod) string {
	if node.Spec.Persistence != nil {
		if pvc == nil {
			return ""
		}
		return string(pvc.UID)
	}
	if pod == nil {
		return ""
	}
	return string(pod.UID)
}

// nextClusterNodeID returns the cluster node ID to record. Nothing is recorded
// without a known data volume, since the ID could not be tied to one. A read ID
// wins. With none, the recorded ID is kept only while the data volume is the
// one it was recorded against: a replaced or missing volume means the node
// comes back with a new ID, so the old one is dropped.
func nextClusterNodeID(recordedID, recordedVolumeUID, volumeUID, readID string) string {
	if volumeUID == "" {
		return ""
	}
	if readID != "" {
		return readID
	}
	if volumeUID == recordedVolumeUID {
		return recordedID
	}
	return ""
}

// resolveRole returns the node's observed replication role ("primary" or "replica"),
// or "" if it cannot be determined, with the node's cluster node ID ("" in
// standalone mode or when unknown). Tests inject resolveRoleFunc to bypass the
// Valkey connection (envtest has no running Valkey server).
//
// In cluster mode the role is derived from slot ownership (CLUSTER NODES), not
// from INFO replication: a just-restarted replica reports role:master for a few
// seconds before it re-establishes replication with its primary, whereas it
// never owns hash slots. A primary always owns slots. Standalone nodes (cluster
// disabled) have no slots, so they fall back to INFO replication directly.
func (r *ValkeyNodeReconciler) resolveRole(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (role, clusterNodeID string) {
	if r.resolveRoleFunc != nil {
		if r.resolveClusterNodeIDFunc != nil {
			clusterNodeID = r.resolveClusterNodeIDFunc(ctx, node)
		}
		return r.resolveRoleFunc(ctx, node), clusterNodeID
	}

	log := logf.FromContext(ctx)
	c, err := r.ValkeyClients.ForNode(ctx, node)
	if err != nil {
		log.Error(err, "failed to create valkey client")
		return "", ""
	}

	// cluster for cluster_enabled, replication for role on a standalone node.
	info, err := c.Do(ctx, c.B().Info().Section("cluster", "replication").Build()).ToString()
	if err != nil {
		log.Error(err, "failed to get info")
		return "", ""
	}

	if !parseClusterEnabled(info) {
		return parseValkeyRole(info), ""
	}

	nodes, err := c.Do(ctx, c.B().ClusterNodes().Build()).ToString()
	if err != nil {
		log.Error(err, "failed to get cluster nodes")
		return "", ""
	}
	return parseClusterNodesRole(nodes)
}

// applyTrustBundle reloads the node's trust bundle and reports the outcome as
// the TrustBundleApplied condition, which it removes from a node without a
// trust bundle. A failed reload is not returned as an error: the server
// refused the file and keeps serving with the roots it last loaded, so it asks
// for a requeue at a fixed cadence, as for a stale ACL, rather than error
// backoff, which would delay picking up a fixed bundle. The error returned is
// a failure to update the condition.
func (r *ValkeyNodeReconciler) applyTrustBundle(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (bool, error) {
	log := logf.FromContext(ctx)
	reloaded, err := r.reloadTrustBundle(ctx, node)
	switch {
	case err != nil:
		log.Error(err, "failed to reload the trust bundle")
		r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "TrustBundleReloadFailed", "ReloadTrustBundle", "Failed to reload the trust bundle: %v", err)
		return true, r.setTrustBundleCondition(ctx, node, metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonApplyFailed, err.Error())
	case reloaded:
		return false, r.setTrustBundleCondition(ctx, node, metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonApplied,
			"The mounted trust bundle is loaded")
	default:
		return false, r.clearTrustBundleCondition(ctx, node)
	}
}

// reloadTrustBundle has a node with a trust bundle re-read tls-ca-cert-file.
// The bundle Secret can change while the pod runs (a SPIFFE trust domain
// rotates its roots about daily), and the kubelet updates the mounted file in
// place, but the running server keeps
// the roots it loaded until its TLS config is set again: tls-auto-reload-interval
// was not observed to reload the CA. CONFIG SET of the unchanged path rebuilds
// the TLS context with the current file, so running this on every reconcile
// bounds how long a new root waits by the volume refresh plus the requeue.
// The reload affects new connections only. Returns (true, nil) once the bundle
// is reloaded, (false, nil) for a node without a trust bundle, which is left
// alone, and (false, err) on failure.
func (r *ValkeyNodeReconciler) reloadTrustBundle(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (bool, error) {
	if node.Spec.TLS == nil || node.Spec.TLS.Certificates.TrustBundle == nil {
		return false, nil
	}
	params := map[string]string{"tls-ca-cert-file": tlsCertMountPath + "/" + tlsSecretKeyCA}
	var firstErr error
	for _, target := range servingTargets(node) {
		c, err := r.newConfigClient(ctx, r, target)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := c.SetConfig(ctx, params); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil {
		return false, firstErr
	}
	return true, nil
}

// applyLiveConfig applies the live-settable subset of the node's desired config
// via CONFIG SET and resets previously applied keys removed from spec.config.
// It returns both desired values and resets. Keeping the defaults in status
// lets us reapply them after a restart that booted with a stale live.conf.
func (r *ValkeyNodeReconciler) applyLiveConfig(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (map[string]string, error) {
	params := liveConfigToApply(node.Spec.Config)
	for _, entry := range node.Status.AppliedLiveConfig {
		if _, stillManaged := params[entry.Name]; stillManaged {
			continue
		}
		if value, supported := liveConfigDefaults[entry.Name]; supported {
			params[entry.Name] = value
		}
	}
	if len(params) == 0 {
		return params, nil
	}

	c, err := r.newConfigClient(ctx, r, node)
	if err != nil {
		return nil, err
	}

	if err := c.SetConfig(ctx, params); err != nil {
		return nil, err
	}
	return params, nil
}

// parseClusterEnabled reports whether the node runs in cluster mode, from the
// "cluster_enabled:1" line of the INFO Cluster section.
func parseClusterEnabled(info string) bool {
	for line := range strings.SplitSeq(info, "\n") {
		if strings.TrimSpace(line) == "cluster_enabled:1" {
			return true
		}
	}
	return false
}

// parseClusterNodesRole determines a node's role from the "myself" line of
// CLUSTER NODES output by slot ownership: a node that owns at least one slot is
// the primary of its shard, otherwise it is a replica. This is reliable across a
// replica restart, where INFO replication (and the myself,master flag)
// transiently report master before replication re-establishes, but no slots are
// ever owned. Returns "" if there is no myself line.
//
// id is the myself entry's node ID, "" with no myself line.
//
// A slot-less myself,master therefore resolves to replica in two states: the
// restarting replica above, and the primary of a freshly created shard before
// CLUSTER ADDSLOTSRANGE. The second is a deliberate tradeoff — the two are
// indistinguishable from the node's own CLUSTER NODES output, and publishing a
// restarting replica as primary is the more damaging error. A new shard's
// primary is therefore reported as replica until it owns slots. This matches
// the cluster-wide view, where GetClusterState holds slot-less masters in
// PendingNodes rather than assigning them a shard primary.
//
// A master mid-reshard holding only a migration marker counts as owning slots
// (see ClusterNode.HasSlotAssignment), which is the same answer GetClusterState
// gives.
func parseClusterNodesRole(clusterNodes string) (role, id string) {
	myself := valkey.ParseClusterNodesMyself(clusterNodes)
	if myself == nil {
		return "", ""
	}
	if myself.IsPrimary() && myself.HasSlotAssignment() {
		return RolePrimary, myself.Id
	}
	return RoleReplica, myself.Id
}

// parseValkeyRole extracts the replication role from the output of INFO replication,
// mapping Valkey's internal terms ("master"/"slave") to user-friendly ones ("primary"/"replica").
func parseValkeyRole(info string) string {
	for line := range strings.SplitSeq(info, "\n") {
		line = strings.TrimSpace(line)
		if value, ok := strings.CutPrefix(line, valkeyInfoRolePrefix); ok {
			switch value {
			case RoleMaster:
				return RolePrimary
			case RoleSlave:
				return RoleReplica
			}
		}
	}
	return ""
}

// podToValkeyNode maps a Pod to a reconcile request for its owning ValkeyNode,
// reconstructing the node name from the pod's cluster/shard/node-index labels.
// Returns no request when the labels are absent or non-numeric, so non-valkey
// pods (already excluded by the managed-by cache scope) are ignored.
func (r *ValkeyNodeReconciler) podToValkeyNode(_ context.Context, obj client.Object) []ctrl.Request {
	labels := obj.GetLabels()
	cluster := labels[LabelCluster]
	shardStr := labels[LabelShardIndex]
	nodeStr := labels[LabelNodeIndex]
	if cluster == "" || shardStr == "" || nodeStr == "" {
		return nil
	}
	shardIndex, err := strconv.Atoi(shardStr)
	if err != nil {
		return nil
	}
	nodeIndex, err := strconv.Atoi(nodeStr)
	if err != nil {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{
		Name:      valkeyNodeName(cluster, shardIndex, nodeIndex),
		Namespace: obj.GetNamespace(),
	}}}
}

// podReady reports whether the pod's PodReady condition is True. That includes
// readiness gates, as the StatefulSet controller and the PodDisruptionBudget
// see it.
func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// podContainersReady reports whether the pod's ContainersReady condition is
// True. Node status reads this rather than PodReady: the cluster controller
// sets initialSyncGate only after it has attached the node, so waiting on Pod
// Ready here would wait on itself.
func podContainersReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.ContainersReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func podFinished(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

// valkeyPodPredicate admits only pod transitions that can affect a node's role
// or readiness: a PodReady or ContainersReady flip, a PodIP change, or a phase
// change. Create and delete pass through (unset predicate funcs default to
// true). Everything else — the frequent kubelet status churn — is dropped to
// avoid a reconcile storm.
func valkeyPodPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPod, ok1 := e.ObjectOld.(*corev1.Pod)
			newPod, ok2 := e.ObjectNew.(*corev1.Pod)
			if !ok1 || !ok2 {
				return false
			}
			return podReady(oldPod) != podReady(newPod) ||
				podContainersReady(oldPod) != podContainersReady(newPod) ||
				oldPod.Status.PodIP != newPod.Status.PodIP ||
				oldPod.Status.Phase != newPod.Status.Phase
		},
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ValkeyNodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.ValkeyClients == nil {
		return errors.New("ValkeyNode reconciler has no ClientProvider")
	}
	r.APIReader = mgr.GetAPIReader()
	if r.newConfigClient == nil {
		r.newConfigClient = realConfigClient
	}
	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&valkeyiov1alpha1.ValkeyNode{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Service{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&appsv1.Deployment{}).
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(r.podToValkeyNode),
			builder.WithPredicates(valkeyPodPredicate()),
		).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.aclSecretToNodes)).
		Named("valkeynode")
	if r.RoleEvents != nil {
		// The poller pushes the ValkeyNode itself, so the event maps straight to
		// its own reconcile request. Repeat events for one node while a reconcile
		// is already queued collapse into a single pass.
		ctrlBuilder = ctrlBuilder.WatchesRawSource(source.Channel(r.RoleEvents, &handler.EnqueueRequestForObject{}))
	}
	return ctrlBuilder.Complete(r)
}

// aclSecretToNodes maps a changed internal ACL Secret to reconcile requests for
// every ValkeyNode that mounts it. ACL edits no longer roll the pods, so this
// watch is what keeps the live path prompt: a Secret update enqueues the nodes,
// whose reconcile reloads the ACL into the running server (see applyLiveACL)
// instead of waiting for the periodic resync. The Secret type gate keeps the
// controller from listing nodes on every unrelated Secret event.
func (r *ValkeyNodeReconciler) aclSecretToNodes(ctx context.Context, obj client.Object) []reconcile.Request {
	secret, ok := obj.(*corev1.Secret)
	if !ok || secret.Type != AclSecretType {
		return nil
	}
	var nodes valkeyiov1alpha1.ValkeyNodeList
	if err := r.List(ctx, &nodes, client.InNamespace(secret.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range nodes.Items {
		if nodes.Items[i].Spec.UsersACLSecretName == secret.GetName() {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{
				Name:      nodes.Items[i].Name,
				Namespace: nodes.Items[i].Namespace,
			}})
		}
	}
	return reqs
}
