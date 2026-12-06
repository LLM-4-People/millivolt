#!/usr/bin/env python3
"""Small offline publication checks; no Git checkout or third-party packages needed."""

from pathlib import Path
import re
from urllib.parse import unquote, urlsplit

from .support import (ROOT,
                       SPARK_HEIGHT_CSS,
                       LOG_CAPTURE_OWNER,
                       artifact_gzip_choke_point_errors,
                       dead_css_class_errors, duplicate_js_function_errors,
                       git_environment, js_template_comment_errors, log_capture_corpus,
                       palette_mirror_errors, python_positional_maxsplit_errors,
                       raw_log_capture_errors,
                       removed_vocabulary_errors, site_palette_errors, source_inventory,
                       spark_height_mirror_errors, static_pairs, tap_target_errors,
                       test_layout_errors, tracked_plugin_binary_errors, vendor_notice_errors)

IGNORED_PATHS = (
    "AGENTS.md", "agents.md", "internal/AGENTS.md",
    "proxy.yaml", "proxy", "stress", "proxy.db", "proxy.db-wal", "proxy.db-shm",
    "proxy.log", "node_modules/fixture/index.js", ".venv/bin/python", "containercheck",
    "tests/__pycache__/fixture.cpython-313.pyc", ".env", ".env.local",
    ".proxy.yaml-incomplete", "operator.local.yaml", "other.db-journal",
    "other.sqlite-wal", "other.sqlite3-shm", "credential.pem", "credential.key",
    "credential.p12", "credential.pfx", "backups/history.json", "captures/request.json",
    "exports/history.jsonl", "profile.pprof", "proxy.test", "bin/proxy",
    "dist/proxy", "test-results/result.json", "playwright-report/index.html",
    "docs_datadoghq_com_.txt", "grafana_com_.txt",
    # Plugin binaries are producer output (cmd/pluginpkg), never source.
    "demo-plugins/dashboard-focus/module.wasm",
    "demo-plugins/dashboard-focus/dashboard-focus.mvplugin",
    "demo-plugins/opencode-usage-limits/module.wasm",
    "demo-plugins/opencode-usage-limits/opencode-usage-limits.mvplugin",
)
PUBLIC_PATHS = (
    "proxy.example.yaml", "cmd/proxy/main.go", "cmd/stress/main.go",
    "internal/config/config.go", "go.mod", "go.sum", "package.json",
    "package-lock.json", ".node-version", ".python-version", "requirements-dev.txt",
    "README.md", "CONTRIBUTING.md", "SECURITY.md", "LICENSE",
    "THIRD_PARTY_NOTICES.md", "internal/web/static/vendor/uplot.LICENSE",
    "docs/architecture.md", "scripts/check.sh", "tests/repository_check.py",
    "Dockerfile", ".dockerignore", "compose.yaml", "compose.dev.yaml", "VERSION",
    "version.go", "cmd/release/main.go", "tests/containercheck/main.go",
    "tests/go.py", "tests/python/go.py", "tests/python/repository.py", "tests/python/browser.py",
    "tests/python/backup_db.py", "tests/python/release.py", "tests/support.py", "tests/README.md",
    "tests/_go/version.go", "tests/_go/internal/config/config.go",
    "tests/ui_check.js", "tests/sw_check.js", "tests/browser_check.py", "tests/explorer_check.py",
    "scripts/licenses/main.go", "deploy/nginx.conf", "docs/reverse-proxy.md",
    "docs/dashboard.md", "docs/images/overview/dashboard.png", "docs/images/explorer/providers.png",
    "docs/images/explorer/models.png", "docs/images/charts/tokens.png", "docs/images/charts/speed-latency.png",
    "docs/images/charts/cost.png", "docs/images/settings/dashboard.png",
    ".github/workflows/check.yml",
    ".github/workflows/docs.yml",
    ".github/dependabot.yml", ".github/pull_request_template.md", ".env.example",
    # The plugin ecosystem owners are public source, never ignored.
    "sdk/go.mod", "sdk/abi/v1/schema.json", "sdk/abi/v1/messages.go",
    "demo-plugins/opencode-usage-limits/go.mod",
    "demo-plugins/opencode-usage-limits/plugin.json",
    "demo-plugins/dashboard-focus/go.mod",
    "demo-plugins/dashboard-focus/plugin.json",
)
# Deliberately limited to the inline/reference-link syntax used by these docs.
LINK = re.compile(r'!?\[[^\]\n]*\]\(\s*(<[^>\n]+>|[^\s)]+)')
REFERENCE = re.compile(r'^\s{0,3}\[[^\]\n]+\]:\s*(<[^>\n]+>|[^\s]+)')
FENCE = re.compile(r'^ {0,3}(' + chr(96) + r'{3,}|~{3,})')
HEADING = re.compile(r'^ {0,3}(#{1,6})(?:[ \t]+(.*?))?[ \t]*$')
CLOSING_HASHES = re.compile(r'[ \t]+#+[ \t]*$')
HTML_ANCHOR = re.compile(r'''<[A-Za-z][^>]*?\s(?:id|name)\s*=\s*["']([^"']+)["'][^>]*>''', re.IGNORECASE)
MARKDOWN_SUFFIXES = (".md", ".markdown")


