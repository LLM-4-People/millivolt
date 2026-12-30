package proxy

// Cursor agent.v1 bidirectional Run path.
//
// Cursor's chat RPC is full-duplex: the server answers on the same open HTTP/2
// stream while the client keeps writing (KV blob pulls, the request-context
// handshake, heartbeats). The generic doWithRetry path writes a fixed body and
// reads a response - that can't carry a bidi exchange. So cursor requests are
// routed here instead: we translate the OpenAI body into an AgentClientMessage,
// open a full-duplex h2 stream, and drive CursorRun, which writes the run request,
// answers the server's mid-stream callbacks, and emits OpenAI SSE.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"time"

	providerformat "github.com/LLM-4-People/millivolt/internal/format"
	"github.com/LLM-4-People/millivolt/internal/format/ir"
	"github.com/LLM-4-People/millivolt/internal/metrics"
	"github.com/LLM-4-People/millivolt/internal/scheduler"
	"github.com/LLM-4-People/millivolt/internal/sse"

	"github.com/LLM-4-People/millivolt/internal/logging"
	"golang.org/x/net/http2"
)

// cursorH2PingTimeout is HTTP/2 ping detection on the Cursor bidi transport
// (half-open parked streams). Not SSE keepalive (that's SSEKeepaliveInterval).
const cursorH2PingTimeout = 15 * time.Second

// cursorClientFor returns the shared full-duplex HTTP/2 client used for Cursor
// Run calls, building it on first use. It mirrors the main upstream client's
// pool/timeout tunables where they apply, but uses an x/net/http2.Transport so
// plaintext (h2c) upstreams and explicit full-duplex are supported (stdlib
// net/http can't do client h2c with a custom dialer, and cursor is always h2).
func (s *Server) cursorClientFor() *http.Client {
	s.cursorClientMu.Lock()
	defer s.cursorClientMu.Unlock()
	if s.cursorClient != nil {
		return s.cursorClient
	}
	// TLS is selected by URL scheme, never by the port. Distinct pools also
	// prevent an http:// connection from satisfying an https:// request to
	// the same authority. The TLS transport owns certificate/ALPN validation.
	// Dial and TLS-handshake bounds come from the same config owner as the
	// shared upstream client.
	cfg := s.cfg()
	dial := upstreamDialContext(cfg)
	// The configured band tops out at 64 MiB, so the uint32 wire field cannot
	// overflow. Both Cursor transports honor the same response-header cap as
	// the shared HTTP relay.
	headerListMax := uint32(cfg.UpstreamResponseHeaderMax)
	plain := &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			return dial(ctx, network, addr)
		},
		PingTimeout:       cursorH2PingTimeout,
		MaxHeaderListSize: headerListMax,
	}
	tlsTransport := &http2.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string, tlsCfg *tls.Config) (net.Conn, error) {
			if cfg.UpstreamTLSHandshakeTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, cfg.UpstreamTLSHandshakeTimeout)
				defer cancel()
			}
			raw, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			config := tlsCfg
			if config == nil {
				config = &tls.Config{}
			} else {
				config = config.Clone()
			}
			if config.ServerName == "" {
				if host, _, err := net.SplitHostPort(addr); err == nil {
					config.ServerName = host
				}
			}
			conn := tls.Client(raw, config)
			if err := conn.HandshakeContext(ctx); err != nil {
				raw.Close()
				return nil, err
			}
			return conn, nil
		},
		PingTimeout:       cursorH2PingTimeout,
		MaxHeaderListSize: headerListMax,
	}
	s.cursorClient = &http.Client{
		Transport:     &cursorSchemeTransport{plain: plain, tls: tlsTransport},
		CheckRedirect: preserveUpstreamRedirect,
	}
	return s.cursorClient
}

// resetCursorClient drops the lazily built Cursor transport so a reload's
// dial/TLS settings apply to the next Cursor request. In-flight requests keep
// the client they already captured.
func (s *Server) resetCursorClient() {
	s.cursorClientMu.Lock()
	defer s.cursorClientMu.Unlock()
	if s.cursorClient != nil {
		if tr, ok := s.cursorClient.Transport.(*cursorSchemeTransport); ok {
			tr.plain.CloseIdleConnections()
			tr.tls.CloseIdleConnections()
		}
		s.cursorClient = nil
	}
}

type cursorSchemeTransport struct{ plain, tls *http2.Transport }

func (t *cursorSchemeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Scheme {
	case "https":
		return t.tls.RoundTrip(r)
	case "http":
		return t.plain.RoundTrip(r)
	default:
		return nil, fmt.Errorf("unsupported upstream scheme %q", r.URL.Scheme)
	}
}

func (t *cursorSchemeTransport) CloseIdleConnections() {
	t.plain.CloseIdleConnections()
	t.tls.CloseIdleConnections()
}

// doCursorUntil runs client.Do on a Background-bound request so a parked
// run outlives this HTTP handler, but cancels that request if waitCtx
// (client cancel / X-Proxy-Timeout-Ms) fires before headers arrive.
func doCursorUntil(client *http.Client, req *http.Request, waitCtx context.Context, cancel context.CancelFunc) (*http.Response, error) {
	if waitCtx == nil {
		return client.Do(req)
	}
	type out struct {
		resp *http.Response
		err  error
	}
	ch := make(chan out, 1)
	go func() {
		resp, err := client.Do(req)
		ch <- out{resp, err}
	}()
	select {
	case r := <-ch:
		return r.resp, r.err
	case <-waitCtx.Done():
		// Prefer a result that already landed (Go select is uniform-random
		// when both cases are ready). Only then cancel the in-flight Do.
		select {
		case r := <-ch:
			return r.resp, r.err
		default:
		}
		cancel()
		r := <-ch
		if r.resp != nil {
			r.resp.Body.Close()
		}
		if r.err != nil {
			return nil, r.err
		}
		return nil, waitCtx.Err()
	}
}

// cursorWaitCtx bounds one bidi send's header wait with the tighter of
// upstream_timeout and the per-request X-Proxy-Timeout-Ms (0 = that source is
// unbounded), without putting a deadline on the Background-bound parked run.
// Like doWithRetry, the deadline anchors at the send: the WaitSend gate above
// it (operator hold, group serialization) runs on the base request context
// and never burns the budget.
func (s *Server) cursorWaitCtx(ctx context.Context, reqTimeout time.Duration) (context.Context, context.CancelFunc) {
	if s == nil || ctx == nil {
		return ctx, func() {}
	}
	d := s.cfg().UpstreamTimeout
	if reqTimeout > 0 && (d <= 0 || reqTimeout < d) {
		d = reqTimeout
	}
	if d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// cursorSendFailure classifies a failed bidi send for both cursor send paths
// (the initial Run and the quality re-ask): paced reports whether the
// provider+key group should FailSend, msg is the public error text. A FIRED
// per-send budget (waitErr == context.DeadlineExceeded - the wait context's
// own deadline, read before its cancel func runs) mirrors the generic path's
// attemptCtx rule: never paced (the client's own deadline is not an upstream
// health signal) and surfaced as the canonical "context deadline exceeded" -
// whether the Do died with waitCtx.Err() itself (the doCursorUntil race
// window, where the raw error is a retryable-class net timeout) or with the
// "context canceled" its cancel produced (the common shape). Any other error
// keeps the transport classification.
func cursorSendFailure(err, waitErr error) (paced bool, msg string) {
	if waitErr == context.DeadlineExceeded {
		return false, "context deadline exceeded"
	}
	return isRetryableTransportErr(err), transportErrText(err)
}

// serveCursorBidi runs one turn of a resumable Cursor Run and streams OpenAI
// SSE to w. Cursor's Run stream pauses on a tool call waiting for the result on
// the SAME stream; to mimic Cursor's agent loop (and avoid a fresh handshake
// per tool turn), the proxy parks that stream and resumes it when the client
// returns the tool result on a later request. Correlation is by tool_call_id
// (the only exact, client-agnostic signal). A request whose tool results match
// no parked run cold-starts a fresh Run with the full history the client sent.
// logCursorRequestShape logs the request's message SHAPE only (roles, content
// lengths, tool_call ids). Oversized messages get a 4-byte sha256 prefix for
// correlation - never content bytes (message content must not reach logs).
func (s *Server) logCursorRequestShape(r *http.Request, body []byte, rec *metrics.Record) {
	var in struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &in) != nil {
		return
	}
	parts := make([]string, 0, len(in.Messages))
	for _, m := range in.Messages {
		p := fmt.Sprintf("%s(%d,%s)", m.Role, len(m.Content), shortID(m.ToolCallID))
		if len(m.Content) > 8192 {
			sum := sha256.Sum256(m.Content)
			p += fmt.Sprintf("«%x»", sum[:4])
		}
		parts = append(parts, p)
	}
	logging.Printf(rec.ID, "cursor-shape session=%s n=%d msgs=%s", shortID(r.Header.Get("X-Session-Id")), len(in.Messages), strings.Join(parts, " "))
}

