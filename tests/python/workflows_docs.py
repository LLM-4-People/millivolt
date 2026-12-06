"""GitHub path filters and the inline docs-only classifier proof."""

from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import tempfile
from fnmatch import fnmatchcase
from pathlib import Path

from .workflows_support import ROOT, non_comment_lines, shell_declaration

# The one docs-only validation command set: docs.yml and check.yml's
# docs-only promotion validation must both run every line, because the full
# unit gate does not run on Markdown-only pushes or docs-only promotions.
# The gen lines byte-gate the generated Markdown surfaces (the SDK contract
# and the skill references) on exactly those paths (R2-C4); both are offline
# stdlib-only runs, so the docs job needs no module downloads. The bounded
# config -run line guards the generated settings reference and the prose
# default claims (R3-C3): docs/settings.md and the root prose pages classify
# as docs-only, so their Go owners must run on this path too, not only in the
# code-bearing shard. The bounded sdk -run line guards the hand-written skill
# contract prose (SKILL.md, sdk/README.md, demo-plugins/README.md) whose pins
# otherwise run only in the demos leg (R4-C2); sdk/go.mod is stdlib-only, so it
# is offline too. The MCP documentation command owns docs/mcp.md and
# docs/routes.md, and the bounded pluginpkg command owns the demo README
# manifest examples. The readability line closes the root README.md wall-of-text
# arm, the one non-embedded readability source (R4-C2). Go is already set up on
# both consumers for the MCP line. The completeness census in
# tests.python.workflows ties every non-embedded docs-only surface to a gate
# here, so a new uncovered surface reddens instead of drifting green.
DOCS_VALIDATION_COMMANDS = (
    "python3 -m pip install --require-hashes -r requirements-docs.txt",
    "python3 -B -m tests.repository_check",
    "python3 -B -O -m tests.python.docs_readability",
    "python3 -B -O -m tests.python.site",
    "python3 -B -O -m tests.python.gallery",
    "python3 -B -O -m tests.python.repository",
    "python3 -B -O -m tests.python.workflows",
    "python3 -B -O -m tests.python.mcp_docs",
    "python3 -B -m tests.go test -mod=readonly ./internal/mcp -count=1",
    "python3 -B -m tests.go test -mod=readonly ./internal/config -count=1 -run 'TestSettingsReferenceMatchesTheCode|TestSettingsReferenceCoversEveryOwner|TestProseDefaultsMatchTheSettingsReference'",
    "python3 -B -m tests.go test -mod=readonly ./cmd/pluginpkg -count=1 -run '^TestDemoReadmeManifestExamples$'",
    "(cd sdk && go run -mod=readonly ./cmd/gen -check)",
    "(cd sdk && go run -mod=readonly ./cmd/gen -skill -check)",
    "(cd sdk && go test -mod=readonly -count=1 -run 'TestSkillCapabilityListMatchesSchema|TestSkillBuildModeMatchesProducer|TestSkillAbiProseMatchesSchema|TestBuildModeCopyCompleteness' ./abi/v1/)",
)


