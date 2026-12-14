package reconcile

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aidockerfarm/gateway/internal/model"
	"github.com/aidockerfarm/gateway/internal/routes"
)

type Renderer interface {
	Render([]model.RouteConfig) ([]byte, error)
}

type CertificateUpdater interface {
	UpdateCertificate(model.CertificateConfig)
}

type ConfigUpdater interface {
	UpdateConfig(model.AppConfig)
}

type Loader interface {
	Load(context.Context, []byte) error
	Config(context.Context) ([]byte, error)
}

type Discoverer interface {
	Discover(context.Context) ([]model.ContainerService, []model.RouteConfig, error)
}

type AzureManager interface {
	Reconcile(context.Context, []model.RouteConfig) model.AzureResult
}

type HealthChecker interface {
	Check(context.Context, []model.RouteConfig) []model.RouteHealthStatus
}

type AuditLogger interface {
	Record(context.Context, string, map[string]any) error
}

type Options struct {
	Config        model.AppConfig
	Store         *routes.Store
	Discoverer    Discoverer
	AzureManager  AzureManager
	HealthChecker HealthChecker
	AuditLogger   AuditLogger
	Renderer      Renderer
	Loader        Loader
	Logger        *slog.Logger
}

type Reconciler struct {
	cfg            model.AppConfig
	store          *routes.Store
	discoverer     Discoverer
	azureManager   AzureManager
	healthChecker  HealthChecker
	auditLogger    AuditLogger
	renderer       Renderer
	loader         Loader
	logger         *slog.Logger
	syncMu         sync.Mutex
	azureMu        sync.Mutex
	lastDiscovered []model.RouteConfig
	discoveryKnown bool
	mu             sync.RWMutex
	generation     uint64
	cancelChecks   context.CancelFunc
	last           model.ReconcileResult
	confirmation   model.RuntimeConfirmation
}

func New(options Options) *Reconciler {
	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}
	reconciler := &Reconciler{cfg: options.Config, store: options.Store, discoverer: options.Discoverer, azureManager: options.AzureManager, healthChecker: options.HealthChecker, auditLogger: options.AuditLogger, renderer: options.Renderer, loader: options.Loader, logger: logger}
	return reconciler
}

func (r *Reconciler) Run(ctx context.Context) {
	_ = r.SyncWithoutPendingRoutingChanges(ctx)
	interval := time.Duration(r.configSnapshot().ReconcileIntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = r.SyncWithoutPendingRoutingChanges(ctx)
		}
	}
}

func (r *Reconciler) RoutingChangesPending() bool {
	return r.store.Pending()
}

func (r *Reconciler) WithRuntimeConfig(ctx context.Context, inspect func([]byte) error) error {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.loader == nil {
		return fmt.Errorf("active Caddy configuration is unavailable")
	}
	data, err := r.loader.Config(ctx)
	if err != nil {
		return err
	}
	return inspect(data)
}

func (r *Reconciler) Sync(ctx context.Context) model.ReconcileResult {
	return r.sync(ctx, false, nil, nil, nil)
}

func (r *Reconciler) SyncWithoutPendingRoutingChanges(ctx context.Context) model.ReconcileResult {
	return r.sync(ctx, true, nil, nil, nil)
}

// SyncSnapshot loads the exact reviewed explicit resources, including a rollback
// target that must not become desired or applied until the load succeeds.
func (r *Reconciler) SyncSnapshot(ctx context.Context, cfg *model.AppConfig, snapshot routes.Snapshot, commit func(routes.Snapshot) error) model.ReconcileResult {
	return r.sync(ctx, false, cfg, &snapshot, commit)
}

func (r *Reconciler) SyncConfigWithCommit(ctx context.Context, cfg model.AppConfig, commit func() error) model.ReconcileResult {
	return r.sync(ctx, true, &cfg, nil, func(routes.Snapshot) error { return commit() })
}

