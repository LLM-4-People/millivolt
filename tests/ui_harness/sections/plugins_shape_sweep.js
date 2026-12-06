// Plugins render-site shape sweep (R14-C1, R14-C2): one malformed value per
// reachable render site of the plugin status document and of the reports
// whose callbacks render more fields than their validator named. The status
// gate refuses the whole document, so the pane stays in its refused
// pre-document state instead of throwing halfway through a repaint and
// stranding the regions behind a summary that claimed the status was read.
// A report the receipt validators refuse is accepted here too: this section
// asserts only that no site throws and no non-server text renders, while
// plugins_receipts.js asserts each report's own refusal text.
const { pluginPage, pluginDocFixture, neutralModule, neutralInstall, pluginControlsReady, postsTo } = require('../plugin_fixtures');

const NO_SERVER_TEXT = ['undefined', '[object Object]', 'NaN'];
const waitingCopy = 'Waiting for the plugin status document.';

// Each status-document case is pluginDocFixture() with one mutation. Every
// entry is a whole-document override, so a list outside status (installs) and
// one inside it (recoveries, descriptors) are described the same way.
const moduleCase = over => ({ status: { modules: [neutralModule('example-plugin', over)] } });
const statusCases = [
  ['capabilities[0] object', moduleCase({ capabilities: [{ evil: 1 }] })],
  ['module id object', moduleCase({ id: { evil: 1 } })],
  ['module version object', moduleCase({ version: { evil: 1 } })],
  ['module module object', moduleCase({ module: { evil: 1 } })],
  ['module license object', moduleCase({ license: { evil: 1 } })],
];

// installCase is one install entry with one string replaced by an object. The
// unload staging keeps loaded_version on the render path; every other field
// is read for a staged load.
const installCase = field => ({
  installs: [neutralInstall('example-plugin', field === 'loaded_version'
    ? { loaded: true, staged: 'unload', loaded_version: { evil: 1 } }
    : { staged: 'load', [field]: { evil: 1 } })],
});

statusCases.push(
  ['install id object', installCase('id')],
  ['install version object', installCase('version')],
  ['install loaded_version object', installCase('loaded_version')],
  ['install source object', installCase('source')],
  ['recoveries [null]', { status: { recoveries: [null] } }],
  ['recoveries[0] id object', { status: { recoveries: [{ id: { evil: 1 }, version: '1', archive: 'a' }] } }],
);

const tool = over => ({ plugin_id: 'example-plugin', tools: [{ name: 'tool', capability: 'log', description: 'd', ...over }] });
const panel = over => ({ plugin_id: 'example-plugin', panels: [{ id: 'p', title: 'p', data: { note: 'n' }, ...over }] });
const descriptorCase = (...descriptors) => ({ status: { descriptors } });
statusCases.push(
  ['descriptor tools [string]', descriptorCase({ plugin_id: 'example-plugin', tools: ['s'] })],
  ['tool name object', descriptorCase(tool({ name: { evil: 1 } }))],
  ['tool capability object', descriptorCase(tool({ capability: { evil: 1 } }))],
  ['tool description object', descriptorCase(tool({ description: { evil: 1 } }))],
  ['panel id object', descriptorCase(panel({ id: { evil: 1 } }))],
  ['panel title object', descriptorCase(panel({ title: { evil: 1 } }))],
  ['panel data value object', descriptorCase(panel({ data: { note: { evil: 1 } } }))],
  ['panel quota_status object', descriptorCase(panel({ data: { quota_status: { evil: 1 } } }))],
  ['descriptor plugin_id object', descriptorCase({ plugin_id: { evil: 1 } })],
  ['descriptors [string]', descriptorCase('s')],
);

