package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	gatewayazure "github.com/aidockerfarm/gateway/internal/azure"
	"github.com/aidockerfarm/gateway/internal/caddy"
	"github.com/aidockerfarm/gateway/internal/certificate"
	appconfig "github.com/aidockerfarm/gateway/internal/config"
	"github.com/aidockerfarm/gateway/internal/logs"
	"github.com/aidockerfarm/gateway/internal/model"
	"github.com/aidockerfarm/gateway/internal/reconcile"
	"github.com/aidockerfarm/gateway/internal/routes"
)

type testCertificateStore struct {
	certificate model.CertificateConfig
	err         error
}

type testCertificateInspector struct {
	ratio    float64
	snapshot certificate.Snapshot
	err      error
	archived bool
}

func (i *testCertificateInspector) Archive(_ context.Context, id, fingerprint string, data []byte) (certificate.ArchiveResult, error) {
	i.archived = true
	return certificate.ArchiveResult{ID: id, Directory: "/fixture/archive"}, i.err
}

func (i *testCertificateInspector) Inspect(ratio float64) (certificate.Snapshot, error) {
	i.ratio = ratio
	return i.snapshot, i.err
}

type testSettingsStore struct {
	settings appconfig.Settings
	found    bool
}

type testAzurePermissionChecker struct {
	config model.AzureConfig
	result gatewayazure.PermissionCheckResult
	err    error
}

func (c *testAzurePermissionChecker) Check(_ context.Context, config model.AzureConfig) (gatewayazure.PermissionCheckResult, error) {
	c.config = config
	return c.result, c.err
}

func (s *testSettingsStore) Backup() (func() error, error) {
	previous := *s
	return func() error { *s = previous; return nil }, nil
}

func (s *testCertificateStore) Backup() (func() error, error) {
	previous := *s
	return func() error { *s = previous; return nil }, nil
}

func (s *testSettingsStore) Load() (appconfig.Settings, bool, error) {
	return s.settings, s.found, nil
}

func (s *testSettingsStore) Save(settings appconfig.Settings) error {
	s.settings = settings
	s.found = true
	return nil
}

type testDiscoverer struct {
	containers []model.ContainerService
	routes     []model.RouteConfig
}

func (d *testDiscoverer) Discover(context.Context) ([]model.ContainerService, []model.RouteConfig, error) {
	return d.containers, d.routes, nil
}

func (s *testCertificateStore) Save(certificate model.CertificateConfig) error {
	if s.err != nil {
		return s.err
	}
	s.certificate = certificate
	return nil
}

type testCertificateReconciler struct {
	certificate        model.CertificateConfig
	config             model.AppConfig
	syncCalls          int
	preservedSyncCalls int
	routingPending     bool
	runtimeConfig      []byte
}

func (r *testCertificateReconciler) WithRuntimeConfig(_ context.Context, check func([]byte) error) error {
	if r.runtimeConfig == nil {
		return errors.New("active configuration unavailable")
	}
	return check(r.runtimeConfig)
}

func TestCertificateUsageUsesRuntimeNotSavedPolicy(t *testing.T) {
	inspector := &testCertificateInspector{snapshot: certificate.Snapshot{StorageDirectory: "/fixture", Certificates: []certificate.Status{{Subjects: []string{"app.example.com"}, Usage: "unknown"}}}}
	config := settingsTestConfig()
	config.Gateway.Certificate.Subjects = []string{"app.example.com"}
	reconciler := &testCertificateReconciler{runtimeConfig: []byte(`{"storage":{"module":"file_system","root":"/fixture"},"apps":{"tls":{"certificates":{"automate":["*.example.com"]}}}}`)}
	server := NewServer(Options{Config: config, CertificateInspector: inspector, Reconciler: reconciler})
	for _, known := range []bool{true, false} {
		if !known {
			reconciler.runtimeConfig = nil
			inspector.snapshot.Certificates[0].Usage = "unknown"
			inspector.snapshot.Certificates[0].CanArchive = false
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/certificate", "", "old-token-0123456789abcdefghijklmnopqr"))
		var payload struct{ Runtime certificate.Snapshot }
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Runtime.PolicyKnown != known {
			t.Fatalf("runtime known=%v: %s", known, response.Body)
		}
		want := "unknown"
		if known {
			want = "covered"
		}
		if payload.Runtime.Certificates[0].Usage != want {
			t.Fatalf("classification used saved policy: %s", response.Body)
		}
	}
}

func TestCertificateArchiveAPIGuards(t *testing.T) {
	for _, mode := range []string{"success", "unauthorized", "unconfirmed", "trailing", "unknown-runtime", "import-pending"} {
		t.Run(mode, func(t *testing.T) {
			inspector := &testCertificateInspector{}
			reconciler := &testCertificateReconciler{runtimeConfig: []byte(`{}`)}
			server := NewServer(Options{Config: settingsTestConfig(), CertificateInspector: inspector, Reconciler: reconciler})
			body := `{"id":"` + strings.Repeat("a", 64) + `","fingerprintSha256":"` + strings.Repeat("b", 64) + `","confirm":true}`
			token := "old-token-0123456789abcdefghijklmnopqr"
			want := http.StatusOK
			switch mode {
			case "unauthorized":
				token = "invalid"
				want = http.StatusUnauthorized
			case "unconfirmed":
				body = strings.Replace(body, "true", "false", 1)
				want = http.StatusBadRequest
			case "trailing":
				body += "{}"
				want = http.StatusBadRequest
			case "unknown-runtime":
				reconciler.runtimeConfig = nil
				want = http.StatusConflict
			case "import-pending":
				server.configurationDraft = &configurationImportDraft{}
				want = http.StatusConflict
			}
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/certificate/archive", body, token))
			if response.Code != want || inspector.archived != (mode == "success") {
				t.Fatalf("status=%d archived=%v body=%s", response.Code, inspector.archived, response.Body)
			}
		})
	}
}

func (r *testCertificateReconciler) SyncSnapshot(_ context.Context, _ *model.AppConfig, snapshot routes.Snapshot, commit func(routes.Snapshot) error) model.ReconcileResult {
	r.syncCalls++
	if err := commit(snapshot); err != nil {
		return model.ReconcileResult{Error: "persist applied configuration: " + err.Error()}
	}
	return model.ReconcileResult{CaddyLoaded: true, Committed: true}
}

func (r *testCertificateReconciler) SyncWithoutPendingRoutingChanges(context.Context) model.ReconcileResult {
	r.preservedSyncCalls++
	return model.ReconcileResult{CaddyLoaded: true}
}

func (r *testCertificateReconciler) SyncConfigWithCommit(_ context.Context, cfg model.AppConfig, commit func() error) model.ReconcileResult {
	r.preservedSyncCalls++
	if err := commit(); err != nil {
		return model.ReconcileResult{Error: err.Error()}
	}
	r.config = cfg
	r.certificate = cfg.Gateway.Certificate
	return model.ReconcileResult{CaddyLoaded: true}
}

func (r *testCertificateReconciler) Last() model.ReconcileResult {
	return model.ReconcileResult{}
}

func (r *testCertificateReconciler) UpdateCertificate(certificate model.CertificateConfig) {
	r.certificate = certificate
}

func (r *testCertificateReconciler) UpdateConfig(config model.AppConfig) {
	r.config = config
}

func (r *testCertificateReconciler) MarkRoutingChangesPending() {
	r.routingPending = true
}

func (r *testCertificateReconciler) ClearRoutingChangesPending() {
	r.routingPending = false
}

func (r *testCertificateReconciler) RoutingChangesPending() bool {
	return r.routingPending
}

type testRuntimeStatus struct {
	ready bool
	err   error
}

func (s *testRuntimeStatus) Ready() bool {
	return s.ready
}

func (s *testRuntimeStatus) LastError() error {
	return s.err
}

func TestHealthEndpointsReflectRuntimeReadiness(t *testing.T) {
	runtime := &testRuntimeStatus{err: errors.New("caddy exited")}
	handler := NewServer(Options{Config: model.AppConfig{Profile: model.ProfileVM}, Runtime: runtime}).Handler()

	assertStatus := func(path string, want int) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("GET %s status = %d, want %d; body = %s", path, response.Code, want, response.Body.String())
		}
	}

	assertStatus("/livez", http.StatusOK)
	assertStatus("/readyz", http.StatusServiceUnavailable)
	assertStatus("/healthz", http.StatusServiceUnavailable)

	runtime.ready = true
	runtime.err = nil
	assertStatus("/readyz", http.StatusOK)
}

