//go:build !linux
// +build !linux

package sysconfwatch

import (
	"context"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager"
)

type SysConfWatchController struct{}

func (n *SysConfWatchController) Name() string {
	return "non-linux-sysconfwatch-controller"
}

func (n *SysConfWatchController) Dependencies() []string {
	return []string{}
}

func (n *SysConfWatchController) PrepareRun(_ context.Context, _ *config.Config) (servicemanager.Runner, error) {
	return &SysConfWatchController{}, nil
}

func (n *SysConfWatchController) Run(ctx context.Context, ready chan<- struct{}, stopped chan<- struct{}) error {
	defer close(stopped)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			// checking
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
