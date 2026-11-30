package loadbalancerservice

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/cloud-provider/service/helpers"
	"k8s.io/klog/v2"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager"
)

const (
	defaultInformerResyncPeriod = 10 * time.Minute
)

type LoadbalancerServiceController struct {
	IPAddresses []string
	NICNames    []string
	NodeIP      string
	KubeConfig  string
	Ipv4        bool
	Ipv6        bool
	client      *kubernetes.Clientset
	indexer     cache.Indexer
	queue       workqueue.TypedRateLimitingInterface[string]
}

var _ servicemanager.Service = &LoadbalancerServiceController{}

func (c *LoadbalancerServiceController) PrepareRun(_ context.Context, cfg *config.Config) (servicemanager.Runner, error) {
	ipAddresses := make([]string, 0, len(cfg.Ingress.ListenAddress))
	nicNames := make([]string, 0, len(cfg.Ingress.ListenAddress))
	for _, entry := range cfg.Ingress.ListenAddress {
		if net.ParseIP(entry) != nil {
			ipAddresses = append(ipAddresses, entry)
		} else {
			nicNames = append(nicNames, entry)
		}
	}
	return &LoadbalancerServiceController{
		IPAddresses: ipAddresses,
		NICNames:    nicNames,
		NodeIP:      cfg.Node.NodeIP,
		KubeConfig:  cfg.KubeConfigPath(config.KubeAdmin),
		Ipv4:        cfg.IsIPv4(),
		Ipv6:        cfg.IsIPv6(),
	}, nil
}

func (c *LoadbalancerServiceController) Name() string {
	return "microshift-loadbalancer-service-controller"
}

func (c *LoadbalancerServiceController) Dependencies() []string {
	return []string{
		"network-configuration",
		"kube-apiserver",                  // needed for informers
		"infrastructure-services-manager", // starts CNI
	}
}

func (c *LoadbalancerServiceController) Run(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
	defer close(stopped)

	restCfg, err := c.restConfig()
	if err != nil {
		return fmt.Errorf("failed to create rest config for service controller: %w", err)
	}
	c.client, err = kubernetes.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("failed to create clientset for service controller: %w", err)
	}

	klog.Infof("Starting service controller")

	factory := informers.NewSharedInformerFactory(c.client, defaultInformerResyncPeriod)
	defer factory.Shutdown()
	informer := factory.Core().V1().Services().Informer()
	c.queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	var workers sync.WaitGroup
	defer func() {
		c.queue.ShutDown()
		workers.Wait()
	}()
	c.indexer = informer.GetIndexer()
	_, err = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			key, err := cache.MetaNamespaceKeyFunc(obj)
			if err == nil {
				c.queue.Add(key)
			}
		},
		UpdateFunc: func(oldObj interface{}, newObj interface{}) {
			key, err := cache.MetaNamespaceKeyFunc(newObj)
			if err == nil {
				c.queue.Add(key)
			}
		},
		DeleteFunc: func(obj interface{}) {
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
			if err == nil {
				c.queue.Add(key)
			}
		},
	})
	if err != nil {
		return fmt.Errorf("failed to initialize informer event handlers: %w", err)
	}

	factory.StartWithContext(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		return ctx.Err()
	}

	workers.Go(func() { c.runWorker(ctx) })
	workers.Go(func() {
		defaultRouterWatch(ctx, c.IPAddresses, c.NICNames, c.Ipv4, c.Ipv6, c.updateDefaultRouterServiceStatus)
	})

	close(ready)

	<-ctx.Done()

	return ctx.Err()
}

func (c *LoadbalancerServiceController) runWorker(ctx context.Context) {
	for ctx.Err() == nil && c.processNextItem(ctx) {
	}
}

func (c *LoadbalancerServiceController) processNextItem(ctx context.Context) bool {
	key, quit := c.queue.Get()
	if quit {
		return false
	}
	defer c.queue.Done(key)

	err := c.updateServiceStatus(ctx, key)
	if ctx.Err() != nil {
		return false
	}
	c.handleErr(err, key)
	return true
}

