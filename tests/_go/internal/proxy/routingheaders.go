package proxy

// Drift fences for the routing-header boundary. The strip-set test pins the
// constants behind isProxyControlHeaders; the grammar test pins the single
// exported RFC 7230 field-value check and the deliberate empty-value split
// between its callers.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/metrics"
)

func TestRoutingControlConstantsAreStripped(t *testing.T) {
	// The enumeration of every routing/control header constant. A new
	// constant joins this list; if it is missing from the strip set the
	// test fails.
	for _, h := range []string{
		hdrBaseURL, hdrAuthHeader, hdrAuthPrefix, hdrPath, hdrQuery,
		hdrHeaders, hdrKey, hdrRefreshToken, hdrProvider, hdrAccessToken,
		hdrTimeout, hdrFormat, hdrInFormat, hdrMaxConcurrency, hdrSession,
		hdrParentSession, hdrClient,
		hdrLimitConcurrency, hdrLimitRequests, hdrLimitTokens,
	} {
		for _, spelling := range []string{h, strings.ToLower(h), strings.ToUpper(h)} {
			if !isProxyControlHeader(spelling) {
				t.Errorf("routing control header %q (%q) is not stripped", h, spelling)
			}
		}
	}
	// Defensive extras without constants stay stripped, with their reasons
	// documented in the strip-set builder.
	for _, h := range []string{"Authorization", "COOKIE"} {
		if !isProxyControlHeader(h) {
			t.Errorf("defensive strip entry %q was lost", h)
		}
	}
	// Everything else keeps passing: the strip must not over-strip client
	// headers (deny by default never widens into a deny-all).
	for _, h := range []string{"X-Custom-Header", "User-Agent", "Accept", "X-Stainless-Lang", "X-Request-Id"} {
		if isProxyControlHeader(h) {
			t.Errorf("unrelated header %q must not be stripped", h)
		}
	}
}

func TestUnknownPathSameProtocolKeepsPath(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "http://proxy/openai/deployments/foo/chat/completions", nil)
	r.Header.Set(hdrBaseURL, "https://api.example")
	r.Header.Set(hdrInFormat, "openai")
	r.Header.Set(hdrFormat, "openai")
	tgt, err := resolveTarget(r, proxyTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	if tgt.translate {
		t.Fatalf("same-protocol request was marked translated: %+v", tgt)
	}
	if tgt.path != "" {
		t.Fatalf("unknown same-protocol path was rewritten to %q", tgt.path)
	}
}

func TestUnknownPathTranslatedUsesTargetPath(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "http://proxy/openai/deployments/foo/chat/completions", nil)
	r.Header.Set(hdrBaseURL, "https://api.example")
	r.Header.Set(hdrInFormat, "openai")
	r.Header.Set(hdrFormat, "anthropic")
	tgt, err := resolveTarget(r, proxyTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	if !tgt.translate {
		t.Fatalf("translated request was not marked translated: %+v", tgt)
	}
	if tgt.path != "/v1/messages" {
		t.Fatalf("translated path = %q, want /v1/messages", tgt.path)
	}
}

// TestResponsesHostileMaxOutputTokensRejected proves the hostile bound covers
// every cap spelling, names the client's own field, and that mixing cap
// families fails closed before any upstream send.
func TestResponsesHostileMaxOutputTokensRejected(t *testing.T) {
	const chatMessages = `"messages":[{"role":"user","content":"hi"}]`
	for _, tc := range []struct {
		name string
		path string
		body string
		want string
	}{
		{
			name: "responses max_output_tokens",
			path: "/v1/responses",
			body: `{"model":"m","input":"hi","max_output_tokens":1000001}`,
			want: "max_output_tokens must not exceed",
		},
		{
			name: "responses max_tokens",
			path: "/v1/responses",
			body: `{"model":"m","input":"hi","max_tokens":1000001}`,
			want: "max_tokens must not exceed",
		},
		{
			name: "chat max_tokens",
			path: "/v1/chat/completions",
			body: `{"model":"m",` + chatMessages + `,"max_tokens":1000001}`,
			want: "max_tokens must not exceed",
		},
		{
			name: "chat max_completion_tokens",
			path: "/v1/chat/completions",
			body: `{"model":"m",` + chatMessages + `,"max_completion_tokens":1000001}`,
			want: "max_completion_tokens must not exceed",
		},
		{
			name: "conflicting spellings",
			path: "/v1/responses",
			body: `{"model":"m","input":"hi","max_tokens":1,"max_output_tokens":1000001}`,
			want: "max_output_tokens cannot be combined",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newFixtureUpstream(t, "application/json", 200, `{}`)
			s := New(proxyTestConfig(), metrics.Noop{})
			s.client.Store(&http.Client{Transport: rewriteTransport{target: up.server.URL}})
			w := proxyRequest(t, s, tc.path, "anthropic", tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", w.Code, w.Body.String())
			}
			if up.calls.Load() != 0 {
				t.Fatalf("upstream was called %d times before the cap rejection", up.calls.Load())
			}
			if !strings.Contains(w.Body.String(), tc.want) {
				t.Fatalf("rejection does not say %q: %s", tc.want, w.Body.String())
			}
		})
	}
}