// shortID renders a tool_call/session id as an 8-char suffix prefix (used in
// shape logs only).
func shortID(id string) string {
	const n = 8
	if len(id) <= n {
		return id
	}
	return "…" + id[len(id)-n:]
}

func (s *Server) serveCursorBidi(ctx context.Context, w http.ResponseWriter, r *http.Request, t *target, key, rawModel string, body []byte, stream bool, rec *metrics.Record, groupKey string, hooks scheduler.WaiterHooks) {
	// Shape logging is debug-session-only (beginDebugTap set rec.Debug on
	// the same request): it fires per request, so an ungated log would
	// scale log volume with traffic.
	if rec.Debug {
		s.logCursorRequestShape(r, body, rec)
	}
	requestBody := body
	rr := cursorTurnRender{
		estimate:     func() int64 { return estimateInputTokens(requestBody) },
		includeUsage: requestIncludesUsage(body),
		model:        rec.Model,
		scope:        s.cursorScopeFor(t, key, rawModel, rec.Client),
	}
	// Does this request carry tool results that match a parked run? If so,
	// resume that stream instead of opening a new one.
	toolResults := extractToolResults(body)
	if ids := toolResultIDs(toolResults); len(ids) > 0 {
		if run, tail := s.cursorRuns.findByToolTail(rr.scope, ids); run != nil {
			if run.Closed() {
				// The parked stream died upstream while waiting (reset/EOF): the
				// run is a zombie and its body pipe is closed - resume would
				// fail with "io: read/write on closed pipe". Treat it like an
				// expired park: cold-start a fresh Run; the history carries
				// everything, and a void outcome is flagged (empty_turn).
				s.cursorRuns.drop(run)
				run.Close()
				logging.Printf(rec.ID, "cursor-run: COLD-START (parked stream died: %s…)", shortID(ids[len(ids)-1]))
			} else {
				// Only the trailing results are this turn's answers; older ids in the
				// cumulative history were consumed turns ago.
				matched := make(map[string]bool, len(tail))
				for _, id := range tail {
					matched[id] = true
				}
				current := toolResults
				if len(tail) != len(ids) {
					current = nil
					for _, tr := range toolResults {
						if matched[tr.toolCallID] {
							current = append(current, tr)
						}
					}
				}
				logging.Printf(rec.ID, "cursor-run: RESUME ids=%d of %d", len(current), len(ids))
				// Resumed turns never open an upstream request, so StatusCode is
				// never set by the fresh-run path below. With status 0 the dashboard
				// keeps rendering the row as an in-flight "streaming" row forever.
				rec.StatusCode = http.StatusOK
				// A user message typed mid-turn arrives bundled after the tool
				// results; steer it into the running turn (else it would be dropped).
				s.driveParkedRun(ctx, w, run, current, providerformat.CursorTrailingUserText(body), stream, rec, rr)
				return
			}
		} else {
			logging.Printf(rec.ID, "cursor-run: COLD-START (trailing id not parked: %s…)", shortID(ids[len(ids)-1]))
		}
		// No live parked run owns these ids - fall through to a fresh Run (the
		// history the client sent already carries the tool call + result).
	}

	// Fresh run: translate the request (structured history blobs incl. any tool
	// call/result turns), open the bidi stream, and drive the turn. Every fresh
	// run mints a NEW conversation_id: a stable id only pairs with the server's
	// own checkpointed state (which a stateless replay doesn't carry) - reusing
	// the client's session id across cold starts left server-side tool state
	// dangling (the no-bridge doc combination; see the null-.map crash class).
	// History travels content-addressed, so recall never depends on the id.
	clientMessage, blobs, resumeRequest, err := providerformat.TranslateCursorRunRequestWithConversation(body, "")
	if err != nil {
		writeClientError(w, rec, ir.Chat, typeInvalidRequestError, err.Error(), http.StatusBadRequest)
		return
	}

	resp, pw, upstreamCancel, err := s.openCursorHTTP(ctx, t, key, clientMessage, groupKey, hooks, false)
	if err != nil {
		// Client cancel vs genuine transport failure - same classification as
		// the doWithRetry error path: the client's own cancellation is 499 +
		// client-disconnected, never an upstream error. (The base request ctx
		// is what distinguishes a client cancel from a fired per-send budget:
		// the wait deadline cancels only the upstream request. rec.StatusCode
		// is still 0 here - openCursorHTTP failed - so markClientGone's
		// status guard stamps exactly the 499.)
		if r.Context().Err() == context.Canceled {
			markClientGone(rec)
			return
		}
		s.writeTransportFailure(w, rec, ir.Chat, err)
		return
	}

	rec.StatusCode = resp.StatusCode
	// captureUpstreamHeaders is the single owner of upstream header capture:
	// the cursor path records the same metadata set as the generic relay
	// (redacted audit headers, request-id aliases, server, processing time,
	// echoed model, rate-limit state).
	captureUpstreamHeaders(resp, rec, t.authHeader)
	switch {
	case resp.StatusCode == http.StatusOK:
		// Connect streaming is HTTP 200 + envelopes.
	case isNonCompletionStatus(resp.StatusCode):
		// 202/204/205 acknowledges the request without a bidi Run body. Relay
		// the status and its body through the same owner as the generic relay;
		// synthesizing SSE under it would invent a completion the provider
		// never sent.
		s.relayNonCompletionStatus(ctx, w, resp, rec, ir.Chat)
		upstreamCancel()
		pw.Close()
		resp.Body.Close()
		return
	case resp.StatusCode >= 400:
		// A 4xx/5xx means the Run never started - do not drive it as a live
		// bidi body.
		s.captureErrorFromResponse(r.Context(), resp, rec)
		upstreamCancel() // tears down the h2 stream - the transport closes the REAL body (the cursor path never reaches ServeHTTP's body defer)
		pw.Close()
		// resp.Body here is captureErrorFromResponse's NopCloser re-wrap, so
		// this Close is a no-op, kept only so a future Close-propagating wrap
		// cannot leak the stream.
		resp.Body.Close()
		typ, msg := upstreamErrorFields(rec, resp.StatusCode)
		writeClientError(w, rec, ir.Chat, typ, msg, resp.StatusCode)
		return
	default:
		// 304 and every other non-200 status cannot carry a Run. Fail closed
		// through the transport sink instead of delivering an empty success
		// whose body net/http would discard.
		upstreamCancel()
		pw.Close()
		resp.Body.Close()
		rec.StatusCode = http.StatusBadGateway
		s.writeTransportFailure(w, rec, ir.Chat, fmt.Errorf("cursor run returned HTTP %d", resp.StatusCode))
		return
	}
	// Build and start the resumable run over the live stream
	// (startCursorRun owns the cleanup closure and heartbeat cadence).
	run := s.startCursorRun(pw, resp.Body, blobs, upstreamCancel)

	// The one-shot re-ask: when the resume-action turn voids (nothing visible), the
	// turn driver may transparently re-drive the SAME request as a fresh user
	// turn (user_message_action) on a NEW upstream run - nothing visible was
	// emitted for the void turn, so the client just sees the re-ask's answer
	// on the same stream. Gated by quality_retries (0 disables) and by the
	// request really being a continuation (a plain fresh turn has nothing to
	// re-ask; its own emptiness is already surfaced).
	var reask func() (*providerformat.CursorRun, error)
	if s.cfg().QualityRetries > 0 && resumeRequest {
		called := false
		reask = func() (*providerformat.CursorRun, error) {
			if called {
				return nil, nil
			}
			called = true
			s.finishStormResponse(ctx, true)
			return s.openCursorRun(ctx, r, t, key, body, true, rec, groupKey, hooks)
		}
	}
	s.driveRun(ctx, w, run, stream, rec, rr, resumeRequest, reask)
}

