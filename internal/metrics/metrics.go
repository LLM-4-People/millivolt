package metrics

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

// Usage is the normalized token/cache accounting for a single request. Fields
// are populated from the provider's usage payload (OpenAI `usage` object or
// Anthropic `message_start`/`message_delta`) and fall back to a running
// content-chunk count when the stream is interrupted before the usage chunk
// arrives.
type Usage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	CacheWrite      int64 `json:"cache_write_tokens"`
	ReasoningTokens int64 `json:"reasoning_tokens"`
}

// RetryAttempt is normally one transparently-absorbed upstream response - a
// 429 or 5xx the proxy retried before returning a final answer to the client.
// An InBand entry is the exception: an upstream 429 whose status line a
// committed keepalive 200 could not relay, retained so the health predicates
// see the real upstream status. Either way it carries the status and the
// provider's error detail so the proxy's audit log shows every upstream
// failure even though the client saw only the successful status or an in-band
// replacement.
//
// The upstream-response metadata fields mirror the record's final-response
// capture exactly (same names, same meaning, same JSON tags): every retried or
// final attempt stores the same information, so a provider-side request id can
// be matched to the exact upstream attempt that produced it. An in-band 429
// entry is the exception: it carries only the hidden status and time, no
// metadata. Transport failures have no HTTP response and leave them empty/zero.
// tests/_go/internal/metrics/attempt_metadata.go pins the field-set parity.
type RetryAttempt struct {
	StatusCode   int       `json:"status_code"`
	ErrorType    string    `json:"error_type,omitempty"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMsg     string    `json:"error_msg,omitempty"`
	RetryAfterMs int       `json:"retry_after_ms,omitempty"`
	At           time.Time `json:"at"`

	// InBand marks an upstream response whose status line the client could not
	// receive because a keepalive had already committed the success 200. It is
	// not a retry: Retries is not incremented, retry disclosures exclude it,
	// and it never adds a second error entry. It exists so the health
	// predicates stay tied to the real upstream HTTP status, including the
	// distinct 429 rate-limit count.
	InBand bool `json:"in_band,omitempty"`

	// Upstream-response metadata, the attempt-log twin of the record's
	// ProviderRequestID/ProviderServer/ProviderModel/ProcessingMs/
	// RateLimitRemaining/RateLimitLimit/ResponseHeaders fields
	// (captureUpstreamHeaders owns the capture semantics).
	ProviderRequestID  string              `json:"provider_request_id,omitempty"`
	ProviderServer     string              `json:"provider_server,omitempty"`
	ProviderModel      string              `json:"provider_model,omitempty"`
	ProcessingMs       int                 `json:"processing_ms"`
	RateLimitRemaining int                 `json:"rate_limit_remaining,omitempty"`
	RateLimitLimit     int                 `json:"rate_limit_limit,omitempty"`
	ResponseHeaders    map[string][]string `json:"response_headers,omitempty"`
}

// Record is the per-request observability record. Every field is captured at
// the proxy boundary and carries no request/response payload.
type Record struct {
	ID        string `json:"id"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	KeyHash   string `json:"key_hash"` // sha256 of the upstream key, never the key itself
	UserAgent string `json:"user_agent"`
	Client    string `json:"client"` // friendly app/SDK classification (e.g. "desktop-client", "openai-python")
	Stream    bool   `json:"stream"`

	// ConversationID groups requests that belong to the same conversation/task.
	// Set from X-Proxy-Session when the client provides one, else auto-derived
	// by the proxy from turn-count monotonicity (see conversation.go).
	ConversationID string `json:"conversation_id,omitempty"`
	// ParentConversationID is the client's explicit direct-parent declaration.
	// Relationships are resolved within Client+KeyHash, never by this ID alone.
	// Empty means no declaration; response continuity does not imply parentage.
	ParentConversationID string `json:"parent_conversation_id,omitempty"`

	// Client identification & connection metadata, captured automatically.
	ClientIP   string `json:"client_ip"`             // remote address (host part only)
	Path       string `json:"path"`                  // request path (e.g. /v1/chat/completions)
	Method     string `json:"method"`                // HTTP method
	ClientLang string `json:"client_lang,omitempty"` // x-stainless-lang / parsed from UA

	// ClientMeta is extra identity and routing config the client sent
	// (X-Stainless-* SDK headers, X-Proxy-Format / timeout / per-request
	// max-concurrency). Never keys, never message content. Empty is omitted.
	ClientMeta ClientMeta `json:"client_meta,omitempty"`

	// Provider-side metadata captured from the response (headers + body).
	ProviderRequestID string `json:"provider_request_id,omitempty"` // x-request-id / anthropic-request-id
	ProviderServer    string `json:"provider_server,omitempty"`     // Server header
	ProviderModel     string `json:"provider_model,omitempty"`      // model echoed by the provider (may differ from requested)
	ProcessingMs      int    `json:"processing_ms"`                 // provider-reported server processing time (x-openai-processing-ms / anthropic-...)
	RetryAfterMs      int    `json:"retry_after_ms,omitempty"`      // Retry-After hint on 429

	StatusCode int `json:"status_code"`
	// InBandStatus is the effective status of a committed 2xx (or a typed 499)
	// whose real outcome was an in-band failure. It is the exact upstream HTTP
	// status when the proxy observed one, and the canonical class-derived
	// status when the failure arrived as an error payload inside a genuine 200.
	// Zero means StatusCode is the whole truth. The wire status is never
	// overwritten: this field is what the dashboard presents.
	InBandStatus int       `json:"in_band_status,omitempty"`
	Start        time.Time `json:"start"`
	End          time.Time `json:"end"`

	// FirstTokenAt / LastTokenAt are the wall-clock times of the first and last
	// content-bearing token, used to derive TTFT and the single TPS metric.
	FirstTokenAt time.Time `json:"first_token_at,omitempty"`
	LastTokenAt  time.Time `json:"last_token_at,omitempty"`

	// FinalAttemptAt is when the upstream attempt that produced the returned
	// response began. Every sent attempt stamps it, so TTFT is always measured
	// from the attempt's own send start - the first attempt for a clean
	// request, the adopted attempt after a retry - and never from Start
	// (which also covers queueing and request parsing). Zero only when no
	// upstream attempt was sent.
	FinalAttemptAt time.Time `json:"final_attempt_at,omitempty"`

	FinishReason       string   `json:"finish_reason,omitempty"`
	ErrorType          string   `json:"error_type,omitempty"`
	ErrorMsg           string   `json:"error_msg,omitempty"`
	ErrorCode          string   `json:"error_code,omitempty"`
	ToolCalls          int      `json:"tool_calls"`
	ToolNames          []string `json:"tool_names,omitempty"`
	Usage              Usage    `json:"usage"`
	ClientDisconnected bool     `json:"client_disconnected"`

	// Rate-limit headers captured from upstream responses.
	RateLimitRemaining int `json:"rate_limit_remaining,omitempty"`
	RateLimitLimit     int `json:"rate_limit_limit,omitempty"`

	// Paused is a live-only flag: the request is queued because of the
	// operator hold. Never persisted (the store insert list omits it).
	Paused bool `json:"paused,omitempty"`

	// Throttled is a live-only flag: the scheduler is parking this request
	// instead of sending - the admission queue (concurrency / pacing /
	// requests-per-window / tokens-per-window / hold) or the send gate
	// (retry pacing, probe serialization). Never persisted.
	Throttled bool `json:"throttled,omitempty"`

	// RetryWait refines Throttled for the dashboard: true only while the
	// request is parked in the retry send gate after an upstream 429/5xx (or
	// waiting for the shared probe turn that a failure armed). False means the
	// proxy's own admission limits or protection gates are parking it. Live-only,
	// never persisted.
	RetryWait bool `json:"retry_wait,omitempty"`

	// UsageInvalid is a live-only accounting flag: the provider reported usage
	// that cannot be represented, so the record has no trustworthy token
	// count. It is independent of ErrorCode because a provider error already
	// owns that field. Settlement retains the admitted reservation rather than
	// refunding it, and source accounting must not repopulate the usage.
	// Never persisted or rendered.
	UsageInvalid bool `json:"-"`

	// Debug is set when an operator debug session matched this request.
	// The full capture (bodies, headers) lives in the request_debug sidecar,
	// never on this record - the ring/SSE carry only this flag + session id.
	Debug          bool   `json:"debug,omitempty"`
	DebugSessionID string `json:"debug_session_id,omitempty"`

	// Queueing/scheduler metadata.
	QueueWaitMs int64 `json:"queue_wait_ms"`          // time parked at the admission queue (concurrency, pacing, provider cap, hold) plus error-storm gates; send-gate parking (retry pacing, Retry-After, backoff, probes) is not included
	Retries     int   `json:"retries"`                // number of transparent upstream retries (429/5xx)
	RateLimited bool  `json:"rate_limited,omitempty"` // scheduler wait or 429/503 pacing; HasRateLimit owns the exact 429 predicate
	// Attempts records each transparently-retried upstream response (the ones
	// the client never saw) so the proxy logs the history, not just the final
	// outcome, plus at most one in-band entry for an upstream 429 whose status
	// line a committed 200 could not relay. Both retry writers (transport and
	// HTTP) enforce one bound, the sum of max_retries and storm_max_retries
	// (at least one, newest kept): a durable quota wait re-sends without
	// burning the retry budget, so the append alone is unbounded. The quality
	// and thinking rescues add their own configured, bounded budgets, and an
	// in-band stamp adds at most one entry per committed attempt.
	Attempts []RetryAttempt `json:"attempts,omitempty"`

	// Derived fields populated at record time for the dashboard/storage.
	// TTFTMs is the per-attempt time to first content token; DecodeTPS is the
	// single throughput metric, measured from the first token to the last.
	TTFTMs     int64   `json:"ttft_ms"`
	DecodeTPS  float64 `json:"gen_tps"`
	DurationMs int64   `json:"duration_ms"`
	Cost       float64 `json:"cost,omitempty"`

	// Reasoning ("thinking") tokens captured separately. For reasoning models
	// (o-series, DeepSeek R1, Claude extended thinking), reasoning tokens are
	// invisible thinking; answer tokens are the visible response. We also track
	// the time when the first answer (non-reasoning) token arrives separately.
	AnswerTokens  int64     `json:"answer_tokens"` // completion_tokens - reasoning_tokens
	FirstAnswerAt time.Time `json:"first_answer_at,omitempty"`
	// FirstReasoningAt is the absolute unix-millisecond time of the first
	// reasoning-BEARING chunk of the analyzed stream - for example a
	// reasoning content delta, a Responses reasoning or reasoning-summary
	// text delta, a Gemini thought marker, or a thinking-block start; not
	// literally a token. The generic relay's SSE analyzer owns it; the
	// cursor bridge synthesizes frames itself and never stamps it, so
	// streamed cursor rows keep 0. It is also 0 when the stream carried
	// no reasoning block (or the request was not streamed).
	FirstReasoningAt int64 `json:"first_reasoning_at,omitempty"`

	// HadAnswerContent records whether the response carried answer text content
	// (role:"assistant" content parts), independent of timing - set for BOTH
	// streaming (a content chunk arrived) and non-streaming (the JSON message
	// had non-empty content) paths. FinalizeRecord uses it to tell a
	// tool-call-ONLY response (no content → completion_tokens are all tool-call
	// arguments, not generation) from a mixed content+tool_calls response.
	HadAnswerContent bool `json:"had_answer_content,omitempty"`

	// GenTokens is the count of GENERATION tokens (reasoning + answer content)
	// with tool-call argument tokens excluded. It is the numerator for the
	// single TPS metric (gen_tps): providers count tool-call argument tokens in
	// completion_tokens (OpenAI does - a content:null tool_calls response still
	// bills them), which would otherwise inflate the generation rate. When the
	// provider reports a usage blob, GenTokens = reasoning + answer
	// (== OutputTokens, since the proxy has no tool-token sub-breakdown and
	// tool args are only separable in the chunk-count fallback); when it
	// doesn't, GenTokens = content+reasoning chunks (tool-arg chunks excluded).
	// See Fill / FinalizeRecord.
	GenTokens int64 `json:"gen_tokens,omitempty"`

	// Chunks is the count of content-bearing chunks of the analyzed stream:
	// content, reasoning and tool-call deltas plus terminal-document answer,
	// reasoning and tool units that no streamed chunk already represents.
	// Role, keepalive and usage frames are not content-bearing. The generic
	// relay's SSE analyzer owns it; the cursor bridge synthesizes frames
	// itself and never populates it, so streamed cursor rows keep 0 - as do
	// non-streamed requests. It is the raw stream telemetry behind the
	// no-usage token fallbacks in Fill.
	Chunks int64 `json:"chunks,omitempty"`

	// RequestBytes is the size of the client's inbound request body,
	// captured once by readRequest on the bytes it already read - before
	// the request-overrides rewrite and any format translation can replace
	// them, so it always describes the client's upload.
	RequestBytes int64 `json:"request_bytes,omitempty"`

	// ResponseBytes is the number of delivered response body bytes: the
	// body bytes the relay handed to the client socket for the returned
	// response, relayed upstream error bodies included. It accumulates at
	// the relay write sites (streamBody's write_out/hold releases,
	// nonStreamBody, commitSpooledBody, the translated body write,
	// streamBodyTranslated, the raw-copy fallbacks through
	// disconnectWriter, and the cursor bridge's counting writer) and NEVER
	// resets across an in-request attempt change, because only bytes the
	// client writer accepted are counted: on the non-streaming quality
	// surface the abandoned attempts wrote nothing (their bodies are
	// spooled before any write), so the accumulated total is the adopted
	// attempt's body alone; on the streaming rescue surface the abandoned
	// attempt's role/keepalive/reasoning frames genuinely reached the client
	// and the fresh attempt appends behind them, so the accumulated total
	// IS the bytes the client received. Proxy-synthesized signaling is NOT
	// body relay and is NOT counted: the status-line error envelopes
	// (http.Error 502s, queue-full and storm 429s) and the SSE pacer's
	// keepalives. An in-band SSE rejection pair (error frame plus its
	// protocol terminal) is different: once the status line is committed it
	// is delivered body, so its frames count through the same write path as
	// any other stream bytes. The degenerate terminal-region substitution
	// (emitDegenerateSSE) is also counted: it replaces withheld content the
	// client would otherwise have received, so it is delivered body, not
	// signaling. The
	// cursor surface is the deliberate exception: the bridge synthesizes the
	// whole response itself, so its counting writer counts every body byte
	// it emits, error bodies included.
	ResponseBytes int64 `json:"response_bytes,omitempty"`

	// UpstreamGzip records that the upstream response arrived gzip-compressed
	// and Go's transport transparently decompressed it (buildUpstreamRequest
	// drops Accept-Encoding so the transport adds its own gzip preference).
	// It is captured at response admission by captureUpstreamHeaders, the
	// single owner of response metadata: the transport deletes
	// Content-Encoding and Content-Length from the header map on
	// auto-decompress, so the captured response headers cannot show the
	// wire compression - this flag is the only retained fact about it.
	// No omitempty, like stream and client_disconnected: a stored false
	// travels to the wire so the dashboard renders an explicit false row.
	UpstreamGzip bool `json:"upstream_gzip"`

	// UpstreamConnectMs / UpstreamTLSMs / UpstreamTTFBMs decompose the
	// transport time of the FINAL adopted upstream attempt via
	// net/http/httptrace, and UpstreamConnReused carries that attempt's
	// pool-hit fact (0 = fresh dial). Like TTFT - which is measured from the
	// successful attempt when retries happened - they describe the attempt
	// whose response the relay adopted, never the absorbed failures before
	// it: a failed attempt's trace dies with its context, so a request whose
	// retries all failed keeps these fields at 0. upstream_ttfb_ms measures
	// from the adopted attempt's own send start (the same anchor as
	// final_attempt_at) to the first byte of response headers, so it is the
	// only upstream timing a response that never streams a token carries
	// (ttft_ms stays 0 there), while connect, tls and reused stamp the same
	// attempt's transport facts on streamed and non-streamed requests alike;
	// connect is the attempt's dial phase (0 when the connection was reused,
	// no dial happened); tls is its handshake (0 when reused or plaintext).
	// All are integer milliseconds where 0 means "not observed": a hook that
	// never fired leaves 0, and a partially observed attempt (for example a
	// dial that never completed) legitimately carries only the parts that
	// did - partial states are observations, never errors.
	UpstreamConnectMs int64 `json:"upstream_connect_ms,omitempty"`
	UpstreamTLSMs     int64 `json:"upstream_tls_ms,omitempty"`
	UpstreamTTFBMs    int64 `json:"upstream_ttfb_ms,omitempty"`
	// UpstreamConnReused has no omitempty for the same reason as
	// UpstreamGzip: a stored false is a real observation (a fresh dial) and
	// must reach the wire like every other record flag.
	UpstreamConnReused bool `json:"upstream_conn_reused"`

	// LLM request parameters parsed from the request body. These are the fields
	// that define the request shape; they carry no message content.
	ReqMaxTokens    *int     `json:"req_max_tokens,omitempty"`
	ReqTemperature  *float64 `json:"req_temperature,omitempty"`
	ReqTopP         *float64 `json:"req_top_p,omitempty"`
	ReqToolsCount   int      `json:"req_tools_count"`
	ReqToolChoice   string   `json:"req_tool_choice,omitempty"`
	ReqStreamOpts   bool     `json:"req_stream_opts,omitempty"`
	ReqN            *int     `json:"req_n,omitempty"`
	ReqStop         int      `json:"req_stop,omitempty"`     // number of stop sequences
	ReqLogprobs     bool     `json:"req_logprobs,omitempty"` // whether logprobs requested
	ReqPresencePen  *float64 `json:"req_presence_pen,omitempty"`
	ReqFrequencyPen *float64 `json:"req_frequency_pen,omitempty"`

	// Additional non-content request parameters, captured so the dashboard can
	// show the full request shape without storing any message content.
	ReqResponseFormat string `json:"req_response_format,omitempty"` // text / json_object / json_schema
	ReqSeed           *int64 `json:"req_seed,omitempty"`
	ReqParallelTools  *bool  `json:"req_parallel_tools,omitempty"`
	ReqLogitBias      int    `json:"req_logit_bias,omitempty"`   // number of biased token ids
	ReqTopLogprobs    *int   `json:"req_top_logprobs,omitempty"` // top-logprobs count requested
	// ReqServiceTier carries the client's literal service_tier when present,
	// otherwise its speed value (auto / flex / priority / fast ...). It is the
	// request's own spelling before any translation: the codec's auto+fast to
	// fast mapping applies only to a translated target body, and duplicating it
	// here would make a native request disagree with the bytes the upstream
	// received.
	ReqServiceTier  string `json:"req_service_tier,omitempty"`
	ReqThinking     bool   `json:"req_thinking,omitempty"`      // anthropic extended-thinking requested
	ReqMetadataKeys int    `json:"req_metadata_keys,omitempty"` // number of metadata entries
	// ReqReasoningEffort / ReqVerbosity are OpenAI request-config tokens
	// (reasoning_effort, or reasoning.effort; verbosity). Shape only.
	ReqReasoningEffort string `json:"req_reasoning_effort,omitempty"`
	ReqVerbosity       string `json:"req_verbosity,omitempty"`

	// Optional content previews. Populated only when capture_body_preview is
	// enabled; off by default to avoid storing prompts in metrics storage.
	// Both are capped at PreviewMaxBytes via TruncatePreview.
	PromptPreview   string `json:"prompt_preview,omitempty"`
	ResponsePreview string `json:"response_preview,omitempty"`

	// Turn breakdown parsed from the request body (0 for non-chat endpoints).
	TurnsUser      int `json:"turns_user"`
	TurnsAssistant int `json:"turns_assistant"`
	TurnsTool      int `json:"turns_tool"`

	// Prompt composition parsed from the request body. Chars* are per-role
	// text character counts (system = role:"system"/"developer" messages plus
	// Anthropic's top-level "system" field) - sizes only, never content.
	// Images/Attachments count multimodal content parts across all messages
	// (an attachment is any non-image, non-text part: file/document/audio/
	// video/embedded tool result). LastTurnRole is the role of the final
	// message - what the model is actually responding to.
	CharsSystem    int    `json:"chars_system"`
	CharsUser      int    `json:"chars_user"`
	CharsAssistant int    `json:"chars_assistant"`
	CharsTool      int    `json:"chars_tool"`
	Images         int    `json:"images"`
	Attachments    int    `json:"attachments"`
	LastTurnRole   string `json:"last_turn_role,omitempty"`

	// Upstream response headers captured at the proxy (empty for errors pre-headers).
	ResponseHeaders map[string][]string `json:"response_headers,omitempty"`
}

