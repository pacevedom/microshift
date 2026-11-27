package servicemanager

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager/startuprecorder"
	"github.com/openshift/microshift/pkg/util/sigchannel"
	"k8s.io/klog/v2"
)

type serviceRun struct {
	cancel  context.CancelFunc
	ready   <-chan struct{}
	stopped <-chan struct{}
}

type ServiceManager struct {
	services   []Service
	serviceMap map[string]Service
	startRec   *startuprecorder.StartupRecorder

	errChan chan error

	stopMu sync.Mutex   // Serializes stop operations.
	runsMu sync.RWMutex // Protects the current runs.
	runs   map[string]serviceRun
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

// StopAll stops all registered services in reverse dependency order after
// startup is ready. It uses the same cancellation semantics as StopServices.
func (m *ServiceManager) StopAll(ctx context.Context) error {
	return m.stopServices(ctx, nil)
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
	return m.stopServices(ctx, names)
}

// A nil names slice selects all services.
func (m *ServiceManager) stopServices(ctx context.Context, names []string) error {
	if !m.stopMu.TryLock() {
		return fmt.Errorf("a service stop is already in progress")
	}
	defer m.stopMu.Unlock()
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
				return fmt.Errorf("stopping service %q: %w", name, err)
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
					return fmt.Errorf("stopping service %q: %w", name, ctx.Err())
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
	runs := make(map[string]serviceRun, len(m.services))
	if err := m.startServices(ctx, cfg, runs); err != nil {
		waitForStops(runs)
		return err
	}

	m.runsMu.Lock()
	m.runs = runs
	m.runsMu.Unlock()
	close(ready)

	// Scoped stops may leave no running services. Keep the manager available
	// until its parent requests shutdown, then wait for the current runs.
	<-ctx.Done()
	m.runsMu.RLock()
	defer m.runsMu.RUnlock()
	waitForStops(m.runs)
	return ctx.Err()
}

func (m *ServiceManager) startServices(ctx context.Context, cfg *config.Config, runs map[string]serviceRun) error {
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

	// AddService registers services in dependency order.
	for i, service := range m.services {
		for _, dependency := range service.Dependencies() {
			if err := waitForReady(ctx, runs[dependency].ready); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		runs[service.Name()] = m.asyncRun(ctx, service, prepared[i])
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

func waitForStops(runs map[string]serviceRun) {
	for _, run := range runs {
		<-run.stopped
	}
}

func (m *ServiceManager) asyncRun(ctx context.Context, service Service, runner Runner) serviceRun {
	ctx, cancel := context.WithCancel(ctx)
	ready, stopped := make(chan struct{}), make(chan struct{})

	klog.WithMicroshiftLoggerComponent(service.Name(), func() {
		go func() {
			defer cancel()
			defer func() {
				if r := recover(); r != nil {
					klog.Errorf("%s panicked: %s trace: %s.", service.Name(), r, debug.Stack())
					klog.Error("Stopping MicroShift")
					m.errChan <- fmt.Errorf("service %q panicked: %v", service.Name(), r)
					if !sigchannel.IsClosed(stopped) {
						close(stopped)
					}
				}
			}()

			klog.InfoS("SERVICE STARTING", "service", service.Name())
			svcStart := time.Now()
			go func() {
				select {
				case <-ready:
				case <-ctx.Done():
					if !sigchannel.IsClosed(ready) {
						return
					}
				}
				m.startRec.ServiceReady(service.Name(), service.Dependencies(), svcStart)
			}()
			go func() {
				<-stopped
				klog.InfoS("SERVICE STOPPED", "service", service.Name(), "since-start", time.Since(svcStart))
			}()

			if err := runner.Run(ctx, ready, stopped); err != nil && !errors.Is(err, context.Canceled) {
				klog.ErrorS(err, "SERVICE FAILED - stopping MicroShift", "service", service.Name(), "since-start", time.Since(svcStart))
				m.errChan <- fmt.Errorf("service %q failed: %w", service.Name(), err)
			} else {
				klog.InfoS("SERVICE COMPLETED", "service", service.Name(), "since-start", time.Since(svcStart))
			}
		}()
	})
	return serviceRun{cancel: cancel, ready: ready, stopped: stopped}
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
