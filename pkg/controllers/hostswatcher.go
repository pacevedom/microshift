package controllers

import (
	"context"

	"github.com/fsnotify/fsnotify"
	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager"
)

type HostsWatcherManager struct {
	fileWatcher
}

func (*HostsWatcherManager) Name() string { return "hosts-watcher-manager" }
func (*HostsWatcherManager) Dependencies() []string {
	return []string{"infrastructure-services-manager"}
}

func (s *HostsWatcherManager) PrepareRun(_ context.Context, cfg *config.Config) (servicemanager.Runner, error) {
	return &HostsWatcherManager{fileWatcher{cfg: fileWatcherConfig{
		serviceName:        s.Name(),
		file:               cfg.DNS.Hosts.File,
		kubeconfig:         cfg.KubeConfigPath(config.KubeAdmin),
		enabled:            cfg.DNS.Hosts.Status == config.HostsStatusEnabled,
		configMapNamespace: "openshift-dns",
		configMapName:      "hosts-file",
		configMapDataKey:   "hosts",
		labels: map[string]string{
			"app.kubernetes.io/name":          "microshift-hosts-watcher",
			"app.kubernetes.io/component":     "hosts-file-sync",
			"app.kubernetes.io/managed-by":    "microshift",
			"microshift.io/access-restricted": "coredns-only",
		},
		annotations: map[string]string{
			"microshift.io/hosts-file-path": cfg.DNS.Hosts.File,
		},
		eventMask:        fsnotify.Write | fsnotify.Create,
		reAddOnCreate:    false,
		mergeAnnotations: false,
		deleteOnDisable:  true,
	}}}, nil
}
