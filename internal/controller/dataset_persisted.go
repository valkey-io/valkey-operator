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
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// measureDatasetPersisted returns the DatasetPersisted condition of the
// server the node's pod runs, or nil when the server could not be reached
// and the condition is to be left as it is. The values CONFIG GET returns are
// the ones in effect, whatever set them: the config file, an include, the
// command line or a CONFIG SET.
func (r *ValkeyNodeReconciler) measureDatasetPersisted(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) *metav1.Condition {
	cond := &metav1.Condition{Type: valkeyiov1alpha1.ValkeyNodeConditionDatasetPersisted}
	if node.Spec.Persistence == nil {
		cond.Status = metav1.ConditionFalse
		cond.Reason = valkeyiov1alpha1.ValkeyNodeReasonNoPersistentVolume
		cond.Message = "The node has no persistent volume"
		return cond
	}
	config, err := r.persistenceConfig(ctx, node)
	if err != nil {
		if transientConnError(err) {
			logf.FromContext(ctx).V(1).Info("could not measure DatasetPersisted, retrying", "error", err.Error())
			return nil
		}
		cond.Status = metav1.ConditionUnknown
		cond.Reason = valkeyiov1alpha1.ValkeyNodeReasonMeasurementFailed
		cond.Message = fmt.Sprintf("CONFIG GET save appendonly dir: %v", err)
		return cond
	}
	cond.Status, cond.Reason, cond.Message = datasetPersistedStatus(config)
	return cond
}

// persistenceConfig reads save, appendonly and dir from the node's server.
func (r *ValkeyNodeReconciler) persistenceConfig(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (map[string]string, error) {
	if r.persistenceConfigFunc != nil {
		return r.persistenceConfigFunc(ctx, node)
	}
	c, err := r.ValkeyClients.ForNode(ctx, node)
	if err != nil {
		return nil, err
	}
	return c.Do(ctx, c.B().ConfigGet().Parameter("save", "appendonly", "dir").Build()).AsStrMap()
}

// datasetPersistedStatus maps the save, appendonly and dir values a server
// reports to DatasetPersisted: True when RDB snapshots or AOF are on and dir is
// on the data volume.
func datasetPersistedStatus(config map[string]string) (metav1.ConditionStatus, string, string) {
	save, appendonly, dir := config["save"], config["appendonly"], config["dir"]
	settings := fmt.Sprintf("save %q, appendonly %q, dir %q", save, appendonly, dir)

	snapshotsOn := strings.TrimSpace(save) != ""
	aofOn := appendonly == "yes"
	if !snapshotsOn && !aofOn {
		return metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonPersistenceDisabled,
			"RDB snapshots and AOF are both off (" + settings + ")"
	}

	dir = path.Clean(dir)
	onDataVolume := dir == dataMountPath || strings.HasPrefix(dir, dataMountPath+"/")
	if !onDataVolume {
		return metav1.ConditionFalse, valkeyiov1alpha1.ValkeyNodeReasonPersistenceDisabled,
			"The dataset is written outside the data volume " + dataMountPath + " (" + settings + ")"
	}
	return metav1.ConditionTrue, valkeyiov1alpha1.ValkeyNodeReasonPersistenceEnabled,
		"The dataset is persisted to the data volume (" + settings + ")"
}

// transientConnError reports whether err is a refused, timed out or closed
// connection: a server that is restarting or briefly out of reach, which a
// later pass measures. Any other error is one the server or the operator's
// credentials return every time.
func transientConnError(err error) bool {
	refused := errors.Is(err, syscall.ECONNREFUSED)
	closed := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)

	var netErr net.Error
	timedOut := errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout())

	return refused || closed || timedOut
}

