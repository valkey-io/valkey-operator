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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	vclient "github.com/valkey-io/valkey-go"
	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	appName             = "valkey"
	resourcePrefix      = "valkey-"
	annotationTrueValue = "true"

	// shellPath used in exec for running scripts
	shellPath = "/bin/sh"
)

// Naming and labelling scheme
//
// Every ValkeyNode (and therefore every Pod) encodes the node's position in
// the Valkey cluster in its *name*:
//
//	<cluster>-<N>-<M>    e.g. "mycluster-0-0", "mycluster-1-2"
//
// where N is the shard index and M is the node index within the shard. By
// convention, node 0 is the initial primary and nodes 1, 2, … are replicas.
// The name deliberately avoids "primary"/"replica" because failover can swap
// roles at any time.
//
// Two labels are set for selector uniqueness and kubectl convenience:
//
//	valkey.io/shard-index  – which shard ("0", "1", …)
//	valkey.io/node-index   – node within shard ("0", "1", …)
//
// The reconciler reads ValkeyNode labels (via nodeRoleAndShard) to decide whether
// to assign slots (node 0 = initial primary) or issue CLUSTER REPLICATE
// (node 1+ = initial replica), and for which shard. After a failover,
// Valkey may promote a replica to primary, making node 0 a replica. The
// reconciler detects this via shardExistsInTopology: if the shard already
// has members in the cluster topology, the replacement node-index=0 pod
// joins as a replica instead of trying to claim slots. The labels themselves are not
// updated — the observed role is always read from CLUSTER NODES.
//
// Names and labels are set by valkeyNodeName when creating ValkeyNode CRs.
const (
	// LabelCluster identifies the Valkey cluster (e.g. "mycluster").
	LabelCluster = "valkey.io/cluster"
	// LabelShardIndex identifies which shard a pod belongs to (e.g. "0", "1", "2").
	LabelShardIndex = "valkey.io/shard-index"
	// LabelNodeIndex identifies the node within a shard (e.g. "0", "1", "2").
	// Node 0 is the initial primary; nodes 1+ are replicas. Together with
	// LabelShardIndex this forms a unique selector per Deployment.
	LabelNodeIndex = "valkey.io/node-index"
)

const (
	// tlsVolumeName is the name of the volume that will be mounted in the Valkey container.
	tlsVolumeName = "tls-certs"
	// tlsCertMountPath is the path where the TLS certificates are mounted in the Valkey container.
	tlsCertMountPath  = "/tls"
	dataVolumeName    = "data"
	dataMountPath     = "/data"
	scriptsVolumeName = "scripts"
	scriptsMountPath  = "/scripts"
	// systemPasswordVolumeName mounts valkey-<cluster>-system-passwords.
	// Probes and the server start script read the current password from the
	// files, so a rotation reaches them without restarting the container.
	systemPasswordVolumeName = "system-passwords"
	systemPasswordMountPath  = "/etc/valkey/system-passwords"
	configVolumeName         = "valkey-conf"
	configMountPath          = "/config"
	// initVolumeName is the emptyDir the init container writes to and the
	// server container reads from.
	initVolumeName   = "init-conf"
	initMountPath    = "/init"
	tlsSecretKeyCA   = "ca.crt"
	tlsSecretKeyCert = "tls.crt"
	tlsSecretKeyKey  = "tls.key"
	// tlsSecretKeyServerCA is where the server secret's ca.crt is projected
	// when a trust bundle takes over ca.crt. Probes and the exporter verify the
	// server against it.
	tlsSecretKeyServerCA = "server-ca.crt"
)

// Role label values.
const (
	RolePrimary = "primary"
	RoleReplica = "replica"
	RoleMaster  = "master"
	RoleSlave   = "slave"
)

// baseLabels returns the standard Kubernetes recommended labels for a Valkey
// resource with the given instance name and component type.
func baseLabels(name, component string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       appName,
		"app.kubernetes.io/instance":   name,
		"app.kubernetes.io/component":  component,
		"app.kubernetes.io/part-of":    appName,
		"app.kubernetes.io/managed-by": "valkey-operator",
	}
}

