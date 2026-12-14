package routes

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/aidockerfarm/gateway/internal/model"
	"github.com/aidockerfarm/gateway/internal/persistence"
)

type fileFormat struct {
	Version          int                 `json:"version,omitempty"`
	Revision         uint64              `json:"revision,omitempty"`
	AppliedRevision  uint64              `json:"appliedRevision,omitempty"`
	Applied          *ResourceSet        `json:"applied,omitempty"`
	PreviousRevision uint64              `json:"previousRevision,omitempty"`
	Previous         *ResourceSet        `json:"previous,omitempty"`
	Listeners        []model.Listener    `json:"listeners,omitempty"`
	BackendPools     []model.BackendPool `json:"backendPools,omitempty"`
	RoutingRules     []model.RoutingRule `json:"routingRules,omitempty"`
	Routes           []model.RouteConfig `json:"routes,omitempty"`
}

type Store struct {
	path         string
	mu           sync.RWMutex
	staged       bool
	revision     uint64
	applied      Snapshot
	previous     *Snapshot
	listeners    []model.Listener
	backendPools []model.BackendPool
	routingRules []model.RoutingRule
	routes       []model.RouteConfig
}

func NewStore(path string) *Store {
	return &Store{path: path, applied: Snapshot{Resources: ResourceSet{Version: ResourceSetVersion}}}
}

type Snapshot struct {
	Resources ResourceSet
	Routes    []model.RouteConfig
	Revision  uint64
}

func (s *Store) DesiredSnapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.desiredSnapshotLocked()
}

func (s *Store) desiredSnapshotLocked() Snapshot {
	return cloneSnapshot(Snapshot{
		Resources: ResourceSet{Version: ResourceSetVersion, Listeners: s.listeners, BackendPools: s.backendPools, RoutingRules: s.routingRules},
		Routes:    s.routes, Revision: s.revision,
	})
}

func (s *Store) AppliedSnapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneSnapshot(s.applied)
}

// Versions returns one consistent view; callers may render or compare it after
// releasing the store lock without observing half of a commit.
func (s *Store) Versions() (desired, applied Snapshot, previous *Snapshot) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.previous != nil {
		copy := cloneSnapshot(*s.previous)
		previous = &copy
	}
	return s.desiredSnapshotLocked(), cloneSnapshot(s.applied), previous
}

func (s *Store) Pending() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.revision != s.applied.Revision
}

func (s *Store) Staged() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.staged
}

func (s *Store) MarkApplied(snapshot Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if snapshot.Revision > s.revision || snapshot.Revision < s.applied.Revision {
		return fmt.Errorf("applied routing revision is stale or invalid")
	}
	previous := s.applied
	history := s.previous
	if snapshot.Revision != previous.Revision && len(Changes(previous.Resources, snapshot.Resources)) != 0 {
		s.previous = &previous
	}
	s.applied = cloneSnapshot(snapshot)
	if err := s.saveLocked(); err != nil {
		s.applied = previous
		s.previous = history
		return err
	}
	s.staged = false
	return nil
}

func (s *Store) setDesiredLocked(snapshot Snapshot) {
	copy := cloneSnapshot(snapshot)
	s.listeners, s.backendPools, s.routingRules = copy.Resources.Listeners, copy.Resources.BackendPools, copy.Resources.RoutingRules
	s.routes, s.revision, s.staged = copy.Routes, copy.Revision, false
}

// Discard restores the pre-import desired state in memory (its disk copy was
// never replaced), or drops an ordinary persisted draft back to applied.
func (s *Store) Discard(revision uint64, preImport *Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revision != revision || s.staged != (preImport != nil) {
		return fmt.Errorf("routing draft has changed")
	}
	if preImport != nil {
		s.setDesiredLocked(*preImport)
		return nil
	}
	before := s.snapshotLocked()
	s.setDesiredLocked(s.applied)
	if err := s.saveLocked(); err != nil {
		s.restoreLocked(before)
		return err
	}
	return nil
}

