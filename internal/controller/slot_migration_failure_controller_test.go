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
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// migrationStateServer is a scripted RESP server that completes the valkey-go
// client handshake and answers CLUSTER GETSLOTMIGRATIONS with the entries the
// reply callback produces. It lets the controller-level migration-failure
// branches run without a running Valkey, mirroring the helper used by the
// internal/valkey migration state tests.
type migrationStateServer struct {
	listener net.Listener
	addr     string
	reply    func() [][]string

	mu       sync.Mutex
	clock    func() time.Time
	received [][]string
}

// commands returns every command the server has received, in order.
func (s *migrationStateServer) commands() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.received)
}

// setClock sets the time the server answers TIME with.
func (s *migrationStateServer) setClock(clock func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock = clock
}

func newMigrationStateServer(t *testing.T, reply func() [][]string) *migrationStateServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &migrationStateServer{listener: ln, addr: ln.Addr().String(), reply: reply, clock: time.Now}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handle(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *migrationStateServer) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	for {
		cmd, err := readStateCommand(r)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.received = append(s.received, cmd)
		s.mu.Unlock()
		if _, err := w.WriteString(s.respond(cmd)); err != nil {
			return
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

// respond answers one command with a RESP fragment.
func (s *migrationStateServer) respond(cmd []string) string {
	switch {
	case strings.EqualFold(cmd[0], "HELLO"):
		return "%6\r\n$5\r\nproto\r\n:3\r\n$7\r\nversion\r\n$5\r\n9.0.0\r\n" +
			"$4\r\nrole\r\n$6\r\nmaster\r\n$2\r\nid\r\n$40\r\n" +
			"0123456789012345678901234567890123456789\r\n" +
			"$4\r\nmode\r\n$10\r\nstandalone\r\n$7\r\nmodules\r\n*0\r\n"
	case len(cmd) > 1 && strings.EqualFold(cmd[0], "CLUSTER") && strings.EqualFold(cmd[1], "GETSLOTMIGRATIONS"):
		entries := s.reply()
		var b strings.Builder
		fmt.Fprintf(&b, "*%d\r\n", len(entries))
		for _, entry := range entries {
			// Over RESP3 the server sends each entry as a map.
			fmt.Fprintf(&b, "%%%d\r\n", len(entry)/2)
			for _, field := range entry {
				if _, err := strconv.Atoi(field); err == nil {
					fmt.Fprintf(&b, ":%s\r\n", field)
				} else {
					fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(field), field)
				}
			}
		}
		return b.String()
	case strings.EqualFold(cmd[0], "TIME"):
		s.mu.Lock()
		defer s.mu.Unlock()
		now := s.clock()
		sec := strconv.FormatInt(now.Unix(), 10)
		usec := strconv.Itoa(now.Nanosecond() / 1000)
		return fmt.Sprintf("*2\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(sec), sec, len(usec), usec)
	default:
		return "+OK\r\n"
	}
}

// readStateCommand reads one RESP array-of-bulk-strings request.
func readStateCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString(10)
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("unexpected request prefix %q", line[:1])
	}
	count, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	cmd := make([]string, 0, count)
	for range count {
		header, err := r.ReadString(10)
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(strings.TrimRight(header[1:], "\r\n"))
		if err != nil {
			return nil, err
		}
		if n < 0 {
			cmd = append(cmd, "")
			continue
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		cmd = append(cmd, string(buf[:n]))
	}
	return cmd, nil
}

// foreignTargetID is a node ID that is not the planned destination in the
// fixtures below (dst-primary-id); entries targeted at it model a failure
// for some other move.
const foreignTargetID = "4b4f12fdfb58d5e30fef7b9ad3f1651dacbbaba9"

// stateEntry builds one GETSLOTMIGRATIONS entry as field/value pairs, with
// numeric fields as RESP integers. An empty targetNode omits the field,
// modeling a server that does not report the migration destination.
func stateEntry(state, targetNode, message string, lastUpdate time.Time) []string {
	entry := []string{
		"name", "5371b28997de6fd0bbe813ad8ebdfdf2faadb308",
		"operation", "EXPORT",
		"slot_ranges", "0-399",
		"source_node", "93941e777e17fcbc92d4398cc957ffea888f472b",
		"state", state,
		"message", message,
		"last_update_time", strconv.FormatInt(lastUpdate.Unix(), 10),
	}
	if targetNode != "" {
		entry = append(entry, "target_node", targetNode)
	}
	return entry
}

// scriptedSrcNode builds a NodeState whose client dials the scripted server.
// The peer table stays empty, so KnowsNode reports false; the failure branch
// under test is reached before the gossip gate. No destination dial is ever
// made: MIGRATESLOTS is issued on the source client.
func scriptedSrcNode(t *testing.T, s *migrationStateServer, id string) *valkey.NodeState {
	t.Helper()
	client, err := vclient.NewClient(vclient.ClientOption{
		InitAddress:       []string{s.addr},
		ForceSingleClient: true,
		DisableCache:      true,
		DisableRetry:      true,
		PipelineMultiplex: -1,
	})
	if err != nil {
		t.Fatalf("client init: %v", err)
	}
	t.Cleanup(client.Close)
	host, portStr, _ := net.SplitHostPort(s.addr)
	port, _ := strconv.Atoi(portStr)
	return &valkey.NodeState{Client: client, Address: host, Port: port, Id: id}
}

// plainDstNode builds a destination primary that needs no client: neither the
// failure branch nor the gossip gate dials it, and its address appears only in
// the surfaced error message.
func plainDstNode(address, id string) *valkey.NodeState {
	return &valkey.NodeState{Address: address, Id: id}
}

// rebalanceFixture builds a two-shard state whose slot counts differ by more
// than one slot, so PlanRebalanceMove plans a move from src to dst covering
// slots 0-399 (capped by rebalanceSlotBatchSize).
func rebalanceFixture(t *testing.T, server *migrationStateServer) (src, dst *valkey.ShardState) {
	t.Helper()
	srcNode := scriptedSrcNode(t, server, "src-primary-id")
	dstNode := plainDstNode("10.0.0.2", "dst-primary-id")
	src = &valkey.ShardState{
		Id:        "src-shard",
		PrimaryId: "src-primary-id",
		Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
		Nodes:     []*valkey.NodeState{srcNode},
	}
	dst = &valkey.ShardState{
		Id:        "dst-shard",
		PrimaryId: "dst-primary-id",
		Nodes:     []*valkey.NodeState{dstNode},
	}
	return src, dst
}

func TestRebalanceSlotsSurfacesMigrationFailure(t *testing.T) {
	// A failed migration job overlapping the planned move, within the
	// recency window, must surface as an error carrying the job message
	// instead of being silently retried every reconcile.
	server := newMigrationStateServer(t, func() [][]string {
		return [][]string{stateEntry("failed", "dst-primary-id", "handshake failed: ERR synthesize", time.Now())}
	})
	src, dst := rebalanceFixture(t, server)

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 2

	// Sanity: the planner must select a move from src to dst.
	move, err := valkey.PlanRebalanceMove([]*valkey.ShardState{src, dst}, 2, rebalanceSlotBatchSize)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if move == nil {
		t.Fatal("expected a planned move")
	}

	pending, err := r.rebalanceSlots(context.Background(), cluster, []*valkey.ShardState{src, dst})
	if err == nil {
		t.Fatalf("expected error from surfaced migration failure, got move=%v", pending)
	}
	if !strings.Contains(err.Error(), "handshake failed: ERR synthesize") {
		t.Fatalf("error must carry the failed job message, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "slot migration from ") {
		t.Fatalf("error must name the move, got %q", err.Error())
	}
	if _, ok := errors.AsType[*slotMigrationFailedError](err); !ok {
		t.Fatalf("rebalance failure must stay distinguishable as an async slot migration failure, got %T", err)
	}
}

func TestRebalanceSlotsAncientFailureDoesNotBlock(t *testing.T) {
	// A failed job older than the recency window must not block the
	// rebalance: after the window lapses the move is no longer held, so
	// the reconcile proceeds past the failure gate (here up to the gossip
	// gate, which requeues without error).
	server := newMigrationStateServer(t, func() [][]string {
		return [][]string{stateEntry("failed", "dst-primary-id", "ancient failure", time.Now().Add(-6*time.Minute))}
	})
	src, dst := rebalanceFixture(t, server)

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 2

	pending, err := r.rebalanceSlots(context.Background(), cluster, []*valkey.ShardState{src, dst})
	if err != nil {
		t.Fatalf("ancient failure must not error, got %v", err)
	}
	if pending == nil {
		t.Fatal("expected the reconcile to proceed past the failure gate")
	}
}

func TestDrainExcessShardsSurfacesMigrationFailure(t *testing.T) {
	// Scale-in: the src shard (index 1 >= the expected 1) drains into the
	// dst shard (index 0). A failed drain migration within the recency
	// window must surface as an error instead of being re-issued.
	server := newMigrationStateServer(t, func() [][]string {
		return [][]string{stateEntry("failed", "dst-primary-id", "transfer failed: ERR drain", time.Now())}
	})
	src, dst := rebalanceFixture(t, server)

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 1

	srcPod := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "src-node", Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "0"}},
		Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: src.Nodes[0].Address},
	}
	dstPod := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "dst-node", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"}},
		Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: dst.Nodes[0].Address},
	}

	state := &valkey.ClusterState{Shards: []*valkey.ShardState{src, dst}}
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*srcPod, *dstPod}}

	drained, err := r.drainExcessShards(context.Background(), cluster, state, nodes)
	if err == nil {
		t.Fatalf("expected error from surfaced drain migration failure, got drained=%v", drained)
	}
	if !strings.Contains(err.Error(), "transfer failed: ERR drain") {
		t.Fatalf("error must carry the failed job message, got %q", err.Error())
	}
	if _, ok := errors.AsType[*slotMigrationFailedError](err); !ok {
		t.Fatalf("drain failure must stay distinguishable as an async slot migration failure, got %T", err)
	}
}

