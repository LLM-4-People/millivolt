package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Stateless per-request access-token refresh.
//
// The proxy holds no credentials, no token cache, and no session state: a
// client that wants expired-token healing sends its own refresh token per
// request in the X-Proxy-Refresh-Token routing header. When the presented
// access token is a JWT whose `exp` has passed (or is about to), the proxy
// exchanges that refresh token at the provider's refresh endpoint. Inference
// always uses handback: HTTP 401 with code "token_expired" and the fresh
// access_token in the error body, plus refresh_token only when the exchange
// returns a different replacement. No inference is sent. The client adopts
// the returned credentials and retries so subsequent requests do not keep
// re-exchanging the expired access token.
// Model discovery instead uses the refreshed key transparently and returns no
// tokens, preserving its separate constructed-list contract.
//
// Everything is derived from the request itself: the decision reads the exp
// claim out of the presented token, and the only credential involved is the
// one the client just sent. Providers without a known refresh mechanism, keys
// that are not JWTs (plain API keys), absent refresh tokens, and a disabled
// config knob all pass through completely untouched (deny by default). A
// failed exchange is fail-open: the original request is proxied unchanged and
// the provider's own 401 reaches the client - the proxy never invents an
// error and never blocks a request over metrics-grade extras.
const (
	// jwtRefreshMargin refreshes before the exp claim to reduce early-request
	// expiry risk; it cannot guarantee validity throughout a long generation.
	// Internal safety margin, not user-tunable.
	jwtRefreshMargin = 60 * time.Second
	// tokenHTTPTimeout bounds one token-endpoint exchange (a small JSON
	// request/response, never an LLM stream). Internal guardrail, not
	// user-tunable.
	tokenHTTPTimeout = 15 * time.Second
)

// xaiOAuthClientID is xAI's OAuth client for the official grok CLI device
// flow (scopes include grok-cli:access api:access). scripts/grok-login.sh -
// the END USER's first-time interactive login, which the proxy never invokes -
// mints tokens for the SAME registration, so the two must stay identical:
// pinned by TestAutoRefreshClientIDMatchesLoginScript.
const xaiOAuthClientID = "b1a00492-073a-47ea-816f-4c329264a828"

// tokenHTTPClient calls only provider token endpoints (small JSON replies,
// never an LLM stream), so it shares nothing with the upstream pool.
// Test hook: tests repoint it at an httptest server.
var tokenHTTPClient = &http.Client{Timeout: tokenHTTPTimeout, CheckRedirect: preserveUpstreamRedirect}

// xaiTokenEndpoint is xAI's OAuth token endpoint - refresh lives on the auth
// host, not under the API base URL. Test hook for mock endpoints.
var xaiTokenEndpoint = "https://auth.x.ai/oauth2/token"

// tokenRefreshFlight is one in-flight exchange. Waiters join it; the map entry
// is deleted before done closes, so a later caller starts a fresh exchange
// instead of reusing a completed result (the proxy still holds no credentials).
type tokenRefreshFlight struct {
	done    chan struct{}
	access  string
	refresh string
	err     error
}

type tokenRefreshCoalescer struct {
	mu sync.Mutex
	m  map[string]*tokenRefreshFlight
}

// do coalesces concurrent refreshes for the same provider + refresh token.
// The key is a hash; the token itself is never retained. The exchange runs on
// a detached, bounded context so one client's cancellation cannot fail the
// others, and every waiter still observes its own context while waiting.
func (c *tokenRefreshCoalescer) do(ctx context.Context, key string, fn func(context.Context) (string, string, error)) (string, string, error) {
	c.mu.Lock()
	if f, ok := c.m[key]; ok {
		c.mu.Unlock()
		select {
		case <-f.done:
			return f.access, f.refresh, f.err
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
	}
	f := &tokenRefreshFlight{done: make(chan struct{})}
	if c.m == nil {
		c.m = make(map[string]*tokenRefreshFlight)
	}
	c.m[key] = f
	c.mu.Unlock()

	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenHTTPTimeout)
	f.access, f.refresh, f.err = fn(actx)
	cancel()

	c.mu.Lock()
	delete(c.m, key)
	c.mu.Unlock()
	close(f.done)
	return f.access, f.refresh, f.err
}

// tokenRefreshKey identifies a coalescing group without retaining the secret.
func tokenRefreshKey(t *target, refreshToken string) string {
	sum := sha256.Sum256([]byte(t.format + "\x00" + t.baseURL + "\x00" + refreshToken))
	return hex.EncodeToString(sum[:])
}

