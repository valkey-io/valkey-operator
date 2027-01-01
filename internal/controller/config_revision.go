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
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// setDesiredConfigRevision sets desired.Spec.ConfigRevision. current is the
// existing node, nil when the node is new, and observedRev is the revision
// its observed workload template references. A new node, a node without a
// workload, or an observed revision whose key is gone from the node's
// ConfigMap gets the desired revision.
func (r *ValkeyClusterReconciler) setDesiredConfigRevision(ctx context.Context,
	desired, current *valkeyiov1alpha1.ValkeyNode, observedRev string) error {
	if err := validateConfigLines(desired.Spec.Config); err != nil {
		return err
	}
	pinned := renderPinnedConfig(desired)
	desiredRev := pinnedConfigRevision(pinned)
	desired.Spec.ConfigRevision = desiredRev
	if current == nil || observedRev == "" || observedRev == desiredRev {
		return nil
	}
	observedData, found, err := r.observedRevisionContent(ctx, current, observedRev)
	if err != nil {
		return fmt.Errorf("read config revision %s for %s: %w", observedRev, current.Name, err)
	}
	if !found {
		return nil
	}
	desired.Spec.ConfigRevision = pinnedConfigRef(pinned, specLiveKeys(desired.Spec.Config), observedRev, observedData,
		appliedLiveConfigMap(current.Status.AppliedLiveConfig), liveConfigAllowlist)
	return nil
}

// observedRevisionContent returns the content of the pinned config revision
// rev that node's observed workload references, from key valkey-<rev>.conf of
// the node's ConfigMap. A cache miss is confirmed through the APIReader. The node
// writes a revision key only when it is missing and only with content that
// hashes to the revision, so a lagging cache can miss the key but never hold
// other content for it. If the ConfigMap or the key is gone, found is false
// and the caller uses the desired revision, so the node rolls through the
// usual gate.
func (r *ValkeyClusterReconciler) observedRevisionContent(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode,
	rev string) (content string, found bool, err error) {
	content, found, err = readConfigRevision(ctx, r.Client, node, rev)
	if err != nil || found {
		return content, found, err
	}
	return readConfigRevision(ctx, r.uncachedReader(), node, rev)
}

// readConfigRevision reads key valkey-<rev>.conf of the node's ConfigMap.
// A missing ConfigMap or key is not an error. A ConfigMap the node does not
// control counts as missing.
func readConfigRevision(ctx context.Context, reader client.Reader, node *valkeyiov1alpha1.ValkeyNode,
	rev string) (string, bool, error) {
	cm := &corev1.ConfigMap{}
	if err := reader.Get(ctx, client.ObjectKey{Name: nodeConfigMapName(node.Name), Namespace: node.Namespace}, cm); err != nil {
		return "", false, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(cm, node) {
		return "", false, nil
	}
	content, ok := cm.Data[configRevisionFileKey(rev)]
	return content, ok, nil
}

// nodeConfigToCluster maps a node's ConfigMap to the ValkeyCluster named by
// its cluster label. The ValkeyNode owns the ConfigMap, so Owns on the parent
// does not see it.
func nodeConfigToCluster(_ context.Context, obj client.Object) []reconcile.Request {
	name := obj.GetLabels()[LabelCluster]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: obj.GetNamespace()}}}
}

// configRevisionKeysPredicate passes ConfigMap creates and deletes, and
// updates that change the set of pinned revision keys. A live.conf write
// changes no revision key, so it does not wake the parent.
func configRevisionKeysPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCM, ok1 := e.ObjectOld.(*corev1.ConfigMap)
			newCM, ok2 := e.ObjectNew.(*corev1.ConfigMap)
			if !ok1 || !ok2 {
				return false
			}
			return !slices.Equal(configRevisionKeys(oldCM), configRevisionKeys(newCM))
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// configRevisionKeys returns the ConfigMap's pinned revision keys, sorted.
func configRevisionKeys(cm *corev1.ConfigMap) []string {
	var out []string
	for key := range cm.Data {
		if _, ok := configRevisionFromKey(key); ok {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}