func TestRebalanceSlotsForeignDestinationFailureDoesNotBlock(t *testing.T) {
	// A failed S->A job must not wedge a rebalance that now plans the
	// same slots to a different destination B: the move proceeds past
	// the failure gate (here up to the gossip gate, which requeues
	// without error).
	server := newMigrationStateServer(t, func() [][]string {
		return [][]string{stateEntry("failed", foreignTargetID, "handshake failed at the old destination", time.Now())}
	})
	src, dst := rebalanceFixture(t, server)

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 2

	pending, err := r.rebalanceSlots(context.Background(), cluster, []*valkey.ShardState{src, dst})
	if err != nil {
		t.Fatalf("a failure for another destination must not error, got %v", err)
	}
	if pending == nil {
		t.Fatal("expected the rebalance to proceed past the failure gate")
	}
}

func TestDrainExcessShardsForeignDestinationFailureProceeds(t *testing.T) {
	// Scale-in drains must also ignore a leftover failure that targeted a
	// node other than the shard the drain plan picked: the drain
	// proceeds past the failure gate to the gossip requeue.
	server := newMigrationStateServer(t, func() [][]string {
		return [][]string{stateEntry("failed", foreignTargetID, "transfer failed to the old destination", time.Now())}
	})
	src, dst := rebalanceFixture(t, server)

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 1

	srcPod := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "src-node", Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "0"}},
		Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: src.Nodes[0].Address},
	}
	dstPod := &valkeyiov1alpha1.ValkeyNode{
		ObjectMeta: metav1.ObjectMeta{Name: "dst-node", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"}},
		Status:     valkeyiov1alpha1.ValkeyNodeStatus{PodIP: dst.Nodes[0].Address},
	}

	state := &valkey.ClusterState{Shards: []*valkey.ShardState{src, dst}}
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{*srcPod, *dstPod}}

	requeue, err := r.drainExcessShards(context.Background(), cluster, state, nodes)
	if err != nil {
		t.Fatalf("a failure for another destination must not error, got %v", err)
	}
	if !requeue {
		t.Fatal("expected the drain to proceed past the failure gate and requeue")
	}
}

// recorderEvents drains the fake recorder's buffered events so tests can
// assert on what handleScaleIn emitted.
func recorderEvents(recorder events.EventRecorder) []string {
	rec, ok := recorder.(*events.FakeRecorder)
	if !ok {
		return nil
	}
	var got []string
	reading := true
	for reading {
		select {
		case ev := <-rec.Events:
			got = append(got, ev)
		default:
			reading = false
		}
	}
	return got
}