# The non-embedded docs-only surface census (R4-C2). DOCS_VALIDATION_COMMANDS
# is the enforced minimum; this census mechanically derives every docs-only-
# classified surface (git ls-files matching the promotion classifier patterns)
# and requires each to carry a declared classification. Embedded twins rely on
# the site byte gate unless DOCS_TWIN_CONTRACTS requires an additional owner.
# A COVERED surface names the owner gate that must be present in
# DOCS_VALIDATION_COMMANDS; a DESCRIPTIVE-PROSE surface has no contract gate by
# explicit declaration; a DEFERRED-AUTH surface names the user authorization its
# gate landing is sequenced with. A new unclassified surface or a removed
# COVERED gate reddens, so the hand-enumerated owner list cannot silently miss a
# sibling surface.
#
# Gate identifiers are distinctive fragments of the owner command lines, not
# copies: the census asserts some owner line carries the fragment, so removing
# the line reddens without duplicating the command string here.
DOCS_SURFACE_CLASSIFICATION = (
    ("skills/millivolt-plugin/SKILL.md", "covered", "TestSkillCapabilityListMatchesSchema"),
    ("skills/millivolt-plugin/references/*.md", "covered", "-skill -check"),
    ("sdk/README.md", "covered", "TestSkillCapabilityListMatchesSchema"),
    ("sdk/abi/v1/contract.md", "covered", "./cmd/gen -check)"),
    ("demo-plugins/README.md", "covered", "TestSkillCapabilityListMatchesSchema"),
    ("README.md", "covered", "tests.python.docs_readability"),
    ("docs/images/brand/*", "covered", "tests.python.site"),
    ("docs/images/diagrams/*", "descriptive-prose", None),
    ("site-src/**", "covered", "tests.python.site"),
    ("scripts/build_site.py", "covered", "tests.python.site"),
    ("internal/docs/docs.json", "covered", "tests.python.site"),
    ("requirements-docs.txt", "covered", "requirements-docs.txt"),
    (".github/workflows/docs.yml", "covered", "tests.python.workflows"),
    (".github/workflows/pages.yml", "covered", "tests.python.workflows"),
    ("DESIGN.md", "covered", "TestProseDefaultsMatchTheSettingsReference"),
    ("PRODUCT.md", "covered", "tests.python.repository"),
    ("tests/README.md", "descriptive-prose", None),
    (".github/pull_request_template.md", "descriptive-prose", None),
    ("demo-plugins/dashboard-focus/README.md", "descriptive-prose", None),
    ("demo-plugins/opencode-usage-limits/README.md", "descriptive-prose", None),
)

# Embedded docs.json twins normally rely on the site byte gate. These pages
# also have source-owned contracts, so their twin row must carry that owner gate
# on both docs-only paths. The census consults this table before its default
# twin skip; an unlisted twin keeps the site-only contract.
DOCS_TWIN_CONTRACTS = (
    ("docs/mcp.md", "covered", "tests.python.mcp_docs"),
    ("docs/routes.md", "covered", "tests.python.mcp_docs"),
)

# The gallery evidence gate (tests.python.gallery: render.check,
# manifest.verify, caption pins and the capture-config byte check) runs on both
# docs-only paths. The census derives the plate set from capture.json, so every
# recaptured plate stays classified and a removed owner gate reddens.
GALLERY_SURFACE_CLASSIFICATION = ("covered", "tests.python.gallery")


def docs_census_registry(root: Path) -> tuple[set[str], set[str]]:
    """Read and validate the embedded-twin and gallery registries."""
    try:
        document = json.loads((root / "internal/docs/docs.json").read_text(encoding="utf-8"))
        pages = document["pages"]
        if not isinstance(pages, list):
            raise ValueError("docs.json pages must be a list")
        twins = set()
        for page in pages:
            if not isinstance(page, dict) or not isinstance(page.get("path"), str):
                raise ValueError("docs.json page must carry a string path")
            twins.add(page["path"])
        capture = json.loads((root / "docs/images/capture.json").read_text(encoding="utf-8"))
        plates = capture["plates"]
        if not isinstance(plates, list):
            raise ValueError("capture plates must be a list")
        gallery = {"docs/images/capture.json"}
        for plate in plates:
            if not isinstance(plate, dict) or not isinstance(plate.get("path"), str):
                raise ValueError("capture plate must carry a string path")
            gallery.add("docs/" + plate["path"])
        return twins, gallery
    except (OSError, ValueError, KeyError, TypeError) as error:
        raise ValueError(f"cannot read the embedded twins or capture registry: {error}") from error


