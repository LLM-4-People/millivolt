package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/config"
	providerformat "github.com/LLM-4-People/millivolt/internal/format"
	"github.com/LLM-4-People/millivolt/internal/format/ir"
	"github.com/LLM-4-People/millivolt/internal/logging"
	"github.com/LLM-4-People/millivolt/internal/metrics"
	"github.com/LLM-4-People/millivolt/internal/plugincred"
	"github.com/LLM-4-People/millivolt/internal/scheduler"
)

// Routing header names. The app describes the upstream per request; nothing
// about providers is persisted in the proxy.
const (
	hdrBaseURL        = "X-Proxy-Base-URL"
	hdrAuthHeader     = "X-Proxy-Auth-Header"
	hdrAuthPrefix     = "X-Proxy-Auth-Prefix"
	hdrPath           = "X-Proxy-Path"
	hdrQuery          = "X-Proxy-Query"
	hdrHeaders        = "X-Proxy-Headers"
	hdrKey            = "X-Proxy-Key"
	hdrRefreshToken   = "X-Proxy-Refresh-Token"
	hdrTimeout        = "X-Proxy-Timeout-Ms"
	hdrFormat         = "X-Proxy-Format"
	hdrInFormat       = "X-Proxy-In-Format"
	hdrWarnings       = "X-Proxy-Warnings"
	hdrMaxConcurrency = "X-Proxy-Max-Concurrency"
	// hdrSession optionally pins a request to an explicit conversation/session
	// id supplied by the client. When absent, the proxy auto-groups requests
	// into conversations (see conversation.go).
	hdrSession = "X-Proxy-Session"
	// hdrParentSession declares a direct parent, never a previous turn.
	hdrParentSession = "X-Proxy-Parent-Session"
	// hdrClient optionally names the calling app for the dashboard's client
	// dimension (falls back to x-stainless-*/User-Agent sniffing).
	hdrClient = "X-Proxy-Client"
)

// Reserved x-proxy-* names the proxy never reads as routing input. They are
// stripped defensively at the routing boundary (isProxyControlHeader):
const (
	// hdrProvider is not a routing header: the provider label is derived
	// from the base URL (providerFromURL), so stripping the name means a
	// client can never spoof a provider identity upstream.
	hdrProvider = "X-Proxy-Provider"
	// hdrAccessToken is the operator-plane session credential, not a request
	// routing header; stripping it means a stale or echoed token can never
	// ride upstream.
	hdrAccessToken = "X-Proxy-Access-Token"
)

const (
	// maxErrBodyBytes bounds how much of an upstream error body is read to
	// capture the provider's error detail for metrics; the body itself is
	// still relayed to the client in full. Safety guardrail, not user-tunable.
	maxErrBodyBytes = 64 * 1024
	// sseScannerBufInit sizes SSE scanner buffers; the accepted source-event
	// line bound is config.StreamEventMaxBytes. The small initial buffer fits
	// the ordinary chunk and grows on demand, so a stream that never exceeds it
	// retains 4 KiB instead of the configured maximum.
	sseScannerBufInit = 4 * 1024
	// nonStreamGrowInit / nonStreamChunk size the incremental non-stream
	// relay buffer (initial capture prefix / read chunk). Guardrails, not tunables.
	nonStreamGrowInit = 64 * 1024
	nonStreamChunk    = 32 * 1024
	// qualitySpoolMax bounds the pre-write spool of a non-streaming 200 kept
	// for degenerate-outcome verification. Degenerate bodies are tiny (empty
	// JSON shells); a body past this cap is clearly not degenerate and is
	// committed to verbatim relay. Safety guardrail, not user-tunable.
	qualitySpoolMax = 1 << 20 // 1 MiB
)

// translatedFrameBufMax bounds one translated SSE frame line for the configured
// accepted source-line bound. The translated scanner consumes the frames the
// format translator emits, so it takes the translator's own output bound: the
// accepted source-line bound plus JSON re-encoding and retained-identity
// expansion. Keeping that fact with the translator means every source line it
// accepts has a relayable frame instead of failing a legitimate chunk as a
// translation_error.
func translatedFrameBufMax(eventMax int) int {
	return max(providerformat.NativeStreamFrameMax(eventMax),
		providerformat.ResponsesStreamFrameMaxBytes+2*1024)
}

// isNonRetryableQuotaErr is the proxy-local spelling of the canonical quota
// predicate (metrics owns the vocabulary, next to ParseErrorEnvelope): a 429
// whose structured type or code is a durable account/billing condition never
// burns the transient retry ladder - quota_pause_mode owns its reaction.
func isNonRetryableQuotaErr(typ, code string) bool {
	return metrics.IsNonRetryableQuotaErr(typ, code)
}

// retryableUpstreamErrorClass reports whether an in-band error's structured
// type or code authorizes a transparent re-send. It delegates to
// metrics.InBandRetryable, the ONE composition of that decision: a durable
// quota/billing condition never re-sends (the quota pause owns it), the
// operator's retryable_error_classes extension outranks the built-in
// client-fault deny, a documented client-fault type is final against the
// built-in vocabulary (with the engine_overloaded capacity code overriding the
// generic invalid_request_error wrapper), and the built-in transient
// availability vocabulary matches either member. Rate-limit spellings stay
// false on this path, except the provider-upstream exception
// (upstream_rate_limited): an ordinary in-band rate limit carries no
// Retry-After and the scheduler owns pacing, while the reseller spelling names
// the provider's own window and its 503 twin is already retried. Unknown
// values stay false: verbatim relay, the client's to retry.
func (s *Server) retryableUpstreamErrorClass(typ, code string) bool {
	return metrics.InBandRetryable(typ, code)
}

// target is the resolved upstream destination for one request.
type target struct {
	baseURL    string
	authHeader string
	authPrefix string
	// host is the exact host[:port] of the provider target URL, captured once
	// at routing. The plugin credential binding reads it so a request-scoped
	// provider credential attaches only to its own provider's destination.
	host string
	// allowPrivate carries the routing decision that this target may reach a
	// non-public destination (explicit allowlist entry or the operator's
	// allow_private_base_urls opt-in). The upstream dialers read it from the
	// request context after DNS resolution.
	allowPrivate bool
	path         string
	// pathSet records that the client supplied X-Proxy-Path. The translator
	// also fills path with the outbound inference endpoint, which is not a
	// discovery endpoint, so discovery must honor path only when it is set.
	pathSet  bool
	query    string
	provider string
	timeout  time.Duration
	format   string
	// inbound is the client's wire protocol (path-derived or overridden);
	// outbound is the protocol selected by X-Proxy-Format. translate is true
	// only when both are known and differ.
	inbound     ir.Protocol
	outbound    ir.Protocol
	translate   bool
	extraHeader http.Header
	// override is the request_overrides merge resolved for THIS request
	// (nil when none are configured or nothing matched - the feature-off
	// path). Attached in ServeHTTP after readRequest, so the
	// models-discovery branch, which returns before routing metadata
	// exists, never carries one, and the two inference send owners
	// (buildUpstreamRequest, setCursorIdentity) are its only consumers.
	override *resolvedOverride
	// streamIncludeUsage is the translated Chat client's
	// stream_options.include_usage. The Chat encoder emits its extra usage
	// chunk only when requested and the source reported usage.
	streamIncludeUsage bool
	// toolNames maps a flat wire tool name back to the tool the translated
	// request declared, so a Responses client sees its namespace groups again
	// on the response. Nil when no translated request declared a namespace.
	toolNames map[string]ir.Tool
}

