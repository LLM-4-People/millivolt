// Plugins busy-gate focus preservation. Chromium asynchronously blurs a focused
// control when it becomes disabled and never refocuses it when it re-enables
// (live proof: focus -> disabled=true -> 60ms -> BODY; re-enable stays BODY), so
// every plugin mutation used to strand keyboard focus on BODY. jsdom does not
// implement that blur (probed on the installed jsdom: focus survives
// disabled=true), so this section installs a faithful emulation on its isolated
// pages: a focused control that becomes disabled is blurred to BODY in a later
// task, while it is still disabled. Mutation responses are held across a
// macrotask so the blur lands mid-flight exactly as with a real network round
// trip. The contract under test: syncPluginControls captures the focused
// control's stable identity before toggling and restores it once the controls
// settle enabled - success and rejection, dialog and non-dialog - while the
// cancel path, an unchanged tick and focus the operator moved elsewhere stay
// intact. The identity covers keyed controls and the static install-form
// triggers (Upload, Install, Install from inbox), which carry no id or focus key and
// are captured through their unique data-operator identity.
const { pluginDocFixture, neutralModule, pluginControlsReady, postsTo } = require('../plugin_fixtures');

// emulateBusyBlur reproduces Chromium's async focus-update step for the disable
// transition: when the focused control becomes disabled, focus falls to BODY in
// a later task. jsdom's blur() is a no-op on a disabled control (probed), so the
// shim moves focus through a transient enabled control and removes it; jsdom
// then falls back to BODY, the same observable state Chromium's focus fixup
// produces. It never touches an enabled control and never steals focus, so it
// cannot mask the restoration under test.
function emulateBusyBlur(sw, sd) {
  const pane = sd.getElementById('view-plugins');
  const observer = new sw.MutationObserver(records => {
    for (const record of records) {
      const el = record.target;
      if (el.disabled && sd.activeElement === el) {
        setTimeout(() => {
          if (!el.isConnected || !el.disabled || sd.activeElement !== el) return;
          const transient = sd.createElement('button');
          sd.body.appendChild(transient);
          transient.focus();
          transient.remove();
        }, 0);
      }
    }
  });
  observer.observe(pane, { subtree: true, attributes: true, attributeFilter: ['disabled'] });
  return observer;
}

// heldMutation keeps every plugin management response open until release(), so
// the busy window spans real tasks like a live round trip.
function heldMutation() {
  let release;
  const hold = new Promise(r => { release = r; });
  return { hold, release };
}

