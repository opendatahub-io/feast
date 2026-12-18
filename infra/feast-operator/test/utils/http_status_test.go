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
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func statusRequest(ctx context.Context, client *http.Client, method, url string) (int, error) {
	request, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return 0, err
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	return response.StatusCode, nil
}

func TestCheckHTTPStatusRetriesOnlyReads(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
				} else {
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer server.Close()
			err := CheckHTTPStatus(context.Background(), method, http.StatusOK, time.Second, time.Millisecond, func(ctx context.Context) (int, error) {
				return statusRequest(ctx, server.Client(), method, server.URL)
			})
			if method == http.MethodGet || method == http.MethodHead {
				if err != nil || calls.Load() != 2 {
					t.Fatalf("read: error %v, requests %d; want success after 2 requests", err, calls.Load())
				}
			} else if err == nil || calls.Load() != 1 {
				t.Fatalf("write: error %v, requests %d; want failure after 1 request", err, calls.Load())
			}
		})
	}
}

func TestCheckHTTPStatusDoesNotReplayCommittedCreate(t *testing.T) {
	var committed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if committed.Add(1) > 1 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		// Model a successful commit whose response is lost on the wire.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer server.Close()
	err := CheckHTTPStatus(context.Background(), http.MethodPost, http.StatusOK, time.Second, time.Millisecond, func(ctx context.Context) (int, error) {
		return statusRequest(ctx, server.Client(), http.MethodPost, server.URL)
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("create error = %v, want lost response", err)
	}
	if committed.Load() != 1 {
		t.Fatalf("create replayed %d times, want one attempt", committed.Load())
	}
}

func TestCheckHTTPStatusCancelsStalledRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	err := CheckHTTPStatus(ctx, http.MethodGet, http.StatusOK, 20*time.Millisecond, time.Millisecond, func(ctx context.Context) (int, error) {
		return statusRequest(ctx, server.Client(), http.MethodGet, server.URL)
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("read error = %v, want deadline", err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("read ignored its polling deadline")
	}
}
