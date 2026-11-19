// Plugins view: the operator's plugin management surface. It renders the
// boot-loaded status document the bootstrap already carries (modules with
// failures/denials/metrics, guest descriptors, the delivery queue and boot
// recoveries) and drives every management mutation through the shared operator
// gates in chrome_operator.js (mutateOperator/operatorState/[data-operator]).
//
// Binding design notes:
// - The render is signature-gated like the KPI swap gate in live.js: an
//   unchanged bootstrap tick does no paint work, so focus, selection and scroll
//   survive. The module/descriptor regions rebuild only when their own content
//   changes; the install form (a later commit) is static and never rebuilt, so
//   a draft file/source survives every tick.
// - Descriptors are data, never markup. Every guest string is escaped through
//   core's escapeHtml and bounded with vt(); there is no provider literal and
//   no id branch anywhere in this module. Structured numeric quota keys render
//   as bounded, finite-validated meters with an honest unavailable state -
//   never a fail-open "100% left" and never a regex re-parse of a display
//   string. Unknown panel shapes render as bounded key/value text.
// - Money goes through fmtMoney, model strings through groupByCanonical, and
//   counters through the isCount predicate - the shared owners, not copies.

let pluginDoc = null;
// Full-document signature: the one gate every accepted status document passes.
let _pluginSig = '';
// Region signatures: the module list and the descriptors repaint independently
// so a metric tick never rebuilds the other region (or the static form).
let _pluginModulesSig = '';
let _pluginDescriptorsSig = '';
// pluginNotice is the last mutation receipt (message + restart truth). The
// management mutations own it; the status line renders it.
let pluginNotice = null;

// PLUG_QUOTA_WINDOWS are the generic quota window names a guest may publish as
// structured numeric fields (<window>_percent used, <window>_left remaining).
// They are a data vocabulary, not a provider identity. PLUG_QUOTA_KEYS is the
// set the quota renderer consumes so the key/value pass does not repeat them.
const PLUG_QUOTA_WINDOWS = ['rolling', 'weekly', 'monthly'];
const PLUG_QUOTA_KEYS = new Set(['quota_status',
  ...PLUG_QUOTA_WINDOWS.flatMap(w => [w + '_percent', w + '_left'])]);

// applyPluginState is the plugins gate's apply owner: accept through the shared
// revision/busy gate, then dedupe by the full document signature so an unchanged
// poll never repaints. Mutation reports are not status documents and fail the
// gate's shape check here; their receipt is rendered by the mutation callback.
function applyPluginState(doc, revision = operatorState.plugins.revision) {
  if (!acceptOperator('plugins', doc, revision)) return;
  const sig = JSON.stringify(doc);
  if (sig === _pluginSig) return;
  _pluginSig = sig;
  pluginDoc = doc;
  renderPluginSurface();
}

// plugFocusKey is the stable identity captureFocus/restoreFocus use across a
// region rebuild: an explicit data-focus-key, else the control's id.
function plugFocusKey(el) {
  if (el.dataset && el.dataset.focusKey) return `[data-focus-key="${CSS.escape(el.dataset.focusKey)}"]`;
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
  if (pane) pane.scrollTop = top;
  restoreFocus(token);
}

function renderPluginSummary() {
  const st = pluginDoc.status || {};
  const modules = Array.isArray(st.modules) ? st.modules : [];
  const state = st.enabled ? 'enabled' : 'disabled';
  const sum = $('plugin-summary');
  if (sum) setText(sum, modules.length
    ? countPhrase(modules.length, 'module') + ' · ' + state
    : state);
  const note = $('plugin-note');
  if (note) setText(note, 'Plugins load at boot and run isolated per request. Configure paths, switches and trust in Settings, then restart to apply. Management actions stage changes for the next restart.');
}

// renderPluginStatus is the live receipt line: the last mutation result and its
// restart truth, or empty when nothing has been staged this session.
function renderPluginStatus() {
  const el = $('plugin-status');
  if (!el) return;
  if (!pluginNotice) { setText(el, ''); el.removeAttribute('data-tone'); return; }
  el.setAttribute('data-tone', pluginNotice.restart ? 'warn' : 'ok');
  setText(el, pluginNotice.message + (pluginNotice.restart ? ' · restart required to load' : ''));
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
  return `<div class="plug-module" data-plugin-id="${id}">` +
    `<div class="plug-module-hd"><span class="plug-id">${id}</span>` +
    `<span class="plug-ver">v${escapeHtml(String(m.version))}</span>` +
    `<span class="plug-abi">${escapeHtml(String(m.abi))}</span></div>` +
    `<div class="plug-module-meta"><span class="plug-file">${vt(String(m.module || ''))}</span>` +
    (m.license ? `<span class="plug-license">${escapeHtml(String(m.license))}</span>` : '') + `</div>` +
    `<div class="plug-caps">${caps || '<span class="plug-none">no capabilities</span>'}</div>` +
    `<div class="plug-counts"><span class="${failures ? 'plug-bad' : ''}">${countPhrase(failures, 'failure')}</span>` +
    `<span class="${denials ? 'plug-warn' : ''}">${countPhrase(denials, 'denial')}</span></div>` +
    (metrics ? `<div class="plug-metrics">${metrics}</div>` : '') +
    `</div>`;
}

