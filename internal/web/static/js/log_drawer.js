// Request-log detail drawer: the record and absorbed-attempt composition, the
// hero summary, the error banner and the drawer lifecycle. Absorbed attempts
// expand in place inside Diagnostics; the drawer never navigates to a second
// view. log_detail.js owns the row/section/code primitives; log_debug.js owns
// the capture section; log.js owns the log rows and state pills that open the
// drawer.

// Move the .expanding highlight in place (the class itself is owned by
// renderRequests; this avoids a full table re-render on drawer nav).
function highlightRow() {
  document.querySelectorAll('.exp-row[data-id]').forEach(tr => {
    tr.classList.toggle('expanding', tr.dataset.id === drawerId);
  });
}

const ALERT_ICON = '<svg class="d-alert-ico" viewBox="0 0 16 16" aria-hidden="true"><path d="M8 1.8 15 14H1L8 1.8Z"/><path d="M8 6v3.6M8 11.7v.1"/></svg>';

function detailStat(label, value, tone) {
  return `<span class="d-stat"><span class="d-stat-k">${escapeHtml(label)}</span>` +
    `<span class="d-stat-v"${tone ? ` style="color:${tone}"` : ''}>${escapeHtml(value)}</span></span>`;
}

// detailHero is the drawer's summary readout: what ran, where it ran and the
// few numbers an operator scans first. The full field inventory follows in
// sections, so the hero never hides a captured value.
function detailHero(r) {
  const status = r.live ? liveStatusCell(r)
    : (r.status_code !== null && r.status_code !== undefined ? finalizedStatusPill(r) : '');
  const method = r.method ? `<span class="d-method">${escapeHtml(r.method)}</span>` : '';
  const path = String(r.path || '');
  const pathHTML = path ? `<span class="d-path" title="${escapeHtml(path)}">${escapeHtml(path)}</span>` : '';
  const pathCopy = path ? copyButton(path, 'path', 'hero-path') : '';
  const ident = [];
  if (r.client) ident.push(entityBadge('client', r.client, null, r));
  if (r.provider) ident.push(entityBadge('provider', r.provider));
  const rawModel = String(r.model || '').trim();
  if (rawModel) {
    const canon = canonicalModel(rawModel);
    ident.push(`<span class="d-model">${escapeHtml(rawModel)}</span>` +
      (canon && canon !== rawModel ? ` <span class="d-canon">→ ${escapeHtml(canon)}</span>` : '') +
      copyButton(rawModel, 'model', 'hero-model'));
  }
  const stats = [];
  // A live record starts at zero before its first observation; only a real
  // elapsed duration or token count earns a hero reading.
  if (r.duration_ms) stats.push(detailStat('duration', fmtDur(r.duration_ms)));
  if (r.ttft_ms) stats.push(detailStat('ttft', fmtTTFT(r.ttft_ms)));
  if (r.usage && r.usage.total_tokens) {
    stats.push(detailStat('tokens', fmt(r.usage.total_tokens)));
  }
  if (r.gen_tps) stats.push(detailStat('speed', r.gen_tps.toFixed(1) + ' tok/s'));
  if (r.cost) stats.push(detailStat('cost', fmtMoney(r.cost), 'var(--warn)'));
  if (r.retries) stats.push(detailStat('retries', String(r.retries), 'var(--warn)'));
  if (!status && !method && !pathHTML && !ident.length && !stats.length) return '';
  const pathRow = pathHTML ? `<span class="d-path-row">${pathHTML}${pathCopy}</span>` : '';
  return `<div class="d-hero">` +
    `<div class="d-hero-top">${status}${method}${pathRow}</div>` +
    (ident.length ? `<div class="d-hero-ident">${ident.join('<span class="d-sep" aria-hidden="true">·</span>')}</div>` : '') +
    (stats.length ? `<div class="d-stats">${stats.join('')}</div>` : '') +
    detailOperatorActions(r) +
    `</div>`;
}

// detailOperatorActions offers the two console prefills a request record can
// seed. They are prefills, not commits: the composer still gates every write.
// Without them the operator had to read the client or model here, close the
// drawer, open the console and retype it into a picker.
function detailOperatorActions(r) {
  if (!r || !r.id) return '';
  const canHold = !!(r.client || r.provider);
  const canCapture = !!(r.client || r.provider || r.model);
  if (!canHold && !canCapture) return '';
  return `<div class="d-ops">` +
    (canHold ? `<button class="btn" type="button" data-drawer-operator="pause"` +
      ` title="open a named hold scoped to this request">hold this scope</button>` : '') +
    (canCapture ? `<button class="btn" type="button" data-drawer-operator="capture"` +
      ` title="open a capture scoped to this request">capture this scope</button>` : '') +
    `</div>`;
}

