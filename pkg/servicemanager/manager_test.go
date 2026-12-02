package servicemanager

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager/startuprecorder"
	"github.com/openshift/microshift/pkg/util/sigchannel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type serviceTest struct {
	service Service
	out     error
}
type serviceGraphTest []serviceTest

func TestAddService(t *testing.T) {
	var tests = []serviceGraphTest{
		{
			serviceTest{service: nil, out: errors.New("service must not be <nil>")},
		},
		{
			serviceTest{service: NewGenericService("foo", nil, nil), out: nil},
		},
		{
			serviceTest{service: NewGenericService("foo", nil, nil), out: nil},
			serviceTest{service: NewGenericService("bar", []string{"foo"}, nil), out: nil},
		},
		{
			serviceTest{service: NewGenericService("foo", nil, nil), out: nil},
			serviceTest{service: NewGenericService("foo", nil, nil), out: errors.New("service 'foo' added more than once")},
		},
		{
			serviceTest{service: NewGenericService("bar", []string{"foo"}, nil), out: errors.New("dependecy 'foo' of service 'bar' not yet defined")},
			serviceTest{service: NewGenericService("foo", nil, nil), out: nil},
		},
	}

	for _, test := range tests {
		s := startuprecorder.New()
		m := NewServiceManager(s)
		for _, servicetest := range test {
			got := "<nil>"
			if err := m.AddService(servicetest.service); err != nil {
				got = err.Error()
			}
			want := "<nil>"
			if err := servicetest.out; err != nil {
				want = err.Error()
			}
			if want != got {
				t.Errorf("got: %v; want: %v", got, want)
			}
		}
	}
}

type preparingService struct {
	*GenericService
	prepare func(*config.Config) (Runner, error)
}

func (s preparingService) PrepareRun(_ context.Context, cfg *config.Config) (Runner, error) {
	return s.prepare(cfg)
}

func TestRunUsesPreparedConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewServiceManager(startuprecorder.New())
		cfg := &config.Config{}
		cfg.Etcd.MemoryLimitMB = 256
		value := make(chan uint64, 1)
		require.NoError(t, m.AddService(preparingService{
			GenericService: NewGenericService("configured", nil, nil),
			prepare: func(cfg *config.Config) (Runner, error) {
				limit := cfg.Etcd.MemoryLimitMB
				return RunFunc(func(ctx context.Context, ready, stopped chan<- struct{}) error {
					defer close(stopped)
					value <- limit
					close(ready)
					<-ctx.Done()
					return ctx.Err()
				}), nil
			},
		}))

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready, stopped := make(chan struct{}), make(chan struct{})
		result := make(chan error, 1)
		go func() { result <- m.Run(ctx, cfg, ready, stopped) }()
		<-ready
		require.Equal(t, uint64(256), <-value)
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
	})
}

func TestPreparationErrorPreventsStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewServiceManager(startuprecorder.New())
		launched := make(chan struct{})
		require.NoError(t, m.AddService(NewGenericService("first", nil, func(_ context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			close(launched)
			close(ready)
			return nil
		})))
		configErr := errors.New("invalid configuration")
		require.NoError(t, m.AddService(preparingService{
			GenericService: NewGenericService("invalid", nil, nil),
			prepare:        func(*config.Config) (Runner, error) { return nil, configErr },
		}))

		ready, stopped := make(chan struct{}), make(chan struct{})
		err := m.Run(t.Context(), &config.Config{}, ready, stopped)
		require.ErrorIs(t, err, configErr)
		require.ErrorContains(t, err, `"invalid"`)
		synctest.Wait()
		require.False(t, sigchannel.IsClosed(launched), "a failed preparation must not leave a partially started manager")
		require.False(t, sigchannel.IsClosed(ready))
		require.True(t, sigchannel.IsClosed(stopped))
	})
}