module.exports = async function pluginsFocus(H) {
  const { check, settleUntil, sleep } = H;

  // ---- global verify success: focus returns to the keyed global trigger ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, reports: { '/admin/plugins': { ok: true, modules: [
      { file: 'example-plugin.mvplugin', id: 'example-plugin', ok: true },
      { file: 'second-plugin.mvplugin', id: 'second-plugin', ok: true },
    ] } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const trigger = sd.querySelector('[data-operator="plugin-verify"]');
      trigger.focus();
      trigger.click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      check('the busy gate disables the focused global verify trigger', trigger.disabled === true);
      await settleUntil(() => sd.activeElement === sd.body);
      check('the disable blurs the focused trigger to BODY while the mutation is in flight',
        sd.activeElement === sd.body);
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false &&
        sd.getElementById('plugin-status').textContent.includes('Verified'));
      check('focus returns to the global verify trigger after a successful mutation',
        sd.activeElement === trigger);
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- global verify 403: focus returns after a rejection too ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, fail: { route: '/admin/plugins', status: 403, error: 'verification refused' } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const trigger = sd.querySelector('[data-operator="plugin-verify"]');
      trigger.focus();
      trigger.click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      await settleUntil(() => sd.activeElement === sd.body);
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false);
      check('focus returns to the global verify trigger after a 403 rejection',
        sd.activeElement === trigger);
      check('the rejection replaces the receipt on the pane live region',
        sd.getElementById('plugin-status').textContent.includes('verification refused') &&
        sd.getElementById('plugin-status').dataset.tone === 'err');
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- static upload trigger, success: the operator identity fallback ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, reports: { '/admin/plugins/install': { id: 'example-plugin', version: '1.1.0', restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const input = sd.getElementById('plugin-file');
      const file = new sw.File(['package-bytes'], 'example.mvplugin', { type: 'application/octet-stream' });
      Object.defineProperty(input, 'files', { value: [file], configurable: true });
      const trigger = sd.querySelector('[data-operator="plugin-upload"]');
      const key = sw.plugFocusKey(trigger);
      check('the unkeyed upload trigger captures a unique operator selector',
        !!key && sd.querySelectorAll(key).length === 1 && sd.querySelector(key) === trigger);
      trigger.focus();
      trigger.click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      check('the busy gate disables the focused upload trigger', trigger.disabled === true);
      await settleUntil(() => sd.activeElement === sd.body);
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false &&
        sd.getElementById('plugin-status').textContent.includes('Installed'));
      check('focus returns to the static upload trigger after a successful mutation',
        sd.activeElement === trigger);
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- static upload trigger, 403: focus returns after a rejection too ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, fail: { route: '/admin/plugins/install', status: 403, error: 'upload refused' } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const input = sd.getElementById('plugin-file');
      const file = new sw.File(['package-bytes'], 'example.mvplugin', { type: 'application/octet-stream' });
      Object.defineProperty(input, 'files', { value: [file], configurable: true });
      const trigger = sd.querySelector('[data-operator="plugin-upload"]');
      trigger.focus();
      trigger.click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      await settleUntil(() => sd.activeElement === sd.body);
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false);
      check('focus returns to the static upload trigger after a 403 rejection',
        sd.activeElement === trigger);
      check('the upload rejection replaces the receipt on the pane live region',
        sd.getElementById('plugin-status').textContent.includes('upload refused') &&
        sd.getElementById('plugin-status').dataset.tone === 'err');
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- static install-source trigger, success ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, reports: { '/admin/plugins/install': { id: 'example-plugin', version: '1.1.0', restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      sd.getElementById('plugin-source').value = 'github:owner/repo@v1.1.0';
      const trigger = sd.querySelector('[data-operator="plugin-install-source"]');
      const key = sw.plugFocusKey(trigger);
      check('the unkeyed install-source trigger captures a unique operator selector',
        !!key && sd.querySelectorAll(key).length === 1 && sd.querySelector(key) === trigger);
      trigger.focus();
      trigger.click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      await settleUntil(() => sd.activeElement === sd.body);
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false &&
        sd.getElementById('plugin-status').textContent.includes('Installed'));
      check('focus returns to the static install-source trigger after a successful mutation',
        sd.activeElement === trigger);
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- static inbox trigger, success ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, reports: { '/admin/plugins/install': { scanned: 1, installed: [
      { id: 'example-plugin', version: '1.1.0', restart_required: true },
    ], failed: [], restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    const originalConfirm = sw.ocConfirm;
    sw.ocConfirm = () => Promise.resolve(true);
    try {
      const trigger = sd.querySelector('[data-operator="plugin-inbox"]');
      const key = sw.plugFocusKey(trigger);
      check('the unkeyed inbox trigger captures a unique operator selector',
        !!key && sd.querySelectorAll(key).length === 1 && sd.querySelector(key) === trigger);
      trigger.focus();
      trigger.click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      await settleUntil(() => sd.activeElement === sd.body);
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false &&
        sd.getElementById('plugin-status').textContent.includes('Inbox scan'));
      check('focus returns to the static inbox trigger after a successful mutation',
        sd.activeElement === trigger);
    } finally { observer.disconnect(); sw.ocConfirm = originalConfirm; sw.close(); }
  }

  // ---- module action, non-dialog: focus returns to the keyed module button ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, reports: { '/admin/plugins/updates/check': { candidates: [] } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const trigger = sd.querySelector('[data-focus-key="check-example-plugin"]');
      trigger.focus();
      trigger.click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      await settleUntil(() => sd.activeElement === sd.body);
      release();
      await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('No newer verified release'));
      check('focus returns to the module action after a successful non-dialog mutation',
        sd.activeElement && sd.activeElement !== sd.body &&
        sd.activeElement.dataset.focusKey === 'check-example-plugin' && sd.activeElement.disabled === false);
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- module action through the real confirmation dialog: the dialog close
  // restores the trigger, the busy gate blurs it, and the post-state rebuild
  // replaces it; focus must land on the keyed replacement, never BODY ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, reports: { '/admin/plugins/rollback': { id: 'example-plugin', version: '0.9.0', restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const trigger = sd.querySelector('[data-focus-key="rollback-example-plugin"]');
      trigger.focus();
      trigger.click();
      await settleUntil(() => { const dlg = sd.getElementById('oc-confirm-dialog'); return dlg && !dlg.hidden; });
      const dialog = sd.getElementById('oc-confirm-dialog');
      check('the destructive confirmation takes focus into the dialog', dialog.contains(sd.activeElement));
      dialog.querySelector('[data-oc-confirm="ok"]').click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      await settleUntil(() => sd.activeElement === sd.body);
      check('the confirmed dialog mutation blurs the restored trigger while busy',
        sd.activeElement === sd.body);
      state.doc = pluginDocFixture({ status: { modules: [neutralModule('example-plugin', { version: '0.9.0' })] } });
      release();
      await settleUntil(() => sd.getElementById('plugin-status').textContent.includes('Rolled back'));
      await settleUntil(() => { const v = sd.querySelector('#plugin-modules .plug-module .plug-ver'); return v && v.textContent === 'v0.9.0'; });
      const back = sd.activeElement;
      check('focus lands on the keyed rollback replacement after the post-state rebuild',
        back && back !== sd.body && back !== trigger && back.dataset.focusKey === 'rollback-example-plugin');
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- cancel guard: the dialog close still restores focus, nothing posts ----
  {
    const state = { reports: { '/admin/plugins/rollback': { id: 'example-plugin', version: '0.9.0', restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const trigger = sd.querySelector('[data-focus-key="rollback-example-plugin"]');
      trigger.focus();
      trigger.click();
      await settleUntil(() => { const dlg = sd.getElementById('oc-confirm-dialog'); return dlg && !dlg.hidden; });
      sd.getElementById('oc-confirm-dialog').querySelector('[data-oc-confirm="cancel"]').click();
      await settleUntil(() => { const dlg = sd.getElementById('oc-confirm-dialog'); return !dlg || dlg.hidden; });
      check('cancelling the confirmation posts nothing and never busy-gates',
        postsTo(state, '/admin/plugins/rollback').length === 0 && sw.eval('operatorState.plugins.busy') === false);
      check('cancelling the confirmation still returns focus to the trigger',
        sd.activeElement === trigger && trigger.disabled === false);
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- dialog open across a live tick (R2-C7): the trigger detaches while
  // the dialog is up and the console pane is hidden from the Plugins view, so
  // the dialog's stable focus home must be the Plugins pane, never BODY ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, reports: { '/admin/plugins/rollback': { id: 'example-plugin', version: '0.9.0', restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const trigger = sd.querySelector('[data-focus-key="rollback-example-plugin"]');
      trigger.focus();
      trigger.click();
      await settleUntil(() => { const dlg = sd.getElementById('oc-confirm-dialog'); return dlg && !dlg.hidden; });
      // A bootstrap tick with changed metrics repaints the module row while
      // the dialog is open: the stored trigger detaches.
      state.doc = pluginDocFixture({ status: { modules: [
        neutralModule('example-plugin', { metrics: [{ name: 'observed', value: 3 }] }),
      ] } });
      await sw.fetchBootstrap('full');
      await settleUntil(() => !trigger.isConnected);
      check('the tick rebuilt the module row while the dialog was open', !trigger.isConnected);
      sd.getElementById('oc-confirm-dialog').querySelector('[data-oc-confirm="ok"]').click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false &&
        sd.getElementById('plugin-status').textContent.includes('Rolled back'));
      await sleep(30);
      const pane = sd.getElementById('view-plugins');
      const back = sd.activeElement;
      check('focus after the detached-trigger confirm lands in the Plugins pane, never BODY',
        back && back !== sd.body && (back === pane || pane.contains(back)));
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- uninstall success removes the focused trigger's row (R2-C10): the
  // keyed restore finds no target, so focus must land on the pane itself ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, reports: { '/admin/plugins/uninstall': { id: 'example-plugin', restart_required: true } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const trigger = sd.querySelector('[data-focus-key="uninstall-example-plugin"]');
      trigger.focus();
      trigger.click();
      await settleUntil(() => { const dlg = sd.getElementById('oc-confirm-dialog'); return dlg && !dlg.hidden; });
      sd.getElementById('oc-confirm-dialog').querySelector('[data-oc-confirm="ok"]').click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      await settleUntil(() => sd.activeElement === sd.body);
      // The served document after the uninstall no longer carries the module.
      state.doc = pluginDocFixture({ status: { modules: [] } });
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false &&
        sd.getElementById('plugin-status').textContent.includes('Uninstalled'));
      await settleUntil(() => !sd.querySelector('[data-focus-key="uninstall-example-plugin"]'));
      await sleep(30);
      check('focus lands on the Plugins pane after uninstall removed the focused row',
        sd.activeElement === sd.getElementById('view-plugins'));
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- update success removes the focused candidate button (R2-C10 twin):
  // the candidate area clears, the keyed restore finds no target, pane home ----
  {
    const { hold, release } = heldMutation();
    const state = { reports: {
      '/admin/plugins/updates/check': { candidates: [
        { id: 'example-plugin', current_version: '1.0.0', version: '1.1.0', source: 'github:owner/repo@v1.1.0' },
      ] },
      '/admin/plugins/update': { id: 'example-plugin', from_version: '1.0.0', to_version: '1.1.0', restart_required: true },
    } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const checkTrigger = sd.querySelector('[data-focus-key="check-example-plugin"]');
      checkTrigger.focus();
      checkTrigger.click();
      const rendered = await settleUntil(() => sd.querySelector('[data-focus-key="update-example-plugin"]'));
      check('the update check rendered the candidate Update button', rendered);
      // Hold only the update response, so the busy window spans real tasks.
      state.hold = hold;
      const trigger = sd.querySelector('[data-focus-key="update-example-plugin"]');
      trigger.focus();
      trigger.click();
      await settleUntil(() => { const dlg = sd.getElementById('oc-confirm-dialog'); return dlg && !dlg.hidden; });
      sd.getElementById('oc-confirm-dialog').querySelector('[data-oc-confirm="ok"]').click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      await settleUntil(() => sd.activeElement === sd.body);
      state.doc = pluginDocFixture({ status: { modules: [neutralModule('example-plugin', { version: '1.1.0' })] } });
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false &&
        sd.getElementById('plugin-status').textContent.includes('Updated'));
      await settleUntil(() => !sd.querySelector('[data-focus-key="update-example-plugin"]'));
      await sleep(30);
      check('focus lands on the Plugins pane after update removed the focused candidate button',
        sd.activeElement === sd.getElementById('view-plugins'));
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- unchanged tick guard: no disabled toggle, no blur, focus intact ----
  {
    const { sw, sd } = await pluginControlsReady(H, {});
    const observer = emulateBusyBlur(sw, sd);
    try {
      const trigger = sd.querySelector('[data-focus-key="check-example-plugin"]');
      trigger.focus();
      const moduleNode = sd.querySelector('#plugin-modules .plug-module');
      await sw.fetchBootstrap('full');
      await sleep(30);
      check('an unchanged tick keeps focus on the module action',
        sd.activeElement === trigger && sd.querySelector('#plugin-modules .plug-module') === moduleNode);
      const global = sd.querySelector('[data-operator="plugin-verify"]');
      global.focus();
      await sw.fetchBootstrap('full');
      await sleep(30);
      check('an unchanged tick keeps focus on the global verify trigger', sd.activeElement === global);
    } finally { observer.disconnect(); sw.close(); }
  }

  // ---- never steal: focus the operator moved during the mutation stays ----
  {
    const { hold, release } = heldMutation();
    const state = { hold, reports: { '/admin/plugins': { ok: true, modules: [
      { file: 'example-plugin.mvplugin', id: 'example-plugin', ok: true },
    ] } } };
    const { sw, sd } = await pluginControlsReady(H, state);
    const observer = emulateBusyBlur(sw, sd);
    try {
      const trigger = sd.querySelector('[data-operator="plugin-verify"]');
      trigger.focus();
      trigger.click();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === true);
      await settleUntil(() => sd.activeElement === sd.body);
      const input = sd.getElementById('plugin-source');
      input.focus();
      release();
      await settleUntil(() => sw.eval('operatorState.plugins.busy') === false &&
        sd.getElementById('plugin-status').textContent.includes('Verified'));
      check('focus the operator moved during the mutation is never stolen back',
        sd.activeElement === input);
    } finally { observer.disconnect(); sw.close(); }
  }
};
