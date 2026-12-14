package routes

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/aidockerfarm/gateway/internal/model"
)

func TestAppliedSnapshotSurvivesRestartAndConcurrentDraft(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	store := NewStore(path)
	first, err := store.Add(model.RouteConfig{ID: "first", Host: "first.example.com", Enabled: true, Upstreams: []model.UpstreamTarget{{URL: "http://app:8080"}}})
	if err != nil {
		t.Fatal(err)
	}
	restarted := NewStore(path)
	if err := restarted.Load(); err != nil {
		t.Fatal(err)
	}
	if !restarted.Pending() || len(restarted.AppliedSnapshot().Routes) != 0 || len(restarted.List()) != 1 {
		t.Fatal("restart applied an unapproved draft")
	}
	loaded := store.DesiredSnapshot()
	first.Host = "newer.example.com"
	if _, err := store.Replace(first); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkApplied(loaded); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Load(); err != nil {
		t.Fatal(err)
	}
	if !restarted.Pending() || restarted.AppliedSnapshot().Routes[0].Host != "first.example.com" || restarted.List()[0].Host != "newer.example.com" {
		t.Fatal("confirming an older revision lost the newer draft")
	}
	if err := restarted.MarkApplied(restarted.DesiredSnapshot()); err != nil {
		t.Fatal(err)
	}
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if store.Pending() || store.AppliedSnapshot().Routes[0].Host != "newer.example.com" {
		t.Fatal("applied revision was not preserved after restart")
	}
}

func TestMarkAppliedRollsBackOnPersistenceFailure(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "routes.json")
	store := NewStore(path)
	if _, err := store.Add(model.RouteConfig{Host: "first.example.com", Upstreams: []model.UpstreamTarget{{URL: "http://app:8080"}}}); err != nil {
		t.Fatal(err)
	}
	store.path = directory
	if err := store.MarkApplied(store.DesiredSnapshot()); err == nil {
		t.Fatal("expected persistence failure")
	}
	if !store.Pending() || len(store.AppliedSnapshot().Routes) != 0 {
		t.Fatal("failed persistence changed the applied snapshot")
	}
}

func TestAddNormalizesInternalRoute(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "routes.json"))
	route, err := store.Add(model.RouteConfig{
		Host:     "Internal.Localhost",
		Exposure: "internal",
		Upstreams: []model.UpstreamTarget{
			{Name: "svc", URL: "http://svc:8080"},
		},
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if route.Host != "internal.localhost" {
		t.Fatalf("route.Host = %q", route.Host)
	}
	if route.Public || route.Protected {
		t.Fatalf("internal route should not be public or protected: %#v", route)
	}
	if route.Exposure != "internal" {
		t.Fatalf("route.Exposure = %q", route.Exposure)
	}
}

func TestAddRejectsUnknownExposure(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "routes.json"))
	if _, err := store.Add(model.RouteConfig{Host: "app.example.com", Exposure: "privte", Upstreams: []model.UpstreamTarget{{URL: "http://app:8080"}}}); err == nil || !strings.Contains(err.Error(), "exposure") {
		t.Fatalf("Add() error = %v, want exposure validation error", err)
	}
	if len(store.List()) != 0 || len(store.RoutingRules()) != 0 {
		t.Fatalf("rejected exposure was persisted: routes=%#v rules=%#v", store.List(), store.RoutingRules())
	}
	route, err := store.Add(model.RouteConfig{Host: "public.example.com", Upstreams: []model.UpstreamTarget{{URL: "http://app:8080"}}})
	if err != nil || route.Exposure != "public" || !route.Public {
		t.Fatalf("empty exposure route = %#v, err = %v, want public default", route, err)
	}
}

func TestAddRejectsDuplicateHost(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "routes.json"))
	first := model.RouteConfig{Host: "app.localhost", Upstreams: []model.UpstreamTarget{{Name: "one", URL: "http://one:8080"}}}
	if _, err := store.Add(first); err != nil {
		t.Fatalf("first Add() error = %v", err)
	}
	second := model.RouteConfig{Host: "app.localhost", Upstreams: []model.UpstreamTarget{{Name: "two", URL: "http://two:8080"}}}
	if _, err := store.Add(second); err == nil {
		t.Fatal("second Add() error = nil, want duplicate host error")
	}
}