// openCursorHTTP owns every fresh native send, including a quality re-ask.
// Only an HTTP/transport rejection before Run starts may consume the request's
// extra storm budget. Successful headers transfer the pipe/background context
// to CursorRun; parked resumes never call this helper or replay a handshake.
func (s *Server) openCursorHTTP(ctx context.Context, t *target, key string, clientMessage []byte, groupKey string, hooks scheduler.WaiterHooks, firstSendIsRetry bool) (*http.Response, *io.PipeWriter, context.CancelFunc, error) {
	own, failed := false, false
	// ordinary and retried are the shared retry verdict the generic ladder
	// keeps: the transient budget (max_retries) bounds the loop, and whether
	// anything was absorbed decides whether the group returns to one probe or
	// full concurrency. Without both, this driver retried past the configured
	// budget and always restored full concurrency after a retry.
	ordinary := 0
	retried := false
	defer func() { s.cursorEndSend(groupKey, own, failed, retried) }()
	// permit and attemptStart are declared outside the loop so the admission
	// call can assign them (and own) with a plain = : a := would shadow the
	// outer own inside the loop body and silently drop the Trip-claimed send
	// token between attempts.
	var (
		permit       *scheduler.StormPermit
		attemptStart time.Time
	)
	for attempt := 0; ; attempt++ {
		var err error
		own, permit, attemptStart, err = s.admitSendAttempt(ctx, groupKey, hooks, firstSendIsRetry, attempt, own)
		if err != nil {
			return nil, nil, nil, err
		}
		state := stormState(ctx)
		if state != nil {
			// Every attempt stamps its own send start so TTFT is always
			// measured from the upstream send, never from Start.
			state.rec.FinalAttemptAt = attemptStart
		}
		// Each attempt has its own duplex body and cancellation. Closing both
		// pipe ends also releases a priming writer when no transport consumed it.
		// The attempt's httptrace decomposition rides the same request context
		// (x/net/http2 reads it from req.Context()), so an abandoned attempt's
		// trace dies with it - see upstreamTiming in relay_upstream.go, the shared owner.
		timing := upstreamTiming{start: attemptStart}
		pr, pw := io.Pipe()
		baseCtx := withUpstreamPrivatePolicy(context.Background(), t.allowPrivate)
		upstreamCtx, cancel := context.WithCancel(httptrace.WithClientTrace(baseCtx, timing.trace(t.tlsPossible())))
		upstreamCancel := func() { cancel(); pr.Close(); pw.Close() }
		runTarget, err := cursorRunURL(t)
		if err != nil {
			permit.Cancel()
			upstreamCancel()
			return nil, nil, nil, err
		}
		req, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, runTarget.String(), pr)
		if err != nil {
			permit.Cancel()
			upstreamCancel()
			return nil, nil, nil, err
		}
		// NewRequest re-parses its URL string, where a literal "#" in the
		// query would become a fragment; keep the structurally built URL.
		req.URL = runTarget
		s.setCursorHeaders(req, t, key)
		initialFrame := providerformat.AppendConnectEnvelope(nil, clientMessage)
		go func() { _, _ = pw.Write(initialFrame) }()
		wait, cancelWait := s.cursorWaitCtx(ctx, t.timeout)
		resp, err := doCursorUntil(s.cursorClientFor(), req, wait, upstreamCancel)
		// Capture a fired budget before cleanup masks it with cancellation.
		waitErr := wait.Err()
		cancelWait()
		if err != nil {
			upstreamCancel()
			if resp != nil {
				resp.Body.Close()
			}
			if ctx.Err() != nil || waitErr != nil {
				permit.Cancel()
				if waitErr != nil {
					return nil, nil, nil, waitErr
				}
				return nil, nil, nil, ctx.Err()
			}
			retryable, msg := cursorSendFailure(err, waitErr)
			active := s.observeStormTransport(ctx, permit, retryable)
			if !retryable || ordinary >= s.cfg().MaxRetries && !s.allowStormRetry(ctx, active) {
				failed = retryable
				return nil, nil, nil, err
			}
			own = s.absorbTransportRetry(state.rec, groupKey, msg, own)
			ordinary++
			retried = true
			continue
		}
		// Quota-envelope classification precedes storm observation. Keep the
		// established bounded peek and re-wrap for the final error renderer.
		// Arm the shared idle guard at receipt, exactly like the generic relay:
		// the peek, the absorbed-attempt drain and the adopted run all read this
		// body, and a tarpit past the headers must not pin the send forever.
		resp.Body = s.wrapUpstreamBody(resp.Body, upstreamCancel)
		stopRead := context.AfterFunc(ctx, upstreamCancel)
		retryable, class, peekErr := s.cursorOutcome(ctx, resp)
		active := s.observeStormHTTP(ctx, permit, resp, retryable)
		if !retryable || ordinary >= s.cfg().MaxRetries && !s.allowStormRetry(ctx, active) {
			stopRead()
			if peekErr != nil {
				// The bounded peek failed mid-body (the whole-document
				// bound, the idle guard, or a reset): the captured prefix is
				// still what the caller re-serves, but the record must name
				// the read failure like every other body-read failure on this
				// transport. Only the surfaced attempt marks: an absorbed
				// read failure is retry mechanics.
				markStreamErr(ctx, state.rec, peekErr)
			}
			failed = retryable
			// This response reaches the caller (the client or the re-ask's
			// run): adopt this attempt's transport timing. Like the
			// FinalAttemptAt stamp above, the record ends up describing the
			// last attempt whose response was adopted - a later re-ask
			// overwrites, an absorbed attempt never reaches here.
			timing.adopt(state.rec)
			return resp, pw, upstreamCancel, nil
		}
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBodyBytes))
		resp.Body.Close()
		stopRead()
		upstreamCancel()
		retryAfter := s.absorbHTTPRetry(state.rec, resp, errBody, t.authHeader, class)
		state.rec.RetryAfterMs = int(retryAfter.Milliseconds())
		// The canonical class, not the status, decides the rate-limit flag, so
		// a limit announced by a code on a non-429 status counts here too. 503
		// keeps its documented scheduler-pacing meaning.
		if class.IsRateLimit() || resp.StatusCode == http.StatusServiceUnavailable {
			state.rec.RateLimited = true
		}
		s.publishUpdate(state.rec)
		own = s.scheduler.Trip(groupKey, s.scheduler.BackoffFor(groupKey, retryAfter)) || own
		ordinary++
		retried = true
	}
}

