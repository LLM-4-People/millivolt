// Rule-pack-owned settings keys (M8): the form marks those rows read-only
// naming the owning pack file, the shared collector omits them so a normal
// save never carries them, and a save answer that skipped pack keys names the
// count on the sheet's status line. A save without skips stays plain saved.
module.exports = async function settingsPacks(H) {
  const { cfgDoc, check, d, w, settleUntil } = H;

  const packDoc = () => {
    const doc = JSON.parse(JSON.stringify(cfgDoc));
    // model_rules rides along because its editor validation sets its own
    // mode controls' disabled state: the pack fence must survive that pass.
    doc.fields.push({ key: 'model_rules', category: 'providers', label: 'Model rules', help: 'Rules.', kind: 'model_rules', hot_reload: true });
    doc.values.model_rules = [{ mode: 'exact', from: 'a', to: 'b' }];
    doc.rule_packs = [{ file: 'packs/example.yaml', keys: ['providers', 'provider_aliases', 'model_rules'] }];
    doc.revision = 'pack-r1';
    return doc;
  };
  const cleanup = () => {
    w.eval('settingsDoc = null; settingsSnap = ""; settingsSnapByKey = null; settingsChangedKeys = new Set(); settingsKeyEls = new Map(); settingsFormRevision = ""; settingsFormWritable = null;');
    d.getElementById('settings-fields').innerHTML = '';
    d.getElementById('settings-sheet').hidden = true;
  };

  // ---- marking: read-only rows naming the owning pack file ----
  {
    w.__packDoc = packDoc();
    w.eval("settingsCat = 'providers'; settingsDoc = window.__packDoc; fillSettingsForm(settingsDoc)");
    d.getElementById('settings-sheet').hidden = false;
    const box = d.getElementById('settings-fields');
    for (const key of ['providers', 'provider_aliases', 'model_rules']) {
      const row = box.querySelector(`.st-row[data-key="${key}"]`);
      const wrap = box.querySelector(`[data-key="${key}"][data-kind]`);
      check(key + ' is read-only and names the owning pack file',
        !!wrap && wrap.getAttribute('aria-disabled') === 'true' &&
        row.textContent.includes('packs/example.yaml') &&
        [...row.querySelectorAll('input, select, textarea, button')].every(el => el.disabled));
    }
    const collected = w.collectSettingsValues();
    check('the collector omits pack-owned keys but keeps the writable ones',
      !('providers' in collected) && !('provider_aliases' in collected) && !('model_rules' in collected) &&
      'go_memory_limit' in collected && w.collectSettingsValue('providers') === undefined);
    cleanup();
  }

  // ---- a save that skipped pack keys says so; the POST never carried them ----
  {
    const doc = packDoc();
    w.__packDoc = doc;
    w.eval("settingsCat = 'providers'; settingsDoc = window.__packDoc; fillSettingsForm(settingsDoc)");
    d.getElementById('settings-sheet').hidden = false;
    const original = w.fetch;
    let posted = null;
    w.fetch = (url, opts = {}) => {
      if (String(url).includes('/admin/config') && (opts.method || 'GET').toUpperCase() === 'POST') {
        posted = JSON.parse(opts.body);
        return Promise.resolve({ ok: true, status: 200, json: async () => ({
          saved: true, revision: 'pack-r2', values: doc.values, effective: doc.values,
          restart_required: [], pack_keys_skipped: ['model_rules', 'provider_aliases', 'providers'],
        }) });
      }
      return original(url, opts);
    };
    try {
      const input = d.querySelector('#settings-fields input[data-key="go_memory_limit"]');
      input.value = '64MiB';
      input.dispatchEvent(new w.Event('input', { bubbles: true }));
      await settleUntil(() => !d.getElementById('btn-settings-apply').disabled);
      d.getElementById('btn-settings-apply').click();
      await settleUntil(() => d.getElementById('settings-count').textContent.includes('pack-owned'));
      check('the save status names the skipped pack-owned keys',
        d.getElementById('settings-count').textContent.includes('3 pack-owned keys unchanged'));
      check('the normal save POST carried no pack-owned keys',
        !!posted && !('providers' in posted.values) && !('provider_aliases' in posted.values) &&
        !('model_rules' in posted.values) && posted.values.go_memory_limit === '64MiB');
    } finally { w.fetch = original; cleanup(); }
  }

  // ---- a save without skips stays plain saved ----
  {
    const doc = packDoc();
    w.__packDoc = doc;
    w.eval("settingsCat = 'providers'; settingsDoc = window.__packDoc; fillSettingsForm(settingsDoc)");
    d.getElementById('settings-sheet').hidden = false;
    const original = w.fetch;
    w.fetch = (url, opts = {}) => {
      if (String(url).includes('/admin/config') && (opts.method || 'GET').toUpperCase() === 'POST') {
        return Promise.resolve({ ok: true, status: 200, json: async () => ({
          saved: true, revision: 'pack-r3', values: doc.values, effective: doc.values,
          restart_required: [],
        }) });
      }
      return original(url, opts);
    };
    try {
      const input = d.querySelector('#settings-fields input[data-key="go_memory_limit"]');
      input.value = '128MiB';
      input.dispatchEvent(new w.Event('input', { bubbles: true }));
      await settleUntil(() => !d.getElementById('btn-settings-apply').disabled);
      d.getElementById('btn-settings-apply').click();
      await settleUntil(() => d.getElementById('settings-count').textContent.includes('saved'));
      check('a save without skipped pack keys stays plain saved',
        d.getElementById('settings-count').textContent === 'saved');
    } finally { w.fetch = original; cleanup(); }
  }
};