package hostname

import "strings"

func Normalize(value string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
}

// WildcardFor returns the single-label wildcard that can cover a concrete host.
func WildcardFor(host string) string {
	label, suffix, found := strings.Cut(Normalize(host), ".")
	if !found || label == "" || label == "*" || suffix == "" {
		return ""
	}
	return "*." + suffix
}
