package proxy

// Upstream HTTP/2 stream resets are transient transport failures: the peer
// accepted the connection and then aborted the request stream before any
// response headers, so nothing reached the client and a fresh stream (or a
// fresh connection) is exactly what the ordinary retry ladder exists for.
// These tests pin the classification (the peer-reset codes that stay final)
// and the end-to-end ladder on a standard-library h2 client.

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/metrics"

	"golang.org/x/net/http2"
)

const h2RetryChatBody = `{"id":"1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

// TestRetryableTransportErrHTTP2StreamCodes pins the transport classifier's
// HTTP/2 verdict: every peer reset is a transient transport failure worth
// another send except the two codes that describe a permanent ALPN mismatch a
// re-send cannot clear.
func TestRetryableTransportErrHTTP2StreamCodes(t *testing.T) {
	cases := []struct {
		code http2.ErrCode
		want bool
	}{
		{http2.ErrCodeProtocol, true},
		{http2.ErrCodeInternal, true},
		{http2.ErrCodeRefusedStream, true},
		{http2.ErrCodeCancel, true},
		{http2.ErrCodeEnhanceYourCalm, true},
		{http2.ErrCodeFlowControl, true},
		{http2.ErrCodeInadequateSecurity, false},
		{http2.ErrCodeHTTP11Required, false},
	}
	for _, c := range cases {
		err := &url.Error{Op: "Post", URL: "https://upstream.example/v1/chat/completions",
			Err: http2.StreamError{StreamID: 3, Code: c.code}}
		if got := isRetryableTransportErr(err); got != c.want {
			t.Errorf("stream error %s: isRetryableTransportErr = %v, want %v", c.code, got, c.want)
		}
	}
}

// h2StreamResetUpstream serves HTTP/2 over TLS and aborts the first request
// stream before any response header, the exact shape net/http surfaces as
// "stream error: stream ID N; INTERNAL_ERROR; received from peer". Later
// requests get a complete minimal completion.
func h2StreamResetUpstream(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, h2RetryChatBody)
	}))
	up.EnableHTTP2 = true
	up.StartTLS()
	return up
}

// TestStreamHTTP2ResetRetryRecovers drives the real ladder over a real h2
// peer reset: the first send dies at the transport, the absorbed attempt is
// logged, and the re-send completes the client's request.
func TestStreamHTTP2ResetRetryRecovers(t *testing.T) {
	var hits atomic.Int32
	upstream := h2StreamResetUpstream(t, &hits)
	defer upstream.Close()

	buf := metrics.NewBuffer(16)
	cfg := config.Default()
	cfg.MaxRetries = 1
	cfg.BaseBackoff = time.Millisecond
	cfg.MaxBackoff = 2 * time.Millisecond
	s := New(cfg, buf)
	s.client.Store(upstream.Client())
	srv := httptest.NewServer(s)
	defer srv.Close()

	resp := postChat(t, srv.URL, upstream.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the absorbed h2 reset", resp.StatusCode)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream sends = %d, want 2 (reset absorbed + successful re-send)", got)
	}
	rec := waitForRecord(t, buf, 1)[0]
	if rec.Retries != 1 || len(rec.Attempts) != 1 || rec.Attempts[0].ErrorType != metrics.TypeTransport {
		t.Fatalf("absorbed h2 reset not logged: retries=%d attempts=%+v", rec.Retries, rec.Attempts)
	}
}

// TestStreamHTTP2ResetExhaustedIsUnreachable pins the no-budget twin: with the
// ladder disabled the same reset surfaces as the canonical 502
// upstream_unreachable, so retries are budget-bound, not unbounded.
func TestStreamHTTP2ResetExhaustedIsUnreachable(t *testing.T) {
	var hits atomic.Int32
	upstream := h2StreamResetUpstream(t, &hits)
	defer upstream.Close()

	buf := metrics.NewBuffer(16)
	cfg := config.Default()
	cfg.MaxRetries = 0
	s := New(cfg, buf)
	s.client.Store(upstream.Client())
	srv := httptest.NewServer(s)
	defer srv.Close()

	resp := postChat(t, srv.URL, upstream.URL, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 with no retry budget", resp.StatusCode)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream sends = %d, want 1 (max_retries=0)", got)
	}
	rec := waitForRecord(t, buf, 1)[0]
	if rec.StatusCode != http.StatusBadGateway || rec.ErrorType != metrics.TypeUpstreamUnreachable {
		t.Fatalf("record = status %d type %q, want 502/upstream_unreachable", rec.StatusCode, rec.ErrorType)
	}
}

// streamResetOnceTransport reproduces the live shape exactly: the first send
// returns net/http's *url.Error-wrapped HTTP/2 stream error, later sends reach
// a normal upstream. It pins the user-visible message and the retry, while the
// real-h2 tests above pin that the standard transport's own StreamError is
// recognized through its x/net conversion.
type streamResetOnceTransport struct {
	first atomic.Bool
	inner http.RoundTripper
}

func (t *streamResetOnceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.first.CompareAndSwap(false, true) {
		return nil, &url.Error{Op: "Post", URL: req.URL.String(),
			Err: http2.StreamError{StreamID: 3, Code: http2.ErrCodeProtocol, Cause: errors.New("received from peer")}}
	}
	return t.inner.RoundTrip(req)
}

// TestStreamHTTP2ProtocolErrorRetryRecovers is the reported regression: the
// exact "stream error: stream ID 3; PROTOCOL_ERROR; received from peer" used
// to surface as 502 upstream_unreachable with retries=0; it must take the
// ordinary transient ladder instead.
func TestStreamHTTP2ProtocolErrorRetryRecovers(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, h2RetryChatBody)
	}))
	defer upstream.Close()

	buf := metrics.NewBuffer(16)
	cfg := config.Default()
	cfg.MaxRetries = 1
	cfg.BaseBackoff = time.Millisecond
	cfg.MaxBackoff = 2 * time.Millisecond
	s := New(cfg, buf)
	s.client.Store(&http.Client{Transport: &streamResetOnceTransport{inner: http.DefaultTransport}})
	srv := httptest.NewServer(s)
	defer srv.Close()

	resp := postChat(t, srv.URL, upstream.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the absorbed PROTOCOL_ERROR", resp.StatusCode)
	}
	rec := waitForRecord(t, buf, 1)[0]
	if rec.Retries != 1 || len(rec.Attempts) != 1 || rec.Attempts[0].ErrorType != metrics.TypeTransport {
		t.Fatalf("absorbed PROTOCOL_ERROR not logged: retries=%d attempts=%+v", rec.Retries, rec.Attempts)
	}
	if !strings.Contains(rec.Attempts[0].ErrorMsg, "PROTOCOL_ERROR; received from peer") {
		t.Fatalf("attempt message = %q, want the peer PROTOCOL_ERROR text", rec.Attempts[0].ErrorMsg)
	}
}
