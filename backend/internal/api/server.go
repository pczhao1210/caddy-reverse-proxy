package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/aidockerfarm/gateway/internal/audit"
	"github.com/aidockerfarm/gateway/internal/auth"
	"github.com/aidockerfarm/gateway/internal/azure"
	"github.com/aidockerfarm/gateway/internal/certificate"
	appconfig "github.com/aidockerfarm/gateway/internal/config"
	"github.com/aidockerfarm/gateway/internal/logs"
	"github.com/aidockerfarm/gateway/internal/model"
	"github.com/aidockerfarm/gateway/internal/routes"
	uiassets "github.com/aidockerfarm/gateway/internal/ui"
)

type Discoverer interface {
	Discover(context.Context) ([]model.ContainerService, []model.RouteConfig, error)
}

type Reconciler interface {
	SyncSnapshot(context.Context, *model.AppConfig, routes.Snapshot, func(routes.Snapshot) error) model.ReconcileResult
	SyncWithoutPendingRoutingChanges(context.Context) model.ReconcileResult
	SyncConfigWithCommit(context.Context, model.AppConfig, func() error) model.ReconcileResult
	Last() model.ReconcileResult
}

type RuntimeStatus interface {
	Ready() bool
	LastError() error
}

type CertificateStore interface {
	Backup() (func() error, error)
	Save(model.CertificateConfig) error
}

type CertificateInspector interface {
	Inspect(float64) (certificate.Snapshot, error)
}

type SettingsStore interface {
	Backup() (func() error, error)
	Load() (appconfig.Settings, bool, error)
	Save(appconfig.Settings) error
}

type AzurePermissionChecker interface {
	Check(context.Context, model.AzureConfig) (azure.PermissionCheckResult, error)
}

type RuntimeLogStore interface {
	ReadLast(int) []logs.Entry
}

type Options struct {
	Config                 model.AppConfig
	Store                  *routes.Store
	Discoverer             Discoverer
	Reconciler             Reconciler
	Runtime                RuntimeStatus
	AuditLog               AuditLog
	CertificateStore       CertificateStore
	CertificateInspector   CertificateInspector
	SettingsStore          SettingsStore
	AzurePermissionChecker AzurePermissionChecker
	RuntimeLogs            RuntimeLogStore
	Logger                 *slog.Logger
}

type Server struct {
	mu                     sync.RWMutex
	mutationMu             sync.Mutex
	reviewInstance         string
	reviewGeneration       uint64
	certSample             certificateSample
	certSampleEpoch        uint64
	build                  buildIdentity
	configurationMu        sync.Mutex
	cfg                    model.AppConfig
	configurationDraft     *configurationImportDraft
	store                  *routes.Store
	discoverer             Discoverer
	reconciler             Reconciler
	runtime                RuntimeStatus
	auditLog               AuditLog
	certificateStore       CertificateStore
	certificateInspector   CertificateInspector
	settingsStore          SettingsStore
	azurePermissionChecker AzurePermissionChecker
	runtimeLogs            RuntimeLogStore
	logger                 *slog.Logger
}

type AuditLog interface {
	Record(context.Context, string, map[string]any) error
	ReadLast(int) ([]audit.Event, error)
}

func NewServer(options Options) *Server {
	return &Server{cfg: options.Config, reviewInstance: rand.Text(), build: currentBuild(), store: options.Store, discoverer: options.Discoverer, reconciler: options.Reconciler, runtime: options.Runtime, auditLog: options.AuditLog, certificateStore: options.CertificateStore, certificateInspector: options.CertificateInspector, settingsStore: options.SettingsStore, azurePermissionChecker: options.AzurePermissionChecker, runtimeLogs: options.RuntimeLogs, logger: options.Logger}
}