def docs_surface_errors(surfaces, twins, gallery, commands,
                        classifications=DOCS_SURFACE_CLASSIFICATION,
                        twin_contracts=DOCS_TWIN_CONTRACTS,
                        gallery_classification=GALLERY_SURFACE_CLASSIFICATION) -> list[str]:
    """Classify an already discovered docs-only surface set."""
    errors = []
    contracts = {}
    for path, kind, gate in twin_contracts:
        if path in contracts:
            errors.append(f"docs census: duplicate twin contract for {path}")
        contracts[path] = (kind, gate)
        if path not in twins:
            errors.append(f"docs census: required twin {path} is absent from the embedded registry")
    for surface in sorted(set(surfaces)):
        if surface in twins:
            contract = contracts.get(surface)
            if contract is None:
                continue
            kind, gate = contract
            if kind != "covered" or not gate:
                errors.append(f"docs census: required twin {surface} must name a covered owner gate")
            elif not any(gate in line for line in commands):
                errors.append(f"docs census: required twin {surface} owner gate {gate!r} is absent from DOCS_VALIDATION_COMMANDS")
            continue
        if surface in gallery:
            kind, gate = gallery_classification
        else:
            kind, gate = next(((kind, gate) for pattern, kind, gate in classifications
                               if fnmatchcase(surface, pattern)), (None, None))
        if kind is None:
            errors.append(f"docs census: non-embedded docs-only surface {surface} has no classification")
        elif kind == "covered" and (not gate or not any(gate in line for line in commands)):
            errors.append(f"docs census: {surface} owner gate {gate!r} is absent from DOCS_VALIDATION_COMMANDS")
    return errors


def docs_surface_census_errors(patterns: str, *, root: Path | None = None) -> list[str]:
    """Require every docs-only surface to carry its effective classification.

    The surface set is derived mechanically: git ls-files matching the
    promotion classifier's shell-case patterns (a case `*` matches `/`, which
    fnmatchcase models). A docs.json twin normally relies on the site byte gate,
    but DOCS_TWIN_CONTRACTS is consulted first so a required source contract
    cannot disappear behind that skip. The gallery evidence set comes from the
    capture registry, so a recaptured plate stays classified while an
    unregistered new image reddens as unclassified.
    """
    root = Path(__file__).resolve().parents[2] if root is None else root
    result = subprocess.run(["git", "ls-files"], cwd=root, capture_output=True,
                            text=True, timeout=30, check=False)
    if result.returncode != 0:
        return ["docs census: git ls-files failed: " + (result.stderr or result.stdout).strip()]
    try:
        twins, gallery = docs_census_registry(root)
    except ValueError as error:
        return ["docs census: " + str(error)]
    case_patterns = patterns.split()
    surfaces = [surface for surface in result.stdout.splitlines()
                if any(fnmatchcase(surface, pattern) for pattern in case_patterns)]
    return docs_surface_errors(surfaces, twins, gallery, DOCS_VALIDATION_COMMANDS)


def docs_census_behavior_errors() -> list[str]:
    """Exercise every census refusal and the covered gallery gate."""
    commands = DOCS_VALIDATION_COMMANDS
    required_twins = {"docs/mcp.md", "docs/routes.md"}
    without_mcp = tuple(line for line in commands if "tests.python.mcp_docs" not in line)
    without_readability = tuple(line for line in commands if "tests.python.docs_readability" not in line)
    without_gallery = tuple(line for line in commands if "tests.python.gallery" not in line)
    cases = (
        ("unclassified surface", ["docs/new.md"], required_twins, set(), commands, "no classification"),
        ("covered surface with gate removed", ["README.md"], required_twins, set(),
         without_readability, "owner gate"),
        ("gallery surface with gate removed", ["docs/images/capture.json"], required_twins,
         {"docs/images/capture.json"}, without_gallery, "owner gate"),
        ("required twin with gate removed", ["docs/mcp.md"], required_twins, set(),
         without_mcp, "required twin"),
        ("duplicate twin contract", [], required_twins, set(), commands, "duplicate twin",
         (("docs/mcp.md", "covered", "tests.python.mcp_docs"),
          ("docs/mcp.md", "covered", "tests.python.mcp_docs"))),
    )
    errors = []
    for case in cases:
        label, surfaces, twins, gallery, selected_commands, needle, *rest = case
        selected = docs_surface_errors(
            surfaces, twins, gallery, selected_commands,
            twin_contracts=rest[0] if rest else DOCS_TWIN_CONTRACTS)
        if not any(needle in error for error in selected):
            errors.append(f"workflows self-check: docs census {label} must fail with {needle!r}")
    covered_gallery = docs_surface_errors(
        ["docs/images/capture.json"], {"docs/mcp.md", "docs/routes.md"},
        {"docs/images/capture.json"}, commands)
    if covered_gallery:
        errors.append("workflows self-check: the covered gallery gate must stay classified")
    with tempfile.TemporaryDirectory(prefix="millivolt-docs-census-") as temp:
        root = Path(temp)
        (root / "internal/docs").mkdir(parents=True)
        (root / "docs/images").mkdir(parents=True)
        (root / "internal/docs/docs.json").write_text('{"pages": "bad"}', encoding="utf-8")
        (root / "docs/images/capture.json").write_text('{"plates": []}', encoding="utf-8")
        try:
            docs_census_registry(root)
        except ValueError as error:
            if "pages must be a list" not in str(error):
                errors.append(f"workflows self-check: malformed registry must name its defect: {error}")
        else:
            errors.append("workflows self-check: a malformed embedded registry must fail")
        git_errors = docs_surface_census_errors("docs/**", root=root)
        if not any("git ls-files failed" in error for error in git_errors):
            errors.append("workflows self-check: a git ls-files failure must fail the census")
    return errors