// ClientMeta is allowlisted client identity and proxy-routing config captured
// at the request boundary. All fields are optional; Empty reports a zero value.
type ClientMeta struct {
	OS         string `json:"os,omitempty"`
	Arch       string `json:"arch,omitempty"`
	Runtime    string `json:"runtime,omitempty"`
	RuntimeVer string `json:"runtime_ver,omitempty"`
	PkgVer     string `json:"pkg_ver,omitempty"`
	Format     string `json:"format,omitempty"`          // X-Proxy-Format
	TimeoutMs  int    `json:"timeout_ms,omitempty"`      // X-Proxy-Timeout-Ms
	MaxConc    int    `json:"max_concurrency,omitempty"` // X-Proxy-Max-Concurrency (per-request)
}

// Empty reports whether m carries any captured fact.
func (m ClientMeta) Empty() bool { return m == (ClientMeta{}) }

// GenThroughput returns generation tokens per second over the generation
// window - from the FIRST token (reasoning or answer, whichever arrives first)
// to the LAST token. The numerator is GenTokens (reasoning + answer content,
// tool-call argument tokens excluded), so a tool-call-heavy request doesn't
// show an inflated rate.
//
// A first-to-last window contains N-1 inter-token intervals, not N: the first
// token is already at the window's start and its generation time belongs to
// TTFT. Dividing N by the window double-counts that token (twice the true rate
// for a two-token response). The standard TPOT identity is
// (e2e - TTFT) / (N-1), so the equivalent rate is (N-1) / window. With fewer
// than two tokens, or a non-positive window, there is no measurable rate and
// the metric is absent (0) rather than invented from the post-token tail.
// The numerator assumes the first observed content chunk carries one token;
// a provider that bundles several tokens into that chunk still overstates
// slightly, because the wire carries no per-chunk token count.
func (r *Record) GenThroughput() float64 {
	if r.FirstTokenAt.IsZero() || r.LastTokenAt.IsZero() || r.GenTokens < 2 {
		return 0
	}
	d := r.LastTokenAt.Sub(r.FirstTokenAt)
	if d <= 0 {
		return 0
	}
	return float64(r.GenTokens-1) / d.Seconds()
}

