/*
Copyright © 2021 MicroShift Contributors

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
package cmd

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"

	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/apiserver/pkg/authentication/user"
	apiserveroptions "k8s.io/kubernetes/pkg/controlplane/apiserver/options"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/configreload"
	"github.com/openshift/microshift/pkg/util"
	"github.com/openshift/microshift/pkg/util/cryptomaterial"
	"github.com/openshift/microshift/pkg/util/cryptomaterial/certchains"
)

func initCerts(cfg *config.Config) (*certchains.CertificateChains, error) {
	certChains, err := certSetup(cfg)
	if err != nil {
		return nil, err
	}

	// we cannot just remove the certs dir and regenerate all the certificates
	// because there are some long-lived certs and CAs that shouldn't be swapped
	// - for example system:admin client certs, KAS serving CAs
	regenCerts, err := certsToRegenerate(certChains.Inventory(), time.Now())
	if err != nil {
		return nil, err
	}
	for _, c := range regenCerts {
		if err := certChains.Regenerate(c...); err != nil {
			return nil, err
		}
	}

	return certChains, nil
}

func certSetup(cfg *config.Config) (*certchains.CertificateChains, error) {
	builder, err := certificateChainsSetup(cfg, config.DataDir)
	if err != nil {
		return nil, err
	}

	certChains, err := builder.Complete()
	if err != nil {
		return nil, err
	}

	saKeyDir := filepath.Join(config.DataDir, "/resources/kube-apiserver/secrets/service-account-key")
	if err := util.EnsureKeyPair(
		filepath.Join(saKeyDir, "service-account.pub"),
		filepath.Join(saKeyDir, "service-account.key"),
	); err != nil {
		return nil, err
	}

	cfg.Ingress.ServingCertificate, cfg.Ingress.ServingKey, err = certChains.GetCertKey("ingress-ca", "router-default-serving")
	if err != nil {
		return nil, err
	}

	return certChains, nil
}

//nolint:ireturn // Callers choose read-only inventory loading or certificate creation.
func certificateChainsSetup(cfg *config.Config, dataDir string) (certchains.CertificateChainsBuilder, error) {
	if err := cfg.Certificates.Validate(); err != nil {
		return nil, err
	}
	startTime := time.Now()
	alignValidity := func(baseValidity time.Duration) time.Duration {
		return alignedCertificateValidity(startTime, baseValidity)
	}

	_, svcNet, err := net.ParseCIDR(cfg.Network.ServiceNetwork[0])
	if err != nil {
		return nil, err
	}

	_, apiServerServiceIP, err := apiserveroptions.ServiceIPRange(*svcNet)
	if err != nil {
		return nil, err
	}

	certsDir := cryptomaterial.CertsDirectory(dataDir)

	builder := certchains.NewCertificateChains(
		// ------------------------------
		// CLIENT CERTIFICATE SIGNERS
		// ------------------------------

		// kube-control-plane-signer
		certchains.NewCertificateSigner(
			"kube-control-plane-signer",
			cryptomaterial.KubeControlPlaneSignerCertDir(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("control-plane").WithClientCertificates(
			&certchains.ClientCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "kube-controller-manager",
					Service:        "kube-controller-manager",
					Validity:       alignValidity(cryptomaterial.ShortLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyStandard,
				},
				UserInfo: &user.DefaultInfo{Name: "system:kube-controller-manager"},
			},
			&certchains.ClientCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "kube-scheduler",
					Service:        "kube-scheduler",
					Validity:       alignValidity(cryptomaterial.ShortLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyStandard,
				},
				UserInfo: &user.DefaultInfo{Name: "system:kube-scheduler"},
			},
			&certchains.ClientCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "cluster-policy-controller",
					Service:        "cluster-policy-controller",
					Validity:       alignValidity(cryptomaterial.ShortLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyStandard,
				},
				UserInfo: &user.DefaultInfo{Name: "system:kube-controller-manager"},
			},
			&certchains.ClientCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "route-controller-manager",
					Service:        "route-controller-manager",
					Validity:       alignValidity(cryptomaterial.ShortLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyStandard,
				},
				UserInfo: serviceaccount.UserInfo("openshift-route-controller-manager", "route-controller-manager-sa", ""),
			}),

		// kube-apiserver-to-kubelet-signer
		certchains.NewCertificateSigner(
			"kube-apiserver-to-kubelet-signer",
			cryptomaterial.KubeAPIServerToKubeletSignerCertDir(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("kube-apiserver").WithClientCertificates(
			&certchains.ClientCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "kube-apiserver-to-kubelet-client",
					Service:        "kube-apiserver",
					Validity:       alignValidity(cryptomaterial.ShortLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyStandard,
				},
				UserInfo: &user.DefaultInfo{Name: "system:kube-apiserver", Groups: []string{"kube-master"}},
			}).WithClientCertificates(
			&certchains.ClientCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "metrics-server-kubelet-client",
					Service:        "metrics-server",
					Validity:       alignValidity(cryptomaterial.ShortLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyStandard,
				},
				UserInfo: &user.DefaultInfo{Name: "system:metrics-server"},
			}),

		// admin-kubeconfig-signer
		certchains.NewCertificateSigner(
			"admin-kubeconfig-signer",
			cryptomaterial.AdminKubeconfigSignerDir(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("authentication").WithClientCertificates(
			&certchains.ClientCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "admin-kubeconfig-client",
					Service:        "authentication",
					Validity:       alignValidity(cryptomaterial.LongLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyExtended,
				},
				UserInfo: &user.DefaultInfo{Name: "system:admin", Groups: []string{"system:masters"}},
			}).WithClientCertificates(
			&certchains.ClientCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "openshift-observability-client",
					Service:        "observability",
					Validity:       alignValidity(cryptomaterial.ShortLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyStandard,
				},
				UserInfo: &user.DefaultInfo{Name: "openshift-observability-client"},
			},
		),

		// kubelet + CSR signing chain
		certchains.NewCertificateSigner(
			"kubelet-signer",
			cryptomaterial.KubeletCSRSignerSignerCertDir(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("kubelet").WithSubCAs(
			certchains.NewCertificateSigner(
				"kube-csr-signer",
				cryptomaterial.CSRSignerCertDir(certsDir),
				alignValidity(cfg.Certificates.CADuration()),
			).WithService("kubelet").WithClientCertificates(
				&certchains.ClientCertificateSigningRequestInfo{
					CSRMeta: certchains.CSRMeta{
						Name:           "kubelet-client",
						Service:        "kubelet",
						Validity:       alignValidity(cryptomaterial.ShortLivedCertificateValidity),
						RotationPolicy: certchains.RotationPolicyStandard,
					},
					// userinfo per https://kubernetes.io/docs/reference/access-authn-authz/node/#overview
					UserInfo: &user.DefaultInfo{Name: "system:node:" + cfg.CanonicalNodeName(), Groups: []string{"system:nodes"}},
				},
			).WithServingCertificates(
				&certchains.ServingCertificateSigningRequestInfo{
					CSRMeta: certchains.CSRMeta{
						Name:     "kubelet-server",
						Service:  "kubelet",
						Validity: alignValidity(cfg.Certificates.ServingDuration()),
					},
					Hostnames: []string{cfg.Node.HostnameOverride, cfg.Node.NodeIP},
				},
			),
		),
		certchains.NewCertificateSigner(
			"aggregator-signer",
			cryptomaterial.AggregatorSignerDir(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("kube-apiserver").WithClientCertificates(
			&certchains.ClientCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "aggregator-client",
					Service:        "kube-apiserver",
					Validity:       alignValidity(cryptomaterial.ShortLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyStandard,
				},
				UserInfo: &user.DefaultInfo{Name: "system:openshift-aggregator"},
			},
		),

		//------------------------------
		// SERVING CERTIFICATE SIGNERS
		//------------------------------
		certchains.NewCertificateSigner(
			"service-ca",
			cryptomaterial.ServiceCADir(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("service-ca").WithServingCertificates(
			&certchains.ServingCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:     "route-controller-manager-serving",
					Service:  "route-controller-manager",
					Validity: alignValidity(cfg.Certificates.ServingDuration()),
				},
				Hostnames: []string{
					"route-controller-manager.openshift-route-controller-manager.svc",
					"route-controller-manager.openshift-route-controller-manager.svc.cluster.local",
				},
			},
		),

		certchains.NewCertificateSigner(
			"ingress-ca",
			cryptomaterial.IngressCADir(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("ingress").WithServingCertificates(
			&certchains.ServingCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:     "router-default-serving",
					Service:  "ingress",
					Validity: alignValidity(cfg.Certificates.ServingDuration()),
				},
				Hostnames: []string{
					"*.apps." + cfg.DNS.BaseDomain, // wildcard for any additional auto-generated domains
				},
			},
		),

		// this signer replaces the loadbalancer signers of OCP, we don't need those
		// in Microshift
		certchains.NewCertificateSigner(
			externalAPISignerName,
			cryptomaterial.KubeAPIServerExternalSigner(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("kube-apiserver").WithServingCertificates(
			&certchains.ServingCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:     externalAPILeafName,
					Service:  "kube-apiserver",
					Validity: alignValidity(cfg.Certificates.ServingDuration()),
				},
				Hostnames: externalAPIServerNames(cfg),
			},
		),

		certchains.NewCertificateSigner(
			"kube-apiserver-localhost-signer",
			cryptomaterial.KubeAPIServerLocalhostSigner(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("kube-apiserver").WithServingCertificates(
			&certchains.ServingCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:     "kube-apiserver-localhost-serving",
					Service:  "kube-apiserver",
					Validity: alignValidity(cfg.Certificates.ServingDuration()),
				},
				Hostnames: []string{
					"localhost",
				},
			},
		),

		certchains.NewCertificateSigner(
			"kube-apiserver-service-network-signer",
			cryptomaterial.KubeAPIServerServiceNetworkSigner(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("kube-apiserver").WithServingCertificates(
			&certchains.ServingCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:     "kube-apiserver-service-network-serving",
					Service:  "kube-apiserver",
					Validity: alignValidity(cfg.Certificates.ServingDuration()),
				},
				Hostnames: []string{
					"kubernetes",
					"kubernetes.default",
					"kubernetes.default.svc",
					"kubernetes.default.svc.cluster.local",
					"openshift",
					"openshift.default",
					"openshift.default.svc",
					"openshift.default.svc.cluster.local",
					"api." + cfg.DNS.BaseDomain,
					"api-int." + cfg.DNS.BaseDomain,
					cfg.ApiServer.AdvertiseAddress,
					apiServerServiceIP.String(),
				},
			},
		),

		//------------------------------
		// 	ETCD CERTIFICATE SIGNER
		//------------------------------
		certchains.NewCertificateSigner(
			"etcd-signer",
			cryptomaterial.EtcdSignerDir(certsDir),
			alignValidity(cfg.Certificates.CADuration()),
		).WithService("etcd").WithClientCertificates(
			&certchains.ClientCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "apiserver-etcd-client",
					Service:        "kube-apiserver",
					Validity:       alignValidity(cryptomaterial.LongLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyExtended,
				},
				UserInfo: &user.DefaultInfo{Name: "etcd", Groups: []string{"etcd"}},
			},
		).WithPeerCertificiates(
			&certchains.PeerCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "etcd-peer",
					Service:        "etcd",
					Validity:       alignValidity(cryptomaterial.LongLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyExtended,
				},
				UserInfo:  &user.DefaultInfo{Name: "system:etcd-peer:etcd-client", Groups: []string{"system:etcd-peers"}},
				Hostnames: []string{"localhost", cfg.Node.HostnameOverride, cfg.Node.NodeIP},
			},
			&certchains.PeerCertificateSigningRequestInfo{
				CSRMeta: certchains.CSRMeta{
					Name:           "etcd-serving",
					Service:        "etcd",
					Validity:       alignValidity(cryptomaterial.LongLivedCertificateValidity),
					RotationPolicy: certchains.RotationPolicyExtended,
				},
				UserInfo:  &user.DefaultInfo{Name: "system:etcd-server:etcd-client", Groups: []string{"system:etcd-servers"}},
				Hostnames: []string{"localhost", cfg.Node.HostnameOverride, cfg.Node.NodeIP},
			},
		),
	).WithCABundle(
		cryptomaterial.TotalClientCABundlePath(certsDir),
		[]string{"kube-control-plane-signer"},
		[]string{"kube-apiserver-to-kubelet-signer"},
		[]string{"admin-kubeconfig-signer"},
		[]string{"kubelet-signer"},
		[]string{"kubelet-signer", "kube-csr-signer"},
	).WithCABundle(
		cryptomaterial.KubeletClientCAPath(certsDir),
		[]string{"kube-control-plane-signer"},
		[]string{"kube-apiserver-to-kubelet-signer"},
		[]string{"admin-kubeconfig-signer"},
		[]string{"kubelet-signer"},
		[]string{"kubelet-signer", "kube-csr-signer"},
	).WithCABundle(
		cryptomaterial.KubeletServingCAPath(certsDir),
		[]string{"kubelet-signer"},
		[]string{"kubelet-signer", "kube-csr-signer"},
	).WithCABundle(
		cryptomaterial.ServiceAccountTokenCABundlePath(certsDir),
		[]string{"kube-apiserver-localhost-signer"},
		[]string{"kube-apiserver-service-network-signer"},
		[]string{"kube-apiserver-external-signer"},
	)

	return builder, nil
}

func alignedCertificateValidity(now time.Time, duration time.Duration) time.Duration {
	nextMidnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
	return nextMidnight.Add(duration).Sub(now)
}

func externalAPIServerNames(cfg *config.Config) []string {
	names := slices.Concat([]string{cfg.Node.HostnameOverride, "api." + cfg.DNS.BaseDomain}, cfg.ApiServer.SubjectAltNames)
	// Advertising the node IP reserves it for in-cluster clients. Including it
	// on the external cert as well would make connections without SNI ambiguous.
	if cfg.ApiServer.AdvertiseAddress != cfg.Node.NodeIP {
		names = append(names, cfg.Node.NodeIP)
	}
	return names
}

func initKubeconfigs(cfg *config.Config, certChains *certchains.CertificateChains, dataDir string) error {
	if err := initInternalKubeconfigs(cfg, certChains, dataDir); err != nil {
		return err
	}
	return reconcileExternalAdminKubeconfigs(cfg, dataDir)
}

func initInternalKubeconfigs(
	cfg *config.Config,
	certChains *certchains.CertificateChains,
	dataDir string,
) error {
	kubeconfigPath := func(id config.KubeConfigID) string {
		return filepath.Join(dataDir, "resources", string(id), "kubeconfig")
	}
	internalTrustPEM, err := os.ReadFile(cryptomaterial.CACertPath(cryptomaterial.KubeAPIServerLocalhostSigner(cryptomaterial.CertsDirectory(dataDir))))
	if err != nil {
		return fmt.Errorf("failed to load the internal trust signer: %v", err)
	}

	adminKubeconfigCertPEM, adminKubeconfigKeyPEM, err := certChains.GetCertKey("admin-kubeconfig-signer", "admin-kubeconfig-client")
	if err != nil {
		return err
	}

	if err := util.KubeConfigWithClientCerts(
		kubeconfigPath(config.KubeAdmin),
		cfg.ApiServer.URL,
		internalTrustPEM,
		adminKubeconfigCertPEM,
		adminKubeconfigKeyPEM,
	); err != nil {
		return err
	}

	kcmCertPEM, kcmKeyPEM, err := certChains.GetCertKey("kube-control-plane-signer", "kube-controller-manager")
	if err != nil {
		return err
	}
	if err := util.KubeConfigWithClientCerts(
		kubeconfigPath(config.KubeControllerManager),
		cfg.ApiServer.URL,
		internalTrustPEM,
		kcmCertPEM,
		kcmKeyPEM,
	); err != nil {
		return err
	}

	schedulerCertPEM, schedulerKeyPEM, err := certChains.GetCertKey("kube-control-plane-signer", "kube-scheduler")
	if err != nil {
		return err
	}
	if err := util.KubeConfigWithClientCerts(
		kubeconfigPath(config.KubeScheduler),
		cfg.ApiServer.URL,
		internalTrustPEM,
		schedulerCertPEM, schedulerKeyPEM,
	); err != nil {
		return err
	}

	kubeletCertPEM, kubeletKeyPEM, err := certChains.GetCertKey("kubelet-signer", "kube-csr-signer", "kubelet-client")
	if err != nil {
		return err
	}
	if err := util.KubeConfigWithClientCerts(
		kubeconfigPath(config.Kubelet),
		cfg.ApiServer.URL,
		internalTrustPEM,
		kubeletCertPEM, kubeletKeyPEM,
	); err != nil {
		return err
	}
	clusterPolicyControllerCertPEM, clusterPolicyControllerKeyPEM, err := certChains.GetCertKey("kube-control-plane-signer", "cluster-policy-controller")
	if err != nil {
		return err
	}
	if err := util.KubeConfigWithClientCerts(
		kubeconfigPath(config.ClusterPolicyController),
		cfg.ApiServer.URL,
		internalTrustPEM,
		clusterPolicyControllerCertPEM, clusterPolicyControllerKeyPEM,
	); err != nil {
		return err
	}

	routeControllerManagerCertPEM, routeControllerManagerKeyPEM, err := certChains.GetCertKey("kube-control-plane-signer", "route-controller-manager")
	if err != nil {
		return err
	}
	if err := util.KubeConfigWithClientCerts(
		kubeconfigPath(config.RouteControllerManager),
		cfg.ApiServer.URL,
		internalTrustPEM,
		routeControllerManagerCertPEM, routeControllerManagerKeyPEM,
	); err != nil {
		return err
	}
	observabilityClientCertPEM, observabilityClientKeyPEM, err := certChains.GetCertKey("admin-kubeconfig-signer", "openshift-observability-client")
	if err != nil {
		return err
	}
	if err := util.KubeConfigWithClientCerts(
		kubeconfigPath(config.ObservabilityClient),
		cfg.ApiServer.URL,
		internalTrustPEM,
		observabilityClientCertPEM, observabilityClientKeyPEM,
	); err != nil {
		return err
	}
	return nil
}

// Names become directory components. Keep all writes within the configured
// resource tree, particularly when that tree is a renewal staging directory.
func adminKubeconfigPath(root, name string) (string, error) {
	switch {
	case name == "":
		return "", configreload.FailureDetail("invalid name for generated administrator kubeconfig: name is empty")
	case name == "." || name == ".." || name == "kubeconfig":
		return "", configreload.FailureDetail(fmt.Sprintf("invalid name for generated administrator kubeconfig: %q is reserved", name))
	case filepath.Base(name) != name:
		return "", configreload.FailureDetail("invalid name for generated administrator kubeconfig: expected a single path component, not a path or CIDR")
	}
	return filepath.Join(root, name, "kubeconfig"), nil
}

// certsToRegenerate returns paths to certificates in the given certificate chains
// bundle that need to be regenerated
func certsToRegenerate(inventory certchains.CertificateInventory, now time.Time) ([][]string, error) {
	regenCerts := [][]string{}
	for _, entry := range inventory {
		status, err := entry.StatusAt(now)
		if err != nil {
			return nil, err
		}
		if status != certchains.CertificateStatusHealthy {
			regenCerts = append(regenCerts, entry.Path)
		}
	}
	return regenCerts, nil
}
