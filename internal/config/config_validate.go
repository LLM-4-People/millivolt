package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/LLM-4-People/millivolt/internal/metrics"
	"golang.org/x/net/http/httpguts"
)

// ValidURLPort accepts an absent port or a decimal TCP port 1-65535. The
// allowed-base-url loader and the request routing boundary share it so a
// loaded allowlist entry can always match a request base URL that the boundary
// accepts.
func ValidURLPort(port string) bool {
	if port == "" {
		return true
	}
	if len(port) > 5 {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

// Validate checks the merged config for type and range sanity, failing closed
// at the load boundary. Ranges are deliberately permissive guardrails (catch
// nonsense like a negative count, a negative duration, or a zero idle-per-host
// pool that Go would silently turn into 2) - they are not meant to second-guess
// a deliberate operator choice within a sane band.
// redactedBaseURL is the single owner of how a rejected allowed_base_urls
// entry appears in a diagnostic. The raw entry can carry userinfo (a
// credential), a query, a fragment or a path, and this error reaches the
// process log and the /admin/reload response body. Echo only the scheme and
// authority, plus a bare "/" (which is not a secret and is what the
// trailing-slash rule is about), and name what was withheld. An entry that
// does not parse is reported by length so a hostile string is never reflected.
func redactedBaseURL(entry string) string {
	u, err := url.Parse(entry)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return fmt.Sprintf("an entry of %d bytes", len(entry))
	}
	host := u.Hostname()
	if port := u.Port(); port != "" {
		host = net.JoinHostPort(host, port)
	}
	redacted := u.Scheme + "://" + host
	var withheld []string
	if u.User != nil {
		withheld = append(withheld, "userinfo")
	}
	if u.Path != "" && u.Path != "/" {
		withheld = append(withheld, "path")
	} else if u.Path == "/" {
		redacted += "/"
	}
	if u.RawQuery != "" || strings.Contains(entry, "?") {
		withheld = append(withheld, "query")
	}
	if u.Fragment != "" || strings.Contains(entry, "#") {
		withheld = append(withheld, "fragment")
	}
	if len(withheld) > 0 {
		redacted += " (" + strings.Join(withheld, ", ") + " withheld)"
	}
	return redacted
}

func (c *Config) Validate() error {
	// strings / addresses
	host, port, err := net.SplitHostPort(c.Listen)
	n, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || n < 0 || n > 65535 || strings.ContainsAny(host, " /?#@\t\r\n") {
		return fmt.Errorf("listen: must be host:port with a numeric port in 0..65535")
	}
	// allowed_base_urls entries are matched against request base URLs at
	// runtime (internal/proxy) on scheme, host and port, plus a path prefix;
	// request base URLs are trailing-slash-trimmed and
	// can never carry userinfo, query, or fragment (the proxy rejects those
	// at the request boundary). A scheme-less entry like "api.openai.com"
	// would load cleanly and then silently deny every request - and so would
	// every other dead form: a trailing slash (no trimmed base can start
	// with a longer prefix), userinfo (which also persists credentials in
	// the config), a query/fragment suffix (checked on the raw string: a
	// bare trailing "?" or "#" parses to an empty query/fragment but is
	// exactly as dead, since the request boundary rejects the byte outright),
	// or a non-lowercase host (the match is byte-sensitive, so mixed case
	// only ever matches byte-identical client casing). All rejected here;
	// reachability is a runtime concern, never checked.
	for _, entry := range c.AllowedBaseURLs {
		u, err := url.Parse(entry)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("allowed_base_urls: %s must be an absolute http:// or https:// URL", redactedBaseURL(entry))
		}
		// The runtime prefix match is byte-sensitive, so an entry that only
		// parses after url.Parse folds the scheme to lowercase could match
		// only a client base URL spelled with the same uppercase scheme.
		if !strings.HasPrefix(entry, "http://") && !strings.HasPrefix(entry, "https://") {
			return fmt.Errorf("allowed_base_urls: %s must start with lowercase http:// or https://: the runtime prefix match is byte-sensitive", redactedBaseURL(entry))
		}
		if !ValidURLPort(u.Port()) {
			return fmt.Errorf("allowed_base_urls: %s must use a port between 1 and 65535", redactedBaseURL(entry))
		}
		// "http://:8080" parses with a port but no hostname. No request base
		// URL can be hostless (the request boundary rejects it), so the entry
		// could never match; fail closed at load instead of accepting a dead
		// allowlist rule.
		if u.Hostname() == "" {
			return fmt.Errorf("allowed_base_urls: %s must name a host: a port without a hostname can never match a request base URL", redactedBaseURL(entry))
		}
		if u.User != nil {
			return fmt.Errorf("allowed_base_urls: %s must not carry userinfo: a request base URL never does, and the entry persists credentials in the config", redactedBaseURL(entry))
		}
		if strings.Contains(entry, "?") {
			return fmt.Errorf("allowed_base_urls: %s must not carry a query: a request base URL never does, so the entry can never match", redactedBaseURL(entry))
		}
		if strings.Contains(entry, "#") {
			return fmt.Errorf("allowed_base_urls: %s must not carry a fragment: a request base URL never does, so the entry can never match", redactedBaseURL(entry))
		}
		if strings.HasSuffix(entry, "/") {
			return fmt.Errorf("allowed_base_urls: %s must not end in \"/\": request base URLs are trailing-slash-trimmed, so the entry can never match", redactedBaseURL(entry))
		}
		if u.Host != strings.ToLower(u.Host) {
			return fmt.Errorf("allowed_base_urls: %s: host must be lowercase (the runtime prefix match is byte-sensitive); use %q",
				redactedBaseURL(entry), u.Scheme+"://"+strings.ToLower(u.Host)+u.EscapedPath())
		}
	}
	if err := validateOperatorTrustedProxies(c); err != nil {
		return err
	}
	// counts / sizes (>= 0; 0 means "unlimited" only where documented)
	if c.HistorySize < 1 || c.HistorySize > 1_000_000 {
		return fmt.Errorf("history_size: must be 1..1000000, got %d", c.HistorySize)
	}
	if err := checkByteSize("max_request_bytes", c.MaxRequestBytes, MaxRequestBytesMin, MaxRequestBytesMax); err != nil {
		return err
	}
	if err := checkByteSize("translated_response_max_bytes", c.TranslatedResponseMaxBytes, TranslatedResponseMaxBytesMin, TranslatedResponseMaxBytesMax); err != nil {
		return err
	}
	// A translated response without a Content-Length reserves the whole cap
	// against the process-wide response budget before reading. A cap above the
	// budget can never be acquired, so reject the configuration instead of
	// failing every such translation with a 503 later.
	if c.MaxInflightResponseBytes != 0 && int64(c.TranslatedResponseMaxBytes) > int64(c.MaxInflightResponseBytes) {
		return fmt.Errorf("translated_response_max_bytes (%s) cannot exceed max_inflight_response_bytes (%s)",
			FormatByteSize(int64(c.TranslatedResponseMaxBytes)), FormatByteSize(int64(c.MaxInflightResponseBytes)))
	}
	if err := checkByteSize("upstream_response_header_max", c.UpstreamResponseHeaderMax, UpstreamResponseHeaderMaxMin, UpstreamResponseHeaderMaxMax); err != nil {
		return err
	}
	if err := checkByteSize("non_stream_capture_max", c.NonStreamCaptureMax, NonStreamCaptureMaxMin, NonStreamCaptureMaxMax); err != nil {
		return err
	}
	if err := checkByteSize("stream_terminal_hold_max", c.StreamTerminalHoldMax, StreamTerminalHoldMaxMin, StreamTerminalHoldMaxMax); err != nil {
		return err
	}
	if err := checkByteSize("stream_event_max_bytes", c.StreamEventMaxBytes, StreamEventMaxBytesMin, StreamEventMaxBytesMax); err != nil {
		return err
	}
	if err := checkByteSize("token_response_max", c.TokenResponseMaxBytes, TokenResponseMaxMin, TokenResponseMaxMax); err != nil {
		return err
	}
	if c.RequestToolCallsMax < RequestToolCallsMin || c.RequestToolCallsMax > RequestToolCallsBandMax {
		return errRange("request_tool_calls_max",
			strconv.Itoa(RequestToolCallsMin), strconv.Itoa(RequestToolCallsBandMax), strconv.Itoa(c.RequestToolCallsMax))
	}
	if c.StreamToolCallsMax < StreamToolCallsMin || c.StreamToolCallsMax > StreamToolCallsBandMax {
		return errRange("stream_tool_calls_max",
			strconv.Itoa(StreamToolCallsMin), strconv.Itoa(StreamToolCallsBandMax), strconv.Itoa(c.StreamToolCallsMax))
	}
	if c.MemoryLimit != 0 {
		if err := checkByteSize("go_memory_limit", c.MemoryLimit, MemoryLimitMin, MemoryLimitMax); err != nil {
			return err
		}
	}
	if c.DebugCaptureTTL < DebugCaptureTTLMin || c.DebugCaptureTTL > DebugCaptureTTLMax {
		return errRange("debug_capture_ttl", FormatDuration(DebugCaptureTTLMin), FormatDuration(DebugCaptureTTLMax), FormatDuration(c.DebugCaptureTTL))
	}
	if c.DebugStoreMaxBytes != 0 {
		if err := checkByteSize("debug_store_max_bytes", c.DebugStoreMaxBytes, DebugStoreMaxBytesMin, DebugStoreMaxBytesMax); err != nil {
			return err
		}
	}
	if err := checkByteSize("debug_capture_max_bytes", c.DebugCaptureMaxBytes, DebugCaptureMaxBytesMin, DebugCaptureMaxBytesMax); err != nil {
		return err
	}
	if c.MaxConnsPerHost < 0 || c.MaxIdleConns < 0 {
		return fmt.Errorf("max_conns_per_host/max_idle_conns must be >= 0 (0 = unlimited)")
	}
	// net/http.Transport treats MaxIdleConnsPerHost == 0 as DefaultMaxIdleConnsPerHost
	// (2), not unlimited - so 0 is a silent dual-default, never a valid setting.
	if c.MaxIdleConnsPerHost < 1 {
		return fmt.Errorf("max_idle_conns_per_host: must be >= 1, got %d", c.MaxIdleConnsPerHost)
	}
	if c.MaxConnsPerHost > 0 && c.MaxIdleConnsPerHost > c.MaxConnsPerHost {
		return fmt.Errorf("max_idle_conns_per_host (%d) cannot exceed max_conns_per_host (%d)", c.MaxIdleConnsPerHost, c.MaxConnsPerHost)
	}
	if c.MaxConcurrent < 0 || c.MaxQueueSize < 0 {
		return fmt.Errorf("max_concurrent/max_queue_size: must be >= 0")
	}
	if c.MaxRetries < 0 || c.MaxRetries > MaxRetriesMax {
		return fmt.Errorf("max_retries: must be 0..%d, got %d", MaxRetriesMax, c.MaxRetries)
	}
	if c.MaxInflightRequests < 0 || c.MaxInflightRequests > 1_000_000 {
		return fmt.Errorf("max_inflight_requests: must be 0..1000000, got %d", c.MaxInflightRequests)
	}
	if c.MaxInflightBodyBytes != 0 {
		if err := checkByteSize("max_inflight_body_bytes", c.MaxInflightBodyBytes, MaxInflightBodyBytesMin, MaxInflightBodyBytesMax); err != nil {
			return err
		}
	}
	if c.MaxInflightResponseBytes != 0 {
		if err := checkByteSize("max_inflight_response_bytes", c.MaxInflightResponseBytes, MaxInflightResponseBytesMin, MaxInflightResponseBytesMax); err != nil {
			return err
		}
	}
	if c.QualityRetries < 0 || c.QualityRetries > QualityRetriesMax {
		return fmt.Errorf("quality_retries: must be 0..%d, got %d", QualityRetriesMax, c.QualityRetries)
	}
	if c.ThinkingRetries < 0 || c.ThinkingRetries > ThinkingRetriesMax {
		return fmt.Errorf("thinking_retries: must be 0..%d, got %d", ThinkingRetriesMax, c.ThinkingRetries)
	}
	if err := checkQueueRetryAfter(c.QueueRetryAfter); err != nil {
		return err
	}
	if c.ConversationMaxOpen < 1 || c.ConversationMaxOpen > 100000 {
		return fmt.Errorf("conversation_max_open: must be 1..100000, got %d", c.ConversationMaxOpen)
	}
	if c.AnthropicDefaultMaxTokens < 1 || c.AnthropicDefaultMaxTokens > 1_000_000 {
		return fmt.Errorf("anthropic_default_max_tokens: must be 1..1000000, got %d", c.AnthropicDefaultMaxTokens)
	}
	switch c.TranslationLoss {
	case TranslationLossWarn, TranslationLossReject:
	default:
		return fmt.Errorf("translation_loss: %q must be one of %s", c.TranslationLoss, translationLossPolicies())
	}
	if c.CursorDefaultContextWindow < 0 {
		return fmt.Errorf("cursor_default_context_window: must be >= 0, got %d", c.CursorDefaultContextWindow)
	}
	if c.CursorParkTTL <= 0 {
		return fmt.Errorf("cursor_park_ttl: must be > %s", FormatDuration(0))
	}
	if c.CursorHeartbeatInterval < HeartbeatIntervalMin || c.CursorHeartbeatInterval > HeartbeatIntervalMax {
		return errRange("cursor_heartbeat_interval",
			FormatDuration(HeartbeatIntervalMin), FormatDuration(HeartbeatIntervalMax), FormatDuration(c.CursorHeartbeatInterval))
	}
	if c.SSEKeepaliveInterval < HeartbeatIntervalMin || c.SSEKeepaliveInterval > HeartbeatIntervalMax {
		return errRange("sse_keepalive_interval",
			FormatDuration(HeartbeatIntervalMin), FormatDuration(HeartbeatIntervalMax), FormatDuration(c.SSEKeepaliveInterval))
	}
	if c.DashLogRows < DashLogRowsMin || c.DashLogRows > DashLogRowsMax {
		return errRange("dash_log_rows",
			strconv.FormatInt(int64(DashLogRowsMin), 10), strconv.FormatInt(int64(DashLogRowsMax), 10), strconv.FormatInt(int64(c.DashLogRows), 10))
	}
	if c.DashPollInterval <= 0 {
		return fmt.Errorf("dash_poll_interval: must be > %s", FormatDuration(0))
	}
	if c.DashChartRefresh <= 0 {
		return fmt.Errorf("dash_chart_refresh: must be > %s", FormatDuration(0))
	}
	if c.DashExplorerStale <= 0 {
		return fmt.Errorf("dash_explorer_stale: must be > %s", FormatDuration(0))
	}
	if c.StorageWriteChanCap < 1 || c.StorageWriteChanCap > storageWriteChanCapMax {
		return fmt.Errorf("storage_write_chan_cap: must be 1..%d, got %d", storageWriteChanCapMax, c.StorageWriteChanCap)
	}
	if c.StorageBatchCap < 1 || c.StorageBatchCap > c.StorageWriteChanCap {
		return fmt.Errorf("storage_batch_cap (%d) must be 1..storage_write_chan_cap (%d)", c.StorageBatchCap, c.StorageWriteChanCap)
	}
	if err := validateModelsDiscovery(c); err != nil {
		return err
	}
	if err := validateQueryLimits(c); err != nil {
		return err
	}
	if err := validateMCPLimits(c); err != nil {
		return err
	}
	if err := checkByteSize("backup_max_bytes", c.BackupMaxBytes, BackupMaxBytesMin, BackupMaxBytesMax); err != nil {
		return err
	}
	if err := validateStorm(c); err != nil {
		return err
	}
	if err := validateQuotaPause(c); err != nil {
		return err
	}
	if err := validateClientErrorClass(c); err != nil {
		return err
	}
	if err := validatePlugins(c); err != nil {
		return err
	}
	// durations: negatives are always invalid. 0 is meaningful where documented
	// (unlimited / disabled); heartbeat/SSE floors are 1ns, not 1ms.
	durs := map[string]time.Duration{
		"shutdown_timeout":       c.ShutdownTimeout,
		"restart_drain_timeout":  c.RestartDrainTimeout,
		"upstream_timeout":       c.UpstreamTimeout,
		"idle_conn_timeout":      c.IdleConnTimeout,
		"max_queue_wait":         c.MaxQueueWait,
		"base_backoff":           c.BaseBackoff,
		"max_backoff":            c.MaxBackoff,
		"conversation_idle_gap":  c.ConversationIdleGap,
		"storage_flush_interval": c.StorageFlushInterval,
		"storage_query_timeout":  c.StorageQueryTimeout,
		"read_header_timeout":    c.ReadHeaderTimeout,
		"idle_timeout":           c.IdleTimeout,
		"debug_capture_ttl":      c.DebugCaptureTTL,
		"mcp_query_timeout":      c.MCPQueryTimeout,
		"mcp_timeout":            c.MCPTimeout,
	}
	for _, name := range sortedKeys(durs) {
		if d := durs[name]; d < 0 {
			return fmt.Errorf("%s: duration must be >= 0, got %s", name, FormatDuration(d))
		}
	}
	// 0 is not a valid setting for these: ticker/context/backoff would panic
	// or disable the mechanism with no documented ZeroMeans.
	posDurs := []struct {
		name string
		d    time.Duration
	}{
		{"shutdown_timeout", c.ShutdownTimeout},
		{"base_backoff", c.BaseBackoff},
		{"max_backoff", c.MaxBackoff},
		{"conversation_idle_gap", c.ConversationIdleGap},
		{"storage_flush_interval", c.StorageFlushInterval},
		{"storage_query_timeout", c.StorageQueryTimeout},
		{"mcp_query_timeout", c.MCPQueryTimeout},
		{"mcp_timeout", c.MCPTimeout},
		{"request_body_idle_timeout", c.RequestBodyIdleTimeout},
		{"request_body_read_timeout", c.RequestBodyReadTimeout},
		{"response_write_timeout", c.ResponseWriteTimeout},
		{"sse_write_progress_timeout", c.SSEWriteProgressTimeout},
		{"upstream_stream_idle_timeout", c.UpstreamStreamIdleTimeout},
		{"whole_document_read_timeout", c.WholeDocumentReadTimeout},
		{"whole_document_read_max", c.WholeDocumentReadMax},
		{"upstream_dial_timeout", c.UpstreamDialTimeout},
		{"upstream_dial_keepalive", c.UpstreamDialKeepAlive},
		{"upstream_tls_handshake_timeout", c.UpstreamTLSHandshakeTimeout},
	}
	for _, f := range posDurs {
		if f.d <= 0 {
			return fmt.Errorf("%s: must be > %s, got %s", f.name, FormatDuration(0), FormatDuration(f.d))
		}
	}
	if c.RequestBodyIdleTimeout > c.RequestBodyReadTimeout {
		return fmt.Errorf("request_body_idle_timeout (%s) cannot exceed request_body_read_timeout (%s)",
			FormatDuration(c.RequestBodyIdleTimeout), FormatDuration(c.RequestBodyReadTimeout))
	}
	if c.SSEWriteProgressTimeout > c.ResponseWriteTimeout {
		return fmt.Errorf("sse_write_progress_timeout (%s) cannot exceed response_write_timeout (%s)",
			FormatDuration(c.SSEWriteProgressTimeout), FormatDuration(c.ResponseWriteTimeout))
	}
	if c.WholeDocumentReadMax < c.WholeDocumentReadTimeout {
		return fmt.Errorf("whole_document_read_max (%s) cannot be shorter than whole_document_read_timeout (%s)",
			FormatDuration(c.WholeDocumentReadMax), FormatDuration(c.WholeDocumentReadTimeout))
	}
	if c.WholeDocumentReadMax < c.ModelsDiscoveryTimeout {
		return fmt.Errorf("whole_document_read_max (%s) cannot be shorter than models_discovery_timeout (%s)",
			FormatDuration(c.WholeDocumentReadMax), FormatDuration(c.ModelsDiscoveryTimeout))
	}
	// base_backoff must not exceed max_backoff (the retry loop would clamp
	// immediately, making the base meaningless).
	if c.BaseBackoff > c.MaxBackoff {
		return fmt.Errorf("base_backoff (%s) cannot exceed max_backoff (%s)", FormatDuration(c.BaseBackoff), FormatDuration(c.MaxBackoff))
	}
	// provider_aliases must be a well-formed one-hop rename map: both sides
	// are canonicalized (trimmed + lowercase) before these checks, so a padded
	// pair cannot pass validation and then split history. Both sides must be
	// non-empty, no self-mapping, no chains. The map is applied in a single pass
	// (capture-time + one UPDATE per pair), so a chain could never resolve and
	// would silently split the label again - rejected, not resolved.
	aliases, err := normalizeProviderAliases(c.ProviderAliases)
	if err != nil {
		return fmt.Errorf("provider_aliases: %w", err)
	}
	c.ProviderAliases = aliases
	for _, from := range sortedKeys(c.ProviderAliases) {
		to := c.ProviderAliases[from]
		if from == to {
			return fmt.Errorf("provider_aliases: %s: cannot alias a label to itself", from)
		}
		if _, chained := c.ProviderAliases[to]; chained {
			return fmt.Errorf("provider_aliases: %s → %s: target is itself aliased; chains are not resolved", from, to)
		}
	}
	// model_rules is validated at this boundary (modes, pattern
	// compilability, length cap) - see modelcanon.go.
	if err := ValidateModelRules(c.ModelRules); err != nil {
		return err
	}
	// request_overrides is normalized and validated at this boundary
	// (scope, header grammar and ownership, body band, cap) - the same
	// gate the Settings POST passes through.
	if err := validateRequestOverrides(c); err != nil {
		return err
	}
	// sub_conversations is normalized and validated at this boundary
	// (client, params grammar, caps, duplicate clients) - the same gate
	// the Settings POST passes through.
	if err := validateSubConversations(c); err != nil {
		return err
	}
	// providers.<label> field maps: models_path must be a clean path
	// (it is joined onto the base URL with the same path-joiner the models
	// route uses - a query/fragment or spaces would corrupt the join);
	// cost_keys, usage_keys, and models_keys values must be dotted JSON
	// paths (one provPathRE rule shared by all three); usage_keys keys must
	// be canonical usage fields (the Settings dropdown and ParseUsage
	// consume exactly those - anything else is a silent runtime no-op).
	// Denied at load, never clamped. Labels (and the nested map keys) are
	// visited in sorted order so the first reported error is deterministic
	// when several entries are invalid.
	for _, label := range sortedKeys(c.Providers) {
		p := c.Providers[label]
		// The label is the runtime join key - the provider name derived
		// from the request's base URL, never empty and always lowercase
		// with no surrounding whitespace. A padded or mixed-case label can
		// never match one, so its whole section would be a silent no-op.
		// Same canonical-label rule as provider_aliases, enforced here
		// because Validate is the one choke point every load path (YAML and
		// Settings POST) passes through; asProviders only checks the JSON
		// shape.
		if err := validateProviderLabel(label); err != nil {
			return fmt.Errorf("providers: label %w", err)
		}
		if p.ModelsPath != "" {
			if !strings.HasPrefix(p.ModelsPath, "/") {
				return fmt.Errorf("providers.%s.models_path %q: must start with /", label, p.ModelsPath)
			}
			if strings.ContainsAny(p.ModelsPath, "?# \t\r\n") {
				return fmt.Errorf("providers.%s.models_path %q: query, fragment, and whitespace are not allowed in a path", label, p.ModelsPath)
			}
		}
		for _, path := range p.CostKeys {
			if err := checkProvPath(label, "cost_keys", "", path); err != nil {
				return err
			}
		}
		for _, field := range sortedKeys(p.UsageKeys) {
			if !canonicalUsageFieldSet[field] {
				return fmt.Errorf("providers.%s.usage_keys: %q is not a canonical usage field (one of: %s)", label, field, strings.Join(metrics.CanonicalUsageFields, ", "))
			}
			if err := checkProvPath(label, "usage_keys", field, p.UsageKeys[field]); err != nil {
				return err
			}
		}
		for _, field := range sortedKeys(p.ModelsKeys) {
			if strings.TrimSpace(field) == "" {
				return fmt.Errorf("providers.%s.models_keys: output field name must be non-empty", label)
			}
			if err := checkProvPath(label, "models_keys", field, p.ModelsKeys[field]); err != nil {
				return err
			}
		}
		// ensure_tools names relay into the upstream tools array verbatim;
		// an empty or duplicated name would be a silent no-op or a double
		// stub. Denied at load, never clamped.
		seenTools := make(map[string]bool, len(p.EnsureTools))
		for _, name := range p.EnsureTools {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("providers.%s.ensure_tools: tool name must be non-empty", label)
			}
			if seenTools[name] {
				return fmt.Errorf("providers.%s.ensure_tools: duplicate tool name %q", label, name)
			}
			seenTools[name] = true
		}
		names := sortedKeys(p.Headers)
		if err := ValidateHeaderNames(names); err != nil {
			return fmt.Errorf("providers.%s.headers: %w", label, err)
		}
		for _, name := range names {
			// An empty mapping value is meaningless and would silently send
			// nothing: the non-empty rule is this mapping's policy, not part
			// of the shared grammar below.
			if value := p.Headers[name]; value == "" || !ValidHeaderValue(value) {
				return fmt.Errorf("providers.%s.headers: %s: value must be a single-line printable header value", label, name)
			}
		}
	}
	return c.validateDocumentSize()
}

