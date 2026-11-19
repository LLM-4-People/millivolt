// Dashboard view switcher: the operator-controlled tab strip inside <main>,
// its tablist/tab/tabpanel ARIA, roving arrow-key navigation, persistence and
// hash integration. The view vocabulary is DASH_VIEWS (core.js); the hash
// view/<id> marker is parsed by explorer.js as view state, never a filter, so
// switching views never disturbs the explorer scope. Only an operator tab press
// or a routed hash changes the view - a guest descriptor never can. Loaded after
// explorer.js (the hash owners) and before live.js (which calls syncDashView
// from its navigation callback and bootstraps the plugin status document).

// DASH_VIEW_STORAGE_KEY is the one persistence path for the operator's view
// choice. It seeds a fresh root load (empty hash); a hash that already carries
// scope or a view marker is authoritative and is never overridden by storage.
const DASH_VIEW_STORAGE_KEY = 'dash.view';
let currentDashView = DASH_VIEWS[0];

// applyDashView is the one writer of the strip and panel state: aria-selected
// and the roving tabindex on the tabs, hidden on the panels, and the persisted
// choice. It is idempotent so the tab press, the navigation callback and the
// boot seed can all call it without fighting.
function applyDashView(view) {
  if (!DASH_VIEWS.includes(view)) view = DASH_VIEWS[0];
  currentDashView = view;
  for (const v of DASH_VIEWS) {
    const on = v === view;
    const tab = $('view-tab-' + v);
    if (tab) {
      tab.setAttribute('aria-selected', String(on));
      tab.tabIndex = on ? 0 : -1;
      tab.classList.toggle('active', on);
    }
    const panel = $('view-' + v);
    if (panel) panel.hidden = !on;
  }
  storage.set(DASH_VIEW_STORAGE_KEY, view);
}

// setDashView is the operator's tab press: apply immediately, then write the
// hash so the URL carries the view for deep links and back/forward. The
// navigation callback re-applies the same view idempotently.
function setDashView(view) {
  if (!DASH_VIEWS.includes(view) || view === currentDashView) return;
  applyDashView(view);
  const st = explorerState();
  navigateTo(buildExplorerHash(st.filters, st.activeDim, view));
}

// syncDashView is the navigation callback's view half: the routed hash is the
// truth, so a present marker selects its view and an absent one is the default.
// live.js calls it from onNavigate beside the explorer scope handling.
function syncDashView() {
  applyDashView(explorerState().view || DASH_VIEWS[0]);
}

// bootDashView resolves the first paint. A hash with a view marker or any scope
// is authoritative (a scoped deep link without a marker is the default view).
// Only a truly empty hash is a fresh root load, which the persisted choice
// seeds - writing the marker so the URL and history reflect the restored view.
function bootDashView() {
  const st = explorerState();
  if (st.view) { applyDashView(st.view); return; }
  if ((location.hash || '').replace(/^#\/?/, '')) { applyDashView(DASH_VIEWS[0]); return; }
  const saved = storage.get(DASH_VIEW_STORAGE_KEY);
  const view = DASH_VIEWS.includes(saved) ? saved : DASH_VIEWS[0];
  applyDashView(view);
  if (view !== DASH_VIEWS[0]) navigateTo(buildExplorerHash(st.filters, st.activeDim, view));
}

// The strip is a real tablist: a click selects, and arrows/Home/End move
// selection and focus together (the operator console rail's pattern). Modified
// keys stay with the browser so Alt+Left/Right remains Back/Forward.
const viewTabs = $('view-tabs');
if (viewTabs) {
  viewTabs.addEventListener('click', e => {
    const tab = e.target.closest('.view-tab');
    if (tab) setDashView(tab.dataset.view);
  });
  viewTabs.addEventListener('keydown', e => {
    if (keyModified(e)) return;
    const step = { ArrowLeft: -1, ArrowRight: 1, ArrowUp: -1, ArrowDown: 1 };
    const jump = e.key === 'Home' || e.key === 'End';
    if (!jump && !(e.key in step)) return;
    const tab = e.target.closest('.view-tab');
    if (!tab) return;
    const tabs = [...viewTabs.querySelectorAll('.view-tab')];
    const at = tabs.indexOf(tab);
    if (at < 0) return;
    e.preventDefault();
    const next = jump ? tabs[e.key === 'Home' ? 0 : tabs.length - 1]
      : tabs[(at + step[e.key] + tabs.length) % tabs.length];
    setDashView(next.dataset.view);
    next.focus();
  });
}
bootDashView();