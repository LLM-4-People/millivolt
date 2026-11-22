// Operator credential and session gate: the tab-scoped token, one 401 ->
// prompt path, the gated fetch/json owners, and the per-surface revision
// resync that follows an accepted unlock. Loaded eagerly after the storm
// module.

// Operator credential owner for the gated plane. The server never issues or
// returns the credential; gated calls attach it as a Bearer header and one
// 401 opens the prompt below. sessionStorage keeps the value tab-scoped: it
// never outlives the browser session, and it is dropped as soon as the
// server rejects it.
const OPERATOR_KEY = 'millivolt.operatorToken';
// The server compares the bearer byte for byte and a paste carries the
// surrounding whitespace: the storage owner trims once, on read and on write,
// so no call site has to.
let operatorCredential = '';
try { operatorCredential = (sessionStorage.getItem(OPERATOR_KEY) || '').trim(); } catch (e) { operatorCredential = ''; }
// Bumped on every stored/cleared credential so an in-flight request can tell
// that another call's unlock landed while it was waiting for its response.
let operatorCredentialEpoch = 0;
// Set when the server rejected the presented credential: the next prompt
// says so instead of silently asking the same question again.
let operatorRejected = false;
let operatorPrompt = null;
// The operator dialog frame's dismiss paths dispatch through this hook;
// every prompt's executor re-points it at its own finish() so a reused
// frame always closes the prompt that opened it.
let operatorDismiss = () => {};

function storeOperatorCredential(value) {
  const trimmed = (value || '').trim();
  operatorCredential = trimmed;
  ++operatorCredentialEpoch;
  try {
    if (trimmed) sessionStorage.setItem(OPERATOR_KEY, trimmed);
    else sessionStorage.removeItem(OPERATOR_KEY);
  } catch (e) { /* storage denied: tab-only credential */ }
}

// signOutOperator is the operator's explicit exit. It drops BOTH halves of the
// session: the tab credential and the signed cookie. Clearing only the
// credential leaves a reload riding the 12-hour cookie straight back in, and
// deleting only the cookie lets the still-present bearer re-mint on the next
// gated call. The DELETE is unauthenticated by design (the route is the
// session owner); a failed one still leaves the credential gone, so the prompt
// stays the honest next step and the cookie expires on its own.
async function signOutOperator() {
  storeOperatorCredential('');
  operatorRejected = false;
  // A gated call that already left with the bearer makes the server mint a new
  // cookie on its way back, so expiring first would lose the race and a reload
  // would ride straight back in. Let the in-flight wave land, then expire.
  await operatorDrain();
  try { await fetch('/session', { method: 'DELETE', credentials: 'same-origin' }); } catch (e) { /* cookie stays until TTL */ }
  // The prompt it opens belongs to this call: an answered token must be stored
  // here, or the sign-in after a sign-out would validate nothing.
  const token = await askOperatorToken();
  if (token) storeOperatorCredential(token);
}

// OPERATOR_SIGNOUT_DRAIN_MS bounds the sign-out wait: a prompt held open by an
// already-401ed call must not block the exit.
const OPERATOR_SIGNOUT_DRAIN_MS = 1500;
// operatorGated counts the gated calls the page has in flight. Every gated
// call goes through operatorFetch, so this is the one place that knows.
let operatorGated = 0;

// operatorDrain resolves once no gated call is outstanding, or at the bound.
function operatorDrain() {
  if (!operatorGated) return Promise.resolve();
  return new Promise(resolve => {
    const started = Date.now();
    const tick = () => {
      if (!operatorGated || Date.now() - started >= OPERATOR_SIGNOUT_DRAIN_MS) resolve();
      else setTimeout(tick, 25);
    };
    setTimeout(tick, 25);
  });
}

