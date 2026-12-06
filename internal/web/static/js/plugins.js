// Plugins view: the operator's plugin management surface. It renders the
// boot-loaded status document the bootstrap already carries (modules with
// failures/denials/metrics, guest descriptors, the delivery queue and boot
// recoveries) and drives every management mutation through the shared operator
// gates in chrome_operator.js (mutateOperator/operatorState/[data-operator]).
//
// Binding design notes:
// - The render is revision-gated (F16): the document carries the server's
//   slow-content revision, and an unchanged bootstrap tick returns before any
//   serialization or DOM write, so focus, selection and scroll survive. The
//   module region rebuilds only when the revision or the fast facts change;
//   the descriptor region rebuilds only on a new descriptor array reference or
//   a model-rule change. The install form is static and never rebuilt, so a
//   draft file/source survives every tick.
// - Descriptors are data, never markup. Every guest string is escaped through
//   core's escapeHtml and bounded with vt(); there is no provider literal and
//   no id branch anywhere in this module. Structured numeric quota keys render
//   as bounded, finite-validated meters with an honest unavailable state -
//   never a fail-open "100% left" and never a regex re-parse of a display
//   string. Unknown panel shapes render as bounded key/value text.
// - Money goes through fmtMoney, model strings through groupByCanonical, and
//   counters through the isCount predicate - the shared owners, not copies.

let pluginDoc = null;
// The retained document's validated revision ('' when absent or invalid: an
// unversioned document is always-changed, deny by default). pluginRetainedRevision
// is the one owner the bootstrap echo reads; the server keeps no last-sent
// memo, so two tabs with different retained states each echo their own.
let _pluginRevision = '';
// The model revision at the last adoption: a grouping-rule change repaints the
// canonicalized guest strings even when the plugin document is unchanged.
let _pluginModelRevision = null;
// The module region's gate fact, set by the apply owner: true when the revision
// or the fast facts changed (the region's content), false for a model-only
// repaint (the descriptor region owns that).
let _pluginModulesDirty = true;
// The descriptor region gates on the array reference and the model revision:
// retention merges by reference, so an omitted tick keeps the same array and
// skips the repaint. The empty fallback is one shared array so an absent
// descriptor set keeps a stable reference too.
const PLUG_NO_DESCRIPTORS = [];
let _pluginDescriptorsRef = null;
let _pluginDescriptorsModelRevision = null;
// PLUG_REVISION_RE is the plugin document boundary's revision shape: the
// observer sha256-hex (64 lowercase hex), the same width MODEL_REVISION_RE
// mirrors for the model observer and the Go pluginsRevisionRE validates on the
// bootstrap echo. Each boundary owns its mirror, pinned separately: the Go
// pluginsRevisionRE width by the payload 400 arms in
// TestBootstrapPluginsRevisionGate (tests/_go/internal/web/aggregate_bootstrap.go),
// and this client mirror by the plugin revision width gate in
// tests/ui_harness/sections/w16_mirrors.js.
const PLUG_REVISION_RE = /^[a-f0-9]{64}$/;
// pluginNotice is the last mutation receipt (message + outcome + restart
// truth). The management mutations own it; the status line renders it.
let pluginNotice = null;

// PLUG_QUOTA_WINDOWS are the generic quota window names a guest may publish as
// structured numeric fields (<window>_percent used, <window>_left remaining).
// They are a data vocabulary, not a provider identity. PLUG_QUOTA_KEYS is the
// set the quota renderer consumes so the key/value pass does not repeat them.
const PLUG_QUOTA_WINDOWS = ['rolling', 'weekly', 'monthly'];
const PLUG_QUOTA_KEYS = new Set(['quota_status',
  ...PLUG_QUOTA_WINDOWS.flatMap(w => [w + '_percent', w + '_left'])]);

// PLUG_VERIFY_DETAIL_MAX bounds each server-owned failure reason before it
// reaches the one text-only receipt. Truncation is explicit so a long diagnostic
// is never mistaken for the complete reason.
const PLUG_VERIFY_DETAIL_MAX = 240;
function plugVerifyDetail(value) {
  const text = String(value ?? '');
  return text.length > PLUG_VERIFY_DETAIL_MAX
    ? text.slice(0, PLUG_VERIFY_DETAIL_MAX) + ' … [truncated]'
    : text;
}

// PLUG_KEY_FORMATTERS is the closed formatter vocabulary for panel-data keys:
// each entry maps one key to the core formatter that renders its value (money
// through fmtMoney, model names through the server canonicalizer). Every key
// outside the vocabulary renders as bounded escaped text. This map is the one
// owner of both the dispatch and the documented vocabulary: the skill
// reference generates its formatter-key list from it (F17).
const PLUG_KEY_FORMATTERS = new Map([
  ['cost', text => {
    const n = Number(text);
    return vt(text.trim() !== '' && Number.isFinite(n) ? fmtMoney(n) : text);
  }],
  ['last_model', text => vt(plugModelLabel(text))],
  ['model_list', text => vt(plugModelListLabel(text))],
]);

// pluginRetainedRevision is the one owner of the bootstrap echo: the retained
// document's validated revision, or '' when the pane holds no versioned state
// (the server then answers the full document). The echo is stateless per tab.
function pluginRetainedRevision() { return _pluginRevision; }

// pluginRevisionOf validates the document's revision at the boundary: a
// non-string or malformed revision reads as absent, so the document is
// always-changed (deny by default, never a client shim for a bad server).
function pluginRevisionOf(doc) {
  const rev = doc && doc.revision;
  return typeof rev === 'string' && PLUG_REVISION_RE.test(rev) ? rev : '';
}

// pluginFastChanged walks the document's fast-changing facts against the
// retained state: per-module failures, denials and metric name/value pairs,
// plus the delivery drop total and capacity. These move per request without a
// revision bump (the revision covers the slow content: modules, descriptors,
// installs, config, packs). The walk is bounded by the ABI caps (16 modules x
// 64 metrics), allocates nothing, and treats any structural mismatch as
// changed. Module identity rides the walk so counters never compare across
// different rows; versions, capabilities and the install set are slow facts
// the revision covers.
function pluginFastChanged(doc, retained) {
  const mods = doc.status && Array.isArray(doc.status.modules) ? doc.status.modules : [];
  const old = retained.status && Array.isArray(retained.status.modules) ? retained.status.modules : [];
  if (mods.length !== old.length) return true;
  for (let i = 0; i < mods.length; i++) {
    const m = mods[i], o = old[i];
    if (!m || !o || m.id !== o.id || m.failures !== o.failures || m.denials !== o.denials) return true;
    const mm = Array.isArray(m.metrics) ? m.metrics : [];
    const om = Array.isArray(o.metrics) ? o.metrics : [];
    if (mm.length !== om.length) return true;
    for (let j = 0; j < mm.length; j++) {
      if (!mm[j] || !om[j] || mm[j].name !== om[j].name || mm[j].value !== om[j].value) return true;
    }
  }
  const d = doc.delivery, od = retained.delivery;
  if (!!d !== !!od) return true;
  if (d && (d.dropped !== od.dropped || d.queue_capacity !== od.queue_capacity)) return true;
  return false;
}