func (r *Reconciler) sync(ctx context.Context, preservePendingRoutes bool, candidate *model.AppConfig, target *routes.Snapshot, commit func(routes.Snapshot) error) model.ReconcileResult {
	r.syncMu.Lock()
	locked := true
	defer func() {
		if locked {
			r.syncMu.Unlock()
		}
	}()
	r.mu.Lock()
	if r.cancelChecks != nil {
		r.cancelChecks()
	}
	checksContext, cancel := context.WithCancel(ctx)
	defer cancel()
	r.cancelChecks = cancel
	r.generation++
	generation := r.generation
	r.mu.Unlock()

	started := time.Now().UTC()
	previousConfig := r.configSnapshot()
	previous := r.store.AppliedSnapshot()
	var previousRuntime []byte
	transaction := candidate != nil || !preservePendingRoutes
	if transaction {
		var err error
		previousRuntime, err = r.loader.Config(ctx)
		if err == nil && len(previousRuntime) == 0 {
			err = fmt.Errorf("empty configuration")
		}
		if err != nil {
			r.markUnconfirmed()
			return r.finish(model.ReconcileResult{StartedAt: started, Profile: string(previousConfig.Profile), RuntimeUnconfirmed: true, Error: "read previous runtime configuration: " + err.Error()}, generation)
		}
	}
	if candidate != nil {
		r.UpdateConfig(*candidate)
	}
	cfg := r.configSnapshot()
	var snapshot routes.Snapshot
	switch {
	case preservePendingRoutes:
		snapshot = previous
	case target != nil:
		snapshot = *target
	default:
		snapshot = r.store.DesiredSnapshot()
	}
	explicitRoutes := snapshot.Routes
	result := model.ReconcileResult{StartedAt: started, Profile: string(cfg.Profile), ExplicitRoutes: len(explicitRoutes)}
	restoreRuntime := func() {
		if candidate != nil {
			r.UpdateConfig(previousConfig)
		}
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		rollbackErr := r.loader.Load(rollbackCtx, previousRuntime)
		if rollbackErr != nil {
			result.Error += fmt.Sprintf("; restore previous runtime configuration: %v", rollbackErr)
			r.markUnconfirmed()
			result.RuntimeUnconfirmed = true
		} else {
			result.CaddyLoaded = false
			result.RuntimeUnconfirmed = r.RuntimeConfirmation().Unconfirmed
		}
	}

	allRoutes := append([]model.RouteConfig{}, explicitRoutes...)
	var discovered []model.RouteConfig
	if r.discoverer != nil {
		_, discoveredRoutes, err := r.discoverer.Discover(ctx)
		if err != nil {
			discoveredRoutes = r.lastDiscovered
			result.DiscoveryWarning = "Docker discovery failed before the first successful sample"
			if r.discoveryKnown {
				result.DiscoveryWarning = "Docker discovery failed; using the last successful sample"
			}
			r.logger.Warn(result.DiscoveryWarning, "error", err, "routes", len(discoveredRoutes))
		}
		discovered = discoveredRoutes
		result.DiscoveredRoutes = len(discoveredRoutes)
		allRoutes = append(allRoutes, discoveredRoutes...)
	}

	rendered, err := r.renderer.Render(allRoutes)
	if err != nil {
		if candidate != nil {
			r.UpdateConfig(previousConfig)
		}
		result.Error = err.Error()
		return r.finish(result, generation)
	}
	if err := r.loader.Load(ctx, rendered); err != nil {
		result.Error = err.Error()
		if transaction {
			restoreRuntime()
		} else {
			r.markUnconfirmed()
			result.RuntimeUnconfirmed = true
		}
		return r.finish(result, generation)
	}
	allRoutes, _ = cfg.Control.BusinessRoutes(allRoutes)
	for _, route := range allRoutes {
		if route.Enabled {
			result.AppliedRoutes++
		}
	}
	result.CaddyLoaded = true
	if commit == nil && !preservePendingRoutes {
		commit = r.store.MarkApplied
	}
	if commit != nil {
		if err := commit(snapshot); err != nil {
			result.Error = fmt.Sprintf("persist applied configuration: %v", err)
			restoreRuntime()
			return r.finish(result, generation)
		}
	}
	result.Committed = true
	r.mu.Lock()
	if r.discoverer != nil && result.DiscoveryWarning == "" {
		r.lastDiscovered = append([]model.RouteConfig(nil), discovered...)
		r.discoveryKnown = true
	}
	now := time.Now().UTC()
	var lastHealth []model.RouteHealthStatus
	if rev := r.confirmation.ConfirmedRevision; rev != nil && *rev == snapshot.Revision {
		lastHealth = r.confirmation.RouteHealth
	}
	revision := snapshot.Revision
	r.confirmation = model.RuntimeConfirmation{ConfirmedRevision: &revision, ConfirmedAt: &now, RouteHealth: lastHealth}
	r.mu.Unlock()
	locked = false
	r.syncMu.Unlock()
	if r.healthChecker != nil {
		result.RouteHealth = r.healthChecker.Check(checksContext, allRoutes)
		result.HealthChecks = len(result.RouteHealth)
		for _, status := range result.RouteHealth {
			if !status.Healthy {
				result.UnhealthyRoutes++
			}
		}
		r.mu.Lock()
		if r.generation == generation {
			r.confirmation.RouteHealth = result.RouteHealth
			r.store.SetRuntimeStatus(result.RouteHealth)
		}
		r.mu.Unlock()
	}
	if result.DiscoveryWarning != "" && (cfg.Azure.Enabled || r.azureManager != nil) {
		// A missing or stale inventory cannot justify removing cloud resources.
		result.Azure = model.AzureResult{Enabled: true, Error: "Azure reconciliation deferred until Docker discovery succeeds"}
		result.Error = result.Azure.Error
	} else if r.azureManager != nil {
		r.azureMu.Lock()
		if checksContext.Err() == nil {
			result.Azure = r.azureRoutes(checksContext, cfg, allRoutes)
		}
		r.azureMu.Unlock()
		if result.Azure.Error != "" {
			result.Error = result.Azure.Error
			return r.finish(result, generation)
		}
	} else if cfg.Azure.Enabled {
		result.Azure = model.AzureResult{Enabled: true, Error: "Azure reconciliation is configured but its manager is unavailable; check startup logs"}
		result.Error = result.Azure.Error
	}
	return r.finish(result, generation)
}

