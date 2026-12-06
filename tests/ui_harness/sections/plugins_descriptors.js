// Plugins descriptor rendering boundaries: structured quota meters are bounded
// and finite-validated with an honest unavailable state (never fail-open), every
// guest string is escaped (XSS) and bounded (oversized), identity labels wrap
// unbroken max-length names instead of clipping, unknown shapes degrade to
// key/value text, and money/model strings reuse the shared formatters.
const { pluginPage, pluginDocFixture, neutralModule } = require('../plugin_fixtures');

const panel = (id, data, title) => ({ id, title: title || id, data });
const descriptor = (panels, tools) => ({ plugin_id: 'example-plugin', tools: tools || [], panels });

async function renderDoc(H, state, doc) {
  const page = await pluginPage(H, state);
  page.state.doc = doc;
  page.sw.setDashView('plugins');
  await page.sw.fetchBootstrap('full');
  await H.settleUntil(() => page.sd.querySelectorAll('#plugin-descriptors .plug-panel').length > 0 ||
    page.sd.getElementById('plugin-descriptors').textContent.includes('No plugin panels'));
  return page;
}

module.exports = async function pluginsDescriptors(H) {
  const { check, settleUntil } = H;

  // ---- structured quota meters use the guest's own left value ----
  {
    const doc = pluginDocFixture({ status: { descriptors: [descriptor([panel('usage', {
      quota_status: 'ok', rolling_percent: '62', rolling_left: '38',
      weekly_percent: '81', weekly_left: '19', monthly_percent: '37', monthly_left: '63',
    })])] } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    const meters = [...sd.querySelectorAll('.plug-meter')];
    check('an ok quota renders one bounded meter per window',
      meters.length === 3 && meters.every(m => m.dataset.state === 'ok'));
    const rolling = sd.querySelector('.plug-meter[data-window="rolling"]');
    check('the meter fill is the used percent and the label is the guest left value',
      rolling.querySelector('.plug-meter-rail i').style.width === '62%' &&
      rolling.querySelector('.plug-meter-val').textContent.includes('38% left'));
    // F18h: the rail is decorative and ONE textual label carries both facts
    // once - the used percent rides a visually-hidden prefix beside the
    // compact left readout, so a screen reader never hears the percentage
    // twice (the old role=img label plus the visible value).
    const rail = rolling.querySelector('.plug-meter-rail');
    check('the rail is decorative and one textual label carries both facts once',
      rail.getAttribute('aria-hidden') === 'true' && !rail.hasAttribute('aria-label') &&
      !rail.hasAttribute('role') &&
      rolling.querySelector('.plug-meter-val').textContent === '62% used, 38% left');
    check('the quota group is marked ok', sd.querySelector('.plug-quota').dataset.quota === 'ok');
    sw.close();
  }

  // ---- quota facts render once: the key/value pass never repeats them ----
  {
    const doc = pluginDocFixture({ status: { descriptors: [descriptor([panel('usage', {
      quota_status: 'ok', rolling_percent: '62', rolling_left: '38',
      weekly_percent: '81', weekly_left: '19', monthly_percent: '37', monthly_left: '63',
      requests: '12', provider: 'example.test',
    })])] } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    const kvKeys = [...sd.querySelectorAll('.plug-kv-row dt')].map(dt => dt.textContent);
    check('the quota facts render once as meters, never again as key/value rows',
      sd.querySelectorAll('.plug-quota').length === 1 &&
      !kvKeys.some(k => k === 'quota_status' || /_(percent|left)$/.test(k) ||
        k === 'rolling' || k === 'weekly' || k === 'monthly') &&
      kvKeys.includes('requests') && kvKeys.includes('provider'));
    sw.close();
  }

  // ---- malformed quota fails closed, never fail-open 100% left ----
  {
    const doc = pluginDocFixture({ status: { descriptors: [descriptor([panel('usage', {
      quota_status: 'ok', rolling_percent: 'not-a-number', rolling_left: '',
      weekly_percent: '1e999', weekly_left: '50', monthly_percent: '150', monthly_left: '-5',
    })])] } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    const meters = [...sd.querySelectorAll('.plug-meter')];
    check('malformed, infinite and out-of-range quota windows are unavailable',
      meters.length === 3 && meters.every(m => m.dataset.state === 'unavailable'));
    check('no malformed window paints a fail-open gauge or a 100% left label',
      !sd.querySelector('.plug-meter-rail') && !sd.getElementById('plugin-descriptors').textContent.includes('100% left'));
    sw.close();
  }

  // ---- a non-ok quota_status is unavailable whole; missing keys are unavailable ----
  {
    const doc = pluginDocFixture({ status: { descriptors: [
      descriptor([panel('a', { quota_status: 'unavailable', rolling_percent: '10', rolling_left: '90' })]),
      descriptor([panel('b', { quota_status: 'ok', rolling_percent: '10' })]),
    ] } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    check('a non-ok quota_status renders the whole group unavailable',
      sd.querySelector('.plug-quota[data-quota="unavailable"]') &&
      sd.querySelector('.plug-quota[data-quota="unavailable"]').textContent.includes('unavailable'));
    check('a window missing its left value is unavailable, not derived',
      sd.querySelector('.plug-meter[data-window="rolling"]').dataset.state === 'unavailable');
    sw.close();
  }

  // ---- XSS payloads are escaped to text, never rendered as markup ----
  {
    const xss = '<img src=x onerror=alert(1)>';
    const doc = pluginDocFixture({ status: { descriptors: [descriptor(
      [panel('p', { note: xss, cost: '1.5' })],
      [{ name: xss, description: '<script>alert(2)</script>', capability: 'log' }],
    )] } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    const box = sd.getElementById('plugin-descriptors');
    check('an img-onerror panel value renders as escaped text, not an element',
      box.querySelectorAll('img').length === 0 && box.textContent.includes(xss));
    check('a tool name/description XSS payload renders as text, not script',
      box.querySelectorAll('script').length === 0 && box.textContent.includes('<script>alert(2)</script>'));
    sw.close();
  }

  // ---- oversized strings stay bounded through vt ----
  {
    const big = 'x'.repeat(5000);
    const doc = pluginDocFixture({ status: { descriptors: [descriptor([panel('p', { note: big })])] } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    const vt = sd.querySelector('#plugin-descriptors .plug-kv-row dd .vt');
    check('an oversized value is rendered through the bounded vt owner',
      !!vt && vt.textContent.length === 5000 && sw.getComputedStyle(vt).whiteSpace === 'nowrap' &&
      sw.getComputedStyle(vt).textOverflow === 'ellipsis');
    sw.close();
  }

  // ---- an unbroken max-length tool name wraps instead of clipping ----
  {
    const name = 't'.repeat(128);
    const doc = pluginDocFixture({ status: { descriptors: [descriptor(
      [panel('p', { note: 'ok' })],
      [{ name, capability: 'log', description: '' }],
    )] } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    const label = sd.querySelector('#plugin-descriptors .plug-tool-name');
    check('a 128-byte unbroken tool name renders whole and wraps anywhere',
      !!label && label.textContent === name && sw.getComputedStyle(label).overflowWrap === 'anywhere');
    check('the sibling identity labels share the anywhere wrap',
      ['#plugin-modules .plug-id', '#plugin-descriptors .plug-descriptor-hd',
        '#plugin-descriptors .plug-cap', '#plugin-descriptors .plug-panel-hd'].every(sel => {
        const el = sd.querySelector(sel);
        return !!el && sw.getComputedStyle(el).overflowWrap === 'anywhere';
      }));
    sw.close();
  }

  // ---- vt-routed labels keep their ellipsis-plus-title contract (R9-C5a):
  // the module file and the tool description render through vt(), whose span
  // is nowrap with an ellipsis and carries the whole text in its title. A
  // wrap rule on the parent cannot act on a nowrap child and only contradicts
  // the stylesheet's own comment, so the parent must not declare one. ----
  {
    const module = 'm'.repeat(128) + '.mvplugin';
    const description = 'd'.repeat(128);
    const doc = pluginDocFixture({ status: {
      modules: [neutralModule('example-plugin', { module })],
      descriptors: [descriptor([panel('p', { note: 'ok' })], [{ name: 'tool', description, capability: 'log' }])],
    } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    for (const sel of ['#plugin-modules .plug-file', '#plugin-descriptors .plug-tool-desc']) {
      const parent = sd.querySelector(sel);
      const label = parent && parent.querySelector('.vt');
      check(`${sel} keeps the ellipsis-plus-title contract through vt`,
        !!label && sw.getComputedStyle(parent).overflowWrap !== 'anywhere' &&
        sw.getComputedStyle(label).whiteSpace === 'nowrap' &&
        sw.getComputedStyle(label).textOverflow === 'ellipsis' &&
        label.title === label.textContent);
    }
    sw.close();
  }

  // ---- oversized module identity labels wrap or recover through vt (R2-C19):
  // the version pattern and license field carry no length cap at the trust
  // boundary, so the display must wrap or recover every unbounded label ----
  {
    const version = '9'.repeat(4000);
    const license = 'L'.repeat(16384);
    const metric = 'm'.repeat(128);
    const archive = 'a'.repeat(300) + '.mvplugin';
    const doc = pluginDocFixture({ status: {
      modules: [neutralModule('example-plugin', { version, license, metrics: [{ name: metric, value: 1 }] })],
      recoveries: [{ id: 'example-plugin', version: '0.9.0', archive }],
    } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    const ver = sd.querySelector('#plugin-modules .plug-ver');
    check('an unbounded guest version renders whole and wraps anywhere',
      !!ver && ver.textContent === 'v' + version && sw.getComputedStyle(ver).overflowWrap === 'anywhere');
    const lic = sd.querySelector('#plugin-modules .plug-license .vt');
    check('an oversized license recovers through the bounded vt owner',
      !!lic && lic.textContent === license && lic.title === license &&
      sw.getComputedStyle(lic).whiteSpace === 'nowrap' && sw.getComputedStyle(lic).textOverflow === 'ellipsis');
    const met = sd.querySelector('#plugin-modules .plug-metric');
    check('an unbroken max-length metric name wraps anywhere',
      !!met && met.textContent.includes(metric) && sw.getComputedStyle(met).overflowWrap === 'anywhere');
    const row = sd.querySelector('#plugin-modules .plug-recoveries li');
    const recVt = row && row.querySelector('.vt');
    check('a recovery row wraps and its archive token recovers through vt',
      !!row && sw.getComputedStyle(row).overflowWrap === 'anywhere' &&
      !!recVt && recVt.textContent === archive && recVt.title === archive);
    sw.close();
  }

  // ---- the ABI chip is gone (F18f): the manifest boundary rejects every
  // value but v1 (PluginManifest.Validate), so a per-row chip could never
  // differ from the current ABI - repeated noise on every module row. ----
  {
    const { sw, sd } = await pluginPage(H, {});
    sw.setDashView('plugins');
    await settleUntil(() => sd.querySelector('.plug-module'));
    const hd = sd.querySelector('.plug-module-hd');
    check('the module header renders id and version without a constant ABI chip',
      !sd.querySelector('.plug-abi') && !!hd.querySelector('.plug-id') && !!hd.querySelector('.plug-ver'));
    const css = H.fs.readFileSync(H.path.join(H.STATIC, 'css', 'dashboard.css'), 'utf8');
    check('no orphaned plug-abi rule remains in the stylesheet', !css.includes('.plug-abi'));
    sw.close();
  }

  // ---- unknown shapes degrade to key/value text; money/model reuse owners ----
  {
    const doc = pluginDocFixture({ status: { descriptors: [descriptor([panel('p', {
      custom_key: 'custom value', cost: '1.5', last_model: 'Vendor/Model-A:latest', model_list: 'Vendor/Model-A:latest, model-b',
    })])] } });
    const page = await renderDoc(H, {}, doc);
    const { sw, sd } = page;
    // The canonicalizer is a server-dictionary lookup (Go owns the rule
    // execution, never a client regex), so seed the authoritative names map and
    // re-apply through the production gate: the model revision busts the
    // signature and the panels re-canonicalize.
    const mc = { rules: [{ mode: 'lower' }], revision: H.modelFixture([{ mode: 'lower' }]).revision,
      names: { 'Vendor/Model-A:latest': 'model-a', 'model-b': 'model-b' } };
    sw.applyModelCanon(mc, true);
    sw.applyPluginState(sw.eval('pluginDoc'));
    const valOf = key => {
      const r = [...sd.querySelectorAll('.plug-kv-row')].find(x => x.querySelector('dt').textContent === key);
      return r ? r.querySelector('dd').textContent : null;
    };
    await settleUntil(() => valOf('last_model') === 'model-a');
    check('an unknown panel shape renders as bounded key/value text with no quota group',
      !sd.querySelector('.plug-quota') && valOf('custom_key') === 'custom value');
    check('money routes through fmtMoney', valOf('cost') === '$1.5');
    check('model strings route through groupByCanonical',
      valOf('last_model') === 'model-a' && valOf('model_list') === 'model-a, model-b');
    sw.close();
  }

  // ---- the formatter-key vocabulary has one owner and is documented
  // mechanically (F17): the skill reference and the authoring guide list
  // exactly the keys plugins.js declares, so a new formatter key cannot ship
  // undocumented and a removed one cannot linger in prose. ----
  {
    const root = H.path.resolve(H.STATIC, '..', '..', '..');
    const js = H.fs.readFileSync(H.path.join(H.STATIC, 'js', 'plugins.js'), 'utf8');
    const block = /const PLUG_KEY_FORMATTERS = new Map\(\[([\s\S]*?)\]\);/.exec(js);
    const owner = block ? [...block[1].matchAll(/\['([a-z_]+)'/g)].map(m => m[1]) : [];
    const section = (text, head) => {
      const start = text.indexOf(head);
      if (start < 0) return '';
      const rest = text.slice(start + head.length);
      const end = rest.indexOf('\n## ');
      return end < 0 ? rest : rest.slice(0, end);
    };
    const listed = text => [...text.matchAll(/^- `([a-z_]+)`/gm)].map(m => m[1]);
    const skill = H.fs.readFileSync(H.path.join(root, 'skills', 'millivolt-plugin', 'references', 'ui-descriptors.md'), 'utf8');
    const guide = H.fs.readFileSync(H.path.join(root, 'docs', 'plugin-authoring.md'), 'utf8');
    check('the formatter-key vocabulary is declared beside the quota windows', owner.length > 0);
    check('the skill reference lists exactly the formatter-key owner',
      owner.length > 0 && JSON.stringify(listed(section(skill, '## Formatter keys'))) === JSON.stringify(owner));
    check('the authoring guide lists exactly the formatter-key owner',
      owner.length > 0 && JSON.stringify(listed(section(guide, '## UI descriptor contract'))) === JSON.stringify(owner));
  }

  // ---- bidi and zero-width format controls are stripped at the descriptor
  // RENDER boundary (F18i): one owner cleans every guest string, keys
  // included, before any escape sink. Cleaning is render-time only - the
  // retained document keeps its raw strings, so a retention merge stays
  // idempotent - and normal text (symbols, accents, CJK) is untouched. Cf
  // includes the zero-width joiner, so emoji ZWJ sequences render split:
  // accepted for this text-only surface and pinned here (A2-N2). ----
  {
    const hostile = 'price\u202E100\u200B\uFEFF';
    const doc = pluginDocFixture({ status: { descriptors: [
      descriptor(
        [panel('p\u200B', { ['note\u202E']: hostile, cost: '1.5', ['__proto__']: 'plain' }, 'Title\u2066x\u2069'),
          panel('normal', { note: '▰ REQ 12 · ▰ ERR 0', accent: 'café 模型' }),
          panel('emoji', { family: '👨\u200D👩\u200D👧 🚀' })],
        [{ name: 'tool\u200B', capability: 'log', description: 'desc\u202Eend' }],
      ),
    ] } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    const box = sd.getElementById('plugin-descriptors');
    check('bidi and zero-width controls are stripped from every rendered descriptor string',
      !/\p{Cf}/u.test(box.textContent) && box.textContent.includes('price100') &&
      box.textContent.includes('Titlex') && box.textContent.includes('descend'));
    const kv = key => {
      const r = [...box.querySelectorAll('.plug-kv-row')].find(x => x.querySelector('dt').textContent === key);
      return r ? r.querySelector('dd').textContent : null;
    };
    check('a cleaned data key renders as a normal row and the money formatter still applies',
      kv('note') === 'price100' && kv('cost') === '$1.5' &&
      !!box.querySelector('.plug-tool-name') && box.querySelector('.plug-tool-name').textContent === 'tool');
    check('a __proto__ data key rebuilds as an own plain row, never a prototype',
      kv('__proto__') === 'plain' && !box.querySelector('.plug-quota'));
    check('normal descriptor text is untouched by the stripping',
      box.textContent.includes('▰ REQ 12 · ▰ ERR 0') && box.textContent.includes('café 模型'));
    check('an emoji ZWJ sequence renders split and a standalone emoji survives',
      kv('family') === '👨👩👧 🚀');
    const retained = sw.eval('pluginDoc');
    check('the retained document keeps its raw strings (render-time cleaning only)',
      retained.status.descriptors[0].panels[0].data['note\u202E'] === hostile);
    check('the retained document keeps the raw ZWJ sequence (render-time split only)',
      retained.status.descriptors[0].panels[2].data.family === '👨\u200D👩\u200D👧 🚀');
    const hasCleaner = sw.eval('typeof plugStripFormatControls === "function"');
    check('stripping is idempotent, so a retention merge never double-applies it',
      hasCleaner && sw.eval('JSON.stringify(plugStripFormatControls(plugStripFormatControls(pluginDoc.status.descriptors[0]))) === JSON.stringify(plugStripFormatControls(pluginDoc.status.descriptors[0]))'));
    sw.close();
  }

  // ---- empty descriptors and failures>0 rendering ----
  {
    const doc = pluginDocFixture({ status: {
      modules: [neutralModule('example-plugin', { failures: 3, denials: 2 })], descriptors: [],
    } });
    const { sw, sd } = await pluginPage(H, { doc });
    sw.setDashView('plugins');
    await settleUntil(() => sd.querySelector('.plug-module'));
    check('an empty descriptor list says no panels were declared',
      sd.getElementById('plugin-descriptors').textContent.includes('No plugin panels'));
    const counts = sd.querySelector('.plug-counts');
    check('failures and denials render with their warn/error tones',
      counts.textContent.includes('3 failures') && counts.textContent.includes('2 denials') &&
      counts.querySelector('.plug-bad') && counts.querySelector('.plug-warn'));
    sw.close();
  }

  // ---- a 128-byte unbroken tool description stays recoverable through vt ----
  {
    const desc = 'd'.repeat(128);
    const doc = pluginDocFixture({ status: { descriptors: [descriptor(
      [panel('p', { note: 'ok' })],
      [{ name: 'tool', capability: 'log', description: desc }],
    )] } });
    const { sw, sd } = await renderDoc(H, {}, doc);
    const el = sd.querySelector('#plugin-descriptors .plug-tool-desc .vt');
    check('a 128-byte unbroken tool description renders whole through the vt owner',
      !!el && el.textContent === desc && el.title === desc &&
      sw.getComputedStyle(el).whiteSpace === 'nowrap' &&
      sw.getComputedStyle(el).textOverflow === 'ellipsis');
    sw.close();
  }

  // ---- a long unbroken receipt wraps instead of overflowing (M13) ----
  {
    const { sw, sd } = await pluginPage(H, {});
    sw.setDashView('plugins');
    const receipt = 'Inbox scan: 0 installed, 1 failed of 1 scanned (' +
      'f'.repeat(200) + '.mvplugin: invalid filename)';
    sw.pluginReceipt(receipt, false, true);
    const el = sd.getElementById('plugin-status');
    check('a long unbroken receipt renders whole on the live region',
      el.textContent === receipt);
    check('the receipt line wraps anywhere instead of overflowing the pane',
      sw.getComputedStyle(el).overflowWrap === 'anywhere');
    sw.close();
  }
};