// TestInFormatStripFence pins the client-protocol override in the same strip
// set as every other routing control header: it selects the inbound wire and
// must never reach the upstream.
func TestInFormatStripFence(t *testing.T) {
	for _, spelling := range []string{hdrInFormat, "x-proxy-in-format", "X-PROXY-IN-FORMAT"} {
		if !isProxyControlHeader(spelling) {
			t.Fatalf("client-protocol override %q is not stripped", spelling)
		}
	}
}

// The RFC 7230 field-value grammar has one shared export
// (config.ValidHeaderValue); the empty-string policy deliberately stays with
// each caller: the auth-prefix parse accepts an explicitly empty prefix
// (raw key with no scheme), the provider-header mapping rejects one (pinned
// by the "empty value" row in the config suite), and invalid control bytes
// never pass anywhere.
func TestHeaderValueGrammarSplit(t *testing.T) {
	if !config.ValidHeaderValue("") {
		t.Error("grammar must accept the empty value: emptiness is caller policy")
	}
	for _, v := range []string{"v", "Bearer ", "tab\tvalue", "caf\xc3\xa9 unicode", "obs-text \xff"} {
		if !config.ValidHeaderValue(v) {
			t.Errorf("ValidHeaderValue(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"one\ntwo", "one\rtwo", "nul\x00byte", "ctl\x01byte", "del\x7fbyte"} {
		if config.ValidHeaderValue(v) {
			t.Errorf("ValidHeaderValue(%q) = true, want false", v)
		}
	}
	// resolveTarget keeps the split: an explicit empty X-Proxy-Auth-Prefix
	// parses (raw key with no "Bearer "), an invalid character is rejected
	// at the boundary, and X-Proxy-Headers values share the same grammar.
	r := httptest.NewRequest(http.MethodPost, "http://proxy/v1/chat/completions", nil)
	r.Header.Set(hdrBaseURL, "https://api.example")
	r.Header.Set(hdrAuthPrefix, "")
	if _, err := resolveTarget(r, proxyTestConfig()); err != nil {
		t.Fatalf("explicit empty auth prefix must parse: %v", err)
	}
	r = httptest.NewRequest(http.MethodPost, "http://proxy/v1/chat/completions", nil)
	r.Header.Set(hdrBaseURL, "https://api.example")
	r.Header.Set(hdrAuthPrefix, "bad\nvalue")
	if _, err := resolveTarget(r, proxyTestConfig()); err == nil {
		t.Error("newline in auth prefix accepted: want a routing-boundary rejection")
	}
	r = httptest.NewRequest(http.MethodPost, "http://proxy/v1/chat/completions", nil)
	r.Header.Set(hdrBaseURL, "https://api.example")
	r.Header.Set(hdrHeaders, "{\"X-A\":[\"bad\x01value\"]}")
	if _, err := resolveTarget(r, proxyTestConfig()); err == nil {
		t.Error("control byte in X-Proxy-Headers value accepted: want a routing-boundary rejection")
	}
}

// TestInvalidRoutingHeaderRejectionWording pins the 400 wire contract for a
// malformed routing header served through ServeHTTP: errInvalidHeader's
// "invalid <header> <value>" wording inside the OpenAI JSON error envelope.
// The sink is the canonical EncodeOpenAIError envelope (message/type plus the
// nullable param/code fields); the wording is the contract SDKs and docs match.
func TestInvalidRoutingHeaderRejectionWording(t *testing.T) {
	s := New(proxyTestConfig(), metrics.Noop{})
	r := httptest.NewRequest(http.MethodPost, "http://proxy/v1/chat/completions",
		strings.NewReader(`{"model":"m"}`))
	r.Header.Set(hdrBaseURL, "http://127.0.0.1:9")
	r.Header.Set(hdrTimeout, "abc")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("body %q is not a JSON error envelope: %v", rec.Body.String(), err)
	}
	if envelope.Error.Message != `invalid X-Proxy-Timeout-Ms "abc"` ||
		envelope.Error.Type != "invalid_request_error" {
		t.Fatalf("body = %s, want invalid_request_error / %q", rec.Body.String(), `invalid X-Proxy-Timeout-Ms "abc"`)
	}
}

// TestRoutingHeaderErrorEchoBounded pins the bounded echo on every
// client-controlled value that reaches a routing rejection. A header-sized
// value (or the HTML escaping of one) must not turn a 400 into a multi-megabyte
// JSON body, while normal malformed values keep their exact wording.
func TestRoutingHeaderErrorEchoBounded(t *testing.T) {
	hostile := strings.Repeat("<", hostileLabelBytes)
	hostileASCII := strings.Repeat("a", hostileLabelBytes)
	// adminjson's own body cap is 1 MiB, so the duplicate-key echo fixture stays
	// under it while still being far larger than the error echo bound.
	hostileHalf := strings.Repeat("<", 400<<10)
	allowed := func() *config.Config {
		cfg := proxyTestConfig()
		cfg.AllowedBaseURLs = []string{"https://allowed.example"}
		return cfg
	}
	for _, tc := range []struct {
		name      string
		configure func(*http.Request)
		cfg       *config.Config
	}{
		{"timeout", func(r *http.Request) { r.Header.Set(hdrTimeout, hostile) }, proxyTestConfig()},
		{"base userinfo", func(r *http.Request) { r.Header.Set(hdrBaseURL, "https://u:p@"+hostileASCII) }, proxyTestConfig()},
		{"base scheme", func(r *http.Request) { r.Header.Set(hdrBaseURL, hostileASCII+"://fixture.example") }, proxyTestConfig()},
		{"base allowed list", func(r *http.Request) { r.Header.Set(hdrBaseURL, "http://fixture.example/"+hostileASCII) }, allowed()},
		{"auth header name", func(r *http.Request) { r.Header.Set(hdrAuthHeader, hostile) }, proxyTestConfig()},
		{"format", func(r *http.Request) { r.Header.Set(hdrFormat, hostile) }, proxyTestConfig()},
		{"injected header name", func(r *http.Request) { r.Header.Set(hdrHeaders, `{"`+hostileHalf+`":["v"]}`) }, proxyTestConfig()},
		{"injected duplicate header name", func(r *http.Request) {
			r.Header.Set(hdrHeaders, `{"`+hostileHalf+`":["v"],"`+hostileHalf+`":["v2"]}`)
		}, proxyTestConfig()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "http://proxy/v1/chat/completions", nil)
			r.Header.Set(hdrBaseURL, "http://fixture.example")
			tc.configure(r)
			_, err := resolveTarget(r, tc.cfg)
			if err == nil {
				t.Fatal("expected a routing rejection")
			}
			msg := err.Error()
			if len(msg) > 1024 {
				t.Fatalf("error message retained %d bytes, want a bounded echo", len(msg))
			}
			if body := errJSON(typeInvalidRequestError, msg); len(body) > 8<<10 {
				t.Fatalf("error body = %d bytes, want <= 8 KiB", len(body))
			}
		})
	}

	for _, tc := range []struct {
		name, header, value, want string
		cfg                       *config.Config
	}{
		{"timeout", hdrTimeout, "nope", `invalid X-Proxy-Timeout-Ms "nope"`, proxyTestConfig()},
		{"base parse", hdrBaseURL, "://", `invalid X-Proxy-Base-URL "://"`, proxyTestConfig()},
		{"base userinfo", hdrBaseURL, "https://u:p@fixture.example/v1",
			`invalid X-Proxy-Base-URL "https://u:p@fixture.example/v1": userinfo, query, and fragment are not allowed in a base URL`, proxyTestConfig()},
		{"scheme", hdrBaseURL, "ftp://fixture.example/v1", `unsupported X-Proxy-Base-URL scheme "ftp"`, proxyTestConfig()},
		{"auth header", hdrAuthHeader, "bad header", `invalid X-Proxy-Auth-Header header "bad header"`, proxyTestConfig()},
		{"format", hdrFormat, "xml", `unsupported X-Proxy-Format "xml"`, proxyTestConfig()},
		{"allowed list", hdrBaseURL, "https://other.example/v1", `base URL "https://other.example/v1" not in allowed list`, allowed()},
		{"injected header name", hdrHeaders, `{"bad name":["v"]}`,
			`invalid X-Proxy-Headers header: "bad name" is not a valid header name (RFC 7230 token)`, proxyTestConfig()},
	} {
		t.Run("normal "+tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "http://proxy/v1/chat/completions", nil)
			r.Header.Set(hdrBaseURL, "http://fixture.example")
			r.Header.Set(tc.header, tc.value)
			_, err := resolveTarget(r, tc.cfg)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}

	// The full wire response stays bounded too, including JSON HTML escaping
	// and http.Error's trailing newline.
	s := New(proxyTestConfig(), metrics.Noop{})
	r := httptest.NewRequest(http.MethodPost, "http://proxy/v1/chat/completions",
		strings.NewReader(`{"model":"m"}`))
	r.Header.Set(hdrBaseURL, "http://127.0.0.1:9")
	r.Header.Set(hdrTimeout, hostile)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest || rec.Body.Len() > 8<<10 {
		t.Fatalf("hostile timeout response = %d/%d bytes, want 400 with a bounded body", rec.Code, rec.Body.Len())
	}
}

