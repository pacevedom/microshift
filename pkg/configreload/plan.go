package configreload

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/openshift/microshift/pkg/config"
)

type restartPlan struct {
	fields   []string
	services []string
}

func planRestart(applied, candidate *config.Config) (restartPlan, error) {
	return planChanges(reflect.ValueOf(applied).Elem(), reflect.ValueOf(candidate).Elem(), func(path string) bool {
		return path != "dns.hosts.file" ||
			(applied.DNS.Hosts.Status == config.HostsStatusEnabled && candidate.DNS.Hosts.Status == config.HostsStatusEnabled)
	})
}

func planChanges(before, after reflect.Value, allow func(path string) bool) (restartPlan, error) {
	var plan restartPlan
	var unsupported []string
	visitChanges(before, after, "", "", func(path, targets string) {
		if targets == "" || !allow(path) {
			unsupported = append(unsupported, path)
			return
		}
		plan.fields = append(plan.fields, path)
		for name := range strings.SplitSeq(targets, ",") {
			name = strings.TrimSpace(name)
			if name == "" || name == "-" {
				unsupported = append(unsupported, path)
				return
			}
			plan.services = append(plan.services, name)
		}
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
		if !field.IsExported() || (prefix == "" && field.Name == "Warnings") {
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
