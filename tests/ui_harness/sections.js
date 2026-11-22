// Ordered section registry. The runner executes these module functions in
// array order, which is the suite's only ordering authority: the same
// contract index.html has for the dashboard's classic scripts.
module.exports = [
  require('./sections/render_live'),
  require('./sections/selection_drawer'),
  require('./sections/logs_menu'),
  require('./sections/model_canon'),
  // The foundation section asserts a document with no built .mn-menu panels:
  // the chart-head choiceMenus (chart_render and later sections) build their
  // panels lazily on first open, so this section runs before them.
  require('./sections/menu_foundation'),
  require('./sections/menus_scroll'),
  require('./sections/archive_pages'),
  require('./sections/archive_scale'),
  require('./sections/chart_buckets'),
  require('./sections/chart_render'),
  require('./sections/chart_e2e'),
  require('./sections/restart_providers'),
  require('./sections/mcp_category'),
  require('./sections/request_overrides'),
  require('./sections/subconversations'),
  require('./sections/settings_dirty'),
  require('./sections/chart_registry'),
  require('./sections/operator_menus'),
  require('./sections/settings_search'),
  require('./sections/live_invariants'),
  require('./sections/reload_paths'),
  require('./sections/restart_bootstrap'),
  require('./sections/purge_lifecycle'),
  require('./sections/delegated_actions'),
  require('./sections/operator_unlock'),
  require('./sections/w16_mirrors'),
  require('./sections/lazy_settings'),
  require('./sections/regressions_a'),
  require('./sections/regressions_b'),
  require('./sections/regressions_c'),
  require('./sections/drawer_redesign'),
  require('./sections/timeframe'),
  // Plugins view: isolated-page sections for the shell, descriptors, mutations,
  // busy-gate focus and the server-declared settings category.
  require('./sections/plugins_view'),
  require('./sections/plugins_staged'),
  require('./sections/plugins_descriptors'),
  require('./sections/plugins_mutations'),
  require('./sections/plugins_receipts'),
  require('./sections/plugins_focus'),
  require('./sections/plugins_settings'),
];
