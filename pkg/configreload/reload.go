// Package configreload watches the configuration files and applies supported
// changes at runtime.
package configreload

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/component-base/logs"
	"k8s.io/klog/v2"
)

// ErrPendingCertificateRenewal rejects a change that would invalidate a
// manually staged certificate renewal.
var ErrPendingCertificateRenewal = errors.New("an existing pending certificate renewal would be invalidated; activate it or update the staged renewal first")

// RestartFunc applies a restart plan to the named direct targets. It must
// validate all names before stopping anything and return nil only once the
// replacement services are ready. The callback owns lifecycle serialization,
// timeouts, and recovery if it stops a service but cannot start its replacement.
type RestartFunc func(ctx context.Context, previous, candidate *config.Config, names ...string) error

// LiveUpdates applies config changes that do not require service restarts.
type LiveUpdates struct {
	PrepareManifestPaths func(config.Manifests) (activate func(context.Context), discard func(), err error)
	UpdateProbeInterval  func(context.Context, time.Duration) error
}

// Run watches the MicroShift configuration files and processes one candidate
// at a time until ctx is canceled or the watcher fails. The first candidate
// is compared with the validated config used at startup. The supplied config
// and subsequent candidates must be treated as immutable.
func Run(ctx context.Context, applied *config.Config, restart RestartFunc, live LiveUpdates) error {
	if applied == nil || restart == nil || live.PrepareManifestPaths == nil || live.UpdateProbeInterval == nil {
		return errors.New("config reload requires the applied configuration, a restart function, and live update handlers")
	}
	events, err := newReloadEventPublisher(applied)
	if err != nil {
		klog.ErrorS(err, "Could not initialize MicroShift config reload events")
	}
	r := reloader{
		mainFile:  config.ConfigFile,
		dropInDir: config.ConfigDropInDir,
		applied:   applied,
		restart:   restart,
		events:    events,
		live:      live,
	}
	return r.run(ctx)
}

type reloadHold uint8

const (
	noReloadHold reloadHold = iota
	reloadHoldUntilDisabled
	reloadHoldUntilRestart
)

type reloader struct {
	mainFile  string
	dropInDir string
	applied   *config.Config
	restart   RestartFunc
	events    *reloadEventPublisher
	live      LiveUpdates

	observed config.ConfigFileContents
	checked  bool
	hold     reloadHold
}

func (r *reloader) run(ctx context.Context) error {
	changes := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() { done <- r.watchChanges(ctx, changes) }()

	for {
		select {
		case <-changes:
			r.reload(ctx)
		case <-ctx.Done():
			<-done
			return nil
		case err := <-done:
			return err
		}
	}
}

