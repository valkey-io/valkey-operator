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
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	valkeyv1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

func TestWarnRoleUndeterminedWarnsWhenAShardIsFirstSkipped(t *testing.T) {
	recorder := events.NewFakeRecorder(16)
	r := &ValkeyClusterReconciler{Recorder: recorder}
	cluster := &valkeyv1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
	skip := func(shards ...int) error { return &roleUndeterminedError{shards: shards} }
	tooLong := skip(slices.Repeat([]int{7}, 12000)...)
	assert.Equal(t, maxConditionMessageLen, len(tooLong.Error()))

	for _, step := range []struct {
		name    string
		err     error
		requeue bool
		want    string
	}{
		{"first skipped", skip(0), false, "shard 0: primary not identifiable from cluster state"},
		{"still skipped", skip(0), false, ""},
		{"more shards join", skip(0, 1, 2), false, "shards 0, 1 and 2: primaries not identifiable from cluster state"},
		{"shard 0 recovers", skip(1, 2), false, ""},
		{"shard 0 is skipped again", skip(0, 2), false, "shards 0 and 2: primaries not identifiable from cluster state"},
		{"a walk that stops at a roll under way", nil, true, ""},
		{"a walk held at an unschedulable pod", errRollHeldUnschedulable, false, ""},
		{"still skipped after those partial walks", skip(0, 2), false, ""},
		{"a full walk skips nothing", nil, false, ""},
		{"skipped after a full walk", skip(2), false, "shard 2: primary not identifiable from cluster state"},
		{"a tie is the only skip", errSlotOwnershipConflict, false, ""},
		{"skipped after the tie", skip(2), false, "shard 2: primary not identifiable from cluster state"},
		{"more text than an event holds", tooLong, false, truncateToMaxBytes(tooLong.Error(), maxEventNoteLen)},
	} {
		r.warnRoleUndetermined(cluster, step.err, step.requeue)
		var want []string
		if step.want != "" {
			want = []string{"Warning " + valkeyv1.ReasonRoleUndetermined + " " + step.want}
		}
		assert.ElementsMatch(t, want, drainEvents(recorder), step.name)
	}
}
