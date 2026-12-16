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

package main

import (
	"context"
	"testing"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

type recordedWarnings struct {
	messages []string
}

func (r *recordedWarnings) HandleWarningHeaderWithContext(_ context.Context, _ int, _, message string) {
	r.messages = append(r.messages, message)
}

func TestOnceDeprecationWarnerLogsTheClusterWarningOnce(t *testing.T) {
	next := &recordedWarnings{}
	var logged []string
	warner := &onceDeprecationWarner{
		message: valkeyiov1alpha1.ValkeyClusterDeprecationWarning,
		log:     func(msg string) { logged = append(logged, msg) },
		next:    next,
	}
	ctx := context.Background()
	warning := valkeyiov1alpha1.ValkeyClusterDeprecationWarning

	warner.HandleWarningHeaderWithContext(ctx, 299, "", warning)
	warner.HandleWarningHeaderWithContext(ctx, 299, "", warning)
	warner.HandleWarningHeaderWithContext(ctx, 299, "", "some other warning")

	if len(logged) != 1 || logged[0] != warning {
		t.Fatalf("deprecation warning logged %q, want one copy of the cluster warning", logged)
	}
	if len(next.messages) != 1 || next.messages[0] != "some other warning" {
		t.Fatalf("other warnings forwarded %q", next.messages)
	}
}
