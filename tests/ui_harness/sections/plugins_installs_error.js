// Unknown committed install state is runtime-visible but never presented as a
// settled empty set. Every lock-dependent action shares one disabled reason
// until a later valid document clears the error without a page reload.
const { pluginControlsReady, pluginDocFixture, neutralModule } = require('../plugin_fixtures');

module.exports = async function pluginsInstallsError(H) {
  const { check, settleUntil, sleep } = H;
  const candidate = { id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: 'github:owner/repo@v1.1.0' };
  const state = { reports: { '/admin/plugins/updates/check': { candidates: [candidate] } } };
  const { sw, sd } = await pluginControlsReady(H, state);
  sd.querySelector('[data-operator="plugin-check"]').click();
  await settleUntil(() => !!sd.querySelector('[data-operator="plugin-update"]'));

  const diagnostic = 'plugin locks: invalid character <img src=x onerror="alert(1)">';
  state.doc = pluginDocFixture({
    status: { modules: [neutralModule('example-plugin', {
      failures: 2, denials: 1, metrics: [{ name: 'calls', value: 3 }],
    })] },
    installs: [], restart_pending: false, installs_error: diagnostic,
  });
  await sw.fetchBootstrap('full');
  await sleep(30);

  check('the unknown committed state is visible and escapes the server diagnostic',
    sd.getElementById('plugin-modules').textContent.includes(diagnostic) &&
    !sd.querySelector('#plugin-modules img'));
  check('unknown install state never claims an ordinary settled or no-pending summary',
    sd.getElementById('plugin-summary').textContent.includes('install state unknown') &&
    !sd.getElementById('plugin-summary').textContent.includes('restart pending'));
  check('unknown install state preserves loaded module truth and counters',
    sd.querySelector('.plug-module .plug-id').textContent === 'example-plugin' &&
    sd.querySelector('.plug-module').textContent.includes('2 failures') &&
    sd.querySelector('.plug-module').textContent.includes('1 denial') &&
    sd.querySelector('.plug-module').textContent.includes('calls'));
  check('unknown install state renders no confident staged-empty rows',
    !sd.querySelector('.plug-staged'));

  const controls = [...sd.querySelectorAll('#view-plugins [data-operator]')];
  const reason = 'unavailable: committed install state is unknown';
  const explained = btn => {
    const hintId = btn.getAttribute('aria-describedby');
    const hint = hintId ? sd.getElementById(hintId) : null;
    return btn.disabled && btn.title === reason && !!hint && hint.textContent === reason;
  };
  check('every lock-dependent management action shares the unknown-state disabled reason',
    controls.length === 9 && controls.every(explained));

  state.doc = pluginDocFixture();
  await sw.fetchBootstrap('full');
  await settleUntil(() => !sd.getElementById('plugin-summary').textContent.includes('install state unknown'));
  check('a later valid document clears the persistent error without a reload',
    !sd.getElementById('plugin-modules').textContent.includes('plugin locks:') &&
    sd.getElementById('plugin-summary').textContent === '1 module · enabled');
  check('the recovered document re-enables the lock-dependent controls and clears every reason',
    [...sd.querySelectorAll('#view-plugins [data-operator]')].every(btn =>
      !btn.disabled && !btn.title && !btn.hasAttribute('aria-describedby')));
  sw.close();
};