// TestMixedTokenCapSpellingsRejectedInRange pins DUP-5: the conflict rule is
// independent of the hostile range bound, on both client wire families.
func TestMixedTokenCapSpellingsRejectedInRange(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
	}{
		{
			name: "responses client",
			path: "/v1/responses",
			body: `{"model":"m","input":"hi","max_tokens":1,"max_output_tokens":2}`,
		},
		{
			name: "chat client",
			path: "/v1/chat/completions",
			body: `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":1,"max_output_tokens":2}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newFixtureUpstream(t, "application/json", 200, `{}`)
			s := New(proxyTestConfig(), metrics.Noop{})
			s.client.Store(&http.Client{Transport: rewriteTransport{target: up.server.URL}})
			w := proxyRequest(t, s, tc.path, "anthropic", tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "cannot be combined") {
				t.Fatalf("rejection does not name the conflict: %s", w.Body.String())
			}
			if up.calls.Load() != 0 {
				t.Fatalf("upstream was called %d times before the conflict rejection", up.calls.Load())
			}
		})
	}
}

// TestHostileTokenCapFallbackNeutral pins the ambiguous-source branch: when
// only the record carries the value and the body no longer names a field, the
// rejection uses the neutral "output token cap" wording.
func TestHostileTokenCapFallbackNeutral(t *testing.T) {
	n := maxRequestOutputTokens + 1
	rec := &metrics.Record{ReqMaxTokens: &n}
	fallback := fmt.Sprintf("output token cap must not exceed %d", maxRequestOutputTokens)
	if got := tokenCapViolation([]byte(`{}`), rec); got != fallback {
		t.Fatalf("fallback reason = %q, want the neutral name", got)
	}
	if got := tokenCapViolation(nil, rec); got != fallback {
		t.Fatalf("nil-body reason = %q, want the neutral name", got)
	}
	if got := tokenCapViolation([]byte(`{"max_output_tokens":2}`), rec); got != fallback {
		t.Fatalf("non-hostile body reason = %q, want the record fallback", got)
	}
	if got := tokenCapViolation([]byte(`{"max_output_tokens":1000001}`), nil); !strings.HasPrefix(got, "max_output_tokens ") {
		t.Fatalf("body reason = %q, want max_output_tokens", got)
	}
}