func TestLogsEndpointReturnsNewestRuntimeEntries(t *testing.T) {
	store := logs.NewStore(10)
	store.Add(logs.Entry{Source: "gateway/reconcile", Level: "warn", Message: "first"})
	store.Add(logs.Entry{Source: "caddy/tls", Level: "error", Message: "second"})
	handler := NewServer(Options{RuntimeLogs: store}).Handler()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/logs?limit=1", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET /api/logs status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"source":"caddy/tls"`) || strings.Contains(response.Body.String(), `"message":"first"`) {
		t.Fatalf("GET /api/logs body = %s", response.Body.String())
	}
}

func TestConfigurationBundleExportUsesDatedFilenameAndExcludesSecrets(t *testing.T) {
	config := settingsTestConfig()
	config.Gateway.Certificate = model.CertificateConfig{
		Issuer:   "letsencrypt",
		Subjects: []string{"export.example.com"},
		DNSChallenge: model.DNSChallengeConfig{Azure: model.AzureDNSChallengeConfig{
			ClientSecret: "certificate-secret",
		}},
	}
	settings := appconfig.SettingsFromConfig(config)
	settings.Auth.AdditionalHeaderName = "X-Proxy-Token"
	settings.Auth.AdditionalHeaderValue = "protected-route-secret"
	store := routes.NewStore("")
	if err := store.ReplaceResources(configurationTestResources("export.example.com", "10.0.0.4")); err != nil {
		t.Fatalf("ReplaceResources() error = %v", err)
	}
	handler := NewServer(Options{
		Config:        config,
		Store:         store,
		Reconciler:    &testCertificateReconciler{},
		SettingsStore: &testSettingsStore{settings: settings, found: true},
	}).Handler()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/settings/configuration", "", "old-token-0123456789abcdefghijklmnopqr"))
	if response.Code != http.StatusOK {
		t.Fatalf("GET configuration bundle status = %d, body = %s", response.Code, response.Body.String())
	}
	disposition := response.Header().Get("Content-Disposition")
	if !strings.HasPrefix(disposition, `attachment; filename="caddyproxy_config_`) || !strings.HasSuffix(disposition, `.zip"`) {
		t.Fatalf("Content-Disposition = %q", disposition)
	}
	bundle, err := appconfig.ParseConfigurationBundle(response.Body.Bytes())
	if err != nil {
		t.Fatalf("ParseConfigurationBundle() error = %v", err)
	}
	if len(bundle.Routes.RoutingRules) != 1 || bundle.Routes.Listeners[0].Hostname != "export.example.com" {
		t.Fatalf("exported routes = %#v", bundle.Routes)
	}
	if bundle.Settings.Auth.AdminToken != "" || bundle.Settings.Auth.AdditionalHeaderValue != "" || bundle.CertificatePolicy.DNSChallenge.Azure.ClientSecret != "" {
		t.Fatalf("exported bundle contains secrets: settings=%#v certificate=%#v", bundle.Settings.Auth, bundle.CertificatePolicy.DNSChallenge.Azure)
	}
}