// applyPluginState is the plugins gate's ONE signature owner (F16): accept
// through the shared revision/busy gate, then gate on the document's content
// revision plus the bounded fast-fingerprint walk. An unchanged tick returns
// before any serialization or DOM write. When the revision matches, the
// retained descriptors merge BY REFERENCE: the server omits them on a matching
// echo, and equal revision means no guest publication between the reads, so
// the retained array is the current content (the page-global pluginDoc stays
// the one retained state - no second cache). An absent or invalid revision is
// always-changed and the document is adopted whole. Mutation reports are not
// status documents and fail the gate's shape check here; their receipt is
// rendered by the mutation callback.
function applyPluginState(doc, revision = operatorState.plugins.revision) {
  if (!acceptOperator('plugins', doc, revision)) return;
  const rev = pluginRevisionOf(doc);
  const revChanged = rev === '' || rev !== _pluginRevision;
  const fastChanged = !pluginDoc || pluginFastChanged(doc, pluginDoc);
  const modelChanged = modelRevision !== _pluginModelRevision;
  if (!revChanged && !fastChanged && !modelChanged) return;
  if (!revChanged && pluginDoc) {
    doc.status.descriptors = pluginDoc.status.descriptors;
  }
  _pluginRevision = rev;
  _pluginModelRevision = modelRevision;
  _pluginModulesDirty = revChanged || fastChanged;
  pluginDoc = doc;
  renderPluginSurface();
}

// plugFocusKey is the stable identity captureFocus/restoreFocus use across a
// region rebuild: an explicit data-focus-key, else the delegated operator
// identity (data-operator plus data-value when present), else the control's id.
// The operator fallback covers the static install-form triggers, which carry
// no key or id; keyed controls short-circuit before it.
function plugFocusKey(el) {
  if (el.dataset && el.dataset.focusKey) return `[data-focus-key="${CSS.escape(el.dataset.focusKey)}"]`;
  if (el.dataset && el.dataset.operator) {
    const value = el.dataset.value === undefined ? '' : `[data-value="${CSS.escape(el.dataset.value)}"]`;
    return `[data-operator="${CSS.escape(el.dataset.operator)}"]${value}`;
  }
  return el.id ? '#' + CSS.escape(el.id) : null;
}

// renderPluginSurface repaints the pane from the accepted document. Focus and
// the pane's scroll are captured before any region write and restored after, so
// a genuine content change never strands the operator on BODY or jumps the
// scroll. An unchanged tick writes nothing (the region gates) and is a no-op.
function renderPluginSurface() {
  if (!pluginDoc) return;
  const pane = $('view-plugins');
  const token = captureFocus(pane, plugFocusKey);
  const top = pane ? pane.scrollTop : 0;
  renderPluginSummary();
  renderPluginModules();
  renderPluginDescriptors();
  renderPluginStatus();
  syncPluginControls();
  if (pane) pane.scrollTop = top;
  pluginRestoreFocus(token);
}

// renderPluginUnavailable is the pre-document state (F18a): until the first
// status document lands, the pane says so explicitly instead of staying
// silently blank. The regions explain the wait, the note renders the same
// boot-bound copy, and syncPluginControls keeps every management control
// disabled - even Verify, whose route has no config gate, cannot run against
// facts the pane has not read. The first accepted document repaints every
// region through renderPluginSurface, clearing this state.
function renderPluginUnavailable() {
  const sum = $('plugin-summary');
  if (sum) setText(sum, 'plugin status unavailable');
  const note = $('plugin-note');
  if (note) setText(note, PLUGIN_NOTE);
  const waiting = '<p class="plug-empty">Waiting for the plugin status document.</p>';
  const modules = $('plugin-modules');
  if (modules) modules.innerHTML = waiting;
  const descriptors = $('plugin-descriptors');
  if (descriptors) descriptors.innerHTML = waiting;
}

// PLUGIN_NOTE is the boot-bound explainer: general plugin truth, not status,
// so the pre-document state renders the same copy from the same owner.
const PLUGIN_NOTE = 'Plugins load at boot and run isolated per request. Configure paths, switches and trust in Settings, then restart to apply. Management actions stage changes for the next restart.';

// PLUG_ROLLBACK_COPY is the one UI vocabulary for the server-classified
// retained-target direction. JavaScript never compares versions or digests.
const PLUG_ROLLBACK_COPY = {
  rollback: { label: 'Roll back', title: 'Roll back plugin', receipt: 'Rolled back' },
  rollforward: { label: 'Roll forward', title: 'Roll forward plugin', receipt: 'Rolled forward' },
  switch: { label: 'Switch archive', title: 'Switch plugin archive', receipt: 'Switched archive' },
};
const PLUG_MODULE_ACTIONS = new Set(['plugin-check', 'plugin-update', 'plugin-rollback', 'plugin-uninstall']);
function plugInstallFor(id) {
  const installs = pluginDoc && Array.isArray(pluginDoc.installs) ? pluginDoc.installs : [];
  return installs.find(entry => entry && entry.id === id) || null;
}
function plugRollbackCopy(install) {
  return PLUG_ROLLBACK_COPY[install && install.rollback_direction] || PLUG_ROLLBACK_COPY.rollback;
}

function plugInstallError() {
  const value = pluginDoc && pluginDoc.installs_error;
  return typeof value === 'string' && value.trim() ? value : '';
}

function renderPluginSummary() {
  const st = pluginDoc.status || {};
  const cfg = pluginDoc.config || {};
  const modules = Array.isArray(st.modules) ? st.modules : [];
  const packs = Array.isArray(cfg.rule_packs) ? cfg.rule_packs : [];
  // The platform word is the boot switch (config.enabled), never module
  // presence: an enabled platform with zero loaded modules - a fresh install
  // or a pack-only deployment - is not "disabled" (F1/M7). The pack count
  // renders beside the switch so merged rule packs are visible state.
  const parts = [];
  if (modules.length) parts.push(countPhrase(modules.length, 'module'));
  parts.push(cfg.enabled ? 'enabled' : 'disabled');
  if (packs.length) parts.push(countPhrase(packs.length, 'rule pack'));
  // The pending marker is the server's restart_pending fact, never the
  // session notice: it survives a reload and clears when the restart lands.
  // An unreadable lock makes pending state unknown, so neither a settled
  // summary nor a confident no-pending summary is rendered.
  if (plugInstallError()) parts.push('install state unknown');
  else if (pluginDoc.restart_pending === true) parts.push('restart pending');
  const sum = $('plugin-summary');
  if (sum) setText(sum, parts.join(' · '));
  const note = $('plugin-note');
  if (note) setText(note, PLUGIN_NOTE);
}

