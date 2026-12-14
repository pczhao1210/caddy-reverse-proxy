package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aidockerfarm/gateway/internal/api"
	"github.com/aidockerfarm/gateway/internal/audit"
	gatewayazure "github.com/aidockerfarm/gateway/internal/azure"
	"github.com/aidockerfarm/gateway/internal/caddy"
	"github.com/aidockerfarm/gateway/internal/certificate"
	"github.com/aidockerfarm/gateway/internal/config"
	"github.com/aidockerfarm/gateway/internal/docker"
	"github.com/aidockerfarm/gateway/internal/health"
	"github.com/aidockerfarm/gateway/internal/logs"
	"github.com/aidockerfarm/gateway/internal/reconcile"
	"github.com/aidockerfarm/gateway/internal/routes"
)

func main() {
	runtimeLogs := logs.NewStore(1000)
	logger := slog.New(slog.NewJSONHandler(io.MultiWriter(os.Stdout, runtimeLogs.Writer("gateway", "info")), &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		logger.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	store := routes.NewStore(cfg.RoutesFile)
	if err := store.Load(); err != nil {
		logger.Error("failed to load routes", "error", err)
		os.Exit(1)
	}
	auditLogger := audit.NewLogger(cfg.Audit, logger.With("component", "audit"))

	renderer := caddy.NewRenderer(cfg)
	initialConfig, err := renderer.Render(store.AppliedSnapshot().Routes)
	if err != nil {
		logger.Error("failed to render initial caddy config", "error", err)
		os.Exit(1)
	}

	manager := caddy.NewManager(cfg.Gateway, logger.With("component", "caddy"))
	manager.SetOutput(
		io.MultiWriter(os.Stdout, runtimeLogs.Writer("caddy/stdout", "info")),
		io.MultiWriter(os.Stderr, runtimeLogs.Writer("caddy/stderr", "error")),
	)
	if err := manager.Start(ctx, initialConfig); err != nil {
		logger.Error("caddy runtime did not start", "error", err)
		os.Exit(1)
	}
	defer manager.Stop()

	var dockerDiscoverer *docker.Discoverer
	if cfg.Docker.Enabled {
		dockerDiscoverer = docker.NewDiscoverer(cfg.Docker, logger.With("component", "docker"))
	}
	var reconcileDiscoverer reconcile.Discoverer
	var apiDiscoverer api.Discoverer
	if dockerDiscoverer != nil {
		reconcileDiscoverer = dockerDiscoverer
		apiDiscoverer = dockerDiscoverer
	}

	var azureManager reconcile.AzureManager
	if cfg.Azure.Enabled {
		manager, err := gatewayazure.NewManager(cfg, logger.With("component", "azure"))
		if err != nil {
			logger.Warn("azure manager did not start; Azure reconciliation will be disabled", "error", err)
		} else {
			azureManager = manager
		}
	}
	var azurePermissionChecker api.AzurePermissionChecker
	permissionChecker, err := gatewayazure.NewPermissionChecker()
	if err != nil {
		logger.Warn("Azure permission checker did not start", "error", err)
	} else {
		azurePermissionChecker = permissionChecker
	}

	caddyClient := caddy.NewClient(cfg.Gateway.CaddyAdminEndpoint)
	var healthChecker reconcile.HealthChecker
	if cfg.Health.Enabled {
		healthChecker = health.NewChecker(cfg.Health)
	}
	reconciler := reconcile.New(reconcile.Options{
		Config:        cfg,
		Store:         store,
		Discoverer:    reconcileDiscoverer,
		AzureManager:  azureManager,
		HealthChecker: healthChecker,
		AuditLogger:   auditLogger,
		Renderer:      renderer,
		Loader:        caddyClient,
		Logger:        logger.With("component", "reconcile"),
	})
	go reconciler.Run(ctx)

	apiServer := api.NewServer(api.Options{
		Config:                 cfg,
		Store:                  store,
		Discoverer:             apiDiscoverer,
		Reconciler:             reconciler,
		Runtime:                manager,
		AuditLog:               auditLogger,
		CertificateStore:       config.NewCertificateStore(cfg.Gateway.CertificateFile),
		CertificateInspector:   certificate.NewInspector(cfg.Gateway.CaddyDataDir),
		SettingsStore:          config.NewSettingsStore(config.SettingsPath(cfg)),
		AzurePermissionChecker: azurePermissionChecker,
		RuntimeLogs:            runtimeLogs,
		Logger:                 logger.With("component", "api"),
	})

	server := &http.Server{
		Addr:              cfg.Control.Listen,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Configuration archives are capped at 8 MiB; 60s accommodates slow links
		// without letting idle request bodies hold connections indefinitely.
		ReadTimeout:    60 * time.Second,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 64 << 10,
	}

	logger.Info("starting management server", "addr", cfg.Control.Listen, "profile", cfg.Profile)
	runtimeErr := supervise(ctx, server, manager.Done())
	if runtimeErr != nil {
		logger.Error("gateway service failed; shutting down", "error", runtimeErr)
	}
	stop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Warn("management server shutdown failed", "error", err)
	}
	if runtimeErr != nil {
		manager.Stop()
		os.Exit(1)
	}
}

func supervise(ctx context.Context, server *http.Server, caddyDone <-chan error) error {
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.ListenAndServe() }()
	select {
	case <-ctx.Done():
		return nil
	case err := <-serverDone:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("management server: %w", err)
	case err := <-caddyDone:
		return fmt.Errorf("required Caddy runtime exited: %w", err)
	}
}