func TestAddRejectsUnsupportedUpstreamScheme(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "routes.json"))
	_, err := store.Add(model.RouteConfig{Host: "app.localhost", Upstreams: []model.UpstreamTarget{{Name: "svc", URL: "tcp://svc:8080"}}})
	if err == nil || !strings.Contains(err.Error(), "must use http or https") {
		t.Fatalf("Add() error = %v, want http or https scheme error", err)
	}
}

func TestAddAllowsLeftMostWildcardHost(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "routes.json"))
	route, err := store.Add(model.RouteConfig{Host: "*.Example.COM.", Upstreams: []model.UpstreamTarget{{URL: "http://default:8080"}}})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if route.Host != "*.example.com" {
		t.Fatalf("Host = %q, want normalized wildcard", route.Host)
	}
}

func TestAddRejectsInvalidHosts(t *testing.T) {
	for _, host := range []string{"api.*.example.com", "https://example.com", "example.com:443", "localhost", "-bad.example.com"} {
		t.Run(host, func(t *testing.T) {
			store := NewStore("")
			if _, err := store.Add(model.RouteConfig{Host: host, Upstreams: []model.UpstreamTarget{{URL: "http://app:8080"}}}); err == nil {
				t.Fatalf("Add(%q) error = nil, want host validation error", host)
			}
		})
	}
}

func TestAddNormalizesUpstreamURL(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "routes.json"))
	route, err := store.Add(model.RouteConfig{Host: "app.localhost", Upstreams: []model.UpstreamTarget{{Name: "svc", URL: " http://svc:8080 "}}})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if got := route.Upstreams[0].URL; got != "http://svc:8080" {
		t.Fatalf("upstream URL = %q, want trimmed URL", got)
	}
}

func TestAddNormalizesRouteSecurity(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "routes.json"))
	route, err := store.Add(model.RouteConfig{
		Host: "app.localhost",
		Security: model.RouteSecurityConfig{
			AdditionalDeniedMethods:      []string{" trace ", "TRACE"},
			AdditionalDeniedPathPrefixes: []string{" /private/ ", "/private"},
			AllowedCIDRs:                 []string{" 10.0.0.0/8 ", "10.0.0.0/8"},
		},
		Upstreams: []model.UpstreamTarget{{URL: "http://app:8080"}},
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if len(route.Security.AdditionalDeniedMethods) != 1 || route.Security.AdditionalDeniedMethods[0] != "TRACE" {
		t.Fatalf("denied methods = %#v", route.Security.AdditionalDeniedMethods)
	}
	if len(route.Security.AdditionalDeniedPathPrefixes) != 1 || route.Security.AdditionalDeniedPathPrefixes[0] != "/private" {
		t.Fatalf("denied paths = %#v", route.Security.AdditionalDeniedPathPrefixes)
	}
	if len(route.Security.AllowedCIDRs) != 1 || route.Security.AllowedCIDRs[0] != "10.0.0.0/8" {
		t.Fatalf("allowed CIDRs = %#v", route.Security.AllowedCIDRs)
	}
}

func TestAddRejectsInvalidRouteSecurity(t *testing.T) {
	tests := []struct {
		name     string
		security model.RouteSecurityConfig
	}{
		{name: "negative body limit", security: model.RouteSecurityConfig{MaxRequestBodyBytes: -1}},
		{name: "invalid method", security: model.RouteSecurityConfig{AdditionalDeniedMethods: []string{"BAD METHOD"}}},
		{name: "invalid path", security: model.RouteSecurityConfig{AdditionalDeniedPathPrefixes: []string{"private/*"}}},
		{name: "invalid CIDR", security: model.RouteSecurityConfig{BlockedCIDRs: []string{"not-a-network"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := NewStore("")
			_, err := store.Add(model.RouteConfig{
				Host: "app.localhost", Security: test.security,
				Upstreams: []model.UpstreamTarget{{URL: "http://app:8080"}},
			})
			if err == nil {
				t.Fatal("Add() error = nil, want security validation error")
			}
		})
	}
}

func TestLoadPreservesDisabledRoute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	data := []byte(`{"routes":[{"id":"disabled","host":"disabled.localhost","enabled":false,"upstreams":[{"name":"svc","url":"http://svc:8080"}]}]}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	store := NewStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	routes := store.List()
	if len(routes) != 1 {
		t.Fatalf("List() length = %d, want 1", len(routes))
	}
	if routes[0].Enabled {
		t.Fatalf("route.Enabled = true, want false")
	}
}

func TestLoadDefaultsMissingEnabledToTrue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	data := []byte(`{"routes":[{"id":"legacy","host":"legacy.localhost","upstreams":[{"name":"svc","url":"http://svc:8080"}]}]}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	store := NewStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	routes := store.List()
	if len(routes) != 1 {
		t.Fatalf("List() length = %d, want 1", len(routes))
	}
	if !routes[0].Enabled {
		t.Fatalf("route.Enabled = false, want true")
	}
}

func TestAddRollsBackWhenSaveFails(t *testing.T) {
	store := NewStore(t.TempDir())
	_, err := store.Add(model.RouteConfig{Host: "app.localhost", Upstreams: []model.UpstreamTarget{{Name: "svc", URL: "http://svc:8080"}}})
	if err == nil {
		t.Fatal("Add() error = nil, want save error")
	}
	if routes := store.List(); len(routes) != 0 {
		t.Fatalf("List() length = %d, want 0", len(routes))
	}
}

func TestSetRuntimeStatusUpdatesLastErrorWithoutPersisting(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "routes.json"))
	route, err := store.Add(model.RouteConfig{Host: "app.localhost", Upstreams: []model.UpstreamTarget{{Name: "svc", URL: "http://svc:8080"}}})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	store.SetRuntimeStatus([]model.RouteHealthStatus{{RouteID: route.ID, Host: route.Host, Healthy: false, Error: "connection refused"}})
	if got := store.List()[0].LastError; got != "connection refused" {
		t.Fatalf("LastError = %q", got)
	}
	store.SetRuntimeStatus([]model.RouteHealthStatus{{RouteID: route.ID, Host: route.Host, Healthy: true}})
	if got := store.List()[0].LastError; got != "" {
		t.Fatalf("LastError after healthy status = %q", got)
	}
}

