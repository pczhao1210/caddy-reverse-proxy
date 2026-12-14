package caddy

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/aidockerfarm/gateway/internal/model"
)

type Renderer struct {
	mu  sync.RWMutex
	cfg model.AppConfig
}

func NewRenderer(cfg model.AppConfig) *Renderer {
	return &Renderer{cfg: cfg}
}

func (r *Renderer) UpdateCertificate(cert model.CertificateConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.Gateway.Certificate = cert
}

func (r *Renderer) UpdateConfig(cfg model.AppConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg = cfg
}

func (r *Renderer) Render(input []model.RouteConfig) ([]byte, error) {
	r.mu.RLock()
	cfg := r.cfg
	r.mu.RUnlock()

	routeList, _ := cfg.Control.BusinessRoutes(input)
	if err := validateHeaderMatcherSecrets(cfg.Auth); err != nil {
		return nil, err
	}
	if cfg.Control.ManagementHost != "" {
		if !cfg.Auth.Required || len(authTokens(cfg.Auth)) == 0 {
			return nil, fmt.Errorf("management host requires API authentication and an admin token")
		}
		routeList = append(routeList, model.RouteConfig{
			ID:       "management-ui",
			Host:     cfg.Control.ManagementHost,
			Exposure: "public",
			Enabled:  true,
			Public:   true,
			HTTPS:    true,
			Source:   "management",
			Upstreams: []model.UpstreamTarget{
				{Name: "management-ui", URL: "http://" + loopbackTarget(cfg.Control.Listen)},
			},
		})
	}
	sort.SliceStable(routeList, func(left int, right int) bool {
		leftHost := strings.ToLower(routeList[left].Host)
		rightHost := strings.ToLower(routeList[right].Host)
		leftWildcard := strings.HasPrefix(leftHost, "*.")
		rightWildcard := strings.HasPrefix(rightHost, "*.")
		if leftWildcard != rightWildcard {
			return !leftWildcard
		}
		if leftHost != rightHost {
			return leftHost < rightHost
		}
		return len(strings.TrimRight(routeList[left].PathPrefix, "/")) > len(strings.TrimRight(routeList[right].PathPrefix, "/"))
	})

	servers := make(map[string]any)
	protocols := make(map[string]string)
	ensureServer := func(address, protocol string) (map[string]any, error) {
		_, port, err := net.SplitHostPort(address)
		if err == nil {
			number, _ := strconv.Atoi(port)
			if cfg.ManagementPort(number) {
				return nil, fmt.Errorf("listener port %s is reserved for gateway management", port)
			}
		}
		for existing, existingProtocol := range protocols {
			if existingProtocol != protocol && listenerAddressesOverlap(existing, address) {
				return nil, fmt.Errorf("listener %s conflicts with %s on %s", address, existingProtocol, existing)
			}
		}
		if existing, ok := servers[address]; ok {
			return existing.(map[string]any), nil
		}
		server := map[string]any{"listen": []string{address}, "logs": map[string]any{}, "routes": []any{}}
		if protocol == "http" {
			server["automatic_https"] = map[string]any{"disable": true}
		} else {
			server["automatic_https"] = map[string]any{"disable_redirects": true}
			server["tls_connection_policies"] = []any{map[string]any{}}
		}
		protocols[address] = protocol
		servers[address] = server
		return server, nil
	}
	for _, listener := range []struct{ address, protocol string }{{cfg.Gateway.HTTPListen, "http"}, {cfg.Gateway.HTTPSListen, "https"}} {
		if listener.address != "" {
			if _, err := ensureServer(listener.address, listener.protocol); err != nil {
				return nil, err
			}
		}
	}
	redirects := make([]any, 0)
	type redirectKey struct{ host, path string }
	type redirectTarget struct{ index, port int }
	targets := make(map[redirectKey]redirectTarget)
	for _, route := range routeList {
		if !route.Enabled {
			continue
		}
		protocol := route.ListenerProtocol
		if protocol == "" {
			protocol = "http"
			if route.HTTPS {
				protocol = "https"
			}
		}
		address := cfg.Gateway.HTTPListen
		if protocol == "https" {
			address = cfg.Gateway.HTTPSListen
		}
		if route.ListenerPort > 0 {
			address = listenerAddress(cfg.Gateway, protocol, route.ListenerPort)
		}
		if address == "" {
			return nil, fmt.Errorf("route %s: no default %s listener is configured", route.ID, protocol)
		}
		server, err := ensureServer(address, protocol)
		if err != nil {
			return nil, err
		}
		if protocol == "https" && wildcardCertificateCoversHost(cfg.Gateway.Certificate.Subjects, route.Host) {
			automatic, _ := server["automatic_https"].(map[string]any)
			if automatic == nil {
				automatic = map[string]any{}
				server["automatic_https"] = automatic
			}
			skipped, _ := automatic["skip_certificates"].([]string)
			automatic["skip_certificates"] = appendUnique(skipped, route.Host)
		}
		entries, err := renderRoute(route, cfg.Auth, cfg.Security, cfg.Gateway.InternalSourceRanges)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			server["routes"] = append(server["routes"].([]any), entry)
		}
		if protocol == "https" && cfg.Gateway.HTTPListen != "" {
			_, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, fmt.Errorf("listener %s: %w", address, err)
			}
			number, err := strconv.Atoi(port)
			if err != nil || number < 1 || number > 65535 {
				return nil, fmt.Errorf("invalid HTTPS redirect port %q", port)
			}
			key := redirectKey{strings.ToLower(route.Host), route.PathPrefix}
			current, exists := targets[key]
			if exists && (current.port == 443 || number != 443 && current.port <= number) {
				continue
			}
			if !exists {
				current.index = len(redirects)
				redirects = append(redirects, nil)
			}
			targets[key] = redirectTarget{current.index, number}
			location := "https://{http.request.host}"
			if number != 443 {
				location += ":" + strconv.Itoa(number)
			}
			match := map[string]any{"host": []string{route.Host}}
			if route.PathPrefix != "" {
				match["path"] = routePathMatchers(route.PathPrefix)
			}
			redirects[current.index] = map[string]any{
				"match": []any{match}, "terminal": true,
				"handle": []any{map[string]any{"handler": "static_response", "status_code": 308, "headers": map[string]any{"Location": []string{location + "{http.request.uri}"}}}},
			}
		}
	}
	if len(redirects) > 0 {
		server := servers[cfg.Gateway.HTTPListen].(map[string]any)
		server["routes"] = append(server["routes"].([]any), redirects...)
	}
	if len(servers) == 0 {
		return nil, fmt.Errorf("at least one gateway listener is required")
	}
	httpApp := map[string]any{"servers": servers}
	if _, port, err := net.SplitHostPort(cfg.Gateway.HTTPListen); err == nil {
		if number, err := strconv.Atoi(port); err == nil {
			httpApp["http_port"] = number
		}
	}

	config := map[string]any{
		"admin": map[string]any{
			"listen": adminListenFromEndpoint(cfg.Gateway.CaddyAdminEndpoint),
			"config": map[string]any{"persist": false},
		},
		"logging": map[string]any{
			"logs": map[string]any{
				"default": map[string]any{
					"encoder": map[string]any{
						"format": "filter",
						"wrap":   map[string]any{"format": "json"},
						"fields": redactedLogFields(cfg.Auth),
					},
				},
			},
		},
		"storage": map[string]any{
			"module": "file_system",
			"root":   cfg.Gateway.CaddyDataDir,
		},
		"apps": map[string]any{"http": httpApp},
	}
	if tlsConfig := tlsAutomation(cfg.Gateway.Certificate); tlsConfig != nil {
		config["apps"].(map[string]any)["tls"] = tlsConfig
	}

	data, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	if err := checkConfigSize(data); err != nil {
		return nil, err
	}
	return data, nil
}

