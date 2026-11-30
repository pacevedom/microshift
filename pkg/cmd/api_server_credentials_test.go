package cmd

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/util/cryptomaterial"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/clientcmd"
)

func TestAPICredentialReload(t *testing.T) {
	const removed = "old.example.test"
	const added = "added.example.test"
	const namedHost = "named.example.test"
	dataDir := t.TempDir()
	cfg := &config.Config{
		Network: config.Network{ServiceNetwork: []string{"10.43.0.0/16"}},
		Node:    config.Node{HostnameOverride: "node.example.test", NodeIP: "192.0.2.10"},
		DNS:     config.DNS{BaseDomain: "example.test"},
		ApiServer: config.ApiServer{
			URL: "https://localhost:6443", Port: 6443, AdvertiseAddress: "10.43.0.1", SubjectAltNames: []string{removed},
		},
	}
	builder, err := certificateChainsSetup(cfg, dataDir)
	require.NoError(t, err)
	chains, err := builder.Complete()
	require.NoError(t, err)
	require.NoError(t, initKubeconfigs(cfg, chains, dataDir))
	certsDir := cryptomaterial.CertsDirectory(dataDir)
	servingDir := cryptomaterial.KubeAPIServerExternalServingCertDir(certsDir)
	certPath, keyPath := cryptomaterial.ServingCertPath(servingDir), cryptomaterial.ServingKeyPath(servingDir)
	caDir := cryptomaterial.KubeAPIServerExternalSigner(certsDir)
	caPath := cryptomaterial.CACertPath(caDir)
	admin := filepath.Join(dataDir, "resources", string(config.KubeAdmin))
	adminPath := func(host string) string { return filepath.Join(admin, host, "kubeconfig") }
	read := func(t *testing.T, path string) []byte {
		t.Helper()
		contents, err := os.ReadFile(path)
		require.NoError(t, err)
		return contents
	}
	oldCert, oldKey, caPEM := read(t, certPath), read(t, keyPath), read(t, caPath)
	oldAdmin, internalAdmin := read(t, adminPath(removed)), read(t, filepath.Join(admin, "kubeconfig"))
	updates := make(chan time.Time, 1)
	svc := &apiServerCredentials{dataDir: dataDir, lockPath: filepath.Join(dataDir, "locks", "certs"), rotationUpdates: updates}
	assertUnchanged := func(t *testing.T) {
		t.Helper()
		require.Equal(t, oldCert, read(t, certPath))
		require.Equal(t, oldKey, read(t, keyPath))
		require.Equal(t, oldAdmin, read(t, adminPath(removed)))
		require.Equal(t, internalAdmin, read(t, filepath.Join(admin, "kubeconfig")))
	}

	t.Run("SAN addition and removal roll back together", func(t *testing.T) {
		candidate := *cfg
		candidate.ApiServer.SubjectAltNames = []string{added}
		runner, err := svc.PrepareRestart(t.Context(), cfg, &candidate)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, runner.Close()) })
		assertUnchanged(t)
		require.NoFileExists(t, adminPath(added))
		require.NoError(t, runner.Run(t.Context(), make(chan struct{}), make(chan struct{})))
		pair, err := tls.LoadX509KeyPair(certPath, keyPath)
		require.NoError(t, err)
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		require.NoError(t, err)
		roots := x509.NewCertPool()
		require.True(t, roots.AppendCertsFromPEM(caPEM))
		_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: added})
		require.NoError(t, err)
		require.Error(t, leaf.VerifyHostname(removed))
		generated, err := clientcmd.LoadFromFile(adminPath(added))
		require.NoError(t, err)
		require.Equal(t, "https://"+added+":6443", generated.Clusters["microshift"].Server)
		require.Equal(t, caPEM, generated.Clusters["microshift"].CertificateAuthorityData)
		require.NoFileExists(t, adminPath(removed))
		require.Equal(t, internalAdmin, read(t, filepath.Join(admin, "kubeconfig")))
		require.NoError(t, runner.Rollback())
		assertUnchanged(t)
		require.NoFileExists(t, adminPath(added))
		require.Empty(t, updates)
	})

	t.Run("named certificates leave managed PKI and internal clients unchanged", func(t *testing.T) {
		ca, err := crypto.GetCA(caPath, cryptomaterial.CAKeyPath(caDir), "")
		require.NoError(t, err)
		custom, err := ca.MakeServerCertForDuration(sets.New(namedHost), time.Hour)
		require.NoError(t, err)
		dir := t.TempDir()
		named := config.NamedCertificateEntry{CertPath: filepath.Join(dir, "named.crt"), KeyPath: filepath.Join(dir, "named.key")}
		require.NoError(t, custom.WriteCertConfigFile(named.CertPath, named.KeyPath))
		candidate := *cfg
		bad := named
		bad.KeyPath = keyPath
		candidate.ApiServer.NamedCertificates = []config.NamedCertificateEntry{bad}
		_, err = svc.PrepareRestart(t.Context(), cfg, &candidate)
		require.ErrorContains(t, err, "named API certificate")
		assertUnchanged(t)
		require.NoFileExists(t, adminPath(namedHost))

		candidate.ApiServer.NamedCertificates = []config.NamedCertificateEntry{named}
		run := func(previous, candidate *config.Config) {
			t.Helper()
			runner, err := svc.PrepareRestart(t.Context(), previous, candidate)
			require.NoError(t, err)
			require.NoError(t, runner.Run(t.Context(), make(chan struct{}), make(chan struct{})))
			require.NoError(t, runner.Commit())
			require.NoError(t, runner.Close())
		}
		run(cfg, &candidate)
		generated, err := clientcmd.LoadFromFile(adminPath(namedHost))
		require.NoError(t, err)
		cluster := generated.Clusters["microshift"]
		require.Equal(t, "https://"+namedHost+":6443", cluster.Server)
		require.Empty(t, cluster.CertificateAuthorityData)
		assertUnchanged(t)
		run(&candidate, cfg)
		require.NoFileExists(t, adminPath(namedHost))
		assertUnchanged(t)
	})
}