// plugDeliveryHTML surfaces the async fan-out's bounded queue and its exact drop
// total, so queue-full loss is visible instead of silent.
function plugDeliveryHTML(delivery) {
  if (!delivery || typeof delivery !== 'object') return '';
  const cap = isCount(delivery.queue_capacity) ? delivery.queue_capacity : 0;
  const dropped = isCount(delivery.dropped) ? delivery.dropped : 0;
  return `<div class="plug-delivery"><span class="plug-delivery-label">Delivery queue</span>` +
    `<span>capacity ${fmt(cap)}</span>` +
    `<span class="${dropped ? 'plug-warn' : ''}">${vt(fmt(dropped), fmtFull(dropped))} dropped</span></div>`;
}

function plugRecoveriesHTML(recoveries) {
  if (!Array.isArray(recoveries) || !recoveries.length) return '';
  const rows = recoveries.map(r => `<li><span class="plug-id">${escapeHtml(String(r.id))}</span> ` +
    `<span class="plug-ver">v${escapeHtml(String(r.version))}</span> recovered from ${escapeHtml(String(r.archive))}</li>`).join('');
  return `<div class="plug-recoveries"><span class="plug-recoveries-label">Boot recoveries</span><ul>${rows}</ul></div>`;
}

function renderPluginModules() {
  const box = $('plugin-modules');
  if (!box) return;
  const st = pluginDoc.status || {};
  const modules = Array.isArray(st.modules) ? st.modules : [];
  const sig = JSON.stringify({ modules, delivery: pluginDoc.delivery || null, recoveries: st.recoveries || [] });
  if (sig === _pluginModulesSig) return;
  _pluginModulesSig = sig;
  const list = modules.length ? modules.map(plugModuleHTML).join('')
    : '<p class="plug-empty">No plugin modules are loaded.</p>';
  box.innerHTML = list + plugDeliveryHTML(pluginDoc.delivery) + plugRecoveriesHTML(st.recoveries);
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

// plugKeyValueHTML renders one generic panel entry. Money and model keys reuse
// the shared formatters; every other key is bounded escaped text. A malformed
// money value falls back to text, never a fabricated number.
function plugKeyValueHTML(key, value) {
  const text = String(value ?? '');
  let rendered;
  if (key === 'cost') {
    const n = Number(text);
    rendered = text.trim() !== '' && Number.isFinite(n) ? vt(fmtMoney(n)) : vt(text);
  } else if (key === 'last_model') {
    rendered = vt(plugModelLabel(text));
  } else if (key === 'model_list') {
    rendered = vt(plugModelListLabel(text));
  } else {
    rendered = vt(text);
  }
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
  return `<div class="plug-meter" data-window="${window}" data-state="ok">` +
    `<span class="plug-meter-label">${window}</span>` +
    `<span class="plug-meter-rail" role="img" aria-label="${escapeHtml(label)}"><i style="width:${pct}%"></i></span>` +
    `<span class="plug-meter-val">${vt(leftText + ' left', label)}</span></div>`;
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
  return `<div class="plug-panel" data-panel-id="${escapeHtml(String(p.id))}">` +
    `<div class="plug-panel-hd">${escapeHtml(String(p.title || p.id))}</div>` +
    plugPanelDataHTML(data) + `</div>`;
}

function plugDescriptorHTML(d) {
  const tools = (Array.isArray(d.tools) ? d.tools : []).map(plugToolHTML).join('');
  const panels = (Array.isArray(d.panels) ? d.panels : []).map(plugPanelHTML).join('');
  return `<div class="plug-descriptor" data-plugin-id="${escapeHtml(String(d.plugin_id))}">` +
    `<div class="plug-descriptor-hd">${escapeHtml(String(d.plugin_id))}</div>` +
    (tools ? `<div class="plug-tools-list">${tools}</div>` : '') +
    (panels ? `<div class="plug-panels">${panels}</div>` : '') +
    `</div>`;
}

function renderPluginDescriptors() {
  const box = $('plugin-descriptors');
  if (!box) return;
  const descriptors = Array.isArray(pluginDoc.status?.descriptors) ? pluginDoc.status.descriptors : [];
  const sig = JSON.stringify(descriptors);
  if (sig === _pluginDescriptorsSig) return;
  _pluginDescriptorsSig = sig;
  box.innerHTML = descriptors.length ? descriptors.map(plugDescriptorHTML).join('')
    : '<p class="plug-empty">No plugin panels have been declared.</p>';
}