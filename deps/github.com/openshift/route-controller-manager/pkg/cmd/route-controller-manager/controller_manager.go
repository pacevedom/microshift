package openshift_controller_manager

import (
	"context"
	"fmt"

	"k8s.io/klog/v2"

	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/route-controller-manager/pkg/cmd/controller"
)

func RunRouteControllerManager(ctx context.Context, controllerContext *controllercmd.ControllerContext) error {
	return RunRouteControllerManagerWithReady(ctx, controllerContext, nil)
}

// RunRouteControllerManagerWithReady closes ready after the controllers are initialized.
func RunRouteControllerManagerWithReady(ctx context.Context, controllerContext *controllercmd.ControllerContext, ready chan<- struct{}) error {
	config, err := asOpenshiftControllerManagerConfig(controllerContext.ComponentConfig)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	routeCtx, err := controller.NewControllerContext(ctx, controllerContext, *config)
	if err != nil {
		cancel()
		return err
	}
	defer func() {
		cancel()
		routeCtx.KubernetesInformers.Shutdown()
		routeCtx.RouteInformers.Shutdown()
		routeCtx.Workers.Wait()
	}()
	if err := startControllers(ctx, routeCtx); err != nil {
		return err
	}
	routeCtx.StartInformers(ctx.Done())
	if ready != nil && ctx.Err() == nil {
		close(ready)
	}

	<-ctx.Done()
	return nil
}

func startControllers(ctx context.Context, controllerContext *controller.EnhancedControllerContext) error {
	for controllerName, initFn := range controller.ControllerManagerInitialization {
		if !controllerContext.IsControllerEnabled(controllerName) {
			klog.Warningf("%q is disabled", controllerName)
			continue
		}
		klog.V(1).Infof("Starting %q", controllerName)
		started, err := initFn(ctx, controllerContext)
		if err != nil {
			return fmt.Errorf("starting %q: %w", controllerName, err)
		}
		if !started {
			klog.Warningf("Skipping %q", controllerName)
			continue
		}
		klog.Infof("Started %q", controllerName)
	}
	klog.Infof("Started Route Controllers")
	return nil
}
