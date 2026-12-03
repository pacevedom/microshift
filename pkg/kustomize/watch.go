package kustomize

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
	"k8s.io/klog/v2"
)

const manifestDebounce = 200 * time.Millisecond

type manifestWatch struct {
	*fsnotify.Watcher
	// A nil list watches all children. Otherwise only directory entries
	// matching one of the next components of a configured path matter.
	dirs map[string][]string
}

func openManifestWatch(paths []string) (*manifestWatch, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &manifestWatch{Watcher: watcher, dirs: make(map[string][]string)}
	for _, path := range paths {
		pattern, err := filepath.Abs(path)
		if err == nil {
			err = w.watchPattern(pattern, "")
		}
		if err != nil {
			_ = w.Close()
			return nil, fmt.Errorf("watch manifest path %q: %w", path, err)
		}
	}
	return w, nil
}

func (w *manifestWatch) watchPattern(pattern, child string) error {
	// Watch matching ancestors first, even if the configured directory does
	// not exist yet. This also catches new matches of a configured glob.
	if parent := filepath.Dir(pattern); parent != pattern {
		if err := w.watchPattern(parent, filepath.Base(pattern)); err != nil {
			return err
		}
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return err
	}
	for _, dir := range matches {
		info, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			continue
		}
		if child != "" {
			err = w.addDir(dir, child)
		} else {
			err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				if err != nil {
					return err
				}
				if entry.IsDir() || path == dir {
					return w.addDir(path, "")
				}
				return nil
			})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *manifestWatch) addDir(path, child string) error {
	filters, watched := w.dirs[path]
	if !watched {
		if err := w.Add(path); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	}
	if child == "" {
		w.dirs[path] = nil
	} else if !watched || filters != nil {
		w.dirs[path] = append(filters, child)
	}
	return nil
}

func (w *manifestWatch) classify(event fsnotify.Event) (change, rewatch bool) {
	if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove|fsnotify.Rename) == 0 {
		return false, false
	}
	if _, watched := w.dirs[event.Name]; watched && event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
		return true, true
	}
	filters, watched := w.dirs[filepath.Dir(event.Name)]
	if !watched {
		return false, false
	}
	if event.Has(fsnotify.Create) {
		if filters == nil || matchesComponent(filters, filepath.Base(event.Name)) {
			if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
				return true, true
			}
		}
	}
	return filters == nil, false
}

func matchesComponent(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if match, _ := filepath.Match(pattern, name); match {
			return true
		}
	}
	return false
}

func (w *manifestWatch) run(ctx context.Context, paths []string, changes chan<- struct{}) error {
	defer func() { _ = w.Close() }()
	timer := time.NewTimer(manifestDebounce)
	timer.Stop()
	defer timer.Stop()
	var quiet <-chan time.Time
	var rewatch bool
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-w.Events:
			if !ok {
				return errors.New("manifest filesystem events channel closed")
			}
			if change, topology := w.classify(event); change {
				rewatch = rewatch || topology
				timer.Reset(manifestDebounce)
				quiet = timer.C
			}
		case err, ok := <-w.Errors:
			if !ok {
				return errors.New("manifest filesystem errors channel closed")
			}
			if !errors.Is(err, fsnotify.ErrEventOverflow) {
				return fmt.Errorf("watching Kustomize manifests: %w", err)
			}
			klog.Warning("Kustomize manifest watch queue overflowed; rescanning manifests and watches")
			rewatch = true
			timer.Reset(manifestDebounce)
			quiet = timer.C
		case <-quiet:
			quiet = nil
			if rewatch {
				// Watches follow inodes. Add fresh watches before dropping the
				// old ones in case a configured directory was replaced.
				next, err := openManifestWatch(paths)
				if err != nil {
					return err
				}
				_ = w.Close()
				w = next
				rewatch = false
			}
			// The worker always reads current disk state. One pending pass is
			// enough, even if the API is busy or temporarily unavailable.
			select {
			case changes <- struct{}{}:
			default:
			}
		}
	}
}
