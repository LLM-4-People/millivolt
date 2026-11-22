"""Plugins view checks against the isolated dev instance.

The dev instance runs with plugins disabled, so the management document is
injected durably through page routes: the 5s bootstrap tick re-applies the
real document, and a one-shot applyPluginState would be clobbered within one
poll. The routes serve the fixture for GET /admin/plugins and merge it into
every bootstrap response; mutations fall through to the real server, whose
disabled refusal is the real 403 (H3).
"""

import json
from urllib.parse import urlparse

from .support import require

# One neutral fixture document in the server's management-document shape
# (the same shape tests/ui_harness/plugin_fixtures.js serves in jsdom).
PLUGIN_DOC = {
    'status': {
        'enabled': True,
        'modules': [{
            'id': 'example-plugin', 'version': '1.0.0', 'abi': 'v1',
            'module': 'example-plugin.mvplugin', 'license': 'MIT',
            'capabilities': ['log', 'emit_metric'], 'failures': 0, 'denials': 0,
            'metrics': [], 'managed': True,
        }],
        'descriptors': [], 'recoveries': [],
    },
    'config': {
        'enabled': True, 'dir': '/plugins', 'credentials_file': '',
        'trust_file': '/trust.json', 'trust_configured': True,
        'lock_file': '/locks.json', 'inbox_dir': '/inbox', 'inbox_cap': 16,
        'downloads_enabled': True, 'rule_packs': [],
    },
    'installs': [], 'restart_pending': False,
    'delivery': {'queue_capacity': 256, 'dropped': 0},
}


def fixture_doc(**over):
    doc = json.loads(json.dumps(PLUGIN_DOC))
    for key, value in over.items():
        if key == 'config':
            doc['config'].update(value)
        elif key == 'status':
            doc['status'].update(value)
        else:
            doc[key] = value
    return doc


def staged_doc():
    return fixture_doc(
        installs=[
            {'id': 'example-plugin', 'version': '1.1.0',
             'source': 'github:owner/repo@v1.1.0',
             'loaded': True, 'loaded_version': '1.0.0', 'staged': 'load'},
            {'id': 'new-plugin', 'version': '2.0.0',
             'source': 'github:owner/repo@v2.0.0',
             'loaded': False, 'loaded_version': '', 'staged': 'load'},
        ],
        restart_pending=True)


async def inject_plugin_doc(page, doc):
    """Durably serve the fixture through the real fetch paths.

    Page routes take precedence over the context's same-origin forwarder;
    route.fetch keeps the real server answer (auth, status) and the fixture
    replaces only the plugin document. Every other request falls back to the
    context route, so mutations reach the real server untouched.
    """
    async def handle(route):
        request = route.request
        path = urlparse(request.url).path
        if path == '/admin/plugins' and request.method == 'GET':
            response = await route.fetch(max_redirects=0)
            try:
                await route.fulfill(response=response, json=doc)
            finally:
                await response.dispose()
            return
        if path == '/metrics/bootstrap':
            response = await route.fetch(max_redirects=0)
            try:
                body = await response.json()
                body['plugins'] = doc
                await route.fulfill(response=response, json=body)
            finally:
                await response.dispose()
            return
        await route.fallback()
    await page.route('**/admin/plugins', handle)
    # The bootstrap carries ?since=&feed= (or ?mode=full) query strings, so
    # the pattern must cover them; the handler matches the exact path.
    await page.route('**/metrics/bootstrap*', handle)


async def uninject_plugin_doc(page):
    await page.unroute('**/admin/plugins')
    await page.unroute('**/metrics/bootstrap*')