// validateDocumentSize enforces the config-document retention bound on the
// canonical YAML the backup encoder retains. Rendering the whole document here
// is acceptable because config changes are not a hot path, and using the same
// writer keeps the validation and archive boundaries from drifting.
func (c *Config) validateDocumentSize() error {
	var buf bytes.Buffer
	if err := WriteYAML(&buf, c); err != nil {
		return fmt.Errorf("config document: render: %w", err)
	}
	if buf.Len() > ConfigDocumentMaxBytes {
		return fmt.Errorf("config document: must be at most %s (%d bytes), got %d bytes",
			FormatByteSize(ConfigDocumentMaxBytes), ConfigDocumentMaxBytes, buf.Len())
	}
	return nil
}

// ValidHeaderName is the shared HTTP field-name token rule for configuration
// and per-request routing controls.
func ValidHeaderName(name string) bool { return httpguts.ValidHeaderFieldName(name) }

// ValidateHeaderNames rejects ambiguous authorities before case-insensitive
// HTTP canonicalization can let map iteration choose which value wins.
func ValidateHeaderNames(names []string) error {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if !ValidHeaderName(name) {
			return fmt.Errorf("%q is not a valid header name (RFC 7230 token)", name)
		}
		key := strings.ToLower(name)
		if seen[key] {
			return fmt.Errorf("duplicate HTTP header name %q", name)
		}
		seen[key] = true
	}
	return nil
}

