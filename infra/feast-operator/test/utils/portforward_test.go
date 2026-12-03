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
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"
)

func portForwardTestCommand(mode, endpoint string) func(context.Context) *exec.Cmd {
	return func(ctx context.Context) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPortForwardHelperProcess$")
		cmd.Env = append(os.Environ(), "GO_PORT_FORWARD_TEST_HELPER=1", "PORT_FORWARD_TEST_MODE="+mode, "PORT_FORWARD_TEST_URL="+endpoint)
		return cmd
	}
}

// TestPortForwardHelperProcess runs only in the child process launched above.
func TestPortForwardHelperProcess(t *testing.T) {
	if os.Getenv("GO_PORT_FORWARD_TEST_HELPER") != "1" {
		return
	}
	switch os.Getenv("PORT_FORWARD_TEST_MODE") {
	case "stalled-upgrade":
		// Deliberately omit a deadline: the parent must terminate this process and
		// its blocked connection, just as it terminates a stalled kubectl upgrade.
		response, err := http.Get(os.Getenv("PORT_FORWARD_TEST_URL"))
		if err == nil {
			_ = response.Body.Close()
		}
	case "ready":
		fmt.Println("Forwarding from 127.0.0.1:12345 -> 8443")
		time.Sleep(time.Hour)
	case "exit":
		return
	default:
		t.Fatal("unknown helper process mode")
	}
}

func TestPortForwardReportsEarlyExit(t *testing.T) {
	forward, err := startPortForward(context.Background(), 3*time.Second, time.Second, portForwardTestCommand("exit", ""))
	if forward != nil || err == nil {
		t.Fatalf("early exit: forward %v, error %v; want startup failure", forward, err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("early process exit incorrectly reported as cancellation: %v", err)
	}
}

func TestPortForwardCancelsStalledUpgrade(t *testing.T) {
	for _, parentCancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parentCancel=%t", parentCancel), func(t *testing.T) {
			started, disconnected, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				close(started)
				select {
				case <-r.Context().Done():
					close(disconnected)
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := startPortForward(ctx, time.Second, 500*time.Millisecond, portForwardTestCommand("stalled-upgrade", server.URL))
				result <- err
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("child did not reach the upgrade endpoint")
			}
			want := context.DeadlineExceeded
			if parentCancel {
				cancel()
				want = context.Canceled
			}
			select {
			case err := <-result:
				if !errors.Is(err, want) {
					t.Fatalf("start error = %v, want %v", err, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("startup or shutdown wait was not bounded")
			}
			select {
			case <-disconnected:
			case <-time.After(time.Second):
				t.Fatal("canceling startup left the upgrade connection open")
			}
		})
	}
}

func TestPortForwardSurvivesStartupBudget(t *testing.T) {
	forward, err := startPortForward(context.Background(), time.Second, time.Second, portForwardTestCommand("ready", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := forward.Close(); err != nil {
			t.Error(err)
		}
	}()
	if forward.Port != 12345 {
		t.Fatalf("local port = %d, want 12345", forward.Port)
	}
	select {
	case <-forward.done:
		t.Fatal("startup deadline killed an established forward")
	case <-time.After(1100 * time.Millisecond):
	}
	if err := forward.Close(); err != nil {
		t.Fatal(err)
	}
	if err := forward.Close(); err != nil {
		t.Fatalf("repeated close: %v", err)
	}
}

func TestPortForwardCloseBoundsUnfinishedWait(t *testing.T) {
	forward := &PortForward{cancel: func() {}, done: make(chan struct{}), shutdownTimeout: 10 * time.Millisecond}
	result := make(chan error, 1)
	go func() { result <- forward.Close() }()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("close error = %v, want deadline", err)
		}
	case <-time.After(time.Second):
		close(forward.done)
		t.Fatal("close waited indefinitely for completion")
	}
}
