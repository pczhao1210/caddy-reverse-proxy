package routes

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aidockerfarm/gateway/internal/hostname"
	"github.com/aidockerfarm/gateway/internal/model"
)

type storeSnapshot struct {
	staged       bool
	revision     uint64
	applied      Snapshot
	previous     *Snapshot
	listeners    []model.Listener
	backendPools []model.BackendPool
	routingRules []model.RoutingRule
	routes       []model.RouteConfig
}

const ResourceSetVersion = 2

type ResourceSet struct {
	Version      int                 `json:"version"`
	Listeners    []model.Listener    `json:"listeners"`
	BackendPools []model.BackendPool `json:"backendPools"`
	RoutingRules []model.RoutingRule `json:"routingRules"`
}

func (s *Store) Listeners() []model.Listener {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]model.Listener(nil), s.listeners...)
}

func (s *Store) BackendPools() []model.BackendPool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneBackendPools(s.backendPools)
}

func (s *Store) RoutingRules() []model.RoutingRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneRoutingRules(s.routingRules)
}

func (s *Store) Resources() ResourceSet {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rules := cloneRoutingRules(s.routingRules)
	for index := range rules {
		rules[index].LastError = ""
	}
	return ResourceSet{
		Version:      ResourceSetVersion,
		Listeners:    append([]model.Listener(nil), s.listeners...),
		BackendPools: cloneBackendPools(s.backendPools),
		RoutingRules: rules,
	}
}

func (s *Store) ReplaceResources(resources ResourceSet) error {
	return s.replaceResources(resources, false)
}

func (s *Store) StageResources(resources ResourceSet) error {
	return s.replaceResources(resources, true)
}

