package servicemanager

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager/startuprecorder"
	"github.com/stretchr/testify/require"
)

func TestRestartServices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewServiceManager(startuprecorder.New())
		previous, candidate, invalid := &config.Config{}, &config.Config{}, &config.Config{}
		candidate.Ingress.Status = config.StatusRemoved
		prepareErr := errors.New("could not prepare child")
		type launch struct {
			name string
			cfg  *config.Config
			ctx  context.Context
		}
		launched := make(chan launch, 8)
		rootReady := make(chan struct{})
		for _, svc := range []*GenericService{
			NewGenericService("root", nil, nil),
			NewGenericService("child", []string{"root"}, nil),
			NewGenericService("independent", nil, nil),
			NewGenericService("untouched", []string{"root"}, nil),
		} {
			require.NoError(t, m.AddService(preparingService{
				GenericService: svc,
				prepare: func(cfg *config.Config) (Runner, error) {
					if cfg == invalid && svc.Name() == "child" {
						return nil, prepareErr
					}
					return RunFunc(func(ctx context.Context, ready, stopped chan<- struct{}) error {
						defer close(stopped)
						launched <- launch{svc.Name(), cfg, ctx}
						if cfg == candidate && svc.Name() == "root" {
							select {
							case <-rootReady:
							case <-ctx.Done():
								return ctx.Err()
							}
						}
						close(ready)
						<-ctx.Done()
						return ctx.Err()
					}), nil
				},
			}))
		}
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready, stopped := make(chan struct{}), make(chan struct{})
		go func() { _ = m.Run(parent, previous, ready, stopped) }()
		<-ready
		original := make(map[string]context.Context)
		for range 4 {
			run := <-launched
			original[run.name] = run.ctx
		}

		err := m.RestartServices(t.Context(), previous, invalid, "root", "child")
		require.ErrorIs(t, err, prepareErr)
		var failure *RestartError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, "prepare", failure.Stage)
		require.Equal(t, "child", failure.Service)
		require.Equal(t, "unchanged", failure.Recovery)
		require.NoError(t, original["root"].Err(), "preparation failure must not stop an earlier target")
		require.NoError(t, original["child"].Err())
		require.ErrorContains(t, m.RestartServices(t.Context(), previous, candidate, "root", "not-registered"), "not-registered")
		require.NoError(t, original["root"].Err(), "unknown target must not stop a known target")

		result := make(chan error, 1)
		go func() { result <- m.RestartServices(t.Context(), previous, candidate, "child", "root", "independent") }()
		a, b := <-launched, <-launched
		require.ElementsMatch(t, []string{"root", "independent"}, []string{a.name, b.name})
		require.Same(t, candidate, a.cfg)
		require.Same(t, candidate, b.cfg)
		require.ErrorIs(t, original["child"].Err(), context.Canceled, "stop batch must finish before replacement starts")
		require.ErrorContains(t, m.StopServices(t.Context(), "untouched"), "operation is already in progress")
		close(rootReady)
		child := <-launched
		require.Equal(t, "child", child.name)
		require.Same(t, candidate, child.cfg)
		require.NoError(t, <-result)
		require.NoError(t, original["untouched"].Err(), "an unselected dependent must stay up")
		cancel()
		<-stopped
	})
}

func TestRestartServicesRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewServiceManager(startuprecorder.New())
		previous := &config.Config{Ingress: config.IngressConfig{Status: config.StatusManaged}}
		candidate := &config.Config{Ingress: config.IngressConfig{Status: config.StatusRemoved}}
		startupErr := errors.New("router reconcile failed")
		restoreErr := errors.New("router could not be restored")
		failRestore := false
		states := make(chan config.IngressStatusEnum, 3)
		require.NoError(t, m.AddService(preparingService{
			GenericService: NewGenericService("infrastructure-services-manager", nil, nil),
			prepare: func(cfg *config.Config) (Runner, error) {
				return RunFunc(func(_ context.Context, ready, stopped chan<- struct{}) error {
					defer close(stopped)
					states <- cfg.Ingress.Status
					if cfg == candidate {
						return startupErr
					}
					if failRestore {
						return restoreErr
					}
					close(ready)
					return nil // Completed one-shot runs must still be restartable.
				}), nil
			},
		}))
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready, stopped := make(chan struct{}), make(chan struct{})
		go func() { _ = m.Run(parent, previous, ready, stopped) }()
		<-ready
		require.Equal(t, config.StatusManaged, <-states)
		err := m.RestartServices(t.Context(), previous, candidate, "infrastructure-services-manager")
		require.ErrorIs(t, err, startupErr)
		require.ErrorContains(t, err, "previous configuration restored")
		var failure *RestartError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, "start", failure.Stage)
		require.Equal(t, "infrastructure-services-manager", failure.Service)
		require.Equal(t, "restored", failure.Recovery)
		require.Equal(t, config.StatusRemoved, <-states)
		require.Equal(t, config.StatusManaged, <-states)
		synctest.Wait()
		require.Empty(t, m.ErrChan(), "failure before readiness must not shut down MicroShift")

		failRestore = true
		err = m.RestartServices(t.Context(), previous, candidate, "infrastructure-services-manager")
		require.ErrorIs(t, err, startupErr)
		require.ErrorIs(t, err, restoreErr)
		require.ErrorAs(t, err, &failure)
		require.Equal(t, "start", failure.Stage)
		require.Equal(t, "infrastructure-services-manager", failure.Service)
		require.Equal(t, "restore-failed", failure.Recovery)
		require.Equal(t, config.StatusRemoved, <-states)
		require.Equal(t, config.StatusManaged, <-states)
		err = m.RestartServices(t.Context(), previous, candidate, "infrastructure-services-manager")
		require.ErrorContains(t, err, "previous configuration could not be restored")
		require.ErrorAs(t, err, &failure)
		require.Equal(t, "restore-failed", failure.Recovery)
		require.Empty(t, states, "subsequent reloads must not launch any service after a failed restore")
		cancel()
		<-stopped
	})
}