// One owner for gated-plane calls: attach the stored credential, and on 401
// prompt once, remember the entered value and retry the identical request
// exactly once. A 403 means the server has no credential configured
// (MILLIVOLT_OPERATOR_TOKEN); prompting cannot help, so the response is
// returned for the caller's error surface.
async function operatorFetch(url, options = {}) {
  operatorGated++;
  try { return await operatorFetchInner(url, options); } finally { operatorGated--; }
}

async function operatorFetchInner(url, options) {
  const attempt = () => {
    const headers = Object.assign({}, options.headers || {});
    if (operatorCredential) headers['Authorization'] = 'Bearer ' + operatorCredential;
    return fetch(url, Object.assign({}, options, { headers }));
  };
  const epoch = operatorCredentialEpoch;
  let response = await attempt();
  if (response.status !== 401) return response;
  // A credential stored while this attempt was in flight (another gated
  // call's unlock, whose own retried response already validated it) is
  // reused silently: a slow chart/explorer/log scan whose 401 lands after
  // the dialog was answered must not open it again. If this retry is also
  // rejected the credential was wrong or rotated after all - drop it so
  // other in-flight callers stop retrying with it (each presented-but-wrong
  // request burns the server's throttle), flag the notice, and fall through
  // to the prompt.
  if (operatorCredential && operatorCredentialEpoch !== epoch) {
    const presented = operatorCredential;
    response = await attempt();
    if (response.status !== 401) {
      if (response.ok) operatorRejected = false; // an accepted response clears any racing rejection notice
      return response;
    }
    operatorRejected = true;
    // Wipe only the credential this retry presented: a 401 indicts the
    // presented value, never whatever a newer unlock stored meanwhile.
    if (operatorCredential === presented) storeOperatorCredential('');
  }
  const token = await askOperatorToken();
  if (!token) return response;
  storeOperatorCredential(token);
  response = await attempt();
  if (response.status === 401) {
    operatorRejected = true;
    // Same value guard: a later prompt generation may have stored a
    // different token while this retry was in flight.
    if (operatorCredential === token) storeOperatorCredential('');
  } else if (response.ok) {
    operatorRejected = false; // a successful unlock clears any racing rejection notice
  }
  return response;
}

// operatorJson is the one GET-and-parse owner for operator-state JSON
// fetches: it resolves the parsed document only for a 2xx response and
// rejects otherwise, so every caller shares one failure contract.
//
// The rejection is a real Error carrying the status, not a bare
// Promise.reject(). A reasonless rejection reached the ledger as
// "could not undo: undefined", which tells the operator nothing and hides
// the one fact that would help - whether the proxy refused or was
// unreachable.
function operatorJson(url, options = {}) {
  return operatorFetch(url, options).then(r => {
    if (r.ok) return r.json();
    const err = new Error('request failed (' + r.status + ')');
    err.status = r.status;
    return Promise.reject(err);
  });
}

// operatorErrorBody is the shared failure read for an operator JSON call:
// it drains the response body and rejects with its error field, falling
// back to the caller's message. The fallback may be a function of the
// response when the message needs the status code. The rejection carries
// the operatorBody marker so a caller with its own transport handling (the
// restart control) can tell the server's answer from a network failure.
async function operatorErrorBody(r, fallback) {
  let msg = typeof fallback === 'function' ? fallback(r) : fallback;
  try { msg = (await r.json()).error || msg; } catch (e) {}
  const err = new Error(msg);
  err.operatorBody = true;
  // The status rides along: a 404 on a stored rule means the rule was removed
  // under the edit, which the console answers with save-as-new rather than a
  // repeated failure.
  err.status = r.status;
  throw err;
}

// operatorFailureText is the one refusal-wording owner: the server's own
// answer when the body carried it, otherwise the caller's action context
// prepended to the reason, so the operator learns what was not changed as
// well as why. A reason that already is the action context (a malformed
// report throws the caller's own fail text) is said once, never doubled.
function operatorFailureText(err, fail) {
  const message = String((err && err.message) || fail);
  if (err && err.operatorBody) return message;
  return message === fail ? message : fail + ' - ' + message;
}

