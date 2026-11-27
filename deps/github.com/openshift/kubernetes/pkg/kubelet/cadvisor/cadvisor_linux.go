//go:build linux

/*
Copyright 2015 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cadvisor

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path"
	"slices"
	"sync"
	"time"

	// Register supported container handlers.
	_ "github.com/google/cadvisor/lib/container/containerd/install"
	_ "github.com/google/cadvisor/lib/container/crio/install"
	_ "github.com/google/cadvisor/lib/container/systemd/install"

	// Register filesystem plugins needed for container stats.
	_ "github.com/google/cadvisor/lib/fs/btrfs/install"
	_ "github.com/google/cadvisor/lib/fs/nfs/install"
	_ "github.com/google/cadvisor/lib/fs/overlay/install"
	_ "github.com/google/cadvisor/lib/fs/tmpfs/install"
	_ "github.com/google/cadvisor/lib/fs/vfs/install"
	_ "github.com/google/cadvisor/lib/fs/zfs/install"

	"github.com/google/cadvisor/lib/cache/memory"
	cadvisormetrics "github.com/google/cadvisor/lib/container"
	"github.com/google/cadvisor/lib/manager"
	cadvisorapi "github.com/google/cadvisor/lib/model"
	"github.com/google/cadvisor/lib/utils/sysfs"
	"github.com/opencontainers/cgroups"
	cgroupfs2 "github.com/opencontainers/cgroups/fs2"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/kubelet/util/runlifecycle"
	"k8s.io/utils/ptr"
)

type cadvisorClient struct {
	imageFsInfoProvider ImageFsInfoProvider
	rootPath            string
	start               func() error
	manager.Manager
}

var _ Interface = new(cadvisorClient)

// TODO(vmarmol): Make configurable.
// The amount of time for which to keep stats in memory.
const statsCacheDuration = 2 * time.Minute
const maxHousekeepingInterval = 15 * time.Second
const defaultHousekeepingInterval = 10 * time.Second
const allowDynamicHousekeeping = true

func init() {
	maxHouseKeeping := maxHousekeepingInterval.String()
	if value := os.Getenv("OPENSHIFT_MAX_HOUSEKEEPING_INTERVAL_DURATION"); value != "" {
		klog.Infof("Detected OPENSHIFT_MAX_HOUSEKEEPING_INTERVAL_DURATION: %v", value)
		maxHouseKeeping = value
	}
	// Override cAdvisor flag defaults.
	flagOverrides := map[string]string{
		// Override the default cAdvisor housekeeping interval.
		"housekeeping_interval": defaultHousekeepingInterval.String(),
		// Override the default max cAdvisor housekeeping interval.
		"max_housekeeping_interval": maxHouseKeeping,
		// Disable event storage by default.
		"event_storage_event_limit": "default=0",
		"event_storage_age_limit":   "default=0",
	}
	for name, defaultValue := range flagOverrides {
		if f := flag.Lookup(name); f != nil {
			f.DefValue = defaultValue
			f.Value.Set(defaultValue)
		} else {
			ctx := context.Background()
			klog.FromContext(ctx).Error(nil, "Expected cAdvisor flag not found", "flag", name)
		}
	}
}

type observerConfig struct {
	rootPath                  string
	diskUsage                 bool
	psi                       bool
	disableContainerDiscovery bool
}

var managedObserver struct {
	sync.Mutex
	config      observerConfig
	cgroupRoots []string
	client      *cadvisorClient
}

// NewForRun binds a kubelet run to the process-owned Linux cAdvisor observer.
// cAdvisor's Stop does not stop per-container housekeeping, and its factories
// are process-global. Keep one observer rather than creating more workers on
// every restart. Only the returned adapter retains the run's filesystem provider.
func NewForRun(ctx context.Context, imageFsInfoProvider ImageFsInfoProvider, rootPath string, cgroupRoots []string, usingLegacyStats, localStorageCapacityIsolation, disableContainerDiscovery bool) (Interface, error) {
	logger := klog.FromContext(ctx)
	if !runlifecycle.IsRunManaged(ctx) {
		return New(logger, imageFsInfoProvider, rootPath, cgroupRoots, usingLegacyStats, localStorageCapacityIsolation, disableContainerDiscovery)
	}

	config := observerConfig{
		rootPath:                  path.Clean(rootPath),
		diskUsage:                 usingLegacyStats || localStorageCapacityIsolation,
		psi:                       utilfeature.DefaultFeatureGate.Enabled(features.KubeletPSI),
		disableContainerDiscovery: disableContainerDiscovery,
	}
	managedObserver.Lock()
	defer managedObserver.Unlock()
	if managedObserver.client == nil {
		roots := slices.Clone(cgroupRoots)
		client, err := newClient(logger, nil, roots, config)
		if err != nil {
			return nil, err
		}
		// A failed Start may already have created housekeeping workers, so
		// return the same failure instead of starting another observer.
		client.start = sync.OnceValue(client.Manager.Start)
		managedObserver.client = client
		managedObserver.config = config
		managedObserver.cgroupRoots = roots
	} else {
		if managedObserver.config != config || !slices.Equal(managedObserver.cgroupRoots, cgroupRoots) {
			return nil, fmt.Errorf("process-owned cAdvisor configuration changed; restart the process to apply it (previous: %+v, cgroups %q; requested: %+v, cgroups %q)",
				managedObserver.config, managedObserver.cgroupRoots, config, cgroupRoots)
		}
		if err := ensureRootPath(config.rootPath); err != nil {
			return nil, err
		}
	}

	client := *managedObserver.client
	client.imageFsInfoProvider = imageFsInfoProvider
	return &client, nil
}

// New creates a new cAdvisor Interface for linux systems.
func New(logger klog.Logger, imageFsInfoProvider ImageFsInfoProvider, rootPath string, cgroupRoots []string, usingLegacyStats, localStorageCapacityIsolation, disableContainerDiscovery bool) (Interface, error) {
	client, err := newClient(logger, imageFsInfoProvider, cgroupRoots, observerConfig{
		rootPath:                  rootPath,
		diskUsage:                 usingLegacyStats || localStorageCapacityIsolation,
		psi:                       utilfeature.DefaultFeatureGate.Enabled(features.KubeletPSI),
		disableContainerDiscovery: disableContainerDiscovery,
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}

func newClient(logger klog.Logger, imageFsInfoProvider ImageFsInfoProvider, cgroupRoots []string, config observerConfig) (*cadvisorClient, error) {
	sysFs := sysfs.NewRealSysFs()

	includedMetrics := cadvisormetrics.MetricSet{
		cadvisormetrics.CpuUsageMetrics:     struct{}{},
		cadvisormetrics.MemoryUsageMetrics:  struct{}{},
		cadvisormetrics.DiskIOMetrics:       struct{}{},
		cadvisormetrics.NetworkUsageMetrics: struct{}{},
		cadvisormetrics.ProcessMetrics:      struct{}{},
		cadvisormetrics.OOMMetrics:          struct{}{},
	}

	if config.psi {
		if IsPsiEnabled(logger) {
			includedMetrics[cadvisormetrics.PressureMetrics] = struct{}{}
		} else {
			logger.Info("PSI support not available")
		}
	}

	if config.diskUsage {
		includedMetrics[cadvisormetrics.DiskUsageMetrics] = struct{}{}
	}

	duration := maxHousekeepingInterval
	housekeepingConfig := manager.HousekeepingConfig{
		Interval:                  &duration,
		AllowDynamic:              ptr.To(allowDynamicHousekeeping),
		DisableContainerDiscovery: config.disableContainerDiscovery,
	}

	// Create the cAdvisor container manager.
	m, err := manager.New(memory.New(statsCacheDuration, nil), sysFs, housekeepingConfig, includedMetrics, cgroupRoots, nil /* containerEnvMetadataWhiteList */, "" /* perfEventsFile */, time.Duration(0) /*resctrlInterval*/)
	if err != nil {
		return nil, err
	}

	if err := ensureRootPath(config.rootPath); err != nil {
		return nil, err
	}

	return &cadvisorClient{
		imageFsInfoProvider: imageFsInfoProvider,
		rootPath:            config.rootPath,
		Manager:             m,
	}, nil
}