func TestBootStartsIndependentBranchWhileDependencyWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewServiceManager(startuprecorder.New())
		gate := make(chan struct{})
		blocked, independent := make(chan struct{}), make(chan struct{})
		require.NoError(t, m.AddService(NewGenericService("prerequisite", nil, func(ctx context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			select {
			case <-gate:
				close(ready)
			case <-ctx.Done():
			}
			return ctx.Err()
		})))
		require.NoError(t, m.AddService(NewGenericService("blocked", []string{"prerequisite"}, func(_ context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			close(blocked)
			close(ready)
			return nil
		})))
		require.NoError(t, m.AddService(NewGenericService("independent", nil, func(_ context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			close(independent)
			close(ready)
			return nil
		})))

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready, stopped := make(chan struct{}), make(chan struct{})
		result := make(chan error, 1)
		go func() { result <- m.Run(ctx, &config.Config{}, ready, stopped) }()

		synctest.Wait()
		require.True(t, sigchannel.IsClosed(independent), "an independent service must not wait for an earlier branch")
		require.False(t, sigchannel.IsClosed(blocked))
		require.False(t, sigchannel.IsClosed(ready))

		close(gate)
		synctest.Wait()
		require.True(t, sigchannel.IsClosed(blocked))
		require.True(t, sigchannel.IsClosed(ready))
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
	})
}

func TestBootWaitsForAllPrerequisites(t *testing.T) {
	for _, firstReady := range []string{"first", "second"} {
		t.Run(firstReady+" ready first", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := NewServiceManager(startuprecorder.New())
				gates := make(map[string]chan struct{}, 2)
				for _, name := range []string{"first", "second"} {
					gate := make(chan struct{})
					gates[name] = gate
					require.NoError(t, m.AddService(NewGenericService(name, nil, func(ctx context.Context, ready, stopped chan<- struct{}) error {
						defer close(stopped)
						select {
						case <-gate:
							close(ready)
						case <-ctx.Done():
						}
						return ctx.Err()
					})))
				}
				entered := make(chan struct{})
				require.NoError(t, m.AddService(NewGenericService("dependent", []string{"first", "second"}, func(_ context.Context, ready, stopped chan<- struct{}) error {
					defer close(stopped)
					close(entered)
					close(ready)
					return nil
				})))

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ready, stopped := make(chan struct{}), make(chan struct{})
				result := make(chan error, 1)
				go func() { result <- m.Run(ctx, &config.Config{}, ready, stopped) }()

				close(gates[firstReady])
				synctest.Wait()
				require.False(t, sigchannel.IsClosed(entered), "one ready prerequisite is insufficient")
				require.False(t, sigchannel.IsClosed(ready))

				for name, gate := range gates {
					if name != firstReady {
						close(gate)
					}
				}
				synctest.Wait()
				require.True(t, sigchannel.IsClosed(entered), "completed one-shot prerequisites still satisfy readiness")
				require.True(t, sigchannel.IsClosed(ready))
				cancel()
				require.ErrorIs(t, <-result, context.Canceled)
			})
		})
	}
}

func TestBootCancellationDoesNotEnterBlockedRunner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewServiceManager(startuprecorder.New())
		prerequisiteStarted, finishTeardown := make(chan struct{}), make(chan struct{})
		require.NoError(t, m.AddService(NewGenericService("prerequisite", nil, func(ctx context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			close(prerequisiteStarted)
			<-ctx.Done()
			close(ready)
			<-finishTeardown
			return ctx.Err()
		})))
		entered := make(chan struct{})
		require.NoError(t, m.AddService(NewGenericService("blocked", []string{"prerequisite"}, func(_ context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			close(entered)
			close(ready)
			return nil
		})))

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready, stopped := make(chan struct{}), make(chan struct{})
		result := make(chan error, 1)
		go func() { result <- m.Run(ctx, &config.Config{}, ready, stopped) }()

		<-prerequisiteStarted
		synctest.Wait()
		assert.False(t, sigchannel.IsClosed(entered))
		cancel()
		synctest.Wait()
		assert.False(t, sigchannel.IsClosed(stopped), "shutdown must join the active runner's teardown")
		close(finishTeardown)

		require.ErrorIs(t, <-result, context.Canceled)
		require.True(t, sigchannel.IsClosed(stopped))
		require.False(t, sigchannel.IsClosed(ready))
		require.False(t, sigchannel.IsClosed(entered), "readiness during cancellation must not launch blocked runners")
	})
}