// operatorJsonBody is the fetch-and-parse owner for operator JSON calls
// that must read the failure body: it resolves the parsed document only
// for a 2xx response and otherwise rejects through operatorErrorBody
// (the server's error field, or the caller's fallback). A malformed 2xx
// body resolves to {} so the caller's shape checks reject it with their
// designed message instead of a parser's.
async function operatorJsonBody(url, options = {}, fallback = '') {
  const r = await operatorFetch(url, options);
  if (!r.ok) return operatorErrorBody(r, fallback);
  return r.json().catch(() => ({}));
}

// JSON_HEADERS is the one JSON content-type header pair for operator JSON
// POSTs. operatorFetch copies options.headers per call, so one shared
// object instance cannot be mutated by a caller.
const JSON_HEADERS = { 'Content-Type': 'application/json' };

// brandLogoSVG clones the header's brand mark for a second surface (the
// operator sign-in dialog): the mark's geometry stays authored once, in
// index.html. The clone's gradient gets a fresh id - two identical ids in
// one document would be invalid, and the trace stroke must reference the
// clone's own defs.
function brandLogoSVG(gradientId) {
  const svg = document.querySelector('header .brand-logo svg');
  if (!svg) return '';
  const clone = svg.cloneNode(true);
  const grad = clone.querySelector('linearGradient');
  if (grad && grad.id) {
    const old = grad.id;
    grad.id = gradientId;
    clone.querySelectorAll(`[stroke="url(#${old})"]`).forEach(el => el.setAttribute('stroke', `url(#${gradientId})`));
  }
  return clone.outerHTML;
}

// Single-flight credential prompt: concurrent gated calls share one dialog
// and one resolution. Resolves '' on cancel or dismiss. A prompt after a
// rejected attempt says so instead of repeating the intro line.
// OPERATOR_DIALOG_NOTE is the one intro sentence, spelled identically in the
// built dialog and the reset branch that restores it.
const OPERATOR_DIALOG_NOTE = 'This dashboard is protected. Enter the MILLIVOLT_OPERATOR_TOKEN value. It stays in this browser tab for the session.';
function askOperatorToken() {
  if (operatorPrompt) return operatorPrompt;
  operatorPrompt = new Promise(resolve => {
    let dialog = $('operator-dialog');
    if (!dialog) {
      dialog = buildModalDialog('operator-dialog', 'operator-dialog', 'operator-dialog-title', `<div class="operator-dialog-panel"><div class="operator-dialog-brand"><div class="brand-logo" aria-hidden="true">${brandLogoSVG('mv-login')}</div><h3 id="operator-dialog-title">millivolt</h3></div><p class="operator-dialog-note" id="operator-dialog-note">${OPERATOR_DIALOG_NOTE}</p><form id="operator-dialog-form"><input id="operator-dialog-input" type="password" autocomplete="current-password" spellcheck="false" aria-label="Operator token" aria-describedby="operator-dialog-note" placeholder="operator token"><div class="operator-dialog-actions"><button class="btn" type="button" data-operator-auth="cancel">Cancel</button><button class="btn btn-accent" type="submit">Sign in</button></div></form></div>`);
      wireDialogDismiss(dialog, () => operatorDismiss(''));
    }
    const input = $('operator-dialog-input');
    const note = dialog.querySelector('.operator-dialog-note');
    if (operatorRejected) {
      operatorRejected = false;
      // Same lead sentence as the server login page's rejection notice. The
      // note is the field's description, so the reason is read with the field
      // instead of only repainting above it.
      note.textContent = 'That token was rejected. Enter the current MILLIVOLT_OPERATOR_TOKEN value and try again.';
      note.setAttribute('data-err', '');
      // An alert while the field holds focus; the neutral sentence is a static
      // hint, so the role goes away with the reason.
      note.setAttribute('role', 'alert');
      input.setAttribute('aria-invalid', 'true');
    } else {
      note.textContent = OPERATOR_DIALOG_NOTE;
      note.removeAttribute('data-err');
      note.removeAttribute('role');
      input.removeAttribute('aria-invalid');
    }
    // The dialog owns its promise. If anything else closes it (another modal
    // opening calls closeModal directly and resolves nothing), resolve '' -
    // a pending prompt nobody owns would deadlock every future prompt.
    let settled = false;
    const observer = new MutationObserver(() => { if (dialog.hidden) finish(''); });
    const finish = value => {
      if (settled) return;
      settled = true;
      observer.disconnect();
      input.value = '';
      closeModal(dialog);
      resolve(value);
    };
    observer.observe(dialog, { attributes: true, attributeFilter: ['hidden'] });
    operatorDismiss = finish;
    dialog.querySelector('[data-operator-auth="cancel"]').onclick = () => finish('');
    $('operator-dialog-form').onsubmit = e => {
      e.preventDefault();
      // Raw here: storeOperatorCredential owns the one trim, so a pasted
      // token with edge whitespace still stores the exact bearer value.
      finish(input.value);
    };
    closeHeaderMenus();
    closeNavMenu();
    closeDimMenu();
    openModal(dialog);
    input.focus();
  }).finally(() => { operatorPrompt = null; });
  // The creating caller must await the same promise it opened: without this
  // return it resumed immediately with undefined and abandoned its 401 - the
  // answered dialog stored nothing and retried nothing, and the next gated
  // call asked all over again (the double sign-in after an idle period).
  return operatorPrompt;
}