func listenerAddressesOverlap(left, right string) bool {
	leftHost, leftPort, leftErr := net.SplitHostPort(left)
	rightHost, rightPort, rightErr := net.SplitHostPort(right)
	if leftErr != nil || rightErr != nil {
		return left == right
	}
	return leftPort == rightPort && (leftHost == rightHost || leftHost == "" || rightHost == "" || leftHost == "0.0.0.0" || rightHost == "0.0.0.0" || leftHost == "::" || rightHost == "::")
}

func wildcardCertificateCoversHost(subjects []string, host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" || strings.HasPrefix(host, "*.") {
		return false
	}

	for _, subject := range subjects {
		subject = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(subject)), ".")
		if !strings.HasPrefix(subject, "*.") {
			continue
		}
		suffix := strings.TrimPrefix(subject, "*.")
		prefix := strings.TrimSuffix(host, "."+suffix)
		if prefix != host && prefix != "" && !strings.Contains(prefix, ".") {
			return true
		}
	}
	return false
}

// CertificateSubjects is local automation intent, not the certificate inventory.
func CertificateSubjects(cfg model.AppConfig, business []model.RouteConfig) []string {
	subjects := append([]string(nil), cfg.Gateway.Certificate.Subjects...)
	for _, route := range cfg.Control.CloudRoutes(business) {
		if route.Enabled && (route.ListenerProtocol == "https" || route.ListenerProtocol == "" && route.HTTPS) &&
			!wildcardCertificateCoversHost(cfg.Gateway.Certificate.Subjects, route.Host) {
			subjects = appendUnique(subjects, strings.TrimSuffix(strings.ToLower(route.Host), "."))
		}
	}
	sort.Strings(subjects)
	return subjects
}