func TestBootDoesNotEnterRunnerAfterPrerequisiteFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewServiceManager(startuprecorder.New())
		fail, lastReady := make(chan struct{}), make(chan struct{})
		startupErr := errors.New("prerequisite failed")
		require.NoError(t, m.AddService(NewGenericService("first", nil, func(ctx context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			close(ready)
			select {
			case <-fail:
				return startupErr
			case <-ctx.Done():
				return ctx.Err()
			}
		})))
		require.NoError(t, m.AddService(NewGenericService("last", nil, func(ctx context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			select {
			case <-lastReady:
				close(ready)
			case <-ctx.Done():
			}
			return ctx.Err()
		})))
		entered := make(chan struct{})
		require.NoError(t, m.AddService(NewGenericService("blocked", []string{"first", "last"}, func(_ context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			close(entered)
			close(ready)
			return nil
		})))

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready, stopped := make(chan struct{}), make(chan struct{})
		result := make(chan error, 1)
		go func() { result <- m.Run(ctx, &config.Config{}, ready, stopped) }()

		synctest.Wait()
		close(fail)
		synctest.Wait()
		select {
		case err := <-m.ErrChan():
			require.ErrorIs(t, err, startupErr)
		default:
			t.Fatal("expected the original boot failure")
		}
		close(lastReady)
		synctest.Wait()
		require.False(t, sigchannel.IsClosed(entered), "a prerequisite that was ready and then failed cannot unblock the runner")
		require.False(t, sigchannel.IsClosed(ready))
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
	})
}

func TestBootAcceptsReadyOneShotDuringAsynchronousTeardown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewServiceManager(startuprecorder.New())
		tearingDown, releaseTeardown := make(chan struct{}), make(chan struct{})
		var release sync.Once
		finishTeardown := func() { release.Do(func() { close(releaseTeardown) }) }
		defer finishTeardown()
		require.NoError(t, m.AddService(NewGenericService("one-shot", nil, func(ctx context.Context, ready, stopped chan<- struct{}) error {
			go func() {
				<-ctx.Done()
				close(tearingDown)
				<-releaseTeardown
				close(stopped)
			}()
			close(ready)
			return nil
		})))
		lastReady := make(chan struct{})
		require.NoError(t, m.AddService(NewGenericService("last", nil, func(ctx context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			select {
			case <-lastReady:
				close(ready)
			case <-ctx.Done():
			}
			return ctx.Err()
		})))
		entered := make(chan struct{})
		require.NoError(t, m.AddService(NewGenericService("dependent", []string{"one-shot", "last"}, func(_ context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			close(entered)
			close(ready)
			return nil
		})))

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready, stopped := make(chan struct{}), make(chan struct{})
		result := make(chan error, 1)
		go func() { result <- m.Run(ctx, &config.Config{}, ready, stopped) }()

		<-tearingDown
		close(lastReady)
		synctest.Wait()
		require.True(t, sigchannel.IsClosed(entered), "a successful one-shot remains ready after its runner context is canceled for teardown")
		require.True(t, sigchannel.IsClosed(ready))

		cancel()
		synctest.Wait()
		require.False(t, sigchannel.IsClosed(stopped), "shutdown still waits for the one-shot's teardown")
		finishTeardown()
		require.ErrorIs(t, <-result, context.Canceled)
	})
}

func TestRunStaysAvailableAfterScopedStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewServiceManager(startuprecorder.New())
		require.NoError(t, m.AddService(NewGenericService("initializer", nil, func(_ context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
			close(ready)
			close(stopped)
			return nil
		})))
		require.NoError(t, m.AddService(NewGenericService("leaf", []string{"initializer"}, func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
			defer close(stopped)
			close(ready)
			<-ctx.Done()
			return ctx.Err()
		})))

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready, stopped := make(chan struct{}), make(chan struct{})
		result := make(chan error, 1)
		go func() { result <- m.Run(ctx, &config.Config{}, ready, stopped) }()
		<-ready

		require.NoError(t, m.StopServices(t.Context(), "leaf"))
		synctest.Wait()
		require.False(t, sigchannel.IsClosed(stopped), "a scoped stop must not end the service manager")

		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		require.True(t, sigchannel.IsClosed(stopped))
	})
}

func TestStartServiceInIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewServiceManager(startuprecorder.New())
		require.NoError(t, m.AddService(NewGenericService("initializer", nil, func(_ context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			close(ready)
			return nil
		})))
		runUntilCanceled := func(ctx context.Context, ready, stopped chan<- struct{}) error {
			defer close(stopped)
			close(ready)
			<-ctx.Done()
			return ctx.Err()
		}
		require.NoError(t, m.AddService(NewGenericService("prerequisite", nil, runUntilCanceled)))
		type invocation struct {
			ctx   context.Context
			limit uint64
		}
		invocations := make(chan invocation, 2)
		allowReady := make(chan struct{})
		require.NoError(t, m.AddService(preparingService{
			GenericService: NewGenericService("target", []string{"initializer", "prerequisite"}, nil),
			prepare: func(cfg *config.Config) (Runner, error) {
				limit := cfg.Etcd.MemoryLimitMB
				return RunFunc(func(ctx context.Context, ready, stopped chan<- struct{}) error {
					defer close(stopped)
					invocations <- invocation{ctx: ctx, limit: limit}
					if limit == 512 {
						select {
						case <-allowReady:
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
		descendants := make(chan context.Context, 2)
		require.NoError(t, m.AddService(NewGenericService("descendant", []string{"target"}, func(ctx context.Context, ready, stopped chan<- struct{}) error {
			descendants <- ctx
			return runUntilCanceled(ctx, ready, stopped)
		})))

		cfg := &config.Config{}
		cfg.Etcd.MemoryLimitMB = 256
		nextCfg := &config.Config{}
		nextCfg.Etcd.MemoryLimitMB = 512
		parent, cancelParent := context.WithCancel(t.Context())
		defer cancelParent()
		ready, stopped := make(chan struct{}), make(chan struct{})
		go func() { _ = m.Run(parent, cfg, ready, stopped) }()
		<-ready
		original, descendant := <-invocations, <-descendants

		require.ErrorContains(t, m.StartService(t.Context(), "target", cfg), "still running or stopping")
		require.NoError(t, m.StopServices(t.Context(), "target", "prerequisite"))
		require.ErrorIs(t, original.ctx.Err(), context.Canceled)
		require.ErrorContains(t, m.StartService(t.Context(), "target", nextCfg), `dependency "prerequisite" is not ready`)
		require.NoError(t, m.StartService(t.Context(), "prerequisite", cfg))

		req, cancelReq := context.WithCancel(t.Context())
		defer cancelReq()
		result := make(chan error, 1)
		go func() { result <- m.StartService(req, "target", nextCfg) }()
		replacement := <-invocations
		require.Equal(t, uint64(512), replacement.limit)
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("StartService returned before replacement readiness: %v", err)
		default:
		}
		close(allowReady)
		require.NoError(t, <-result)
		cancelReq()
		require.NoError(t, replacement.ctx.Err(), "successful start remains live after the request ends")
		require.NoError(t, descendant.Err(), "starting the target must leave its descendant alone")
		require.Empty(t, descendants, "starting the target must not relaunch its descendant")

		require.NoError(t, m.StopAll(t.Context()))
		require.ErrorIs(t, replacement.ctx.Err(), context.Canceled, "StopAll must stop the replacement run")
		cancelParent()
		<-stopped
	})
}

func TestStartServiceUnreadyRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "request canceled", err: context.Canceled},
		{name: "runner failed", err: errors.New("could not initialize")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := NewServiceManager(startuprecorder.New())
				cfg := &config.Config{}
				failCfg := &config.Config{}
				launch, fail := make(chan struct{}), make(chan struct{})
				require.NoError(t, m.AddService(preparingService{
					GenericService: NewGenericService("target", nil, nil),
					prepare: func(cfg *config.Config) (Runner, error) {
						return RunFunc(func(ctx context.Context, ready, stopped chan<- struct{}) error {
							defer close(stopped)
							if cfg == failCfg {
								close(launch)
								select {
								case <-fail:
									return tc.err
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
				parent, cancelParent := context.WithCancel(t.Context())
				defer cancelParent()
				ready, stopped := make(chan struct{}), make(chan struct{})
				go func() { _ = m.Run(parent, cfg, ready, stopped) }()
				<-ready
				require.NoError(t, m.StopServices(t.Context(), "target"))

				req, cancelReq := context.WithCancel(t.Context())
				defer cancelReq()
				result := make(chan error, 1)
				go func() { result <- m.StartService(req, "target", failCfg) }()
				<-launch
				if tc.err == context.Canceled {
					cancelReq()
				} else {
					close(fail)
				}
				require.ErrorIs(t, <-result, tc.err)
				synctest.Wait()
				select {
				case err := <-m.ErrChan():
					t.Fatalf("an unready runtime start must not shut down MicroShift: %v", err)
				default:
				}
				require.NoError(t, m.StartService(t.Context(), "target", cfg), "a failed start must leave the service restartable")
				cancelParent()
				<-stopped
			})
		})
	}
}

func TestRunCancellation(t *testing.T) {
	var wg sync.WaitGroup
	defer wg.Wait()

	var runToCompletionFunc = func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
		defer close(stopped)

		<-time.After(time.Second)
		close(ready)
		<-ctx.Done()
		wg.Done()

		return nil
	}

	s := startuprecorder.New()
	m := NewServiceManager(s)
	assert.NoError(t, m.AddService(NewGenericService("foo", nil, runToCompletionFunc)))
	assert.NoError(t, m.AddService(NewGenericService("bar", []string{"foo"}, runToCompletionFunc)))
	wg.Add(2)

	ctx, cancel := context.WithCancel(context.Background())
	ready, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		assert.Error(t, m.Run(ctx, &config.Config{}, ready, stopped))
	}()

	select {
	case <-ready:
	case <-time.After(time.Second * 5):
		t.Fatalf("timeout waiting for %s to become ready", m.Name())
	}

	cancel()
}

func TestStopServices(t *testing.T) {
	for _, tc := range []struct {
		name  string
		all   bool
		abort bool
	}{
		{name: "ordered stop"},
		{name: "stop all in order", all: true},
		{name: "cancellation while waiting for dependent", abort: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewServiceManager(startuprecorder.New())
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			dependentCanceled, releaseDependent := make(chan struct{}), make(chan struct{})
			finishDependent := sync.OnceFunc(func() { close(releaseDependent) })

			var prerequisiteCtx, unrelatedCtx context.Context
			recordContext := func(dst *context.Context) RunFunc {
				return func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
					defer close(stopped)
					*dst = ctx
					close(ready)
					<-ctx.Done()
					return ctx.Err()
				}
			}
			defer cancel()
			require.NoError(t, m.AddService(NewGenericService("prerequisite", nil, recordContext(&prerequisiteCtx))))
			require.NoError(t, m.AddService(NewGenericService("dependent", []string{"prerequisite"}, func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
				defer close(stopped)
				close(ready)
				<-ctx.Done()
				close(dependentCanceled)
				<-releaseDependent
				return ctx.Err()
			})))
			require.NoError(t, m.AddService(NewGenericService("unrelated", nil, recordContext(&unrelatedCtx))))

			ready, stopped := make(chan struct{}), make(chan struct{})
			go func() { _ = m.Run(ctx, &config.Config{}, ready, stopped) }()
			defer func() {
				cancel()
				finishDependent()
				select {
				case <-stopped:
				case <-time.After(5 * time.Second):
					t.Error("timed out waiting for manager shutdown")
				}
			}()

			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal("timed out waiting for manager readiness")
			}
			stopCtx, cancelStop := context.WithCancel(ctx)
			defer cancelStop()
			result := make(chan error, 1)
			go func() {
				if tc.all {
					result <- m.StopAll(stopCtx)
					return
				}
				result <- m.StopServices(stopCtx, "prerequisite", "dependent")
			}()

			select {
			case <-dependentCanceled:
			case <-ctx.Done():
				t.Fatal("timed out waiting for dependent cancellation")
			}
			require.NoError(t, prerequisiteCtx.Err(), "prerequisite canceled before dependent teardown")
			if tc.abort {
				cancelStop()
			} else {
				finishDependent()
			}

			select {
			case err := <-result:
				if tc.abort {
					require.ErrorIs(t, err, context.Canceled)
					require.ErrorContains(t, err, `"dependent"`)
					require.NoError(t, prerequisiteCtx.Err(), "prerequisite canceled after stop was aborted")
				} else {
					require.NoError(t, err)
					require.ErrorIs(t, prerequisiteCtx.Err(), context.Canceled)
				}
			case <-ctx.Done():
				t.Fatal("timed out waiting for scoped stop")
			}
			if tc.all {
				require.ErrorIs(t, unrelatedCtx.Err(), context.Canceled)
			} else {
				require.NoError(t, unrelatedCtx.Err(), "service outside the stop set was canceled")
			}
		})
	}
}

