// Plugins management mutations driven through the real controls and the shared
// operator gates: request payloads, the double-click busy gate, destructive
// confirmations, the update capability allowance, revision gating, post-state
// rendering and the restart badge. fetch is mocked; ocConfirm is stubbed per
// scenario exactly as the delegated-actions section does.
const { pluginDocFixture, neutralModule, pluginControlsReady, postsTo } = require('../plugin_fixtures');

const installReport = { id: 'example-plugin', version: '1.1.0', archive: 'example-plugin.mvplugin', archive_sha256: 'a'.repeat(64), signature: 'sig', pin: 'pin', restart_required: true };

module.exports = async function pluginsMutations(H) {
  const { check, settleUntil, sleep } = H;

  // ---- install from source: payload, receipt, restart badge, post-state ----
  {
    const state = { reports: { '/admin/plugins/install': installReport } };
    const { sw, sd } = await pluginControlsReady(H, state);
    sd.getElementById('plugin-source').value = 'github:owner/repo@v1.1.0';
    sd.querySelector('[data-operator="plugin-install-source"]').click();
    await settleUntil(() => postsTo(state, '/admin/plugins/install').length === 1);
    const post = postsTo(state, '/admin/plugins/install')[0];
    check('install from source posts exactly the source reference',
      post.body.source === 'github:owner/repo@v1.1.0' && post.headers['Content-Type'] === 'application/json');
    await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('Installed example-plugin v1.1.0'));
    check('the install receipt carries the restart truth',
      sd.getElementById('plugin-status').textContent.includes('restart required to load') &&
      sd.getElementById('plugin-status').dataset.tone === 'warn');
    // The post-mutation resync re-reads the document and renders the new state.
    state.doc = pluginDocFixture({ status: { modules: [neutralModule('example-plugin', { version: '1.1.0' })] } });
    await settleUntil(() => sd.querySelector('.plug-module .plug-ver').textContent === 'v1.1.0');
    check('the post-state resync renders the installed version', !!sd.querySelector('.plug-module'));
    sw.close();
  }

  // ---- inbox install: the shared confirmation names the directory; cancel
  // posts nothing, confirm posts once ----
  {
    const state = { reports: { '/admin/plugins/install': { scanned: 2, installed: [installReport], failed: [{ file: 'bad.mvplugin', error: 'invalid filename' }], restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const trigger = sd.querySelector('[data-operator="plugin-inbox"]');
    check('the inbox trigger names the install, not a read-only scan',
      trigger.textContent === 'Install from inbox');
    trigger.click();
    const asked = await settleUntil(() => !!sd.getElementById('oc-confirm-dialog'));
    const dlg = sd.getElementById('oc-confirm-dialog');
    check('the inbox install opens the shared confirmation naming the configured directory and the bulk cap',
      asked && !!dlg && dlg.querySelector('.oc-confirm-body').textContent.includes('/inbox') &&
      dlg.querySelector('.oc-confirm-body').textContent.includes('16'));
    check('the confirmation is titled and verbed as an install',
      !!dlg && dlg.querySelector('#oc-confirm-title').textContent === 'Install from inbox' &&
      dlg.querySelector('[data-oc-confirm="ok"]').textContent === 'Install');
    if (dlg) dlg.querySelector('[data-oc-confirm="cancel"]').click();
    await settleUntil(() => !sd.getElementById('oc-confirm-dialog'));
    check('a cancelled inbox install posts nothing', postsTo(state, '/admin/plugins/install').length === 0);
    trigger.click();
    await settleUntil(() => !!sd.getElementById('oc-confirm-dialog'));
    const dlg2 = sd.getElementById('oc-confirm-dialog');
    if (dlg2) dlg2.querySelector('[data-oc-confirm="ok"]').click();
    await settleUntil(() => postsTo(state, '/admin/plugins/install').length === 1);
    check('a confirmed inbox install posts the install_inbox action exactly once',
      postsTo(state, '/admin/plugins/install').length === 1 &&
      postsTo(state, '/admin/plugins/install')[0].body.action === 'install_inbox');
    await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('Inbox scan'));
    check('the inbox receipt counts installed/failed/scanned and names the failure',
      sd.getElementById('plugin-status').textContent.includes('1 installed, 1 failed of 2 scanned') &&
      sd.getElementById('plugin-status').textContent.includes('bad.mvplugin: invalid filename'));
    check('a failed inbox receipt is err even when a restart is pending, and keeps the restart truth',
      sd.getElementById('plugin-status').dataset.tone === 'err' &&
      sd.getElementById('plugin-status').textContent.includes('restart required to load'));
    sw.close();
  }

  // ---- the bulk cap is the server's inbox_cap fact, never a hand copy
  // (V-FN2). The default fixture keeps the server's 16, so the copy row above
  // pins the shipped value; these rows prove the copy follows the document:
  // a cap of 7 reads 7, and a malformed cap omits the clause instead of
  // inventing a number. ----
  {
    for (const row of [{ cap: 7, present: true }, { cap: 0, present: false }]) {
      const state = { doc: pluginDocFixture({ config: { inbox_cap: row.cap } }) };
      const { sw, sd } = await pluginControlsReady(H, state);
      sd.querySelector('[data-operator="plugin-inbox"]').click();
      const asked = await settleUntil(() => !!sd.getElementById('oc-confirm-dialog'));
      const body = asked ? sd.querySelector('#oc-confirm-dialog .oc-confirm-body').textContent : '';
      check('the inbox dialog bulk cap follows the server document (cap ' + row.cap + ')',
        asked && (row.present
          ? body.includes('The inbox is refused when it holds more than ' + row.cap + ' entries, so nothing is staged')
          : !body.includes('entries') && body.includes('They load after a process restart.')));
      sw.close();
    }
  }

  // ---- R6-C7: the dialog states the scan gate the server enforces (the whole
  // inbox is refused above the cap, so nothing is staged), never the
  // "up to N packages can be staged" bound the server does not have. ----
  {
    const state = { doc: pluginDocFixture({ config: { inbox_cap: 16 } }) };
    const { sw, sd } = await pluginControlsReady(H, state);
    sd.querySelector('[data-operator="plugin-inbox"]').click();
    const asked = await settleUntil(() => !!sd.getElementById('oc-confirm-dialog'));
    const body = asked ? sd.querySelector('#oc-confirm-dialog .oc-confirm-body').textContent : '';
    check('the inbox dialog states the refusal above the cap and no "staged at once" bound',
      asked && !/staged at once/.test(body) &&
      body.includes('The inbox is refused when it holds more than 16 entries, so nothing is staged'));
    sw.close();
  }

  // ---- receipt tone is the outcome: clean ok, failed err, never success green ----
  {
    let inboxReport = { scanned: 1, installed: [installReport], failed: [], restart_required: false };
    const state = { reports: { '/admin/plugins/install': () => inboxReport } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const status = () => sd.getElementById('plugin-status');
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    sd.querySelector('[data-operator="plugin-inbox"]').click();
    await settleUntil(() => status().textContent.includes('Inbox scan'));
    check('a clean inbox receipt without a restart stays ok', status().dataset.tone === 'ok');
    inboxReport = { scanned: 2, installed: [installReport], failed: [{ file: 'bad.mvplugin', error: 'invalid filename' }], restart_required: false };
    sd.querySelector('[data-operator="plugin-inbox"]').click();
    await settleUntil(() => status().textContent.includes('bad.mvplugin'));
    check('a failed inbox receipt without a restart is err, not success green', status().dataset.tone === 'err');
    const errProbe = sd.createElement('span');
    errProbe.style.color = 'var(--err)';
    const okProbe = sd.createElement('span');
    okProbe.style.color = 'var(--ok)';
    sd.body.append(errProbe, okProbe);
    check('the err tone paints the established error ink, never the ok ink',
      sw.getComputedStyle(status()).color === sw.getComputedStyle(errProbe).color &&
      sw.getComputedStyle(status()).color !== sw.getComputedStyle(okProbe).color);
    errProbe.remove();
    okProbe.remove();
    sw.ocConfirm = originalConfirm;
    sw.close();
  }

  // ---- multipart upload: a real file part ----
  {
    const state = { reports: { '/admin/plugins/install': installReport } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const input = sd.getElementById('plugin-file');
    const file = new sw.File(['package-bytes'], 'example.mvplugin', { type: 'application/octet-stream' });
    Object.defineProperty(input, 'files', { value: [file], configurable: true });
    sd.querySelector('[data-operator="plugin-upload"]').click();
    await settleUntil(() => postsTo(state, '/admin/plugins/install').length === 1);
    const body = postsTo(state, '/admin/plugins/install')[0].body;
    check('upload posts a multipart form with the file part',
      body instanceof sw.FormData && body.get('file') && body.get('file').name === 'example.mvplugin');
    await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('Installed'));
    sw.close();
  }

  // ---- double-click busy gate fires once ----
  {
    let release;
    const hold = new Promise(r => { release = r; });
    const state = { hold, reports: { '/admin/plugins/rollback': { id: 'example-plugin', version: '1.0.0', restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      const btn = sd.querySelector('[data-operator="plugin-rollback"]');
      btn.click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      check('the first rollback click disables the controls while busy',
        sd.querySelector('[data-operator="plugin-rollback"]').disabled === true);
      sd.querySelector('[data-operator="plugin-rollback"]').click();
      await sleep(20);
      check('a second click on the disabled control posts nothing',
        postsTo(state, '/admin/plugins/rollback').length === 1);
      // The shared busy gate itself refuses a concurrent write and names it.
      const refused = await sw.mutateOperator('plugins', { id: 'example-plugin' }, null,
        { route: '/admin/plugins/rollback', valid: st => !!st && typeof st.id === 'string' });
      check('the shared busy gate fires once and names the in-flight change',
        refused === false && postsTo(state, '/admin/plugins/rollback').length === 1 &&
        sd.getElementById('toast').textContent.includes('still in flight'));
      // Through the plugin write path the same refusal lands on the pane's
      // receipt, not the shared toast (H5): one live region per surface.
      sw.pluginVerify();
      await sleep(10);
      check('the plugin-path busy refusal replaces the receipt and posts nothing',
        sd.getElementById('plugin-status').textContent.includes('the plugin change is still in flight') &&
        sd.getElementById('plugin-status').dataset.tone === 'err' &&
        postsTo(state, '/admin/plugins').length === 0);
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false);
      check('the controls re-enable once the mutation settles',
        sd.querySelector('[data-operator="plugin-rollback"]').disabled === false);
    } finally { sw.ocConfirm = originalConfirm; }
    sw.close();
  }

  // ---- rollback and uninstall are confirmed; cancel posts nothing ----
  {
    for (const spec of [
      { action: 'plugin-rollback', route: '/admin/plugins/rollback', report: { id: 'example-plugin', version: '1.0.0', restart_required: true }, receipt: 'Rolled back example-plugin to v1.0.0', suffix: 'restart required to load' },
      { action: 'plugin-uninstall', route: '/admin/plugins/uninstall', report: { id: 'example-plugin', restart_required: true }, receipt: 'Uninstalled example-plugin', suffix: 'restart required to unload the running module' },
    ]) {
      const state = { reports: { [spec.route]: spec.report } };
      const { sw, sd } = await pluginControlsReady(H, state);
      const originalConfirm = sw.ocConfirm;
      let asked = null;
      sw.ocConfirm = opts => { asked = opts; return Promise.resolve(false); };
      try {
        sd.querySelector(`[data-operator="${spec.action}"]`).click();
        await sleep(30);
        check(spec.action + ' asks for confirmation before posting',
          !!asked && asked.danger === true && postsTo(state, spec.route).length === 0);
        sw.ocConfirm = () => Promise.resolve(true);
        sd.querySelector(`[data-operator="${spec.action}"]`).click();
        await settleUntil(() => postsTo(state, spec.route).length === 1);
        check(spec.action + ' posts the module id only after confirmation',
          postsTo(state, spec.route)[0].body.id === 'example-plugin');
        await settleUntil(() => sd.getElementById('plugin-status').textContent.includes(spec.receipt));
        check(spec.action + ' receipt carries the action-specific restart truth',
          sd.getElementById('plugin-status').textContent.includes(spec.suffix));
      } finally { sw.ocConfirm = originalConfirm; }
      sw.close();
    }
  }

  // ---- retained rollback direction owns the confirmation and receipt words;
  // the endpoint stays rollback while the server names roll-forward or a
  // neutral same-version archive switch explicitly. ----
  {
    for (const row of [
      { direction: 'rollback', label: 'Roll back', title: 'Roll back plugin', receipt: 'Rolled back', restart: false },
      { direction: 'rollforward', label: 'Roll forward', title: 'Roll forward plugin', receipt: 'Rolled forward', restart: true },
      { direction: 'switch', label: 'Switch archive', title: 'Switch plugin archive', receipt: 'Switched archive', restart: true },
    ]) {
      const doc = pluginDocFixture({ installs: [{
        id: 'example-plugin', version: '1.0.0', source: 'github:owner/repo@v1.0.0',
        loaded: true, loaded_version: '1.0.0', staged: '', rollback_available: true,
        rollback_direction: row.direction, rollback_version: '1.0.0',
        rollback_archive_sha256: 'b'.repeat(64), rollback_restart_required: row.restart,
      }] });
      const state = { doc, reports: { '/admin/plugins/rollback': { id: 'example-plugin', version: '1.0.0', restart_required: row.restart } } };
      const { sw, sd } = await pluginControlsReady(H, state);
      const originalConfirm = sw.ocConfirm;
      let asked = null;
      sw.ocConfirm = opts => { asked = opts; return Promise.resolve(true); };
      try {
        const button = sd.querySelector('[data-operator="plugin-rollback"]');
        check('the ' + row.direction + ' control is never labelled as an ambiguous rollback',
          button.childNodes[0].textContent.trim() === row.label);
        button.click();
        await settleUntil(() => postsTo(state, '/admin/plugins/rollback').length === 1);
        check('the ' + row.direction + ' confirmation uses the projected direction',
          !!asked && asked.title === row.title && asked.confirm === row.label &&
          asked.body.includes(row.label) && asked.danger === true &&
          (row.restart ? asked.body.includes('after a process restart') : asked.body.includes('no restart is required')));
        await settleUntil(() => sd.getElementById('plugin-status').textContent.includes(row.receipt));
        check('the ' + row.direction + ' receipt uses the projected direction',
          sd.getElementById('plugin-status').textContent.includes(row.receipt + ' example-plugin to v1.0.0') &&
          (row.restart ? sd.getElementById('plugin-status').textContent.includes('restart required to load')
            : !sd.getElementById('plugin-status').textContent.includes('restart required')));
      } finally { sw.ocConfirm = originalConfirm; }
      sw.close();
    }
  }

  // ---- update check + capability allowance confirmation ----
  {
    const candidate = { id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: 'github:owner/repo@v1.1.0', resolved_version: '1.1.0' };
    const state = { reports: {
      '/admin/plugins/updates/check': { candidates: [candidate] },
      '/admin/plugins/update': { id: 'example-plugin', from_version: '1.0.0', to_version: '1.1.0', capability_changes: { added: ['http:fetch'] }, restart_required: true },
    } };
    const { sw, sd } = await pluginControlsReady(H, state);
    sd.querySelector('[data-operator="plugin-check"]').click();
    await settleUntil(() => sd.querySelector('[data-operator="plugin-update"]'));
    check('the update check is a GET naming the module and renders the candidate',
      state.requests.some(r => r.route === '/admin/plugins/updates/check' && r.method === 'GET' && r.url.includes('id=example-plugin')) &&
      sd.querySelector('.plug-candidate').textContent.includes('1.0.0 → 1.1.0'));
    const originalConfirm = sw.ocConfirm;
    let asked = null;
    sw.ocConfirm = opts => { asked = opts; return Promise.resolve(true); };
    try {
      // Allowance unchecked: the confirmation says added capabilities are not allowed.
      sd.querySelector('[data-operator="plugin-update"]').click();
      await settleUntil(() => postsTo(state, '/admin/plugins/update').length === 1);
      check('update without the allowance posts confirm_capability_change false and says so',
        postsTo(state, '/admin/plugins/update')[0].body.confirm_capability_change === false &&
        asked.body.includes('not allowed'));
      await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('capabilities added: http:fetch'));
      // Re-check and update with the allowance checked.
      sd.querySelector('[data-operator="plugin-check"]').click();
      await settleUntil(() => sd.querySelector('[data-operator="plugin-update"]'));
      sd.getElementById('plugin-allow-cap').checked = true;
      sd.querySelector('[data-operator="plugin-update"]').click();
      await settleUntil(() => postsTo(state, '/admin/plugins/update').length === 2);
      check('update with the allowance posts confirm_capability_change true',
        postsTo(state, '/admin/plugins/update')[1].body.confirm_capability_change === true &&
        asked.body.includes('allowed.'));
      await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('Updated example-plugin'));
      check('a successful update consumes the capability allowance',
        sd.getElementById('plugin-allow-cap').checked === false);
    } finally { sw.ocConfirm = originalConfirm; }
    sw.close();
  }

  // ---- the allowance is a per-update grant: checking a different module
  // disarms it, re-checking the same module keeps it (F12) ----
  {
    const candidate = { id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: 'github:owner/repo@v1.1.0' };
    const state = {
      doc: pluginDocFixture({ status: { modules: [neutralModule('example-plugin'), neutralModule('second-plugin')] } }),
      reports: { '/admin/plugins/updates/check': (body, url) => ({ candidates: url.includes('id=second-plugin') ? [] : [candidate] }) },
    };
    const { sw, sd } = await pluginControlsReady(H, state);
    const checks = () => state.requests.filter(r => r.route === '/admin/plugins/updates/check');
    const allow = sd.getElementById('plugin-allow-cap');
    sd.querySelector('[data-focus-key="check-example-plugin"]').click();
    await settleUntil(() => checks().length === 1 && sw.eval('operatorState.plugins.busy') === false);
    allow.checked = true;
    sd.querySelector('[data-focus-key="check-example-plugin"]').click();
    await settleUntil(() => checks().length === 2 && sw.eval('operatorState.plugins.busy') === false);
    check('re-checking the same module keeps the armed allowance', allow.checked === true);
    sd.querySelector('[data-focus-key="check-second-plugin"]').click();
    await settleUntil(() => checks().length === 3 && sw.eval('operatorState.plugins.busy') === false);
    check('checking a different module disarms the allowance', allow.checked === false);
    sw.close();
  }

  // ---- a refused update keeps the allowance armed for retry (N1): the reset
  // owner fires only on a confirmed report, so a refusal never consumes the
  // grant. ----
  {
    const candidate = { id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: 'github:owner/repo@v1.1.0' };
    const state = {
      reports: {
        '/admin/plugins/updates/check': { candidates: [candidate] },
        '/admin/plugins/update': { id: 'example-plugin', from_version: '1.0.0', to_version: '1.1.0', restart_required: true },
      },
    };
    const { sw, sd } = await pluginControlsReady(H, state);
    sd.querySelector('[data-focus-key="check-example-plugin"]').click();
    await settleUntil(() => sd.querySelector('[data-operator="plugin-update"]'));
    const allow = sd.getElementById('plugin-allow-cap');
    allow.checked = true;
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      state.fail = { route: '/admin/plugins/update', status: 400, error: 'signature refused' };
      sd.querySelector('[data-operator="plugin-update"]').click();
      await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('signature refused'));
      check('a refused update keeps the allowance armed for retry',
        allow.checked === true && sd.getElementById('plugin-status').dataset.tone === 'err');
      state.fail = null;
      sd.querySelector('[data-operator="plugin-update"]').click();
      await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('Updated example-plugin'));
      check('the retry succeeds and consumes the allowance', allow.checked === false);
    } finally { sw.ocConfirm = originalConfirm; }
    sw.close();
  }

  // ---- global verify and pin act on the whole directory ----
  {
    const state = { reports: { '/admin/plugins': body => body.action === 'verify'
      ? { ok: true, modules: [{ file: 'example-plugin.mvplugin', id: 'example-plugin', ok: true }] }
      : { pinned: ['example-plugin.mvplugin'], restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    sd.querySelector('[data-operator="plugin-verify"]').click();
    await settleUntil(() => postsTo(state, '/admin/plugins').length === 1);
    check('verify posts the global verify action',
      postsTo(state, '/admin/plugins')[0].body.action === 'verify');
    await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('Verified'));
    check('verify reports all modules ok',
      sd.getElementById('plugin-status').textContent.includes('Verified 1 module: all ok') &&
      sd.getElementById('plugin-status').dataset.tone === 'ok');
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-operator="plugin-pin"]').click();
      await settleUntil(() => postsTo(state, '/admin/plugins').length === 2);
      check('pin posts the global pin action after confirmation',
        postsTo(state, '/admin/plugins')[1].body.action === 'pin');
      await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('Pinned'));
      check('pin reports the pinned module count',
        sd.getElementById('plugin-status').textContent.includes('Pinned 1 module'));
      check('the pin receipt says the restart applies the pins, not loads a module',
        sd.getElementById('plugin-status').textContent.includes('restart required to apply the pins'));
    } finally { sw.ocConfirm = originalConfirm; }
    sw.close();
  }

  // ---- the pin receipt consumes the server's restart fact (F18b): a report
  // without restart_required is malformed and refused, never accepted into a
  // success receipt with a hardcoded restart truth. ----
  {
    const state = { reports: { '/admin/plugins': body => body.action === 'verify'
      ? { ok: true, modules: [] }
      : { pinned: ['example-plugin.mvplugin'] } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-operator="plugin-pin"]').click();
      await sleep(30);
      check('a pin report without the restart fact is refused, not hardcoded into a success',
        sd.getElementById('plugin-status').dataset.tone === 'err' &&
        sd.getElementById('plugin-status').textContent.includes('could not pin the plugins') &&
        !sd.getElementById('plugin-status').textContent.includes('Pinned'));
    } finally { sw.ocConfirm = originalConfirm; }
    sw.close();
  }

  // ---- verify/pin receipts agree the module count (n=1 and n=2, never undefined) ----
  {
    const okModule = { file: 'example-plugin.mvplugin', id: 'example-plugin', ok: true };
    const badModule = { file: 'second-plugin.mvplugin', id: 'second-plugin', ok: false };
    let verifyReport = { ok: true, modules: [okModule, { ...okModule, file: 'second-plugin.mvplugin', id: 'second-plugin' }] };
    let pinReport = { pinned: ['example-plugin.mvplugin', 'second-plugin.mvplugin'], restart_required: true };
    const state = { reports: { '/admin/plugins': body => body.action === 'verify' ? verifyReport : pinReport } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const status = () => sd.getElementById('plugin-status').textContent;
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-operator="plugin-verify"]').click();
      await settleUntil(() => status().includes('Verified 2'));
      check('the verify receipt names two modules, never undefined',
        status().includes('Verified 2 modules: all ok') && !status().includes('undefined') &&
        sd.getElementById('plugin-status').dataset.tone === 'ok');
      verifyReport = { ok: false, modules: [okModule, badModule] };
      sd.querySelector('[data-operator="plugin-verify"]').click();
      await settleUntil(() => status().includes('failed'));
      check('the failed verify receipt names two modules and the failure, never undefined',
        status().includes('Verified 2 modules: 1 failed (second-plugin.mvplugin)') && !status().includes('undefined') &&
        sd.getElementById('plugin-status').dataset.tone === 'err');
      verifyReport = { ok: false, modules: [badModule] };
      sd.querySelector('[data-operator="plugin-verify"]').click();
      await settleUntil(() => status().includes('Verified 1'));
      check('the single-module failed verify receipt stays singular, never undefined',
        status().includes('Verified 1 module: 1 failed (second-plugin.mvplugin)') && !status().includes('undefined') &&
        sd.getElementById('plugin-status').dataset.tone === 'err');
      sd.querySelector('[data-operator="plugin-pin"]').click();
      await settleUntil(() => status().includes('Pinned 2'));
      check('the pin receipt names two modules, never undefined',
        status().includes('Pinned 2 modules') && !status().includes('undefined'));
    } finally { sw.ocConfirm = originalConfirm; }
    sw.close();
  }

  // ---- failed Verify rows keep distinct server details as bounded escaped
  // text. An overlong reason is explicitly marked instead of disappearing. ----
  {
    let verifyReport = { ok: false, modules: [
      { file: 'one.mvplugin', ok: false, detail: 'signature refused: <signer release & policy>' },
      { file: 'two.mvplugin', ok: false, detail: 'pin mismatch: expected <abc> but found <def>' },
    ] };
    const state = { reports: { '/admin/plugins': () => verifyReport } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const status = () => sd.getElementById('plugin-status');
    const limit = sw.eval('typeof PLUG_VERIFY_DETAIL_MAX === "undefined" ? 0 : PLUG_VERIFY_DETAIL_MAX');
    check('the Verify detail safety limit is named and bounded',
      Number.isInteger(limit) && limit > 0 && limit < 1024);
    sd.querySelector('[data-operator="plugin-verify"]').click();
    await settleUntil(() => status().textContent.includes('Verified 2'));
    check('failed Verify receipts retain each distinct server detail',
      status().textContent.includes('one.mvplugin: signature refused: <signer release & policy>') &&
      status().textContent.includes('two.mvplugin: pin mismatch: expected <abc> but found <def>'));
    check('Verify details stay escaped text and the receipt keeps its error tone',
      !status().querySelector('script') && !status().querySelector('signer') &&
      status().dataset.tone === 'err');

    const longDetail = 'begin-' + 'x'.repeat(2000) + '-end';
    verifyReport = { ok: false, modules: [{ file: 'long.mvplugin', ok: false, detail: longDetail }] };
    sd.querySelector('[data-operator="plugin-verify"]').click();
    await settleUntil(() => status().textContent.includes('Verified 1'));
    check('an overlong Verify detail is explicitly truncated and remains error toned',
      status().textContent.includes('long.mvplugin: begin-') &&
      status().textContent.includes('[truncated]') &&
      !status().textContent.includes('-end') &&
      status().textContent.length < 1024 &&
      status().dataset.tone === 'err');
    sw.close();
  }

  // ---- revision gating: a stale document is rejected, a current one applies ----
  {
    const { sw, sd, state } = await pluginControlsReady(H, {});
    const revision = sw.eval('operatorState.plugins.revision');
    const stale = pluginDocFixture({ status: { modules: [neutralModule('stale-plugin')] } });
    sw.applyPluginState(stale, revision - 1);
    check('a stale-revision status document is rejected by the shared gate',
      !sd.querySelector('[data-plugin-id="stale-plugin"]'));
    const current = pluginDocFixture({ status: { modules: [neutralModule('current-plugin')] } });
    sw.applyPluginState(current, sw.eval('operatorState.plugins.revision'));
    await settleUntil(() => sd.querySelector('[data-plugin-id="current-plugin"]'));
    check('a current-revision status document applies', !!sd.querySelector('[data-plugin-id="current-plugin"]'));
    const before = sw.eval('operatorState.plugins.revision');
    state.reports['/admin/plugins/rollback'] = { id: 'example-plugin', version: '1.0.0', restart_required: true };
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-operator="plugin-rollback"]').click();
      await settleUntil(() => sw.eval('operatorState.plugins.revision') > before);
      check('a mutation advances the shared issue-order revision', sw.eval('operatorState.plugins.revision') > before);
    } finally { sw.ocConfirm = originalConfirm; }
    sw.close();
  }
};