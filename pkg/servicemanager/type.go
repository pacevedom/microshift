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