// StatusClientClosedRequest is the status recorded when the LOCAL client
// disconnected before the proxy delivered a final response (nginx's "client
// closed request" convention). It is a flow event like 429 - IsError treats a
// plain one as a non-error (unless an absorbed 5xx attempt was seen), so a
// user's own cancellation never inflates the error rate. One exception: a 499
// that carries a structured error type observed the upstream's own failure
// statement (most commonly a provider error event streamed in-band on the
// committed 200, which the client then aborted around); that failure counts
// as an error like its 200 twin.
const StatusClientClosedRequest = 499

// absorbedServerFailure is the one owner of the absorbed-5xx meaning: whether
// any transparently-retried attempt saw a genuine upstream server failure.
// A recovered retry still counts (the upstream did fail, even if a later
// attempt succeeded); a 429 attempt is flow control and never does. IsError
// relies on it in both of its arms, so the health counts cannot disagree
// with themselves.
func absorbedServerFailure(attempts []RetryAttempt) bool {
	for _, a := range attempts {
		if a.StatusCode >= 500 {
			return true
		}
	}
	return false
}

// IsError is the single canonical definition of "this request saw an upstream
// failure". A request counts when the upstream produced a genuine failure -
// a 5xx response or a structured error - at ANY point: as the final outcome
// OR as an absorbed retry attempt (the upstream still failed, even if a later
// retry recovered). A 429 is flow control, not an error, and never counts -
// neither as the final status nor as an absorbed attempt. The same holds for
// a 499 WITHOUT a structured error: the LOCAL client closed the connection
// (its own cancellation - a relay write failed on broken pipe), recorded as
// ClientDisconnected. A 499 WITH a structured error is different: the error
// was observed on the wire before or while the client left (a provider
// in-band stream error, or a translation failure), so the upstream failure
// must not vanish from the error rate - it counts exactly like its 200 twin
// (the committed status line a client abort cannot rewrite). (503 is retried
// for scheduler pacing but is still a server error, so it counts; a
// rate-limit spelling in its body changes the class and the rate-limit
// series, never this answer.)
//
// Use it everywhere instead of re-deriving the predicate so the live counter,
// the aggregates, and the dashboard never disagree. The arms live in
// OutcomeIsError, and the SQL twin is metrics.IsErrorSQL, which the purge
// filter and the MCP describe document both render from this package.
func (r *Record) IsError() bool {
	return OutcomeIsError(r.StatusCode, r.ErrorType, r.ErrorCode) || absorbedServerFailure(r.Attempts)
}

