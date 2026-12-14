package main

import (
	"net"
	"net/http"
	"strings"
	"testing"
)

func TestManagementBindFailureIsFatal(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := &http.Server{Addr: listener.Addr().String()}
	defer server.Close()
	if err := supervise(t.Context(), server, nil); err == nil || !strings.Contains(err.Error(), "management server") {
		t.Fatalf("unexpected supervision result on occupied port: %v", err)
	}
}
