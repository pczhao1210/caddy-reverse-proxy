package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/aidockerfarm/gateway/internal/certificate"
	appconfig "github.com/aidockerfarm/gateway/internal/config"
	"github.com/aidockerfarm/gateway/internal/model"
)

func (s *Server) withCertificateConfig(ctx context.Context, check func([]byte) error) error {
	if s.runtime != nil && !s.runtime.Ready() {
		return fmt.Errorf("Caddy runtime is not ready")
	}
	reader, ok := s.reconciler.(interface {
		WithRuntimeConfig(context.Context, func([]byte) error) error
	})
	if !ok {
		return fmt.Errorf("active Caddy configuration is unavailable")
	}
	return reader.WithRuntimeConfig(ctx, check)
}

func (s *Server) handleCertificateArchive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var request struct {
		ID          string `json:"id"`
		Fingerprint string `json:"fingerprintSha256"`
		Confirm     bool   `json:"confirm"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decodeOne(decoder, &request); err != nil || !request.Confirm || len(request.ID) != 64 || len(request.Fingerprint) != 64 {
		writeError(w, http.StatusBadRequest, "certificate ID, fingerprint and explicit confirmation are required")
		return
	}
	release := s.beginMutation(w, r, nil)
	if release == nil {
		return
	}
	defer release()
	if s.rejectWhileConfigurationImportPending(w) {
		return
	}
	archiver, ok := s.certificateInspector.(interface {
		Archive(context.Context, string, string, []byte) (certificate.ArchiveResult, error)
	})
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "certificate archive is unavailable")
		return
	}
	var result certificate.ArchiveResult
	err := s.withCertificateConfig(r.Context(), func(data []byte) error {
		var err error
		result, err = archiver.Archive(r.Context(), request.ID, request.Fingerprint, data)
		return err
	})
	if err != nil {
		s.audit("certificate.archive.rejected", map[string]any{"id": request.ID})
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	s.audit("certificate.archive", map[string]any{"id": result.ID, "directory": result.Directory})
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleCertificate(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg := s.configSnapshot()
		certificatePolicy := s.desiredCertificatePolicy(cfg.Gateway.Certificate)
		writeJSON(w, http.StatusOK, s.certificateResponse(r.Context(), certificateWithAzureDefaults(certificatePolicy, cfg.Azure)))
	case http.MethodPut:
		var cert model.CertificateConfig
		release := s.beginMutation(w, r, &cert)
		if release == nil {
			return
		}
		defer release()
		if s.rejectWhileConfigurationImportPending(w) {
			return
		}
		cfg := s.configSnapshot()
		current := cfg.Gateway.Certificate
		if cert.DNSChallenge.Provider == "azure" && strings.EqualFold(cert.DNSChallenge.Azure.Authentication, "appRegistration") && cert.DNSChallenge.Azure.ClientSecret == "" {
			cert.DNSChallenge.Azure.ClientSecret = current.DNSChallenge.Azure.ClientSecret
		}
		cert = certificateWithAzureDefaults(cert, cfg.Azure)
		cert = appconfig.NormalizeCertificateConfig(cert)
		if err := appconfig.ValidateCertificateConfig(cert); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if s.certificateStore == nil {
			writeError(w, http.StatusInternalServerError, "certificate persistence is unavailable")
			return
		}
		cfg.Gateway.Certificate = cert
		result, ok := s.commitLiveConfig(w, r, cfg, release, func() error { return s.certificateStore.Save(cert) })
		if !ok {
			return
		}
		s.audit("certificate.update", map[string]any{"issuer": cert.Issuer, "emailConfigured": cert.Email != "", "staging": cert.Staging, "customCA": cert.CADirectory != "", "subjects": len(cert.Subjects), "dnsProvider": cert.DNSChallenge.Provider})
		writeJSON(w, http.StatusOK, map[string]any{"certificate": s.certificateResponse(r.Context(), cert), "reconcile": result})
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleCertificateRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	release := s.beginMutation(w, r, nil)
	if release == nil {
		return
	}
	defer release()
	if s.rejectWhileConfigurationImportPending(w) {
		return
	}
	cert := s.configSnapshot().Gateway.Certificate
	s.audit("certificate.refresh", map[string]any{"issuer": certificateIssuerName(cert), "emailConfigured": cert.Email != "", "staging": cert.Staging})
	release()
	reconcile := s.reconciler.SyncWithoutPendingRoutingChanges(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"certificate": s.certificateResponse(r.Context(), s.configSnapshot().Gateway.Certificate), "reconcile": reconcile})
}

func certificateStatusWithPolicy(cfg model.AppConfig, cert model.CertificateConfig) map[string]any {
	return map[string]any{
		"issuer":             certificateIssuerName(cert),
		"emailConfigured":    cert.Email != "",
		"staging":            cert.Staging,
		"caDirectory":        cert.CADirectory,
		"subjects":           cert.Subjects,
		"renewalWindowRatio": cert.RenewalWindowRatio,
		"dnsProvider":        cert.DNSChallenge.Provider,
		"persisted":          cfg.Gateway.CertificateFile != "",
	}
}

func certificateConfigResponse(cert model.CertificateConfig) map[string]any {
	cert = appconfig.NormalizeCertificateConfig(cert)
	azure := cert.DNSChallenge.Azure
	return map[string]any{
		"issuer":             cert.Issuer,
		"email":              cert.Email,
		"emailConfigured":    cert.Email != "",
		"staging":            cert.Staging,
		"caDirectory":        cert.CADirectory,
		"subjects":           cert.Subjects,
		"renewalWindowRatio": cert.RenewalWindowRatio,
		"dnsChallenge": map[string]any{
			"provider": cert.DNSChallenge.Provider,
			"azure": map[string]any{
				"subscriptionId":         azure.SubscriptionID,
				"resourceGroup":          azure.ResourceGroup,
				"authentication":         azure.Authentication,
				"tenantId":               azure.TenantID,
				"clientId":               azure.ClientID,
				"clientSecretConfigured": azure.ClientSecret != "",
			},
		},
		"runtimeOnly": false,
		"persisted":   true,
	}
}

func (s *Server) certificateResponse(ctx context.Context, cert model.CertificateConfig) map[string]any {
	response := certificateConfigResponse(cert)
	runtime := map[string]any{
		"available":    s.certificateInspector != nil,
		"certificates": []certificate.Status{},
	}
	if s.certificateInspector != nil {
		var managed []string
		s.mu.RLock()
		epoch, liveRatio := s.certSampleEpoch, s.cfg.Gateway.Certificate.RenewalWindowRatio
		s.mu.RUnlock()
		snapshot, err := s.certificateInspector.Inspect(liveRatio)
		if err != nil {
			runtime["available"] = false
			runtime["error"] = err.Error()
		} else {
			policyErr := s.withCertificateConfig(ctx, func(data []byte) error {
				policy, err := certificate.ParsePolicy(data, snapshot.StorageDirectory)
				if err != nil {
					return err
				}
				certificate.Classify(&snapshot, policy)
				managed = policy.ManagedSubjects
				runtime["managedSubjects"] = policy.ManagedSubjects
				return nil
			})
			if policyErr != nil {
				runtime["policyError"] = policyErr.Error()
			}
			runtime["policyKnown"] = snapshot.PolicyKnown
			runtime["storageDirectory"] = snapshot.StorageDirectory
			runtime["scannedAt"] = snapshot.ScannedAt
			runtime["certificates"] = snapshot.Certificates
			runtime["warnings"] = snapshot.Warnings
		}
		s.cacheCertificateSample(snapshot, err, managed, epoch)
	}
	runtime["events"] = []certificate.Event{}
	if s.runtimeLogs != nil {
		runtime["events"] = certificate.RecentEvents(s.runtimeLogs.ReadLast(1000))
	}
	response["runtime"] = runtime
	return response
}

func certificateWithAzureDefaults(cert model.CertificateConfig, azure model.AzureConfig) model.CertificateConfig {
	if !azure.Enabled || !azure.ManageDNS {
		return cert
	}
	return appconfig.ApplyAzureCertificateDefaults(cert, azure)
}

func certificateIssuerName(cert model.CertificateConfig) string {
	return appconfig.NormalizeCertificateConfig(cert).Issuer
}
