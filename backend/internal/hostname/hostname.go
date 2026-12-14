package hostname

import (
	"fmt"
	"strings"
)

func Normalize(value string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
}

// Validate checks a normalized DNS name with an optional leftmost wildcard.
func Validate(field, host string) error {
	name := strings.TrimPrefix(host, "*.")
	if name == "" || strings.ContainsAny(name, "*/:") || len(name) > 253 {
		return fmt.Errorf("%s %q must be a DNS name with at most one left-most wildcard", field, host)
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return fmt.Errorf("%s %q must be a fully qualified DNS name", field, host)
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("%s %q is not a valid DNS name", field, host)
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return fmt.Errorf("%s %q is not a valid DNS name", field, host)
			}
		}
	}
	return nil
}

// WildcardFor returns the single-label wildcard that can cover a concrete host.
func WildcardFor(host string) string {
	label, suffix, found := strings.Cut(Normalize(host), ".")
	if !found || label == "" || label == "*" || suffix == "" {
		return ""
	}
	return "*." + suffix
}
