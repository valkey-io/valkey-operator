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
	"sync"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

// onceDeprecationWarner logs the v1alpha1 ValkeyCluster deprecation warning
// once. Every other API warning is passed to next, which logs each one.
type onceDeprecationWarner struct {
	once    sync.Once
	message string
	log     func(string)
	next    rest.WarningHandlerWithContext
}

func newOnceDeprecationWarner() rest.WarningHandlerWithContext {
	return &onceDeprecationWarner{
		message: valkeyiov1alpha1.ValkeyClusterDeprecationWarning,
		log:     func(msg string) { ctrl.Log.Info(msg) },
		next: log.NewKubeAPIWarningLogger(log.KubeAPIWarningLoggerOptions{
			Deduplicate: false,
		}),
	}
}

func (w *onceDeprecationWarner) HandleWarningHeaderWithContext(ctx context.Context, code int, agent, message string) {
	if code == 299 && message == w.message {
		w.once.Do(func() { w.log(message) })
		return
	}
	w.next.HandleWarningHeaderWithContext(ctx, code, agent, message)
}
