/*
Copyright 2026 Feast Community.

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
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
)

// CheckHTTPStatus polls reads for eventual authorization convergence. Mutating
// requests run once: a lost response must not replay a committed create, and an
// unexpectedly permitted write must fail the assertion immediately.
func CheckHTTPStatus(ctx context.Context, method string, expected int, timeout, interval time.Duration, request func(context.Context) (int, error)) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	check := func(ctx context.Context) error {
		status, err := request(ctx)
		if err != nil {
			return err
		}
		if status != expected {
			return fmt.Errorf("got HTTP %d, want %d", status, expected)
		}
		return nil
	}
	if method != http.MethodGet && method != http.MethodHead {
		return check(ctx)
	}
	var lastErr error
	err := wait.PollUntilContextCancel(ctx, interval, true, func(ctx context.Context) (bool, error) {
		lastErr = check(ctx)
		return lastErr == nil, nil
	})
	return errors.Join(err, lastErr)
}
