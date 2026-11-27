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
package controllers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager"
	"github.com/openshift/microshift/pkg/util"
	"github.com/openshift/microshift/pkg/util/cryptomaterial"

	klog "k8s.io/klog/v2"
	kubescheduler "k8s.io/kubernetes/cmd/kube-scheduler/app"
	schedulerOptions "k8s.io/kubernetes/cmd/kube-scheduler/app/options"
)

type KubeScheduler struct {
	options    *schedulerOptions.Options
	configYAML []byte
}

func (s *KubeScheduler) Name() string           { return "kube-scheduler" }
func (s *KubeScheduler) Dependencies() []string { return []string{"kube-apiserver"} }

func (s *KubeScheduler) PrepareRun(_ context.Context, cfg *config.Config) (servicemanager.Runner, error) {
	kubeconfig := cfg.KubeConfigPath(config.KubeScheduler)
	options := schedulerOptions.NewOptions()
	options.ConfigFile = filepath.Join(config.DataDir, "resources", "kube-scheduler", "config", "config.yaml")
	options.Authentication.RemoteKubeConfigFile = kubeconfig
	options.Authorization.RemoteKubeConfigFile = kubeconfig
	options.SecureServing.MinTLSVersion = cfg.ApiServer.TLS.MinVersion
	options.SecureServing.CipherSuites = slices.Clone(cfg.ApiServer.TLS.CipherSuites)
	// Use the same certificates as the apiserver for localhost communication
	// to avoid creating new certificates just for this component having the same CN/SAN.
	options.SecureServing.ServerCert.CertKey.CertFile = cryptomaterial.ServingCertPath(cryptomaterial.KubeAPIServerLocalhostServingCertDir(cryptomaterial.CertsDirectory(config.DataDir)))
	options.SecureServing.ServerCert.CertKey.KeyFile = cryptomaterial.ServingKeyPath(cryptomaterial.KubeAPIServerLocalhostServingCertDir(cryptomaterial.CertsDirectory(config.DataDir)))

	configYAML := []byte(`apiVersion: kubescheduler.config.k8s.io/v1
kind: KubeSchedulerConfiguration
clientConnection:
  kubeconfig: ` + kubeconfig + `
leaderElection:
  leaderElect: ` + strconv.FormatBool(cfg.MultiNode.Enabled))

	return &KubeScheduler{
		options:    options,
		configYAML: configYAML,
	}, nil
}

func (s *KubeScheduler) writeConfig() error {
	path := s.options.ConfigFile
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("creating directory path %s: %w", path, err)
	}
	return os.WriteFile(path, s.configYAML, 0400)
}

func (s *KubeScheduler) Run(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
	defer close(stopped)
	if err := s.writeConfig(); err != nil {
		return fmt.Errorf("failed to write kube-scheduler config: %w", err)
	}

	errorChannel := make(chan error, 1)

	// run readiness check
	go func() {
		// This endpoint uses a self-signed certificate on purpose, we need to skip verification.
		healthcheckStatus := util.RetryGet(ctx, "https://localhost:10259/healthz", cryptomaterial.CACertPath(cryptomaterial.KubeAPIServerLocalhostSigner(cryptomaterial.CertsDirectory(config.DataDir))))
		if healthcheckStatus != 200 {
			klog.Errorf("%s healthcheck failed due to kube-scheduler failure to start", s.Name())
			errorChannel <- errors.New("kube-scheduler healthcheck failed")
		}

		klog.Infof("%s is ready", s.Name())
		close(ready)
	}()

	cc, sched, err := kubescheduler.Setup(ctx, s.options)
	if err != nil {
		return err
	}

	panicChannel := make(chan any, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				panicChannel <- r
			}
		}()
		errorChannel <- kubescheduler.Run(ctx, cc, sched)
	}()

	select {
	case err := <-errorChannel:
		return err
	case perr := <-panicChannel:
		panic(perr)
	}
}