// labels returns the standard Kubernetes recommended labels merged with any
// user-defined labels on the cluster. The k8s recommended labels always take
// precedence over user-defined labels with the same key.
func labels(cluster *valkeyv1.ValkeyCluster) map[string]string {
	l := baseLabels(cluster.Name, "valkey-cluster")
	for k, v := range cluster.Labels {
		if _, exists := l[k]; !exists {
			l[k] = v
		}
	}
	return l
}

// Annotations returns a copy of user defined annotations.
func annotations(cluster *valkeyv1.ValkeyCluster) map[string]string {
	return maps.Clone(cluster.Annotations)
}

func effectiveImage(image string) string {
	if image == "" {
		return DefaultImage
	}
	return image
}

// This function takes a K8S object reference (eg: pod, secret, configmap, etc),
// and a key, and value to add to, or replace an existing, annotation within the object.
// Returns true if the annotation was added, or updated
func upsertAnnotation(o metav1.Object, key string, val string) bool {

	// Get current annotations
	annotations := o.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}

	// If found, and equal, then no update
	if annotations[key] == val {
		return false
	}

	annotations[key] = val
	o.SetAnnotations(annotations)

	return true
}

// annotationTrue reports whether obj carries key with the exact value "true".
func annotationTrue(obj metav1.Object, key string) bool {
	return obj.GetAnnotations()[key] == annotationTrueValue
}

// ownedValkeyNodes returns the nodes in the list that the cluster controls.
func ownedValkeyNodes(cluster *valkeyv1.ValkeyCluster, nodes *valkeyv1.ValkeyNodeList) []*valkeyv1.ValkeyNode {
	owned := make([]*valkeyv1.ValkeyNode, 0, len(nodes.Items))
	for i := range nodes.Items {
		if metav1.IsControlledBy(&nodes.Items[i], cluster) {
			owned = append(owned, &nodes.Items[i])
		}
	}
	return owned
}

