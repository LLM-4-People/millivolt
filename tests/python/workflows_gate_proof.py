"""Check-run fixtures and the canonical testing gate shell proofs."""

from __future__ import annotations

import json
import os
import shutil
import subprocess
import tempfile
from pathlib import Path

from .workflows_jobs import GATE_CHECK_NAMES
from .workflows_support import (
    check_run_page,
    missing_commands,
    non_comment_lines,
    shell_declaration,
    shell_function,
    workflow_run_page,
    write_fixture,
)

GATE_FUNCTIONS = (
    "canonical_runs",
    "canonical_run",
    "suite_outcome",
)


def check_run(name: str, conclusion: str | None = "success", status: str = "completed",
              suite: int = 1) -> dict:
    return {"name": name, "status": status, "conclusion": conclusion,
            "check_suite": {"id": suite}}


GATED_RUNS = (
    check_run("unit"),
    check_run("browser"),
    check_run("container (linux/amd64)"),
    check_run("container (linux/arm64)"),
)
SKIPPED_GATED_RUNS = (
    check_run("unit", "skipped"),
    check_run("browser", "skipped"),
    check_run("container (linux/amd64)", "skipped"),
    check_run("container (linux/arm64)", "skipped"),
)


def run_record(sha: str, suite: int = 1, status: str = "completed",
               conclusion: str | None = "success",
               path: str = ".github/workflows/check.yml", event: str = "push",
               branch: str = "testing", created: str = "2026-01-01T00:00:00Z",
               run_id: int = 1) -> dict:
    return {
        "head_sha": sha,
        "path": path,
        "event": event,
        "head_branch": branch,
        "status": status,
        "conclusion": conclusion,
        "check_suite_id": suite,
        "created_at": created,
        "id": run_id,
    }


def commit_document(tree: str, parent: str | None, files: list,
                    second_parent: str | None = None) -> dict:
    """Model one GitHub commit response, including both parents and files."""
    parents = [{"sha": parent}] if parent else []
    if second_parent:
        parents.append({"sha": second_parent})
    entries = [file if isinstance(file, dict) else {"filename": file, "status": "modified"}
               for file in files]
    return {"commit": {"tree": {"sha": tree}}, "parents": parents,
            "files": entries}


def suite_outcome_errors(run: str) -> list[str]:
    """Exercise the canonical suite classifier over synthetic check runs.

    The workflow owns the predicate; this test sources the same shell function
    and feeds it payloads instead of imitating its jq logic. A qualifying gate
    is one check suite containing completed, successful `unit`, `browser` and
    both native container legs. Names from any other suite, pending and failed
    duplicates, and skipped leftovers are all classified explicitly.
    """
    missing = [name for name in GATE_FUNCTIONS if not shell_function(run, name)]
    if missing:
        return ["check.yml: full-gate proof is missing " + ", ".join(missing)]
    if shutil.which("bash") is None or shutil.which("jq") is None:
        return ["workflows self-check: bash and jq are required to exercise the suite classifier"]
    body = "\n".join(shell_declaration(run, name) for name in GATE_FUNCTIONS)
    script = "set -euo pipefail\n" + body + '\nsuite_outcome "$1" "$2"\n'

    def outcome(payload: dict, suite: int = 1) -> str:
        result = subprocess.run(
            ["bash", "-c", script, "bash", json.dumps(payload, separators=(",", ":")), str(suite)],
            capture_output=True, text=True, timeout=10, check=False)
        if result.returncode != 0:
            raise RuntimeError((result.stderr or result.stdout).strip())
        return result.stdout.strip()

    errors = []

    def expect(label: str, payload: dict, expected: str, suite: int = 1) -> None:
        try:
            actual = outcome(payload, suite)
        except (OSError, RuntimeError, subprocess.TimeoutExpired) as error:
            errors.append(f"workflows self-check: {label}: {error}")
            return
        if actual != expected:
            errors.append(f"workflows self-check: {label} must classify as {expected}, got {actual}")

    expect("one suite with all four successful runs", {"check_runs": list(GATED_RUNS)}, "success")
    expect("a successful duplicate supersedes cancelled leftovers", {"check_runs": [
        check_run("unit", "cancelled", suite=1),
        check_run("unit", "success", suite=1),
        check_run("browser", "success", suite=1),
        check_run("container (linux/amd64)", "success", suite=1),
        check_run("container (linux/arm64)", "success", suite=1),
    ]}, "success")
    expect("browser missing from a suite with the other three successes", {"check_runs": [
        check_run("unit"),
        check_run("container (linux/amd64)"),
        check_run("container (linux/arm64)"),
    ]}, "incomplete")
    expect("two amd64 successes plus an arm64 failure", {"check_runs": [
        check_run("unit"),
        check_run("browser"),
        check_run("container (linux/amd64)"),
        check_run("container (linux/amd64)"),
        check_run("container (linux/arm64)", "failure"),
    ]}, "failed")
    expect("arm64 missing from the only suite", {"check_runs": [
        check_run("unit"),
        check_run("browser"),
        check_run("container (linux/amd64)"),
    ]}, "incomplete")
    expect("arm64 still pending in the only suite", {"check_runs": [
        check_run("unit"),
        check_run("browser"),
        check_run("container (linux/amd64)"),
        check_run("container (linux/arm64)", status="in_progress", conclusion=None),
    ]}, "pending")
    expect("success in one suite with cancelled and failed duplicates in another", {"check_runs": [
        *GATED_RUNS,
        check_run("unit", "cancelled", suite=2),
        check_run("browser", "cancelled", suite=2),
        check_run("container (linux/amd64)", "failure", suite=2),
        check_run("container (linux/arm64)", "cancelled", suite=2),
    ]}, "success")
    expect("the four gate jobs split across four suites", {"check_runs": [
        check_run("unit", suite=1),
        check_run("browser", suite=2),
        check_run("container (linux/amd64)", suite=3),
        check_run("container (linux/arm64)", suite=4),
    ]}, "incomplete")
    expect("names from another suite cannot complete the canonical suite", {"check_runs": [
        check_run("unit", suite=1),
        check_run("browser", suite=1),
        check_run("container (linux/amd64)", suite=1),
        *[check_run(name, suite=77) for name in GATE_CHECK_NAMES],
    ]}, "incomplete")
    expect("a successful container-extra run cannot replace a missing leg", {"check_runs": [
        check_run("unit"),
        check_run("browser"),
        check_run("container (linux/amd64)"),
        check_run("container-extra"),
    ]}, "incomplete")
    expect("failure without a successful full gate", {"check_runs": [
        check_run("unit", "failure"),
        check_run("browser"),
        check_run("container (linux/amd64)"),
        check_run("container (linux/arm64)"),
    ]}, "failed")
    expect("cancelled duplicate runs without a successful full gate", {"check_runs": [
        check_run("unit", "cancelled", suite=2),
        check_run("browser", "cancelled", suite=2),
        check_run("container (linux/amd64)", "cancelled", suite=2),
        check_run("container (linux/arm64)", "cancelled", suite=2),
    ]}, "failed", suite=2)
    expect("cancelled duplicate beside the current pending run", {"check_runs": [
        check_run("unit", "cancelled", suite=2),
        check_run("browser", "cancelled", suite=2),
        check_run("unit", status="in_progress", conclusion=None, suite=1),
        check_run("browser", status="in_progress", conclusion=None, suite=1),
        check_run("container (linux/amd64)", status="in_progress", conclusion=None, suite=1),
        check_run("container (linux/arm64)", status="in_progress", conclusion=None, suite=1),
    ]}, "pending")
    expect("pending check runs", {"check_runs": [
        check_run("unit", status="in_progress"),
        check_run("browser"),
        check_run("container (linux/amd64)"),
        check_run("container (linux/arm64)"),
    ]}, "pending")
    expect("skipped-only gate entries stay incomplete", {"check_runs": list(SKIPPED_GATED_RUNS)}, "incomplete")
    expect("non-skipped incomplete gate entries fail", {"check_runs": [
        check_run("unit"),
        check_run("browser"),
        check_run("container (linux/amd64)"),
    ]}, "incomplete")
    expect("a run without a check suite cannot qualify", {"check_runs": [
        {"name": name, "status": "completed", "conclusion": "success"}
        for name in GATE_CHECK_NAMES
    ]}, "incomplete")
    return errors