def github_glob(pattern: str, path: str) -> bool:
    """Match one repository path against GitHub's paths-filter glob syntax.

    GitHub treats `*` as any run without `/`, `**` as any run including `/`,
    and a leading `**/` as zero or more directories. A plain `fnmatch` would
    require a directory, so `**/*.md` would not cover root `README.md`.
    """
    # `?` is not modeled: no policy pattern uses it, and GitHub's filter
    # syntax for it is not plain single-character matching. Fail closed so a
    # future `?` pattern must extend the helper instead of passing vacuously.
    if "?" in pattern:
        raise ValueError(
            "github_glob does not model GitHub's `?` filter syntax; "
            "no policy pattern uses it, so extend this helper before adding one")
    translated = []
    index = 0
    while index < len(pattern):
        character = pattern[index]
        if character == "*" and pattern.startswith("**", index):
            index += 2
            if index < len(pattern) and pattern[index] == "/":
                translated.append("(?:.*/)?")
                index += 1
            else:
                translated.append(".*")
            continue
        if character == "*":
            translated.append("[^/]*")
        else:
            translated.append(re.escape(character))
        index += 1
    return re.fullmatch("".join(translated), path) is not None


def ignored_samples(pattern: str) -> tuple[str, ...]:
    """Return concrete paths that represent one paths-ignore pattern.

    Nested samples are deliberate: a shallow `docs/sample` or `site-src/sample`
    would keep passing when the pattern silently narrows to a single level. The
    root and nested Markdown samples keep a docs/** path from masking a missing
    `**/*.md` match, and prove that `*.md` cannot cover a nested file.
    """
    fixed = {
        "docs/**": ("docs/nested/sample", "docs/a/b/sample"),
        "site-src/**": ("site-src/nested/sample", "site-src/a/b/sample"),
        "**/*.md": ("README.md", "docs/nested/README.md"),
        # Narrowed mutation forms keep the same depth sample, so the coverage
        # proof fails when the glob stops covering nested paths.
        "docs/*": ("docs/nested/sample", "docs/a/b/sample"),
        "docs/*/*": ("docs/nested/sample", "docs/a/b/sample"),
        "site-src/*": ("site-src/nested/sample", "site-src/a/b/sample"),
        "site-src/*/*": ("site-src/nested/sample", "site-src/a/b/sample"),
        "*.md": ("README.md", "docs/nested/README.md"),
    }
    if pattern in fixed:
        return fixed[pattern]
    if "*" not in pattern:
        return (pattern,)
    return ((pattern.replace("**/", "")
             .replace("**", "nested/sample")
             .replace("*", "sample")),)


def docs_coverage_errors(ignored_paths: list[str], docs_paths: list[str]) -> list[str]:
    """Require every ignored pattern sample to match both sides of the filter."""
    errors = []
    for ignored_path in ignored_paths:
        for sample in ignored_samples(ignored_path):
            if not github_glob(ignored_path, sample):
                errors.append(f"check.yml: sample {sample} does not match paths-ignore {ignored_path}")
            covered = ignored_path in docs_paths or any(
                github_glob(pattern, sample) for pattern in docs_paths)
            if not covered:
                errors.append(f"docs.yml: no docs path covers check.yml paths-ignore {ignored_path} ({sample})")
    return errors


