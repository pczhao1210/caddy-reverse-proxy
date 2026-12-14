package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/aidockerfarm/gateway/internal/model"
)

func TestLoadRejectsRemovedACIProfile(t *testing.T) {
	t.Setenv("GATEWAY_PROFILE", "aci")
	t.Setenv("GATEWAY_CONFIG_FILE", "")
	t.Setenv("GATEWAY_CERTIFICATE_FILE", filepath.Join(t.TempDir(), "certificate.json"))

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), `unsupported profile "aci"`) {
		t.Fatalf("Load() error = %v, want unsupported aci profile", err)
	}
}

func TestLoadVMProfileAllowsDisabledDockerDiscovery(t *testing.T) {
	t.Setenv("GATEWAY_PROFILE", "vm")
	t.Setenv("GATEWAY_DOCKER_ENABLED", "false")
	t.Setenv("GATEWAY_CONFIG_FILE", "")
	t.Setenv("GATEWAY_CERTIFICATE_FILE", filepath.Join(t.TempDir(), "certificate.json"))

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Docker.Enabled {
		t.Fatal("Docker discovery is enabled, want disabled for standalone VM")
	}
}

func TestLoadAcceptsAzureVMDeploymentMode(t *testing.T) {
	t.Setenv("GATEWAY_DEPLOYMENT_MODE", "azure-vm")
	t.Setenv("GATEWAY_CONFIG_FILE", "")
	t.Setenv("GATEWAY_CERTIFICATE_FILE", filepath.Join(t.TempDir(), "certificate.json"))

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.DeploymentMode != model.ModeAzureVM {
		t.Fatalf("DeploymentMode = %q, want %q", cfg.DeploymentMode, model.ModeAzureVM)
	}
}

func TestLoadRejectsUnsupportedDeploymentMode(t *testing.T) {
	t.Setenv("GATEWAY_DEPLOYMENT_MODE", "other")
	t.Setenv("GATEWAY_CONFIG_FILE", "")
	t.Setenv("GATEWAY_CERTIFICATE_FILE", filepath.Join(t.TempDir(), "certificate.json"))

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), `unsupported deployment mode "other"`) {
		t.Fatalf("Load() error = %v, want unsupported deployment mode error", err)
	}
}

func TestNormalizeCertificateConfigDefaultsToLetsEncrypt(t *testing.T) {
	tests := []struct {
		name   string
		issuer string
	}{
		{name: "empty issuer", issuer: ""},
		{name: "legacy default alias", issuer: "default"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cert := NormalizeCertificateConfig(model.CertificateConfig{Issuer: test.issuer})
			if cert.Issuer != "letsencrypt" {
				t.Fatalf("issuer = %q, want letsencrypt", cert.Issuer)
			}
		})
	}
}

func TestNormalizeCertificateConfigKeepsOnlySelectedIssuerOptions(t *testing.T) {
	const directory = "https://custom.example.test/acme"
	for _, issuer := range []string{"custom", "default", "letsencrypt", "zerossl"} {
		cert := NormalizeCertificateConfig(model.CertificateConfig{Issuer: issuer, CADirectory: directory, Staging: true})
		if (cert.CADirectory == directory) != (issuer == "custom") || cert.Staging != (cert.Issuer == "letsencrypt") {
			t.Fatalf("incorrect CA directory or staging after selecting %s", issuer)
		}
	}
}

func TestDefaultsUseLetsEncryptCertificateIssuer(t *testing.T) {
	cfg := defaults()
	if cfg.Gateway.Certificate.Issuer != "letsencrypt" {
		t.Fatalf("defaults certificate issuer = %q, want letsencrypt", cfg.Gateway.Certificate.Issuer)
	}
}