func renderRoute(route model.RouteConfig, auth model.AuthConfig, security model.SecurityConfig, internalSourceRanges []string) ([]map[string]any, error) {
	switch route.Exposure {
	case "", "public", "internal", "protected":
	default:
		return nil, fmt.Errorf("route %s: unsupported exposure %q", route.ID, route.Exposure)
	}
	match := routeMatch(route)
	if route.Exposure == "internal" {
		if len(internalSourceRanges) == 0 {
			return nil, fmt.Errorf("route %s: internal route requires at least one source range", route.ID)
		}
		match["remote_ip"] = map[string]any{"ranges": internalSourceRanges}
	}

	upstreams := make([]any, 0, len(route.Upstreams))
	useTLS := false
	transportSet := false
	for _, upstream := range route.Upstreams {
		dial, tls, err := upstreamDial(upstream.URL)
		if err != nil {
			return nil, fmt.Errorf("route %s: %w", route.ID, err)
		}
		if transportSet && useTLS != tls {
			return nil, fmt.Errorf("route %s: all upstreams must use the same http or https scheme", route.ID)
		}
		useTLS = tls
		transportSet = true
		upstreams = append(upstreams, map[string]any{"dial": dial})
	}
	securityEntries, maxRequestBodyBytes, err := renderSecurityEntries(route, security)
	if err != nil {
		return nil, err
	}

	if !route.Protected {
		handler := reverseProxyHandler(upstreams, useTLS, nil, route.Headers)
		entry := map[string]any{"match": []any{match}, "handle": proxyHandlers(route, maxRequestBodyBytes, handler), "terminal": true}
		return append(securityEntries, entry), nil
	}

	fallbackStatus := 401
	fallbackBody := "protected route requires gateway token\n"
	policies := protectedHeaderPolicies(auth)
	if len(policies) == 0 {
		fallbackStatus = 503
		fallbackBody = "protected route policy is not configured\n"
	}
	fallback := map[string]any{
		"match":    []any{match},
		"handle":   routeLogHandlers(route, map[string]any{"handler": "static_response", "status_code": fallbackStatus, "body": fallbackBody}),
		"terminal": true,
	}
	if len(policies) == 0 {
		return append(securityEntries, fallback), nil
	}

	stripHeaders := uniqueHeaderNames(policies)
	// Caddy ORs matcher sets; all successful header policies share the same proxy.
	matches := make([]any, 0, len(policies))
	for _, header := range policies {
		headerMatch := cloneMatch(match)
		headerMatch["header"] = map[string]any{header.name: []string{header.value}}
		matches = append(matches, headerMatch)
	}
	handler := reverseProxyHandler(upstreams, useTLS, stripHeaders, route.Headers)
	entry := map[string]any{"match": matches, "handle": proxyHandlers(route, maxRequestBodyBytes, handler), "terminal": true}
	return append(securityEntries, entry, fallback), nil
}