DOCS_CASE_OVERRIDES = {"**/*.md": "*.md"}
CHECK_WORKFLOW = ".github/workflows/check.yml"
WORKFLOW_SUFFIXES = (".yml", ".yaml")
WORKFLOW_FAMILY_GLOB = ".github/workflows/*.yml"
WORKFLOW_FAMILY_YAML_GLOB = ".github/workflows/*.yaml"
WORKFLOW_SAMPLE_PATHS = (CHECK_WORKFLOW, ".github/workflows/example.yaml")
WORKFLOW_DOCS_ERROR = "check.yml: DOCS_PATH_PATTERNS must not classify a workflow file as docs-only"


def shell_case_family(patterns: list[str]) -> set[str]:
    """Map GitHub paths-ignore globs to DOCS_PATH_PATTERNS shell case globs.

    A shell case `*` also matches `/`, so `**/*.md` becomes `*.md`. Everything
    else is passed through unchanged, including the explicit docs/site workflow
    files, so code-bearing check.yml is never classified as docs-only.
    """
    return {DOCS_CASE_OVERRIDES.get(pattern, pattern) for pattern in patterns}


def docs_pattern_errors(patterns: set[str], expected: set[str]) -> list[str]:
    """Validate DOCS_PATH_PATTERNS against the paths-ignore family."""
    errors = []
    if patterns != expected:
        missing = sorted(expected - patterns)
        unexpected = sorted(patterns - expected)
        errors.append(
            "check.yml: DOCS_PATH_PATTERNS must equal the paths-ignore family mapped "
            f"to shell case globs (missing: {missing}; unexpected: {unexpected})")
    if any(fnmatchcase(path, pattern)
           for path in WORKFLOW_SAMPLE_PATHS for pattern in patterns):
        errors.append(WORKFLOW_DOCS_ERROR)
    return errors


def github_glob_errors() -> list[str]:
    """Pin GitHub glob translation with positive and negative samples."""
    cases = (
        ("docs/**", "README.md", False),
        ("**/*.md", CHECK_WORKFLOW, False),
        ("**/*.md", "README.md", True),
        ("a/**/b/**/c.md", "a/b/c.md", True),
        ("a/**/b/**/c.md", "a/x/b/y/c.md", True),
        ("a/**/b/**/c.md", "a/x/c.md", False),
    )
    return [
        f"workflows self-check: github_glob({pattern!r}, {path!r}) must be {expected}"
        for pattern, path, expected in cases
        if github_glob(pattern, path) is not expected
    ]


DOCS_PATH_SAMPLES = (
    ("docs/operations.md", True),
    ("docs/a/b/sample", True),
    ("site-src/templates/base.html", True),
    ("site-src/a/b/sample", True),
    ("README.md", True),
    ("docs/nested/README.md", True),
    ("LICENSE", True),
    ("scripts/build_site.py", True),
    ("requirements-docs.txt", True),
    ("internal/docs/docs.json", True),
    ("internal/docs/docs.go", False),
    (".github/workflows/docs.yml", True),
    (".github/workflows/pages.yml", True),
    # security.yml runs govulncheck against the dependency graph and
    # dependency-review.yml runs a third-party action on pull-request code, so
    # neither is docs-only: a change there must pass the full gate.
    (".github/workflows/dependency-review.yml", False),
    (".github/workflows/security.yml", False),
    (".github/workflows/check.yml", False),
    ("scripts/check.sh", False),
    ("scripts/dev.sh", False),
    ("internal/web/main.go", False),
    ("cmd/proxy/main.go", False),
    ("tests/support.py", False),
)


