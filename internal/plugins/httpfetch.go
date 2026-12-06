package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging"
	"github.com/LLM-4-People/millivolt/internal/plugincred"
)

// Generic http:fetch bounds. These guardrails are host-owned: a guest cannot
// widen them by changing its request payload. Out-of-range guest parameters
// are rejected, never clamped (R1-32).
const (
	maxFetchURLBytes      = 2048
	maxFetchHeaderBytes   = 4096
	maxFetchHeaderEntries = 16
	maxFetchCredential    = plugincred.MaxValueBytes
	maxFetchResponseBytes = 64 << 10
	// maxFetchEnvelopeBytes is the named JSON envelope allowance around the
	// URL and headers: field names, quotes, braces and the credential/timeout
	// parameters. The total is parity-pinned to the schema limits owner.
	maxFetchEnvelopeBytes = 4096
	maxFetchRequestBytes  = maxFetchURLBytes + maxFetchHeaderBytes + maxFetchEnvelopeBytes
	maxFetchTimeout       = 5 * time.Second
	requestCredentialID   = "request"
	// Credential field caps mirror the schema limits owner
	// (max_fetch_credential_id_bytes / max_fetch_credential_header_bytes);
	// the ABI parity gate pins them, and the mock enforces the same generated
	// constants so a guest cannot pass one boundary and differ at the other.
	maxFetchCredentialIDBytes     = 64
	maxFetchCredentialHeaderBytes = 128

	// credentialEnvPrefix is the only environment family a guest URL may
	// expand. Every other name, including the operator token, is denied
	// before any lookup happens (R1-3).
	credentialEnvPrefix = "MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_"
)

var (
	// The placeholder captures the FULL env name, so its length bound derives
	// from len(credentialEnvPrefix)+maxFetchCredentialIDBytes: every id the
	// credential_id arm accepts has a reachable placeholder. The id image is
	// uppercase with separators normalized to underscores, a many-to-one
	// mapping (foo-bar, foo_bar and foo.bar all map to FOO_BAR);
	// isCredentialEnvName round-trips through credentialEnvName, so only
	// canonical family names expand and out-of-shape placeholders stay inert
	// literals (R2-C15).
	fetchEnvPlaceholder = regexp.MustCompile(fmt.Sprintf(`\$\{env:([A-Z][A-Z0-9_]{0,%d})\}`, len(credentialEnvPrefix)+maxFetchCredentialIDBytes-1))
	fetchCredentialID   = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)
)

type httpFetchRequest struct {
	URL              string            `json:"url"`
	Method           string            `json:"method,omitempty"`
	Headers          map[string]string `json:"headers,omitempty"`
	CredentialID     string            `json:"credential_id,omitempty"`
	CredentialHeader string            `json:"credential_header,omitempty"`
	// Pointers distinguish an omitted parameter (host default) from an
	// explicit zero or negative value (rejected, never clamped).
	TimeoutMs        *int `json:"timeout_ms,omitempty"`
	MaxResponseBytes *int `json:"max_response_bytes,omitempty"`
}

// httpFetchResponse carries only static error class strings. The expanded
// URL can embed credential values, so neither it nor a transport error that
// quotes it ever reaches guest memory or a log line (R1-3).
type httpFetchResponse struct {
	Status int    `json:"status"`
	Body   string `json:"body,omitempty"`
	Error  string `json:"error,omitempty"`
}

// pluginHTTPClient never follows redirects: the allowlist is checked once on
// the expanded URL, so following a redirect would bypass that decision.
var pluginHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func normalizeHTTPHosts(hosts []string) map[string]struct{} {
	out := make(map[string]struct{}, len(hosts))
	for _, host := range hosts {
		// The loader validates every entry through the same grammar owner, so
		// a loaded allowlist is already canonical. Normalizing through it here
		// keeps the runtime key spelling identical to the validated one and
		// drops any dead form a direct caller supplies, fail closed, instead of
		// folding it into the boundary.
		canonical, err := config.CanonicalPluginFetchHost(host)
		if err != nil {
			continue
		}
		out[canonical] = struct{}{}
	}
	return out
}

// credentialEnvName maps one credential id to its environment variable name.
// It is the single owner of the id-to-name mapping; the URL expansion gate
// round-trips through it so the accepted family cannot drift from the names
// the credential lookup actually reads.
func credentialEnvName(id string) (string, bool) {
	if len(id) > maxFetchCredentialIDBytes || !fetchCredentialID.MatchString(id) {
		return "", false
	}
	name := strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(id))
	return credentialEnvPrefix + name, true
}