// detailErrorAlert surfaces the final failure above the field inventory: type,
// code and message are distinct facts, and the copy action carries the whole
// block for a provider-side report. It is a plain group, not a live region, so
// a live repaint never re-announces the same failure.
function detailErrorAlert(r) {
  const err = finalErrorEntry(r);
  if (!err) return '';
  const type = String(err.type || '');
  const code = String(err.code || '');
  const message = String(err.msg || '');
  const displayStatus = recordDisplayStatus(r);
  const status = displayStatus ? String(displayStatus) : '';
  const inBand = Number(r.in_band_status) > 0;
  const text = [
    type ? 'type: ' + type : '',
    code ? 'code: ' + code : '',
    message ? 'message: ' + message : '',
  ].filter(Boolean).join('\n');
  // A 2xx or a typed 499 observed the upstream's own failure; every other
  // banner is the client-visible request failure.
  const title = inBand || (r.status_code && r.status_code < 400) || r.status_code === 499
    ? 'upstream error' : 'request failed';
  return `<div class="d-alert" role="group" aria-label="error">` +
    `<div class="d-alert-hd">${ALERT_ICON}<span class="d-alert-title">${title}</span>` +
    (status && (inBand || displayStatus >= 400) ? `<span class="pill err">${escapeHtml(status)}</span>` : '') +
    (type ? `<span class="d-alert-type">${escapeHtml(type)}</span>` : '') +
    (code && code !== status ? `<span class="d-alert-code">code ${escapeHtml(code)}</span>` : '') +
    copyButton(text, 'error detail', 'alert-copy') + `</div>` +
    (message ? `<div class="d-alert-msg">${escapeHtml(message)}</div>` : '') + `</div>`;
}

