package configreload

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRestartTagInheritance(t *testing.T) {
	type settings struct {
		Group struct {
			Enabled bool `json:"enabled"`
			Nested  struct {
				Timeout int `json:"timeout"`
				Port    int `json:"port" restart:"listener"`
			} `json:"nested" restart:"nested"`
			Shared   bool   `json:"shared" restart:"default,listener"`
			Identity string `json:"identity" restart:"-"`
			Computed int    `json:"-"`
		} `json:"group" restart:"default"`
		Unmapped bool `json:"unmapped"`
	}

	for _, tc := range []struct {
		name        string
		change      func(*settings)
		fields      []string
		services    []string
		unsupported string
	}{
		{
			name:     "use parent fallback",
			change:   func(cfg *settings) { cfg.Group.Enabled = true },
			fields:   []string{"group.enabled"},
			services: []string{"default"},
		},
		{
			name:     "use closest parent",
			change:   func(cfg *settings) { cfg.Group.Nested.Timeout = 5 },
			fields:   []string{"group.nested.timeout"},
			services: []string{"nested"},
		},
		{
			name:     "child overrides parent",
			change:   func(cfg *settings) { cfg.Group.Nested.Port = 8080 },
			fields:   []string{"group.nested.port"},
			services: []string{"listener"},
		},
		{
			name: "union actual changes without duplicate restarts",
			change: func(cfg *settings) {
				cfg.Group.Enabled = true
				cfg.Group.Nested.Port = 8080
				cfg.Group.Shared = true
			},
			fields:   []string{"group.enabled", "group.nested.port", "group.shared"},
			services: []string{"default", "listener"},
		},
		{
			name: "opt-out blocks the entire reload",
			change: func(cfg *settings) {
				cfg.Group.Enabled = true
				cfg.Group.Identity = "another-node"
			},
			unsupported: "group.identity",
		},
		{
			name:        "computed field does not inherit",
			change:      func(cfg *settings) { cfg.Group.Computed = 42 },
			unsupported: "group.Computed",
		},
		{
			name:        "no tag in scope",
			change:      func(cfg *settings) { cfg.Unmapped = true },
			unsupported: "unmapped",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var previous, candidate settings
			tc.change(&candidate)
			plan, err := planChanges(reflect.ValueOf(previous), reflect.ValueOf(candidate), func(string) bool { return true })
			if tc.unsupported != "" {
				require.ErrorContains(t, err, "not supported for live reload: "+tc.unsupported)
				require.Empty(t, plan.services)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.fields, plan.fields)
			require.Equal(t, tc.services, plan.services)
		})
	}
}
