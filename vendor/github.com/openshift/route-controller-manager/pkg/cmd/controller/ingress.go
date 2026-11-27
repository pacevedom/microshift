package controller

import (
	"context"

	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	networkingv1 "k8s.io/client-go/kubernetes/typed/networking/v1"

	routeclient "github.com/openshift/client-go/route/clientset/versioned/typed/route/v1"

	"github.com/openshift/route-controller-manager/pkg/route/ingress"
)

func RunIngressToRouteController(ctx context.Context, controllerContext *EnhancedControllerContext) (bool, error) {
	clientConfig, err := controllerContext.ClientBuilder.Config(InfraIngressToRouteControllerServiceAccountName)
	if err != nil {
		return false, err
	}
	coreClient, err := coreclient.NewForConfig(clientConfig)
	if err != nil {
		return false, err
	}
	routeClient, err := routeclient.NewForConfig(clientConfig)
	if err != nil {
		return false, err
	}
	networkingClient, err := networkingv1.NewForConfig(clientConfig)
	if err != nil {
		return false, err
	}

	controller, err := ingress.NewController(
		coreClient,
		routeClient,
		networkingClient,
		controllerContext.KubernetesInformers.Networking().V1().Ingresses(),
		controllerContext.KubernetesInformers.Networking().V1().IngressClasses(),
		controllerContext.KubernetesInformers.Core().V1().Secrets(),
		controllerContext.KubernetesInformers.Core().V1().Services(),
		controllerContext.RouteInformers.Route().V1().Routes(),
	)

	if err != nil {
		return false, err
	}
	controllerContext.Workers.Go(func() { controller.Run(ctx, 5) })

	return true, nil
}
