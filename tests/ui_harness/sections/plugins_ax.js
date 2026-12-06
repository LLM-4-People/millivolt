// Plugins assistive structure (M14/F9): with two modules the accessibility
// tree must bind every action to its module. Module and descriptor cards are
// labelled groups with navigable headings (h3), panels are labelled groups
// with h4 headings, and each per-module action carries a visually-hidden id
// suffix so its accessible name is unique. Staged rows get the same group and
// heading treatment. The visible copy never changes.
const { pluginPage, pluginDocFixture, neutralModule, neutralInstall } = require('../plugin_fixtures');

module.exports = async function pluginsAx(H) {
  const { check, settleUntil } = H;
  const doc = pluginDocFixture({
    status: {
      modules: [neutralModule('example-plugin'), neutralModule('second-plugin')],
      descriptors: [{ plugin_id: 'example-plugin', tools: [], panels: [
        { id: 'usage', title: 'Usage', data: { note: 'ok' } },
        { id: 'limits', title: 'Limits', data: { note: 'ok' } },
      ] }],
    },
    installs: [neutralInstall('new-plugin')],
  });
  const { sw, sd } = await pluginPage(H, { doc });
  sw.setDashView('plugins');
  await settleUntil(() => sd.querySelectorAll('#plugin-modules .plug-module').length === 3);

  const loaded = [...sd.querySelectorAll('#plugin-modules .plug-module:not(.plug-staged)')];
  check('every loaded module card is a group labelled with its id',
    loaded.length === 2 && loaded.every(c => c.getAttribute('role') === 'group' &&
      c.getAttribute('aria-label') === 'Module ' + c.dataset.pluginId));
  check('every loaded module card carries an h3 heading naming the module',
    loaded.every(c => {
      const hd = c.querySelector('.plug-module-hd');
      return hd && hd.tagName === 'H3' && hd.textContent.includes(c.dataset.pluginId) &&
        sw.getComputedStyle(hd).marginTop === '0px';
    }));
  const staged = sd.querySelector('#plugin-modules .plug-staged');
  check('the staged row is a labelled group with the same h3 treatment',
    !!staged && staged.getAttribute('role') === 'group' &&
    staged.getAttribute('aria-label') === 'Staged install new-plugin' &&
    staged.querySelector('.plug-module-hd').tagName === 'H3');

  const buttons = [...sd.querySelectorAll('#plugin-modules .plug-actions button')];
  const names = buttons.map(b => b.textContent.replace(/\s+/g, ' ').trim());
  check('every per-module action name carries its module id',
    buttons.length === 6 && names.every(n => / for (example-plugin|second-plugin)$/.test(n)));
  check('action names are unique across the two modules',
    new Set(names).size === names.length);
  check('the id suffix is visually hidden, never visible copy',
    buttons.every(b => {
      const suffix = b.querySelector('.visually-hidden');
      return !!suffix && suffix.textContent === ' for ' + b.dataset.value &&
        b.childNodes[0].textContent.trim() === b.textContent.replace(suffix.textContent, '').trim();
    }));

  const desc = sd.querySelector('#plugin-descriptors .plug-descriptor');
  check('the descriptor card is a labelled group with an h3 naming the plugin',
    !!desc && desc.getAttribute('role') === 'group' &&
    desc.getAttribute('aria-label') === 'Descriptor example-plugin' &&
    desc.querySelector('.plug-descriptor-hd').tagName === 'H3' &&
    sw.getComputedStyle(desc.querySelector('.plug-descriptor-hd')).marginTop === '0px');
  const panels = [...sd.querySelectorAll('#plugin-descriptors .plug-panel')];
  check('each panel is a labelled group with an h4 heading',
    panels.length === 2 && panels.every(p => p.getAttribute('role') === 'group' &&
      p.getAttribute('aria-label') === 'Panel ' + p.querySelector('.plug-panel-hd').textContent &&
      p.querySelector('.plug-panel-hd').tagName === 'H4' &&
      sw.getComputedStyle(p.querySelector('.plug-panel-hd')).marginTop === '0px'));
  check('heading levels descend h2 card, h3 module/descriptor, h4 panel',
    [...sd.querySelectorAll('#view-plugins h2')].length === 3 &&
    [...sd.querySelectorAll('#view-plugins h3')].length === 4 &&
    [...sd.querySelectorAll('#view-plugins h4')].length === 2);
  sw.close();
};