func migrationScaleInFixture(t *testing.T, server *migrationStateServer) (*valkeyiov1alpha1.ValkeyCluster, *valkey.ClusterState, *valkeyiov1alpha1.ValkeyNodeList) {
	t.Helper()
	if server != nil {
		src, dst := rebalanceFixture(t, server)
		state := &valkey.ClusterState{Shards: []*valkey.ShardState{src, dst}}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
			{ObjectMeta: metav1.ObjectMeta{Name: "src-node", Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "0"}},
				Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: src.Nodes[0].Address}},
			{ObjectMeta: metav1.ObjectMeta{Name: "dst-node", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"}},
				Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: dst.Nodes[0].Address}},
		}}
		cluster := &valkeyiov1alpha1.ValkeyCluster{}
		cluster.Spec.Shards = 1
		return cluster, state, nodes
	}
	// No scripted server: a drain whose plan cannot find a destination
	// primary errors before any migration state is read.
	src := &valkey.ShardState{
		Id:        "src-shard",
		PrimaryId: "src-primary-id",
		Slots:     []valkey.SlotsRange{{Start: 0, End: 16383}},
		Nodes:     []*valkey.NodeState{plainDstNode("10.0.0.1", "src-primary-id")},
	}
	dst := &valkey.ShardState{
		Id:        "dst-shard",
		PrimaryId: "missing-primary-id",
		Nodes:     []*valkey.NodeState{plainDstNode("10.0.0.2", "dst-node-id")},
	}
	state := &valkey.ClusterState{Shards: []*valkey.ShardState{src, dst}}
	nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{
		{ObjectMeta: metav1.ObjectMeta{Name: "src-node", Labels: map[string]string{LabelShardIndex: "1", LabelNodeIndex: "0"}},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.1"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "dst-node", Labels: map[string]string{LabelShardIndex: "0", LabelNodeIndex: "0"}},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: "10.0.0.2"}},
	}}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 1
	return cluster, state, nodes
}

func TestHandleScaleInMigrationFailureEmitsSlotRebalanceFailed(t *testing.T) {
	// An asynchronously failed drain migration is the rebalance failure
	// class: handleScaleIn must keep the SlotRebalanceFailed event for
	// it, leave DrainFailed to other drain errors, and hold Degraded=True
	// with reason RebalanceFailed.
	server := newMigrationStateServer(t, func() [][]string {
		return [][]string{stateEntry("failed", "dst-primary-id", "transfer failed: ERR drain", time.Now())}
	})
	cluster, state, nodes := migrationScaleInFixture(t, server)

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}

	_, requeue := r.handleScaleIn(context.Background(), cluster, state, nodes)
	if !requeue {
		t.Fatal("expected handleScaleIn to requeue on the surfaced failure")
	}

	got := recorderEvents(r.Recorder)
	var rebalanceFailed, drainFailed bool
	for _, ev := range got {
		if strings.Contains(ev, "SlotRebalanceFailed") {
			rebalanceFailed = true
		}
		if strings.Contains(ev, "DrainFailed") {
			drainFailed = true
		}
	}
	if !rebalanceFailed {
		t.Fatalf("expected a SlotRebalanceFailed event, got %q", got)
	}
	if drainFailed {
		t.Fatalf("an async migration failure must not emit DrainFailed, got %q", got)
	}
	for _, ev := range got {
		if strings.Contains(ev, "SlotRebalanceFailed") && !strings.Contains(ev, "Draining excess shards: slot migration from ") {
			t.Fatalf("event should name the drain once, got %q", ev)
		}
	}

	cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	if cond == nil {
		t.Fatal("expected a Degraded condition")
	}
	if cond.Reason != valkeyiov1alpha1.ReasonRebalanceFailed {
		t.Fatalf("Degraded reason = %q, want %q", cond.Reason, valkeyiov1alpha1.ReasonRebalanceFailed)
	}
	if cond.Status != metav1.ConditionTrue {
		t.Fatalf("Degraded status = %q, want True", cond.Status)
	}
}

func TestHandleScaleInDrainPlanErrorEmitsDrainFailed(t *testing.T) {
	// Drain failures that are not asynchronous migration failures keep
	// the DrainFailed event: here the drain plan cannot find a
	// destination primary, which fails before any migration state is read.
	cluster, state, nodes := migrationScaleInFixture(t, nil)

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}

	_, requeue := r.handleScaleIn(context.Background(), cluster, state, nodes)
	if !requeue {
		t.Fatal("expected handleScaleIn to requeue on the drain failure")
	}

	got := recorderEvents(r.Recorder)
	var rebalanceFailed, drainFailed bool
	for _, ev := range got {
		if strings.Contains(ev, "SlotRebalanceFailed") {
			rebalanceFailed = true
		}
		if strings.Contains(ev, "DrainFailed") {
			drainFailed = true
		}
	}
	if !drainFailed {
		t.Fatalf("expected a DrainFailed event, got %q", got)
	}
	if rebalanceFailed {
		t.Fatalf("a non-migration drain failure must not emit SlotRebalanceFailed, got %q", got)
	}
}

// TestHandleScaleInDrainedKeepsRebalanceFailed: a retried drain batch is
// accepted before it can fail again, so the pass that issues it must not drop
// a RebalanceFailed Degraded. Otherwise lastTransitionTime resets every
// window and a persistent failure never looks old. Other Degraded reasons
// are stale by then and go.
func TestHandleScaleInDrainedKeepsRebalanceFailed(t *testing.T) {
	for _, tc := range []struct {
		reason string
		kept   bool
	}{
		{valkeyiov1alpha1.ReasonRebalanceFailed, true},
		{valkeyiov1alpha1.ReasonNodeAddFailed, false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			server := newMigrationStateServer(t, func() [][]string {
				return [][]string{stateEntry("running", "dst-primary-id", "", time.Now())}
			})
			cluster, state, nodes := migrationScaleInFixture(t, server)
			since := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
			meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
				Type: valkeyiov1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
				Reason: tc.reason, Message: "earlier failure", LastTransitionTime: since,
			})

			r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
			if _, requeue := r.handleScaleIn(context.Background(), cluster, state, nodes); !requeue {
				t.Fatal("expected handleScaleIn to requeue while the drain is in flight")
			}

			cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
			if !tc.kept {
				if cond != nil {
					t.Fatalf("Degraded %s should be cleared, got %+v", tc.reason, cond)
				}
				return
			}
			if cond == nil {
				t.Fatal("Degraded RebalanceFailed was cleared by the retry")
			}
			if !cond.LastTransitionTime.Equal(&since) {
				t.Fatalf("lastTransitionTime = %v, want %v", cond.LastTransitionTime, since)
			}
		})
	}
}

// sentMigrateSlots reports whether the server received CLUSTER MIGRATESLOTS.
func sentMigrateSlots(s *migrationStateServer) bool {
	for _, cmd := range s.commands() {
		if len(cmd) > 1 && strings.EqualFold(cmd[0], "CLUSTER") && strings.EqualFold(cmd[1], "MIGRATESLOTS") {
			return true
		}
	}
	return false
}

// knowDestination gives the source a peer table that lists the destination,
// so the move gets past the gossip gate to MIGRATESLOTS.
func knowDestination(src *valkey.ShardState) {
	src.Nodes[0].SetClusterNodesForTesting(
		"src-primary-id 127.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
			"dst-primary-id 10.0.0.2:6379@16379 master - 0 0 2 connected\n")
}