func renderSecurityEntries(route model.RouteConfig, security model.SecurityConfig) ([]map[string]any, int64, error) {
	if !security.Enabled || route.Security.Disabled {
		return nil, 0, nil
	}
	maxRequestBodyBytes := security.MaxRequestBodyBytes
	if route.Security.MaxRequestBodyBytes != 0 {
		maxRequestBodyBytes = route.Security.MaxRequestBodyBytes
	}
	if maxRequestBodyBytes < 0 {
		return nil, 0, fmt.Errorf("route %s: security maxRequestBodyBytes must not be negative", route.ID)
	}

	baseMatch := routeMatch(route)
	entries := make([]map[string]any, 0, 5)
	blockedCIDRs := appendUnique(security.BlockedCIDRs, route.Security.BlockedCIDRs...)
	if len(blockedCIDRs) > 0 {
		match := cloneMatch(baseMatch)
		match["remote_ip"] = map[string]any{"ranges": blockedCIDRs}
		entries = append(entries, securityRejection(route, match, 403))
	}
	for _, allowedCIDRs := range [][]string{security.AllowedCIDRs, route.Security.AllowedCIDRs} {
		if len(allowedCIDRs) == 0 {
			continue
		}
		match := cloneMatch(baseMatch)
		match["not"] = []any{map[string]any{"remote_ip": map[string]any{"ranges": allowedCIDRs}}}
		entries = append(entries, securityRejection(route, match, 403))
	}
	deniedMethods := appendUnique(security.DeniedMethods, route.Security.AdditionalDeniedMethods...)
	if len(deniedMethods) > 0 {
		match := cloneMatch(baseMatch)
		match["method"] = deniedMethods
		entries = append(entries, securityRejection(route, match, 405))
	}
	deniedPaths := appendUnique(security.DeniedPathPrefixes, route.Security.AdditionalDeniedPathPrefixes...)
	if paths := restrictedPathMatchers(route.PathPrefix, deniedPaths); len(paths) > 0 {
		match := cloneMatch(baseMatch)
		match["path"] = paths
		entries = append(entries, securityRejection(route, match, 403))
	}
	return entries, maxRequestBodyBytes, nil
}

func routeMatch(route model.RouteConfig) map[string]any {
	match := map[string]any{"host": []string{route.Host}}
	if route.ListenerPort > 0 {
		match["expression"] = fmt.Sprintf("{http.request.local.port} == %d", route.ListenerPort)
	}
	if route.ListenerProtocol != "" {
		match["protocol"] = route.ListenerProtocol
	}
	if route.PathPrefix != "" {
		match["path"] = routePathMatchers(route.PathPrefix)
	}
	return match
}

func securityRejection(route model.RouteConfig, match map[string]any, status int) map[string]any {
	return map[string]any{
		"match": []any{match},
		"handle": routeLogHandlers(route, map[string]any{
			"handler":     "static_response",
			"status_code": status,
			"body":        "request blocked by gateway security policy\n",
		}),
		"terminal": true,
	}
}

func restrictedPathMatchers(routePrefix string, deniedPrefixes []string) []string {
	output := make([]string, 0, len(deniedPrefixes)*2)
	for _, deniedPrefix := range deniedPrefixes {
		restrictedPrefix, ok := intersectPathPrefixes(routePrefix, deniedPrefix)
		if !ok {
			continue
		}
		output = appendUnique(output, routePathMatchers(restrictedPrefix)...)
	}
	return output
}

