package configreload

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/component-base/logs"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

func TestPlanRestart(t *testing.T) {
	old := config.Config{DNS: config.DNS{Hosts: config.HostsConfig{
		Status: config.HostsStatusEnabled,
		File:   "/etc/hosts",
	}}}
	next := old
	next.DNS.Hosts.File = "/etc/microshift/hosts"
	plan, err := planRestart(&old, &next)
	require.NoError(t, err)
	require.Equal(t, []string{"dns.hosts.file"}, plan.fields)
	require.Equal(t, []string{"hosts-watcher-manager"}, plan.services)

	t.Run("disabling hosts reconfigures CoreDNS and stops the watcher", func(t *testing.T) {
		next := old
		next.DNS.Hosts.Status = config.HostsStatusDisabled
		plan, err := planRestart(&old, &next)
		require.NoError(t, err)
		require.Equal(t, []string{"dns.hosts.status"}, plan.fields)
		require.Equal(t, []string{"hosts-watcher-manager", "infrastructure-services-manager"}, plan.services)
	})

	t.Run("hosts must already be enabled", func(t *testing.T) {
		disabled := old
		disabled.DNS.Hosts.Status = config.HostsStatusDisabled
		next := disabled
		next.DNS.Hosts.File = "/etc/microshift/hosts"
		plan, err := planRestart(&disabled, &next)
		require.ErrorContains(t, err, "dns.hosts.file")
		require.Empty(t, plan.services)
	})

	t.Run("unrelated startup effects block the entire reload", func(t *testing.T) {
		next := old
		next.DNS.Hosts.File = "/etc/microshift/hosts"
		// This flag changes when the advertise address is explicitly set to
		// its computed default, even though the address itself hasn't changed.
		next.ApiServer.SkipInterface = true
		plan, err := planRestart(&old, &next)
		require.ErrorContains(t, err, "apiServer.SkipInterface")
		require.Empty(t, plan.services)
	})
}

func TestPlanRestartMappings(t *testing.T) {
	for _, tc := range []struct {
		field    string
		change   func(*config.Config)
		services []string
	}{
		{"certificates.forceRestartOnExpirationImminent", func(c *config.Config) { c.Certificates.ForceRestartOnExpirationImminent = ptr.To(false) }, nil},
		{"certificates.servingValidity", func(c *config.Config) { c.Certificates.ServingValidity = &metav1.Duration{Duration: time.Hour} }, nil},
		{"certificates.caValidity", func(c *config.Config) { c.Certificates.CAValidity = &metav1.Duration{Duration: 2 * time.Hour} }, nil},
		{"apiServer.advertiseAddress", func(c *config.Config) { c.ApiServer.AdvertiseAddress = "192.0.2.1" }, nil},
		{"apiServer.featureGates.featureSet", func(c *config.Config) { c.ApiServer.FeatureGates.FeatureSet = "CustomNoUpgrade" }, nil},
		{"apiServer.namedCertificates", func(c *config.Config) {
			c.ApiServer.NamedCertificates = []config.NamedCertificateEntry{{CertPath: "/tmp/tls.crt"}}
		}, []string{"api-server-credentials", "kube-apiserver"}},
		{"apiServer.subjectAltNames", func(c *config.Config) {
			c.ApiServer.SubjectAltNames = []string{"api.example.com"}
		}, []string{"api-server-credentials", "kube-apiserver"}},
		{"apiServer.auditLog.maxFiles", func(c *config.Config) { c.ApiServer.AuditLog.MaxFiles = 20 }, []string{"kube-apiserver"}},
		{"dns.configFile", func(c *config.Config) { c.DNS.ConfigFile = "/etc/microshift/Corefile" },
			[]string{"dns-configuration-watcher-manager", "infrastructure-services-manager"}},
		{"ingress.listenAddress", func(c *config.Config) { c.Ingress.ListenAddress = []string{"lo"} },
			[]string{"microshift-loadbalancer-service-controller"}},
		{"etcd.memoryLimitMB", func(c *config.Config) { c.Etcd.MemoryLimitMB = 256 }, []string{"etcd"}},
		{"telemetry.endpoint", func(c *config.Config) { c.Telemetry.Endpoint = "https://metrics.example.com" }, []string{"telemetry-manager"}},
		{"clusterToCluster.dns.cacheTTL", func(c *config.Config) { c.C2CC.DNS.CacheTTL = ptr.To(30) }, []string{"infrastructure-services-manager"}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			var old, next config.Config
			tc.change(&next)
			plan, err := planRestart(&old, &next)
			if tc.services == nil {
				require.ErrorContains(t, err, tc.field)
				require.Empty(t, plan.services)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{tc.field}, plan.fields)
			require.Equal(t, tc.services, plan.services)
		})
	}
}

