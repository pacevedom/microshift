package servicemanager

import (
	"context"
	"fmt"

	"github.com/openshift/microshift/pkg/config"
)

type RunFunc func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error

func (run RunFunc) Run(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
	return run(ctx, ready, stopped)
}

type GenericService struct {
	name string
	deps []string

	run RunFunc
}

func NewGenericService(name string, dependencies []string, run RunFunc) *GenericService {
	return &GenericService{
		name: name,
		deps: dependencies,
		run:  run,
	}
}
func (s *GenericService) Name() string           { return s.name }
func (s *GenericService) Dependencies() []string { return s.deps }

func (s *GenericService) PrepareRun(_ context.Context, _ *config.Config) (Runner, error) {
	if s.run == nil {
		return nil, fmt.Errorf("no run function defined for '%s'", s.Name())
	}
	return s.run, nil
}