// isCredentialEnvName reports whether name belongs to the credential family:
// its suffix must round-trip through credentialEnvName, the canonical
// uppercase image of a valid id with separators normalized to underscores.
func isCredentialEnvName(name string) bool {
	suffix, ok := strings.CutPrefix(name, credentialEnvPrefix)
	if !ok {
		return false
	}
	envName, valid := credentialEnvName(strings.ToLower(suffix))
	return valid && envName == name
}

// expandFetchURL expands only credential-family placeholders. A denied or
// missing name fails the whole URL before any request; the error is a static
// class, never the URL or a value.
func expandFetchURL(raw string, lookup func(string) (string, bool)) (string, error) {
	missing := false
	expanded := fetchEnvPlaceholder.ReplaceAllStringFunc(raw, func(match string) string {
		name := match[len("${env:") : len(match)-1]
		if !isCredentialEnvName(name) {
			missing = true
			return ""
		}
		value, ok := lookup(name)
		if !ok || value == "" || strings.ContainsAny(value, " \t\r\n/") {
			missing = true
			return ""
		}
		return value
	})
	if missing {
		return "", fmt.Errorf("fetch URL environment is unavailable")
	}
	if len(expanded) > maxFetchURLBytes {
		return "", fmt.Errorf("fetch URL exceeds host bounds")
	}
	return expanded, nil
}

// fetchErrorClass maps a transport failure to a static guest-visible class.
// A url.Error quotes the full expanded URL, which can embed credential
// values, so the underlying error text is never returned or logged.
func fetchErrorClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "fetch timed out"
	case errors.Is(err, context.Canceled):
		return "fetch canceled"
	default:
		return "fetch transport failed"
	}
}

// fetchRecordID correlates a host-side fetch log line with the tracked
// request when the call carries plugin host state.
func fetchRecordID(ctx context.Context) string {
	if state := currentState(ctx); state != nil {
		return state.recordID
	}
	return ""
}

// fetchHTTP implements the generic outbound fetch capability. It is used by
// the WASM host import and is independently testable with a local server.
func fetchHTTP(ctx context.Context, raw []byte, allowed map[string]struct{}) httpFetchResponse {
	return fetchHTTPWithEnv(ctx, raw, allowed, os.LookupEnv, plugincred.From(ctx), nil)
}

