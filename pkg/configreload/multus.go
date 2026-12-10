package configreload

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openshift/microshift/pkg/config"
)

func validateMultusEnable(ctx context.Context, cfg *config.Config, packageConfig string) error {
	const packageRequired = FailureDetail("network.multus.status requires the Multus RPM's CRI-O configuration before it can be enabled live")
	info, err := os.Stat(packageConfig)
	if err != nil {
		return fmt.Errorf("%w: %w", packageRequired, err)
	}
	if !info.Mode().IsRegular() {
		return packageRequired
	}
	if cfg.MultiNode.Enabled || !cfg.Network.IsEnabled() {
		return FailureDetail("network.multus.status can only be enabled live on a single-node cluster using MicroShift-managed OVN-K")
	}

	socket := "/var/run/crio/crio.sock" // Default containerRuntimeEndpoint in the kubelet template.
	if override, present := cfg.Kubelet["containerRuntimeEndpoint"]; present {
		endpoint, _ := override.(string)
		path, ok := strings.CutPrefix(endpoint, "unix://")
		if !ok || !filepath.IsAbs(path) {
			return FailureDetail("network.multus.status requires a local CRI-O socket to enable Multus live")
		}
		socket = path
	}
	const runtimeRequired = FailureDetail("network.multus.status requires running CRI-O to use multus-cni-network as its default CNI network")
	// A package drop-in on disk does not prove CRI-O has loaded it. The CRI-O
	// status endpoint returns the running daemon's generated TOML config.
	usesMultus, err := crioUsesMultus(ctx, socket)
	if err != nil {
		return fmt.Errorf("%w: %w", runtimeRequired, err)
	}
	if !usesMultus {
		return runtimeRequired
	}
	return nil
}

func crioUsesMultus(ctx context.Context, socket string) (bool, error) {
	const timeout = 2 * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://crio/config", nil)
	if err != nil {
		return false, err
	}
	dialer := net.Dialer{Timeout: timeout}
	transport := http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false, fmt.Errorf("CRI-O config endpoint returned HTTP %d", response.StatusCode)
	}

	scanner := bufio.NewScanner(response.Body)
	inNetwork := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "[") {
			inNetwork = line == "[crio.network]"
		} else if inNetwork {
			key, value, found := strings.Cut(line, "=")
			if found && strings.TrimSpace(key) == "cni_default_network" {
				return strings.TrimSpace(value) == `"multus-cni-network"`, nil
			}
		}
	}
	return false, scanner.Err()
}