func (s *Store) CommitRollback(target Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.staged || s.previous == nil || s.revision != s.applied.Revision || target.Revision != s.revision+1 {
		return fmt.Errorf("rollback point changed or a routing draft exists")
	}
	before := s.snapshotLocked()
	s.setDesiredLocked(target)
	s.previous = &before.applied
	s.applied = cloneSnapshot(target)
	if err := s.saveLocked(); err != nil {
		s.restoreLocked(before)
		return err
	}
	return nil
}

func cloneSnapshot(snapshot Snapshot) Snapshot {
	snapshot.Resources.Listeners = append([]model.Listener(nil), snapshot.Resources.Listeners...)
	snapshot.Resources.BackendPools = cloneBackendPools(snapshot.Resources.BackendPools)
	snapshot.Resources.RoutingRules = cloneRoutingRules(snapshot.Resources.RoutingRules)
	snapshot.Routes = cloneRoutes(snapshot.Routes)
	return snapshot
}

func cloneRoutes(input []model.RouteConfig) []model.RouteConfig {
	output := append([]model.RouteConfig(nil), input...)
	for index := range output {
		output[index].Upstreams = append([]model.UpstreamTarget(nil), output[index].Upstreams...)
		output[index].Headers = cloneStringMap(output[index].Headers)
		security := &output[index].Security
		security.AdditionalDeniedMethods = append([]string(nil), security.AdditionalDeniedMethods...)
		security.AdditionalDeniedPathPrefixes = append([]string(nil), security.AdditionalDeniedPathPrefixes...)
		security.AllowedCIDRs = append([]string(nil), security.AllowedCIDRs...)
		security.BlockedCIDRs = append([]string(nil), security.BlockedCIDRs...)
	}
	return output
}

func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path == "" {
		return nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var payload fileFormat
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	if payload.Version > 3 {
		return fmt.Errorf("routes file version %d is not supported", payload.Version)
	}
	snapshot := s.snapshotLocked()
	s.listeners = nil
	s.backendPools = nil
	s.routingRules = nil
	s.routes = nil
	migrated := false
	if payload.Version >= 2 || len(payload.Listeners) > 0 || len(payload.BackendPools) > 0 || len(payload.RoutingRules) > 0 {
		s.listeners = payload.Listeners
		s.backendPools = payload.BackendPools
		s.routingRules = payload.RoutingRules
		if err := s.normalizeResourcesLocked(); err != nil {
			s.restoreLocked(snapshot)
			return err
		}
	} else {
		migrated = true
		for _, route := range payload.Routes {
			if err := prepareCompatibilityRoute(&route); err != nil {
				s.restoreLocked(snapshot)
				return fmt.Errorf("migrate route %q: %w", route.ID, err)
			}
			if err := s.appendCompatibilityResourcesLocked(route); err != nil {
				s.restoreLocked(snapshot)
				return fmt.Errorf("migrate route %q: %w", route.ID, err)
			}
		}
	}
	if err := s.rebuildRoutesLocked(); err != nil {
		s.restoreLocked(snapshot)
		return err
	}
	s.revision = payload.Revision
	s.staged = false
	s.previous = nil
	if payload.Version < 3 {
		s.revision = 1
		s.applied = s.desiredSnapshotLocked()
		migrated = true
	} else {
		if payload.Applied == nil || payload.AppliedRevision > payload.Revision {
			s.restoreLocked(snapshot)
			return fmt.Errorf("invalid applied routing snapshot")
		}
		appliedStore := NewStore("")
		if err := appliedStore.ReplaceResources(*payload.Applied); err != nil {
			s.restoreLocked(snapshot)
			return fmt.Errorf("invalid applied routing resources: %w", err)
		}
		s.applied = appliedStore.DesiredSnapshot()
		s.applied.Revision = payload.AppliedRevision
		if payload.Previous != nil {
			old := NewStore("")
			if payload.PreviousRevision >= payload.AppliedRevision {
				s.restoreLocked(snapshot)
				return fmt.Errorf("invalid previous routing revision")
			}
			if err := old.ReplaceResources(*payload.Previous); err != nil {
				s.restoreLocked(snapshot)
				return fmt.Errorf("invalid previous routing resources: %w", err)
			}
			history := old.DesiredSnapshot()
			history.Revision = payload.PreviousRevision
			s.previous = &history
		}
	}
	if migrated {
		if err := s.saveLocked(); err != nil {
			s.restoreLocked(snapshot)
			return fmt.Errorf("save migrated routes: %w", err)
		}
	}
	return nil
}