func TestPlanManifestPathsAndProbeInterval(t *testing.T) {
	previous := config.Config{
		Manifests: config.Manifests{KustomizePaths: []string{"/etc/microshift/manifests"}},
		C2CC:      config.C2CC{ProbeInterval: "10s", ResolvedProbeInterval: 10 * time.Second},
	}
	next := previous
	next.Manifests.KustomizePaths = []string{}
	next.C2CC.ProbeInterval = "15s"
	next.C2CC.ResolvedProbeInterval = 15 * time.Second

	plan, err := planRestart(&previous, &next)
	require.NoError(t, err)
	require.Equal(t, []string{"clusterToCluster.probeInterval", "manifests.kustomizePaths"}, plan.fields)
	require.Empty(t, plan.services)
	require.True(t, plan.changeManifestPaths)
	require.True(t, plan.changeProbeInterval)

	next.C2CC.ResolvedRouteTableID = 205
	_, err = planRestart(&previous, &next)
	require.ErrorContains(t, err, "clusterToCluster.ResolvedRouteTableID")
}

func TestPlanNodePortRangeChange(t *testing.T) {
	old := config.Config{Network: config.Network{ServiceNodePortRange: "30000-32767"}}
	for _, tc := range []struct {
		portRange string
		allowed   bool
	}{
		{"29999-32767", true},
		{"30000-32768", true},
		{"30001-32768", false},
		{"29999-32766", false},
		{"32767-30000", false},
	} {
		t.Run(tc.portRange, func(t *testing.T) {
			next := old
			next.Network.ServiceNodePortRange = tc.portRange
			plan, err := planRestart(&old, &next)
			if !tc.allowed {
				require.ErrorContains(t, err, "network.serviceNodePortRange")
				require.Empty(t, plan.services)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"network.serviceNodePortRange"}, plan.fields)
			require.Equal(t, []string{"kube-apiserver"}, plan.services)
		})
	}
}

func TestPlanMultusEnable(t *testing.T) {
	boot := config.Config{
		Network: config.Network{Multus: config.Multus{Status: config.MultusDisabled}},
	}
	enabled := boot
	enabled.Network.Multus.Status = config.MultusEnabled

	plan, err := planRestart(&boot, &enabled)
	require.NoError(t, err)
	require.Equal(t, []string{"network.multus.status"}, plan.fields)
	require.Equal(t, []string{"infrastructure-services-manager"}, plan.services)

	boot.Debugging.LogLevel = "Debug"
	plan, err = planRestart(&enabled, &boot)
	require.ErrorContains(t, err, "network.multus.status")
	require.Empty(t, plan.fields, "a disable request must not apply the rest of a mixed edit")
}

func TestReloadFromDisk(t *testing.T) {
	dir := t.TempDir()
	mainFile := filepath.Join(dir, "config.yaml")
	dropInDir := filepath.Join(dir, "config.d")
	nestedDir := filepath.Join(dropInDir, "nested")
	original := filepath.Join(dir, "hosts-original")
	replacement := filepath.Join(dir, "hosts-replacement")
	masked := filepath.Join(dir, "hosts-masked")
	for _, file := range []string{original, replacement, masked} {
		require.NoError(t, os.WriteFile(file, []byte("127.0.0.1 localhost\n"), 0600))
	}
	writeConfig(t, mainFile, hostsYAML(original))
	files, err := config.ReadConfigFiles(mainFile, dropInDir)
	require.NoError(t, err)
	boot, err := files.Load()
	require.NoError(t, err)
	boot.MultiNode.Enabled = true

	var attempts []string
	var restartErr error
	r := reloader{
		mainFile:  mainFile,
		dropInDir: dropInDir,
		applied:   boot,
		restart: func(_ context.Context, _, candidate *config.Config, names ...string) error {
			require.Equal(t, []string{"hosts-watcher-manager"}, names)
			require.True(t, candidate.MultiNode.Enabled)
			attempts = append(attempts, candidate.DNS.Hosts.File)
			return restartErr
		},
	}
	reload := func() { r.reload(t.Context()) }

	require.NoError(t, os.MkdirAll(nestedDir, 0700))
	dropIn := filepath.Join(nestedDir, "90-hosts.yaml")
	writeConfig(t, dropIn, hostsYAML(replacement))
	reload()
	require.Equal(t, []string{replacement}, attempts)

	writeConfig(t, mainFile, hostsYAML(masked))
	reload()
	require.Equal(t, []string{replacement}, attempts, "a masked edit must not restart a service")

	writeConfig(t, dropIn, "dns: [")
	reload()
	require.Equal(t, []string{replacement}, attempts, "an invalid candidate must not restart a service")

	writeConfig(t, dropIn, hostsYAML(original)+"certificates:\n  servingValidity: 1008h\n")
	reload()
	require.Equal(t, []string{replacement}, attempts, "a mixed edit must not partially apply")

	// Removing a drop-in exposes the effective value from the main file.
	restartErr = errors.New("replacement did not become ready")
	require.NoError(t, os.Remove(dropIn))
	reload()
	reload()
	require.Equal(t, []string{replacement, masked}, attempts, "unchanged input must not retry a failed restart")

	restartErr = nil
	writeConfig(t, dropIn, hostsYAML(replacement))
	reload()
	require.Equal(t, []string{replacement, masked}, attempts, "a failed restart must not advance the applied config")
}

