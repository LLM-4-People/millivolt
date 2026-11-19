package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/metrics"
	"github.com/LLM-4-People/millivolt/internal/plugincred"
)

// TestPluginHookFinalizeOrderAndCredentialBinding pins the proxy half of the
// async plugin delivery contract: the hook fires exactly once per finalized
// request, AFTER the record is committed to the recorder (the deferred
// Record stays before PublishLive begin and before the hook), and the
// context carries the request's provider credential bound to the exact
// host[:port] of the request's own provider target.
func TestPluginHookFinalizeOrderAndCredentialBinding(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"1","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()
	upstreamHost, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	buf := metrics.NewBuffer(100)
	srv := New(config.Default(), buf)
	type hookCapture struct {
		recID    string
		status   int
		endSet   bool
		cred     *plugincred.Credential
		recorded bool
	}
	hookCh := make(chan hookCapture, 2)
	srv.PluginHook = func(ctx context.Context, rec *metrics.Record) {
		snap := buf.Snapshot()
		recorded := false
		for _, row := range snap {
			if row.ID == rec.ID {
				recorded = true
			}
		}
		hookCh <- hookCapture{
			recID:    rec.ID,
			status:   rec.StatusCode,
			endSet:   !rec.End.IsZero(),
			cred:     plugincred.From(ctx),
			recorded: recorded,
		}
	}
	proxySrv := httptest.NewServer(srv)
	defer proxySrv.Close()

	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-hook-fixture")
	req.Header.Set("X-Proxy-Base-URL", upstream.URL)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	var capture hookCapture
	select {
	case capture = <-hookCh:
	case <-time.After(3 * time.Second):
		t.Fatal("plugin hook never fired for the finalized request")
	}
	if !capture.recorded {
		t.Fatal("hook fired before the record was committed to the recorder")
	}
	if !capture.endSet || capture.status != http.StatusOK {
		t.Fatalf("hook record not finalized: end=%v status=%d", capture.endSet, capture.status)
	}
	if capture.cred == nil {
		t.Fatal("hook context carries no request credential")
	}
	if capture.cred.Header != "Authorization" || capture.cred.Value != "Bearer sk-hook-fixture" {
		t.Fatalf("credential = %+v", capture.cred)
	}
	if capture.cred.Host != upstreamHost.Host {
		t.Fatalf("credential host = %q, want the provider target host %q", capture.cred.Host, upstreamHost.Host)
	}
	select {
	case extra := <-hookCh:
		t.Fatalf("hook fired more than once: %+v", extra)
	default:
	}
	// The stored row and the hook saw the same record id.
	snap := waitForRecord(t, buf, 1)
	if snap[0].ID != capture.recID {
		t.Fatalf("hook id %q != recorded id %q", capture.recID, snap[0].ID)
	}
}

// TestPluginHookAbsentLeavesFinalizeUntouched proves the feature-off path:
// with no hook wired the finalize defer runs exactly as before.
func TestPluginHookAbsentLeavesFinalizeUntouched(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"1","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()
	buf := metrics.NewBuffer(100)
	proxySrv := httptest.NewServer(New(config.Default(), buf))
	defer proxySrv.Close()
	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-hook-fixture")
	req.Header.Set("X-Proxy-Base-URL", upstream.URL)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if snap := waitForRecord(t, buf, 1); len(snap) != 1 {
		t.Fatalf("recorded %d records, want 1", len(snap))
	}
}
