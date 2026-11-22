// Plugins revision gate (F16): the bootstrap echo omits unchanged descriptors,
// the pane gates on the revision plus the bounded fast-fingerprint walk (zero
// plugin-gate serialization on an unchanged tick, at most one on a changed
// tick), retention keeps the panels and their array reference across omitted
// ticks, and focus/selection/scroll survive. The tick-cost spy attributes
// JSON.stringify calls by their page stack: the three gate owners are
// applyPluginState, renderPluginModules and renderPluginDescriptors (the
// region frames sit above the apply frame, so they are matched first).
const { pluginPage, pluginControlsReady, pluginDocFixture, neutralModule } = require('../plugin_fixtures');

const REV_RE = /^[a-f0-9]{64}$/;
const panelDoc = () => pluginDocFixture({ status: { descriptors: [{
  plugin_id: 'example-plugin', tools: [],
  panels: [{ id: 'usage', title: 'Usage', data: { note: 'ok' } }],
}] } });

function installTickSpy(sw) {
  const counts = { full: 0, modules: 0, descriptors: 0 };
  const orig = sw.JSON.stringify;
  sw.JSON.stringify = function (...args) {
    const stack = String(new Error().stack || '');
    if (stack.includes('renderPluginDescriptors')) counts.descriptors += 1;
    else if (stack.includes('renderPluginModules')) counts.modules += 1;
    else if (stack.includes('applyPluginState')) counts.full += 1;
    return orig.apply(this, args);
  };
  return {
    reset() { counts.full = 0; counts.modules = 0; counts.descriptors = 0; },
    total() { return counts.full + counts.modules + counts.descriptors; },
    restore() { sw.JSON.stringify = orig; },
  };
}

// recordPayloads wraps the page fetch once more and captures every bootstrap
// plugin section with its request URL, so the wire contract (echo, omission,
// full-on-stale) is asserted on the served bytes, not the rendered DOM.
function recordPayloads(sw) {
  const payloads = [];
  const prev = sw.fetch;
  sw.fetch = (url, opts) => Promise.resolve(prev(url, opts)).then(async r => {
    if (!String(url).includes('/metrics/bootstrap')) return r;
    const p = await r.json();
    payloads.push({ url: String(url), plugins: p.plugins });
    return { ...r, json: async () => p };
  });
  return payloads;
}