func ensureRootPath(rootPath string) error {
	if _, err := os.Stat(rootPath); err != nil {
		if os.IsNotExist(err) {
			if err := os.MkdirAll(path.Clean(rootPath), 0750); err != nil {
				return fmt.Errorf("error creating root directory %q: %v", rootPath, err)
			}
		} else {
			return fmt.Errorf("failed to Stat %q: %v", rootPath, err)
		}
	}

	return nil
}

func (cc *cadvisorClient) Start() error {
	if cc.start != nil {
		return cc.start()
	}
	return cc.Manager.Start()
}

func (cc *cadvisorClient) ContainerInfoV2(name string, options cadvisorapi.RequestOptions) (map[string]cadvisorapi.ContainerInfo, error) {
	return cc.GetContainerInfoV2(name, options)
}

func (cc *cadvisorClient) VersionInfo() (*cadvisorapi.VersionInfo, error) {
	return cc.GetVersionInfo()
}

func (cc *cadvisorClient) MachineInfo(logger klog.Logger) (*cadvisorapi.MachineInfo, error) {
	return cc.GetMachineInfo()
}

func (cc *cadvisorClient) ImagesFsInfo(ctx context.Context) (cadvisorapi.FsInfo, error) {
	label, err := cc.imageFsInfoProvider.ImageFsInfoLabel()
	if err != nil {
		return cadvisorapi.FsInfo{}, err
	}
	return cc.getFsInfo(ctx, label)
}