// renderPluginStatus is the live receipt line: the last mutation result, its
// outcome and its action-specific restart truth, or empty when nothing has
// been staged this session. A failed report is err even when a restart is
// pending; a clean staged change is warn; a clean settled change is ok.
function renderPluginStatus() {
  const el = $('plugin-status');
  if (!el) return;
  if (!pluginNotice) { setText(el, ''); el.removeAttribute('data-tone'); return; }
  el.setAttribute('data-tone', pluginNotice.failed ? 'err' : pluginNotice.restart ? 'warn' : 'ok');
  const suffix = pluginNotice.restart && pluginNotice.effect ? ' · ' + pluginNotice.effect : '';
  setText(el, pluginNotice.message + suffix);
}

// plugModuleHTML renders one loaded module: identity, capabilities and the
// failure/denial/metric counters. Counters validate through isCount; metrics
// through Number.isFinite. Every guest string is escaped and bounded.
function plugModuleHTML(m) {
  const caps = (Array.isArray(m.capabilities) ? m.capabilities : [])
    .map(c => `<span class="plug-cap">${escapeHtml(String(c))}</span>`).join('');
  const failures = isCount(m.failures) ? m.failures : 0;
  const denials = isCount(m.denials) ? m.denials : 0;
  const metrics = (Array.isArray(m.metrics) ? m.metrics : [])
    .filter(x => x && typeof x.name === 'string' && Number.isFinite(x.value))
    .map(x => `<span class="plug-metric">${escapeHtml(x.name)} <b>${vt(fmt(x.value), fmtFull(x.value))}</b></span>`)
    .join('');
  const id = escapeHtml(String(m.id));
  const rollback = plugRollbackCopy(plugInstallFor(m.id));
  // No ABI chip: the manifest boundary rejects every value but v1, so a
  // per-row chip could never differ from the current ABI (F18f).
  return `<div class="plug-module" data-plugin-id="${id}" role="group" aria-label="Module ${id}">` +
    `<h3 class="plug-module-hd"><span class="plug-id">${id}</span>` +
    `<span class="plug-ver">v${escapeHtml(String(m.version))}</span></h3>` +
    `<div class="plug-module-meta"><span class="plug-file">${vt(String(m.module || ''))}</span>` +
    (m.license ? `<span class="plug-license">${vt(String(m.license))}</span>` : '') + `</div>` +
    `<div class="plug-caps">${caps || '<span class="plug-none">no capabilities</span>'}</div>` +
    `<div class="plug-counts"><span class="${failures ? 'plug-bad' : ''}">${countPhrase(failures, 'failure')}</span>` +
    `<span class="${denials ? 'plug-warn' : ''}">${countPhrase(denials, 'denial')}</span></div>` +
    (metrics ? `<div class="plug-metrics">${metrics}</div>` : '') +
    `<div class="plug-actions">` +
    `<button type="button" class="btn" data-operator="plugin-check" data-value="${id}" data-focus-key="check-${id}">Check updates<span class="visually-hidden"> for ${id}</span></button>` +
    `<button type="button" class="btn" data-operator="plugin-rollback" data-value="${id}" data-focus-key="rollback-${id}">${rollback.label}<span class="visually-hidden"> for ${id}</span></button>` +
    `<button type="button" class="btn btn-danger" data-operator="plugin-uninstall" data-value="${id}" data-focus-key="uninstall-${id}">Uninstall<span class="visually-hidden"> for ${id}</span></button>` +
    `</div></div>`;
}

// plugStagedInstallHTML renders one committed-not-settled install from the
// server document: the staged fact, never a session inference. A staged load
// shows the committed version that will load; a staged unload shows the
// running version that will go. Staged rows carry NO action buttons: every
// mutation on a staged id is a repeat (the rollback toggle, the second
// uninstall) or belongs after the restart, and the visible marker is the
// repeat-action protection (F2). The loaded row keeps its own actions.
function plugStagedInstallHTML(entry) {
  const id = escapeHtml(String(entry.id));
  const unload = entry.staged === 'unload';
  const version = String((unload ? entry.loaded_version : entry.version) || '');
  const source = String(entry.source || '');
  return `<div class="plug-module plug-staged" data-plugin-id="${id}" data-staged="${escapeHtml(String(entry.staged))}" role="group" aria-label="Staged install ${id}">` +
    `<h3 class="plug-module-hd"><span class="plug-id">${id}</span>` +
    (version ? `<span class="plug-ver">v${escapeHtml(version)}</span>` : '') +
    `<span class="plug-staged-marker">${unload ? 'restart to unload' : 'restart to load'}</span></h3>` +
    (!unload && source ? `<div class="plug-module-meta"><span class="plug-file">${vt(source)}</span></div>` : '') +
    `</div>`;
}

// plugDeliveryHTML surfaces the async fan-out's bounded queue and its counted
// drop total. A send landing after the final shutdown sweep is neither delivered
// nor counted; within that counted window, queue-full loss is visible instead of
// silent.
function plugDeliveryHTML(delivery) {
  if (!delivery || typeof delivery !== 'object') return '';
  const cap = isCount(delivery.queue_capacity) ? delivery.queue_capacity : 0;
  const dropped = isCount(delivery.dropped) ? delivery.dropped : 0;
  return `<div class="plug-delivery" role="group" aria-label="Delivery queue"><span class="plug-delivery-label">Delivery queue</span>` +
    `<span>capacity ${fmt(cap)}</span>` +
    `<span class="${dropped ? 'plug-warn' : ''}">${vt(fmt(dropped), fmtFull(dropped))} dropped</span></div>`;
}

function plugRecoveriesHTML(recoveries) {
  if (!Array.isArray(recoveries) || !recoveries.length) return '';
  const rows = recoveries.map(r => `<li><span class="plug-id">${escapeHtml(String(r.id))}</span> ` +
    `<span class="plug-ver">v${escapeHtml(String(r.version))}</span> recovered from ${vt(String(r.archive))}</li>`).join('');
  return `<div class="plug-recoveries" role="group" aria-label="Boot recoveries"><span class="plug-recoveries-label">Boot recoveries</span><ul>${rows}</ul></div>`;
}

function renderPluginModules() {
  const box = $('plugin-modules');
  if (!box) return;
  // The apply owner sets the gate fact (F16): the region repaints when the
  // revision or the fast facts changed - a staged-only install change, a
  // counter tick, a delivery drop - and never on a model-only or unchanged
  // tick. No serialization: the revision and the fast walk are the signature.
  if (!_pluginModulesDirty) return;
  _pluginModulesDirty = false;
  const st = pluginDoc.status || {};
  const modules = Array.isArray(st.modules) ? st.modules : [];
  const installError = plugInstallError();
  const installs = !installError && Array.isArray(pluginDoc.installs) ? pluginDoc.installs : [];
  const staged = installs.filter(i => i && (i.staged === 'load' || i.staged === 'unload'));
  const errorHTML = installError
    ? `<p class="plug-empty plug-bad" role="alert">Committed install state is unknown: ${escapeHtml(plugStripFormatControls(installError))}</p>`
    : '';
  const list = (modules.length ? modules.map(m => plugModuleHTML(plugStripFormatControls(m))).join('')
    : '<p class="plug-empty">No plugin modules are loaded.</p>') +
    staged.map(plugStripFormatControls).map(plugStagedInstallHTML).join('');
  // Metric names and the license are guest-controlled free text, the staged
  // install source is lock-file text and the install error embeds the
  // configured lock path, so every string that reaches the module region
  // passes through the same format-control cleaner as the descriptors;
  // escapeHtml and vt do not remove Unicode Cf (R6-C6, R7-C6).
  box.innerHTML = errorHTML + list + plugDeliveryHTML(pluginDoc.delivery) +
    plugRecoveriesHTML(Array.isArray(st.recoveries) ? st.recoveries.map(plugStripFormatControls) : st.recoveries);
}

