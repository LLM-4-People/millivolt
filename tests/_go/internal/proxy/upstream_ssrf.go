package proxy

// Regression coverage for the unauthenticated SSRF boundary: X-Proxy-Base-URL
// must not reach loopback, private, link-local or other non-public destinations
// by default, and hostname resolution must not rebind past the routing check.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/format/ir"
	"github.com/LLM-4-People/millivolt/internal/metrics"
)

func privateBaseRequest(method, path, base string) *http.Request {
	r := httptest.NewRequest(method, "http://proxy.example"+path, strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer sk-test")
	r.Header.Set("X-Proxy-Base-URL", base)
	return r
}

func TestResolveTargetRejectsPrivateDestinationsByDefault(t *testing.T) {
	for _, base := range []string{
		"http://127.0.0.1:8081/v1",
		"http://[::1]:8081",
		"http://localhost:8081",
		"http://api.localhost:8081",
		"http://10.0.0.5",
		"http://172.16.0.1",
		"http://192.168.1.1",
		"http://169.254.169.254/latest/meta-data",
		"http://0.0.0.0:8080",
		"http://100.64.0.1",
		"http://224.0.0.1",
		"http://[::ffff:127.0.0.1]:8080",
		"http://[fe80::1]:8080",
		"http://[fc00::1]:8080",
		"http://[2001:db8::1]:8080",
	} {
		t.Run(base, func(t *testing.T) {
			if _, err := resolveTarget(privateBaseRequest(http.MethodPost, "/v1/chat/completions", base), config.Default()); err == nil || !strings.Contains(err.Error(), "private or local address") {
				t.Fatalf("resolveTarget(%q) error = %v, want private-destination rejection", base, err)
			}
		})
	}
	for _, base := range []string{"https://api.example.com/v1", "http://8.8.8.8/v1", "https://[2606:4700:4700::1111]/v1"} {
		if _, err := resolveTarget(privateBaseRequest(http.MethodPost, "/v1/chat/completions", base), config.Default()); err != nil {
			t.Fatalf("resolveTarget(%q) rejected public target: %v", base, err)
		}
	}
}

func TestPrivateDestinationPolicyOptIn(t *testing.T) {
	const base = "http://127.0.0.1:8081/v1"

	allowedCfg := config.Default()
	allowedCfg.AllowedBaseURLs = []string{"http://127.0.0.1:8081"}
	if _, err := resolveTarget(privateBaseRequest(http.MethodPost, "/v1/chat/completions", base), allowedCfg); err != nil {
		t.Fatalf("explicit allowlist entry rejected private target: %v", err)
	}

	optIn := config.Default()
	optIn.AllowPrivateBaseURLs = true
	if _, err := resolveTarget(privateBaseRequest(http.MethodPost, "/v1/chat/completions", base), optIn); err != nil {
		t.Fatalf("allow_private_base_urls rejected private target: %v", err)
	}
}

func TestProxyRejectsPrivateBaseURLBeforeDial(t *testing.T) {
	up := newFixtureUpstream(t, "application/json", http.StatusOK, chatCompletionBody)
	s := New(config.Default(), metrics.Noop{})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, privateBaseRequest(http.MethodPost, "/v1/chat/completions", up.server.URL))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "private or local address") {
		t.Fatalf("private base status = %d body = %s, want 400 private-destination rejection", w.Code, w.Body.String())
	}
	if up.calls.Load() != 0 {
		t.Fatalf("private upstream calls = %d, want 0", up.calls.Load())
	}

	w = httptest.NewRecorder()
	s.ServeHTTP(w, privateBaseRequest(http.MethodGet, "/v1/models", up.server.URL))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "private or local address") {
		t.Fatalf("private models status = %d body = %s, want 400 private-destination rejection", w.Code, w.Body.String())
	}
	if up.calls.Load() != 0 {
		t.Fatalf("private discovery upstream calls = %d, want 0", up.calls.Load())
	}
}

func TestProxyAllowsPrivateBaseURLWhenConfigured(t *testing.T) {
	up := newFixtureUpstream(t, "application/json", http.StatusOK, chatCompletionBody)
	for name, configure := range map[string]func(*config.Config){
		"allow_private_base_urls": func(c *config.Config) { c.AllowPrivateBaseURLs = true },
		"allowed_base_urls":       func(c *config.Config) { c.AllowedBaseURLs = []string{up.server.URL} },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := config.Default()
			configure(cfg)
			s := New(cfg, metrics.Noop{})
			w := httptest.NewRecorder()
			s.ServeHTTP(w, privateBaseRequest(http.MethodPost, "/v1/chat/completions", up.server.URL))
			if w.Code != http.StatusOK {
				t.Fatalf("configured private base status = %d body = %s, want 200", w.Code, w.Body.String())
			}
		})
	}
	if up.calls.Load() != 2 {
		t.Fatalf("configured private upstream calls = %d, want 2", up.calls.Load())
	}
}

func TestIsPublicDestination(t *testing.T) {
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatal(err)
		}
		if !isPublicDestination(addr) {
			t.Errorf("isPublicDestination(%s) = false, want true", raw)
		}
	}
	for _, raw := range []string{
		"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", "0.0.0.0", "100.64.0.1", "224.0.0.1",
		"::1", "fc00::1", "fe80::1", "::ffff:127.0.0.1",
		"2001:db8::1", "fec0::1", "fe80::1%eth0",
	} {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if isPublicDestination(addr) {
			t.Errorf("isPublicDestination(%s) = true, want false", raw)
		}
	}
}

func TestGuardedDialerRejectsPrivateResolution(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dial := guardedDialContext(&net.Dialer{Timeout: time.Second})
	_, err = dial(context.Background(), "tcp", net.JoinHostPort("localhost", port))
	if !errors.Is(err, errPrivateUpstreamDestination) {
		t.Fatalf("private DNS resolution error = %v, want private-destination rejection", err)
	}
	if isRetryableTransportErr(fmt.Errorf("wrapped: %w", err)) {
		t.Fatal("private-destination error is retryable, want permanent")
	}
	if got := transportErrText(fmt.Errorf("wrapped: %w", err)); got != errPrivateUpstreamDestination.Error() {
		t.Fatalf("transportErrText(private) = %q, want static private-destination text", got)
	}
}

func TestPrivateDestinationErrorDoesNotEchoQuery(t *testing.T) {
	raw := &url.Error{
		Op:  "Get",
		URL: "http://rebind.example:80/v1/models?token=secret-query",
		Err: fmt.Errorf("%w: rebind.example", errPrivateUpstreamDestination),
	}
	w := httptest.NewRecorder()
	(&Server{}).writeTransportFailure(w, &metrics.Record{}, ir.Chat, raw)
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "secret-query") || strings.Contains(w.Body.String(), "rebind.example") || !strings.Contains(w.Body.String(), "private or local address") {
		t.Fatalf("transport private error status=%d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	writeModelsError(w, raw)
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "secret-query") || strings.Contains(w.Body.String(), "rebind.example") || !strings.Contains(w.Body.String(), "private or local address") {
		t.Fatalf("models private error status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestGuardedDialerHonorsExplicitPolicy(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			close(accepted)
			conn.Close()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dial := guardedDialContext(&net.Dialer{Timeout: time.Second})
	ctx := withUpstreamPrivatePolicy(context.Background(), true)
	conn, err := dial(ctx, "tcp", net.JoinHostPort("localhost", port))
	if err != nil {
		t.Fatalf("explicitly allowed localhost dial: %v", err)
	}
	conn.Close()
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("allowed dial did not reach the local listener")
	}
}