RELEASE_PATH_SAMPLES = (
    # Shipped artifacts: compiled, embedded or copied into the image.
    ("VERSION", True),
    ("version.go", True),
    ("go.mod", True),
    ("go.sum", True),
    ("proxy.example.yaml", True),
    ("Dockerfile", True),
    (".dockerignore", True),
    ("LICENSE", True),
    ("THIRD_PARTY_NOTICES.md", True),
    ("cmd/proxy/main.go", True),
    ("internal/docs/docs.go", True),
    ("internal/docs/docs.json", False),
    ("internal/plugins/wasmfixture/wasmfixture.go", False),
    ("internal/web/static/js/theme_boot.js", True),
    ("scripts/licenses/main.go", True),
    # Nested SDK, demo, skill and packaging modules are build inputs or
    # operator tooling, not files copied into the proxy image.
    ("sdk/abi/v1/schema.go", False),
    ("demo-plugins/dashboard-focus/main.go", False),
    ("skills/millivolt-plugin/SKILL.md", False),
    ("cmd/pluginpkg/main.go", False),
    # Everything else is release-free. Tests and workflows still need the
    # full gate when they are not docs-only, but they do not ship.
    ("docs/operations.md", False),
    ("docs/images/overview/dashboard.png", False),
    ("README.md", False),
    ("CONTRIBUTING.md", False),
    ("AGENTS.md", False),
    ("site-src/assets/site.css", False),
    ("scripts/build_site.py", False),
    ("scripts/site_media.py", False),
    ("scripts/site_plates.py", False),
    ("scripts/brand/build.py", False),
    ("scripts/gallery/data.py", False),
    ("scripts/check.sh", False),
    ("scripts/dev.sh", False),
    ("tests/support.py", False),
    ("tests/python/gallery.py", False),
    ("tests/_go/internal/web/js_mirrors.go", False),
    (".github/workflows/check.yml", False),
    (".github/workflows/docs.yml", False),
    (".github/workflows/pages.yml", False),
    (".github/social-preview.png", False),
    ("cmd/release/main.go", False),
    ("cmd/mvctl/main.go", False),
    ("cmd/stress/main.go", False),
    ("cmd/docgen/main.go", False),
    ("tools.go", False),
    ("requirements-docs.txt", False),
    ("requirements-dev.txt", False),
    ("package.json", False),
    ("package-lock.json", False),
)


def release_classifier_errors(run: str, patterns: str, exemptions: str = "") -> list[str]:
    """Exercise the inline release classifier over shipped and non-shipped paths."""
    body = shell_declaration(run, "is_release_path")
    if not body:
        return ["check.yml: inline release classifier is missing"]
    if shutil.which("bash") is None:
        return ["workflows self-check: bash is required to exercise the release classifier"]
    script = "set -euo pipefail\n" + body + '\nis_release_path "$1"\n'
    errors = []
    for path, expected in RELEASE_PATH_SAMPLES:
        result = subprocess.run(
            ["bash", "-c", script, "bash", path],
            env={**os.environ, "RELEASE_PATH_PATTERNS": patterns,
                 "RELEASE_EXEMPT_PATTERNS": exemptions},
            capture_output=True, text=True, timeout=10, check=False)
        actual = result.returncode == 0
        if actual is not expected:
            errors.append(f"check.yml: inline release classifier must classify {path} as "
                          f"{'shipped' if expected else 'release-free'}")
    return errors


def release_pattern_errors(patterns: str) -> list[str]:
    """Require every declared release pattern to cover a sampled shipped path."""
    if not patterns:
        return ["check.yml: the release filter must not be empty"]
    errors = []
    for pattern in patterns.split():
        if not any(fnmatchcase(path, pattern)
                   for path, expected in RELEASE_PATH_SAMPLES if expected):
            errors.append(f"check.yml: release pattern {pattern} covers no sampled shipped path")
    return errors


def release_exemption_errors(exemptions: str) -> list[str]:
    """Keep generated docs and test-only fixture builders out of releases."""
    errors = []
    for pattern in ("internal/docs/docs.json", "internal/plugins/wasmfixture/**"):
        if pattern not in exemptions.split():
            errors.append(f"check.yml: {pattern} must be release-free")
    return errors


def dockerfile_copy_sources(text: str) -> list[str]:
    """Return the source operands of every Dockerfile COPY, flag-free."""
    lines: list[str] = []
    buffer = ""
    for line in text.splitlines():
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        if stripped.endswith("\\"):
            buffer += stripped[:-1] + " "
            continue
        lines.append(buffer + stripped)
        buffer = ""
    if buffer:
        lines.append(buffer)
    sources: list[str] = []
    for line in lines:
        parts = line.split()
        if not parts or parts[0].upper() != "COPY":
            continue
        if any(part.startswith("--from=") for part in parts):
            continue
        args = [part for part in parts[1:] if not part.startswith("--")]
        if len(args) >= 2:
            sources.extend(args[:-1])
    return sources