// formatDetail renders every captured field for a record, grouped into
// sections. The only thing intentionally absent is message content (which the
// proxy never stores unless capture_body_preview is on, and then only as a
// bounded preview).
function formatDetail(r) {
  const S = [];
  S.push(detailHero(r));
  S.push(detailErrorAlert(r));

  S.push(detailSection('Request', [
    detailTextRow('id', r.id, {tone: 'var(--muted)', copy: true, copyLabel: 'request id'}),
    // The committed status line and the effective outcome differ when a
    // failure arrived in-band. The hero and banner show the effective status;
    // this row keeps the exact HTTP status the client received.
    r.in_band_status ? detailTextRow('client status', String(r.status_code)) : null,
    detailTextRow('time bucket', r.time_bucket ? shortId('time', r.time_bucket) : '', {copy: r.time_bucket || null}),
    detailStampRow('started', r.start),
    detailStampRow('ended', r.end),
    // Duration is assigned at finalization; a pending record's zero is not an
    // observation, so the row waits while the hero already omits it.
    r.live ? null : detailDurRow('duration', r.duration_ms),
    r.debug_session_id ? detailTextRow('debug session', r.debug_session_id, {copy: true}) : null,
    r.live && liveWaitKind(r)
      ? detailTextRow('wait state', liveWaitKind(r) === 'retrying'
        ? 'retrying after an upstream error'
        : (liveWaitKind(r) === 'paused' ? 'paused by operator' : 'queued by the proxy'),
        {tone: liveWaitKind(r) === 'retrying' ? 'var(--rl)' : 'var(--warn)'})
      : null,
    detailBytesRow('request bytes', r.request_bytes),
    detailBytesRow('response bytes', r.response_bytes),
  ], {key: 'request', group: 'request'}));

  const runtime = [r.client_meta && r.client_meta.runtime, r.client_meta && r.client_meta.runtime_ver].filter(Boolean).join(' ');
  const os = [r.client_meta && r.client_meta.os, r.client_meta && r.client_meta.arch].filter(Boolean).join(' ');
  const shortKey = r.key_hash ? shortId('key', r.key_hash) : '';
  S.push(detailSection('Client', [
    r.client ? detailHtmlRow('client', entityBadge('client', r.client, null, r), clientLabel(r.client), {copy: true}) : null,
    detailTextRow('ip', r.client_ip, {copy: true}),
    detailTextRow('lang / runtime', r.client_lang),
    detailTextRow('sdk', r.client_meta && r.client_meta.pkg_ver),
    detailTextRow('runtime', runtime),
    detailTextRow('os', os),
    detailTextRow('user-agent', r.user_agent, {copy: true}),
    detailTextRow('format', r.client_meta && r.client_meta.format),
    r.client_meta && r.client_meta.timeout_ms ? detailDurRow('timeout', r.client_meta.timeout_ms) : null,
    detailTextRow('max concurrency', r.client_meta && r.client_meta.max_concurrency),
    r.key_hash ? detailHtmlRow('key hash', vt(shortKey, r.key_hash), shortKey,
      {tone: 'var(--muted)', copy: r.key_hash, copyLabel: 'key hash (full)'}) : null,
    detailBoolRow('client disconnected', r.client_disconnected),
  ], {key: 'client', group: 'request'}));

  S.push(detailSection('Provider', [
    r.provider ? detailHtmlRow('provider',
      entityBadge('provider', r.provider) + ` <span style="color:var(--muted)">${escapeHtml(r.provider)}</span>`,
      r.provider, {copy: true}) : null,
    detailTextRow('model (upstream)', r.provider_model, {copy: true}),
    detailTextRow('request id', r.provider_request_id, {copy: true}),
    detailTextRow('server', r.provider_server, {copy: true}),
    detailMsRow('processing', r.processing_ms),
  ], {key: 'provider', group: 'request'}));

  // The full non-content request shape.
  const modelRaw = String(r.model || '').trim();
  const modelCanon = modelRaw ? canonicalModel(modelRaw) : '';
  S.push(detailSection('Parameters', [
    detailHtmlRow('model', escapeHtml(modelRaw) +
      (modelCanon && modelCanon !== modelRaw ? ` <span style="color:var(--muted)">→ groups as ${escapeHtml(modelCanon)}</span>` : ''),
      modelRaw, {copy: modelRaw || null}),
    detailBoolRow('stream', r.stream),
    detailNum('max_tokens', r.req_max_tokens),
    detailTextRow('temperature', r.req_temperature),
    detailTextRow('top_p', r.req_top_p),
    detailNum('n', r.req_n),
    detailTextRow('presence_penalty', r.req_presence_pen),
    detailTextRow('frequency_penalty', r.req_frequency_pen),
    detailNum('seed', r.req_seed),
    detailTextRow('stop sequences', r.req_stop),
    detailBoolRow('logprobs', r.req_logprobs),
    detailNum('top_logprobs', r.req_top_logprobs),
    detailTextRow('logit_bias', r.req_logit_bias ? r.req_logit_bias + ' ids' : ''),
    detailTextRow('response_format', r.req_response_format, {copy: r.req_response_format || null}),
    detailTextRow('service_tier', r.req_service_tier),
    detailTextRow('reasoning_effort', r.req_reasoning_effort),
    detailTextRow('verbosity', r.req_verbosity),
    detailBoolRow('parallel_tool_calls', r.req_parallel_tools),
    // "thinking" reflects reality: the request flag, or (if unset) whether the
    // response actually produced reasoning tokens - some models reason without
    // an explicit thinking parameter (always-on, or reasoning_effort).
    r.req_thinking != null ? detailTextRow('thinking', r.req_thinking ? 'true' : 'false')
      : (r.usage && r.usage.reasoning_tokens ? detailTextRow('thinking', 'yes (not requested)', {tone: 'var(--warn)'}) : null),
    detailNum('tools defined', r.req_tools_count),
    detailTextRow('tool_choice', r.req_tool_choice, {copy: r.req_tool_choice || null}),
    detailBoolRow('stream_options', r.req_stream_opts),
    detailTextRow('metadata', r.req_metadata_keys ? r.req_metadata_keys + ' keys' : ''),
  ], {key: 'parameters', group: 'request'}));

  const promptSize = (r.chars_system || r.chars_user || r.chars_assistant || r.chars_tool)
    ? 'sys ' + fmtFull(r.chars_system || 0) + ' · user ' + fmtFull(r.chars_user || 0) +
      ' · asst ' + fmtFull(r.chars_assistant || 0) + ' · tool ' + fmtFull(r.chars_tool || 0)
    : '';
  const contentParts = (r.images || r.attachments)
    ? (r.images ? r.images + ' image' + (r.images > 1 ? 's' : '') : '') +
      (r.images && r.attachments ? ', ' : '') +
      (r.attachments ? r.attachments + ' attachment' + (r.attachments > 1 ? 's' : '') : '')
    : '';
  const conversationRow = (label, id) => id
    ? detailHtmlRow(label, vt(shortId('conversation', id), id), id, {copy: id, copyLabel: label + ' id'})
    : null;
  S.push(detailSection('Conversation', [
    conversationRow('conversation', r.conversation_id),
    conversationRow('parent', r.parent_conversation_id),
    detailNum('user turns', r.turns_user),
    detailNum('assistant turns', r.turns_assistant),
    detailNum('tool turns', r.turns_tool),
    detailTextRow('responding to', r.last_turn_role),
    detailTextRow('prompt size', promptSize),
    detailTextRow('content parts', contentParts),
    detailBoolRow('answer content', r.had_answer_content),
  ], {key: 'conversation', group: 'content'}));

  S.push(detailCodeSection('Prompt', r.prompt_preview, {focus: 'prompt', group: 'content'}));
  S.push(detailCodeSection('Response', r.response_preview, {focus: 'response', group: 'content'}));

  const cacheHit = (r.usage && r.usage.input_tokens > 0 && r.usage.cache_read_tokens)
    ? pct2(r.usage.cache_read_tokens, r.usage.input_tokens) : '';
  S.push(detailSection('Tokens', [
    detailNum('input', r.usage && r.usage.input_tokens),
    detailNum('output', r.usage && r.usage.output_tokens),
    detailNum('total', r.usage && r.usage.total_tokens),
    r.usage && r.usage.reasoning_tokens ? detailNum('reasoning', r.usage.reasoning_tokens, {tone: 'var(--warn)'}) : null,
    r.answer_tokens ? detailNum('answer', r.answer_tokens) : null,
    r.usage && r.usage.cache_read_tokens ? detailNum('cache read', r.usage.cache_read_tokens, {tone: 'var(--accent2)'}) : null,
    r.usage && r.usage.cache_write_tokens ? detailNum('cache write', r.usage.cache_write_tokens, {tone: 'var(--accent2)'}) : null,
    detailTextRow('cache hit', cacheHit, {tone: 'var(--accent2)'}),
    detailNum('generated', r.gen_tokens, {tone: 'var(--cyan)'}),
  ], {key: 'tokens', group: 'usage'}));

  S.push(detailSection('Performance', [
    detailTextRow('ttft', fmtTTFT(r.ttft_ms)),
    detailTextRow('tps', r.gen_tps ? r.gen_tps.toFixed(1) + ' tok/s' : ''),
    detailStampRow('final attempt', r.final_attempt_at),
    detailStampRow('first token', r.first_token_at),
    detailStampRow('last token', r.last_token_at),
    detailStampRow('first thinking', r.first_reasoning_at),
    detailStampRow('first answer', r.first_answer_at),
    detailNum('chunks', r.chunks),
    detailTextRow('finish', r.finish_reason),
    detailTextRow('cost', r.cost ? fmtMoney(r.cost) : '', {tone: 'var(--warn)'}),
    // The adopted attempt's transport decomposition (httptrace): plain
    // integer milliseconds where 0/absent means the hook never fired (pooled
    // connection, plaintext upstream) so the row hides; the pool-hit fact
    // renders through detailBoolRow, so a stored false still shows like every
    // other record flag.
    detailMsRow('upstream ttfb', r.upstream_ttfb_ms),
    detailMsRow('upstream connect', r.upstream_connect_ms),
    detailMsRow('upstream tls', r.upstream_tls_ms),
    detailBoolRow('reused connection', r.upstream_conn_reused),
  ], {key: 'performance', group: 'usage'}));

  if (r.tool_calls || (r.tool_names && r.tool_names.length)) {
    S.push(detailSection('Tools', [
      detailNum('calls', r.tool_calls, {tone: 'var(--cyan)'}),
      detailTextRow('names', (r.tool_names || []).join(', '), {tone: 'var(--cyan)'}),
    ], {key: 'tools', group: 'usage'}));
  }

  // A typed 429 keeps its structured reason here: a rate limit is flow
  // control, not the error banner, but its type/code/message must stay visible
  // and copyable when the proxy recorded one.
  const limited = r.status_code === 429;
  S.push(detailSection('Queue and rate limits', [
    detailNum('remaining', r.rate_limit_remaining),
    detailNum('limit', r.rate_limit_limit),
    detailDurRow('retry-after', r.retry_after_ms, {tone: 'var(--warn)'}),
    detailDurRow('queue wait', r.queue_wait_ms, {tone: 'var(--warn)'}),
    limited ? detailTextRow('reason', r.error_type, {copy: true, tone: 'var(--warn)'}) : null,
    limited ? detailTextRow('code', r.error_code, {copy: true}) : null,
    limited ? detailTextRow('message', r.error_msg, {copy: true, tone: 'var(--warn)', prewrap: true}) : null,
    detailNum('retries', r.retries, {tone: r.retries ? 'var(--warn)' : ''}),
  ], {key: 'rate-limit', group: 'diagnostics'}));

  // Absorbed retry attempts: the upstream errors the client never saw. Show
  // each transparently-retried response (status + provider error detail) in
  // order, before the final outcome.
  const retryEntries = retryAttempts(r);
  if (retryEntries.length) {
    const copyLines = [];
    const items = retryEntries.map(({a, index: i}, pos) => {
      // Transport failures have no HTTP status (0); the shared attemptPill
      // shows the transport pill instead of a meaningless "0".
      const isTransport = !a.status_code;
      const pill = attemptPill(a);
      const when = fmtStamp(a.at);
      const key = detailAttemptKey(r.id, i);
      const open = detailAttemptOpen.has(key);
      const bodyId = 'attempt-body-' + detailSlug(r.id) + '-' + i;
      // The full retained message is always visible: the drawer is the place
      // to read the provider's own words, not a preview that hides the rest
      // behind another panel. Only the secondary metadata and headers toggle.
      const message = a.error_msg ? escapeHtml(a.error_msg) : '';
      const msg = message
        ? `<div class="attempt-msg">${message}</div>`
        : `<div class="attempt-msg d-muted">no error body</div>`;
      const plainParts = [];
      if (a.error_type && !(isTransport && a.error_type === 'transport')) plainParts.push(a.error_type);
      if (a.error_code) plainParts.push('code ' + a.error_code);
      if (a.error_msg) plainParts.push(a.error_msg);
      const extras = [];
      if (a.retry_after_ms) extras.push(`retry-after ${fmtDur(a.retry_after_ms)}`);
      // Each attempt stores the same upstream metadata as the final
      // response; the provider request id is the matching key between a
      // provider-side failure report and the exact absorbed attempt.
      if (a.provider_request_id) extras.push(`req ${escapeHtml(a.provider_request_id)}`);
      if (a.provider_server) extras.push(`server ${escapeHtml(a.provider_server)}`);
      if (a.provider_model) extras.push(`model ${escapeHtml(a.provider_model)}`);
      if (a.processing_ms) extras.push(`processed ${a.processing_ms} ms`);
      if (a.rate_limit_remaining || a.rate_limit_limit) {
        extras.push(`rate ${a.rate_limit_remaining}/${a.rate_limit_limit}`);
      }
      const headerCount = a.response_headers && typeof a.response_headers === 'object'
        ? Object.keys(a.response_headers).length : 0;
      if (headerCount) extras.push(`${headerCount} hdr${headerCount === 1 ? '' : 's'}`);
      copyLines.push(`#${pos + 1} ${when} ${a.status_code || 'transport'} ` +
        `${plainParts.length ? plainParts.join(' · ') : 'no error body'}` +
        `${a.retry_after_ms ? ' · retry-after ' + fmtDur(a.retry_after_ms) : ''}` +
        `${a.provider_request_id ? ' · req ' + a.provider_request_id : ''}` +
        `${a.provider_server ? ' · server ' + a.provider_server : ''}` +
        `${a.provider_model ? ' · model ' + a.provider_model : ''}` +
        `${a.processing_ms ? ' · processed ' + a.processing_ms + ' ms' : ''}` +
        `${a.rate_limit_remaining || a.rate_limit_limit ? ' · rate ' + a.rate_limit_remaining + '/' + a.rate_limit_limit : ''}` +
        `${headerCount ? ' · ' + headerCount + ' headers' : ''}`);
      const bodyRows = [
        detailHtmlRow('status', attemptPill(a), a.status_code ? String(a.status_code) : 'transport'),
        detailStampRow('when', a.at),
        a.error_type && !(isTransport && a.error_type === 'transport')
          ? detailTextRow('type', a.error_type, {copy: true, tone: 'var(--warn)'}) : null,
        a.error_code ? detailTextRow('code', a.error_code, {copy: true}) : null,
        detailDurRow('retry-after', a.retry_after_ms, {tone: 'var(--warn)'}),
        a.provider_request_id ? detailTextRow('provider request id', a.provider_request_id, {copy: true}) : null,
        a.provider_server ? detailTextRow('server', a.provider_server, {copy: true}) : null,
        a.provider_model ? detailTextRow('model (upstream)', a.provider_model, {copy: true}) : null,
        detailMsRow('processing', a.processing_ms),
        detailNum('rate remaining', a.rate_limit_remaining),
        detailNum('rate limit', a.rate_limit_limit),
      ].filter(Boolean).map((row, rowIndex) =>
        detailRowHTML({...row, focus: `attempt:${i}:${rowIndex}`})).join('');
      const headers = detailHeaderRows(a.response_headers, 'attempt:' + i + ':hdr:');
      const headersHTML = headers.length
        ? `<div class="attempt-hdrs-hd">response headers</div>` + headers.map(detailRowHTML).join('')
        : '';
      // The row is a disclosure, not navigation: it belongs to the request
      // already on screen, so opening it never replaces the drawer's context.
      return `<div class="attempt-link${open ? ' open' : ''}" data-attempt-toggle="${i}" data-attempt-key="${escapeHtml(key)}" data-focus-key="attempt:${i}" role="button" tabindex="0" aria-expanded="${open ? 'true' : 'false'}" aria-controls="${bodyId}" title="${open ? 'hide' : 'show'} attempt ${pos + 1} details">` +
        `<span class="attempt-ord">#${pos + 1}</span>` +
        `<span class="attempt-main">` +
        `<span class="attempt-head">${pill}${when ? `<span class="attempt-when">${escapeHtml(when)}</span>` : ''}` +
        (a.error_type && !(isTransport && a.error_type === 'transport')
          ? `<span class="attempt-type">${escapeHtml(a.error_type)}</span>` : '') +
        (a.error_code ? `<span class="attempt-code">code ${escapeHtml(a.error_code)}</span>` : '') +
        `<span class="attempt-open" aria-hidden="true">${open ? '▾' : '▸'}</span></span>` +
        msg +
        (extras.length ? `<span class="attempt-extra">${extras.join(' · ')}</span>` : '') +
        `</span>` +
        `</div>` +
        `<div class="attempt-body" id="${bodyId}"${open ? '' : ' hidden'}>${bodyRows}${headersHTML}</div>`;
    }).join('');
    S.push(detailSection('Retry attempts (absorbed, transparent to client)', [], {
      key: 'retries', body: items, copyText: copyLines.join('\n'), group: 'diagnostics',
    }));
  }

  // The committed line carried a different outcome in-band. The effective
  // status is the server-derived in_band_status; the in-band attempt entry is
  // the precise legacy evidence for a committed 429. Always show both statuses
  // so the client-visible one stays recoverable.
  const inBand = (r.attempts || []).find(a => a && a.in_band);
  const inBandStatus = Number(r.in_band_status) || (inBand && inBand.status_code) || 0;
  if (inBandStatus) {
    const typ = r.error_type || (inBand && inBand.error_type) || '';
    const code = r.error_code || (inBand && inBand.error_code) || '';
    const msg = r.error_msg || (inBand && inBand.error_msg) || '';
    S.push(detailSection('In-band upstream response', [
      detailHtmlRow('status', `<span class="pill err">${inBandStatus}</span>`, String(inBandStatus)),
      detailTextRow('client status', String(r.status_code)),
      detailStampRow('when', (inBand && inBand.at) || r.end),
      typ ? detailTextRow('type', typ, {tone: 'var(--warn)'}) : null,
      code ? detailTextRow('code', code) : null,
      msg ? detailTextRow('message', msg, {tone: 'var(--warn)', prewrap: true}) : null,
    ], {key: 'in-band', group: 'diagnostics'}));
  }

  const headerRows = detailHeaderRows(r.response_headers);
  // upstream gzip renders with the wire facts: the transport strips
  // Content-Encoding/Content-Length when it auto-decompresses, so the header
  // map alone cannot show the response was compressed on the wire.
  const gzipRow = detailBoolRow('upstream gzip', r.upstream_gzip);
  if (headerRows.length || gzipRow) {
    S.push(detailSection('Response headers', [gzipRow, ...headerRows], {key: 'headers', group: 'diagnostics'}));
  }

  if (r.debug) S.push(debugSection(r.id));

  return S.filter(Boolean).join('');
}

