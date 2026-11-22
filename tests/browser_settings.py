"""Settings sheet invariants checked in the real browser fixture."""

from .support import require


async def settings_checks(page, results):
    """Every rendered settings control carries an id or a name.

    Chrome's autofill audit flags form fields that have neither. Composite
    editors build their rows dynamically, so the invariant is asserted on the
    final rendered DOM rather than in a template string.
    """
    await page.click('#btn-settings')
    # An arrow-function source is injected through callFunctionOn; a bare
    # expression is compiled with eval, which the dashboard CSP forbids, so a
    # predicate that is false on the first poll would fail outright.
    await page.wait_for_function(
        "() => window.settingsModule && "
        "document.querySelectorAll('#settings-fields .st-row').length > 0")
    probe = await page.evaluate("""() => {
        const controls = [...document.querySelectorAll(
            '#settings-fields input, #settings-fields select, #settings-fields textarea')];
        return {
            total: controls.length,
            unnamed: controls.filter(el => !el.id && !el.name)
                .map(el => el.tagName + '.' + el.className),
        };
    }""")
    require(probe['total'] > 20 and not probe['unnamed'], probe)
    # The probe never edits, so a forced close cannot discard operator work.
    await page.evaluate('settingsModule.close(true)')
    results.append({'settings_controls': probe})
    return probe


async def settings_pack_checks(page, results):
    """M8: a pack-owned row renders read-only naming the owning pack file.

    The dev instance merges no packs, so the origins are injected durably
    into GET /admin/config through a page route; the real schema renders the
    model_rules editor and the marking must disable it and name the pack.
    """
    async def handle(route):
        if route.request.method != 'GET':
            await route.fallback()
            return
        response = await route.fetch(max_redirects=0)
        try:
            body = await response.json()
            body['rule_packs'] = [{'file': 'packs/example.yaml', 'keys': ['model_rules']}]
            await route.fulfill(response=response, json=body)
        finally:
            await response.dispose()
    await page.route('**/admin/config', handle)
    try:
        await page.click('#btn-settings')
        await page.wait_for_function(
            "() => window.settingsModule && "
            "document.querySelectorAll('#settings-fields .st-row').length > 0")
        await page.evaluate('fetchSettings(true)')
        await page.wait_for_function(
            "() => { const el = document.querySelector("
            "'#settings-fields [data-key=\"model_rules\"][data-kind]');"
            "return el && el.getAttribute('aria-disabled') === 'true'; }")
        state = await page.evaluate("""() => {
            const row = document.querySelector('#settings-fields .st-row[data-key="model_rules"]');
            const wrap = row.querySelector('[data-kind]');
            return {
                hint: row.textContent.includes('packs/example.yaml'),
                disabled: [...row.querySelectorAll('input, select, textarea, button')]
                    .every(el => el.disabled),
                aria: wrap.getAttribute('aria-disabled'),
            };
        }""")
        require(state['hint'] and state['disabled'] and state['aria'] == 'true', state)
        results.append({'settings_pack_row': state})
        await page.evaluate('settingsModule.close(true)')
    finally:
        await page.unroute('**/admin/config')