// plugToolHTML renders one declared tool: name, capability and description.
function plugToolHTML(t) {
  return `<div class="plug-tool"><span class="plug-tool-name">${escapeHtml(String(t.name))}</span>` +
    (t.capability ? `<span class="plug-cap">${escapeHtml(String(t.capability))}</span>` : '') +
    (t.description ? `<span class="plug-tool-desc">${vt(String(t.description))}</span>` : '') +
    `</div>`;
}

// plugModelLabel and plugModelListLabel route guest model strings through the
// shared canonicalizer (groupByCanonical), never a client-side regex. The list
// form splits the platform's comma-separated compact list before grouping.
function plugModelLabel(value) {
  const v = String(value || '').trim();
  if (!v) return '';
  const groups = groupByCanonical([v]);
  return groups.length ? groups[0].key : v;
}
function plugModelListLabel(value) {
  const parts = String(value || '').split(',').map(s => s.trim()).filter(Boolean);
  if (!parts.length) return String(value || '');
  return groupByCanonical(parts).map(g => g.key).join(', ');
}

// plugKeyValueHTML renders one generic panel entry through the formatter
// vocabulary: a declared key uses its core formatter, every other key is
// bounded escaped text. A malformed money value falls back to text, never a
// fabricated number.
function plugKeyValueHTML(key, value) {
  const text = String(value ?? '');
  const formatter = PLUG_KEY_FORMATTERS.get(key);
  const rendered = formatter ? formatter(text) : vt(text);
  return `<div class="plug-kv-row"><dt>${escapeHtml(key)}</dt><dd>${rendered}</dd></div>`;
}

// plugFiniteQuota validates one raw quota field: a non-empty value that parses
// to a finite number. Empty, whitespace, null and non-numeric strings are
// malformed and fail closed (the fail-open defect coerced them to zero).
function plugFiniteQuota(raw) {
  return raw != null && String(raw).trim() !== '' && Number.isFinite(Number(raw));
}

// plugMeterHTML renders one quota window as a bounded meter only when both the
// used percent and the guest's own left value are finite and in range. Anything
// else is an honest unavailable row - never a derived or fail-open gauge.
function plugMeterHTML(window, data) {
  const rawPct = data[window + '_percent'];
  const rawLeft = data[window + '_left'];
  const pct = Number(rawPct);
  const left = Number(rawLeft);
  const ok = plugFiniteQuota(rawPct) && plugFiniteQuota(rawLeft) &&
    pct >= 0 && pct <= 100 && left >= 0 && left <= 100;
  if (!ok) {
    return `<div class="plug-meter" data-window="${window}" data-state="unavailable">` +
      `<span class="plug-meter-label">${window}</span><span class="plug-meter-none">unavailable</span></div>`;
  }
  const usedText = pctValue(pct, 1, true);
  const leftText = pctValue(left, 1, true);
  const label = `${window}: ${usedText} used, ${leftText} left`;
  // The rail is decorative (aria-hidden): the one textual label carries both
  // facts once, so a screen reader never hears the percentage twice (F18h).
  // The used percent rides a visually-hidden prefix beside the compact left
  // readout; the vt title keeps the full label recoverable on hover.
  return `<div class="plug-meter" data-window="${window}" data-state="ok">` +
    `<span class="plug-meter-label">${window}</span>` +
    `<span class="plug-meter-rail" aria-hidden="true"><i style="width:${pct}%"></i></span>` +
    `<span class="plug-meter-val"><span class="visually-hidden">${usedText} used, </span>${vt(leftText + ' left', label)}</span></div>`;
}

// plugQuotaHTML renders the structured quota group. A non-ok quota_status (or a
// missing one) is unavailable whole; an ok status renders each window's meter or
// its honest unavailable row. Panels without quota keys render no quota group.
function plugQuotaHTML(data) {
  const hasQuota = 'quota_status' in data ||
    PLUG_QUOTA_WINDOWS.some(w => (w + '_percent') in data || (w + '_left') in data);
  if (!hasQuota) return '';
  if (String(data.quota_status || '') !== 'ok') {
    return `<div class="plug-quota" data-quota="unavailable"><span class="plug-quota-label">Quota</span>` +
      `<span class="plug-quota-none">unavailable</span></div>`;
  }
  const rows = PLUG_QUOTA_WINDOWS.map(w => plugMeterHTML(w, data)).join('');
  return `<div class="plug-quota" data-quota="ok"><span class="plug-quota-label">Quota</span>${rows}</div>`;
}

// plugPanelDataHTML is the generic panel body: the structured quota group (when
// present) plus every remaining key as bounded key/value text. Unknown shapes
// degrade to text, never to a guessed gauge or markup.
function plugPanelDataHTML(data) {
  const keys = Object.keys(data);
  if (!keys.length) return '<p class="plug-empty">empty panel</p>';
  const quota = plugQuotaHTML(data);
  const rest = keys.filter(k => !PLUG_QUOTA_KEYS.has(k))
    .map(k => plugKeyValueHTML(k, data[k])).join('');
  return quota + (rest ? `<dl class="plug-kv">${rest}</dl>` : '');
}

function plugPanelHTML(p) {
  const data = (p.data && typeof p.data === 'object') ? p.data : {};
  const label = escapeHtml(String(p.title || p.id));
  return `<div class="plug-panel" data-panel-id="${escapeHtml(String(p.id))}" role="group" aria-label="Panel ${label}">` +
    `<h4 class="plug-panel-hd">${label}</h4>` +
    plugPanelDataHTML(data) + `</div>`;
}

function plugDescriptorHTML(d) {
  const tools = (Array.isArray(d.tools) ? d.tools : []).map(plugToolHTML).join('');
  const panels = (Array.isArray(d.panels) ? d.panels : []).map(plugPanelHTML).join('');
  return `<div class="plug-descriptor" data-plugin-id="${escapeHtml(String(d.plugin_id))}" role="group" aria-label="Descriptor ${escapeHtml(String(d.plugin_id))}">` +
    `<h3 class="plug-descriptor-hd">${escapeHtml(String(d.plugin_id))}</h3>` +
    (tools ? `<div class="plug-tools-list">${tools}</div>` : '') +
    (panels ? `<div class="plug-panels">${panels}</div>` : '') +
    `</div>`;
}