// ValidHeaderValue is the shared RFC 7230 field-value grammar check for
// configuration and per-request routing controls: horizontal tab, space,
// visible ASCII and obs-text (bytes 128..255) - never NUL/CR/LF or other
// control bytes. It deliberately accepts the empty string: whether an empty
// value is meaningful is the caller's policy (a mapped provider header must
// be non-empty; an X-Proxy-Auth-Prefix may legitimately be "").
func ValidHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == 9 || (c >= 32 && c != 127) {
			continue
		}
		return false
	}
	return true
}

// errRange is the shared wording for a validated field outside its allowed
// range; callers render min/max/got in the field's own unit (byte sizes,
// durations, integers, or the schema-typed bound). The byte-size, duration
// and storm validators, the models_discovery_max_pages /
// storage_query_max_rows integer pair, dash_log_rows, the
// cursor_heartbeat_interval / sse_keepalive_interval duration pair,
// quota_pause_recovery_successes, the request_overrides body ceilings,
// and the sub_conversations param byte bound all route through this one
// owner, so the phrasing cannot drift between them.
func errRange(key, min, max, got string) error {
	return fmt.Errorf("%s: must be %s..%s, got %s", key, min, max, got)
}

// validateModelsDiscovery checks the one-request metadata budget.
func validateModelsDiscovery(c *Config) error {
	for _, limit := range [...]struct {
		key             string
		value, min, max int64
	}{
		{"models_discovery_timeout", int64(c.ModelsDiscoveryTimeout), int64(ModelsDiscoveryTimeoutMin), int64(ModelsDiscoveryTimeoutMax)},
		{"models_discovery_max_bytes", int64(c.ModelsDiscoveryMaxBytes), ModelsDiscoveryMaxBytesMin, ModelsDiscoveryMaxBytesMax},
		{"models_discovery_max_pages", int64(c.ModelsDiscoveryMaxPages), ModelsDiscoveryMaxPagesMin, ModelsDiscoveryMaxPagesMax},
		{"models_discovery_max_entries", int64(c.ModelsDiscoveryMaxEntries), ModelsDiscoveryMaxEntriesMin, ModelsDiscoveryMaxEntriesMax},
	} {
		if limit.value < limit.min || limit.value > limit.max {
			if limit.key == "models_discovery_timeout" {
				return errRange(limit.key, FormatDuration(ModelsDiscoveryTimeoutMin), FormatDuration(ModelsDiscoveryTimeoutMax), FormatDuration(c.ModelsDiscoveryTimeout))
			}
			if limit.key == "models_discovery_max_bytes" {
				return checkByteSize(limit.key, ByteSize(limit.value), limit.min, limit.max)
			}
			return errRange(limit.key,
				strconv.FormatInt(limit.min, 10), strconv.FormatInt(limit.max, 10), strconv.FormatInt(limit.value, 10))
		}
	}
	return nil
}