// TestRebalanceSlotsRetriesAfterWindow: once a failure is older than the
// window on the node's clock, the rebalance issues the move again.
func TestRebalanceSlotsRetriesAfterWindow(t *testing.T) {
	nodeNow := time.Now()
	server := newMigrationStateServer(t, func() [][]string {
		return [][]string{stateEntry("failed", "dst-primary-id", "handshake failed", nodeNow.Add(-3*time.Minute))}
	})
	server.setClock(func() time.Time { return nodeNow })
	src, dst := rebalanceFixture(t, server)
	knowDestination(src)
	knowSource(dst)

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 2

	move, err := r.rebalanceSlots(context.Background(), cluster, []*valkey.ShardState{src, dst})
	if err != nil {
		t.Fatalf("an aged-out failure must not error, got %v", err)
	}
	if move == nil {
		t.Fatal("expected the rebalance to return the move it issued")
	}
	if !sentMigrateSlots(server) {
		t.Fatalf("expected CLUSTER MIGRATESLOTS, got %q", server.commands())
	}
}

// TestDrainExcessShardsRetriesAfterWindow: the same for a scale-in drain.
func TestDrainExcessShardsRetriesAfterWindow(t *testing.T) {
	nodeNow := time.Now()
	server := newMigrationStateServer(t, func() [][]string {
		return [][]string{stateEntry("failed", "dst-primary-id", "transfer failed", nodeNow.Add(-3*time.Minute))}
	})
	server.setClock(func() time.Time { return nodeNow })
	cluster, state, nodes := migrationScaleInFixture(t, server)
	knowDestination(state.Shards[0])
	knowSource(state.Shards[1])

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	drained, err := r.drainExcessShards(context.Background(), cluster, state, nodes)
	if err != nil {
		t.Fatalf("an aged-out failure must not error, got %v", err)
	}
	if !drained {
		t.Fatal("expected the drain to report a batch in flight")
	}
	if !sentMigrateSlots(server) {
		t.Fatalf("expected CLUSTER MIGRATESLOTS, got %q", server.commands())
	}
}

// knowSource gives the destination a peer table that lists the source. The
// destination refuses the migration handshake from a source it does not know.
func knowSource(dst *valkey.ShardState) {
	dst.Nodes[0].SetClusterNodesForTesting(
		"dst-primary-id 10.0.0.2:6379@16379 myself,master - 0 0 2 connected\n" +
			"src-primary-id 127.0.0.1:6379@16379 master - 0 0 1 connected 0-16383\n")
}

// TestRebalanceSlotsWaitsForDestinationToKnowSource: a source that knows the
// destination is not enough; until the destination knows the source, the
// handshake would fail, so the move waits.
func TestRebalanceSlotsWaitsForDestinationToKnowSource(t *testing.T) {
	server := newMigrationStateServer(t, func() [][]string { return nil })
	src, dst := rebalanceFixture(t, server)
	knowDestination(src)

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 2

	move, err := r.rebalanceSlots(context.Background(), cluster, []*valkey.ShardState{src, dst})
	if err != nil {
		t.Fatalf("waiting on gossip must not error, got %v", err)
	}
	if move == nil {
		t.Fatal("expected the rebalance to report the pending move")
	}
	if sentMigrateSlots(server) {
		t.Fatalf("MIGRATESLOTS must wait until the destination knows the source, got %q", server.commands())
	}
	want := "Waiting for 10.0.0.2 to learn node " + src.Nodes[0].Address
	if got := recorderEvents(r.Recorder); !slices.ContainsFunc(got, func(e string) bool { return strings.Contains(e, want) }) {
		t.Fatalf("expected an event containing %q, got %q", want, got)
	}
}

// knowSourceWithoutSlots gives the destination a peer table that lists the
// source but none of its slots, as gossip leaves it between learning the
// source's ID and learning what it owns.
func knowSourceWithoutSlots(dst *valkey.ShardState) {
	dst.Nodes[0].SetClusterNodesForTesting(
		"dst-primary-id 10.0.0.2:6379@16379 myself,master - 0 0 2 connected\n" +
			"src-primary-id 127.0.0.1:6379@16379 master - 0 0 0 connected\n")
}

// TestRebalanceSlotsWaitsForDestinationToSeeSourceSlots: the destination
// refuses the handshake with "Slot 0 has no node served" until it sees the
// source owning the slots, so knowing the source is not enough.
func TestRebalanceSlotsWaitsForDestinationToSeeSourceSlots(t *testing.T) {
	server := newMigrationStateServer(t, func() [][]string { return nil })
	src, dst := rebalanceFixture(t, server)
	knowDestination(src)
	knowSourceWithoutSlots(dst)

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{}
	cluster.Spec.Shards = 2

	move, err := r.rebalanceSlots(context.Background(), cluster, []*valkey.ShardState{src, dst})
	if err != nil {
		t.Fatalf("waiting on gossip must not error, got %v", err)
	}
	if move == nil {
		t.Fatal("expected the rebalance to report the pending move")
	}
	if sentMigrateSlots(server) {
		t.Fatalf("MIGRATESLOTS must wait until the destination sees the source's slots, got %q", server.commands())
	}
	want := "Waiting for 10.0.0.2 to learn that " + src.Nodes[0].Address + " owns the slots to move"
	if got := recorderEvents(r.Recorder); !slices.ContainsFunc(got, func(e string) bool { return strings.Contains(e, want) }) {
		t.Fatalf("expected an event containing %q, got %q", want, got)
	}
}

// TestDrainExcessShardsWaitsForDestinationToSeeSourceSlots: the same for a
// scale-in drain.
func TestDrainExcessShardsWaitsForDestinationToSeeSourceSlots(t *testing.T) {
	server := newMigrationStateServer(t, func() [][]string { return nil })
	cluster, state, nodes := migrationScaleInFixture(t, server)
	knowDestination(state.Shards[0])
	knowSourceWithoutSlots(state.Shards[1])

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	drained, err := r.drainExcessShards(context.Background(), cluster, state, nodes)
	if err != nil {
		t.Fatalf("waiting on gossip must not error, got %v", err)
	}
	if !drained {
		t.Fatal("expected the drain to report work pending")
	}
	if sentMigrateSlots(server) {
		t.Fatalf("MIGRATESLOTS must wait until the destination sees the source's slots, got %q", server.commands())
	}
}

// TestDrainExcessShardsWaitsForDestinationToKnowSource: the same for a
// scale-in drain.
func TestDrainExcessShardsWaitsForDestinationToKnowSource(t *testing.T) {
	server := newMigrationStateServer(t, func() [][]string { return nil })
	cluster, state, nodes := migrationScaleInFixture(t, server)
	knowDestination(state.Shards[0])

	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(64)}
	drained, err := r.drainExcessShards(context.Background(), cluster, state, nodes)
	if err != nil {
		t.Fatalf("waiting on gossip must not error, got %v", err)
	}
	if !drained {
		t.Fatal("expected the drain to report work pending")
	}
	if sentMigrateSlots(server) {
		t.Fatalf("MIGRATESLOTS must wait until the destination knows the source, got %q", server.commands())
	}
}