func TestValidateCertificateConfigRenewalWindowRatio(t *testing.T) {
	for _, ratio := range []float64{0, 0.5} {
		if err := ValidateCertificateConfig(model.CertificateConfig{Issuer: "letsencrypt", RenewalWindowRatio: ratio}); err != nil {
			t.Fatalf("ValidateCertificateConfig() ratio %v error = %v", ratio, err)
		}
	}
	for _, ratio := range []float64{-0.1, 1} {
		if err := ValidateCertificateConfig(model.CertificateConfig{Issuer: "letsencrypt", RenewalWindowRatio: ratio}); err == nil {
			t.Fatalf("ValidateCertificateConfig() ratio %v error = nil", ratio)
		}
	}
}

func TestApplyEnvParsesCertificateRenewalWindowRatio(t *testing.T) {
	t.Setenv("GATEWAY_CERTIFICATE_RENEWAL_WINDOW_RATIO", "0.5")
	cfg := defaults()
	if err := applyEnv(&cfg); err != nil {
		t.Fatalf("applyEnv() error = %v", err)
	}
	if cfg.Gateway.Certificate.RenewalWindowRatio != 0.5 {
		t.Fatalf("RenewalWindowRatio = %v, want 0.5", cfg.Gateway.Certificate.RenewalWindowRatio)
	}
}

func TestDefaultsEnableSecurityBaseline(t *testing.T) {
	cfg := defaults()
	if !cfg.Security.Enabled || cfg.Security.MaxRequestBodyBytes != 10*1024*1024 {
		t.Fatalf("default security = %#v", cfg.Security)
	}
	if len(cfg.Security.DeniedMethods) != 2 || cfg.Security.DeniedMethods[0] != "TRACE" || cfg.Security.DeniedMethods[1] != "CONNECT" {
		t.Fatalf("default denied methods = %#v", cfg.Security.DeniedMethods)
	}
}

func TestApplyEnvParsesSecurityBaseline(t *testing.T) {
	t.Setenv("GATEWAY_SECURITY_MAX_REQUEST_BODY_BYTES", "2048")
	t.Setenv("GATEWAY_SECURITY_DENIED_METHODS", "trace, m-search")
	t.Setenv("GATEWAY_SECURITY_DENIED_PATH_PREFIXES", "/.git/, /private")
	t.Setenv("GATEWAY_SECURITY_BLOCKED_CIDRS", "192.0.2.10, 198.51.100.0/24")
	cfg := defaults()
	if err := applyEnv(&cfg); err != nil {
		t.Fatalf("applyEnv() error = %v", err)
	}
	normalizeConfig(&cfg)
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("validateConfig() error = %v", err)
	}
	if cfg.Security.MaxRequestBodyBytes != 2048 || cfg.Security.DeniedMethods[1] != "M-SEARCH" {
		t.Fatalf("security = %#v", cfg.Security)
	}
	if cfg.Security.DeniedPathPrefixes[0] != "/.git" || len(cfg.Security.BlockedCIDRs) != 2 {
		t.Fatalf("security normalization = %#v", cfg.Security)
	}
}

func TestApplyEnvCanClearSecurityLists(t *testing.T) {
	t.Setenv("GATEWAY_SECURITY_DENIED_METHODS", "")
	t.Setenv("GATEWAY_SECURITY_DENIED_PATH_PREFIXES", "")
	cfg := defaults()
	if err := applyEnv(&cfg); err != nil {
		t.Fatalf("applyEnv() error = %v", err)
	}
	if len(cfg.Security.DeniedMethods) != 0 || len(cfg.Security.DeniedPathPrefixes) != 0 {
		t.Fatalf("security lists were not cleared: %#v", cfg.Security)
	}
}

func TestValidateConfigRejectsInvalidSecurityCIDR(t *testing.T) {
	cfg := defaults()
	cfg.Security.BlockedCIDRs = []string{"not-a-network"}
	if err := validateConfig(cfg); err == nil {
		t.Fatal("validateConfig() error = nil, want security CIDR validation error")
	}
}

func TestValidateConfigAllowsLoopbackCaddyAdminEndpoint(t *testing.T) {
	for _, endpoint := range []string{"http://127.0.0.1:2019", "http://localhost:2019", "http://[::1]:2019"} {
		t.Run(endpoint, func(t *testing.T) {
			cfg := defaults()
			cfg.Gateway.CaddyAdminEndpoint = endpoint
			if err := validateConfig(cfg); err != nil {
				t.Fatalf("validateConfig() error = %v", err)
			}
		})
	}
}

