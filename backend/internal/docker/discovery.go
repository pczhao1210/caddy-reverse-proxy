package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aidockerfarm/gateway/internal/model"
	"github.com/aidockerfarm/gateway/internal/routes"
)

var ErrGatewayUnavailable = errors.New("gateway container could not be identified")

type Discoverer struct {
	cfg     model.DockerConfig
	client  *http.Client
	baseURL string
	logger  *slog.Logger
}

type containerPayload struct {
	ID              string            `json:"Id"`
	Names           []string          `json:"Names"`
	Image           string            `json:"Image"`
	Labels          map[string]string `json:"Labels"`
	State           string            `json:"State"`
	Status          string            `json:"Status"`
	Ports           []portPayload     `json:"Ports"`
	NetworkSettings struct {
		Networks map[string]json.RawMessage `json:"Networks"`
	} `json:"NetworkSettings"`
}

type networkPayload struct {
	IPAddress string `json:"IPAddress"`
}

type portPayload struct {
	PrivatePort int    `json:"PrivatePort"`
	PublicPort  int    `json:"PublicPort"`
	Type        string `json:"Type"`
}

func NewDiscoverer(cfg model.DockerConfig, logger *slog.Logger) *Discoverer {
	if cfg.Endpoint != "" {
		return &Discoverer{
			cfg:     cfg,
			client:  &http.Client{Timeout: 10 * time.Second},
			baseURL: strings.TrimRight(cfg.Endpoint, "/"),
			logger:  logger,
		}
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", cfg.SocketPath)
		},
	}
	return &Discoverer{
		cfg: cfg,
		client: &http.Client{
			Transport: transport,
			Timeout:   10 * time.Second,
		},
		baseURL: "http://docker",
		logger:  logger,
	}
}

func (d *Discoverer) Discover(ctx context.Context) ([]model.ContainerService, []model.RouteConfig, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/containers/json?all=false", nil)
	if err != nil {
		return nil, nil, err
	}
	response, err := d.client.Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("docker list containers: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("docker list containers returned %s", response.Status)
	}

	var payload []containerPayload
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, nil, err
	}

	services := make([]model.ContainerService, 0, len(payload))
	routeList := make([]model.RouteConfig, 0)
	for _, container := range payload {
		services = append(services, toService(container))
	}
	gateway, gatewayFound := GatewayContainer(services)
	for index := range services {
		service := &services[index]
		if !labelTrue(service.Labels["caddy.enable"]) || (gatewayFound && service.ID == gateway.ID) {
			continue
		}
		if !gatewayFound {
			service.RouteWarning = "automatic route skipped: gateway container could not be identified"
			continue
		}
		if route, problem := routeFromLabelsWithReason(*service, gateway.Networks); problem == "" {
			service.RouteHint = &route
			routeList = append(routeList, route)
		} else {
			service.RouteWarning = problem
		}
	}
	sort.Slice(services, func(left int, right int) bool { return services[left].Name < services[right].Name })
	if !gatewayFound {
		return services, nil, ErrGatewayUnavailable
	}
	return services, routeList, nil
}