// detailAttemptOpen is the drawer's inline disclosure state, keyed by request
// id and attempts-array index. It survives live repaints so an attempt an
// operator opened does not close under them, and it is cleared with the
// drawer. Attempt details never replace the request view; one drawer, one
// context.
const detailAttemptOpen = new Set();
const detailAttemptKey = (id, index) => String(id) + ':' + String(index);

// detailToggleAttempt expands or collapses one absorbed attempt in place.
// The full retained message is already visible in the summary; the disclosure
// adds the per-attempt provider facts and its own response headers.
function detailToggleAttempt(el) {
  if (!el) return;
  const key = el.dataset.attemptKey;
  const body = el.getAttribute('aria-controls') ? $(el.getAttribute('aria-controls')) : null;
  if (!key || !body) return;
  const open = el.getAttribute('aria-expanded') !== 'true';
  el.setAttribute('aria-expanded', String(open));
  el.classList.toggle('open', open);
  el.title = (open ? 'hide' : 'show') + ' attempt details';
  body.hidden = !open;
  const chev = el.querySelector('.attempt-open');
  if (chev) chev.textContent = open ? '▾' : '▸';
  if (open) detailAttemptOpen.add(key); else detailAttemptOpen.delete(key);
}

// ---------- detail drawer ----------
// drawerShow owns the drawer's open tail: selection state, render, modal
// lifecycle and the parent row highlight. There is one request view; absorbed
// attempt details expand inside it rather than replacing it.
function drawerShow(id) {
  if (settingsIsOpen()) { closeSettings(); if (settingsIsOpen()) return; }
  // The initiating row control can be replaced by a live update while the
  // drawer is open; keep its stable selector so close can find the equivalent
  // control rather than falling back to BODY.
  const returnSelector = rowFocusKey(document.activeElement);
  drawerId = id;
  renderDrawer();
  if (!drawerId) return;
  openModal($('drawer'), {returnSelector, onPreempt: closeDrawer});
  // Locking the page scrollbar widens the viewport by its gutter; reserve that
  // width on the body so the page behind the inspector does not jump. A nav
  // within the open drawer must not re-measure the already-hidden gutter.
  if (!$('drawer').classList.contains('open')) {
    const gutter = Math.max(0, window.innerWidth - document.documentElement.clientWidth);
    document.documentElement.style.setProperty('--drawer-gutter', gutter + 'px');
  }
  $('drawer').classList.add('open');
  $('drawer-veil').classList.add('open');
  document.documentElement.classList.add('drawer-open');
  highlightRow();
}
function openDrawer(id) { drawerShow(id); }