func TestValidateConfigRejectsNonLoopbackCaddyAdminEndpoint(t *testing.T) {
	cfg := defaults()
	cfg.Gateway.CaddyAdminEndpoint = "http://0.0.0.0:2019"
	if err := validateConfig(cfg); err == nil {
		t.Fatal("validateConfig() error = nil, want loopback validation error")
	}
}

func TestLoadDefaultsCaddyAdminToStateUnixSocket(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GATEWAY_CONFIG_FILE", "")
	t.Setenv("GATEWAY_STATE_DIR", stateDir)
	t.Setenv("GATEWAY_CERTIFICATE_FILE", filepath.Join(stateDir, "certificate.json"))

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if want := "unix://" + filepath.Join(stateDir, "caddy-admin.sock"); cfg.Gateway.CaddyAdminEndpoint != want {
		t.Fatalf("CaddyAdminEndpoint = %q, want %q", cfg.Gateway.CaddyAdminEndpoint, want)
	}
	for _, endpoint := range []string{"unix://relative/caddy.sock", "unix:///" + strings.Repeat("a", 120)} {
		cfg.Gateway.CaddyAdminEndpoint = endpoint
		if err := validateConfig(cfg); err == nil {
			t.Fatalf("validateConfig(%q) error = nil, want unix socket validation error", endpoint)
		}
	}
}

func TestValidateConfigRejectsUnsafeGatewayTokens(t *testing.T) {
	valid := strings.Repeat("a1B2-_.~", 4)
	for name, mutate := range map[string]func(*model.AppConfig){
		"short admin token":       func(cfg *model.AppConfig) { cfg.Auth.AdminToken = "short-token" },
		"wildcard admin token":    func(cfg *model.AppConfig) { cfg.Auth.AdminToken = valid + "*" },
		"placeholder admin token": func(cfg *model.AppConfig) { cfg.Auth.AdminTokens = []string{"{http.request.header.X-Probe}" + valid} },
		"space in admin token":    func(cfg *model.AppConfig) { cfg.Auth.AdminTokens = []string{valid + " x"} },
		"wildcard header value": func(cfg *model.AppConfig) {
			cfg.Auth.ProtectedRoutes.AdditionalHeaderName, cfg.Auth.ProtectedRoutes.AdditionalHeaderValue = "X-Gateway-Token", "*"
		},
		"reserved header name": func(cfg *model.AppConfig) {
			cfg.Auth.ProtectedRoutes.AdditionalHeaderName, cfg.Auth.ProtectedRoutes.AdditionalHeaderValue = "authorization", valid
		},
		"invalid header name": func(cfg *model.AppConfig) {
			cfg.Auth.ProtectedRoutes.AdditionalHeaderName, cfg.Auth.ProtectedRoutes.AdditionalHeaderValue = "X Gateway", valid
		},
		"header name without value": func(cfg *model.AppConfig) { cfg.Auth.ProtectedRoutes.AdditionalHeaderName = "X-Gateway-Token" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := defaults()
			cfg.Gateway.CaddyAdminEndpoint = "http://127.0.0.1:2019"
			mutate(&cfg)
			err := validateConfig(cfg)
			if err == nil {
				t.Fatal("validateConfig() error = nil, want token validation error")
			}
			if strings.Contains(err.Error(), valid) {
				t.Fatalf("validation error leaked the secret: %v", err)
			}
		})
	}

	cfg := defaults()
	cfg.Gateway.CaddyAdminEndpoint = "http://127.0.0.1:2019"
	cfg.Auth.AdminToken = valid
	cfg.Auth.AdminTokens = []string{strings.Repeat("z", 64)}
	cfg.Auth.ProtectedRoutes.AdditionalHeaderName = "X-Gateway-Token"
	cfg.Auth.ProtectedRoutes.AdditionalHeaderValue = valid
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("validateConfig() error = %v", err)
	}
}

