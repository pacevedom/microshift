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
	var plan restartPlan
	var unsupported []string
	visitChanges(reflect.ValueOf(applied).Elem(), reflect.ValueOf(candidate).Elem(), "", func(path, targets string) {
		if targets == "" || (path == "dns.hosts.file" &&
			(applied.DNS.Hosts.Status != config.HostsStatusEnabled || candidate.DNS.Hosts.Status != config.HostsStatusEnabled)) {
			unsupported = append(unsupported, path)
			return
		}
		plan.fields = append(plan.fields, path)
		for name := range strings.SplitSeq(targets, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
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

// visitChanges descends through struct-valued sections, treating collections
// and pointers as whole options. Computed fields have no YAML name, but a
// change to one can still affect a service and must not slip through the plan.
func visitChanges(before, after reflect.Value, prefix string, changed func(path, targets string)) {
	typ := before.Type()
	for i := range typ.NumField() {
		field := typ.Field(i)
		if !field.IsExported() || (prefix == "" && field.Name == "Warnings") {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		targets := field.Tag.Get("restart")
		internal := name == "-"
		if name == "" || internal {
			name = field.Name
		}
		path := prefix + name
		a, b := before.Field(i), after.Field(i)
		if !internal && targets == "" && field.Type.Kind() == reflect.Struct {
			visitChanges(a, b, path+".", changed)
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
