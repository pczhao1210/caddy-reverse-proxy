package caddy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxConfigBytes = 8 << 20

func checkConfigSize(data []byte) error {
	if len(data) > maxConfigBytes {
		return fmt.Errorf("Caddy configuration exceeds the 8 MiB limit; reduce the routing configuration")
	}
	return nil
}

type Client struct {
	endpoint string
	http     *http.Client
}

func NewClient(endpoint string) *Client {
	admin, err := parseAdminEndpoint(endpoint)
	if err != nil {
		return &Client{endpoint: strings.TrimRight(endpoint, "/"), http: &http.Client{Timeout: 10 * time.Second}}
	}
	return &Client{endpoint: admin.baseURL, http: admin.httpClient(10 * time.Second)}
}

func (c *Client) Config(ctx context.Context) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"/config/", nil)
	if err != nil {
		return nil, err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("read active caddy config: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read active caddy config returned %s", response.Status)
	}
	// The Admin API may terminate a JSON response with a newline.
	data, err := io.ReadAll(io.LimitReader(response.Body, maxConfigBytes+2))
	if err != nil {
		return nil, err
	}
	data = bytes.TrimSuffix(data, []byte("\n"))
	if err := checkConfigSize(data); err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) || !json.Valid(data) {
		return nil, fmt.Errorf("active Caddy configuration is not a JSON object")
	}
	return data, nil
}

func (c *Client) Load(ctx context.Context, config []byte) error {
	if err := checkConfigSize(config); err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/load", bytes.NewReader(config))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("load caddy config: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// Module diagnostics may echo credential-bearing configuration.
		return fmt.Errorf("load caddy config returned HTTP %d; inspect restricted runtime logs", response.StatusCode)
	}
	return nil
}