func TestApplyEnvRejectsOutOfRangeIntegers(t *testing.T) {
	for name, value := range map[string]string{
		"GATEWAY_AZURE_NSG_PRIORITY":     "4294967396",
		"GATEWAY_HEALTH_TIMEOUT_SECONDS": "100000",
		"GATEWAY_RECONCILE_SECONDS":      "soon",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			cfg := defaults()
			if err := applyEnv(&cfg); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("applyEnv() error = %v, want %s range error", err, name)
			}
		})
	}
}

func TestValidateConfigRejectsInvalidInternalSourceRange(t *testing.T) {
	cfg := defaults()
	cfg.Gateway.InternalSourceRanges = []string{"not-a-network"}
	if err := validateConfig(cfg); err == nil {
		t.Fatal("validateConfig() error = nil, want internal source range validation error")
	}
}

func TestApplyEnvParsesAzureDNSZones(t *testing.T) {
	t.Setenv("GATEWAY_AZURE_DNS_ZONES", `[{"name":"Example.COM.","resourceGroup":"dns-rg"},{"name":"other.net","resourceGroup":"other-rg"}]`)
	cfg := defaults()
	if err := applyEnv(&cfg); err != nil {
		t.Fatalf("applyEnv() error = %v", err)
	}
	normalizeConfig(&cfg)
	if len(cfg.Azure.DNSZones) != 2 || cfg.Azure.DNSZones[0].Name != "example.com" || cfg.Azure.DNSZones[1].ResourceGroup != "other-rg" {
		t.Fatalf("DNSZones = %#v", cfg.Azure.DNSZones)
	}
}

func TestNormalizeConfigUsesDedicatedNSGResourceGroup(t *testing.T) {
	cfg := defaults()
	cfg.Azure.ResourceGroup = "dns-rg"
	cfg.Azure.NetworkSecurityGroupResourceGroup = " network-rg "
	normalizeConfig(&cfg)
	if cfg.Azure.NetworkSecurityGroupResourceGroup != "network-rg" {
		t.Fatalf("NetworkSecurityGroupResourceGroup = %q, want network-rg", cfg.Azure.NetworkSecurityGroupResourceGroup)
	}

	cfg.Azure.NetworkSecurityGroupResourceGroup = ""
	normalizeConfig(&cfg)
	if cfg.Azure.NetworkSecurityGroupResourceGroup != "dns-rg" {
		t.Fatalf("legacy NetworkSecurityGroupResourceGroup = %q, want dns-rg", cfg.Azure.NetworkSecurityGroupResourceGroup)
	}
}

func TestNormalizeConfigUsesMatchingCertificateDNSZone(t *testing.T) {
	cfg := defaults()
	cfg.Azure.SubscriptionID = "subscription"
	cfg.Azure.ResourceGroup = "platform-rg"
	cfg.Azure.DNSZones = []model.AzureDNSZoneConfig{
		{Name: "example.com", ResourceGroup: "parent-rg"},
		{Name: "api.example.com", ResourceGroup: "api-rg"},
	}
	cfg.Gateway.Certificate = model.CertificateConfig{
		Issuer: "letsencrypt", Subjects: []string{"*.api.example.com"},
		DNSChallenge: model.DNSChallengeConfig{Provider: "azure"},
	}
	normalizeConfig(&cfg)
	if cfg.Gateway.Certificate.DNSChallenge.Azure.SubscriptionID != "subscription" || cfg.Gateway.Certificate.DNSChallenge.Azure.ResourceGroup != "api-rg" {
		t.Fatalf("certificate Azure defaults = %#v", cfg.Gateway.Certificate.DNSChallenge.Azure)
	}
}

