package servicemanager

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager/startuprecorder"
	"github.com/openshift/microshift/pkg/util/sigchannel"
	"k8s.io/klog/v2"
)

const (
	runInProgress uint32 = iota
	runSucceeded
	runUnsuccessful
)

type serviceRun struct {
	ctx     context.Context
	cancel  context.CancelFunc
	ready   <-chan struct{}
	stopped <-chan struct{}

	err     error         // Published by closing stopped after teardown.
	outcome atomic.Uint32 // Published when Run returns, before canceling for teardown.
}

func (run *serviceRun) isReady() bool {
	if !sigchannel.IsClosed(run.ready) {
		return false
	}
	canceled := run.ctx.Err() != nil
	switch run.outcome.Load() {
	case runSucceeded:
		// A ready one-shot remains ready while it tears down and after it exits.
		return true
	case runInProgress:
		return !canceled
	default:
		return false
	}
}

type ServiceManager struct {
	services   []Service
	serviceMap map[string]Service
	startRec   *startuprecorder.StartupRecorder

	errChan chan error

	lifecycleMu sync.Mutex   // Serializes runtime starts, stops, and restarts.
	restartErr  error        // Set if the previous config could not be restored.
	runsMu      sync.RWMutex // Protects run publication; held for reading during a stop.
	runCtx      context.Context
	runs        map[string]*serviceRun
}

func NewServiceManager(startRec *startuprecorder.StartupRecorder) *ServiceManager {
	return &ServiceManager{
		services:   []Service{},
		serviceMap: make(map[string]Service),
		startRec:   startRec,
		errChan:    make(chan error, 1),
	}
}

func (*ServiceManager) Name() string { return "service-manager" }

func (s *ServiceManager) ErrChan() <-chan error { return s.errChan }

func (m *ServiceManager) AddService(s Service) error {
	if s == nil {
		return fmt.Errorf("service must not be <nil>")
	}
	if _, exists := m.serviceMap[s.Name()]; exists {
		return fmt.Errorf("service '%s' added more than once", s.Name())
	}
	for _, dependency := range s.Dependencies() {
		// Enforce that services can only be added after adding their dependencies,
		// i.e. they'll always remain topology sorted. Should we want to relax this
		// constraint later, we can add topo sorting in the Run() step.
		if _, exists := m.serviceMap[dependency]; !exists {
			return fmt.Errorf("dependecy '%s' of service '%s' not yet defined", dependency, s.Name())
		}
	}

	m.services = append(m.services, s)
	m.serviceMap[s.Name()] = s
	return nil
}

// StartService starts only the named, stopped service with the supplied
// validated configuration. It requires boot to have finished and the service's
// direct dependencies to be ready or to have completed successfully after
// signaling readiness. It does not start dependencies or dependents.
//
// The caller's context bounds preparation and the wait for readiness. If it
// expires while starting, the manager requests a stop and continues tracking
// teardown. After a successful start the service lives under the manager's
// context, independently of the caller's context.
func (m *ServiceManager) StartService(ctx context.Context, name string, cfg *config.Config) error {
	if cfg == nil {
		return fmt.Errorf("starting service %q requires a configuration", name)
	}
	if !m.lifecycleMu.TryLock() {
		return fmt.Errorf("a service lifecycle operation is already in progress")
	}
	defer m.lifecycleMu.Unlock()

	m.runsMu.RLock()
	service, err := m.startableService(ctx, name)
	m.runsMu.RUnlock()
	if err != nil {
		return err
	}

	// Prepare without holding the run-state lock; check state again at launch.
	runner, err := service.PrepareRun(ctx, cfg)
	if err != nil {
		return fmt.Errorf("prepare service %q: %w", name, err)
	}
	return m.startPreparedService(ctx, service, runner)
}

func (m *ServiceManager) startPreparedService(ctx context.Context, service Service, runner Runner) error {
	name := service.Name()
	run, err := m.launchStoppedService(ctx, service, runner)
	if err != nil {
		return err
	}

	select {
	case <-ctx.Done():
	case <-run.ctx.Done():
	case <-run.ready:
	case <-run.stopped:
	}
	if err := ctx.Err(); err != nil {
		run.cancel()
		return fmt.Errorf("starting service %q: %w", name, err)
	}
	if run.isReady() {
		return nil
	}
	if sigchannel.IsClosed(run.stopped) {
		if run.err != nil {
			return fmt.Errorf("starting service %q: %w", name, run.err)
		}
	} else if err := run.ctx.Err(); err != nil {
		return fmt.Errorf("starting service %q: %w", name, err)
	}
	return fmt.Errorf("service %q stopped before becoming ready", name)
}