def merged_promotion_behavior_errors(run: str) -> list[str]:
    """Exercise the merged-promotion proof with stubbed Git and GitHub APIs.

    The real step is extracted verbatim. Fixtures cover an exact gate, more
    than twenty docs-only commits, empty and code-bearing merges, code on the
    promoted merge's second parent, transient code later reverted, truncated
    and missing file lists, malformed rename identities, merge-topology
    exclusions, paginated run discovery, failed gates and malformed identities.
    No classifier or failure guard is injected by the harness.
    """
    required = missing_commands(run, ("set -euo pipefail",))
    if required:
        return ["check.yml: merged promotion proof must keep these command lines: "
                + ", ".join(required)]
    if "source scripts/docs-paths.sh" in non_comment_lines(run):
        return ["check.yml: merged promotion proof must not source the candidate classifier"]
    if shutil.which("bash") is None or shutil.which("jq") is None:
        return ["workflows self-check: bash and jq are required to exercise the merged proof"]
    fake_commands = r"""git() {
  case "$1" in
    rev-parse)
      if [ "$2" = "--verify" ]; then cat "$FIXTURES/head-parent"; else echo base; fi
      ;;
    merge-base)
      if [ "$2" = "--is-ancestor" ]; then
        grep -qxF "$3 $4" "$FIXTURES/ancestors"
        return $?
      fi
      echo base
      ;;
    rev-list)
      local range="" candidate="" first_parent=0
      for arg in "$@"; do
        if [ "$arg" = "--first-parent" ]; then first_parent=1; else range="$arg"; fi
      done
      candidate="${range%%..*}"
      if [ "$first_parent" = 1 ] && [ -f "$FIXTURES/distance-first-parent-$candidate" ]; then
        cat "$FIXTURES/distance-first-parent-$candidate"
      elif [ -f "$FIXTURES/distance-$candidate" ]; then
        cat "$FIXTURES/distance-$candidate"
      else
        echo 1
      fi
      ;;
    *) return 0 ;;
  esac
}
gh() {
  local url="" jq_expr="" sha=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --jq) shift; jq_expr="$1" ;;
      https://*|repos/*) url="$1" ;;
    esac
    shift
  done
  case "$url" in
    */git/commits/merge) cat "$FIXTURES/merge-parents" ;;
    */commits/main) echo merge ;;
    */compare/*) echo "${FAKE_COMPARE_STATUS:-identical}" ;;
    */actions/runs\?head_sha=*)
      sha="${url#*head_sha=}"; sha="${sha%%&*}"
      cat "$FIXTURES/runs-head-$sha.json"
      ;;
    */actions/runs\?branch=testing*) cat "$FIXTURES/runs-branch.json" ;;
    */commits/*/check-runs*)
      sha="${url#*/commits/}"; sha="${sha%%/*}"
      cat "$FIXTURES/checks-$sha.json"
      ;;
    */commits/*)
      sha="${url#*/commits/}"
      if [ "$jq_expr" = ".commit.tree.sha // \"\"" ]; then
        cat "$FIXTURES/tree-$sha"
      else
        cat "$FIXTURES/commit-$sha.json"
      fi
      ;;
    */pulls/7/files*) cat "$FIXTURES/pr-files" ;;
    */pulls/7) cat "$FIXTURES/pr-count" ;;
    *) return 1 ;;
  esac
}
"""
    script = fake_commands + run
    head = "headsha"
    gate = "gate"

    commit = commit_document

    docs_chain = {head: commit("tree-head", "h24", ["README.md"])}
    for index in range(1, 25):
        docs_chain[f"h{index:02d}"] = commit(
            f"tree-h{index:02d}", gate if index == 1 else f"h{index - 1:02d}",
            ["README.md"])
    scenarios = (
        {
            "label": "more than twenty docs-only commits",
            "runs": [run_record(gate)], "gated": gate,
            "commits": docs_chain, "head_parent": "h24",
            "ancestors": [(gate, "h24")], "distances": {gate: 25},
            "code": 0, "needle": "covered by",
        },
        {
            "label": "exact head canonical success",
            "runs": [run_record(head)], "gated": head,
            "commits": {head: commit("tree-head", gate, [])},
            "head_parent": gate, "ancestors": [], "code": 0, "needle": "covered by",
        },
        {
            "label": "empty merge inherits by tree identity",
            "runs": [run_record(gate)], "gated": gate,
            "commits": {head: commit("tree-gate", gate, [], "second")},
            "head_parent": gate, "ancestors": [(gate, gate)],
            "code": 0, "needle": "same tree",
        },
        {
            "label": "code on the promoted merge second parent",
            "runs": [run_record(gate)], "gated": gate,
            "commits": {head: commit("tree-head", gate, ["internal/web/main.go"], "second")},
            "head_parent": gate, "ancestors": [(gate, gate)],
            "code": 1, "needle": "changes code",
        },
        {
            "label": "code-bearing merge",
            "runs": [run_record(gate)], "gated": gate,
            "commits": {head: commit("tree-head", gate, ["cmd/proxy/main.go"], "second")},
            "head_parent": gate, "ancestors": [(gate, gate)],
            "code": 1, "needle": "changes code",
        },
        {
            "label": "transient code later reverted",
            "runs": [run_record(gate)], "gated": gate,
            "commits": {
                head: commit("tree-head", "code", ["README.md"]),
                "code": commit("tree-code", gate, ["internal/web/main.go"]),
            },
            "head_parent": "code", "ancestors": [(gate, "code")],
            "distances": {gate: 2}, "code": 1, "needle": "changes code",
        },
        {
            "label": "truncated commit file list",
            "runs": [run_record(gate)], "gated": gate,
            "commits": {head: commit("tree-head", gate, [f"docs/{i}.md" for i in range(300)])},
            "head_parent": gate, "ancestors": [(gate, gate)],
            "code": 1, "needle": "truncated",
        },
        {
            "label": "missing commit file list",
            "runs": [run_record(gate)], "gated": gate,
            "commits": {head: commit("tree-head", gate, [])},
            "head_parent": gate, "ancestors": [(gate, gate)],
            "code": 1, "needle": "reports no changed file",
        },
        {
            "label": "missing tree identity",
            "runs": [run_record(gate)], "gated": gate,
            "commits": {head: commit("", gate, ["README.md"])},
            "head_parent": gate, "ancestors": [(gate, gate)],
            "code": 1, "needle": "no tree identity",
        },
        {
            "label": "candidate reachable only through a second parent",
            "runs": [run_record("other")], "gated": "other",
            "commits": {head: commit("tree-gate", gate, [], "other")},
            "head_parent": gate, "ancestors": [(gate, gate), ("other", head)],
            "code": 1, "needle": "first-parent ancestry",
        },
        {
            "label": "paginated canonical run discovery",
            "runs": [
                [run_record(f"filler{i:03d}", suite=50 + i,
                            created=f"2025-12-{1 + i % 28:02d}T00:00:00Z", run_id=100 + i)
                 for i in range(100)],
                [run_record(gate, created="2026-01-01T00:00:00Z", run_id=2)],
            ],
            "gated": gate,
            "commits": {head: commit("tree-head", gate, ["README.md"])},
            "head_parent": gate, "ancestors": [(gate, gate)],
            "code": 0, "needle": "covered by",
        },
        {
            "label": "first-parent distance ignores second-parent history",
            "runs": [
                run_record("far", created="2026-01-01T00:00:00Z", run_id=2),
                run_record("near", created="2026-02-01T00:00:00Z", run_id=3),
            ],
            "gated": "near",
            "commits": {
                head: commit("tree-near", "near", [], "side"),
                "near": commit("tree-near", "far", ["README.md"]),
            },
            "head_parent": "near", "ancestors": [("near", "near"), ("far", "near")],
            "distances": {"near": 101, "far": 2},
            "first_parent_distances": {"near": 1, "far": 2},
            "checks": {"near": [check_run("required")], "far": [check_run("required")]},
            "code": 0, "needle": "run at near",
        },
        {
            "label": "forged workflow cannot supply the suite",
            "runs": [run_record(head, suite=21, path=".github/workflows/evil.yml")],
            "gated": head, "checks": {head: [check_run("required", suite=21)]},
            "commits": {head: commit("tree-head", gate, [])},
            "head_parent": gate, "ancestors": [], "code": 1,
            "needle": "first-parent ancestry",
        },
        {
            "label": "exact pending run fails closed",
            "runs": [run_record(head, status="in_progress", conclusion=None)],
            "gated": head, "commits": {head: commit("tree-head", gate, [])},
            "head_parent": gate, "ancestors": [], "code": 1, "needle": "still pending",
        },
        {
            "label": "closest failed run cannot fall back",
            "runs": [run_record("older"), run_record(gate, conclusion="failure",
                                                     created="2026-02-01T00:00:00Z", run_id=3)],
            "gated": gate,
            "commits": {head: commit("tree-head", gate, ["README.md"])},
            "head_parent": gate, "ancestors": [(gate, gate), ("older", gate)],
            "distances": {gate: 1, "older": 2}, "code": 1, "needle": "completed as failure",
        },
        {
            "label": "missing required check in the selected suite",
            "runs": [run_record(gate)], "gated": gate, "checks": {gate: []},
            "commits": {head: commit("tree-head", gate, ["README.md"])},
            "head_parent": gate, "ancestors": [(gate, gate)],
            "code": 1, "needle": "no successful required check",
        },
        {
            "label": "truncated pull request file list",
            "runs": [run_record(head)], "gated": head,
            "commits": {head: commit("tree-head", gate, [])},
            "head_parent": gate, "ancestors": [], "changed_files": 3000,
            "code": 1, "needle": "3000-file API cap",
        },
    )
    rename_scenarios = (
        ("code-to-docs rename", [
            {"filename": "docs/renamed.md", "previous_filename": "internal/web/main.go",
             "status": "renamed"},
        ], 1, "internal/web/main.go"),
        ("docs-to-code rename", [
            {"filename": "internal/web/main.go", "previous_filename": "docs/old.md",
             "status": "renamed"},
        ], 1, "internal/web/main.go"),
        ("docs-to-docs rename", [
            {"filename": "docs/renamed.md", "previous_filename": "docs/old.md",
             "status": "renamed"},
        ], 0, "covered by"),
        ("code-to-code rename", [
            {"filename": "cmd/proxy/main.go", "previous_filename": "internal/web/main.go",
             "status": "renamed"},
        ], 1, "internal/web/main.go"),
        ("renamed file with missing previous path", [
            {"filename": "docs/renamed.md", "status": "renamed"},
        ], 1, "valid previous path"),
        ("renamed file with empty previous path", [
            {"filename": "docs/renamed.md", "previous_filename": "", "status": "renamed"},
        ], 1, "valid previous path"),
        ("renamed file with non-string previous path", [
            {"filename": "docs/renamed.md", "previous_filename": 17, "status": "renamed"},
        ], 1, "valid previous path"),
        ("new docs file", [
            {"filename": "docs/added.md", "status": "added"},
        ], 0, "covered by"),
        ("deleted docs file", [
            {"filename": "docs/removed.md", "status": "removed"},
        ], 0, "covered by"),
    )
    scenarios += tuple({
        "label": label,
        "runs": [run_record(gate)], "gated": gate,
        "commits": {head: commit("tree-head", gate, files)},
        "head_parent": gate, "ancestors": [(gate, gate)],
        "code": code, "needle": needle,
    } for label, files, code, needle in rename_scenarios)
    with tempfile.TemporaryDirectory(prefix="millivolt-merged-gate-") as temp:
        root = Path(temp)
        for index, scenario in enumerate(scenarios):
            case = root / str(index)
            fixtures = case / "fixtures"
            fixtures.mkdir(parents=True)
            (fixtures / "merge-parents").write_text("base\n" + head + "\n", encoding="utf-8")
            (fixtures / "head-parent").write_text(scenario["head_parent"] + "\n", encoding="utf-8")
            (fixtures / "ancestors").write_text(
                "".join(f"{candidate} {descendant}\n"
                        for candidate, descendant in scenario["ancestors"]), encoding="utf-8")
            for candidate, distance in (scenario.get("distances") or {}).items():
                (fixtures / f"distance-{candidate}").write_text(str(distance), encoding="utf-8")
            for candidate, distance in (scenario.get("first_parent_distances") or {}).items():
                (fixtures / f"distance-first-parent-{candidate}").write_text(
                    str(distance), encoding="utf-8")
            runs = scenario["runs"]
            pages = ([workflow_run_page(page) for page in runs]
                     if runs and isinstance(runs[0], list) else [workflow_run_page(runs)])
            write_fixture(fixtures / "runs-branch.json", pages)
            shas = {head, scenario["head_parent"], scenario["gated"]}
            for document in scenario["commits"].values():
                shas.update(parent["sha"] for parent in document["parents"] if parent["sha"])
            for sha in shas:
                write_fixture(fixtures / f"runs-head-{sha}.json", [workflow_run_page([])])
                tree = scenario["commits"].get(sha, {}).get("commit", {}).get("tree", {}).get("sha")
                (fixtures / f"tree-{sha}").write_text((tree or "tree-" + sha) + "\n", encoding="utf-8")
                if sha in scenario["commits"]:
                    (fixtures / f"commit-{sha}.json").write_text(
                        json.dumps(scenario["commits"][sha], separators=(",", ":")),
                        encoding="utf-8")
            gated = scenario["gated"]
            checks = (scenario.get("checks") or {}).get(gated, [check_run("required")])
            write_fixture(fixtures / f"checks-{gated}.json", [check_run_page(checks)])
            (fixtures / "pr-count").write_text(
                str(scenario.get("changed_files", 1)) + "\n", encoding="utf-8")
            (fixtures / "pr-files").write_text("README.md\n", encoding="utf-8")
            output = case / "github-output"
            env = {**os.environ, "FIXTURES": str(fixtures), "REPO": "owner/repo",
                   "PR_NUMBER": "7", "MERGE_SHA": "merge", "HEAD_SHA": head,
                   "BASE_SHA": "base", "HEAD_REPO": "owner/repo",
                   "GITHUB_OUTPUT": str(output), "DOCS_PATH_PATTERNS": "docs/** *.md",
                   "RELEASE_PATH_PATTERNS": "internal/**", "RELEASE_EXEMPT_PATTERNS": ""}
            try:
                result = subprocess.run(["bash", "-c", script], env=env, cwd=case,
                                        capture_output=True, text=True, timeout=20,
                                        check=False)
            except (OSError, subprocess.TimeoutExpired) as error:
                return [f"workflows self-check: merged {scenario['label']} proof: {error}"]
            if result.returncode != scenario["code"]:
                return [f"workflows self-check: merged {scenario['label']} must exit "
                        f"{scenario['code']}, got {result.returncode}: "
                        f"{(result.stderr or result.stdout).strip()}"]
            if scenario["needle"].lower() not in (result.stdout + result.stderr).lower():
                return [f"workflows self-check: merged {scenario['label']} must report "
                        f"{scenario['needle']!r}"]
            actual = dict(line.split("=", 1) for line in
                          output.read_text(encoding="utf-8").splitlines() if "=" in line) \
                if output.exists() else {}
            expected = {"docs_only": "true", "release_needed": "false"} if scenario["code"] == 0 else {}
            if actual != expected:
                return [f"workflows self-check: merged {scenario['label']} must write "
                        f"{expected!r}, got {actual!r}"]
    return []