func intersectPathPrefixes(left string, right string) (string, bool) {
	left = strings.TrimRight(strings.TrimSpace(left), "/")
	right = strings.TrimRight(strings.TrimSpace(right), "/")
	if left == "" {
		return right, true
	}
	if right == "" {
		return left, true
	}
	if left == right || strings.HasPrefix(left, right+"/") {
		return left, true
	}
	if strings.HasPrefix(right, left+"/") {
		return right, true
	}
	return "", false
}

func appendUnique(base []string, values ...string) []string {
	output := append([]string{}, base...)
	seen := make(map[string]struct{}, len(output)+len(values))
	for _, value := range output {
		seen[value] = struct{}{}
	}
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		output = append(output, value)
	}
	return output
}

func routePathMatchers(pathPrefix string) []string {
	prefix := strings.TrimRight(strings.TrimSpace(pathPrefix), "/")
	if prefix == "" {
		return []string{"/*"}
	}
	return []string{prefix, prefix + "/*"}
}

func reverseProxyHandler(upstreams []any, useTLS bool, stripHeaders []string, setHeaders map[string]string) map[string]any {
	handler := map[string]any{"handler": "reverse_proxy", "upstreams": upstreams}
	if useTLS {
		handler["transport"] = map[string]any{"protocol": "http", "tls": map[string]any{}}
	}
	requestHeaders := make(map[string]any, 2)
	if len(stripHeaders) > 0 {
		requestHeaders["delete"] = stripHeaders
	}
	set := make(map[string][]string, len(setHeaders))
	if useTLS {
		set["Host"] = []string{"{http.request.hostport}"}
	}
	for name, value := range setHeaders {
		name = strings.TrimSpace(name)
		if name == "" || headerNameIn(name, stripHeaders) {
			continue
		}
		if strings.EqualFold(name, "Host") {
			name = "Host"
		}
		set[name] = []string{value}
	}
	if len(set) > 0 {
		requestHeaders["set"] = set
	}
	if len(requestHeaders) > 0 {
		handler["headers"] = map[string]any{"request": requestHeaders}
	}
	return handler
}

func headerNameIn(name string, names []string) bool {
	for _, candidate := range names {
		if strings.EqualFold(name, candidate) {
			return true
		}
	}
	return false
}

func proxyHandlers(route model.RouteConfig, maxRequestBodyBytes int64, proxy map[string]any) []any {
	handlers := routeLogHandlers(route)
	if maxRequestBodyBytes > 0 {
		handlers = append(handlers, map[string]any{"handler": "request_body", "max_size": maxRequestBodyBytes})
	}
	handlers = append(handlers,
		map[string]any{"handler": "log_append", "key": "upstream_host", "value": "{http.reverse_proxy.upstream.host}"},
		map[string]any{"handler": "log_append", "key": "upstream_duration_ms", "value": "{http.reverse_proxy.upstream.duration_ms}"},
		map[string]any{"handler": "log_append", "key": "upstream_latency_ms", "value": "{http.reverse_proxy.upstream.latency_ms}"},
		proxy,
	)
	return handlers
}

func routeLogHandlers(route model.RouteConfig, final ...map[string]any) []any {
	listenerProtocol := strings.ToLower(strings.TrimSpace(route.ListenerProtocol))
	if listenerProtocol == "" {
		if route.HTTPS {
			listenerProtocol = "https"
		} else {
			listenerProtocol = "http"
		}
	}
	fields := []struct {
		key   string
		value string
	}{
		{key: "route_id", value: route.ID},
		{key: "route_name", value: route.Name},
		{key: "route_host", value: route.Host},
		{key: "route_path", value: route.PathPrefix},
		{key: "listener_id", value: route.ListenerID},
		{key: "listener_name", value: route.ListenerName},
		{key: "listener_protocol", value: listenerProtocol},
		{key: "listener_port", value: "{http.request.local.port}"},
		{key: "backend_pool_id", value: route.BackendPoolID},
		{key: "backend_pool_name", value: route.BackendPoolName},
	}
	handlers := make([]any, 0, len(fields)+len(final))
	for _, field := range fields {
		if field.value == "" {
			continue
		}
		handlers = append(handlers, map[string]any{"handler": "log_append", "key": field.key, "value": field.value})
	}
	for _, handler := range final {
		handlers = append(handlers, handler)
	}
	return handlers
}

