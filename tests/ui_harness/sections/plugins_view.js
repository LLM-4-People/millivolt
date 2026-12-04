// Plugins view shell: the operator-controlled tab strip's ARIA, keyboard nav,
// persistence and hash integration, and the signature-gated render that keeps
// focus/selection/scroll across an unchanged bootstrap tick. Each scenario gets
// an isolated page so no operator state leaks between them.
const { pluginPage, pluginDocFixture, neutralModule, installPluginStub } = require('../plugin_fixtures');

module.exports = async function pluginsView(H) {
  const { check, settleUntil, sleep, assembleHTML, dashboardDOM, loaded, pageOptions } = H;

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

  // ---- apply never persists (F13): a deep link selects the view without
  // overwriting the operator's saved default; only the tab press and the
  // empty-hash boot seed write storage. ----
  {
    const { sw } = await pluginPage(H);
    sw.localStorage.setItem('dash.view', 'plugins');
    sw.location.hash = '#/provider/p.example';
    sw.syncDashView();
    check('a scoped deep link applies traffic without rewriting the saved plugins default',
      sw.eval('currentDashView') === 'traffic' && sw.localStorage.getItem('dash.view') === 'plugins');
    sw.localStorage.setItem('dash.view', 'traffic');
    sw.location.hash = '#/view/plugins';
    sw.syncDashView();
    check('a view deep link applies plugins without persisting over a different saved default',
      sw.eval('currentDashView') === 'plugins' && sw.localStorage.getItem('dash.view') === 'traffic');
    sw.setDashView('traffic');
    await settleUntil(() => sw.eval('currentDashView') === 'traffic');
    check('the operator tab press persists the choice', sw.localStorage.getItem('dash.view') === 'traffic');
    sw.close();
  }
  {
    // A boot with a view marker is a hash-driven apply: it never persists.
    const dom = dashboardDOM(assembleHTML(), { ...pageOptions,
      url: 'http://127.0.0.1:8081/#/view/plugins',
      beforeParse(win) {
        pageOptions.beforeParse(win);
        win.localStorage.setItem('dash.view', 'traffic');
      } });
    await loaded(dom);
    const sw = dom.window;
    await settleUntil(() => sw.eval('currentDashView') === 'plugins');
    check('booting a view deep link applies it without persisting over the saved default',
      sw.eval('currentDashView') === 'plugins' && sw.localStorage.getItem('dash.view') === 'traffic');
    sw.close();
  }
  {
    // The empty-hash boot seed remembers the resolved view, default included.
    const { sw } = await pluginPage(H);
    check('a fresh root load seeds storage with the resolved default view',
      sw.localStorage.getItem('dash.view') === 'traffic');
    sw.close();
  }

  // ---- a deliberate press persists even when the view is already displayed
  // (N2): after a deep link, pressing the displayed view's own tab makes it
  // the operator's default (the F13 contract). The apply and hash write stay
  // a no-op for the current view, so scope and history are untouched. ----
  {
    const { sw, sd } = await pluginPage(H);
    sw.localStorage.setItem('dash.view', 'plugins');
    sw.location.hash = '#/view/traffic';
    sw.syncDashView();
    check('the traffic deep link applies without persisting over the saved plugins default',
      sw.eval('currentDashView') === 'traffic' && sw.localStorage.getItem('dash.view') === 'plugins');
    const before = sw.history.length;
    sd.getElementById('view-tab-traffic').click();
    await sleep(20);
    check("pressing the displayed view's own tab persists it as the default",
      sw.localStorage.getItem('dash.view') === 'traffic' && sw.eval('currentDashView') === 'traffic');
    check('the same-view press writes no hash or history entry',
      sw.location.hash === '#/view/traffic' && sw.history.length === before);
    sw.close();
  }

  // ---- the boot seed pushes no history entry (F14): reloading with a saved
  // non-default view keeps history.length unchanged, so Back leaves the page
  // instead of returning to the same document in the default view. The seeded
  // hash still reaches the navigation callback, and a later push still adds
  // an entry. ----
  {
    const dom = dashboardDOM(assembleHTML(), { ...pageOptions,
      beforeParse(win) {
        pageOptions.beforeParse(win);
        win.localStorage.setItem('dash.view', 'plugins');
      } });
    await loaded(dom);
    const sw = dom.window;
    await settleUntil(() => sw.eval('currentDashView') === 'plugins' && sw.location.hash.includes('view/plugins'));
    check('the boot seed restores the saved view without a history entry',
      sw.history.length === 1 && sw.location.hash.includes('view/plugins'));
    await settleUntil(() => sw.eval('_routedHash') === sw.location.hash);
    check('the seeded hash still reaches the navigation callback',
      sw.eval('_routedHash') === sw.location.hash);
    const afterBoot = sw.history.length;
    sw.navigateTo([{ dim: 'provider', id: 'p.example' }]);
    await settleUntil(() => sw.location.hash.includes('provider/p.example') && sw.eval('_routedHash') === sw.location.hash);
    check('a later push navigation still creates a history entry', sw.history.length === afterBoot + 1);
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

  // ---- R6-C6: metric names and the license are guest-controlled free text
  // that the server bounds but does not charset-pin, so the module region
  // passes through the same format-control cleaner as the descriptors. The
  // retained document keeps its raw strings (render-time cleaning only).
  // R7-C6: the staged install source (lock-file text) and the installs_error
  // alert (the configured lock path) are operator-controlled strings that
  // reach the same region and pass through the same cleaner.
  // R6-C20: the delivery and recoveries rows are named groups, distinct from
  // the empty-state text that runs into them in the container's text. ----
  {
    const state = { doc: pluginDocFixture({
      status: {
        modules: [neutralModule('hostile', { license: '\u202Emit', metrics: [{ name: '\u202Esv.exe', value: 3 }] })],
        recoveries: [{ id: 'rec\u202Eovered', version: '1.0.0', archive: 'a.mvplugin' }],
      },
      installs: [{ id: 'staged', staged: 'load', version: '1.0.0', source: 'github:o/r\u202E@v1' }],
    }) };
    const { sw, sd } = await pluginPage(H, state);
    sw.setDashView('plugins');
    await settleUntil(() => sd.querySelector('#plugin-modules .plug-metric'));
    const box = sd.getElementById('plugin-modules');
    check('bidi and zero-width controls are stripped from the module region text',
      !/\p{Cf}/u.test(box.textContent) && box.textContent.includes('sv.exe 3') &&
      box.querySelector('.plug-license').textContent === 'mit');
    check('a staged install source is cleaned like the module rows',
      !!box.querySelector('.plug-staged') && box.querySelector('.plug-staged .plug-file').textContent === 'github:o/r@v1');
    check('the retained document keeps the raw metric name and license (render-time cleaning only)',
      sw.eval('pluginDoc').status.modules[0].metrics[0].name === '\u202Esv.exe' &&
      sw.eval('pluginDoc').status.modules[0].license === '\u202Emit');
    const delivery = box.querySelector('.plug-delivery');
    const recoveries = box.querySelector('.plug-recoveries');
    check('the delivery and recoveries rows are named groups, distinct from the empty-state text',
      delivery.getAttribute('role') === 'group' && delivery.getAttribute('aria-label') === 'Delivery queue' &&
      recoveries.getAttribute('role') === 'group' && recoveries.getAttribute('aria-label') === 'Boot recoveries' &&
      !/\p{Cf}/u.test(recoveries.textContent));
    sw.close();
  }
  {
    // R7-C6: the installs_error alert embeds the configured lock path.
    const state = { doc: pluginDocFixture({ installs_error: 'plugin locks "/srv/\u200Block.json": invalid' }) };
    const { sw, sd } = await pluginPage(H, state);
    sw.setDashView('plugins');
    await settleUntil(() => sd.querySelector('#plugin-modules .plug-bad'));
    const box = sd.getElementById('plugin-modules');
    check('the installs_error alert is cleaned of format controls',
      !/\p{Cf}/u.test(box.textContent) && box.textContent.includes('/srv/lock.json'));
    sw.close();
  }
  {
    // The empty state and the delivery row are siblings: the container's text
    // runs them together, so the row needs its own accessible name.
    const state = { doc: pluginDocFixture({ status: { modules: [] } }) };
    const { sw, sd } = await pluginPage(H, state);
    sw.setDashView('plugins');
    await settleUntil(() => sd.querySelector('#plugin-modules .plug-delivery'));
    const delivery = sd.querySelector('#plugin-modules .plug-delivery');
    check('the delivery row has an accessible name distinct from the empty-state text',
      sd.querySelector('#plugin-modules .plug-empty').textContent === 'No plugin modules are loaded.' &&
      delivery.getAttribute('aria-label') === 'Delivery queue' && delivery.textContent.includes('Delivery queue'));
    sw.close();
  }

  // ---- config-driven availability mirrors every route's full config gate
  // chain (R2-C18, V2-1): a control is enabled exactly when every config gate
  // on its route passes, including the core refusals the handler guards do
  // not name. With plugins_enabled false the server's registration gate
  // refuses every mutation before any storage or body check (R7-C2), so the
  // platform switch is the first gate and its reason wins over any missing
  // storage setting. Update and Rollback refuse empty storage, InstallSource
  // and Update refuse unconfigured trust, Pin adds the dir on top of the
  // handler's lock gate, and Verify requires the configured storage like
  // every POST on the management route. Each row is one documented config
  // state and the disabled set must match exactly, so an over-disabling
  // mirror reddens too. Every disabled control must also explain itself from
  // the same gate facts (F11): a title and a visually-hidden described-by
  // hint naming the missing settings, while an available control carries
  // neither. ----
  {
    const control = (sd, action) => sd.querySelector(`[data-operator="${action}"]`);
    const actions = ['plugin-check', 'plugin-install-source', 'plugin-inbox', 'plugin-upload',
      'plugin-uninstall', 'plugin-rollback', 'plugin-pin', 'plugin-verify'];
    const storage = ['plugin-install-source', 'plugin-inbox', 'plugin-upload',
      'plugin-uninstall', 'plugin-rollback'];
    const candidate = { id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: 'github:owner/repo@v1.1.0' };
    const platformReason = 'unavailable: plugins are disabled; set plugins_enabled and restart';
    const rows = [
      { name: 'fully configured', config: {}, disabled: [], updateDisabled: false },
      { name: 'dir-empty lock-set', config: { dir: '' }, disabled: [...storage, 'plugin-pin'], updateDisabled: true, reason: 'unavailable: set plugin_dir' },
      { name: 'lock-empty dir-set', config: { lock_file: '' }, disabled: [...storage, 'plugin-pin'], updateDisabled: true, reason: 'unavailable: set plugin_lock_file' },
      { name: 'storage unconfigured', config: { dir: '', lock_file: '' }, disabled: [...storage, 'plugin-pin'], reason: 'unavailable: set plugin_dir and plugin_lock_file' },
      { name: 'downloads disabled', config: { downloads_enabled: false }, disabled: ['plugin-check', 'plugin-install-source'], reason: 'unavailable: set plugin_downloads_enabled' },
      { name: 'trust unconfigured', config: { trust_configured: false }, disabled: ['plugin-check', 'plugin-install-source'], reason: 'unavailable: set plugin_trust_file' },
      { name: 'inbox unconfigured', config: { inbox_dir: '' }, disabled: ['plugin-inbox'], reason: 'unavailable: set plugin_inbox_dir' },
      // The platform switch is the registration gate: with the platform
      // disabled every management control refuses, whatever else is
      // configured (R7-C2). The exact set reddens over-disabling too.
      { name: 'platform disabled', config: { enabled: false }, disabled: [...actions], reason: platformReason },
      // The platform reason wins over a missing storage setting, which is
      // the server's order: the registration gate runs before the handler.
      { name: 'platform disabled wins over storage', config: { enabled: false, dir: '' }, disabled: [...actions], reason: platformReason },
      // Several gates missing at once: each control names exactly its own
      // missing subset, in the route's gate order, never the whole category.
      { name: 'remote and storage unconfigured', config: { downloads_enabled: false, trust_configured: false, dir: '' },
        disabled: ['plugin-check', ...storage, 'plugin-pin'], updateDisabled: true,
        reasons: {
          'plugin-check': 'unavailable: set plugin_downloads_enabled and plugin_trust_file',
          'plugin-install-source': 'unavailable: set plugin_downloads_enabled, plugin_trust_file and plugin_dir',
          'plugin-update': 'unavailable: set plugin_downloads_enabled, plugin_trust_file and plugin_dir',
          'plugin-inbox': 'unavailable: set plugin_dir',
          'plugin-upload': 'unavailable: set plugin_dir',
          'plugin-uninstall': 'unavailable: set plugin_dir',
          'plugin-rollback': 'unavailable: set plugin_dir',
          'plugin-pin': 'unavailable: set plugin_dir',
        } },
    ];
    // explanationOk reads the control's own explanation sinks: the title and
    // the described-by hint must both carry the expected reason, and an
    // available control must carry neither.
    const explanationOk = (sd, el, want) => {
      const hintId = el.getAttribute('aria-describedby');
      const hint = hintId ? sd.getElementById(hintId) : null;
      return (el.title || '') === want &&
        (want ? !!hint && hint.textContent === want && hint.classList.contains('visually-hidden') : !hintId);
    };
    for (const row of rows) {
      const state = { doc: pluginDocFixture({ config: row.config }) };
      if (row.updateDisabled !== undefined) {
        state.reports = { '/admin/plugins/updates/check': { candidates: [candidate] } };
      }
      const page = await pluginPage(H, state);
      page.sw.setDashView('plugins');
      await settleUntil(() => page.sd.getElementById('plugin-summary').textContent.length > 0);
      const expected = new Set(row.disabled);
      const actual = actions.filter(a => control(page.sd, a).disabled);
      const wanted = actions.filter(a => expected.has(a));
      check('availability in the ' + row.name + ' state matches the full route gate chain',
        JSON.stringify(actual) === JSON.stringify(wanted));
      const reasonFor = action => (row.reasons && row.reasons[action]) || row.reason || '';
      const drift = actions.filter(a => !explanationOk(page.sd, control(page.sd, a), expected.has(a) ? reasonFor(a) : ''));
      check('every control explanation in the ' + row.name + ' state names its own missing settings' +
        (drift.length ? ' (drift: ' + drift.join(', ') + ')' : ''), drift.length === 0);
      if (row.updateDisabled !== undefined) {
        // The update control only renders after a check report; its mirror
        // must still answer the storage gates when the check itself passed,
        // because the check route reads lock install state, not the dir.
        // Where the check control is itself config-disabled (the combined
        // row), drive the real check action directly: the mirror under test
        // is the update control's own gate, not the check button's fence.
        if (control(page.sd, 'plugin-check').disabled) page.sw.pluginCheck('example-plugin');
        else control(page.sd, 'plugin-check').click();
        await settleUntil(() => control(page.sd, 'plugin-update') && page.sw.eval('operatorState.plugins.busy') === false);
        const updateEl = control(page.sd, 'plugin-update');
        check('the update control mirrors storage in the ' + row.name + ' state',
          !!updateEl && updateEl.disabled === row.updateDisabled);
        check('the update control explanation in the ' + row.name + ' state names its own missing settings',
          !!updateEl && explanationOk(page.sd, updateEl, row.updateDisabled ? reasonFor('plugin-update') : ''));
      }
      page.sw.close();
    }
  }

  // ---- enabling the named setting clears the explanation (F11): the reason
  // is a live gate fact, not a sticky annotation. ----
  {
    const state = { doc: pluginDocFixture({ config: { downloads_enabled: false } }) };
    const { sw, sd } = await pluginPage(H, state);
    sw.setDashView('plugins');
    await settleUntil(() => sd.getElementById('plugin-summary').textContent.length > 0);
    const checkBtn = sd.querySelector('[data-operator="plugin-check"]');
    const hintId = checkBtn.getAttribute('aria-describedby');
    const hint = hintId ? sd.getElementById(hintId) : null;
    check('a downloads-disabled check names the missing switch',
      checkBtn.disabled && checkBtn.title === 'unavailable: set plugin_downloads_enabled' &&
      !!hint && hint.textContent === 'unavailable: set plugin_downloads_enabled');
    state.doc = pluginDocFixture();
    await sw.fetchBootstrap('full');
    // The revision gate rebuilds the module region on any revision change
    // (F16), so the assertion reads the LIVE control by its delegated
    // identity, never a node handle held across the tick.
    const liveCheck = () => sd.querySelector('[data-operator="plugin-check"]');
    await settleUntil(() => !liveCheck().disabled);
    const enabled = liveCheck();
    check('enabling the named setting re-enables the control and clears its explanation',
      !enabled.disabled && !enabled.title && !enabled.hasAttribute('aria-describedby') &&
      !sd.getElementById('plug-hint-check-example-plugin'));
    sw.close();
  }

  // ---- the disabled reason survives the busy cycle (N1): the reason is a
  // config fact, busy-independent, so a mutation in flight never flickers the
  // explanation off and on. ----
  {
    let release;
    const hold = new Promise(r => { release = r; });
    const state = { hold, doc: pluginDocFixture({ config: { downloads_enabled: false } }),
      reports: { '/admin/plugins': { ok: true, modules: [] } } };
    const { sw, sd } = await pluginPage(H, state);
    sw.setDashView('plugins');
    await settleUntil(() => sd.getElementById('plugin-summary').textContent.length > 0);
    const checkBtn = sd.querySelector('[data-operator="plugin-check"]');
    const reason = 'unavailable: set plugin_downloads_enabled';
    check('the config-disabled check names its reason before the mutation',
      checkBtn.disabled && checkBtn.title === reason);
    const hintId = checkBtn.getAttribute('aria-describedby');
    sd.querySelector('[data-operator="plugin-verify"]').click();
    await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
    const hint = sd.getElementById(hintId);
    check('the disabled reason survives the busy cycle',
      checkBtn.disabled && checkBtn.title === reason && !!hint && hint.textContent === reason &&
      sd.getElementById('view-plugins').getAttribute('aria-busy') === 'true');
    release();
    await settleUntil(() => sw.eval('operatorState.plugins.busy') === false);
    check('the reason is still named once the mutation settles',
      checkBtn.disabled && checkBtn.title === reason &&
      sd.getElementById(hintId).textContent === reason);
    sw.close();
  }

  // ---- pre-document state (F18a): before the first status document lands the
  // pane says plugin status unavailable instead of staying silently blank, and
  // every management control stays disabled - Verify must not be alone-enabled
  // just because its route has no config gate. The first accepted document
  // clears the state through the normal render path. ----
  {
    const dom = dashboardDOM(assembleHTML(), pageOptions);
    await loaded(dom);
    const sw = dom.window, sd = sw.document;
    // The base bootstrap stub carries no plugins section, so the boot fetch
    // settles without delivering a document.
    await sleep(30);
    check('the pre-document pane says plugin status unavailable',
      sd.getElementById('plugin-summary').textContent === 'plugin status unavailable');
    const controls = [...sd.querySelectorAll('#view-plugins [data-operator]')];
    check('every management control is disabled before the first document',
      controls.length > 0 && controls.every(b => b.disabled));
    check('pre-document controls carry no guessed reason',
      controls.every(b => !b.title && !b.hasAttribute('aria-describedby')));
    check('the pre-document regions explain the wait instead of staying blank',
      sd.getElementById('plugin-modules').textContent.includes('Waiting for the plugin status document') &&
      sd.getElementById('plugin-descriptors').textContent.includes('Waiting for the plugin status document'));
    installPluginStub(sw, {});
    sw.fetchBootstrap('full');
    await settleUntil(() => sd.getElementById('plugin-summary').textContent.includes('enabled'));
    check('the first document clears the unavailable state and the disable set',
      sd.getElementById('plugin-summary').textContent === '1 module · enabled' &&
      !sd.querySelector('[data-operator="plugin-verify"]').disabled &&
      !sd.getElementById('plugin-modules').textContent.includes('Waiting'));
    sw.close();
  }

  // ---- empty and disabled states: the summary reads the platform switch
  // (config.enabled), never module presence (F1/M7). An enabled platform with
  // zero loaded modules - a fresh install or a pack-only deployment - is not
  // "disabled". ----
  {
    const { sw, sd } = await pluginPage(H, { doc: pluginDocFixture({ status: { enabled: false, modules: [], descriptors: [] } }) });
    sw.setDashView('plugins');
    await settleUntil(() => sd.getElementById('plugin-summary').textContent.length > 0);
    check('an enabled platform with zero loaded modules says enabled, not disabled',
      sd.getElementById('plugin-summary').textContent === 'enabled' &&
      sd.getElementById('plugin-modules').textContent.includes('No plugin modules are loaded') &&
      sd.getElementById('plugin-descriptors').textContent.includes('No plugin panels'));
    sw.close();
  }
  {
    const { sw, sd } = await pluginPage(H, { doc: pluginDocFixture({ config: { enabled: false }, status: { enabled: false, modules: [], descriptors: [] } }) });
    sw.setDashView('plugins');
    await settleUntil(() => sd.getElementById('plugin-summary').textContent.length > 0);
    check('a disabled platform says disabled',
      sd.getElementById('plugin-summary').textContent === 'disabled' &&
      sd.getElementById('plugin-modules').textContent.includes('No plugin modules are loaded'));
    sw.close();
  }
  {
    const { sw, sd } = await pluginPage(H, { doc: pluginDocFixture({
      status: { enabled: false, modules: [], descriptors: [] },
      config: { rule_packs: [{ file: 'pack.yaml', keys: ['model_rules'] }, { file: 'two.yaml', keys: ['provider_aliases'] }] },
    }) });
    sw.setDashView('plugins');
    await settleUntil(() => sd.getElementById('plugin-summary').textContent.length > 0);
    check('a pack-only deployment renders the switch and the pack count',
      sd.getElementById('plugin-summary').textContent === 'enabled · 2 rule packs');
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

  // ---- the plugins pane reserves its scrollbar gutter like the drawer body
  // (the shared gutter pattern, F18g): the first module or a wrapped receipt
  // must not shift the pane by a scrollbar width when the locked layout
  // scrolls. ----
  {
    const css = H.fs.readFileSync(H.path.join(H.STATIC, 'css', 'dashboard.css'), 'utf8');
    const rule = /#view-plugins \{([^}]*)\}/.exec(css);
    check('the plugins pane reserves the scrollbar gutter in the locked layout',
      !!rule && /scrollbar-gutter:\s*stable/.test(rule[1]));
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

  // ---- the allowance checkbox's keyboard ring shares the plugin-field
  // focus token (F12): the card's one security control never falls back to
  // the UA outline while every sibling field owns the accent ring. ----
  {
    const css = H.fs.readFileSync(H.path.join(H.STATIC, 'css', 'dashboard.css'), 'utf8');
    const field = /\.plug-file-input:focus-visible, \.plug-source-input:focus-visible \{([^}]*)\}/.exec(css);
    const allow = /\.plug-allow-label input:focus-visible \{([^}]*)\}/.exec(css);
    check('the capability checkbox focus ring shares the plugin-field focus token',
      !!field && /outline:\s*var\(--focus-outline\)/.test(field[1]) &&
      !!allow && /outline:\s*var\(--focus-outline\)/.test(allow[1]) && /outline-offset:\s*2px/.test(allow[1]));
  }
};