def heading_slug(text):
    """GitHub's heading slug: rendered text, lowercase, punctuation removed."""
    text = re.sub(r'!\[([^\]]*)\]\([^)]*\)', r'\1', text)
    text = re.sub(r'\[([^\]]*)\]\([^)]*\)', r'\1', text)
    text = text.replace(chr(96), '')
    text = re.sub(r'<[^>]+>', '', text)
    text = re.sub(r'[^\w\s-]', '', text.strip().lower(), flags=re.UNICODE)
    return re.sub(r'\s', '-', text)


def markdown_anchors(text):
    """Local GitHub anchors: heading slugs with duplicate suffixes and HTML ids."""
    anchors = set()
    seen = {}
    fence = None
    for line in text.splitlines():
        marker = FENCE.match(line)
        if marker:
            value = marker.group(1)
            if fence is None:
                fence = value
            elif value[0] == fence[0] and len(value) >= len(fence):
                fence = None
            continue
        if fence is not None:
            continue
        for match in HTML_ANCHOR.finditer(line):
            anchors.add(match.group(1))
        heading = HEADING.match(line)
        if not heading:
            continue
        title = CLOSING_HASHES.sub('', heading.group(2) or '').strip()
        slug = heading_slug(title)
        if not slug:
            continue
        count = seen.get(slug, 0)
        anchors.add(slug if count == 0 else f"{slug}-{count}")
        seen[slug] = count + 1
    return anchors


def markdown_errors(root, names=None):
    root = Path(root).resolve()
    if names is None:
        _, names = source_inventory(root)
    public = set(names)
    directories = {parent.as_posix() for name in names for parent in Path(name).parents}
    files = sorted(root / name for name in names if name.endswith(".md"))
    errors = []
    anchor_cache = {}

    def anchors_for(path):
        if path not in anchor_cache:
            anchor_cache[path] = markdown_anchors(path.read_text(encoding="utf-8"))
        return anchor_cache[path]

    for file in files:
        if file.is_symlink():
            continue
        fence = None
        for number, line in enumerate(file.read_text(encoding="utf-8").splitlines(), 1):
            marker = FENCE.match(line)
            if marker:
                value = marker.group(1)
                if fence is None:
                    fence = value
                elif value[0] == fence[0] and len(value) >= len(fence):
                    fence = None
                continue
            if fence is not None:
                continue
            targets = [match.group(1) for match in LINK.finditer(line)]
            reference = REFERENCE.match(line)
            if reference:
                targets.append(reference.group(1))
            for raw in targets:
                target = raw[1:-1] if raw.startswith("<") else raw
                parsed = urlsplit(target)
                if parsed.scheme or parsed.netloc:
                    continue
                relative = unquote(parsed.path)
                if relative:
                    candidate = (root / relative.lstrip("/") if relative.startswith("/")
                                 else file.parent / relative).resolve()
                    relative_target = candidate.relative_to(root).as_posix() if candidate.is_relative_to(root) else None
                    if (not candidate.exists() or relative_target is None
                            or relative_target not in public and relative_target not in directories):
                        errors.append(f"{file.relative_to(root)}:{number}: missing local link {target}")
                        continue
                    anchor_file = (candidate if candidate.suffix in MARKDOWN_SUFFIXES
                                   and candidate.is_file() else None)
                else:
                    anchor_file = file
                fragment = unquote(parsed.fragment)
                if fragment and anchor_file is not None and fragment not in anchors_for(anchor_file):
                    errors.append(f"{file.relative_to(root)}:{number}: missing local anchor {target}")
    return errors


