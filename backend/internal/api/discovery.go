package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aidockerfarm/gateway/internal/docker"
	"github.com/aidockerfarm/gateway/internal/model"
)

type dockerStatus struct {
	Enabled     bool     `json:"enabled"`
	Active      bool     `json:"active"`
	Profile     string   `json:"profile"`
	SocketPath  string   `json:"socketPath,omitempty"`
	Endpoint    string   `json:"endpoint,omitempty"`
	Reason      string   `json:"reason"`
	NextActions []string `json:"nextActions,omitempty"`
}

type bindContainerRequest struct {
	ContainerID string `json:"containerId"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Scheme      string `json:"scheme"`
	Exposure    string `json:"exposure"`
	HTTPS       bool   `json:"https"`
	WebSocket   bool   `json:"websocket"`
}

func (s *Server) handleContainers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if s.discoverer == nil {
		status := s.dockerStatus()
		writeJSON(w, http.StatusOK, map[string]any{"containers": []model.ContainerService{}, "status": status, "warning": status.Reason})
		return
	}
	containers, routeHints, err := s.discoverer.Discover(r.Context())
	warning := ""
	if errors.Is(err, docker.ErrGatewayUnavailable) {
		warning = err.Error()
	} else if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	gatewayNetworks := gatewayContainerNetworks(containers)
	containers, routeHints = withoutGatewayContainer(containers, routeHints)
	for index := range containers {
		if port, err := bindPort(containers[index], 0); err == nil {
			policy := containerBindPolicy(containers[index], gatewayNetworks, port)
			containers[index].BindPolicy = &policy
		}
	}
	// Per-container problems stay on each container's routeWarning; the top-level
	// warning is reserved for discovery-wide problems.
	writeJSON(w, http.StatusOK, map[string]any{"containers": containers, "routeHints": routeHints, "gatewayNetworks": gatewayNetworks, "status": s.dockerStatus(), "warning": warning})
}

func (s *Server) handleBindContainer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if s.discoverer == nil {
		writeError(w, http.StatusConflict, "docker discovery is not active")
		return
	}
	var request bindContainerRequest
	if !decodeJSONBody(w, r, &request) {
		return
	}
	if strings.TrimSpace(request.ContainerID) == "" {
		writeError(w, http.StatusBadRequest, "containerId is required")
		return
	}

	containers, _, err := s.discoverer.Discover(r.Context())
	if err != nil && !errors.Is(err, docker.ErrGatewayUnavailable) {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	container, ok := findContainer(containers, request.ContainerID)
	if !ok {
		writeError(w, http.StatusNotFound, "container not found")
		return
	}
	if gateway, found := docker.GatewayContainer(containers); found && gateway.ID == container.ID {
		writeError(w, http.StatusBadRequest, "the gateway container cannot be bound as an upstream")
		return
	}
	port, err := bindPort(container, request.Port)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	scheme, err := normalizeUpstreamScheme(request.Scheme)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	policy := containerBindPolicy(container, gatewayContainerNetworks(containers), port)
	if !policy.CanBind {
		writeError(w, http.StatusBadRequest, bindPolicyError(container, policy, port))
		return
	}
	host := strings.ToLower(strings.TrimSpace(request.Host))
	if host == "" {
		host = defaultBindHost(container)
	}
	exposure := normalizeExposure(request.Exposure)
	upstreamName := bindUpstreamName(container, policy.GatewayNetworks)
	route := model.RouteConfig{
		ID:        fmt.Sprintf("bind-%s-%d-%s", docker.ShortID(container.ID), port, slug(host)),
		Host:      host,
		Exposure:  exposure,
		Enabled:   true,
		HTTPS:     request.HTTPS,
		WebSocket: request.WebSocket,
		Source:    "explicit",
		Upstreams: []model.UpstreamTarget{{Name: upstreamName, URL: fmt.Sprintf("%s://%s:%d", scheme, upstreamName, port)}},
	}
	release := s.beginMutation(w, r, nil)
	if release == nil {
		return
	}
	defer release()
	created, err := s.store.Add(route)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "already exists") {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}
	s.writeDraft(w, http.StatusCreated, "route.bind", map[string]any{"routeId": created.ID, "containerId": container.ID, "host": created.Host, "port": port, "scheme": scheme, "exposure": created.Exposure}, "route", created)
}

func (s *Server) dockerStatus() dockerStatus {
	cfg := s.configSnapshot()
	status := dockerStatus{
		Enabled:    cfg.Docker.Enabled,
		Active:     s.discoverer != nil,
		Profile:    string(cfg.Profile),
		SocketPath: cfg.Docker.SocketPath,
		Endpoint:   cfg.Docker.Endpoint,
	}
	switch {
	case !cfg.Docker.Enabled:
		status.Reason = "Docker discovery is disabled by configuration or GATEWAY_DOCKER_ENABLED"
		status.NextActions = []string{"Use explicit routes, or set GATEWAY_DOCKER_ENABLED=true for local workloads", "Mount /var/run/docker.sock read-only or provide a Docker socket proxy when discovery is enabled"}
	case s.discoverer == nil:
		status.Reason = "Docker discovery is configured but the discoverer was not initialized"
		status.NextActions = []string{"Check the gateway startup logs", "Verify the Docker socket path is reachable from the container"}
	default:
		status.Reason = "Docker discovery is active"
		status.NextActions = []string{"Add caddy.enable=true, caddy.host, and caddy.port labels to workload containers"}
	}
	return status
}

const minContainerIDPrefixLength = 12

// findContainer accepts an exact ID or name, or an unambiguous ID prefix at
// least as long as Docker's short ID so a short or empty value cannot select
// an arbitrary container.
func findContainer(containers []model.ContainerService, id string) (model.ContainerService, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return model.ContainerService{}, false
	}
	for _, container := range containers {
		if container.ID == id || container.Name == id {
			return container, true
		}
	}
	if len(id) < minContainerIDPrefixLength {
		return model.ContainerService{}, false
	}
	var match model.ContainerService
	matches := 0
	for _, container := range containers {
		if strings.HasPrefix(container.ID, id) {
			match = container
			matches++
		}
	}
	if matches != 1 {
		return model.ContainerService{}, false
	}
	return match, true
}

func withoutGatewayContainer(containers []model.ContainerService, routeHints []model.RouteConfig) ([]model.ContainerService, []model.RouteConfig) {
	gateway, found := docker.GatewayContainer(containers)
	if !found {
		return containers, routeHints
	}
	visible := make([]model.ContainerService, 0, len(containers)-1)
	for _, container := range containers {
		if container.ID != gateway.ID {
			visible = append(visible, container)
		}
	}
	gatewayRouteID := "docker-" + docker.ShortID(gateway.ID)
	visibleHints := make([]model.RouteConfig, 0, len(routeHints))
	for _, route := range routeHints {
		if route.ID != gatewayRouteID {
			visibleHints = append(visibleHints, route)
		}
	}
	return visible, visibleHints
}

func normalizeUpstreamScheme(value string) (string, error) {
	scheme := strings.ToLower(strings.TrimSpace(value))
	if scheme == "" {
		return "http", nil
	}
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("upstream scheme must be http or https")
	}
	return scheme, nil
}

func bindPort(container model.ContainerService, requested int) (int, error) {
	if requested > 0 {
		for _, port := range container.Ports {
			if port.PrivatePort == requested && strings.EqualFold(port.Type, "tcp") {
				return requested, nil
			}
		}
		return 0, fmt.Errorf("container %s does not expose tcp port %d", container.Name, requested)
	}
	for _, port := range container.Ports {
		if port.PrivatePort > 0 && strings.EqualFold(port.Type, "tcp") {
			return port.PrivatePort, nil
		}
	}
	return 0, fmt.Errorf("container %s has no tcp ports to bind", container.Name)
}

func defaultBindHost(container model.ContainerService) string {
	if host := strings.TrimSpace(container.Labels["caddy.host"]); host != "" {
		return strings.ToLower(host)
	}
	return slug(container.Name) + ".localhost"
}

func bindUpstreamName(container model.ContainerService, gatewayNetworks []string) string {
	if sharedAddress := docker.SharedNetworkAddress(container, gatewayNetworks); sharedAddress != "" {
		return sharedAddress
	}
	if len(container.NetworkAddresses) > 0 {
		return container.NetworkAddresses[0]
	}
	if name := strings.TrimSpace(container.Labels["com.docker.compose.service"]); name != "" {
		return name
	}
	return container.Name
}

func gatewayContainerNetworks(containers []model.ContainerService) []string {
	gateway, ok := docker.GatewayContainer(containers)
	if !ok {
		return nil
	}
	output := make([]string, len(gateway.Networks))
	copy(output, gateway.Networks)
	return output
}

func containerBindPolicy(container model.ContainerService, gatewayNetworks []string, port int) model.ContainerBindPolicy {
	policy := model.ContainerBindPolicy{
		CanBind:         true,
		Mode:            "unknown",
		GatewayNetworks: append([]string(nil), gatewayNetworks...),
	}
	if len(gatewayNetworks) == 0 {
		return policy
	}

	policy.SharedNetworks = docker.SharedNetworks(container.Networks, gatewayNetworks)
	if len(policy.SharedNetworks) > 0 {
		policy.Mode = "shared-network"
		return policy
	}

	policy.CanBind = false
	if hasNetwork(container.Networks, "host") {
		policy.Mode = "host-network"
		policy.SuggestedUpstream = fmt.Sprintf("http://host.docker.internal:%d", port)
		return policy
	}
	if publishedPort := publishedTCPPort(container, port); publishedPort > 0 {
		policy.Mode = "published-port"
		policy.SuggestedUpstream = fmt.Sprintf("http://host.docker.internal:%d", publishedPort)
		return policy
	}
	if hasNetwork(container.Networks, "bridge") {
		policy.Mode = "bridge-unreachable"
		return policy
	}
	policy.Mode = "network-unreachable"
	return policy
}

func bindPolicyError(container model.ContainerService, policy model.ContainerBindPolicy, port int) string {
	joinedNetworks := strings.Join(policy.GatewayNetworks, ", ")
	switch policy.Mode {
	case "host-network":
		return fmt.Sprintf("container %s uses Docker host networking; add an explicit route to %s, or use http://127.0.0.1:%d only when the gateway itself runs in host mode", container.Name, policy.SuggestedUpstream, port)
	case "published-port":
		return fmt.Sprintf("container %s does not share a network with the gateway; add an explicit route to %s or attach the container to one of the gateway networks: %s", container.Name, policy.SuggestedUpstream, joinedNetworks)
	case "bridge-unreachable":
		return fmt.Sprintf("container %s is only on Docker bridge and does not share a network with the gateway; attach it to one of the gateway networks: %s", container.Name, joinedNetworks)
	case "network-unreachable":
		return fmt.Sprintf("container %s does not share a network with the gateway; attach it to one of the gateway networks: %s", container.Name, joinedNetworks)
	default:
		return fmt.Sprintf("container %s is not directly reachable from the gateway", container.Name)
	}
}

func hasNetwork(networks []string, target string) bool {
	for _, network := range networks {
		if strings.EqualFold(network, target) {
			return true
		}
	}
	return false
}

func publishedTCPPort(container model.ContainerService, privatePort int) int {
	for _, port := range container.Ports {
		if !strings.EqualFold(port.Type, "tcp") || port.PublicPort == 0 {
			continue
		}
		if privatePort == 0 || port.PrivatePort == privatePort {
			return port.PublicPort
		}
	}
	return 0
}

func normalizeExposure(value string) string {
	exposure := strings.ToLower(strings.TrimSpace(value))
	if exposure == "" {
		return "public"
	}
	return exposure
}

func slug(value string) string {
	var builder strings.Builder
	lastDash := false
	for _, char := range strings.ToLower(value) {
		switch {
		case char >= 'a' && char <= 'z', char >= '0' && char <= '9':
			builder.WriteRune(char)
			lastDash = false
		case char == '.', char == '-':
			if !lastDash {
				builder.WriteByte(byte(char))
				lastDash = char == '-'
			}
		default:
			if !lastDash {
				builder.WriteByte('-')
				lastDash = true
			}
		}
	}
	output := strings.Trim(builder.String(), "-.")
	if output == "" {
		return "service"
	}
	return output
}
