package servicemanager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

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

type restartPreparingService struct {
	Service
	prepareRestart func(context.Context, *config.Config, *config.Config) (TransactionalRunner, error)
}

func (s restartPreparingService) PrepareRestart(ctx context.Context, previous, candidate *config.Config) (TransactionalRunner, error) {
	return s.prepareRestart(ctx, previous, candidate)
}

type testRestartTransaction struct {
	Runner
	commit   func() error
	rollback func() error
	close    func() error
}

func (r testRestartTransaction) Commit() error   { return r.commit() }
func (r testRestartTransaction) Rollback() error { return r.rollback() }
func (r testRestartTransaction) Close() error    { return r.close() }

func TestRestartServicesTransaction(t *testing.T) {
	prepareErr := errors.New("cannot prepare candidate consumer")
	startErr := errors.New("candidate cannot become ready")
	commitErr := errors.New("commit failed")
	rollbackErr := errors.New("rollback failed")
	for _, tc := range []struct {
		name            string
		prepareFail     bool
		stopTimeout     bool
		startFail       bool
		commitFail      bool
		rollbackFail    bool
		cancelRequest   bool
		teardownTimeout bool
		multiple        bool
		wantErr         error
		wantRecovery    string
		wantFile        string
		wantEvents      []string
	}{
		{
			name: "commit after consumer readiness", wantFile: "candidate",
			wantEvents: []string{"prepare transaction", "consumer ready", "commit", "close"},
		}, {
			name: "prepare failure discards the plan", prepareFail: true,
			wantErr: prepareErr, wantRecovery: "unchanged", wantFile: "previous",
			wantEvents: []string{"prepare transaction", "rollback", "close"},
		}, {
			name: "initial stop timeout never activates the plan", stopTimeout: true,
			wantErr: context.DeadlineExceeded, wantRecovery: "restored", wantFile: "previous",
			wantEvents: []string{"prepare transaction", "rollback", "close", "prepare previous", "run previous"},
		}, {
			name: "start failure restores before preparing previous", startFail: true,
			wantErr: startErr, wantRecovery: "restored", wantFile: "previous",
			wantEvents: []string{"prepare transaction", "candidate exited", "rollback", "close", "prepare previous", "run previous"},
		}, {
			name: "commit failure restores previous", commitFail: true,
			wantErr: commitErr, wantRecovery: "restored", wantFile: "previous",
			wantEvents: []string{"prepare transaction", "consumer ready", "commit", "candidate exited", "rollback", "close", "prepare previous", "run previous"},
		}, {
			name: "request cancellation still joins and restores", cancelRequest: true,
			wantErr: context.Canceled, wantRecovery: "restored", wantFile: "previous",
			wantEvents: []string{"prepare transaction", "candidate exited", "rollback", "close", "prepare previous", "run previous"},
		}, {
			name: "candidate teardown timeout leaves files intact", cancelRequest: true, teardownTimeout: true,
			wantErr: context.DeadlineExceeded, wantRecovery: "restore-failed", wantFile: "candidate",
			wantEvents: []string{"prepare transaction", "close"},
		}, {
			name: "rollback failure leaves previous stopped", startFail: true, rollbackFail: true,
			wantErr: rollbackErr, wantRecovery: "restore-failed", wantFile: "candidate",
			wantEvents: []string{"prepare transaction", "candidate exited", "rollback", "close"},
		}, {
			name: "multiple transactions are rejected before preparation", multiple: true,
			wantRecovery: "unchanged", wantFile: "previous", wantEvents: []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "credentials")
			write := func(value string) error { return os.WriteFile(path, []byte(value), 0600) }
			check := func(want string) error {
				got, err := os.ReadFile(path)
				if err == nil && string(got) != want {
					return fmt.Errorf("credentials = %q, want %q", got, want)
				}
				return err
			}
			require.NoError(t, write("previous"))
			synctest.Test(t, func(t *testing.T) {
				m := NewServiceManager(startuprecorder.New())
				previous, candidate := &config.Config{}, &config.Config{}
				events := make(chan string, 16)
				candidateStarted := make(chan error, 1)
				allowReady, allowExit := make(chan struct{}), make(chan struct{}, 1)
				prepareTransaction := func(_ context.Context, from, to *config.Config) (TransactionalRunner, error) {
					events <- "prepare transaction"
					if from != previous || to != candidate {
						return nil, errors.New("unexpected restart configurations")
					}
					activated := false
					return testRestartTransaction{
						Runner: RunFunc(func(_ context.Context, ready, stopped chan<- struct{}) error {
							defer close(stopped)
							if err := write("candidate"); err != nil {
								return err
							}
							activated = true
							close(ready)
							return nil
						}),
						commit: func() error {
							events <- "commit"
							if tc.commitFail {
								return commitErr
							}
							return check("candidate")
						},
						rollback: func() error {
							events <- "rollback"
							if tc.rollbackFail {
								return rollbackErr
							}
							if !activated {
								return nil
							}
							return write("previous")
						},
						close: func() error {
							events <- "close"
							return nil
						},
					}, check("previous")
				}
				require.NoError(t, m.AddService(restartPreparingService{
					Service: NewGenericService("credentials", nil, func(_ context.Context, ready, stopped chan<- struct{}) error {
						close(ready)
						close(stopped)
						return nil
					}),
					prepareRestart: prepareTransaction,
				}))
				firstConsumer := true
				var consumer Service = preparingService{
					GenericService: NewGenericService("consumer", []string{"credentials"}, nil),
					prepare: func(cfg *config.Config) (Runner, error) {
						if err := check("previous"); err != nil {
							return nil, err
						}
						initial := firstConsumer
						firstConsumer = false
						if cfg == previous {
							events <- "prepare previous"
						} else if tc.prepareFail {
							return nil, prepareErr
						}
						return RunFunc(func(ctx context.Context, ready, stopped chan<- struct{}) error {
							defer close(stopped)
							if cfg == candidate {
								defer func() { events <- "candidate exited" }()
								err := check("candidate")
								candidateStarted <- err
								if err != nil {
									return err
								}
								select {
								case <-allowReady:
									if tc.startFail {
										return startErr
									}
								case <-ctx.Done():
									<-allowExit
									return ctx.Err()
								}
								events <- "consumer ready"
							} else {
								if err := check("previous"); err != nil {
									return err
								}
								events <- "run previous"
							}
							close(ready)
							<-ctx.Done()
							if tc.stopTimeout && initial {
								time.Sleep(restartTimeout + time.Second)
							}
							return ctx.Err()
						}), nil
					},
				}
				if tc.multiple {
					consumer = restartPreparingService{Service: consumer, prepareRestart: prepareTransaction}
				}
				require.NoError(t, m.AddService(consumer))
				managerCtx, cancelManager := context.WithCancel(t.Context())
				ready, stopped := make(chan struct{}), make(chan struct{})
				go func() { _ = m.Run(managerCtx, previous, ready, stopped) }()
				defer func() {
					close(allowExit)
					cancelManager()
					<-stopped
				}()
				<-ready
				require.Equal(t, "prepare previous", <-events)
				require.Equal(t, "run previous", <-events)

				request, cancelRequest := context.WithCancel(t.Context())
				defer cancelRequest()
				result := make(chan error, 1)
				go func() { result <- m.RestartServices(request, previous, candidate, "credentials", "consumer") }()
				if !tc.prepareFail && !tc.stopTimeout && !tc.multiple {
					require.NoError(t, <-candidateStarted)
					synctest.Wait()
					require.Len(t, events, 1, "candidate consumer is not ready; commit must wait")
					if tc.cancelRequest {
						cancelRequest()
						if !tc.teardownTimeout {
							synctest.Wait()
							require.Empty(t, result, "candidate has not joined")
							require.NoError(t, check("candidate"), "rollback must wait for candidate teardown")
							allowExit <- struct{}{}
						}
					} else {
						close(allowReady)
					}
				}

				err := <-result
				if tc.wantRecovery == "" {
					require.NoError(t, err)
				} else {
					var failure *RestartError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, tc.wantRecovery, failure.Recovery)
					if tc.multiple {
						require.ErrorContains(t, err, "cannot restart multiple transactional services")
					} else {
						require.ErrorIs(t, err, tc.wantErr)
					}
					if tc.wantRecovery == "restore-failed" {
						err := m.RestartServices(t.Context(), previous, candidate, "credentials", "consumer")
						require.ErrorContains(t, err, "previous configuration could not be restored")
					}
				}
				require.NoError(t, check(tc.wantFile))
				gotEvents := make([]string, 0, len(events))
				for len(events) != 0 {
					gotEvents = append(gotEvents, <-events)
				}
				require.Equal(t, tc.wantEvents, gotEvents)
			})
		})
	}
}
