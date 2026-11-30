package servicemanager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"golang.org/x/sync/errgroup"
	"k8s.io/klog/v2"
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
// were not named. At most one target can prepare a transaction. If the
// candidate may have activated a transaction, its teardown and recovery
// continue even if the request was canceled. A failed restoration blocks
// further reload restarts because previous may no longer describe the running
// configuration.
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
	prepared, transaction, err := prepareRestarts(attempt, targets, previous, candidate)
	if err == nil {
		err = attempt.Err()
	}
	if err != nil {
		failure := restartFailure(err, "prepare", "unchanged")
		if discardErr := transaction.discard(); discardErr != nil {
			return m.failRestartRestore(failure, discardErr)
		}
		return failure
	}

	stage := "stop"
	if err = m.stopServices(attempt, names); err == nil {
		stage = "start"
		err = m.startRestarts(attempt, prepared)
	}
	if transaction.runner != nil && err == nil {
		stage = "commit"
		if err = attempt.Err(); err == nil {
			err = transaction.runner.Commit()
		}
		if err != nil {
			err = &RestartError{
				Stage:   stage,
				Service: transaction.service,
				Err:     fmt.Errorf("commit service %q: %w", transaction.service, err),
			}
		}
	}
	if err == nil {
		if closeErr := transaction.close(); closeErr != nil {
			// The candidate is already committed; reporting a failed apply
			// would leave the caller using the wrong configuration.
			klog.ErrorS(closeErr, "Failed to release committed restart transaction")
		}
		return nil
	}
	failure := restartFailure(err, stage, "unknown")
	restoreFrom := ctx
	candidateMayHaveActivated := transaction.runner != nil && stage != "stop"
	if candidateMayHaveActivated {
		restoreFrom = context.WithoutCancel(ctx)
	} else if discardErr := transaction.discard(); discardErr != nil {
		// No candidate was started. Drop the prepared plan even if the
		// caller canceled the initial stop.
		return m.failRestartRestore(failure, discardErr)
	}
	if restoreFrom.Err() != nil {
		return failure
	}

	restore, cancelRestore := context.WithTimeout(restoreFrom, restartTimeout)
	defer cancelRestore()
	if candidateMayHaveActivated {
		// Stop and join all candidates before restoring any of the resources
		// they might still use. If that fails, leave recovery to startup.
		if stopErr := m.stopServices(restore, names); stopErr != nil {
			return m.failRestartRestore(failure, errors.Join(stopErr, transaction.close()))
		}
		if discardErr := transaction.discard(); discardErr != nil {
			return m.failRestartRestore(failure, discardErr)
		}
	}

	prepared, _, restoreErr := prepareRestarts(restore, targets, nil, previous)
	if restoreErr == nil && !candidateMayHaveActivated {
		restoreErr = m.stopServices(restore, names)
	}
	if restoreErr == nil {
		restoreErr = m.startRestarts(restore, prepared)
	}
	if restoreErr != nil {
		return m.failRestartRestore(failure, restoreErr)
	}
	failure.Recovery = "restored"
	failure.Err = fmt.Errorf("previous configuration restored: %w", failure.Err)
	return failure
}

func (m *ServiceManager) failRestartRestore(failure *RestartError, err error) *RestartError {
	m.restartErr = err
	failure.Recovery = "restore-failed"
	failure.Err = errors.Join(failure.Err, fmt.Errorf("restore previous configuration (requires MicroShift restart): %w", err))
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

type restartTransaction struct {
	service string
	runner  TransactionalRunner
}

func (t restartTransaction) close() error {
	if t.runner != nil {
		if err := t.runner.Close(); err != nil {
			return fmt.Errorf("close transaction for service %q: %w", t.service, err)
		}
	}
	return nil
}

func (t restartTransaction) discard() error {
	if t.runner == nil {
		return nil
	}
	err := t.runner.Rollback()
	if err != nil {
		err = fmt.Errorf("roll back service %q: %w", t.service, err)
	}
	return errors.Join(err, t.close())
}

// A nil previous config selects ordinary preparation for restoration.
func prepareRestarts(ctx context.Context, targets []Service, previous, cfg *config.Config) (map[string]preparedRestart, restartTransaction, error) {
	var transaction restartTransaction
	var preparer RestartPreparer
	if previous != nil {
		for _, service := range targets {
			if restart, ok := service.(RestartPreparer); ok {
				if preparer != nil {
					return nil, restartTransaction{}, fmt.Errorf("cannot restart multiple transactional services: %q and %q", transaction.service, service.Name())
				}
				preparer, transaction.service = restart, service.Name()
			}
		}
	}
	prepared := make(map[string]preparedRestart, len(targets))
	for _, service := range targets {
		if err := ctx.Err(); err != nil {
			return nil, transaction, err
		}
		var runner Runner
		var err error
		if preparer != nil && service.Name() == transaction.service {
			transaction.runner, err = preparer.PrepareRestart(ctx, previous, cfg)
			runner = transaction.runner
			if err == nil && runner == nil {
				err = errors.New("restart preparation returned no transaction")
			}
		} else {
			runner, err = service.PrepareRun(ctx, cfg)
		}
		if err != nil {
			return nil, transaction, &RestartError{
				Stage:   "prepare",
				Service: service.Name(),
				Err:     fmt.Errorf("prepare service %q: %w", service.Name(), err),
			}
		}
		prepared[service.Name()] = preparedRestart{service, runner, make(chan struct{})}
	}
	return prepared, transaction, nil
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