func (s *Store) replaceResources(resources ResourceSet, staged bool) error {
	if resources.Version != ResourceSetVersion {
		return fmt.Errorf("routes file version %d is not supported", resources.Version)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.snapshotLocked()
	s.staged = staged
	s.listeners = append([]model.Listener(nil), resources.Listeners...)
	s.backendPools = cloneBackendPools(resources.BackendPools)
	s.routingRules = cloneRoutingRules(resources.RoutingRules)
	for index := range s.routingRules {
		s.routingRules[index].LastError = ""
	}
	if err := s.normalizeResourcesLocked(); err != nil {
		s.restoreLocked(snapshot)
		return err
	}
	return s.commitLocked(snapshot)
}

func (s *Store) AddListener(listener model.Listener) (model.Listener, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.snapshotLocked()
	created, err := s.addListenerLocked(listener)
	if err != nil {
		return listener, err
	}
	if err := s.commitLocked(snapshot); err != nil {
		return listener, err
	}
	return created, nil
}

func (s *Store) ReplaceListener(listener model.Listener) (model.Listener, error) {
	if listener.ID == "" {
		return listener, fmt.Errorf("listener id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.snapshotLocked()
	normalizeListener(&listener)
	if err := validateListener(listener); err != nil {
		return listener, err
	}
	for _, existing := range s.listeners {
		if existing.ID != listener.ID && sameListener(existing, listener) {
			return listener, fmt.Errorf("listener for %s already exists", listenerURL(listener))
		}
	}
	found := false
	listener.LastUpdated = time.Now().UTC()
	for index := range s.listeners {
		if s.listeners[index].ID == listener.ID {
			s.listeners[index] = listener
			found = true
			break
		}
	}
	if !found {
		return listener, fmt.Errorf("listener id %q not found", listener.ID)
	}
	if err := s.commitLocked(snapshot); err != nil {
		return listener, err
	}
	return listener, nil
}

func (s *Store) DeleteListener(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rule := range s.routingRules {
		if rule.ListenerID == id {
			return fmt.Errorf("listener %q is used by routing rule %q", id, rule.ID)
		}
	}
	snapshot := s.snapshotLocked()
	if !deleteListenerByID(&s.listeners, id) {
		return fmt.Errorf("listener id %q not found", id)
	}
	return s.commitLocked(snapshot)
}

func (s *Store) AddBackendPool(pool model.BackendPool) (model.BackendPool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.snapshotLocked()
	created, err := s.addBackendPoolLocked(pool)
	if err != nil {
		return pool, err
	}
	if err := s.commitLocked(snapshot); err != nil {
		return pool, err
	}
	return created, nil
}

func (s *Store) ReplaceBackendPool(pool model.BackendPool) (model.BackendPool, error) {
	if pool.ID == "" {
		return pool, fmt.Errorf("backend pool id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.snapshotLocked()
	normalizeBackendPool(&pool)
	if err := validateBackendPool(pool); err != nil {
		return pool, err
	}
	for _, existing := range s.backendPools {
		if existing.ID != pool.ID && strings.EqualFold(existing.Name, pool.Name) {
			return pool, fmt.Errorf("backend pool name %q already exists", pool.Name)
		}
	}
	found := false
	pool.LastUpdated = time.Now().UTC()
	for index := range s.backendPools {
		if s.backendPools[index].ID == pool.ID {
			s.backendPools[index] = pool
			found = true
			break
		}
	}
	if !found {
		return pool, fmt.Errorf("backend pool id %q not found", pool.ID)
	}
	if err := s.commitLocked(snapshot); err != nil {
		return pool, err
	}
	return pool, nil
}

func (s *Store) DeleteBackendPool(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rule := range s.routingRules {
		if rule.BackendPoolID == id {
			return fmt.Errorf("backend pool %q is used by routing rule %q", id, rule.ID)
		}
	}
	snapshot := s.snapshotLocked()
	if !deleteBackendPoolByID(&s.backendPools, id) {
		return fmt.Errorf("backend pool id %q not found", id)
	}
	return s.commitLocked(snapshot)
}

func (s *Store) AddRoutingRule(rule model.RoutingRule) (model.RoutingRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.snapshotLocked()
	created, err := s.addRoutingRuleLocked(rule)
	if err != nil {
		return rule, err
	}
	if err := s.commitLocked(snapshot); err != nil {
		return rule, err
	}
	return created, nil
}

func (s *Store) ReplaceRoutingRule(rule model.RoutingRule) (model.RoutingRule, error) {
	if rule.ID == "" {
		return rule, fmt.Errorf("routing rule id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.snapshotLocked()
	normalizeRoutingRule(&rule)
	if err := validateRoutingRule(rule); err != nil {
		return rule, err
	}
	found := false
	rule.LastUpdated = time.Now().UTC()
	for index := range s.routingRules {
		if s.routingRules[index].ID == rule.ID {
			rule.LastError = s.routingRules[index].LastError
			s.routingRules[index] = rule
			found = true
			break
		}
	}
	if !found {
		return rule, fmt.Errorf("routing rule id %q not found", rule.ID)
	}
	if err := s.commitLocked(snapshot); err != nil {
		return rule, err
	}
	return rule, nil
}

func (s *Store) DeleteRoutingRule(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.snapshotLocked()
	if !deleteRoutingRuleByID(&s.routingRules, id) {
		return fmt.Errorf("routing rule id %q not found", id)
	}
	return s.commitLocked(snapshot)
}

func (s *Store) addListenerLocked(listener model.Listener) (model.Listener, error) {
	normalizeListener(&listener)
	if listener.ID == "" {
		listener.ID = nextID("listener")
	}
	if listener.Name == "" {
		listener.Name = listener.Hostname
	}
	if listener.Source == "" {
		listener.Source = "explicit"
	}
	if err := validateListener(listener); err != nil {
		return listener, err
	}
	for _, existing := range s.listeners {
		if existing.ID == listener.ID {
			return listener, fmt.Errorf("listener id %q already exists", listener.ID)
		}
		if sameListener(existing, listener) {
			return listener, fmt.Errorf("listener for %s already exists", listenerURL(listener))
		}
	}
	listener.LastUpdated = time.Now().UTC()
	s.listeners = append(s.listeners, listener)
	return listener, nil
}

func (s *Store) addBackendPoolLocked(pool model.BackendPool) (model.BackendPool, error) {
	normalizeBackendPool(&pool)
	if pool.ID == "" {
		pool.ID = nextID("pool")
	}
	if pool.Source == "" {
		pool.Source = "explicit"
	}
	if err := validateBackendPool(pool); err != nil {
		return pool, err
	}
	for _, existing := range s.backendPools {
		if existing.ID == pool.ID {
			return pool, fmt.Errorf("backend pool id %q already exists", pool.ID)
		}
		if strings.EqualFold(existing.Name, pool.Name) {
			return pool, fmt.Errorf("backend pool name %q already exists", pool.Name)
		}
	}
	pool.LastUpdated = time.Now().UTC()
	s.backendPools = append(s.backendPools, pool)
	return pool, nil
}

func (s *Store) addRoutingRuleLocked(rule model.RoutingRule) (model.RoutingRule, error) {
	normalizeRoutingRule(&rule)
	if rule.ID == "" {
		rule.ID = nextID("rule")
	}
	if rule.Name == "" {
		rule.Name = rule.ID
	}
	if rule.Source == "" {
		rule.Source = "explicit"
	}
	if err := validateRoutingRule(rule); err != nil {
		return rule, err
	}
	for _, existing := range s.routingRules {
		if existing.ID == rule.ID {
			return rule, fmt.Errorf("routing rule id %q already exists", rule.ID)
		}
	}
	rule.LastUpdated = time.Now().UTC()
	s.routingRules = append(s.routingRules, rule)
	return rule, nil
}

func (s *Store) normalizeResourcesLocked() error {
	listenerIDs := make(map[string]struct{}, len(s.listeners))
	listenerEndpoints := make(map[string]struct{}, len(s.listeners))
	for index := range s.listeners {
		normalizeListener(&s.listeners[index])
		if s.listeners[index].ID == "" {
			return fmt.Errorf("listener id is required")
		}
		if _, exists := listenerIDs[s.listeners[index].ID]; exists {
			return fmt.Errorf("listener id %q already exists", s.listeners[index].ID)
		}
		listenerIDs[s.listeners[index].ID] = struct{}{}
		endpoint := listenerURL(s.listeners[index])
		if _, exists := listenerEndpoints[endpoint]; exists {
			return fmt.Errorf("listener for %s already exists", endpoint)
		}
		listenerEndpoints[endpoint] = struct{}{}
		if err := validateListener(s.listeners[index]); err != nil {
			return fmt.Errorf("listener %q: %w", s.listeners[index].ID, err)
		}
	}
	poolIDs := make(map[string]struct{}, len(s.backendPools))
	poolNames := make(map[string]struct{}, len(s.backendPools))
	for index := range s.backendPools {
		normalizeBackendPool(&s.backendPools[index])
		if s.backendPools[index].ID == "" {
			return fmt.Errorf("backend pool id is required")
		}
		if _, exists := poolIDs[s.backendPools[index].ID]; exists {
			return fmt.Errorf("backend pool id %q already exists", s.backendPools[index].ID)
		}
		poolIDs[s.backendPools[index].ID] = struct{}{}
		name := strings.ToLower(s.backendPools[index].Name)
		if _, exists := poolNames[name]; exists {
			return fmt.Errorf("backend pool name %q already exists", s.backendPools[index].Name)
		}
		poolNames[name] = struct{}{}
		if err := validateBackendPool(s.backendPools[index]); err != nil {
			return fmt.Errorf("backend pool %q: %w", s.backendPools[index].ID, err)
		}
	}
	ruleIDs := make(map[string]struct{}, len(s.routingRules))
	for index := range s.routingRules {
		normalizeRoutingRule(&s.routingRules[index])
		if s.routingRules[index].ID == "" {
			return fmt.Errorf("routing rule id is required")
		}
		if _, exists := ruleIDs[s.routingRules[index].ID]; exists {
			return fmt.Errorf("routing rule id %q already exists", s.routingRules[index].ID)
		}
		ruleIDs[s.routingRules[index].ID] = struct{}{}
		if err := validateRoutingRule(s.routingRules[index]); err != nil {
			return fmt.Errorf("routing rule %q: %w", s.routingRules[index].ID, err)
		}
	}
	return nil
}

func validateRoutingRule(rule model.RoutingRule) error {
	if rule.Name == "" {
		return fmt.Errorf("routing rule name is required")
	}
	if rule.BackendPort < 1 || rule.BackendPort > 65535 {
		return fmt.Errorf("backendPort must be between 1 and 65535")
	}
	if rule.BackendProtocol != "http" && rule.BackendProtocol != "https" {
		return fmt.Errorf("backendProtocol must be http or https")
	}
	if rule.PathPrefix != "" {
		if !strings.HasPrefix(rule.PathPrefix, "/") || strings.Contains(rule.PathPrefix, "*") {
			return fmt.Errorf("pathPrefix must start with / and must not contain wildcards")
		}
	}
	if err := validateExposure(rule.Exposure); err != nil {
		return err
	}
	return validateRouteSecurity(rule.Security)
}

func (s *Store) rebuildRoutesLocked() error {
	listeners := make(map[string]*model.Listener, len(s.listeners))
	for i := range s.listeners {
		listeners[s.listeners[i].ID] = &s.listeners[i]
	}
	pools := make(map[string]*model.BackendPool, len(s.backendPools))
	for i := range s.backendPools {
		pools[s.backendPools[i].ID] = &s.backendPools[i]
	}
	type routeKey struct{ listener, path string }
	seen := make(map[routeKey]bool, len(s.routingRules))
	routes := make([]model.RouteConfig, 0, len(s.routingRules))
	for _, rule := range s.routingRules {
		listener := listeners[rule.ListenerID]
		if listener == nil {
			return fmt.Errorf("listener id %q not found", rule.ListenerID)
		}
		pool := pools[rule.BackendPoolID]
		if pool == nil {
			return fmt.Errorf("backend pool id %q not found", rule.BackendPoolID)
		}
		key := routeKey{rule.ListenerID, rule.PathPrefix}
		if seen[key] {
			return fmt.Errorf("routing rule for listener %q and path %q already exists", rule.ListenerID, rule.PathPrefix)
		}
		seen[key] = true
		upstreams := make([]model.UpstreamTarget, 0, len(pool.Targets))
		for _, target := range pool.Targets {
			port := rule.BackendPort
			if target.Port != 0 {
				port = target.Port
			}
			healthPath := rule.HealthPath
			if target.HealthPath != "" {
				healthPath = target.HealthPath
			}
			upstreams = append(upstreams, model.UpstreamTarget{
				Name:       sourceOr(target.Name, pool.Name),
				URL:        rule.BackendProtocol + "://" + hostPort(target.Address, port),
				HealthPath: healthPath,
			})
		}
		route := model.RouteConfig{
			ID:               rule.ID,
			Name:             rule.Name,
			Host:             listener.Hostname,
			ListenerID:       listener.ID,
			ListenerName:     listener.Name,
			ListenerPort:     listener.Port,
			ListenerProtocol: listener.Protocol,
			BackendPoolID:    pool.ID,
			BackendPoolName:  pool.Name,
			PathPrefix:       rule.PathPrefix,
			Exposure:         rule.Exposure,
			Enabled:          rule.Enabled,
			HTTPS:            listener.Protocol == "https",
			WebSocket:        rule.WebSocket,
			Source:           sourceOr(rule.Source, "explicit"),
			Headers:          rule.Headers,
			Security:         rule.Security,
			Upstreams:        upstreams,
			LastError:        rule.LastError,
			LastUpdated:      rule.LastUpdated,
		}
		normalize(&route)
		if err := validate(route); err != nil {
			return fmt.Errorf("compile routing rule %q: %w", rule.ID, err)
		}
		routes = append(routes, route)
	}
	s.routes = routes
	return nil
}

func (s *Store) commitLocked(snapshot storeSnapshot) error {
	if err := s.rebuildRoutesLocked(); err != nil {
		s.restoreLocked(snapshot)
		return err
	}
	s.revision++
	if s.staged {
		return nil
	}
	if err := s.saveLocked(); err != nil {
		s.restoreLocked(snapshot)
		return err
	}
	return nil
}

func (s *Store) snapshotLocked() storeSnapshot {
	return storeSnapshot{
		staged:       s.staged,
		revision:     s.revision,
		applied:      s.applied,
		previous:     s.previous,
		listeners:    append([]model.Listener(nil), s.listeners...),
		backendPools: cloneBackendPools(s.backendPools),
		routingRules: cloneRoutingRules(s.routingRules),
		routes:       append([]model.RouteConfig(nil), s.routes...),
	}
}

func (s *Store) restoreLocked(snapshot storeSnapshot) {
	s.staged = snapshot.staged
	s.revision = snapshot.revision
	s.applied = snapshot.applied
	s.previous = snapshot.previous
	s.listeners = snapshot.listeners
	s.backendPools = snapshot.backendPools
	s.routingRules = snapshot.routingRules
	s.routes = snapshot.routes
}

func normalizeListener(listener *model.Listener) {
	listener.Name = strings.TrimSpace(listener.Name)
	listener.Hostname = hostname.Normalize(listener.Hostname)
	listener.Protocol = strings.ToLower(strings.TrimSpace(listener.Protocol))
	listener.Source = strings.ToLower(strings.TrimSpace(listener.Source))
	if listener.Protocol == "" {
		listener.Protocol = "https"
	}
	if listener.Port == 0 {
		listener.Port = defaultPort(listener.Protocol)
	}
}

func validateListener(listener model.Listener) error {
	if listener.Name == "" {
		return fmt.Errorf("listener name is required")
	}
	if err := hostname.Validate("host", listener.Hostname); err != nil {
		return err
	}
	if listener.Protocol != "http" && listener.Protocol != "https" {
		return fmt.Errorf("listener protocol must be http or https")
	}
	if listener.Port < 1 || listener.Port > 65535 {
		return fmt.Errorf("listener port must be between 1 and 65535")
	}
	return nil
}

func normalizeBackendPool(pool *model.BackendPool) {
	pool.Name = strings.TrimSpace(pool.Name)
	pool.Source = strings.ToLower(strings.TrimSpace(pool.Source))
	for index := range pool.Targets {
		pool.Targets[index].Name = strings.TrimSpace(pool.Targets[index].Name)
		pool.Targets[index].Address = strings.Trim(strings.TrimSpace(pool.Targets[index].Address), "[]")
		pool.Targets[index].HealthPath = strings.TrimSpace(pool.Targets[index].HealthPath)
	}
}

func validateBackendPool(pool model.BackendPool) error {
	if pool.Name == "" {
		return fmt.Errorf("backend pool name is required")
	}
	if len(pool.Targets) == 0 {
		return fmt.Errorf("backend pool requires at least one target")
	}
	seen := make(map[string]struct{}, len(pool.Targets))
	for _, target := range pool.Targets {
		if !validBackendAddress(target.Address) {
			return fmt.Errorf("backend target address %q must be an IP address or hostname without a port", target.Address)
		}
		if target.Port < 0 || target.Port > 65535 {
			return fmt.Errorf("backend target port must be between 1 and 65535")
		}
		key := strings.ToLower(target.Address) + ":" + strconv.Itoa(target.Port)
		if _, ok := seen[key]; ok {
			return fmt.Errorf("backend target %q is duplicated", target.Address)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func validBackendAddress(address string) bool {
	if address == "" || strings.ContainsAny(address, " /\t\r\n") {
		return false
	}
	if net.ParseIP(address) != nil {
		return true
	}
	if strings.Contains(address, ":") {
		return false
	}
	for _, label := range strings.Split(address, ".") {
		if label == "" {
			return false
		}
		for _, character := range label {
			if character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '-' || character == '_' {
				continue
			}
			return false
		}
	}
	return true
}

func normalizeRoutingRule(rule *model.RoutingRule) {
	if len(rule.Headers) == 0 {
		rule.Headers = nil
	}
	rule.Name = strings.TrimSpace(rule.Name)
	rule.ListenerID = strings.TrimSpace(rule.ListenerID)
	rule.BackendPoolID = strings.TrimSpace(rule.BackendPoolID)
	rule.BackendProtocol = strings.ToLower(strings.TrimSpace(rule.BackendProtocol))
	rule.PathPrefix = normalizePathPrefix(rule.PathPrefix)
	rule.HealthPath = strings.TrimSpace(rule.HealthPath)
	rule.Exposure = strings.ToLower(strings.TrimSpace(rule.Exposure))
	rule.Source = strings.ToLower(strings.TrimSpace(rule.Source))
	if rule.BackendProtocol == "" {
		rule.BackendProtocol = "http"
	}
	if rule.Exposure == "" {
		rule.Exposure = "public"
	}
	normalizeRouteSecurity(&rule.Security)
}

func normalizePathPrefix(prefix string) string {
	return strings.TrimRight(strings.TrimSpace(prefix), "/")
}

func sameListener(left, right model.Listener) bool {
	return left.Hostname == right.Hostname && left.Port == right.Port && left.Protocol == right.Protocol
}

func listenerURL(listener model.Listener) string {
	return listener.Protocol + "://" + hostPort(listener.Hostname, listener.Port)
}

func hostPort(address string, port int) string {
	if strings.Contains(address, ":") {
		return net.JoinHostPort(address, strconv.Itoa(port))
	}
	return address + ":" + strconv.Itoa(port)
}

func defaultPort(protocol string) int {
	if protocol == "https" {
		return 443
	}
	return 80
}

var lastGeneratedID atomic.Int64

// nextID keeps the timestamp-based format but never repeats a value, even when
// the clock is coarse or two resources are created in the same nanosecond.
func nextID(prefix string) string {
	for {
		last := lastGeneratedID.Load()
		candidate := max(time.Now().UnixNano(), last+1)
		if lastGeneratedID.CompareAndSwap(last, candidate) {
			return fmt.Sprintf("%s-%d", prefix, candidate)
		}
	}
}

func findListener(listeners []model.Listener, id string) *model.Listener {
	for index := range listeners {
		if listeners[index].ID == id {
			return &listeners[index]
		}
	}
	return nil
}

func findBackendPool(pools []model.BackendPool, id string) *model.BackendPool {
	for index := range pools {
		if pools[index].ID == id {
			return &pools[index]
		}
	}
	return nil
}

func findRoutingRule(rules []model.RoutingRule, id string) *model.RoutingRule {
	for index := range rules {
		if rules[index].ID == id {
			return &rules[index]
		}
	}
	return nil
}

func deleteListenerByID(listeners *[]model.Listener, id string) bool {
	for index := range *listeners {
		if (*listeners)[index].ID == id {
			*listeners = append((*listeners)[:index], (*listeners)[index+1:]...)
			return true
		}
	}
	return false
}

func deleteBackendPoolByID(pools *[]model.BackendPool, id string) bool {
	for index := range *pools {
		if (*pools)[index].ID == id {
			*pools = append((*pools)[:index], (*pools)[index+1:]...)
			return true
		}
	}
	return false
}

func deleteRoutingRuleByID(rules *[]model.RoutingRule, id string) bool {
	for index := range *rules {
		if (*rules)[index].ID == id {
			*rules = append((*rules)[:index], (*rules)[index+1:]...)
			return true
		}
	}
	return false
}

func cloneBackendPools(input []model.BackendPool) []model.BackendPool {
	output := append([]model.BackendPool(nil), input...)
	for index := range output {
		output[index].Targets = append([]model.BackendTarget(nil), output[index].Targets...)
	}
	return output
}

func cloneRoutingRules(input []model.RoutingRule) []model.RoutingRule {
	output := append([]model.RoutingRule(nil), input...)
	for index := range output {
		output[index].Headers = cloneStringMap(output[index].Headers)
		security := &output[index].Security
		security.AdditionalDeniedMethods = append([]string(nil), security.AdditionalDeniedMethods...)
		security.AdditionalDeniedPathPrefixes = append([]string(nil), security.AdditionalDeniedPathPrefixes...)
		security.AllowedCIDRs = append([]string(nil), security.AllowedCIDRs...)
		security.BlockedCIDRs = append([]string(nil), security.BlockedCIDRs...)
	}
	return output
}

func cloneStringMap(input map[string]string) map[string]string {
	if input == nil {
		return nil
	}
	output := make(map[string]string, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}