// plugStripFormatControls copies one descriptor tree with Unicode Cf (format)
// controls removed from every guest string, keys included: bidi overrides,
// zero-width characters and BOMs can visually reorder or hide a label's text
// (F18i). It is the one owner at the descriptor RENDER boundary - every guest
// string passes through it before any escape sink - and it runs at render
// time only: the retained document keeps its raw strings, so a retention
// merge stays idempotent. Cf includes the zero-width joiner, so emoji ZWJ
// sequences render split into their component emoji - accepted for this
// text-only descriptor surface. Other normal text (symbols, accents, CJK,
// standalone emoji) is untouched. Rebuilt objects are null-prototype so a
// guest __proto__ key becomes an own plain entry, never a prototype
// assignment.
function plugStripFormatControls(value) {
  if (typeof value === 'string') return value.replace(/\p{Cf}/gu, '');
  if (Array.isArray(value)) return value.map(plugStripFormatControls);
  if (value && typeof value === 'object') {
    const out = Object.create(null);
    for (const [k, v] of Object.entries(value)) out[plugStripFormatControls(k)] = plugStripFormatControls(v);
    return out;
  }
  return value;
}

function renderPluginDescriptors() {
  const box = $('plugin-descriptors');
  if (!box) return;
  const descriptors = Array.isArray(pluginDoc.status?.descriptors) ? pluginDoc.status.descriptors : PLUG_NO_DESCRIPTORS;
  // The region gates on the array reference and the model revision (F16):
  // retention merges descriptors by reference, so an omitted tick keeps the
  // same array and skips the repaint; a fresh array (a revision change) or a
  // grouping-rule change repaints, because guest model strings are
  // canonicalized at render time. No serialization: the document is never
  // mutated in place, so reference equality is content equality.
  if (descriptors === _pluginDescriptorsRef && modelRevision === _pluginDescriptorsModelRevision) return;
  _pluginDescriptorsRef = descriptors;
  _pluginDescriptorsModelRevision = modelRevision;
  // The gate reads the raw document; the Cf cleaning happens per repaint on a
  // copy, so the retained document is never mutated (F18i) and the retention
  // merge stays idempotent.
  box.innerHTML = descriptors.length ? descriptors.map(d => plugDescriptorHTML(plugStripFormatControls(d))).join('')
    : '<p class="plug-empty">No plugin panels have been declared.</p>';
}

// ---------- management mutations ----------
// Every action below rides mutateOperator('plugins', ...) through the shared
// busy/revision/confirmation gates and the one [data-operator] registry. There
// is no parallel write path and no per-row global action: verify and pin act on
// the whole directory and are labelled accordingly. Destructive actions
// (rollback, uninstall) and the update's capability allowance are confirmed
// through ocConfirm, the shared destructive-action dialog.

// pluginCandidates holds the last verified newer releases keyed by module id:
// a check replaces only its own id's entry, so two outdated modules can both
// show candidates (F15). An update or uninstall clears only its own id; a
// process restart clears all (pluginClearCandidates). The candidate area
// rebuilds only when this changes, never on a status tick, so the capability
// allowance checkbox beside it keeps its state.
let pluginCandidates = new Map();

// Per-report validators: deny by default, each accepts only its own report's
// key fields. mutateOperator uses these (request.valid) instead of the status
// gate, because a mutation report is not a status document.
// isReportList admits a report's list value only when every element is an
// object carrying the string fields its callback renders, so a null element
// that passed an array check would throw out of the busy gate's finally and
// leave the pane busy, and an object missing a field would render
// "undefined" on the receipt. The fields are named per report by its
// validator, the one place that knows which fields the callback reads.
const isReportList = (list, ...fields) => Array.isArray(list) && list.every(item =>
  !!item && typeof item === 'object' && fields.every(field => typeof item[field] === 'string'));
const pluginInstallValid = st => !!st && typeof st.id === 'string' && st.id !== '' && typeof st.version === 'string';
const pluginInboxValid = st => !!st && isCount(st.scanned) && isReportList(st.installed, 'id', 'version') && (st.failed === undefined || isReportList(st.failed, 'file', 'error'));
const pluginUninstallValid = st => !!st && typeof st.id === 'string' && st.id !== '' && st.restart_required === true;
const pluginUpdateValid = st => !!st && typeof st.id === 'string' && typeof st.from_version === 'string' && typeof st.to_version === 'string' &&
  (st.capability_changes === undefined || isOptTexts(st.capability_changes.added));
const pluginRollbackValid = st => !!st && typeof st.id === 'string' && typeof st.version === 'string';
const pluginVerifyValid = st => !!st && typeof st.ok === 'boolean' && isReportList(st.modules, 'file') &&
  st.modules.every(m => typeof m.ok === 'boolean' && isOptText(m.detail));
const pluginPinValid = st => !!st && Array.isArray(st.pinned) && st.restart_required === true;
const pluginCheckValid = st => !!st && isReportList(st.candidates, 'id', 'current_version', 'version', 'source');

// The status document's string-shape helpers. A wire document never omits a
// required string or sends it as null, but the server encodes an empty
// []string as null and an omitempty list as absent, so an optional value is
// tested as absent, null or a string (isOptText) or as a list of strings
// (isOptTexts).
const isText = value => typeof value === 'string';
const isOptText = value => value === undefined || value === null || typeof value === 'string';
const isOptTexts = value => value === undefined || value === null || Array.isArray(value) && value.every(isText);

// pluginStatusValid is the status gate (GET /admin/plugins and the bootstrap
// Plugins section): deny by default, it names every string the renderers
// pass through String(). A non-string at one of those sinks used to throw out
// of renderPluginSurface before the controls synced, which stranded the pane
// on the pre-document copy behind a summary that claimed the status was
// read. Booleans, counters, the revision, the install error and the config
// facts are typed by their own renderers and are not repeated here.
function pluginStatusValid(st) {
  const status = st && st.status;
  if (!status || typeof status.enabled !== 'boolean') return false;
  if (!isReportList(status.modules, 'id', 'version', 'module', 'license')) return false;
  if (!Array.isArray(st.installs)) return false;
  const optList = (list, ...fields) => list === undefined || list === null || isReportList(list, ...fields);
  for (const m of status.modules) {
    if (!isOptTexts(m.capabilities) || !optList(m.metrics, 'name')) return false;
  }
  for (const i of st.installs) {
    if (!isReportList([i], 'id', 'version', 'source', 'staged')) return false;
    if (!isOptText(i.loaded_version) || !isOptText(i.rollback_version)) return false;
  }
  if (!optList(status.recoveries, 'id', 'archive', 'version')) return false;
  if (status.descriptors !== undefined && status.descriptors !== null) {
    if (!isReportList(status.descriptors, 'plugin_id')) return false;
    for (const d of status.descriptors) {
      if (!optList(d.tools, 'name', 'capability', 'description')) return false;
      if (d.panels !== undefined && d.panels !== null) {
        if (!isReportList(d.panels, 'id', 'title')) return false;
        for (const p of d.panels) {
          if (p.data !== undefined && p.data !== null &&
            (typeof p.data !== 'object' || !Object.values(p.data).every(isText))) return false;
        }
      }
    }
  }
  return true;
}