func validateQueryLimits(c *Config) error {
	for _, limit := range [...]struct {
		key             string
		value, min, max int
	}{
		{"storage_query_max_bytes", int(c.StorageQueryMaxBytes), StorageQueryMaxBytesMin, StorageQueryMaxBytesMax},
		{"storage_query_max_rows", c.StorageQueryMaxRows, StorageQueryMaxRowsMin, StorageQueryMaxRowsMax},
	} {
		if limit.value < limit.min || limit.value > limit.max {
			if limit.key == "storage_query_max_bytes" {
				return checkByteSize(limit.key, ByteSize(limit.value), int64(limit.min), int64(limit.max))
			}
			return errRange(limit.key,
				strconv.FormatInt(int64(limit.min), 10), strconv.FormatInt(int64(limit.max), 10), strconv.FormatInt(int64(limit.value), 10))
		}
	}
	return nil
}

// validateMCPLimits checks the MCP endpoint's result-size bands at the config
// boundary. The constants are the single band owner: internal/mcp's
// Limits.Validate enforces the same ones at service construction, so the
// Settings write path and the endpoint cannot drift apart. The query row pair
// is a default plus its explicit argument ceiling, not a cap on every query.
// The two mcp timeouts join the positive-duration list in Validate instead.
func validateMCPLimits(c *Config) error {
	for _, limit := range [...]struct {
		key             string
		value, min, max int
	}{
		{"mcp_page_size", c.MCPPageSize, MCPPageSizeMin, MCPPageSizeMax},
		{"mcp_query_max_rows", c.MCPQueryMaxRows, MCPQueryMaxRowsMin, MCPQueryMaxRowsMax},
	} {
		if limit.value < limit.min || limit.value > limit.max {
			return errRange(limit.key,
				strconv.FormatInt(int64(limit.min), 10), strconv.FormatInt(int64(limit.max), 10), strconv.FormatInt(int64(limit.value), 10))
		}
	}
	// Both MCP byte budgets share one band: the client reads no more than
	// MCPResponseBytesMax from any call, so a larger configured budget describes
	// a result the transport can never deliver. Rejecting it here is honest;
	// accepting it would leave a setting that silently does nothing.
	for _, limit := range []struct {
		key   string
		value ByteSize
	}{
		{"mcp_query_max_bytes", c.MCPQueryMaxBytes},
		{"mcp_capture_max_bytes", c.MCPCaptureMaxBytes},
	} {
		if limit.value < MCPQueryMaxBytesMin {
			return fmt.Errorf("%s: must be >= %s, got %s",
				limit.key, FormatByteSize(MCPQueryMaxBytesMin), FormatByteSize(int64(limit.value)))
		}
		if limit.value > MCPResponseBytesMax {
			return errRange(limit.key,
				FormatByteSize(MCPQueryMaxBytesMin), FormatByteSize(MCPResponseBytesMax),
				FormatByteSize(int64(limit.value)))
		}
	}
	return nil
}