func TestReloadManifestPaths(t *testing.T) {
	boot, err := (config.ConfigFileContents{}).Load()
	require.NoError(t, err)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node", UID: "node-uid"}}
	client := fake.NewClientset(node)
	dir := t.TempDir()
	activated := false
	r := reloader{
		mainFile:  filepath.Join(dir, "config.yaml"),
		dropInDir: filepath.Join(dir, "config.d"),
		applied:   boot,
		events:    &reloadEventPublisher{client: client, nodeName: node.Name},
		live: LiveUpdates{
			PrepareManifestPaths: func(paths config.Manifests) (func(context.Context), func(), error) {
				require.NotNil(t, paths.KustomizePaths)
				require.Empty(t, paths.KustomizePaths)
				return func(context.Context) { activated = true }, func() {}, nil
			},
		},
	}
	writeConfig(t, r.mainFile, "manifests: {kustomizePaths: []}\n")
	r.reload(t.Context())
	require.True(t, activated)
	require.Empty(t, r.applied.Manifests.KustomizePaths)
	list, err := client.EventsV1().Events(metav1.NamespaceSystem).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	var reasons []string
	for _, item := range list.Items {
		require.Contains(t, item.Note, "fields: manifests.kustomizePaths; services: none")
		reasons = append(reasons, item.Reason)
	}
	require.ElementsMatch(t, []string{"ConfigReloadDetected", "ConfigReloadApplied"}, reasons)
}

func TestReloadRestoresProbeIntervalAfterMixedRestartFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		restoreErr error
		recovery   string
	}{
		{name: "previous interval restored", recovery: "restored"},
		{name: "previous interval not restored", restoreErr: errors.New("API unavailable"), recovery: "restore-failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			boot := &config.Config{
				C2CC: config.C2CC{RemoteClusters: []config.RemoteCluster{{}}, ResolvedProbeInterval: 10 * time.Second},
			}
			next := *boot
			next.C2CC.ResolvedProbeInterval = 20 * time.Second
			var intervals []time.Duration
			activated, discarded := false, false
			r := reloader{
				applied: boot,
				restart: func(context.Context, *config.Config, *config.Config, ...string) error {
					require.Equal(t, []time.Duration{20 * time.Second}, intervals)
					return &servicemanager.RestartError{Stage: "start", Recovery: "restored", Err: errors.New("startup failed")}
				},
				live: LiveUpdates{
					PrepareManifestPaths: func(config.Manifests) (func(context.Context), func(), error) {
						return func(context.Context) { activated = true }, func() { discarded = true }, nil
					},
					UpdateProbeInterval: func(_ context.Context, interval time.Duration) error {
						intervals = append(intervals, interval)
						if interval == boot.C2CC.ResolvedProbeInterval {
							return tc.restoreErr
						}
						return nil
					},
				},
			}
			err := r.apply(t.Context(), &next, restartPlan{
				services: []string{"kube-apiserver"}, changeManifestPaths: true, changeProbeInterval: true,
			})
			var failure *servicemanager.RestartError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.recovery, failure.Recovery)
			require.Equal(t, []time.Duration{20 * time.Second, 10 * time.Second}, intervals)
			require.False(t, activated, "the previous watcher must remain active")
			require.True(t, discarded, "the unused candidate watch must be released")
		})
	}
}

