// test 7c: the 5s tick IS the SSE fallback - a cursor-resumed bootstrap
// Extracted from the inline suite without changing order, labels or state.
module.exports = async function selectionDrawer(H) {
  const {check, d, fire, mkRec, rows, settleUntil, w} = H;
  const state = H.state;

  // A repaint can replace a control between the query and the press, so a press
  // waits for its node first.
  const clickWait = async sel => {
    await settleUntil(() => !!d.querySelector(sel));
    d.querySelector(sel).click();
  };

  // ---- test 7c: the 5s tick IS the SSE fallback - a cursor-resumed bootstrap
  // folds missed records exactly like the stream does, and replay-tolerant
  // delivery (the same record twice) must not duplicate the row.
  const origTick = w.fetch;
  w.fetch = (url) => {
    const u = String(url);
    if (u.includes('/metrics/bootstrap')) {
      state.bootURL = u;
      const fp = state.fullPayload;
      const since = new URL(url, 'http://x').searchParams.get('since');
      const recs = since ? fp.records.filter(r => r.__seq > Number(since)) : fp.records;
      return Promise.resolve({ ok: true, json: async () => ({
        records: JSON.parse(JSON.stringify(recs)),
        counters: fp.counters, seq: fp.seq,
        feed_id: fp.feed_id, incremental: !!since,
      }) });
    }
    return origTick(url);
  };
  state.fullPayload = { feed_id: 'feedB', seq: 4,
    records: [{ ...mkRec('fresh4', 200, 1700000103000), __seq: 4 }],
    counters: { in_flight: 0, total_requests: 4, total_errors: 0 } };
  // Await the page's own fetch and then its painted end state instead of a
  // fixed sleep: under load the fold landed after 20 ms and failed the check
  // while the next assertion 20 ms later passed. Capture the URL synchronously
  // so the check pins this call, not whatever fetch ran last.
  const resume = w.eval("fetchBootstrap('resume')");
  const resumeURL = state.bootURL;
  await resume;
  await settleUntil(() => rows().length === 4 && rows()[0].dataset.id === 'fresh4');
  check('tick resume URL carries since + feed', resumeURL.includes('since=3') && resumeURL.includes('feed=feedB'));
  check('tick resume folds the missed record once', rows().length === 4 && rows()[0].dataset.id === 'fresh4');
  await w.eval("fetchBootstrap('resume')"); // already held: the fold must tolerate the replay
  // Drain any live render the replay fold scheduled before asserting: a
  // wrongly re-added record bumps the data revision and paints on the next
  // rAF, which must finish before the no-duplicate check can see it.
  await settleUntil(() => !w.eval('_renderQueued') && !w.eval('_renderDirty'));
  check('tick replay of the same record never duplicates the row', rows().length === 4);
  w.fetch = origTick;
  w.eval('armDashboardTicks()');

  // ---- test 7d: selection identity survives re-render ticks ----
  // The drawer's selection (drawerId) owns both the drawer's content and
  // the row highlight. Two re-render paths must keep the selection on the
  // same request: the lifecycle finalization that replaces the selected
  // row's own DOM node in place, and the full resync (renderAll re-renders
  // drawer AND log together).
  {
    const expandingRows = () => [...d.querySelectorAll('#tbl-requests tr.exp-row')]
      .filter(tr => tr.classList.contains('expanding'));
    const selRec = { ...mkRec('sel-live', 200, 1700000104000) };
    delete selRec.status_code;
    fire('begin', { record: selRec, in_flight: 1 });
    // The begin upsert schedules the coalesced rAF render that paints the
    // row itself; the pending-row template never carries the expanding
    // class (that is the drawer-selection highlight, painted
    // synchronously by openDrawer on the next line and proven by the
    // check after it). Poll for the painted row, not the highlight.
    await settleUntil(() => !!d.querySelector('#tbl-requests tr.exp-row[data-id="sel-live"]'));
    w.openDrawer('sel-live');
    check('opening a request row selects it in the drawer and highlights exactly its row',
      d.getElementById('drawer').classList.contains('open') &&
        d.getElementById('drawer-body').textContent.includes('sel-live') &&
        expandingRows().length === 1 && expandingRows()[0].dataset.id === 'sel-live');
    const nodeBefore = d.querySelector('#tbl-requests tr.exp-row[data-id="sel-live"]');
    fire('end', { record: { ...mkRec('sel-live', 200, 1700000104000), duration_ms: 999 }, in_flight: 0 });
    // The end upsert schedules the coalesced rAF pass that replaces the
    // row's node group in place; poll for the flushed end state (a fresh
    // node that keeps the expanding highlight).
    await settleUntil(() => {
      const n = d.querySelector('#tbl-requests tr.exp-row[data-id="sel-live"]');
      return !!n && n !== nodeBefore && n.classList.contains('expanding');
    });
    const nodeAfter = d.querySelector('#tbl-requests tr.exp-row[data-id="sel-live"]');
    check('the selected row keeps its highlight when its own node is re-rendered',
      nodeBefore && nodeAfter && nodeBefore !== nodeAfter &&
        nodeAfter.classList.contains('expanding') &&
        expandingRows().length === 1 && expandingRows()[0].dataset.id === 'sel-live' &&
        d.getElementById('drawer').classList.contains('open'));
    fire('snapshot', { feed_id: 'feedB', seq: 4, incremental: false,
      records: [mkRec('fresh1', 200, 1700000100000), mkRec('fresh2', 200, 1700000101000),
        mkRec('fresh3', 200, 1700000102000), mkRec('fresh4', 200, 1700000103000),
        { ...mkRec('sel-live', 200, 1700000104000), duration_ms: 999 }],
      counters: { in_flight: 0, total_requests: 5, total_errors: 0 } });
    check('a full resync re-renders drawer and log from the same selection identity',
      await settleUntil(() => d.getElementById('drawer').classList.contains('open') &&
        d.getElementById('drawer-body').textContent.includes('sel-live') &&
        d.getElementById('drawer-body').textContent.includes('999ms') &&
        expandingRows().length === 1 && expandingRows()[0].dataset.id === 'sel-live'));
    w.closeDrawer();
  }

  // ---- test 7e: attempt metadata parity in the drawer ----
  // Absorbed attempts store the same upstream information as the final
  // response; the attempt log shows each attempt's own provider request id,
  // the matching key between a provider-side failure report and the exact
  // absorbed attempt. Attempts without one (transport failures) render no
  // empty req span.
  {
    const atts = [
      { status_code: 502, error_type: 'bad_gateway', error_msg: 'upstream overloaded',
        provider_request_id: 'req_meta_1', at: new Date(1700000104500).toISOString() },
      { status_code: 0, error_type: 'transport', error_msg: 'connection reset',
        at: new Date(1700000104800).toISOString() },
    ];
    fire('end', { record: { ...mkRec('att-meta', 200, 1700000104000), retries: 2, attempts: atts }, in_flight: 0 });
    await settleUntil(() => !!d.querySelector('#tbl-requests tr.exp-row[data-id="att-meta"]:not(.retry-sub)'));
    w.openDrawer('att-meta');
    const attRows = [...d.querySelectorAll('.attempt-link')];
    check('the drawer attempt log renders the absorbed attempts with their own provider request ids',
      d.getElementById('drawer').classList.contains('open') &&
        attRows.length === 2 &&
        attRows[0].textContent.includes('502') &&
        attRows[0].textContent.includes('req req_meta_1') &&
        attRows[1].textContent.includes('transport'));
    check('an attempt without a provider request id renders no empty req span',
      !attRows[1].textContent.includes('· req'));
    w.closeDrawer();
  }

  // ---- test 7f: absorbed attempts are inline disclosures ----
  // Clicking an absorbed attempt (in the drawer or a log retry-sub row)
  // expands THAT attempt in place. It never replaces the request drawer and
  // never opens a second view: the full provider message and the per-attempt
  // facts belong to the request already on screen.
  {
    const atts = [
      { status_code: 502, error_type: 'bad_gateway', error_code: 'overloaded',
        error_msg: 'upstream overloaded', retry_after_ms: 1260,
        at: new Date(1700000104500).toISOString(),
        provider_request_id: 'req_meta_1', provider_server: 'srv-a.example',
        provider_model: 'm-upstream', processing_ms: 45,
        rate_limit_remaining: 12, rate_limit_limit: 100,
        response_headers: {'x-request-id': ['req_meta_1'], 'retry-after': ['2']} },
      { status_code: 429, error_type: 'rate_limit', error_msg: 'slow down',
        at: new Date(1700000104800).toISOString() },
    ];
    fire('end', { record: { ...mkRec('att-open', 200, 1700000104000), retries: 2, attempts: atts,
      prompt_preview: 'PROMPT-PREVIEW-7F', response_preview: 'RESPONSE-PREVIEW-7F' }, in_flight: 0 });
    await settleUntil(() => !!d.querySelector('#tbl-requests tr.exp-row[data-id="att-open"]:not(.retry-sub)'));
    w.openDrawer('att-open');
    const title = () => d.getElementById('drawer-title').textContent;
    const bodyText = () => d.getElementById('drawer-body').textContent;
    const links = () => [...d.querySelectorAll('.attempt-link[data-attempt-toggle]')];
    const back = () => d.getElementById('drawer-back');
    const attemptBody = link => d.getElementById(link.getAttribute('aria-controls'));
    check('absorbed attempts are disclosures in the request, never a second drawer view',
      links().length === 2 && !back() && !title().includes('attempt'));
    check('every absorbed attempt shows its full provider message immediately',
      links()[0].querySelector('.attempt-msg')?.textContent === 'upstream overloaded' &&
      links()[1].querySelector('.attempt-msg')?.textContent === 'slow down' &&
      links()[0].querySelector('.attempt-head')?.textContent.includes('bad_gateway') &&
      links()[0].querySelector('.attempt-head')?.textContent.includes('code overloaded'));
    check('the attempt disclosure starts collapsed',
      links().every(l => l.getAttribute('aria-expanded') === 'false' &&
        attemptBody(l)?.hidden === true));
    links()[0].click();
    const attRow = (root, k) => [...root.querySelectorAll('.detail-kv')]
      .find(el => el.querySelector('.k')?.textContent === k)?.closest('.detail-kv');
    check('opening an attempt shows its retained facts inline',
      links()[0].getAttribute('aria-expanded') === 'true' &&
      attemptBody(links()[0])?.hidden === false &&
      attRow(attemptBody(links()[0]), 'status')?.querySelector('.v')?.textContent === '502' &&
      attRow(attemptBody(links()[0]), 'type')?.querySelector('.v')?.textContent === 'bad_gateway' &&
      attRow(attemptBody(links()[0]), 'code')?.querySelector('.v')?.textContent === 'overloaded' &&
      attRow(attemptBody(links()[0]), 'retry-after')?.querySelector('.v')?.textContent === '1.26s' &&
      attRow(attemptBody(links()[0]), 'provider request id')?.querySelector('.v')?.textContent === 'req_meta_1' &&
      attRow(attemptBody(links()[0]), 'server')?.querySelector('.v')?.textContent === 'srv-a.example' &&
      attRow(attemptBody(links()[0]), 'model (upstream)')?.querySelector('.v')?.textContent === 'm-upstream' &&
      attRow(attemptBody(links()[0]), 'processing')?.querySelector('.v')?.textContent === '45 ms' &&
      attRow(attemptBody(links()[0]), 'rate remaining')?.querySelector('.v')?.textContent === '12' &&
      attRow(attemptBody(links()[0]), 'rate limit')?.querySelector('.v')?.textContent === '100');
    check('the attempt body carries its own sorted response headers',
      (() => {
        const root = attemptBody(links()[0]);
        const keys = [...root.querySelectorAll('.detail-kv .k')].map(k => k.textContent);
        return keys.includes('retry-after') && keys.includes('x-request-id') &&
          keys.indexOf('retry-after') < keys.indexOf('x-request-id');
      })());
    check('the request context and previews stay visible while an attempt is open',
      bodyText().includes('PROMPT-PREVIEW-7F') && bodyText().includes('RESPONSE-PREVIEW-7F'));
    links()[0].click();
    check('closing the attempt restores the compact retry timeline',
      links()[0].getAttribute('aria-expanded') === 'false' &&
      attemptBody(links()[0])?.hidden === true);
    // The arrows disable at the ends of the visible window instead of dying
    // silently, and a scope change that hides the open record says so and
    // offers the way back.
    {
      const firstId = rows()[0].dataset.id;
      const lastId = rows()[rows().length - 1].dataset.id;
      w.openDrawer(firstId);
      check('the newer arrow disables on the newest record',
        d.getElementById('drawer-prev').disabled && !d.getElementById('drawer-next').disabled);
      w.openDrawer(lastId);
      check('the older arrow disables on the oldest record',
        d.getElementById('drawer-next').disabled && !d.getElementById('drawer-prev').disabled);
      w.openDrawer(firstId);
      w.navigateTo([{ dim: 'provider', id: 'no-such-provider.example' }]);
      await settleUntil(() => /Not in the current scope/.test(d.getElementById('drawer-body').textContent));
      check('an out-of-scope record says so and disables both arrows',
        !!d.querySelector('#drawer-body [data-drawer-scope]') &&
        d.getElementById('drawer-prev').disabled && d.getElementById('drawer-next').disabled);
      await clickWait('#drawer-body [data-drawer-scope]');
      await settleUntil(() => !!d.querySelector(`#tbl-requests tr.exp-row[data-id="${firstId}"]`));
      check('the way back restores the record to the window and the arrows with it',
        !/Not in the current scope/.test(d.getElementById('drawer-body').textContent) &&
        !w.eval('explorerState().filters.length'));
      w.closeDrawer();
    }

    // The log retry-sub rows are inline disclosures too: clicking one expands
    // its full message and attempt facts without opening the drawer.
    await clickWait('.retry-toggle[data-retry-for="att-open"]');
    const subRows = () => [...d.querySelectorAll('tr.retry-sub[data-retry-of="att-open"]')];
    check('the retry-sub rows carry their own attempt key', subRows().length === 2 &&
      subRows().every(row => row.dataset.attemptKey && !row.hidden));
    const subRow = subRows()[1];
    check('a retry-sub row is announced as a disclosure naming its attempt, time, status and message',
      !!subRow && subRow.getAttribute('role') === 'button' && subRow.tabIndex === 0 &&
      subRow.getAttribute('aria-expanded') === 'false' &&
      /^show attempt 2 details for rate_limit at \d[^ ]* [AP]M - /.test(subRow.getAttribute('aria-label') || ''));
    check('a retry sub-row spans the full request column count',
      !!subRow && [...subRow.cells].reduce((sum, cell) => sum + cell.colSpan, 0) === w.eval('REQ_COLS'));
    subRow.click();
    check('clicking a retry-sub row expands it in place and leaves the drawer closed',
      subRow.classList.contains('open') && subRow.getAttribute('aria-expanded') === 'true' &&
      d.getElementById('drawer').hidden === true);
    check('the expanded sub-row reveals the full message',
      subRow.querySelector('.retry-sub-text')?.textContent === 'slow down');
    subRows()[0].click();
    check('a second sub-row opens with its provider facts and full message',
      subRows()[0].classList.contains('open') &&
      subRows()[0].querySelector('.retry-sub-text')?.textContent === 'upstream overloaded' &&
      subRows()[0].querySelector('.retry-sub-extra')?.textContent.includes('req_meta_1') &&
      subRows()[0].querySelector('.retry-sub-extra')?.textContent.includes('retry-after 1.26s'));
    subRows()[0].click();
    check('a second click closes the inline attempt',
      !subRows()[0].classList.contains('open') &&
      subRows()[0].getAttribute('aria-expanded') === 'false');
    d.querySelector('#tbl-requests tr.exp-row[data-id="att-open"]:not(.retry-sub)').click();
    check('clicking the parent row still opens the parent detail',
      d.getElementById('drawer').classList.contains('open') && !back() &&
      !title().includes('attempt') && bodyText().includes('PROMPT-PREVIEW-7F'));
    // An open attempt survives a wholesale record replacement: the state is
    // keyed by (request id, attempt index), and attempts are append-only.
    links()[0].click();
    fire('snapshot', { feed_id: 'feedB', seq: 6, incremental: false,
      records: [mkRec('fresh1', 200, 1700000100000), mkRec('fresh2', 200, 1700000101000),
        mkRec('fresh3', 200, 1700000102000), mkRec('fresh4', 200, 1700000103000),
        { ...mkRec('sel-live', 200, 1700000104000), duration_ms: 999 },
        { ...mkRec('att-open', 200, 1700000104000), retries: 3,
          attempts: [...atts.map(a => ({ ...a })),
            { status_code: 500, error_type: 'server_error', at: new Date(1700000105100).toISOString() }],
          prompt_preview: 'PROMPT-PREVIEW-7F', response_preview: 'RESPONSE-PREVIEW-7F' }],
      counters: { in_flight: 0, total_requests: 6, total_errors: 0 } });
    check('an open attempt survives a wholesale record replacement',
      await settleUntil(() => links().length === 3 &&
        links()[0].getAttribute('aria-expanded') === 'true' &&
        attemptBody(links()[0])?.hidden === false &&
        bodyText().includes('req_meta_1') && !title().includes('attempt')));
    d.dispatchEvent(new w.KeyboardEvent('keydown', { key: 'Escape' }));
    check('Escape closes the drawer and clears every inline attempt',
      d.getElementById('drawer').hidden && w.eval('drawerId') === null &&
      w.eval('detailAttemptOpen.size') === 0);
    w.openDrawer('att-open');
    links()[0].click();
    d.getElementById('drawer-next').click();
    check('drawer navigation starts the next request with its attempts collapsed',
      !title().includes('attempt') && bodyText().includes('sel-live') &&
      bodyText().includes('999ms') && !bodyText().includes('req_meta_1'));
    w.closeDrawer();
    check('closing the drawer releases the inline attempt state',
      d.getElementById('drawer').hidden && w.eval('drawerId') === null &&
      w.eval('detailAttemptOpen.size') === 0);
  }

  // ---- test 7g: the attempt pill class unification ----
  // A degenerate absorbed attempt - an HTTP 200 that still carried an
  // error payload and was retried - must wear the same pill class on
  // every surface: the class computation is one owner (attemptPillClass),
  // so the drawer's retry list, the attempt view and the log sub-row can
  // never disagree about what a 1xx-3xx failure looks like.
  {
    const atts = [
      { status_code: 200, error_type: 'upstream_error', error_msg: 'degenerate 200 with an error payload',
        at: new Date(1700000104500).toISOString() },
    ];
    fire('end', { record: { ...mkRec('att-200', 200, 1700000104000), retries: 1, attempts: atts }, in_flight: 0 });
    await settleUntil(() => !!d.querySelector('#tbl-requests tr.exp-row[data-id="att-200"]:not(.retry-sub)'));
    w.openDrawer('att-200');
    const listPill = d.querySelector('.attempt-link .pill');
    check('the drawer retry list classes the degenerate 200 attempt warn',
      listPill.classList.contains('warn') && !listPill.classList.contains('err'));
    await clickWait('.attempt-link');
    const viewPill = [...d.querySelectorAll('#drawer-body .detail-kv')]
      .find(el => el.querySelector('.k')?.textContent === 'status')?.querySelector('.v .pill');
    check('the attempt view status pill wears the same class',
      viewPill && viewPill.classList.contains('warn') && !viewPill.classList.contains('err'));
    w.closeDrawer();
    await clickWait('.retry-toggle[data-retry-for="att-200"]');
    const subPill = d.querySelector('tr.retry-sub[data-retry-of="att-200"] .pill');
    check('the log sub-row pill wears the same shared class',
      subPill && subPill.classList.contains('warn') && !subPill.classList.contains('err'));
  }


  // ---- test 7h: in-band upstream entries are health evidence, not retries ----
  // A committed keepalive 200 can hide an upstream 429; the record keeps it as
  // an in_band attempt entry so the health predicates see the real status. No
  // retry disclosure may present it as an absorbed retry.
  {
    const atts = [
      { status_code: 502, error_type: 'bad_gateway', error_msg: 'upstream overloaded',
        at: new Date(1700000104500).toISOString() },
      { status_code: 429, error_type: 'rate_limit_error', error_msg: 'slow down', in_band: true,
        at: new Date(1700000104800).toISOString() },
    ];
    fire('end', { record: { ...mkRec('att-inband', 200, 1700000104000),
      in_band_status: 429, error_type: 'rate_limit_error', error_msg: 'slow down', retries: 1, attempts: atts }, in_flight: 0 });
    await settleUntil(() => !!d.querySelector('#tbl-requests tr.exp-row[data-id="att-inband"]:not(.retry-sub)'));
    const row = d.querySelector('#tbl-requests tr.exp-row[data-id="att-inband"]:not(.retry-sub)');
    const toggle = row && row.querySelector('.retry-toggle');
    check('an in-band entry does not inflate the retry badge',
      !!toggle && toggle.textContent.includes('1') && !toggle.textContent.includes('2'));
    w.openDrawer('att-inband');
    const links = [...d.querySelectorAll('.attempt-link[data-attempt-toggle]')];
    check('the drawer retry list has one disclosure at the original index',
      links.length === 1 && links[0].dataset.attemptToggle === '0');
    const retrySection = [...d.querySelectorAll('#drawer-body .detail-section')]
      .find(s => s.querySelector('h4')?.textContent.startsWith('Retry attempts'));
    check('the drawer retry section lists only the real retry',
      !!retrySection && retrySection.querySelectorAll('.attempt-link').length === 1);
    w.closeDrawer();
    const toggleAgain = d.querySelector('#tbl-requests tr.exp-row[data-id="att-inband"]:not(.retry-sub) .retry-toggle');
    if (toggleAgain) toggleAgain.click();
    const subs = [...d.querySelectorAll('tr.retry-sub[data-retry-of="att-inband"]')];
    check('the log expands one retry sub-row with its original attempt key',
      subs.length === 1 && subs[0].dataset.attemptKey.endsWith(':0') && subs[0].hidden === false);
  }
};