// All operator mutations share confirmation, busy and issue-order gates.
const operatorState = {
  pause: { revision: 0, busy: false, valid: st => st?.ok === true && Array.isArray(st.holds), apply: applyPauseState },
  debug: { revision: 0, busy: false, valid: st => st?.ok === true && Array.isArray(st.sessions), apply: applyDebugState },
  throttle: { revision: 0, busy: false, valid: st => st?.ok === true && Array.isArray(st.throttles), apply: applyThrottleState },
  // The plugins gate validates the management status document (GET /admin/plugins
  // and the bootstrap Plugins section). apply delegates to plugins.js, which
  // loads after this module; the arrow resolves it at call time. Mutation
  // reports are not status documents, so they fail this shape check and their
  // receipt is rendered by the mutation callback instead. Kept on one line like
  // its siblings so the registry mirror reads only the kind key.
  plugins: { revision: 0, busy: false, valid: st => !!st && !!st.status && typeof st.status.enabled === 'boolean' && Array.isArray(st.status.modules), apply: (st, revision) => applyPluginState(st, revision) },
};
// OPERATOR_ACTIONS is the one [data-operator] registry. The shell's storm and
// quota actions are authored here; a surface module registers its own through
// registerOperatorAction so every operator mutation shares this single delegated
// click path and, via mutateOperator, the same busy/revision/confirmation gates.
// A handler receives the control's data-value and the control itself.
const OPERATOR_ACTIONS = {
  'storm-open': openStormDetails,
  'storm-close': closeStormDetails,
  'quota-resume': resumeQuotaProvider,
};
function registerOperatorAction(name, handler) { OPERATOR_ACTIONS[name] = handler; }
document.addEventListener('click', e => {
  const button = e.target.closest('[data-operator]');
  if (!button || button.disabled) return;
  const action = OPERATOR_ACTIONS[button.dataset.operator];
  if (action) { e.stopPropagation(); action(button.dataset.value, button); }
});
function captureOperatorRevisions() {
  return Object.fromEntries(Object.entries(operatorState).map(([key, st]) => [key, st.revision]));
}
function acceptOperator(kind, st, revision) {
  const gate = operatorState[kind];
  const accepted = !gate.busy && revision === gate.revision && gate.valid(st);
  // Every operator document carries the server instant its deadlines are
  // measured against, and this is the one gate the bootstrap and every poll
  // pass through. Anchoring here means no surface can read a server-owned
  // deadline with the workstation clock.
  if (accepted) anchorOperatorClock(st?.server_ms);
  return accepted;
}
// operatorError is the one rejected-write surface. The console names the
// rejection in the pane the operator is working in; when it is not loaded (a
// partial harness), the toast is the fallback.
function operatorError(kind, message) {
  if (typeof ocOperatorError === 'function') { ocOperatorError(message); return; }
  toast(String(message || 'the change was rejected'), 'err');
}
// operatorClearError drops the previous rejection before a new write starts,
// so a stale banner cannot outlive the condition that produced it.
function operatorClearError() {
  if (typeof ocOperatorErrorClear === 'function') ocOperatorErrorClear();
}
// resyncOperatorSurfaces is the shared apply-state epilogue: repaint the
// console when it is mounted, then schedule a live repaint when a snapshot
// exists. The console owns focus-preserving rerenders, so a display-only
// poll needs no separate path.
function resyncOperatorSurfaces(kind) {
  if (typeof operatorConsoleSync === 'function') operatorConsoleSync(kind);
  if (lastData) scheduleRenderLive();
}
// operatorNoun is the console's own word for a kind. The wire route is
// throttle/pause/debug; the operator reads limit/hold/capture and never sees
// the route name anywhere else, so a failure must not answer in it.
const OPERATOR_NOUNS = { throttle: 'limit', pause: 'hold', debug: 'capture', plugins: 'plugin' };
function operatorNoun(kind) { return OPERATOR_NOUNS[kind] || kind; }