func TestConfigurationBundleImportPersistsOnlyAfterManualApply(t *testing.T) {
	config := settingsTestConfig()
	config.Gateway.Certificate = model.CertificateConfig{
		Issuer: "letsencrypt",
		DNSChallenge: model.DNSChallengeConfig{Azure: model.AzureDNSChallengeConfig{
			ClientSecret: "target-certificate-secret",
		}},
	}
	path := filepath.Join(t.TempDir(), "routes.json")
	store := routes.NewStore(path)
	if err := store.ReplaceResources(configurationTestResources("current.example.com", "10.0.0.4")); err != nil {
		t.Fatalf("ReplaceResources() error = %v", err)
	}
	currentSettings := appconfig.SettingsFromConfig(config)
	settingsStore := &testSettingsStore{settings: currentSettings, found: true}
	certificateStore := &testCertificateStore{certificate: config.Gateway.Certificate}
	reconciler := &testCertificateReconciler{}
	handler := NewServer(Options{
		Config:           config,
		Store:            store,
		Reconciler:       reconciler,
		SettingsStore:    settingsStore,
		CertificateStore: certificateStore,
	}).Handler()

	importedSettings := currentSettings
	importedSettings.Auth.Required = false
	importedSettings.Security.MaxRequestBodyBytes = 3 * 1024 * 1024
	importedCertificate := model.CertificateConfig{Issuer: "letsencrypt", Email: "imported@example.com", Subjects: []string{"imported.example.com"}}
	data, err := appconfig.ExportConfigurationBundle(
		configurationTestResources("imported.example.com", "10.0.0.8"),
		importedSettings,
		importedCertificate,
		time.Date(2026, time.July, 17, 9, 0, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("ExportConfigurationBundle() error = %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/settings/configuration", bytes.NewReader(data))
	request.Header.Set("Authorization", "Bearer old-token-0123456789abcdefghijklmnopqr")
	request.Header.Set("Content-Type", "application/zip")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"pendingApply":true`) {
		t.Fatalf("POST configuration bundle status = %d, body = %s", response.Code, response.Body.String())
	}
	if reconciler.syncCalls != 0 || !reconciler.routingPending {
		t.Fatalf("import syncCalls = %d, pending = %t", reconciler.syncCalls, reconciler.routingPending)
	}
	if got := store.List(); len(got) != 1 || got[0].Host != "imported.example.com" {
		t.Fatalf("staged routes = %#v", got)
	}
	beforeApply := routes.NewStore(path)
	if err := beforeApply.Load(); err != nil {
		t.Fatalf("before-apply Load() error = %v", err)
	}
	if got := beforeApply.List(); len(got) != 1 || got[0].Host != "current.example.com" {
		t.Fatalf("routes persisted before Apply = %#v", got)
	}
	if settingsStore.settings.Security.MaxRequestBodyBytes == importedSettings.Security.MaxRequestBodyBytes || certificateStore.certificate.Email == importedCertificate.Email {
		t.Fatalf("configuration stores changed before Apply")
	}
	statusResponse := httptest.NewRecorder()
	handler.ServeHTTP(statusResponse, authenticatedRequest(http.MethodGet, "/api/status", "", "old-token-0123456789abcdefghijklmnopqr"))
	if !strings.Contains(statusResponse.Body.String(), `"configurationImportPending":true`) || !strings.Contains(statusResponse.Body.String(), `"imported.example.com"`) {
		t.Fatalf("staged status = %s", statusResponse.Body.String())
	}

	applyResponse := httptest.NewRecorder()
	handler.ServeHTTP(applyResponse, authenticatedRequest(http.MethodPost, "/api/reconcile", "", "old-token-0123456789abcdefghijklmnopqr"))
	if applyResponse.Code != http.StatusOK || strings.Contains(applyResponse.Body.String(), `"error":`) {
		t.Fatalf("POST reconcile status = %d, body = %s", applyResponse.Code, applyResponse.Body.String())
	}
	if reconciler.syncCalls != 1 || reconciler.routingPending {
		t.Fatalf("apply syncCalls = %d, pending = %t", reconciler.syncCalls, reconciler.routingPending)
	}
	afterApply := routes.NewStore(path)
	if err := afterApply.Load(); err != nil {
		t.Fatalf("after-apply Load() error = %v", err)
	}
	if got := afterApply.List(); len(got) != 1 || got[0].Host != "imported.example.com" {
		t.Fatalf("routes persisted after Apply = %#v", got)
	}
	if settingsStore.settings.Security.MaxRequestBodyBytes != importedSettings.Security.MaxRequestBodyBytes || settingsStore.settings.Auth.AdminToken != "old-token-0123456789abcdefghijklmnopqr" {
		t.Fatalf("persisted settings = %#v", settingsStore.settings)
	}
	if certificateStore.certificate.Email != importedCertificate.Email || certificateStore.certificate.DNSChallenge.Azure.ClientSecret != "target-certificate-secret" {
		t.Fatalf("persisted certificate policy = %#v", certificateStore.certificate)
	}
	anonymous := httptest.NewRecorder()
	handler.ServeHTTP(anonymous, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if !settingsStore.settings.Auth.Required || anonymous.Code != http.StatusUnauthorized {
		t.Fatal("import downgraded target management authentication")
	}
}

func TestConfigurationBundleApplyPersistenceFailureKeepsDraftAndRollsBack(t *testing.T) {
	config := settingsTestConfig()
	path := filepath.Join(t.TempDir(), "routes.json")
	store := routes.NewStore(path)
	currentResources := configurationTestResources("current.example.com", "10.0.0.4")
	if err := store.ReplaceResources(currentResources); err != nil {
		t.Fatalf("ReplaceResources() error = %v", err)
	}
	if err := store.StageResources(configurationTestResources("staged.example.com", "10.0.0.8")); err != nil {
		t.Fatalf("StageResources() error = %v", err)
	}
	currentSettings := appconfig.SettingsFromConfig(config)
	importedSettings := currentSettings
	importedSettings.Security.MaxRequestBodyBytes = 5 * 1024 * 1024
	settingsStore := &testSettingsStore{settings: currentSettings, found: true}
	certificateStore := &testCertificateStore{certificate: config.Gateway.Certificate, err: errors.New("certificate disk full")}
	reconciler := &testCertificateReconciler{routingPending: true}
	server := NewServer(Options{
		Config:           config,
		Store:            store,
		Reconciler:       reconciler,
		SettingsStore:    settingsStore,
		CertificateStore: certificateStore,
	})
	server.setConfigurationImportDraft(&configurationImportDraft{
		Settings:                  importedSettings,
		CertificatePolicy:         model.CertificateConfig{Issuer: "letsencrypt", Email: "staged@example.com"},
		LiveConfig:                config,
		PreviousSettings:          currentSettings,
		PreviousCertificatePolicy: config.Gateway.Certificate,
	})
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/reconcile", "", "old-token-0123456789abcdefghijklmnopqr"))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "certificate disk full") {
		t.Fatalf("POST reconcile status = %d, body = %s", response.Code, response.Body.String())
	}
	if !reconciler.routingPending || !server.configurationImportPending() {
		t.Fatalf("failed persistence cleared pending state")
	}
	if settingsStore.settings.Security.MaxRequestBodyBytes != currentSettings.Security.MaxRequestBodyBytes {
		t.Fatalf("settings rollback = %#v", settingsStore.settings)
	}
	reloaded := routes.NewStore(path)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reloaded Load() error = %v", err)
	}
	if got := reloaded.List(); len(got) != 1 || got[0].Host != "current.example.com" {
		t.Fatalf("routes persisted after failed Apply = %#v", got)
	}
}

func TestImportRollbackRestoresAbsentFilesAndExactPreviousBytes(t *testing.T) {
	for _, existing := range []bool{true, false} {
		dir := t.TempDir()
		settings := filepath.Join(dir, "settings.json")
		cert := filepath.Join(dir, "certificate.json")
		const previous = `{"issuer":"default"}`
		if existing {
			if err := os.WriteFile(cert, []byte(previous), 0600); err != nil {
				t.Fatal(err)
			}
		}
		store := routes.NewStore(dir) // The route save fails after both other writes.
		if err := store.StageResources(configurationTestResources("new.example.test", "127.0.0.1")); err != nil {
			t.Fatal(err)
		}
		s := NewServer(Options{Store: store, SettingsStore: appconfig.NewSettingsStore(settings), CertificateStore: appconfig.NewCertificateStore(cert)})
		s.setConfigurationImportDraft(&configurationImportDraft{CertificatePolicy: model.CertificateConfig{Issuer: "letsencrypt"}})
		if err := s.persistConfigurationImport(store.DesiredSnapshot()); err == nil {
			t.Fatal("expected route persistence error")
		}
		if _, err := os.Stat(settings); !os.IsNotExist(err) {
			t.Fatal("rollback created settings overriding the environment")
		}
		data, err := os.ReadFile(cert)
		if existing && (err != nil || string(data) != previous) || !existing && !os.IsNotExist(err) {
			t.Fatal("rollback failed to restore prior certificate file state", err)
		}
	}
}

type gatedSettingsStore struct {
	testSettingsStore
	entered, release chan struct{}
}

func (s *gatedSettingsStore) Load() (appconfig.Settings, bool, error) {
	select {
	case <-s.entered:
	default:
		close(s.entered)
		<-s.release
	}
	return s.testSettingsStore.Load()
}

func TestExportUsesOneSnapshotDuringConcurrentImport(t *testing.T) {
	cfg := settingsTestConfig()
	settings := &gatedSettingsStore{entered: make(chan struct{}), release: make(chan struct{})}
	store := routes.NewStore("")
	if err := store.ReplaceResources(configurationTestResources("old.example.test", "127.0.0.1")); err != nil {
		t.Fatal(err)
	}
	handler := NewServer(Options{Store: store, Config: cfg, SettingsStore: settings, CertificateStore: &testCertificateStore{}}).Handler()
	next := appconfig.SettingsFromConfig(cfg)
	next.Security.MaxRequestBodyBytes = 12345
	archive, err := appconfig.ExportConfigurationBundle(configurationTestResources("new.example.test", "127.0.0.1"), next, cfg.Gateway.Certificate, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	exported, imported := httptest.NewRecorder(), httptest.NewRecorder()
	done, applied := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(exported, authenticatedRequest("GET", "/api/settings/configuration", "", cfg.Auth.AdminToken))
	}()
	select {
	case <-settings.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("export never read settings")
	}
	go func() {
		defer close(applied)
		handler.ServeHTTP(imported, authenticatedRequest("POST", "/api/settings/configuration", string(archive), cfg.Auth.AdminToken))
	}()
	select {
	case <-applied:
	case <-time.After(50 * time.Millisecond):
	}
	close(settings.release)
	<-done
	<-applied
	if exported.Code != 200 || imported.Code != 200 {
		t.Fatalf("export=%d import=%d", exported.Code, imported.Code)
	}
	bundle, err := appconfig.ParseConfigurationBundle(exported.Body.Bytes())
	if err != nil || bundle.Routes.Listeners[0].Hostname != "old.example.test" || bundle.Settings.Security.MaxRequestBodyBytes != cfg.Security.MaxRequestBodyBytes {
		t.Fatal("export mixed settings and routing snapshots", err)
	}
}

func configurationTestResources(host, address string) routes.ResourceSet {
	return routes.ResourceSet{
		Version:      routes.ResourceSetVersion,
		Listeners:    []model.Listener{{ID: "listener-test", Name: "Test", Hostname: host, Port: 443, Protocol: "https"}},
		BackendPools: []model.BackendPool{{ID: "pool-test", Name: "Test", Targets: []model.BackendTarget{{Address: address}}}},
		RoutingRules: []model.RoutingRule{{ID: "rule-test", Name: "Test", ListenerID: "listener-test", BackendPoolID: "pool-test", BackendPort: 8080, BackendProtocol: "http", Exposure: "public", Enabled: true}},
	}
}

func TestStatusIncludesDeploymentMode(t *testing.T) {
	handler := NewServer(Options{
		Config:     model.AppConfig{DeploymentMode: model.ModeAzureVM},
		Store:      routes.NewStore(""),
		Reconciler: &testCertificateReconciler{},
	}).Handler()
	request := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("GET /api/status status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"deploymentMode":"azure-vm"`) {
		t.Fatalf("status response does not include deployment mode: %s", response.Body.String())
	}
}

func TestRoutingResourceAPILifecycle(t *testing.T) {
	store := routes.NewStore("")
	reconciler := &testCertificateReconciler{}
	handler := NewServer(Options{Store: store, Reconciler: reconciler}).Handler()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
		return recorder
	}

	response := request(http.MethodPost, "/api/listeners", `{"id":"listener-public","name":"Public HTTPS","hostname":"app.example.com","port":443,"protocol":"https"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("POST /api/listeners status = %d, body = %s", response.Code, response.Body.String())
	}
	response = request(http.MethodPost, "/api/backend-pools", `{"id":"pool-app","name":"Application","targets":[{"address":"10.0.0.4"}]}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("POST /api/backend-pools status = %d, body = %s", response.Code, response.Body.String())
	}
	response = request(http.MethodPost, "/api/routing-rules", `{"id":"rule-api","name":"API","listenerId":"listener-public","backendPoolId":"pool-app","backendPort":8080,"backendProtocol":"http","pathPrefix":"/api","enabled":true}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("POST /api/routing-rules status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"pendingApply":true`) || reconciler.syncCalls != 0 || !reconciler.routingPending {
		t.Fatalf("route create response = %s, syncCalls = %d, pending = %t", response.Body.String(), reconciler.syncCalls, reconciler.routingPending)
	}
	compiled := store.List()
	if len(compiled) != 1 || compiled[0].Host != "app.example.com" || compiled[0].Upstreams[0].URL != "http://10.0.0.4:8080" {
		t.Fatalf("compiled routes = %#v", compiled)
	}

	response = request(http.MethodDelete, "/api/listeners/listener-public", "")
	if response.Code != http.StatusConflict {
		t.Fatalf("DELETE referenced listener status = %d, body = %s", response.Code, response.Body.String())
	}
	response = request(http.MethodDelete, "/api/backend-pools/pool-app", "")
	if response.Code != http.StatusConflict {
		t.Fatalf("DELETE referenced backend pool status = %d, body = %s", response.Code, response.Body.String())
	}
	if response = request(http.MethodDelete, "/api/routing-rules/rule-api", ""); response.Code != http.StatusOK {
		t.Fatalf("DELETE routing rule status = %d, body = %s", response.Code, response.Body.String())
	}
	if response = request(http.MethodDelete, "/api/listeners/listener-public", ""); response.Code != http.StatusOK {
		t.Fatalf("DELETE listener status = %d, body = %s", response.Code, response.Body.String())
	}
	if response = request(http.MethodDelete, "/api/backend-pools/pool-app", ""); response.Code != http.StatusOK {
		t.Fatalf("DELETE backend pool status = %d, body = %s", response.Code, response.Body.String())
	}
	if reconciler.syncCalls != 0 {
		t.Fatalf("routing resource mutations called Sync %d times, want 0", reconciler.syncCalls)
	}
	if response = request(http.MethodPost, "/api/reconcile", ""); response.Code != http.StatusOK {
		t.Fatalf("POST /api/reconcile status = %d, body = %s", response.Code, response.Body.String())
	}
	if reconciler.syncCalls != 1 || reconciler.routingPending {
		t.Fatalf("manual reconcile calls = %d, pending = %t", reconciler.syncCalls, reconciler.routingPending)
	}
}