func (r *Reconciler) azureRoutes(ctx context.Context, cfg model.AppConfig, routes []model.RouteConfig) model.AzureResult {
	return r.azureManager.Reconcile(ctx, cfg.Control.CloudRoutes(routes))
}

func (r *Reconciler) markUnconfirmed() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.confirmation.ConfirmedRevision = nil
	r.confirmation.Unconfirmed = true
	r.confirmation.RouteHealth = nil
}

func (r *Reconciler) RuntimeConfirmation() model.RuntimeConfirmation {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.confirmation
}

func (r *Reconciler) DiscoveredSnapshot() []model.RouteConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]model.RouteConfig(nil), r.lastDiscovered...)
}

func (r *Reconciler) UpdateCertificate(cert model.CertificateConfig) {
	r.mu.Lock()
	r.cfg.Gateway.Certificate = cert
	r.mu.Unlock()
	if updater, ok := r.renderer.(CertificateUpdater); ok {
		updater.UpdateCertificate(cert)
	}
}

func (r *Reconciler) UpdateConfig(cfg model.AppConfig) {
	r.mu.Lock()
	r.cfg = cfg
	r.mu.Unlock()
	if updater, ok := r.renderer.(ConfigUpdater); ok {
		updater.UpdateConfig(cfg)
	}
}

func (r *Reconciler) configSnapshot() model.AppConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg
}

func (r *Reconciler) Last() model.ReconcileResult {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.last
}

func (r *Reconciler) finish(result model.ReconcileResult, generation uint64) model.ReconcileResult {
	result.FinishedAt = time.Now().UTC()
	result.Duration = result.FinishedAt.Sub(result.StartedAt)
	r.mu.Lock()
	if r.generation == generation {
		r.last = result
	}
	r.mu.Unlock()
	if r.auditLogger != nil {
		if err := r.auditLogger.Record(context.Background(), "reconcile.complete", map[string]any{
			"profile":         result.Profile,
			"appliedRoutes":   result.AppliedRoutes,
			"healthChecks":    result.HealthChecks,
			"unhealthyRoutes": result.UnhealthyRoutes,
			"caddyLoaded":     result.CaddyLoaded,
			"dnsRecords":      result.Azure.DNSRecords,
			"dnsDeleted":      result.Azure.DNSDeleted,
			"nsgRules":        result.Azure.NSGRules,
			"nsgDeleted":      result.Azure.NSGDeleted,
			"error":           result.Error,
		}); err != nil {
			r.logger.Warn("write audit event failed", "error", err)
		}
	}
	if result.Error != "" {
		r.logger.Warn("reconcile failed", "error", result.Error)
		return result
	}
	r.logger.Info("reconcile complete", "routes", result.AppliedRoutes)
	return result
}
