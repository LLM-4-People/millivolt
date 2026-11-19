// Plugins settings category: the server-declared category renders generically
// through settings_state.js from the schema document - every config field, the
// rail badge resolving through SETTINGS_CAT_REF (the tool entity), the real
// field count (never a hardcoded badge), and the restart banner. No client-
// fabricated category, badge or search blob.
module.exports = async function pluginsSettings(H) {
  const { cfgDoc, check, d, w } = H;

  const fields = [
    { key: 'plugins_enabled', label: 'Load rule packs', kind: 'bool' },
    { key: 'plugin_dir', label: 'Rule pack directory', kind: 'string' },
    { key: 'plugin_credentials_file', label: 'Scoped plugin credentials', kind: 'string' },
    { key: 'plugin_trust_file', label: 'Trusted plugin signers', kind: 'string' },
    { key: 'plugin_lock_file', label: 'Plugin digest pins', kind: 'string' },
    { key: 'plugin_inbox_dir', label: 'Plugin inbox directory', kind: 'string' },
    { key: 'plugin_downloads_enabled', label: 'Allow plugin downloads', kind: 'bool' },
    { key: 'plugin_http_allow_hosts', label: 'Plugin HTTP fetch hosts', kind: 'strings' },
    { key: 'plugin_boot_recovery', label: 'Plugin boot recovery', kind: 'bool' },
  ].map(f => ({ ...f, category: 'plugins', help: 'Neutral fixture help.', hot_reload: false }));
  const doc = {
    revision: 'plugins-r1',
    fields,
    categories: [{ id: 'plugins', label: 'Plugins', help: 'Plugin rule packs and signed modules.' }],
    values: { plugins_enabled: true, plugin_dir: '/plugins', plugin_credentials_file: '', plugin_trust_file: '/trust.json', plugin_lock_file: '/locks.json', plugin_inbox_dir: '/inbox', plugin_downloads_enabled: true, plugin_http_allow_hosts: [], plugin_boot_recovery: false },
    defaults: {}, effective: {}, overrides: {}, writable: true, usage_fields: [],
  };
  w.__pluginsDoc = doc;
  w.eval("settingsDoc = window.__pluginsDoc; settingsCat = 'plugins'; fillSettingsForm(settingsDoc)");
  d.getElementById('settings-sheet').hidden = false;
  const box = d.getElementById('settings-fields');
  const rows = [...box.querySelectorAll('.st-row[data-cat="plugins"]')];
  check('the server-declared plugins category renders all nine config fields generically',
    rows.length === 9 && fields.every(f => box.querySelector(`.st-row[data-key="${f.key}"]`)));
  check('bool fields render switches and string fields render inputs',
    box.querySelector('input.st-switch[data-key="plugins_enabled"]').checked === true &&
    !!box.querySelector('input[data-key="plugin_dir"]'));
  check('every plugins field is restart-required and the banner says so',
    rows.every(r => r.dataset.hot === '0') &&
    d.querySelector('#settings-pane-hd .st-banner').textContent === 'takes a process restart');
  {
    const paths = html => {
      const host = d.createElement('div');
      host.innerHTML = html;
      return [...host.querySelectorAll('path')].map(p => p.getAttribute('d')).join('|');
    };
    const rendered = paths(d.querySelector('[data-st-cat="plugins"] .ent-ic').innerHTML);
    check('the plugins rail badge resolves through SETTINGS_CAT_REF to the tool entity with the real count',
      rendered === paths(w.eval('ENTITY_TYPES.tool.icon')) && rendered.length > 0 &&
      d.querySelector('[data-st-cat="plugins"] .rail-n').textContent === '9');
  }
  w.__pluginsDoc = JSON.parse(JSON.stringify(cfgDoc));
  w.eval('settingsDoc = window.__pluginsDoc; fillSettingsForm(settingsDoc)');
  w.closeSettings(true);
  delete w.__pluginsDoc;
};