func validateStorm(c *Config) error {
	for _, limit := range [...]struct {
		key             string
		value, min, max int64
	}{
		{"storm_window", int64(c.StormWindow), int64(time.Second), int64(time.Hour)},
		{"storm_min_samples", int64(c.StormMinSamples), 1, 1_000_000},
		{"storm_error_percent", int64(c.StormErrorPercent), 1, 100},
		{"storm_initial_backoff", int64(c.StormInitialBackoff), int64(time.Millisecond), int64(time.Hour)},
		{"storm_max_backoff", int64(c.StormMaxBackoff), int64(time.Millisecond), int64(time.Hour)},
		{"storm_backoff_multiplier", int64(c.StormBackoffMultiplier), 2, 10},
		{"storm_jitter_percent", int64(c.StormJitterPercent), 0, 100},
		{"storm_recovery_successes", int64(c.StormRecoverySuccesses), 1, 100},
		{"storm_max_queue", int64(c.StormMaxQueue), 1, 100000},
		{"storm_max_wait", int64(c.StormMaxWait), int64(time.Millisecond), int64(24 * time.Hour)},
		{"storm_max_scopes", int64(c.StormMaxScopes), 2, 100000},
		{"storm_max_retries", int64(c.StormMaxRetries), 0, 1000},
	} {
		if limit.value < limit.min || limit.value > limit.max {
			field := FieldByKey(limit.key)
			return errRange(limit.key,
				field.formatBound(float64(limit.min)), field.formatBound(float64(limit.max)), field.formatBound(float64(limit.value)))
		}
	}
	if c.StormInitialBackoff > c.StormMaxBackoff {
		return fmt.Errorf("storm_initial_backoff (%s) cannot exceed storm_max_backoff (%s)", FormatDuration(c.StormInitialBackoff), FormatDuration(c.StormMaxBackoff))
	}
	seen := make(map[string]bool, len(c.StormStatusCodes))
	for _, code := range c.StormStatusCodes {
		if code != "429" && (len(code) != 3 || code[0] != '5' || code[1] < '0' || code[1] > '9' || code[2] < '0' || code[2] > '9') {
			return fmt.Errorf("storm_status_codes: %q must be exactly 429 or 500..599", code)
		}
		if seen[code] {
			return fmt.Errorf("storm_status_codes: duplicate %q", code)
		}
		seen[code] = true
	}
	// The operator extension lists extend the built-in classification
	// vocabularies; matching is case-insensitive, so duplicates are compared
	// that way too. A durable quota/billing class can never become retryable -
	// waiting cannot restore credits - and an extension may never name a
	// built-in spelling of a different class: the built-in classification
	// stays authoritative and a list can only add. Both rules are enforced
	// here rather than silently denied at match time, so the operator gets the
	// feedback at load.
	if err := validateErrorClassExtensions(c); err != nil {
		return err
	}
	return nil
}