def embed_targets() -> list[tuple[str, str]]:
    """Return (go file, repository-relative target) for every go:embed line."""
    files = [ROOT / "version.go"]
    files.extend(sorted((ROOT / "internal").rglob("*.go")))
    files.extend(sorted((ROOT / "cmd").rglob("*.go")))
    files.extend(sorted((ROOT / "scripts" / "licenses").rglob("*.go")))
    targets: list[tuple[str, str]] = []
    for path in files:
        text = path.read_text(encoding="utf-8")
        for match in re.finditer(r"(?m)^\s*//go:embed\s+(.+)$", text):
            for pattern in match.group(1).split():
                if pattern.startswith("all:"):
                    pattern = pattern[4:]
                target = (path.parent / pattern).relative_to(ROOT).as_posix()
                targets.append((path.relative_to(ROOT).as_posix(), target))
    return targets


def release_shipped_input_errors(patterns: str, exemptions: str) -> list[str]:
    """Require every image COPY source and go:embed target to be release-bearing."""
    def covered(path: str) -> bool:
        if any(fnmatchcase(path, exemption) for exemption in exemptions.split()):
            return True
        return any(fnmatchcase(path, pattern) for pattern in patterns.split())

    def sample(path: str) -> str:
        path = path.rstrip("/")
        if "*" in path:
            return path.replace("**", "nested/sample").replace("*", "sample")
        if (ROOT / path).is_dir():
            return path + "/sample"
        return path

    errors = []
    for source in dockerfile_copy_sources((ROOT / "Dockerfile").read_text(encoding="utf-8")):
        if not covered(sample(source)):
            errors.append(f"check.yml: Dockerfile COPY source {source} is not release-bearing")
    for go_file, target in embed_targets():
        if not covered(sample(target)):
            errors.append(f"check.yml: go:embed target {target} in {go_file} is not release-bearing")
    return errors


def docs_classifier_errors(run: str, patterns: str) -> list[str]:
    """Exercise the inline classifier over tracked docs and non-docs prefixes."""
    body = shell_declaration(run, "is_docs_path")
    if not body:
        return ["check.yml: inline docs classifier is missing"]
    if shutil.which("bash") is None:
        return ["workflows self-check: bash is required to exercise the docs classifier"]
    script = "set -euo pipefail\n" + body + "\nis_docs_path \"$1\"\n"
    errors = []
    for path, expected in DOCS_PATH_SAMPLES:
        result = subprocess.run(
            ["bash", "-c", script, "bash", path],
            env={**os.environ, "DOCS_PATH_PATTERNS": patterns},
            capture_output=True, text=True, timeout=10, check=False)
        actual = result.returncode == 0
        if actual is not expected:
            errors.append(f"check.yml: inline docs classifier must classify {path} as "
                          f"{'docs' if expected else 'code'}")
    return errors