// patchNodeAnnotations sets and removes annotations on a ValkeyNode, and
// patches only when something changed.
func (r *ValkeyClusterReconciler) patchNodeAnnotations(ctx context.Context, node *valkeyv1.ValkeyNode, set map[string]string, remove []string) error {
	patch := client.MergeFrom(node.DeepCopy())
	changed := false
	for key, value := range set {
		if upsertAnnotation(node, key, value) {
			changed = true
		}
	}
	for _, key := range remove {
		if _, ok := node.Annotations[key]; ok {
			delete(node.Annotations, key)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return client.IgnoreNotFound(r.Patch(ctx, node, patch))
}

// nodeIndexForAddress finds the ValkeyNode whose Status.PodIP matches address
// and returns its node index from the LabelNodeIndex label.
// Returns -1 if the node is not found or the label is missing or invalid.
func nodeIndexForAddress(address string, nodes *valkeyv1.ValkeyNodeList) int {
	idx := slices.IndexFunc(nodes.Items, func(n valkeyv1.ValkeyNode) bool {
		return n.Status.PodIP == address
	})
	if idx == -1 {
		return -1
	}
	nodeIndex, err := strconv.Atoi(nodes.Items[idx].Labels[LabelNodeIndex])
	if err != nil {
		return -1
	}
	return nodeIndex
}

// hasNodeWithPodIP reports whether any ValkeyNode has podIP as its pod IP.
// An empty podIP never matches, including against a ValkeyNode that has no pod
// IP yet: two empty addresses do not identify the same node.
func hasNodeWithPodIP(nodes []valkeyv1.ValkeyNode, podIP string) bool {
	if podIP == "" {
		return false
	}
	return slices.ContainsFunc(nodes, func(n valkeyv1.ValkeyNode) bool {
		return n.Status.PodIP == podIP
	})
}

// nodeAtPodIP returns the index of the ValkeyNode whose pod IP is ip, or -1.
// An empty ip never matches.
func nodeAtPodIP(nodes []valkeyv1.ValkeyNode, ip string) int {
	if ip == "" {
		return -1
	}
	return slices.IndexFunc(nodes, func(n valkeyv1.ValkeyNode) bool { return n.Status.PodIP == ip })
}

// finishedPodNames returns the names of the pods in phase Succeeded or Failed.
// Their containers have exited, but each keeps its IP until the pod object is
// deleted: for about a second after a roll deletes it, and indefinitely after
// an eviction. Nothing answers at that IP.
func finishedPodNames(pods []corev1.Pod) map[string]struct{} {
	finished := map[string]struct{}{}
	for i := range pods {
		if phase := pods[i].Status.Phase; phase == corev1.PodSucceeded || phase == corev1.PodFailed {
			finished[pods[i].Name] = struct{}{}
		}
	}
	return finished
}

// podlessAddresses returns the pod IPs of the nodes that no pod of the cluster
// that has not finished has: the pod has finished, or is gone and its
// replacement has no IP yet. Nothing answers at those addresses. pods must be
// a complete list of the cluster's pods.
func podlessAddresses(nodes *valkeyv1.ValkeyNodeList, pods []corev1.Pod) map[string]struct{} {
	addresses := map[string]struct{}{}
	for _, node := range nodes.Items {
		if node.Status.PodIP != "" {
			addresses[node.Status.PodIP] = struct{}{}
		}
	}
	finished := finishedPodNames(pods)
	for _, pod := range pods {
		if _, done := finished[pod.Name]; !done {
			delete(addresses, pod.Status.PodIP)
		}
	}
	return addresses
}

var errNoPod = errors.New("no running pod has this address, so it is not dialled")

// skipPodless returns dial, made to fail at once for an address in podless.
// The scrape then records the address as a failed connection, as it would
// after the dial timed out, without waiting out the timeout.
func skipPodless(dial valkey.DialFunc, podless map[string]struct{}) valkey.DialFunc {
	if len(podless) == 0 {
		return dial
	}
	return func(ctx context.Context, address string) (vclient.Client, error) {
		if host, _, err := net.SplitHostPort(address); err == nil {
			if _, gone := podless[host]; gone {
				return nil, errNoPod
			}
		}
		return dial(ctx, address)
	}
}

// listClusterPods lists the pods of the named cluster.
func listClusterPods(ctx context.Context, c client.Reader, namespace, cluster string) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels{LabelCluster: cluster}); err != nil {
		return nil, fmt.Errorf("list pods of cluster %s: %w", cluster, err)
	}
	return pods.Items, nil
}

// nodeRoleAndShard finds the ValkeyNode whose Status.PodIP matches address
// and reads its CR labels to determine the intended role and shard index.
//
// The role is derived from valkey.io/node-index: node 0 is the initial
// primary, nodes 1+ are replicas. Returns ("", -1) if not found or labels missing.
func nodeRoleAndShard(address string, nodes *valkeyv1.ValkeyNodeList) (string, int) {
	idx := slices.IndexFunc(nodes.Items, func(n valkeyv1.ValkeyNode) bool {
		return n.Status.PodIP == address
	})
	if idx == -1 {
		return "", -1
	}
	node := &nodes.Items[idx]
	shardIndex, err := strconv.Atoi(node.Labels[LabelShardIndex])
	if err != nil {
		return "", -1
	}
	nodeIndex, err := strconv.Atoi(node.Labels[LabelNodeIndex])
	if err != nil || nodeIndex < 0 {
		return "", -1
	}
	if nodeIndex == 0 {
		return RolePrimary, shardIndex
	}
	return RoleReplica, shardIndex
}