func TestReloadLogLevel(t *testing.T) {
	t.Cleanup(klog.CaptureState().Restore)
	_, err := logs.GlogSetter("2")
	require.NoError(t, err)
	boot, err := (config.ConfigFileContents{}).Load()
	require.NoError(t, err)

	dir := t.TempDir()
	var restarts int
	restartErr := errors.New("API server did not become ready")
	r := reloader{
		mainFile:  filepath.Join(dir, "config.yaml"),
		dropInDir: filepath.Join(dir, "config.d"),
		applied:   boot,
		restart: func(_ context.Context, _, _ *config.Config, services ...string) error {
			require.Equal(t, []string{"kube-apiserver"}, services)
			require.False(t, klog.V(4).Enabled(), "verbosity must not change before restart succeeds")
			restarts++
			return restartErr
		},
	}
	require.NoError(t, os.Mkdir(r.dropInDir, 0700))
	dropIn := filepath.Join(r.dropInDir, "99-verbosity.yaml")
	writeConfig(t, dropIn, "debugging: {logLevel: Debug}\n")
	r.reload(t.Context())
	require.Zero(t, restarts)
	require.True(t, klog.V(4).Enabled())
	require.False(t, klog.V(5).Enabled())

	require.NoError(t, os.Remove(dropIn))
	r.reload(t.Context())
	require.Zero(t, restarts)
	require.True(t, klog.V(2).Enabled())
	require.False(t, klog.V(3).Enabled())

	writeConfig(t, dropIn, "debugging: {logLevel: Trace}\napiServer: {auditLog: {maxFiles: 20}}\n")
	r.reload(t.Context())
	require.Equal(t, 1, restarts)
	require.False(t, klog.V(3).Enabled(), "a failed restart must retain the previous level")

	restartErr = nil
	writeConfig(t, dropIn, "debugging: {logLevel: Trace}\napiServer: {auditLog: {maxFiles: 21}}\n")
	r.reload(t.Context())
	require.Equal(t, 2, restarts)
	require.True(t, klog.V(6).Enabled())
	require.False(t, klog.V(7).Enabled())
}

func TestReloadPauseAndResume(t *testing.T) {
	const (
		pause   = "configReload: {enabled: false}\n"
		resume  = "configReload: {enabled: true}\n"
		invalid = "apiServer: {tls: {minVersion: VersionTLSInvalid}}\n"
	)
	dir := t.TempDir()
	mainFile := filepath.Join(dir, "config.yaml")
	dropInDir := filepath.Join(dir, "config.d")
	require.NoError(t, os.Mkdir(dropInDir, 0700))
	switchFile := filepath.Join(dropInDir, "90-reload.yaml")
	audit := func(maxFiles int) string {
		return fmt.Sprintf("apiServer: {auditLog: {maxFiles: %d}}\n", maxFiles)
	}
	writeConfig(t, mainFile, audit(20))
	writeConfig(t, switchFile, pause)
	files, err := config.ReadConfigFiles(mainFile, dropInDir)
	require.NoError(t, err)
	boot, err := files.Load()
	require.NoError(t, err)
	require.Equal(t, 20, boot.ApiServer.AuditLog.MaxFiles, "startup applies the config even when live reload is paused")
	require.Equal(t, ptr.To(false), boot.ConfigReload.Enabled)

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node", UID: "node-uid"}}
	client := fake.NewClientset(node)
	var restarts [][2]int
	r := reloader{
		mainFile:  mainFile,
		dropInDir: dropInDir,
		applied:   boot,
		events:    &reloadEventPublisher{client: client, nodeName: node.Name},
		restart: func(_ context.Context, previous, candidate *config.Config, names ...string) error {
			require.Equal(t, []string{"kube-apiserver"}, names)
			restarts = append(restarts, [2]int{previous.ApiServer.AuditLog.MaxFiles, candidate.ApiServer.AuditLog.MaxFiles})
			return nil
		},
	}
	reload := func() { r.reload(t.Context()) }
	eventReasons := func(want ...string) {
		t.Helper()
		list, err := client.EventsV1().Events(metav1.NamespaceSystem).List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		var got []string
		for _, event := range list.Items {
			got = append(got, event.Reason)
			if event.Reason == "ConfigReloadApplied" {
				require.Contains(t, event.Note, "; fields: apiServer.auditLog.maxFiles; ")
			}
		}
		require.ElementsMatch(t, want, got)
	}
	writeConfig(t, switchFile, resume)
	reload()
	eventReasons()
	require.Empty(t, restarts, "enabling live reload alone does not restart services")

	writeConfig(t, switchFile, pause)
	writeConfig(t, mainFile, "apiServer: {auditLog: {maxFiles: []}}\n")
	reload()
	eventReasons()
	require.Same(t, boot, r.applied)
	require.Empty(t, restarts)

	writeConfig(t, mainFile, invalid)
	writeConfig(t, switchFile, resume)
	reload()
	eventReasons("ConfigReloadRejected")
	require.Same(t, boot, r.applied)
	require.Empty(t, restarts)

	writeConfig(t, mainFile, audit(25))
	reload()
	require.Equal(t, [][2]int{{20, 25}}, restarts)

	// A single edit can pause live reload and stash another setting.
	writeConfig(t, switchFile, pause+audit(30))
	reload()
	writeConfig(t, switchFile, pause+audit(35))
	reload()
	require.Equal(t, [][2]int{{20, 25}}, restarts)
	eventReasons("ConfigReloadRejected", "ConfigReloadDetected", "ConfigReloadApplied")

	// Removing the pause override restores the default and applies only the
	// latest config, not the previous values from the pause drop-in.
	writeConfig(t, mainFile, audit(40))
	reload()
	require.Equal(t, [][2]int{{20, 25}}, restarts)
	require.NoError(t, os.Remove(switchFile))
	reload()
	require.Equal(t, [][2]int{{20, 25}, {25, 40}}, restarts)
	require.Equal(t, ptr.To(true), r.applied.ConfigReload.Enabled)
	eventReasons("ConfigReloadRejected", "ConfigReloadDetected", "ConfigReloadApplied", "ConfigReloadDetected", "ConfigReloadApplied")
}

