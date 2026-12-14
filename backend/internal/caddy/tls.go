package caddy

import (
	"maps"
	"slices"
	"strings"

	"github.com/aidockerfarm/gateway/internal/hostname"
	"github.com/aidockerfarm/gateway/internal/model"
)

func certificateSubjectSet(subjects []string) map[string]bool {
	set := make(map[string]bool, len(subjects))
	for _, subject := range subjects {
		if name := hostname.Normalize(subject); name != "" {
			set[name] = true
		}
	}
	return set
}

// CertificateSubjects is local automation intent, not the certificate inventory.
func CertificateSubjects(cfg model.AppConfig, business []model.RouteConfig) []string {
	explicit := certificateSubjectSet(cfg.Gateway.Certificate.Subjects)
	subjects := maps.Clone(explicit)
	for _, route := range cfg.Control.CloudRoutes(business) {
		if route.Enabled && (route.ListenerProtocol == "https" || route.ListenerProtocol == "" && route.HTTPS) &&
			!explicit[hostname.WildcardFor(route.Host)] {
			subjects[hostname.Normalize(route.Host)] = true
		}
	}
	return slices.Sorted(maps.Keys(subjects))
}

func tlsAutomation(cfg model.CertificateConfig) map[string]any {
	issuer := strings.ToLower(strings.TrimSpace(cfg.Issuer))
	if issuer == "" || issuer == "default" {
		return nil
	}
	policies := make([]any, 0, 2)
	if cfg.DNSChallenge.Provider != "" && len(cfg.Subjects) > 0 {
		dnsPolicy := map[string]any{
			"subjects": cfg.Subjects,
			"issuers":  []any{certificateIssuer(cfg, true)},
		}
		applyRenewalWindow(dnsPolicy, cfg.RenewalWindowRatio)
		policies = append(policies, dnsPolicy)
	}
	fallbackPolicy := map[string]any{"issuers": []any{certificateIssuer(cfg, false)}}
	applyRenewalWindow(fallbackPolicy, cfg.RenewalWindowRatio)
	policies = append(policies, fallbackPolicy)
	output := map[string]any{"automation": map[string]any{"policies": policies}}
	if len(cfg.Subjects) > 0 {
		output["certificates"] = map[string]any{"automate": cfg.Subjects}
	}
	return output
}

func applyRenewalWindow(policy map[string]any, ratio float64) {
	if ratio > 0 && ratio < 1 {
		policy["renewal_window_ratio"] = ratio
	}
}

func certificateIssuer(cfg model.CertificateConfig, dnsChallenge bool) map[string]any {
	issuer := strings.ToLower(strings.TrimSpace(cfg.Issuer))
	var output map[string]any
	switch issuer {
	case "zerossl":
		output = map[string]any{"module": "zerossl"}
	case "custom":
		output = map[string]any{"module": "acme"}
		if cfg.CADirectory != "" {
			output["ca"] = cfg.CADirectory
		}
	default:
		output = map[string]any{"module": "acme"}
		if cfg.Staging {
			output["ca"] = "https://acme-staging-v02.api.letsencrypt.org/directory"
		} else {
			output["ca"] = "https://acme-v02.api.letsencrypt.org/directory"
		}
	}
	if cfg.Email != "" {
		output["email"] = cfg.Email
	}
	if dnsChallenge {
		output["challenges"] = map[string]any{
			"dns": map[string]any{"provider": azureDNSProvider(cfg.DNSChallenge.Azure)},
		}
	}
	return output
}

func azureDNSProvider(cfg model.AzureDNSChallengeConfig) map[string]any {
	provider := map[string]any{
		"name":                "azure",
		"subscription_id":     cfg.SubscriptionID,
		"resource_group_name": cfg.ResourceGroup,
	}
	if cfg.Authentication == "appregistration" {
		provider["tenant_id"] = cfg.TenantID
		provider["client_id"] = cfg.ClientID
		provider["client_secret"] = cfg.ClientSecret
	}
	return provider
}