// validateErrorClassExtensions owns the three operator extension lists:
// retryable_error_classes, rate_limit_error_classes and quota_error_classes.
// Every entry must be a non-blank, case-insensitively unique spelling, no
// spelling may appear in two lists (it would be ambiguous), and no entry may
// name a built-in spelling of a different class: an extension adds, it never
// moves a spelling between classes or weakens a built-in. The one documented
// exception is retryable_error_classes, which stays authoritative over the
// built-in client-fault deny (a gateway that mislabels a transient failure as
// invalid_request_error can be opted back in); the rate-limit and quota lists
// have no such override.
func validateErrorClassExtensions(c *Config) error {
	lists := []struct {
		key   string
		list  []string
		class string
		// alsoAllowed are additional built-in classes this list may name,
		// overriding the default built-in deny.
		alsoAllowed []string
	}{
		{"retryable_error_classes", c.RetryableErrorClasses, "retryable", []string{"client_error"}},
		{"rate_limit_error_classes", c.RateLimitErrorClasses, "rate_limit", nil},
		{"quota_error_classes", c.QuotaErrorClasses, "quota", nil},
	}
	seen := make(map[string]string)
	for _, l := range lists {
		for _, entry := range l.list {
			if strings.TrimSpace(entry) == "" {
				return fmt.Errorf("%s: %q must not be empty or only whitespace", l.key, entry)
			}
			lower := strings.ToLower(entry)
			if prev, ok := seen[lower]; ok {
				return fmt.Errorf("%s: %q already appears in %s; a spelling may belong to only one class", l.key, entry, prev)
			}
			seen[lower] = l.key
			builtin := metrics.BuiltinClass(entry)
			if builtin == "" || builtin == l.class || slices.Contains(l.alsoAllowed, builtin) {
				// Unknown spellings are the point of an extension; a built-in
				// of the same class, or one the list may override, is a no-op
				// or the documented override.
				continue
			}
			if builtin == "quota" {
				return fmt.Errorf("%s: %q is a durable quota/billing class and is never retryable", l.key, entry)
			}
			return fmt.Errorf("%s: %q is a built-in %s class; extensions may only add spellings, never move a built-in between classes", l.key, entry, builtin)
		}
	}
	return nil
}

// validateQuotaPause owns the quota_pause_mode enum and its recovery
// bound. The enum is exact lowercase (deny by default); the recovery count
// is meaningful only in retry mode but is always range-checked so a stored
// value cannot sit invalid while unused.
func validateQuotaPause(c *Config) error {
	switch c.QuotaPauseMode {
	case QuotaPauseOff, QuotaPauseRetry, QuotaPauseManual:
	default:
		return fmt.Errorf("quota_pause_mode: %q must be one of %s", c.QuotaPauseMode, quotaPauseModes())
	}
	if c.QuotaPauseRecoverySuccesses < 1 || c.QuotaPauseRecoverySuccesses > 100 {
		return errRange("quota_pause_recovery_successes", "1", "100",
			strconv.Itoa(c.QuotaPauseRecoverySuccesses))
	}
	return nil
}

// validateClientErrorClass owns the client_error_class enum: exact lowercase
// (deny by default), like quota_pause_mode.
func validateClientErrorClass(c *Config) error {
	switch c.ClientErrorClass {
	case ClientErrorClassOff, ClientErrorClassHeader:
		return nil
	}
	return fmt.Errorf("client_error_class: %q must be one of %s", c.ClientErrorClass, clientErrorClassModes())
}