// cursorRunURL builds the Connect run URL through the shared target owner, so
// a base URL with a trailing slash, an X-Proxy-Path override and an
// X-Proxy-Query override join and validate exactly like a relayed request.
// Cursor differs from the generic builder only in the wire: a POST whose
// enveloped duplex body is framed here, and headers from setCursorHeaders
// rather than client forwarding.
func cursorRunURL(t *target) (*url.URL, error) {
	path := upstreamPath(t.path, providerformat.CursorConnectPath())
	return upstreamURL(t.baseURL, path, t.query, "")
}

// cursorEndSend releases the send token through the shared verdict. A
// retryable failure trips the provider+key group; a success or 4xx/quota/cancel
// does not, and a request that absorbed anything leaves the group at one probe
// instead of restoring full concurrency.
func (s *Server) cursorEndSend(groupKey string, own, failed, retried bool) {
	if failed {
		s.scheduler.FailSend(groupKey, own)
		return
	}
	if own {
		s.scheduler.EndSend(groupKey, retried)
	}
}

// cursorOutcome classifies this Cursor HTTP response through the SAME canonical
// classifier the generic relay uses, and re-wraps the body it consumed. Quota
// conditions and non-retryable 4xx do not trip the group; a rate limit carried
// by a non-429 status (a gateway answering `tier_limit_exceeded` with 400) is
// retried exactly as it is on the generic wire, which a status-only test got
// wrong. This transport's overflow policy is applied here: an oversized body is
// closed and re-wrapped as only the captured prefix (the cursor path
// synthesizes its own envelope for the final error renderer), keeping normal
// retry semantics. A read failure returns the captured prefix together with the
// error, so the caller can mark the record like every other body-read failure.
// The quota pause never triggers from here: cursor is not an
// OpenAI-wire target, so a durable cursor 429 keeps its surface-immediately
// behavior - it is simply not retried.
func (s *Server) cursorOutcome(ctx context.Context, resp *http.Response) (retryable bool, class metrics.ErrorClass, readErr error) {
	if resp.StatusCode < 400 {
		return false, metrics.ClassNone, nil
	}
	peeked, typ, code, leftOpen, readErr := s.peekErrorEnvelope(ctx, resp)
	if leftOpen {
		resp.Body.Close()
	}
	resp.Body = io.NopCloser(bytes.NewReader(peeked))
	class = metrics.Classify(metrics.ErrorFacts{Status: resp.StatusCode, Type: typ, Code: code})
	return class.Retryable(), class, readErr
}

// openCursorRun opens a fresh agent.v1 Run stream for the given request body.
// forceUser selects the re-ask translation (fresh user turn). Only HTTP 200 is
// a Run; every other status is a failed re-ask, and an error is returned to the
// caller (never written to the client) so it falls back to surfacing the void.
// When the response is adopted (a live Run will be driven on it),
// captureUpstreamHeaders re-captures the record's upstream header metadata from
// it - the cursor twin of the generic quality loops, which re-capture at every
// adoption so the record describes the attempt whose body the client actually
// received.
func (s *Server) openCursorRun(ctx context.Context, r *http.Request, t *target, key string, body []byte, forceUser bool, rec *metrics.Record, groupKey string, hooks scheduler.WaiterHooks) (*providerformat.CursorRun, error) {
	var (
		clientMessage []byte
		blobs         *providerformat.KVBlobStore
		err           error
	)
	if forceUser {
		clientMessage, blobs, err = providerformat.TranslateCursorRunRequestFreshUser(body)
	} else {
		clientMessage, blobs, _, err = providerformat.TranslateCursorRunRequestWithConversation(body, "")
	}
	if err != nil {
		return nil, err
	}

	// Re-ask is a new send after the voided run already EndSend'd.
	resp, pw, upstreamCancel, err := s.openCursorHTTP(ctx, t, key, clientMessage, groupKey, hooks, true)
	if err != nil {
		return nil, err
	}
	// A Connect Run is exactly HTTP 200 plus envelopes. A 202/204/205/304 (or
	// any other adopted status) carries no Run body: driving its acknowledgement
	// as a live stream would surface a read error as the re-ask's answer.
	// Return an error so the caller restores the voided attempt instead.
	if resp.StatusCode != http.StatusOK {
		detail := fmt.Sprintf("cursor run: HTTP %d", resp.StatusCode)
		upstreamCancel()
		pw.Close()
		resp.Body.Close()
		return nil, fmt.Errorf("%s", detail)
	}
	// The re-ask's response is the one the client receives, so its capture
	// replaces the voided run's on the record: request id, server, response
	// headers and the transport's gzip fact unconditionally, while the
	// echoed model, processing time and rate-limit state follow
	// captureUpstreamHeaders' fill-if-present rule (the same semantics as
	// every generic call site) - a value the response does not carry leaves
	// the previous attempt's in place. Without this re-capture a recovered
	// void kept the VOID run's response metadata.
	captureUpstreamHeaders(resp, rec, t.authHeader)
	return s.startCursorRun(pw, resp.Body, blobs, upstreamCancel), nil
}

// setCursorIdentity applies the agent.v1 auth + protocol headers shared by
// the bidi Run path and the unary GetUsableModels path. The identity headers
// (client version/type, ghost mode, request id) are the provider's
// CONFIGURED upstream headers (providers.<label>.headers - the same map the
// generic paths apply); the resolved request-overrides merge for this
// request wins over that map, but the Connect protocol version and the h2
// trailers declaration below are protocol constants that stay code-owned
// and cannot be overridden, and the credential stamped last keeps its owner
// (applyOverrideHeaders additionally skips the auth-header names as its
// runtime safety belt). The models-fetch target never carries a resolved
// override (its ServeHTTP branch returns before the resolution point), so
// discovery keeps its own header contract.
func (s *Server) setCursorIdentity(req *http.Request, t *target, key string) {
	s.applyProviderHeaders(req, t.provider)
	applyOverrideHeaders(req.Header, t.override, t.authHeader)
	stripTransportModeHeaders(req.Header)
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Te", "trailers")
	setResolvedAuth(req.Header, t, key)
}

// setCursorHeaders applies the agent.v1 passthrough headers to a cursor Run
// request. The enveloped connect+proto content type is protocol (never
// configurable) and is stamped AFTER the configured map so no configured
// value can corrupt the Connect framing.
func (s *Server) setCursorHeaders(req *http.Request, t *target, key string) {
	s.setCursorIdentity(req, t, key)
	req.Header.Set("Content-Type", "application/connect+proto")
}