func TestLegacyRouteMutationStagesWithoutSync(t *testing.T) {
	store := routes.NewStore("")
	reconciler := &testCertificateReconciler{}
	handler := NewServer(Options{Store: store, Reconciler: reconciler}).Handler()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/routes", strings.NewReader(`{"host":"legacy.localhost","upstreams":[{"name":"app","url":"http://app:8080"}]}`)))
	if response.Code != http.StatusCreated {
		t.Fatalf("POST /api/routes status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"pendingApply":true`) || reconciler.syncCalls != 0 || !reconciler.routingPending {
		t.Fatalf("legacy route response = %s, syncCalls = %d, pending = %t", response.Body.String(), reconciler.syncCalls, reconciler.routingPending)
	}
}

func TestSecuritySettingsPersistAndUpdateRuntimeConfig(t *testing.T) {
	config := settingsTestConfig()
	settingsStore := &testSettingsStore{settings: appconfig.SettingsFromConfig(config), found: true}
	reconciler := &testCertificateReconciler{routingPending: true}
	handler := NewServer(Options{Config: config, Reconciler: reconciler, SettingsStore: settingsStore}).Handler()
	body := `{"security":{"enabled":true,"maxRequestBodyBytes":2097152,"deniedMethods":["TRACE"],"deniedPathPrefixes":["/.git"],"allowedCidrs":[],"blockedCidrs":["203.0.113.0/24"]},"internalSourceRanges":["10.0.0.0/8"],"protectedRoutes":{"allowBearerToken":true,"allowAdminTokenHeader":false}}`
	request := authenticatedRequest(http.MethodPut, "/api/settings/security", body, "old-token-0123456789abcdefghijklmnopqr")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings/security status = %d, body = %s", response.Code, response.Body.String())
	}
	if !settingsStore.found || settingsStore.settings.Security.MaxRequestBodyBytes != 2*1024*1024 {
		t.Fatalf("saved settings = %#v", settingsStore.settings)
	}
	if reconciler.config.Security.MaxRequestBodyBytes != 2*1024*1024 || reconciler.config.Auth.ProtectedRoutes.AllowAdminTokenHeader {
		t.Fatalf("runtime config = %#v", reconciler.config)
	}
	if reconciler.preservedSyncCalls != 1 || reconciler.syncCalls != 0 || !reconciler.routingPending {
		t.Fatalf("security sync calls = preserved %d manual %d, pending = %t", reconciler.preservedSyncCalls, reconciler.syncCalls, reconciler.routingPending)
	}
}

func TestSecuritySettingsRejectNoProtectedTokenPolicy(t *testing.T) {
	config := settingsTestConfig()
	settingsStore := &testSettingsStore{settings: appconfig.SettingsFromConfig(config), found: true}
	handler := NewServer(Options{Config: config, Reconciler: &testCertificateReconciler{}, SettingsStore: settingsStore}).Handler()
	body := `{"security":{"enabled":true},"internalSourceRanges":["10.0.0.0/8"],"protectedRoutes":{"allowBearerToken":false,"allowAdminTokenHeader":false}}`
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPut, "/api/settings/security", body, "old-token-0123456789abcdefghijklmnopqr"))
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "at least one token header policy") {
		t.Fatalf("PUT /api/settings/security status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestAzureSettingsEqualTreatsNilAndEmptySlicesAsEqual(t *testing.T) {
	left := model.AzureConfig{ManageDNS: true, ManageNSG: true}
	right := model.AzureConfig{ManageDNS: true, ManageNSG: true, DNSZones: []model.AzureDNSZoneConfig{}, NSGSourceAddressPrefixes: []string{}}
	if !azureSettingsEqual(left, right) {
		t.Fatalf("azureSettingsEqual() = false for semantically equal configs")
	}
}

func TestAzurePermissionCheckUsesSubmittedSettings(t *testing.T) {
	checker := &testAzurePermissionChecker{result: gatewayazure.PermissionCheckResult{
		Credential: "DefaultAzureCredential",
		DNS: gatewayazure.PermissionGroupResult{
			Configured: true,
			Targets:    []gatewayazure.PermissionTargetResult{{Name: "new.example.com", ResourceGroup: "dns-rg", Granted: true}},
		},
	}}
	handler := NewServer(Options{AzurePermissionChecker: checker}).Handler()
	body := `{"azure":{"enabled":true,"manageDNS":true,"manageNSG":true,"subscriptionId":"new-subscription","resourceGroup":"default-rg","dnsZones":[{"name":"new.example.com","resourceGroup":"dns-rg"}],"networkSecurityGroupResourceGroup":"network-rg","networkSecurityGroupName":"edge-nsg"}}`
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/settings/azure/permissions", strings.NewReader(body)))

	if response.Code != http.StatusOK {
		t.Fatalf("POST /api/settings/azure/permissions status = %d, body = %s", response.Code, response.Body.String())
	}
	if checker.config.SubscriptionID != "new-subscription" || len(checker.config.DNSZones) != 1 || checker.config.DNSZones[0].ResourceGroup != "dns-rg" || checker.config.NetworkSecurityGroupResourceGroup != "network-rg" {
		t.Fatalf("checker config = %#v", checker.config)
	}
	if !strings.Contains(response.Body.String(), `"granted":true`) {
		t.Fatalf("permission response = %s", response.Body.String())
	}
}

func TestUnchangedModePreservesDockerAndReportsPendingDiscoveryChange(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		cfg := settingsTestConfig()
		cfg.Docker.Enabled = false
		desired := appconfig.SettingsFromConfig(cfg)
		desired.DockerEnabled = &enabled
		settings := &testSettingsStore{settings: desired, found: true}
		handler := NewServer(Options{Config: cfg, SettingsStore: settings}).Handler()
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, authenticatedRequest("PUT", "/api/settings/system", `{"deploymentMode":"container-socket","azure":{}}`, cfg.Auth.AdminToken))
		var response struct {
			Settings struct{ RestartRequired bool }
		}
		if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil || res.Code != 200 {
			t.Fatalf("save status=%d: %v", res.Code, err)
		}
		if settings.settings.DockerEnabled == nil || *settings.settings.DockerEnabled != enabled || response.Settings.RestartRequired != enabled {
			t.Fatalf("wrong saved discovery or restart state for desired enabled=%t", enabled)
		}
	}
}