// pluginBusyFocus carries the focused control's identity across the busy gate's
// disable -> enable cycle. Chromium asynchronously blurs a focused control when
// it becomes disabled and never refocuses it on re-enable, so the identity is
// captured before the toggle and restored once the controls settle enabled. The
// render gate's capture cannot cover this: by the time a region rebuilds, focus
// is already on BODY. A null capture (focus outside the pane) never clears a
// pending identity, and restoreFocus only acts from BODY, so focus the operator
// moved elsewhere is never stolen.
let pluginBusyFocus = null;

// pluginRestoreFocus restores the captured control after a rebuild or busy
// cycle. When the rebuild removed the control (a successful uninstall or
// update drops the focused trigger's row), the pane itself is the logical
// local home: focus lands there instead of BODY, and focus the operator
// moved elsewhere is never stolen (R2-C10). The shared restoreFocus stays
// surface-agnostic; the pane home belongs to this owner.
function pluginRestoreFocus(token) {
  if (restoreFocus(token)) return;
  if (token && document.activeElement === document.body) {
    const pane = $('view-plugins');
    if (pane) pane.focus({preventScroll: true});
  }
}

// plugControlGate is the one owner of a management control's config
// availability, per-id committed-state availability AND its explanation (F11):
// the same gate facts decide the disabled state and name the missing settings
// or impossible row action, so the route gate chains and the reason cannot
// drift. The reason is '' when the control is available.
// Availability mirrors every route's full config-level gate chain, so a
// control is enabled exactly when each config gate on its route passes
// (R2-C18, V2-1). The platform switch comes first (R7-C2): with
// plugins_enabled false the server's registration gate refuses every
// mutation before any storage or body check, so every control is
// unavailable with the platform reason, which therefore wins over any
// missing storage setting. Past it, requirePluginStorage (dir + lock_file)
// guards every install-mode dispatch, the core Update and Rollback refuse
// empty storage as well, the remote check, remote install and update
// require downloads plus the boot-loaded trust policy's configured fact
// (trust_configured in the document), and Pin adds the core dir gate to the
// handler's lock gate. Filesystem and content state (inbox contents,
// installed ids, signatures, network) remain honest server refusals the
// document cannot carry.
function plugControlGate(action, cfg, module, install) {
  if (!cfg.enabled) {
    return { unavailable: true, reason: 'unavailable: plugins are disabled; set plugins_enabled and restart' };
  }
  if (plugInstallError()) {
    return { unavailable: true, reason: 'unavailable: committed install state is unknown' };
  }
  const missing = [];
  let stateReason = '';
  const storage = () => {
    if (!cfg.dir) missing.push('plugin_dir');
    if (!cfg.lock_file) missing.push('plugin_lock_file');
  };
  const remote = () => {
    if (!cfg.downloads_enabled) missing.push('plugin_downloads_enabled');
    if (!cfg.trust_configured) missing.push('plugin_trust_file');
  };
  if (action === 'plugin-check') remote();
  else if (action === 'plugin-install-source' || action === 'plugin-update') { remote(); storage(); }
  else if (action === 'plugin-inbox') { if (!cfg.inbox_dir) missing.push('plugin_inbox_dir'); storage(); }
  else if (action === 'plugin-upload' || action === 'plugin-uninstall' || action === 'plugin-rollback') storage();
  else if (action === 'plugin-pin') storage();
  if (module && PLUG_MODULE_ACTIONS.has(action)) {
    if (install && install.staged === 'unload') stateReason = 'unavailable: restart to unload this module';
    else if (module.managed === false) stateReason = 'unavailable: this module has no install record';
    else if (action === 'plugin-rollback' && install && install.rollback_available === false) {
      stateReason = 'unavailable: no retained rollback archive';
    }
  }
  if (!missing.length) {
    return stateReason ? { unavailable: true, reason: stateReason } : { unavailable: false, reason: '' };
  }
  const list = missing.length === 1 ? missing[0]
    : missing.slice(0, -1).join(', ') + ' and ' + missing[missing.length - 1];
  return { unavailable: true, reason: 'unavailable: set ' + list };
}

// syncPluginControls reflects the shared busy gate and the config-driven
// availability on every management control without rebuilding the pane, so a
// mutation in flight disables the controls and a draft form keeps its values.
// It is also the one owner of the busy-gate focus preservation: capture the
// focused control's identity before the disabled toggle, restore it after the
// controls re-enable - for success and rejection alike, across pluginMutate's
// two calls.
function syncPluginControls() {
  const busy = operatorState.plugins.busy;
  const cfg = (pluginDoc && pluginDoc.config) || {};
  const pane = $('view-plugins');
  if (pane) pane.setAttribute('aria-busy', String(busy));
  const focused = captureFocus(pane, plugFocusKey);
  if (focused) pluginBusyFocus = focused;
  document.querySelectorAll('#view-plugins [data-operator]').forEach(btn => {
    const id = btn.dataset.value || '';
    const modules = pluginDoc && Array.isArray(pluginDoc.status?.modules) ? pluginDoc.status.modules : [];
    const module = id ? modules.find(m => m && m.id === id) || null : null;
    const install = id ? plugInstallFor(id) : null;
    const gate = plugControlGate(btn.dataset.operator, cfg, module, install);
    // A verified candidate without a source reference cannot be updated: the
    // update must post the exact source the check verified, never an empty
    // reference the server would re-resolve to a different release (F18c).
    const noSource = btn.dataset.operator === 'plugin-update' && !(btn.dataset.source || '').trim();
    // Before the first document every control stays disabled, Verify included:
    // its route has no config gate, but the pane cannot offer an action against
    // facts it has not read (F18a).
    btn.disabled = busy || !pluginDoc || gate.unavailable || noSource;
    // The explanation rides the control from the same gate facts: a title for
    // pointer users and a visually-hidden described-by hint for assistive
    // technology. The hint is a sibling, never a child, so it cannot join the
    // button's accessible name (the per-module names stay exact). Its id
    // mirrors plugFocusKey's identity precedence: explicit focus key, else the
    // delegated operator identity. Reasons require known facts: before the
    // first document the controls stay deny-by-default disabled, but naming
    // settings the pane has not read yet would be a guess. A config reason
    // survives the busy cycle (the pane's aria-busy explains the transient
    // disable), so the explanation never flickers during a mutation.
    const reason = pluginDoc ? (gate.reason || (noSource ? 'unavailable: the candidate has no source reference' : '')) : '';
    const hintId = 'plug-hint-' + (btn.dataset.focusKey ||
      btn.dataset.operator + (btn.dataset.value ? '-' + btn.dataset.value : ''));
    let hint = document.getElementById(hintId);
    if (reason) {
      if (!hint) {
        hint = document.createElement('span');
        hint.id = hintId;
        hint.className = 'visually-hidden';
        btn.after(hint);
      }
      setText(hint, reason);
      btn.title = reason;
      btn.setAttribute('aria-describedby', hintId);
    } else {
      if (hint) hint.remove();
      btn.removeAttribute('title');
      btn.removeAttribute('aria-describedby');
    }
  });
  if (!busy) {
    const token = pluginBusyFocus;
    pluginBusyFocus = null;
    // restoreFocus moves focus only from BODY to a connected control, and a
    // still-disabled (config-unavailable) control refuses focus, so the restore
    // honors the connected-and-enabled rule without a parallel lookup. A
    // removed trigger lands on the pane home instead of BODY.
    pluginRestoreFocus(token);
  }
}

