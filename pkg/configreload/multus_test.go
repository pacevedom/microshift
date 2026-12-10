package configreload

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/openshift/microshift/pkg/config"
	"github.com/stretchr/testify/require"
)

func TestValidateMultusEnable(t *testing.T) {
	dir := t.TempDir()
	packageConfig := filepath.Join(dir, "multus.conf")
	cfg := config.Config{Kubelet: map[string]any{"containerRuntimeEndpoint": "unix://" + filepath.Join(dir, "crio.sock")}}
	require.ErrorContains(t, validateMultusEnable(t.Context(), &cfg, packageConfig), "requires the Multus RPM")
	require.NoError(t, os.WriteFile(packageConfig, []byte("[crio.network]\ncni_default_network = \"multus-cni-network\"\n"), 0600))
	require.ErrorContains(t, validateMultusEnable(t.Context(), &cfg, packageConfig), "requires running CRI-O")

	listener, err := net.Listen("unix", filepath.Join(dir, "crio.sock"))
	require.NoError(t, err)
	responses := make(chan string, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/config" {
			http.NotFound(w, r)
			return
		}
		select {
		case body := <-responses:
			_, _ = fmt.Fprint(w, body)
		case <-r.Context().Done():
		}
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		require.NoError(t, server.Close())
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	})

	responses <- "[crio.runtime]\ncni_default_network = \"multus-cni-network\"\n[crio.network]\n  cni_default_network = \"ovn-kubernetes\"\n"
	require.ErrorContains(t, validateMultusEnable(t.Context(), &cfg, packageConfig), "requires running CRI-O")

	responses <- "[crio.network]\n  network_dir = \"/etc/cni/net.d/\"\n  cni_default_network = \"multus-cni-network\"\n"
	require.NoError(t, validateMultusEnable(t.Context(), &cfg, packageConfig))
}