// OutcomeIsError reports whether one observed outcome - a final response, or a
// single absorbed retry attempt - is a genuine failure on the health surface.
// It is the single owner of the health arms: Record.IsError composes it with
// the absorbed-5xx arm, and the dashboard's error explorer enumerates exactly
// the outcomes it accepts. A structured error classified by the proxy
// (queue_full, upstream_unreachable, stream_read_error, transform_error, or the
// provider's parsed error type) is always a genuine failure.
//
// The health surface asks "did this request fail", not "what kind of thing was
// this" - that second question belongs to Classify, and the two answer
// differently in the two documented families:
//
//   - a final 429 is the flow-control handshake the client can retry, so it is
//     not an error even when its body names a durable quota/billing condition
//     (the class is ClassQuota there, and quota_pause_mode owns the reaction);
//   - a rate-limit class on any OTHER status is a failure here even though the
//     class itself reads as flow control: a provider answering 400
//     `tier_limit_exceeded`, an in-band 429 behind a committed 200, or a 499
//     carrying a rate-limit error the client aborted around has the class
//     rate_limit AND counts in the error rate (HasRateLimit counts it too).
//
// The predicate reads the status and the error TYPE; a spelling carried only
// in error_code (a shape the envelope parser does not produce - it pairs every
// code with a type) can change the class but not this answer.
//
// Both are fixed answers, and the SQL twin (IsErrorSQL) and the JS mirror
// (recordOutcomeIsError) are pinned to this one by the health-predicate truth
// table and the corpus lockstep.
func OutcomeIsError(status int, typ, code string) bool {
	// A 429 is flow control by status: the provider is asking for a slower
	// rate and the client can retry, so it is not a failure here. Rate
	// limiting is surfaced separately through HasRateLimit.
	if status == 429 {
		return false
	}
	// A 499 is the local client's own abort, so it is not a failure - except
	// when it carries a structured error, which observed the upstream's
	// failure before the client left (an in-band stream error on the committed
	// 200, or a translation failure): that counts exactly like the 200 twin.
	if status == StatusClientClosedRequest {
		return typ != ""
	}
	return typ != "" || status >= 400
}