module.exports = async function pluginsRevision(H) {
  const { check, settleUntil, sleep } = H;

  // ---- tick cost, echo, omission and retention on the real resume path ----
  {
    const { sw, sd, state } = await pluginPage(H, { doc: panelDoc() });
    sw.setDashView('plugins');
    await settleUntil(() => !!sd.querySelector('.plug-panel'));
    const rev = sw.eval('pluginRetainedRevision()');
    check('the retained document carries a validated 64-hex revision', REV_RE.test(rev));
    const payloads = recordPayloads(sw);
    const spy = installTickSpy(sw);
    const tick = async () => { spy.reset(); await sw.fetchBootstrap('resume'); await sleep(30); return spy.total(); };

    const t1 = await tick();
    const t2 = await tick();
    check('an unchanged resume tick pays zero plugin-gate serializations (parent: 1)', t1 === 0 && t2 === 0);
    const last = payloads[payloads.length - 1];
    check('the resume tick echoes the retained revision', last.url.includes('plugins_rev=' + rev));
    check('a matching echo omits only the descriptors; every other section stays',
      !!last.plugins && !Object.prototype.hasOwnProperty.call(last.plugins.status, 'descriptors') &&
      !!last.plugins.config && Array.isArray(last.plugins.installs) && !!last.plugins.delivery &&
      last.plugins.revision === rev);

    sw.eval('window.__descRef = pluginDoc.status.descriptors');
    const moduleNode = sd.querySelector('.plug-module');
    await tick();
    check('retention merges descriptors by reference across omitted ticks',
      sw.eval('pluginDoc.status.descriptors === window.__descRef'));
    check('the panels stay rendered across omitted ticks', sd.querySelectorAll('.plug-panel').length === 1);
    check('an unchanged tick does not rebuild the module region', sd.querySelector('.plug-module') === moduleNode);

    // A full resync omits the echo and always receives the full document.
    await sw.fetchBootstrap('full');
    await sleep(30);
    const full = payloads[payloads.length - 1];
    check('a full resync omits the echo and receives the full document',
      !full.url.includes('plugins_rev=') && Array.isArray(full.plugins.status.descriptors) &&
      full.plugins.status.descriptors.length === 1);

    // A changed document (new object identity, new revision) rides the full
    // descriptor document and pays at most one plugin-gate serialization
    // (parent: 3 - full doc + module region + descriptors).
    state.doc = pluginDocFixture({ status: {
      modules: [neutralModule('example-plugin', { metrics: [{ name: 'calls', value: 42 }] })],
      descriptors: panelDoc().status.descriptors,
    } });
    const changed = await tick();
    check('a changed tick pays at most one plugin-gate serialization (parent: 3)', changed <= 1);
    const changedPayload = payloads[payloads.length - 1];
    check('a stale echo receives the full descriptor document',
      Array.isArray(changedPayload.plugins.status.descriptors) && changedPayload.plugins.status.descriptors.length === 1);
    check('the changed tick repaints the new metric', !!sd.querySelector('#plugin-modules .plug-metric'));
    spy.restore();
    sw.close();
  }

  // ---- the fast walk adopts fast-fact changes under an equal revision ----
  {
    const { sw, sd } = await pluginControlsReady(H, {});
    const base = sw.eval('pluginDoc');
    const bumped = JSON.parse(JSON.stringify(base));
    bumped.status.modules[0].failures = 1;
    sw.applyPluginState(bumped);
    check('a failure bump under an equal revision repaints the module region',
      !!sd.querySelector('.plug-counts .plug-bad'));
    check('a fast-only adoption keeps the descriptor reference',
      sw.eval('pluginDoc.status.descriptors') === base.status.descriptors);
    const metriced = JSON.parse(JSON.stringify(sw.eval('pluginDoc')));
    metriced.status.modules[0].metrics = [{ name: 'calls', value: 7 }];
    sw.applyPluginState(metriced);
    check('a metric change under an equal revision repaints', !!sd.querySelector('.plug-metric'));
    const dropped = JSON.parse(JSON.stringify(sw.eval('pluginDoc')));
    dropped.delivery.dropped = 3;
    sw.applyPluginState(dropped);
    check('a delivery drop under an equal revision repaints',
      sd.querySelector('.plug-delivery').textContent.includes('3 dropped'));
    const node = sd.querySelector('.plug-module');
    sw.applyPluginState(JSON.parse(JSON.stringify(sw.eval('pluginDoc'))));
    check('an equal-revision equal-fast document does no paint work',
      sd.querySelector('.plug-module') === node);
    sw.close();
  }

  // ---- absent or invalid revision is always-changed (deny by default) ----
  {
    const { sw, sd } = await pluginControlsReady(H, {});
    const unversioned = pluginDocFixture();
    sw.applyPluginState(unversioned);
    const node = sd.querySelector('.plug-module');
    sw.applyPluginState(JSON.parse(JSON.stringify(unversioned)));
    check('an unversioned document is always-changed, never signature-deduped',
      sd.querySelector('.plug-module') !== node);
    check('an unversioned adoption clears the retained revision', sw.eval('pluginRetainedRevision()') === '');
    const invalid = pluginDocFixture();
    invalid.revision = 'not-a-revision';
    sw.applyPluginState(invalid);
    const node2 = sd.querySelector('.plug-module');
    sw.applyPluginState(JSON.parse(JSON.stringify(invalid)));
    check('a malformed revision is always-changed too', sd.querySelector('.plug-module') !== node2);
    sw.close();
  }

  // ---- a model-only change repaints descriptors, never the module region ----
  {
    const doc = pluginDocFixture({ status: { descriptors: [{
      plugin_id: 'example-plugin', tools: [],
      panels: [{ id: 'p', title: 'P', data: { last_model: 'Vendor/Model-A:latest' } }],
    }] } });
    const { sw, sd } = await pluginPage(H, { doc });
    sw.setDashView('plugins');
    await settleUntil(() => !!sd.querySelector('.plug-panel'));
    const moduleNode = sd.querySelector('.plug-module');
    const panelNode = sd.querySelector('.plug-panel');
    const mc = { rules: [{ mode: 'lower' }], revision: H.modelFixture([{ mode: 'lower' }]).revision,
      names: { 'Vendor/Model-A:latest': 'model-a' } };
    sw.applyModelCanon(mc, true);
    sw.applyPluginState(sw.eval('pluginDoc'));
    check('a model-only change repaints the descriptor region', sd.querySelector('.plug-panel') !== panelNode);
    check('a model-only change does not rebuild the module region', sd.querySelector('.plug-module') === moduleNode);
    check('the canonicalized model label renders', sd.querySelector('.plug-kv-row dd').textContent === 'model-a');
    sw.close();
  }

  // ---- focus, selection and scroll survive an unchanged resume tick ----
  {
    const { sw, sd } = await pluginControlsReady(H, {});
    const pane = sd.getElementById('view-plugins');
    const source = sd.getElementById('plugin-source');
    source.focus();
    source.value = 'github:owner/repo@v1.0.0';
    source.setSelectionRange(7, 12);
    pane.scrollTop = 40;
    await sw.fetchBootstrap('resume');
    await sleep(30);
    check('an unchanged resume tick keeps the focused form control and its selection',
      sd.activeElement === source && source.selectionStart === 7 && source.selectionEnd === 12 &&
      source.value === 'github:owner/repo@v1.0.0');
    check('an unchanged resume tick keeps the pane scroll', pane.scrollTop === 40);
    sw.close();
  }

  // ---- the admin GET always answers full at the same revision ----
  {
    const { sw } = await pluginPage(H, { doc: panelDoc() });
    const admin = await sw.fetch('/admin/plugins').then(r => r.json());
    check('the admin GET always answers the full document at the retained revision',
      admin.revision === sw.eval('pluginRetainedRevision()') &&
      Array.isArray(admin.status.descriptors) && admin.status.descriptors.length === 1);
    sw.close();
  }
};
