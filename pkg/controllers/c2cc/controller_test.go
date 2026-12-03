package c2cc

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	microshiftv1alpha1 "github.com/openshift/microshift/pkg/apis/microshift/v1alpha1"
	"github.com/openshift/microshift/pkg/config"
	"github.com/openshift/microshift/pkg/servicemanager"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
)

func TestRetryOVNCleanup(t *testing.T) {
	unavailable := errors.New("OVN northbound socket refused the connection")

	t.Run("OVN becomes reachable after failed and stalled attempts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			attempts := 0
			ctx, cancel := context.WithTimeout(t.Context(), 3*connectTimeout)
			defer cancel()
			err := retryOVNCleanup(ctx, true, func(attempt context.Context) error {
				attempts++
				switch attempts {
				case 1:
					return unavailable
				case 2:
					<-attempt.Done()
					return attempt.Err()
				default:
					return nil
				}
			})
			require.NoError(t, err)
			require.Equal(t, 3, attempts)
		})
	})

	t.Run("shutdown interrupts a blocked cleanup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan struct{})
			result := make(chan error, 1)
			go func() {
				result <- retryOVNCleanup(ctx, true, func(attempt context.Context) error {
					close(started)
					<-attempt.Done()
					return attempt.Err()
				})
			}()
			<-started
			cancel()
			synctest.Wait()
			select {
			case err := <-result:
				require.ErrorIs(t, err, context.Canceled)
			default:
				t.Fatal("shutdown did not interrupt OVN cleanup")
			}
		})
	})

	t.Run("unmanaged networking makes one attempt", func(t *testing.T) {
		attempts := 0
		err := retryOVNCleanup(t.Context(), false, func(context.Context) error {
			attempts++
			return unavailable
		})
		require.ErrorIs(t, err, unavailable)
		require.Equal(t, 1, attempts)
	})
}

func TestUpdateProbeInterval(t *testing.T) {
	const previous, candidate = 10 * time.Second, 20 * time.Second
	const secondRemote = "c2cc-10-100-0-3"
	failedApply := errors.New("candidate rejected")
	failedRestore := errors.New("restore rejected")
	remoteConfig := func() *config.Config {
		return &config.Config{
			C2CC: config.C2CC{
				ResolvedProbeInterval: previous,
				Resolved: []config.ResolvedRemoteCluster{
					{NextHops: map[int]net.IP{2: net.ParseIP("10.100.0.2")}, ProbeIPs: map[int]string{2: "10.46.0.11"}},
					{NextHops: map[int]net.IP{2: net.ParseIP("10.100.0.3")}, ProbeIPs: map[int]string{2: "10.47.0.11"}},
				},
			},
		}
	}

	for _, tc := range []struct {
		name       string
		recovery   string
		failList   bool
		failUpdate bool
		cancel     bool
	}{
		{name: "updates all remotes"},
		{name: "cannot list current specs", recovery: "unchanged", failList: true},
		{name: "restores partial update", recovery: "restored", failUpdate: true},
		{name: "reports failed restoration", recovery: "restore-failed", failUpdate: true},
		{name: "cancellation restores completed writes before returning", recovery: "restored", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := remoteConfig()
			factory := NewC2CCRouteManager()
			prepared, err := factory.PrepareRun(t.Context(), cfg)
			require.NoError(t, err)
			run := prepared.(*C2CCRouteManager)
			otherRun, err := factory.PrepareRun(t.Context(), cfg)
			require.NoError(t, err)
			require.NotSame(t, run, otherRun)
			require.Equal(t, run.probeIntervalRequests, otherRun.(*C2CCRouteManager).probeIntervalRequests)

			cs := newFakeClientset()
			run.healthcheck = newHealthcheckCRManager(cs.MicroshiftV1alpha1(), cfg)
			require.NoError(t, run.healthcheck.reconcile(t.Context()))
			initial, err := cs.MicroshiftV1alpha1().RemoteClusters().List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, initial.Items, 2)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.failList {
				cs.PrependReactor("list", "remoteclusters", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, failedApply
				})
			}
			candidateUpdates := 0
			cs.PrependReactor("update", "remoteclusters", func(action ktesting.Action) (bool, runtime.Object, error) {
				cr := action.(ktesting.UpdateAction).GetObject().(*microshiftv1alpha1.RemoteCluster)
				if cr.Spec.ProbeInterval.Duration == candidate {
					candidateUpdates++
					if tc.cancel && candidateUpdates == 2 {
						cancel()
					}
					if tc.failUpdate && cr.Name == secondRemote {
						return true, nil, failedApply
					}
				} else if tc.recovery == "restore-failed" {
					return true, nil, failedRestore
				}
				return false, nil, nil
			})

			go func() {
				request := <-run.probeIntervalRequests
				run.handleProbeIntervalRequest(t.Context(), request)
			}()
			err = factory.UpdateProbeInterval(ctx, candidate)

			expected := candidate
			if tc.recovery != "" {
				expected = previous
				var failure *servicemanager.RestartError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, "apply-probe-interval", failure.Stage)
				require.Equal(t, factory.Name(), failure.Service)
				require.Equal(t, tc.recovery, failure.Recovery)
				if tc.cancel {
					require.ErrorIs(t, failure, context.Canceled)
				} else {
					require.ErrorIs(t, failure, failedApply)
				}
				if tc.recovery == "restore-failed" {
					require.ErrorIs(t, failure, failedRestore)
				}
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, previous, cfg.C2CC.ResolvedProbeInterval)
			require.Equal(t, expected, run.healthcheck.probeInterval)
			if tc.failList {
				require.Zero(t, candidateUpdates)
			} else {
				require.Equal(t, 2, candidateUpdates)
			}
			if tc.recovery == "" {
				require.NoError(t, run.healthcheck.reconcile(t.Context()), "periodic reconcile uses the new interval")
			}
			for _, original := range initial.Items {
				got, err := cs.MicroshiftV1alpha1().RemoteClusters().Get(t.Context(), original.Name, metav1.GetOptions{})
				require.NoError(t, err)
				want := expected
				if tc.recovery == "restore-failed" && original.Name != secondRemote {
					want = candidate
				}
				require.Equal(t, want, got.Spec.ProbeInterval.Duration)
				require.Equal(t, original.Spec.ProbeTargets, got.Spec.ProbeTargets)
			}
		})
	}
}

func TestUpdateProbeIntervalTimeout(t *testing.T) {
	for _, receive := range []bool{false, true} {
		name := "no running receiver"
		if receive {
			name = "expires after handoff, before processing"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				factory := NewC2CCRouteManager()
				if receive {
					// A nil healthcheck makes any attempt to process this expired
					// request fail the test instead of touching the API.
					go func() {
						req := <-factory.probeIntervalRequests
						<-req.ctx.Done()
						factory.handleProbeIntervalRequest(t.Context(), req)
					}()
				}
				err := factory.UpdateProbeInterval(t.Context(), time.Minute)
				var failure *servicemanager.RestartError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, "unchanged", failure.Recovery)
				require.ErrorIs(t, err, context.DeadlineExceeded)
			})
		})
	}
}