// HasRateLimit reports whether this request hit a rate limit, as its final
// response, a retried attempt, or an in-band entry whose committed 200 kept
// the status line from the client. It counts an affected request once, not its
// attempts.
//
// A rate limit is the CLASS, not the status: providers commonly answer one with
// a 400 (`tier_limit_exceeded`, `resource_exhausted`), and a status-only test
// left those out of the rate-limit series while reading them as plain client
// faults. This is a different question from the health surface: on a non-429
// status the same request also fails (OutcomeIsError), while a bare 429 is not
// an error. RateLimited is broader scheduler metadata (queue waits and 503
// pacing) and intentionally does not define this observer metric.
func (r *Record) HasRateLimit() bool {
	if r.StatusCode == 429 || r.InBandStatus == 429 || IsRateLimitClass(r.ErrorType, r.ErrorCode) {
		return true
	}
	for _, attempt := range r.Attempts {
		if attempt.StatusCode == 429 || IsRateLimitClass(attempt.ErrorType, attempt.ErrorCode) {
			return true
		}
	}
	return false
}

// PreviewMaxBytes bounds stored content previews (prompt/response). Content
// previews exist only when capture_body_preview is enabled.
const PreviewMaxBytes = 120

// ErrorMessageMaxBytes bounds one client-facing error message: a provider
// message carried into an error frame or JSON error body. It is deliberately
// longer than a content preview so an upstream diagnosis stays usable, and
// still short of a whole body echoed into the record.
const ErrorMessageMaxBytes = 1024