// shardExistsInTopology reports whether another pod in the same shard (same
// shard-index label) already exists as a member of any shard in the Valkey
// cluster topology. This covers two cases:
//
//  1. Post-failover (completed): a promoted replica is the primary.
//  2. Mid-failover (in progress): the replica exists but hasn't been promoted
//     yet — the operator must wait rather than trying to assign new slots.
//
// In both cases the replacement node-index=0 pod must NOT call
// assignSlotsToNewPrimary. Instead it should fall through to
// replicateToShardPrimary, which will either succeed (case 1) or return an
// error and retry on the next reconcile (case 2).
func shardExistsInTopology(state *valkey.ClusterState, shardIndex int, nodes *valkeyv1.ValkeyNodeList) bool {
	si := strconv.Itoa(shardIndex)
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if n.Labels[LabelShardIndex] != si || n.Status.PodIP == "" {
			continue
		}
		for _, shard := range state.Shards {
			for _, node := range shard.Nodes {
				if node.Address == n.Status.PodIP {
					return true
				}
			}
		}
	}
	return false
}

// shardUnreadableButServing reports whether a pod of this shard replied to the
// scrape, even with an error, and was then dropped from it while it still owns
// slots and the cluster has not failed it. Such a shard is serving, not new:
// with its primary off node index 0, index order would roll that primary first.
// A pod is taken for the node ID it returned. One that refused CLUSTER MYID is
// taken for the IDs its ValkeyNode may have (candidateIDs): the one it recorded,
// or, until it records one, those the tables list at its pod IP, other than an
// ID that answered CLUSTER MYID this pass: that is a moved node peers still list
// there. It owns the slots its own table or a peer's lists for that ID. A pod
// whose dial or round trip failed does not hold the roll: a crash-looping
// primary keeps its pod IP and its slots in peer tables, and the roll may be
// what fixes it.
func shardUnreadableButServing(state *valkey.ClusterState, shardIndex int, nodes *valkeyv1.ValkeyNodeList) bool {
	dropped := make(map[string]valkey.IncompleteScrape)
	for _, inc := range state.IncompleteScrapes() {
		dropped[inc.Address] = inc
	}
	var views map[string]valkey.NodeView // built on first use
	si := strconv.Itoa(shardIndex)
	for i := range nodes.Items {
		n := &nodes.Items[i]
		inc, ok := dropped[n.Status.PodIP]
		if !ok || n.Labels[LabelShardIndex] != si || inc.Failed == valkey.FailedConnection {
			continue
		}
		if views == nil {
			views = state.NodeViews()
		}
		ids := []string{inc.Id}
		if inc.Id == "" {
			ids = candidateIDs(n, knownIDs(n, state), views)
			if n.Status.ClusterNodeID == "" {
				ids = slices.DeleteFunc(ids, state.NodeAnswered)
			}
		}
		for _, id := range ids {
			if (len(inc.Slots) > 0 || views[id].ListedWithSlots) && !state.IsNodeFailedByMajority(id) {
				return true
			}
		}
	}
	return false
}

// holdUnreachableReadyRoll reports whether node's roll must wait: the scrape
// could not dial its pod, yet its server container is ready, so it is serving
// with an unknown role and may be the shard's primary. It does not wait when
// another shard member is a slot-owning primary in the scrape. serverReady and
// shardMembers are called only after a failed dial.
func holdUnreachableReadyRoll(node *valkeyv1.ValkeyNode, state *valkey.ClusterState, serverReady func() (bool, error), shardMembers func() (*valkeyv1.ValkeyNodeList, error)) (bool, error) {
	ip := node.Status.PodIP
	if ip == "" || !slices.ContainsFunc(state.IncompleteScrapes(), func(inc valkey.IncompleteScrape) bool {
		return inc.Address == ip && inc.Failed == valkey.FailedConnection
	}) {
		return false, nil
	}
	if ready, err := serverReady(); err != nil || !ready {
		return false, err
	}
	members, err := shardMembers()
	if err != nil {
		return false, err
	}
	for _, shard := range state.Shards {
		primary := shard.GetPrimaryNode()
		if primary != nil && len(shard.Slots) > 0 && primary.Address != ip && hasNodeWithPodIP(members.Items, primary.Address) {
			return false, nil
		}
	}
	return true, nil
}

