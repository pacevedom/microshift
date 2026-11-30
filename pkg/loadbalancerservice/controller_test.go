package loadbalancerservice

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestControllerStopCancelsStatusPatch(t *testing.T) {
	const listing = `{"apiVersion":"v1","kind":"ServiceList","metadata":{"resourceVersion":"42"},"items":[{"apiVersion":"v1","kind":"Service","metadata":{"namespace":"default","name":"test-lb","resourceVersion":"42"},"spec":{"type":"LoadBalancer"}}]}`
	patch := make(chan string, 1)
	patchCanceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/services":
			if r.URL.Query().Has("sendInitialEvents") {
				http.Error(w, "streaming lists not supported", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("watch") == "true" {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			_, _ = io.WriteString(w, listing)
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/namespaces/default/services/test-lb/status":
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			patch <- string(data)
			select {
			case <-r.Context().Done():
				close(patchCanceled)
			case <-t.Context().Done():
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`
apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: `+server.URL+`
contexts:
- name: test
  context:
    cluster: test
current-context: test
`), 0600))
	c := &LoadbalancerServiceController{KubeConfig: kubeconfig, NodeIP: "192.0.2.1"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan struct{})
	result := make(chan error, 1)
	go func() { result <- c.Run(ctx, make(chan struct{}), stopped) }()

	select {
	case data := <-patch:
		require.JSONEq(t, `{"metadata":{"resourceVersion":"42"},"status":{"loadBalancer":{"ingress":[{"ip":"192.0.2.1"}]}}}`, data)
	case err := <-result:
		t.Fatalf("controller exited before patching status: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("controller did not patch LoadBalancer status")
	}

	cancel()
	select {
	case <-stopped:
		require.ErrorIs(t, <-result, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("controller did not stop with a status patch in flight")
	}
	select {
	case <-patchCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("controller stopped without canceling its status patch")
	}
}