func TestStopAllParallel(t *testing.T) {
	m := NewServiceManager(startuprecorder.New())
	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()
	stopCtx, cancelStop := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelStop()

	add := func(name string, deps []string, release <-chan struct{}) <-chan context.Context {
		started := make(chan context.Context, 1)
		require.NoError(t, m.AddService(NewGenericService(name, deps, func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
			defer close(stopped)
			started <- ctx
			close(ready)
			<-ctx.Done()
			if release != nil {
				select {
				case <-release:
				case <-runCtx.Done():
				}
			}
			return ctx.Err()
		})))
		return started
	}
	shared := add("shared", nil, nil)
	independent := add("independent", nil, nil)
	require.NoError(t, m.AddService(NewGenericService("initializer", []string{"shared"}, func(_ context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
		close(stopped)
		close(ready)
		return nil
	})))
	releaseFast, releaseSlow := make(chan struct{}), make(chan struct{})
	fast := add("fast", []string{"independent", "shared"}, releaseFast)
	slow := add("slow", []string{"initializer"}, releaseSlow)

	ready, stopped := make(chan struct{}), make(chan struct{})
	go func() { _ = m.Run(runCtx, &config.Config{}, ready, stopped) }()
	defer func() {
		cancelRun()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for manager shutdown")
		}
	}()
	waitFor := func(event <-chan struct{}, description string) {
		t.Helper()
		select {
		case <-event:
		case <-stopCtx.Done():
			t.Fatalf("timed out waiting for %s", description)
		}
	}
	waitFor(ready, "manager readiness")
	sharedCtx, independentCtx := <-shared, <-independent
	fastCtx, slowCtx := <-fast, <-slow
	result := make(chan error, 1)
	go func() { result <- m.StopAll(stopCtx) }()

	// Both leaves must get cancellation before either finishes teardown.
	waitFor(fastCtx.Done(), "fast service cancellation")
	waitFor(slowCtx.Done(), "slow service cancellation")
	require.NoError(t, independentCtx.Err(), "fast service is still tearing down")
	require.NoError(t, sharedCtx.Err(), "both branches are still tearing down")

	close(releaseFast)
	waitFor(independentCtx.Done(), "independent prerequisite cancellation")
	require.NoError(t, sharedCtx.Err(), "the slow branch still needs the shared prerequisite through the initializer")
	close(releaseSlow)

	select {
	case err := <-result:
		require.NoError(t, err)
	case <-stopCtx.Done():
		t.Fatal("timed out waiting for StopAll")
	}
	require.ErrorIs(t, sharedCtx.Err(), context.Canceled)
}