module.exports = async function pluginsShapeSweep(H) {
  const { check, settleUntil, sleep } = H;

  // refusedPage is the refused pre-document state: the summary, the module
  // region, no module card, and every control disabled with no explanation.
  const refusedPage = sd => {
    const controls = [...sd.querySelectorAll('#view-plugins [data-operator]')];
    return sd.getElementById('plugin-summary').textContent === 'plugin status unavailable' &&
      sd.getElementById('plugin-modules').textContent.includes(waitingCopy) &&
      !sd.querySelector('.plug-module') &&
      controls.length > 0 && controls.every(b => b.disabled && !b.title);
  };

  // ---- the status document: one non-string per render site ----
  for (const [site, over] of statusCases) {
    const { sw, sd } = await pluginPage(H, { doc: pluginDocFixture(over) });
    sw.setDashView('plugins');
    await sleep(60);
    check('malformed status document ' + site + ' is refused or renders no non-server text', refusedPage(sd));
    sw.close();
  }

  // ---- an object rollback_version never reaches the confirm dialog: the gate
  // refuses the document, so no control exists; under the old inline gate the
  // control rendered and the dialog read "[object Object]" ----
  {
    const install = neutralInstall('example-plugin', { staged: '', loaded: true, rollback_available: true, rollback_direction: 'rollback', rollback_version: { evil: 1 } });
    const { sw, sd } = await pluginPage(H, { doc: pluginDocFixture({ installs: [install] }) });
    sw.setDashView('plugins');
    await sleep(60);
    const captured = [];
    sw.ocConfirm = options => { captured.push(options.body); return Promise.resolve(false); };
    const rollback = sd.querySelector('[data-operator="plugin-rollback"]');
    if (rollback) rollback.click();
    await sleep(30);
    const dialog = captured.join(' ');
    check('malformed status document install rollback_version object is refused or renders no non-server text',
      refusedPage(sd) && !NO_SERVER_TEXT.some(t => dialog.includes(t)));
    sw.close();
  }

  // ---- the reports: each staged through a check first, because the Update
  // control exists only for a verified candidate ----
  const candidate = { id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: 'github:owner/repo@v1.1.0' };
  const updateReport = { id: 'example-plugin', from_version: '1.0.0', to_version: '1.1.0', restart_required: true };
  // reached reads the stub's request log for the request the control sends
  // to its report route. Verify and update post; the check is a GET, so it is
  // counted by route alone. postsTo is the log's reader for the two that post.
  const reached = (state, route, control) => control === 'plugin-check'
    ? state.requests.some(r => r.route === route)
    : postsTo(state, route).length > 0;
  const reportCases = [
    ['verify detail object', '/admin/plugins', { ok: false, modules: [{ file: 'a.mvplugin', ok: false, detail: { evil: 1 } }] }, 'plugin-verify'],
    ['verify detail number', '/admin/plugins', { ok: false, modules: [{ file: 'a.mvplugin', ok: false, detail: 3 }] }, 'plugin-verify'],
    ['verify detail array', '/admin/plugins', { ok: false, modules: [{ file: 'a.mvplugin', ok: false, detail: ['a', 'b'] }] }, 'plugin-verify'],
    ['check current_version object', '/admin/plugins/updates/check', { candidates: [{ ...candidate, current_version: { evil: 1 } }] }, 'plugin-check'],
    ['check current_version number', '/admin/plugins/updates/check', { candidates: [{ ...candidate, current_version: 3 }] }, 'plugin-check'],
    ['update from_version absent', '/admin/plugins/update', { to_version: '1.1.0', restart_required: true }, 'plugin-update'],
    ['update from_version object', '/admin/plugins/update', { ...updateReport, from_version: { evil: 1 } }, 'plugin-update'],
    ['update capability_changes.added object element', '/admin/plugins/update', { ...updateReport, capability_changes: { added: ['a', { evil: 1 }] } }, 'plugin-update'],
    ['update capability_changes.added numeric element', '/admin/plugins/update', { ...updateReport, capability_changes: { added: ['a', 3] } }, 'plugin-update'],
  ];
  for (const [site, route, report, control] of reportCases) {
    const state = { reports: { [route]: report } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      const update = control === 'plugin-update';
      if (update) {
        state.reports['/admin/plugins/updates/check'] = { candidates: [candidate] };
        sd.querySelector('[data-focus-key="check-example-plugin"]').click();
        await settleUntil(() => sd.querySelector('#plugin-candidates [data-operator="plugin-update"]'));
        state.reports['/admin/plugins/updates/check'] = { candidates: [] };
      }
      const button = sd.querySelector(update
        ? '#plugin-candidates [data-operator="plugin-update"]'
        : '[data-operator="' + control + '"]');
      if (button) button.click();
      await settleUntil(() => sd.getElementById('plugin-status').textContent !== '' || reached(state, route, control), 1500);
      await sleep(40);
      // The candidate row is not output of the renderer under test, so the
      // read is the receipt line and the dialog only. The candidate region
      // holds the candidate after the staging check whether or not the
      // control was used, so reading it let a case pass without one.
      const text = sd.getElementById('plugin-status').textContent + ' ' +
        (sd.getElementById('operator-dialog') || { textContent: '' }).textContent;
      // The request term proves the click reached the report route. The
      // non-empty read cannot prove that alone: a receipt already on the
      // line, or one written before the confirm, is non-empty too, and a
      // declined confirm sends no request at all.
      check('malformed report ' + site + ' renders no non-server text',
        reached(state, route, control) && text.trim() !== '' && !NO_SERVER_TEXT.some(t => text.includes(t)));
    } finally { sw.ocConfirm = originalConfirm; sw.close(); }
  }

  // ---- a real document: the server encodes an empty capability list as null
  // and omits its empty omitempty lists, so every optional field is absent or
  // null and the document is still accepted ----
  {
    const doc = pluginDocFixture({
      installs: [],
      installs_error: undefined,
      status: { descriptors: [{ plugin_id: 'example-plugin' }] },
    });
    delete doc.installs_error;
    delete doc.status.recoveries;
    delete doc.status.modules[0].metrics;
    doc.status.modules[0].capabilities = null;
    const { sw, sd } = await pluginPage(H, { doc });
    sw.setDashView('plugins');
    await sleep(60);
    check('a real document with omitted and null optional fields is accepted',
      sd.getElementById('plugin-summary').textContent === '1 module · enabled' &&
      sd.querySelectorAll('#plugin-modules .plug-module').length === 1 &&
      !sd.querySelector('[data-operator="plugin-verify"]').disabled);
    sw.close();
  }
};
