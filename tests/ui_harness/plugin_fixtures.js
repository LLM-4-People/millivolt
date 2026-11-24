// Neutral plugin fixtures and the isolated-page fetch stub for the Plugins view
// sections. No real provider names: example.test style, like the rest of the
// harness. The stub serves the plugin management routes and merges the plugin
// document into the bootstrap the shared stub already builds, so an isolated
// page boots and ticks exactly as in production. Mutation responses, refusals
// and a hold gate are rebindable per scenario through the returned state.
const { createHash } = require('crypto');

// neutralModule is one loaded module in the server's ModuleStatus shape.
const neutralModule = (id, over = {}) => ({
  id, version: '1.0.0', abi: 'v1', module: id + '.mvplugin', license: 'MIT',
  capabilities: ['log', 'emit_metric'], failures: 0, denials: 0, metrics: [],
  managed: true,
  ...over,
});

// neutralInstall is one committed install entry in the server's InstallStatus
// shape: committed-not-loaded by default, staging a load.
const neutralInstall = (id, over = {}) => ({
  id, version: '1.1.0', source: 'github:owner/repo@v1.1.0',
  loaded: false, loaded_version: '', staged: 'load',
  ...over,
});

// pluginDocFixture is the management document (GET /admin/plugins and the
// bootstrap Plugins section): status + config + committed installs + delivery.
const pluginDocFixture = (over = {}) => ({
  status: {
    enabled: true,
    modules: [neutralModule('example-plugin')],
    descriptors: [],
    recoveries: [],
    ...(over.status || {}),
  },
  config: {
    enabled: true, dir: '/plugins', credentials_file: '', trust_file: '/trust.json',
    trust_configured: true, lock_file: '/locks.json', inbox_dir: '/inbox', inbox_cap: 16,
    downloads_enabled: true,
    rule_packs: [],
    ...(over.config || {}),
  },
  installs: over.installs || [],
  installs_error: over.installs_error || '',
  restart_pending: over.restart_pending === true,
  delivery: { queue_capacity: 256, dropped: 0, ...(over.delivery || {}) },
});

const safeParse = text => { try { return JSON.parse(text); } catch (e) { return text; } };

// installPluginStub wraps the page's fetch. state.doc is the served status
// document; state.reports maps a route to its response (value or body-function
// (body, url) - the url lets a GET report answer per query, e.g. the per-id
// update check); state.fail simulates a refusal on any method of that route
// (including the status GET, so a resync failure is reachable);
// state.networkFail rejects the route with the browser's own transport
// TypeError; state.hold holds mutation responses open so a scenario can
// exercise the busy gate; state.requests records every call.
function installPluginStub(sw, state) {
  state.requests = [];
  state.doc = state.doc || pluginDocFixture();
  state.reports = state.reports || {};
  // One revision per served document OBJECT IDENTITY, mirroring the server's
  // content revision (F16): a section replacing state.doc wholesale stages a
  // new revision; the same object keeps its revision across ticks. The WeakMap
  // keeps the stamp off the fixture itself, so sections asserting on state.doc
  // see exactly what they built. The shape is the observer sha256-hex the
  // client boundary validates.
  const revisions = new WeakMap();
  let revSeq = 0;
  const revisionFor = doc => {
    let rev = revisions.get(doc);
    if (!rev) {
      revSeq += 1;
      rev = createHash('sha256').update('plugin-fixture-' + revSeq).digest('hex');
      revisions.set(doc, rev);
    }
    return rev;
  };
  // served copies the document and stamps its revision; the bootstrap merge
  // omits ONLY the descriptors on a matching echo (the server's one
  // wire-saving rule), while the admin GET always answers full.
  const served = (doc, omitDescriptors) => {
    const copy = JSON.parse(JSON.stringify(doc));
    copy.revision = revisionFor(doc);
    if (omitDescriptors && copy.status) delete copy.status.descriptors;
    return copy;
  };
  const original = sw.fetch;
  const json = (data, ok = true, status = 200) => ({ ok, status, json: async () => data });
  const reportFor = (route, body, url) => {
    const r = state.reports[route];
    const data = typeof r === 'function' ? r(body, url) : r;
    return json(data === undefined ? { ok: true } : data);
  };
  sw.fetch = (url, opts = {}) => {
    const u = String(url);
    const method = (opts.method || 'GET').toUpperCase();
    if (u.includes('/admin/plugins')) {
      const route = u.split('?')[0];
      const body = opts.body == null ? null : (typeof opts.body === 'string' ? safeParse(opts.body) : opts.body);
      state.requests.push({ url: u, route, method, body, headers: opts.headers || {} });
      const respond = () => {
        if (state.networkFail && state.networkFail.route === route) {
          return Promise.reject(new TypeError('Failed to fetch'));
        }
        if (state.fail && state.fail.route === route) {
          return json({ error: state.fail.error || 'refused' }, false, state.fail.status || 400);
        }
        if (method === 'GET' && route === '/admin/plugins') return json(served(state.doc, false));
        return reportFor(route, body, u);
      };
      return state.hold ? Promise.resolve(state.hold).then(respond) : Promise.resolve(respond());
    }
    if (u.includes('/metrics/bootstrap')) {
      return Promise.resolve(original(url, opts)).then(async r => {
        const p = await r.json();
        const echo = new URL(u, 'http://x').searchParams.get('plugins_rev');
        p.plugins = served(state.doc, echo !== null && echo === revisionFor(state.doc));
        return json(p);
      });
    }
    return original(url, opts);
  };
  return state;
}

// pluginPage builds an isolated dashboard, installs the stub and boots it so the
// plugin document is applied through the real bootstrap gate. The caller drives
// the view and the controls from the returned window/document.
async function pluginPage(H, state = {}) {
  const { assembleHTML, dashboardDOM, loaded, pageOptions, settleUntil } = H;
  const dom = dashboardDOM(assembleHTML(), pageOptions);
  await loaded(dom);
  const sw = dom.window, sd = sw.document;
  installPluginStub(sw, state);
  sw.fetchBootstrap('full');
  await settleUntil(() => sw.eval('typeof pluginDoc !== "undefined" && !!pluginDoc'));
  return { dom, sw, sd, state };
}

// pluginControlsReady boots an isolated page, selects the Plugins view and
// waits for the module region: the shared starting point for the sections that
// drive the real management controls (mutations and busy-gate focus).
async function pluginControlsReady(H, state = {}) {
  const page = await pluginPage(H, state);
  page.sw.setDashView('plugins');
  await H.settleUntil(() => !page.sd.getElementById('view-plugins').hidden && page.sd.querySelector('.plug-module'));
  return page;
}

// postsTo reads the recorded POSTs for one route out of the stub's request log.
const postsTo = (state, route) => state.requests.filter(r => r.route === route && r.method === 'POST');

module.exports = { neutralModule, neutralInstall, pluginDocFixture, installPluginStub, pluginPage, pluginControlsReady, postsTo };