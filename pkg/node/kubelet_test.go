package node

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openshift/microshift/pkg/config"
	kubeletoptions "k8s.io/kubernetes/cmd/kubelet/app/options"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_GenerateConfig(t *testing.T) {
	cfg := config.NewDefault()
	cfg.Kubelet = map[string]any{
		"cpuManagerPolicy": "static",
		// Reserved keys are MicroShift-owned kubelet flags and must never
		// appear in the generated KubeletConfiguration.
		"imageCredentialProviderConfigPath": "/etc/microshift/credential-providers.yaml",
		"imageCredentialProviderBinDir":     "/usr/libexec/microshift/credential-providers",
		"reservedMemory": []any{
			map[string]any{
				"limits": map[string]any{
					"memory": "1100Mi",
				},
				"numaNode": float64(0),
			},
		},
		"kubeReserved": map[string]any{
			"memory": "500Mi",
		},
		"evictionHard": map[string]any{
			"imagefs.available": "15%",
			"memory.available":  "100Mi",
			"nodefs.available":  "10%",
			"nodefs.inodesFree": "5%",
		},
	}

	expectedConfigPart := `cpuManagerPolicy: static
evictionHard:
  imagefs.available: 15%
  memory.available: 100Mi
  nodefs.available: 10%
  nodefs.inodesFree: 5%
kubeReserved:
  memory: 500Mi
reservedMemory:
- limits:
    memory: 1100Mi
  numaNode: 0`

	kubelet := &KubeletServer{}
	data, err := kubelet.generateConfig(cfg)
	assert.NoError(t, err)
	assert.Contains(t, string(data), expectedConfigPart)
	// The reserved keys are stripped from the passthrough config.
	assert.NotContains(t, string(data), "imageCredentialProviderConfigPath")
	assert.NotContains(t, string(data), "imageCredentialProviderBinDir")
}

func Test_GenerateConfig_EmptyKubelet(t *testing.T) {
	// An empty (or reserved-keys-only) kubelet map must not inject anything into
	// the generated KubeletConfiguration: the output must match the nil-map case,
	// with no stray "{}" appended.
	kubelet := &KubeletServer{}

	nilCfg := config.NewDefault()
	nilCfg.Kubelet = nil
	nilData, err := kubelet.generateConfig(nilCfg)
	assert.NoError(t, err)

	emptyCfg := config.NewDefault()
	emptyCfg.Kubelet = map[string]any{}
	emptyData, err := kubelet.generateConfig(emptyCfg)
	assert.NoError(t, err)

	assert.Equal(t, string(nilData), string(emptyData))
	assert.NotContains(t, string(emptyData), "{}")
}

func TestKubeletPrepareRun(t *testing.T) {
	definition := &KubeletServer{}
	cfg := config.NewDefault()
	cfg.Kubelet = map[string]any{
		"maxPods":     99, // Overrides a default key via the upstream v1beta1 lenient decoder.
		"tlsCertFile": "local.crt",
	}

	first, err := definition.PrepareRun(t.Context(), cfg)
	require.NoError(t, err)
	second, err := definition.PrepareRun(t.Context(), cfg)
	require.NoError(t, err)
	require.NotSame(t, first, second)
	assert.Equal(t, &KubeletServer{}, definition)

	runner := first.(*KubeletServer)
	assert.Contains(t, string(runner.configYAML), "tlsCertFile: local.crt")
	assert.EqualValues(t, 99, runner.kubeconfig.MaxPods)
	assert.Equal(t, filepath.Join(filepath.Dir(kubeletConfigPath), "local.crt"), runner.kubeconfig.TLSCertFile)
}

func TestKubeletPrepareRunInvalidConfiguration(t *testing.T) {
	t.Run("invalid credential flags", func(t *testing.T) {
		cfg := config.NewDefault()
		cfg.Kubelet = map[string]any{"imageCredentialProviderConfigPath": "/etc/microshift/cp.yaml"}
		runner, err := (&KubeletServer{}).PrepareRun(t.Context(), cfg)
		require.ErrorContains(t, err, "must be set together")
		assert.Nil(t, runner)
	})

	t.Run("invalid kubelet YAML", func(t *testing.T) {
		cfg := config.NewDefault()
		cfg.Kubelet = map[string]any{"cpuManagerPolicy": []string{"static"}}
		runner, err := (&KubeletServer{}).PrepareRun(t.Context(), cfg)
		require.ErrorContains(t, err, "failed to load kubelet config")
		assert.Nil(t, runner)
	})
}

func TestDecodeKubeletConfigDoesNotUseOnDiskFile(t *testing.T) {
	name := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(name, []byte("existing"), 0600))
	data := []byte("kind: KubeletConfiguration\napiVersion: kubelet.config.k8s.io/v1beta1\n")

	_, err := decodeConfig(t.Context(), name, data)
	require.NoError(t, err)
	existing, err := os.ReadFile(name)
	require.NoError(t, err)
	assert.Equal(t, "existing", string(existing))
}

func Test_setImageCredentialProviderFlags(t *testing.T) {
	// The full validation (decode, semantics, trusted-path/ownership) is covered by
	// pkg/config/kubeletcredential, which can inject a fake root-ownership hook.
	// setImageCredentialProviderFlags calls the real Validate, so these cases only
	// exercise the wiring that needs no privileged filesystem: the inactive case
	// and error propagation.
	t.Run("leaves flags empty and returns no error when not configured", func(t *testing.T) {
		cfg := config.NewDefault()
		flags := kubeletoptions.NewKubeletFlags()
		require.NoError(t, setImageCredentialProviderFlags(flags, cfg))
		assert.Empty(t, flags.ImageCredentialProviderConfigPath)
		assert.Empty(t, flags.ImageCredentialProviderBinDir)
	})

	t.Run("returns an error for an invalid configuration", func(t *testing.T) {
		cfg := config.NewDefault()
		// Only one of the two keys set: validation rejects it ("must be set
		// together") without touching the filesystem, so it fails as non-root.
		cfg.Kubelet = map[string]any{
			"imageCredentialProviderConfigPath": "/etc/microshift/cp.yaml",
		}
		flags := kubeletoptions.NewKubeletFlags()
		err := setImageCredentialProviderFlags(flags, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be set together")
	})
}
