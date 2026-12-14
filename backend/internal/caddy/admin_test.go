package caddy

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aidockerfarm/gateway/internal/model"
)

func TestParseAdminEndpoint(t *testing.T) {
	for _, test := range []struct {
		endpoint, baseURL, listen string
		wantErr                   bool
	}{
		{endpoint: "http://127.0.0.1:2019/", baseURL: "http://127.0.0.1:2019", listen: "127.0.0.1:2019"},
		{endpoint: "unix:///run/caddy/../caddy/admin.sock", baseURL: "http://localhost", listen: "unix//run/caddy/admin.sock|0600"},
		{endpoint: "unix://relative/admin.sock", wantErr: true},
		{endpoint: "127.0.0.1:2019", wantErr: true},
	} {
		admin, err := parseAdminEndpoint(test.endpoint)
		if (err != nil) != test.wantErr {
			t.Fatalf("parseAdminEndpoint(%q) error = %v, wantErr %t", test.endpoint, err, test.wantErr)
		}
		if err == nil && (admin.baseURL != test.baseURL || admin.listen != test.listen) {
			t.Fatalf("parseAdminEndpoint(%q) = %#v", test.endpoint, admin)
		}
	}
}

func shortSocketDir(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "cadm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

func TestPrepareAdminSocketRemovesOnlyStaleSockets(t *testing.T) {
	directory := shortSocketDir(t)
	socketPath := filepath.Join(directory, "nested", "admin.sock")
	endpoint := "unix://" + socketPath
	if err := prepareAdminSocket(endpoint); err != nil {
		t.Fatalf("prepareAdminSocket(missing) error = %v", err)
	}
	if info, err := os.Stat(filepath.Dir(socketPath)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("socket directory = %v, %v; want 0700 directory", info, err)
	}

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = listener.Close()
	if err := prepareAdminSocket(endpoint); err != nil {
		t.Fatalf("prepareAdminSocket(stale) error = %v", err)
	}
	if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
		t.Fatalf("stale socket still exists: %v", err)
	}

	if err := os.WriteFile(socketPath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareAdminSocket(endpoint); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("prepareAdminSocket(regular file) error = %v", err)
	}
	if data, err := os.ReadFile(socketPath); err != nil || string(data) != "keep" {
		t.Fatalf("regular file was modified: %q, %v", data, err)
	}
}

func TestConfigLimitAllowsFullLoadAndReadback(t *testing.T) {
	payload := []byte(`{"data":"` + strings.Repeat("x", maxConfigBytes-len(`{"data":""}`)) + `"}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil || n != int64(len(payload)) {
				t.Error("unexpected load size", n, err)
			}
			return
		}
		_, _ = w.Write(payload)
		_, _ = io.WriteString(w, "\n")
	}))
	defer server.Close()
	client := NewClient(server.URL)
	if err := client.Load(t.Context(), payload); err != nil {
		t.Fatal(err)
	}
	got, err := client.Config(t.Context())
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatal("cannot read back accepted config", err)
	}
	if err := client.Load(t.Context(), append(payload, ' ')); err == nil {
		t.Fatal("oversized load reached Admin")
	}
}

func TestAdminReadinessWaitsForReadableConfiguration(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			http.NotFound(w, r)
		case 2:
			_, _ = io.WriteString(w, "not JSON")
		default:
			_, _ = io.WriteString(w, `{"apps":{}}`)
		}
	}))
	defer server.Close()
	manager := NewManager(model.GatewayConfig{CaddyAdminEndpoint: server.URL}, nil)
	if err := manager.waitForAdmin(t.Context()); err != nil || calls.Load() != 3 {
		t.Fatalf("readiness returned after %d attempts: %v", calls.Load(), err)
	}
}

func TestAdminClientUsesUnixSocket(t *testing.T) {
	socketPath := filepath.Join(shortSocketDir(t), "admin.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, request.Host+" "+request.URL.Path)
	}))
	server.Listener = listener
	server.Start()
	defer server.Close()

	admin, err := parseAdminEndpoint("unix://" + socketPath)
	if err != nil {
		t.Fatal(err)
	}
	response, err := admin.httpClient(time.Second).Get(admin.baseURL + "/config/")
	if err != nil {
		t.Fatalf("GET over unix socket error = %v", err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if string(body) != "localhost /config/" {
		t.Fatalf("response body = %q", body)
	}
}
