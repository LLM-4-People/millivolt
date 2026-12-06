// The boot-captured managed fact fences per-module install mutations for legacy
// .wasm pairs. Global Pin remains independent of that per-module fact.
const { pluginControlsReady, pluginDocFixture, neutralModule } = require('../plugin_fixtures');

module.exports = async function pluginsManaged(H) {
  const { check } = H;
  const reason = 'unavailable: this module has no install record';
  const explained = (sd, btn) => {
    const hintId = btn.getAttribute('aria-describedby');
    const hint = hintId ? sd.getElementById(hintId) : null;
    return btn.disabled && btn.title === reason && !!hint && hint.textContent === reason;
  };

  for (const row of [
    { managed: true, disabled: false },
    { managed: false, disabled: true },
  ]) {
    const doc = pluginDocFixture({ status: { modules: [neutralModule('example-plugin', { managed: row.managed })] } });
    const { sw, sd } = await pluginControlsReady(H, { doc });
    const actions = ['plugin-check', 'plugin-rollback', 'plugin-uninstall'].map(action =>
      sd.querySelector(`[data-operator="${action}"]`));
    check((row.managed ? 'managed' : 'unmanaged') + ' row actions mirror the install-record precondition',
      actions.every(btn => btn.disabled === row.disabled));
    check((row.managed ? 'managed' : 'unmanaged') + ' row actions carry the matching accessible reason',
      row.disabled ? actions.every(btn => explained(sd, btn))
        : actions.every(btn => !btn.title && !btn.hasAttribute('aria-describedby')));
    const pin = sd.querySelector('[data-operator="plugin-pin"]');
    check('global Pin stays independent and available for the ' + (row.managed ? 'managed' : 'unmanaged') + ' row',
      !pin.disabled && !pin.title && !pin.hasAttribute('aria-describedby'));
    sw.close();
  }
};
