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