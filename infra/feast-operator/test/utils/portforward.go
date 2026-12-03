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
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PortForward owns a kubectl process and its local listening port.
type PortForward struct {
	Port            uint16
	cancel          context.CancelFunc
	done            chan struct{}
	stopOnce        sync.Once
	shutdownTimeout time.Duration
	err             error
}

// StartPortForward bounds startup and shutdown without imposing a lifetime
// deadline on an established forward. Killing the process also interrupts a
// stalled SPDY upgrade, including client-go's blocking response-header read.
func StartPortForward(ctx context.Context, namespace, pod string, remotePort int, startupTimeout, shutdownTimeout time.Duration) (*PortForward, error) {
	return startPortForward(ctx, startupTimeout, shutdownTimeout, func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "kubectl", "port-forward", "--address=127.0.0.1", "--namespace", namespace, "pod/"+pod, fmt.Sprintf(":%d", remotePort))
	})
}

func startPortForward(ctx context.Context, startupTimeout, shutdownTimeout time.Duration, command func(context.Context) *exec.Cmd) (*PortForward, error) {
	ctx, cancel := context.WithCancel(ctx)
	f := &PortForward{cancel: cancel, done: make(chan struct{}), shutdownTimeout: shutdownTimeout}
	cmd := command(ctx)
	cmd.WaitDelay = shutdownTimeout
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		_ = output.Close()
		return nil, err
	}
	ready := make(chan uint16, 1)
	go func() {
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			if port, ok := forwardedPort(scanner.Text()); ok {
				select {
				case ready <- port:
				default:
				}
			}
		}
		scanErr := scanner.Err()
		f.err = errors.Join(cmd.Wait(), scanErr)
		if f.err != nil {
			f.err = fmt.Errorf("port-forward process: %w: %s", f.err, stderr.String())
		}
		close(f.done)
	}()
	timer := time.NewTimer(startupTimeout)
	defer timer.Stop()
	select {
	case port := <-ready:
		f.Port = port
		return f, nil
	case <-f.done:
		ctxErr := ctx.Err()
		cancel()
		if f.err == nil {
			f.err = errors.New("port-forward exited before becoming ready")
		}
		return nil, errors.Join(ctxErr, f.err)
	case <-ctx.Done():
		return nil, errors.Join(ctx.Err(), f.Close())
	case <-timer.C:
		return nil, errors.Join(fmt.Errorf("start port-forward: %w", context.DeadlineExceeded), f.Close())
	}
}

// Close cancels the process and waits only for the shutdown budget. It is safe
// after backend deletion, and repeated calls do not cancel or close twice.
func (f *PortForward) Close() error {
	f.stopOnce.Do(f.cancel)
	timer := time.NewTimer(f.shutdownTimeout)
	defer timer.Stop()
	select {
	case <-f.done:
		return nil
	case <-timer.C:
		return fmt.Errorf("stop port-forward: %w", context.DeadlineExceeded)
	}
}

func forwardedPort(line string) (uint16, bool) {
	address, ok := strings.CutPrefix(line, "Forwarding from 127.0.0.1:")
	if !ok {
		return 0, false
	}
	port, _, ok := strings.Cut(address, " -> ")
	if !ok {
		return 0, false
	}
	value, err := strconv.ParseUint(port, 10, 16)
	return uint16(value), err == nil && value != 0
}
