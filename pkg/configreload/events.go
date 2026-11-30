package configreload

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/openshift/microshift/pkg/config"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

type reloadEventPublisher struct {
	client   kubernetes.Interface
	nodeName string
}

func newReloadEventPublisher(cfg *config.Config) (*reloadEventPublisher, error) {
	restConfig, err := clientcmd.BuildConfigFromFlags("", cfg.KubeConfigPath(config.KubeAdmin))
	if err != nil {
		return nil, err
	}
	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}
	return &reloadEventPublisher{client: client, nodeName: cfg.CanonicalNodeName()}, nil
}

func (p *reloadEventPublisher) publish(ctx context.Context, reloadID, phase string, plan restartPlan) {
	// Events are diagnostic. The API may be unavailable; don't let publishing
	// hold up a service restart or change the outcome of an applied reload.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	reason := "ConfigReload" + phase
	node, err := p.client.CoreV1().Nodes().Get(ctx, p.nodeName, metav1.GetOptions{})
	if err != nil {
		klog.ErrorS(err, "Could not resolve Node for MicroShift config reload event", "reason", reason)
		return
	}

	phase = strings.ToLower(phase)
	note := fmt.Sprintf("Configuration reload %s; fields: %s; services: %s", phase, strings.Join(plan.fields, ", "), strings.Join(plan.services, ", "))
	// The events.k8s.io/v1 API limits the note to 1024 bytes.
	if len(note) > 1024 {
		note = note[:1021] + "..."
	}
	_, err = p.client.EventsV1().Events(metav1.NamespaceSystem).Create(ctx, &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{
			// Use one distinct pair per reload instead of aggregating consecutive edits.
			Name:      "microshift-config-reload." + reloadID + "." + phase,
			Namespace: metav1.NamespaceSystem,
		},
		EventTime:           metav1.NowMicro(),
		ReportingController: "microshift.openshift.io/config-reload",
		ReportingInstance:   string(node.UID),
		Action:              "ReloadConfiguration",
		Reason:              reason,
		Regarding:           corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID},
		Note:                note,
		Type:                corev1.EventTypeNormal,
	}, metav1.CreateOptions{})
	if err != nil {
		klog.ErrorS(err, "Could not publish MicroShift config reload event", "reason", reason)
	}
}