// cursorCountWriter counts every body byte the cursor surface writes into the
// record's ResponseBytes. The bridge SYNTHESIZES the client's whole response
// (the upstream is an enveloped Connect exchange, never a relayed body), so
// unlike the generic relay's per-site accumulation there is no upstream body
// to measure: the bytes the client received are exactly the bytes this
// surface writes. Wrapping w at the two drive entries covers both the
// streamed emitters (deltas, finish, usage, [DONE], in-band errors) and the
// single-JSON completion; header/status writes are not body bytes and are
// not counted. A helper that already books accepted bytes (writeCounted, used
// by the finishRunTurn in-band error sink) reaches the wrapped writer through
// UncountedWriter, so the frame keeps exactly one counter. Flush and Unwrap
// keep the pacer reachable through the wrap (pacerOf and the flusher
// assertions walk them).
type cursorCountWriter struct {
	http.ResponseWriter
	rec *metrics.Record
}

func (c cursorCountWriter) Write(p []byte) (int, error) {
	return writeCounted(c.ResponseWriter, c.rec, p)
}

// UncountedWriter hands a counting helper the wrapped writer instead of this
// counter. writeCounted is the single owner of accepted-byte accounting for a
// frame it emits; without the unwrap, a composed call (finishRunTurn's
// TurnErrored branch) would book the same bytes here and in the helper.
func (c cursorCountWriter) UncountedWriter() io.Writer { return c.ResponseWriter }