func (r *reloader) reload(ctx context.Context) {
	if ctx.Err() != nil || r.hold == reloadHoldUntilRestart {
		return
	}
	files, err := config.ReadConfigFiles(r.mainFile, r.dropInDir)
	if err != nil {
		klog.ErrorS(err, "Could not read MicroShift config files for reload")
		return
	}
	if r.checked && slices.EqualFunc(files, r.observed, bytes.Equal) {
		return
	}
	r.observed, r.checked = files, true
	candidate, err := files.LoadForReload()
	if r.hold == reloadHoldUntilDisabled {
		// An observed disabled config acknowledges the recovery. The normal
		// switch still prevents any application until live reload is enabled.
		if err == nil && candidate == nil {
			r.hold = noReloadHold
			klog.InfoS("MicroShift observed configReload.enabled=false after recovery; live config reload can now be re-enabled")
		}
		return
	}
	if err != nil {
		detail := "candidate failed loading or validation; run microshift show-config for details"
		klog.ErrorS(nil, "MicroShift config reload rejected: "+detail)
		// Other loader errors can contain whole YAML fragments or unrelated values.
		if validationErr, ok := errors.AsType[*config.ValidationError](err); ok {
			detail = validationErr.Error()
		}
		r.events.publishRejection(ctx, detail)
		return
	}
	if candidate == nil {
		// Keep the last applied snapshot so resuming applies all pending changes.
		return
	}
	// Preserve runtime inputs populated at startup, not read from YAML.
	candidate.MultiNode = r.applied.MultiNode
	candidate.Ingress.ServingCertificate = r.applied.Ingress.ServingCertificate
	candidate.Ingress.ServingKey = r.applied.Ingress.ServingKey

	plan, err := planRestart(r.applied, candidate)
	if err != nil {
		klog.ErrorS(err, "MicroShift config reload rejected")
		r.events.publishRejection(ctx, "one or more changes do not support live reload; check the MicroShift journal for details")
		return
	}
	if len(plan.fields) == 0 || ctx.Err() != nil {
		return
	}
	multusEnable := !r.applied.Network.Multus.IsEnabled() && candidate.Network.Multus.IsEnabled()
	if multusEnable {
		if err := validateMultusEnable(ctx, candidate, config.MultusCRIOConfigPath); err != nil {
			klog.ErrorS(err, "MicroShift config reload rejected")
			detail := "cannot enable Multus on the running host"
			if public, ok := errors.AsType[FailureDetail](err); ok {
				detail = public.Error()
			}
			r.events.publishRejection(ctx, detail)
			return
		}
	}
	klog.InfoS("MicroShift config reload starting", "fields", plan.fields, "services", plan.services)
	var reloadID string
	if r.events != nil {
		reloadID = string(uuid.NewUUID())
		r.events.publish(ctx, reloadID, "Detected", plan)
	}
	err = r.apply(ctx, candidate, plan)
	if err != nil {
		failure, _ := errors.AsType[*servicemanager.RestartError](err)
		if errors.Is(err, ErrPendingCertificateRenewal) && (failure == nil || failure.Recovery != "restore-failed") {
			detail := ErrPendingCertificateRenewal.Error()
			klog.InfoS("MicroShift config reload rejected: "+detail, "fields", plan.fields)
			if r.events != nil && ctx.Err() == nil {
				r.events.publishEvent(ctx, reloadID, "Rejected", corev1.EventTypeWarning, "Configuration reload rejected: "+detail)
			}
			return
		}
		klog.ErrorS(err, "MicroShift config reload failed", "fields", plan.fields, "services", plan.services)
		if failure != nil {
			// Restoring the old service configuration is not an uninstall.
			if multusEnable && (failure.Stage == "start" || failure.Stage == "commit") {
				err = errors.Join(FailureDetail("Multus resources may already have been applied; automatic uninstall is not supported"), err)
			}
			switch failure.Recovery {
			case "restored":
				r.hold = reloadHoldUntilDisabled
				klog.InfoS("MicroShift live config reload paused after recovery; set configReload.enabled to false before re-enabling")
			case "restore-failed":
				r.hold = reloadHoldUntilRestart
				klog.InfoS("MicroShift live config reload blocked until MicroShift restarts")
			}
		}
		if r.events != nil && ctx.Err() == nil {
			r.events.publishFailure(ctx, reloadID, plan, err)
		}
		return
	}
	// Do not change the running verbosity until any service restarts succeed.
	if plan.changeVerbosity {
		if _, err := logs.GlogSetter(strconv.Itoa(candidate.GetVerbosity())); err != nil {
			// A valid level should never fail. The services may already be
			// running the candidate, so another reload is not safe.
			r.hold = reloadHoldUntilRestart
			klog.ErrorS(err, "Could not set MicroShift log verbosity; restart MicroShift")
			if r.events != nil && ctx.Err() == nil {
				r.events.publishEvent(ctx, reloadID, "Failed", corev1.EventTypeWarning,
					"Configuration reload failed; stage: apply-log-level; restart MicroShift; "+plan.eventDetails())
			}
			return
		}
	}
	r.applied = candidate
	klog.InfoS("MicroShift config reload applied", "fields", plan.fields, "services", plan.services)
	if r.events != nil {
		r.events.publish(ctx, reloadID, "Applied", plan)
	}
}

func (r *reloader) apply(ctx context.Context, candidate *config.Config, plan restartPlan) error {
	var activatePaths func(context.Context)
	if plan.changeManifestPaths {
		activate, discard, err := r.live.PrepareManifestPaths(candidate.Manifests)
		if err != nil {
			return &servicemanager.RestartError{
				Stage: "prepare-manifest-paths", Recovery: "unchanged",
				Err: errors.Join(FailureDetail("could not prepare Kustomize manifest watch; check the MicroShift journal"), err),
			}
		}
		defer discard()
		activatePaths = activate
	}

	previousInterval := r.applied.C2CC.ResolvedProbeInterval
	nextInterval := candidate.C2CC.ResolvedProbeInterval
	updateProbes := plan.changeProbeInterval && candidate.C2CC.IsEnabled() && previousInterval != nextInterval
	if updateProbes {
		if err := r.live.UpdateProbeInterval(ctx, nextInterval); err != nil {
			return err
		}
	}
	if len(plan.services) > 0 {
		if err := r.restart(ctx, r.applied, candidate, plan.services...); err != nil {
			if updateProbes && ctx.Err() == nil {
				return r.restoreProbeInterval(ctx, previousInterval, err)
			}
			return err
		}
	}
	if activatePaths != nil {
		activatePaths(ctx)
	}
	return ctx.Err()
}

func (r *reloader) restoreProbeInterval(ctx context.Context, previous time.Duration, restartErr error) error {
	if err := r.live.UpdateProbeInterval(ctx, previous); err != nil {
		return &servicemanager.RestartError{
			Stage: "restore-probe-interval", Service: "c2cc-route-manager", Recovery: "restore-failed",
			Err: errors.Join(FailureDetail("could not restore the previous probe interval; restart MicroShift"), restartErr, err),
		}
	}
	if failure, ok := errors.AsType[*servicemanager.RestartError](restartErr); ok && failure.Recovery != "restore-failed" {
		// The service configuration itself might be unchanged, but local
		// probe specs were rolled back. Pause on recovery as for other edits.
		return &servicemanager.RestartError{
			Stage: failure.Stage, Service: failure.Service, Recovery: "restored", Err: restartErr,
		}
	}
	return restartErr
}