// forgetDatasetPersisted removes DatasetPersisted before a new pod template is
// written to the workload, so that the condition, when present, was measured
// on a pod of the template the workload runs. The node is read from the API
// server, since the cache may not hold a condition written by an earlier pass
// yet. On error the template is not written.
func (r *ValkeyNodeReconciler) forgetDatasetPersisted(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) error {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	_, err := r.patchStatus(ctx, node, reader, func(current *valkeyiov1alpha1.ValkeyNode) bool {
		return meta.RemoveStatusCondition(&current.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionDatasetPersisted)
	})
	return err
}

// newTakeoverVerdict returns, for one reconcile pass, a function that reports
// whether promoting the replica of a dead primary with TAKEOVER needs approval
// (the forceTakeoverAnnotation). The verdict is fixed per primary ID for the
// pass. No approval is needed, and the takeover runs
// on its own, when the primary cannot come back with a dataset the takeover
// would discard:
//  1. the cluster has no persistence;
//  2. the ValkeyNode that records the primary's ID reports DatasetPersisted
//     False. True, Unknown or no condition needs approval;
//  3. no ValkeyNode records the ID, as after its ValkeyNode was deleted, and
//     neither the primary's PVC nor a ValkeyNode it may be can hold its
//     dataset: reclaimPolicy is Delete, every ValkeyNode that records no ID
//     yet reports DatasetPersisted False, and every PVC of the cluster belongs
//     to a ValkeyNode. A failed PVC list needs approval.
func (r *ValkeyClusterReconciler) newTakeoverVerdict(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, nodes *valkeyiov1alpha1.ValkeyNodeList) func(primaryID string) (needsApproval bool) {
	// Step 3 lists PVCs and does not depend on the ID, so it runs at most once a pass.
	unrecordedNeedsApproval := sync.OnceValue(func() bool {
		return r.unrecordedPrimaryNeedsApproval(ctx, cluster, nodes)
	})

	decide := func(primaryID string) bool {
		// Step 1.
		if cluster.Spec.Persistence == nil {
			return false
		}

		// Step 2.
		for i := range nodes.Items {
			node := &nodes.Items[i]
			if node.Status.ClusterNodeID == primaryID {
				notPersisted := meta.IsStatusConditionFalse(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionDatasetPersisted)
				return !notPersisted
			}
		}

		// Step 3.
		return unrecordedNeedsApproval()
	}

	// The first verdict for an ID holds for the rest of the pass, so every step
	// that consults it decides alike even if the node list changes meanwhile.
	verdicts := map[string]bool{}
	return func(primaryID string) bool {
		if needsApproval, decided := verdicts[primaryID]; decided {
			return needsApproval
		}
		needsApproval := decide(primaryID)
		verdicts[primaryID] = needsApproval
		return needsApproval
	}
}

// unrecordedPrimaryNeedsApproval is step 3 of newTakeoverVerdict.
func (r *ValkeyClusterReconciler) unrecordedPrimaryNeedsApproval(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, nodes *valkeyiov1alpha1.ValkeyNodeList) bool {
	if ptr.Deref(cluster.Spec.Persistence.ReclaimPolicy, "") != valkeyiov1alpha1.PersistenceReclaimPolicyDelete {
		return true
	}
	// A node that has not recorded its ID yet may be the dead primary.
	pvcOwned := map[string]bool{}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		mayBeThePrimary := node.Status.ClusterNodeID == ""
		notPersisted := meta.IsStatusConditionFalse(node.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionDatasetPersisted)
		if mayBeThePrimary && !notPersisted {
			return true
		}
		pvcOwned[valkeyNodePVCName(node)] = true
	}

	// A PVC no ValkeyNode owns was retained when its node was deleted, and may hold the dead primary's dataset.
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := r.uncachedReader().List(ctx, pvcs, client.InNamespace(cluster.Namespace), client.MatchingLabels{LabelCluster: cluster.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list PVCs; a dead primary no ValkeyNode records needs approval to be taken over")
		return true
	}
	for _, pvc := range pvcs.Items {
		if !pvcOwned[pvc.Name] {
			return true
		}
	}
	return false
}