func (s *Server) Handler() http.Handler {
	root := http.NewServeMux()
	root.HandleFunc("/healthz", s.handleReady)
	root.HandleFunc("/livez", s.handleLive)
	root.HandleFunc("/readyz", s.handleReady)

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("/api/status", s.handleStatus)
	apiMux.HandleFunc("/api/listeners", s.handleListeners)
	apiMux.HandleFunc("/api/listeners/", s.handleListenerByID)
	apiMux.HandleFunc("/api/backend-pools", s.handleBackendPools)
	apiMux.HandleFunc("/api/backend-pools/", s.handleBackendPoolByID)
	apiMux.HandleFunc("/api/routing-rules", s.handleRoutingRules)
	apiMux.HandleFunc("/api/routing-rules/", s.handleRoutingRuleByID)
	apiMux.HandleFunc("/api/routes", s.handleRoutes)
	apiMux.HandleFunc("/api/routes/", s.handleRouteByID)
	apiMux.HandleFunc("/api/discovery/bind", s.handleBindContainer)
	apiMux.HandleFunc("/api/discovery/containers", s.handleContainers)
	apiMux.HandleFunc("/api/reconcile", s.handleReconcile)
	apiMux.HandleFunc("/api/reconcile/retry", s.handleRetryApplied)
	apiMux.HandleFunc("/api/changes", s.handlePreview)
	apiMux.HandleFunc("/api/changes/apply", s.handleReviewedChange)
	apiMux.HandleFunc("/api/changes/discard", s.handleReviewedChange)
	apiMux.HandleFunc("/api/certificate", s.handleCertificate)
	apiMux.HandleFunc("/api/certificate/refresh", s.handleCertificateRefresh)
	apiMux.HandleFunc("/api/certificate/archive", s.handleCertificateArchive)
	apiMux.HandleFunc("/api/config", s.handleConfig)
	apiMux.HandleFunc("/api/settings", s.handleSettings)
	apiMux.HandleFunc("/api/settings/configuration", s.handleConfigurationBundle)
	apiMux.HandleFunc("/api/settings/security", s.handleSecuritySettings)
	apiMux.HandleFunc("/api/settings/system", s.handleSystemSettings)
	apiMux.HandleFunc("/api/settings/azure/permissions", s.handleAzurePermissions)
	apiMux.HandleFunc("/api/audit", s.handleAudit)
	apiMux.HandleFunc("/api/logs", s.handleLogs)
	root.Handle("/api/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		auth.Middleware(s.configSnapshot().Auth, apiMux).ServeHTTP(w, r)
	}))

	root.Handle("/", uiassets.Handler())
	return withSecurityHeaders(root)
}

// Read request bodies before locking, then recheck credentials after waiting.
// The commit callback can release early; the deferred release covers failures.
func (s *Server) beginMutation(w http.ResponseWriter, r *http.Request, body any) func() {
	if body != nil && !decodeJSONBody(w, r, body) {
		return nil
	}
	s.mutationMu.Lock()
	if !auth.Authorize(s.configSnapshot().Auth, w, r) {
		s.mutationMu.Unlock()
		return nil
	}
	if err := r.Context().Err(); err != nil {
		s.mutationMu.Unlock()
		writeError(w, http.StatusRequestTimeout, err.Error())
		return nil
	}
	return sync.OnceFunc(s.mutationMu.Unlock)
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Frame-Options", "DENY")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
		next.ServeHTTP(w, r)
	})
}

const maxJSONRequestBytes = 1 << 20

func decodeJSONBody(w http.ResponseWriter, r *http.Request, destination any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONRequestBytes))
	if err := decodeOne(decoder, destination); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds the 1 MiB limit")
			return false
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

func decodeOne(decoder *json.Decoder, destination any) error {
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var extra json.RawMessage
	switch err := decoder.Decode(&extra); err {
	case io.EOF:
		return nil
	case nil:
		return errors.New("expected a single JSON value")
	default:
		return err
	}
}