// PLUGIN_EFFECTS is the per-action restart vocabulary, keyed by the nine
// registered operator action names: what a pending restart will actually do.
// An uninstall must never claim the restart will "load" the module just
// removed (F3); pin applies the pins; verify and check stage nothing.
const PLUGIN_EFFECTS = {
  'plugin-upload': 'restart required to load',
  'plugin-install-source': 'restart required to load',
  'plugin-inbox': 'restart required to load',
  'plugin-verify': '',
  'plugin-pin': 'restart required to apply the pins',
  'plugin-check': '',
  'plugin-update': 'restart required to load',
  'plugin-rollback': 'restart required to load',
  'plugin-uninstall': 'restart required to unload the running module',
};

// pluginReceipt renders the last mutation result, its outcome and its
// action-specific restart truth on the live status line. pluginClearNotice
// drops it once a restart has loaded the staged changes (the notice would
// otherwise claim a restart still pending); the summary's pending marker is
// the server fact and clears on its own.
function pluginReceipt(message, restart, failed, action) {
  pluginNotice = { message, restart: !!restart, failed: !!failed, effect: PLUGIN_EFFECTS[action] || '' };
  renderPluginStatus();
}
function pluginClearNotice() {
  pluginNotice = null;
  renderPluginStatus();
}
// pluginClearCandidates drops every update candidate on a process restart:
// the fresh process loaded the staged versions, so the old process's check
// results describe stale state (F15). Clearing - not auto re-checking - is the
// chosen arm: a restart must not issue unrequested remote fetches, and the
// operator re-checks deliberately. refreshAfterRestart calls it beside the
// notice clear.
function pluginClearCandidates() {
  if (!pluginCandidates.size) return;
  pluginCandidates.clear();
  renderPluginCandidates();
}

// pluginResync re-reads the management document after a mutation so the module
// list reflects the change immediately instead of waiting for the next tick. It
// captures the gate revision at issue time, so a newer mutation supersedes it.
// A failed read is a refusal too: it lands on the same receipt line, replacing
// the success receipt it follows, because the pane cannot confirm what the
// write left behind.
function pluginResync() {
  const revision = operatorState.plugins.revision;
  operatorJsonBody('/admin/plugins', {}, 'could not load the plugin status')
    .then(doc => applyPluginState(doc, revision))
    .catch(err => pluginReceipt(operatorFailureText(err, 'could not load the plugin status'), false, true));
}

// pluginMutate wraps the shared write path with the pane's busy sync: the
// controls disable the moment the gate goes busy and re-enable when it settles.
// Every refusal - server answer, cancelled prompt, transport failure or busy
// gate - lands on the pane's one live region through the shared onError sink,
// replacing the previous receipt instead of opening a toast or console banner.
async function pluginMutate(body, after, request) {
  const pending = mutateOperator('plugins', body, after, {
    ...request,
    onError: message => pluginReceipt(message, false, true),
  });
  syncPluginControls();
  try { return await pending; } finally { syncPluginControls(); }
}

function renderPluginCandidates() {
  const box = $('plugin-candidates');
  if (!box) return;
  const rows = [...pluginCandidates.values()].flat();
  if (!rows.length) { box.innerHTML = ''; syncPluginControls(); return; }
  box.innerHTML = rows.map(c => {
    const id = escapeHtml(String(c.id));
    const from = escapeHtml(String(c.current_version));
    const to = escapeHtml(String(c.version || ''));
    return `<div class="plug-candidate" data-plugin-id="${id}"><span class="plug-id">${id}</span>` +
      `<span class="plug-ver">${from} → ${to}</span>` +
      `<button type="button" class="btn btn-accent" data-operator="plugin-update" data-value="${id}"` +
      ` data-source="${escapeHtml(String(c.source || ''))}" data-from="${from}" data-to="${to}"` +
      ` data-focus-key="update-${id}">Update<span class="visually-hidden"> for ${id}</span></button></div>`;
  }).join('');
  syncPluginControls();
}

async function pluginUpload() {
  const input = $('plugin-file');
  const file = input && input.files && input.files[0];
  if (!file) { pluginReceipt('choose a .mvplugin file first', false, true); return; }
  const form = new FormData();
  form.append('file', file, file.name || 'plugin.mvplugin');
  await pluginMutate(null, report => {
    pluginReceipt('Installed ' + report.id + ' v' + report.version, report.restart_required, false, 'plugin-upload');
    if (input) input.value = '';
    pluginResync();
  }, { route: '/admin/plugins/install', headers: {}, body: form, valid: pluginInstallValid, fail: 'could not upload the plugin' });
}

async function pluginInstallSource() {
  const input = $('plugin-source');
  const source = ((input && input.value) || '').trim();
  if (!source) { pluginReceipt('enter a source reference first', false, true); return; }
  await pluginMutate({ source }, report => {
    pluginReceipt('Installed ' + report.id + ' v' + report.version, report.restart_required, false, 'plugin-install-source');
    pluginResync();
  }, { route: '/admin/plugins/install', valid: pluginInstallValid, fail: 'could not install the plugin' });
}

// pluginInbox installs the inbox packages: a consequential bulk action, so it
// confirms through the shared operator dialog naming the configured directory,
// like every plugin mutation that stages code. The count is not known without
// a dry run; the directory and the server's inbox_cap fact (the same
// maxInboxEntries owner the scan gate enforces, V-FN2) are the honest
// pre-action facts: the dialog states the gate the scan enforces, a refusal
// above the cap, never a package count. An absent or malformed cap omits the
// clause instead of inventing a number.
async function pluginInbox() {
  const cfg = (pluginDoc && pluginDoc.config) || {};
  const inboxDir = String(cfg.inbox_dir || '');
  const cap = isCount(cfg.inbox_cap) && cfg.inbox_cap > 0 ? cfg.inbox_cap : 0;
  const ok = await ocConfirm({
    title: 'Install from inbox',
    body: 'Install the .mvplugin packages in ' + (inboxDir || 'the configured inbox directory') +
      '? ' + (cap ? 'The inbox is refused when it holds more than ' + fmt(cap) + ' entries, so nothing is staged; they load' : 'They load') +
      ' after a process restart.',
    confirm: 'Install',
    home: '#view-plugins',
  });
  if (!ok) return;
  await pluginMutate({ action: 'install_inbox' }, report => {
    const failed = Array.isArray(report.failed) ? report.failed : [];
    let message = 'Inbox scan: ' + report.installed.length + ' installed, ' + failed.length + ' failed of ' + report.scanned + ' scanned';
    if (failed.length) message += ' (' + failed.map(f => String(f.file) + ': ' + String(f.error)).join('; ') + ')';
    pluginReceipt(message, report.restart_required, failed.length > 0, 'plugin-inbox');
    pluginResync();
  }, { route: '/admin/plugins/install', valid: pluginInboxValid, fail: 'could not scan the plugin inbox' });
}

