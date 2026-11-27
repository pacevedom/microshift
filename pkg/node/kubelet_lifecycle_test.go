/*
Copyright © 2026 MicroShift Contributors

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
package node

import (
	"errors"
	"testing"
	"testing/synctest"

	"k8s.io/kubernetes/pkg/kubelet/util/runlifecycle"
)

func TestManagedKubeletRunJoinsWorkersBeforeReleasingResources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := runlifecycle.WithRunLifecycle(t.Context())
		workerCanceled := make(chan struct{})
		workerRelease := make(chan struct{})
		resourcesReleased := make(chan struct{})
		runlifecycle.GoForRun(ctx, func() {
			<-ctx.Done()
			close(workerCanceled)
			<-workerRelease
		})
		runlifecycle.CleanupAfterRun(ctx, func() { close(resourcesReleased) })

		errCh := make(chan error, 1)
		go func() { errCh <- stop() }()
		<-workerCanceled
		synctest.Wait()
		select {
		case <-resourcesReleased:
			t.Error("released resources while a worker was still running")
		default:
		}
		select {
		case err := <-errCh:
			t.Errorf("stop returned before worker completed: %v", err)
		default:
		}

		startErr := errors.New("serving listener failed")
		runlifecycle.FailRun(ctx, startErr)
		close(workerRelease)
		if err := <-errCh; !errors.Is(err, startErr) {
			t.Fatalf("stop returned %v, want %v", err, startErr)
		}
		select {
		case <-resourcesReleased:
		default:
			t.Fatal("stop returned before releasing resources")
		}
	})
}
