/*
Copyright 2015 The Kubernetes Authors.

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

package app

import (
	"context"
	"os"

	"golang.org/x/sys/unix"

	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/kubelet/util/runlifecycle"
	"k8s.io/utils/inotify"
)

func acquireRunLock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

func watchForLockfileContention(ctx context.Context, path string, done chan struct{}) error {
	logger := klog.FromContext(ctx)
	watcher, err := inotify.NewWatcher()
	if err != nil {
		logger.Error(err, "Unable to create watcher for lockfile")
		return err
	}
	if err = watcher.AddWatch(path, inotify.InOpen|inotify.InDeleteSelf); err != nil {
		logger.Error(err, "Unable to watch lockfile")
		watcher.Close()
		return err
	}
	runlifecycle.GoForRun(ctx, func() {
		defer watcher.Close()
		defer close(done)
		select {
		case ev := <-watcher.Event:
			logger.Info("Inotify event", "event", ev)
		case err := <-watcher.Error:
			logger.Error(err, "inotify watcher error")
		case <-ctx.Done():
		}
	})
	return nil
}