func TestSaveUsesPrivatePermissionsAndRemovesTemporaryFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "routes.json")
	store := NewStore(path)
	if _, err := store.Add(model.RouteConfig{Host: "app.localhost", Upstreams: []model.UpstreamTarget{{Name: "svc", URL: "http://svc:8080"}}}); err != nil {
		t.Fatalf("Add() error = %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if permission := info.Mode().Perm(); permission != 0o600 {
		t.Fatalf("routes file permission = %o, want 600", permission)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".routes.json.tmp-") {
			t.Fatalf("temporary route file was not removed: %s", entry.Name())
		}
	}
}

func TestAddNormalizesAndValidatesPathPrefix(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "routes.json"))
	route, err := store.Add(model.RouteConfig{
		Host: "app.localhost", PathPrefix: " /api/ ",
		Upstreams: []model.UpstreamTarget{{Name: "svc", URL: "http://svc:8080"}},
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if route.PathPrefix != "/api" {
		t.Fatalf("PathPrefix = %q, want /api", route.PathPrefix)
	}
	if _, err := store.Add(model.RouteConfig{
		Host: "other.localhost", PathPrefix: "api/*",
		Upstreams: []model.UpstreamTarget{{Name: "svc", URL: "http://svc:8080"}},
	}); err == nil {
		t.Fatal("Add() error = nil, want invalid pathPrefix error")
	}
}

func TestReplaceRejectsDuplicateHostAndPath(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "routes.json"))
	first, err := store.Add(model.RouteConfig{Host: "app.localhost", PathPrefix: "/api", Upstreams: []model.UpstreamTarget{{Name: "one", URL: "http://one:8080"}}})
	if err != nil {
		t.Fatalf("first Add() error = %v", err)
	}
	second, err := store.Add(model.RouteConfig{Host: "app.localhost", PathPrefix: "/admin", Upstreams: []model.UpstreamTarget{{Name: "two", URL: "http://two:8080"}}})
	if err != nil {
		t.Fatalf("second Add() error = %v", err)
	}
	second.PathPrefix = first.PathPrefix
	if _, err := store.Replace(second); err == nil {
		t.Fatal("Replace() error = nil, want duplicate host and path error")
	}
}