func TestReloadAfterRestartFailure(t *testing.T) {
	for _, tc := range []struct {
		recovery     string
		whileEnabled [][2]int
		afterResume  [][2]int
	}{
		{
			recovery:     "unchanged",
			whileEnabled: [][2]int{{20, 25}, {20, 30}},
			afterResume:  [][2]int{{20, 25}, {20, 30}, {30, 35}},
		},
		{
			recovery:     "restored",
			whileEnabled: [][2]int{{20, 25}},
			afterResume:  [][2]int{{20, 25}, {20, 35}},
		},
		{
			recovery:     "restore-failed",
			whileEnabled: [][2]int{{20, 25}},
			afterResume:  [][2]int{{20, 25}},
		},
	} {
		t.Run(tc.recovery, func(t *testing.T) {
			dir := t.TempDir()
			mainFile := filepath.Join(dir, "config.yaml")
			dropInDir := filepath.Join(dir, "config.d")
			require.NoError(t, os.Mkdir(dropInDir, 0700))
			switchFile := filepath.Join(dropInDir, "90-reload.yaml")
			audit := func(maxFiles int) string {
				return fmt.Sprintf("apiServer: {auditLog: {maxFiles: %d}}\n", maxFiles)
			}
			boot, err := (config.ConfigFileContents{[]byte(audit(20))}).Load()
			require.NoError(t, err)
			var attempts [][2]int
			r := reloader{
				mainFile:  mainFile,
				dropInDir: dropInDir,
				applied:   boot,
				restart: func(_ context.Context, previous, candidate *config.Config, _ ...string) error {
					attempts = append(attempts, [2]int{previous.ApiServer.AuditLog.MaxFiles, candidate.ApiServer.AuditLog.MaxFiles})
					if len(attempts) == 1 {
						return &servicemanager.RestartError{Recovery: tc.recovery, Err: errors.New("reload failed")}
					}
					return nil
				},
			}
			writeConfig(t, mainFile, audit(25))
			r.reload(t.Context())
			require.Equal(t, [][2]int{{20, 25}}, attempts)

			writeConfig(t, mainFile, audit(30))
			r.reload(t.Context())
			require.Equal(t, tc.whileEnabled, attempts)

			writeConfig(t, switchFile, "configReload: {enabled: false}\n")
			writeConfig(t, mainFile, audit(35))
			r.reload(t.Context())
			require.Equal(t, tc.whileEnabled, attempts)

			require.NoError(t, os.Remove(switchFile))
			r.reload(t.Context())
			require.Equal(t, tc.afterResume, attempts)
		})
	}
}

