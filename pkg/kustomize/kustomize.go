package kustomize

import (
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/printers"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/klog/v2"
	"k8s.io/kubectl/pkg/cmd/apply"
	"k8s.io/kubectl/pkg/cmd/delete"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/templates"
)

const (
	retryInterval = 10 * time.Second
	retryTimeout  = 10 * time.Minute
)

type Kustomizer struct {
	cfg         *config.Config
	kubeconfig  string
	pathUpdates chan manifestPathUpdate
}

type manifestPathUpdate struct {
	manifests config.Manifests
	watch     *manifestWatch
	accepted  chan struct{}
}

func NewKustomizer(cfg *config.Config) *Kustomizer {
	return &Kustomizer{
		cfg:         cfg,
		kubeconfig:  cfg.KubeConfigPath(config.KubeAdmin),
		pathUpdates: make(chan manifestPathUpdate),
	}
}

// PreparePaths opens the candidate watch without changing the active paths.
// Activation hands the watch to the worker; it does not wait for workload apply.
func (s *Kustomizer) PreparePaths(manifests config.Manifests) (activate func(context.Context), discard func(), err error) {
	manifests.KustomizePaths = slices.Clone(manifests.KustomizePaths)
	pending, err := openManifestWatch(manifests.KustomizePaths)
	if err != nil {
		return nil, nil, err
	}
	activate = func(ctx context.Context) {
		update := manifestPathUpdate{manifests: manifests, watch: pending, accepted: make(chan struct{})}
		select {
		case <-ctx.Done():
			return
		case s.pathUpdates <- update:
			pending = nil
		}
		select {
		case <-ctx.Done():
		case <-update.accepted:
		}
	}
	discard = func() {
		if pending != nil {
			_ = pending.Close()
			pending = nil
		}
	}
	return activate, discard, nil
}

func (s *Kustomizer) RunStandalone(ctx context.Context) {
	go func() {
		if err := s.run(ctx); err != nil && ctx.Err() == nil {
			klog.Errorf("Kustomizer failed: %v", err)
		}
	}()
}

func (s *Kustomizer) run(ctx context.Context) error {
	manifests := s.cfg.Manifests
	w, err := openManifestWatch(manifests.KustomizePaths)
	if err != nil {
		klog.ErrorS(err, "Could not watch initial Kustomize manifest paths")
	}
	return s.applyChanges(ctx, manifests, w)
}

func startManifestWatch(ctx context.Context, paths []string, w *manifestWatch, changes chan<- struct{}) (context.CancelFunc, <-chan error) {
	if w == nil {
		return nil, nil
	}
	watchCtx, cancel := context.WithCancel(ctx)
	watchDone := make(chan error, 1)
	go func() { watchDone <- w.run(watchCtx, paths, changes) }()
	return cancel, watchDone
}

func (s *Kustomizer) applyStartup(ctx context.Context, manifests config.Manifests) error {
	kustomizationPaths, err := manifests.GetKustomizationPaths()
	if err != nil {
		return fmt.Errorf("failed to find any kustomization paths: %w", err)
	}
	deletePaths, err := manifests.GetKustomizationDeletePaths()
	if err != nil {
		return fmt.Errorf("failed to find any delete kustomization paths: %w", err)
	}

	for _, path := range deletePaths {
		s.handleKustomizationPath(ctx, path, "Deleting", deleteKustomization)
	}

	for _, path := range kustomizationPaths {
		s.handleKustomizationPath(ctx, path, "Applying", applyKustomization)
	}

	return nil
}

func (s *Kustomizer) applyChanges(ctx context.Context, manifests config.Manifests, w *manifestWatch) error {
	// Watch before the initial pass so writes during startup queue a live apply.
	changes := make(chan struct{}, 1)
	cancelWatch, watchDone := startManifestWatch(ctx, manifests.KustomizePaths, w, changes)
	stopWatch := func() {
		if cancelWatch != nil {
			cancelWatch()
			<-watchDone
		}
	}
	defer stopWatch()
	if err := s.applyStartup(ctx, manifests); err != nil {
		klog.ErrorS(err, "Could not discover startup Kustomize manifests")
	}

	var retry *time.Timer
	defer func() {
		if retry != nil {
			retry.Stop()
		}
	}()
	var retryC <-chan time.Time
	var retryUntil time.Time
	stopRetry := func() {
		if retry != nil {
			retry.Stop()
			retryC = nil
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-watchDone:
			cancelWatch()
			cancelWatch, watchDone = nil, nil
			if ctx.Err() == nil {
				klog.ErrorS(err, "Kustomize manifest watch stopped")
			}
			continue
		case update := <-s.pathUpdates:
			stopWatch()
			stopRetry()
			manifests = update.manifests
			// Do not replay pending changes from the previous topology.
			changes = make(chan struct{}, 1)
			cancelWatch, watchDone = startManifestWatch(ctx, manifests.KustomizePaths, update.watch, changes)
			if len(manifests.KustomizePaths) != 0 {
				select {
				case changes <- struct{}{}:
				default:
				}
			}
			close(update.accepted)
			continue
		case <-changes:
			retryUntil = time.Now().Add(retryTimeout)
		case <-retryC:
		}
		stopRetry()
		if s.applyLive(ctx, manifests) && ctx.Err() == nil && time.Now().Before(retryUntil) {
			if retry == nil {
				retry = time.NewTimer(retryInterval)
			} else {
				retry.Reset(retryInterval)
			}
			retryC = retry.C
		}
	}
}