type capturedLogEntry struct {
	isError bool
	level   int
	msg     string
}

type captureLogSink struct {
	mu      sync.Mutex
	entries []capturedLogEntry
}

func (s *captureLogSink) Init(logr.RuntimeInfo) {}
func (s *captureLogSink) Enabled(int) bool      { return true }
func (s *captureLogSink) Info(level int, msg string, _ ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, capturedLogEntry{level: level, msg: msg})
}
func (s *captureLogSink) Error(_ error, msg string, _ ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, capturedLogEntry{isError: true, msg: msg})
}
func (s *captureLogSink) WithValues(...any) logr.LogSink { return s }
func (s *captureLogSink) WithName(string) logr.LogSink   { return s }

func (s *captureLogSink) count(isError bool, level int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.entries {
		if e.isError == isError && (isError || e.level == level) {
			n++
		}
	}
	return n
}

// TestHandleScaleInDeduplicatesHeldMigrationFailure verifies #809: while the
// same failed CLUSTER MIGRATESLOTS job is held across reconciles, it is logged
// at Error and recorded as a Warning event once; subsequent passes log at V(1)
// while keeping Degraded=RebalanceFailed until a new job fails or retries.
func TestHandleScaleInDeduplicatesHeldMigrationFailure(t *testing.T) {
	now := time.Now()
	jobName := "job-first-failure-0000000000000000000001"
	var mu sync.Mutex
	server := newMigrationStateServer(t, func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		entry := stateEntry("failed", "dst-primary-id", "Timed out after too long with no interaction", now.Add(-10*time.Second))
		entry[1] = jobName
		return [][]string{entry}
	})
	server.setClock(func() time.Time { return now })

	cluster, state, nodes := migrationScaleInFixture(t, server)
	cluster.Name = "c"
	cluster.Namespace = "ns"
	cluster.UID = "cluster-uid-1"

	sink := &captureLogSink{}
	ctx := logf.IntoContext(context.Background(), logr.New(sink))
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}

	// First sighting: 1 error log, 1 Warning event, Degraded=RebalanceFailed.
	if _, requeue := r.handleScaleIn(ctx, cluster, state, nodes); !requeue {
		t.Fatal("expected handleScaleIn to requeue on first failure")
	}
	if got := sink.count(true, 0); got != 1 {
		t.Fatalf("error log count after pass 1 = %d, want 1", got)
	}
	if got := len(recorderEvents(r.Recorder)); got != 1 {
		t.Fatalf("event count after pass 1 = %d, want 1", got)
	}
	cond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != valkeyiov1alpha1.ReasonRebalanceFailed {
		t.Fatalf("Degraded after pass 1 = %+v, want True/RebalanceFailed", cond)
	}
	initialTransition := cond.LastTransitionTime

	// Second and third sightings of the same held job: no new error log or
	// Warning event, debug (V(1)) logged instead, Degraded and its
	// LastTransitionTime stay preserved.
	for range 2 {
		if _, requeue := r.handleScaleIn(ctx, cluster, state, nodes); !requeue {
			t.Fatal("expected handleScaleIn to requeue while job is held")
		}
	}
	if got := sink.count(true, 0); got != 1 {
		t.Fatalf("error log count while held = %d, want 1", got)
	}
	if got := sink.count(false, 1); got < 2 {
		t.Fatalf("V(1) debug log count while held = %d, want >= 2", got)
	}
	if got := len(recorderEvents(r.Recorder)); got != 0 {
		t.Fatalf("unexpected duplicate events while held: %d", got)
	}
	cond = meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != valkeyiov1alpha1.ReasonRebalanceFailed {
		t.Fatalf("Degraded while held = %+v, want True/RebalanceFailed", cond)
	}
	if !cond.LastTransitionTime.Equal(&initialTransition) {
		t.Fatalf("Degraded LastTransitionTime changed from %v to %v while held", initialTransition, cond.LastTransitionTime)
	}

	// A transient errNoDrainDestination pass (e.g. missed scrape of the
	// remaining primary) must not forget the held failure: when the
	// destination returns within the retry window, the same failed job must
	// not emit a duplicate error log or SlotRebalanceFailed Warning event.
	t.Run("transient errNoDrainDestination preserves held failure", func(t *testing.T) {
		blockedState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{state.Shards[0]}, // excess shard only; remaining primary missing
		}
		_, requeue := r.handleScaleIn(ctx, cluster, blockedState, nodes)
		require.True(t, requeue)
		blockedEvts := recorderEvents(r.Recorder)
		require.Len(t, blockedEvts, 1)
		assert.Contains(t, blockedEvts[0], "ScaleInBlocked")

		_, requeue = r.handleScaleIn(ctx, cluster, state, nodes)
		require.True(t, requeue)
		assert.Equal(t, 1, sink.count(true, 0))
		assert.Empty(t, recorderEvents(r.Recorder))
	})

	// Same on the source side: if one scrape misses the draining shard's
	// primary, drainExcessShards sees nothing to drain and
	// deleteExcessValkeyNodes keeps the node with ScaleInBlocked. When the
	// draining primary answers again inside the retry window, the same job
	// must not emit a duplicate error log or SlotRebalanceFailed Warning.
	t.Run("transient missed draining source preserves held failure", func(t *testing.T) {
		dstWithHeldSource := &valkey.NodeState{
			Id:      state.Shards[1].PrimaryId,
			Address: state.Shards[1].Nodes[0].Address,
			Flags:   valkey.FlagMaster,
		}
		dstWithHeldSource.SetClusterNodesForTesting(
			state.Shards[1].PrimaryId + " " + state.Shards[1].Nodes[0].Address + ":6379@16379 myself,master - 0 0 2 connected\n" +
				state.Shards[0].PrimaryId + " " + state.Shards[0].Nodes[0].Address + ":6379@16379 master - 0 0 1 connected 0-16383\n",
		)
		missedSourceState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{{
				Id:        state.Shards[1].Id,
				PrimaryId: state.Shards[1].PrimaryId,
				Nodes:     []*valkey.NodeState{dstWithHeldSource},
			}},
		}
		_, requeue := r.handleScaleIn(ctx, cluster, missedSourceState, nodes)
		require.True(t, requeue)
		readyCond := meta.FindStatusCondition(cluster.Status.Conditions, valkeyiov1alpha1.ConditionReady)
		require.NotNil(t, readyCond)
		assert.Equal(t, valkeyiov1alpha1.ReasonScaleInBlocked, readyCond.Reason)
		_ = recorderEvents(r.Recorder)

		_, requeue = r.handleScaleIn(ctx, cluster, state, nodes)
		require.True(t, requeue)
		assert.Equal(t, 1, sink.count(true, 0))
		assert.Empty(t, recorderEvents(r.Recorder))
	})

	// Multi-excess-shard (3->1) case: while excess shard 1 holds a failed job,
	// a scrape that misses shard 1 drains excess shard 2 instead (drained=true).
	// That progress on shard 2 must not wipe the held key for shard 1.
	t.Run("missed held excess shard while another excess shard drains preserves held failure", func(t *testing.T) {
		shard2Server := newMigrationStateServer(t, func() [][]string { return nil })
		shard2Primary := scriptedSrcNode(t, shard2Server, "shard-2-primary")
		shard2Primary.Address = "10.0.0.3"
		shard2Primary.Flags = valkey.FlagMaster
		shard2Primary.SetClusterNodesForTesting(
			"shard-2-primary " + shard2Primary.Address + ":6379@16379 myself,master - 0 0 3 connected 8192-16383\n" +
				state.Shards[1].PrimaryId + " " + state.Shards[1].Nodes[0].Address + ":6379@16379 master - 0 0 2 connected\n",
		)
		threeNodes := nodes.DeepCopy()
		threeNodes.Items = append(threeNodes.Items, valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c-2-0",
				Namespace: "ns",
				Labels: map[string]string{
					LabelShardIndex: "2",
					LabelNodeIndex:  "0",
				},
			},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: shard2Primary.Address},
		})
		dstForShard2 := &valkey.NodeState{
			Id:      state.Shards[1].PrimaryId,
			Address: state.Shards[1].Nodes[0].Address,
			Flags:   valkey.FlagMaster,
		}
		dstForShard2.SetClusterNodesForTesting(
			dstForShard2.Id + " " + dstForShard2.Address + ":6379@16379 myself,master - 0 0 2 connected\n" +
				shard2Primary.Id + " " + shard2Primary.Address + ":6379@16379 master - 0 0 3 connected 8192-16383\n",
		)
		shard2DrainState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				{
					Id:        state.Shards[1].Id,
					PrimaryId: dstForShard2.Id,
					Nodes:     []*valkey.NodeState{dstForShard2},
				},
				{
					Id:        "shard-2",
					PrimaryId: shard2Primary.Id,
					Slots:     []valkey.SlotsRange{{Start: 8192, End: 16383}},
					Nodes:     []*valkey.NodeState{shard2Primary},
				},
			},
		}

		// Pass missing shard 1: drains shard 2 (case drained:).
		_, requeue := r.handleScaleIn(ctx, cluster, shard2DrainState, threeNodes)
		require.True(t, requeue)
		sawMigrate := false
		for _, cmd := range shard2Server.commands() {
			if len(cmd) >= 2 && strings.EqualFold(cmd[1], "MIGRATESLOTS") {
				sawMigrate = true
			}
		}
		assert.True(t, sawMigrate, "expected shard 2 to start draining")
		_ = recorderEvents(r.Recorder)

		// Shard 1 returns inside the retry window: must still suppress duplicate Error/Warning.
		_, requeue = r.handleScaleIn(ctx, cluster, state, nodes)
		require.True(t, requeue)
		assert.Equal(t, 1, sink.count(true, 0))
		assert.Empty(t, recorderEvents(r.Recorder))
	})

	// Multi-shard scale-in (3 -> 1) A -> B -> A: shard 1 reports failed job A,
	// a scrape misses shard 1 and shard 2 reports failed job B, then shard 1
	// returns within the retry window. Both first reports (A and B) must appear,
	// while the repeated A (and repeated B) must stay suppressed.
	t.Run("missed held excess shard while another excess shard fails preserves both held failures", func(t *testing.T) {
		subSink := &captureLogSink{}
		subCtx := logf.IntoContext(context.Background(), logr.New(subSink))
		subRec := events.NewFakeRecorder(32)
		subCluster := cluster.DeepCopy()
		subCluster.UID = "uid-scalein-aba"
		subR := &ValkeyClusterReconciler{Recorder: subRec}

		shard2FailTime := time.Now()
		shard2Server := newMigrationStateServer(t, func() [][]string {
			entry := stateEntry("failed", state.Shards[1].PrimaryId, "Timed out draining shard 2", shard2FailTime.Add(-10*time.Second))
			entry[1] = "job-shard2-failure-000000000000000000001"
			entry[5] = "8192-8591"
			return [][]string{entry}
		})
		shard2Server.setClock(func() time.Time { return shard2FailTime })
		shard2Primary := scriptedSrcNode(t, shard2Server, "shard-2-primary")
		shard2Primary.Address = "10.0.0.3"
		shard2Primary.Flags = valkey.FlagMaster
		shard2Primary.SetClusterNodesForTesting(
			"shard-2-primary " + shard2Primary.Address + ":6379@16379 myself,master - 0 0 3 connected 8192-16383\n" +
				state.Shards[1].PrimaryId + " " + state.Shards[1].Nodes[0].Address + ":6379@16379 master - 0 0 2 connected\n",
		)
		threeNodes := nodes.DeepCopy()
		threeNodes.Items = append(threeNodes.Items, valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "c-2-0",
				Namespace: "ns",
				Labels: map[string]string{
					LabelShardIndex: "2",
					LabelNodeIndex:  "0",
				},
			},
			Status: valkeyiov1alpha1.ValkeyNodeStatus{PodIP: shard2Primary.Address},
		})
		shard2FailState := &valkey.ClusterState{
			Shards: []*valkey.ShardState{
				state.Shards[1],
				{
					Id:        "shard-2",
					PrimaryId: shard2Primary.Id,
					Slots:     []valkey.SlotsRange{{Start: 8192, End: 16383}},
					Nodes:     []*valkey.NodeState{shard2Primary},
				},
			},
		}

		// Pass 1 (A): shard 1 reports failed job A once.
		_, requeue := subR.handleScaleIn(subCtx, subCluster, state, nodes)
		require.True(t, requeue)
		assert.Equal(t, 1, subSink.count(true, 0))
		assert.Len(t, recorderEvents(subRec), 1)

		// Pass 2 (B): shard 1 missed in scrape; shard 2 reports failed job B once.
		_, requeue = subR.handleScaleIn(subCtx, subCluster, shard2FailState, threeNodes)
		require.True(t, requeue)
		assert.Equal(t, 2, subSink.count(true, 0))
		assert.Len(t, recorderEvents(subRec), 1)

		// Pass 3 (A again): shard 1 returns with the same held job A -> suppressed.
		_, requeue = subR.handleScaleIn(subCtx, subCluster, state, nodes)
		require.True(t, requeue)
		assert.Equal(t, 2, subSink.count(true, 0))
		assert.Empty(t, recorderEvents(subRec))

		// Pass 4 (B again): shard 2 still holds job B -> also suppressed.
		_, requeue = subR.handleScaleIn(subCtx, subCluster, shard2FailState, threeNodes)
		require.True(t, requeue)
		assert.Equal(t, 2, subSink.count(true, 0))
		assert.Empty(t, recorderEvents(subRec))
	})

	// A new failed job (after retry) logs an Error and emits a new Warning.
	mu.Lock()
	jobName = "job-second-failure-000000000000000000002"
	mu.Unlock()
	if _, requeue := r.handleScaleIn(ctx, cluster, state, nodes); !requeue {
		t.Fatal("expected handleScaleIn to requeue on second failed job")
	}
	if got := sink.count(true, 0); got != 2 {
		t.Fatalf("error log count after new failed job = %d, want 2", got)
	}
	if got := len(recorderEvents(r.Recorder)); got != 1 {
		t.Fatalf("event count after new failed job = %d, want 1", got)
	}
}