// findShardPrimary scans all pods with the given shard-index label and returns
// the Valkey node ID + IP of whichever pod is currently the primary for the
// shard, regardless of its node-index label. This handles both the
// post-failover case (where node-index=1 or higher was promoted by Valkey) and
// a slot-less primary already adopted into state.Shards (such as a new
// scale-out primary after its first replica attached, or a drained primary).
// Slot-owning primaries take precedence over slot-less ones.
// Returns ("", "") if no primary is found.
func findShardPrimary(state *valkey.ClusterState, shardIndex int, nodes *valkeyv1.ValkeyNodeList) (nodeID, ip string) {
	si := strconv.Itoa(shardIndex)
	var slotlessID, slotlessIP string
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if n.Labels[LabelShardIndex] != si || n.Status.PodIP == "" {
			continue
		}
		for _, shard := range state.Shards {
			primary := shard.GetPrimaryNode()
			if primary == nil || primary.Address != n.Status.PodIP {
				continue
			}
			if len(shard.Slots) > 0 {
				return primary.Id, n.Status.PodIP
			}
			if slotlessID == "" {
				slotlessID, slotlessIP = primary.Id, n.Status.PodIP
			}
		}
	}
	return slotlessID, slotlessIP
}

// primaryNodeIndexForShard returns the node index of the current slot-bearing
// primary for the given shard, using clusterState as the source of truth.
// Returns -1 if clusterState is nil, the shard has no primary in the topology,
// or the primary's node index cannot be resolved or is out of range.
func primaryNodeIndexForShard(shardIndex, nodesPerShard int, nodes *valkeyv1.ValkeyNodeList, clusterState *valkey.ClusterState) int {
	if clusterState == nil {
		return -1
	}
	_, primaryIP := findShardPrimary(clusterState, shardIndex, nodes)
	if primaryIP == "" {
		return -1
	}
	idx := nodeIndexForAddress(primaryIP, nodes)
	if idx < 0 || idx >= nodesPerShard {
		return -1
	}
	return idx
}

// shardPrimaryOnExcessNode reports whether the shard's slot-bearing primary is
// a ValkeyNode whose node index is at or past nodesPerShard.
func shardPrimaryOnExcessNode(shardIndex, nodesPerShard int, nodes *valkeyv1.ValkeyNodeList, clusterState *valkey.ClusterState) bool {
	_, ip := findShardPrimary(clusterState, shardIndex, nodes)
	return ip != "" && nodeIndexForAddress(ip, nodes) >= nodesPerShard
}

// replicaFirstNodeOrder returns the node indices for a shard ordered so that
// replicas are processed before the primary. The primary is identified via
// clusterState — the observed cluster topology — rather than by node-index convention,
// which may be stale after a failover.
//
// When the primary cannot be identified, indices are returned in descending order
// (nodesPerShard-1 … 0), keeping node-index=0 (the conventional primary) last.
func replicaFirstNodeOrder(shardIndex, nodesPerShard int, nodes *valkeyv1.ValkeyNodeList, clusterState *valkey.ClusterState) []int {
	primaryIdx := primaryNodeIndexForShard(shardIndex, nodesPerShard, nodes, clusterState)

	order := make([]int, 0, nodesPerShard)
	if primaryIdx < 0 {
		// No observed primary identified — fall back to descending order, keeping
		// node-index=0 (the conventional primary) last.
		for i := nodesPerShard - 1; i >= 0; i-- {
			order = append(order, i)
		}
		return order
	}
	for i := range nodesPerShard {
		if i != primaryIdx {
			order = append(order, i)
		}
	}
	order = append(order, primaryIdx)
	return order
}

func countSlots(ranges []valkey.SlotsRange) int {
	count := 0
	for _, slot := range ranges {
		count += slot.End - slot.Start + 1
	}
	return count
}

// valkeyNodeName returns the deterministic name for a ValkeyNode CR.
// The name encodes the shard index and node index within the shard:
//
//	<cluster>-<N>-<M>    e.g. "mycluster-0-0", "mycluster-1-2"
//
// By convention, node 0 is the initial primary and nodes 1, 2, … are
// replicas.
func valkeyNodeName(clusterName string, shardIndex int, nodeIndex int) string {
	return fmt.Sprintf("%s-%d-%d", clusterName, shardIndex, nodeIndex)
}