func uniqueHeaderNames(policies []headerPolicy) []string {
	seen := make(map[string]struct{}, len(policies))
	output := make([]string, 0, len(policies))
	for _, policy := range policies {
		key := strings.ToLower(policy.name)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		output = append(output, policy.name)
	}
	return output
}

type headerPolicy struct {
	name  string
	value string
}

func protectedHeaderPolicies(auth model.AuthConfig) []headerPolicy {
	tokens := authTokens(auth)
	policies := make([]headerPolicy, 0, len(tokens)*2+1)
	allowBearer := auth.ProtectedRoutes.AllowBearerToken
	allowAdminHeader := auth.ProtectedRoutes.AllowAdminTokenHeader
	if !allowBearer && !allowAdminHeader && auth.ProtectedRoutes.AdditionalHeaderName == "" && auth.ProtectedRoutes.AdditionalHeaderValue == "" {
		allowBearer = true
		allowAdminHeader = true
	}
	for _, token := range tokens {
		if allowBearer {
			policies = append(policies, headerPolicy{name: "Authorization", value: "Bearer " + token})
		}
		if allowAdminHeader {
			policies = append(policies, headerPolicy{name: "X-Admin-Token", value: token})
		}
	}
	if auth.ProtectedRoutes.AdditionalHeaderName != "" && auth.ProtectedRoutes.AdditionalHeaderValue != "" {
		policies = append(policies, headerPolicy{name: auth.ProtectedRoutes.AdditionalHeaderName, value: auth.ProtectedRoutes.AdditionalHeaderValue})
	}
	return policies
}

func authTokens(auth model.AuthConfig) []string {
	output := make([]string, 0, 1+len(auth.AdminTokens))
	if strings.TrimSpace(auth.AdminToken) != "" {
		output = append(output, auth.AdminToken)
	}
	for _, token := range auth.AdminTokens {
		if strings.TrimSpace(token) != "" {
			output = append(output, token)
		}
	}
	return output
}

// Caddy header matchers expand placeholders and treat '*' as a wildcard, so
// secrets must be restricted to literal-safe characters before rendering.
func validateHeaderMatcherSecrets(auth model.AuthConfig) error {
	for _, token := range authTokens(auth) {
		if !literalHeaderMatcherValue(token) {
			return fmt.Errorf("admin token contains characters that are unsafe for gateway header matching")
		}
	}
	if auth.ProtectedRoutes.AdditionalHeaderValue != "" && !literalHeaderMatcherValue(auth.ProtectedRoutes.AdditionalHeaderValue) {
		return fmt.Errorf("protected route custom header value contains characters that are unsafe for gateway header matching")
	}
	return nil
}

func literalHeaderMatcherValue(value string) bool {
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		switch {
		case character >= 'A' && character <= 'Z', character >= 'a' && character <= 'z', character >= '0' && character <= '9':
		case character == '.', character == '_', character == '~', character == '-':
		default:
			return false
		}
	}
	return true
}

func redactedLogFields(auth model.AuthConfig) map[string]any {
	fields := map[string]any{
		"request>headers>X-Admin-Token": map[string]any{"filter": "delete"},
	}
	if name := strings.TrimSpace(auth.ProtectedRoutes.AdditionalHeaderName); name != "" {
		fields["request>headers>"+http.CanonicalHeaderKey(name)] = map[string]any{"filter": "delete"}
	}
	return fields
}