func (c cursorCountWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c cursorCountWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// driveRun drives a fresh run's first turn and renders the outcome as OpenAI
// SSE (stream=true) or a single JSON completion (stream=false). On a tool call
// it parks the run for a later request to resume. resumeRequest marks a
// continuation (empty resume_action) turn, eligible for void detection; reask
// (optional) opens a fresh-user re-ask run when that turn voids.
func (s *Server) driveRun(ctx context.Context, w http.ResponseWriter, run *providerformat.CursorRun, stream bool, rec *metrics.Record, rr cursorTurnRender, resumeRequest bool, reask func() (*providerformat.CursorRun, error)) {
	w = cursorCountWriter{ResponseWriter: w, rec: rec}
	id := "cursor-" + providerformat.UUID4()
	if stream {
		s.serveRunStream(ctx, w, run, id, rec, rr, resumeRequest, reask)
		return
	}
	s.serveRunJSON(ctx, w, run, id, rec, rr, resumeRequest, reask)
}

// driveParkedRun resumes a parked run with the tool results from this request.
func (s *Server) driveParkedRun(ctx context.Context, w http.ResponseWriter, run *providerformat.CursorRun, results []cursorToolResult, steerText string, stream bool, rec *metrics.Record, rr cursorTurnRender) {
	w = cursorCountWriter{ResponseWriter: w, rec: rec}
	id := "cursor-" + providerformat.UUID4()
	if stream {
		s.serveResumeStream(ctx, w, run, results, steerText, id, rec, rr)
		return
	}
	s.serveResumeJSON(ctx, w, run, results, steerText, id, rec, rr)
}

// cursorTrackDelta records timing + answer timestamps for one emitted delta:
// first/last token (any kind), plus first/last ANSWER token (a content delta
// - reasoning chunks never count as the answer). Without these the dashboard
// renders the first-answer cell as "now".
func cursorTrackDelta(rec *metrics.Record, delta map[string]any) {
	now := time.Now()
	if rec.FirstTokenAt.IsZero() {
		rec.FirstTokenAt = now
	}
	rec.LastTokenAt = now
	if c, ok := delta["content"].(string); ok && c != "" {
		if rec.FirstAnswerAt.IsZero() {
			rec.FirstAnswerAt = now
		}
		// Content presence flags the tool-call-only detection (sync'd across
		// finalize paths): a mixed text+tool-call turn keeps its answer tokens.
		rec.HadAnswerContent = true
	}
}

// resetTurnMetrics clears the per-turn timing and usage window so the next
// driven turn - or a fresh analyzer pass over a translated stream - reports
// its own responsiveness and counts instead of accumulating the turn that
// was just absorbed or reset. The void re-ask site is load-bearing and
// pinned (a first turn's stamps must survive into the re-ask's window); the
// fresh-stream and translated-stream prologue sites are defensive - both
// run on records that cannot yet carry turn data - and are deliberately
// unpinned for that reason.
func resetTurnMetrics(rec *metrics.Record) {
	rec.FirstTokenAt = time.Time{}
	rec.LastTokenAt = time.Time{}
	rec.Usage = metrics.Usage{}
}

// openCursorStream runs the cursor streaming prologue: SSE headers, the
// chunk emitter, the opening role delta, and the per-turn timing/usage
// reset. The opening role chunk already hitting a dead socket marks the
// disconnect immediately - a turn that ends with zero delta events (an empty
// upstream turn) would otherwise never reach the emit-failure path and would
// record a clean outcome. Shared by serveRunStream and serveResumeStream,
// whose prologues were identical.
func openCursorStream(w http.ResponseWriter, rec *metrics.Record, id, model string) func(map[string]any, any) error {
	flusher, _ := w.(http.Flusher)
	writeSSEHeaders(w, rec.StatusCode)
	emit := sseEmitter(w, id, model, flusher)
	if err := emit(map[string]any{"role": "assistant", "content": ""}, nil); err != nil {
		rec.ClientDisconnected = true
	}
	resetTurnMetrics(rec)
	return emit
}

// reaskAfterVoid tears down a voided resume-action run and re-opens a fresh
// one, absorbing the void into the record. It returns the new run with the
// per-turn metrics already reset for its turn, or nil when the re-ask opener
// failed; the caller owns its surface's divergent re-drive tail. On failure
// the record must keep describing the voided attempt - the void, not the
// failed re-ask, is the response the caller surfaces - so the re-ask's
// FinalAttemptAt admission stamp and the transport timing openCursorHTTP
// adopted from its returned response roll back to their pre-re-ask values;
// a successful re-ask re-stamps both with its own, like the generic quality
// loops' adopted attempt. The rollback governs the finalized record, not
// the pending views: while the re-ask is in flight its own send can publish
// updates (absorbTransportRetry's live retry publish and the retryable-HTTP
// publish in openCursorHTTP's send loop, plus the storm admission-wait
// publishes), so a transient pending view can briefly carry the in-flight
// re-ask's admission stamp. Durable state is unaffected: finalization (the
// ServeHTTP defer) runs only after this restore.
func (s *Server) reaskAfterVoid(run *providerformat.CursorRun, rec *metrics.Record, reask func() (*providerformat.CursorRun, error)) *providerformat.CursorRun {
	s.cursorRuns.drop(run)
	run.Close()
	s.absorbCursorVoid(rec)
	prevAttemptAt := rec.FinalAttemptAt
	prevConnect, prevTLS, prevTTFB, prevReused := rec.UpstreamConnectMs, rec.UpstreamTLSMs, rec.UpstreamTTFBMs, rec.UpstreamConnReused
	next, err := reask()
	if err != nil || next == nil {
		rec.FinalAttemptAt = prevAttemptAt
		rec.UpstreamConnectMs, rec.UpstreamTLSMs, rec.UpstreamTTFBMs = prevConnect, prevTLS, prevTTFB
		rec.UpstreamConnReused = prevReused
		return nil
	}
	resetTurnMetrics(rec)
	return next
}

// serveRunStream drives a fresh run's turn, writing OpenAI SSE. When a
// resume-action turn voids (nothing visible was emitted) and a re-ask opener is available,
// the void is absorbed as one transparent re-ask: a NEW run opens with the
// same request re-translated as a fresh user turn, and its answer continues on
// the SAME client stream (the void turn emitted nothing the client could see,
// and no [DONE] separates the two attempts). A void that cannot be re-asked
// (no opener, opener failure, or this WAS the re-ask) surfaces as in-band
// empty_turn.
func (s *Server) serveRunStream(ctx context.Context, w http.ResponseWriter, run *providerformat.CursorRun, id string, rec *metrics.Record, rr cursorTurnRender, resumeRequest bool, reask func() (*providerformat.CursorRun, error)) {
	emit := openCursorStream(w, rec, id, rr.model)

	emitDeltas := func(delta map[string]any) error {
		cursorTrackDelta(rec, delta)
		return emit(delta, nil)
	}
	result := run.RunTurn(ctx, emitDeltas)
	if cursorVoidTurn(resumeRequest, result) && reask != nil {
		// Absorb the void: close the voided run and re-drive as a fresh user
		// turn on a new run. The re-ask turn remains void-eligible (a fresh
		// turn that ALSO produced nothing is the same failure surface).
		if next := s.reaskAfterVoid(run, rec, reask); next != nil {
			result = next.RunTurn(ctx, emitDeltas)
			s.finishRunTurn(w, next, result, emit, rec, id, rr, true) // re-ask turn: void surfaces
			return
		}
		// Re-ask unavailable (opener failed): surface the void below.
	}
	s.finishRunTurn(w, run, result, emit, rec, id, rr, resumeRequest)
}

// serveResumeStream resumes a parked run with tool results, writing OpenAI SSE.
func (s *Server) serveResumeStream(ctx context.Context, w http.ResponseWriter, run *providerformat.CursorRun, results []cursorToolResult, steerText string, id string, rec *metrics.Record, rr cursorTurnRender) {
	emit := openCursorStream(w, rec, id, rr.model)

	result := run.ResumeTurn(ctx, cursorToolResultMap(results), steerText, func(delta map[string]any) error {
		cursorTrackDelta(rec, delta)
		return emit(delta, nil)
	})
	s.finishRunTurn(w, run, result, emit, rec, id, rr, false)
}

// cursorTurnRender carries per-request rendering decisions threaded through the
// turn drivers: the input-token estimate fallback, whether the client requested
// OpenAI usage chunks, and the model id to stamp on chunks.
type cursorTurnRender struct {
	scope cursorScope
	// estimate lazily derives the input-token fallback from the request
	// payload. It is only consulted when the turn ends without Cursor's exact
	// prompt count (park or error), so decoding the whole history eagerly on
	// every turn was wasted work.
	estimate     func() int64
	includeUsage bool
	model        string
}

// estimatedInput returns the lazy fallback, or zero when a caller built the
// render without one (the usage policy then keeps the upstream count).
func (rr cursorTurnRender) estimatedInput() int64 {
	if rr.estimate == nil {
		return 0
	}
	return rr.estimate()
}

// requestIncludesUsage reports whether the request asked for usage via
// stream_options.include_usage (the OpenAI contract says the final usage chunk
// appears only then; cumulative-history clients provide it).
func requestIncludesUsage(body []byte) bool {
	var in struct {
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	return json.Unmarshal(body, &in) == nil && in.StreamOptions.IncludeUsage
}

// recordCursorTools folds a turn's surfaced tool calls into the metrics record
// (count + unique names) so the dashboard's tool column and the explorer's
// tool dimension see cursor tool calls like any other path.
func recordCursorTools(rec *metrics.Record, calls []providerformat.CursorToolCall) {
	if len(calls) == 0 {
		return
	}
	seen := make(map[string]bool, len(rec.ToolNames)+len(calls))
	for _, n := range rec.ToolNames {
		seen[n] = true
	}
	for _, c := range calls {
		rec.ToolCalls++
		if !seen[c.Name] {
			seen[c.Name] = true
			rec.ToolNames = append(rec.ToolNames, c.Name)
		}
	}
}

// cursorVoidMsg is the single canonical description of the "void": Cursor
// finishing a continuation (empty resume_action) with an empty turn - 0 output
// tokens, finish stop - because there was nothing server-side to resume (the
// parked stream was lost to a restart, TTL expiry, or an upstream stream
// reset). Surfaced on the record, in the in-band SSE error, and in the
// non-streaming error body. The text is retained for wire compatibility; the
// void predicate itself is the turn's visible-output flag, not its token count.
const cursorVoidMsg = "cursor returned an empty turn for a resume-action continuation (0 output tokens, finish stop) - there was nothing to resume upstream"

// cursorEmptyTurn is the void's error identity: the record's error type
// and code and the wire-facing error envelopes all spell the one domain
// fact - an empty assistant turn.
const cursorEmptyTurn = "empty_turn"

func cursorVoidTurn(resume bool, r providerformat.TurnResult) bool {
	return resume && r.Outcome == providerformat.TurnFinished && !r.VisibleOutput && !r.ClientAbort
}

func stampCursorVoid(rec *metrics.Record) {
	rec.ErrorType = cursorEmptyTurn
	rec.ErrorCode = cursorEmptyTurn
	rec.ErrorMsg = cursorVoidMsg
}

// absorbCursorVoid logs a recovered void re-ask onto Attempts without
// stamping the live record (a later successful re-ask must stay a non-error).
func (s *Server) absorbCursorVoid(rec *metrics.Record) {
	at := metrics.RetryAttempt{
		StatusCode: rec.StatusCode,
		ErrorType:  cursorEmptyTurn,
		ErrorMsg:   cursorVoidMsg,
		At:         time.Now(),
	}
	// The void IS the response whose metadata captureUpstreamHeaders recorded
	// when its run opened, so the attempt carries the same upstream
	// information as every other attempt. The re-ask then re-captures the
	// record-level fields from ITS response at adoption (openCursorRun, the
	// twin of the generic loops' re-capture), so the finalized record
	// describes the re-ask's response, never the void's. Response headers
	// are never mutated in place (captureHeaders builds a fresh map), so the
	// attempt's shared copy is safe.
	at.ProviderRequestID = rec.ProviderRequestID
	at.ProviderServer = rec.ProviderServer
	at.ProviderModel = rec.ProviderModel
	at.ProcessingMs = rec.ProcessingMs
	at.RateLimitRemaining = rec.RateLimitRemaining
	at.RateLimitLimit = rec.RateLimitLimit
	at.ResponseHeaders = rec.ResponseHeaders
	rec.Attempts = append(rec.Attempts, at)
	rec.Retries++
	s.publishUpdate(rec)
}

// markPostCommitGone records a post-commit client-write failure on a cursor
// run surface as a local disconnect: flag only, never markClientGone's 499 -
// the committed upstream 200 stays the record's status. The call sites own
// their per-path contract comments.
func markPostCommitGone(rec *metrics.Record, err error) {
	if err != nil {
		rec.ClientDisconnected = true
	}
}

// cursorTurnErrorText is the single renderer for a TurnErrored error on both
// the record and the client wire body. The canonical preview bound keeps an
// upstream-derived error (connect EndStreamResponse, transport detail) from
// carrying header/body-sized text onto either surface; normal errors are
// unchanged.
func cursorTurnErrorText(err error) string {
	return metrics.TruncatePreview(fmt.Sprint(err))
}

// finishRunTurn renders the outcome (finish chunk + usage + [DONE], or an
// in-band error) and parks or closes the run accordingly. When Cursor's exact
// usage summary hasn't arrived yet (a parked turn ends before the summary
// lands), the input side falls back to the request-payload estimate so a turn
// never reports 0 input tokens. resumeRequest marks an empty-resume-action
// continuation; when such a turn finishes with no visible output (the void) the
// outcome is surfaced as an error to both the client and the dashboard instead
// of a silently empty success.
func (s *Server) finishRunTurn(w http.ResponseWriter, run *providerformat.CursorRun, result providerformat.TurnResult, emit func(map[string]any, any) error, rec *metrics.Record, id string, rr cursorTurnRender, resumeRequest bool) {
	applyCursorUsage(rec, &result, rr.estimate)
	// A failed post-commit write here means the LOCAL client disconnected
	// mid-turn. Cursor's documented exception: the committed upstream 200
	// stays the record's status - mark the disconnect flag only, never
	// markClientGone's 499 (that is the passthrough paths' contract).
	// emitFinal is the shared choreography for the parked and finished
	// branches, which differ only in the finish reason; the void branch
	// between them writes an error frame instead and stays inline.
	emitFinal := func(reason string) {
		eErr := emit(map[string]any{}, reason)
		markPostCommitGone(rec, eErr)
		markPostCommitGone(rec, usageChunk(w, id, rr.model, rr.includeUsage, rec.Usage.InputTokens, result.Output, result.Reasoning))
		_, dErr := io.WriteString(w, sse.DoneFrame)
		markPostCommitGone(rec, dErr)
	}
	recordCursorTools(rec, result.ToolCalls)
	switch result.Outcome {
	case providerformat.TurnErrored:
		s.cursorRuns.drop(run)
		run.Close()
		if result.ClientAbort {
			// Writing the turn's SSE to the LOCAL client failed (broken pipe:
			// the client disconnected mid-stream). This is the client's own
			// cancellation, NOT an upstream failure: mark it client-disconnected
			// (upstream status, typically 200, stays the status) and stop -
			// no error stamp, no error SSE to the dead socket.
			rec.ClientDisconnected = true
			return
		}
		rec.ErrorType = errStreamRead
		msg := cursorTurnErrorText(result.Err)
		rec.ErrorMsg = msg
		markPostCommitGone(rec, writeProtocolStreamError(w, rec, ir.Chat, id, rec.Model, errStreamRead, "", msg))
		return

	case providerformat.TurnParked:
		// Park the run so a later request resumes it with the tool result.
		// (park() fails at capacity → close and let the client cold-start.)
		if !s.cursorRuns.park(rr.scope, run) {
			run.Close()
			logging.Printf(rec.ID, "cursor-run: park FAILED (capacity) - run closed, client will cold-start")
		} else {
			logging.Printf(rec.ID, "cursor-run: PARKED %d calls (%s…)", len(result.ToolCalls), shortID(result.ToolCalls[len(result.ToolCalls)-1].CallID))
		}
		rec.FinishReason = "tool_calls"
		emitFinal("tool_calls")
		return

	default: // TurnFinished
		s.cursorRuns.drop(run)
		run.Close()
		rec.FinishReason = "stop"
		if cursorVoidTurn(resumeRequest, result) {
			// The void: an empty resume against a conversation the server is not
			// holding. Flag the record (dashboard error row + error dimension)
			// and surface a real failure in-band instead of an empty stop.
			stampCursorVoid(rec)
			if b, mErr := sse.ErrorEnvelope("", sse.TypeUpstreamError, cursorEmptyTurn, cursorVoidMsg); mErr == nil {
				_, wErr := w.Write(sse.DataFrame(b))
				markPostCommitGone(rec, wErr)
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, dErr := io.WriteString(w, sse.DoneFrame)
			markPostCommitGone(rec, dErr)
			return
		}
		emitFinal("stop")
		return
	}
}

// usageWire is the ONE renderer of the OpenAI usage object for both cursor
// surfaces: the streaming usage chunk and the non-streaming completion.
// OpenAI carries completion_tokens_details.reasoning_tokens on both, so the
// detail is rendered whenever the turn reported reasoning tokens.
func usageWire(u metrics.Usage) map[string]any {
	usage := map[string]any{
		"prompt_tokens":     u.InputTokens,
		"completion_tokens": u.OutputTokens,
		"total_tokens":      u.TotalTokens,
	}
	if u.ReasoningTokens > 0 {
		usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": u.ReasoningTokens}
	}
	return usage
}

// usageChunk emits the final usage chunk (OpenAI stream_options shape).
// The returned error is the client-write failure, if any: a cursor stream's
// committed upstream 200 stays the status (the documented exception), so the
// caller - which owns the record - marks the disconnect itself.
func usageChunk(w http.ResponseWriter, id, model string, includeUsage bool, prompt, output, reasoning int64) error {
	if !includeUsage {
		return nil
	}
	counts, err := cursorUsage(prompt, output, reasoning)
	if err != nil {
		return err
	}
	obj := sse.Chunk(id, time.Now().Unix(), model, []map[string]any{}, map[string]any{"usage": usageWire(counts)})
	flusher, _ := w.(http.Flusher)
	return sse.EmitFrame(w, flusher, obj)
}

// serveRunJSON drives a fresh run's turn and writes a single chat.completion.
// Mirrors serveRunStream's re-ask (nothing was written yet, so the retry is
// fully transparent - the client sees only the re-ask's completion).
func (s *Server) serveRunJSON(ctx context.Context, w http.ResponseWriter, run *providerformat.CursorRun, id string, rec *metrics.Record, rr cursorTurnRender, resumeRequest bool, reask func() (*providerformat.CursorRun, error)) {
	acc := newCursorJSONAccumulator()
	accumulate := func(delta map[string]any) error {
		cursorTrackDelta(rec, delta)
		return acc.add(delta)
	}
	result := cursorJSONTurnResult(run.RunTurn(ctx, accumulate))
	if cursorVoidTurn(resumeRequest, result) && reask != nil {
		if next := s.reaskAfterVoid(run, rec, reask); next != nil {
			acc.reset()
			result = cursorJSONTurnResult(next.RunTurn(ctx, accumulate))
			s.writeRunJSON(w, next, result, acc.content.String(), acc.toolCalls, rec, id, rr, true)
			return
		}
	}
	s.writeRunJSON(w, run, result, acc.content.String(), acc.toolCalls, rec, id, rr, resumeRequest)
}

// serveResumeJSON resumes a parked run and writes a single chat.completion.
func (s *Server) serveResumeJSON(ctx context.Context, w http.ResponseWriter, run *providerformat.CursorRun, results []cursorToolResult, steerText string, id string, rec *metrics.Record, rr cursorTurnRender) {
	acc := newCursorJSONAccumulator()
	result := cursorJSONTurnResult(run.ResumeTurn(ctx, cursorToolResultMap(results), steerText, func(delta map[string]any) error {
		cursorTrackDelta(rec, delta)
		return acc.add(delta)
	}))
	s.writeRunJSON(w, run, result, acc.content.String(), acc.toolCalls, rec, id, rr, false)
}

// cursorJSONTurnResult reclassifies the accumulator's internal byte-budget
// error. runTurn reports every emitDelta failure as a client abort, but this
// failure is the proxy's own bounded-output guardrail, not a dead local client:
// clearing ClientAbort lets writeRunJSON render the bounded 502 instead of
// silently keeping the upstream 200. The run itself already stopped.
func cursorJSONTurnResult(result providerformat.TurnResult) providerformat.TurnResult {
	if errors.Is(result.Err, errCursorJSONOutputBytes) {
		result.ClientAbort = false
	}
	return result
}

// emitHTTPError writes an HTTP error body with http.Error's exact observable
// bytes - delete a stale Content-Length, Content-Type text/plain, nosniff, the
// status line, then body + "\n" - but returns the client-write error
// http.Error discards. A failed write means the LOCAL client disconnected
// before the error body was delivered; the caller owns the record and marks
// the disconnect per its path's contract.
func emitHTTPError(w http.ResponseWriter, body string, code int) error {
	h := w.Header()
	h.Del("Content-Length")
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_, err := fmt.Fprintln(w, body)
	return err
}

// writeRunJSONError writes one non-streaming error body and mirrors the 502 on
// the record only when the body reached the client. This path has written no
// success bytes, so the record must describe the status the client received;
// the streaming surfaces keep their already-committed 200 because headers were
// sent before the turn failed. A failed error-body write is the LOCAL client
// disconnecting: the documented Cursor outcome stays the upstream 200 plus
// ClientDisconnected, never a 502 no client saw.
func writeRunJSONError(w http.ResponseWriter, rec *metrics.Record, body string, code int) {
	if err := emitHTTPError(w, body, code); err != nil {
		markPostCommitGone(rec, err)
		return
	}
	rec.StatusCode = code
}

// writeRunJSON renders a non-streaming chat.completion from a turn result.
func (s *Server) writeRunJSON(w http.ResponseWriter, run *providerformat.CursorRun, result providerformat.TurnResult, content string, toolCalls []map[string]any, rec *metrics.Record, id string, rr cursorTurnRender, resumeRequest bool) {
	applyCursorUsage(rec, &result, rr.estimate)
	// A failed post-commit write here means the LOCAL client disconnected
	// before the completion - or the error body below - was delivered.
	// Cursor's documented exception (the same contract as finishRunTurn and
	// the success write at the bottom): the committed upstream 200 stays the
	// record's status - mark the disconnect flag only, never markClientGone's
	// 499 (writeRunJSON only runs past a committed 2xx upstream handshake;
	// a 4xx/5xx Run returns before the turn is ever driven).
	recordCursorTools(rec, result.ToolCalls)
	if result.Outcome == providerformat.TurnErrored {
		s.cursorRuns.drop(run)
		run.Close()
		if result.ClientAbort {
			// Same client-cancellation classification as finishRunTurn: not an
			// upstream failure, no 502 to the dead socket.
			rec.ClientDisconnected = true
			return
		}
		rec.ErrorType = metrics.TypeTransformError
		msg := cursorTurnErrorText(result.Err)
		rec.ErrorMsg = msg
		writeRunJSONError(w, rec, errJSON(typeAPIError, msg), http.StatusBadGateway)
		return
	}
	if result.Outcome == providerformat.TurnParked && !s.cursorRuns.park(rr.scope, run) {
		run.Close()
	} else if result.Outcome == providerformat.TurnFinished {
		s.cursorRuns.drop(run)
		run.Close()
	}

	if cursorVoidTurn(resumeRequest, result) {
		// The void (see finishRunTurn): a non-streaming response has not been
		// written yet, so surface it with a real HTTP error status + body.
		stampCursorVoid(rec)
		rec.FinishReason = "stop"
		writeRunJSONError(w, rec, errJSON(cursorEmptyTurn, cursorVoidMsg), http.StatusBadGateway)
		return
	}

	finish := "stop"
	if result.Outcome == providerformat.TurnParked {
		finish = "tool_calls"
	}
	rec.FinishReason = finish
	out := sse.Completion(id, time.Now().Unix(), rr.model,
		sse.AssistantMessage(content, toolCalls), finish, usageWire(rec.Usage))
	w.Header().Set("Content-Type", "application/json")
	// A failed write here means the LOCAL client disconnected before the
	// completion was delivered (markPostCommitGone, above: flag only,
	// upstream 200 stays).
	markPostCommitGone(rec, json.NewEncoder(w).Encode(out))
}

// cursorUsage owns checked totals for both record and wire rendering. The
// protocol reports no cache split, so only reported input/output/reasoning
// fields are populated; no counts are invented to fit the numeric range.
func cursorUsage(prompt, output, reasoning int64) (metrics.Usage, error) {
	total, err := metrics.SumCounts(prompt, output)
	if err != nil {
		return metrics.Usage{}, err
	}
	if _, err := metrics.SumCounts(reasoning); err != nil {
		return metrics.Usage{}, err
	}
	return metrics.Usage{InputTokens: prompt, OutputTokens: output, TotalTokens: total, ReasoningTokens: reasoning}, nil
}

// applyCursorUsage validates before either renderer can park or emit success.
// A rejected proto count invalidates the whole sample, including any earlier
// partial count, and the existing error path closes the run.
func applyCursorUsage(rec *metrics.Record, result *providerformat.TurnResult, estimate func() int64) {
	if errors.Is(result.Err, metrics.ErrMetricRange) {
		invalidateUsage(rec, result.Err)
		result.Outcome = providerformat.TurnErrored
		return
	}
	prompt := result.Prompt
	if prompt == 0 || result.Outcome == providerformat.TurnErrored {
		if estimate != nil {
			prompt = estimate()
		}
	}
	usage, err := cursorUsage(prompt, result.Output, result.Reasoning)
	if err != nil {
		invalidateUsage(rec, err)
		result.Outcome, result.Err = providerformat.TurnErrored, err
		return
	}
	rec.Usage = usage
}

// serveCursorModels lists the account's usable Cursor models (agent.v1
// GetUsableModels, a unary Connect RPC with a raw application/proto body) and
// renders them in the OpenAI GET /v1/models shape. This lets OpenAI-compatible
// clients discover the usable model ids natively instead of hardcoding them.
func (s *Server) serveCursorModels(d *modelsDiscovery, w http.ResponseWriter, r *http.Request, t *target, key string) {
	targetURL, err := modelsUpstreamURL(t, providerformat.CursorModelsPath())
	if err != nil {
		writeModelsError(w, err)
		return
	}
	req, err := http.NewRequestWithContext(d.ctx, http.MethodPost, targetURL.String(),
		bytes.NewReader(providerformat.EncodeGetUsableModelsRequest(nil)))
	if err != nil {
		writeModelsError(w, err)
		return
	}
	req.URL = targetURL
	// Unary call: the shared client is fine (it negotiates h2 via ALPN for
	// https upstreams; h2c test servers go through the cursor transport's
	// AllowHTTP dial - but the shared client's UnencryptedHTTP2 also covers it).
	body, err := s.fetchModelsResponse(d, req, t, key)
	if err != nil {
		// Metadata calls never create metrics records.
		writeModelsError(w, err)
		return
	}
	models, err := providerformat.ParseGetUsableModelsResponse(body)
	if err != nil {
		writeModelsError(w, fmt.Errorf("decode models: %w", err))
		return
	}
	// Count the decoded entries before CursorModelEntries materializes one map
	// per model. The protobuf frame budget alone admits far more than the
	// discovery entry budget, and emitModelsList's debit runs only after that
	// map construction; this preflight is the same budget, checked early.
	if len(models) > d.entriesLeft {
		writeModelsError(w, errModelsDiscoveryEntries)
		return
	}
	s.emitModelsList(d, w, r, t, key,
		providerformat.CursorModelEntries(models, s.cfg().CursorDefaultContextWindow))
}

// truncateForErr bounds an upstream error body echoed into a 502 message
// through the shared client-facing error bound.
func truncateForErr(b []byte) string {
	return metrics.TruncateError(string(b))
}