func rootPathTestResources(prefix string) ResourceSet {
	return ResourceSet{
		Version:      ResourceSetVersion,
		Listeners:    []model.Listener{{ID: "listener", Name: "Root", Hostname: "root.example.test", Port: 80, Protocol: "http"}},
		BackendPools: []model.BackendPool{{ID: "pool", Name: "Root", Targets: []model.BackendTarget{{Address: "127.0.0.1"}}}},
		RoutingRules: []model.RoutingRule{{ID: "root", Name: "Root", ListenerID: "listener", BackendPoolID: "pool", BackendPort: 8080, BackendProtocol: "http", PathPrefix: prefix, Enabled: true}},
	}
}

func TestEquivalentRootPathsCannotCreateOverlappingRules(t *testing.T) {
	for _, prefix := range []string{"", "/", " / "} {
		for _, operation := range []string{"add", "replace", "stage", "replace-resources", "legacy-add", "legacy-replace"} {
			t.Run(prefix+"/"+operation, func(t *testing.T) {
				store := NewStore("")
				if err := store.ReplaceResources(rootPathTestResources(prefix)); err != nil {
					t.Fatal(err)
				}
				if store.List()[0].PathPrefix != "" || store.RoutingRules()[0].PathPrefix != "" {
					t.Fatal("root path was not normalized")
				}
				rule := store.RoutingRules()[0]
				rule.ID, rule.Name, rule.PathPrefix = "second", "Second", "/"
				if operation == "replace" || operation == "legacy-replace" {
					rule.PathPrefix = "/other"
					if _, err := store.AddRoutingRule(rule); err != nil {
						t.Fatal(err)
					}
					rule.PathPrefix = "/"
				}
				before := store.DesiredSnapshot()
				var err error
				switch operation {
				case "add":
					_, err = store.AddRoutingRule(rule)
				case "replace":
					_, err = store.ReplaceRoutingRule(rule)
				case "stage", "replace-resources":
					resources := store.Resources()
					resources.RoutingRules = append(resources.RoutingRules, rule)
					if operation == "stage" {
						err = store.StageResources(resources)
					} else {
						err = store.ReplaceResources(resources)
					}
				case "legacy-add":
					_, err = store.Add(model.RouteConfig{Host: "root.example.test", PathPrefix: "/", Upstreams: []model.UpstreamTarget{{URL: "http://127.0.0.1:8080"}}})
				case "legacy-replace":
					route := store.List()[1]
					route.PathPrefix = "/"
					_, err = store.Replace(route)
				}
				if err == nil || !strings.Contains(err.Error(), "already exists") {
					t.Fatalf("error=%v, want duplicate root path rejection", err)
				}
				if !reflect.DeepEqual(before, store.DesiredSnapshot()) {
					t.Fatal("rejected root path mutation changed desired state")
				}
			})
		}
	}
}

func TestLoadNormalizesRootPathsWithoutDiscardingAmbiguousFiles(t *testing.T) {
	for _, version := range []int{1, 2, 3} {
		for _, duplicate := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/duplicate=%v", version, duplicate), func(t *testing.T) {
				resources := rootPathTestResources("/")
				payload := fileFormat{Version: version, Listeners: resources.Listeners, BackendPools: resources.BackendPools, RoutingRules: resources.RoutingRules}
				if duplicate {
					rule := resources.RoutingRules[0]
					rule.ID, rule.PathPrefix = "duplicate", ""
					payload.RoutingRules = append(payload.RoutingRules, rule)
				}
				if version == 1 {
					payload.Listeners, payload.BackendPools, payload.RoutingRules = nil, nil, nil
					payload.Routes = []model.RouteConfig{{ID: "root", Host: "root.example.test", PathPrefix: "/", Upstreams: []model.UpstreamTarget{{URL: "http://127.0.0.1:8080"}}}}
					if duplicate {
						route := payload.Routes[0]
						route.ID, route.PathPrefix = "duplicate", ""
						payload.Routes = append(payload.Routes, route)
					}
				} else if version == 3 {
					payload.Revision, payload.AppliedRevision, payload.Applied = 1, 1, &resources
				}
				data, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(t.TempDir(), "routes.json")
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				store := NewStore(path)
				err = store.Load()
				if duplicate {
					if err == nil || !strings.Contains(err.Error(), "already exists") {
						t.Fatalf("error=%v, want ambiguous root path rejection", err)
					}
					after, readErr := os.ReadFile(path)
					if readErr != nil || !bytes.Equal(data, after) || len(store.List()) != 0 {
						t.Fatal("rejected legacy file was modified or partially loaded")
					}
				} else if err != nil || store.List()[0].PathPrefix != "" || store.AppliedSnapshot().Routes[0].PathPrefix != "" {
					t.Fatalf("single legacy root path was not preserved and normalized: %v", err)
				}
			})
		}
	}
}