// _drawerRecord is the record object the drawer was last painted from;
// renderLive compares it to repaint only on a real live change. _drawerRenderKey
// is the record identity: scroll is preserved across a live update with the
// same identity and reset when the drawer navigates elsewhere.
let _drawerRecord = null;
let _drawerRenderKey = null;

function closeDrawer() {
  drawerId = null;
  _drawerRecord = null;
  _drawerRenderKey = null;
  if ($('drawer')) { $('drawer').classList.remove('open'); closeModal($('drawer')); }
  $('drawer-veil')?.classList.remove('open');
  document.documentElement.classList.remove('drawer-open');
  document.documentElement.style.removeProperty('--drawer-gutter');
  detailCollapsed.clear();
  detailCodeState.clear();
  detailAttemptOpen.clear();
  drawerGroup = 'request';
  _debugPendingFocus = null;
  _debugFillToken++;
  // Release the previous request's rendered detail and debug capture: the
  // hidden drawer otherwise retained request/response bodies for the life of
  // the tab. The next open re-renders from its record.
  if ($('drawer-body')) $('drawer-body').innerHTML = '';
  if ($('drawer-title')) $('drawer-title').textContent = '';
  highlightRow();
}
// drawerSyncNav is the one writer of the drawer's arrow state: an arrow with no
// record beyond it disables, so "nothing happened" is never the only signal.
function drawerSyncNav(at, total) {
  const prev = $('drawer-prev'), next = $('drawer-next');
  if (prev) prev.disabled = at <= 0;
  if (next) next.disabled = at < 0 || at >= total - 1;
}