async function pluginVerify() {
  await pluginMutate({ action: 'verify' }, report => {
    const failed = report.modules.filter(m => !m.ok);
    const message = report.ok
      ? 'Verified ' + countPhrase(report.modules.length, 'module') + ': all ok'
      : 'Verified ' + countPhrase(report.modules.length, 'module') + ': ' + failed.length + ' failed (' +
        failed.map(m => {
          const file = String(m.file);
          const detail = plugVerifyDetail(m.detail);
          return detail ? file + ': ' + detail : file;
        }).join(', ') + ')';
    pluginReceipt(message, false, failed.length > 0, 'plugin-verify');
  }, { valid: pluginVerifyValid, fail: 'could not verify the plugins' });
}

async function pluginPin() {
  const ok = await ocConfirm({
    title: 'Pin all modules',
    body: "Record every module's current digest in the pin file? A pinned module whose digest changes fails boot until the pins are refreshed. Restart to load new pins.",
    confirm: 'Pin all',
    home: '#view-plugins',
  });
  if (!ok) return;
  await pluginMutate({ action: 'pin' }, report => {
    pluginReceipt('Pinned ' + countPhrase(report.pinned.length, 'module'), report.restart_required, false, 'plugin-pin');
  }, { valid: pluginPinValid, fail: 'could not pin the plugins' });
}

// The capability allowance is a per-update grant, never a standing
// permission (F12): a successful update consumes it, and checking a different
// module starts a fresh context. pluginLastCheckId is the module the current
// check context belongs to; pluginDisarmAllowance is the one reset owner both
// arms call, so the armed state cannot leak into the next update's
// confirmation. A refused update keeps the grant for the retry.
let pluginLastCheckId = null;
function pluginDisarmAllowance() {
  const input = $('plugin-allow-cap');
  if (input) input.checked = false;
}

async function pluginCheck(id) {
  await pluginMutate(null, report => {
    if (id !== pluginLastCheckId) pluginDisarmAllowance();
    pluginLastCheckId = id;
    if (report.candidates.length) pluginCandidates.set(id, report.candidates);
    else pluginCandidates.delete(id);
    renderPluginCandidates();
    if (!report.candidates.length) pluginReceipt('No newer verified release for ' + id, false, false, 'plugin-check');
  }, { route: '/admin/plugins/updates/check?id=' + encodeURIComponent(id), method: 'GET', body: null, valid: pluginCheckValid, fail: 'could not check for plugin updates' });
}

async function pluginUpdate(button) {
  const id = button.dataset.value;
  const source = (button.dataset.source || '').trim();
  // The control mirror disables a source-less candidate (F18c); the action
  // owner refuses it too, so a direct call never posts an empty reference.
  if (!source) { pluginReceipt('the candidate has no source reference', false, true); return; }
  const from = button.dataset.from || '';
  const to = button.dataset.to || '';
  const allowInput = $('plugin-allow-cap');
  const allowCap = !!(allowInput && allowInput.checked);
  const ok = await ocConfirm({
    title: 'Update plugin',
    body: 'Update ' + id + ' from ' + from + ' to ' + to + '? The new archive loads after a process restart. Added capabilities: ' +
      (allowCap ? 'allowed.' : 'not allowed - the update is refused if the new version adds any.'),
    confirm: 'Update',
    home: '#view-plugins',
  });
  if (!ok) return;
  await pluginMutate({ id, source, confirm_capability_change: allowCap }, report => {
    let message = 'Updated ' + id + ' ' + report.from_version + ' → ' + report.to_version;
    const added = report.capability_changes && Array.isArray(report.capability_changes.added) ? report.capability_changes.added : [];
    if (added.length) message += ' (capabilities added: ' + added.join(', ') + ')';
    pluginReceipt(message, report.restart_required, false, 'plugin-update');
    pluginDisarmAllowance();
    pluginCandidates.delete(id);
    renderPluginCandidates();
    pluginResync();
  }, { route: '/admin/plugins/update', valid: pluginUpdateValid, fail: 'could not update the plugin' });
}

async function pluginRollback(id) {
  const install = plugInstallFor(id);
  const copy = plugRollbackCopy(install);
  const target = String(install && install.rollback_version || '');
  const restart = !install || install.rollback_restart_required !== false;
  const ok = await ocConfirm({
    title: copy.title,
    body: copy.label + ' ' + id + (target ? ' to v' + target : ' to its retained archived version') + '? ' +
      (restart ? 'The restored archive loads after a process restart.' : 'The retained archive is already running; no restart is required.'),
    confirm: copy.label,
    danger: true,
    home: '#view-plugins',
  });
  if (!ok) return;
  await pluginMutate({ id }, report => {
    pluginReceipt(copy.receipt + ' ' + id + ' to v' + report.version, report.restart_required, false, 'plugin-rollback');
    pluginResync();
  }, { route: '/admin/plugins/rollback', valid: pluginRollbackValid, fail: 'could not roll back the plugin' });
}

async function pluginUninstall(id) {
  const ok = await ocConfirm({
    title: 'Uninstall plugin',
    body: 'Uninstall ' + id + '? Its archive and install state are removed. The running module stays loaded until a process restart.',
    confirm: 'Uninstall',
    danger: true,
    home: '#view-plugins',
  });
  if (!ok) return;
  await pluginMutate({ id }, report => {
    pluginReceipt('Uninstalled ' + id, report.restart_required, false, 'plugin-uninstall');
    pluginCandidates.delete(id);
    renderPluginCandidates();
    pluginResync();
  }, { route: '/admin/plugins/uninstall', valid: pluginUninstallValid, fail: 'could not uninstall the plugin' });
}

registerOperatorAction('plugin-upload', () => pluginUpload());
registerOperatorAction('plugin-install-source', () => pluginInstallSource());
registerOperatorAction('plugin-inbox', () => pluginInbox());
registerOperatorAction('plugin-verify', () => pluginVerify());
registerOperatorAction('plugin-pin', () => pluginPin());
registerOperatorAction('plugin-check', id => pluginCheck(id));
registerOperatorAction('plugin-update', (value, button) => pluginUpdate(button));
registerOperatorAction('plugin-rollback', id => pluginRollback(id));
registerOperatorAction('plugin-uninstall', id => pluginUninstall(id));

// Pre-document state: the pane says the status is unavailable and every
// management control stays disabled (deny by default) until the first
// status document lands.
renderPluginUnavailable();
syncPluginControls();
