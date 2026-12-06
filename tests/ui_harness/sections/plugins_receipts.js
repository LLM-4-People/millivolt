// Plugins refusal receipts (H5): every refused mutation replaces the previous
// receipt on #plugin-status, the pane's one live region. Server refusals
// (400/403/404/500) show the server's own text, a malformed 2xx report says
// the action context once, a cancelled 401 prompt shows the 401 answer
// without a retry, a transport failure names the action and the browser's
// reason, and a failed resync after a successful write replaces the success
// receipt. No refusal may reach the shared toast or the console banner as a
// second live region.
const { pluginControlsReady, postsTo } = require('../plugin_fixtures');

// spyToast records every shared-toast call so a scenario can prove the
// refusal stayed on the pane receipt instead of opening a second surface.
function spyToast(sw) {
  const original = sw.toast;
  const calls = [];
  sw.toast = (...args) => { calls.push(args.map(String).join(' ')); return original(...args); };
  return { calls, restore: () => { sw.toast = original; } };
}

module.exports = async function pluginsReceipts(H) {
  const { check, settleUntil, sleep } = H;
  const status = sd => sd.getElementById('plugin-status');

  // ---- a 500 refusal replaces the previous success receipt ----
  {
    const state = { reports: { '/admin/plugins/rollback': { id: 'example-plugin', version: '1.0.0', restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    const spy = spyToast(sw);
    try {
      sd.querySelector('[data-operator="plugin-rollback"]').click();
      await settleUntil(() => status(sd).textContent.includes('Rolled back'));
      check('the staged rollback receipt is warn before the refusal', status(sd).dataset.tone === 'warn');
      state.fail = { route: '/admin/plugins/uninstall', status: 500, error: 'lock document is corrupt' };
      sd.querySelector('[data-operator="plugin-uninstall"]').click();
      await settleUntil(() => status(sd).textContent.includes('lock document is corrupt'));
      check('the 500 refusal replaces the success receipt with the server text alone',
        status(sd).textContent === 'lock document is corrupt' && status(sd).dataset.tone === 'err');
      check('the refusal opens no second live region',
        !spy.calls.some(c => c.includes('lock document is corrupt')) &&
        !sd.getElementById('toast').textContent.includes('lock document is corrupt'));
    } finally { spy.restore(); sw.ocConfirm = originalConfirm; sw.close(); }
  }

  // ---- 403 and 404 refusals show the server text ----
  for (const code of [403, 404]) {
    const state = { fail: { route: '/admin/plugins', status: code, error: 'refusal ' + code } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const spy = spyToast(sw);
    try {
      sd.querySelector('[data-operator="plugin-verify"]').click();
      await settleUntil(() => status(sd).textContent.includes('refusal ' + code));
      check('a ' + code + ' refusal shows the server text on the receipt',
        status(sd).textContent === 'refusal ' + code && status(sd).dataset.tone === 'err');
      check('a ' + code + ' refusal opens no second live region',
        !spy.calls.some(c => c.includes('refusal ' + code)));
    } finally { spy.restore(); sw.close(); }
  }

  // ---- 401 then cancel: the 401 answer lands on the receipt, no retry ----
  {
    const state = { fail: { route: '/admin/plugins', status: 401, error: 'operator token required' } };
    const { sw, sd } = await pluginControlsReady(H, state);
    try {
      sd.querySelector('[data-operator="plugin-verify"]').click();
      await settleUntil(() => { const dlg = sd.getElementById('operator-dialog'); return !!dlg && !dlg.hidden; });
      sd.querySelector('#operator-dialog [data-operator-auth="cancel"]').click();
      await settleUntil(() => status(sd).textContent.includes('operator token required'));
      check('a cancelled 401 prompt shows the 401 server text on the receipt',
        status(sd).textContent === 'operator token required' && status(sd).dataset.tone === 'err');
      const dlg = sd.getElementById('operator-dialog');
      check('the cancelled prompt retries nothing',
        postsTo(state, '/admin/plugins').length === 1 && (!dlg || dlg.hidden));
    } finally { sw.close(); }
  }

  // ---- transport failure names the action and the browser reason ----
  {
    const state = { networkFail: { route: '/admin/plugins/install' } };
    const { sw, sd } = await pluginControlsReady(H, state);
    try {
      sd.getElementById('plugin-source').value = 'github:owner/repo@v1.1.0';
      sd.querySelector('[data-operator="plugin-install-source"]').click();
      await settleUntil(() => status(sd).textContent.includes('Failed to fetch'));
      check('a network refusal names the action and the transport reason',
        status(sd).textContent === 'could not install the plugin - Failed to fetch' &&
        status(sd).dataset.tone === 'err');
    } finally { sw.close(); }
  }

  // ---- a malformed report refusal says the action context once (A2-N1):
  // a 2xx report that fails the shape gate without an error field throws the
  // caller's own context, so the one wording owner must not prepend it to
  // itself. A distinct message keeps the context prefix; a marked server
  // answer keeps its own wording. ----
  {
    let pinReport = { pinned: ['example-plugin.mvplugin'] };
    const state = { reports: { '/admin/plugins': body => body.action === 'verify'
      ? { ok: true, modules: [] } : pinReport } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-operator="plugin-pin"]').click();
      await settleUntil(() => status(sd).dataset.tone === 'err');
      check('a malformed pin report refusal says the action context exactly once',
        status(sd).textContent === 'could not pin the plugins');
      pinReport = { pinned: ['example-plugin.mvplugin'], error: 'the pin list is stale' };
      sd.querySelector('[data-operator="plugin-pin"]').click();
      await settleUntil(() => status(sd).textContent.includes('the pin list is stale'));
      check('a shape refusal with a distinct message keeps the context prefix',
        status(sd).textContent === 'could not pin the plugins - the pin list is stale');
      state.fail = { route: '/admin/plugins', status: 400, error: 'pin file is not configured' };
      sd.querySelector('[data-operator="plugin-pin"]').click();
      await settleUntil(() => status(sd).textContent.includes('pin file is not configured'));
      check('a refusal with distinct server text keeps the server wording alone',
        status(sd).textContent === 'pin file is not configured' && status(sd).dataset.tone === 'err');
    } finally { sw.ocConfirm = originalConfirm; sw.close(); }
  }

  // ---- a 2xx report with a list element that is not an object is refused on
  // the receipt (R12-C1): the success callbacks dereference list elements, so
  // a null element that passed a list-is-array check threw out of the busy
  // gate's finally and left the pane busy with every control disabled. Each
  // of the three list-bearing reports is refused by name, the pane is released
  // and a later action still posts. A non-object element is refused the same
  // way; an empty list and a report that omits an optional list stay valid
  // successes. ----
  const paneState = sd => ({
    busy: sd.getElementById('view-plugins').getAttribute('aria-busy'),
    disabled: sd.querySelectorAll('#view-plugins [data-operator]:disabled').length,
  });
  for (const [kind, element, route, report, control, refusal] of [
    ['verify', 'null', '/admin/plugins', body => body.action === 'verify' ? { ok: false, modules: [null] } : { ok: true, modules: [] },
      'plugin-verify', 'could not verify the plugins'],
    ['inbox failed', 'null', '/admin/plugins/install', { scanned: 1, installed: [], failed: [null], restart_required: false },
      'plugin-inbox', 'could not scan the plugin inbox'],
    ['inbox installed', 'null', '/admin/plugins/install', { scanned: 1, installed: [null], restart_required: false },
      'plugin-inbox', 'could not scan the plugin inbox'],
    ['check', 'null', '/admin/plugins/updates/check', { candidates: [null] },
      'plugin-check', 'could not check for plugin updates'],
    ['verify', 'non-object', '/admin/plugins', body => body.action === 'verify' ? { ok: false, modules: ['x'] } : { ok: true, modules: [] },
      'plugin-verify', 'could not verify the plugins'],
    // An object with a missing field is refused the same way (R13-C2): the
    // callbacks render each element's fields, so a key-less element would
    // print "undefined" on the receipt or the candidate row.
    ['verify', 'missing-field', '/admin/plugins', body => body.action === 'verify' ? { ok: false, modules: [{}] } : { ok: true, modules: [] },
      'plugin-verify', 'could not verify the plugins'],
    ['inbox failed', 'missing-field', '/admin/plugins/install', { scanned: 1, installed: [], failed: [{}], restart_required: false },
      'plugin-inbox', 'could not scan the plugin inbox'],
    ['inbox installed', 'missing-field', '/admin/plugins/install', { scanned: 1, installed: [{}], restart_required: false },
      'plugin-inbox', 'could not scan the plugin inbox'],
    ['check', 'missing-field', '/admin/plugins/updates/check', { candidates: [{}] },
      'plugin-check', 'could not check for plugin updates'],
    ['check', 'source-less', '/admin/plugins/updates/check', { candidates: [{ id: 'example-plugin', current_version: '1.0.0', version: '1.1.0' }] },
      'plugin-check', 'could not check for plugin updates'],
    // The check row renders current_version, so a non-string there is refused
    // before it can print "[object Object]" or a number (R14-C2).
    ['check', 'numeric-current_version', '/admin/plugins/updates/check', { candidates: [{ id: 'example-plugin', current_version: 3, version: '1.1.0', source: 'github:owner/repo@v1.1.0' }] },
      'plugin-check', 'could not check for plugin updates'],
    // The verify receipt prints each failed module's detail, an omitempty
    // string: absent is allowed, a non-string is refused (R14-C2).
    ['verify', 'object-detail', '/admin/plugins', body => body.action === 'verify'
      ? { ok: false, modules: [{ file: 'a.mvplugin', ok: false, detail: { evil: 1 } }] } : { ok: true, modules: [] },
      'plugin-verify', 'could not verify the plugins'],
  ]) {
    const state = { reports: { [route]: report } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-operator="' + control + '"]').click();
      await settleUntil(() => status(sd).dataset.tone === 'err');
      check('a ' + element + ' element in a 2xx ' + kind + ' report is refused on the receipt',
        status(sd).textContent === refusal && status(sd).dataset.tone === 'err');
      check('the ' + kind + ' ' + element + '-element refusal releases the pane',
        paneState(sd).busy === 'false' && paneState(sd).disabled === 0);
      const posted = postsTo(state, '/admin/plugins').length;
      state.reports['/admin/plugins'] = { ok: true, modules: [] };
      sd.querySelector('[data-operator="plugin-verify"]').click();
      await settleUntil(() => status(sd).textContent === 'Verified 0 modules: all ok');
      check('a later verify still posts after the ' + kind + ' ' + element + '-element refusal',
        postsTo(state, '/admin/plugins').length === posted + 1);
    } finally { sw.ocConfirm = originalConfirm; sw.close(); }
  }
  // The update receipt prints from_version and joins capability_changes.added
  // (R14-C2). Each refused report is staged through a check first, because
  // the Update control exists only for a verified candidate.
  for (const [element, report] of [
    ['from_version-less', { id: 'example-plugin', to_version: '1.1.0', restart_required: true }],
    ['object-from_version', { id: 'example-plugin', from_version: { evil: 1 }, to_version: '1.1.0', restart_required: true }],
    ['object-added', { id: 'example-plugin', from_version: '1.0.0', to_version: '1.1.0', restart_required: true, capability_changes: { added: ['a', { evil: 1 }] } }],
    ['numeric-added', { id: 'example-plugin', from_version: '1.0.0', to_version: '1.1.0', restart_required: true, capability_changes: { added: ['a', 3] } }],
  ]) {
    const state = { reports: {
      '/admin/plugins/updates/check': { candidates: [{ id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: 'github:owner/repo@v1.1.0' }] },
      '/admin/plugins/update': report,
    } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-focus-key="check-example-plugin"]').click();
      await settleUntil(() => sd.querySelector('#plugin-candidates [data-operator="plugin-update"]'));
      sd.querySelector('#plugin-candidates [data-operator="plugin-update"]').click();
      await settleUntil(() => status(sd).dataset.tone === 'err');
      check('a ' + element + ' element in a 2xx update report is refused on the receipt',
        status(sd).textContent === 'could not update the plugin' && status(sd).dataset.tone === 'err');
      check('the update ' + element + '-element refusal releases the pane',
        paneState(sd).busy === 'false' && paneState(sd).disabled === 0);
    } finally { sw.ocConfirm = originalConfirm; sw.close(); }
  }
  {
    // The server omits an empty added list (json:"added,omitempty"), so a real
    // success may carry no added key at all.
    const state = { reports: {
      '/admin/plugins/updates/check': { candidates: [{ id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: 'github:owner/repo@v1.1.0' }] },
      '/admin/plugins/update': { id: 'example-plugin', from_version: '1.0.0', to_version: '1.1.0', restart_required: true },
    } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-focus-key="check-example-plugin"]').click();
      await settleUntil(() => sd.querySelector('#plugin-candidates [data-operator="plugin-update"]'));
      sd.querySelector('#plugin-candidates [data-operator="plugin-update"]').click();
      await settleUntil(() => status(sd).textContent === 'Updated example-plugin 1.0.0 → 1.1.0 · restart required to load');
      check('an update report that omits the added list is still a success that releases the pane',
        status(sd).dataset.tone === 'warn' && paneState(sd).busy === 'false' && paneState(sd).disabled === 0);
    } finally { sw.ocConfirm = originalConfirm; sw.close(); }
  }
  // A real element may carry an empty string (the server encodes zero-valued
  // fields without omitempty), so the field rule is a type test, not a
  // non-empty one.
  for (const [kind, route, report, control, expected] of [
    ['verify', '/admin/plugins', { ok: false, modules: [{ file: '', ok: false }] }, 'plugin-verify', 'Verified 1 module: 1 failed ()'],
    ['inbox installed', '/admin/plugins/install', { scanned: 1, installed: [{ id: '', version: '' }], restart_required: false }, 'plugin-inbox', 'Inbox scan: 1 installed, 0 failed of 1 scanned'],
    ['inbox failed', '/admin/plugins/install', { scanned: 1, installed: [], failed: [{ file: '', error: '' }], restart_required: false }, 'plugin-inbox', 'Inbox scan: 0 installed, 1 failed of 1 scanned (: )'],
  ]) {
    const state = { reports: { [route]: report } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-operator="' + control + '"]').click();
      await settleUntil(() => status(sd).textContent === expected);
      check('a ' + kind + ' element with empty string fields is still a success that releases the pane',
        status(sd).textContent === expected && paneState(sd).busy === 'false' && paneState(sd).disabled === 0);
    } finally { sw.ocConfirm = originalConfirm; sw.close(); }
  }
  {
    const state = { reports: { '/admin/plugins': { ok: true, modules: [] } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    try {
      sd.querySelector('[data-operator="plugin-verify"]').click();
      await settleUntil(() => status(sd).textContent === 'Verified 0 modules: all ok');
      check('an empty module list is still a verify success that releases the pane',
        status(sd).dataset.tone === 'ok' && paneState(sd).busy === 'false' && paneState(sd).disabled === 0);
    } finally { sw.close(); }
  }
  {
    // The server omits an empty failed list (json:"failed,omitempty"), so a
    // real success may carry no failed key at all.
    const state = { reports: { '/admin/plugins/install': { scanned: 2, installed: [{ id: 'a', version: '1' }], restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-operator="plugin-inbox"]').click();
      await settleUntil(() => status(sd).textContent.includes('Inbox scan'));
      check('an inbox report that omits the failed list is still a success that releases the pane',
        status(sd).textContent === 'Inbox scan: 1 installed, 0 failed of 2 scanned · restart required to load' &&
        status(sd).dataset.tone === 'warn' && paneState(sd).busy === 'false' && paneState(sd).disabled === 0);
    } finally { sw.ocConfirm = originalConfirm; sw.close(); }
  }

  // ---- a success callback that throws does not leave the pane busy: the
  // callback runs inside the busy gate's own finally, after the gate has
  // settled, so its throw escapes mutateOperator and nothing but
  // pluginMutate's finally repaints the pane. The throw is staged through a
  // list whose second length read throws: the validator reads length once on
  // an empty list, the callback's report.installed.length is the second. ----
  {
    const seen = [];
    const onReject = reason => { seen.push(String((reason && reason.message) || reason)); };
    process.on('unhandledRejection', onReject);
    try {
      const reads = { n: 0 };
      const installed = new Proxy([], { get(target, key) {
        if (key === 'length' && ++reads.n >= 2) throw new Error('staged throw');
        return Reflect.get(target, key);
      } });
      const state = { reports: { '/admin/plugins/install': { scanned: 1, installed, restart_required: false } } };
      const { sw, sd } = await pluginControlsReady(H, state);
      const originalConfirm = sw.ocConfirm;
      sw.ocConfirm = () => Promise.resolve(true);
      try {
        sd.querySelector('[data-operator="plugin-inbox"]').click();
        await sleep(300);
        check('a throwing success callback does not leave the plugin pane busy',
          paneState(sd).busy === 'false' && paneState(sd).disabled === 0);
        // Exactly one rejection, so the handler cannot hide a different one.
        check('the staged throw was the only unhandled rejection', seen.length === 1 && seen[0] === 'staged throw');
      } finally { sw.ocConfirm = originalConfirm; sw.close(); }
    } finally { process.off('unhandledRejection', onReject); }
  }

  // ---- a long server message renders complete on the receipt line ----
  {
    const long = 'the refusal reason is long: ' + 'x'.repeat(400);
    const state = { fail: { route: '/admin/plugins', status: 400, error: long } };
    const { sw, sd } = await pluginControlsReady(H, state);
    try {
      sd.querySelector('[data-operator="plugin-verify"]').click();
      await settleUntil(() => status(sd).textContent.includes('the refusal reason is long'));
      check('a long refusal message renders complete, never truncated',
        status(sd).textContent === long && status(sd).dataset.tone === 'err');
    } finally { sw.close(); }
  }

  // ---- input validation refusals stay on the receipt too ----
  {
    const { sw, sd } = await pluginControlsReady(H, {});
    const spy = spyToast(sw);
    try {
      sd.querySelector('[data-operator="plugin-upload"]').click();
      await settleUntil(() => status(sd).textContent.includes('choose a .mvplugin file first'));
      check('an empty upload refusal lands on the receipt, not a toast',
        status(sd).dataset.tone === 'err' && !spy.calls.some(c => c.includes('choose a .mvplugin file first')));
      sd.querySelector('[data-operator="plugin-install-source"]').click();
      await settleUntil(() => status(sd).textContent.includes('enter a source reference first'));
      check('an empty source refusal replaces the receipt on the same live region',
        status(sd).textContent === 'enter a source reference first' && status(sd).dataset.tone === 'err' &&
        !spy.calls.some(c => c.includes('enter a source reference first')));
    } finally { spy.restore(); sw.close(); }
  }

  // ---- a failed resync replaces the success receipt it follows ----
  {
    const state = {
      reports: { '/admin/plugins/rollback': { id: 'example-plugin', version: '1.0.0', restart_required: true } },
      fail: { route: '/admin/plugins', status: 500, error: 'status read failed' },
    };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-operator="plugin-rollback"]').click();
      await settleUntil(() => status(sd).textContent.includes('status read failed'));
      check('a failed resync replaces the success receipt with the read failure',
        status(sd).textContent === 'status read failed' && status(sd).dataset.tone === 'err' &&
        !status(sd).textContent.includes('Rolled back'));
      await sleep(20);
    } finally { sw.ocConfirm = originalConfirm; sw.close(); }
  }
};