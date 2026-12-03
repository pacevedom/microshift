package kustomize

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openshift/microshift/pkg/config"
	"github.com/stretchr/testify/require"
)

func TestManifestWatchDiscoversNewAppsAndNestedInputs(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "manifests.d")
	manifests := config.Manifests{KustomizePaths: []string{filepath.Join(base, "*")}}
	w, err := openManifestWatch(manifests.KustomizePaths)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	changes := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.run(ctx, manifests.KustomizePaths, changes)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitForChange := func() {
		t.Helper()
		select {
		case <-changes:
		case <-done:
			t.Fatal("manifest watcher stopped")
		case <-time.After(5 * time.Second):
			t.Fatal("no change notification")
		}
	}

	// The glob parent, app and nested directory can all appear before the
	// watcher gets a chance to walk the new tree.
	app := filepath.Join(base, "app")
	inputs := filepath.Join(app, "inputs")
	require.NoError(t, os.MkdirAll(inputs, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(app, "kustomization.yaml"), []byte("resources: []\n"), 0600))
	waitForChange()
	paths, err := manifests.GetKustomizationPaths()
	require.NoError(t, err)
	require.Equal(t, []string{app}, paths)

	// Replace a non-YAML generator input with a rename from outside the tree.
	staged := filepath.Join(root, "staged")
	require.NoError(t, os.WriteFile(staged, []byte("new value"), 0600))
	require.NoError(t, os.Rename(staged, filepath.Join(inputs, "value.txt")))
	waitForChange()
}

func TestManifestPathReloadRecoversFromInvalidStartupWatch(t *testing.T) {
	root := t.TempDir()
	invalid := config.Manifests{KustomizePaths: []string{filepath.Join(root, "[")}}
	cfg := &config.Config{Manifests: invalid}
	s := NewKustomizer(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- s.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	_, _, err := s.PreparePaths(invalid)
	require.ErrorIs(t, err, filepath.ErrBadPattern)

	for _, manifests := range []config.Manifests{
		{KustomizePaths: []string{filepath.Join(root, "missing", "*")}},
		{KustomizePaths: []string{}},
	} {
		activate, discard, err := s.PreparePaths(manifests)
		require.NoError(t, err)
		defer discard()
		activate(ctx)
		require.NoError(t, ctx.Err(), "the worker did not accept the new paths")
	}
}