func tlsAutomation(cfg model.CertificateConfig) map[string]any {
	issuer := strings.ToLower(strings.TrimSpace(cfg.Issuer))
	if issuer == "" || issuer == "default" {
		return nil
	}
	policies := make([]any, 0, 2)
	if cfg.DNSChallenge.Provider != "" && len(cfg.Subjects) > 0 {
		dnsPolicy := map[string]any{
			"subjects": cfg.Subjects,
			"issuers":  []any{certificateIssuer(cfg, true)},
		}
		fallbackPolicy := map[string]any{"issuers": []any{certificateIssuer(cfg, false)}}
		applyRenewalWindow(dnsPolicy, cfg.RenewalWindowRatio)
		applyRenewalWindow(fallbackPolicy, cfg.RenewalWindowRatio)
		policies = append(policies, dnsPolicy, fallbackPolicy)
	} else {
		policy := map[string]any{"issuers": []any{certificateIssuer(cfg, false)}}
		applyRenewalWindow(policy, cfg.RenewalWindowRatio)
		policies = append(policies, policy)
	}
	output := map[string]any{"automation": map[string]any{"policies": policies}}
	if len(cfg.Subjects) > 0 {
		output["certificates"] = map[string]any{"automate": cfg.Subjects}
	}
	return output
}

func applyRenewalWindow(policy map[string]any, ratio float64) {
	if ratio > 0 && ratio < 1 {
		policy["renewal_window_ratio"] = ratio
	}
}

func certificateIssuer(cfg model.CertificateConfig, dnsChallenge bool) map[string]any {
	issuer := strings.ToLower(strings.TrimSpace(cfg.Issuer))
	var output map[string]any
	switch issuer {
	case "zerossl":
		output = map[string]any{"module": "zerossl"}
		if cfg.Email != "" {
			output["email"] = cfg.Email
		}
	case "custom":
		output = map[string]any{"module": "acme"}
		if cfg.CADirectory != "" {
			output["ca"] = cfg.CADirectory
		}
		if cfg.Email != "" {
			output["email"] = cfg.Email
		}
	default:
		output = map[string]any{"module": "acme"}
		if cfg.Staging {
			output["ca"] = "https://acme-staging-v02.api.letsencrypt.org/directory"
		} else {
			output["ca"] = "https://acme-v02.api.letsencrypt.org/directory"
		}
		if cfg.Email != "" {
			output["email"] = cfg.Email
		}
	}
	if dnsChallenge {
		output["challenges"] = map[string]any{
			"dns": map[string]any{"provider": azureDNSProvider(cfg.DNSChallenge.Azure)},
		}
	}
	return output
}

func azureDNSProvider(cfg model.AzureDNSChallengeConfig) map[string]any {
	provider := map[string]any{
		"name":                "azure",
		"subscription_id":     cfg.SubscriptionID,
		"resource_group_name": cfg.ResourceGroup,
	}
	if cfg.Authentication == "appregistration" {
		provider["tenant_id"] = cfg.TenantID
		provider["client_id"] = cfg.ClientID
		provider["client_secret"] = cfg.ClientSecret
	}
	return provider
}

func cloneMatch(input map[string]any) map[string]any {
	output := make(map[string]any, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

func upstreamDial(raw string) (string, bool, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", false, err
	}
	if parsed.Host == "" {
		return "", false, fmt.Errorf("upstream %q must include host", raw)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		return parsed.Host, false, nil
	case "https":
		return parsed.Host, true, nil
	default:
		return "", false, fmt.Errorf("upstream %q must use http or https", raw)
	}
}

func loopbackTarget(listen string) string {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		if strings.HasPrefix(listen, ":") {
			return "127.0.0.1" + listen
		}
		return listen
	}
	return net.JoinHostPort("127.0.0.1", port)
}

func listenerAddress(cfg model.GatewayConfig, protocol string, port int) string {
	base := cfg.HTTPListen
	if strings.EqualFold(protocol, "https") {
		base = cfg.HTTPSListen
	}
	host, _, err := net.SplitHostPort(base)
	if err != nil {
		return ":" + strconv.Itoa(port)
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func adminListenFromEndpoint(endpoint string) string {
	admin, err := parseAdminEndpoint(endpoint)
	if err != nil {
		return "127.0.0.1:2019"
	}
	return admin.listen
}
