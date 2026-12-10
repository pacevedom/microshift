package configreload

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/openshift/microshift/pkg/config"
	netutils "k8s.io/apimachinery/pkg/util/net"
)

type restartPlan struct {
	fields              []string
	services            []string
	changeVerbosity     bool
	changeManifestPaths bool
	changeProbeInterval bool
}

func planRestart(applied, candidate *config.Config) (restartPlan, error) {
	return planChanges(reflect.ValueOf(applied).Elem(), reflect.ValueOf(candidate).Elem(), func(path string) bool {
		switch path {
		case "dns.hosts.file":
			return applied.DNS.Hosts.Status == config.HostsStatusEnabled && candidate.DNS.Hosts.Status == config.HostsStatusEnabled
		case "network.multus.status":
			return !applied.Network.Multus.IsEnabled() && candidate.Network.Multus.IsEnabled()
		case "network.serviceNodePortRange":
			// A Service can still allocate a port before the API server stops.
			// A superset preserves every possible allocation without that race.
			before, beforeErr := netutils.ParsePortRange(applied.Network.ServiceNodePortRange)
			after, afterErr := netutils.ParsePortRange(candidate.Network.ServiceNodePortRange)
			return beforeErr == nil && afterErr == nil && before.Size > 0 &&
				after.Contains(before.Base) && after.Contains(before.Base+before.Size-1)
		default:
			return true
		}
	})
}

func planChanges(before, after reflect.Value, allow func(path string) bool) (restartPlan, error) {
	var plan restartPlan
	var unsupported []string
	visitChanges(before, after, "", "", func(path, targets string) {
		// This internal field is derived entirely from a validated live
		// option. Other computed changes still reject the whole edit.
		if path == "clusterToCluster.ResolvedProbeInterval" {
			return
		}
		if !allow(path) {
			unsupported = append(unsupported, path)
			return
		}
		switch path {
		case "debugging.logLevel":
			plan.changeVerbosity = true
		case "manifests.kustomizePaths":
			plan.changeManifestPaths = true
		case "clusterToCluster.probeInterval":
			plan.changeProbeInterval = true
		default:
			for name := range strings.SplitSeq(targets, ",") {
				name = strings.TrimSpace(name)
				if name == "" || name == "-" {
					unsupported = append(unsupported, path)
					return
				}
				plan.services = append(plan.services, name)
			}
		}
		plan.fields = append(plan.fields, path)
	})
	if len(unsupported) > 0 {
		slices.Sort(unsupported)
		return restartPlan{}, fmt.Errorf("not supported for live reload: %s", strings.Join(unsupported, ", "))
	}
	slices.Sort(plan.fields)
	slices.Sort(plan.services)
	plan.services = slices.Compact(plan.services)
	return plan, nil
}

// visitChanges treats tags on struct-valued sections as defaults for their
// descendants. An explicit tag overrides the inherited list. Collections and
// pointers are whole options. Computed fields cannot inherit a restart tag.
func visitChanges(before, after reflect.Value, prefix, inherited string, changed func(path, targets string)) {
	typ := before.Type()
	for i := range typ.NumField() {
		field := typ.Field(i)
		// ConfigReload is consumed by the watcher, not by managed services.
		if !field.IsExported() || (prefix == "" && (field.Name == "Warnings" || field.Name == "ConfigReload")) {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		targets, tagged := field.Tag.Lookup("restart")
		if !tagged {
			targets = inherited
		}
		internal := name == "-"
		if name == "" || internal {
			name = field.Name
		}
		path := prefix + name
		a, b := before.Field(i), after.Field(i)
		if !internal && field.Type.Kind() == reflect.Struct {
			visitChanges(a, b, path+".", targets, changed)
			continue
		}
		if !reflect.DeepEqual(a.Interface(), b.Interface()) {
			if internal {
				targets = ""
			}
			changed(path, targets)
		}
	}
}