// tlsPossible reports whether an upstream send to this target can ever run a
// TLS handshake. resolveTarget accepts only http and https, and the client
// never follows a redirect (preserveUpstreamRedirect), so the base URL's
// scheme is the whole answer. url.Parse lowercases the scheme, so the check is
// case-insensitive: a client may spell HTTPS:// and still reach the TLS
// transport. The httptrace handshake hooks are installed only when this is
// true: a plaintext attempt could never fire them, and an absent hook renders
// exactly like a hook that never fired ("not observed").
func (t *target) tlsPossible() bool {
	const https = "https://"
	return len(t.baseURL) >= len(https) && strings.EqualFold(t.baseURL[:len(https)], https)
}

// wire is the upstream response protocol. X-Proxy-Format selects an explicit
// outbound wire; without it the request is a native passthrough on the path
// protocol. Cursor and unknown paths have no inferred wire.
func (t *target) wire() ir.Protocol {
	if t == nil {
		return ""
	}
	if t.outbound != "" {
		return t.outbound
	}
	switch t.inbound {
	case ir.Chat, ir.Responses, ir.Anthropic:
		return t.inbound
	}
	return ""
}

// livePublisher is the narrow interface for emitting per-request lifecycle
// events (begin/update/end) to live SSE subscribers. The metrics.Buffer
// implements it; the durable store does NOT (it must persist exactly one
// finalized record per request, so lifecycle events bypass it entirely).
//
// The record's owner must serialize PublishLive calls with mutation of r and
// with the matching Record call: one request publishes one lifecycle
// transition at a time. It is an event sink, not a concurrency boundary.
type livePublisher interface {
	PublishLive(phase string, r *metrics.Record)
}

// publishUpdate fans out a mid-flight "update" lifecycle event so the dashboard
// shows progress on an in-flight request (currently: each absorbed retry
// attempt) as it happens, not only after the request completes. Ephemeral - it
// never reaches the ring buffer or the durable store, and the in-flight gauge is
// untouched (the request is still inside its begin→end window). No-op when the
// recorder doesn't publish live events.
func (s *Server) publishUpdate(rec *metrics.Record) {
	if lp, ok := s.rec.(livePublisher); ok {
		lp.PublishLive("update", rec)
	}
}

// Server is the transparent reverse proxy. A single Server shares one
// http.Transport so upstream connections are pooled across all requests.
type Server struct {
	// cfgSnap is an atomic config snapshot (atomic.Pointer[config.Config]) so a
	// config reload never races a per-request read. Each snapshot is an immutable
	// deep copy; reload swaps in a fresh one. Read it via s.cfg().
	cfgSnap atomic.Pointer[config.Config]
	// client is the swappable upstream HTTP client (atomic.Pointer[http.Client]).
	// A reload builds a fresh Transport (new pool, new header timeout) and swaps
	// this pointer; in-flight requests keep the client they started with, so no
	// stream is ever dropped. Read it via s.httpClient().
	client atomic.Pointer[http.Client]
	// cursorClient is a dedicated HTTP/2 full-duplex client for Cursor's
	// bidirectional agent.v1 Run RPC. It's separate from the shared client
	// because the bidi exchange needs an h2 (or h2c) transport that supports
	// writing the request body while reading the streaming response; the shared
	// transport is HTTP/1.1-keep-alive oriented. Built lazily on first cursor
	// request (cursorClientFor), guarded by cursorClientMu.
	cursorClient   *http.Client
	cursorClientMu sync.Mutex
	// cursorRuns holds live, resumable Cursor Run streams keyed so a follow-up
	// request carrying a tool result can find the parked conversation and write
	// the result into the same open upstream stream (mimicking Cursor's agent
	// loop instead of a fresh handshake per tool turn). In-memory only - a
	// parked HTTP/2 stream can't survive a restart anyway.
	cursorRuns *cursorRunStore
	rec        metrics.Recorder
	scheduler  *scheduler.Scheduler
	convos     *ConversationTracker
	pause      pauseRuntime
	throttle   throttleRuntime
	debug      debugRuntime
	// ModelObserver is wired before serving. Debug state uses the same Go
	// canonical-name metadata provider as all other dashboard observers.
	ModelObserver func([]string) any
	// PluginHook is wired once at boot when a plugin runtime was loaded. It
	// is a NONBLOCKING enqueue onto the wiring's bounded event queue: the
	// guest fan-out runs on the wiring's dispatcher goroutine, never inside
	// ServeHTTP, so a slow or blocking guest cannot hold the request
	// finalize, the in-flight admission slot or the debug-capture save
	// (R1-4). A full queue drops the event and counts the drop. The context
	// carries only the request-scoped provider credential bound to the
	// request's own provider host; the dispatcher derives its own
	// drain-aware call context.
	PluginHook func(context.Context, *metrics.Record)
	// inflight bounds buffered inference requests process-wide (see
	// MaxInflightRequests). Lock-free so reload can change the bound live.
	inflight inflightLimiter
	// respBudget bounds whole-document upstream response buffers process-wide
	// (see MaxInflightResponseBytes). Lock-free so reload can change it live.
	respBudget responseBufferBudget
	// tokenRefresh coalesces concurrent expired-token exchanges for the same
	// provider + refresh token, holding no credentials after completion.
	tokenRefresh tokenRefreshCoalescer
	// namePinHook is nil in production. It runs inside syncNamePins after the
	// roster is derived and before the pins are applied, so a test can hold one
	// derivation open while a newer roster is committed.
	namePinHook func()
}

// cfg returns the current config snapshot. Cheap (atomic load); safe to call
// on the hot path. The returned *config.Config is immutable - never mutate it.
func (s *Server) cfg() *config.Config { return s.cfgSnap.Load() }

// storeQueryCtx bounds a durable-store round trip with StorageQueryTimeout
// (the single owner - pause/throttle persist must not invent 5s/2s).
func (s *Server) storeQueryCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.cfg().StorageQueryTimeout)
}

// rejectUnlessGetPost is the RFC 9110 method gate for dashboard JSON
// that is GET+POST (pause, throttle). Mux patterns stay unmethoded so a
// wrong method cannot fall through to the LLM proxy.
func rejectUnlessGetPost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodPost {
		return true
	}
	w.Header().Set("Allow", "GET, POST")
	adminjson.WriteError(w, http.StatusMethodNotAllowed, "GET or POST")
	return false
}

// httpClient returns the current upstream client. Each request captures it once
// so an in-flight stream keeps the transport it started on even across a reload.
func (s *Server) httpClient() *http.Client { return s.client.Load() }

