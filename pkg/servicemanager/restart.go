package servicemanager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"golang.org/x/sync/errgroup"
)

const restartTimeout = time.Minute

// RestartError identifies the stage and, when known, the service that failed.
// RestartServices reports recovery as unchanged, restored, restore-failed, or
// unknown if the request ended before recovery could run.
type RestartError struct {
	Stage    string
	Service  string
	Recovery string
	Err      error
}

func (e *RestartError) Error() string { return e.Err.Error() }
func (e *RestartError) Unwrap() error { return e.Err }

func restartFailure(err error, stage, recovery string) *RestartError {
	failure, ok := err.(*RestartError)
	if !ok {
		failure = &RestartError{Stage: stage, Err: err}
	}
	failure.Recovery = recovery
	return failure
}

// RestartServices prepares all named services before stopping any of them. It
// stops the explicit set in reverse dependency order, then starts ready
// branches concurrently using candidate. It does not select dependents that
// were not named. On failure it attempts to restore previous unless the caller
// canceled the request. A failed restoration blocks further reload restarts
// because previous may no longer describe the running configuration.
func (m *ServiceManager) RestartServices(ctx context.Context, previous, candidate *config.Config, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	if previous == nil || candidate == nil {
		return restartFailure(errors.New("restart requires previous and candidate configurations"), "prepare", "unchanged")
	}
	if !m.lifecycleMu.TryLock() {
		return restartFailure(errors.New("a service lifecycle operation is already in progress"), "prepare", "unchanged")
	}
	defer m.lifecycleMu.Unlock()
	if m.restartErr != nil {
		err := fmt.Errorf("previous configuration could not be restored; restart MicroShift before reloading: %w", m.restartErr)
		return restartFailure(err, "prepare", "restore-failed")
	}

	targets, err := m.restartTargets(names)
	if err != nil {
		return restartFailure(err, "prepare", "unchanged")
	}
	attempt, cancel := context.WithTimeout(ctx, restartTimeout)
	defer cancel()
	prepared, err := prepareRestarts(attempt, targets, candidate)
	if err != nil {
		return restartFailure(err, "prepare", "unchanged")
	}
	if err := attempt.Err(); err != nil {
		return restartFailure(err, "prepare", "unchanged")
	}

	stage := "stop"
	if err = m.stopServices(attempt, names); err == nil {
		stage = "start"
		err = m.startRestarts(attempt, prepared)
	}
	if err == nil {
		return nil
	}
	failure := restartFailure(err, stage, "unknown")
	if ctx.Err() != nil {
		return failure
	}

	restore, cancelRestore := context.WithTimeout(ctx, restartTimeout)
	defer cancelRestore()
	prepared, restoreErr := prepareRestarts(restore, targets, previous)
	if restoreErr == nil {
		restoreErr = m.stopServices(restore, names)
	}
	if restoreErr == nil {
		restoreErr = m.startRestarts(restore, prepared)
	}
	if restoreErr != nil {
		m.restartErr = restoreErr
		failure.Recovery = "restore-failed"
		failure.Err = errors.Join(failure.Err, fmt.Errorf("restore previous configuration (requires MicroShift restart): %w", restoreErr))
		return failure
	}
	failure.Recovery = "restored"
	failure.Err = fmt.Errorf("previous configuration restored: %w", failure.Err)
	return failure
}

// restartTargets verifies the full request before preparation or cancellation.
func (m *ServiceManager) restartTargets(names []string) ([]Service, error) {
	m.runsMu.RLock()
	defer m.runsMu.RUnlock()
	if m.runCtx == nil {
		return nil, errors.New("services are not ready")
	}
	if err := m.runCtx.Err(); err != nil {
		return nil, fmt.Errorf("service manager is shutting down: %w", err)
	}
	targets := make([]Service, 0, len(names))
	selected := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, ok := selected[name]; ok {
			continue
		}
		service, ok := m.serviceMap[name]
		if !ok {
			return nil, fmt.Errorf("unknown service %q", name)
		}
		targets = append(targets, service)
		selected[name] = struct{}{}
	}
	for _, service := range targets {
		for _, dependency := range service.Dependencies() {
			if _, restarting := selected[dependency]; !restarting && !m.runs[dependency].isReady() {
				return nil, &RestartError{
					Stage:   "prepare",
					Service: service.Name(),
					Err:     fmt.Errorf("cannot restart service %q: dependency %q is not ready", service.Name(), dependency),
				}
			}
		}
	}
	return targets, nil
}

type preparedRestart struct {
	service Service
	runner  Runner
	ready   chan struct{}
}

func prepareRestarts(ctx context.Context, targets []Service, cfg *config.Config) (map[string]preparedRestart, error) {
	prepared := make(map[string]preparedRestart, len(targets))
	for _, service := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		runner, err := service.PrepareRun(ctx, cfg)
		if err != nil {
			return nil, &RestartError{
				Stage:   "prepare",
				Service: service.Name(),
				Err:     fmt.Errorf("prepare service %q: %w", service.Name(), err),
			}
		}
		prepared[service.Name()] = preparedRestart{service, runner, make(chan struct{})}
	}
	return prepared, nil
}

func (m *ServiceManager) startRestarts(ctx context.Context, prepared map[string]preparedRestart) error {
	group, ctx := errgroup.WithContext(ctx)
	for _, target := range prepared {
		group.Go(func() error {
			for _, dependency := range target.service.Dependencies() {
				if staged, ok := prepared[dependency]; ok {
					if err := waitForReady(ctx, staged.ready); err != nil {
						return err
					}
				}
			}
			if err := m.startPreparedService(ctx, target.service, target.runner); err != nil {
				return &RestartError{Stage: "start", Service: target.service.Name(), Err: err}
			}
			close(target.ready)
			return nil
		})
	}
	return group.Wait()
}