async def plugins_wrap_checks(page, results):
    """M13: long guest text wraps inside the pane at a narrow viewport.

    A 128-byte unbroken tool description, a 128-byte module file name and a
    receipt carrying a 200-byte unbroken inbox file name must not grow the
    pane's scroll width or clip unrecoverably at 390px.
    """
    saved_hash = await page.evaluate('location.hash')
    saved_viewport = page.viewport_size
    doc = fixture_doc(
        status={
            'modules': [{
                'id': 'example-plugin', 'version': '1.0.0', 'abi': 'v1',
                'module': 'm' * 128 + '.mvplugin', 'license': 'MIT',
                'capabilities': ['log'], 'failures': 0, 'denials': 0,
                'metrics': [], 'managed': True,
            }],
            'descriptors': [{
                'plugin_id': 'example-plugin',
                'tools': [{'name': 'tool', 'capability': 'log',
                           'description': 'd' * 128}],
                'panels': [],
            }],
        })
    await page.set_viewport_size({'width': 390, 'height': 844})
    await inject_plugin_doc(page, doc)
    try:
        await open_plugins_view(page)
        await page.wait_for_function(
            '() => pluginDoc && pluginDoc.status.descriptors.length === 1')
        receipt = ('Inbox scan: 0 installed, 1 failed of 1 scanned (' +
                   'f' * 200 + '.mvplugin: invalid filename)')
        await page.evaluate('pluginReceipt(' + json.dumps(receipt) + ', false, true)')
        state = await page.evaluate('''() => {
            const pane = document.getElementById('view-plugins');
            const over = sel => {
                const el = document.querySelector(sel);
                return el ? el.scrollWidth - el.clientWidth : null;
            };
            return {
                pane: pane.scrollWidth - pane.clientWidth,
                status: over('#plugin-status'),
                desc: over('.plug-tool-desc'),
                file: over('.plug-file'),
                descWhole: document.querySelector('.plug-tool-desc').textContent === 'd'.repeat(128),
                statusWhole: document.getElementById('plugin-status').textContent.length === ''' + str(len(receipt)) + ''',
            };
        }''')
        require(state['descWhole'] and state['statusWhole'], state)
        require(state['pane'] <= 1, state)
        require(state['status'] <= 1, state)
        require(state['desc'] <= 1, state)
        require(state['file'] <= 1, state)
        results.append({'plugins_wrap': state})
    finally:
        await uninject_plugin_doc(page)
        await page.evaluate('pluginClearNotice()')
        await page.set_viewport_size(saved_viewport)
        await page.evaluate('location.hash = ' + json.dumps(saved_hash))
        await page.wait_for_function('() => currentDashView === "traffic"')


async def plugins_ax_checks(page, results):
    """M14: the accessibility tree binds every action to its module.

    Two loaded modules, one staged install and a two-panel descriptor: the
    real aria snapshot must show labelled groups, descending heading levels
    and unique per-module action names, with the id suffix visually hidden.
    """
    saved_hash = await page.evaluate('location.hash')
    doc = fixture_doc(
        status={
            'modules': [
                {'id': 'example-plugin', 'version': '1.0.0', 'abi': 'v1',
                 'module': 'example-plugin.mvplugin', 'license': 'MIT',
                 'capabilities': ['log'], 'failures': 0, 'denials': 0,
                 'metrics': [], 'managed': True},
                {'id': 'second-plugin', 'version': '1.0.0', 'abi': 'v1',
                 'module': 'second-plugin.mvplugin', 'license': 'MIT',
                 'capabilities': ['log'], 'failures': 0, 'denials': 0,
                 'metrics': [], 'managed': True},
            ],
            'descriptors': [{
                'plugin_id': 'example-plugin', 'tools': [],
                'panels': [{'id': 'usage', 'title': 'Usage', 'data': {'note': 'ok'}},
                           {'id': 'limits', 'title': 'Limits', 'data': {'note': 'ok'}}],
            }],
        },
        installs=[{'id': 'new-plugin', 'version': '2.0.0',
                   'source': 'github:owner/repo@v2.0.0',
                   'loaded': False, 'loaded_version': '', 'staged': 'load'}])
    await inject_plugin_doc(page, doc)
    try:
        await open_plugins_view(page)
        await page.wait_for_function(
            '() => document.querySelectorAll("#plugin-modules .plug-module").length === 3')
        modules = await page.locator('#plugin-modules').aria_snapshot()
        descriptors = await page.locator('#plugin-descriptors').aria_snapshot()
        for needle in ('group "Module example-plugin"',
                       'group "Module second-plugin"',
                       'group "Staged install new-plugin"',
                       'button "Check updates for example-plugin"',
                       'button "Roll back for second-plugin"',
                       'button "Uninstall for example-plugin"',
                       '[level=3]'):
            require(needle in modules, {'modules': modules, 'needle': needle})
        for needle in ('group "Descriptor example-plugin"',
                       'group "Panel Usage"', 'group "Panel Limits"',
                       'heading "Usage" [level=4]', 'heading "Limits" [level=4]'):
            require(needle in descriptors, {'descriptors': descriptors, 'needle': needle})
        hidden = await page.evaluate('''() => {
            const suffixes = [...document.querySelectorAll('#plugin-modules button .visually-hidden')];
            return {
                count: suffixes.length,
                clipped: suffixes.every(s => s.getBoundingClientRect().width <= 1),
            };
        }''')
        require(hidden['count'] == 6 and hidden['clipped'], hidden)
        results.append({'plugins_ax': {'modules': modules, 'descriptors': descriptors,
                                       'hidden': hidden}})
    finally:
        await uninject_plugin_doc(page)
        await page.evaluate('location.hash = ' + json.dumps(saved_hash))
        await page.wait_for_function('() => currentDashView === "traffic"')


async def open_plugins_view(page):
    """Select the Plugins view through the real tab and force one real tick."""
    await page.click('#view-tab-plugins')
    await page.evaluate('fetchBootstrap("resume")')