// validatePlugins owns the plugin platform's path and fetch-allowlist bounds.
// Every path field is checked independently against the one rule-pack path
// cap and names its own key: a nested or shared check would let an over-long
// lock or inbox path load cleanly and fail later at boot, misattributed. The
// lock placement gate then denies a lock that resolves into a plugin
// directory, the one attacker-writable placement the follow-commit contract
// cannot safely serve. The allowlist is the fetch boundary for guest outbound
// requests, so its shape is denied at load, never clamped: an entry is an
// exact host or host:port with no scheme, userinfo, path, query, fragment or
// whitespace.
func validatePlugins(c *Config) error {
	for _, path := range [...]struct {
		key   string
		value string
	}{
		{"plugin_dir", c.PluginDir},
		{"plugin_credentials_file", c.PluginCredentialsFile},
		{"plugin_trust_file", c.PluginTrustFile},
		{"plugin_lock_file", c.PluginLockFile},
		{"plugin_inbox_dir", c.PluginInboxDir},
	} {
		if len(path.value) > RulePackMaxPathLen {
			return fmt.Errorf("%s: path must be at most %d bytes", path.key, RulePackMaxPathLen)
		}
	}
	if err := validatePluginLockPlacement(c); err != nil {
		return err
	}
	if len(c.PluginHTTPAllowHosts) > PluginHTTPAllowHostsMax {
		return fmt.Errorf("plugin_http_allow_hosts: at most %d entries are allowed", PluginHTTPAllowHostsMax)
	}
	for _, host := range c.PluginHTTPAllowHosts {
		if host == "" || len(host) > PluginHTTPAllowHostMaxLen || strings.TrimSpace(host) != host ||
			strings.ContainsAny(host, "/?#@ \t\r\n") {
			return fmt.Errorf("plugin_http_allow_hosts: invalid host %q", host)
		}
	}
	return nil
}

// validatePluginLockPlacement denies a plugin_lock_file whose real path or any
// traversed physical prefix lies inside plugin_dir or plugin_inbox_dir,
// fail-closed naming both keys. Those directories hold attacker-writable guest
// entries under the R3-C1 local-write threat model, while Locks.Save commits
// through atomicfile.WriteFile's follow contract (a deployment symlink is
// legitimate for an operator-trusted path). A co-located lock entry is
// therefore a plantable symlink-overwrite channel: a link flipped to an outside
// victim before Save renames the lock document over it, and a failed Save
// embeds the attacker-chosen target raw in the boot error (R4-C1). The gate
// closes the product-documented co-location channel at load; a lock in any
// other attacker-writable directory outside product knowledge stays operator
// responsibility.
//
// Resolution mirrors the kernel: the RAW spelling is walked component by
// component (resolvePhysical), never lexically cleaned first, so a ".." after
// a symlink component steps to the link target's physical parent and an
// intermediate link component cannot smuggle the lock inside (V4-1). The
// literal entry location is checked even when the lock is a link pointing out,
// and a link resolving into a plugin directory is refused too - including a
// dangling leaf whose destination does not exist yet and any in-dir hop of the
// leaf's link chain, which an attacker can plant or flip (V4-2). Containment
// covers EVERY traversed physical prefix in both walks, not just the leaf
// chain: an intermediate real directory, link or literally-appended absent
// component inside a plugin directory is attacker-flippable regardless of the
// final target, so a resolution that reads one is refused (V4F-1). Only
// entirely-outside resolutions are accepted. A non-existent component is
// appended literally so a lock before its first commit still resolves. Plugin
// keys are boot-bound, so this runs at load validation.
func validatePluginLockPlacement(c *Config) error {
	if c.PluginLockFile == "" || (c.PluginDir == "" && c.PluginInboxDir == "") {
		return nil
	}
	lock, err := resolvePhysical(c.PluginLockFile)
	if err != nil {
		return fmt.Errorf("plugin_lock_file: %w", err)
	}
	// The literal entry, the fully resolved target, and every physical location
	// the resolution traverses are each a location an attacker can plant or
	// flip when it lies inside a plugin directory, so the gate refuses all of
	// them.
	lockLocations := append([]string{lock.literal, lock.resolved}, lock.traversed...)
	for _, dir := range [...]struct {
		key   string
		value string
	}{
		{"plugin_dir", c.PluginDir},
		{"plugin_inbox_dir", c.PluginInboxDir},
	} {
		if dir.value == "" {
			continue
		}
		dirReal, err := realPath(dir.value)
		if err != nil {
			return fmt.Errorf("%s: %w", dir.key, err)
		}
		for _, loc := range lockLocations {
			if pathInside(loc, dirReal) {
				return fmt.Errorf("plugin_lock_file: %q must not resolve inside or traverse %s (%q): the plugin directories hold attacker-writable entries, so a lock whose resolution reads them is a plantable symlink-overwrite channel; place the lock outside them, for example beside plugin_trust_file",
					c.PluginLockFile, dir.key, dir.value)
			}
		}
	}
	return nil
}

// maxLockSymlinkHops bounds the symlinks the placement gate follows while
// resolving a lock path, mirroring the kernel's ELOOP limit so a link loop
// fails closed instead of hanging load validation.
const maxLockSymlinkHops = 40

// physicalResolution is the kernel-style resolution of one raw lock spelling.
// literal is the leaf entry's own location (its symlink is not followed),
// resolved is the fully resolved target (a dangling leaf's destination
// included), and traversed are the physical locations the resolution reads:
// every prefix of both walks (real directories, links, ".." parents and
// literally-appended absent components), including the leaf's link chain.
type physicalResolution struct {
	literal   string
	resolved  string
	traversed []string
}

// resolvePhysical walks the RAW spelling component by component the way the
// kernel resolves a pathname, never lexically cleaning it first: filepath.Abs
// and filepath.Clean would collapse a ".." that the kernel resolves only after
// following the symlink before it (V4-1). It follows every symlink it meets -
// including a dangling leaf, whose destination Lstat still reveals - applies
// ".." against the resolved physical prefix, and appends non-existent
// components literally so a lock before its first commit still resolves. Every
// traversed physical location is recorded in both walks: an entry inside a
// plugin directory is attacker-writable whether it is a link, a real directory
// or an absent name the attacker can create, so the spelling being
// operator-configured does not make the entry operator-trusted (V4F-1). A
// resolution error other than absence is returned so the gate fails closed.
func resolvePhysical(path string) (physicalResolution, error) {
	comps, err := rawComponents(path)
	if err != nil {
		return physicalResolution{}, err
	}
	root := string(filepath.Separator)
	if len(comps) == 0 {
		return physicalResolution{literal: root, resolved: root}, nil
	}
	w := symlinkWalker{remaining: maxLockSymlinkHops}
	// Walk the parent components physically; the literal entry location is the
	// resolved parent plus the base name, without following the leaf link.
	parent, err := w.walk(comps[:len(comps)-1], root)
	if err != nil {
		return physicalResolution{}, err
	}
	base := comps[len(comps)-1]
	literal := filepath.Join(parent, base)
	// Walk the leaf, following its link chain; both walks record every
	// traversed location.
	resolved, err := w.walk(comps[len(comps)-1:], parent)
	if err != nil {
		return physicalResolution{}, err
	}
	return physicalResolution{literal: literal, resolved: resolved, traversed: w.traversed}, nil
}

