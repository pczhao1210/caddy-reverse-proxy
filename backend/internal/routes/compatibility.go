package routes

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/aidockerfarm/gateway/internal/model"
)

func prepareCompatibilityRoute(route *model.RouteConfig) error {
	if err := validate(*route); err != nil {
		return err
	}
	normalize(route)
	return nil
}

func (s *Store) saveCompatibilityRoute(route model.RouteConfig, replace bool) (model.RouteConfig, error) {
	if replace && route.ID == "" {
		return route, fmt.Errorf("route id is required")
	}
	if err := prepareCompatibilityRoute(&route); err != nil {
		return route, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old := findRoutingRule(s.routingRules, route.ID)
	if replace && old == nil {
		return route, fmt.Errorf("route id %q not found", route.ID)
	}
	if !replace && old != nil {
		return route, fmt.Errorf("route id %q already exists", route.ID)
	}
	for _, existing := range s.routes {
		if existing.ID != route.ID && existing.Host == route.Host && existing.PathPrefix == route.PathPrefix {
			return route, fmt.Errorf("route for host %q and path %q already exists", route.Host, route.PathPrefix)
		}
	}
	snapshot := s.snapshotLocked()
	if replace {
		removed := *old
		deleteRoutingRuleByID(&s.routingRules, route.ID)
		s.pruneCompatibilityResourcesLocked(removed)
	}
	if err := s.appendCompatibilityResourcesLocked(route); err != nil {
		s.restoreLocked(snapshot)
		return route, err
	}
	if err := s.commitLocked(snapshot); err != nil {
		return route, err
	}
	// The compatibility rule is appended last and compilation preserves order.
	return cloneRoutes(s.routes[len(s.routes)-1:])[0], nil
}

func (s *Store) deleteCompatibilityRoute(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rule := findRoutingRule(s.routingRules, id)
	if rule == nil {
		return fmt.Errorf("route id %q not found", id)
	}
	snapshot := s.snapshotLocked()
	removed := *rule
	deleteRoutingRuleByID(&s.routingRules, id)
	s.pruneCompatibilityResourcesLocked(removed)
	return s.commitLocked(snapshot)
}

func (s *Store) appendCompatibilityResourcesLocked(route model.RouteConfig) error {
	if route.ID == "" {
		route.ID = nextID("route")
	}
	protocol := strings.ToLower(strings.TrimSpace(route.ListenerProtocol))
	if protocol == "" {
		if route.HTTPS {
			protocol = "https"
		} else {
			protocol = "http"
		}
	}
	listenerPort := route.ListenerPort
	if listenerPort == 0 {
		listenerPort = defaultPort(protocol)
	}
	listener := model.Listener{
		Name:     route.Host,
		Hostname: route.Host,
		Port:     listenerPort,
		Protocol: protocol,
		Source:   "compatibility",
	}
	if existing := s.findMatchingListenerLocked(listener); existing != nil {
		listener = *existing
	} else {
		var err error
		listener, err = s.addListenerLocked(listener)
		if err != nil {
			return err
		}
	}

	poolID := "pool-" + resourceIDPart(route.ID)
	if findBackendPool(s.backendPools, poolID) != nil {
		poolID = nextID(poolID)
	}
	pool := model.BackendPool{
		ID:     poolID,
		Name:   route.ID + " backends",
		Source: "compatibility",
	}
	backendProtocol := ""
	backendPort := 0
	commonHealthPath := ""
	for index, upstream := range route.Upstreams {
		parsed, err := url.Parse(strings.TrimSpace(upstream.URL))
		if err != nil || parsed.Hostname() == "" {
			return fmt.Errorf("upstream url %q is invalid", upstream.URL)
		}
		scheme := strings.ToLower(parsed.Scheme)
		if backendProtocol == "" {
			backendProtocol = scheme
		} else if backendProtocol != scheme {
			return fmt.Errorf("all upstreams must use the same http or https scheme")
		}
		port := defaultPort(scheme)
		if parsed.Port() != "" {
			parsedPort, err := strconv.Atoi(parsed.Port())
			if err != nil {
				return fmt.Errorf("upstream url %q has an invalid port", upstream.URL)
			}
			port = parsedPort
		}
		if backendPort == 0 {
			backendPort = port
		}
		target := model.BackendTarget{Name: upstream.Name, Address: parsed.Hostname(), HealthPath: upstream.HealthPath}
		if port != backendPort {
			target.Port = port
		}
		pool.Targets = append(pool.Targets, target)
		if index == 0 {
			commonHealthPath = upstream.HealthPath
		} else if commonHealthPath != upstream.HealthPath {
			commonHealthPath = ""
		}
	}
	if commonHealthPath != "" {
		for index := range pool.Targets {
			pool.Targets[index].HealthPath = ""
		}
	}
	pool, err := s.addBackendPoolLocked(pool)
	if err != nil {
		return err
	}
	rule := model.RoutingRule{
		ID:              route.ID,
		Name:            route.ID,
		ListenerID:      listener.ID,
		BackendPoolID:   pool.ID,
		BackendPort:     backendPort,
		BackendProtocol: backendProtocol,
		PathPrefix:      route.PathPrefix,
		HealthPath:      commonHealthPath,
		Exposure:        route.Exposure,
		Enabled:         route.Enabled,
		WebSocket:       route.WebSocket,
		Headers:         route.Headers,
		Security:        route.Security,
		Source:          sourceOr(route.Source, "explicit"),
		LastError:       route.LastError,
	}
	_, err = s.addRoutingRuleLocked(rule)
	return err
}

func (s *Store) pruneCompatibilityResourcesLocked(rule model.RoutingRule) {
	if !resourceReferencedByRule(s.routingRules, rule.BackendPoolID, false) {
		pool := findBackendPool(s.backendPools, rule.BackendPoolID)
		if pool != nil && pool.Source == "compatibility" {
			deleteBackendPoolByID(&s.backendPools, rule.BackendPoolID)
		}
	}
	if !resourceReferencedByRule(s.routingRules, rule.ListenerID, true) {
		listener := findListener(s.listeners, rule.ListenerID)
		if listener != nil && listener.Source == "compatibility" {
			deleteListenerByID(&s.listeners, rule.ListenerID)
		}
	}
}

func (s *Store) findMatchingListenerLocked(candidate model.Listener) *model.Listener {
	for index := range s.listeners {
		if sameListener(s.listeners[index], candidate) {
			return &s.listeners[index]
		}
	}
	return nil
}

func resourceIDPart(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.Map(func(character rune) rune {
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '-' {
			return character
		}
		return '-'
	}, value)
	value = strings.Trim(value, "-")
	if value == "" {
		return "resource"
	}
	return value
}

func resourceReferencedByRule(rules []model.RoutingRule, id string, listener bool) bool {
	for _, rule := range rules {
		if listener && rule.ListenerID == id || !listener && rule.BackendPoolID == id {
			return true
		}
	}
	return false
}
