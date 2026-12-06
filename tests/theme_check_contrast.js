// Composite contrast contracts and their declaration mutation proofs.

const fs = require('fs');
const path = require('path');

const { contrast, tint } = require('./theme_check_color');
const {
  cssBlock,
  cssDeclarations,
  cssProperties,
  cssRule,
  cssSource,
  cssTokenReference,
  mutateCSSRule,
} = require('./theme_check_css');
const {
  SELECTED_ENTITY_INK_SELECTORS,
  TEXT_INK,
  contrastContract,
  inkContractErrors,
} = require('./theme_check_palettes');

function contrastChecks(context, declaredContrast) {
  const { check, win, root, themes, modes, token, dashboardCSS, themeCSS, STATIC } = context;
  // Every theme/mode pair is exercised for the same text and status roles.
  const contrastFailures = [];
  const words = {
    bg: '--bg', panel: '--panel', panel2: '--panel2', rail: '--rail',
    text: '--text', muted: '--muted', accent: '--accent', accentHover: '--accent-hover',
    accent2: '--accent2', cyan: '--cyan', ok: '--ok', warn: '--warn', err: '--err',
    rl: '--rl', errText: '--err-text', warnText: '--warn-text', dangerHover: '--danger-hover',
    neutral: '--neutral',
  };
  const pair = (fg, bg, minimum = 4.5) => ({ fg, bg, minimum });
  const pairs = [
    pair('text', 'bg'), pair('text', 'panel'), pair('text', 'panel2'), pair('text', 'rail'),
    pair('muted', 'bg'), pair('muted', 'panel'), pair('muted', 'panel2'), pair('muted', 'rail'),
    pair('accent', 'panel'), pair('accent', 'panel2'), pair('accent', 'bg'), pair('accent', 'rail'),
    pair('accentHover', 'bg'), pair('accent2', 'panel'), pair('accent2', 'panel2'), pair('accent2', 'rail'),
    pair('cyan', 'panel'), pair('cyan', 'panel2'), pair('cyan', 'rail'),
    pair('bg', 'accent'), pair('bg', 'accentHover'),
    pair('ok', 'panel'), pair('ok', 'panel2'), pair('ok', 'rail'),
    pair('warn', 'panel'), pair('warn', 'panel2'),
    pair('err', 'panel'), pair('err', 'panel2'), pair('err', 'bg'),
    pair('rl', 'panel'), pair('rl', 'panel2'),
    pair('errText', 'panel2'), pair('warnText', 'panel2'),
    pair('bg', 'dangerHover'),
  ];
  const tintPairs = [
    ['accent', 15], ['accent2', 16], ['cyan', 16],
    ['ok', 16], ['warn', 16], ['err', 16], ['rl', 16],
  ];
  // A faded affordance multiplies its own ink by a per-rule opacity, and the
  // faintest surface/alpha pair decides readability. Each of these rules owns
  // its ink explicitly so the ink can be the composite-safe --muted-off instead
  // of an inherited --text or --muted that the fade pushes under AA. Parse both
  // declarations from the stylesheet: a site cannot keep a copy here. "fade"
  // names the rule that carries the opacity when the inked element only
  // inherits it from its row.
  const fadedSites = [
    {
      ink: ['.oc-field input:disabled', '.oc-pick input:disabled',
        '.oc-inline input:disabled', '.oc-select:disabled'],
    },
    { ink: ['.oc-check:has(input:disabled)'] },
    { ink: ['.st-rail-item.is-miss .rail-n'], fade: ['.st-rail-item.is-miss'] },
    {
      ink: ['.mr-row[data-mr-off="1"] .prov-arrow', '.mr-row[data-mr-off="1"] .mr-move button'],
      fade: ['.mr-row[data-mr-off="1"]'],
    },
    { ink: ['.btn:disabled', '.btn:disabled:hover'] },
    { ink: ['.mn-item[disabled]'] },
    { ink: ['.mn-chip:disabled'] },
    { ink: ['.mn-chip:disabled:hover'], fade: ['.mn-chip:disabled'] },
  ];
  const fadedSiteFailures = css => {
    const failures = [];
    for (const site of fadedSites) {
      const label = site.ink.join(', ');
      const ink = cssTokenReference(cssProperties(cssRule(css, site.ink)).get('color') || '');
      const opacity = parseFloat(
        cssProperties(cssRule(css, site.fade || site.ink)).get('opacity') || '');
      if (!ink) {
        failures.push(`${label} declares no ink; a faded rule must name --muted-off`);
        continue;
      }
      if (!Number.isFinite(opacity)) {
        failures.push(`${label} carries no opacity; the composite is unmeasured`);
        continue;
      }
      for (const theme of themes) {
        for (const mode of modes) {
          root.dataset.theme = theme;
          root.dataset.mode = mode;
          const value = token(win, '--' + ink);
          for (const surface of ['bg', 'panel', 'panel2', 'rail']) {
            const bg = token(win, '--' + surface);
            const ratio = contrast(tint(value, bg, opacity), bg);
            if (!Number.isFinite(ratio) || ratio < 4.5) {
              failures.push(`${theme}/${mode} --${ink} at ${opacity} on ${surface}: ${ratio.toFixed(2)} < 4.5`);
            }
          }
        }
      }
    }
    return failures;
  };
  const fadedFailures = fadedSiteFailures(dashboardCSS);
  check('every faded affordance keeps its ink readable at its own opacity',
    fadedFailures.length === 0);
  if (fadedFailures.length) console.log(fadedFailures.slice(0, 12).join('\n'));
  // Both mode blocks own the faded ink, because each is the fallback for an
  // unknown stored palette inside the other mode.
  const fadedInkOwners = modes.filter(mode =>
    !cssDeclarations(cssBlock(themeCSS, `[data-mode="${mode}"]`)).has('--muted-off'));
  check('both mode blocks own the faded-affordance ink', fadedInkOwners.length === 0);
  if (fadedInkOwners.length) console.log('missing --muted-off in mode ' + fadedInkOwners.join(', '));

  const entitiesSource = fs.readFileSync(path.join(STATIC, 'js/entities.js'), 'utf8');
  const entityEntries = [...entitiesSource.matchAll(
    /\b([a-z]+):\s*\{ label: '[^']+',\s*color: '(#[0-9A-Fa-f]{6})'/g)];
  const entityNames = entityEntries.map(match => match[1]);
  const entityColors = entityEntries.map(match => match[2]);
  const entityInk = cssTokenReference(declaredContrast.entityInk);
  check('the entity registry declares exactly ten unique colors',
    entityNames.join(',') === 'client,provider,model,conversation,key,status,time,tool,request,error' &&
    entityColors.length === 10 && new Set(entityColors).size === 10);
  const inkValue = (values, ink) => values[cssTokenReference(ink)] || '';
  const dangerTintFailures = (contract, surfaces = ['panel', 'panel2']) => {
    const failures = [];
    for (const theme of themes) {
      for (const mode of modes) {
        root.dataset.theme = theme;
        root.dataset.mode = mode;
        const err = token(win, '--err');
        const values = { err, text: token(win, '--text'), muted: token(win, '--muted') };
        // The danger button sits on .plug-module cards (panel2) as well as
        // console sheets (panel), so both rungs composite over both surfaces
        // (R2-C8).
        for (const surface of surfaces) {
          const bg = token(win, '--' + surface);
          for (const [label, alpha, ink] of [
            ['danger idle', contract.dangerIdleTint, contract.dangerIdleInk],
            ['danger hover', contract.dangerHoverTint, contract.dangerHoverInk],
          ]) {
            const fg = inkValue(values, ink);
            const ratio = contrast(fg, tint(err, bg, alpha / 100));
            if (!fg || ratio < 4.5) {
              failures.push(`${theme}/${mode} ${ink || 'none'} on ${alpha}% err over ${surface} (${label}): ${ratio.toFixed(2)} < 4.5`);
            }
          }
        }
      }
    }
    return failures;
  };
  const retryTintFailures = contract => {
    const failures = [];
    for (const theme of themes) {
      for (const mode of modes) {
        root.dataset.theme = theme;
        root.dataset.mode = mode;
        const values = {
          warn: token(win, '--warn'), panel: token(win, '--panel'),
          muted: token(win, '--muted'), text: token(win, '--text'),
        };
        const idle = contrast(inkValue(values, contract.retryIdleInk),
          tint(values.warn, values.panel, contract.retryIdleTint / 100));
        const hover = contrast(inkValue(values, contract.retryHoverInk),
          tint(values.warn, values.panel, contract.retryHoverTint / 100));
        if (!Number.isFinite(idle) || !Number.isFinite(hover) || idle < 4.5 || hover < 4.5) {
          failures.push(`${theme}/${mode} retry sub-row idle ${idle.toFixed(2)}/hover ${hover.toFixed(2)} < 4.5`);
        }
      }
    }
    return failures;
  };
  const cursorTintFailures = contract => {
    const failures = [];
    for (const theme of themes) {
      for (const mode of modes) {
        root.dataset.theme = theme;
        root.dataset.mode = mode;
        const ink = inkValue({ muted: token(win, '--muted'), bg: token(win, '--bg'),
          panel: token(win, '--panel'), text: token(win, '--text') }, contract.cursorInk);
        const ratio = contrast(ink, token(win, '--panel'));
        if (!Number.isFinite(ratio) || ratio < 3) {
          failures.push(`${theme}/${mode} ${contract.cursorInk || 'none'} on panel: ${ratio.toFixed(2)} < 3`);
        }
      }
    }
    return failures;
  };
  const entityTintFailures = contract => {
    const failures = [];
    const mutedFailures = [];
    for (const theme of themes) {
      for (const mode of modes) {
        root.dataset.theme = theme;
        root.dataset.mode = mode;
        const values = {
          panel2: token(win, '--panel2'), muted: token(win, '--muted'),
          text: token(win, '--text'),
        };
        for (const color of entityColors) {
          const background = tint(color, values.panel2, contract.entityTint / 100);
          const ratio = contrast(inkValue(values, contract.entityInk), background);
          if (!Number.isFinite(ratio) || ratio < 4.5) {
            failures.push(`${theme}/${mode} ${contract.entityInk || 'none'} on ${color} ${contract.entityTint}% tint: ${ratio.toFixed(2)} < 4.5`);
          }
          const muted = contrast(values.muted, background);
          if (muted < 4.5) mutedFailures.push(`${theme}/${mode} muted on ${color}`);
        }
      }
    }
    return { failures, mutedFailures };
  };
  const selectedCompositeFailures = contract => {
    const failures = [];
    for (const theme of themes) {
      for (const mode of modes) {
        root.dataset.theme = theme;
        root.dataset.mode = mode;
        const values = {
          accent: token(win, '--accent'), panel: token(win, '--panel'),
          muted: token(win, '--muted'), text: token(win, '--text'),
        };
        const background = tint(values[contract.selectedRole], values.panel,
          contract.selectedTint / 100);
        for (const [label, ink] of [
          ['row', contract.selectedInk],
          ['hint', contract.selectedHintInk],
        ]) {
          const ratio = contrast(inkValue(values, ink), background);
          if (!Number.isFinite(ratio) || ratio < 4.5) {
            failures.push(`${theme}/${mode} selected ${label} ${ink || 'none'}: ${ratio.toFixed(2)} < 4.5`);
          }
        }
      }
    }
    return failures;
  };
  const cancelCompositeFailures = contract => {
    const failures = [];
    for (const theme of themes) {
      for (const mode of modes) {
        root.dataset.theme = theme;
        root.dataset.mode = mode;
        const values = {
          neutral: token(win, '--neutral'), panel: token(win, '--panel'),
          panel2: token(win, '--panel2'), text: token(win, '--text'),
          muted: token(win, '--muted'),
        };
        for (const surface of ['panel', 'panel2']) {
          const ratio = contrast(inkValue(values, contract.cancelInk),
            tint(values.neutral, values[surface], contract.cancelTint / 100));
          if (!Number.isFinite(ratio) || ratio < 4.5) {
            failures.push(`${theme}/${mode} ${contract.cancelInk || 'none'} on ${contract.cancelTint}% neutral over ${surface}: ${ratio.toFixed(2)} < 4.5`);
          }
        }
      }
    }
    return failures;
  };
  // The nested err pill composites its own 13% err tint over the retry row,
  // which itself sits on the 4%/10% warn tint. The idle ink is --err; the
  // hovered row needs --err-text, proven per palette and surface.
  const nestedRetryPillFailures = contract => {
    const failures = [];
    for (const theme of themes) {
      for (const mode of modes) {
        root.dataset.theme = theme;
        root.dataset.mode = mode;
        const values = {
          err: token(win, '--err'), 'err-text': token(win, '--err-text'),
          warn: token(win, '--warn'), panel: token(win, '--panel'),
        };
        for (const [label, rowTint, ink] of [
          ['idle', contract.retryIdleTint, 'var(--err)'],
          ['hover', contract.retryHoverTint, contract.retryPillHoverInk],
        ]) {
          const row = tint(values.warn, values.panel, rowTint / 100);
          const pill = tint(values.err, row, contract.retryPillTint / 100);
          const ratio = contrast(inkValue(values, ink), pill);
          if (!Number.isFinite(ratio) || ratio < 4.5) {
            failures.push(`${theme}/${mode} ${ink || 'none'} on ${contract.retryPillTint}% err over ${rowTint}% warn (${label}): ${ratio.toFixed(2)} < 4.5`);
          }
        }
      }
    }
    return failures;
  };
  for (const theme of themes) {
    for (const mode of modes) {
      root.dataset.theme = theme;
      root.dataset.mode = mode;
      const values = {};
      for (const [name, css] of Object.entries(words)) values[name] = token(win, css);
      for (const { fg, bg, minimum } of pairs) {
        const ratio = contrast(values[fg], values[bg]);
        if (ratio < minimum) {
          contrastFailures.push(`${theme}/${mode} ${fg} on ${bg}: ${ratio.toFixed(2)} < ${minimum}`);
        }
      }
      for (const [fg, alpha] of tintPairs) {
        const ratio = contrast(values[fg], tint(values[fg], values.panel2, alpha / 100));
        if (ratio < 4.5) {
          contrastFailures.push(`${theme}/${mode} ${fg} on ${alpha}% tint: ${ratio.toFixed(2)} < 4.5`);
        }
      }
    }
  }
  const dangerFailures = dangerTintFailures(declaredContrast);
  const retryFailures = retryTintFailures(declaredContrast);
  const cursorFailures = cursorTintFailures(declaredContrast);
  const entityResult = entityTintFailures(declaredContrast);
  const selectedFailures = selectedCompositeFailures(declaredContrast);
  const cancelFailures = cancelCompositeFailures(declaredContrast);
  const nestedRetryFailures = nestedRetryPillFailures(declaredContrast);
  check('every theme and surface clears the contrast floor', contrastFailures.length === 0);
  if (contrastFailures.length) console.log(contrastFailures.join('\n'));
  check('the chart cursor keeps a 3:1 boundary on the panel',
    cursorFailures.length === 0);
  if (cursorFailures.length) console.log(cursorFailures.join('\n'));
  check('danger idle and hover keep their parsed error ink readable on panel and panel2',
    dangerFailures.length === 0);
  if (dangerFailures.length) console.log(dangerFailures.join('\n'));
  check('retry sub-row idle and hover ink clear the contrast floor',
    retryFailures.length === 0);
  if (retryFailures.length) console.log(retryFailures.join('\n'));
  check('the registry entity tint keeps selected-card ink readable',
    entityColors.length === 10 && entityResult.failures.length === 0);
  if (entityResult.failures.length) console.log(entityResult.failures.join('\n'));
  if (entityResult.mutedFailures.length) {
    console.log('selected-card muted ink (overridden to --text): ' +
      entityResult.mutedFailures.length + ' tint combinations below 4.5');
  }
  check('selected palette and cancelled pill tint composites keep their parsed ink readable',
    selectedFailures.length === 0 && cancelFailures.length === 0);
  if (selectedFailures.length || cancelFailures.length) {
    console.log(selectedFailures.concat(cancelFailures).join('\n'));
  }
  check('the nested retry pill keeps its ink readable over the warn row',
    nestedRetryFailures.length === 0);
  if (nestedRetryFailures.length) console.log(nestedRetryFailures.join('\n'));

  // Mutation proof: the parsed declarations, not copied constants, must feed
  // the checks above. A temporary in-memory edit to each guarded declaration
  // must fail the check that owns it. The danger rungs may carry a literal
  // percentage or a shared tint token, so the mutation replaces either form.
  const dangerTintMutation = (selector, percent) => contrastContract(mutateCSSRule(dashboardCSS,
    [selector],
    body => body.replace(/(var\(--err\)\s+)(?:[0-9.]+%|var\(--[a-z0-9-]+\))/, (_, prefix) => prefix + percent)));
  const raisedDangerTint = dangerTintMutation('.btn-danger:hover', '28%');
  check('raising the danger hover tint to 28% fails the contrast guard',
    raisedDangerTint.dangerHoverTint === 28 && dangerTintFailures(raisedDangerTint).length > 0);
  // Surface-removal proof: the panel2 arm is load-bearing. The pre-fix 20%
  // hover clears panel everywhere but fails five Black palettes on panel2,
  // so a gate that dropped panel2 from its loop would pass this contract.
  const hover20 = dangerTintMutation('.btn-danger:hover', '20%');
  check('the danger gate composites over panel2, not only panel',
    hover20.dangerHoverTint === 20 &&
    dangerTintFailures(hover20).length > 0 &&
    dangerTintFailures(hover20, ['panel']).length === 0);
  const duplicateDanger = cssSource(dashboardCSS) +
    '\n.btn-danger:hover { background: color-mix(in srgb, var(--err) 28%, transparent); color: var(--err); }\n';
  const duplicateDangerContract = contrastContract(duplicateDanger);
  check('a later duplicate danger hover rule owns the cascade contract',
    duplicateDangerContract.dangerHoverTint === 28 &&
    dangerTintFailures(duplicateDangerContract).length > 0);
  const duplicateRetryPill = cssSource(dashboardCSS) +
    '\ntr.retry-sub:hover td .pill.err { color: var(--err); }\n';
  const duplicateRetryPillContract = contrastContract(duplicateRetryPill);
  check('a later duplicate nested retry pill rule owns the cascade contract',
    duplicateRetryPillContract.retryPillHoverInk === 'var(--err)' &&
    nestedRetryPillFailures(duplicateRetryPillContract).length > 0);
  const duplicateSelectedInk = cssSource(dashboardCSS) +
    '\n.theme-opt[aria-checked="true"] { color: transparent; }\n';
  const duplicateSelectedInkContract = contrastContract(duplicateSelectedInk);
  check('a later duplicate selected palette ink rule owns the cascade contract',
    duplicateSelectedInkContract.selectedInk === 'transparent' &&
    selectedCompositeFailures(duplicateSelectedInkContract).length > 0);
  const duplicateSelectedHint = cssSource(dashboardCSS) +
    '\n.theme-opt[aria-checked="true"] .theme-hint { color: transparent; }\n';
  const duplicateSelectedHintContract = contrastContract(duplicateSelectedHint);
  check('a later duplicate selected palette hint rule owns the cascade contract',
    duplicateSelectedHintContract.selectedHintInk === 'transparent' &&
    selectedCompositeFailures(duplicateSelectedHintContract).length > 0);
  const raisedRetryTint = contrastContract(mutateCSSRule(dashboardCSS,
    ['tr.retry-sub td'],
    body => body.replace(/(var\(--warn\)\s+)[0-9.]+%/, (_, prefix) => prefix + '100%')));
  check('raising the retry idle tint to 100% fails the contrast guard',
    raisedRetryTint.retryIdleTint === 100 && retryTintFailures(raisedRetryTint).length > 0);
  const mutedCursor = contrastContract(mutateCSSRule(dashboardCSS,
    ['.uplot .u-over > .u-cursor-x'],
    body => body.replace('var(--muted)', 'var(--bg)')));
  check('moving the cursor border to the page background fails the 3:1 guard',
    mutedCursor.cursorInk === 'var(--bg)' && cursorTintFailures(mutedCursor).length > 0);
  const raisedSelectedTint = contrastContract(mutateCSSRule(dashboardCSS,
    [':root'],
    body => body.replace(/--selected-tint:\s*[0-9.]+%/, '--selected-tint: 100%')));
  check('raising the selected palette tint to 100% fails the composite guard',
    raisedSelectedTint.selectedTint === 100 && selectedCompositeFailures(raisedSelectedTint).length > 0);
  const raisedCancelTint = contrastContract(mutateCSSRule(dashboardCSS,
    ['.pill.cancel'],
    body => body.replace('var(--pill-tint)', '80%')));
  check('raising the cancelled pill tint to 80% fails the composite guard',
    raisedCancelTint.cancelTint === 80 && cancelCompositeFailures(raisedCancelTint).length > 0);
  const raisedRetryPillTint = contrastContract(mutateCSSRule(dashboardCSS,
    ['.pill.err'],
    body => body.replace('var(--pill-tint)', '80%')));
  check('raising the nested retry pill tint to 80% fails the composite guard',
    raisedRetryPillTint.retryPillTint === 80 &&
    nestedRetryPillFailures(raisedRetryPillTint).length > 0);
  const mutedRetryPillInk = contrastContract(mutateCSSRule(dashboardCSS,
    ['tr.retry-sub:hover td .pill.err'],
    body => body.replace('var(--err-text)', 'var(--err)')));
  check('muting the nested retry pill hover ink fails the ink contract',
    inkContractErrors(mutedRetryPillInk).length > 0 &&
    nestedRetryPillFailures(mutedRetryPillInk).length > 0);
  root.dataset.theme = 'instrument';
  root.dataset.mode = 'black';

  const mutedEntityInk = contrastContract(mutateCSSRule(dashboardCSS,
    SELECTED_ENTITY_INK_SELECTORS,
    body => body.replace(/color:\s*var\(--text\)/, 'color: var(--muted)')));
  check('muting the selected entity ink fails the ink contract',
    inkContractErrors(mutedEntityInk).length > 0);

  const mutedCancelInk = contrastContract(mutateCSSRule(dashboardCSS,
    ['.pill.cancel'],
    body => body.replace(/color:\s*var\(--text\)/, 'color: var(--muted)')));
  check('muting the cancelled pill ink fails the ink contract',
    inkContractErrors(mutedCancelInk).length > 0);

  // Mutation proof for the faded-affordance guard: the parsed alpha and ink of a
  // site must feed it, not a copied pair.
  const dimmedDisabledFade = mutateCSSRule(dashboardCSS,
    ['.btn:disabled', '.btn:disabled:hover'],
    body => body.replace(/opacity:\s*[0-9.]+;/, 'opacity: .35;'));
  check('lowering a disabled fade to .35 fails the faded-affordance guard',
    fadedSiteFailures(dimmedDisabledFade).length > 0);
  const mutedDisabledInk = mutateCSSRule(dashboardCSS,
    ['.btn:disabled', '.btn:disabled:hover'],
    body => body.replace('var(--muted-off)', 'var(--muted)'));
  check('fading --muted instead of the composite-safe ink fails the faded-affordance guard',
    fadedSiteFailures(mutedDisabledInk).length > 0);
  const strippedOffRowInk = mutateCSSRule(dashboardCSS,
    ['.mr-row[data-mr-off="1"] .prov-arrow', '.mr-row[data-mr-off="1"] .mr-move button'],
    body => body.replace(/color:\s*var\(--muted-off\);/, ''));
  check('a faded rule without its own ink fails the faded-affordance guard',
    fadedSiteFailures(strippedOffRowInk).length > 0);
}

module.exports = { contrastChecks };
