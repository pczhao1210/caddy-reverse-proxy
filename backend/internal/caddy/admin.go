package caddy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

const unixAdminSocketMode = "0600"

type adminEndpoint struct {
	baseURL    string
	socketPath string
	listen     string
}

func parseAdminEndpoint(endpoint string) (adminEndpoint, error) {
	endpoint = strings.TrimSpace(endpoint)
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return adminEndpoint{}, fmt.Errorf("parse caddy admin endpoint: %w", err)
	}
	if strings.EqualFold(parsed.Scheme, "unix") {
		if parsed.Host != "" || !filepath.IsAbs(parsed.Path) {
			return adminEndpoint{}, fmt.Errorf("caddy admin unix endpoint must use unix:///absolute/path")
		}
		socketPath := filepath.Clean(parsed.Path)
		return adminEndpoint{
			baseURL:    "http://localhost",
			socketPath: socketPath,
			listen:     "unix/" + socketPath + "|" + unixAdminSocketMode,
		}, nil
	}
	if parsed.Host == "" {
		return adminEndpoint{}, fmt.Errorf("caddy admin endpoint must include a host")
	}
	return adminEndpoint{baseURL: strings.TrimRight(endpoint, "/"), listen: parsed.Host}, nil
}

func (e adminEndpoint) httpClient(timeout time.Duration) *http.Client {
	if e.socketPath == "" {
		return &http.Client{Timeout: timeout}
	}
	dialer := &net.Dialer{}
	socketPath := e.socketPath
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		DisableCompression: true,
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}