// IsPsiEnabled checks whether PSI (Pressure Stall Information) is available on
// the host by opening the root cgroup's cpu.pressure file using the same
// opencontainers/cgroups library that cAdvisor uses to read actual PSI values.
// PSI is a single kernel feature (CONFIG_PSI / boot param "psi=") so checking
// cpu.pressure alone is sufficient to determine support for all three resources
// (cpu, memory, io).
func IsPsiEnabled(logger klog.Logger) bool {
	return isPsiEnabled(logger, cgroupfs2.UnifiedMountpoint, "cpu.pressure")
}

func isPsiEnabled(logger klog.Logger, cgroupDir, psiFile string) bool {
	f, err := cgroups.OpenFile(cgroupDir, psiFile, os.O_RDONLY)
	if err != nil {
		logger.V(4).Info("PSI not available", "dir", cgroupDir, "file", psiFile, "err", err)
		return false
	}
	_ = f.Close()
	return true
}

func (cc *cadvisorClient) RootFsInfo() (cadvisorapi.FsInfo, error) {
	return cc.GetDirFsInfo(cc.rootPath)
}

func (cc *cadvisorClient) getFsInfo(ctx context.Context, label string) (cadvisorapi.FsInfo, error) {
	res, err := cc.GetFsInfo(label)
	if err != nil {
		return cadvisorapi.FsInfo{}, err
	}
	if len(res) == 0 {
		return cadvisorapi.FsInfo{}, fmt.Errorf("failed to find information for the filesystem labeled %q", label)
	}
	// TODO(vmarmol): Handle this better when a label has more than one image filesystem.
	if len(res) > 1 {
		klog.FromContext(ctx).Info("More than one filesystem labeled. Only using the first one", "label", label, "fileSystem", res)
	}

	return res[0], nil
}

func (cc *cadvisorClient) ContainerFsInfo(ctx context.Context) (cadvisorapi.FsInfo, error) {
	label, err := cc.imageFsInfoProvider.ContainerFsInfoLabel()
	if err != nil {
		return cadvisorapi.FsInfo{}, err
	}
	return cc.getFsInfo(ctx, label)
}