func TestReloadEvents(t *testing.T) {
	for _, tc := range []struct {
		name          string
		restartErr    error
		failureNote   string
		failureDetail string
		eventErr      error
		candidate     string
		rejection     string
	}{
		{
			name:      "invalid probe interval while C2CC is disabled",
			candidate: "clusterToCluster: {probeInterval: 500ms}\n",
			rejection: "probeInterval must be between 1s and 5m",
		},
		{name: "services ready"},
		{
			name: "preparation failed with public detail",
			restartErr: &servicemanager.RestartError{
				Stage:    "prepare",
				Service:  "infrastructure-services-manager",
				Recovery: "unchanged",
				Err:      fmt.Errorf("private config value: %w", FailureDetail("could not prepare router configuration")),
			},
			failureNote:   "stage: prepare; failed service: infrastructure-services-manager; recovery: unchanged",
			failureDetail: "could not prepare router configuration",
		},
		{
			name: "replacement failed but previous configuration was restored",
			restartErr: &servicemanager.RestartError{
				Stage:    "start",
				Service:  "infrastructure-services-manager",
				Recovery: "restored",
				Err:      errors.New("replacement error containing a private config value"),
			},
			failureNote: "stage: start; failed service: infrastructure-services-manager; recovery: restored",
		},
		{
			name:        "restart failure without service details",
			restartErr:  errors.New("unstructured error containing a private config value"),
			failureNote: "stage: unknown; failed service: unknown; recovery: unknown",
		},
		{name: "event API unavailable", eventErr: errors.New("event API unavailable")},
		{
			name:       "pending manual renewal conflicts with credential change",
			candidate:  "apiServer:\n  subjectAltNames: [api.example.com]\n",
			restartErr: fmt.Errorf("private-yaml-marker: %w", ErrPendingCertificateRenewal),
		},
		{
			name:      "invalid TLS version",
			candidate: "apiServer:\n  tls:\n    minVersion: VersionTLSInvalid\n    cipherSuites: [TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256]\n",
			rejection: "invalid configuration: error validating apiServer.tls: unsupported value VersionTLSInvalid for tls.MinVersion",
		},
		{
			name:      "unsupported TLS cipher",
			candidate: "apiServer:\n  tls:\n    minVersion: VersionTLS12\n    cipherSuites: [TLS_INVALID_CIPHER]\n",
			rejection: "invalid configuration: error validating apiServer.tls: unsupported cipher suite TLS_INVALID_CIPHER for TLS version VersionTLS12",
		},
		{
			name:      "etcd memory limit below minimum",
			candidate: "etcd:\n  memoryLimitMB: 1\n",
			rejection: "invalid configuration: etcd.memoryLimitMB value 1 is below the minimum allowed",
		},
		{
			name:      "malformed YAML",
			candidate: "apiServer: [private-yaml-marker\n",
			rejection: "candidate failed loading or validation",
		},
		{
			name:      "unsupported change mixed with a live log-level change",
			candidate: "certificates:\n  servingValidity: 1008h\ndebugging:\n  logLevel: Debug\n",
			rejection: "one or more changes do not support live reload",
		},
		{
			name:      "startup-only certificate policy blocks the entire candidate",
			candidate: "certificates:\n  servingValidity: 1008h\napiServer:\n  subjectAltNames: [private-yaml-marker.example.com]\n",
			rejection: "one or more changes do not support live reload",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			boot, err := (config.ConfigFileContents{}).Load()
			require.NoError(t, err)
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node", UID: "node-uid"}}
			client := fake.NewClientset(node)
			if tc.eventErr != nil {
				client.PrependReactor("create", "events", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, tc.eventErr
				})
			}
			dir := t.TempDir()
			events := client.EventsV1().Events(metav1.NamespaceSystem)
			r := reloader{
				mainFile:  filepath.Join(dir, "config.yaml"),
				dropInDir: filepath.Join(dir, "config.d"),
				applied:   boot,
				events:    &reloadEventPublisher{client: client, nodeName: node.Name},
				restart: func(ctx context.Context, _, _ *config.Config, _ ...string) error {
					require.Empty(t, tc.rejection, "a rejected candidate must not restart any services")
					list, err := events.List(ctx, metav1.ListOptions{})
					require.NoError(t, err)
					if tc.eventErr != nil {
						require.Empty(t, list.Items)
					} else {
						require.Len(t, list.Items, 1)
						require.Equal(t, "ConfigReloadDetected", list.Items[0].Reason)
					}
					return tc.restartErr
				},
			}
			candidate := tc.candidate
			if candidate == "" {
				candidate = "ingress:\n  status: Removed\n"
			}
			writeConfig(t, r.mainFile, candidate)
			r.reload(t.Context())
			if tc.rejection != "" {
				r.reload(t.Context()) // Unchanged rejected input must not emit another event.
			}
			list, err := events.List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			switch {
			case tc.rejection != "":
				require.Same(t, boot, r.applied)
				require.Len(t, list.Items, 1)
				event := list.Items[0]
				require.Equal(t, "ConfigReloadRejected", event.Reason)
				require.Equal(t, corev1.EventTypeWarning, event.Type)
				require.Equal(t, node.UID, event.Regarding.UID)
				require.Contains(t, event.Note, tc.rejection)
				require.NotContains(t, event.Note, "private-yaml-marker")
				require.NotContains(t, event.Note, "Removed")
			case errors.Is(tc.restartErr, ErrPendingCertificateRenewal):
				require.Same(t, boot, r.applied)
				require.Len(t, list.Items, 2)
				names := make(map[string]string, len(list.Items))
				for _, event := range list.Items {
					names[event.Reason] = event.Name
					if event.Reason == "ConfigReloadRejected" {
						require.Equal(t, corev1.EventTypeWarning, event.Type)
						require.Equal(t, node.UID, event.Regarding.UID)
						require.Contains(t, event.Note, ErrPendingCertificateRenewal.Error())
						require.NotContains(t, event.Note, "private-yaml-marker")
					}
				}
				id, ok := strings.CutSuffix(names["ConfigReloadRejected"], ".rejected")
				require.True(t, ok, "expected a ConfigReloadRejected event")
				require.Equal(t, id+".detected", names["ConfigReloadDetected"])
			case tc.restartErr != nil:
				require.Same(t, boot, r.applied)
				require.Len(t, list.Items, 2)
				names := make(map[string]string, len(list.Items))
				for _, event := range list.Items {
					names[event.Reason] = event.Name
					if event.Reason == "ConfigReloadFailed" {
						require.Equal(t, corev1.EventTypeWarning, event.Type)
						require.Equal(t, node.UID, event.Regarding.UID)
						require.Contains(t, event.Note, tc.failureNote)
						require.Contains(t, event.Note, "fields: ingress.status; services: infrastructure-services-manager")
						require.NotContains(t, event.Note, "private config value")
						if tc.failureDetail == "" {
							require.NotContains(t, event.Note, "; error: ")
						} else {
							require.Contains(t, event.Note, "; error: "+tc.failureDetail)
						}
					}
				}
				id, ok := strings.CutSuffix(names["ConfigReloadFailed"], ".failed")
				require.True(t, ok, "expected a ConfigReloadFailed event")
				require.Equal(t, id+".detected", names["ConfigReloadDetected"])
			case tc.eventErr != nil:
				require.Equal(t, config.StatusRemoved, r.applied.Ingress.Status)
				require.Empty(t, list.Items)
			default:
				require.Equal(t, config.StatusRemoved, r.applied.Ingress.Status)
				require.Len(t, list.Items, 2)
				names := make(map[string]string, len(list.Items))
				for _, event := range list.Items {
					require.Equal(t, "Node", event.Regarding.Kind)
					require.Equal(t, node.UID, event.Regarding.UID)
					require.Contains(t, event.Note, "ingress.status")
					require.Contains(t, event.Note, "infrastructure-services-manager")
					require.NotContains(t, event.Note, "Removed")
					names[event.Reason] = event.Name
				}
				id, ok := strings.CutSuffix(names["ConfigReloadApplied"], ".applied")
				require.True(t, ok, "expected a ConfigReloadApplied event")
				require.Equal(t, id+".detected", names["ConfigReloadDetected"])
			}
		})
	}
}

