package configreload

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"k8s.io/klog/v2"
)

const reloadDebounce = 200 * time.Millisecond

// watchChanges drains fsnotify even while a restart is in progress. The
// single pending notification means the worker should read the latest config.
func (r *reloader) watchChanges(ctx context.Context, changes chan<- struct{}) error {
	w, err := r.openWatches()
	if err != nil {
		return err
	}
	defer func() { w.close() }()

	// Reconcile after installing watches, including changes made during boot.
	timer := time.NewTimer(reloadDebounce)
	defer timer.Stop()
	quiet := timer.C
	debounce := func() {
		timer.Reset(reloadDebounce)
		quiet = timer.C
	}
	rewatch := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-w.Events:
			if !ok {
				return errors.New("config filesystem events channel closed")
			}
			if reload, topology := w.classify(event); reload {
				rewatch = rewatch || topology
				debounce()
			}
		case err, ok := <-w.Errors:
			if !ok {
				return errors.New("config filesystem errors channel closed")
			}
			if !errors.Is(err, fsnotify.ErrEventOverflow) {
				return fmt.Errorf("watching config files: %w", err)
			}
			klog.Warning("MicroShift config watch queue overflowed; rescanning configuration and watches")
			rewatch = true
			debounce()
		case <-quiet:
			quiet = nil
			if rewatch {
				// A watch follows the directory inode. Install new watches
				// before dropping old ones, then read the current config.
				next, err := r.openWatches()
				if err != nil {
					return err
				}
				w.close()
				w = next
				rewatch = false
			}
			select {
			case changes <- struct{}{}:
			default:
			}
		}
	}
}

type configWatch struct {
	*fsnotify.Watcher
	mainFile     string
	dropInDir    string
	dropInPrefix string
	dirs         map[string]struct{}
}

func (r *reloader) openWatches() (*configWatch, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("create config filesystem watcher: %w", err)
	}
	w := &configWatch{
		Watcher:      watcher,
		mainFile:     r.mainFile,
		dropInDir:    r.dropInDir,
		dropInPrefix: r.dropInDir + string(filepath.Separator),
		dirs:         make(map[string]struct{}),
	}
	root := filepath.Dir(r.mainFile)
	if err := w.addDir(root); err != nil {
		w.close()
		return nil, err
	}
	err = filepath.WalkDir(r.dropInDir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			err = w.addDir(path)
		}
		// A drop-in directory is optional and can disappear mid-walk.
		// Its parent watch detects any subsequent creation.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
	if err != nil {
		w.close()
		return nil, fmt.Errorf("watch config drop-in directory %q: %w", r.dropInDir, err)
	}
	return w, nil
}

func (w *configWatch) addDir(path string) error {
	if err := w.Add(path); err != nil {
		return fmt.Errorf("watch config directory %q: %w", path, err)
	}
	w.dirs[path] = struct{}{}
	return nil
}

func (w *configWatch) close() {
	if err := w.Close(); err != nil {
		klog.ErrorS(err, "Could not close MicroShift config filesystem watcher")
	}
}

func (w *configWatch) classify(event fsnotify.Event) (reload, rewatch bool) {
	topology := event.Op&(fsnotify.Create|fsnotify.Rename|fsnotify.Remove) != 0
	if !topology && !event.Has(fsnotify.Write) {
		return false, false
	}
	if event.Name == w.mainFile {
		return true, false
	}
	if topology {
		if _, watchedDir := w.dirs[event.Name]; watchedDir || event.Name == w.dropInDir {
			return true, true
		}
	}
	if !strings.HasPrefix(event.Name, w.dropInPrefix) {
		return false, false
	}
	if event.Has(fsnotify.Create) {
		info, err := os.Lstat(event.Name)
		if err == nil && info.IsDir() {
			return true, true
		}
	}
	return filepath.Ext(event.Name) == ".yaml", false
}