// fetchHTTPWithEnv is the testable boundary: lookup supplies environment
// values, cred the tracked request's provider credential, and client an
// optional transport override (nil uses the no-redirect plugin client).
func fetchHTTPWithEnv(ctx context.Context, raw []byte, allowed map[string]struct{}, lookup func(string) (string, bool), cred *plugincred.Credential, client *http.Client) httpFetchResponse {
	if len(raw) == 0 || len(raw) > maxFetchRequestBytes {
		return httpFetchResponse{Error: "fetch request exceeds host bounds"}
	}
	var req httpFetchRequest
	if err := adminjson.Unmarshal(raw, &req); err != nil {
		return httpFetchResponse{Error: "invalid fetch request"}
	}
	if len(req.URL) == 0 || len(req.URL) > maxFetchURLBytes {
		return httpFetchResponse{Error: "invalid fetch URL"}
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet {
		return httpFetchResponse{Error: "fetch method must be GET"}
	}
	expandedURL, err := expandFetchURL(req.URL, lookup)
	if err != nil {
		return httpFetchResponse{Error: err.Error()}
	}
	u, err := url.Parse(expandedURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return httpFetchResponse{Error: "fetch URL must use https"}
	}
	host := strings.ToLower(u.Host)
	if _, ok := allowed[host]; !ok {
		// The guest-chosen host can embed an expanded credential value, so
		// the refusal line carries the class only, never the destination.
		logging.Printf(fetchRecordID(ctx), "plugin fetch refused: host is not allowlisted")
		return httpFetchResponse{Error: "fetch host is not allowlisted"}
	}

	timeout := maxFetchTimeout
	if req.TimeoutMs != nil {
		if *req.TimeoutMs <= 0 || time.Duration(*req.TimeoutMs)*time.Millisecond > maxFetchTimeout {
			return httpFetchResponse{Error: "fetch timeout out of range"}
		}
		timeout = time.Duration(*req.TimeoutMs) * time.Millisecond
	}
	capBytes := maxFetchResponseBytes
	if req.MaxResponseBytes != nil {
		if *req.MaxResponseBytes <= 0 || *req.MaxResponseBytes > maxFetchResponseBytes {
			return httpFetchResponse{Error: "fetch response cap out of range"}
		}
		capBytes = *req.MaxResponseBytes
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	out, err := http.NewRequestWithContext(callCtx, method, u.String(), nil)
	if err != nil {
		return httpFetchResponse{Error: "invalid fetch request"}
	}
	headerBytes := 0
	for name, value := range req.Headers {
		if name == "" || strings.ContainsAny(name, ":\r\n") || strings.ContainsAny(value, "\r\n") {
			return httpFetchResponse{Error: "invalid fetch header"}
		}
		headerBytes += len(name) + len(value)
		if headerBytes > maxFetchHeaderBytes || len(req.Headers) > maxFetchHeaderEntries {
			return httpFetchResponse{Error: "fetch headers exceed host bounds"}
		}
		out.Header.Set(name, value)
	}
	// The guest-supplied credential fields are bounded by the schema limits
	// owner in both credential arms, before any lookup or attachment: the
	// declared caps are enforced here, not only in the mock (A4).
	if len(req.CredentialID) > maxFetchCredentialIDBytes {
		return httpFetchResponse{Error: "invalid fetch credential id"}
	}
	if len(req.CredentialHeader) > maxFetchCredentialHeaderBytes {
		return httpFetchResponse{Error: "invalid fetch credential header"}
	}
	if req.CredentialID == requestCredentialID {
		if cred == nil || cred.Header == "" || cred.Value == "" ||
			len(cred.Value) > maxFetchCredential || strings.ContainsAny(cred.Value, "\r\n") {
			return httpFetchResponse{Error: "request credential unavailable"}
		}
		// The request credential is the tracked request's own provider key:
		// it attaches only to that provider's exact host[:port], never to
		// another allowlisted destination (R1-19).
		if cred.Host == "" || !strings.EqualFold(host, cred.Host) {
			logging.Printf(fetchRecordID(ctx), "plugin fetch refused: request credential host mismatch for allowlisted host %s", host)
			return httpFetchResponse{Error: "request credential host mismatch"}
		}
		if req.CredentialHeader != "" && !strings.EqualFold(req.CredentialHeader, cred.Header) {
			return httpFetchResponse{Error: "fetch credential header mismatch"}
		}
		headerBytes += len(cred.Header) + len(cred.Value)
		if headerBytes > maxFetchHeaderBytes {
			return httpFetchResponse{Error: "fetch headers exceed host bounds"}
		}
		out.Header.Set(cred.Header, cred.Value)
	} else if req.CredentialID != "" {
		if req.CredentialHeader == "" || strings.ContainsAny(req.CredentialHeader, ":\r\n") {
			return httpFetchResponse{Error: "invalid fetch credential header"}
		}
		envName, ok := credentialEnvName(req.CredentialID)
		if !ok {
			return httpFetchResponse{Error: "invalid fetch credential id"}
		}
		value, ok := lookup(envName)
		if !ok || value == "" || len(value) > maxFetchCredential || strings.ContainsAny(value, "\r\n") {
			return httpFetchResponse{Error: "fetch credential unavailable"}
		}
		headerBytes += len(req.CredentialHeader) + len(value)
		if headerBytes > maxFetchHeaderBytes {
			return httpFetchResponse{Error: "fetch headers exceed host bounds"}
		}
		out.Header.Set(req.CredentialHeader, value)
	}

	if client == nil {
		client = pluginHTTPClient
	}
	resp, err := client.Do(out)
	if err != nil {
		class := fetchErrorClass(err)
		// Past the allowlist the host is operator-known, so the line can
		// name it; the expanded URL and the raw error never appear.
		logging.Printf(fetchRecordID(ctx), "plugin fetch: host %s: %s", host, class)
		return httpFetchResponse{Error: class}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(capBytes)+1))
	if err != nil {
		return httpFetchResponse{Status: resp.StatusCode, Error: "fetch body read failed"}
	}
	if len(body) > capBytes {
		return httpFetchResponse{Status: resp.StatusCode, Error: "fetch body exceeds host cap"}
	}
	return httpFetchResponse{Status: resp.StatusCode, Body: string(body)}
}