// TestReportSlotMigrationFailureDeduplicatesRebalanceAndIsolatesPhases checks
// scale-out deduplication, phase isolation (a no-op scale-in pass must not
// wipe a held scale-out failure), fallback identity when Name is empty, and
// synchronous errors bypassing deduplication.
func TestReportSlotMigrationFailureDeduplicatesRebalanceAndIsolatesPhases(t *testing.T) {
	sink := &captureLogSink{}
	ctx := logf.IntoContext(context.Background(), logr.New(sink))
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "uid-1"},
	}

	t0 := time.Unix(1700000000, 0).UTC()
	errA := asyncSlotMigrationFailed("10.0.0.1", "10.0.0.2", &valkey.SlotMigrationFailure{
		Name:       "job-a",
		Message:    "Timed out",
		LastUpdate: t0,
	})
	report := func(err error) {
		r.reportSlotMigrationFailure(ctx, cluster, migrationPhaseRebalance,
			"slot rebalancing failed", "SlotRebalanceFailed", "RebalanceSlots", "Slot rebalancing failed", err)
	}

	report(errA)
	// A no-op scale-in pass runs before rebalanceSlots on every reconcile;
	// clearing scale-in must leave the held rebalance warning intact.
	r.clearMigrationFailureWarning(cluster, migrationPhaseScaleIn)
	// A transient non-async error (e.g. a single GETSLOTMIGRATIONS timeout)
	// logs immediately without clearing the held async failure key.
	syncErr := errors.New("MIGRATESLOTS failed: connection refused")
	report(syncErr)
	report(errA)

	if got := sink.count(true, 0); got != 2 {
		t.Fatalf("error logs (1 async + 1 sync, repeat async suppressed) = %d, want 2", got)
	}
	if got := len(recorderEvents(r.Recorder)); got != 2 {
		t.Fatalf("events (1 async + 1 sync, repeat async suppressed) = %d, want 2", got)
	}

	// Clearing the rebalance phase (e.g. retry started) allows re-reporting.
	r.clearMigrationFailureWarning(cluster, migrationPhaseRebalance)
	report(errA)
	if got := sink.count(true, 0); got != 3 {
		t.Fatalf("error logs after rebalance clear = %d, want 3", got)
	}
	_ = recorderEvents(r.Recorder)

	// A different src/dst move reports separately even with the same job name.
	errOtherDst := asyncSlotMigrationFailed("10.0.0.1", "10.0.0.3", &valkey.SlotMigrationFailure{
		Name:       "job-a",
		Message:    "Timed out",
		LastUpdate: t0,
	})
	report(errOtherDst)
	if got := sink.count(true, 0); got != 4 {
		t.Fatalf("error logs for different destination = %d, want 4", got)
	}
	_ = recorderEvents(r.Recorder)

	// Fallback when server omits job name: identical LastUpdate + Message
	// deduplicates, while a newer LastUpdate or changed Message reports again.
	unnamed1 := asyncSlotMigrationFailed("10.0.0.1", "10.0.0.2", &valkey.SlotMigrationFailure{
		Message:    "Timed out",
		LastUpdate: t0,
	})
	unnamed2 := asyncSlotMigrationFailed("10.0.0.1", "10.0.0.2", &valkey.SlotMigrationFailure{
		Message:    "Timed out",
		LastUpdate: t0.Add(time.Second),
	})
	unnamed3 := asyncSlotMigrationFailed("10.0.0.1", "10.0.0.2", &valkey.SlotMigrationFailure{
		Message:    "Handshake failed",
		LastUpdate: t0.Add(time.Second),
	})
	report(unnamed1)
	report(unnamed1)
	if got := sink.count(true, 0); got != 5 {
		t.Fatalf("error logs for unnamed held job = %d, want 5", got)
	}
	if got := len(recorderEvents(r.Recorder)); got != 1 {
		t.Fatalf("events for unnamed held job = %d, want 1", got)
	}
	report(unnamed2)
	report(unnamed3)
	if got := sink.count(true, 0); got != 7 {
		t.Fatalf("error logs for newer/changed unnamed job = %d, want 7", got)
	}
	_ = recorderEvents(r.Recorder)

	// Synchronous non-async errors are never suppressed.
	report(syncErr)
	report(syncErr)
	if got := sink.count(true, 0); got != 9 {
		t.Fatalf("error logs for synchronous errors = %d, want 9", got)
	}
	if got := len(recorderEvents(r.Recorder)); got != 2 {
		t.Fatalf("events for synchronous errors = %d, want 2", got)
	}
}