// TruncatePreview is the single canonical preview truncation.
func TruncatePreview(s string) string {
	return truncateCapped(s, PreviewMaxBytes)
}

// TruncateError is the client-facing error message truncation: the same
// rune-boundary rule at the error bound.
func TruncateError(s string) string {
	return truncateCapped(s, ErrorMessageMaxBytes)
}

// truncateCapped caps s at limit, backing off to a rune boundary so the
// ellipsis never follows a split multi-byte UTF-8 sequence.
func truncateCapped(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return truncateUTF8(s, limit)
}

// HasErrorKey reports whether b contains a top-level-candidate "error" key,
// tolerating optional whitespace before the colon (`"error":` and `"error" :`).
// It is a cheap byte-scan GATE used to decide whether to run the full
// ParseErrorEnvelope decode - not a parse itself. Both the SSE streaming
// analyzer and the non-streaming body path share this single gate so the two
// in-band-error detectors can never drift apart. The authoritative decode
// (which only reads the top-level key, so a nested or string-literal "error"
// never false-positives) happens in ParseErrorEnvelope.
func HasErrorKey(b []byte) bool {
	// Keep normal error-free chunks on the vectorized negative path. A key
	// spelling of ASCII "error" can only hide a letter through a Unicode escape.
	if !bytes.Contains(b, []byte(`"error"`)) && !bytes.Contains(b, []byte(`\u`)) {
		return false
	}
	return JSONKey(b, "error") != nil
}

// ParseErrorEnvelope parses a provider error payload's top-level "error" key
// into (type, code, message), provider-agnostic across the common wire shapes:
//
//	{"error":{"message":"...","type":"...","code":"..."}}     OpenAI / gateways
//	{"type":"error","error":{"type":"overloaded_error",...}}   Anthropic
//	{"error":"message"}                                        plain-string
//
// The code may be a string (OpenAI) or a bare number (OpenRouter/LiteLLM);
// both are accepted. It returns ("", "", "") when the payload is decodable but
// carries a null/empty error value (a decoy key, not a failure) - that lets
// callers treat null envelopes as success while still catching real ones. For
// genuinely unparseable JSON it also returns ("", "", ""); callers that must
// still classify such bodies keep their own bounded raw-prefix fallback
// (proxy's parseErrorBody). Message is bounded via TruncatePreview.
//
// This is the SUCCESS-CAPABLE decoder: an empty answer means "not a failure I
// can prove", so every caller that inspects a 2xx body relies on it. A caller
// that already knows the response failed - a 4xx/5xx, or a re-send that
// answered one - must call ParseFailureBody instead, which additionally reads
// the reason members a non-OpenAI gateway uses.
func ParseErrorEnvelope(b []byte) (typ, code, msg string) {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 {
		return "", "", ""
	}
	var probe struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return "", "", ""
	}
	return parseErrorValue(probe.Error)
}

// failureReasonMembers is the ordered set of top-level members that carry a
// failure's human-readable reason when the body has no OpenAI "error" envelope.
// Ordered most-specific first, so a body carrying several picks the one that
// reads as the provider's own statement rather than a generic echo. It is the
// single vocabulary for non-envelope failure shapes; the proxy's failure path
// is the only consumer.
var failureReasonMembers = []string{"detail", "message", "msg", "reason", "error_description"}

