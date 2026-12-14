package model

import (
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/aidockerfarm/gateway/internal/hostname"
)

func (cfg AzureConfig) NormalizedDNSZones() []AzureDNSZoneConfig {
	zones := make([]AzureDNSZoneConfig, 0, len(cfg.DNSZones)+1)
	seen := make(map[string]bool, len(cfg.DNSZones)+1)
	add := func(zone AzureDNSZoneConfig) {
		zone.Name = hostname.Normalize(zone.Name)
		if zone.Name == "" || seen[zone.Name] {
			return
		}
		zone.ResourceGroup = strings.TrimSpace(zone.ResourceGroup)
		if zone.ResourceGroup == "" {
			zone.ResourceGroup = strings.TrimSpace(cfg.ResourceGroup)
		}
		seen[zone.Name] = true
		zones = append(zones, zone)
	}
	for _, zone := range cfg.DNSZones {
		add(zone)
	}
	add(AzureDNSZoneConfig{Name: cfg.DNSZoneName})
	return zones
}

func (cfg AppConfig) ManagementPort(port int) bool {
	if port <= 0 {
		return false
	}
	_, control, _ := net.SplitHostPort(cfg.Control.Listen)
	controlPort, _ := net.LookupPort("tcp", control)
	if port == 8080 || controlPort == port {
		return true
	}
	admin, err := url.Parse(cfg.Gateway.CaddyAdminEndpoint)
	if err != nil || (admin.Scheme != "http" && admin.Scheme != "https") {
		return false
	}
	if admin.Port() == "" {
		return admin.Scheme == "http" && port == 80 || admin.Scheme == "https" && port == 443
	}
	adminPort, _ := strconv.Atoi(admin.Port())
	return adminPort == port
}

func (control ControlConfig) BusinessRoutes(input []RouteConfig) (visible []RouteConfig, ignored []string) {
	host := hostname.Normalize(control.ManagementHost)
	for _, route := range input {
		if host != "" && hostname.Normalize(route.Host) == host {
			ignored = append(ignored, route.ID)
		} else {
			visible = append(visible, route)
		}
	}
	return visible, ignored
}

func (control ControlConfig) CloudRoutes(input []RouteConfig) []RouteConfig {
	visible, _ := control.BusinessRoutes(input)
	if control.ManagementHost != "" {
		visible = append(visible, RouteConfig{ID: "management-ui", Host: control.ManagementHost,
			Exposure: "protected", Enabled: true, Public: true, HTTPS: true, Protected: true, Source: "management"})
	}
	return visible
}
