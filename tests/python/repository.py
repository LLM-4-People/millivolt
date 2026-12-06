#!/usr/bin/env python3
"""Deterministic offline regressions for the small publication checker."""

import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import time
import unittest
from unittest.mock import patch

from .. import repository_check as check
from ..support import (ARTIFACT_GZIP_OWNER, PALETTE_OWNER, RETIRED_TOKENS, SITE_STYLESHEET,
                       _maxsplit_receivers, _template_comment_spans,
                       css_names_control, root_custom_properties, site_palette_errors,
                       token_drift_errors)
from .workflows_docs import DOCS_SURFACE_CLASSIFICATION, DOCS_VALIDATION_COMMANDS


MEASURED_UNIT = re.compile(
    r"\b\d[\d,.]*\s*(?:ns|us|µs|ms|s|B/op|allocs(?:/op)?|MB|MiB|KiB|GB|GiB)\b")

# Each document's own sentence that states the inbox rule: above the entry cap
# the whole inbox is refused and nothing is staged: (anchor, phrase, the claim
# sits in a table row). The anchor names the sentence and the phrase must sit
# inside it, so "refused" in some other sentence about the inbox cannot satisfy
# the pin. A document that spells the rule a new way adds its spelling here.
INBOX_REFUSAL_SENTENCES = {
    "docs/plugin-package.md": ("The inbox action", "refuses the whole directory, and stages nothing", False),
    "docs/routes.md": ("install_inbox", "refused whole, with nothing staged", True),
    "docs/dashboard.md": ("inbox entry cap", "above which the whole inbox is refused", False),
    "skills/millivolt-plugin/references/operator-flow.md": ("install_inbox", "refused whole, with nothing staged", True),
}

# The figure census (R9-C2's class): every numeric claim in the plugin
# documents must be either pinned by a Go test or declared not to be a server
# value. Python cannot read a Go constant, so the pins stay in Go; this
# registry owns completeness only. A figure is a number or number word
# followed by a unit noun _FIGURE_UNITS names; a count that states a server
# value under a new noun gets its noun added there, because the census never
# reads a number word on its own (prose is full of them) nor a hyphenated
# compound nor a table row. Scope is the four plugin-only documents and
# the two demo READMEs in full, plus the plugin sections of the shared
# documents. A section ends at the next heading of the same or higher level.
FIGURE_SCOPE = (
    ("docs/plugin-authoring.md", None),
    ("docs/plugin-ecosystem.md", None),
    ("docs/plugin-package.md", None),
    ("docs/plugin-system.md", None),
    ("docs/containers.md", "### Plugin state"),
    ("SECURITY.md", "## Plugin platform"),
    ("docs/architecture.md", "## Plugin platform"),
    ("docs/dashboard.md", "## Plugins view"),
    ("docs/operations.md", "## Plugin operations"),
    ("docs/mcp.md", "## Scoped plugin credentials"),
    ("demo-plugins/dashboard-focus/README.md", None),
    ("demo-plugins/opencode-usage-limits/README.md", None),
)
_FIGURE_UNITS = (r"(?:MiB|KiB|GiB|bytes?|characters|entries|modules?|fields?|guests?|capabilities"
                 r"|tools?|scopes?|signers?|keys?|pins?|seconds?|minutes?|ms|models?|imports?|methods?|panels?|cap)")
FIGURE_DIGIT = re.compile(rf"(?<![\w.`/\-#])(\d[\d,_]*)\s*{_FIGURE_UNITS}\b(?![\w/])")
# The number words the census reads as figures, in counting order: the
# regex alternative and the mutation gate's "next word" share this one table.
_NUMBER_WORDS = ("one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten",
                 "eleven", "twelve", "sixteen")
FIGURE_WORD = re.compile(rf"\b({'|'.join(_NUMBER_WORDS)})"
                         rf"\s+(?:[\w-]+\s+){{0,3}}{_FIGURE_UNITS}\b")
# (path, figure regex, kind, owner). kind "pinned" names the Go test that pins
# the figure; kind "not-a-fact" gives the reason the number is not a server
# value. One entry per distinct figure spelling, per document.
FIGURE_REGISTRY = (
    # Pinned server facts: package bounds and derived sums.
    ("docs/containers.md", r"the 32 MiB archive cap plus", "pinned", "TestAdminPluginContainersGuideMatchesOwners"),
    ("docs/containers.md", r"the named 1 MiB multipart overhead", "pinned", "TestAdminPluginContainersGuideMatchesOwners"),
    ("docs/containers.md", r"capped at 32 MiB", "pinned", "TestAdminPluginContainersGuideMatchesOwners"),
    ("docs/containers.md", r"16 x 32 MiB", "pinned", "TestAdminPluginContainersGuideMatchesOwners"),
    ("docs/containers.md", r"at least 33 MiB request", "pinned", "TestAdminPluginContainersGuideMatchesOwners"),
    ("docs/containers.md", r"linear memory is capped at 8 MiB", "pinned", "TestPluginContainersAndGuidesMemoryFiguresMatchOwner"),
    ("docs/containers.md", r"so 16 guests add up to 128 MiB", "pinned", "TestPluginContainersAndGuidesMemoryFiguresMatchOwner"),
    ("docs/plugin-package.md", r"16 entries", "pinned", "TestAdminPluginInboxBoundDocMatchesOwner"),
    ("docs/plugin-package.md", r"256 KiB cap", "pinned", "TestPluginPackageBoundsTableMatchesOwners"),
    ("docs/plugin-authoring.md", r"at most 64 characters", "pinned", "TestPluginIDBoundGuideMatchesOwner"),
    ("docs/plugin-ecosystem.md", r"Memory is capped at 8 MiB per guest", "pinned", "TestPluginContainersAndGuidesMemoryFiguresMatchOwner"),
    ("docs/plugin-ecosystem.md", r"the nine boot-bound configuration fields", "pinned", "TestPluginSchemaFieldCountGuidesMatchOwner"),
    ("docs/plugin-ecosystem.md", r"six capabilities", "pinned", "TestPluginCapabilityCountGuidesMatchOwner"),
    ("demo-plugins/opencode-usage-limits/README.md", r"all six v1 capabilities", "pinned", "TestPluginCapabilityCountGuidesMatchOwner"),
    ("demo-plugins/opencode-usage-limits/README.md", r"overflow bucket beyond 64 models", "pinned", "TestDemoOverflowBucketGuideMatchesOwner"),
    ("docs/plugin-system.md", r"8 MiB of linear memory per guest", "pinned", "TestPluginContainersAndGuidesMemoryFiguresMatchOwner"),
    ("docs/architecture.md", r"a hard 8 MiB linear-memory ceiling", "pinned", "TestPluginContainersAndGuidesMemoryFiguresMatchOwner"),
    ("SECURITY.md", r"Linear memory is capped at 8 MiB per guest", "pinned", "TestPluginContainersAndGuidesMemoryFiguresMatchOwner"),
    ("SECURITY.md", r"The 8 MiB-class entry cap", "not-a-fact", "an order-of-magnitude comparison with the entry cap, not a server value"),
    ("SECURITY.md", r"1 GiB of 8-byte references", "not-a-fact", "the wazero decoder's table minimum limit, not a millivolt value"),
    ("SECURITY.md", r"holds at most 64 entries", "pinned", "TestCredentialsGuideEntryCapFigureMatchesOwner"),
    ("docs/dashboard.md", r"holds the nine configuration fields", "pinned", "TestPluginSchemaFieldCountGuidesMatchOwner"),
    ("docs/mcp.md", r"holds at most 64 entries", "pinned", "TestCredentialsGuideEntryCapFigureMatchesOwner"),
    ("docs/mcp.md", r"at most 64 KiB", "pinned", "TestCredentialsGuideEntryCapFigureMatchesOwner"),
    ("docs/mcp.md", r"at most 128 bytes", "pinned", "TestCredentialsGuideEntryCapFigureMatchesOwner"),
    ("docs/mcp.md", r"16 to 512 bytes", "pinned", "TestScopedCredentialPresentationBandOwners"),
    ("docs/plugin-system.md", r"six bounded host imports", "pinned", "TestPluginHostImportCountGuidesMatchOwner"),
    ("docs/plugin-system.md", r"vocabulary of six capabilities gating those imports", "pinned", "TestPluginCapabilityCountGuidesMatchOwner"),
    ("docs/architecture.md", r"the six capability-gated host imports", "pinned", "TestPluginHostImportCountGuidesMatchOwner"),
    ("docs/plugin-authoring.md", r"three lifecycle methods", "pinned", "TestPluginLifecycleExportCountGuideMatchesOwner"),
    ("docs/plugin-package.md", r"two per active plugin cap", "pinned", "TestPluginStagingBoundGuideMatchesOwner"),
    # Not server facts: counts of producers and tools, and figures owned
    # by a non-plugin boundary.
    ("docs/plugin-authoring.md", r"the one tool", "not-a-fact", "a count of producers, not a server value"),
    ("docs/plugin-authoring.md", r"one model name", "not-a-fact", "the last_model field holds one value; not a count or a limit"),
    ("docs/plugin-package.md", r"the one tool", "not-a-fact", "a count of producers, not a server value"),
    ("docs/dashboard.md", r"two modules", "not-a-fact", "an example pair of names, not a server value"),
    ("demo-plugins/dashboard-focus/README.md", r"two loaded modules", "not-a-fact", "the two demo plugins installed together, not a server value"),
    ("SECURITY.md", r"25 tools", "not-a-fact", "the MCP tool count, owned by the MCP document's own pin"),
    ("docs/mcp.md", r"25 tools", "not-a-fact", "the MCP tool count, owned by the MCP document's own pin"),
    ("demo-plugins/dashboard-focus/README.md", r"eight core-rendered panels", "not-a-fact", "the demo's own panel rows, not a server value"),
    ("demo-plugins/dashboard-focus/README.md", r"eight panels", "not-a-fact", "the demo's own panel rows, not a server value"),
    ("demo-plugins/opencode-usage-limits/README.md", r"one core-rendered panel", "not-a-fact", "the demo's own panel rows, not a server value"),
)


def measured_offenders(paths) -> list[str]:
    """Files that print a number beside a benchmark name.

    The block, not the line, is the unit: a hand copy often wraps ("... went
    from 11.05-11.40 ms, 2.89 MB and 60,158 allocs to ..."), and a same-line
    check misses every continuation. A design note may name the benchmark that
    protects a path; the measured number belongs in the generated page.
    """
    offenders = []
    for path in paths:
        text = path.read_text(encoding="utf-8")
        cursor = 0
        for block in re.split(r"\n\s*\n", text):
            start = text.find(block, cursor)
            cursor = start + len(block)
            if "Benchmark" not in block or not MEASURED_UNIT.search(block):
                continue
            for offset, line in enumerate(block.splitlines()):
                if "Benchmark" in line:
                    number = text[:start].count("\n") + offset + 1
                    offenders.append(f"{path.relative_to(check.ROOT)}:{number}")
                    break
    return offenders


def prose_paths() -> list[Path]:
    """Every hand-written document that could restate a measurement."""
    root = check.ROOT
    paths = [root / name for name in
             ("README.md", "DESIGN.md", "CONTRIBUTING.md", "SECURITY.md", "OPERATIONS.md")]
    paths += sorted((root / "docs").glob("*.md"))
    paths += sorted((root / "site-src").glob("templates/*.html"))
    return [path for path in paths if path.is_file() and path.name != "performance.md"]


