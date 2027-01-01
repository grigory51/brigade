package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/grigory51/brigade/backend/internal/config"
)

func TestServeHTTPShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ready := make(chan string, 1)
	server := &http.Server{
		Addr: "127.0.0.1:0",
		BaseContext: func(l net.Listener) context.Context {
			ready <- l.Addr().String()
			return ctx
		},
	}
	done := make(chan error, 1)
	go func() { done <- serveHTTP(ctx, server, config.TLSConfig{}) }()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("server exited before startup: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("server did not stop")
	}
	if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		conn.Close()
		t.Fatal("listener still serving")
	}
}

func TestServeHTTPPropagatesListenerFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := serveHTTP(ctx, &http.Server{Addr: "127.0.0.1:0"}, config.TLSConfig{Addr: "invalid"}); err == nil {
		t.Fatal("expected listener error")
	}
}