function drawerNav(dir) {
  // Same set + order as the request log: explorer scope + the grown window.
  // prev/next navigates requests.
  const recs = logVisible();
  const i = recs.findIndex(r => r.id === drawerId);
  if (i < 0) return;
  const j = i + dir;
  if (j < 0 || j >= recs.length) return;
  drawerId = recs[j].id;
  renderDrawer();
  highlightRow();
}
function renderDrawer() {
  const r = recordById(drawerId);
  if (!r) { closeDrawer(); return; }
  const body = $('drawer-body');
  const root = $('drawer');
  const renderKey = String(drawerId);
  const scroll = body && _drawerRenderKey === renderKey ? body.scrollTop : 0;
  const copyBtn = root && root.querySelector('[data-focus-key="copy-record"]');
  if (copyBtn) {
    const label = 'copy request JSON';
    copyBtn.setAttribute('aria-label', label);
    copyBtn.title = label;
  }
  // A live repaint replaces every row, so capture focus inside the drawer
  // before the rewrite and put it back on the equivalent control after. Debug
  // body controls only exist after the async capture fill, so their token
  // waits for that fill instead of failing against today's placeholder.
  const prevFocus = root ? document.activeElement : null;
  const focusInDebug = !!(prevFocus && root.contains(prevFocus) && prevFocus.closest('#drawer-debug'));
  const focusToken = root ? captureFocus(root, detailFocusKey) : null;
  const base = reqIdentityText(r);
  // Navigation follows the visible window. At either end the arrow is a dead
  // control unless it is disabled, and a scope change can leave the open
  // record outside the window entirely: then both arrows point at nothing and
  // the drawer says so and offers the way back into scope.
  const visible = logVisible();
  const at = visible.findIndex(v => v.id === drawerId);
  const outside = at < 0;
  drawerSyncNav(at, visible.length);
  const scopeNote = outside
    ? `<div class="oc-banner" role="status"><strong>Not in the current scope.</strong> The active filters hide this request from the log. <button type="button" class="oc-link" data-drawer-scope>show all traffic</button></div>`
    : '';
  $('drawer-title').innerHTML = `<span class="d-title-text" title="${escapeHtml(base)}">${escapeHtml(base)}</span>`;
  body.innerHTML = scopeNote + formatDetail(r);
  detailWireGroups();
  body.scrollTop = scroll;
  if (focusToken && !focusInDebug) restoreFocus(focusToken);
  _debugPendingFocus = focusInDebug ? focusToken : null;
  _drawerRecord = r;
  _drawerRenderKey = renderKey;
  if (r.debug) fillDrawerDebug(r.id);
}

