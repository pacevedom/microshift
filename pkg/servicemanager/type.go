package servicemanager

import (
	"context"

	"github.com/openshift/microshift/pkg/config"
)

type Runner interface {
	Run(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error
}

type Service interface {
	Name() string
	Dependencies() []string
	// PrepareRun builds the runner for one invocation without modifying the
	// service definition or changing files or resources used by a live run.
	// Runner.Run owns launch-time side effects and teardown.
	PrepareRun(ctx context.Context, cfg *config.Config) (Runner, error)
}

// RestartPreparer optionally prepares a transaction for a scoped restart.
// Preparation must not change resources used by a live run. Normal starts
// and restoration use Service.PrepareRun.
type RestartPreparer interface {
	PrepareRestart(ctx context.Context, previous, candidate *config.Config) (TransactionalRunner, error)
}

// TransactionalRunner activates prepared changes in Run, after the old runs
// have stopped, and must signal readiness only after activation succeeds.
type TransactionalRunner interface {
	Runner
	// Commit finalizes the changes after every target signals readiness. An
	// unsuccessful Commit must leave the changes rollbackable.
	Commit() error
	// Rollback discards the prepared changes or restores the previous state.
	// It is safe before activation, is called only after candidate teardown,
	// and must work even after the preparation context has been canceled.
	Rollback() error
	// Close releases resources without changing transactional state. In
	// particular, it must leave durable recovery data intact if rollback was
	// unsafe or unsuccessful.
	Close() error
}