// tlsServerName is the hostname the operator pins on TLS connections to a
// pod IP. override wins; otherwise the cluster headless Service FQDN under
// clusterDomain (default cluster.local). headlessServiceFQDN is already a
// DNS-1123 subdomain (no trailing dot) matching typical certificate SANs; the
// TrimSuffix is a defensive no-op should a trailing dot ever be reintroduced.
func tlsServerName(override, clusterName, namespace, clusterDomain string) string {
	if override != "" {
		return override
	}
	return strings.TrimSuffix(headlessServiceFQDN(clusterName, namespace, clusterDomain), ".")
}

// nodeTLSServerName is the hostname the operator pins when dialing a node's pod
// IP. A cluster-owned node falls back to the cluster default while
// spec.tls.serverName is empty: nodes created before that field existed carry
// it only once the cluster controller next updates them.
func nodeTLSServerName(node *valkeyv1.ValkeyNode) string {
	override := ""
	if node.Spec.TLS != nil {
		override = node.Spec.TLS.ServerName
	}
	clusterName, ok := node.Labels[LabelCluster]
	if !ok {
		return override
	}
	return tlsServerName(override, clusterName, node.Namespace, node.Spec.ClusterDomain)
}

// getTLSConfigWithFallback returns the TLS config for a cluster and the
// resourceVersion of the secret it was built from. With buildFallback it also
// returns a config that presents the secret's certificate, for the
// clientAuth-roll retry (see connConfig.clientCertFallback). Both come from
// one read of the secret. The fallback is nil if the secret has no usable
// cert/key pair.
func getTLSConfigWithFallback(ctx context.Context, c client.Reader, secretName, serverName, namespace string, presentClientCert, buildFallback bool) (*tls.Config, *tls.Config, string, error) {
	secret := &corev1.Secret{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: secretName}, secret)
	if err != nil {
		return nil, nil, "", err
	}

	caData, caOk := secret.Data[tlsSecretKeyCA]

	if !caOk {
		return nil, nil, "", fmt.Errorf("TLS secret is missing required key: ca=%v", caOk)
	}

	caCertPool := x509.NewCertPool()
	if !caCertPool.AppendCertsFromPEM(caData) {
		return nil, nil, "", fmt.Errorf("failed to parse CA certificates from secret key %q", "ca.crt")
	}

	tlsCfg := &tls.Config{
		RootCAs:    caCertPool,
		ServerName: serverName,
		MinVersion: tls.VersionTLS12,
	}
	if presentClientCert {
		if err := addTLSCertificates(tlsCfg, secret); err != nil {
			return nil, nil, "", err
		}
		return tlsCfg, nil, secret.ResourceVersion, nil
	}
	if buildFallback {
		fallback := tlsCfg.Clone()
		if err := addTLSCertificates(fallback, secret); err != nil {
			logf.FromContext(ctx).V(1).Info("cannot present the server certificate to nodes that still require one",
				"secretName", secretName, "error", err.Error())
			return tlsCfg, nil, secret.ResourceVersion, nil
		}
		return tlsCfg, fallback, secret.ResourceVersion, nil
	}
	return tlsCfg, nil, secret.ResourceVersion, nil
}

// addTLSCertificates loads the tls.crt/tls.key pair from secret into cfg.
func addTLSCertificates(cfg *tls.Config, secret *corev1.Secret) error {
	certData, certOk := secret.Data[tlsSecretKeyCert]
	keyData, keyOk := secret.Data[tlsSecretKeyKey]
	if !certOk || !keyOk {
		return fmt.Errorf("TLS secret %q is missing required key: cert=%v, key=%v", secret.Name, certOk, keyOk)
	}

	cert, err := tls.X509KeyPair(certData, keyData)
	if err != nil {
		return fmt.Errorf("failed to parse TLS certificate/key from secret %q: %w", secret.Name, err)
	}
	cfg.Certificates = []tls.Certificate{cert}
	return nil
}