func TestNormalizeConfigDoesNotGuessCertificateDNSZone(t *testing.T) {
	cfg := defaults()
	cfg.Azure.ResourceGroup = "platform-rg"
	cfg.Azure.DNSZones = []model.AzureDNSZoneConfig{
		{Name: "example.com", ResourceGroup: "example-rg"},
		{Name: "example.net", ResourceGroup: "example-net-rg"},
	}
	cfg.Gateway.Certificate = model.CertificateConfig{
		Issuer: "letsencrypt", Subjects: []string{"unmatched.test"},
		DNSChallenge: model.DNSChallengeConfig{Provider: "azure"},
	}
	normalizeConfig(&cfg)
	if cfg.Gateway.Certificate.DNSChallenge.Azure.ResourceGroup != "" {
		t.Fatalf("certificate resource group = %q, want blank", cfg.Gateway.Certificate.DNSChallenge.Azure.ResourceGroup)
	}
}

func TestApplyEnvParsesNSGResourceGroup(t *testing.T) {
	t.Setenv("GATEWAY_AZURE_NSG_RESOURCE_GROUP", "network-rg")
	cfg := defaults()
	if err := applyEnv(&cfg); err != nil {
		t.Fatalf("applyEnv() error = %v", err)
	}
	if cfg.Azure.NetworkSecurityGroupResourceGroup != "network-rg" {
		t.Fatalf("NetworkSecurityGroupResourceGroup = %q, want network-rg", cfg.Azure.NetworkSecurityGroupResourceGroup)
	}
}

func TestValidateCertificateConfigAllowsAzureManagedIdentityWildcard(t *testing.T) {
	cert := model.CertificateConfig{
		Issuer:   "letsencrypt",
		Subjects: []string{"*.Example.COM.", "example.com"},
		DNSChallenge: model.DNSChallengeConfig{Provider: "azure", Azure: model.AzureDNSChallengeConfig{
			SubscriptionID: "subscription", ResourceGroup: "dns-rg", Authentication: "managedIdentity",
		}},
	}
	cert = NormalizeCertificateConfig(cert)
	if err := ValidateCertificateConfig(cert); err != nil {
		t.Fatalf("ValidateCertificateConfig() error = %v", err)
	}
	if len(cert.Subjects) != 2 || cert.Subjects[0] != "*.example.com" {
		t.Fatalf("Subjects = %#v", cert.Subjects)
	}
}

func TestValidateCertificateConfigRejectsWildcardWithoutDNSChallenge(t *testing.T) {
	cert := model.CertificateConfig{Issuer: "letsencrypt", Subjects: []string{"*.example.com"}}
	if err := ValidateCertificateConfig(cert); err == nil {
		t.Fatal("ValidateCertificateConfig() error = nil, want DNS challenge error")
	}
}

func TestValidateCertificateConfigRejectsInvalidWildcardPosition(t *testing.T) {
	cert := model.CertificateConfig{Issuer: "letsencrypt", Subjects: []string{"api.*.example.com"}}
	if err := ValidateCertificateConfig(cert); err == nil {
		t.Fatal("ValidateCertificateConfig() error = nil, want wildcard validation error")
	}
}

func TestValidateCertificateConfigRequiresAppRegistrationSecret(t *testing.T) {
	cert := model.CertificateConfig{
		Issuer:   "letsencrypt",
		Subjects: []string{"*.example.com"},
		DNSChallenge: model.DNSChallengeConfig{Provider: "azure", Azure: model.AzureDNSChallengeConfig{
			SubscriptionID: "subscription", ResourceGroup: "dns-rg", Authentication: "appRegistration", TenantID: "tenant", ClientID: "client",
		}},
	}
	if err := ValidateCertificateConfig(cert); err == nil {
		t.Fatal("ValidateCertificateConfig() error = nil, want clientSecret error")
	}
}

func TestValidateCertificateConfigRejectsZeroSSLDNSChallenge(t *testing.T) {
	cert := model.CertificateConfig{
		Issuer:   "zerossl",
		Subjects: []string{"*.example.com"},
		DNSChallenge: model.DNSChallengeConfig{Provider: "azure", Azure: model.AzureDNSChallengeConfig{
			SubscriptionID: "subscription", ResourceGroup: "dns-rg", Authentication: "managedidentity",
		}},
	}
	if err := ValidateCertificateConfig(cert); err == nil {
		t.Fatal("ValidateCertificateConfig() error = nil, want unsupported ZeroSSL DNS challenge error")
	}
}
