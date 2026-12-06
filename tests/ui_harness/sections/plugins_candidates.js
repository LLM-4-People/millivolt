// Plugins update candidates keyed by module id (F15): a check replaces only
// its own id's entry so two outdated modules both show candidates; an update
// or uninstall clears only its own id; a process restart clears every stale
// candidate. The per-id check report rides the fixture stub's (body, url)
// report function, keyed by the ?id= query.
const { pluginDocFixture, neutralModule, pluginControlsReady, postsTo } = require('../plugin_fixtures');

const candA = { id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: 'github:owner/repo@v1.1.0' };
const candB = { id: 'second-plugin', current_version: '2.0.0', version: '2.1.0', source: 'github:owner/repo@v2.1.0' };

module.exports = async function pluginsCandidates(H) {
  const { check, settleUntil, sleep } = H;
  const twoModules = () => pluginDocFixture({ status: { modules: [neutralModule('example-plugin'), neutralModule('second-plugin')] } });
  const ids = sd => JSON.stringify([...sd.querySelectorAll('#plugin-candidates .plug-candidate')].map(r => r.dataset.pluginId));
  const updateBtn = (sd, id) => sd.querySelector(`#plugin-candidates [data-operator="plugin-update"][data-value="${id}"]`);
  const perIdCheck = aCandidates => (body, url) => ({ candidates: url.includes('id=second-plugin') ? [candB] : aCandidates });

  // ---- keyed by id: both modules show, an update and an empty re-check each
  // clear only their own id ----
  {
    let aCandidates = [candA];
    const state = {
      doc: twoModules(),
      reports: {
        '/admin/plugins/updates/check': (body, url) => perIdCheck(aCandidates)(body, url),
        '/admin/plugins/update': { id: 'example-plugin', from_version: '1.0.0', to_version: '1.1.0', restart_required: true },
      },
    };
    const { sw, sd } = await pluginControlsReady(H, state);
    const checks = () => state.requests.filter(r => r.route === '/admin/plugins/updates/check').length;
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-focus-key="check-example-plugin"]').click();
      await settleUntil(() => updateBtn(sd, 'example-plugin'));
      check('checking the first module renders its candidate', ids(sd) === JSON.stringify(['example-plugin']));
      sd.querySelector('[data-focus-key="check-second-plugin"]').click();
      await settleUntil(() => updateBtn(sd, 'second-plugin'));
      check('checking a second module keeps both candidates', ids(sd) === JSON.stringify(['example-plugin', 'second-plugin']));
      const updA = updateBtn(sd, 'example-plugin');
      if (updA) updA.click();
      await settleUntil(() => postsTo(state, '/admin/plugins/update').length === 1 && sw.eval('operatorState.plugins.busy') === false);
      check('a successful update clears only its own module candidate',
        postsTo(state, '/admin/plugins/update').length === 1 && ids(sd) === JSON.stringify(['second-plugin']));
      aCandidates = [];
      sd.querySelector('[data-focus-key="check-example-plugin"]').click();
      await settleUntil(() => checks() === 3 && sw.eval('operatorState.plugins.busy') === false);
      check('an empty re-check clears only its own module candidate', ids(sd) === JSON.stringify(['second-plugin']));
    } finally { sw.ocConfirm = originalConfirm; }
    sw.close();
  }

  // ---- uninstall clears the uninstalled id's candidate and keeps the other ----
  {
    const state = {
      doc: twoModules(),
      reports: {
        '/admin/plugins/updates/check': perIdCheck([candA]),
        '/admin/plugins/uninstall': { id: 'second-plugin', restart_required: true },
      },
    };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-focus-key="check-example-plugin"]').click();
      await settleUntil(() => updateBtn(sd, 'example-plugin'));
      sd.querySelector('[data-focus-key="check-second-plugin"]').click();
      await settleUntil(() => updateBtn(sd, 'second-plugin'));
      sd.querySelector('[data-focus-key="uninstall-second-plugin"]').click();
      await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('Uninstalled second-plugin') && !updateBtn(sd, 'second-plugin'));
      check('uninstall removes the uninstalled module candidate', !updateBtn(sd, 'second-plugin'));
      check('uninstall keeps the other module candidate', !!updateBtn(sd, 'example-plugin'));
    } finally { sw.ocConfirm = originalConfirm; }
    sw.close();
  }

  // ---- a process restart clears every stale candidate (the chosen arm: clear,
  // not auto re-check, so a restart issues no unrequested remote fetches) ----
  {
    const state = { doc: twoModules(), reports: { '/admin/plugins/updates/check': perIdCheck([candA]) } };
    const { sw, sd } = await pluginControlsReady(H, state);
    sd.querySelector('[data-focus-key="check-example-plugin"]').click();
    await settleUntil(() => updateBtn(sd, 'example-plugin'));
    sd.querySelector('[data-focus-key="check-second-plugin"]').click();
    await settleUntil(() => updateBtn(sd, 'second-plugin'));
    check('both candidates render before the restart', ids(sd) === JSON.stringify(['example-plugin', 'second-plugin']));
    sw.refreshAfterRestart(true);
    await settleUntil(() => sd.querySelectorAll('#plugin-candidates .plug-candidate').length === 0);
    check('a process restart clears every stale candidate', ids(sd) === JSON.stringify([]));
    sw.close();
  }

  // ---- a candidate without a source reference cannot be updated (F18c): the
  // control disables with a reason and the action owner refuses, so no update
  // ever posts an empty source the server would re-resolve to a different
  // release than the one the check verified. ----
  {
    const noSource = { id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: '' };
    const state = {
      doc: twoModules(),
      reports: { '/admin/plugins/updates/check': perIdCheck([noSource]) },
    };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      sd.querySelector('[data-focus-key="check-example-plugin"]').click();
      await settleUntil(() => updateBtn(sd, 'example-plugin'));
      const btn = updateBtn(sd, 'example-plugin');
      const hintId = btn.getAttribute('aria-describedby');
      const hint = hintId ? sd.getElementById(hintId) : null;
      const reason = 'unavailable: the candidate has no source reference';
      check('a source-less candidate disables Update with a reason',
        btn.disabled && btn.title === reason && !!hint && hint.textContent === reason);
      btn.click();
      await sleep(20);
      check('a disabled source-less Update posts nothing', postsTo(state, '/admin/plugins/update').length === 0);
      // The action owner refuses too: a direct call never posts source: "".
      sw.pluginUpdate(btn);
      await sleep(30);
      check('the update action refuses a source-less candidate on the receipt',
        sd.getElementById('plugin-status').dataset.tone === 'err' &&
        sd.getElementById('plugin-status').textContent.includes('no source reference') &&
        postsTo(state, '/admin/plugins/update').length === 0);
    } finally { sw.ocConfirm = originalConfirm; }
    sw.close();
  }
};