// ParseFailureBody is the failure-only companion to ParseErrorEnvelope. It must
// be called only where the response is ALREADY known to have failed (a 4xx/5xx,
// or a re-send that answered one); it never decides success or failure.
//
// A provider behind a gateway does not always speak the OpenAI envelope. The
// observed shapes are:
//
//	{"detail":"model is not serving"}                  FastAPI
//	{"detail":[{"loc":[...],"msg":"field required"}]}  FastAPI validation
//	{"message":"model is not serving"}                 generic gateway
//	{"success":false,"errors":[{"code":1000,"message":"..."}]}  Cloudflare
//
// Without this fallback such a body classified as provider_error with an EMPTY
// message, so the dashboard showed a bare status with no reason at all (the
// exact symptom reported for a 503 that carried no OpenAI envelope).
//
// The OpenAI envelope always wins. When it yields nothing, the reason members
// are tried in failureReasonMembers order; a "detail"/"errors" member that is
// an array or object is searched for a nested string reason, so FastAPI's
// validation list and Cloudflare's errors array both read naturally. Every
// candidate string is bounded by RetainedErrorMsgMax, the same bound the
// envelope path uses, and a wrong-typed member (a number, an object with no
// string inside) is ignored rather than stringified, mirroring
// ParseErrorMembers' rule. The first reason found is returned with the
// provider_error type and, for the Cloudflare shape, its numeric code.
func ParseFailureBody(b []byte) (typ, code, msg string) {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 {
		return "", "", ""
	}
	if typ, code, msg = ParseErrorEnvelope(trimmed); typ != "" {
		return typ, code, msg
	}
	// Not an envelope (or a decoy one): read the failure's own reason members.
	// A top-level JSON string is the whole reason; otherwise only an object
	// document can carry named members.
	if trimmed[0] == '"' {
		if s := rawErrorString(trimmed); s != "" {
			return TypeProviderError, "", retainRecordText(s, RetainedErrorMsgMax)
		}
		return "", "", ""
	}
	if trimmed[0] != '{' {
		return "", "", ""
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return "", "", ""
	}
	// The Cloudflare shape names its reason inside an "errors" array; check it
	// alongside the flat members so a body carrying both prefers the flat one.
	for _, member := range failureReasonMembers {
		if s := failureReasonString(probe[member], 0); s != "" {
			return TypeProviderError, "", retainRecordText(s, RetainedErrorMsgMax)
		}
	}
	if s, c := failureReasonFromErrors(probe["errors"]); s != "" {
		return TypeProviderError, c, retainRecordText(s, RetainedErrorMsgMax)
	}
	return "", "", ""
}

// failureReasonMaxDepth bounds how deep failureReasonString will follow nested
// containers. Every real shape nests at most two levels (a validation list of
// objects, or an object wrapping a message); the bound keeps a hostile or
// accidental deeply-nested body from driving unbounded recursion.
const failureReasonMaxDepth = 4

// failureReasonString extracts a human-readable reason from one candidate
// member: a plain string, or the string(s) nested inside a validation-style
// array/object. It returns "" for a wrong-typed member (a number, a boolean, a
// null, an object carrying no string reason) so a decoy never becomes text.
func failureReasonString(raw json.RawMessage, depth int) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || depth > failureReasonMaxDepth {
		return ""
	}
	switch raw[0] {
	case '"':
		return rawErrorString(raw)
	case '[':
		// FastAPI's validation detail: prefer each item's own "msg".
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return ""
		}
		for _, item := range items {
			if s := failureReasonString(item, depth+1); s != "" {
				return s
			}
		}
		return ""
	case '{':
		// A nested object: read its own reason members before any other string.
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return ""
		}
		for _, member := range failureReasonMembers {
			if s := failureReasonString(obj[member], depth+1); s != "" {
				return s
			}
		}
		return ""
	default:
		return ""
	}
}

// failureReasonFromErrors reads the Cloudflare errors-array shape:
// {"success":false,"errors":[{"code":1000,"message":"..."}]}. The message is
// the reason; the numeric code is returned when present so the record keeps the
// gateway's own identifier. It accepts a single object too, since some gateways
// emit an object rather than a one-element array.
func failureReasonFromErrors(raw json.RawMessage) (msg, code string) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", ""
	}
	items := []json.RawMessage{raw}
	if raw[0] == '[' {
		if json.Unmarshal(raw, &items) != nil {
			return "", ""
		}
	}
	for _, item := range items {
		item = bytes.TrimSpace(item)
		if len(item) == 0 || item[0] != '{' {
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) != nil {
			continue
		}
		s := failureReasonString(obj["message"], 1)
		if s == "" {
			s = failureReasonString(obj["detail"], 1)
		}
		if s == "" {
			continue
		}
		return s, rawErrorCode(obj["code"])
	}
	return "", ""
}

