package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	jsonpatch "github.com/evanphx/json-patch"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

const (
	ConfigFile      = "/etc/microshift/config.yaml"
	DataDir         = "/var/lib/microshift"
	BackupsDir      = "/var/lib/microshift-backups"
	ConfigDropInDir = "/etc/microshift/config.d"
)

// ConfigFileContents is an ordered snapshot of the main config and its YAML
// drop-ins. Load uses this snapshot without reading the config files again.
type ConfigFileContents [][]byte

// Load merges, defaults, and validates the configuration in the snapshot.
func (f ConfigFileContents) Load() (*Config, error) {
	return f.load(false, getAllHostnames)
}

// LoadForReload merges the snapshot and checks the live reload switch before
// loading or validating any other setting. It returns (nil, nil) when paused.
func (f ConfigFileContents) LoadForReload() (*Config, error) {
	return f.load(true, getAllHostnames)
}

// ValidationError reports a failure from validating the merged configuration,
// rather than reading, decoding, merging, or computing configuration values.
type ValidationError struct {
	err error
}

func (e *ValidationError) Error() string {
	return "invalid configuration: " + e.err.Error()
}

func (e *ValidationError) Unwrap() error {
	return e.err
}

func (f ConfigFileContents) merge() ([]byte, error) {
	var mergedUserConfigPatch []byte

	// Convert YAMLs to JSONs and merge them together to get a single configuration from the user.
	for _, dropin := range f {
		if strings.TrimSpace(string(dropin)) == "" {
			continue
		}

		jsonDropin, err := yaml.YAMLToJSON(dropin)
		if err != nil {
			return nil, fmt.Errorf("failed to convert config yaml (%q) to json: %w", string(dropin), err)
		}

		if mergedUserConfigPatch == nil {
			mergedUserConfigPatch = jsonDropin
			continue
		}

		patched, err := jsonpatch.MergePatch(mergedUserConfigPatch, jsonDropin)
		if err != nil {
			return nil, fmt.Errorf("failed to merge dropin (%q) into the config patch (%q): %w", string(jsonDropin), string(mergedUserConfigPatch), err)
		}
		mergedUserConfigPatch = patched
	}
	return mergedUserConfigPatch, nil
}

func (f ConfigFileContents) load(forReload bool, lookupHostnames func() ([]string, error)) (*Config, error) {
	mergedUserConfigPatch, err := f.merge()
	if err != nil {
		return nil, err
	}

	if forReload && len(mergedUserConfigPatch) != 0 {
		var control struct {
			ConfigReload ConfigReload `json:"configReload"`
		}
		if err := json.Unmarshal(mergedUserConfigPatch, &control); err != nil {
			return nil, fmt.Errorf("failed to read config reload settings: %w", err)
		}
		if !ptr.Deref(control.ConfigReload.Enabled, true) {
			return nil, nil
		}
	}

	cfg := &Config{}
	if err := cfg.fillDefaults(); err != nil {
		return nil, fmt.Errorf("failed to fill config's defaults: %w", err)
	}

	if len(mergedUserConfigPatch) != 0 {
		userSettings := &Config{}
		if err := json.Unmarshal(mergedUserConfigPatch, userSettings); err != nil {
			return nil, fmt.Errorf("failed to unmarshal user cfg json to config: %w", err)
		}
		cfg.incorporateUserSettings(userSettings)
	}

	if err := cfg.updateComputedValues(lookupHostnames); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	if err := cfg.validate(); err != nil {
		return nil, &ValidationError{err: err}
	}

	return cfg, nil
}

// ReadConfigFiles reads the optional main file, then all YAML files under the
// optional drop-in directory in lexical walk order.
func ReadConfigFiles(mainFile, dropInDir string) (ConfigFileContents, error) {
	var dropins ConfigFileContents
	contents, err := os.ReadFile(mainFile)
	switch {
	case err == nil:
		dropins = append(dropins, contents)
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("error reading config file %q: %w", mainFile, err)
	}

	err = filepath.WalkDir(dropInDir, func(path string, info fs.DirEntry, err error) error {
		if err != nil {
			if path == dropInDir && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !info.IsDir() && filepath.Ext(info.Name()) == ".yaml" {
			contents, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("error reading config file %q: %v", path, err)
			}
			dropins = append(dropins, contents)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to walk the config drop-in dir %q: %w", dropInDir, err)
	}

	return dropins, nil
}

// ActiveConfig returns the active configuration which is default config with overrides
// from user provided config files.
func ActiveConfig() (*Config, error) {
	dropins, err := ReadConfigFiles(ConfigFile, ConfigDropInDir)
	if err != nil {
		return nil, err
	}

	return dropins.Load()
}