// startableService must be called with runsMu held.
func (m *ServiceManager) startableService(ctx context.Context, name string) (Service, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("starting service %q: %w", name, err)
	}
	if m.runCtx == nil {
		return nil, fmt.Errorf("services are not ready")
	}
	if err := m.runCtx.Err(); err != nil {
		return nil, fmt.Errorf("starting service %q: service manager is shutting down: %w", name, err)
	}
	service, ok := m.serviceMap[name]
	if !ok {
		return nil, fmt.Errorf("unknown service %q", name)
	}
	if !sigchannel.IsClosed(m.runs[name].stopped) {
		return nil, fmt.Errorf("service %q is still running or stopping", name)
	}
	for _, dependency := range service.Dependencies() {
		if !m.runs[dependency].isReady() {
			return nil, fmt.Errorf("cannot start service %q: dependency %q is not ready", name, dependency)
		}
	}
	return service, nil
}

func (m *ServiceManager) launchStoppedService(ctx context.Context, service Service, runner Runner) (*serviceRun, error) {
	m.runsMu.Lock()
	defer m.runsMu.Unlock()
	name := service.Name()
	if _, err := m.startableService(ctx, name); err != nil {
		return nil, err
	}
	run := m.asyncRun(m.runCtx, service, runner, false, nil)
	m.runs[name] = run
	return run, nil
}

// StopAll stops all registered services in reverse dependency order after
// startup is ready. It uses the same cancellation semantics as StopServices.
func (m *ServiceManager) StopAll(ctx context.Context) error {
	return m.requestStop(ctx, nil)
}

// StopServices stops the named services in reverse dependency order, stopping
// independent branches concurrently. The caller supplies the complete stop set;
// no other services are canceled. It can be called after startup is ready.
// If ctx expires, stops already requested continue, but no further services
// are canceled.
func (m *ServiceManager) StopServices(ctx context.Context, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	return m.requestStop(ctx, names)
}

func (m *ServiceManager) requestStop(ctx context.Context, names []string) error {
	if !m.lifecycleMu.TryLock() {
		return fmt.Errorf("a service lifecycle operation is already in progress")
	}
	defer m.lifecycleMu.Unlock()
	return m.stopServices(ctx, names)
}

// A nil names slice selects all services. The caller holds lifecycleMu.
func (m *ServiceManager) stopServices(ctx context.Context, names []string) error {
	m.runsMu.RLock()
	defer m.runsMu.RUnlock()
	if m.runs == nil {
		return fmt.Errorf("services are not ready")
	}

	type stopState struct {
		prerequisites []string
		dependents    int
		selected      bool
	}
	pending := make(map[string]stopState, len(m.services))
	for _, service := range m.services {
		prerequisites := service.Dependencies()
		pending[service.Name()] = stopState{prerequisites: prerequisites, selected: names == nil}
		for _, name := range prerequisites {
			state := pending[name]
			state.dependents++
			pending[name] = state
		}
	}
	for _, name := range names {
		state, ok := pending[name]
		if !ok {
			return fmt.Errorf("unknown service %q", name)
		}
		state.selected = true
		pending[name] = state
	}

	ready := make([]string, 0, len(pending))
	for name, state := range pending {
		if state.dependents == 0 {
			ready = append(ready, name)
		}
	}

	// An unselected or already stopped service needs no cancellation, but must
	// still wait for its dependents before unblocking its own prerequisites.
	finish := func(name string) {
		state := pending[name]
		delete(pending, name)
		for _, prerequisite := range state.prerequisites {
			next := pending[prerequisite]
			next.dependents--
			pending[prerequisite] = next
			if next.dependents == 0 {
				ready = append(ready, prerequisite)
			}
		}
	}

	// Each service can report completion once, even if the caller has timed out.
	completed := make(chan string, len(pending))
	for len(pending) > 0 {
		for len(ready) > 0 {
			last := len(ready) - 1
			name := ready[last]
			ready = ready[:last]
			run := m.runs[name]
			if !pending[name].selected || sigchannel.IsClosed(run.stopped) {
				finish(name)
				continue
			}
			if err := ctx.Err(); err != nil {
				return &RestartError{Stage: "stop", Service: name, Err: fmt.Errorf("stopping service %q: %w", name, err)}
			}
			klog.InfoS("SERVICE STOPPING", "service", name)
			run.cancel()
			go func() {
				select {
				case <-run.stopped:
					completed <- name
				case <-ctx.Done():
				}
			}()
		}
		if len(pending) == 0 {
			break
		}
		select {
		case name := <-completed:
			finish(name)
		case <-ctx.Done():
			for name, state := range pending {
				if state.dependents == 0 && !sigchannel.IsClosed(m.runs[name].stopped) {
					return &RestartError{Stage: "stop", Service: name, Err: fmt.Errorf("stopping service %q: %w", name, ctx.Err())}
				}
			}
			return fmt.Errorf("stopping services: %w", ctx.Err())
		}
	}
	return nil
}