class RepositoryChecks(unittest.TestCase):
    def test_measured_benchmark_numbers_live_only_in_the_generated_page(self):
        """docs/performance.md is rendered from perf/results.json and checked
        byte-for-byte. Every other document must link to it instead of copying
        a result."""
        self.assertEqual([], measured_offenders(prose_paths()),
                         "measured benchmark numbers belong in docs/performance.md")

    def test_measured_number_guard_sees_wrapped_prose(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "docs").mkdir()
            same = root / "docs" / "same.md"
            same.write_text("`BenchmarkFoo` costs 12.9 ms.\n", encoding="utf-8")
            wrapped = root / "docs" / "wrapped.md"
            wrapped.write_text(
                "The fold uses `BenchmarkBar`; the 1,000-frame run\n"
                "went from 11.05 ms, 2.89 MB and 60,158 allocs to 6.2 ms.\n", encoding="utf-8")
            prose = root / "docs" / "prose.md"
            prose.write_text("The fold costs 12.9 ms.\n", encoding="utf-8")
            linked = root / "docs" / "linked.md"
            linked.write_text(
                "`BenchmarkBaz` protects this path; the number is in\n"
                "[performance](performance.md).\n", encoding="utf-8")
            template = root / "site-src" / "templates"
            template.mkdir(parents=True)
            page = template / "landing.html"
            page.write_text("<p>`BenchmarkQux` ran at 9,000 req/s over 5 s.</p>\n",
                            encoding="utf-8")
            with patch.object(check, "ROOT", root):
                found = measured_offenders([same, wrapped, prose, linked, page])
        self.assertEqual(["docs/same.md:1", "docs/wrapped.md:1", "site-src/templates/landing.html:1"],
                         found)

    def test_documented_console_sections_match_the_rail(self):
        """The rail's section list is code; two documents restate it.

        The count and the names are published as documentation, so a seventh
        section or a rename must change the prose instead of leaving a reader
        looking for a chip that is not there.
        """
        source = (check.ROOT / "internal/web/static/js/operator_console.js").read_text(encoding="utf-8")
        block = re.search(r"const OC_SECTIONS = \[(.*?)\];", source, re.S)
        self.assertIsNotNone(block, "operator_console.js no longer declares OC_SECTIONS")
        ids = re.findall(r"id:\s*'([a-z-]+)'", block.group(1))
        self.assertTrue(ids, "OC_SECTIONS has no ids")
        count = {2: "two", 3: "three", 4: "four", 5: "five", 6: "six",
                 7: "seven", 8: "eight", 9: "nine"}[len(ids)]
        dashboard = re.sub(r"\s+", " ", (check.ROOT / "docs/dashboard.md").read_text(encoding="utf-8"))
        self.assertIn(f"rail names {count} sections: {', '.join(ids[:-1])} and {ids[-1]}.",
                      dashboard)
        design = re.sub(r"\s+", " ", (check.ROOT / "DESIGN.md").read_text(encoding="utf-8"))
        self.assertIn(f"{count} lowercase sections ({', '.join(ids)})", design)

    def test_vendored_uplot_version_matches_its_notice(self):
        """The notice is a hand-written copy of the vendored version.

        The banner in the asset is the owner: it ships with the code and is what
        a reader of the vendored file sees. Every version the notice states,
        including its links, must be that one.
        """
        root = check.ROOT
        banner = (root / "internal/web/static/vendor/uplot.js").read_text(encoding="utf-8")[:400]
        match = re.search(r"uPlot \(v(\d+\.\d+\.\d+)\)", banner)
        self.assertIsNotNone(match, "the vendored uPlot banner does not state its version")
        version = match.group(1)
        notice = (root / "THIRD_PARTY_NOTICES.md").read_text(encoding="utf-8")
        self.assertIn(f"uPlot {version}", notice)
        linked = set(re.findall(r"uPlot/(?:tree|blob)/([^/\s)]+)", notice))
        self.assertEqual({version}, linked, "the notice links a different uPlot version")
        for asset in ("uplot.js", "uplot.css", "uplot.LICENSE"):
            self.assertTrue((root / "internal/web/static/vendor" / asset).is_file(), asset)

    def test_static_js_files_end_with_exactly_one_newline(self):
        """Every shipped static JS file ends with exactly one newline.

        plugins.js and views.js shipped without one while every sibling had
        one (F18d). The rule is mechanical and general - no filename pins -
        so a new module cannot reintroduce the drift, and a double newline
        is the same defect as none.
        """
        root = check.ROOT / "internal/web/static"
        offenders = []
        for path in sorted(root.rglob("*.js")):
            data = path.read_bytes()
            if not data.endswith(b"\n") or data.endswith(b"\n\n"):
                offenders.append(str(path.relative_to(check.ROOT)))
        self.assertEqual([], offenders,
                         "static JS files must end with exactly one newline")

    def test_compose_defaults_match_the_documented_defaults(self):
        """Compose owns each deployment default; the docs restate some of them.

        A restated default that disagrees with `${VAR:-default}` would describe a
        deployment the repository does not produce.
        """
        root = check.ROOT
        compose = (root / "compose.yaml").read_text(encoding="utf-8")
        defaults = dict(re.findall(r"\$\{(MILLIVOLT_[A-Z_]+):-([^}]*)\}", compose))
        self.assertTrue({"MILLIVOLT_MEM_LIMIT", "MILLIVOLT_PIDS_LIMIT",
                         "MILLIVOLT_PORT"} <= set(defaults), defaults)
        claims = 0
        for doc in ("docs/install.md", "docs/containers.md"):
            text = (root / doc).read_text(encoding="utf-8")
            for number, line in enumerate(text.splitlines(), 1):
                for name in re.findall(r"`(MILLIVOLT_[A-Z_]+)`", line):
                    if name not in defaults or "default" not in line:
                        continue
                    claim = re.search(r"defaults? to `([^`]+)`|default `([^`]+)`", line)
                    if claim is None:
                        continue
                    claims += 1
                    stated = claim.group(1) or claim.group(2)
                    self.assertEqual(defaults[name], stated,
                                     f"{doc}:{number} restates {name} with the wrong default")
        self.assertGreaterEqual(claims, 5, "the documented compose defaults were not checked")

    def test_css_control_predicate_covers_every_control_shape(self):
        # The tap-target gate is only as good as its ability to recognize a
        # control. A selector it cannot see is a 20px target nobody notices, so
        # the vocabulary is asserted directly rather than trusted.
        for selector in ('.oc-close', '.oc-select', '.theme-mode-opt', '.ro-tpl-item',
                         '#traffic-legend .leg-item', '.mn.oc .oc-chip', '.mr-move button',
                         'button', 'select', 'input'):
            with self.subTest(selector=selector):
                self.assertTrue(css_names_control(selector), selector)
        for selector in ('.clear-count', '.st-status', '.tp-plot i', '.oc-receipt-main'):
            with self.subTest(selector=selector):
                self.assertFalse(css_names_control(selector), selector)

    def test_node_suites_fail_closed_when_they_never_settle(self):
        # A Node suite whose awaited promise never settles drains the loop and
        # exits 0 with no verdict, which npm test reads as a pass. The timer has
        # one owner; EVERY entry point npm test runs must arm it. The first
        # version of this fix armed two of four, because it was written against
        # "both entry points" while package.json runs four.
        #
        # Presence of the call text is not enough: an entry point that called
        # watchdog(WATCHDOG_MS, ...) without importing WATCHDOG_MS threw
        # ReferenceError before a single check ran, and a substring pin stayed
        # green. Each entry is therefore LOADED far enough to resolve the
        # binding it destructures, and the run below proves the loaded module
        # refuses a drain.
        owner = check.ROOT / "tests" / "watchdog.js"
        self.assertIn("function watchdog(", owner.read_text())
        scripts = json.loads((check.ROOT / "package.json").read_text())["scripts"]
        entries = [part.split()[-1] for part in scripts["test"].split("&&")
                   if part.strip().startswith("node ")]
        self.assertGreaterEqual(len(entries), 4, entries)
        for entry in entries:
            text = (check.ROOT / entry).read_text()
            with self.subTest(entry=entry):
                self.assertIn("watchdog(", text)
                # The clear must exist, or a normal run waits out the bound.
                self.assertIn("clearWatchdog()", text)
                # The timer must not be re-implemented per suite.
                self.assertNotIn("setTimeout(() => {\n    console.error('watchdog", text)
                # Every identifier the entry passes to watchdog() must be
                # imported by the same file, so a dropped binding cannot ship.
                # A qualified form (harness.WATCHDOG_MS) is satisfied by the
                # namespace import itself, which is what resolves it.
                imported = set()
                for match in re.finditer(r"const\s*\{([^}]*)\}\s*=\s*require\(", text):
                    imported.update(name.strip().split(":")[0].strip()
                                    for name in match.group(1).split(","))
                for match in re.finditer(r"const\s+([A-Za-z_$][\w$]*)\s*=\s*require\(", text):
                    imported.add(match.group(1))
                for call in re.finditer(r"watchdog\(([^,]+),", text):
                    arg = call.group(1)
                    for name in re.findall(r"[A-Za-z_$][\w$]*", arg):
                        with self.subTest(entry=entry, binding=name):
                            # A qualified form (harness.WATCHDOG_MS) resolves
                            # through the namespace binding, which is imported;
                            # only a bare identifier must be in the destructure.
                            if re.search(r"\." + re.escape(name) + r"\b", arg):
                                continue
                            self.assertIn(name, imported,
                                          entry + " passes " + name
                                          + " to watchdog() without importing it")
        node = shutil.which("node")
        if not node:
            self.skipTest("node is not installed")
        with tempfile.TemporaryDirectory(prefix="watchdog-") as temp:
            hang = Path(temp) / "hang.js"
            # A one-hour bound: the timer cannot be what ends this run, so the
            # only way to exit 1 is the drain path itself.
            hang.write_text(
                "const {watchdog} = require(" + repr(str(owner)) + ");\n"
                + "watchdog(3600000, 'pin-drain');\n"
                + "(async () => { await new Promise(() => {}); })();\n")
            started = time.monotonic()
            result = subprocess.run([node, str(hang)], capture_output=True, text=True, timeout=30)
            elapsed = time.monotonic() - started
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn("the event loop emptied", result.stderr)
            # Reporting immediately is the whole point: the unrefed timer plus
            # beforeExit must not wait out the bound.
            self.assertLess(elapsed, 20, "the drain path waited " + str(round(elapsed, 1)) + "s")
            clean = Path(temp) / "clean.js"
            clean.write_text(
                "const {watchdog} = require(" + repr(str(owner)) + ");\n"
                + "const done = watchdog(60000, 'pin');\n"
                + "done(); process.exit(0);\n")
            self.assertEqual(
                subprocess.run([node, str(clean)], capture_output=True, timeout=30).returncode, 0)
            # A suite that records its verdict as exitCode = 0 is a pass, not a
            # drain: the falsy zero once made the guard report it as a failure.
            zero = Path(temp) / "zero.js"
            zero.write_text(
                "const {watchdog} = require(" + repr(str(owner)) + ");\n"
                + "watchdog(3600000, 'pin-zero');\n"
                + "process.exitCode = 0;\n")
            self.assertEqual(
                subprocess.run([node, str(zero)], capture_output=True, timeout=30).returncode, 0)

    def test_test_source_layout(self):
        for name in ("internal/unit_test.go", "scripts/browser_check.py", "ui_check.js", "other.spec.js"):
            with self.subTest(name=name):
                self.assertEqual(check.test_layout_errors([name]),
                                 ["test source must live under tests/: " + name])
        self.assertEqual(check.test_layout_errors([
            "tests/_go/internal/unit.go", "tests/python/go.py", "tests/browser_check.py", "tests/ui_check.js",
            "scripts/check.sh", "scripts/backup_db.py", "scripts/licenses/main.go", "cmd/stress/main.go",
        ]), [])
        for name in ("tests/_go/internal/unit_test.go", "tests/python/go_test.py", "tests/unit_test.js"):
            with self.subTest(name=name):
                self.assertEqual(check.test_layout_errors([name]),
                                 ["physical test filename must omit _test suffix: " + name])
        # Nested ecosystem modules own their native tests; the exception is
        # the declared go.mod, not the directory name, so a loose test file
        # without a module still fails the root rule.
        self.assertEqual(check.test_layout_errors([
            "sdk/abi/v1/schema_test.go", "sdk/mock/host_test.go",
            "demo-plugins/opencode-usage-limits/usage_test.go",
            "demo-plugins/dashboard-focus/focus_test.go",
        ]), [])
        for name in ("demo-plugins/loose_test.go", "sdk-extra/stray_test.go"):
            with self.subTest(name=name):
                self.assertEqual(check.test_layout_errors([name]),
                                 ["test source must live under tests/: " + name])

    def test_markdown_targets_anchors_and_scope(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / ".gitignore").write_text("node_modules/\n", encoding="utf-8")
            (root / "docs").mkdir()
            (root / "node_modules").mkdir()
            (root / "docs" / "existing file.md").write_text(
                "# Existing\n\n## Notes\n\n## Notes\n\n## What's new?\n\n"
                '<a id="explicit-anchor"></a>\n<span name="legacy-anchor"></span>\n',
                encoding="utf-8")
            (root / "node_modules" / "README.md").write_text("[ignored](absent)", encoding="utf-8")
            fence = chr(96) * 3
            (root / "README.md").write_text(
                "# Readme\n\n"
                "[good](docs/existing%20file.md#existing)\n"
                "[cross-document anchor](docs/existing%20file.md#existing)\n"
                "[external](https://example.invalid/no-network)\n"
                "[mail](mailto:operator@example.invalid)\n"
                "[local anchor](#readme)\n"
                "[duplicate heading](docs/existing%20file.md#notes)\n"
                "[duplicate suffix](docs/existing%20file.md#notes-1)\n"
                "[punctuation](docs/existing%20file.md#whats-new)\n"
                "[explicit](docs/existing%20file.md#explicit-anchor)\n"
                "[explicit name](docs/existing%20file.md#legacy-anchor)\n"
                + fence + "\n[example](absent-example)\n[example anchor](#absent-anchor)\n" + fence + "\n"
                "[reference]: <docs/existing file.md>\n", encoding="utf-8",
            )
            self.assertEqual(check.markdown_errors(root), [])
            (root / "README.md").write_text(
                "# Readme\n\n"
                "[broken](missing.md)\n[broken anchor](#missing-heading)\n"
                "[wrong duplicate](docs/existing%20file.md#notes-2)\n", encoding="utf-8")
            self.assertEqual(check.markdown_errors(root), [
                "README.md:3: missing local link missing.md",
                "README.md:4: missing local anchor #missing-heading",
                "README.md:5: missing local anchor docs/existing%20file.md#notes-2",
            ])
            (root / "docs" / "bad.md").write_text(
                "[broken anchor](existing%20file.md#missing-heading)\n", encoding="utf-8")
            self.assertEqual(check.markdown_errors(root), [
                "README.md:3: missing local link missing.md",
                "README.md:4: missing local anchor #missing-heading",
                "README.md:5: missing local anchor docs/existing%20file.md#notes-2",
                "docs/bad.md:1: missing local anchor existing%20file.md#missing-heading",
            ])

    def test_markdown_escape_is_not_portable(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp) / "repo"
            root.mkdir()
            (root / ".gitignore").write_text("", encoding="utf-8")
            (Path(temp) / "outside.md").write_text("outside", encoding="utf-8")
            (root / "README.md").write_text("[outside](../outside.md)", encoding="utf-8")
            self.assertEqual(len(check.markdown_errors(root)), 1)

    def test_private_markdown_is_skipped_and_cannot_satisfy_public_links(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / ".gitignore").write_text("private.md\n", encoding="utf-8")
            (root / "private.md").write_text("[not public](missing.md)\n" + chr(0x2014), encoding="utf-8")
            (root / "README.md").write_text("[public link](private.md)\n", encoding="utf-8")
            self.assertEqual(check.markdown_errors(root),
                             ["README.md:1: missing local link private.md"])
            (root / "README.md").write_text("Public text\n", encoding="utf-8")
            self.assertEqual(check.markdown_errors(root), [])
            _, public = check.source_inventory(root)
            self.assertNotIn("private.md", public)
            self.assertEqual(check.typography_errors(root, public), [])

    def test_git_environment_drops_routing_and_config(self):
        with patch.dict(os.environ, {"GIT_DIR": "/never-use", "GIT_WORK_TREE": "/never-use",
                                     "GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.excludesFile",
                                     "GIT_CONFIG_VALUE_0": "/never-use", "GIT_TEMPLATE_DIR": "/never-use"}):
            env = check.git_environment()
        self.assertEqual({key for key in env if key.startswith("GIT_")},
                         {"GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL"})
        self.assertEqual(env["GIT_CONFIG_GLOBAL"], os.devnull)

    @unittest.skipUnless(shutil.which("git"), "git is required for publication ignore checks")
    def test_real_git_detects_missing_ignore_and_hidden_source(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            patterns = "".join("/" + name + "\n" for name in check.IGNORED_PATHS)
            (root / ".gitignore").write_text(patterns, encoding="utf-8")
            with patch.dict(os.environ, {"GIT_DIR": str(root / "must-not-exist"),
                                         "GIT_WORK_TREE": str(root / "must-not-exist")}):
                self.assertEqual(check.publication_errors(root), [])
            self.assertFalse((root / "must-not-exist").exists())
            self.assertFalse((root / ".git").exists())
            # An unanchored binary name must not hide cmd/proxy source.
            (root / ".gitignore").write_text(patterns.replace("/proxy.yaml\n", "") + "proxy\n",
                                            encoding="utf-8")
            errors = check.publication_errors(root)
            self.assertIn("sensitive/runtime path is not ignored: proxy.yaml", errors)
            self.assertIn("public source is ignored: cmd/proxy/main.go", errors)

    def test_typography_checks_text_without_following_symlinks(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            dash = chr(0x2014)
            (root / "source.js").write_text("// fine\n// wrong " + dash + " punctuation\n", encoding="utf-8")
            (root / "binary").write_bytes(b"\0" + dash.encode("utf-8"))
            (root / "invalid-utf8").write_bytes(b"\xff" + dash.encode("utf-8"))
            (root / "link").symlink_to(root / "source.js")
            self.assertEqual(check.typography_errors(root, ["source.js", "binary", "invalid-utf8", "link"]),
                             ["source.js:2: use sentence punctuation or '-' instead of an em dash"])

    @unittest.skipUnless(shutil.which("git"), "git is required for publication ignore checks")
    def test_publication_typography_excludes_private_and_dependency_files(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            patterns = "".join("/" + name + "\n" for name in check.IGNORED_PATHS)
            (root / ".gitignore").write_text(patterns + "node_modules/\n", encoding="utf-8")
            (root / "node_modules").mkdir()
            for name in ["proxy.yaml", "node_modules/private.js", "public.js"]:
                (root / name).write_text(chr(0x2014), encoding="utf-8")
            with patch.dict(os.environ, {"GIT_DIR": str(root / "must-not-exist"),
                                         "GIT_WORK_TREE": str(root / "must-not-exist")}):
                self.assertEqual(check.publication_errors(root),
                                 ["public.js:1: use sentence punctuation or '-' instead of an em dash"])
            self.assertFalse((root / "must-not-exist").exists())

    def test_dead_css_class_detector(self):
        live = [("internal/web/static/css/dash.css", ".tile { color: red }\n.tile.off { opacity: .5 }\n"),
                ("internal/web/static/js/app.js", 'render(`<span class="tile${hidden ? " off" : ""}">x</span>`);\n'),
                ("internal/web/static/index.html", '<span class="tile"></span>\n')]
        self.assertEqual(check.dead_css_class_errors(live), [])
        dead = live + [("internal/web/static/css/dash.css", ".ghost { color: blue }\n")]
        self.assertEqual(check.dead_css_class_errors(dead),
                         ["internal/web/static/css/dash.css: stylesheet class .ghost has no emitter"])
        # The uPlot structural exemption only applies inside a .uplot selector:
        # a .u-over rule outside it is dashboard styling with no emitter.
        outside_vendor = live + [
            ("internal/web/static/css/dash.css", ".u-over { color: red }\n")]
        self.assertEqual(check.dead_css_class_errors(outside_vendor),
                         ["internal/web/static/css/dash.css: stylesheet class .u-over has no emitter"])
        inside_vendor = live + [
            ("internal/web/static/css/dash.css",
             ".uplot .u-over > .u-cursor-x { border-color: var(--muted); }\n")]
        self.assertEqual(check.dead_css_class_errors(inside_vendor), [])
        # The exemption needs .uplot in the SAME selector. A sibling selector
        # in the rule's list must not leak it to a bare vendor class.
        mixed_vendor = live + [
            ("internal/web/static/css/dash.css", ".uover, .uplot { color: red }\n")]
        self.assertEqual(check.dead_css_class_errors(mixed_vendor),
                         ["internal/web/static/css/dash.css: stylesheet class .uover has no emitter"])

    def test_duplicate_js_function_detector(self):
        twin = 'function one(box) {\n  return [...document.querySelectorAll("#" + box)].length;\n}\n'
        text = (twin.replace('one', 'alpha') + twin.replace('one', 'beta')
                + 'function gamma(box) {\n  return [...document.querySelectorAll("#" + box)].map(c => c);\n}\n')
        pairs = [("internal/web/static/js/app.js", text)]
        self.assertEqual(check.duplicate_js_function_errors(pairs), [
            "internal/web/static/js/app.js:4: function beta duplicates alpha "
            "(internal/web/static/js/app.js:1) - extract the shared helper"])
        self.assertEqual(check.duplicate_js_function_errors(
            [("internal/web/static/js/app.js",
              'function alpha(x) { return x + 1; }\nfunction beta(x) { return x + 1; }\n')]), [])

    def test_removed_vocabulary_detector(self):
        clean = [("internal/web/static/js/app.js", "render('spark');\n")]
        self.assertEqual(check.removed_vocabulary_errors(clean), [])
        stale = [("internal/web/static/js/app.js", "render(); // the old spark-row layout\n")]
        self.assertEqual(check.removed_vocabulary_errors(stale), [
            "internal/web/static/js/app.js: retired token 'spark-row' "
            "(the per-half spark rows became one multi-line sparkline per tile)"])
        # Retired vocabulary flags in every spelling the audit found: case
        # folded, -, _, / and space separators, camel humps, squished
        # forms, and plurals.
        gap_variants = (
            "the Spark-Row layout", "the SPARK_ROW layout", "the spark rows layout",
            "the TileFmt layout", "the TILE_FMT layout",
            "the InOutRatio layout", "the in_out_ratio layout",
            "the ChartStackPaths layout", "the Ten tiles layout", "the TEN-TILE layout",
            "the sparkRow layout", "the tenTiles layout", "the in/out ratio layout",
        )
        for variant in gap_variants:
            with self.subTest(variant=variant):
                errors = check.removed_vocabulary_errors(
                    [("internal/web/static/js/app.js", "render(); // " + variant + "\n")])
                self.assertTrue(errors, "retired variant must flag: " + variant)
        # The exact current spellings still flag.
        for token, reason in RETIRED_TOKENS:
            with self.subTest(token=token):
                errors = check.removed_vocabulary_errors(
                    [("internal/web/static/js/app.js", "render(); // the " + token + " layout\n")])
                self.assertTrue(errors, "retired token must flag: " + token)
        # Near-miss prose must not flag.
        negatives = (
            "XTEN TILESX", "sparkline rows", "tile formats",
            "the tile format helper lives on", "tilefmtx",
            "input/output ratio commentary", "attentiveness",
            "stacked paths of the chart", "the tennis court",
            "in outage ratio",
        )
        for negative in negatives:
            with self.subTest(negative=negative):
                self.assertEqual(check.removed_vocabulary_errors(
                    [("internal/web/static/js/app.js", "render(); // " + negative + "\n")]), [])

    def test_js_template_comment_detector(self):
        pairs = [("internal/web/static/js/app.js",
                  'const a = `text\n // stray comment in the body\nmore`;\n'
                  'const b = `ok ${x.map(v => `item ${v}`).join("")}`;\n'
                  'const url = `https://example.invalid/x`;\n')]
        self.assertEqual(check.js_template_comment_errors(pairs),
                         ["internal/web/static/js/app.js:2: JS comment inside a template-literal body"])
        self.assertEqual(check.js_template_comment_errors(
            [("internal/web/static/js/app.js", 'const ok = `plain body\nwith https://example.invalid link`;\n')]), [])
        # Quotes, backticks and braces inside regex literals must not
        # desynchronize the lexer; comments inside ${...} expressions are
        # skipped, never flagged. Each row is a real violation class the
        # corpus audit found. The division row is a control: a naive
        # always-regex lexer would swallow the template after it.
        flagged = "internal/web/static/js/app.js:{}: JS comment inside a template-literal body"
        rows = (
            # a " inside a regex before a template (the backup download block)
            ('const m = /say="([^"]+)"/.exec(s);\nconst t = `ok ${m}\n// stray\n`;\n',
             [flagged.format(3)]),
            # a ' and a ` inside a regex (the provider header token shape)
            ("const RE = /^[!#'`|~]+$/;\nconst t = `ok\n// stray\n`;\n",
             [flagged.format(3)]),
            # a lone ` in a regex: the old lexer also turned the real code
            # comment after it into a phantom template body (false positive)
            ('const re = /`/;\n// innocent code comment\nconst t = `ok\n// stray\n`;\n',
             [flagged.format(4)]),
            # quotes and braces inside a regex inside an expression
            ('const t = `x${/"}/.test(s)}y\n// stray\n`;\n',
             [flagged.format(2)]),
            # division context: the slash after an identifier is not a regex
            ('const mib = n / (1024 * 1024);\nconst t = `ok\n// stray\n`;\n',
             [flagged.format(3)]),
            # postfix ++ before a division: the + must not classify the
            # following / as a regex, whose phantom scan swallowed the
            # template's opening backtick and hid the comment
            ('const t = `x${a++ / 2}y\n// stray\n`;\n',
             [flagged.format(2)]),
            # same postfix shape in statement position, template on the
            # same source line
            ('const x = a++ / 2; const t = `ok\n// stray\n`;\n',
             [flagged.format(2)]),
            # the string skipper's newline bail bounds the worst desync: a
            # statement-position regex after ')' misreads as division and
            # its quote opens a phantom string, but the bail stops the
            # swallow at the line end so the next template still tracks
            ('if (c) /["]/.test(s);\nconst t = `ok\n// stray\n`;\n',
             [flagged.format(3)]),
            # a character class carrying {, } and " inside an expression
            ('const t = `x${/[{}"]/.source.length}y\n// stray\n`;\n',
             [flagged.format(2)]),
            # a character class carrying /, " and `: none of them close it
            ('const t = `x${/[/"`]/.source.length}y\n// stray\n`;\n',
             [flagged.format(2)]),
            # an apostrophe inside a block comment inside an expression
            ("const t = `x${s /* it's */}y\n// stray\n`;\n",
             [flagged.format(2)]),
            # an apostrophe inside a line comment inside an expression
            ("const t = `x${s // it's\n}y\n// stray\n`;\n",
             [flagged.format(3)]),
            # a } inside a block comment must not phantom-close the
            # expression and swallow the expression's own comment line
            ('const t = `a${s /* } */\n// note\n+ 1}b\n`;\n', []),
        )
        for text, expected in rows:
            with self.subTest(text=text):
                self.assertEqual(check.js_template_comment_errors(
                    [("internal/web/static/js/app.js", text)]), expected)
        # A body line starting with /* renders as text, exactly like //.
        self.assertEqual(check.js_template_comment_errors(
            [("internal/web/static/js/app.js", 'const t = `x\n/* rendered\n`;\n')]),
            [flagged.format(2)])
        # Known accepted false-positive class: a rendered URL at a body line
        # start still flags - suspicious either way.
        self.assertEqual(check.js_template_comment_errors(
            [("internal/web/static/js/app.js", 'const t = `x\n//cdn.example/x\n`;\n')]),
            [flagged.format(2)])

    def test_python_positional_maxsplit_detector(self):
        # The fixture text is assembled so this scanned source file never
        # carries the literal deprecated spelling itself.
        msg = ("pass maxsplit/count to {func} as a keyword argument "
               "(positional is deprecated since Python 3.13)")
        calls = (("split", "re.split(pattern, text, " + "1)"),
                 ("sub", "re.sub(pattern, repl, text, " + "2)"),
                 ("subn", "re.subn(pattern, repl, text, " + "3)"))
        flagged = [(f"tests/python/example_{name}.py", "import re\nx = " + call + "\n")
                   for name, call in calls]
        want = [f"tests/python/example_{name}.py:2: " + msg.format(func=f"re.{name}")
                for name, _ in calls]
        # The forms the trailing-integer regex missed (R3-C5): positional
        # flags after the limit, nested parens, a multiline call, a variable
        # limit, an aliased re import, a from-import and a star import binding
        # all three functions. gh-56166 deprecates
        # only the MODULE-LEVEL re.split/re.sub/re.subn positional maxsplit/
        # count; the compiled Pattern methods are not deprecated, so they are
        # clean rows below, not miss rows (R4-C4 scope correction).
        missed = [
            ("tests/python/example_flags.py",
             "import re\nx = re.split(pattern, text, " + "1, re.I)\n", 2, "re.split"),
            ("tests/python/example_subflags.py",
             "import re\nx = re.sub(pattern, repl, text, " + "2, flags=re.I)\n", 2, "re.sub"),
            ("tests/python/example_subnflags.py",
             "import re\nx = re.subn(pattern, repl, text, " + "3, re.I)\n", 2, "re.subn"),
            ("tests/python/example_nested.py",
             "import re\nx = re.split(fn(), text, " + "1)\n", 2, "re.split"),
            ("tests/python/example_multiline.py",
             "import re\nx = re.split(\n    pattern,\n    text,\n    " + "1)\n", 2, "re.split"),
            ("tests/python/example_variable.py",
             "import re\nx = re.split(pattern, text, n)\n", 2, "re.split"),
            ("tests/python/example_alias.py",
             "import re as rx\nx = rx.split(pattern, text, " + "1)\n", 2, "re.split"),
            ("tests/python/example_fromimport.py",
             "from re import split\nx = split(pattern, text, " + "1)\n", 2, "re.split"),
            ("tests/python/example_star_split.py",
             "from re import *\nx = split(pattern, text, " + "1)\n", 2, "re.split"),
            ("tests/python/example_star_sub.py",
             "from re import *\nx = sub(pattern, repl, text, " + "2)\n", 2, "re.sub"),
            ("tests/python/example_star_subn.py",
             "from re import *\nx = subn(pattern, repl, text, " + "3)\n", 2, "re.subn"),
            # R6-C12: one level of plain Name rebinding of the module alias
            # is resolved; the old receiver scan missed it.
            ("tests/python/example_rebound.py",
             "import re\nre2 = re\nx = re2.split(pattern, text, " + "1)\n", 3, "re.split"),
        ]
        for name, text, line, func in missed:
            flagged.append((name, text))
            want.append(f"{name}:{line}: " + msg.format(func=func))
        self.assertEqual(check.python_positional_maxsplit_errors(flagged), sorted(set(want)))
        # Keyword spellings, no-limit calls and str.split positional limits
        # (not deprecated) never flag. The compiled Pattern.split/sub/subn
        # methods are NOT deprecated by gh-56166, so their positional
        # maxsplit/count is clean too, through every receiver spelling: a
        # proven compile variable, a direct re.compile(...) receiver, and the
        # tuple/list/conditional bindings the old Pattern tracker followed
        # (R4-C4 scope correction). The module-level functions still flag.
        clean = [("tests/python/example.py",
                  "import re\n"
                  "a = re.split(pattern, text, maxsplit=1)\n"
                  "b = re.sub(pattern, repl, text, count=2)\n"
                  "c = re.subn(pattern, repl, text, count=0)\n"
                  "d = re.split(pattern, text)\n"
                  "e = text.split(',', 1)\n"),
                 ("tests/python/example_clean_alias.py",
                  "import re as rx\n"
                  "from re import sub\n"
                  "a = rx.split(pattern, text, maxsplit=1)\n"
                  "b = sub(pattern, repl, text, count=2)\n"),
                 # A star import binds the module-level functions, but the
                 # keyword spelling stays clean.
                 ("tests/python/example_star_keyword.py",
                  "from re import *\nx = split(pattern, text, maxsplit=1)\n"),
                 # A relative from-import binds a different module, never the
                 # stdlib re, so its positional limits do not flag.
                 ("tests/python/example_relative_re.py",
                  "from .re import split\nx = split(pattern, text, " + "1)\n"),
                 ("tests/python/example_relative_parent_re.py",
                  "from ..re import sub\nx = sub(pattern, repl, text, " + "2)\n"),
                 # Compiled Pattern positional limits are not deprecated: the
                 # scan must not flag them (the R3-C5/V3-2 over-broad scope).
                 ("tests/python/example_pattern_split.py",
                  "import re\np = re.compile(pattern)\nx = p.split(text, " + "1)\n"),
                 ("tests/python/example_pattern_sub.py",
                  "import re\np = re.compile(pattern)\nx = p.sub(repl, text, " + "2)\n"),
                 ("tests/python/example_pattern_subn.py",
                  "import re\np = re.compile(pattern)\nx = p.subn(repl, text, " + "3)\n"),
                 ("tests/python/example_pattern_direct.py",
                  "import re\nx = re.compile(pattern).split(text, " + "1)\n"),
                 ("tests/python/example_pattern_tuple.py",
                  "import re\np, q = re.compile(a), re.compile(b)\nx = p.split(text, " + "1)\n"),
                 ("tests/python/example_pattern_list.py",
                  "import re\n[p, q] = (re.compile(a), re.compile(b))\nx = q.sub(repl, text, " + "2)\n"),
                 ("tests/python/example_pattern_ifexp.py",
                  "import re\np = re.compile(a) if c else re.compile(b)\nx = p.split(text, " + "1)\n"),
                 # A Pattern method positional flags argument is likewise not
                 # deprecated, and str.split positional limits stay exempt.
                 ("tests/python/example_pattern_flags.py",
                  "import re\np = re.compile(pattern)\nx = p.split(text, " + "1, re.I)\n"
                  "y = text.split(',', 1)\n")]
        self.assertEqual(check.python_positional_maxsplit_errors(clean), [])
        # importlib.import_module("re") is outside what the receiver scan
        # resolves, and the docstring must say so rather than promise more
        # than it proves (R6-C12).
        self.assertIn('importlib.import_module("re") is not resolved',
                      " ".join(_maxsplit_receivers.__doc__.split()))
        self.assertEqual(check.python_positional_maxsplit_errors([
            ("tests/python/example_importlib.py",
             "import importlib\nre2 = importlib.import_module('re')\nx = re2.split(p, t, " + "1)\n")]), [])

    def test_python_hygiene_corpus_scope(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            names = ["tests/python/gate.py", "scripts/tool.py", "tests/top.py",
                     "internal/app.py", "tests/python/data.json", "scripts/brand/logo.py"]
            for name in names:
                path = root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text("x = 1\n", encoding="utf-8")
            (root / "tests/binary.py").write_bytes(b"\0x = 1\n")
            self.assertEqual([name for name, _ in
                              check.python_hygiene_corpus(root, names + ["tests/binary.py"])],
                             ["tests/python/gate.py", "scripts/tool.py", "tests/top.py",
                              "scripts/brand/logo.py"])

    @unittest.skipUnless(shutil.which("git"), "git is required for the source inventory")
    def test_real_tree_has_no_positional_maxsplit(self):
        # The gate code runs on the interpreter pinned by .python-version.
        # The AST scan flags any positional maxsplit/count slot filling on the
        # MODULE-LEVEL re.split/re.sub/re.subn functions through any alias,
        # absolute from-import or star import, so a reintroduced deprecated
        # form reddens here (R3-C5). A relative from-import binds a different
        # module and never flags.
        # gh-56166 deprecates only the module-level functions; the compiled
        # Pattern methods are not deprecated and are not flagged (R4-C4 scope
        # correction). The owner docstring states the same scope.
        _, names = check.source_inventory(check.ROOT)
        self.assertEqual(check.python_positional_maxsplit_errors(
            check.python_hygiene_corpus(check.ROOT, names)), [])

    def test_template_spans_scan_the_real_shadowed_regions(self):
        """Corpus canaries: the regions the regex-blind lexer lost to quote
        desync must be scanned. fillSettingsLive is the first region the
        settings_backup.js backup-download regex shadows; reqIdentityText
        (log_rows.js) and fillDrawerDebug (log_debug.js) are the request-log
        canaries."""
        settings = (check.ROOT / "internal/web/static/js/settings_backup.js").read_text(encoding="utf-8")
        spans = _template_comment_spans(settings)
        needle = '<div class="st-live-row"><span class="k">listen</span>'
        start = settings.index(needle)
        self.assertTrue(any(s <= start and start + len(needle) <= e for s, e in spans),
                        "fillSettingsLive template body is not scanned")
        log_rows = (check.ROOT / "internal/web/static/js/log_rows.js").read_text(encoding="utf-8")
        spans = _template_comment_spans(log_rows)
        expr = log_rows.index("clientLabel(r && r.client) || '?'")
        sep = log_rows.index(" · ", expr)
        self.assertTrue(any(s <= sep and sep + 3 <= e for s, e in spans),
                        "reqIdentityText template body is not scanned")
        log_debug = (check.ROOT / "internal/web/static/js/log_debug.js").read_text(encoding="utf-8")
        spans = _template_comment_spans(log_debug)
        # The Debug card is the request-log canary: its placeholder body and
        # the header's status slot must both sit inside a scanned template
        # body, after fillDrawerDebug's capture rewrite.
        for needle in ('<div class="preview-box">', '<span id="drawer-debug-status">'):
            start = log_debug.index(needle)
            self.assertTrue(any(s <= start and start + len(needle) <= e for s, e in spans),
                            "fillDrawerDebug template body is not scanned: " + needle)

    def test_spark_height_mirror_detector(self):
        js = 'const CHART_SPARK_W = 72, CHART_SPARK_H = 14;\n'
        css = '.chart-total .spark { display: block; height: 14px; }\n'
        pairs = [("internal/web/static/js/chart.js", js),
                 (check.SPARK_HEIGHT_CSS, css)]
        self.assertEqual(check.spark_height_mirror_errors(pairs), [])
        drifted = [("internal/web/static/js/chart.js", js),
                   (check.SPARK_HEIGHT_CSS,
                    '.chart-total .spark { display: block; height: 13px; }\n')]
        self.assertEqual(check.spark_height_mirror_errors(drifted), [
            "internal/web/static/js/chart.js: CHART_SPARK_H=14 no longer mirrors "
            f"the .chart-total .spark height=13px in {check.SPARK_HEIGHT_CSS}"])
        # A vanished anchor is drift too, never a silent pass.
        self.assertEqual(check.spark_height_mirror_errors(
            [("internal/web/static/js/chart.js", 'const x = 1;\n'),
             (check.SPARK_HEIGHT_CSS, css)]),
            ["internal/web/static/js/chart.js: CHART_SPARK_H declaration not found"])
        self.assertEqual(check.spark_height_mirror_errors(
            [("internal/web/static/js/chart.js", js),
             (check.SPARK_HEIGHT_CSS, '.x { height: 14px; }\n')]),
            [f"{check.SPARK_HEIGHT_CSS}: .chart-total .spark height not found"])

    def test_palette_mirror_detector(self):
        good = [
            ("internal/web/static/css/dashboard.css",
             ':root { --bg: #141210; --rail: #100e0b; --accent: #5b8cff; }\n'),
            ("internal/web/static/sw.js",
             '"background:#141210;\'><p style="color:#5b8cff">offline</p></body></html>"'),
            ("internal/web/static/manifest.webmanifest", '{"theme_color": "#100e0b"}'),
            ("internal/web/static/index.html", '<meta name="theme-color" content="#100e0b">'),
            ("internal/web/static/favicon.svg", '<stop stop-color="#5B8CFF"/>'),
        ]
        self.assertEqual(check.palette_mirror_errors(good), [])
        off_palette = good[:-1] + [("internal/web/static/favicon.svg",
                                    '<stop stop-color="#badbee"/>')]
        self.assertEqual(check.palette_mirror_errors(off_palette), [
            "internal/web/static/favicon.svg: hex #badbee is not a :root custom-property "
            "value in internal/web/static/css/dashboard.css"])
        # The palette owner is the :root block only: a legitimate non-:root
        # hex in dashboard.css must not satisfy a mirror.
        non_root = [
            ("internal/web/static/css/dashboard.css",
             ':root { --bg: #1b1826; }\n.mr-err { color: #ff7d72; }\n'),
            ("internal/web/static/index.html", '<meta name="theme-color" content="#ff7d72">'),
        ]
        self.assertEqual(check.palette_mirror_errors(non_root), [
            "internal/web/static/index.html: hex #ff7d72 is not a :root custom-property "
            "value in internal/web/static/css/dashboard.css"])
        self.assertEqual(check.palette_mirror_errors(good[1:]),
                         ["internal/web/static/css/dashboard.css: "
                          "the :root custom-property palette is missing"])

    def test_site_palette_ownership_and_token_drift(self):
        owner = ':root { --bg: #141210; --rail: #100e0b; --accent-hover: #7aa0ff; }\n'
        site = (':root {\n'
                '  --border-control: #6b655d;\n'
                '  --shadow: 0 12px 28px rgba(0, 0, 0, .24);\n'
                '}\n')
        self.assertEqual(root_custom_properties(
            ':root { --multi: one\n two; }')['--multi'], 'one two')
        self.assertEqual(site_palette_errors([
            (PALETTE_OWNER, owner), (SITE_STYLESHEET, site)]), [])
        self.assertEqual(site_palette_errors([
            (PALETTE_OWNER, owner),
            (SITE_STYLESHEET, site + ':root { --accent-hover: #7aa0ff; }\n')]), [
                f"{SITE_STYLESHEET}: redeclares canonical token --accent-hover "
                f"from {PALETTE_OWNER}"])
        self.assertEqual(site_palette_errors([
            (PALETTE_OWNER, owner),
            (SITE_STYLESHEET, ':root { --ghost: red; }\n')]), [
                f"{SITE_STYLESHEET}: site-only token --ghost is not in the "
                "site token allowlist"])
        self.assertEqual(site_palette_errors([(PALETTE_OWNER, owner)]),
                         [SITE_STYLESHEET + ': not in the static corpus'])
        self.assertEqual(site_palette_errors([(SITE_STYLESHEET, site)]),
                         [PALETTE_OWNER + ': the :root custom-property palette is missing'])

        generated = ':root { --bg: #141210; --rail: #100e0b; --accent-hover: #7aa0ff; }\n'
        self.assertEqual(token_drift_errors(owner, generated, 'assets/tokens.css'), [])
        self.assertEqual(token_drift_errors(
            owner, generated.replace('#7aa0ff', '#7aa1ff'), 'assets/tokens.css'), [
                'assets/tokens.css: --accent-hover = #7aa1ff does not match '
                f'{PALETTE_OWNER} #7aa0ff'])
        self.assertEqual(token_drift_errors(
            owner, ':root { --bg: #141210; }\n', 'assets/tokens.css'), [
                'assets/tokens.css: missing canonical token --accent-hover',
                'assets/tokens.css: missing canonical token --rail'])
        self.assertEqual(token_drift_errors(
            owner, generated + ':root { --extra: blue; }\n', 'assets/tokens.css'), [
                f'assets/tokens.css: token --extra is not declared in {PALETTE_OWNER}'])

    def test_theme_palette_materials_and_accent_roles(self):
        """Every palette block owns its own elevation/scrim hue and its own
        accent topology. The JavaScript contract test checks perceptual
        distance; this static row guards ownership and exact uniqueness in the
        served stylesheet."""
        css = (check.ROOT / "internal/web/static/css/themes.css").read_text(encoding="utf-8")
        css = re.sub(r"/\*.*?\*/", "", css, flags=re.S)
        blocks = {}
        for theme, mode, body in re.findall(
                r'\[data-theme="([^"]+)"\]\[data-mode="([^"]+)"\]\s*\{([^}]*)\}', css):
            blocks[(theme, mode)] = dict(
                (name, value.strip()) for name, value in
                re.findall(r"(--[a-z0-9-]+)\s*:\s*([^;]+);", body))
        themes = sorted({theme for theme, _ in blocks})
        self.assertEqual(len(themes), 8)
        self.assertEqual(len(blocks), 16)
        for key, declarations in blocks.items():
            for name in ("--shadow-rgb", "--veil-rgb"):
                self.assertIn(name, declarations, key)
            for name in ("--accent", "--accent2", "--cyan"):
                self.assertRegex(declarations.get(name, ""), r"^#[0-9a-fA-F]{6}$", key)
        for mode in ("black", "clear"):
            for role in ("--accent", "--accent2", "--cyan"):
                values = [blocks[(theme, mode)][role] for theme in themes]
                self.assertEqual(len(set(values)), len(themes), (mode, role))
        # A rail equal to panel2 erases the panel/rail hierarchy. Contrast is
        # the documented maximum-separation exception.
        surface_roles = ("--bg", "--panel", "--panel2", "--rail", "--border", "--border2")
        for mode in ("black", "clear"):
            for theme in themes:
                if theme == "contrast":
                    continue
                self.assertTrue(all(role in blocks[(theme, mode)] for role in surface_roles),
                                (theme, mode))
                values = [blocks[(theme, mode)][role] for role in surface_roles]
                self.assertEqual(len(set(values)), len(values), (theme, mode))
        for role in ("--shadow-rgb", "--veil-rgb"):
            values = [blocks[(theme, "clear")][role] for theme in themes]
            self.assertEqual(len(set(values)), len(themes), ("clear", role))
        for mode in ("black", "clear"):
            fallback = re.search(rf'\[data-mode="{mode}"\]\s*\{{([^}}]*)\}}', css)
            self.assertIsNotNone(fallback)
            declarations = dict(
                (name, value.strip()) for name, value in
                re.findall(r"(--[a-z0-9-]+)\s*:\s*([^;]+);", fallback.group(1)))
            self.assertIn("--veil-rgb", declarations)
            self.assertIn("--shadow-rgb", declarations)
            if mode == "clear":
                for name in ("--veil", "--veil-strong", "--veil-soft"):
                    self.assertRegex(declarations.get(name, ""),
                                     r"^rgba\(var\(--veil-rgb\),\s*[0-9.]+\)$")

    def test_dashboard_side_tabs_and_nested_retry_ink(self):
        """Decorative side-tab borders and the nested err pill are design
        invariants the antipattern detector and the contrast contract also
        guard. Pin them in the served stylesheets so neither a detector-only
        pass nor a browser-only pass owns the rule."""
        css = "\n".join(
            path.read_text(encoding="utf-8")
            for path in sorted((check.ROOT / "internal/web/static/css").glob("*.css")))
        css = re.sub(r"/\*.*?\*/", "", css, flags=re.S)
        side_tabs = re.findall(
            r"border-left:\s*([2-9][0-9]*)px\s+solid\s+(?!transparent)([^;]+);", css)
        self.assertEqual(side_tabs, [])
        nested = re.search(r"tr\.retry-sub:hover td \.pill\.err\s*\{([^}]*)\}", css)
        self.assertIsNotNone(nested)
        self.assertIn("color: var(--err-text);", nested.group(1))

    def test_gzip_corpus_assembly_reaches_root_and_deploy(self):
        """The perimeter's corpus half, pinned: gzip_corpus must feed the
        choke-point detector every tracked .go file outside tests, including
        a root-level file (version.go) and a deploy/ file (the synthetic
        pair the unit rows already use). A revert of the assembly to a
        narrower directory-prefix filter reddens here even though every
        detector unit row stays green - the unit rows feed synthetic pairs
        directly and never see the assembly."""
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            names = [
                "version.go", "cmd/proxy/main.go", "deploy/sidecar/main.go",
                "tests/_go/internal/web/web.go", "binary.go", "invalid.go", "notes.txt",
            ]
            for name in names[:4]:
                path = root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text("package x\n", encoding="utf-8")
            (root / "binary.go").write_bytes(b"\0package x\n")
            (root / "invalid.go").write_bytes(b"\xffpackage x\n")
            (root / "notes.txt").write_text("not go\n", encoding="utf-8")
            self.assertEqual([name for name, _ in check.gzip_corpus(root, names)],
                             ["version.go", "cmd/proxy/main.go", "deploy/sidecar/main.go"])

    def test_check_assembles_detector_corpus_through_gzip_corpus(self):
        """The perimeter's wiring half, pinned: check() must assemble the
        choke-point detector's corpus by CALLING gzip_corpus. The corpus
        unit row pins the filter's reach; this row pins the call site, so
        a check() that inlines a narrower prefix-filtered loop while
        gzip_corpus stays defined reddens here even though every detector
        unit row stays green. The match is textual inside check()'s
        region: a real call satisfies it, and so would call-shaped comment
        text; the argument/result residual (a narrowed argument list or a
        discarded result bypasses it) is recorded in agents/accepts.md."""
        source = (check.ROOT / "tests" / "repository_check.py").read_text(encoding="utf-8")
        start = source.index("def check(")
        end = source.index("\ndef ", start)
        self.assertRegex(source[start:end], r"\bgzip_corpus\s*\(",
                         "check() no longer assembles the detector corpus through gzip_corpus")

    def test_artifact_gzip_choke_point_detector(self):
        good = [
            ("cmd/proxy/log.go", '\tzw := proxy.NewArtifactGzipWriter(ew)\n'),
            ("internal/proxy/debug.go", '\tzw := NewArtifactGzipWriter(&compressed)\n'),
        ]
        self.assertEqual(check.artifact_gzip_choke_point_errors(good), [])
        # R8-C10: a multi-line block comment must keep its line count, so a
        # construction reported after it still names the line the source has
        # it on (the helper collapses the comment to newlines, not to nothing).
        self.assertEqual(check.artifact_gzip_choke_point_errors(good + [
            ("deploy/x.go", "/* banner\nsecond line\nthird line */\npackage deploy\n\n"
                            "func save(w io.Writer) {\n\tzw := gzip.NewWriter(w)\n}\n")]), [
            "deploy/x.go:7: direct compress/gzip writer construction - the only codec "
            "owners are internal/proxy/gzip.go (saved artifacts) and internal/web/gzip.go "
            "(the dashboard's transit and precomputed representations)"])
        # R6-C11: a call that only a // or /* */ comment mentions is not a
        # wrap; the old substring count reported the owner clean.
        for comment in ('// zw := proxy.NewArtifactGzipWriter(ew)\n',
                        '/* zw := proxy.NewArtifactGzipWriter(ew) */\n',
                        'zw := proxy.OldWriter(ew) // NewArtifactGzipWriter(ew)\n'):
            with self.subTest(comment=comment):
                self.assertEqual(check.artifact_gzip_choke_point_errors(
                    [(ARTIFACT_GZIP_OWNER, comment), good[1]]), [
                    "cmd/proxy/log.go: the NewArtifactGzipWriter artifact choke point is gone - "
                    "every artifact download must cross the one shared gzip artifact writer"])
        # A comment marker inside a string literal is literal text, not a
        # comment: the real wrap before it still counts.
        self.assertEqual(check.artifact_gzip_choke_point_errors([
            (ARTIFACT_GZIP_OWNER,
             'zw := proxy.NewArtifactGzipWriter(ew)\n_ = "// not a comment"\n'),
            good[1]]), [])
        # The capture gate hand-wraps instead of crossing the choke point: the
        # wrap is gone AND the direct construction is banned - one row proves
        # both new failure modes.
        hand_wrapped = good[:1] + [
            ("internal/proxy/debug.go", '\tzw := gzip.NewWriterLevel(&compressed, 2)\n')]
        self.assertEqual(check.artifact_gzip_choke_point_errors(hand_wrapped), [
            "internal/proxy/debug.go: the NewArtifactGzipWriter artifact choke point is gone - "
            "every artifact download must cross the one shared gzip artifact writer",
            "internal/proxy/debug.go: direct compress/gzip writer construction - "
            "NewArtifactGzipWriter is the only saved-artifact construction site"])
        # A duplicated per-branch wrap is drift, never a silent pass.
        duplicated = good[:1] + [
            ("internal/proxy/debug.go",
             '\tzw := NewArtifactGzipWriter(&compressed)\n'
             '\tzw2 := NewArtifactGzipWriter(zw)\n')]
        self.assertEqual(check.artifact_gzip_choke_point_errors(duplicated), [
            "internal/proxy/debug.go: 2 NewArtifactGzipWriter wraps - "
            "the artifact compression gate is one choke point, never a per-branch writer"])
        # The export gate answers the same rules with its own file named.
        self.assertEqual(check.artifact_gzip_choke_point_errors([
            ("cmd/proxy/log.go", '\tzw := gzip.NewWriter(ew)\n'),
            good[1]]), [
            "cmd/proxy/log.go: the NewArtifactGzipWriter artifact choke point is gone - "
            "every artifact download must cross the one shared gzip artifact writer",
            "cmd/proxy/log.go: direct compress/gzip writer construction - "
            "NewArtifactGzipWriter is the only saved-artifact construction site"])
        # Either gate leaving the corpus fails too, never a silent pass.
        self.assertEqual(check.artifact_gzip_choke_point_errors(good[1:]),
                         ["cmd/proxy/log.go: artifact source is not in the checked corpus"])
        self.assertEqual(check.artifact_gzip_choke_point_errors(good[:1]),
                         ["internal/proxy/debug.go: artifact source is not in the checked corpus"])
        self.assertEqual(check.artifact_gzip_choke_point_errors([]), [
            "cmd/proxy/log.go: artifact source is not in the checked corpus",
            "internal/proxy/debug.go: artifact source is not in the checked corpus"])
        # The whole-tree construction ban: a hand-rolled writer in any new
        # source file outside tests is caught with its line, while the two
        # codec owners and test sources are the only clean constructions.
        hand_rolled_tree = good + [
            ("internal/backup/export.go",
             "func save(w io.Writer) {\n"
             "\tzw := gzip.NewWriter(w)\n"
             "\tdefer zw.Close()\n"
             "}\n")]
        self.assertEqual(check.artifact_gzip_choke_point_errors(hand_rolled_tree), [
            "internal/backup/export.go:2: direct compress/gzip writer construction - "
            "the only codec owners are internal/proxy/gzip.go (saved artifacts) "
            "and internal/web/gzip.go (the dashboard's transit and precomputed representations)"])
        # The perimeter reaches every tracked .go file outside tests: a
        # construction in a root-level or deploy/ Go file is caught with the
        # same owner-label wording.
        for name in ("version.go", "deploy/sidecar/main.go"):
            self.assertEqual(check.artifact_gzip_choke_point_errors(good + [
                (name, "func save(w io.Writer) {\n\tzw := gzip.NewWriterLevel(w, 2)\n}\n")]), [
                name + ":2: direct compress/gzip writer construction - "
                "the only codec owners are internal/proxy/gzip.go (saved artifacts) "
                "and internal/web/gzip.go (the dashboard's transit and precomputed representations)"])
        # R7-C16: a construction that only a comment or a string literal
        # mentions is not a construction; the whole-tree scan reads the same
        # comment-stripped text as the owner scan.
        for text in ("// w := gzip.NewWriter(z)\n", '_ = "gzip.NewWriter(z)"\n',
                     '/* w := gzip.NewWriterLevel(z, 2) */\n'):
            with self.subTest(text=text):
                self.assertEqual(check.artifact_gzip_choke_point_errors(
                    good + [("deploy/x.go", text)]), [])
        clean_constructions = good + [
            ("internal/proxy/gzip.go", "\tzw, err := gzip.NewWriterLevel(w, artifactGzipLevel)\n"),
            ("internal/web/gzip.go", "\twriter, err := gzip.NewWriterLevel(nil, dashboardGzipLevel)\n"),
            ("tests/_go/internal/web/web.go", "\twriter, err := gzip.NewWriterLevel(&encoded, level.value)\n"),
        ]
        self.assertEqual(check.artifact_gzip_choke_point_errors(clean_constructions), [])
        # The real tree: both gates cross the choke point exactly once, with
        # no direct compress/gzip construction of their own, and the two
        # codec owners are the only direct construction sites - the moved
        # precompute call site stays clean.
        self.assertEqual(check.artifact_gzip_choke_point_errors([
            ("cmd/proxy/log.go",
             (check.ROOT / "cmd/proxy/log.go").read_text(encoding="utf-8")),
            ("internal/proxy/debug.go",
             (check.ROOT / "internal/proxy/debug.go").read_text(encoding="utf-8")),
            ("internal/proxy/gzip.go",
             (check.ROOT / "internal/proxy/gzip.go").read_text(encoding="utf-8")),
            ("internal/web/gzip.go",
             (check.ROOT / "internal/web/gzip.go").read_text(encoding="utf-8")),
            ("internal/web/web.go",
             (check.ROOT / "internal/web/web.go").read_text(encoding="utf-8"))]), [])

    def test_raw_log_capture_detector(self):
        owner = check.LOG_CAPTURE_OWNER
        clean = [("tests/_go/internal/proxy/x.go",
                  "logs, restore := logtest.Capture()\nt.Cleanup(restore)\n")]
        self.assertEqual(check.raw_log_capture_errors(clean), [])
        # R6-C13: a call broken across lines by gofmt's multiline selector
        # form is still a raw installation.
        self.assertEqual(check.raw_log_capture_errors(
            [("tests/_go/cmd/proxy/audit.go", "log.\n\tSetOutput(io.Discard)\n")]),
            [f"tests/_go/cmd/proxy/audit.go:1: raw log.SetOutput - test log "
             f"capture must cross {owner}.Capture, the one synchronized sink owner"])
        # Both raw sink shapes the audit found flag with their line: the
        # strings.Builder audit/restart pattern and the bytes.Buffer pattern.
        for text, line in (
            ("var buf strings.Builder\nlog.SetOutput(&buf)\n", 2),
            ("var logs bytes.Buffer\nprevious := log.Writer()\nlog.SetOutput(&logs)\n", 3),
        ):
            with self.subTest(text=text):
                self.assertEqual(check.raw_log_capture_errors(
                    [("tests/_go/cmd/proxy/audit.go", text)]),
                    [f"tests/_go/cmd/proxy/audit.go:{line}: raw log.SetOutput - test log "
                     f"capture must cross {owner}.Capture, the one synchronized sink owner"])
        # Nested-module native tests are in the same corpus: the global
        # logger race class does not stop at the root module boundary.
        self.assertEqual(check.raw_log_capture_errors(
            [("sdk/mock/host_test.go", "log.SetOutput(io.Discard)\n")]),
            [f"sdk/mock/host_test.go:1: raw log.SetOutput - test log "
             f"capture must cross {owner}.Capture, the one synchronized sink owner"])
        # R7-C17: an aliased import of log is the same installation; the
        # detector resolves the alias before the call scan. A dot import
        # stays unresolved and the docstring says so.
        for text, line in (
            ('import stdlog "log"\nstdlog.SetOutput(&b)\n', 2),
            ('import (\n\t"io"\n\txlog "log"\n)\nxlog.\n\tSetOutput(io.Discard)\n', 5),
            # R8-C9: a trailing comment on the aliased import must not hide
            # the alias from the detector (fail-open for the gate), in
            # either comment form.
            ('import xlog "log" // reason\nxlog.SetOutput(io.Discard)\n', 2),
            ('import xlog "log" /* reason */\nxlog.SetOutput(io.Discard)\n', 2),
            # R10-C12: a block comment followed by a line comment is a run
            # of trailing comments, not one comment plus code.
            ('import xlog "log" /* reason */ // note\nxlog.SetOutput(io.Discard)\n', 2),
        ):
            with self.subTest(text=text):
                self.assertEqual(check.raw_log_capture_errors(
                    [("tests/_go/internal/proxy/x.go", text)]),
                    [f"tests/_go/internal/proxy/x.go:{line}: raw log.SetOutput - test log "
                     f"capture must cross {owner}.Capture, the one synchronized sink owner"])
        self.assertIn("dot import", check.raw_log_capture_errors.__doc__)

    @unittest.skipUnless(shutil.which("git"), "git is required for the source inventory")
    def test_real_tree_has_no_raw_log_capture(self):
        # Every relocated test and nested-module native test crosses the
        # shared synchronized owner; a reintroduced raw sink reddens here.
        _, names = check.source_inventory(check.ROOT)
        self.assertEqual(check.raw_log_capture_errors(
            check.log_capture_corpus(check.ROOT, names)), [])

    def test_log_capture_corpus_assembly(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            names = [
                "tests/_go/internal/proxy/x.go",
                "sdk/mock/host_test.go",
                "demo-plugins/dashboard-focus/focus_test.go",
                "internal/logging/logtest/logtest.go",
                "sdk/mock/host.go",
                "tests/python/repository.py",
                "binary.go",
            ]
            for name in names[:3]:
                path = root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text("package x\n", encoding="utf-8")
            (root / "binary.go").write_bytes(b"\0package x\n")
            self.assertEqual([name for name, _ in check.log_capture_corpus(root, names)],
                             ["tests/_go/internal/proxy/x.go",
                              "sdk/mock/host_test.go",
                              "demo-plugins/dashboard-focus/focus_test.go"])

    def test_check_assembles_detector_corpus_through_log_capture_corpus(self):
        source = (check.ROOT / "tests" / "repository_check.py").read_text(encoding="utf-8")
        start = source.index("def check(")
        end = source.index("\ndef ", start)
        self.assertRegex(source[start:end], r"\blog_capture_corpus\s*\(",
                         "check() no longer assembles the raw-capture detector corpus "
                         "through log_capture_corpus")
        self.assertRegex(source[start:end], r"\braw_log_capture_errors\s*\(",
                         "check() no longer runs the raw-capture detector")

    @unittest.skipUnless(shutil.which("git"), "git is required for the tracked-binary probe")
    def test_tracked_plugin_binary_detector(self):
        # GAP8: .gitignore prevents normal adds only; a force-add tracks a
        # producer binary silently. The fixture proves the mechanism (the
        # force-add succeeds despite the ignore rule) and the detector
        # reddens on it.
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            env = check.git_environment()
            subprocess.run(["git", "-c", "init.defaultBranch=check", "init", "--quiet", str(root)],
                           env=env, capture_output=True, text=True, check=True)
            self.assertEqual(check.tracked_plugin_binary_errors(root), [])
            (root / ".gitignore").write_text("*.wasm\n*.mvplugin\n", encoding="utf-8")
            (root / "module.wasm").write_bytes(b"\0asm")
            (root / "demo.mvplugin").write_bytes(b"PK")
            subprocess.run(["git", "-C", str(root), "add", ".gitignore"],
                           env=env, capture_output=True, check=True)
            forced = subprocess.run(["git", "-C", str(root), "add", "-f", "module.wasm"],
                                    env=env, capture_output=True, text=True)
            self.assertEqual(forced.returncode, 0, "the force-add mechanism changed")
            self.assertEqual(check.tracked_plugin_binary_errors(root),
                             ["module.wasm: tracked plugin binary - producer output is never source"])
        # A checkout whose index cannot be read raises: the probe's failure
        # answer must never equal its clean answer.
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / ".git").mkdir()
            (root / ".git" / "index").write_bytes(b"\x00\xffnot an index")
            with self.assertRaisesRegex(RuntimeError, "git tracked listing failed"):
                check.tracked_plugin_binary_errors(root)
        # Outside a checkout there is no index: the probe answers clean.
        with tempfile.TemporaryDirectory() as temp:
            self.assertEqual(check.tracked_plugin_binary_errors(Path(temp)), [])

    def test_plugin_binary_ignore_probes_cover_every_demo(self):
        # GAP8: the ignore probes were asymmetric (one demo listed). Derive
        # the expected probes from every tracked declaration so a new demo
        # module cannot hide its binaries from the publication check.
        declarations = sorted((check.ROOT / "demo-plugins").glob("*/plugin.json"))
        self.assertTrue(declarations, "no demo declarations discovered")
        for declaration in declarations:
            demo = declaration.parent.name
            document = json.loads(declaration.read_text(encoding="utf-8"))
            for name in (f"demo-plugins/{demo}/module.wasm",
                         f"demo-plugins/{demo}/{document['id']}.mvplugin"):
                with self.subTest(name=name):
                    self.assertIn(name, check.IGNORED_PATHS)

    @unittest.skipUnless(shutil.which("git"), "git is required for the tracked listing")
    def test_real_tree_tracks_no_plugin_binary(self):
        self.assertEqual(check.tracked_plugin_binary_errors(check.ROOT), [])


class PublishedContracts(unittest.TestCase):
    """Pin hand-written publication and access summaries to their owners."""

    def read(self, name):
        return (check.ROOT / name).read_text(encoding="utf-8")

    @staticmethod
    def _figure_section(text, heading):
        """Return the section the heading opens, up to the next heading of the
        same or higher level; the whole text when heading is None."""
        if heading is None:
            return text
        level = len(heading) - len(heading.lstrip("#"))
        start = text.index(heading)
        rest = text[start + len(heading):]
        following = re.search(rf"(?m)^#{{1,{level}}}\s", rest)
        return heading + rest[:following.start()] if following else heading + rest

    @classmethod
    def _figure_paragraphs(cls, text):
        """Yield the prose paragraphs of a section, whitespace-collapsed. A
        fenced block, a table row, a heading or a shell or source line ends
        the paragraph, so figures are read from prose and list items only."""
        paragraph = []
        fenced = False
        for line in text.split("\n"):
            stripped = line.strip()
            if stripped.startswith("```"):
                fenced = not fenced
                if paragraph:
                    yield " ".join(paragraph)
                paragraph = []
                continue
            if fenced:
                continue
            if stripped.startswith(("|", "#", "$ ", "go ", "python3 ", "git ", "npm ", "sha", "import ", "func ", "package ", "http")):
                if paragraph:
                    yield " ".join(paragraph)
                paragraph = []
                continue
            if not stripped:
                if paragraph:
                    yield " ".join(paragraph)
                paragraph = []
                continue
            paragraph.append(stripped)
        if paragraph:
            yield " ".join(paragraph)

    @staticmethod
    def _figure_errors(path, body, rows, sources):
        """Return the census lines of one section: a figure no row covers is
        unregistered, and a row that covers no figure is stale.

        Each candidate is carried by the sentence it sits in, so a figure
        that repeats in one document under different owners (32 MiB is the
        archive cap and a factor of two sums) is told apart by its context.
        A code span becomes a sentinel the figure patterns refuse, so an
        identifier or a shift such as 1<<20 is never read as a figure. A row
        covers a candidate only when one of the row's matches in the
        sentence spans the candidate's own match (R10-C4): a sentence
        holding two figures is not covered for both by the row that names
        one of them. `rows` is (compiled figure, kind, owner, figure)."""
        candidates = []
        for paragraph in PublishedContracts._figure_paragraphs(body):
            prose = re.sub(r"`[^`]*`", "\x00", paragraph)
            for sentence in re.split(r"(?<=[.!?])\s+(?=[A-Z`\"(\[])", prose):
                for pattern in (FIGURE_DIGIT, FIGURE_WORD):
                    for match in pattern.finditer(sentence):
                        candidates.append((match.group(0), sentence, match.start(), match.end()))

        def covers(row, sentence, start, end):
            return any(m.start() <= start and end <= m.end() for m in row.finditer(sentence))

        errors = []
        for figure, sentence, start, end in candidates:
            if not any(covers(row, sentence, start, end) for row, _, _, _ in rows):
                errors.append(f"{path}: unregistered figure {figure!r} (add its pin or declare it not a server fact)")
        for row, kind, owner, figure in rows:
            if not any(covers(row, sentence, start, end) for _, sentence, start, end in candidates):
                errors.append(f"stale registry entry {path} {figure!r}")
            elif kind == "pinned" and not re.search(rf"(?m)^func {re.escape(owner)}\(", sources):
                errors.append(f"{path}: figure {figure!r} names a missing test {owner}")
        return errors

    def test_plugin_document_figures_are_registered(self):
        """Every numeric claim in the plugin documents is either pinned by a
        Go test or declared not to be a server value (R9-C2's class). A
        figure is a number or number word followed by a unit noun
        _FIGURE_UNITS names; a count stating a server value under a new noun
        gets its noun added there. The census owns completeness: a new
        figure in scope is red until it is
        registered, and a registry row that matches nothing is red, so a
        deleted or reworded figure cannot leave a dead row. A pinned row must
        name a test that exists under tests/_go."""
        sources = "\n".join(path.read_text(encoding="utf-8")
                            for path in sorted((check.ROOT / "tests/_go").rglob("*.go")))
        registered = {}
        for path, figure, kind, owner in FIGURE_REGISTRY:
            registered.setdefault(path, []).append((re.compile(figure), kind, owner, figure))
        errors = []
        for path, heading in FIGURE_SCOPE:
            body = self._figure_section(self.read(path), heading)
            rows = registered.pop(path, [])
            errors.extend(self._figure_errors(path, body, rows, sources))
        for path, rows in registered.items():
            errors.extend(f"stale registry entry {path} {figure!r}" for _, _, _, figure in rows)
        self.assertEqual(errors, [])

    def test_figure_census_covers_each_figure_on_its_own(self):
        """One registered figure in a sentence does not register the others
        (R10-C4). Before the span rule a row matching the whole sentence
        accepted any second figure beside it."""
        sentence = ("The upload budget is the 32 MiB archive cap plus the named 1 MiB multipart overhead.\n")
        rows = [(re.compile(r"the 32 MiB archive cap plus"), "pinned", "TestAdminPluginContainersGuideMatchesOwners", "the 32 MiB archive cap plus"),
                (re.compile(r"the named 1 MiB multipart overhead"), "pinned", "TestAdminPluginContainersGuideMatchesOwners", "the named 1 MiB multipart overhead")]
        sources = "func TestAdminPluginContainersGuideMatchesOwners(t *testing.T) {\n"
        self.assertEqual(self._figure_errors("docs/containers.md", sentence, rows, sources), [])
        changed = sentence.replace("the 32 MiB archive cap", "the 64 MiB archive cap")
        self.assertEqual(self._figure_errors("docs/containers.md", changed, rows, sources),
                         ["docs/containers.md: unregistered figure '64 MiB' (add its pin or declare it not a server fact)",
                          "stale registry entry docs/containers.md 'the 32 MiB archive cap plus'"])
        # A row that names only one of two figures leaves the other unregistered.
        self.assertEqual(self._figure_errors("docs/containers.md", sentence, rows[1:], sources)[0],
                         "docs/containers.md: unregistered figure '32 MiB' (add its pin or declare it not a server fact)")
        # A row that overlaps a figure without spanning it does not cover it.
        partial = [(re.compile(r"16 x 32"), "pinned", "TestAdminPluginContainersGuideMatchesOwners", "16 x 32")]
        self.assertIn("docs/containers.md: unregistered figure '32 MiB' (add its pin or declare it not a server fact)",
                      self._figure_errors("docs/containers.md", "The budget is 16 x 32 MiB for guests.\n", partial, sources))

    @staticmethod
    def _figure_mutated(document, section_start, figure):
        """Return the document with the first match of the compiled row
        figure changed to a different value: a digit run plus one, or the
        next word in the number-word table. The row is located in the
        whitespace-collapsed section (a figure may wrap across lines) and
        the change is spliced into the original text, so nothing but the
        number differs. None when the row matches nothing in the section or
        holds no number the gate knows how to change."""
        collapsed = re.sub(r"\s+", " ", document[section_start:])
        match = figure.search(collapsed)
        if not match:
            return None
        number = FIGURE_DIGIT.search(collapsed, match.start(), match.end())
        if number:
            changed = str(int(number.group(1).replace("_", "").replace(",", "")) + 1)
        else:
            number = FIGURE_WORD.search(collapsed, match.start(), match.end())
            if not number or number.group(1) == _NUMBER_WORDS[-1]:
                return None
            changed = _NUMBER_WORDS[_NUMBER_WORDS.index(number.group(1)) + 1]
        start = PublishedContracts._collapsed_offset(document, section_start, number.start(1))
        end = PublishedContracts._collapsed_offset(document, start, number.end(1) - number.start(1))
        return document[:start] + changed + document[end:]

    @staticmethod
    def _collapsed_offset(document, start, collapsed):
        """Return the offset in the document that is `collapsed` characters
        of the whitespace-collapsed text after `start`; a run of whitespace
        is one collapsed character."""
        seen = 0
        position = start
        while seen < collapsed:
            if document[position].isspace():
                if position == start or not document[position - 1].isspace():
                    seen += 1
                position += 1
            else:
                seen += 1
                position += 1
        return position

    def test_figure_mutation_changes_only_the_number_or_refuses(self):
        """The mutation gate fails closed (R10-C1): a row whose figure the
        gate cannot find or change is reported as "cannot mutate", never as
        a pass. The mutation itself changes the number and nothing else, so
        a red result is owed to the figure and not to a reflowed section."""
        document = "Intro.\n\nThe inbox refuses more than 16 entries of\nany kind here.\n"
        self.assertEqual(self._figure_mutated(document, 0, re.compile(r"than 16 entries")),
                         "Intro.\n\nThe inbox refuses more than 17 entries of\nany kind here.\n")
        self.assertEqual(self._figure_mutated("has six capabilities.", 0, re.compile(r"six capabilities")),
                         "has seven capabilities.")
        # "any kind here" is present in the fixture and holds no number: the
        # found-but-unchangeable refusal. The absent rows above leave through
        # a different branch, so on their own they never reach it.
        for row in (r"the 99 MiB archive cap plus", r"sixteen entries", r"the 32 MiB", r"any kind here"):
            with self.subTest(row=row):
                self.assertIsNone(self._figure_mutated(document, 0, re.compile(row)))
        # A figure whose only number word is the last word of the table has
        # no next word and is refused the same way.
        self.assertIsNone(self._figure_mutated("holds sixteen entries.", 0, re.compile(r"sixteen entries")))
        # The section window bounds the search: the same row spelled before
        # the scoped heading is not the row's target (docs/mcp.md states its
        # band in the preamble and again inside the scoped section).
        scoped = "It holds 16 entries up front.\n\n## Scope\nIt holds 16 entries here.\n"
        window = scoped.index("## Scope")
        self.assertEqual(self._figure_mutated(scoped, window, re.compile(r"It holds 16 entries")),
                         "It holds 16 entries up front.\n\n## Scope\nIt holds 17 entries here.\n")

    @unittest.skipUnless(os.environ.get("MILLIVOLT_FIGURE_MUTATION") == "1",
                         "set MILLIVOLT_FIGURE_MUTATION=1 to run the figure mutation gate")
    def test_plugin_document_pins_are_load_bearing(self):
        """A pinned census row is accepted only when its named test reads the
        figure. The census cannot tell a row that names a test which never
        opens the document (R10-C1), so this gate changes the figure in a
        scratch copy of the tree and requires the named test to fail. A row
        the gate cannot find or change is an error, never a pass."""
        env = check.git_environment()
        head = subprocess.run(["git", "rev-parse", "HEAD"], cwd=check.ROOT, env=env,
                              capture_output=True, text=True)
        self.assertEqual(head.returncode, 0, head.stderr)
        dirty = subprocess.run(["git", "status", "--porcelain"], cwd=check.ROOT, env=env,
                               capture_output=True, text=True)
        self.assertEqual(dirty.returncode, 0, dirty.stderr)
        self.assertEqual(dirty.stdout, "", "the figure mutation gate needs a clean tree")
        started = time.monotonic()
        results = []
        scratch = Path(tempfile.mkdtemp(prefix="millivolt-figure-gate-"))
        try:
            cloned = subprocess.run(["git", "clone", "--quiet", "--no-hardlinks", str(check.ROOT), "tree"],
                                    cwd=scratch, env=env, capture_output=True, text=True)
            self.assertEqual(cloned.returncode, 0, cloned.stderr)
            tree = scratch / "tree"
            cloned_head = subprocess.run(["git", "rev-parse", "HEAD"], cwd=tree, env=env,
                                         capture_output=True, text=True)
            self.assertEqual(cloned_head.stdout.strip(), head.stdout.strip())
            self._mutation_sweep(tree, FIGURE_REGISTRY, results, env)
        finally:
            shutil.rmtree(scratch, ignore_errors=True)
        print(f"\nfigure mutation gate: {len(results)} pinned rows in {time.monotonic() - started:.1f}s")
        for line in results:
            print("  " + line)
        self.assertEqual([line for line in results if not line.startswith("RED")], [],
                         "pinned rows that are not proven load bearing (RED): the named test "
                         "does not read the figure (GREEN), or the gate could not run (ERROR, cannot mutate)")

    def _mutation_sweep(self, tree, registry, results, env):
        """Run the gate over one registry in one scratch tree, appending one
        result line per pinned row."""
        for path, figure, kind, owner in registry:
            if kind != "pinned":
                continue
            scope = dict(FIGURE_SCOPE)[path]
            document = (tree / path).read_text(encoding="utf-8")
            start = 0 if scope is None else document.index(scope)
            mutated = self._figure_mutated(document, start, re.compile(figure))
            if mutated is None:
                results.append(f"cannot mutate {path} {figure!r}")
                continue
            (tree / path).write_text(mutated, encoding="utf-8")
            results.append(self._mutation_run(tree, path, figure, owner, env))
            subprocess.run(["git", "checkout", "--", path], cwd=tree, env=env, capture_output=True, check=True)

    @staticmethod
    def _mutation_run(tree, path, figure, owner, env):
        """Run the named test in the scratch tree; non-zero is the proof that
        the test reads the figure."""
        # The package is the one that declares the named test under tests/_go.
        declaring = None
        for source in sorted((tree / "tests/_go").rglob("*.go")):
            if re.search(rf"(?m)^func {re.escape(owner)}\(", source.read_text(encoding="utf-8")):
                declaring = source.parent.relative_to(tree / "tests/_go").as_posix()
                break
        if declaring is None:
            return f"cannot mutate {path} {figure!r}: no package declares {owner}"
        package = "./" + declaring + "/"
        command = ["python3", "-B", "-m", "tests.go", "test", "-mod=readonly", "-count=1",
                   "-run", "^" + owner + "$", package]
        # Each invocation re-proves package parity, so one row costs about
        # two to three seconds; the gate runs once in core.
        run = subprocess.run(command, cwd=tree, env=env, capture_output=True, text=True)
        # Only the named test's own failure line is a proof. A non-zero exit
        # without it is a runner error (a broken build, a selection that
        # matched nothing) and must not pass for a reading test.
        if re.search(rf"(?m)^--- FAIL: {re.escape(owner)} ", run.stdout):
            return f"RED {path} {figure!r} -> {owner}"
        if run.returncode:
            # The overlay runner prints its own refusals (a failed package
            # discovery, a broken build) on stderr, so stderr is read first.
            reason = (run.stderr.strip() or run.stdout.strip()).splitlines()[-1:]
            return f"ERROR {path} {figure!r} -> {owner}: {reason}"
        return f"GREEN {path} {figure!r} -> {owner}"

    def test_figure_mutation_error_line_carries_the_runner_reason(self):
        """The gate's ERROR line names why the runner could not prove a row
        (R11-C1). The overlay runner prints its refusals on stderr, so a
        broken build in the scratch tree used to read "ERROR <row>: []" and
        the operator's failure log named neither the file nor the cause."""
        tree = Path(self.enterContext(tempfile.TemporaryDirectory()))
        owner = "TestReasonOwner"
        package = tree / "tests/_go/internal/x"
        package.mkdir(parents=True)
        (package / "owner.go").write_text(f"func {owner}(t *testing.T) {{}}\n", encoding="utf-8")
        for name, stdout, stderr, want in (
            ("stderr", "", "Go checks: Go test selection listing failed: syntax error",
             "Go checks: Go test selection listing failed: syntax error"),
            ("stdout", "listing failed: no tests to run\n", "", "listing failed: no tests to run"),
            # stderr wins when the runner printed on both streams.
            ("both", "ok  	example/x	0.1s\n", "package discovery failed",
             "package discovery failed"),
        ):
            with self.subTest(stream=name):
                run = subprocess.CompletedProcess([], 1, stdout, stderr)
                with patch.object(subprocess, "run", return_value=run):
                    line = self._mutation_run(tree, "docs/x.md", "16 entries", owner, {})
                self.assertEqual(line, f"ERROR docs/x.md '16 entries' -> {owner}: ['{want}']")
        # The reason is one line: the last one the runner printed.
        run = subprocess.CompletedProcess([], 1, "", "first\nsecond\nthird\n")
        with patch.object(subprocess, "run", return_value=run):
            line = self._mutation_run(tree, "docs/x.md", "16 entries", owner, {})
        self.assertTrue(line.endswith(": ['third']"), line)

    def test_image_tags_name_the_cut_revision(self):
        workflow = self.read(".github/workflows/check.yml")
        publish = workflow.split("\n  publish:\n", 1)[1].split("\n  publish-testing:\n", 1)[0]
        meta = publish.split("- name: Define image tags and labels", 1)[1].split("- uses:", 1)[0]
        tags = meta.split("tags: |", 1)[1].split("labels:", 1)[0]
        # The sha tag and OCI revision label must name the revision this run
        # actually built. The version bump belongs to the promotion PR, so the
        # cut step never creates a commit after the triggering SHA.
        self.assertIn("type=raw,value=sha-${{ steps.cut.outputs.revision }}", tags)
        self.assertNotRegex(tags, r"(?m)^\s*type=sha\b")
        self.assertIn("org.opencontainers.image.revision=${{ steps.cut.outputs.revision }}", meta)
        self.assertIn("build-args: REVISION=${{ steps.cut.outputs.revision }}", publish)

        operations = self.read("docs/containers.md")
        section = operations.split("## Versions and images", 1)[1].split("\n## ", 1)[0]
        rows = dict(re.findall(r"^\| `([^`]+)` \| (.*?) \|$", section, re.M))
        self.assertIn("merged promotion PR", rows["main"])
        self.assertNotIn("development", rows["main"])
        self.assertIn("non-prerelease release", rows["latest"])
        self.assertIn("merged promotion PR", rows["latest"])
        self.assertIn("cut revision", rows["sha-<full commit>"])
        self.assertIn("built", rows["sha-<full commit>"])

        contributing = re.sub(r"\s+", " ", self.read("CONTRIBUTING.md"))
        # The sentence case guide may start the sentence with "A"; pin the
        # phrase itself rather than its leading article.
        self.assertIn("merged-pr event carries the exact merge commit", contributing.lower())
        self.assertIn("The release `publish` job waits for `required`", contributing)
        self.assertIn("The `publish-testing` job waits for `static`, `unit`, `browser` "
                      "and `container`", contributing)
        self.assertRegex(contributing, r"`main`, `sha-\*`, `version` and \(for non-prereleases\) `latest`")
        self.assertIn("`main` and `latest` exclude prereleases", contributing)

    def test_contributing_requires_an_immediate_commit_per_fix(self):
        contributing = re.sub(r"\s+", " ", self.read("CONTRIBUTING.md"))
        # Review and multi-agent rounds produce fixes, not one deferred commit.
        self.assertIn("Commit each completed fix locally as soon as its targeted check passes",
                      contributing)
        self.assertIn("do not hold those edits in the working tree until the end", contributing)
        self.assertIn("do not squash several findings into one final commit", contributing)

    def test_push_gate_snippet_names_the_unit_job_commands(self):
        """The push-gate procedure names the same commands the gate owners
        run, derived from the CI unit-job owner so the snippet cannot drift
        back to a core-only gate (R2-C32)."""
        from .dev_scripts import promote_gate_commands
        contributing = self.read("CONTRIBUTING.md")
        section = contributing.split("### Push gate", 1)[1]
        section = re.split(r"\n#{2,3} ", section, maxsplit=1)[0]
        for command in promote_gate_commands():
            self.assertRegex(section, r"(?m)^" + re.escape(command) + r"$")
        checks = contributing.split("## Checks", 1)[1]
        checks = re.split(r"\n#{2,3} ", checks, maxsplit=1)[0]
        self.assertIn("scripts/check.sh demos", checks)

    def test_gallery_recapture_workflow_matches_the_generated_config(self):
        """The canonical recapture must stage both demo modules before capture.

        The public example disables plugins, so the old command could not reach
        the plugin scenes. Plugin scratch paths come from the generated capture
        config's owner; the docs must not grow a second copy. Shell syntax and
        ordering are part of the contract, not just the presence of a few names.
        """
        from scripts.gallery.capture_config import OVERLAYS

        contributing = self.read("CONTRIBUTING.md")
        parts = contributing.split("## Documentation screenshots\n", 1)
        self.assertEqual(2, len(parts), "Documentation screenshots section is missing")
        section = parts[1].split("\n## ", 1)[0]
        blocks = re.findall(r"```(?:sh|bash)\n(.*?)\n```", section, re.S)
        self.assertTrue(blocks, "the recapture workflow has no shell block")
        block = "\n\n".join(blocks)

        required = (
            "scripts/gallery/capture.yaml", "scripts.gallery.capture_config --check",
            "yaml.safe_load", "MILLIVOLT_OPERATOR_TOKEN", "DEV_COPY_DB=redacted",
            'export DEV_DB="/tmp/millivolt/millivolt-dev-gallery-${DEV_PORT}.db"',
            "ln -s /home/jadorais/millivolt/proxy.db proxy.db",
            "git check-ignore -q proxy.db", "scripts/check.sh demos", "cmd/pluginpkg",
            "demo-plugins/dashboard-focus", "demo-plugins/opencode-usage-limits",
            "-save-key", "PLUGIN_DIR/dashboard-focus.mvplugin", "mkdir \"$PLUGIN_INBOX_DIR\"",
            "scripts/dev.sh up", '{"action":"pin"}',
            '-X POST "http://${DEV_HOST}:${DEV_PORT}/admin/plugins"',
            '-X POST "http://${DEV_HOST}:${DEV_PORT}/admin/plugins/install"',
            "Authorization: Bearer ${MILLIVOLT_OPERATOR_TOKEN}", '-F "file=@',
            "--docs-history docs/images",
            "cleanup()", "trap cleanup EXIT", "scripts/dev.sh stop", "rm -f -- proxy.db",
            "DEV_DB-shm", "DEV_DB-wal", "DEV_DB.redaction", "PLUGIN_LOCK_FILE",
            "PLUGIN_INBOX_DIR", "rm -rf -- \"$scratch\"",
            # The cleanup guard: the occupied-path refusal, each ownership
            # flag's assignment after its creation succeeded, and each
            # removal's guard. A cleanup that removed a path it did not
            # create would delete another run's state.
            "gallery scratch path already exists", 'if [ -e "$path" ] || [ -L "$path" ]',
            "plugin_dir_owned=1", "inbox_owned=1", "symlink_owned=1",
            'if [ "$plugin_dir_owned" = 1 ]; then', 'if [ "$inbox_owned" = 1 ]',
            'if [ "$symlink_owned" = 1 ]',
        )
        for token in required:
            with self.subTest(token=token):
                self.assertIn(token, block)
        # "Do not restart before capture." is a one-sentence imperative with
        # no second part to bind, so containment is the strongest check.
        self.assertIn("Do not restart before capture", section)
        self.assert_prose(section, "if the port is occupied", "change `DEV_PORT`", "CONTRIBUTING.md")
        self.assertIn("if the port is occupied, change `DEV_PORT`", section)
        self.assertNotIn("DEV_CONFIG=proxy.example.yaml", section)
        self.assertNotRegex(section, r"\b180(?:81|82)\b")
        self.assertNotRegex(section, r"DEV_PORT\s*=\s*8080\b")

        plugin_paths = {key: value for key, value in OVERLAYS.items()
                        if key.endswith(("_dir", "_file"))}
        self.assertEqual({"plugin_dir", "plugin_lock_file", "plugin_inbox_dir"},
                         set(plugin_paths))
        for path in plugin_paths.values():
            with self.subTest(duplicated_path=path):
                self.assertNotIn(path, section)

        logical_block = block.replace("\\\n", " ")
        builds = re.findall(r"(?m)^[ \t]*go run [^\n]*", logical_block)
        self.assertGreaterEqual(len(builds), 2, "both demo package builds must be documented")
        self.assertIn("-dir demo-plugins/dashboard-focus", builds[0])
        self.assertIn("-save-key", builds[0])
        self.assertIsNone(re.search(r"(?:^|\s)-key(?:\s|=)", builds[0]),
                          "the first build must generate and save the scratch key")
        self.assertIn("-dir demo-plugins/opencode-usage-limits", builds[1])
        self.assertRegex(builds[1], r"(?:^|\s)-key(?:\s|=)")
        self.assertNotIn("-save-key", builds[1])

        ordered = (
            "scripts/check.sh demos", "-save-key", "PLUGIN_DIR/dashboard-focus.mvplugin",
            "scripts/dev.sh up", '{"action":"pin"}', "/admin/plugins/install",
            "--docs-history docs/images",
        )
        positions = [block.index(token) for token in ordered]
        self.assertEqual(positions, sorted(positions),
                         "build, boot adoption, pin, staging and capture must stay ordered")
        self.assertLess(block.index("export MILLIVOLT_OPERATOR_TOKEN"),
                        block.index("scripts/dev.sh up"),
                        "the operator token must be exported before startup")
        self.assertEqual(1, section.count("scripts/dev.sh up"),
                         "a second up would adopt the staged module before capture")
        self.assertNotRegex(section, r"scripts/dev\.sh\s+restart\b")
        self.assertNotIn("/admin/restart", section)

        syntax = subprocess.run(["bash", "-n"], input=block, text=True,
                                capture_output=True, timeout=10, check=False)
        self.assertEqual(0, syntax.returncode, syntax.stderr)

        readme = re.sub(r"\s+", " ", self.read("tests/README.md"))
        self.assertIn("Documentation-history capture additionally requires a validated "
                      "sanitized copy and `scripts/gallery/capture.yaml`", readme)
        self.assertIn("demo plugin preparation and staging", readme)
        self.assertIn("[Documentation screenshots](../CONTRIBUTING.md#documentation-screenshots)",
                      readme)
        self.assertIn("The public example alone is not sufficient.", readme)

    def test_docs_history_capture_keeps_the_request_table_unclipped(self):
        from scripts.gallery import GALLERY
        from scripts.gallery.model import VIEWPORTS

        plate = GALLERY.plate("requests-table")
        self.assertEqual(plate.setup["viewport"], "wide")
        self.assertEqual(plate.setup["require_fit"], "#tbl-requests")
        wide = VIEWPORTS["wide"]
        # The learned columns are content-sized; this width leaves room for
        # font and subpixel variation instead of clipping the published table.
        self.assertEqual((wide.width, wide.height), (2208, 900))
        browser = self.read("tests/browser_check.py")
        self.assertIn('set_viewport_size(viewport("wide"))', browser)
        capture = self.read("tests/docs_capture.py")
        self.assertIn("el.scrollWidth <= el.clientWidth + 2", capture)
        self.assertIn('fit = setup.get("require_fit")', capture)

    @unittest.skipUnless(importlib.util.find_spec("playwright"),
                         "playwright is required to exercise the capture tool")
    def test_capture_run_names_the_plate_it_fails_on(self):
        """A failed capture names its plate and keeps stdout for the summary.

        The capture prints nothing per plate today's tooling can read after a
        failure, and it deletes its staging directory, so a failed run left no
        trace of the plate it died on. The loop that owns the plates reports
        each one on stderr and wraps a failing scene in an error that names it.
        """
        import contextlib
        import io
        import asyncio
        from types import SimpleNamespace
        from unittest.mock import patch

        from .. import docs_capture

        plates = [SimpleNamespace(id="alpha", kind="page"),
                  SimpleNamespace(id="beta", kind="chart")]
        calls = []
        gallery = SimpleNamespace(plates=plates)

        async def failing_scene(page, base, plate, count, staging):
            calls.append(plate.id)
            if plate.id == "beta":
                raise TimeoutError("Locator.screenshot: Timeout 29846ms exceeded.")

        async def no_manifest(*args):
            return None

        stdout, stderr = io.StringIO(), io.StringIO()
        with patch.object(docs_capture, "GALLERY", gallery), \
                patch.object(docs_capture, "_capture", failing_scene), \
                patch.object(docs_capture.manifest, "write", no_manifest), \
                contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            with self.assertRaises(RuntimeError) as raised:
                asyncio.run(docs_capture.run(None, "http://127.0.0.1:1", Path("/nonexistent"), 1))

        self.assertEqual(calls, ["alpha", "beta"])
        self.assertIn("plate 2/2 beta (chart) failed: TimeoutError", str(raised.exception))
        self.assertIn("Locator.screenshot: Timeout 29846ms exceeded.", str(raised.exception))
        self.assertEqual(stdout.getvalue(), "")
        self.assertIn("capturing 1/2 alpha (page)", stderr.getvalue())
        self.assertIn("captured  1/2 alpha", stderr.getvalue())
        self.assertIn("capturing 2/2 beta (chart)", stderr.getvalue())
        self.assertNotIn("captured  2/2 beta", stderr.getvalue())

        # A plate whose scene succeeded but collected a console error is
        # refused by the errors check, so it is never reported as captured:
        # the errors check owns the plate before the progress line does, and
        # it reads the errors the scene itself collected, not an earlier list.
        errors = []
        scenes = []

        async def erroring_scene(page, base, plate, count, staging):
            scenes.append(plate.id)
            errors.append("console error: Uncaught (in promise) x")

        stdout, stderr = io.StringIO(), io.StringIO()
        with patch.object(docs_capture, "GALLERY", SimpleNamespace(plates=plates[:1])), \
                patch.object(docs_capture, "_capture", erroring_scene), \
                patch.object(docs_capture.manifest, "write", no_manifest), \
                contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            with self.assertRaises(RuntimeError) as raised:
                asyncio.run(docs_capture.run(None, "http://127.0.0.1:1", Path("/nonexistent"), 1, errors))

        self.assertEqual(scenes, ["alpha"])
        self.assertIn("console error: Uncaught (in promise) x", str(raised.exception))
        self.assertIn("capturing 1/1 alpha (page)", stderr.getvalue())
        self.assertNotIn("captured  1/1 alpha", stderr.getvalue())

    @unittest.skipUnless(importlib.util.find_spec("playwright"),
                         "playwright is required to exercise the capture tool")
    def test_capture_apply_mode_waits_for_the_page_to_stop_animating(self):
        """apply_mode returns once no animation is running, or names the count.

        A theme switch starts a transition on nearly every styled element. The
        shutter's animations="disabled" finishes each running animation, and
        each finish can start another, so a shot that begins while thousands
        are live stalls. A fixed pause could end before they had finished.
        """
        import asyncio
        import os
        import shutil
        import subprocess

        from playwright.async_api import Error as PlaywrightError
        from playwright.async_api import TimeoutError as PlaywrightTimeoutError

        from .. import docs_capture

        node = shutil.which("node")
        if not node:
            self.skipTest("node is not installed")

        def evaluate_in_page(expression, count, flags):
            """Run a page expression under Node with a stand-in page.

            A count of None is a document without getAnimations; otherwise the
            document reports that many animations. The render flags are the
            page's two top-level let bindings, which the real page always
            declares (live.js); a stand-in that left one undeclared would let
            the predicate's typeof escape admit the page. The expression is
            passed as data, so the predicate apply_mode waits on is the one
            evaluated.
            """
            document = "{}" if count is None else (
                "{getAnimations: () => Array.from({length: " + str(count) + "})}")
            script = (
                "const document = " + document + ";\n"
                "let _renderDirty = " + ("true" if flags["_renderDirty"] else "false") + ";\n"
                "let _renderQueued = " + ("true" if flags["_renderQueued"] else "false") + ";\n"
                "const expression = process.env.EXPRESSION;\n"
                "let out;\n"
                "try { out = 'ready:' + (0, eval)('(' + expression + ')')(); }\n"
                "catch (error) { out = 'error:' + error.message; }\n"
                "process.stdout.write(out);\n")
            result = subprocess.run(["node", "-e", script], capture_output=True, text=True,
                                    timeout=30, check=False,
                                    env={**os.environ, "EXPRESSION": expression})
            self.assertEqual(result.returncode, 0, result.stderr)
            return result.stdout

        class Page:
            """A fake page that keeps reporting a scripted animation count and
            render flag state."""

            def __init__(self, count, flags=None):
                self.count = count
                # Both flags clear unless a row says otherwise, as on a page
                # that has finished rendering.
                self.flags = {"_renderDirty": False, "_renderQueued": False}
                self.flags.update(flags or {})
                self.waits = []
                self.pauses = []
                self.state = ""

            async def evaluate(self, expression, arg=None):
                if "document.getAnimations().length" in expression:
                    return self.count
                return None

            async def wait_for_timeout(self, milliseconds):
                self.pauses.append(milliseconds)

            async def wait_for_function(self, expression, *, arg=None, timeout=None):
                self.waits.append((expression, timeout))
                self.state = evaluate_in_page(expression, self.count, self.flags)
                if self.state.startswith("error:"):
                    # A predicate that throws rejects the wait as a plain error.
                    raise PlaywrightError("Page.wait_for_function: " + self.state[6:])
                if not self.state.startswith("ready:true"):
                    raise PlaywrightTimeoutError(
                        "Page.wait_for_function: Timeout " + str(timeout) + "ms exceeded.")

        # It resolves once the page reports zero running animations.
        settled = Page(0)
        asyncio.run(docs_capture.apply_mode(settled, "dark"))
        self.assertEqual(settled.state, "ready:true")
        self.assertEqual(settled.pauses, [])
        self.assertIn("document.getAnimations().length", settled.waits[-1][0])
        self.assertEqual(settled.waits[-1][1], docs_capture.READY_TIMEOUT)

        # It rejects with a message carrying the animation count when the page
        # keeps reporting animations past the timeout.
        busy = Page(4525)
        with self.assertRaises(RuntimeError) as raised:
            asyncio.run(docs_capture.apply_mode(busy, "dark"))
        self.assertIn("4525", str(raised.exception))
        self.assertIn(str(docs_capture.READY_TIMEOUT), str(raised.exception))

        # A page with no animation support is a failure, not an empty list.
        unsupported = Page(None)
        with self.assertRaises(PlaywrightError) as raised:
            asyncio.run(docs_capture.apply_mode(unsupported, "dark"))
        self.assertIn("document.getAnimations is not available", str(raised.exception))

        # A page with no animation but a set render flag is not settled: the
        # predicate requires both clear render flags and zero animations. Each
        # flag is pinned on its own, and the message carries the count 0, so
        # the page is refused for its flags and not for its animations.
        for flag in ("_renderDirty", "_renderQueued"):
            with self.subTest(flag=flag):
                rendering = Page(0, {flag: True})
                with self.assertRaises(RuntimeError) as raised:
                    asyncio.run(docs_capture.apply_mode(rendering, "dark"))
                self.assertIn("theme switch left 0 animations running after "
                              + str(docs_capture.READY_TIMEOUT) + " ms", str(raised.exception))

    def prose_paragraphs(self, text, needle, label):
        paragraphs = [re.sub(r"\s+", " ", paragraph) for paragraph in text.split("\n\n")]
        found = [paragraph for paragraph in paragraphs if needle in paragraph]
        self.assertTrue(found, label + " has no summary containing " + needle)
        return "\n".join(found)

    def open_surface(self, text, label):
        return self.prose_paragraphs(text, "stay open", label)

    def mcp_surface(self, text, label):
        return self.prose_paragraphs(text, "`/mcp`", label)

    def test_access_summaries_share_the_open_surface_and_bearer_exception(self):
        operations = self.read("docs/operations.md")
        operations_open = self.open_surface(operations, "docs/operations.md")
        for phrase in ("/session", "brand/PWA", "transparent inference"):
            self.assertIn(phrase, operations_open)
        routes = self.read("docs/routes.md")
        canonical = routes.split("### Operator access", 1)[1].split("\n### ", 1)[0]
        for phrase in ("GET /healthz", "POST /session", "/manifest.webmanifest",
                       "/sw.js", "transparent inference", "canonical open-path list"):
            self.assertIn(phrase, canonical)
        self.assertIn("session cookie alone is refused", canonical)
        self.assertIn("Bearer", canonical)

        security = self.read("SECURITY.md")
        security_open = self.open_surface(security, "SECURITY.md")
        for phrase in ("/session", "brand/PWA", "transparent inference"):
            self.assertIn(phrase, security_open)
        self.assertIn("docs/routes.md#operator-access", security_open)
        security_mcp = self.mcp_surface(security, "SECURITY.md")
        self.assertIn("Bearer", security_mcp)
        self.assertRegex(security_mcp, r"refuses? a session cookie|session cookie[^.]*refused")

        reverse = self.read("docs/reverse-proxy.md")
        reverse_open = self.open_surface(reverse, "docs/reverse-proxy.md")
        for phrase in ("/session", "brand/PWA", "transparent inference"):
            self.assertIn(phrase, reverse_open)
        self.assertIn("routes.md#operator-access", reverse_open)
        reverse_mcp = self.mcp_surface(reverse, "docs/reverse-proxy.md")
        self.assertIn("Bearer", reverse_mcp)
        self.assertIn("session cookie", reverse_mcp)

        # The first-run copy and the landing page must not imply that the
        # operator token authenticates inference. /v1 is transparent and the
        # network or ingress boundary is what protects it.
        readme = re.sub(r"\s+", " ", self.read("README.md")).lower()
        self.assertIn("protects the dashboard and operator plane only", readme)
        self.assertIn("inference is transparent", readme)
        self.assertIn("network or ingress boundary", readme)
        self.assertNotIn("protects the dashboard and inference listener", readme)
        landing = re.sub(r"\s+", " ", self.read("site-src/templates/landing.html")).lower()
        self.assertIn("protects the dashboard and operator plane", landing)
        self.assertIn("inference is transparent", landing)
        self.assertNotIn("dashboard and inference listener", landing)
        self.assertNotIn("dashboard and inference share the operator boundary", landing)
        self.assertNotIn("dashboard and the inference listener", landing)

    def test_security_oauth_residual_names_the_real_mechanism(self):
        """The OAuth-rotation residual states the real fetch mechanism: the
        captured value goes to the request's own provider host with no
        freshness check, the provider rejects a stale key, and the guest sees
        the provider's status and body or a pre-response transport class,
        never a refreshed credential (R2-C29). The garbled fail-open wording
        must not return."""
        security = re.sub(r"\s+", " ", self.read("SECURITY.md"))
        # Each phrase is pinned to the sentence that states it: the residual
        # has a reversed twin, and a plain containment check was satisfied by
        # the phrases kept in an unrelated sentence (R11-C4).
        raw = self.read("SECURITY.md")
        for anchor, phrases in (
            ("An OAuth token rotated mid-request is not reflected in the carrier", (
                "the host forwards the captured value to the request's own provider host",
                "with no freshness check",
                "and a stale key is rejected by the provider",
            )),
            ("The guest sees the provider's status and body, or a static transport error class", (
                "only when the request failed before an HTTP response was received",
                "never a refreshed credential",
            )),
        ):
            for phrase in phrases:
                self.assert_prose(raw, anchor, phrase, "SECURITY.md")
        self.assertNotIn("fails the fetch fail-open", security)
        self.assertNotIn("the guest sees an error class", security)

    def test_product_positioning_names_the_optional_observer_surface(self):
        """PRODUCT.md positioning mirrors README's authorized plugin admission
        (optional operator-installed sandboxed observers, allowlisted fetch
        only) and keeps the analytics claim precise: no bundled analytics or
        telemetry, not the ambiguous 'no external analytics' (R2-C30)."""
        product = re.sub(r"\s+", " ", self.read("PRODUCT.md"))
        raw_positioning = self.read("PRODUCT.md").split("## Positioning", 1)[1].split("\n## ", 1)[0]
        positioning = product.split("## Positioning", 1)[1].split("## ", 1)[0]
        for anchor, phrases in (
            ("Optional operator-installed sandboxed plugins", (
                "extend observation, not control",
                "may fetch only operator-allowlisted HTTPS hosts",
            )),
            # The analytics claim closes the positioning paragraph; its
            # sentence is identified by the stem that no other sentence has.
            ("It stays a relay, not a platform", ("no bundled analytics or telemetry",)),
        ):
            for phrase in phrases:
                self.assert_prose(raw_positioning, anchor, phrase, "PRODUCT.md")
        for phrase in ("extend observation, not control", "may fetch only operator-allowlisted HTTPS hosts"):
            self.assert_prose(self.read("README.md"), "Optional operator-installed plugins", phrase, "README.md")
        self.assertNotIn("no external analytics", positioning)

    def test_contract_gated_root_prose_stays_covered(self):
        """DESIGN.md and PRODUCT.md are contract-gated, not descriptive prose.

        TestProseDefaultsMatchTheSettingsReference reads DESIGN.md's default
        claims and this module pins its console-section rail copy; this module
        also pins PRODUCT.md's positioning (R2-C30). Both owner gates run on
        the docs-only path, so the census rows must stay covered under those
        gates: a revert to descriptive-prose would drop the gate requirement
        for a surface the repository actually contracts.
        """
        rows = {pattern: (kind, gate) for pattern, kind, gate in DOCS_SURFACE_CLASSIFICATION}
        for surface, gate in (("DESIGN.md", "TestProseDefaultsMatchTheSettingsReference"),
                              ("PRODUCT.md", "tests.python.repository")):
            self.assertEqual(rows.get(surface), ("covered", gate),
                             f"{surface} must stay covered under its owner gate")
            self.assertTrue(any(gate in line for line in DOCS_VALIDATION_COMMANDS),
                             f"{surface} owner gate {gate!r} must run on the docs-only path")

    def test_operations_pin_section_states_the_deletion_residual(self):
        """The missing-lock tolerance has an operator-visible residual: a
        missing document reads as empty committed state, so deleting the lock
        file drops every pin and install record. The pin section must state
        that residual instead of implying absence is harmless (A1 N1)."""
        self.assert_prose(self.read("docs/operations.md"), "Deleting the lock document",
                          "drops every committed pin and install record", "docs/operations.md")

    def test_plugin_dir_claim_states_the_topology_and_residuals(self):
        """The lock-document fence is now a kernel claim on plugin_dir. Keep
        the supported-platform, local-filesystem, shared-lock, alias and
        drain-straggler limits visible instead of reviving the false claim
        that the lock document has no cross-process fence (L13)."""
        # Each phrase is pinned to its own sentence: the platform list spans
        # two sentences, so it is pinned on the sentence that names illumos.
        operations = self.read("docs/operations.md")
        for anchor, phrase in (
            ("an enabled boot takes an exclusive", "exclusive, nonblocking kernel claim on `plugin_dir`"),
            ("Linux, Darwin, DragonFly", "illumos use `flock`"),
            ("The claim requires a local filesystem", "requires a local filesystem"),
            ("the claim is a no-op", "single-writer requirement remains an operator convention"),
            ("Different plugin directories must therefore", "different `plugin_lock_file` paths"),
            ("Absolute-path identity", "does not resolve symlinked parent aliases"),
            ("A handler that started its mutation before release", "drain-expiry straggler"),
            ("When `plugins_enabled` is false", "takes no claim and refuses every mutation"),
        ):
            self.assert_prose(operations, anchor, phrase, "docs/operations.md")
        self.assertNotIn("lock document has no cross-process fence", operations)

    def test_authoring_conformance_excerpt_matches_compiled_demo(self):
        """The authoring excerpt is copied byte-for-byte from a compiled demo
        test. A documentation-only edit cannot invent an uncompilable adapter
        or drift from the real conformance call (L7)."""
        guide = self.read("docs/plugin-authoring.md")
        self.assertIn("## Declare the plugin source", guide)
        self.assertNotIn("## Declare the install manifest", guide)
        section = guide.split("## Test before packaging", 1)[1].split("\n## ", 1)[0]
        blocks = re.findall(r"```go\n(.*?)```", section, re.DOTALL)
        self.assertEqual(len(blocks), 1, "the conformance section must own one Go excerpt")
        source = self.read("demo-plugins/dashboard-focus/focus_test.go")
        start = source.index("func TestPassesSharedConformance")
        end = source.index("\n}\n", start) + 3
        self.assertEqual(blocks[0], source[start:end])

    def test_plugin_install_and_package_docs_name_their_owners(self):
        """Install prerequisites, the lowercase remote asset grammar, the
        reader/producer archive split and pin's lock-only commit are mechanical
        facts, not optional prose (L7)."""
        for path, heading in (
            ("docs/plugin-authoring.md", "## Install locally"),
            ("docs/plugin-package.md", "## Management surface"),
            ("docs/operations.md", "### Install, update, rollback"),
        ):
            section = self.read(path).split(heading, 1)[1].split("\n#", 1)[0]
            self.assert_prose(section, "must be configured before any management",
                              "Both `plugin_dir` and `plugin_lock_file` must be configured", path)
        authoring = re.sub(r"\s+", " ", self.read("docs/plugin-authoring.md"))
        self.assertIn("`^[a-z0-9][a-z0-9._-]{0,127}\\.mvplugin$`", authoring)
        package = self.read("docs/plugin-package.md")
        self.assert_prose(package, "The reader accepts",
                          "`LICENSE` and `README.md` as informational entries, but `WritePackage` emits",
                          "docs/plugin-package.md")
        self.assert_prose(package, "The reader accepts", "only `manifest.json` and `module.wasm`",
                          "docs/plugin-package.md")
        architecture = self.read("docs/architecture.md")
        self.assert_prose(architecture, "Pin commits only the lock document", "stages no module files",
                          "docs/architecture.md")
        self.assert_prose(architecture, "Pin commits only the lock document", "`restart_required: true`",
                          "docs/architecture.md")

    def assert_prose(self, text, anchor, phrase, label=None, table=False):
        """Assert that one sentence holds both the anchor and the phrase.
        A pin that searches the whole document is satisfied by a near copy
        anywhere (R9-C3): the unrelated "is not reflected in the carrier"
        satisfied a pin on "reflect", and a table row that summarises a claim
        satisfied the pin on its prose. So table rows are removed unless the
        claim itself is stated in one (table=True), and a table row is one
        sentence. The sentence is found in whitespace-collapsed text, so a
        wrapped sentence reads as one.

        An anchor that its own phrase contains is refused: any sentence that
        quotes the phrase then satisfies the pin, even one that reverses the
        claim, so the anchor must be the sentence's identifying stem and never
        a copy of the phrase (R11-C4)."""
        self.assertNotIn(anchor, phrase, f"{label or ''}: the anchor must not be contained in its phrase")
        # A prose unit is a block of lines that are not table rows: a
        # paragraph or one wrapped list item, indented or not.
        units = r"^\|.*$" if table else r"^(?![ ]*\|)[ ]*\S.*(?:\n(?![ ]*\|)[ ]*\S.*)*"
        spans = [m.group(0) for m in re.finditer(units, text, flags=re.MULTILINE) if m.group(0).strip()]
        sentences = [sentence for span in spans for sentence in re.split(r"(?<=[.!?])\s+(?=[A-Z`\"(\[])", re.sub(r"\s+", " ", span))]
        matched = [sentence for sentence in sentences if anchor in sentence]
        self.assertTrue(matched, f"{label or ''}: anchor sentence not found: {anchor!r}")
        self.assertTrue(any(phrase in sentence for sentence in matched),
                        f"{label or ''}: the sentence anchored on {anchor!r} does not state {phrase!r}")

    def test_inbox_entry_cap_is_stated_as_a_whole_directory_refusal(self):
        """The server reads maxInboxEntries+1 names and refuses the whole
        scan when the inbox holds more entries than the cap, before anything
        is staged (TestAdminPluginInboxScanBounding). The documents must state
        that rule and never describe a truncated scan (R7-C3). Each document is
        pinned on its own sentence, not on the proximity of "inbox" to
        "refused": each also uses "refused" for unrelated reasons (R8-C8,
        R9-C3)."""
        for path, (anchor, phrase, table) in INBOX_REFUSAL_SENTENCES.items():
            text = self.read(path)
            self.assert_prose(text, anchor, phrase, path, table=table)
            for stale in ("16-package cap", "scans at most 16", "at most 16 entries", "Inbox entries scanned"):
                self.assertNotIn(stale, text, f"{path}: {stale}")

    def test_method_allow_header_has_one_owner(self):
        """The Allow header of a method refusal is written by the shared gate
        in cmd/proxy/main.go or by one of the three pre-existing inline arms
        (R9-C7). The scan keys on the quoted header name, so every spelling
        of the write is seen, Header().Set and a direct map assignment alike
        (R10-C13); the three arms are listed by their line text, so a new
        inline arm anywhere under cmd/proxy fails, including a fourth in
        those files: a second spelling of the method decision lets a refusal
        and its audit line word themselves apart. A writer that builds the
        key without the quoted literal is outside what a source scan can
        see."""
        preexisting = {
            ("cmd/proxy/operator.go", 'w.Header().Set("Allow", "POST, DELETE")'),
            ("cmd/proxy/operator.go", 'w.Header().Set("Allow", "GET, HEAD")'),
            ("cmd/proxy/restart.go", 'w.Header().Set("Allow", "GET, POST")'),
        }
        shared = "w.Header().Set(\"Allow\", allowedMethods(methods))"

        def inline_allow_writes(corpus):
            """List every quoted Allow write that is not the shared gate or
            a listed pre-existing arm, as path:line: text."""
            return [
                f"{path}:{number}: {line.strip()}"
                for path, lines in corpus
                for number, line in enumerate(lines, 1)
                if '"Allow"' in line
                and not (path == "cmd/proxy/main.go" and line.strip() == shared)
                and (path, line.strip()) not in preexisting
            ]

        offenders = inline_allow_writes(
            (str(path.relative_to(check.ROOT)), path.read_text(encoding="utf-8").splitlines())
            for path in sorted((check.ROOT / "cmd/proxy").glob("*.go")))
        self.assertEqual(offenders, [], "an inline Allow header must go through rejectUnless or rejectUnlessJSON")
        # The scan's own contract: a map-form write outside the shared gate
        # is an offender, and a comment naming the header is not.
        map_form = 'w.Header()["Allow"] = []string{"GET, POST"}'
        self.assertEqual(inline_allow_writes([("cmd/proxy/plugins.go", [map_form])]),
                         ["cmd/proxy/plugins.go:1: " + map_form])
        self.assertEqual(inline_allow_writes([("cmd/proxy/main.go", ["// Allow lists the methods"])]), [])

    def test_plugin_audit_action_names_are_documented(self):
        """Every plugin management audit action the code writes is named in
        docs/routes.md, and the document names no action the code does not
        write (both directions). The audit trail is what an operator reads
        after the fact, so an undocumented action is invisible there."""
        paragraph = re.search(
            r"(?ms)^Every plugin management outcome writes one audit line.*?^\n",
            self.read("docs/routes.md"),
        )
        self.assertIsNotNone(paragraph, "docs/routes.md no longer documents the plugin audit actions")
        documented = set(re.findall(r"`(plugin_[a-z_]+)`", paragraph.group(0)))
        written = set(re.findall(r'auditLog\("(plugin_[a-z_]+)"', self.read("cmd/proxy/plugins.go")))
        self.assertEqual(
            documented - written, set(), "docs/routes.md names an audit action the code never writes"
        )
        self.assertEqual(
            written - documented, set(), "a plugin audit action is missing from docs/routes.md"
        )

    def test_plugin_runtime_constructions_use_the_shared_fixture(self):
        """The cmd/proxy plugin tests build one runtime fixture,
        newPluginTestRuntime. An inline plugins.NewRuntime beside it is a
        second copy of the fixture (R9-C6). The listed sites are allowed
        because each has a different contract: re-executed child arms that
        must os.Exit, the delivery fixture that registers no close, and one
        deliberately trapping guest."""
        allowed = {
            "tests/_go/cmd/proxy/plugin_mutation_errors.go",
            "tests/_go/cmd/proxy/plugin_delivery.go",
            "tests/_go/cmd/proxy/restart_claim.go",
            "tests/_go/cmd/proxy/restart_handoff.go",
        }
        offenders = [
            f"{path.relative_to(check.ROOT)}:{number}"
            for path in sorted((check.ROOT / "tests/_go/cmd/proxy").glob("*.go"))
            for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1)
            if "plugins.NewRuntime(" in line and str(path.relative_to(check.ROOT)) not in allowed
        ]
        self.assertEqual(offenders, [], "build the runtime through newPluginTestRuntime")

    def test_go_list_gate_line_names_the_plugin_producer(self):
        """The first-leg guard that ./cmd/pluginpkg exists is one argument of
        the `go list` line in scripts/check.sh; removing it silently drops the
        producer from the gate (R7-C13). The line is located by its command
        text, not by the function it sits in, so the pin survives a refactor."""
        commands = [
            line for line in self.read("scripts/check.sh").splitlines()
            if "go list ./cmd/proxy" in line
        ]
        self.assertTrue(commands, "scripts/check.sh no longer runs go list over ./cmd/proxy")
        for line in commands:
            self.assertIn("./cmd/pluginpkg", line.split(), line)

    def test_scoped_credential_band_residuals_are_documented(self):
        """The file stores digests, not raw tokens, so boot cannot enforce the
        presentation band. The guide must name the short-token admission
        refusal and the fail-closed multiple-newline residual beside the band
        (L9, R7-C11)."""
        text = self.read("docs/mcp.md")
        # The band is itself pinned to its owner by
        # TestScopedCredentialPresentationBandOwners; the window check keeps
        # it inside this section.
        mcp = re.sub(r"\s+", " ", text)
        section = mcp.split("The token is read from stdin", 1)[1].split("Rotation and revocation", 1)[0]
        self.assertIn("operator credential band, 16 to 512 bytes", section)
        # Each residual is pinned on its own sentence (R10-C8): an unrelated
        # sentence holding the phrase inside the window satisfied the plain
        # assertIn.
        for anchor, phrase in (
            ("The credential file", "stores only a digest"),
            ("A scoped token shorter than the minimum", "refused at admission"),
            ("A scoped token shorter than the minimum", "never authenticates"),
            ("The producer strips one trailing LF", "one trailing LF"),
            ("With multiple trailing newlines", "only one LF is removed"),
            ("With multiple trailing newlines", "cannot authenticate the intended token"),
        ):
            self.assert_prose(text, anchor, phrase, "docs/mcp.md")

    def test_fetch_credential_family_is_host_wide_in_docs(self):
        """The environment credential family is shared by every fetch-capable
        guest. All three public owners must state the cross-plugin reuse and
        the reserved request credential's exact-host exception (L8)."""
        for path in ("SECURITY.md", "docs/plugin-ecosystem.md", "docs/plugin-authoring.md"):
            text = self.read(path)
            for anchor, phrase in (
                ("The credential family is host-wide",
                 "any guest with `http:fetch` can name any `MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_<ID>`"),
                ("The credential family is host-wide", "attach it to any operator-allowlisted host"),
                ("The manifest has no per-plugin credential allowlist",
                 "no per-plugin credential allowlist"),
            ):
                self.assert_prose(text, anchor, phrase, path)
            self.assert_prose(text, "The reserved `request` credential remains bound to the tracked request's exact provider host",
                              "remains bound to the tracked request's exact provider host", path)

    def test_plugin_security_and_table_claims_keep_their_scope(self):
        """Rule packs are the control exception, scoped MCP capabilities are
        not user roles, fetch secrecy ends at host-side attachment, and the
        table residual distinguishes decoder limits from the local cap (L7,
        V-N1, H6)."""
        product = re.sub(r"\s+", " ", self.read("PRODUCT.md"))
        self.assertIn("Rule packs are the traffic-affecting exception", product)
        security = re.sub(r"\s+", " ", self.read("SECURITY.md"))
        self.assertIn("no per-user authorization roles or tenant isolation", security)
        self.assertIn("eight scoped plugin capabilities", security)
        for path in ("SECURITY.md", "docs/plugin-ecosystem.md", "docs/plugin-authoring.md",
                     "docs/plugin-system.md", "sdk/abi/v1/contract.md"):
            text = re.sub(r"\s+", " ", self.read(path))
            self.assertIn("host-side attachment", text, path)
            # The claim is that an allowlisted destination can echo the
            # attached header back to the guest. The word "reflect" alone is
            # satisfied by the unrelated "is not reflected in the carrier".
            # The five documents open that sentence with the same stem.
            self.assert_prose(
                self.read(path), "host-side attachment guarantee",
                "can reflect the forwarded header in its response body", path,
            )
            self.assertNotRegex(
                text,
                r"(?i)\b(?:credential values?|the (?:secret )?value)\s+never\s+enter(?:s)?\s+guest memory\b",
                path,
            )
        for phrase in (
            "does not decoder-cap Max",
            "Min in `(1<<20,1<<27]`",
            "absent-Max",
            "no aggregate multi-table ceiling",
        ):
            self.assertIn(phrase, security)
        runtime = re.sub(r"\s+", " ", self.read("internal/plugins/runtime.go"))
        for phrase in ("does not decoder-cap Max", "absent Max", "no aggregate"):
            self.assertIn(phrase, runtime)
        # The claim sits in the prose that explains the exception. The two
        # phrases alone were also satisfied by the read:metrics table row.
        self.assert_prose(self.read("docs/mcp.md"), "dim=conversation` stays metrics-class",
                          "returning `conversation_id` labels, not `client_ip`", "docs/mcp.md")

    def test_assert_prose_needs_anchor_and_phrase_in_one_sentence(self):
        """The anchored pin must fail when the anchor and the phrase sit in
        different sentences, which is the near-copy shape it exists to
        refuse."""
        table_copy = "| `read:metrics` | returns `conversation_id` labels, not `client_ip`. |\n`dim=conversation` stays metrics-class. It returns rows."
        with self.assertRaises(AssertionError):
            self.assert_prose(table_copy, "dim=conversation` stays metrics-class",
                              "`conversation_id` labels, not `client_ip`")
        split = "The labels are returned as `conversation_id` labels. `dim=conversation` stays metrics-class, not `client_ip`."
        with self.assertRaises(AssertionError):
            self.assert_prose(split, "dim=conversation` stays metrics-class", "`conversation_id` labels")
        # A reworded sentence that keeps both the anchor and the phrase stays green.
        self.assert_prose(split.replace("stays metrics-class, not", "stays metrics-class while it returns rows, not"),
                          "dim=conversation` stays metrics-class", "not `client_ip`")
        # An anchor inside its own phrase is refused: the document reverses the
        # claim and an unrelated sentence quoting the phrase would satisfy it.
        # The shorter anchor is the shape the rule exists for; its equal copy
        # alone would also fall to an equality check.
        for anchor in ("refuses the whole directory", "the whole directory"):
            with self.subTest(anchor=anchor):
                with self.assertRaises(AssertionError):
                    self.assert_prose("The inbox refuses the whole directory.", anchor,
                                      "refuses the whole directory")

    @staticmethod
    def _prose_without_comment_markers(text):
        """Lowercase text with //, /* */ and <!-- --> markers removed and
        whitespace collapsed, so a sentence wrapped across comment lines reads
        as one sentence."""
        text = re.sub(r"//[^\n]*", lambda m: " " + m.group(0)[2:], text)
        text = re.sub(r"/\*|\*/|<!--|-->", " ", text)
        return re.sub(r"\s+", " ", text).lower()

    def test_rule_pack_key_vocabulary_pages_match_the_owner(self):
        """R6-C21: three prose pages list the rule-pack key vocabulary. The
        allowlist owner is rulePackKeyTable, rendered into the plugins_enabled
        help (TestRulePackKeysHelpTie ties them) and from there into the
        generated proxy.example.yaml. Each page must state exactly that set."""
        example = self.read("proxy.example.yaml")
        owner = re.search(r"Each pack may contribute only ([^;]+);", example)
        self.assertIsNotNone(owner, "proxy.example.yaml must render the pack key list")
        keys = re.findall(r"[a-z_]+", owner.group(1))
        self.assertTrue(keys)
        # Each page names its list after a short lead-in; the list may wrap
        # across lines, so whitespace is collapsed before the tokens are read.
        for path, lead in (
            ("docs/plugin-system.md", r"Allowed keys:"),
            ("docs/configuration.md", r"allowlisted data keys:"),
            ("docs/architecture.md", r"merges only allowlisted data keys \("),
        ):
            text = re.sub(r"\s+", " ", self.read(path))
            self.assertRegex(text, lead, path)
            tail = re.split(lead, text, maxsplit=1)[1]
            self.assertEqual(re.findall(r"`([a-z_]+)`", tail.split(". ", 1)[0] + "."), keys, path)

    def test_plugin_capability_table_matches_the_schema(self):
        """R6-C21: the capability table in plugin-ecosystem.md must carry the
        schema's capability set, and every host import it names must be a
        schema import."""
        schema = json.loads(self.read("sdk/abi/v1/schema.json"))
        capabilities = [c["name"] for c in schema["capabilities"]]
        imports = {i["name"] for i in schema["imports"]}
        page = self.read("docs/plugin-ecosystem.md")
        table = page.split("| Capability | Host import | Effect |", 1)[1].split("\n\n", 1)[0]
        rows = re.findall(r"^\| `([^`]+)` \| ([^|]+) \|", table, re.M)
        self.assertEqual([name for name, _ in rows], capabilities)
        for _, host_imports in rows:
            for name in re.findall(r"`([^`]+)`", host_imports):
                self.assertIn(name, imports)

    def test_delivery_drop_total_is_counted_with_shutdown_residual(self):
        """The status field is a counted total, not an exact total for every
        lost event: a send after the final shutdown sweep is neither delivered
        nor counted (M3, FE-3, PROD-7)."""
        caveat = "a send landing after the final shutdown sweep is neither delivered nor counted"
        for path in (
            "docs/routes.md",
            "skills/millivolt-plugin/references/operator-flow.md",
        ):
            # Both documents state the claim inside a table row.
            self.assert_prose(self.read(path), "the async record fan-out", "counted drop total",
                              path, table=True)
            self.assert_prose(self.read(path), "the async record fan-out", caveat, path, table=True)
            text = self._prose_without_comment_markers(self.read(path))
            self.assertNotRegex(text, r"\bexact drop total\b", path)
        for path in ("cmd/proxy/plugins.go", "internal/web/static/js/plugins.js"):
            text = self._prose_without_comment_markers(self.read(path))
            self.assertIn("counted drop total", text, path)
            self.assertIn(caveat, text, path)
            self.assertNotRegex(text, r"\bexact drop total\b", path)
        # The delivery owner states the same residual in its own words.
        implementation = self._prose_without_comment_markers(
            self.read("cmd/proxy/plugin_delivery.go"))
        self.assertIn("neither delivered nor counted", implementation)
        self.assertIn("after that sweep", implementation)
        self.assertNotRegex(implementation, r"\bexact drop total\b")

    def test_delivery_prose_normaliser_strips_comment_markers(self):
        """A Go comment wrapped across two // lines matches the sentence, and
        the banned overstated phrase stays banned in every marker style."""
        wrapped = ("// The queue reports its counted drop total. A send landing\n"
                   "// after the final shutdown sweep is neither delivered nor counted.\n")
        text = self._prose_without_comment_markers(wrapped)
        self.assertIn("a send landing after the final shutdown sweep is neither delivered nor counted", text)
        self.assertNotRegex(text, r"//", "comment markers must not survive normalisation")
        overstated = ("<!-- the exact drop total --> /* exact drop total */ "
                      "// exact drop total\n")
        self.assertRegex(self._prose_without_comment_markers(overstated), r"\bexact drop total\b")

    def test_authoring_guide_documents_the_plugin_source_declaration(self):
        """The producer's optional verify_provider declaration field is
        discoverable in the authoring guide's source section, with its
        neutral default and the producer source owner, so it cannot become
        undocumented again (R2-C31)."""
        guide = self.read("docs/plugin-authoring.md")
        self.assertIn("Declare the plugin source", guide)
        self.assert_prose(guide, "The optional `verify_provider` field",
                          "names the provider label the producer's verification event carries",
                          "docs/plugin-authoring.md")
        self.assert_prose(guide, "The optional `verify_provider` field", "../cmd/pluginpkg/package.go",
                          "docs/plugin-authoring.md")
        self.assert_prose(guide, "producer publishes the neutral", "`example.test`",
                          "docs/plugin-authoring.md")

    def test_dashboard_copy_keeps_global_totals_global(self):
        # The KPI band stays global while explorer cards, timelines and the
        # request log follow the selected scope. Both first-read surfaces must
        # say so; the earlier wording claimed every surface shared one scope.
        readme = re.sub(r"\s+", " ", self.read("README.md")).lower()
        landing = re.sub(r"\s+", " ", self.read("site-src/templates/landing.html")).lower()
        dashboard = re.sub(r"\s+", " ", self.read("docs/dashboard.md")).lower()
        self.assertIn("the kpi band remains global", dashboard)
        for label, surface in (("README.md", readme), ("landing.html", landing)):
            self.assertIn("global totals stay global", surface, label)
            self.assertIn("share one selected scope", surface, label)
            self.assertNotIn("global totals, scoped explorer cards, timelines, and the request "
                             "log share one selected scope", surface, label)

    def test_canonical_tls_ingress_sets_forwarded_proto(self):
        nginx = self.read("deploy/nginx.conf")
        self.assertIn("proxy_set_header X-Forwarded-Proto $scheme;", nginx)
        self.assertNotIn("$http_x_forwarded_proto", nginx.lower())
        reverse = self.read("docs/reverse-proxy.md")
        self.assertIn("X-Forwarded-Proto", reverse)
        # The allow lists evaluate the resolved address, so the one-hop trust
        # limit must be stated where they are described.
        self.assertIn("chooses what", reverse)
        routes = self.read("docs/routes.md")
        self.assertIn("X-Forwarded-Proto", routes)

    def test_stdlib_log_is_limited_to_fatal_sites(self):
        # internal/logging owns the one logging pipeline. Only the two boot
        # sites that must abort the process before the pipeline exists may
        # import the standard logger, and only for Fatal/Fatalf; a stray
        # log.Printf elsewhere would bypass the shared schema and redaction.
        # The logtest capture owner is the one further exception: it installs
        # and restores the global sink for tests and never emits a line, so
        # its allowance is the sink-control calls only.
        allowed = {"cmd/proxy/main.go", "cmd/proxy/operator.go", "internal/logging/logging.go",
                   "internal/logging/logtest/logtest.go"}
        import_block = re.compile(r'(?ms)^import\s*(\((.*?)^\)|"[^"]*")')
        log_import = re.compile(r'(?m)^\s*(?:[A-Za-z_]\w*\s+)?"log"\s*$')

        def imports_log(text):
            for block in import_block.finditer(text):
                if log_import.search(block.group(2) or block.group(1)):
                    return True
            return False

        found = {}
        for root in ("cmd", "internal"):
            for path in sorted((check.ROOT / root).rglob("*.go")):
                name = path.relative_to(check.ROOT).as_posix()
                text = path.read_text()
                if imports_log(text):
                    found[name] = text
        self.assertEqual(set(found), allowed)
        for name in allowed - {"internal/logging/logging.go", "internal/logging/logtest/logtest.go"}:
            self.assertRegex(found[name], r"\blog\.Fatalf?\(")
            # The Fatal allowance is the whole allowance: no Printf smuggled in.
            self.assertLessEqual(set(re.findall(r"\blog\.([A-Za-z]+)\(", found[name])),
                                 {"Fatal", "Fatalf"}, name)
        self.assertLessEqual(
            set(re.findall(r"\blog\.([A-Za-z]+)\(", found["internal/logging/logtest/logtest.go"])),
            {"SetOutput", "SetFlags", "Writer", "Flags"},
            "the capture owner installs and restores the sink; it never emits a line")

    def test_adapters_pin_round8_contracts(self):
        adapters = re.sub(r"\s+", " ", self.read("docs/adapters.md"))
        for phrase in (
            "messages.leading_assistant",
            "messages.orphan_tool_result",
            "source-supplied result that matches no call",
            "passes through unchanged as a `tool_result`",
            "Pairing happens before the drop",
            "A non-clean non-streaming terminal",
            "missing, null, whitespace or partial tool-call argument value",
            "drops only the unusable call",
            "still maps an omitted, null or whitespace value to the empty object",
            "fails closed on a partial or otherwise invalid value",
            "remain fatal on every terminal, even when the arguments are also unusable",
            "`call_proxy_<output index>`",
            "legacy Chat `message.function_call`",
            "content delta after `message_delta`",
            "one `output.phase` warning",
            "no client header or stored record carries it",
            "`output.<type>` warning",
            "`translated_response_max_bytes` each (default 32 MiB)",
            # Round 8 verification follow-up: each corrected claim is pinned so
            # the docs cannot drift back to the stronger behavior.
            "rejected before the upstream send on a translated request",
            "An array element that is null or not a string is also rejected",
            "Go would otherwise decode it as an empty stop sequence",
            "The same element rule",
            "applies to Anthropic `stop_sequences`",
            "Native Chat passthrough is not decoded",
            "`stop: 5` reaches the upstream",
            "A Responses `failed` terminal is not covered by that rule",
            "it returns the provider error envelope and discards the output",
            "leaves an open tool block unclosed",
            "Anthropic emits no `content_block_stop` over empty input",
            "missing, null or whitespace arguments is also rejected unless the source explicitly sent `{}`",
            "first still-open id-less announced call in output order",
            "rather than synthesizing a second call",
            "accepts either spelling on the terminal item",
            "unique open announced call with the same name",
            "skipped before open matching when its identity and name agree",
            "an id-less entry also requires its effective argument value",
            "Formatting differences and object key order do not affect that",
            "numeric literals are compared as written",
            "`1` and `1.0` do not agree",
            "A value above the canonicalization size, nesting or",
            "member-separator bounds",
            "keeps the byte-exact rule",
            "as does a partial or",
            "otherwise invalid value",
            "formatting and key-order differences in such a value do",
            "whose name and",
            "effective argument value agree with a closed id-less call",
            "An id-less repeat is skipped before its array position is resolved",
            "A named terminal item matches only an open announced call",
            "no same-name candidate starts",
            "identity kind is compatible",
            "a candidate keyed by the same identity kind must carry that identity",
            "cross-kind candidate stays eligible",
            "Position alone never moves arguments to a conflicting identity",
            "An unannounced id-less call at a colliding",
            "announced position cannot be distinguished from a repeat",
            "is dropped",
            "has no schema length bound, so a provider id longer than 64 characters is relayed unchanged",
            "1..64 character reference rule",
            "A Chat stream chunk is decoded from its first choice only",
            "A Chat stream must carry `chat.completion.chunk` documents",
            "A source in-band error followed by the protocol terminal is deliberate",
            "A streamed tool `arguments` value that is exactly `null`",
            "Anthropic `content_block_start` text is not counted as answer content",
            "A translated response has no audio representation",
            "while a translated stream opens a `thinking` block with an empty `signature`",
            "The non-streaming Responses decoder reports one `content.output_audio` warning",
        ):
            self.assertIn(phrase, adapters)
        for stale in (
            "A malformed Chat `stop` value is rejected before any upstream send",
            "a Responses status other than `completed` with no incomplete reason",
            "A clean terminal fails closed on the same bytes",
        ):
            self.assertNotIn(stale, adapters)

        protocol = re.sub(r"\s+", " ", self.read("docs/protocol.md"))
        self.assertIn("More than one top-level member that folds to the same cap name", protocol)
        self.assertIn("fixed 1 MiB quality buffer", protocol)
        self.assertIn("a final Chat `[DONE]` or non-null `finish_reason`", protocol)
        self.assertIn("a whitespace-only value arrives empty and is treated as absent", protocol)
        self.assertIn("a padded numeric value is read as its trimmed spelling", protocol)
        self.assertNotIn("a whitespace-only timeout is a malformed value", protocol)
        self.assertIn("is fed rather than dropped", protocol)
        self.assertIn("withholds or replaces the terminal bytes", protocol)
        self.assertIn("A standalone in-band error line is not a delivery terminal", protocol)
        self.assertIn("a `[DONE]` on a Responses feed is not its terminal marker", protocol)
        self.assertIn("more than 10,000 entries in a Responses `include` array or in a tool `allowed_callers` array", protocol)
        self.assertIn("more than 4,096 blocks in an Anthropic `system` list", protocol)
        self.assertIn("A native passthrough without a configured body rewrite does not apply those codec-only collection bounds", protocol)
        self.assertIn("those rewrites are not a codec decode", protocol)
        self.assertIn("capped at 16,384", protocol)
        self.assertIn("surfaces the non-SSE body as a truncated-stream error", protocol)
        self.assertIn("Discovery authenticates with the resolved target auth header and prefix", protocol)

    def test_operations_known_limits_pin_translation_cap_and_strict_backup_read(self):
        operations = re.sub(r"\s+", " ", self.read("docs/operations.md"))
        self.assertIn("`translated_response_max_bytes` each (default 32 MiB)", operations)
        self.assertIn("502 `response_too_large`", operations)
        routes = re.sub(r"\s+", " ", self.read("docs/routes.md"))
        self.assertIn("restored from the streamed chunk count", routes)
        self.assertIn("up to 1,024 distinct indexes", routes)
        containers = re.sub(r"\s+", " ", self.read("docs/containers.md"))
        self.assertIn(
            "same strict, bounded reader used by config reload and restore, not the boot repair path",
            containers,
        )
        self.assertNotIn("same strict, bounded reader as boot and restore", containers)

        adapters = re.sub(r"\s+", " ", self.read("docs/adapters.md"))
        self.assertIn("`translated_response_max_bytes` each (default 32 MiB)", adapters)
        self.assertIn("502 `response_too_large`", adapters)


if __name__ == "__main__":
    unittest.main()
