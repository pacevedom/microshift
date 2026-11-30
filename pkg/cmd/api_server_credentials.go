package cmd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/microshift/pkg/admin/certificates"
	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/configreload"
	"github.com/openshift/microshift/pkg/servicemanager"
	"github.com/openshift/microshift/pkg/util"
	"github.com/openshift/microshift/pkg/util/cryptomaterial"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

const externalAPISignerName = "kube-apiserver-external-signer"
const externalAPILeafName = "kube-external-serving"

type apiServerCredentials struct {
	dataDir, lockPath string
	rotationUpdates   chan time.Time
}

func (*apiServerCredentials) Name() string           { return "api-server-credentials" }
func (*apiServerCredentials) Dependencies() []string { return nil }

// Startup establishes the managed PKI before entering the service graph. The
// one-shot service reconciles the external admin kubeconfigs before the API
// server starts. It is also safe to run after rolling back a failed reload.
func (s *apiServerCredentials) PrepareRun(_ context.Context, cfg *config.Config) (servicemanager.Runner, error) {
	return servicemanager.RunFunc(func(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
		defer close(stopped)
		lock, err := waitForCertificateStartupLock(ctx, s.lockPath, certificateStartupLockTimeout)
		if err != nil {
			return fmt.Errorf("acquire certificate operation lock: %w", err)
		}
		err = ctx.Err()
		if err == nil {
			err = reconcileExternalAdminKubeconfigs(cfg, s.dataDir)
		}
		if err := errors.Join(err, lock.Close()); err != nil {
			return err
		}
		close(ready)
		return nil
	}), nil
}

func (s *apiServerCredentials) PrepareRestart(ctx context.Context, previous, candidate *config.Config) (servicemanager.TransactionalRunner, error) {
	lock, err := certificates.Lock(s.lockPath, true)
	if err != nil {
		return nil, fmt.Errorf("acquire certificate operation lock: %w", err)
	}
	run, err := s.prepareCredentials(ctx, previous, candidate)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	run.lock = lock
	return run, nil
}