def typography_errors(root, names):
    errors = []
    root = Path(root)
    for name in names:
        file = root / name
        # A symlink publishes its path, not the potentially private target.
        if file.is_symlink() or not file.is_file():
            continue
        try:
            content = file.read_text(encoding="utf-8")
        except UnicodeDecodeError:
            continue  # Binary assets are not prose or source text.
        if "\0" in content:
            continue
        for number, line in enumerate(content.splitlines(), 1):
            if chr(0x2014) in line:
                errors.append(f"{name}:{number}: use sentence punctuation or '-' instead of an em dash")
    return errors


def publication_errors(root, inventory=None):
    root = Path(root).resolve()
    ignored, files = inventory if inventory is not None else source_inventory(root, (*IGNORED_PATHS, *PUBLIC_PATHS))
    typography = typography_errors(root, files)
    return ([f"sensitive/runtime path is not ignored: {name}" for name in IGNORED_PATHS if name not in ignored]
            + [f"public source is ignored: {name}" for name in PUBLIC_PATHS if name in ignored]
            + typography)


def gzip_corpus(root, names):
    """The Go choke-point detector's one corpus read: every tracked .go file
    the shared discovery owner lists outside tests (the inventory applies the
    repository's ignore policy, so agents/ and build artifacts never enter).
    The two artifact gate files carry the per-file wrap rules, the whole tree
    carries the direct-construction ban, and the repository root (version.go),
    cmd/, internal/, scripts/ and deploy/ are all in scope. Binary assets are
    not source text and never decode, so they never enter the corpus."""
    corpus = []
    for name in names:
        if not name.endswith('.go') or name.startswith('tests/'):
            continue
        try:
            text = (root / name).read_text(encoding='utf-8')
        except UnicodeDecodeError:
            continue
        if '\0' not in text:
            corpus.append((name, text))
    return corpus


def python_hygiene_corpus(root, names):
    """The Python hygiene detector's corpus: every tracked .py file under
    tests/ and scripts/, the gate and tooling code the pinned interpreter
    runs. Binary assets never decode and never enter the corpus."""
    corpus = []
    for name in names:
        if not name.endswith('.py') or not name.startswith(('tests/', 'scripts/')):
            continue
        try:
            text = (root / name).read_text(encoding='utf-8')
        except (OSError, UnicodeDecodeError):
            continue
        if '\0' not in text:
            corpus.append((name, text))
    return corpus


def check(root):
    root = Path(root).resolve()
    inventory = source_inventory(root, (*IGNORED_PATHS, *PUBLIC_PATHS))
    pairs = static_pairs(inventory[1])
    # The Go choke-point detector consumes (name, text) pairs like the
    # static detectors; gzip_corpus owns the assembly.
    gzip_pairs = gzip_corpus(root, inventory[1])
    log_pairs = log_capture_corpus(root, inventory[1])
    python_pairs = python_hygiene_corpus(root, inventory[1])
    return (markdown_errors(root, inventory[1]) + publication_errors(root, inventory)
            + test_layout_errors(inventory[1])
            + dead_css_class_errors(pairs)
            + duplicate_js_function_errors(pairs)
            + removed_vocabulary_errors(pairs)
            + js_template_comment_errors(pairs)
            + spark_height_mirror_errors(pairs)
            + tap_target_errors(pairs)
            + vendor_notice_errors(pairs)
            + palette_mirror_errors(pairs)
            + site_palette_errors(pairs)
            + artifact_gzip_choke_point_errors(gzip_pairs)
            + raw_log_capture_errors(log_pairs)
            + python_positional_maxsplit_errors(python_pairs)
            + tracked_plugin_binary_errors(root))


def main():
    try:
        errors = check(ROOT)
    except (OSError, RuntimeError, ValueError) as error:
        raise SystemExit("repository check: " + str(error)) from error
    if errors:
        raise SystemExit("\n".join(errors))
    print("repository checks passed: local Markdown targets, publication ignore rules, "
          "typography, dead stylesheet classes, coarse-pointer tap targets, "
          "duplicated helpers, retired vocabulary, vendored-notice versions, "
          "template comments, spark height mirror, static palette mirror, site palette "
          "ownership, artifact gzip choke point, test log capture ownership, "
          "Python positional-maxsplit hygiene, tracked plugin binaries")


if __name__ == "__main__":
    main()
