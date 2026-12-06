// Plugins staged installs: the committed-not-settled rows render from the
// server document (installs + restart_pending), survive a reload tick with no
// session receipt, and carry no repeat actions. The summary pending marker is
// server-authoritative, and a staged-only document change repaints the module
// region while focus and scroll survive (H4).
const { pluginPage, pluginControlsReady, pluginDocFixture, neutralInstall } = require('../plugin_fixtures');

module.exports = async function pluginsStaged(H) {
  const { check, settleUntil, sleep } = H;

  // ---- staged load rows render from the document, with no repeat actions ----
  {
    const doc = pluginDocFixture({
      installs: [
        { id: 'example-plugin', version: '1.1.0', source: 'github:owner/repo@v1.1.0', loaded: true, loaded_version: '1.0.0', staged: 'load' },
        neutralInstall('new-plugin'),
      ],
      restart_pending: true,
    });
    const { sw, sd } = await pluginPage(H, { doc });
    sw.setDashView('plugins');
    const found = await settleUntil(() => sd.querySelectorAll('.plug-staged').length === 2);
    const stagedUpdate = sd.querySelector('.plug-staged[data-plugin-id="example-plugin"]');
    const stagedNew = sd.querySelector('.plug-staged[data-plugin-id="new-plugin"]');
    check('staged rows carry the stable hook and their staged fact',
      found && !!stagedUpdate && !!stagedNew &&
      stagedUpdate.dataset.staged === 'load' && stagedNew.dataset.staged === 'load');
    check('a committed-not-loaded install says restart to load with its committed version',
      !!stagedNew && stagedNew.textContent.includes('new-plugin') &&
      stagedNew.textContent.includes('v1.1.0') && stagedNew.textContent.includes('restart to load'));
    const loadedVer = sd.querySelector('.plug-module:not(.plug-staged) .plug-ver');
    check('an update-staged module keeps the loaded row and stages the target version',
      !!loadedVer && loadedVer.textContent === 'v1.0.0' &&
      !!stagedUpdate && stagedUpdate.textContent.includes('v1.1.0') &&
      stagedUpdate.textContent.includes('restart to load'));
    check('staged rows carry no action buttons, so no staged mutation can be repeated',
      found && [...sd.querySelectorAll('.plug-staged')].every(r => !r.querySelector('button')));
    check('the summary pending marker is the server fact',
      sd.getElementById('plugin-summary').textContent.includes('restart pending'));
    sw.close();
  }

  // ---- staged unload after a reload: the marker is the server document, not
  // session memory. A fresh page boots with the staged-unload document and no
  // mutation has run this session; a further bootstrap tick keeps it. ----
  {
    const doc = pluginDocFixture({
      installs: [{ id: 'example-plugin', version: '', source: '', loaded: true, loaded_version: '1.0.0', staged: 'unload' }],
      restart_pending: true,
    });
    const { sw, sd } = await pluginPage(H, { doc });
    sw.setDashView('plugins');
    const found = await settleUntil(() => !!sd.querySelector('.plug-staged[data-staged="unload"]'));
    const unload = sd.querySelector('.plug-staged[data-staged="unload"]');
    check('a staged unload renders restart to unload beside the still-loaded row',
      found && !!unload && unload.textContent.includes('restart to unload') &&
      unload.textContent.includes('v1.0.0') && !!sd.querySelector('.plug-module:not(.plug-staged)'));
    const loaded = sd.querySelector('.plug-module:not(.plug-staged)[data-plugin-id="example-plugin"]');
    const rowActions = loaded ? [...loaded.querySelectorAll('[data-operator]')] : [];
    check('a staged-unload id disables every loaded-row mutation with one reason',
      rowActions.length === 3 && rowActions.every(btn => btn.disabled &&
        btn.title === 'unavailable: restart to unload this module' &&
        sd.getElementById(btn.getAttribute('aria-describedby'))?.textContent === btn.title));
    sw.eval('pluginClearNotice()');
    await sw.fetchBootstrap('full');
    await sleep(30);
    check('the staged marker survives a reload tick with no session notice',
      !!sd.querySelector('.plug-staged[data-staged="unload"]') &&
      sd.getElementById('plugin-summary').textContent.includes('restart pending') &&
      sw.eval('pluginNotice') === null);
    sw.close();
  }

  // ---- a staged-only change repaints the region; focus and scroll survive ----
  {
    const { sw, sd, state } = await pluginControlsReady(H, {});
    const pane = sd.getElementById('view-plugins');
    const trigger = sd.querySelector('[data-focus-key="check-example-plugin"]');
    trigger.focus();
    pane.scrollTop = 40;
    const moduleNode = sd.querySelector('.plug-module');
    state.doc = pluginDocFixture({ installs: [neutralInstall('new-plugin')], restart_pending: true });
    await sw.fetchBootstrap('full');
    const found = await settleUntil(() => !!sd.querySelector('.plug-staged'));
    check('a staged-only document change repaints the module region',
      found && sd.querySelector('.plug-module') !== moduleNode);
    check('focus returns to the same module action across the staged repaint',
      found && sd.activeElement && sd.activeElement.dataset.focusKey === 'check-example-plugin');
    check('the pane scroll survives the staged repaint', found && pane.scrollTop === 40);
    sw.close();
  }

  // ---- settled installs render no staged rows, and the retained rollback
  // target supplies an explicit action label for every server direction. ----
  {
    for (const row of [
      { direction: 'rollback', label: 'Roll back' },
      { direction: 'rollforward', label: 'Roll forward' },
      { direction: 'switch', label: 'Switch archive' },
    ]) {
      const doc = pluginDocFixture({ installs: [{
        id: 'example-plugin', version: '1.0.0', source: 'github:owner/repo@v1.0.0',
        loaded: true, loaded_version: '1.0.0', staged: '',
        rollback_available: true, rollback_direction: row.direction,
        rollback_version: '1.1.0', rollback_archive_sha256: 'b'.repeat(64),
        rollback_restart_required: row.direction !== 'rollback',
      }] });
      const { sw, sd } = await pluginPage(H, { doc });
      sw.setDashView('plugins');
      await settleUntil(() => sd.querySelector('.plug-module'));
      const button = sd.querySelector('[data-operator="plugin-rollback"]');
      check('a settled ' + row.direction + ' target renders no staged row and an explicit label',
        !sd.querySelector('.plug-staged') &&
        !sd.getElementById('plugin-summary').textContent.includes('restart pending') &&
        button && button.childNodes[0].textContent.trim() === row.label &&
        button.textContent.includes(' for example-plugin'));
      sw.close();
    }
  }
  {
    const doc = pluginDocFixture({ installs: [{
      id: 'example-plugin', version: '1.0.0', source: 'github:owner/repo@v1.0.0',
      loaded: true, loaded_version: '1.0.0', staged: '', rollback_available: false,
    }] });
    const { sw, sd } = await pluginPage(H, { doc });
    sw.setDashView('plugins');
    await settleUntil(() => sd.querySelector('.plug-module'));
    const button = sd.querySelector('[data-operator="plugin-rollback"]');
    check('a server-proven missing rollback target disables the action with a reason',
      button.disabled && button.title === 'unavailable: no retained rollback archive');
    sw.close();
  }

  // ---- PLUGIN_EFFECTS is keyed by the nine registered plugin action names ----
  {
    const { sw } = await pluginPage(H);
    const actions = sw.eval('Object.keys(OPERATOR_ACTIONS).filter(k => k.startsWith("plugin-")).sort()');
    const effects = sw.eval('typeof PLUGIN_EFFECTS === "undefined" ? [] : Object.keys(PLUGIN_EFFECTS).sort()');
    check('PLUGIN_EFFECTS covers exactly the nine registered plugin actions',
      actions.length === 9 && JSON.stringify(actions) === JSON.stringify(effects));
    sw.close();
  }
};