func TestSystemSettingsRotateTokenAndStageDeploymentMode(t *testing.T) {
	config := settingsTestConfig()
	settingsStore := &testSettingsStore{settings: appconfig.SettingsFromConfig(config), found: true}
	reconciler := &testCertificateReconciler{}
	handler := NewServer(Options{Config: config, Reconciler: reconciler, SettingsStore: settingsStore}).Handler()
	body := `{"deploymentMode":"azure-vm","adminToken":"new-token-0123456789abcdefghijklmnopqr","azure":{"enabled":false,"manageDNS":false,"manageNSG":false}}`
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPut, "/api/settings/system", body, "old-token-0123456789abcdefghijklmnopqr"))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings/system status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"restartRequired":true`) {
		t.Fatalf("response does not require restart: %s", response.Body.String())
	}
	if settingsStore.settings.DeploymentMode != model.ModeAzureVM || settingsStore.settings.Auth.AdminToken != "new-token-0123456789abcdefghijklmnopqr" {
		t.Fatalf("saved settings = %#v", settingsStore.settings)
	}
	if settingsStore.settings.DockerEnabled == nil || *settingsStore.settings.DockerEnabled {
		t.Fatalf("saved DockerEnabled = %#v, want false", settingsStore.settings.DockerEnabled)
	}

	oldTokenResponse := httptest.NewRecorder()
	handler.ServeHTTP(oldTokenResponse, authenticatedRequest(http.MethodGet, "/api/settings", "", "old-token-0123456789abcdefghijklmnopqr"))
	if oldTokenResponse.Code != http.StatusUnauthorized {
		t.Fatalf("old token status = %d, want 401", oldTokenResponse.Code)
	}
	newTokenResponse := httptest.NewRecorder()
	handler.ServeHTTP(newTokenResponse, authenticatedRequest(http.MethodGet, "/api/settings", "", "new-token-0123456789abcdefghijklmnopqr"))
	if newTokenResponse.Code != http.StatusOK {
		t.Fatalf("new token status = %d, body = %s", newTokenResponse.Code, newTokenResponse.Body.String())
	}
	if strings.Contains(newTokenResponse.Body.String(), "new-token-0123456789abcdefghijklmnopqr") {
		t.Fatalf("settings response exposed admin token: %s", newTokenResponse.Body.String())
	}
}

func settingsTestConfig() model.AppConfig {
	return model.AppConfig{
		Profile:        model.ProfileVM,
		DeploymentMode: model.ModeContainerSocket,
		Control:        model.ControlConfig{Listen: ":8080"},
		Gateway: model.GatewayConfig{
			CaddyAdminEndpoint:   "http://127.0.0.1:2019",
			InternalSourceRanges: []string{"10.0.0.0/8"},
			Certificate:          model.CertificateConfig{Issuer: "letsencrypt"},
		},
		Auth: model.AuthConfig{
			Required:   true,
			AdminToken: "old-token-0123456789abcdefghijklmnopqr",
			ProtectedRoutes: model.ProtectedRouteConfig{
				AllowBearerToken:      true,
				AllowAdminTokenHeader: true,
			},
		},
		Security: model.SecurityConfig{Enabled: true, MaxRequestBodyBytes: 10 * 1024 * 1024},
	}
}

func authenticatedRequest(method, path, body, token string) *http.Request {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	return request
}

type transactionLoader struct {
	active []byte
	fault  string
	cancel context.CancelFunc
}

func (l *transactionLoader) Config(ctx context.Context) ([]byte, error) {
	if l.active == nil {
		return []byte(`{}`), ctx.Err()
	}
	return bytes.Clone(l.active), ctx.Err()
}

func (l *transactionLoader) Load(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fault := l.fault
	l.fault = ""
	if fault == "load" {
		return errors.New("injected reload failure")
	}
	l.active = bytes.Clone(data)
	if fault == "restore-failure" {
		l.fault = "load"
		return errors.New("injected lost reload acknowledgment")
	}
	if fault == "acknowledgment" {
		return errors.New("injected lost reload acknowledgment")
	}
	if fault == "cancel" {
		l.cancel()
		return ctx.Err()
	}
	return nil
}

type transactionSettingsStore struct {
	*appconfig.SettingsStore
	fail bool
}

func (s *transactionSettingsStore) Save(value appconfig.Settings) error {
	if s.fail {
		return errors.New("injected settings persistence failure")
	}
	return s.SettingsStore.Save(value)
}

type transactionCertificateStore struct {
	*appconfig.CertificateStore
	fail bool
}

func (s *transactionCertificateStore) Save(value model.CertificateConfig) error {
	if s.fail {
		return errors.New("injected certificate persistence failure")
	}
	return s.CertificateStore.Save(value)
}

type transactionAzureManager struct {
	err   string
	calls int
}

func (m *transactionAzureManager) Reconcile(context.Context, []model.RouteConfig) model.AzureResult {
	m.calls++
	return model.AzureResult{Enabled: true, Error: m.err}
}

func TestLiveSettingsCommitPreservesRuntimePersistenceAndDrafts(t *testing.T) {
	for _, kind := range []string{"security", "token", "certificate"} {
		for _, fault := range []string{"", "load", "acknowledgment", "cancel", "persist", "azure"} {
			t.Run(kind+"/"+fault, func(t *testing.T) {
				cfg := settingsTestConfig()
				cfg.Gateway.HTTPListen = "127.0.0.1:19080"
				cfg.Gateway.HTTPSListen = "127.0.0.1:19443"
				cfg.Gateway.CaddyDataDir = t.TempDir()
				directory := t.TempDir()
				store := routes.NewStore(filepath.Join(directory, "routes.json"))
				resources := configurationTestResources("active.example.test", "127.0.0.1")
				resources.RoutingRules[0].Exposure = "protected"
				if err := store.ReplaceResources(resources); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				loader := &transactionLoader{cancel: cancel}
				azure := &transactionAzureManager{}
				controller := reconcile.New(reconcile.Options{
					Config: cfg, Store: store, Loader: loader, Renderer: caddy.NewRenderer(cfg),
					AzureManager: azure, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				})
				if result := controller.Sync(ctx); !result.CaddyLoaded || result.Error != "" {
					t.Fatalf("initial load failed: %s", result.Error)
				}
				originalRuntime := bytes.Clone(loader.active)
				appliedRevision := store.AppliedSnapshot().Revision
				if _, err := store.Add(model.RouteConfig{Host: "draft.example.test", Enabled: true, Upstreams: []model.UpstreamTarget{{URL: "http://127.0.0.1:8081"}}}); err != nil {
					t.Fatal(err)
				}
				desiredRevision := store.DesiredSnapshot().Revision
				settingsStore := &transactionSettingsStore{SettingsStore: appconfig.NewSettingsStore(filepath.Join(directory, "settings.json"))}
				certificateStore := &transactionCertificateStore{CertificateStore: appconfig.NewCertificateStore(filepath.Join(directory, "certificate.json"))}
				if err := settingsStore.Save(appconfig.SettingsFromConfig(cfg)); err != nil {
					t.Fatal(err)
				}
				if err := certificateStore.Save(cfg.Gateway.Certificate); err != nil {
					t.Fatal(err)
				}
				server := NewServer(Options{Config: cfg, Store: store, Reconciler: controller, SettingsStore: settingsStore, CertificateStore: certificateStore})
				path, body := "/api/settings/security", `{"security":{"enabled":true,"maxRequestBodyBytes":2097152},"internalSourceRanges":["10.0.0.0/8"],"protectedRoutes":{"allowBearerToken":true,"allowAdminTokenHeader":true}}`
				switch kind {
				case "token":
					path, body = "/api/settings/system", `{"deploymentMode":"azure-vm","adminToken":"replacement-token-0123456789abcdefghijklmnop","azure":{"enabled":false,"manageDNS":false,"manageNSG":false}}`
				case "certificate":
					path, body = "/api/certificate", `{"issuer":"letsencrypt","email":"updated@example.test"}`
				}
				if fault == "persist" {
					settingsStore.fail = kind != "certificate"
					certificateStore.fail = kind == "certificate"
				} else if fault == "azure" {
					azure.err = "injected Azure reconciliation failure"
				} else {
					loader.fault = fault
				}
				response := httptest.NewRecorder()
				server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPut, path, body, cfg.Auth.AdminToken).WithContext(ctx))
				committed := fault == "" || fault == "azure"
				wantStatus := http.StatusServiceUnavailable
				if committed {
					wantStatus = http.StatusOK
				}
				if response.Code != wantStatus {
					t.Fatalf("status=%d, want %d: %s", response.Code, wantStatus, response.Body)
				}
				savedSettings, found, err := settingsStore.Load()
				if err != nil || !found {
					t.Fatalf("load settings: found=%v, error=%v", found, err)
				}
				savedCertificate, found, err := certificateStore.Load()
				if err != nil || !found {
					t.Fatalf("load certificate: found=%v, error=%v", found, err)
				}
				active := server.configSnapshot()
				if !committed {
					if !reflect.DeepEqual(active, cfg) || !reflect.DeepEqual(savedSettings, appconfig.SettingsFromConfig(cfg)) || !reflect.DeepEqual(savedCertificate, cfg.Gateway.Certificate) {
						t.Fatal("failed transaction changed API state or persisted settings")
					}
					if !bytes.Equal(originalRuntime, loader.active) {
						t.Fatal("failed transaction did not restore the exact previous Caddy configuration")
					}
				} else {
					switch kind {
					case "security":
						if active.Security.MaxRequestBodyBytes != 2097152 || savedSettings.Security.MaxRequestBodyBytes != 2097152 || !bytes.Contains(loader.active, []byte("2097152")) {
							t.Fatal("security update was not committed consistently")
						}
					case "token":
						if active.Auth.AdminToken != "replacement-token-0123456789abcdefghijklmnop" || savedSettings.Auth.AdminToken != "replacement-token-0123456789abcdefghijklmnop" || !bytes.Contains(loader.active, []byte("replacement-token-0123456789abcdefghijklmnop")) {
							t.Fatal("token update was not committed consistently")
						}
						if active.DeploymentMode != cfg.DeploymentMode || savedSettings.DeploymentMode != model.ModeAzureVM {
							t.Fatal("token rotation activated restart-only settings")
						}
					case "certificate":
						if active.Gateway.Certificate.Email != "updated@example.test" || savedCertificate.Email != "updated@example.test" || !bytes.Contains(loader.active, []byte("updated@example.test")) {
							t.Fatal("certificate update was not committed consistently")
						}
					}
				}
				oldTokenResponse := httptest.NewRecorder()
				server.Handler().ServeHTTP(oldTokenResponse, authenticatedRequest(http.MethodGet, "/api/settings", "", cfg.Auth.AdminToken))
				wantTokenStatus := http.StatusOK
				if committed && kind == "token" {
					wantTokenStatus = http.StatusUnauthorized
				}
				if oldTokenResponse.Code != wantTokenStatus {
					t.Fatalf("old token status=%d, want %d", oldTokenResponse.Code, wantTokenStatus)
				}
				if !store.Pending() || store.AppliedSnapshot().Revision != appliedRevision || store.DesiredSnapshot().Revision != desiredRevision || bytes.Contains(loader.active, []byte("draft.example.test")) {
					t.Fatal("live settings transaction applied or lost pending route edits")
				}
			})
		}
	}
}

func TestConfigurationImportRejectsEquivalentRootPaths(t *testing.T) {
	cfg := settingsTestConfig()
	store := routes.NewStore("")
	resources := configurationTestResources("root.example.test", "127.0.0.1")
	duplicate := resources.RoutingRules[0]
	duplicate.ID = "duplicate"
	duplicate.PathPrefix = "/"
	resources.RoutingRules = append(resources.RoutingRules, duplicate)
	data, err := appconfig.ExportConfigurationBundle(resources, appconfig.SettingsFromConfig(cfg), cfg.Gateway.Certificate, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(Options{Config: cfg, Store: store, SettingsStore: &testSettingsStore{}, CertificateStore: &testCertificateStore{}})
	request := httptest.NewRequest(http.MethodPost, "/api/settings/configuration", bytes.NewReader(data))
	request.Header.Set("Authorization", "Bearer "+cfg.Auth.AdminToken)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "already exists") {
		t.Fatalf("status=%d, body=%s", response.Code, response.Body)
	}
	if server.configurationImportPending() || store.Pending() || len(store.List()) != 0 {
		t.Fatal("rejected import changed desired state")
	}
}

func TestContainerBindPolicySharedNetworkAllowsBind(t *testing.T) {
	container := model.ContainerService{
		Name:     "app",
		Networks: []string{"bridge", "proxy-net"},
		Ports:    []model.ContainerPort{{PrivatePort: 8080, Type: "tcp"}},
		NetworkEndpoints: []model.NetworkEndpoint{
			{Name: "bridge", Address: "172.17.0.5"},
			{Name: "proxy-net", Address: "172.22.0.5"},
		},
	}

	policy := containerBindPolicy(container, []string{"proxy-net"}, 8080)
	if !policy.CanBind {
		t.Fatalf("CanBind = false, want true")
	}
	if policy.Mode != "shared-network" {
		t.Fatalf("Mode = %q, want shared-network", policy.Mode)
	}
	if upstream := bindUpstreamName(container, []string{"proxy-net"}); upstream != "172.22.0.5" {
		t.Fatalf("bindUpstreamName = %q, want 172.22.0.5", upstream)
	}
}

func TestContainerBindPolicyHostNetworkSuggestsExplicitRoute(t *testing.T) {
	container := model.ContainerService{
		Name:     "portainer",
		Networks: []string{"host"},
		Ports:    []model.ContainerPort{{PrivatePort: 9443, Type: "tcp"}},
	}

	policy := containerBindPolicy(container, []string{"proxy-net"}, 9443)
	if policy.CanBind {
		t.Fatalf("CanBind = true, want false")
	}
	if policy.Mode != "host-network" {
		t.Fatalf("Mode = %q, want host-network", policy.Mode)
	}
	if policy.SuggestedUpstream != "http://host.docker.internal:9443" {
		t.Fatalf("SuggestedUpstream = %q", policy.SuggestedUpstream)
	}
}

func TestContainerBindPolicyBridgeWithoutSharedNetworkRequiresAttach(t *testing.T) {
	container := model.ContainerService{
		Name:             "bridge-only",
		Networks:         []string{"bridge"},
		Ports:            []model.ContainerPort{{PrivatePort: 8080, Type: "tcp"}},
		NetworkEndpoints: []model.NetworkEndpoint{{Name: "bridge", Address: "172.17.0.8"}},
	}

	policy := containerBindPolicy(container, []string{"proxy-net"}, 8080)
	if policy.CanBind {
		t.Fatalf("CanBind = true, want false")
	}
	if policy.Mode != "bridge-unreachable" {
		t.Fatalf("Mode = %q, want bridge-unreachable", policy.Mode)
	}
}

func TestContainerBindPolicyPublishedPortSuggestsHostGateway(t *testing.T) {
	container := model.ContainerService{
		Name:     "published-app",
		Networks: []string{"bridge"},
		Ports:    []model.ContainerPort{{PrivatePort: 8080, PublicPort: 18080, Type: "tcp"}},
	}

	policy := containerBindPolicy(container, []string{"proxy-net"}, 8080)
	if policy.Mode != "published-port" {
		t.Fatalf("Mode = %q, want published-port", policy.Mode)
	}
	if policy.SuggestedUpstream != "http://host.docker.internal:18080" {
		t.Fatalf("SuggestedUpstream = %q", policy.SuggestedUpstream)
	}
}

func TestWithoutGatewayContainerFiltersContainerAndRouteHint(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatalf("os.Hostname() error = %v", err)
	}
	gatewayID := hostname + "abcdef"
	containers := []model.ContainerService{
		{ID: gatewayID, Name: "gateway"},
		{ID: "workload-id", Name: "workload"},
	}
	hints := []model.RouteConfig{
		{ID: "docker-" + shortID(gatewayID)},
		{ID: "docker-workload"},
	}

	visible, visibleHints := withoutGatewayContainer(containers, hints)
	if len(visible) != 1 || visible[0].ID != "workload-id" {
		t.Fatalf("visible containers = %#v, want only workload", visible)
	}
	if len(visibleHints) != 1 || visibleHints[0].ID != "docker-workload" {
		t.Fatalf("visible route hints = %#v, want only workload hint", visibleHints)
	}
}

func TestContainersEndpointExcludesGatewayContainer(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatalf("os.Hostname() error = %v", err)
	}
	discoverer := &testDiscoverer{containers: []model.ContainerService{
		{ID: hostname + "abcdef", Name: "gateway", Networks: []string{"proxy"}, Ports: []model.ContainerPort{{PrivatePort: 8080, Type: "tcp"}}},
		{ID: "workload-id", Name: "workload", Networks: []string{"proxy"}, Ports: []model.ContainerPort{{PrivatePort: 8080, Type: "tcp"}}},
	}}
	handler := NewServer(Options{Discoverer: discoverer}).Handler()
	request := httptest.NewRequest(http.MethodGet, "/api/discovery/containers", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("GET /api/discovery/containers status = %d, body = %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), `"name":"gateway"`) || !strings.Contains(response.Body.String(), `"name":"workload"`) {
		t.Fatalf("unexpected discovery response: %s", response.Body.String())
	}
}

func TestContainersEndpointKeepsRouteWarningsPerContainer(t *testing.T) {
	discoverer := &testDiscoverer{containers: []model.ContainerService{
		{ID: "broken-id", Name: "broken", RouteWarning: "automatic route skipped: invalid labels", Networks: []string{"proxy"}},
		{ID: "healthy-id", Name: "healthy", Networks: []string{"proxy"}, Ports: []model.ContainerPort{{PrivatePort: 8080, Type: "tcp"}}},
	}}
	request := httptest.NewRequest(http.MethodGet, "/api/discovery/containers", nil)
	response := httptest.NewRecorder()
	NewServer(Options{Discoverer: discoverer}).Handler().ServeHTTP(response, request)

	var body struct {
		Warning    string                   `json:"warning"`
		Containers []model.ContainerService `json:"containers"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Code != http.StatusOK || body.Warning != "" || len(body.Containers) != 2 || body.Containers[0].RouteWarning == "" {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestBindEndpointRejectsGatewayContainer(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatalf("os.Hostname() error = %v", err)
	}
	gatewayID := hostname + "abcdef"
	discoverer := &testDiscoverer{containers: []model.ContainerService{{
		ID: gatewayID, Name: "gateway", Networks: []string{"proxy"}, Ports: []model.ContainerPort{{PrivatePort: 8080, Type: "tcp"}},
	}}}
	handler := NewServer(Options{Discoverer: discoverer}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/api/discovery/bind", strings.NewReader(`{"containerId":"`+gatewayID+`","port":8080}`))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "gateway container cannot be bound") {
		t.Fatalf("POST /api/discovery/bind status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestBindEndpointRejectsUnknownExposure(t *testing.T) {
	discoverer := &testDiscoverer{containers: []model.ContainerService{{
		ID: "workload-id", Name: "workload", Networks: []string{"proxy"}, Ports: []model.ContainerPort{{PrivatePort: 8080, Type: "tcp"}},
	}}}
	store := routes.NewStore("")
	handler := NewServer(Options{Discoverer: discoverer, Store: store}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/api/discovery/bind", strings.NewReader(`{"containerId":"workload-id","port":8080,"host":"app.example.com","exposure":"privte"}`))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "exposure") || len(store.List()) != 0 {
		t.Fatalf("POST /api/discovery/bind status = %d, body = %s, routes = %#v", response.Code, response.Body.String(), store.List())
	}
}

func TestNormalizeUpstreamScheme(t *testing.T) {
	for _, test := range []struct {
		input   string
		want    string
		wantErr bool
	}{
		{input: "", want: "http"},
		{input: " HTTPS ", want: "https"},
		{input: "tcp", wantErr: true},
	} {
		got, err := normalizeUpstreamScheme(test.input)
		if (err != nil) != test.wantErr {
			t.Fatalf("normalizeUpstreamScheme(%q) error = %v, wantErr %t", test.input, err, test.wantErr)
		}
		if got != test.want {
			t.Fatalf("normalizeUpstreamScheme(%q) = %q, want %q", test.input, got, test.want)
		}
	}
}

func TestCertificateUpdatePreservesAndDoesNotReturnClientSecret(t *testing.T) {
	store := &testCertificateStore{}
	reconciler := &testCertificateReconciler{}
	config := model.AppConfig{Gateway: model.GatewayConfig{Certificate: model.CertificateConfig{
		Issuer: "letsencrypt",
		DNSChallenge: model.DNSChallengeConfig{Provider: "azure", Azure: model.AzureDNSChallengeConfig{
			Authentication: "appregistration", ClientSecret: "existing-secret",
		}},
	}}}
	handler := NewServer(Options{Config: config, Reconciler: reconciler, CertificateStore: store}).Handler()
	body := []byte(`{"issuer":"letsencrypt","subjects":["*.example.com"],"dnsChallenge":{"provider":"azure","azure":{"subscriptionId":"subscription","resourceGroup":"dns-rg","authentication":"appRegistration","tenantId":"tenant","clientId":"client"}}}`)
	request := httptest.NewRequest(http.MethodPut, "/api/certificate", bytes.NewReader(body))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("PUT /api/certificate status = %d, body = %s", response.Code, response.Body.String())
	}
	if got := store.certificate.DNSChallenge.Azure.ClientSecret; got != "existing-secret" {
		t.Fatalf("saved client secret = %q, want preserved secret", got)
	}
	if got := reconciler.certificate.DNSChallenge.Azure.ClientSecret; got != "existing-secret" {
		t.Fatalf("applied client secret = %q, want preserved secret", got)
	}
	if strings.Contains(response.Body.String(), "existing-secret") || strings.Contains(response.Body.String(), "clientSecret\"") {
		t.Fatalf("response exposed client secret: %s", response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"clientSecretConfigured":true`) {
		t.Fatalf("response did not report configured secret: %s", response.Body.String())
	}
}

func TestCertificateResponseUsesAzureDNSDefaultsAndIncludesRuntimeStatus(t *testing.T) {
	inspector := &testCertificateInspector{snapshot: certificate.Snapshot{
		StorageDirectory: "/data/caddy",
		ScannedAt:        time.Date(2026, time.July, 17, 10, 0, 0, 0, time.UTC),
		Certificates: []certificate.Status{{
			ID: "fingerprint", State: "valid", Subjects: []string{"*.thingsbud.com"},
			CertificateFile: "/data/caddy/certificates/acme/wildcard_.thingsbud.com/wildcard_.thingsbud.com.crt",
		}},
	}}
	config := model.AppConfig{
		Gateway: model.GatewayConfig{Certificate: model.CertificateConfig{
			Issuer: "letsencrypt", Subjects: []string{"*.thingsbud.com"}, RenewalWindowRatio: 0.5,
			DNSChallenge: model.DNSChallengeConfig{Provider: "azure"},
		}},
		Azure: model.AzureConfig{
			Enabled: true, ManageDNS: true, SubscriptionID: "subscription", ResourceGroup: "default-rg",
			DNSZones: []model.AzureDNSZoneConfig{{Name: "thingsbud.com", ResourceGroup: "dns-rg"}},
		},
	}
	handler := NewServer(Options{Config: config, CertificateInspector: inspector}).Handler()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/certificate", nil))

	if response.Code != http.StatusOK {
		t.Fatalf("GET /api/certificate status = %d, body = %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	for _, expected := range []string{`"provider":"azure"`, `"subscriptionId":"subscription"`, `"resourceGroup":"dns-rg"`, `"authentication":"managedidentity"`, `"certificateFile":"/data/caddy/certificates/acme/wildcard_.thingsbud.com/wildcard_.thingsbud.com.crt"`} {
		if !strings.Contains(body, expected) {
			t.Fatalf("response missing %s: %s", expected, body)
		}
	}
	if inspector.ratio != 0.5 {
		t.Fatalf("inspector ratio = %v, want 0.5", inspector.ratio)
	}
}

func TestCertificateAzureDefaultsDoNotSelectProvider(t *testing.T) {
	cert := model.CertificateConfig{Issuer: "letsencrypt", Subjects: []string{"api.example.com"}}
	azure := model.AzureConfig{
		Enabled: true, ManageDNS: true, SubscriptionID: "platform-subscription",
		DNSZones: []model.AzureDNSZoneConfig{{Name: "example.com", ResourceGroup: "dns-rg"}},
	}
	got := certificateWithAzureDefaults(cert, azure)
	if got.DNSChallenge.Provider != "" || got.DNSChallenge.Azure.ResourceGroup != "" {
		t.Fatalf("Azure defaults selected an unrequested DNS provider: %#v", got.DNSChallenge)
	}
}

func TestCertificateAzureDefaultsDoNotOverrideDedicatedValues(t *testing.T) {
	cert := model.CertificateConfig{
		Issuer:   "letsencrypt",
		Subjects: []string{"api.example.com"},
		DNSChallenge: model.DNSChallengeConfig{Provider: "azure", Azure: model.AzureDNSChallengeConfig{
			SubscriptionID: "certificate-subscription", ResourceGroup: "certificate-rg", Authentication: "appregistration",
		}},
	}
	azure := model.AzureConfig{
		Enabled: true, ManageDNS: true, SubscriptionID: "platform-subscription", ResourceGroup: "platform-rg",
		DNSZones: []model.AzureDNSZoneConfig{{Name: "example.com", ResourceGroup: "dns-rg"}},
	}
	got := certificateWithAzureDefaults(cert, azure)
	if got.DNSChallenge.Azure.SubscriptionID != "certificate-subscription" || got.DNSChallenge.Azure.ResourceGroup != "certificate-rg" || got.DNSChallenge.Azure.Authentication != "appregistration" {
		t.Fatalf("certificate defaults overwrote dedicated values: %#v", got.DNSChallenge.Azure)
	}
}

func TestSlowRequestBodyDoesNotBlockRotationOrRetainOldAuthorization(t *testing.T) {
	cfg := settingsTestConfig()
	store := routes.NewStore("")
	handler := NewServer(Options{Config: cfg, Store: store, SettingsStore: &testSettingsStore{}, Reconciler: &testCertificateReconciler{}}).Handler()
	reader, writer := io.Pipe()
	defer writer.Close()
	defer reader.Close()
	request := authenticatedRequest("POST", "/api/listeners", "", cfg.Auth.AdminToken)
	request.Body = reader
	done := make(chan int, 1)
	go func() {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		done <- response.Code
	}()
	if _, err := io.WriteString(writer, `{"hostname":"edit.example.test"}`); err != nil {
		t.Fatal(err)
	}
	rotated := make(chan int, 1)
	go func() {
		response := httptest.NewRecorder()
		body := `{"deploymentMode":"container-socket","adminToken":"` + rand.Text() + rand.Text() + `"}`
		handler.ServeHTTP(response, authenticatedRequest("PUT", "/api/settings/system", body, cfg.Auth.AdminToken))
		rotated <- response.Code
	}()
	select {
	case code := <-rotated:
		if code != 200 {
			t.Fatal("rotation failed", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting for the request body held the mutation lock")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 401 || store.Pending() {
		t.Fatalf("queued mutation was not rechecked: %d", code)
	}
}

func TestUnauthenticatedMutationDoesNotWaitForMutationLock(t *testing.T) {
	server := NewServer(Options{Config: settingsTestConfig(), Store: routes.NewStore("")})
	handler := server.Handler()
	server.mutationMu.Lock()
	defer server.mutationMu.Unlock()

	done := make(chan int, 1)
	go func() {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/routes", strings.NewReader(`{}`)))
		done <- response.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated POST status = %d, want 401", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unauthenticated POST waited for the mutation lock")
	}
}

func TestJSONMutationRejectsOversizedBody(t *testing.T) {
	cfg := settingsTestConfig()
	handler := NewServer(Options{Config: cfg, Store: routes.NewStore("")}).Handler()
	body := `{"host":"large.example.com","name":"` + strings.Repeat("a", maxJSONRequestBytes) + `"}`
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/routes", body, cfg.Auth.AdminToken))
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized POST status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestJSONMutationChecksEntireBodyBeforeSaving(t *testing.T) {
	cfg := settingsTestConfig()
	const body = `{"hostname":"app.example.test","protocol":"http","port":80}`
	for _, tc := range []struct {
		tail string
		want int
	}{
		{`{}`, http.StatusBadRequest},
		{`x`, http.StatusBadRequest},
		{strings.Repeat(" ", maxJSONRequestBytes-len(body)+1), http.StatusRequestEntityTooLarge},
		{" \n", http.StatusCreated},
	} {
		store := routes.NewStore("")
		res := httptest.NewRecorder()
		NewServer(Options{Config: cfg, Store: store}).Handler().ServeHTTP(res, authenticatedRequest("POST", "/api/listeners", body+tc.tail, cfg.Auth.AdminToken))
		if res.Code != tc.want || store.Pending() != (tc.want == http.StatusCreated) {
			t.Fatalf("tail length=%d: code=%d pending=%v", len(tc.tail), res.Code, store.Pending())
		}
	}
}

func TestResponsesIncludeSecurityHeaders(t *testing.T) {
	cfg := settingsTestConfig()
	handler := NewServer(Options{Config: cfg, Store: routes.NewStore("")}).Handler()
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/", nil),
		httptest.NewRequest(http.MethodGet, "/api/routes", nil),
		authenticatedRequest(http.MethodGet, "/api/routes", "", cfg.Auth.AdminToken),
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		header := response.Header()
		if header.Get("X-Content-Type-Options") != "nosniff" || header.Get("X-Frame-Options") != "DENY" || header.Get("Referrer-Policy") != "no-referrer" || !strings.Contains(header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Fatalf("%s %s status %d missing security headers: %#v", request.Method, request.URL.Path, response.Code, header)
		}
		if strings.HasPrefix(request.URL.Path, "/api/") && header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s Cache-Control = %q, want no-store", request.Method, request.URL.Path, header.Get("Cache-Control"))
		}
	}
}

func TestFindContainerRequiresExactOrUnambiguousLongPrefix(t *testing.T) {
	containers := []model.ContainerService{
		{ID: "0123456789abcdef0000", Name: "first"},
		{ID: "0123456789abcdef1111", Name: "second"},
		{ID: "fedcba9876543210ffff", Name: "third"},
	}
	for _, test := range []struct {
		id   string
		want string
	}{
		{id: "", want: ""},
		{id: "fed", want: ""},
		{id: "0123456789abcdef", want: ""},
		{id: "fedcba987654", want: "third"},
		{id: "0123456789abcdef1111", want: "second"},
		{id: "first", want: "first"},
	} {
		container, ok := findContainer(containers, test.id)
		if ok != (test.want != "") || container.Name != test.want {
			t.Fatalf("findContainer(%q) = %q, %t; want %q", test.id, container.Name, ok, test.want)
		}
	}
}