// realPath resolves path to its absolute physical path, following symlinks on
// every existing component and a dangling leaf's destination, and appending
// non-existent components literally. It is the resolved-path owner the gate
// uses for the plugin directories; a resolution failure other than absence is
// returned so the gate fails closed.
func realPath(path string) (string, error) {
	res, err := resolvePhysical(path)
	return res.resolved, err
}

// symlinkWalker carries the shared hop budget and the recorded traversed
// locations across the recursive resolution of a path and its symlink
// destinations. Recording is resolution bookkeeping, not containment: the gate
// checks the lock's locations against the plugin directories, while realPath
// (the dir side) returns only the resolved path, so a plugin directory that is
// itself a symlink resolves normally.
type symlinkWalker struct {
	traversed []string
	remaining int
}

// walk resolves comps from prefix physically, recording every location the
// kernel reads: each candidate component (a real directory, a symlink's own
// entry, or an absent name appended literally) and each ".." parent. ".." steps
// to the physical parent of the resolved prefix; an existing symlink is
// followed and its destination resolved (even when dangling) by the same
// recording walk. Any resolution error other than absence fails closed.
func (w *symlinkWalker) walk(comps []string, prefix string) (string, error) {
	for _, comp := range comps {
		if comp == ".." {
			// prefix is fully resolved, so Dir is its physical parent.
			prefix = filepath.Dir(prefix)
			w.traversed = append(w.traversed, prefix)
			continue
		}
		candidate := filepath.Join(prefix, comp)
		// Every candidate is a location the kernel reads: a real entry, the
		// link's own entry before following it, or an absent name appended
		// literally (which an attacker can create inside a plugin directory).
		w.traversed = append(w.traversed, candidate)
		fi, err := os.Lstat(candidate)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				prefix = candidate // absent: append literally, cannot be a link
				continue
			}
			return "", err
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			prefix = candidate
			continue
		}
		// Lstat detects a symlink even when its target does not exist.
		if w.remaining <= 0 {
			return "", fmt.Errorf("too many levels of symbolic links resolving %q", candidate)
		}
		w.remaining--
		target, err := os.Readlink(candidate)
		if err != nil {
			return "", err
		}
		targetPrefix := string(filepath.Separator)
		if !filepath.IsAbs(target) {
			targetPrefix = prefix // a relative target resolves against the link's parent
		}
		resolvedTarget, err := w.walk(splitComponents(target), targetPrefix)
		if err != nil {
			return "", err
		}
		prefix = resolvedTarget
	}
	return prefix, nil
}

// rawComponents absolutizes a raw pathname against cwd WITHOUT lexically
// cleaning it, then splits it into significant components, dropping empty and
// "." elements but keeping ".." for the walker to apply against the resolved
// physical prefix.
func rawComponents(path string) ([]string, error) {
	comps := splitComponents(path)
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		comps = append(splitComponents(cwd), comps...)
	}
	return comps, nil
}

// splitComponents splits a pathname on the separator, dropping empty and "."
// elements and keeping "..".
func splitComponents(path string) []string {
	var comps []string
	for _, c := range strings.Split(path, string(filepath.Separator)) {
		if c != "" && c != "." {
			comps = append(comps, c)
		}
	}
	return comps
}

// pathInside reports whether child resolves to parent itself or a path beneath
// it, comparing real path components so /plugins-other is not inside /plugins.
func pathInside(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ParseOperatorTrustedProxy parses one operator_trusted_proxies entry into
// the canonical prefix the gate compares against: a CIDR masked to its
// network, a bare IP as its host prefix (/32 or /128). It is the one parse
// owner the load validation and the gate's live resolver share, so a
// validated entry and a runtime trust check can never disagree about shape.
// Addresses are not secrets, so a rejected entry is echoed verbatim in the
// key-named error.
func ParseOperatorTrustedProxy(entry string) (netip.Prefix, error) {
	if strings.TrimSpace(entry) == "" {
		return netip.Prefix{}, fmt.Errorf("operator_trusted_proxies: entry must not be empty or only whitespace")
	}
	if strings.Contains(entry, "/") {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("operator_trusted_proxies: %q must be an IP address or CIDR prefix", entry)
		}
		// The gate compares unmapped addresses, so a v4-mapped CIDR could
		// never match; normalizing its bits instead would silently widen or
		// narrow the network. Refuse the spelling and name the usable one.
		if prefix.Addr().Is4In6() {
			return netip.Prefix{}, fmt.Errorf("operator_trusted_proxies: %q must use the plain IPv4 spelling: the gate compares unmapped addresses, so a v4-mapped CIDR could never match", entry)
		}
		return prefix.Masked(), nil
	}
	addr, err := netip.ParseAddr(entry)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("operator_trusted_proxies: %q must be an IP address or CIDR prefix", entry)
	}
	if addr.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("operator_trusted_proxies: %q must not carry a zone: trust is matched on the bare address", entry)
	}
	// Fold v4-mapped spellings to plain IPv4 so "::ffff:127.0.0.1" and
	// "127.0.0.1" are one trust entry, exactly as the gate folds the
	// addresses it compares.
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// validateOperatorTrustedProxies checks the operator gate's trust list at the
// load boundary: every entry parses to a canonical prefix, duplicates after
// normalization are rejected (two spellings of one network are ambiguous
// debris, not extra trust), and the count cap is reject-not-clamp. An invalid
// list fails the whole load; the key is fail-closed, never salvaged to a
// weaker default.
func validateOperatorTrustedProxies(c *Config) error {
	if len(c.OperatorTrustedProxies) > OperatorTrustedProxiesMax {
		return fmt.Errorf("operator_trusted_proxies: at most %d entries, got %d", OperatorTrustedProxiesMax, len(c.OperatorTrustedProxies))
	}
	seen := make(map[string]bool, len(c.OperatorTrustedProxies))
	for _, entry := range c.OperatorTrustedProxies {
		prefix, err := ParseOperatorTrustedProxy(entry)
		if err != nil {
			return err
		}
		if seen[prefix.String()] {
			return fmt.Errorf("operator_trusted_proxies: %q duplicates prefix %s after normalization", entry, prefix)
		}
		seen[prefix.String()] = true
	}
	return nil
}