// New builds a Server. rec may be nil (uses a Noop recorder). All tunables
// come from cfg (see internal/config); nothing is hardcoded here.
func New(cfg *config.Config, rec metrics.Recorder) *Server {
	if rec == nil {
		rec = metrics.Noop{}
	}
	InstallClassExtensions(cfg)
	s := &Server{
		rec:        rec,
		convos:     NewConversationTracker(cfg.ConversationIdleGap, cfg.ConversationMaxOpen),
		cursorRuns: newCursorRunStore(cfg.CursorParkTTL),
		scheduler:  scheduler.New(schedulerOptions(cfg)),
	}
	s.initPause()
	s.throttle.init()
	s.cfgSnap.Store(cfg)
	s.client.Store(newUpstreamClient(cfg))
	s.inflight.set(cfg.MaxInflightRequests, int64(cfg.MaxInflightBodyBytes))
	s.respBudget.set(int64(cfg.MaxInflightResponseBytes))
	return s
}

// InstallClassExtensions publishes the operator's classification extension
// lists to metrics, the owner of the vocabularies. It is the ONE function
// every install path calls: boot (before storage migration, so the one-time
// in_band_status backfill classifies with the effective vocabulary),
// construction and every reload. Every vocabulary predicate (Classify,
// OutcomeIsError, IsRateLimitClass, IsRetryableClass, InBandRetryable,
// NonRetryableQuotaClass, the published SQL and the dashboard vocabulary)
// reads the installed value, so the retry ladder, the health counts and the
// client-facing class cannot disagree about a spelling. The caller has passed
// through config validation, which rejects entries that would move a built-in
// between classes.
func InstallClassExtensions(cfg *config.Config) {
	metrics.InstallClassExtensions(metrics.ClassExtensions{
		RateLimit: cfg.RateLimitErrorClasses,
		Quota:     cfg.QuotaErrorClasses,
		Retryable: cfg.RetryableErrorClasses,
	})
}

// upstreamDialer is the single reader of the upstream dial timing settings.
// The shared transport and the Cursor transport both use it.
func upstreamDialer(cfg *config.Config) *net.Dialer {
	return &net.Dialer{Timeout: cfg.UpstreamDialTimeout, KeepAlive: cfg.UpstreamDialKeepAlive}
}

// upstreamDialContext is the one guarded dialer every outbound upstream client
// shares: it enforces the target's private-destination policy at connect time,
// after DNS resolution, and refuses a non-public address before the connection
// opens.
func upstreamDialContext(cfg *config.Config) func(context.Context, string, string) (net.Conn, error) {
	return guardedDialContext(upstreamDialer(cfg))
}

// newUpstreamClient builds the upstream HTTP client/transport from cfg. A
// reload builds a fresh one so pool sizes and the header timeout hot-apply to
// new connections without disturbing in-flight streams.
func newUpstreamClient(cfg *config.Config) *http.Client {
	tr := &http.Transport{
		MaxIdleConns:        cfg.MaxIdleConns,
		MaxIdleConnsPerHost: cfg.MaxIdleConnsPerHost,
		// Long-lived SSE streams hold a connection for the whole generation;
		// size the pool for concurrent streams, not requests/sec.
		MaxConnsPerHost:        cfg.MaxConnsPerHost,
		IdleConnTimeout:        cfg.IdleConnTimeout,
		ResponseHeaderTimeout:  cfg.UpstreamTimeout, // 0 = no header-arrival cap
		MaxResponseHeaderBytes: int64(cfg.UpstreamResponseHeaderMax),
		DialContext:            upstreamDialContext(cfg),
		TLSHandshakeTimeout:    cfg.UpstreamTLSHandshakeTimeout,
		// Without a cache every new HTTPS connection (idle expiry, reload)
		// pays a full handshake. Capacity follows the live per-host pool.
		TLSClientConfig: &tls.Config{ClientSessionCache: tls.NewLRUClientSessionCache(cfg.MaxConnsPerHost)},
		// Advertise both HTTP/1.1 and HTTP/2. Declaring the set explicitly (not
		// relying on the implicit default) keeps h2 available even with the
		// custom dialer/TLS config above - the conservative-disable heuristic
		// (ForceAttemptHTTP2) only governs the nil-Protocols path.
		// HTTPS upstreams that speak h2 (e.g. Cursor's Connect-RPC agent.v1,
		// which REQUIRES h2 for server-streaming) negotiate it via ALPN;
		// everything else keeps HTTP/1.1 keep-alive, the reliable SSE path.
		// UnencryptedHTTP2 (h2c prior-knowledge) lets plaintext http:// test
		// servers and h2c gateways also use h2.
		Protocols: func() *http.Protocols {
			p := new(http.Protocols)
			p.SetHTTP1(true)
			p.SetHTTP2(true)
			p.SetUnencryptedHTTP2(true)
			return p
		}(),
		// Compression left enabled: Go auto-decompresses gzip upstream bodies so
		// the SSE analyzer sees plaintext. We strip Content-Encoding downstream
		// so clients get readable bytes.
	}
	return &http.Client{Transport: tr, CheckRedirect: preserveUpstreamRedirect}
}

