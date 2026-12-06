// Request-inspector redesign: the hero summary, the error banner, section
// cards and collapse state, the long-text code surface, the sticky section
// jump strip, and the one clipboard/toast path. It runs last so its synthetic
// record never changes another section's window.
module.exports = async function drawerRedesign(H) {
  const {check, d, fire, mkRec, settleUntil, w} = H;
  const base = 1700007000000;
  const longPath = '/v1/chat/completions/' + 'segment-'.repeat(30);
  const longAgent = 'agent/' + 'x'.repeat(220);
  const promptText = Array.from({length: 80}, (_, i) => 'line ' + i + ' of the captured prompt').join('\n');
  const rec = {
    ...mkRec('redesign', 502, base),
    provider: 'provider.example', client: 'client-long/1.2.3',
    model: 'family/model-2026-10-29', path: longPath, method: 'POST',
    duration_ms: 3210, ttft_ms: 640, request_bytes: 2048, response_bytes: 4096,
    req_max_tokens: 4096, req_seed: 1234567890, req_tools_count: 1234,
    tool_calls: 2, tool_names: ['read_file', 'bash'],
    conversation_id: 'cv-main', parent_conversation_id: 'cv-parent', time_bucket: 'work',
    usage: {input_tokens: 1200, output_tokens: 480, total_tokens: 1680,
      reasoning_tokens: 1234, cache_read_tokens: 2048, cache_write_tokens: 1024},
    answer_tokens: 1234, gen_tokens: 1500, had_answer_content: true,
    final_attempt_at: new Date(base + 200).toISOString(),
    chars_system: 1820, chars_user: 9420,
    upstream_gzip: true, key_hash: 'khash12345678', client_ip: '127.0.0.1',
    user_agent: longAgent,
    error_type: 'upstream_unreachable', error_code: 'dial_timeout',
    error_msg: 'dial tcp 10.0.0.8:443: connect: connection refused',
    prompt_preview: promptText, response_preview: '{"answer":"ok"}',
    response_headers: {'content-type': ['application/json'], 'x-request-id': ['req_abcdef']},
    retries: 1,
    attempts: [{status_code: 502, error_type: 'bad_gateway', error_code: 'overloaded',
      error_msg: 'upstream overloaded', provider_request_id: 'req_att', retry_after_ms: 1260,
      at: new Date(base + 100).toISOString()}],
  };
  fire('end', {record: rec, in_flight: 0});
  await settleUntil(() => !!w.eval("recordById('redesign')"));
  w.openDrawer('redesign');
  const body = d.getElementById('drawer-body');
  const section = title => [...body.querySelectorAll('.detail-section')]
    .find(s => s.querySelector('h4')?.textContent === title);
  const row = key => [...body.querySelectorAll('.detail-kv')]
    .find(el => el.querySelector('.k')?.textContent === key);
  const copyByLabel = label => [...body.querySelectorAll('button[data-copy]')]
    .find(btn => btn.dataset.copyLabel === label);

  check('the copy toast stays outside the modal inert boundary',
    !d.getElementById('toast').hasAttribute('inert'));
  check('the redesigned drawer opens with the hero summary',
    d.getElementById('drawer').classList.contains('open') &&
    !!body.querySelector('.d-hero') &&
    body.querySelector('.d-hero-top').textContent.includes('502') &&
    body.querySelector('.d-hero-top').textContent.includes('POST') &&
    body.querySelector('.d-hero-top').textContent.includes('/v1/chat/completions/') &&
    body.querySelector('.d-hero-ident').textContent.includes('family/model-2026-10-29') &&
    body.querySelector('.d-stats').textContent.includes('3.21s') &&
    body.querySelector('.d-stats').textContent.includes('640ms') &&
    body.querySelector('.d-stats').textContent.includes('retries'));

  check('the error is a top banner with type, code, status and message',
    !!body.querySelector('.d-alert') &&
    body.querySelector('.d-alert').textContent.includes('request failed') &&
    body.querySelector('.d-alert').textContent.includes('502') &&
    body.querySelector('.d-alert').textContent.includes('upstream_unreachable') &&
    body.querySelector('.d-alert').textContent.includes('code dial_timeout') &&
    body.querySelector('.d-alert-msg').textContent.includes('connection refused'));

  const liveHero = w.formatDetail({id: 'live-zero', live: true, status_code: null,
    duration_ms: 0, ttft_ms: 0, usage: {total_tokens: 0}});
  const liveHeroRoot = d.createElement('div');
  liveHeroRoot.innerHTML = liveHero;
  check('in-flight zero placeholders do not fabricate hero or duration readings',
    !liveHeroRoot.querySelector('.d-stats') &&
    ![...liveHeroRoot.querySelectorAll('.k')].some(k => k.textContent === 'duration'));

  const pausedDetail = w.formatDetail({...mkRec('paused-live'), live: true, paused: true, throttled: true});
  const queuedDetail = w.formatDetail({...mkRec('queued-live'), live: true, throttled: true, retry_wait: false});
  const retryWaitDetail = w.formatDetail({...mkRec('retry-live'), live: true, throttled: true, retry_wait: true});
  check('live wait states distinguish operator pause, proxy queue and retry wait',
    pausedDetail.includes('<span class="k">wait state</span>') &&
    pausedDetail.includes('paused by operator') &&
    queuedDetail.includes('queued by the proxy') &&
    retryWaitDetail.includes('retrying after an upstream error'));
  check('the drawer paints the live pill as a button too', (() => {
    const root = d.createElement('div');
    root.innerHTML = pausedDetail;
    const pill = root.querySelector('.d-hero .pill.paused');
    return pill?.tagName === 'BUTTON' && pill.type === 'button' &&
      pill.hasAttribute('data-edit-pause');
  })());
  {
    // Pressing it must act where it is painted: the drawer closes (it is the
    // modal) and the console opens on the record's hold.
    const liveId = 'drawer-pill-live';
    fire('begin', {record: {...mkRec(liveId, 0), live: true, paused: true, stream: true}, in_flight: 1});
    await settleUntil(() => !!w.eval(`recordById('${liveId}')`));
    w.openDrawer(liveId);
    d.querySelector('#drawer .d-hero .pill.paused')?.click();
    check('a pressed pill in the drawer closes it and opens the console',
      !d.getElementById('drawer').classList.contains('open') &&
      !d.getElementById('operator-console').hidden);
    w.closeOperatorConsole();
    fire('end', {record: {...mkRec(liveId, 0), paused: false}, in_flight: 0});
    await settleUntil(() => !w.eval(`!!recordById('${liveId}')?.live`));
    // The rest of the section reads the original drawer.
    w.openDrawer('redesign');
  }

  const cleanDetail = w.formatDetail({...mkRec('clean-200'), status_code: 200});
  const limitedDetail = w.formatDetail({...mkRec('limited-429'), status_code: 429});
  const inBandDetail = w.formatDetail({...mkRec('inband-200'), status_code: 200,
    in_band_status: 502, error_type: 'upstream_error', error_msg: 'stream reset'});
  check('a clean completion and a rate limit alone render no error banner',
    !cleanDetail.includes('class="d-alert"') && !limitedDetail.includes('class="d-alert"'));
  check('an in-band upstream error banners on a 200 with the effective status',
    inBandDetail.includes('class="d-alert"') &&
    inBandDetail.includes('upstream error') &&
    inBandDetail.includes('stream reset') &&
    !inBandDetail.includes('<span class="pill err">200</span>') &&
    inBandDetail.includes('<span class="pill err">502</span>') &&
    inBandDetail.includes('client status'));
  const inBandRec = {status_code: 200, in_band_status: 429, error_type: 'upstream_rate_limited',
    error_msg: 'slow down'};
  const inBandPill = w.finalizedStatusPill(inBandRec);
  check('the finalized pill presents the effective in-band status and the wire fact on hover',
    inBandPill.includes('>429<') && inBandPill.includes('pill err') &&
    inBandPill.includes('client received 200'));
  check('the status filter and class follow the displayed in-band status',
    w.recordMatchesStatusFilter(inBandRec, '429') &&
    !w.recordMatchesStatusFilter(inBandRec, '200') &&
    w.statusClass(inBandRec) === '4xx');

  const typed429 = w.formatDetail({...mkRec('typed-429'), status_code: 429,
    error_type: 'rate_limit', error_code: 'queue_full', error_msg: 'queue is full'});
  const typed429Root = d.createElement('div');
  typed429Root.innerHTML = typed429;
  const rateRow = key => [...typed429Root.querySelectorAll('.detail-kv')]
    .find(r => r.querySelector('.k')?.textContent === key);
  check('a typed rate limit keeps its reason, code and message in the rate-limit card',
    !typed429.includes('class="d-alert"') &&
    rateRow('reason')?.querySelector('.v').textContent === 'rate_limit' &&
    rateRow('code')?.querySelector('.v').textContent === 'queue_full' &&
    rateRow('code')?.querySelector('.copy-btn').dataset.copy === 'queue_full' &&
    rateRow('message')?.querySelector('.v').textContent === 'queue is full');

  const typed499 = w.formatDetail({...mkRec('typed-499'), status_code: 499,
    error_type: 'upstream_error', error_msg: 'stream reset'});
  check('a typed client abort banners as an upstream error',
    typed499.includes('class="d-alert"') &&
    typed499.includes('upstream error') &&
    !typed499.includes('request failed'));

  const hiddenUpstreamDetail = w.formatDetail({...mkRec('in-band-entry'), attempts: [
    {in_band: true, status_code: 429, error_type: 'rate_limit', error_msg: 'quota exceeded',
      at: new Date(base + 50).toISOString()},
  ]});
  check('an in-band upstream response is disclosed in diagnostics',
    hiddenUpstreamDetail.includes('<h4>In-band upstream response</h4>') &&
    hiddenUpstreamDetail.includes('rate_limit') && hiddenUpstreamDetail.includes('quota exceeded') &&
    hiddenUpstreamDetail.includes('client status') &&
    hiddenUpstreamDetail.includes('<span class="pill err">429</span>'));

  const hiddenServerDetail = w.formatDetail({...mkRec('in-band-503'), status_code: 200,
    in_band_status: 503, error_type: 'server_error', error_msg: 'overloaded'});
  check('an in-band status other than 429 is disclosed with both statuses',
    hiddenServerDetail.includes('<h4>In-band upstream response</h4>') &&
    hiddenServerDetail.includes('<span class="pill err">503</span>') &&
    hiddenServerDetail.includes('client status'));

  const zeroDuration = w.formatDetail({...mkRec('zero-duration'), duration_ms: 0});
  check('a finalized zero duration stays in the request card',
    zeroDuration.includes('<span class="k">duration</span><span class="v"><span class="vt" title="0 ms">0ms</span></span>'));

  const rowFocusKey = html => {
    const root = d.createElement('div');
    root.innerHTML = html;
    const bytes = [...root.querySelectorAll('.detail-kv')]
      .find(r => r.querySelector('.k')?.textContent === 'request bytes');
    return bytes?.querySelector('.copy-btn')?.dataset.focusKey;
  };
  const liveKeys = w.formatDetail({...mkRec('key-live'), live: true, request_bytes: 1234});
  const finalKeys = w.formatDetail({...mkRec('key-final'), request_bytes: 1234, duration_ms: 0});
  check('field focus keys do not depend on row position',
    rowFocusKey(liveKeys) === 'row:request:request-bytes' &&
    rowFocusKey(liveKeys) === rowFocusKey(finalKeys));

  const hostile = w.formatDetail({
    id: 'hostile', status_code: 200, method: 'POST',
    path: '/x/<img src=x onerror=alert(1)>',
    client: '<script>alert(1)</script>', provider: '<img src=x onerror=alert(2)>',
    model: '<script>alert(3)</script>',
    error_type: '<img src=x onerror=alert(4)>', error_msg: '<script>alert(5)</script>',
    response_headers: {'x-evil': ['<img src=x onerror=alert(6)>']},
    prompt_preview: '<script>alert(7)</script>',
  });
  const hostileRoot = d.createElement('div');
  hostileRoot.innerHTML = hostile;
  check('hostile record fields render as text, never markup',
    !hostileRoot.querySelector('img,script') &&
    hostileRoot.textContent.includes('<script>alert(1)</script>') &&
    hostileRoot.textContent.includes('<img src=x onerror=alert(6)>'));

  check('every captured section is a card and the wire sizes are human readable',
    body.querySelectorAll('.detail-section').length >= 9 &&
    row('request bytes')?.querySelector('.v').textContent === '2.05 KB' &&
    row('response bytes')?.querySelector('.v').textContent === '4.1 KB' &&
    row('user-agent')?.querySelector('.v').textContent === longAgent &&
    row('key hash')?.querySelector('.v').textContent.includes('khash'));

  check('section cards keep exact captured counts and their exact copy payloads',
    row('max_tokens')?.querySelector('.v').textContent === '4,096' &&
    row('max_tokens')?.querySelector('.copy-btn').dataset.copy === '4096' &&
    row('seed')?.querySelector('.v').textContent === '1,234,567,890' &&
    row('tools defined')?.querySelector('.v').textContent === '1,234' &&
    row('reasoning')?.querySelector('.v').textContent === '1,234' &&
    row('reasoning')?.querySelector('.copy-btn').dataset.copy === '1234' &&
    row('answer')?.querySelector('.v').textContent === '1,234' &&
    row('cache read')?.querySelector('.v').textContent === '2,048' &&
    row('cache read')?.querySelector('.copy-btn').dataset.copy === '2048' &&
    row('cache write')?.querySelector('.v').textContent === '1,024' &&
    row('prompt size')?.querySelector('.v').textContent.includes('sys 1,820'));

  check('correlation, bucket, generation and attempt-anchor facts stay visible',
    row('conversation')?.querySelector('.v').textContent === 'cv-main' &&
    row('conversation')?.querySelector('.copy-btn').dataset.copy === 'cv-main' &&
    row('parent')?.querySelector('.v').textContent === 'cv-parent' &&
    row('time bucket')?.querySelector('.v').textContent === 'work 08–16' &&
    row('time bucket')?.querySelector('.copy-btn').dataset.copy === 'work' &&
    row('generated')?.querySelector('.v').textContent === '1,500' &&
    row('answer content')?.querySelector('.v').textContent === 'true' &&
    row('final attempt')?.querySelector('.copy-btn').dataset.copy === rec.final_attempt_at);

  const debugSessionDetail = w.formatDetail({id: 'debug-session-row', debug_session_id: 'dbg-session'});
  check('the record debug session is visible even before the capture loads',
    debugSessionDetail.includes('<span class="k">debug session</span>') &&
    debugSessionDetail.includes('dbg-session'));

  check('the long prompt is a collapsed code surface with wrap and expand controls',
    !!section('Prompt')?.querySelector('.detail-code.collapsed') &&
    !!section('Prompt')?.querySelector('[data-code-wrap]') &&
    !!section('Prompt')?.querySelector('[data-code-toggle]') &&
    section('Prompt').querySelector('.preview-box').textContent === promptText);

  const codeToggle = section('Prompt').querySelector('[data-code-toggle]');
  codeToggle.click();
  check('expanding a long body reveals the whole capture',
    !section('Prompt').querySelector('.detail-code').classList.contains('collapsed') &&
    codeToggle.textContent === 'collapse' && codeToggle.getAttribute('aria-expanded') === 'true');
  const wrap = section('Prompt').querySelector('[data-code-wrap]');
  wrap.click();
  check('the wrap control trades soft wrapping for horizontal scrolling',
    section('Prompt').querySelector('.detail-code').classList.contains('nowrap') &&
    wrap.getAttribute('aria-pressed') === 'false');

  w.renderDrawer();
  const repaintedCode = section('Prompt').querySelector('.detail-code');
  check('expanded and unwrapped code choices survive a live repaint',
    !repaintedCode.classList.contains('collapsed') &&
    repaintedCode.classList.contains('nowrap') &&
    repaintedCode.querySelector('[data-code-toggle]').getAttribute('aria-expanded') === 'true' &&
    repaintedCode.querySelector('[data-code-wrap]').getAttribute('aria-pressed') === 'false');

  const params = section('Parameters');
  const paramsToggle = params.querySelector('[data-section-toggle]');
  paramsToggle.click();
  check('a section card collapses without removing its captured rows',
    params.classList.contains('collapsed') && paramsToggle.getAttribute('aria-expanded') === 'false' &&
    paramsToggle.getAttribute('aria-controls') === 'd-sec-parameters-body' &&
    d.getElementById(paramsToggle.getAttribute('aria-controls')) ===
      params.querySelector('.detail-sec-body') &&
    row('model')?.textContent.includes('family/model-2026-10-29'));
  w.renderDrawer();
  check('collapsed sections survive a live repaint',
    section('Parameters')?.classList.contains('collapsed'));
  section('Parameters').querySelector('[data-section-toggle]').click();
  check('expanding restores the section body',
    !section('Parameters').classList.contains('collapsed'));

  const tab = key => body.querySelector(`[data-group-tab="${key}"]`);
  const panel = key => d.getElementById('d-group-' + key);
  const groupSections = key => panel(key)?.querySelectorAll('.detail-section').length || 0;
  check('the top strip classifies cards into four groups',
    [...body.querySelectorAll('[data-group-tab]')].map(t => t.dataset.groupTab).join(',') ===
      'request,content,usage,diagnostics' &&
    tab('request')?.getAttribute('aria-selected') === 'true' &&
    !panel('request').hidden && panel('content').hidden &&
    panel('usage').hidden && panel('diagnostics').hidden);
  check('tab counts mirror every rendered card',
    groupSections('request') + groupSections('content') +
      groupSections('usage') + groupSections('diagnostics') ===
      body.querySelectorAll('.detail-section').length &&
    tab('request').querySelector('.d-tab-n').textContent === String(groupSections('request')));

  tab('usage').click();
  check('selecting a group reveals only its cards',
    tab('usage').getAttribute('aria-selected') === 'true' &&
    !panel('usage').hidden && panel('request').hidden &&
    panel('usage').querySelectorAll('.detail-section').length === 3);
  tab('usage').focus();
  tab('usage').dispatchEvent(new w.KeyboardEvent('keydown', {key: 'ArrowRight', bubbles: true}));
  check('arrow keys move between classified groups',
    tab('diagnostics').getAttribute('aria-selected') === 'true' &&
    !panel('diagnostics').hidden && d.activeElement === tab('diagnostics'));
  w.renderDrawer();
  check('the active classification survives a live repaint',
    body.querySelector('[data-group-tab="diagnostics"]').getAttribute('aria-selected') === 'true' &&
    !d.getElementById('d-group-diagnostics').hidden &&
    d.activeElement?.dataset.focusKey === 'tab:diagnostics');
  body.querySelector('[data-group-tab="request"]').click();
  check('switching back restores the request cards',
    !panel('request').hidden && panel('diagnostics').hidden);

  // The one clipboard path: rows, sections, the error block and the whole
  // record all copy through copyText and report the polite toast.
  let copied = '';
  let clipboardCalls = 0;
  try {
    Object.defineProperty(w.navigator, 'clipboard', {
      configurable: true,
      value: {writeText: async text => { copied = String(text); clipboardCalls++; }},
    });
  } catch (e) {}
  const pathCopy = copyByLabel('path');
  if (pathCopy) pathCopy.click();
  await settleUntil(() => copied === longPath);
  await settleUntil(() => d.getElementById('toast').textContent === 'copied path');
  check('the hero path copies its exact value and reports the polite toast',
    copied === longPath && d.getElementById('toast').textContent === 'copied path' &&
    d.getElementById('toast').classList.contains('show'));

  const requestCopy = section('Request')?.querySelector('.detail-sec-actions .copy-btn');
  if (requestCopy) requestCopy.click();
  await settleUntil(() => copied.includes('request bytes: 2048'));
  check('a section copy carries every row with its exact value',
    copied.includes('id: redesign') && copied.includes('request bytes: 2048') &&
    copied.includes('response bytes: 4096') && copied.includes('started: ' + rec.start));

  const headerCopy = section('Response headers')?.querySelector('.detail-kv .copy-btn');
  if (headerCopy) headerCopy.click();
  await settleUntil(() => copied === 'application/json');
  check('a response header value copies on its own', copied === 'application/json');

  const retryCopy = section('Retry attempts (absorbed, transparent to client)')
    ?.querySelector('.detail-sec-actions .copy-btn');
  if (retryCopy) retryCopy.click();
  await settleUntil(() => copied.includes('req req_att'));
  check('the absorbed-attempt section copies its timeline as text',
    copied.includes('#1') && copied.includes('502') && copied.includes('retry-after 1.26s') &&
    copied.includes('req req_att'));

  // An absorbed attempt is a disclosure inside the request, not a second
  // drawer view: its message is visible immediately, and opening it adds the
  // per-attempt facts in place.
  {
    const retrySection = section('Retry attempts (absorbed, transparent to client)');
    const link = retrySection?.querySelector('.attempt-link[data-attempt-toggle]');
    const attemptBody = link ? d.getElementById(link.getAttribute('aria-controls')) : null;
    check('an absorbed attempt shows the full provider message without navigation',
      !!link && link.querySelector('.attempt-msg')?.textContent === 'upstream overloaded' &&
      link.querySelector('.attempt-head')?.textContent.includes('bad_gateway') &&
      link.querySelector('.attempt-head')?.textContent.includes('code overloaded') &&
      d.getElementById('drawer-title').textContent.includes('client-long/1.2.3') &&
      !d.getElementById('drawer-title').textContent.includes('attempt'));
    check('the attempt disclosure starts collapsed with its metadata hidden',
      !!attemptBody && attemptBody.hidden &&
      link.getAttribute('aria-expanded') === 'false');
    link?.click();
    check('opening an attempt expands its facts inline and keeps the request title',
      !!attemptBody && !attemptBody.hidden &&
      link.getAttribute('aria-expanded') === 'true' &&
      attemptBody.textContent.includes('provider request id') &&
      attemptBody.textContent.includes('req_att') &&
      attemptBody.textContent.includes('retry-after') &&
      d.getElementById('drawer-title').textContent.includes('client-long/1.2.3'));
    link?.click();
    check('closing the attempt restores the compact retry timeline',
      !!attemptBody && attemptBody.hidden &&
      link.getAttribute('aria-expanded') === 'false');
  }

  const errorCopy = body.querySelector('.d-alert .copy-btn');
  if (errorCopy) errorCopy.click();
  await settleUntil(() => copied.includes('type: upstream_unreachable'));
  check('the error block copies its type, code and message together',
    copied.includes('code: dial_timeout') && copied.includes('message: dial tcp'));

  // Two console prefills sit under the readings. They are the only operator
  // affordance a healthy record has, and the drawer must close before the
  // console opens, because the modal marks every other body child inert.
  {
    const holdBtn = body.querySelector('[data-drawer-operator="pause"]');
    const capBtn = body.querySelector('[data-drawer-operator="capture"]');
    check('a request record offers the two console prefills it can seed',
      !!holdBtn && !!capBtn &&
      holdBtn.textContent === 'hold this scope' && capBtn.textContent === 'capture this scope');
    holdBtn.click();
    // The console opens on the task after the press, so that the outside-press
    // closer cannot dismiss the surface this click just opened.
    check('a drawer hold prefill closes the drawer and opens a scoped console',
      await settleUntil(() => w.eval('ocMounted') === true, 2000) &&
      d.getElementById('drawer').classList.contains('open') === false &&
      !d.getElementById('operator-console').hidden &&
      w.eval('ocDrafts.pause && ocDrafts.pause.mode') === 'named' &&
      JSON.stringify(w.eval('ocDrafts.pause && ocDrafts.pause.scope.clients')) ===
        JSON.stringify(['client-long/1.2.3']));
    w.closeOperatorConsole();
    w.openDrawer('redesign');
    const capBtn2 = d.getElementById('drawer-body').querySelector('[data-drawer-operator="capture"]');
    capBtn2.click();
    check('a drawer capture prefill seeds the client, provider and model scope',
      await settleUntil(() => w.eval('ocMounted') === true &&
        !!w.eval('ocDrafts.capture'), 2000) &&
      w.eval('ocDrafts.capture.id') === '' &&
      JSON.stringify(w.eval('ocDrafts.capture.scope.models')) ===
        JSON.stringify(['family/model-2026-10-29']));
    w.closeOperatorConsole();
    w.openDrawer('redesign');
  }

  w.drawerCopyRecord();
  await settleUntil(() => { try { return JSON.parse(copied).id === 'redesign'; } catch (e) { return false; } });
  check('copy request JSON carries the live record', JSON.parse(copied).id === 'redesign');

  w.openDrawer('redesign');
  const attemptCopy = d.querySelector('#drawer [data-focus-key="copy-record"]');
  check('the request JSON copy stays the one copy action',
    attemptCopy?.getAttribute('aria-label') === 'copy request JSON');
  attemptCopy?.click();
  await settleUntil(() => { try { return JSON.parse(copied).id === 'redesign'; } catch (e) { return false; } });
  await settleUntil(() => d.getElementById('toast').textContent === 'copied request JSON');
  check('request JSON copy carries the absorbed attempts with the record',
    JSON.parse(copied).attempts?.[0]?.provider_request_id === 'req_att' &&
    d.getElementById('toast').textContent === 'copied request JSON');

  const focusHost = body.querySelector('[data-focus-key="hero-path"]');
  if (focusHost) focusHost.focus();
  w.renderDrawer();
  check('a live repaint restores focus to the same copy control',
    !!d.activeElement && d.activeElement.dataset.focusKey === 'hero-path');

  const focusRow = row('id')?.querySelector('.copy-btn');
  if (focusRow) focusRow.focus();
  w.renderDrawer();
  check('a live repaint restores focus to the same field copy control',
    !!d.activeElement && d.activeElement.dataset.focusKey === 'row:request:id');

  try {
    Object.defineProperty(w.navigator, 'clipboard', {
      configurable: true,
      value: {writeText: async () => { throw new Error('denied'); }},
    });
  } catch (e) {}
  body.querySelector('[data-focus-key="hero-path"]')?.click();
  await settleUntil(() => d.getElementById('toast').textContent === 'copy failed');
  check('a rejected copy reports the failure instead of claiming success',
    d.getElementById('toast').textContent === 'copy failed' &&
    d.getElementById('toast').classList.contains('err'));

  const fallbackBtn = body.querySelector('[data-focus-key="hero-path"]');
  fallbackBtn.focus();
  Object.defineProperty(w.navigator, 'clipboard', {configurable: true, value: undefined});
  Object.defineProperty(d, 'execCommand', {configurable: true, value: () => {
    const area = d.querySelector('textarea[data-copy-fallback]');
    w.__fallbackParent = area && area.parentElement.id;
    return true;
  }});
  const fallbackOk = await w.copyText('insecure-context copy');
  check('the insecure-context copy runs inside the active modal',
    fallbackOk && w.__fallbackParent === 'drawer');
  check('the insecure-context copy returns focus to its trigger',
    fallbackOk && d.activeElement === fallbackBtn);

  const callsBefore = clipboardCalls;
  check('the clipboard stub was exercised by the earlier copies', callsBefore >= 4);
  w.closeDrawer();
  check('closing the inspector clears the page scroll lock and persisted card state',
    !d.documentElement.classList.contains('drawer-open') &&
    !section('Parameters') &&
    body.innerHTML === '' &&
    w.eval('detailCollapsed.size') === 0 &&
    w.eval('detailCodeState.size') === 0 &&
    w.eval('drawerGroup') === 'request');

  const oldInnerWidth = w.innerWidth;
  Object.defineProperty(w, 'innerWidth', {configurable: true, value: 1000});
  Object.defineProperty(d.documentElement, 'clientWidth', {configurable: true, value: 985});
  w.openDrawer('redesign');
  check('opening the drawer reserves the measured scrollbar gutter',
    d.documentElement.style.getPropertyValue('--drawer-gutter') === '15px');
  w.closeDrawer();
  Object.defineProperty(w, 'innerWidth', {configurable: true, value: oldInnerWidth});
  delete d.documentElement.clientWidth;
};