// Do not replay startup deletions. Reapply in configured order so overlays
// still win, even when the change was in an earlier kustomization.
func (s *Kustomizer) applyLive(ctx context.Context, manifests config.Manifests) (failed bool) {
	paths, err := manifests.GetKustomizationPaths()
	if err != nil {
		klog.ErrorS(err, "Could not discover Kustomize manifests for live apply")
		return true
	}
	for _, path := range paths {
		if ctx.Err() != nil {
			break
		}
		if err := applyKustomization(path, s.kubeconfig); err != nil {
			klog.ErrorS(err, "Live Kustomize apply failed", "path", path)
			failed = true
		}
	}
	return failed
}

func (s *Kustomizer) handleKustomizationPath(ctx context.Context, path string, verb string, actionFunc func(string, string) error) {
	klog.Infof("%s kustomization at %v ", verb, path)
	err := wait.PollUntilContextTimeout(ctx, retryInterval, retryTimeout, true, func(_ context.Context) (done bool, err error) {
		if err := actionFunc(path, s.kubeconfig); err != nil {
			klog.Infof("%s kustomization failed: %s. Retrying in %s.", verb, err, retryInterval)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		klog.Errorf("%s kustomization at %v failed: %v. Giving up.", verb, path, err)
	} else {
		klog.Infof("%s kustomization at %v was successful.", verb, path)
	}
}

func applyKustomization(kustomization string, kubeconfig string) error {
	kubectlCmd := getKubectlCmd(kustomization, kubeconfig)
	applyFlags := apply.NewApplyFlags(kubectlCmd.ioStreams)
	applyFlags.DeleteFlags.FileNameFlags.Kustomize = &kustomization
	applyFlags.AddFlags(kubectlCmd.cmds)

	o, err := applyFlags.ToOptions(kubectlCmd.factory, kubectlCmd.cmds, "kubectl", nil)
	if err != nil {
		return err
	}

	// Enable server-side apply to ensure big resources are applied successfully.
	o.ServerSideApply = true
	// Force conflicts to ensure that resources are applied even if they have changed on kube.
	o.ForceConflicts = true

	if err := o.Validate(); err != nil {
		return err
	}
	return o.Run()
}

func deleteKustomization(kustomization string, kubeconfig string) error {
	kubectlCmd := getKubectlCmd(kustomization, kubeconfig)
	cmdutil.AddDryRunFlag(kubectlCmd.cmds)

	deleteFlags := delete.NewDeleteFlags("")
	deleteFlags.FileNameFlags.Kustomize = &kustomization
	ignoreNotFound := true
	deleteFlags.IgnoreNotFound = &ignoreNotFound
	deleteFlags.AddFlags(kubectlCmd.cmds)

	o, err := deleteFlags.ToOptions(nil, kubectlCmd.ioStreams)
	if err != nil {
		return err
	}
	warningLogger := logWritter{f: klog.Warningf, prelude: fmt.Sprintf("Kustomization warning (%q)", kustomization)}
	o.WarningPrinter = printers.NewWarningPrinter(warningLogger, printers.WarningPrinterOptions{})

	if err := o.Complete(kubectlCmd.factory, []string{}, kubectlCmd.cmds); err != nil {
		return err
	}

	if err := o.Validate(); err != nil {
		return err
	}
	return o.RunDelete(kubectlCmd.factory)
}

type kubectlCmd struct {
	cmds      *cobra.Command
	factory   cmdutil.Factory
	ioStreams genericclioptions.IOStreams
}

func getKubectlCmd(kustomization, kubeconfig string) kubectlCmd {
	cmds := &cobra.Command{
		Use:   "kubectl",
		Short: "kubectl",
	}
	persistFlags := cmds.PersistentFlags()
	persistFlags.SetNormalizeFunc(cliflag.WarnWordSepNormalizeFunc)
	persistFlags.SetNormalizeFunc(cliflag.WordSepNormalizeFunc)

	kubeConfigFlags := genericclioptions.NewConfigFlags(true).WithDeprecatedPasswordFlag()
	kubeConfigFlags.KubeConfig = &kubeconfig
	kubeConfigFlags.AddFlags(persistFlags)

	matchVersionKubeConfigFlags := cmdutil.NewMatchVersionFlags(kubeConfigFlags)
	matchVersionKubeConfigFlags.AddFlags(persistFlags)

	stdoutLogger := logWritter{f: klog.Infof, prelude: fmt.Sprintf("Kustomization (%q)", kustomization)}
	stderrLogger := logWritter{f: klog.Errorf, prelude: fmt.Sprintf("Kustomization error (%q)", kustomization)}
	ioStreams := genericclioptions.IOStreams{In: os.Stdin, Out: stdoutLogger, ErrOut: stderrLogger}

	f := cmdutil.NewFactory(matchVersionKubeConfigFlags)
	groups := templates.CommandGroups{
		{
			Message: "Basic Commands (Intermediate):",
			Commands: []*cobra.Command{
				delete.NewCmdDelete(f, ioStreams),
			},
		},
		{
			Message: "Advanced Commands:",
			Commands: []*cobra.Command{
				apply.NewCmdApply("kubectl", f, ioStreams),
			},
		},
	}
	groups.Add(cmds)

	return kubectlCmd{cmds: cmds, factory: f, ioStreams: ioStreams}
}

type logWritter struct {
	f       func(format string, args ...interface{})
	prelude string
}

func (lw logWritter) Write(p []byte) (n int, err error) {
	lw.f("%s: %s", lw.prelude, string(p))
	return len(p), nil
}