// mutateOperator is the one operator-write path: every mutation shares the
// busy gate (a second click while one is in flight is refused), the issue-order
// revision gate, the confirmed-document apply and the rejection surface. The
// optional request overrides let a surface whose route, method, payload or
// response shape differs from the default '/admin/<kind>' JSON POST (the plugin
// management plane: multipart install, GET update check, per-action reports)
// ride the same gates instead of opening a parallel write path.
async function mutateOperator(kind, body, after, request = {}) {
  const gate = operatorState[kind];
  const noun = operatorNoun(kind);
  // A second action while the first is in flight is a real double click, not
  // a command. Answering it with silence made the click look ignored. The
  // refusal goes to the caller's own surface when it owns one (the plugin
  // pane's receipt), so a surface with a live region never opens a second.
  if (gate.busy) {
    const message = 'the ' + noun + ' change is still in flight';
    if (typeof request.onError === 'function') request.onError(message);
    else operatorError(kind, message);
    return false;
  }
  gate.busy = true;
  ++gate.revision;
  operatorClearError();
  if (typeof operatorConsoleSync === 'function') operatorConsoleSync(kind);
  let confirmed;
  const fail = request.fail || 'could not change the ' + noun;
  const accepts = request.valid || gate.valid;
  try {
    const st = await operatorJsonBody(request.route || '/admin/' + kind, {
      method: request.method || 'POST',
      headers: request.headers || JSON_HEADERS,
      body: request.body !== undefined ? request.body : JSON.stringify(body),
    }, fail);
    if (!accepts(st)) throw new Error(st?.error || fail);
    confirmed = st;
  } catch (err) {
    // A transport failure surfaces the browser's own "Failed to fetch"; the
    // server's answer carries the operatorBody marker. operatorFailureText
    // owns the wording; a surface with its own live region (the plugin pane)
    // takes the refusal through onError instead of the shared banner, so the
    // rejection replaces the previous receipt rather than opening a second.
    const message = operatorFailureText(err, fail);
    if (typeof request.onError === 'function') request.onError(message, err.status);
    else operatorError(kind, message);
    if (err.status === 404 && typeof ocMarkRuleGone === 'function') ocMarkRuleGone(kind);
  } finally {
    gate.busy = false;
    ++gate.revision;
    if (confirmed) {
      // The gate's revision was advanced above and again before this call, so
      // the defaulted revision is the one acceptOperator expects.
      gate.apply(confirmed);
      // The confirmed document is the server's own answer for this write. A
      // callback that needs the identity the write created reads it from
      // here (the capture route returns created_id) instead of inferring it
      // from a before/after list difference, which picks the wrong object
      // when someone else creates one at the same time.
      if (after) after(confirmed);
      if (confirmed.warning) {
        // Persistence warnings are non-fatal: the runtime state is confirmed,
        // so the console names the warning in place and stays exactly where
        // the operator left it.
        operatorError(kind, confirmed.warning);
      }
    }
    if (typeof operatorConsoleSync === 'function') operatorConsoleSync(kind);
    refreshFooterState();
  }
  // Confirmed means the server's own snapshot arrived and passed the gate.
  // Callers that must know (the undo path above all) read this instead of
  // assuming success: the rejection above is shown in the banner and never
  // thrown, so a caller that ignored the result reported a change that was
  // refused. Returning a value is additive - every direct caller still just
  // fires and lets the banner speak.
  return !!confirmed;
}