func TestLoadMigratesLegacyRouteIntoRoutingResources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	data := []byte(`{"routes":[{"id":"legacy","host":"app.example.com","pathPrefix":"/api","exposure":"protected","enabled":true,"https":true,"upstreams":[{"name":"app","url":"http://10.0.0.4:8080","healthPath":"/healthz"}]}]}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	store := NewStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	listeners := store.Listeners()
	pools := store.BackendPools()
	rules := store.RoutingRules()
	if len(listeners) != 1 || len(pools) != 1 || len(rules) != 1 {
		t.Fatalf("resources = listeners:%d pools:%d rules:%d, want 1 each", len(listeners), len(pools), len(rules))
	}
	if listeners[0].Hostname != "app.example.com" || listeners[0].Protocol != "https" || listeners[0].Port != 443 {
		t.Fatalf("listener = %#v", listeners[0])
	}
	if len(pools[0].Targets) != 1 || pools[0].Targets[0].Address != "10.0.0.4" {
		t.Fatalf("backend pool = %#v", pools[0])
	}
	if rules[0].BackendPort != 8080 || rules[0].BackendProtocol != "http" || rules[0].HealthPath != "/healthz" {
		t.Fatalf("routing rule = %#v", rules[0])
	}
	compiled := store.List()
	if len(compiled) != 1 || compiled[0].ID != "legacy" || compiled[0].Upstreams[0].URL != "http://10.0.0.4:8080" {
		t.Fatalf("compiled routes = %#v", compiled)
	}
}

func TestBatchMigrationKeepsSharedListenerAndDistinctPoolReferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	data := []byte(`{"routes":[
	  {"id":"site.a","host":"app.example.test","upstreams":[{"url":"http://one:8080"}]},
	  {"id":"site_a","host":"app.example.test","pathPrefix":"/api","upstreams":[{"url":"https://two:9443"}]}
	]}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s := NewStore(path)
		if err := s.Load(); err != nil {
			t.Fatal(err)
		}
		got := s.AppliedSnapshot().Routes
		if len(got) != 2 || got[0].ListenerID != got[1].ListenerID || got[0].BackendPoolID == got[1].BackendPoolID ||
			got[0].Upstreams[0].URL != "http://one:8080" || got[1].Upstreams[0].URL != "https://two:9443" {
			t.Fatal("migration changed endpoint order or upstream references")
		}
	}
}