// drawerCopyRecord copies the open record as indented JSON. It reads the live
// record, never a captured one; absorbed attempts are already part of it.
function drawerCopyRecord() {
  const r = recordById(drawerId);
  if (!r) return;
  let text = '';
  try { text = JSON.stringify(r, null, 2); } catch (e) { text = ''; }
  if (!text) { toast('copy failed', 'err'); return; }
  copyText(text).then(ok => toast(ok ? 'copied request JSON' : 'copy failed', ok ? '' : 'err'));
}

// Absorbed retry attempts are disclosures inside the request that owns them.
// A press on a copy control stays a copy; anything else toggles the attempt's
// inline details. Nothing here navigates, so the drawer never loses context.
$('drawer-body').addEventListener('click', e => {
  // A drawer operator action seeds a console draft. The drawer is modal and
  // marks every other body child inert, so it must close first: opening the
  // console over it would leave a visible but unfocusable panel.
  if (e.target.closest('[data-drawer-scope]')) { clearLogScope(); return; }
  const op = e.target.closest('[data-drawer-operator]');
  if (op) {
    const record = recordById(drawerId);
    const kind = op.dataset.drawerOperator;
    closeDrawer();
    // The press that got here is still propagating. chrome_menus' outside-press
    // handler runs after it, does not recognise a drawer button as part of the
    // console, and would close the console this click just opened. Opening on
    // the next task lets that handler finish first.
    if (record && typeof ocOpenOperatorForRecord === 'function') {
      const open = () => ocOpenOperatorForRecord(kind, record);
      if (typeof queueMicrotask === 'function') queueMicrotask(open); else setTimeout(open, 0);
    }
    return;
  }
  if (e.target.closest('button[data-copy]')) return;
  const el = e.target.closest('[data-attempt-toggle]');
  if (el) detailToggleAttempt(el);
});
$('drawer-body').addEventListener('keydown', e => {
  if (e.key !== 'Enter' && e.key !== ' ') return;
  const el = e.target.closest('[data-attempt-toggle]');
  if (el) { e.preventDefault(); detailToggleAttempt(el); }
});