// handleErr checks if an error happened and makes sure we will retry later.
func (c *LoadbalancerServiceController) handleErr(err error, key string) {
	if err == nil {
		c.queue.Forget(key)
		return
	}

	klog.Infof("Error syncing service %v: %v", key, err)

	// Re-enqueue the key rate limited. Based on the rate limiter on the
	// queue and the re-enqueue history, the key will be processed later again.
	c.queue.AddRateLimited(key)
}

func (c *LoadbalancerServiceController) updateServiceStatus(ctx context.Context, key string) error {
	obj, exists, err := c.indexer.GetByKey(key)
	if err != nil {
		klog.Errorf("Fetching service object with key %s from store failed with %v", key, err)
		return err
	}

	if !exists {
		klog.Infof("Service %s does not exist anymore", key)
	} else {
		svc := obj.(*corev1.Service)
		if svc.Spec.Type != corev1.ServiceTypeLoadBalancer || svc.Spec.LoadBalancerClass != nil || isDefaultRouterService(svc) {
			return nil
		}
		klog.Infof("Process service %s/%s", svc.Namespace, svc.Name)

		newStatus, err := c.getNewStatus(svc)
		if err != nil {
			return err
		}
		err = c.patchStatus(ctx, svc, newStatus)
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *LoadbalancerServiceController) restConfig() (*rest.Config, error) {
	return clientcmd.BuildConfigFromFlags("", c.KubeConfig)
}

func (c *LoadbalancerServiceController) getNewStatus(svc *corev1.Service) (*corev1.LoadBalancerStatus, error) {
	newStatus := &corev1.LoadBalancerStatus{}
	objs := c.indexer.List()
	for _, obj := range objs {
		s := obj.(*corev1.Service)
		if (s.Name == svc.Name && s.Namespace == svc.Namespace) || len(s.Status.LoadBalancer.Ingress) == 0 {
			continue
		}
		for _, ep := range s.Spec.Ports {
			for _, np := range svc.Spec.Ports {
				if ep.Port == np.Port {
					klog.Infof("Node port %d occupied", ep.Port)
					return newStatus, fmt.Errorf("node port %d occupied", ep.Port)
				}
			}
		}
	}

	newStatus.Ingress = append(newStatus.Ingress, corev1.LoadBalancerIngress{
		IP: c.NodeIP,
	})
	return newStatus, nil
}

func (c *LoadbalancerServiceController) patchStatus(ctx context.Context, svc *corev1.Service, newStatus *corev1.LoadBalancerStatus) error {
	if helpers.LoadBalancerStatusEqual(&svc.Status.LoadBalancer, newStatus) {
		return nil
	}
	// Patch only the ingress list. The version precondition makes a delayed
	// request conflict rather than overwrite a newer controller's status.
	var patch struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Status struct {
			LoadBalancer struct {
				Ingress []corev1.LoadBalancerIngress `json:"ingress"`
			} `json:"loadBalancer"`
		} `json:"status"`
	}
	patch.Metadata.ResourceVersion = svc.ResourceVersion
	patch.Status.LoadBalancer.Ingress = newStatus.Ingress
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	_, err = c.client.CoreV1().Services(svc.Namespace).Patch(ctx, svc.Name, types.MergePatchType, data, metav1.PatchOptions{}, "status")

	return err
}

func (c *LoadbalancerServiceController) updateDefaultRouterServiceStatus(ctx context.Context, ips []string) error {
	return wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
		svc, err := c.client.CoreV1().Services(defaultRouterServiceNamespace).Get(ctx, defaultRouterServiceName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if slices.EqualFunc(svc.Status.LoadBalancer.Ingress, ips, func(oldIP corev1.LoadBalancerIngress, ip string) bool {
			return oldIP.IP == ip
		}) {
			return true, nil
		}
		newStatus := &corev1.LoadBalancerStatus{Ingress: make([]corev1.LoadBalancerIngress, len(ips))}
		for i, ip := range ips {
			newStatus.Ingress[i].IP = ip
		}
		klog.Infof("Updating default router service status: %v", ips)
		if err := c.patchStatus(ctx, svc, newStatus); err != nil {
			if ctx.Err() == nil {
				klog.ErrorS(err, "Unable to patch default router service")
			}
			return false, nil
		}
		return true, nil
	})
}
