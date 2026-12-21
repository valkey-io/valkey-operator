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

package utils

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRetry(t *testing.T) {
	t.Run("succeeds on third call", func(t *testing.T) {
		calls := 0
		err := retry(5, time.Millisecond, func() error {
			calls++
			if calls < 3 {
				return errors.New("status code=618")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("retry() = %v, want nil", err)
		}
		if calls != 3 {
			t.Fatalf("fn called %d times, want 3", calls)
		}
	})

	t.Run("returns last error after all attempts", func(t *testing.T) {
		last := errors.New("attempt 3")
		calls := 0
		err := retry(3, time.Millisecond, func() error {
			calls++
			if calls == 3 {
				return last
			}
			return errors.New("earlier")
		})
		if calls != 3 {
			t.Fatalf("fn called %d times, want 3", calls)
		}
		if !errors.Is(err, last) {
			t.Fatalf("retry() = %v, want it to wrap %v", err, last)
		}
		if !strings.Contains(err.Error(), "3 attempts") {
			t.Fatalf("retry() = %q, want it to name 3 attempts", err)
		}
	})

	t.Run("zero attempts calls fn once", func(t *testing.T) {
		calls := 0
		err := retry(0, time.Millisecond, func() error {
			calls++
			return errors.New("fail")
		})
		if err == nil {
			t.Fatal("retry() = nil, want an error")
		}
		if calls != 1 {
			t.Fatalf("fn called %d times, want 1", calls)
		}
	})

	t.Run("no sleep after last attempt", func(t *testing.T) {
		start := time.Now()
		err := retry(1, 10*time.Second, func() error { return errors.New("fail") })
		if err == nil {
			t.Fatal("retry() = nil, want an error")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("retry() took %v, want no sleep after the last attempt", elapsed)
		}
	})
}