// refreshedTokens is the outcome of a successful refresh exchange. refresh is
// empty when the provider omitted a refresh token or returned the same value
// the client already sent.
type refreshedTokens struct {
	access  string
	refresh string
}

// jwtClaims carries the only claim the refresh decision reads. The proxy
// never verifies the signature - the upstream validates the token; exp only
// decides whether a refresh is worth attempting.
type jwtClaims struct {
	Exp int64 `json:"exp"`
}

// parseJWTClaims decodes the payload segment of a JWT-shaped token. Anything
// that is not a well-formed three-segment token with a decodable payload
// yields ok=false.
func parseJWTClaims(token string) (jwtClaims, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return jwtClaims{}, false
	}
	p := parts[1]
	if pad := len(p) % 4; pad != 0 {
		p += strings.Repeat("=", 4-pad)
	}
	raw, err := base64.URLEncoding.DecodeString(p)
	if err != nil {
		return jwtClaims{}, false
	}
	var c jwtClaims
	if json.Unmarshal(raw, &c) != nil {
		return jwtClaims{}, false
	}
	return c, true
}

// jwtExpiring reports whether the token is a JWT whose exp has passed or
// falls within the refresh margin. Non-JWT keys (xai-…, sk-…) are never
// "expiring" and never touched.
func jwtExpiring(token string, now time.Time) bool {
	c, ok := parseJWTClaims(token)
	if !ok || c.Exp == 0 {
		return false
	}
	return now.Add(jwtRefreshMargin).After(time.Unix(c.Exp, 0))
}

// refreshAccessToken exchanges the client's refresh token with the provider.
// The provider label is derived from the base URL (never client-supplied), so
// the switch is on the same identity the dashboard groups by; unknown
// providers are rejected here and the caller passes the original key through.
func refreshAccessToken(ctx context.Context, t *target, refreshToken string, maxBytes int64) (refreshedTokens, error) {
	ctx = withUpstreamPrivatePolicy(ctx, t.allowPrivate)
	switch t.provider {
	case "x.ai":
		return refreshXAI(ctx, refreshToken, maxBytes)
	case "cursor.sh":
		return refreshCursor(ctx, t.baseURL, refreshToken, maxBytes)
	default:
		return refreshedTokens{}, fmt.Errorf("no token refresh mechanism for provider %q", t.provider)
	}
}

// exchangeToken POSTs a prepared token-endpoint request and decodes the
// response through pick. Non-200, oversize, unparsable, and access-less
// responses are all "exchange failed" - never partial success.
func exchangeToken(req *http.Request, maxBytes int64, pick func([]byte) (access, refresh string, err error)) (refreshedTokens, error) {
	resp, err := tokenHTTPClient.Do(req)
	if err != nil {
		return refreshedTokens{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return refreshedTokens{}, err
	}
	if int64(len(body)) > maxBytes {
		return refreshedTokens{}, fmt.Errorf("token endpoint response exceeds %d bytes", maxBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return refreshedTokens{}, fmt.Errorf("token endpoint returned HTTP %d", resp.StatusCode)
	}
	access, refresh, err := pick(body)
	if err != nil {
		return refreshedTokens{}, err
	}
	if access == "" {
		return refreshedTokens{}, fmt.Errorf("token response carried no access token")
	}
	return refreshedTokens{access: access, refresh: refresh}, nil
}

// refreshXAI owns the OAuth refresh_token grant against auth.x.ai, not the
// client-facing handback policy shared by all inference refresh mechanisms.
func refreshXAI(ctx context.Context, refreshToken string, maxBytes int64) (refreshedTokens, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", xaiOAuthClientID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, xaiTokenEndpoint,
		strings.NewReader(form.Encode()))
	if err != nil {
		return refreshedTokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return exchangeToken(req, maxBytes, func(body []byte) (string, string, error) {
		var out struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return "", "", fmt.Errorf("unparsable x.ai token response")
		}
		return out.AccessToken, out.RefreshToken, nil
	})
}

// refreshCursor exchanges the refresh token at Cursor's
// auth/exchange_user_api_key endpoint on the SAME host the client targets -
// the refresh token rides as a Bearer header on an empty JSON body (the same
// exchange Cursor's own CLI login performs; not an OAuth grant flow).
func refreshCursor(ctx context.Context, baseURL, refreshToken string, maxBytes int64) (refreshedTokens, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(baseURL, "/")+"/auth/exchange_user_api_key", strings.NewReader("{}"))
	if err != nil {
		return refreshedTokens{}, err
	}
	req.Header.Set("Authorization", "Bearer "+refreshToken)
	req.Header.Set("Content-Type", "application/json")
	return exchangeToken(req, maxBytes, func(body []byte) (string, string, error) {
		var out struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return "", "", fmt.Errorf("unparsable cursor token response")
		}
		return out.AccessToken, out.RefreshToken, nil
	})
}