func TestRoutingResourcesCompilePersistAndProtectReferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	store := NewStore(path)
	listener, err := store.AddListener(model.Listener{Name: "Public HTTPS", Hostname: "app.example.com", Port: 443, Protocol: "https"})
	if err != nil {
		t.Fatalf("AddListener() error = %v", err)
	}
	pool, err := store.AddBackendPool(model.BackendPool{Name: "Application", Targets: []model.BackendTarget{{Address: "10.0.0.4"}, {Address: "app.internal"}}})
	if err != nil {
		t.Fatalf("AddBackendPool() error = %v", err)
	}
	rule, err := store.AddRoutingRule(model.RoutingRule{
		Name: "API", ListenerID: listener.ID, BackendPoolID: pool.ID, BackendPort: 8443,
		BackendProtocol: "https", PathPrefix: "/api", Exposure: "public", Enabled: true,
	})
	if err != nil {
		t.Fatalf("AddRoutingRule() error = %v", err)
	}
	compiled := store.List()
	if len(compiled) != 1 || compiled[0].ListenerPort != 443 || compiled[0].ListenerProtocol != "https" {
		t.Fatalf("compiled route = %#v", compiled)
	}
	if compiled[0].Name != rule.Name || compiled[0].ListenerID != listener.ID || compiled[0].ListenerName != listener.Name || compiled[0].BackendPoolID != pool.ID || compiled[0].BackendPoolName != pool.Name {
		t.Fatalf("compiled route metadata = %#v", compiled[0])
	}
	if len(compiled[0].Upstreams) != 2 || compiled[0].Upstreams[1].URL != "https://app.internal:8443" {
		t.Fatalf("compiled upstreams = %#v", compiled[0].Upstreams)
	}
	if err := store.DeleteListener(listener.ID); err == nil {
		t.Fatal("DeleteListener() error = nil, want reference error")
	}
	if err := store.DeleteBackendPool(pool.ID); err == nil {
		t.Fatal("DeleteBackendPool() error = nil, want reference error")
	}

	reloaded := NewStore(path)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reloaded Load() error = %v", err)
	}
	if len(reloaded.Listeners()) != 1 || len(reloaded.BackendPools()) != 1 || len(reloaded.RoutingRules()) != 1 {
		t.Fatalf("reloaded resources are incomplete")
	}
	if reloaded.RoutingRules()[0].ID != rule.ID || reloaded.List()[0].ID != rule.ID {
		t.Fatalf("reloaded rule id mismatch")
	}
	persisted, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !strings.Contains(string(persisted), `"version": 3`) || strings.Contains(string(persisted), `"routes"`) {
		t.Fatalf("persisted v2 payload = %s", persisted)
	}
}

func TestCompatibilityRouteMigrationFailureRollsBackResources(t *testing.T) {
	store := NewStore("")
	_, err := store.Add(model.RouteConfig{
		ID: "mixed", Host: "mixed.example.com", Enabled: true, Exposure: "public",
		Upstreams: []model.UpstreamTarget{{URL: "http://app:80"}, {URL: "https://app:443"}},
	})
	if err == nil {
		t.Fatal("Add() error = nil, want mixed-scheme migration error")
	}
	if len(store.Listeners()) != 0 || len(store.BackendPools()) != 0 || len(store.RoutingRules()) != 0 || len(store.List()) != 0 {
		t.Fatalf("failed migration left resources: listeners=%#v pools=%#v rules=%#v routes=%#v", store.Listeners(), store.BackendPools(), store.RoutingRules(), store.List())
	}
}

func TestReplaceResourcesValidatesBeforeAtomicPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	store := NewStore(path)
	listener, err := store.AddListener(model.Listener{Name: "Current", Hostname: "current.example.com", Port: 443, Protocol: "https"})
	if err != nil {
		t.Fatalf("AddListener() error = %v", err)
	}
	pool, err := store.AddBackendPool(model.BackendPool{Name: "Current", Targets: []model.BackendTarget{{Address: "10.0.0.4"}}})
	if err != nil {
		t.Fatalf("AddBackendPool() error = %v", err)
	}
	if _, err := store.AddRoutingRule(model.RoutingRule{Name: "Current", ListenerID: listener.ID, BackendPoolID: pool.ID, BackendPort: 8080, BackendProtocol: "http", Exposure: "public", Enabled: true}); err != nil {
		t.Fatalf("AddRoutingRule() error = %v", err)
	}

	invalid := ResourceSet{
		Version:   ResourceSetVersion,
		Listeners: []model.Listener{{ID: "listener-imported", Name: "Imported", Hostname: "imported.example.com", Port: 443, Protocol: "https"}},
		RoutingRules: []model.RoutingRule{{
			ID: "rule-imported", Name: "Imported", ListenerID: "listener-imported", BackendPoolID: "missing", BackendPort: 8080, BackendProtocol: "http", Exposure: "public", Enabled: true,
		}},
	}
	if err := store.ReplaceResources(invalid); err == nil {
		t.Fatal("ReplaceResources() error = nil, want missing backend pool error")
	}
	if got := store.List(); len(got) != 1 || got[0].Host != "current.example.com" {
		t.Fatalf("failed replacement changed routes = %#v", got)
	}

	valid := ResourceSet{
		Version:      ResourceSetVersion,
		Listeners:    invalid.Listeners,
		BackendPools: []model.BackendPool{{ID: "pool-imported", Name: "Imported", Targets: []model.BackendTarget{{Address: "10.0.0.8"}}}},
		RoutingRules: []model.RoutingRule{{
			ID: "rule-imported", Name: "Imported", ListenerID: "listener-imported", BackendPoolID: "pool-imported", BackendPort: 9090, BackendProtocol: "http", Exposure: "public", Enabled: true, LastError: "stale runtime error",
		}},
	}
	if err := store.ReplaceResources(valid); err != nil {
		t.Fatalf("ReplaceResources() error = %v", err)
	}
	if got := store.List(); len(got) != 1 || got[0].Host != "imported.example.com" || got[0].LastError != "" {
		t.Fatalf("replacement routes = %#v", got)
	}
	reloaded := NewStore(path)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reloaded Load() error = %v", err)
	}
	if got := reloaded.List(); len(got) != 1 || got[0].Host != "imported.example.com" {
		t.Fatalf("persisted replacement routes = %#v", got)
	}
}

func TestStageResourcesWaitsForExplicitPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	store := NewStore(path)
	listener, err := store.AddListener(model.Listener{Name: "Current", Hostname: "current.example.com", Port: 443, Protocol: "https"})
	if err != nil {
		t.Fatalf("AddListener() error = %v", err)
	}
	pool, err := store.AddBackendPool(model.BackendPool{Name: "Current", Targets: []model.BackendTarget{{Address: "10.0.0.4"}}})
	if err != nil {
		t.Fatalf("AddBackendPool() error = %v", err)
	}
	if _, err := store.AddRoutingRule(model.RoutingRule{Name: "Current", ListenerID: listener.ID, BackendPoolID: pool.ID, BackendPort: 8080, BackendProtocol: "http", Exposure: "public", Enabled: true}); err != nil {
		t.Fatalf("AddRoutingRule() error = %v", err)
	}
	staged := ResourceSet{
		Version:      ResourceSetVersion,
		Listeners:    []model.Listener{{ID: "listener-staged", Name: "Staged", Hostname: "staged.example.com", Port: 443, Protocol: "https"}},
		BackendPools: []model.BackendPool{{ID: "pool-staged", Name: "Staged", Targets: []model.BackendTarget{{Address: "10.0.0.8"}}}},
		RoutingRules: []model.RoutingRule{{ID: "rule-staged", Name: "Staged", ListenerID: "listener-staged", BackendPoolID: "pool-staged", BackendPort: 9090, BackendProtocol: "http", Exposure: "public", Enabled: true}},
	}
	if err := store.StageResources(staged); err != nil {
		t.Fatalf("StageResources() error = %v", err)
	}
	if got := store.List(); len(got) != 1 || got[0].Host != "staged.example.com" {
		t.Fatalf("in-memory staged routes = %#v", got)
	}

	beforeApply := NewStore(path)
	if err := beforeApply.Load(); err != nil {
		t.Fatalf("before-apply Load() error = %v", err)
	}
	if got := beforeApply.List(); len(got) != 1 || got[0].Host != "current.example.com" {
		t.Fatalf("routes persisted before Apply = %#v", got)
	}
	if err := store.MarkApplied(store.DesiredSnapshot()); err != nil {
		t.Fatalf("MarkApplied() error = %v", err)
	}
	afterApply := NewStore(path)
	if err := afterApply.Load(); err != nil {
		t.Fatalf("after-apply Load() error = %v", err)
	}
	if got := afterApply.AppliedSnapshot().Routes; afterApply.Pending() || len(got) != 1 || got[0].Host != "staged.example.com" {
		t.Fatalf("routes persisted after Apply = %#v", got)
	}
}

func TestNextIDIsUniqueUnderConcurrency(t *testing.T) {
	const count = 2000
	ids := make(chan string, count)
	var group sync.WaitGroup
	for range count {
		group.Go(func() { ids <- nextID("route") })
	}
	group.Wait()
	close(ids)
	seen := make(map[string]struct{}, count)
	for id := range ids {
		if _, duplicate := seen[id]; duplicate {
			t.Fatalf("nextID returned duplicate %q", id)
		}
		seen[id] = struct{}{}
	}
}
