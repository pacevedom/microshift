package configreload

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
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

func (plan restartPlan) eventDetails() string {
	services := strings.Join(plan.services, ", ")
	if services == "" {
		services = "none"
	}
	return fmt.Sprintf("fields: %s; services: %s", strings.Join(plan.fields, ", "), services)
}

func (p *reloadEventPublisher) publish(ctx context.Context, reloadID, phase string, plan restartPlan) {
	note := fmt.Sprintf("Configuration reload %s; %s", strings.ToLower(phase), plan.eventDetails())
	p.publishEvent(ctx, reloadID, phase, corev1.EventTypeNormal, note)
}

func (p *reloadEventPublisher) publishRejection(ctx context.Context, detail string) {
	if p == nil {
		return
	}
	p.publishEvent(ctx, string(uuid.NewUUID()), "Rejected", corev1.EventTypeWarning, "Configuration reload rejected: "+detail)
}

// FailureDetail is an error message safe to publish in a ConfigReloadFailed
// Event. Do not include private configuration values or arbitrary error text.
type FailureDetail string

func (e FailureDetail) Error() string { return string(e) }

func (p *reloadEventPublisher) publishFailure(ctx context.Context, reloadID string, plan restartPlan, err error) {
	stage, service, recovery := "unknown", "unknown", "unknown"
	if failure, ok := errors.AsType[*servicemanager.RestartError](err); ok {
		stage, recovery = failure.Stage, failure.Recovery
		if failure.Service != "" {
			service = failure.Service
		}
	}
	note := fmt.Sprintf("Configuration reload failed; stage: %s; failed service: %s; recovery: %s; fields: %s; services: %s",
		stage, service, recovery, strings.Join(plan.fields, ", "), strings.Join(plan.services, ", "))
	// The full error chain is logged; only explicitly public detail goes in the Event.
	if detail, ok := errors.AsType[FailureDetail](err); ok {
		note += "; error: " + detail.Error()
	}
	p.publishEvent(ctx, reloadID, "Failed", corev1.EventTypeWarning, note)
}

func (p *reloadEventPublisher) publishEvent(ctx context.Context, reloadID, phase, eventType, note string) {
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

	// The events.k8s.io/v1 API limits the note to 1024 bytes.
	if len(note) > 1024 {
		note = note[:1021] + "..."
	}
	_, err = p.client.EventsV1().Events(metav1.NamespaceSystem).Create(ctx, &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{
			// Keep attempts distinct. Events for the same attempt share a reload ID.
			Name:      "microshift-config-reload." + reloadID + "." + strings.ToLower(phase),
			Namespace: metav1.NamespaceSystem,
		},
		EventTime:           metav1.NowMicro(),
		ReportingController: "microshift.openshift.io/config-reload",
		ReportingInstance:   string(node.UID),
		Action:              "ReloadConfiguration",
		Reason:              reason,
		Regarding:           corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID},
		Note:                note,
		Type:                eventType,
	}, metav1.CreateOptions{})
	if err != nil {
		klog.ErrorS(err, "Could not publish MicroShift config reload event", "reason", reason)
	}
}