// TestRebalanceSlotsDeduplicatesHeldMigrationFailure exercises the scale-out
// rebalanceSlots -> reportSlotMigrationFailure path end-to-end with a scripted
// migrationStateServer.
func TestRebalanceSlotsDeduplicatesHeldMigrationFailure(t *testing.T) {
	now := time.Now()
	server := newMigrationStateServer(t, func() [][]string {
		return [][]string{stateEntry("failed", "dst-primary-id", "Timed out", now.Add(-10*time.Second))}
	})
	server.setClock(func() time.Time { return now })
	src, dst := rebalanceFixture(t, server)

	sink := &captureLogSink{}
	ctx := logf.IntoContext(context.Background(), logr.New(sink))
	r := &ValkeyClusterReconciler{Recorder: events.NewFakeRecorder(16)}
	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "uid-rebal"},
		Spec:       valkeyiov1alpha1.ValkeyClusterSpec{Shards: 2},
	}

	for range 3 {
		_, err := r.rebalanceSlots(ctx, cluster, []*valkey.ShardState{src, dst})
		if err == nil {
			t.Fatal("expected held failure error from rebalanceSlots")
		}
		r.reportSlotMigrationFailure(ctx, cluster, migrationPhaseRebalance,
			"slot rebalancing failed", "SlotRebalanceFailed", "RebalanceSlots", "Slot rebalancing failed", err)
	}
	if got := sink.count(true, 0); got != 1 {
		t.Fatalf("scale-out error logs across 3 held passes = %d, want 1", got)
	}
	if got := len(recorderEvents(r.Recorder)); got != 1 {
		t.Fatalf("scale-out events across 3 held passes = %d, want 1", got)
	}
}

