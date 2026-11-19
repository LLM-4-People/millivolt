// Plugins view shell: the operator-controlled tab strip's ARIA, keyboard nav,
// persistence and hash integration, and the signature-gated render that keeps
// focus/selection/scroll across an unchanged bootstrap tick. Each scenario gets
// an isolated page so no operator state leaks between them.
const { pluginPage, pluginDocFixture, neutralModule } = require('../plugin_fixtures');

module.exports = async function pluginsView(H) {
  const { check, settleUntil, sleep } = H;

  // ---- ARIA + structure: a real tablist inside <main> ----
  {
    const { sw, sd } = await pluginPage(H);
    const main = sd.getElementById('main');
    const strip = sd.getElementById('view-tabs');
    const trafficTab = sd.getElementById('view-tab-traffic');
    const pluginsTab = sd.getElementById('view-tab-plugins');
    const trafficPanel = sd.getElementById('view-traffic');
    const pluginsPanel = sd.getElementById('view-plugins');
    check('the view strip and both panels live inside main',
      strip.closest('main') === main && trafficPanel.closest('main') === main && pluginsPanel.closest('main') === main);
    check('the strip is a tablist and the tabs are tabs with controls/selected',
      strip.getAttribute('role') === 'tablist' &&
      trafficTab.getAttribute('role') === 'tab' && pluginsTab.getAttribute('role') === 'tab' &&
      trafficTab.getAttribute('aria-controls') === 'view-traffic' &&
      pluginsTab.getAttribute('aria-controls') === 'view-plugins' &&
      trafficTab.getAttribute('aria-selected') === 'true' &&
      pluginsTab.getAttribute('aria-selected') === 'false');
    check('the panels are tabpanels labelled by their tabs',
      trafficPanel.getAttribute('role') === 'tabpanel' && pluginsPanel.getAttribute('role') === 'tabpanel' &&
      trafficPanel.getAttribute('aria-labelledby') === 'view-tab-traffic' &&
      pluginsPanel.getAttribute('aria-labelledby') === 'view-tab-plugins');
    check('the roving tabindex selects only the active tab',
      trafficTab.tabIndex === 0 && pluginsTab.tabIndex === -1 &&
      !trafficPanel.hidden && pluginsPanel.hidden);
    sw.close();
  }

  // ---- keyboard: arrows/Home/End move selection and focus together ----
  {
    const { sw, sd } = await pluginPage(H);
    const trafficTab = sd.getElementById('view-tab-traffic');
    const pluginsTab = sd.getElementById('view-tab-plugins');
    const press = (el, key) => el.dispatchEvent(new sw.KeyboardEvent('keydown', { key, bubbles: true }));
    trafficTab.focus();
    press(trafficTab, 'ArrowRight');
    await settleUntil(() => pluginsTab.getAttribute('aria-selected') === 'true');
    check('ArrowRight selects and focuses the plugins tab',
      pluginsTab.getAttribute('aria-selected') === 'true' && sd.activeElement === pluginsTab &&
      !sd.getElementById('view-plugins').hidden && sd.getElementById('view-traffic').hidden &&
      pluginsTab.tabIndex === 0 && trafficTab.tabIndex === -1);
    press(pluginsTab, 'ArrowLeft');
    await settleUntil(() => trafficTab.getAttribute('aria-selected') === 'true');
    check('ArrowLeft returns to the traffic tab', trafficTab.getAttribute('aria-selected') === 'true' && sd.activeElement === trafficTab);
    press(trafficTab, 'End');
    await settleUntil(() => pluginsTab.getAttribute('aria-selected') === 'true');
    check('End jumps to the last tab', pluginsTab.getAttribute('aria-selected') === 'true');
    press(pluginsTab, 'Home');
    await settleUntil(() => trafficTab.getAttribute('aria-selected') === 'true');
    check('Home jumps to the first tab', trafficTab.getAttribute('aria-selected') === 'true');
    // A modified arrow stays with the browser (Back/Forward), never the strip.
    trafficTab.focus();
    press(trafficTab, 'ArrowRight');
    await settleUntil(() => pluginsTab.getAttribute('aria-selected') === 'true');
    pluginsTab.dispatchEvent(new sw.KeyboardEvent('keydown', { key: 'ArrowLeft', altKey: true, bubbles: true }));
    await sleep(20);
    check('Alt+ArrowLeft does not switch the view (browser Back stays intact)',
      pluginsTab.getAttribute('aria-selected') === 'true');
    sw.close();
  }

  // ---- persistence + hash integration ----
  {
    const { sw, sd } = await pluginPage(H);
    sw.setDashView('plugins');
    await settleUntil(() => sw.eval('currentDashView') === 'plugins');
    check('selecting plugins persists the choice and writes the hash marker',
      sw.localStorage.getItem('dash.view') === 'plugins' && sw.location.hash.includes('view/plugins'));
    // A scoped deep link without a view marker is the default view, and keeps scope.
    sw.location.hash = '#/provider/p.example';
    sw.syncDashView();
    check('a scoped hash without a view marker routes to traffic and keeps the filter',
      sw.eval('currentDashView') === 'traffic' &&
      sw.eval('explorerState().filters.some(f => f.dim === "provider" && f.id === "p.example")'));
    // A view marker deep link selects plugins without scoping anything.
    sw.location.hash = '#/view/plugins';
    sw.syncDashView();
    check('a view/plugins deep link selects the plugins view with no filter',
      sw.eval('currentDashView') === 'plugins' && sw.eval('explorerState().filters.length') === 0);
    // An empty root hash seeds from the persisted choice.
    sw.localStorage.setItem('dash.view', 'plugins');
    sw.location.hash = '';
    sw.bootDashView();
    await settleUntil(() => sw.location.hash.includes('view/plugins'));
    check('a fresh root load restores the persisted plugins view into the hash',
      sw.eval('currentDashView') === 'plugins' && sw.location.hash.includes('view/plugins'));
    sw.close();
  }

  // ---- render gate: focus + selection survive an unchanged tick ----
  {
    const { sw, sd, state } = await pluginPage(H);
    sw.setDashView('plugins');
    await settleUntil(() => !sd.getElementById('view-plugins').hidden);
    const source = sd.getElementById('plugin-source');
    source.focus();
    source.value = 'github:owner/repo@v1.0.0';
    source.setSelectionRange(7, 12);
    const modulesBox = sd.getElementById('plugin-modules');
    const moduleNode = modulesBox.querySelector('.plug-module');
    // An identical bootstrap tick: the signature gate must do no paint work.
    await sw.fetchBootstrap('full');
    await sleep(30);
    check('an unchanged tick keeps the focused form control and its selection',
      sd.activeElement === source && source.selectionStart === 7 && source.selectionEnd === 12 &&
      source.value === 'github:owner/repo@v1.0.0');
    check('an unchanged tick does not rebuild the module region',
      modulesBox.querySelector('.plug-module') === moduleNode);
    // A genuine content change rebuilds the module region but restores focus to
    // the same control identity, and the static form keeps its draft value.
    const checkBtn = modulesBox.querySelector('[data-focus-key="check-example-plugin"]');
    checkBtn.focus();
    state.doc = pluginDocFixture({ status: { modules: [neutralModule('example-plugin', { metrics: [{ name: 'calls', value: 42 }] })] } });
    await sw.fetchBootstrap('full');
    await settleUntil(() => sd.querySelector('#plugin-modules .plug-metric'));
    check('a changed tick restores focus to the same module action identity',
      sd.activeElement && sd.activeElement.dataset.focusKey === 'check-example-plugin');
    check('a changed tick never rebuilds the static install form draft',
      sd.getElementById('plugin-source').value === 'github:owner/repo@v1.0.0');
    sw.close();
  }

  // ---- config-driven availability mirrors the server gates (R2-C18):
  // requirePluginStorage runs before every install mode dispatch, and the
  // remote check requires downloads plus a configured trust store, so the
  // controls must answer the same availability the server would ----
  {
    const control = (sd, action) => sd.querySelector(`[data-operator="${action}"]`);
    // Storage unconfigured: install-source and inbox join upload in the
    // disabled set; the remote check needs no storage and stays available.
    const noStorage = await pluginPage(H, { doc: pluginDocFixture({ config: { dir: '', lock_file: '' } }) });
    noStorage.sw.setDashView('plugins');
    await settleUntil(() => noStorage.sd.getElementById('plugin-summary').textContent.length > 0);
    check('install-source and inbox are disabled when plugin storage is unconfigured',
      control(noStorage.sd, 'plugin-install-source').disabled && control(noStorage.sd, 'plugin-inbox').disabled);
    check('the remote check stays available without storage when downloads and trust are configured',
      !control(noStorage.sd, 'plugin-check').disabled);
    noStorage.sw.close();
    // Trust unconfigured: the check button mirrors the server's 403 gate.
    const noTrust = await pluginPage(H, { doc: pluginDocFixture({ config: { trust_configured: false } }) });
    noTrust.sw.setDashView('plugins');
    await settleUntil(() => noTrust.sd.getElementById('plugin-summary').textContent.length > 0);
    check('the remote check is disabled when the trust store is unconfigured',
      control(noTrust.sd, 'plugin-check').disabled);
    check('install-source and inbox stay available with storage and downloads configured',
      !control(noTrust.sd, 'plugin-install-source').disabled && !control(noTrust.sd, 'plugin-inbox').disabled);
    noTrust.sw.close();
    // Fully configured: every management control is available.
    const ready = await pluginPage(H);
    ready.sw.setDashView('plugins');
    await settleUntil(() => ready.sd.getElementById('plugin-summary').textContent.length > 0);
    check('every install and check control is available when storage, downloads and trust are configured',
      !control(ready.sd, 'plugin-install-source').disabled && !control(ready.sd, 'plugin-inbox').disabled &&
      !control(ready.sd, 'plugin-check').disabled);
    ready.sw.close();
  }

  // ---- empty and disabled states ----
  {
    const { sw, sd } = await pluginPage(H, { doc: pluginDocFixture({ status: { enabled: false, modules: [], descriptors: [] } }) });
    sw.setDashView('plugins');
    await settleUntil(() => sd.getElementById('plugin-summary').textContent.length > 0);
    check('an empty disabled plugin set says so honestly',
      sd.getElementById('plugin-summary').textContent === 'disabled' &&
      sd.getElementById('plugin-modules').textContent.includes('No plugin modules are loaded') &&
      sd.getElementById('plugin-descriptors').textContent.includes('No plugin panels'));
    sw.close();
  }

  // ---- tap targets: the allowance label wraps the checkbox, so the label
  // is the tap target and both plugin media blocks must raise it to the
  // shared --tap rung like every sibling control (R2-C26). jsdom applies
  // neither media query, so the parsed declarations are the contract. ----
  {
    const css = H.fs.readFileSync(H.path.join(H.STATIC, 'css', 'dashboard.css'), 'utf8');
    const blocks = [...css.matchAll(/@media ([^{]+)\{((?:[^{}]*\{[^{}]*\})*[^{}]*)\}/g)]
      .filter(match => match[2].includes('.plug-file-input'));
    check('the capability-allowance label takes the tap rung in both plugin media blocks',
      blocks.length === 2 &&
      blocks.some(match => match[1].includes('max-width: 800px')) &&
      blocks.some(match => match[1].includes('pointer: coarse')) &&
      blocks.every(match => /\.plug-allow-label\s*\{[^}]*min-height:\s*var\(--tap\)/.test(match[2])));
    check('the existing plugin touch rows keep their tap rung',
      blocks.length === 2 && blocks.every(match =>
        /\.plug-file-input, \.plug-source-input \{[^}]*min-height:\s*var\(--tap\)/.test(match[2]) &&
        /\.plug-actions \.btn, \.plug-global \.btn, \.plug-install \.btn, \.plug-candidate \.btn \{[^}]*min-height:\s*var\(--tap\)/.test(match[2])));
  }

  // ---- named typography rule: the boot-bound note is explanatory prose,
  // so it stays in the sans while the status readout beside it keeps the
  // mono instrument voice (DESIGN.md "The Readout Is Mono Rule", R2-C27). ----
  {
    const css = H.fs.readFileSync(H.path.join(H.STATIC, 'css', 'dashboard.css'), 'utf8');
    const note = /\.plugin-note\s*\{([^}]*)\}/.exec(css);
    const status = /\.plugin-status\s*\{([^}]*)\}/.exec(css);
    check('the plugin note is sans prose while the status readout stays mono',
      !!note && /font:\s*11px\/1\.5\s+var\(--sans\)/.test(note[1]) &&
      note[1].includes('color: var(--muted)') &&
      !!status && /font:\s*11px\s+var\(--mono\)/.test(status[1]));
  }
};