def full_gate_behavior_errors(run: str) -> list[str]:
    """Exercise the real full-gate step with fake git, gh and sleep.

    The step is extracted verbatim. Fake commands select a canonical run and
    suite, a forged workflow, a pull-request run, a wrong branch, an exact
    pending or incomplete run, a failed run, a docs-only gated ancestor, a code
    delta, a non-ancestor gated run, an incomplete fallback suite, no run at
    all, and a run list split past one page. First-parent histories additionally
    cover reverted transient code, second-parent code and gate topology,
    docs-only chains, empty commits, truncated lists and malformed renames. The
    harness never injects `set -e` or the inline classifier: a missing guard must
    fail the proof.
    """
    required = missing_commands(run, ("set -euo pipefail",))
    if required:
        return ["check.yml: full-gate proof must keep these command lines: " + ", ".join(required)]
    if "source scripts/docs-paths.sh" in non_comment_lines(run):
        return ["check.yml: full-gate proof must not source the candidate classifier"]
    if shutil.which("bash") is None or shutil.which("jq") is None:
        return ["workflows self-check: bash and jq are required to exercise the full-gate proof"]
    fake_commands = r"""git() {
  if [ "$1" = "-c" ]; then shift 2; fi
  case "$1" in
    rev-parse)
      if [ "$2" = "--verify" ]; then cat "$FIXTURES/head-parent"; else echo base; fi
      ;;
    merge-base)
      if [ "$2" = "--is-ancestor" ]; then
        ancestry="$FIXTURES/ancestors"
        if [ "$4" = "$(cat "$FIXTURES/head-parent")" ]; then
          ancestry="$FIXTURES/first-parent-ancestors"
        fi
        grep -qxF "$3 $4" "$ancestry"
        return $?
      fi
      echo base
      return 0
      ;;
    rev-list)
      local range=""
      for arg in "$@"; do
        if [[ "$arg" == *..* ]]; then range="$arg"; fi
      done
      candidate="${range%%..*}"
      if [ -f "$FIXTURES/distance-$candidate" ]; then
        cat "$FIXTURES/distance-$candidate"
      else
        echo 1
      fi
      ;;
    diff)
      if [ -f "$FIXTURES/delta-$4" ]; then
        cat "$FIXTURES/delta-$4"
      else
        cat "$FIXTURES/delta"
      fi
      ;;
    *) return 0 ;;
  esac
}
gh() {
  local url="" countfile count jq_expr=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --jq) shift; jq_expr="$1" ;;
      *) url="$1" ;;
    esac
    shift
  done
  case "$url" in
    */actions/runs\?head_sha=*)
      sha="${url#*head_sha=}"
      sha="${sha%%&*}"
      countfile="$FIXTURES/count-runs-$sha"
      count=0
      [ -f "$countfile" ] && count="$(cat "$countfile")"
      count=$((count + 1))
      printf '%s' "$count" > "$countfile"
      if [ -f "$FIXTURES/runs-$sha-$count.json" ]; then
        cat "$FIXTURES/runs-$sha-$count.json"
      else
        cat "$FIXTURES/runs-$sha.json"
      fi
      ;;
    */actions/runs\?branch=testing*)
      cat "$FIXTURES/runs-branch.json"
      ;;
    */commits/*/check-runs*)
      sha="${url#*/commits/}"
      sha="${sha%%/*}"
      countfile="$FIXTURES/count-checks-$sha"
      count=0
      [ -f "$countfile" ] && count="$(cat "$countfile")"
      count=$((count + 1))
      printf '%s' "$count" > "$countfile"
      if [ -f "$FIXTURES/checks-$sha-$count.json" ]; then
        cat "$FIXTURES/checks-$sha-$count.json"
      else
        cat "$FIXTURES/checks-$sha.json"
      fi
      ;;
    */commits/*)
      sha="${url#*/commits/}"
      sha="${sha%%/*}"
      if [ "$jq_expr" = '.commit.tree.sha // ""' ]; then
        jq -r '.commit.tree.sha // ""' "$FIXTURES/commit-$sha.json"
      else
        cat "$FIXTURES/commit-$sha.json"
      fi
      ;;
    *) return 1 ;;
  esac
}
sleep() { :; }
"""
    script = fake_commands + run
    head = "headsha"
    gate = [check_run(name) for name in GATE_CHECK_NAMES]
    pending = [check_run(name, status="in_progress", conclusion=None)
               for name in GATE_CHECK_NAMES]
    scenarios = (
        {
            "label": "canonical success",
            "runs": [run_record(head)],
            "branch_runs": [],
            "checks": {head: gate},
            "ancestors": [],
            "delta": [],
            "code": 0,
            "needle": "canonical testing gate run",
        },
        {
            "label": "dispatched testing gate",
            "runs": [run_record(head, event="workflow_dispatch")],
            "branch_runs": [],
            "checks": {head: gate},
            "ancestors": [],
            "delta": [],
            "code": 0,
            "needle": "canonical testing gate run",
        },
        {
            "label": "forged workflow",
            "runs": [run_record(head, suite=21, path=".github/workflows/evil.yml")],
            "branch_runs": [run_record(head, suite=21, path=".github/workflows/evil.yml")],
            "checks": {head: [check_run(name, suite=21) for name in GATE_CHECK_NAMES]},
            "ancestors": [],
            "delta": [],
            "code": 1,
            "needle": "No canonical testing gate run",
        },
        {
            "label": "pull-request event",
            "runs": [run_record(head, suite=31, event="pull_request")],
            "branch_runs": [run_record(head, suite=31, event="pull_request")],
            "checks": {head: [check_run(name, suite=31) for name in GATE_CHECK_NAMES]},
            "ancestors": [],
            "delta": [],
            "code": 1,
            "needle": "No canonical testing gate run",
        },
        {
            "label": "wrong branch",
            "runs": [run_record(head, branch="feature")],
            "branch_runs": [run_record(head, branch="feature")],
            "checks": {head: gate},
            "ancestors": [],
            "delta": [],
            "code": 1,
            "needle": "No canonical testing gate run",
        },
        {
            "label": "other suite names",
            "runs": [run_record(head)],
            "branch_runs": [],
            "checks": {head: [
                check_run("unit", suite=1),
                check_run("browser", suite=1),
                *[check_run(name, suite=77) for name in GATE_CHECK_NAMES],
            ]},
            "ancestors": [],
            "delta": [],
            "code": 1,
            "needle": "succeeded but its check suite is incomplete",
        },
        {
            "label": "exact pending",
            "runs": [run_record(head, status="in_progress", conclusion=None)],
            "branch_runs": [],
            "checks": {head: pending},
            "ancestors": [],
            "delta": [],
            "code": 1,
            "needle": "still pending",
        },
        {
            # The first poll sees the run in flight; the refresh after sleep
            # must observe the completed run and its successful suite.
            "label": "pending then success",
            "runs": [run_record(head, status="in_progress", conclusion=None)],
            "runs_pages": [
                [run_record(head, status="in_progress", conclusion=None)],
                [run_record(head)],
            ],
            "branch_runs": [],
            "checks": {head: pending},
            "checks_pages": {head: [pending, gate]},
            "ancestors": [],
            "delta": [],
            "code": 0,
            "needle": "succeeded for",
        },
        {
            "label": "exact incomplete",
            "runs": [run_record(head)],
            "branch_runs": [],
            "checks": {head: [
                check_run("unit"),
                check_run("container (linux/amd64)"),
            ]},
            "ancestors": [],
            "delta": [],
            "code": 1,
            "needle": "suite is incomplete",
        },
        {
            "label": "failed run",
            "runs": [run_record(head, conclusion="failure")],
            "branch_runs": [],
            "checks": {head: [
                check_run("unit", "failure"),
                check_run("browser"),
                check_run("container (linux/amd64)"),
                check_run("container (linux/arm64)"),
            ]},
            "ancestors": [],
            "delta": [],
            "code": 1,
            "needle": "completed as failure",
        },
        {
            "label": "fallback docs delta",
            "runs": [],
            "branch_runs": [run_record("oldersha")],
            "checks": {"oldersha": gate},
            "ancestors": [("oldersha", head)],
            "delta": ["README.md", "docs/operations.md"],
            "code": 0,
            "needle": "only docs paths changed",
        },
        {
            "label": "transient code reverted before docs head",
            "runs": [],
            "branch_runs": [run_record("oldersha")],
            "checks": {"oldersha": gate},
            "ancestors": [("oldersha", "revert"), ("revert", head), ("oldersha", head)],
            "first_parent_ancestors": [("oldersha", "oldersha"),
                                       ("oldersha", "revert"), ("revert", "revert")],
            "head_parent": "revert",
            "commits": {
                "code": commit_document("tree-code", "oldersha", ["internal/web/main.go"]),
                "revert": commit_document("tree-revert", "code", ["internal/web/main.go"]),
                head: commit_document("tree-head", "revert", ["README.md"]),
            },
            "delta": ["README.md"],
            "code": 1,
            "needle": "internal/web/main.go",
        },
        {
            "label": "gated candidate reachable only through second parent",
            "runs": [],
            "branch_runs": [run_record("side")],
            "checks": {"side": gate},
            "ancestors": [("side", head)],
            "first_parent_ancestors": [("oldersha", "oldersha")],
            "head_parent": "oldersha",
            "commits": {
                head: commit_document("tree-head", "oldersha", ["README.md"], "side"),
            },
            "delta": ["README.md"],
            "code": 1,
            "needle": "first-parent ancestor",
        },
        {
            "label": "docs-only first-parent chain",
            "runs": [],
            "branch_runs": [run_record("oldersha")],
            "checks": {"oldersha": gate},
            "ancestors": [("oldersha", "docs2"), ("docs2", head), ("oldersha", head)],
            "first_parent_ancestors": [("oldersha", "oldersha"),
                                       ("oldersha", "docs1"), ("docs1", "docs1"),
                                       ("oldersha", "docs2"), ("docs1", "docs2"), ("docs2", "docs2")],
            "head_parent": "docs2",
            "commits": {
                "docs1": commit_document("tree-docs1", "oldersha", ["README.md"]),
                "docs2": commit_document("tree-docs2", "docs1", ["docs/operations.md"]),
                head: commit_document("tree-head", "docs2", ["site-src/assets/site.css"]),
            },
            "delta": ["README.md", "docs/operations.md", "site-src/assets/site.css"],
            "code": 0,
            "needle": "only docs paths changed",
        },
        {
            "label": "code introduced on a merge second parent",
            "runs": [],
            "branch_runs": [run_record("oldersha")],
            "checks": {"oldersha": gate},
            "ancestors": [("oldersha", head)],
            "first_parent_ancestors": [("oldersha", "oldersha")],
            "head_parent": "oldersha",
            "commits": {
                head: commit_document("tree-head", "oldersha", ["internal/web/main.go"], "side"),
            },
            "delta": ["README.md"],
            "code": 1,
            "needle": "internal/web/main.go",
        },
        {
            "label": "empty first-parent commit inherits by tree identity",
            "runs": [],
            "branch_runs": [run_record("oldersha")],
            "checks": {"oldersha": gate},
            "ancestors": [("oldersha", head)],
            "first_parent_ancestors": [("oldersha", "oldersha")],
            "head_parent": "oldersha",
            "commits": {
                head: commit_document("tree-oldersha", "oldersha", []),
            },
            "delta": [],
            "code": 0,
            "needle": "same tree",
        },
        {
            "label": "truncated first-parent commit file list",
            "runs": [],
            "branch_runs": [run_record("oldersha")],
            "checks": {"oldersha": gate},
            "ancestors": [("oldersha", head)],
            "first_parent_ancestors": [("oldersha", "oldersha")],
            "head_parent": "oldersha",
            "commits": {
                head: commit_document("tree-head", "oldersha", [f"docs/{i}.md" for i in range(300)]),
            },
            "delta": ["README.md"],
            "code": 1,
            "needle": "truncated",
        },
        {
            "label": "malformed first-parent rename list",
            "runs": [],
            "branch_runs": [run_record("oldersha")],
            "checks": {"oldersha": gate},
            "ancestors": [("oldersha", head)],
            "first_parent_ancestors": [("oldersha", "oldersha")],
            "head_parent": "oldersha",
            "commits": {
                head: commit_document("tree-head", "oldersha", [
                    {"filename": "docs/renamed.md", "status": "renamed"},
                ]),
            },
            "delta": ["docs/renamed.md"],
            "code": 1,
            "needle": "valid previous path",
        },
        {
            "label": "genuinely gated exact head",
            "runs": [run_record(head)],
            "branch_runs": [run_record(head)],
            "checks": {head: gate},
            "ancestors": [],
            "delta": [],
            "code": 0,
            "needle": "canonical testing gate run",
        },
        {
            # The older commit's run was created later (a re-run). Selection
            # must follow commit distance, not run creation time, so the
            # nearer failed commit still gates and the proof fails closed.
            "label": "re-run inversion",
            "runs": [],
            "branch_runs": [
                run_record("oldersha", created="2026-03-01T00:00:00Z", run_id=11),
                run_record("newersha", conclusion="failure",
                           created="2026-02-01T00:00:00Z", run_id=10),
            ],
            "checks": {"oldersha": gate, "newersha": gate},
            "ancestors": [("oldersha", head), ("newersha", head)],
            "first_parent_ancestors": [("oldersha", "newersha"), ("newersha", "newersha")],
            "head_parent": "newersha",
            "distances": {"oldersha": 4, "newersha": 1},
            "delta": ["README.md"],
            "code": 1,
            "needle": "completed as failure",
        },
        {
            "label": "fallback code delta",
            "runs": [],
            "branch_runs": [run_record("oldersha")],
            "checks": {"oldersha": gate},
            "ancestors": [("oldersha", head)],
            "delta": ["internal/web/main.go"],
            "code": 1,
            "needle": "internal/web/main.go",
        },
        {
            "label": "fallback run failed",
            "runs": [],
            "branch_runs": [run_record("oldersha", conclusion="failure")],
            "checks": {"oldersha": gate},
            "ancestors": [("oldersha", head)],
            "delta": ["README.md"],
            "code": 1,
            "needle": "completed as failure",
        },
        {
            "label": "fallback non-ancestor",
            "runs": [],
            "branch_runs": [run_record("othersha")],
            "checks": {"othersha": gate},
            "ancestors": [],
            "delta": [],
            "code": 1,
            "needle": "No canonical testing gate run on testing is a gated first-parent ancestor",
        },
        {
            "label": "fallback default branch",
            "runs": [],
            "branch_runs": [run_record("oldersha")],
            "checks": {"oldersha": [
                check_run("unit"),
                check_run("container (linux/amd64)"),
            ]},
            "ancestors": [("oldersha", head)],
            "delta": [],
            "code": 1,
            "needle": "did not pass (incomplete)",
        },
        {
            "label": "no run",
            "runs": [],
            "branch_runs": [],
            "checks": {},
            "ancestors": [],
            "delta": [],
            "code": 1,
            "needle": "No canonical testing gate run on testing is a gated first-parent ancestor",
        },
        {
            "label": "paginated fallback",
            "runs": [],
            "branch_runs": [
                [run_record(f"filler{i:03d}", suite=50 + i,
                            created=f"2025-12-{1 + i % 28:02d}T00:00:00Z", run_id=100 + i)
                 for i in range(100)],
                [run_record("oldersha", created="2026-01-01T00:00:00Z", run_id=2),
                 run_record("newersha", created="2026-02-01T00:00:00Z", run_id=3)],
            ],
            "checks": {"oldersha": gate, "newersha": gate},
            "ancestors": [("oldersha", head), ("newersha", head)],
            "first_parent_ancestors": [("oldersha", "newersha"), ("newersha", "newersha")],
            "head_parent": "newersha",
            "distances": {"oldersha": 4, "newersha": 1},
            "delta": ["internal/web/main.go"],
            "delta_by_gated": {"newersha": ["README.md"]},
            "commits": {head: commit_document("tree-head", "newersha", ["README.md"])},
            "code": 0,
            "needle": "newersha",
        },
    )
    with tempfile.TemporaryDirectory(prefix="millivolt-full-gate-") as temp:
        root = Path(temp)
        errors = []
        for index, scenario in enumerate(scenarios):
            case = root / str(index)
            fixtures = case / "fixtures"
            fixtures.mkdir(parents=True)
            runs = scenario["runs"]
            shas = {head} | {record["head_sha"] for record in runs}
            shas |= set(scenario["checks"])
            runs_pages = scenario.get("runs_pages") or []
            checks_pages = scenario.get("checks_pages") or {}
            for sha in shas:
                if sha == head and runs_pages:
                    for page_index, page in enumerate(runs_pages, 1):
                        write_fixture(fixtures / f"runs-{sha}-{page_index}.json",
                                      [workflow_run_page(page)])
                pages = [workflow_run_page(runs)] if sha == head and runs else []
                write_fixture(fixtures / f"runs-{sha}.json",
                              pages or [workflow_run_page([])])
                if sha in checks_pages:
                    for page_index, page_checks in enumerate(checks_pages[sha], 1):
                        write_fixture(fixtures / f"checks-{sha}-{page_index}.json",
                                      [check_run_page(page_checks)])
                checks = scenario["checks"].get(sha)
                write_fixture(fixtures / f"checks-{sha}.json",
                              [check_run_page(checks)] if checks is not None
                              else [check_run_page([])])
            for sha, distance in (scenario.get("distances") or {}).items():
                (fixtures / f"distance-{sha}").write_text(str(distance), encoding="utf-8")
            branch_pages = scenario["branch_runs"]
            if not branch_pages:
                branch_pages = [workflow_run_page([])]
            elif branch_pages and isinstance(branch_pages[0], dict):
                branch_pages = [workflow_run_page(branch_pages)]
            else:
                branch_pages = [workflow_run_page(page) for page in branch_pages]
            write_fixture(fixtures / "runs-branch.json", branch_pages)
            (fixtures / "ancestors").write_text(
                "".join(f"{candidate} {descendant}\n"
                        for candidate, descendant in scenario["ancestors"]),
                encoding="utf-8")
            first_parent_ancestors = scenario.get("first_parent_ancestors")
            if first_parent_ancestors is None:
                parent = scenario.get("head_parent") or "oldersha"
                first_parent_ancestors = [(candidate, parent)
                                          for candidate, _ in scenario["ancestors"]]
                first_parent_ancestors.append((parent, parent))
            (fixtures / "first-parent-ancestors").write_text(
                "".join(f"{candidate} {descendant}\n"
                        for candidate, descendant in first_parent_ancestors),
                encoding="utf-8")
            (fixtures / "head-parent").write_text(
                scenario.get("head_parent") or "oldersha", encoding="utf-8")
            commits = scenario.get("commits") or {
                head: commit_document("tree-head", scenario.get("head_parent") or "oldersha",
                                      scenario["delta"]),
            }
            commit_shas = {head}
            for document in commits.values():
                commit_shas.update(parent["sha"] for parent in document["parents"] if parent["sha"])
            for sha in commit_shas:
                document = commits.get(sha) or commit_document("tree-" + sha, None, [])
                (fixtures / f"commit-{sha}.json").write_text(
                    json.dumps(document, separators=(",", ":")), encoding="utf-8")
            (fixtures / "delta").write_text(
                "".join(f"{path}\n" for path in scenario["delta"]), encoding="utf-8")
            for gated, paths in (scenario.get("delta_by_gated") or {}).items():
                (fixtures / f"delta-{gated}").write_text(
                    "".join(f"{path}\n" for path in paths), encoding="utf-8")
            env = {**os.environ, "FIXTURES": str(fixtures), "REPO": "owner/repo",
                   "HEAD_SHA": head, "DOCS_PATH_PATTERNS": "docs/** site-src/** *.md"}
            try:
                result = subprocess.run(["bash", "-c", script], env=env, cwd=case,
                                        capture_output=True, text=True, timeout=20,
                                        check=False)
            except (OSError, subprocess.TimeoutExpired) as error:
                errors.append(f"workflows self-check: full-gate {scenario['label']} proof: {error}")
                continue
            if result.returncode != scenario["code"]:
                errors.append(f"workflows self-check: full-gate {scenario['label']} must exit "
                              f"{scenario['code']}, got {result.returncode}: "
                              f"{(result.stderr or result.stdout).strip()}")
                continue
            if scenario["needle"].lower() not in (result.stdout + result.stderr).lower():
                errors.append(f"workflows self-check: full-gate {scenario['label']} must report "
                              f"{scenario['needle']!r}")
    return errors