func (m *ServiceManager) Run(ctx context.Context, cfg *config.Config, ready chan<- struct{}, stopped chan<- struct{}) error {
	defer close(stopped)

	m.startRec.ServiceCount = len(m.services)
	runs := make(map[string]*serviceRun, len(m.services))
	if err := m.startServices(ctx, cfg, runs); err != nil {
		waitForStops(runs)
		return err
	}

	m.runsMu.Lock()
	m.runCtx = ctx
	m.runs = runs
	m.runsMu.Unlock()
	close(ready)

	// Scoped stops may leave no running services. Keep the manager available
	// until its parent requests shutdown, then wait for the current runs.
	<-ctx.Done()
	// Synchronize with any launch that passed its context check before
	// cancellation. No new run can be published after this point.
	m.runsMu.RLock()
	runs = m.runs
	m.runsMu.RUnlock()
	waitForStops(runs)
	return ctx.Err()
}

func (m *ServiceManager) startServices(ctx context.Context, cfg *config.Config, runs map[string]*serviceRun) error {
	// Prepare all runners before starting any of them so a bad configuration
	// cannot leave the process partly started.
	prepared := make([]Runner, len(m.services))
	for i, service := range m.services {
		if err := ctx.Err(); err != nil {
			return err
		}
		runner, err := service.PrepareRun(ctx, cfg)
		if err != nil {
			return fmt.Errorf("prepare service %q: %w", service.Name(), err)
		}
		prepared[i] = runner
	}

	// AddService registers services in dependency order. Schedule each run
	// without blocking the launch loop on the readiness of a single branch.
	for i, service := range m.services {
		if err := ctx.Err(); err != nil {
			return err
		}
		dependencies := service.Dependencies()
		prerequisites := make([]*serviceRun, len(dependencies))
		for j, dependency := range dependencies {
			prerequisites[j] = runs[dependency]
		}
		runs[service.Name()] = m.asyncRun(ctx, service, prepared[i], true, prerequisites)
	}

	for _, run := range runs {
		if err := waitForReady(ctx, run.ready); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func waitForReady(ctx context.Context, ready <-chan struct{}) error {
	select {
	case <-ready:
	case <-ctx.Done():
	}
	return ctx.Err()
}

func waitForStops(runs map[string]*serviceRun) {
	for _, run := range runs {
		<-run.stopped
	}
}

func bootDependenciesReady(ctx context.Context, prerequisites []*serviceRun) bool {
	for _, prerequisite := range prerequisites {
		select {
		case <-ctx.Done():
			return false
		case <-prerequisite.ready:
		case <-prerequisite.stopped:
			if !prerequisite.isReady() {
				return false
			}
		}
	}
	// An earlier dependency can fail while we wait for a later one. Check
	// all of them again, accepting successfully completed one-shot runs.
	for _, prerequisite := range prerequisites {
		if !prerequisite.isReady() {
			return false
		}
	}
	// Prefer cancellation even if a readiness channel was closed too.
	return ctx.Err() == nil
}

func (m *ServiceManager) asyncRun(parent context.Context, service Service, runner Runner, boot bool, prerequisites []*serviceRun) *serviceRun {
	ctx, cancel := context.WithCancel(parent)
	ready, runnerStopped, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	run := &serviceRun{ctx: ctx, cancel: cancel, ready: ready, stopped: stopped}
	name := service.Name()

	klog.WithMicroshiftLoggerComponent(name, func() {
		go func() {
			if boot && !bootDependenciesReady(ctx, prerequisites) {
				// No runner was entered, so there is no runner teardown
				// to wait for. Any prerequisite failure is reported by
				// that prerequisite, not by its blocked dependents.
				cancel()
				close(stopped)
				return
			}
			klog.InfoS("SERVICE STARTING", "service", name)
			svcStart := time.Now()
			defer func() {
				r := recover()
				panicked := r != nil
				if panicked {
					run.err = fmt.Errorf("panicked: %v", r)
					klog.Errorf("%s panicked: %v trace: %s.", name, r, debug.Stack())
				}
				if run.err == nil && ctx.Err() == nil {
					run.outcome.Store(runSucceeded)
				} else {
					run.outcome.Store(runUnsuccessful)
				}
				if !panicked && !sigchannel.IsClosed(runnerStopped) {
					// A returned runner no longer owns a live context, but
					// teardown may still be in progress.
					cancel()
					<-runnerStopped
				}
				failed := run.err != nil && !errors.Is(run.err, context.Canceled)
				// Before runtime readiness the caller gets the failure.
				// Boot failures and failures of ready services are fatal.
				fatal := failed && (boot || sigchannel.IsClosed(ready))
				switch {
				case fatal:
					klog.ErrorS(run.err, "SERVICE FAILED - stopping MicroShift", "service", name, "since-start", time.Since(svcStart))
				case failed:
					klog.ErrorS(run.err, "SERVICE START FAILED", "service", name, "since-start", time.Since(svcStart))
				default:
					klog.InfoS("SERVICE COMPLETED", "service", name, "since-start", time.Since(svcStart))
				}
				klog.InfoS("SERVICE STOPPED", "service", name, "since-start", time.Since(svcStart))
				close(stopped)
				cancel()
				if fatal {
					select {
					case m.errChan <- fmt.Errorf("service %q failed: %w", name, run.err):
					case <-parent.Done():
					}
				}
			}()

			if boot {
				go func() {
					select {
					case <-ready:
					case <-ctx.Done():
						if !sigchannel.IsClosed(ready) {
							return
						}
					}
					m.startRec.ServiceReady(name, service.Dependencies(), svcStart)
				}()
			}

			run.err = runner.Run(ctx, ready, runnerStopped)
		}()
	})
	return run
}

//---- topological sorting of directed acyclic graphs via DFS traversal -----

// type markers map[Service]bool

// // Find remaining unmarked nodes and visit them until all nodes are marked.
// func (m *ServiceManager) topoSort(services []Service) ([]Service, error) {
// 	sorted := []Service{}

// 	permanent := make(markers)
// 	temporary := make(markers)

// 	for foundUnmarked := true; foundUnmarked; {
// 		foundUnmarked = false
// 		for _, service := range services {
// 			if !marked(service, permanent) {
// 				if err := m.visit(&sorted, service, permanent, temporary); err != nil {
// 					return nil, err
// 				}
// 				foundUnmarked = true
// 			}
// 		}
// 	}

// 	return sorted, nil
// }

// func mark(service Service, m markers) {
// 	m[service] = true
// }

// func unmark(service Service, m markers) {
// 	delete(m, service)
// }

// func marked(service Service, m markers) bool {
// 	_, ok := m[service]
// 	return ok
// }

// // Recursively visit all of a node's dependencies.
// func (m *ServiceManager) visit(sorted *[]Service, service Service, permanent markers, temporary markers) error {
// 	if marked(service, permanent) {
// 		return nil
// 	}
// 	if marked(service, temporary) {
// 		return fmt.Errorf("detected cyclic dependencies")
// 	}

// 	mark(service, temporary)
// 	for _, name := range service.Dependencies() {
// 		dependency, exists := m.serviceMap[name]
// 		if !exists {
// 			return fmt.Errorf("unknown dependency '%s' for service '%s'", dependency, name)
// 		}
// 		m.visit(sorted, dependency, permanent, temporary)
// 	}
// 	unmark(service, temporary)

// 	mark(service, permanent)
// 	*sorted = append(*sorted, service)

// 	return nil
// }