def docs_only_fail_open_errors(run: str) -> list[str]:
    """Prove docs-only classification follows the diff and fails closed.

    The promotion step is executed with a fake git. A code path must classify as
    a full gate, a docs-only path as docs-only, a tooling path as full-gate but
    release-free, and a docs-only shipped notice as release-bearing. A failing
    diff must abort before writing a classification. The step's own `set -euo pipefail` is
    required as a command line and is never injected here: a missing `set -e`
    must fail the static contract instead of being masked by the harness. The
    classifier is inline, so a malicious `scripts/docs-paths.sh` in the
    candidate checkout must have no effect. A non-ancestor main or a head that
    is not the current testing tip must fail the step.
    """
    if shutil.which("bash") is None:
        return ["workflows self-check: bash is required to exercise docs-only classification"]
    if "set -euo pipefail" not in non_comment_lines(run):
        return ["workflows self-check: docs-only classification must keep set -euo pipefail as a command line"]
    if "source scripts/docs-paths.sh" in non_comment_lines(run):
        return ["workflows self-check: docs-only classification must not source the candidate classifier"]
    fake_git = """git() {
  if [ "$1" = "-c" ]; then shift 2; fi
  case "$1" in
    fetch) return 0 ;;
    merge-base)
      if [ "$2" = "--is-ancestor" ]; then return "${FAKE_MAIN_ANCESTOR:-0}"; fi
      echo base
      return 0
      ;;
    rev-parse) echo "${FAKE_TIP:-testing}"; return 0 ;;
    diff)
      case "${FAKE_DIFF_MODE:-fail}" in
        code) printf '%s\\n' "internal/web/main.go"; return 0 ;;
        docs) printf '%s\\n' "README.md" "docs/operations.md"; return 0 ;;
        tooling) printf '%s\\n' "tests/support.py" ".github/workflows/check.yml"; return 0 ;;
        license) printf '%s\\n' "LICENSE"; return 0 ;;
        *) return 7 ;;
      esac
      ;;
    *) return 0 ;;
  esac
}
"""
    script = fake_git + run + '\necho "reached-after-diff"\n'
    scenarios = (
        ("code", {}, 0, "", {"docs_only": "false", "release_needed": "true"}),
        ("docs", {}, 0, "reached-after-diff", {"docs_only": "true", "release_needed": "false"}),
        ("tooling", {}, 0, "reached-after-diff", {"docs_only": "false", "release_needed": "false"}),
        # The shipped notice is deliberately docs-only for the gate and
        # release-bearing for the image.
        ("license", {}, 0, "reached-after-diff", {"docs_only": "true", "release_needed": "true"}),
        ("fail", {}, None, "", {}),
        ("docs", {"FAKE_TIP": "elsewhere"}, 1, "current testing tip", {}),
        ("docs", {"FAKE_MAIN_ANCESTOR": "1"}, 1, "Merge main back into testing", {}),
    )
    with tempfile.TemporaryDirectory(prefix="millivolt-docs-only-") as temp:
        scripts = Path(temp) / "scripts"
        scripts.mkdir()
        # A candidate checkout can carry any script it wants. The inline
        # classifier must ignore it, so a code diff still classifies as code.
        (scripts / "docs-paths.sh").write_text(
            "#!/usr/bin/env bash\nis_docs_path() { return 0; }\n", encoding="utf-8")
        for index, (mode, overrides, expected_code, needle, expected_output) in enumerate(scenarios):
            output = Path(temp) / f"github-output-{index}"
            env = {**os.environ, "GITHUB_OUTPUT": str(output),
                   "HEAD_SHA": "testing", "DOCS_PATH_PATTERNS": "docs/** *.md LICENSE",
                   "RELEASE_PATH_PATTERNS": "internal/** LICENSE",
                   "FAKE_DIFF_MODE": mode, **overrides}
            try:
                result = subprocess.run(
                    ["bash", "-c", script], env=env, cwd=temp, capture_output=True,
                    text=True, timeout=10, check=False)
            except (OSError, subprocess.TimeoutExpired) as error:
                return [f"workflows self-check: docs-only {mode} proof: {error}"]
            if expected_code is None:
                if result.returncode == 0:
                    return [f"workflows self-check: a {mode} diff must abort classification"]
            elif result.returncode != expected_code:
                return [f"workflows self-check: a {mode} diff must exit {expected_code}, "
                        f"got {result.returncode}: {(result.stderr or result.stdout).strip()}"]
            if needle and needle.lower() not in (result.stdout + result.stderr).lower():
                return [f"workflows self-check: a {mode} diff must report {needle!r}"]
            actual = {}
            if output.exists():
                actual = dict(line.split("=", 1) for line in
                              output.read_text(encoding="utf-8").splitlines() if "=" in line)
            if actual != expected_output:
                return [f"workflows self-check: a {mode} diff must write {expected_output!r}, got {actual!r}"]
            if expected_code != 0 and "reached-after-diff" in result.stdout:
                return [f"workflows self-check: a rejected {mode} classification must not continue"]
            if expected_code == 0 and "reached-after-diff" not in result.stdout:
                return [f"workflows self-check: a {mode} classification must continue"]
    return []
