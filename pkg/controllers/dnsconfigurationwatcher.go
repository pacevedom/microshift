package controllers

import (
	"context"

	"github.com/fsnotify/fsnotify"
	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager"
)

type DNSConfigurationWatcherManager struct {
	fileWatcher
}

func (*DNSConfigurationWatcherManager) Name() string { return "dns-configuration-watcher-manager" }
func (*DNSConfigurationWatcherManager) Dependencies() []string {
	return []string{"infrastructure-services-manager"}
}

func (s *DNSConfigurationWatcherManager) PrepareRun(_ context.Context, cfg *config.Config) (servicemanager.Runner, error) {
	return &DNSConfigurationWatcherManager{fileWatcher{cfg: fileWatcherConfig{
		serviceName:        s.Name(),
		file:               cfg.DNS.ConfigFile,
		kubeconfig:         cfg.KubeConfigPath(config.KubeAdmin),
		enabled:            cfg.DNS.ConfigFile != "",
		configMapNamespace: "openshift-dns",
		configMapName:      "dns-default",
		configMapDataKey:   "Corefile",
		labels: map[string]string{
			"dns.operator.openshift.io/owning-dns": "default",
		},
		annotations: map[string]string{
			"microshift.io/dns-config-file": cfg.DNS.ConfigFile,
		},
		eventMask:        fsnotify.Write | fsnotify.Create | fsnotify.Rename | fsnotify.Remove,
		reAddOnCreate:    true,
		mergeAnnotations: true,
		deleteOnDisable:  false,
	}}}, nil
}