func (s *Store) List() []model.RouteConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneRoutes(s.routes)
}

func (s *Store) SetRuntimeStatus(statuses []model.RouteHealthStatus) {
	if len(statuses) == 0 {
		return
	}
	byID := make(map[string]model.RouteHealthStatus, len(statuses))
	for _, status := range statuses {
		byID[status.RouteID] = status
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for index := range s.routes {
		status, ok := byID[s.routes[index].ID]
		if !ok {
			continue
		}
		if status.Healthy {
			s.routes[index].LastError = ""
		} else {
			s.routes[index].LastError = status.Error
		}
	}
	for index := range s.routingRules {
		status, ok := byID[s.routingRules[index].ID]
		if !ok {
			continue
		}
		if status.Healthy {
			s.routingRules[index].LastError = ""
		} else {
			s.routingRules[index].LastError = status.Error
		}
	}
}

func (s *Store) Add(route model.RouteConfig) (model.RouteConfig, error) {
	return s.saveCompatibilityRoute(route, false)
}

func (s *Store) Replace(route model.RouteConfig) (model.RouteConfig, error) {
	return s.saveCompatibilityRoute(route, true)
}

func (s *Store) Delete(id string) error {
	return s.deleteCompatibilityRoute(id)
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	payload := fileFormat{
		Version:         3,
		Revision:        s.revision,
		AppliedRevision: s.applied.Revision,
		Applied:         &s.applied.Resources,
		Listeners:       s.listeners,
		BackendPools:    s.backendPools,
		RoutingRules:    s.routingRules,
	}
	if s.previous != nil {
		payload.Previous, payload.PreviousRevision = &s.previous.Resources, s.previous.Revision
	}
	return persistence.WriteJSON(s.path, payload, 0o755)
}

func (s *Store) PersistStaged() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.staged {
		return nil
	}
	if err := s.saveLocked(); err != nil {
		return err
	}
	s.staged = false
	return nil
}

func validate(route model.RouteConfig) error {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(route.Host)), ".")
	if host == "" {
		return fmt.Errorf("host is required")
	}
	if err := validateRouteHost(host); err != nil {
		return err
	}
	if err := validateExposure(route.Exposure); err != nil {
		return err
	}
	if len(route.Upstreams) == 0 {
		return fmt.Errorf("at least one upstream is required")
	}
	pathPrefix := strings.TrimSpace(route.PathPrefix)
	if pathPrefix != "" {
		if !strings.HasPrefix(pathPrefix, "/") {
			return fmt.Errorf("pathPrefix must start with /")
		}
		if strings.Contains(pathPrefix, "*") {
			return fmt.Errorf("pathPrefix must not contain wildcards")
		}
	}
	for _, upstream := range route.Upstreams {
		rawURL := strings.TrimSpace(upstream.URL)
		parsed, err := url.Parse(rawURL)
		if err != nil || parsed.Host == "" || parsed.Scheme == "" {
			return fmt.Errorf("upstream url %q must include scheme and host", upstream.URL)
		}
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https":
		default:
			return fmt.Errorf("upstream url %q must use http or https", upstream.URL)
		}
	}
	if err := validateRouteSecurity(route.Security); err != nil {
		return err
	}
	return nil
}

// An empty exposure keeps the historical public default; any other unknown
// value is rejected so a typo cannot silently publish a route.
func validateExposure(exposure string) error {
	switch strings.ToLower(strings.TrimSpace(exposure)) {
	case "", "public", "internal", "protected":
		return nil
	default:
		return fmt.Errorf("exposure %q must be public, internal, or protected", strings.TrimSpace(exposure))
	}
}

