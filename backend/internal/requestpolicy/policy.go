package requestpolicy

import (
	"fmt"
	"net"
	"strings"
)

func normalized(values []string, canonical func(string) string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if canonical != nil {
			value = canonical(value)
		}
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

func Methods(values []string) []string {
	return normalized(values, strings.ToUpper)
}

func PathPrefixes(values []string) []string {
	return normalized(values, func(prefix string) string {
		if prefix == "/" {
			return prefix
		}
		return strings.TrimRight(prefix, "/")
	})
}

func CIDRs(values []string) []string {
	return normalized(values, nil)
}

func ValidHTTPToken(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c)) {
			return false
		}
	}
	return true
}

func LiteralHeaderValue(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune("._~-", c)) {
			return false
		}
	}
	return true
}

func ValidateMethods(field string, methods []string) error {
	for _, method := range methods {
		if !ValidHTTPToken(strings.TrimSpace(method)) {
			return fmt.Errorf("%s contains invalid HTTP method %q", field, method)
		}
	}
	return nil
}

func ValidatePathPrefixes(field string, prefixes []string) error {
	for _, prefix := range prefixes {
		prefix = strings.TrimSpace(prefix)
		if !strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "*") {
			return fmt.Errorf("%s entry %q must start with / and must not contain wildcards", field, prefix)
		}
	}
	return nil
}

func ValidateCIDRs(field string, ranges []string) error {
	for _, source := range ranges {
		source = strings.TrimSpace(source)
		if net.ParseIP(source) == nil {
			if _, _, err := net.ParseCIDR(source); err != nil {
				return fmt.Errorf("%s contains invalid IP or CIDR %q", field, source)
			}
		}
	}
	return nil
}