// TestReconcileScaleOutDeduplicatesHeldMigrationFailure drives the full
// ValkeyClusterReconciler.Reconcile loop during scale-out to cover the real
// rebalanceSlots -> reportSlotMigrationFailure call site and the
// clearMigrationFailureWarning call right after rebalanceSlots progresses.
func TestReconcileScaleOutDeduplicatesHeldMigrationFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))

	cluster := &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "rc-dedupe", Namespace: "ns", UID: "uid-rc-dedupe"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Shards:           2,
			ReplicasPerShard: 0,
			Image:            "valkey/valkey:9.0.0",
			WorkloadType:     valkeyiov1alpha1.WorkloadTypeStatefulSet,
		},
	}

	var mu sync.Mutex
	baseTime := time.Now()
	serverNow := baseTime
	jobName := "scaleout-failed-job-00000000000000000001"
	server := newMigrationStateServer(t, func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		entry := stateEntry("failed", "p1", "Timed out after too long with no interaction", baseTime.Add(-10*time.Second))
		entry[1] = jobName
		return [][]string{entry}
	})
	server.setClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return serverNow
	})

	srcNode := scriptedSrcNode(t, server, "p0")
	srcNode.Flags = valkey.FlagMaster
	srcNode.ClusterInfo = map[string]string{"cluster_known_nodes": "2", "cluster_state": "ok"}
	srcNode.SetClusterNodesForTesting(
		"p0 " + srcNode.Address + ":6379@16379 myself,master - 0 0 1 connected 0-16383\n" +
			"p1 10.0.1.1:6379@16379 master - 0 0 2 connected\n",
	)
	p1 := &valkey.NodeState{
		Id:          "p1",
		Address:     "10.0.1.1",
		Flags:       valkey.FlagMaster,
		ClusterInfo: map[string]string{"cluster_known_nodes": "2", "cluster_state": "ok"},
	}
	p1.SetClusterNodesForTesting(
		"p1 10.0.1.1:6379@16379 myself,master - 0 0 2 connected\n" +
			"p0 " + srcNode.Address + ":6379@16379 master - 0 0 1 connected 0-16383\n",
	)

	ips := [2]string{srcNode.Address, "10.0.1.1"}
	objects := make([]k8sclient.Object, 0, 3)
	objects = append(objects, cluster)
	for shard := range 2 {
		node := buildClusterValkeyNode(cluster, shard, 0)
		node.Spec.ConfigRevision = pinnedConfigRevision(renderPinnedConfig(node))
		require.NoError(t, setDesiredWorkloadRevision(node))
		require.NoError(t, controllerutil.SetControllerReference(cluster, node, scheme))
		node.Status.Ready = true
		node.Status.PodIP = ips[shard]
		objects = append(objects, node)
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyCluster{}, &valkeyiov1alpha1.ValkeyNode{}).Build()
	pool := valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
		return nil, errors.New("unexpected live dial")
	})
	t.Cleanup(pool.Close)

	sink := &captureLogSink{}
	ctx := logf.IntoContext(context.Background(), logr.New(sink))
	r := &ValkeyClusterReconciler{
		Client:        cl,
		APIReader:     cl,
		Scheme:        scheme,
		Recorder:      events.NewFakeRecorder(64),
		ValkeyClients: NewClientProvider(cl, cl, pool),
		clusterStateFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNodeList) *valkey.ClusterState {
			return &valkey.ClusterState{
				Shards: []*valkey.ShardState{{
					Id: "s0", PrimaryId: "p0", Slots: []valkey.SlotsRange{{Start: 0, End: 16383}},
					Nodes: []*valkey.NodeState{srcNode},
				}},
				PendingNodes: []*valkey.NodeState{p1},
			}
		},
	}
	req := reconcile.Request{NamespacedName: k8sclient.ObjectKeyFromObject(cluster)}

	// Three consecutive Reconcile passes while the same failed job is held:
	// exactly 1 SlotRebalanceFailed event and 1 Error log, with Degraded=RebalanceFailed.
	for range 3 {
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Second, res.RequeueAfter)
	}
	evts := recorderEvents(r.Recorder)
	rebalanceFailEvts := 0
	for _, e := range evts {
		if strings.Contains(e, "SlotRebalanceFailed") {
			rebalanceFailEvts++
		}
	}
	assert.Equal(t, 1, rebalanceFailEvts, "expected exactly 1 SlotRebalanceFailed event across 3 held Reconcile passes; got %v", evts)
	assert.Equal(t, 1, sink.count(true, 0), "expected exactly 1 Error log across 3 held Reconcile passes")
	assert.GreaterOrEqual(t, sink.count(false, 1), 2, "expected V(1) held log on repeated passes")

	gotCluster := &valkeyiov1alpha1.ValkeyCluster{}
	require.NoError(t, cl.Get(ctx, req.NamespacedName, gotCluster))
	deg := meta.FindStatusCondition(gotCluster.Status.Conditions, valkeyiov1alpha1.ConditionDegraded)
	require.NotNil(t, deg)
	assert.Equal(t, metav1.ConditionTrue, deg.Status)
	assert.Equal(t, valkeyiov1alpha1.ReasonRebalanceFailed, deg.Reason)

	// Advance clock past the 2-minute retry window: Reconcile retries MIGRATESLOTS
	// and hits the clearMigrationFailureWarning call right after rebalanceSlots.
	mu.Lock()
	serverNow = baseTime.Add(3 * time.Minute)
	mu.Unlock()
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 2*time.Second, res.RequeueAfter)
	assert.True(t, sentMigrateSlots(server), "expected Reconcile to retry MIGRATESLOTS after retry window")
	_ = recorderEvents(r.Recorder)

	// If the same failure entry becomes fresh again after the clear, Reconcile
	// must report it again (proving the post-rebalance clear actually ran).
	mu.Lock()
	serverNow = baseTime
	mu.Unlock()
	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 2*time.Second, res.RequeueAfter)
	evts = recorderEvents(r.Recorder)
	rebalanceFailEvts = 0
	for _, e := range evts {
		if strings.Contains(e, "SlotRebalanceFailed") {
			rebalanceFailEvts++
		}
	}
	assert.Equal(t, 1, rebalanceFailEvts, "expected SlotRebalanceFailed to report again after post-rebalance clear; got %v", evts)
	assert.Equal(t, 2, sink.count(true, 0), "expected 2nd Error log after post-rebalance clear")
}