// ParseResponseFailedEnvelope parses the provider error carried by a Responses
// API response.failed event. That event nests its failure at
// response.error ({"type":"response.failed","response":{...,"error":{...}}}),
// so the top-level ParseErrorEnvelope sees only a decoy. The nested object is
// decoded through the same parseErrorValue rules, and a top-level error wins
// when a gateway also mirrors it there.
func ParseResponseFailedEnvelope(b []byte) (typ, code, msg string) {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 {
		return "", "", ""
	}
	var probe struct {
		Error    json.RawMessage `json:"error"`
		Response struct {
			Error json.RawMessage `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return "", "", ""
	}
	if typ, code, msg = parseErrorValue(probe.Error); typ != "" {
		return typ, code, msg
	}
	return parseErrorValue(probe.Response.Error)
}

// rawErrorString returns a member's decoded string only when it is a JSON
// string. A non-string member is ignored so the valid siblings survive.
func rawErrorString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// ParseErrorValue applies the canonical envelope rules to an already-captured
// "error" value and supplies the provider_error classification when the source
// carried no type. Callers that hold the raw member on a typed wire struct use
// it instead of re-marshalling a probe object.
func ParseErrorValue(raw json.RawMessage) (typ, code, msg string) {
	typ, code, msg = ParseErrorComponents(raw)
	if typ == "" && (code != "" || msg != "") {
		typ = TypeProviderError
	}
	return typ, code, msg
}

// ParseErrorComponents applies the canonical envelope rules and returns the
// source's own type, which may be empty. A protocol encoder owns its catch-all
// spelling (OpenAI's api_error, Anthropic's mapping), so the classification
// fallback belongs to ParseErrorValue and the record, not to every wire.
func ParseErrorComponents(raw json.RawMessage) (typ, code, msg string) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", "", ""
	}
	switch raw[0] {
	case '"':
		typ, code, msg = ParseErrorMembers(nil, nil, raw)
	case '{':
		var e struct {
			Type    json.RawMessage `json:"type"`
			Code    json.RawMessage `json:"code"`
			Message json.RawMessage `json:"message"`
		}
		if err := json.Unmarshal(raw, &e); err != nil {
			return "", "", ""
		}
		typ, code, msg = ParseErrorMembers(e.Type, e.Code, e.Message)
	default:
		// A number/bool/array under "error" is not a failure we can classify.
		return "", "", ""
	}
	if typ == "" && code == "" && msg == "" {
		return "", "", "" // empty object/string: a decoy, not a failure
	}
	return typ, code, msg
}

// ParseErrorMembers decodes the three independent members of an error value.
// A wrong-typed member (a gateway that nests a detail object under message, a
// numeric type, a boolean code) is ignored so its valid siblings survive. Code
// accepts a JSON string or a bare number. The message is bounded by the same
// record-retention bound the finalized record uses, not the smaller preview
// bound: an operator must be able to read the provider's reason (a quota or
// tier message often explains itself) instead of a 120-byte stub.
func ParseErrorMembers(typeRaw, codeRaw, messageRaw json.RawMessage) (typ, code, msg string) {
	typ = rawErrorString(typeRaw)
	code = rawErrorCode(codeRaw)
	msg = retainRecordText(rawErrorString(messageRaw), RetainedErrorMsgMax)
	return typ, code, msg
}

// rawErrorCode accepts the two documented code spellings, a string or a bare
// number, and ignores every other JSON shape. Zero is a valid numeric code.
func rawErrorCode(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// parseErrorValue is the classification view every record path uses: the
// source components plus the provider_error fallback.
func parseErrorValue(raw json.RawMessage) (typ, code, msg string) {
	return ParseErrorValue(raw)
}

// nonRetryableQuotaClasses are provider error type/code strings that, when
// delivered with HTTP 429, denote a DURABLE account/billing condition - quota
// or credits exhausted, spend/hard limits, expired plans. The ordinary retry
// ladder never absorbs one: only quota_pause_mode governs their reaction (off
// surfaces them immediately; retry parks the provider behind a recovery
// gate whose re-sends are probe-paced, never budget-burned; manual installs
// an operator hold), the error-storm observation excludes them from storm
// evidence in every mode, and the retryable-in-band-error precedence denies
// them ahead of every operator extension. Transient rate-limit 429s keep
// their normal retry/backoff behavior. Exact match (after lowercasing)
// against the canonical envelope parser's type AND code fields, never
// message text: OpenAI insufficient_quota / *_limit_reached family, Kimi
// exceeded_current_quota_error, and Z.AI's numeric business codes (1113
// balance exhausted, 1309/1311/1314/1315 plan/package limits). The single
// owner: the proxy's 429 absorb path, storm observation and the in-band
// error precedence, and config's retryable_error_classes validation all
// consult this one vocabulary.
var nonRetryableQuotaClasses = map[string]bool{
	"insufficient_quota":                true,
	"insufficient_credits":              true,
	"credit_balance_exhausted":          true,
	"organization_spend_limit_exceeded": true,
	"project_spend_limit_exceeded":      true,
	"organization_usage_limit_exceeded": true,
	"billing_hard_limit_reached":        true,
	"billing_not_active":                true,
	"exceeded_current_quota_error":      true,
	"1113":                              true,
	"1309":                              true,
	"1311":                              true,
	"1314":                              true,
	"1315":                              true,
}

// NonRetryableQuotaClass returns the fixed vocabulary token for a structured
// error's durable quota/billing condition: the matched type first, else the
// matched code, lowercased - "" when neither matches. The returned token is
// a vocabulary entry by construction, so it is the safe protocol label for
// gate reasons and hold labels: never provider-controlled envelope text. The
// built-in vocabulary is authoritative and the operator's
// quota_error_classes extension adds to it (config validation rejects an
// extension that names a built-in spelling of another class).
func NonRetryableQuotaClass(typ, code string) string {
	typ, code = strings.ToLower(typ), strings.ToLower(code)
	if nonRetryableQuotaClasses[typ] {
		return typ
	}
	if nonRetryableQuotaClasses[code] {
		return code
	}
	ext := installedClassExtensions().Quota
	for _, v := range ext {
		if v == typ || v == code {
			return v
		}
	}
	return ""
}

// IsNonRetryableQuotaErr reports whether a structured error's type or code is
// a durable account/billing condition that a retry can never clear.
func IsNonRetryableQuotaErr(typ, code string) bool {
	return NonRetryableQuotaClass(typ, code) != ""
}

// TTFT returns the time to first token, or 0 if the response produced no
// tokens (e.g. a pure error or empty completion) or the request never sent an
// upstream attempt (a parked cursor resume). It is measured from the adopted
// upstream attempt's send start - the first attempt for a clean request, the
// successful attempt after retries - so every retry has its own TTFT and the
// value excludes proxy scheduler queueing, request parsing and retry backoff,
// while the upstream transport window from request handoff (dial, TLS,
// connection-pool wait, header wait) does count. Duration still reflects total
// wall time.
func (r *Record) TTFT() time.Duration {
	if r.FirstTokenAt.IsZero() || r.FinalAttemptAt.IsZero() {
		return 0
	}
	if !r.FirstTokenAt.After(r.FinalAttemptAt) {
		return 0
	}
	return r.FirstTokenAt.Sub(r.FinalAttemptAt)
}

// Recorder is the sink for per-request records. Implementations must be safe
// for concurrent use and must never block the proxy's hot path (the recorder
// is expected to do O(1) work; any durable storage drains asynchronously).
type Recorder interface {
	Record(*Record)
}

// Counters holds live, process-wide tallies exposed to the dashboard.
type Counters struct {
	InFlight int64 `json:"in_flight"`
	TotalReq int64 `json:"total_requests"`
	TotalErr int64 `json:"total_errors"`
}