async def plugins_boot_history_checks(page, results):
    """F14: a seeded reload applies the saved view, carries the hash marker and
    reaches the navigation callback. history.length is recorded for inspection.

    The failing-before owner is the jsdom boot-seed row (plugins_view.js): jsdom
    models each location.hash assignment as a new entry, so the parent's pushed
    seed reads history.length 2 against the replace seed's 1. Real Chromium's
    reload-plus-fragment history semantics do not reproduce that Back trap in
    this fixture (a parent build also leaves the page on Back and reports the
    same length), so this check pins the seeded-reload contract rather than the
    length delta; the jsdom row is the mechanical length regression gate.
    """
    saved_hash = await page.evaluate('location.hash')
    saved_view = await page.evaluate('localStorage.getItem("dash.view")')
    before = await page.evaluate('history.length')
    await page.evaluate('localStorage.setItem("dash.view", "plugins")')
    await page.reload(wait_until='domcontentloaded')
    await page.wait_for_function('() => currentDashView === "plugins"')
    state = await page.evaluate('''() => ({
        view: currentDashView,
        hash: location.hash,
        length: history.length,
        routed: _routedHash === location.hash,
    })''')
    require(state['view'] == 'plugins', state)
    require('view/plugins' in state['hash'], state)
    require(state['routed'], state)
    results.append({'plugins_boot_history': {'before': before, **state}})
    if saved_view is None:
        await page.evaluate('localStorage.removeItem("dash.view")')
    else:
        await page.evaluate('localStorage.setItem("dash.view", ' + json.dumps(saved_view) + ')')
    await page.evaluate('location.hash = ' + json.dumps(saved_hash))
    await page.wait_for_function('() => currentDashView === "traffic"')


async def plugins_checks(page, base, results):
    """Staged installs render from the injected server document (H4)."""
    saved_hash = await page.evaluate('location.hash')
    await inject_plugin_doc(page, staged_doc())
    try:
        await open_plugins_view(page)
        await page.wait_for_function('() => pluginDoc && pluginDoc.restart_pending === true')
        await page.wait_for_selector('.plug-staged')
        state = await page.evaluate('''() => {
            const rows = [...document.querySelectorAll('.plug-staged')];
            const pane = document.getElementById('view-plugins');
            return {
                staged: rows.length,
                hooks: rows.map(r => r.dataset.staged),
                markers: rows.map(r => r.querySelector('.plug-staged-marker').textContent),
                buttons: rows.reduce((n, r) => n + r.querySelectorAll('button').length, 0),
                summary: document.getElementById('plugin-summary').textContent,
                overflow: pane.scrollWidth > pane.clientWidth + 1,
            };
        }''')
        require(state['staged'] == len(staged_doc()['installs']), state)
        require(state['hooks'] == ['load', 'load'], state)
        require(state['markers'] == ['restart to load', 'restart to load'], state)
        require(state['buttons'] == 0, state)
        require('restart pending' in state['summary'], state)
        require(not state['overflow'], state)
        results.append({'plugins_staged': state})

        # The inbox install confirms through the real shared dialog before
        # posting: cancel posts nothing (the receipt stays empty), confirm
        # reaches the real disabled-server refusal.
        await page.click('[data-operator="plugin-inbox"]')
        await page.wait_for_selector('#oc-confirm-dialog')
        body = await page.text_content('#oc-confirm-dialog .oc-confirm-body')
        require('/inbox' in body and '16' in body, body)
        await page.click('#oc-confirm-dialog [data-oc-confirm="cancel"]')
        await page.wait_for_selector('#oc-confirm-dialog', state='detached')
        receipt = await page.text_content('#plugin-status')
        require(receipt == '', receipt)
        await page.click('[data-operator="plugin-inbox"]')
        await page.wait_for_selector('#oc-confirm-dialog')
        await page.click('#oc-confirm-dialog [data-oc-confirm="ok"]')
        await page.wait_for_function(
            '() => document.getElementById("plugin-status").textContent === '
            '"plugins are disabled; enable and restart"')
        results.append({'plugins_inbox_confirm': {'body': body}})

        # A real mutation falls through to the disabled dev server: its 403
        # answer must replace the receipt on the pane's one live region (H5),
        # never a toast or the console banner.
        await page.click('[data-operator="plugin-verify"]')
        await page.wait_for_function(
            '() => document.getElementById("plugin-status").dataset.tone === "err"')
        refusal = await page.evaluate('''() => ({
            receipt: document.getElementById('plugin-status').textContent,
            toast: document.getElementById('toast').textContent,
        })''')
        require(refusal['receipt'] == 'plugins are disabled; enable and restart', refusal)
        require('plugins are disabled' not in refusal['toast'], refusal)
        results.append({'plugins_refusal': refusal})
    finally:
        await uninject_plugin_doc(page)
        await page.evaluate('location.hash = ' + json.dumps(saved_hash))
        await page.wait_for_function('() => currentDashView === "traffic"')