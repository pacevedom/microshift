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

package config

import (
	"context"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/kubelet/util/runlifecycle"
)

// WaitForAPIServerSyncPeriod is the period between checks for the node list/watch initial sync
const WaitForAPIServerSyncPeriod = 1 * time.Second

// NewSourceApiserver creates a config source that watches and pulls from the apiserver.
func NewSourceApiserver(logger klog.Logger, c clientset.Interface, nodeName types.NodeName, nodeHasSynced func() bool, updates chan<- sourceUpdate) {
	NewSourceApiserverWithContext(klog.NewContext(context.Background(), logger), c, nodeName, nodeHasSynced, updates)
}

// NewSourceApiserverWithContext watches apiserver pods for the duration of a managed run.
func NewSourceApiserverWithContext(ctx context.Context, c clientset.Interface, nodeName types.NodeName, nodeHasSynced func() bool, updates chan<- sourceUpdate) {
	logger := klog.FromContext(ctx)
	if !runlifecycle.IsRunManaged(ctx) {
		ctx = context.WithoutCancel(ctx)
	}
	lw := cache.NewListWatchFromClient(c.CoreV1().RESTClient(), "pods", metav1.NamespaceAll, fields.OneTermEqualSelector("spec.nodeName", string(nodeName)))

	// The Reflector responsible for watching pods at the apiserver should be run only after
	// the node sync with the apiserver has completed.
	logger.Info("Waiting for node sync before watching apiserver pods")
	runlifecycle.GoForRun(ctx, func() {
		if err := wait.PollUntilContextCancel(ctx, WaitForAPIServerSyncPeriod, true, func(context.Context) (bool, error) {
			if nodeHasSynced() {
				logger.V(4).Info("node sync completed")
				return true, nil
			}
			logger.V(4).Info("node sync has not completed yet")
			return false, nil
		}); err != nil {
			return
		}
		logger.Info("Watching apiserver")
		runSourceApiserver(ctx, lw, updates)
	})
}

// newSourceApiserverFromLW holds creates a config source that watches and pulls from the apiserver.
func newSourceApiserverFromLW(lw cache.ListerWatcher, updates chan<- sourceUpdate) {
	go runSourceApiserver(context.Background(), lw, updates)
}

func runSourceApiserver(ctx context.Context, lw cache.ListerWatcher, updates chan<- sourceUpdate) {
	send := func(objs []interface{}) {
		var pods []*v1.Pod
		for _, o := range objs {
			pods = append(pods, o.(*v1.Pod))
		}
		sendUpdate(ctx, updates, sourceUpdate{Pods: pods})
	}
	r := cache.NewReflector(lw, &v1.Pod{}, cache.NewUndeltaStore(send, cache.MetaNamespaceKeyFunc), 0)
	r.RunWithContext(ctx)
}