func toService(container containerPayload) model.ContainerService {
	ports := make([]model.ContainerPort, 0, len(container.Ports))
	portIndexes := make(map[string]int, len(container.Ports))
	for _, port := range container.Ports {
		portType := strings.ToLower(strings.TrimSpace(port.Type))
		key := strconv.Itoa(port.PrivatePort) + "/" + portType
		if index, exists := portIndexes[key]; exists {
			if ports[index].PublicPort == 0 && port.PublicPort > 0 {
				ports[index].PublicPort = port.PublicPort
			}
			continue
		}
		portIndexes[key] = len(ports)
		ports = append(ports, model.ContainerPort{PrivatePort: port.PrivatePort, PublicPort: port.PublicPort, Type: portType})
	}
	sort.Slice(ports, func(left int, right int) bool {
		if ports[left].PrivatePort != ports[right].PrivatePort {
			return ports[left].PrivatePort < ports[right].PrivatePort
		}
		return ports[left].Type < ports[right].Type
	})
	networks := make([]string, 0, len(container.NetworkSettings.Networks))
	endpoints := make([]model.NetworkEndpoint, 0, len(container.NetworkSettings.Networks))
	addresses := make([]string, 0, len(container.NetworkSettings.Networks))
	for name, raw := range container.NetworkSettings.Networks {
		networks = append(networks, name)
		var network networkPayload
		if err := json.Unmarshal(raw, &network); err == nil {
			endpoint := model.NetworkEndpoint{Name: name, Address: strings.TrimSpace(network.IPAddress)}
			endpoints = append(endpoints, endpoint)
			if endpoint.Address != "" {
				addresses = append(addresses, endpoint.Address)
			}
		}
	}
	sort.Strings(networks)
	sort.Strings(addresses)
	sort.Slice(endpoints, func(left int, right int) bool { return endpoints[left].Name < endpoints[right].Name })
	return model.ContainerService{ID: container.ID, Name: cleanName(container.Names), Image: container.Image, State: container.State, Status: container.Status, Labels: container.Labels, Ports: ports, Networks: networks, NetworkEndpoints: endpoints, NetworkAddresses: addresses}
}

func routeFromLabels(service model.ContainerService, gatewayNetworks []string) (model.RouteConfig, bool) {
	route, problem := routeFromLabelsWithReason(service, gatewayNetworks)
	return route, problem == ""
}

func routeFromLabelsWithReason(service model.ContainerService, gatewayNetworks []string) (model.RouteConfig, string) {
	const invalidLabels = "automatic route skipped: no reachable shared-network address or invalid routing labels"
	labels := service.Labels
	if !labelTrue(labels["caddy.enable"]) {
		return model.RouteConfig{}, "automatic route disabled"
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(labels["caddy.host"])), ".")
	if host == "" {
		return model.RouteConfig{}, invalidLabels
	}
	if err := routes.ValidateHost(host); err != nil {
		return model.RouteConfig{}, "automatic route skipped: " + err.Error()
	}
	port := labels["caddy.port"]
	if port == "" {
		for _, candidate := range service.Ports {
			if candidate.Type == "tcp" {
				port = strconv.Itoa(candidate.PrivatePort)
				break
			}
		}
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return model.RouteConfig{}, invalidLabels
	}
	exposure := strings.ToLower(strings.TrimSpace(labels["exposure.mode"]))
	if exposure == "" {
		exposure = "public"
	}
	switch exposure {
	case "public", "internal", "protected":
	default:
		return model.RouteConfig{}, fmt.Sprintf("automatic route skipped: exposure.mode %q must be public, internal, or protected", exposure)
	}
	public := exposure == "public" || exposure == "protected"
	protected := exposure == "protected"
	upstreamAddress := SharedNetworkAddress(service, gatewayNetworks)
	if upstreamAddress == "" {
		return model.RouteConfig{}, invalidLabels
	}
	healthPath := strings.TrimSpace(labels["caddy.health_path"])
	return model.RouteConfig{
		ID:         "docker-" + shortID(service.ID),
		Host:       host,
		Exposure:   exposure,
		Enabled:    true,
		Public:     public,
		HTTPS:      true,
		WebSocket:  labelTrue(labels["caddy.websocket"]),
		Protected:  protected,
		Source:     "docker",
		Discovered: true,
		Upstreams:  []model.UpstreamTarget{{Name: upstreamAddress, URL: "http://" + net.JoinHostPort(upstreamAddress, port), HealthPath: healthPath}},
	}, ""
}

func cleanName(names []string) string {
	if len(names) == 0 {
		return "unknown"
	}
	return strings.TrimPrefix(names[0], "/")
}

func shortID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

func labelTrue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}