// A redirect is an upstream response, not authority to send this request and
// its credentials to another destination. All outbound clients share this
// policy, including constructed metadata and token-exchange requests.
func preserveUpstreamRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// Reload hot-applies a freshly-loaded config with ZERO dropped requests: the
// listener and HTTP server are never touched, so no connection can be dropped.
// It swaps the config snapshot (per-request reads pick it up atomically),
// rebuilds the upstream transport (new pool sizes + header timeout apply to new
// connections; in-flight streams keep the transport they started on), and
// re-applies the scheduler/conversation tunables. Fields that are bound at
// process startup and cannot move (listen address, db path, storage pipeline,
// HTTP server timeouts, history size) are NOT re-applied - they require a
// restart and are the caller's responsibility to flag.
func (s *Server) Reload(cfg *config.Config) {
	// Publish the extension vocabularies from the new snapshot FIRST, so the
	// vocabulary is never behind the config: every classification (retry
	// ladder, health predicates, published SQL, dashboard) then answers from
	// the same effective lists. The swap is atomic; an in-flight request may
	// see the new vocabularies with the old snapshot for the microseconds
	// between the two stores, which is the same best-effort window config
	// reload has always had.
	InstallClassExtensions(cfg)
	// Swap the config snapshot so subsequent reads see it.
	s.cfgSnap.Store(cfg)
	// Swap the upstream transport for new requests; drain the old one's idle
	// connections (in-flight streams on the old client are unaffected and finish
	// normally - CloseIdleConnections never touches active connections).
	old := s.client.Swap(newUpstreamClient(cfg))
	if old != nil {
		if tr, ok := old.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
	// Re-apply the live-tunable scheduler + conversation settings.
	s.inflight.set(cfg.MaxInflightRequests, int64(cfg.MaxInflightBodyBytes))
	s.respBudget.set(int64(cfg.MaxInflightResponseBytes))
	s.scheduler.UpdateOptions(schedulerOptions(cfg))
	s.convos.UpdateLimits(cfg.ConversationIdleGap, cfg.ConversationMaxOpen)
	s.cursorRuns.UpdateTTL(cfg.CursorParkTTL)
	s.resetCursorClient()
}

// clientRetryDirective is the outermost ResponseWriter on the LLM relay
// surface (ServeHTTP's catch-all; dashboard, metrics and admin routes are
// separate mux entries and are never wrapped). While suppress_client_retries
// is enabled it stamps `x-should-retry: false` - the exact lowercase value the
// official OpenAI SDKs compare case-sensitively - on every error status
// before the status line commits, making the proxy the client's sole retry
// authority: the python/node/go/ruby SDKs honor the header over their
// 408/409/429/5xx auto-retry defaults and over any Retry-After, including a
// provider `x-should-retry: true` hint the relay already copied verbatim
// (Set replaces it). Success responses are untouched, and a mid-stream SSE
// error cannot carry new headers - official SDKs never auto-retry those
// anyway. Transport-level failures happen below HTTP: no response exists to
// carry the directive, and clients that ignore the header keep their own
// policy. Flush and Unwrap keep the inner writers (SSE pacer, debug tap,
// translation) and net/http's ResponseController working through the wrap.
type clientRetryDirective struct {
	http.ResponseWriter
	srv *Server
	// rec is the request's record once the relay has created it, so the
	// client error-class header is computed from the SAME facts the retry
	// ladder, the health predicates and the record used. It stays nil for the
	// pre-record sinks (validation, in-flight admission); those classify from
	// the written status alone.
	rec *metrics.Record
}

func (c *clientRetryDirective) WriteHeader(status int) {
	cfg := c.srv.cfg()
	if status >= 400 {
		if cfg.SuppressClientRetries {
			c.Header().Set("X-Should-Retry", "false")
		}
		// client_error_class=header negotiates the canonical class: the one
		// classifier decides, so a rate limit announced by a 400 is labeled
		// rate_limit (and marked retryable for the SDKs) rather than filed as a
		// client fault, and a durable quota block is labeled quota (and not
		// retryable) rather than left looking transient. suppress_client_retries
		// still wins: the operator's blunt directive overrides the class advice.
		if cfg.ClientErrorClass == config.ClientErrorClassHeader {
			class := metrics.Classify(clientErrorFacts(c.rec, status))
			c.Header().Set("X-Proxy-Error-Class", class.String())
			if !cfg.SuppressClientRetries {
				c.Header().Set("X-Should-Retry", strconv.FormatBool(class.Retryable()))
			}
		}
	}
	c.ResponseWriter.WriteHeader(status)
}

// clientErrorFacts renders the evidence the client-facing class reads: the
// written status (what the client actually receives, which may differ from the
// recorded one when a body-forbidden upstream status fails closed to 502) plus
// the record's structured error members when the relay has them. A proxy-minted
// type is marked Local so a provider spelling can never be attributed to the
// provider; an empty type is "no provider claim", not a local failure. A
// transport failure is the record's own unreachable/transport type, marked
// Transport as well: its type is proxy-minted but the evidence is stronger
// than "the proxy minted it", and the classifier lets Transport outrank Local.
// The timeout text stays the narrower class a client can tell apart.
func clientErrorFacts(rec *metrics.Record, status int) metrics.ErrorFacts {
	if rec == nil {
		return metrics.ErrorFacts{Status: status}
	}
	transport := rec.ErrorType == metrics.TypeUpstreamUnreachable || rec.ErrorType == metrics.TypeTransport
	code := rec.ErrorCode
	if transport && code == "" && isTransportTimeout(rec.ErrorMsg) {
		code = "timeout"
	}
	return metrics.ErrorFacts{
		Status:    status,
		Type:      rec.ErrorType,
		Code:      code,
		Transport: transport,
		Local:     rec.ErrorType != "" && metrics.IsLocalErrorType(rec.ErrorType),
	}
}

// isTransportTimeout recognizes the bounded transport texts the proxy stores
// for a timeout-class failure (net/http's header/dial "timeout" and a fired
// deadline). The message is the only carrier: every transport failure keeps the
// one upstream_unreachable type, so this narrows the client class without
// minting a second type or changing what is recorded.
func isTransportTimeout(msg string) bool {
	return strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded")
}

func (c *clientRetryDirective) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (c *clientRetryDirective) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// ServeHTTP implements http.Handler.
// policyTargetOf is the one projection from a request record to the identity
// the scheduler matches policies and holds against. Two surfaces ask whether a
// request is parked (the record's Paused flag and the admission gate); building
// the identity at each call site let them disagree about which fields count.
func policyTargetOf(rec *metrics.Record) scheduler.PolicyTarget {
	return scheduler.PolicyTarget{
		Provider:     rec.Provider,
		Model:        rec.Model,
		Client:       rec.Client,
		KeyHash:      rec.KeyHash,
		Conversation: rec.ConversationID,
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The retry directive rides the outermost writer so every error sink on
	// the relay surface (relayed upstream statuses, the retry ladder's
	// terminal 429/502, validation 4xx, storm queue 429s) carries it through
	// one owner instead of per-sink calls.
	w = &clientRetryDirective{ResponseWriter: w, srv: s}
	// The client protocol is a property of the path and its explicit override.
	// Resolve it before target validation so an early failure on a known
	// Anthropic or Responses path still answers in that protocol's envelope;
	// resolveTarget calls the same owner for the authoritative value.
	// Discovery GETs always answer in the OpenAI envelope, even when an
	// inference client-wire override is present; every other early sink
	// follows the client protocol.
	envelope := envelopeProtocol(r)
	// Reserve one request slot and charge the body hint the body owner is
	// about to allocate. The declared Content-Length alone is not the charge:
	// the allocation is bounded by the request cap and the read hint, and
	// chargeRead refunds whatever the body does not need. Charging nothing let
	// idle declarations hold uncharged heap; charging the full declaration let
	// eight idle 32 MiB bodies exhaust the budget.
	hint := requestBodyHint(r.ContentLength, int64(s.cfg().MaxRequestBytes))
	reservation, ok := s.inflight.acquireBody(hint)
	if !ok {
		// The budget cannot cover the allocation. Hold the slot alone and let
		// the body owner charge-and-refuse: it retains nothing and still
		// settles the status by the cap/budget precedence, so a body past
		// max_request_bytes keeps its permanent 413 instead of a 503 that
		// invites a retry which can never fit.
		reservation, ok = s.inflight.acquireBody(0)
		if !ok {
			// Refuse before buffering a body: over the process-wide bound,
			// heap is what a client would otherwise control. The directive
			// writer above carries the no-retry header like every other error
			// sink.
			w.Header().Set("Retry-After", "1")
			writeProtocolHTTPError(w, envelope, http.StatusServiceUnavailable, typeAPIError,
				"proxy is at its in-flight request limit")
			return
		}
	}
	defer reservation.release()
	t, err := resolveTarget(r, s.cfg())
	if err != nil {
		writeProtocolHTTPError(w, envelope, http.StatusBadRequest, typeInvalidRequestError, err.Error())
		return
	}
	session, parentSession, err := requestConversation(r.Header)
	if err != nil {
		writeProtocolHTTPError(w, envelope, http.StatusBadRequest, typeInvalidRequestError, err.Error())
		return
	}

	// Model discovery: a GET to the OpenAI models endpoint is handled per
	// upstream format - passthrough for OpenAI-compatible providers, translated
	// for Anthropic, and served from Cursor's GetUsableModels for cursor - so any
	// provider's models are listable through the standard OpenAI route.
	//
	// The classified client names the caller for the throttle headers, the
	// record, and request-overrides matching: classify once, use everywhere.
	client := classifyClient(r)
	if err := s.applyThrottleHeaders(r, t.provider, client); err != nil {
		writeProtocolHTTPError(w, envelope, http.StatusBadRequest, typeInvalidRequestError, err.Error())
		return
	}

	if isModelsRequest(r) {
		// Model discovery keeps its separate transparent-refresh contract for
		// every mechanism: use the refreshed key without returning tokens.
		s.serveModels(w, r, t, extractKey(r))
		return
	}

	body, rec, err := readRequestHint(r, int64(s.cfg().MaxRequestBytes), s.cfg().CaptureBodyPreview, requestReadHintMax, reservation.chargeRead, s.cfg())
	// Attach the record to the retry/class directive writer (created above) so
	// an error response can carry the canonical class computed from the same
	// facts the relay recorded. Pre-record sinks keep it nil and classify from
	// the written status alone.
	if d, ok := w.(*clientRetryDirective); ok {
		d.rec = rec
	}
	if err != nil {
		status := http.StatusBadRequest
		var overflow *http.MaxBytesError
		if errors.As(err, &overflow) {
			status = http.StatusRequestEntityTooLarge
		}
		errorType := typeInvalidRequestError
		if errors.Is(err, errBodyBudget) {
			// A budget refusal is a retryable capacity answer, not a
			// client-fault class; the type has to say so or the proxy's own
			// taxonomy would mark its Retry-After permanent.
			status = http.StatusServiceUnavailable
			errorType = typeAPIError
			w.Header().Set("Retry-After", "1")
		}
		writeProtocolHTTPError(w, t.inbound, status, errorType, err.Error())
		return
	}
	// Mint the correlation id here, before the first request-scoped log line
	// and before anything else can stamp the record: every later line carries
	// it, so a log entry, a captured body and the stored row can be joined.
	// The translate branch below replaces rec wholesale and restamps it.
	rec.ID = requestID()
	// Hold the inbound body size readRequest captured: the rewrite engine
	// below can replace the body bytes and the translate branch replaces the
	// whole record, but request_bytes must keep describing the client's
	// upload (the stream/model pattern - re-stamped on the final record at
	// the metadata wiring).
	reqBytes := rec.RequestBytes
	// The correlation id minted above is the one request-scoped identity; the
	// translate branch below builds a fresh record, so carry it across.
	reqID := rec.ID

	// Cursor clients send FUSED display model ids (thinking level + tier
	// baked into the name). Record the canonical base id instead so the
	// dashboard groups a Cursor model with the same model from other
	// providers; the upstream wire encoding still decomposes the raw id
	// itself. Resolved here, ahead of the request-overrides window, so a
	// rule's model scope matches the id the dashboard records.
	recModel := rec.Model
	if t.format == "cursor" {
		recModel = providerformat.CursorModelBase(recModel)
	}

	// Sub-conversation tracking (sub_conversations): resolve the classified
	// client's configured entry and extract the tracked value from the
	// buffered bytes BEFORE any rewrite or translation - the strip rewrite
	// removes the field from the relayed bytes, and the anthropic translator
	// is an allowlist that would drop it. The value rides the record's
	// conversation identity; no new storage.
	subEntry, subValue := resolveSubConversation(s.cfg().SubConversations, client, body)

	// Scoped request overrides (request_overrides), the sub-conversation
	// strip and the provider's ensured tools share the SINGLE body-rewrite
	// engine: resolve the matching rules ONCE - provider, classified client
	// and recorded model are all known now - and rewrite the body before any
	// consumer sees it, so every relay attempt, quality re-send and cursor
	// re-ask reuses the same bytes, and a request whose actions from several
	// features fire is rewritten once, through one document decode. The
	// rewrite precedes the hostile-cap boundary below: override values are
	// validated to the cap band at config load, so both token-cap boundaries
	// and the scheduler reservation read the effective ceiling. Cursor
	// targets skip the body section (token ceilings have no wire meaning
	// there) and keep their header rules. Nil resolutions - every feature
	// off, or nothing matched - leave the request path byte-identical.
	t.override = resolveRequestOverrides(s.cfg().RequestOverrides, client, t.provider, recModel)
	var overrideBody *config.OverrideBody
	if t.override != nil {
		overrideBody = t.override.body
	}
	var stripParams []string
	if subEntry != nil && subEntry.Strip {
		// Deny-complete for strict upstreams: every configured param of the
		// matching entry present at the body's top level goes, not only the
		// one that supplied the tracked value.
		stripParams = subEntry.Params
	}
	// ensure_tools is a third actor of the same engine. Its stubs are
	// Chat-shaped, so they are injected only into a Chat client body on a Chat
	// outbound wire; any other combination is already a different tool schema
	// or not a Chat body at all.
	var ensureTools []string
	if isOpenAIWire(t.format) && t.inbound == ir.Chat {
		if prof, ok := s.cfg().Providers[t.provider]; ok {
			ensureTools = prof.EnsureTools
		}
	}
	// Each rewrite action reads the client body shape, not the upstream one:
	// token ceilings exist only on a Chat or Anthropic body, while the
	// sub-conversation strip is a top-level field removal valid on any JSON
	// body. Cursor's Run translator owns its own envelope, so its body
	// section stays skipped (header rules still apply).
	if !overrideBodyInbound(t.inbound) {
		overrideBody = nil
	}
	rewriteBody := (overrideBody != nil || len(stripParams) > 0 || len(ensureTools) > 0) && t.format != "cursor"
	// One occurrence scan of the client body owns the token-ceiling trust
	// boundary for both checks below. The rewrite path re-scans the bytes it
	// produced, so the record restamp and both checks describe what is sent.
	caps := scanTokenCaps(body)
	if rewriteBody {
		// The rewrite decodes into a map and re-marshals, which collapses
		// duplicate cap members to one. Run the occurrence scan on the
		// pre-rewrite bytes so the documented duplicate rejection cannot be
		// lost before the cap check below sees the rewritten body.
		if reason := caps.violation(nil); reason != "" {
			writeHostileTokenCap(w, t.inbound, reason)
			return
		}
		if rewritten, changed, why := overrideRequestBody(body, overrideBody, stripParams, ensureTools, int64(s.cfg().MaxRequestBytes), t.inbound); why == "" {
			body = rewritten
			if changed {
				caps = scanTokenCaps(body)
				caps.apply(rec)
			}
		} else {
			// Name the requesting feature(s) by what fired, so a
			// strip-only or tools-only skip is never misattributed.
			feature := "request overrides"
			switch {
			case overrideBody != nil && len(stripParams) > 0 && len(ensureTools) > 0:
				feature = "request overrides, sub-conversation strip and ensured tools"
			case overrideBody != nil && len(stripParams) > 0:
				feature = "request overrides and sub-conversation strip"
			case overrideBody != nil && len(ensureTools) > 0:
				feature = "request overrides and ensured tools"
			case len(stripParams) > 0 && len(ensureTools) > 0:
				feature = "sub-conversation strip and ensured tools"
			case len(stripParams) > 0:
				feature = "sub-conversation strip"
			case len(ensureTools) > 0:
				feature = "ensured tools"
			}
			// The record id prefixes the line, so it joins the stored row,
			// the captured body and every other line of the same request.
			logging.Printf(rec.ID, "%s: body rewrite skipped for client %q, provider %q, model %q: %s; the original request bytes are relayed unchanged",
				feature, client, t.provider, recModel, why)
		}
	}

	// The Chat and Responses cap spellings are different wire families; a
	// body carrying both is ambiguous and must not let decode precedence pick
	// the recorded ceiling.
	if caps.mixesSpellings() {
		writeProtocolHTTPError(w, t.inbound, http.StatusBadRequest, typeInvalidRequestError,
			"max_output_tokens cannot be combined with max_tokens or max_completion_tokens")
		return
	}

	// Deny a hostile token cap at the trust boundary: the decoded value
	// feeds the Acquire-time token estimate with no further range check, so
	// an unbounded cap could wrap the estimate negative (skipping the
	// reservation) or debit the provider token bucket by the attacker-chosen
	// amount. Every accepted token-ceiling spelling decodes into ReqMaxTokens,
	// so one bound covers all of them. Only the top end:
	// zero/negative values cannot reach the overflow arithmetic and some
	// backends treat 0/-1 as unlimited.
	if reason := caps.violation(rec); reason != "" {
		writeHostileTokenCap(w, t.inbound, reason)
		return
	}
	stream, model := rec.Stream, rec.Model

	key, ok := s.resolveKey(w, r, t, extractKey(r))
	if !ok {
		return // handback response already written; nothing proxied
	}

	// Optional protocol translation. The default is byte-transparent
	// passthrough; translation runs only when the client's path protocol and
	// the X-Proxy-Format target are both known and differ. Cursor is excluded
	// here: its Run RPC is bidirectional, so serveCursorBidi translates the
	// body itself into the enveloped run_request (and keeps the history blobs
	// for the KV channel).
	if t.translate && t.format != "cursor" {
		req, translated, warnings, err := providerformat.TranslateRequestBetweenIR(
			t.inbound, t.outbound, body, s.cfg().AnthropicDefaultMaxTokens, subValue,
			providerformat.RequestLimits{ToolCallsMax: s.cfg().RequestToolCallsMax})
		if err != nil {
			writeProtocolHTTPError(w, t.inbound, http.StatusBadRequest, typeInvalidRequestError, err.Error())
			return
		}
		// The inbound cap covered the client's body, not the translated wire
		// document: translation can grow it (wrapper fields, lifted system
		// fragments, tool-result blocks) and a map/raw re-marshal must not
		// silently bypass max_request_bytes. Fail closed before any send.
		if int64(len(translated)) > int64(s.cfg().MaxRequestBytes) {
			writeProtocolHTTPError(w, t.inbound, http.StatusRequestEntityTooLarge, typeInvalidRequestError,
				"translated request body exceeds "+config.FormatByteSize(int64(s.cfg().MaxRequestBytes)))
			return
		}
		if s.cfg().TranslationLoss == config.TranslationLossReject {
			if fields := translationLossFields(warnings); len(fields) > 0 {
				writeProtocolHTTPError(w, t.inbound, http.StatusBadRequest, typeInvalidRequestError,
					"translation cannot represent: "+strings.Join(fields, ", "))
				return
			}
		}
		body = translated
		t.streamIncludeUsage = req.StreamIncludeUsage
		t.toolNames = ir.ToolNamesByWireName(req.Tools)
		setWarningsHeader(w.Header(), warnings)
		// Parameter/composition metrics describe the translated upstream body
		// for the two wire shapes the metadata decoder understands. A
		// Responses target carries item lists the Chat-oriented decoder does
		// not model yet; keep the inbound record there and stamp only the
		// fields the IR owns.
		if t.outbound == ir.Chat || t.outbound == ir.Anthropic {
			rec = &metrics.Record{Start: rec.Start, ID: reqID}
			// The retry/class directive writer was attached to the ORIGINAL
			// record; re-point it at the translated one, or an error response on
			// this path would carry the class of an abandoned record.
			if d, ok := w.(*clientRetryDirective); ok {
				d.rec = rec
			}
			if err := parseGeneratedLLMRequest(body, rec, s.cfg().CaptureBodyPreview, s.cfg()); err != nil {
				writeProtocolHTTPError(w, t.inbound, http.StatusBadRequest, typeInvalidRequestError, err.Error())
				return
			}
		} else {
			rec.Model = req.Model
			rec.Stream = req.Stream
			if req.MaxOutputTokens != nil {
				rec.ReqMaxTokens = req.MaxOutputTokens
			}
		}
		// Re-apply the token-cap bound at this second trust boundary before
		// anything consumes the record. A decoy type error can keep the
		// original decode's ReqMaxTokens nil while the translator still
		// carries the hostile cap into the translated body.
		if reason := tokenCapViolation(body, rec); reason != "" {
			writeHostileTokenCap(w, t.inbound, reason)
			return
		}
	}

	// The id was minted at the read boundary; re-stamp the invariant so a
	// branch that replaced the record without carrying it cannot ship an empty
	// primary key.
	if rec.ID == "" {
		rec.ID = reqID
	}
	rec.Provider = t.provider
	rec.Model = recModel
	rec.KeyHash = hashKey(key)
	rec.UserAgent = retainedText(r.UserAgent(), retainedUserAgentMax)
	rec.Client = client
	rec.ClientIP = remoteIP(r)
	rec.Path = r.URL.Path
	rec.Method = r.Method
	rec.ClientLang = clientLang(r)
	rec.Stream = stream
	rec.RequestBytes = reqBytes
	fillClientMeta(r, t, rec)
	// Group into a conversation: explicit X-Proxy-Session wins; then the
	// tracked sub-conversations param (k:); otherwise auto-group by
	// turn-count monotonicity within the client+key partition.
	{
		totalTurns := rec.TurnsUser + rec.TurnsAssistant + rec.TurnsTool
		rec.ConversationID = s.convos.Assign(rec.Client, rec.KeyHash,
			session, subValue, totalTurns, rec.Start)
		if parentSession != "" {
			rec.ParentConversationID = explicitConversationID(parentSession)
		}
	}
	// Announce the request the moment it's accepted so the dashboard shows a
	// live "streaming" row immediately (not only after it completes). This goes
	// ONLY to live SSE subscribers - the durable store sees just the finalized
	// record below, so it still persists exactly one row per request.
	if s.scheduler.HoldsTarget(policyTargetOf(rec)) {
		rec.Paused = true
	}
	debugTap := s.beginDebugTap(r, t, rec, body)
	// Register the finalizer before the begin event. A live subscriber sees
	// the pending record the moment PublishLive runs; if that sink panics (or
	// a future edit adds a failing step between the two), the pending view
	// must still be retired. A begin without its deferred Record leaves a
	// permanent in-flight row, because nothing else owns that snapshot.
	defer func() {
		rec.End = time.Now()
		metrics.FinalizeRecord(rec)
		// Register the sidecar's pending marker first, then publish completion:
		// once the live end is visible, a drawer fetch for this record either
		// waits on the marker or finds the finished capture. The synchronous
		// save below runs after both, so it can delay neither.
		saveCapture := s.prepareDebugCapture(debugTap, rec)
		// The live recorder finalizes pending state and emits end atomically
		// with this record, under the same boundary used by log deletion.
		s.rec.Record(rec)
		if s.PluginHook != nil {
			// Nonblocking enqueue: the guest fan-out runs on the wiring's
			// dispatcher goroutine, off the request path (R1-4). The
			// credential rides the event as transient bounded queue memory,
			// never persisted or logged, bound to this request's own provider
			// host. The carrier outlives the request's cancellation; the
			// dispatcher derives its own drain-aware call context.
			s.PluginHook(plugincred.With(context.WithoutCancel(r.Context()), t.authHeader, t.authPrefix+key, t.host), rec)
		}
		if saveCapture != nil {
			saveCapture()
		}
	}()
	if lp, ok := s.rec.(livePublisher); ok {
		lp.PublishLive("begin", rec)
	}
	s.pause.clients.add(rec.Client)
	s.pause.providers.add(rec.Provider)
	s.pause.models.add(canonicalModel(rec.Model))

	state := &stormRequestState{rec: rec, format: t.format}
	ctx, cancelCtx := context.WithCancel(context.WithValue(r.Context(), stormContextKey{}, state))
	defer cancelCtx()
	defer func() {
		s.finishStormResponse(ctx, false)
	}()

	// Transparent rate-limit queueing: acquire a slot in the provider+key
	// group (FIFO order, concurrency cap, pacing after 429). The client never
	// sees a rate-limit failure unless the queue is full or the wait exceeds
	// the cap. X-Proxy-Timeout-Ms is applied AFTER Acquire: it is the max
	// time to wait for upstream response headers (README), never the hold -
	// and it is anchored as a FRESH deadline at each upstream send inside
	// doWithRetry / serveCursorBidi, so holds, queue waits, backoff, and
	// Retry-After windows never burn the budget.
	groupKey := t.provider + "|" + rec.KeyHash
	maxConc := s.cfg().MaxConcurrent
	if v := r.Header.Get(hdrMaxConcurrency); v != "" {
		// Deny by default: a malformed routing header is rejected, never
		// silently defaulted (same contract as X-Proxy-Timeout-Ms).
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			// The record is already installed and committed by the defer, so
			// stamp the rejection through the shared client-error owner; a
			// bare protocol write left it at status 0 with no error type.
			writeClientErrorHdr(w, rec, t.inbound, typeInvalidRequestError,
				errInvalidHeader(hdrMaxConcurrency, v).Error(), http.StatusBadRequest, nil)
			return
		}
		maxConc = n
	}
	// Wrap the debug tap around the original writer first, then build the
	// streaming pacer over it. The pacer is the lowest choke point and writes
	// keepalives and pre-commit JSON errors directly, so a tap above the pacer
	// would miss exactly those client-facing bytes.
	if debugTap != nil {
		w = debugTap.wrapWriter(w)
	}
	var pacer *ssePacer
	if stream {
		pacer = s.newSSEPacerFor(w)
		// A keepalive that cannot be written means the client is gone. Cancel
		// the request context so a parked queue wait (or a send gate wait)
		// unwinds instead of staying queued until a provider timer fires.
		pacer.onGone = cancelCtx
		w = pacer
		pacer.Arm()
	}
	defer func() { pacer.Stop() }()
	// hookMu serializes the four lifecycle-hook bodies below. The scheduler
	// fires them from two goroutines: a seeded hold dispatches OnHold on the
	// AddHold caller's goroutine (fireSeededHold) while the request's own
	// wait loop fires the throttle pair, and the hold hooks serialize
	// against each other under the scheduler's holdCountMu but the throttle
	// pair runs outside it - so the proxy owns this fence. Every body is a
	// leaf section (record flag write + live publish) that never re-enters
	// the scheduler, so the lock order holdCountMu -> hookMu -> buffer stays
	// cycle-free.
	var hookMu sync.Mutex
	target := policyTargetOf(rec)
	hooks := scheduler.WaiterHooks{
		Client:       target.Client,
		Provider:     target.Provider,
		Model:        target.Model,
		KeyHash:      target.KeyHash,
		Conversation: target.Conversation,
		EstTokens:    estimateTokens(rec),
		OnWait: func() {
			if stream {
				pacer.Start()
			}
		},
		OnHold: func() {
			hookMu.Lock()
			rec.Paused = true
			s.publishUpdate(rec)
			hookMu.Unlock()
		},
		OnUnhold: func() {
			hookMu.Lock()
			rec.Paused = false
			s.publishUpdate(rec)
			hookMu.Unlock()
		},
		OnThrottle: func(retryWait bool) {
			hookMu.Lock()
			rec.Throttled = true
			rec.RetryWait = retryWait
			s.publishUpdate(rec)
			hookMu.Unlock()
		},
		OnUnthrottle: func() {
			hookMu.Lock()
			rec.Throttled = false
			rec.RetryWait = false
			s.publishUpdate(rec)
			hookMu.Unlock()
		},
	}
	// Park storm work before per-key concurrency so an affected model does
	// not consume slots while healthy models could run. Cursor parked resumes
	// keep their existing stream; only its fresh-send owner takes this gate.
	if t.format != "cursor" {
		_, err = s.waitStormGate(ctx, hooks, true)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				markClientGone(rec)
				return
			}
			s.writeStormQueueError(w, rec, t.inbound, err)
			return
		}
	}
	queueStart := time.Now()
	release, err := s.scheduler.AcquireWith(ctx, groupKey, maxConc, hooks)
	if err != nil {
		// A cancellation outranks a drain: the client that went away is
		// recorded as a client abort, never as an operator release.
		if errors.Is(ctx.Err(), context.Canceled) {
			// Covers both the client's own disconnect and a keepalive write
			// failure that proved the socket is gone (pacer.onGone). A
			// DeadlineExceeded stays a proxy-side failure below.
			markClientGone(rec)
			return
		}
		if s.writeQueueDrainedError(w, rec, t.inbound, err) {
			return
		}
		rec.ErrorType = metrics.TypeQueueFull
		rec.ErrorMsg = err.Error()
		writeClientErrorHdr(w, rec, t.inbound, metrics.TypeRateLimit, "proxy queue full or wait exceeded; retry later", http.StatusTooManyRequests, s.retryAfterHeader())
		return
	}
	rec.QueueWaitMs += time.Since(queueStart).Milliseconds()
	if rec.QueueWaitMs > 0 {
		rec.RateLimited = true
	}
	defer func() {
		release(settleTokens(rec))
	}()

	// Cursor's agent.v1 Run is a bidirectional HTTP/2 stream (the server writes
	// requests back on the same open stream and blocks for replies). That can't
	// ride the write-body-then-read-response doWithRetry path, so it gets a
	// dedicated full-duplex handler. Cursor is excluded from request translation
	// (which would error on format cursor); the bidi handler translates to the
	// enveloped run_request.
	if t.format == "cursor" {
		s.serveCursorBidi(ctx, w, r, t, key, model, body, stream, rec, groupKey, hooks)
		return
	}

	resp, cancelSend, err := s.doWithRetry(ctx, groupKey, r, t, key, body, rec, hooks, false)
	if err != nil {
		// Client cancel vs genuine transport failure: when the LOCAL client
		// disconnected (its context canceled) the upstream exchange died with
		// it - that is the client's own cancellation, recorded as 499
		// "client closed request" (never an error, matching the broken-pipe
		// stream classification). A nil request context (e.g. our own request
		// deadline) is a real proxy-side failure: 502 upstream_unreachable.
		if errors.Is(ctx.Err(), context.Canceled) {
			// Covers both the client's own disconnect and a keepalive write
			// failure that proved the socket is gone (pacer.onGone). A
			// DeadlineExceeded stays a proxy-side failure below.
			markClientGone(rec)
			return
		}
		s.writeTransportFailure(w, rec, t.inbound, err)
		return
	}
	// The per-send deadline's cancel is owned here: it must survive until the
	// body relay finishes (the deadline still governs the body phase, exactly
	// like the request-lifetime wrap it replaced). LIFO closes the body
	// first, then cancels.
	defer cancelSend()
	defer resp.Body.Close()

	rec.StatusCode = resp.StatusCode

	// Capture error detail from 4xx/5xx response bodies (read before streaming).
	if resp.StatusCode >= 400 {
		s.captureErrorFromResponse(ctx, resp, rec)
	}

	// Capture upstream response headers for the audit view; the quality loops
	// re-capture after every successful re-send (captureUpstreamHeaders is the
	// single owner of this metadata).
	captureUpstreamHeaders(resp, rec, t.authHeader)

	if stream || isEventStream(resp.Header.Get("Content-Type")) {
		// Streaming: the status line is committed immediately (the client is
		// already consuming events) and the terminal-region hold/substitution
		// happens inside streamBody, after any content already relayed.
		// The idle pacer may already have committed 200 SSE + comment
		// frames (queue / hold); WriteHeader is then a no-op.
		// A 4xx/5xx body after that commit cannot change the status - emit
		// it in-band so the SDK sees a retryable error, not raw JSON on 200.
		// A non-streaming request can still receive an event-stream response;
		// its pacer is created here to own the status commit and body writes,
		// then armed so the confirmed stream gets idle keepalives.
		if pacer == nil {
			// A non-streaming request can still receive an event-stream
			// response. Assign the late pacer back to w so body writes pass
			// through the short write-progress bound; the debug tap already
			// wraps this writer in order, so it still sees every byte. Arm it
			// so the body phase gets idle keepalives too; the ticker still
			// gates on the committed SSE body mode, so a JSON response stays
			// silent. The deferred Stop reads the variable, not a nil receiver
			// captured before this branch.
			pacer = s.newSSEPacerFor(w)
			// The late pacer owns the same client-gone signal as the
			// streaming one: a failed keepalive proves the socket is gone,
			// so cancel the request context instead of waiting for the
			// upstream to finish an unread body.
			pacer.onGone = cancelCtx
			w = pacer
			pacer.Arm()
		}
		// A 202 acceptance or a status-only 204/205 is not an SSE stream, even
		// when the request asked for one and a target format is configured.
		// Commit its real status and content type before the translated-SSE
		// override, atomically against a pacer keepalive commit.
		if isNonCompletionStatus(resp.StatusCode) && pacer.applyStatus(resp.Header, resp.StatusCode) {
			s.relayNonCompletionBody(ctx, w, resp, rec)
			return
		}
		// A translated 200 stream speaks SSE, whatever Content-Type the
		// upstream used. A translated non-200 is spooled and rendered as a
		// JSON error body, so its declared type must stay JSON and the pacer
		// must not add keepalive comments while it is read.
		if t.translate {
			if resp.StatusCode == http.StatusOK {
				resp.Header.Set("Content-Type", "text/event-stream")
			} else {
				resp.Header.Set("Content-Type", "application/json")
			}
		}
		// The body mode is decided by the (possibly translated) content type;
		// the status commit is separate. A non-SSE body reaches its buffered
		// owner with the status line still open, so a translation or spool
		// failure carries a real 502 instead of writing one under a committed
		// 201.
		alreadySSE := pacer.applyUpstream(resp.Header)
		sseBody := isEventStream(resp.Header.Get("Content-Type"))
		if alreadySSE {
			// Keepalive comments already committed 200 SSE. A non-SSE body
			// cannot be served under that status, and a non-200 SSE body is
			// the turn's failure: both are in-band errors whose status the
			// client already has.
			if !sseBody || resp.StatusCode != http.StatusOK {
				typ, msg := upstreamErrorFields(rec, resp.StatusCode)
				// The status line is already committed, so this in-band error
				// is the turn's outcome: stamp the same owners the envelope
				// uses. The client saw the pacer's committed success 200, so
				// the record describes that status while stampCommittedErrorStatus
				// retains an upstream 429 for the distinct rate-limit count.
				stampCommittedErrorStatus(rec, resp.StatusCode)
				rec.ErrorType, rec.ErrorMsg = typ, msg
				if err := writeProtocolStreamError(w, rec, t.inbound, rec.ID, rec.Model, typ, "", msg); err != nil {
					// The in-band error hit a dead socket: the client is gone.
					// The decided error status stays on the record
					// (markClientGone stamps 499 only when no error outcome is
					// decided).
					markClientGone(rec)
				}
				return
			}
		} else if sseBody {
			if resp.StatusCode != http.StatusOK {
				// A 2xx-non-200 event-stream body is still an SSE body, not a
				// buffered completion. Commit it under its own status and relay
				// it verbatim; entering the quality/buffer owner after a
				// commit could write a retry's JSON under this status and
				// content type.
				if pacer.applyStatus(resp.Header, resp.StatusCode) {
					s.relayNonCompletionBody(ctx, w, resp, rec)
				}
				return
			}
			pacer.commitStatus(resp.StatusCode)
		} else {
			s.serveNonStreaming(ctx, w, resp, r, t, key, body, rec, groupKey, hooks)
			return
		}

		// If a format translation was requested, transform the response from
		// the upstream wire format back to OpenAI before relaying.
		if resp.StatusCode != http.StatusOK {
			s.serveNonStreaming(ctx, w, resp, r, t, key, body, rec, groupKey, hooks)
			return
		}
		if t.translate {
			s.transformResponse(ctx, w, resp, rec, t, stream)
			return
		}

		s.streamBodyWithRetry(ctx, w, resp, r, t, key, body, rec, groupKey, hooks)
		return
	}

	// Non-streaming: the quality-aware relay owns the status line now - it
	// spools the body BEFORE writing anything so a degenerate 200 can be
	// transparently retried before any byte reaches the client (a client can
	// do nothing with a partial non-streaming body, so the spool costs it
	// nothing).
	s.serveNonStreaming(ctx, w, resp, r, t, key, body, rec, groupKey, hooks)
}