// refreshKeyIfExpired returns the access token to send upstream: the
// presented key itself, unless auto-refresh is on, the client supplied a
// refresh token, the presented token is an expiring JWT, and the provider has
// a known refresh mechanism - then the fresh pair. The bool reports that an
// exchange happened (and the fresh tokens should ride back to the client).
// The original key is always returned on any failure: fail-open passthrough.
func (s *Server) refreshKeyIfExpired(r *http.Request, t *target, key string) (string, refreshedTokens, bool) {
	if !s.cfg().AutoTokenRefresh {
		return key, refreshedTokens{}, false
	}
	refreshToken := strings.TrimSpace(r.Header.Get(hdrRefreshToken))
	if refreshToken == "" || !jwtExpiring(key, time.Now()) {
		return key, refreshedTokens{}, false
	}
	ctx := r.Context()
	// The client's own Timeout already bounds the whole exchange; only mirror
	// it into the context when one is actually set (a zero Timeout means "no
	// deadline" - a 0s WithTimeout would expire the exchange before it starts).
	if d := tokenHTTPClient.Timeout; d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	access, refresh, err := s.tokenRefresh.do(ctx, tokenRefreshKey(t, refreshToken), func(exchangeCtx context.Context) (string, string, error) {
		pair, err := refreshAccessToken(exchangeCtx, t, refreshToken, int64(s.cfg().TokenResponseMaxBytes))
		return pair.access, pair.refresh, err
	})
	if err != nil || access == "" {
		return key, refreshedTokens{}, false
	}
	if strings.TrimSpace(refresh) == refreshToken {
		refresh = ""
	}
	return access, refreshedTokens{access: access, refresh: refresh}, true
}

// resolveKey is the single inference-refresh policy owner. Any successful
// exchange writes handback and returns ok=false: the caller must stop before
// admission, upstream inference or recording. Otherwise preserve the key.
func (s *Server) resolveKey(w http.ResponseWriter, r *http.Request, t *target, key string) (string, bool) {
	_, fresh, refreshed := s.refreshKeyIfExpired(r, t, key)
	if !refreshed {
		return key, true
	}
	writeTokenHandback(w, fresh)
	return "", false
}

// resolveKeyTransparent preserves model discovery's separate contract for every
// mechanism: use the fresh token without returning tokens or handback.
// On failed or inapplicable refresh, the original key goes upstream.
func (s *Server) resolveKeyTransparent(r *http.Request, t *target, key string) string {
	freshKey, _, refreshed := s.refreshKeyIfExpired(r, t, key)
	if refreshed {
		return freshKey
	}
	return key
}

const (
	// tokenHandbackType/Code classify the handback response for clients: an
	// auth failure whose code tells the client to adopt returned credentials
	// and retry. Not user-tunable.
	tokenHandbackType = "authentication_error"
	tokenHandbackCode = "token_expired"
)

// tokenHandbackError is the OpenAI-shaped 401 body for inference handback.
// access_token is always present after a successful exchange; refresh_token is
// omitted when the provider did not return a different replacement.
type tokenHandbackError struct {
	Message      string `json:"message"`
	Type         string `json:"type"`
	Code         string `json:"code"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
}

// tokenHandbackMessage tells the client what happened and includes the
// credentials to adopt. Generic clients that only surface error.message still
// receive the new token; structured fields remain the parse path.
func tokenHandbackMessage(fresh refreshedTokens) string {
	msg := "access token expired or expiring: adopt access_token " + fresh.access
	if fresh.refresh != "" {
		msg += " and refresh_token " + fresh.refresh
	}
	return msg + " from this response, then retry; retain the existing refresh token if no replacement is returned"
}

// writeTokenHandback returns refreshed credentials instead of sending inference.
// The 401/code/body tell the client to adopt them before retrying. Credentials
// live in the error object, not response headers. Client retry policies are
// outside the proxy's control.
// No metrics record is written: no LLM call happened; the retried request
// (with the swapped key) is the one that lands in the log.
func writeTokenHandback(w http.ResponseWriter, fresh refreshedTokens) {
	body, _ := json.Marshal(map[string]any{
		"error": tokenHandbackError{
			Message:      tokenHandbackMessage(fresh),
			Type:         tokenHandbackType,
			Code:         tokenHandbackCode,
			AccessToken:  fresh.access,
			RefreshToken: fresh.refresh,
		},
	})
	http.Error(w, string(body), http.StatusUnauthorized)
}