func TestRunToServiceCrash(t *testing.T) {
	var wg sync.WaitGroup
	defer wg.Wait()

	var waitForContext = func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
		defer close(stopped)
		close(ready)
		<-ctx.Done()
		wg.Done()
		return nil
	}

	var runAndPanic = func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
		defer close(stopped)
		close(ready)
		<-time.After(time.Second)
		wg.Done()
		return errors.New("I'm crashing")
	}

	s := startuprecorder.New()
	m := NewServiceManager(s)
	assert.NoError(t, m.AddService(NewGenericService("foo", nil, waitForContext)))
	assert.NoError(t, m.AddService(NewGenericService("bar-crash", []string{"foo"}, runAndPanic)))
	wg.Add(2)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cancelOnError(cancel, m.ErrChan(), ctx)

	ready, stopped := make(chan struct{}), make(chan struct{})
	if err := m.Run(ctx, &config.Config{}, ready, stopped); err == nil {
		t.Errorf("an error from bar-crash was expected %s: %v", m.Name(), err)
	}

	if !sigchannel.IsClosed(ready) {
		t.Errorf("ready channel not closed after completing service manager")
	}

	if !sigchannel.IsClosed(stopped) {
		t.Errorf("stopped channel not closed after completing service manager")
	}
}

func cancelOnError(cancel context.CancelFunc, errChan <-chan error, ctx context.Context) {
	go func() {
		select {
		case <-errChan:
			cancel()
		case <-ctx.Done():
		}
	}()
}

func TestRunToServicePanic(t *testing.T) {
	var wg sync.WaitGroup
	defer wg.Wait()

	var waitForContext = func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
		defer close(stopped)
		close(ready)
		<-ctx.Done()
		wg.Done()
		return nil
	}

	var runAndCrash = func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
		defer close(stopped)
		close(ready)
		<-time.After(time.Second)
		wg.Done()
		panic("I'm in panic")
	}

	s := startuprecorder.New()
	m := NewServiceManager(s)
	assert.NoError(t, m.AddService(NewGenericService("foo", nil, waitForContext)))
	assert.NoError(t, m.AddService(NewGenericService("bar-panic", []string{"foo"}, runAndCrash)))
	wg.Add(2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cancelOnError(cancel, m.ErrChan(), ctx)

	ready, stopped := make(chan struct{}), make(chan struct{})
	if err := m.Run(ctx, &config.Config{}, ready, stopped); err == nil {
		t.Errorf("an error from bar-panic was expected %s: %v", m.Name(), err)
	}

	if !sigchannel.IsClosed(ready) {
		t.Errorf("ready channel not closed after completing service manager")
	}

	if !sigchannel.IsClosed(stopped) {
		t.Errorf("stopped channel not closed after completing service manager")
	}
}