let _pauseStateSig = '';
let _throttleStateSig = '';
let _debugStateSig = '';
// Each accepted snapshot is deduped by its full document signature, so an
// unchanged poll does no paint work. The console repaints the open pane and
// preserves focus itself when the signature does change.
function applyPauseState(st, revision = operatorState.pause.revision) {
  if (!acceptOperator('pause', st, revision)) return;
  const sig = JSON.stringify(st);
  if (sig === _pauseStateSig) return;
  _pauseStateSig = sig;
  pauseState = {
    clients: Array.isArray(st.clients) ? st.clients : [],
    providers: Array.isArray(st.providers) ? st.providers : [],
    holds: Array.isArray(st.holds) ? st.holds : [],
    [KNOWN_CLIENTS_KEY]: Array.isArray(st[KNOWN_CLIENTS_KEY]) ? st[KNOWN_CLIENTS_KEY] : [],
    [KNOWN_PROVIDERS_KEY]: Array.isArray(st[KNOWN_PROVIDERS_KEY]) ? st[KNOWN_PROVIDERS_KEY] : [],
    until: st.until || null,
    queued: typeof st.queued === 'number' ? st.queued : 0,
    storm_waiters: typeof st.storm_waiters === 'number' ? st.storm_waiters : 0,
    default_max_queued: typeof st.default_max_queued === 'number' ? st.default_max_queued : 0,
    // A durable hold document existed but could not be read, so holds saved
    // before this restart are not in force. It stays on the state rather than
    // becoming a toast: the fact holds until the operator acts.
    restore_degraded: st.restore_degraded === true,
  };
  refreshFooterState();
  resyncOperatorSurfaces('pause');
}

function applyThrottleState(st, revision = operatorState.throttle.revision) {
  if (!acceptOperator('throttle', st, revision)) return;
  const sig = JSON.stringify(st);
  if (sig === _throttleStateSig) return;
  _throttleStateSig = sig;
  throttleState = {
    throttles: Array.isArray(st.throttles) ? st.throttles : [],
    [KNOWN_PROVIDERS_KEY]: Array.isArray(st[KNOWN_PROVIDERS_KEY]) ? st[KNOWN_PROVIDERS_KEY] : [],
    [KNOWN_CLIENTS_KEY]: Array.isArray(st[KNOWN_CLIENTS_KEY]) ? st[KNOWN_CLIENTS_KEY] : [],
    [KNOWN_MODELS_KEY]: Array.isArray(st[KNOWN_MODELS_KEY]) ? st[KNOWN_MODELS_KEY] : [],
    active: !!st.active,
    // The cap document's half of the same degraded restore.
    restore_degraded: st.restore_degraded === true,
  };
  // The footer names both degraded documents, so it repaints from either
  // snapshot. The cap arm used to skip this, so a throttle-only change left the
  // footer showing the previous state until some unrelated live render ran.
  refreshFooterState();
  resyncOperatorSurfaces('throttle');
}
