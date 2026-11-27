/*
Copyright 2026 The Kubernetes Authors.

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

package runlifecycle

import (
	"context"
	"sync"
)

type runLifecycleKey struct{}

type runLifecycle struct {
	cancel context.CancelFunc

	mu       sync.Mutex
	workers  sync.WaitGroup
	stopping bool
	finished bool
	cleanup  []func()
	err      error
}

// WithRunLifecycle gives an embedded kubelet run a cancellation and join boundary.
// Call stop on every exit path, after the caller stops creating new workers.
func WithRunLifecycle(parent context.Context) (ctx context.Context, stop func() error) {
	ctx, cancel := context.WithCancel(parent)
	run := &runLifecycle{cancel: cancel}
	return context.WithValue(ctx, runLifecycleKey{}, run), sync.OnceValue(run.stop)
}

func lifecycleFromContext(ctx context.Context) *runLifecycle {
	run, _ := ctx.Value(runLifecycleKey{}).(*runLifecycle)
	return run
}

// IsRunManaged reports whether the caller owns the kubelet's run lifecycle.
func IsRunManaged(ctx context.Context) bool {
	return lifecycleFromContext(ctx) != nil
}

// GoForRun starts a worker and joins it on managed termination. Unmanaged
// kubelet callers retain their process-lifetime ownership.
func GoForRun(ctx context.Context, f func()) {
	run := lifecycleFromContext(ctx)
	if run == nil {
		go f()
		return
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if !run.stopping {
		run.workers.Go(f)
	}
}

// CleanupAfterRun releases a resource owned by a managed run. Cleanup runs
// after joining workers, in reverse registration order. On the standalone
// path process exit still owns these resources.
func CleanupAfterRun(ctx context.Context, release func()) {
	run := lifecycleFromContext(ctx)
	if run == nil {
		return
	}
	run.mu.Lock()
	if !run.finished {
		run.cleanup = append(run.cleanup, release)
		run.mu.Unlock()
		return
	}
	run.mu.Unlock()
	release()
}

// FailRun records the first worker failure and cancels its managed run. It
// returns false for standalone callers, which handle failures themselves.
func FailRun(ctx context.Context, err error) bool {
	run := lifecycleFromContext(ctx)
	if run == nil {
		return false
	}
	if err != nil {
		run.mu.Lock()
		if run.err == nil {
			run.err = err
		}
		run.mu.Unlock()
		run.cancel()
	}
	return true
}

func (run *runLifecycle) stop() error {
	run.mu.Lock()
	run.stopping = true
	run.mu.Unlock()
	run.cancel()
	run.workers.Wait()

	run.mu.Lock()
	cleanup, err := run.cleanup, run.err
	run.cleanup = nil
	run.finished = true
	run.mu.Unlock()
	for i := len(cleanup) - 1; i >= 0; i-- {
		cleanup[i]()
	}
	return err
}
