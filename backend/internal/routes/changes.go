package routes

import (
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Change contains only operator-facing descriptions, never raw headers or
// runtime JSON. Equality still considers undisclosed fields.
type Change struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Name   string `json:"name"`
	Action string `json:"action"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

type resourceDescription struct {
	kind, id, name, summary string
	value                   any
}

// Only these literal header policies can be transferred without carrying an
// arbitrary credential. Other values stay on the instance.
func PortableHeader(name, value string) bool {
	switch strings.ToLower(name) {
	case "host":
		return value == "{http.request.host}" || value == "{http.reverse_proxy.upstream.hostport}" || value == "{upstream_hostport}"
	case "x-forwarded-proto":
		return value == "http" || value == "https"
	}
	return false
}

func CheckRollbackHeaders(current, previous ResourceSet) error {
	active := make(map[string]map[string]string, len(current.RoutingRules))
	for _, rule := range current.RoutingRules {
		active[rule.ID] = rule.Headers
	}
	for _, rule := range previous.RoutingRules {
		for name, value := range rule.Headers {
			now, present := active[rule.ID][name]
			if !PortableHeader(name, value) && (!present || now != value) {
				return fmt.Errorf("rollback would restore a retired upstream header (%s); prepare a routing draft using current local credentials instead", name)
			}
		}
	}
	return nil
}

func describe(set ResourceSet) map[string]resourceDescription {
	rows := make(map[string]resourceDescription, len(set.Listeners)+len(set.BackendPools)+len(set.RoutingRules))
	add := func(kind, id, name, summary string, value any) {
		rows[kind+":"+id] = resourceDescription{kind, id, name, summary, value}
	}
	for _, l := range set.Listeners {
		l.LastUpdated = time.Time{}
		add("listener", l.ID, l.Name, listenerURL(l), l)
	}
	for _, p := range set.BackendPools {
		p.LastUpdated = time.Time{}
		var targets []string
		for _, t := range p.Targets {
			addr := t.Address
			if t.Port != 0 {
				addr = net.JoinHostPort(addr, strconv.Itoa(t.Port))
			}
			targets = append(targets, addr)
		}
		add("pool", p.ID, p.Name, strings.Join(targets, ", "), p)
	}
	for _, r := range set.RoutingRules {
		r.LastUpdated, r.LastError = time.Time{}, ""
		path, _, _ := strings.Cut(r.PathPrefix, "?")
		if path == "" {
			path = "/"
		}
		state := "disabled"
		if r.Enabled {
			state = "enabled"
		}
		add("rule", r.ID, r.Name, fmt.Sprintf("%s %s → %s (%s:%d, %s, %s)", r.ListenerID, path, r.BackendPoolID, r.BackendProtocol, r.BackendPort, r.Exposure, state), r)
	}
	return rows
}

func Changes(before, after ResourceSet) []Change {
	old, current := describe(before), describe(after)
	keys := slices.AppendSeq(slices.Collect(maps.Keys(old)), maps.Keys(current))
	slices.Sort(keys)
	out := []Change{}
	for _, key := range slices.Compact(keys) {
		a, exists := old[key]
		b, remains := current[key]
		switch {
		case !exists:
			out = append(out, Change{Kind: b.kind, ID: b.id, Name: b.name, Action: "added", After: b.summary})
		case !remains:
			out = append(out, Change{Kind: a.kind, ID: a.id, Name: a.name, Action: "removed", Before: a.summary})
		case !reflect.DeepEqual(a.value, b.value):
			x, y := reflect.ValueOf(a.value), reflect.ValueOf(b.value)
			var fields []string
			for i := 0; i < x.NumField(); i++ {
				if !reflect.DeepEqual(x.Field(i).Interface(), y.Field(i).Interface()) {
					field, _, _ := strings.Cut(x.Type().Field(i).Tag.Get("json"), ",")
					fields = append(fields, field)
				}
			}
			out = append(out, Change{Kind: b.kind, ID: b.id, Name: b.name, Action: "changed", Before: a.summary, After: b.summary + " [" + strings.Join(fields, ", ") + "]"})
		}
	}
	return out
}