func TestIngressStatusReloadKeepsServingCredentials(t *testing.T) {
	dir := t.TempDir()
	boot, err := (config.ConfigFileContents{}).Load()
	require.NoError(t, err)
	boot.Ingress.ServingCertificate = []byte("active certificate")
	boot.Ingress.ServingKey = []byte("active key")
	wantPrevious := boot
	var statuses []config.IngressStatusEnum
	r := reloader{
		mainFile:  filepath.Join(dir, "config.yaml"),
		dropInDir: filepath.Join(dir, "config.d"),
		applied:   boot,
		restart: func(_ context.Context, previous, candidate *config.Config, names ...string) error {
			require.Equal(t, []string{"infrastructure-services-manager"}, names)
			require.Same(t, wantPrevious, previous)
			require.Equal(t, boot.Ingress.ServingCertificate, candidate.Ingress.ServingCertificate)
			require.Equal(t, boot.Ingress.ServingKey, candidate.Ingress.ServingKey)
			statuses = append(statuses, candidate.Ingress.Status)
			wantPrevious = candidate
			return nil
		},
	}
	writeConfig(t, r.mainFile, "ingress:\n  status: Removed\n")
	r.reload(t.Context())
	require.NoError(t, os.Remove(r.mainFile))
	r.reload(t.Context())
	require.Equal(t, []config.IngressStatusEnum{config.StatusRemoved, config.StatusManaged}, statuses)
}