func (s *Server) handleLive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "alive", "profile": s.configSnapshot().Profile})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	response := map[string]any{"status": "not_ready", "profile": s.configSnapshot().Profile, "caddyReady": false}
	if s.runtime == nil {
		response["error"] = "caddy runtime status is unavailable"
		writeJSON(w, http.StatusServiceUnavailable, response)
		return
	}
	if !s.runtime.Ready() {
		if err := s.runtime.LastError(); err != nil {
			response["error"] = err.Error()
		}
		writeJSON(w, http.StatusServiceUnavailable, response)
		return
	}
	response["status"] = "ready"
	response["caddyReady"] = true
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cfg := s.configSnapshot()
	draft := s.configurationImportDraftSnapshot()
	certificatePolicy := cfg.Gateway.Certificate
	if draft != nil {
		certificatePolicy = draft.CertificatePolicy
	}
	desired, applied, previous := s.store.Versions()
	writeJSON(w, http.StatusOK, map[string]any{
		"profile":                    cfg.Profile,
		"deploymentMode":             cfg.DeploymentMode,
		"listeners":                  desired.Resources.Listeners,
		"backendPools":               desired.Resources.BackendPools,
		"routingRules":               desired.Resources.RoutingRules,
		"routes":                     desired.Routes,
		"routing":                    routingStatus(desired, applied, previous, draft),
		"runtime":                    s.runtimeOverview(),
		"routingChangesPending":      desired.Revision != applied.Revision || draft != nil,
		"configurationImportPending": draft != nil,
		"lastReconcile":              s.reconciler.Last(),
		"azure":                      azure.StatusForConfig(cfg),
		"docker":                     s.dockerStatus(),
		"certificate":                certificateStatusWithPolicy(cfg, certificatePolicy),
		"security":                   cfg.Security,
		"health":                     cfg.Health,
		"audit":                      map[string]any{"enabled": cfg.Audit.Enabled, "file": cfg.Audit.File},
	})
}

func (s *Server) handleRoutes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"routes": s.store.List()})
	case http.MethodPost:
		var route model.RouteConfig
		release := s.beginMutation(w, r, &route)
		if release == nil {
			return
		}
		defer release()
		if s.rejectManagementPort(w, route.ListenerPort) {
			return
		}
		created, err := s.store.Add(route)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeDraft(w, http.StatusCreated, "route.create", map[string]any{"routeId": created.ID, "host": created.Host, "exposure": created.Exposure}, "route", created)
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleRouteByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/routes/")
	if id == "" {
		writeError(w, http.StatusBadRequest, "route id is required")
		return
	}
	switch r.Method {
	case http.MethodPut:
		var route model.RouteConfig
		release := s.beginMutation(w, r, &route)
		if release == nil {
			return
		}
		defer release()
		if s.rejectManagementPort(w, route.ListenerPort) {
			return
		}
		route.ID = id
		updated, err := s.store.Replace(route)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeDraft(w, http.StatusOK, "route.update", map[string]any{"routeId": updated.ID, "host": updated.Host, "exposure": updated.Exposure}, "route", updated)
	case http.MethodDelete:
		release := s.beginMutation(w, r, nil)
		if release == nil {
			return
		}
		defer release()
		if err := s.store.Delete(id); err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		s.writeDraft(w, http.StatusOK, "route.delete", map[string]any{"routeId": id}, "deleted", id)
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleReconcile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	release := s.beginMutation(w, r, nil)
	if release == nil {
		return
	}
	defer release()
	writeJSON(w, http.StatusOK, s.publishSnapshot(r.Context(), "apply", s.store.DesiredSnapshot(), s.configurationImportDraftSnapshot(), release))
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	safe := s.configSnapshot()
	safe.Auth.AdminToken = ""
	safe.Auth.AdminTokens = nil
	safe.Auth.ProtectedRoutes.AdditionalHeaderValue = ""
	safe.Gateway.Certificate.DNSChallenge.Azure.ClientSecret = ""
	writeJSON(w, http.StatusOK, safe)
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if s.auditLog == nil {
		writeJSON(w, http.StatusOK, map[string]any{"events": []audit.Event{}})
		return
	}
	limit := 100
	if value := r.URL.Query().Get("limit"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	events, err := s.auditLog.ReadLast(limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	limit := 200
	if value := r.URL.Query().Get("limit"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil && parsed > 0 && parsed <= 1000 {
			limit = parsed
		}
	}
	entries := []logs.Entry{}
	if s.runtimeLogs != nil {
		entries = s.runtimeLogs.ReadLast(limit)
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) audit(event string, fields map[string]any) {
	if s.auditLog == nil {
		return
	}
	if err := s.auditLog.Record(context.Background(), event, fields); err != nil && s.logger != nil {
		s.logger.Warn("write audit event failed", "error", err)
	}
}

func (s *Server) configSnapshot() model.AppConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": message})
}

func methodNotAllowed(w http.ResponseWriter) {
	writeError(w, http.StatusMethodNotAllowed, "method not allowed")
}