func (s *apiServerCredentials) prepareCredentials(ctx context.Context, previous, candidate *config.Config) (*apiCredentialActivation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sanChanged := !slices.Equal(previous.ApiServer.SubjectAltNames, candidate.ApiServer.SubjectAltNames)
	if sanChanged {
		pending, err := readPendingCertificateRenewal(&certificates.Transaction{DataDir: s.dataDir})
		if err != nil {
			return nil, fmt.Errorf("check pending certificate renewal: %w", err)
		}
		if pending != nil {
			return nil, configreload.ErrPendingCertificateRenewal
		}
	}

	namedChanged := !slices.EqualFunc(previous.ApiServer.NamedCertificates, candidate.ApiServer.NamedCertificates, func(a, b config.NamedCertificateEntry) bool {
		return a.CertPath == b.CertPath && a.KeyPath == b.KeyPath && slices.Equal(a.Names, b.Names)
	})
	files, err := externalAdminKubeconfigFiles(candidate, s.dataDir, namedChanged)
	if err != nil {
		return nil, err
	}
	var rotationDate time.Time
	if sanChanged {
		rotationDate, err = stageExternalAPIServingCertificate(candidate, s.dataDir, files)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	transaction, err := certificates.PrepareAPIFileTransaction(s.dataDir, files)
	if err != nil {
		return nil, err
	}
	return &apiCredentialActivation{transaction: transaction, rotationDate: rotationDate, rotationUpdates: s.rotationUpdates}, nil
}

type apiCredentialActivation struct {
	transaction     *certificates.APIFileTransaction
	lock            *os.File
	rotationDate    time.Time
	rotationUpdates chan time.Time
}

func (r *apiCredentialActivation) Run(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
	defer close(stopped)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.transaction.Activate(); err != nil {
		return err
	}
	close(ready)
	return nil
}

func (r *apiCredentialActivation) Commit() error {
	if err := r.transaction.Finalize(); err != nil {
		return err
	}
	if !r.rotationDate.IsZero() && r.rotationUpdates != nil {
		// Restarts are serialized, so only the latest deadline needs delivery.
		select {
		case <-r.rotationUpdates:
		default:
		}
		r.rotationUpdates <- r.rotationDate
	}
	return nil
}

func (r *apiCredentialActivation) Rollback() error { return r.transaction.Rollback() }
func (r *apiCredentialActivation) Close() error    { return r.lock.Close() }

func reconcileExternalAdminKubeconfigs(cfg *config.Config, dataDir string) error {
	files, err := externalAdminKubeconfigFiles(cfg, dataDir, false)
	if err != nil {
		return err
	}
	transaction, err := certificates.PrepareAPIFileTransaction(dataDir, files)
	if err != nil {
		return err
	}
	if err := transaction.Activate(); err != nil {
		return errors.Join(err, transaction.Rollback())
	}
	if err := transaction.Finalize(); err != nil {
		return errors.Join(err, transaction.Rollback())
	}
	return nil
}

// Relative paths are limited to the generated per-host files. The kubeconfig at
// the root of kubeadmin is for internal API clients and is never included.
func externalAdminKubeconfigFiles(cfg *config.Config, dataDir string, strictNamed bool) (map[string][]byte, error) {
	root := filepath.Join("resources", string(config.KubeAdmin))
	certsDir := cryptomaterial.CertsDirectory(dataDir)
	trust, err := os.ReadFile(cryptomaterial.CACertPath(cryptomaterial.KubeAPIServerExternalSigner(certsDir)))
	if err != nil {
		return nil, fmt.Errorf("read external API trust: %w", err)
	}
	adminDir := cryptomaterial.AdminKubeconfigClientCertDir(certsDir)
	clientCert, err := os.ReadFile(cryptomaterial.ClientCertPath(adminDir))
	if err != nil {
		return nil, err
	}
	clientKey, err := os.ReadFile(cryptomaterial.ClientKeyPath(adminDir))
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(cfg.ApiServer.URL)
	if err != nil {
		return nil, fmt.Errorf("parse API URL: %w", err)
	}

	files := make(map[string][]byte)
	add := func(name string, u url.URL, ca []byte) error {
		path, err := adminKubeconfigPath(root, name)
		if err != nil {
			return err
		}
		u.Host = net.JoinHostPort(name, strconv.Itoa(cfg.ApiServer.Port))
		data, err := clientcmd.Write(util.ClientCertificateKubeconfig(u.String(), ca, clientCert, clientKey))
		if err != nil {
			return err
		}
		files[path] = data
		return nil
	}
	for _, name := range slices.Concat(cfg.ApiServer.SubjectAltNames, []string{cfg.Node.HostnameOverride}) {
		if err := add(name, *u, trust); err != nil {
			return nil, err
		}
	}

	for _, named := range cfg.ApiServer.NamedCertificates {
		names, err := util.GetSNIsFromCert(named.CertPath, named.Names)
		if err != nil {
			if strictNamed {
				return nil, fmt.Errorf("read named certificate %q: %w", named.CertPath, err)
			}
			klog.Warningf("Unparsable certificates are ignored, error: %v", err)
			continue
		}
		if strictNamed {
			if err := validateNamedAPICertificate(cfg, named, names, time.Now()); err != nil {
				return nil, err
			}
		}
		names = slices.DeleteFunc(names, func(name string) bool { return name == "" || util.IsWildcardDNS(name) })
		if len(names) == 0 {
			names = []string{cfg.Node.NodeIP}
		}
		for _, name := range names {
			if !util.VerifyAllowedSNI(cfg.ApiServer.AdvertiseAddress, cfg.Network.ClusterNetwork, cfg.Network.ServiceNetwork, name) {
				continue
			}
			if err := add(name, url.URL{Scheme: "https"}, nil); err != nil {
				return nil, err
			}
		}
	}

	existing, err := os.ReadDir(filepath.Join(dataDir, root))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range existing {
		if !entry.IsDir() {
			continue
		}
		path, err := adminKubeconfigPath(root, entry.Name())
		if err != nil {
			return nil, err
		}
		if _, wanted := files[path]; !wanted {
			files[path] = nil
		}
	}
	return files, nil
}

func validateNamedAPICertificate(cfg *config.Config, named config.NamedCertificateEntry, names []string, now time.Time) error {
	pair, err := tls.LoadX509KeyPair(named.CertPath, named.KeyPath)
	if err != nil {
		return fmt.Errorf("load named API certificate %q: %w", named.CertPath, err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return fmt.Errorf("parse named API certificate %q: %w", named.CertPath, err)
	}
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return fmt.Errorf("named API certificate %q is not currently valid", named.CertPath)
	}
	for _, name := range names {
		if !util.VerifyAllowedSNI(cfg.ApiServer.AdvertiseAddress, cfg.Network.ClusterNetwork, cfg.Network.ServiceNetwork, name) {
			return fmt.Errorf("named API certificate %q conflicts with an internal API address", named.CertPath)
		}
	}
	return nil
}

func stageExternalAPIServingCertificate(cfg *config.Config, dataDir string, files map[string][]byte) (time.Time, error) {
	signerDir := cryptomaterial.KubeAPIServerExternalSigner(cryptomaterial.CertsDirectory(dataDir))
	// No serial file: staging must not mutate the live CA. The signer uses a
	// random serial when no serial file is configured.
	ca, err := crypto.GetCA(cryptomaterial.CACertPath(signerDir), cryptomaterial.CAKeyPath(signerDir), "")
	if err != nil {
		return time.Time{}, fmt.Errorf("load external API signer: %w", err)
	}
	now := time.Now()
	issuer := ca.Config.Certs[0]
	if now.Before(issuer.NotBefore) || !now.Before(issuer.NotAfter) {
		return time.Time{}, fmt.Errorf("external API signer is not currently valid")
	}
	lifetime := alignedCertificateValidity(now, cfg.Certificates.ServingDuration())
	material, err := ca.MakeServerCertForDuration(sets.New(externalAPIServerNames(cfg)...), lifetime, func(leaf *x509.Certificate) error {
		if leaf.NotAfter.After(issuer.NotAfter) {
			leaf.NotAfter = issuer.NotAfter
		}
		return nil
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("issue external API serving certificate: %w", err)
	}
	cert, key, err := material.GetPEMBytes()
	if err != nil {
		return time.Time{}, err
	}
	// Derive the same relative paths as the serving runner.
	serving := cryptomaterial.KubeAPIServerExternalServingCertDir(cryptomaterial.CertsDirectory(""))
	files[cryptomaterial.ServingCertPath(serving)] = cert
	files[cryptomaterial.ServingKeyPath(serving)] = key

	inventory, err := loadCertificateInventory(cfg, dataDir)
	if err != nil {
		return time.Time{}, err
	}
	var rotationDate time.Time
	for _, entry := range inventory {
		if slices.Equal(entry.Path, []string{externalAPISignerName, externalAPILeafName}) {
			entry.Certificate = *material.Certs[0]
		}
		deadline, err := entry.RotationDeadline()
		if err != nil {
			return time.Time{}, err
		}
		if rotationDate.IsZero() || deadline.Before(rotationDate) {
			rotationDate = deadline
		}
	}
	return rotationDate, nil
}