func TestWatchReload(t *testing.T) {
	dir := t.TempDir()
	mainFile := filepath.Join(dir, "config.yaml")
	dropInDir := filepath.Join(dir, "config.d")
	nestedDir := filepath.Join(dropInDir, "nested")
	dropIn := filepath.Join(nestedDir, "90-hosts.yaml")
	original := filepath.Join(dir, "hosts-original")
	mainEdit := filepath.Join(dir, "hosts-main-edit")
	dropInEdit := filepath.Join(dir, "hosts-drop-in")
	nestedEdit := filepath.Join(dir, "hosts-nested-edit")
	for _, file := range []string{original, mainEdit, dropInEdit, nestedEdit} {
		require.NoError(t, os.WriteFile(file, []byte("127.0.0.1 localhost\n"), 0600))
	}
	writeConfig(t, mainFile, hostsYAML(original))
	files, err := config.ReadConfigFiles(mainFile, dropInDir)
	require.NoError(t, err)
	boot, err := files.Load()
	require.NoError(t, err)

	// The edit predates the watcher, but must be applied after it starts.
	writeConfig(t, mainFile, hostsYAML(mainEdit))
	restarts := make(chan string, 1)
	releaseFirst := make(chan struct{})
	r := reloader{
		mainFile:  mainFile,
		dropInDir: dropInDir,
		applied:   boot,
		restart: func(ctx context.Context, _, candidate *config.Config, _ ...string) error {
			path := candidate.DNS.Hosts.File
			select {
			case restarts <- path:
			case <-ctx.Done():
				return ctx.Err()
			}
			if path == mainEdit {
				select {
				case <-releaseFirst:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- r.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-stopped:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Error("config watcher did not stop")
		}
	})
	waitForRestart := func(want string) {
		t.Helper()
		select {
		case got := <-restarts:
			require.Equal(t, want, got)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for config reload with hosts file %q", want)
		}
	}
	waitForRestart(mainEdit)

	// A new recursive drop-in directory can arrive during a restart.
	require.NoError(t, os.MkdirAll(nestedDir, 0700))
	writeConfig(t, dropIn, hostsYAML(dropInEdit))
	close(releaseFirst)
	waitForRestart(dropInEdit)

	// In-place writes inside the newly watched directory must also fire.
	require.NoError(t, os.WriteFile(dropIn, []byte(hostsYAML(nestedEdit)), 0600))
	waitForRestart(nestedEdit)

	// Moving the tree out and back requires rebuilding watches for its paths.
	moved := filepath.Join(dir, "moved")
	require.NoError(t, os.Rename(dropInDir, moved))
	waitForRestart(mainEdit)

	// The main file is still watched after replacing its inode.
	writeConfig(t, mainFile, hostsYAML(original))
	waitForRestart(original)

	require.NoError(t, os.Rename(moved, dropInDir))
	waitForRestart(nestedEdit)
	writeConfig(t, dropIn, hostsYAML(dropInEdit))
	waitForRestart(dropInEdit)
}

func writeConfig(t *testing.T, path, yaml string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path+".tmp", []byte(yaml), 0600))
	require.NoError(t, os.Rename(path+".tmp", path))
}

func hostsYAML(path string) string {
	return fmt.Sprintf("dns:\n  hosts:\n    status: Enabled\n    file: %q\n", path)
}