func validateRouteSecurity(security model.RouteSecurityConfig) error {
	if security.MaxRequestBodyBytes < 0 {
		return fmt.Errorf("security.maxRequestBodyBytes must not be negative")
	}
	for _, method := range security.AdditionalDeniedMethods {
		if !validHTTPToken(strings.ToUpper(strings.TrimSpace(method))) {
			return fmt.Errorf("security.additionalDeniedMethods contains invalid HTTP method %q", method)
		}
	}
	for _, prefix := range security.AdditionalDeniedPathPrefixes {
		prefix = strings.TrimSpace(prefix)
		if !strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "*") {
			return fmt.Errorf("security.additionalDeniedPathPrefixes entry %q must start with / and must not contain wildcards", prefix)
		}
	}
	if err := validateIPRanges("security.allowedCidrs", security.AllowedCIDRs); err != nil {
		return err
	}
	return validateIPRanges("security.blockedCidrs", security.BlockedCIDRs)
}

func validHTTPToken(value string) bool {
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' {
			continue
		}
		switch character {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func validateIPRanges(field string, ranges []string) error {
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

// ValidateHost reports whether host is a fully qualified DNS name with at most
// one left-most wildcard label.
func ValidateHost(host string) error {
	return validateRouteHost(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), "."))
}

func validateRouteHost(host string) error {
	name := host
	if strings.HasPrefix(host, "*.") {
		name = strings.TrimPrefix(host, "*.")
	}
	if strings.Contains(name, "*") || strings.ContainsAny(name, "/:") || len(name) > 253 {
		return fmt.Errorf("host %q must be a DNS name with at most one left-most wildcard", host)
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return fmt.Errorf("host %q must be a fully qualified DNS name", host)
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("host %q is not a valid DNS name", host)
		}
		for _, character := range label {
			if character < 'a' || character > 'z' {
				if character < '0' || character > '9' {
					if character != '-' {
						return fmt.Errorf("host %q is not a valid DNS name", host)
					}
				}
			}
		}
	}
	return nil
}

func normalize(route *model.RouteConfig) {
	route.Host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(route.Host)), ".")
	route.PathPrefix = normalizePathPrefix(route.PathPrefix)
	for index := range route.Upstreams {
		route.Upstreams[index].URL = strings.TrimSpace(route.Upstreams[index].URL)
	}
	route.Security.AdditionalDeniedMethods = normalizeMethods(route.Security.AdditionalDeniedMethods)
	route.Security.AdditionalDeniedPathPrefixes = normalizePathPrefixes(route.Security.AdditionalDeniedPathPrefixes)
	route.Security.AllowedCIDRs = normalizeStrings(route.Security.AllowedCIDRs)
	route.Security.BlockedCIDRs = normalizeStrings(route.Security.BlockedCIDRs)
	route.Exposure = strings.ToLower(strings.TrimSpace(route.Exposure))
	if route.Source == "" {
		route.Source = "explicit"
	}
	if route.Exposure == "" {
		if route.Public || route.Source == "explicit" {
			route.Exposure = "public"
		} else {
			route.Exposure = "internal"
		}
	}
	switch route.Exposure {
	case "internal":
		route.Public = false
		route.Protected = false
	case "protected":
		route.Public = true
		route.Protected = true
	case "public":
		route.Public = true
		route.Protected = false
	default:
		// Unknown values fail closed; validate rejects them.
		route.Public = false
		route.Protected = false
	}
}

func normalizeMethods(methods []string) []string {
	output := normalizeStrings(methods)
	for index := range output {
		output[index] = strings.ToUpper(output[index])
	}
	return uniqueStrings(output)
}

func normalizePathPrefixes(prefixes []string) []string {
	output := normalizeStrings(prefixes)
	for index := range output {
		if output[index] != "/" {
			output[index] = strings.TrimRight(output[index], "/")
		}
	}
	return uniqueStrings(output)
}

func normalizeStrings(values []string) []string {
	output := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			output = append(output, value)
		}
	}
	return uniqueStrings(output)
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	output := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		output = append(output, value)
	}
	return output
}

func sourceOr(value string, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}
