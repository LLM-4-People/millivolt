"""Escalation run proof, escalation workflow policy and the flake sweep."""

from __future__ import annotations

import copy
import os
import re
import shutil
import subprocess
import tempfile
from pathlib import Path

from .workflows_gate_proof import check_run, run_record
from .workflows_support import (
    ROOT,
    WORKFLOWS,
    check_run_page,
    comment_commands,
    load,
    missing_commands,
    steps,
    trigger,
    workflow_run_page,
    write_fixture,
)

ESCALATION_JOB_IF = (
    "github.event_name != 'pull_request' || "
    "(github.event.pull_request.user.login != 'dependabot[bot]' && "
    "github.event.pull_request.head.repo.full_name == github.repository)"
)


# The escalation proof requires every full-race shard and the flake sweep.
ESCALATION_CHECK_NAMES = ("race (0/3)", "race (1/3)", "race (2/3)", "flake")
ESCALATION_RACE_COMMAND = "bash scripts/check.sh race ${{ matrix.shard }}"
ESCALATION_FLAKE_COMMAND = "bash scripts/check.sh flake"


def escalation_checks() -> list[dict]:
    return [check_run(name) for name in ESCALATION_CHECK_NAMES]


def escalation_proof_behavior_errors(run: str) -> list[str]:
    """Exercise the real escalation proof with fake gh and sleep.

    The requested exact run must pass. A missing run, a pending run, a failed
    or cancelled run, a skipped or missing race job, a wrong commit, a wrong
    workflow, a wrong event, a wrong branch and a race job recorded in another
    suite must all fail closed. A pending run that completes while the proof
    polls must pass through the post-sleep refresh.
    """
    required = missing_commands(run, ("set -euo pipefail",))
    if required:
        return ["check.yml: escalation proof must keep these command lines: "
                + ", ".join(required)]
    if shutil.which("bash") is None or shutil.which("jq") is None:
        return ["workflows self-check: bash and jq are required to exercise the escalation proof"]
    fake_gh = r"""gh() {
  local url="" countfile count sha
  for arg in "$@"; do url="$arg"; done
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
    *) return 1 ;;
  esac
}
sleep() { :; }
"""
    script = fake_gh + run
    head = "headsha"
    good = escalation_run_record(head)
    pending_run = escalation_run_record(head, status="in_progress", conclusion=None)
    race_pending = [check_run("race (0/3)", status="in_progress", conclusion=None),
                    *escalation_checks()[1:]]
    scenarios = (
        {
            "label": "successful exact run",
            "runs": [good],
            "checks": {head: escalation_checks()},
            "code": 0,
            "needle": "escalation run and its race legs and flake job succeeded",
        },
        {
            "label": "missing run",
            "runs": [],
            "checks": {},
            "code": 1,
            "needle": "No escalation.yml pull_request run on testing exists",
        },
        {
            "label": "pending run",
            "runs": [pending_run],
            "checks": {head: race_pending},
            "code": 1,
            "needle": "still pending after the bounded wait",
        },
        {
            "label": "failed run",
            "runs": [escalation_run_record(head, conclusion="failure")],
            "checks": {head: [check_run("race (0/3)", "failure"), *escalation_checks()[1:]]},
            "code": 1,
            "needle": "completed as failure",
        },
        {
            "label": "cancelled run",
            "runs": [escalation_run_record(head, conclusion="cancelled")],
            "checks": {head: [check_run("race (0/3)", "cancelled"), *escalation_checks()[1:]]},
            "code": 1,
            "needle": "completed as cancelled",
        },
        {
            "label": "wrong sha",
            "runs": [escalation_run_record("oldersha")],
            "checks": {head: escalation_checks()},
            "code": 1,
            "needle": "No escalation.yml pull_request run on testing exists",
        },
        {
            "label": "wrong workflow",
            "runs": [escalation_run_record(head, path=".github/workflows/check.yml")],
            "checks": {head: escalation_checks()},
            "code": 1,
            "needle": "No escalation.yml pull_request run on testing exists",
        },
        {
            "label": "wrong event",
            "runs": [escalation_run_record(head, event="workflow_dispatch")],
            "checks": {head: escalation_checks()},
            "code": 1,
            "needle": "No escalation.yml pull_request run on testing exists",
        },
        {
            "label": "wrong branch",
            "runs": [escalation_run_record(head, branch="feature")],
            "checks": {head: escalation_checks()},
            "code": 1,
            "needle": "No escalation.yml pull_request run on testing exists",
        },
        {
            "label": "skipped escalation checks",
            "runs": [good],
            "checks": {head: [check_run(name, "skipped")
                               for name in ESCALATION_CHECK_NAMES]},
            "code": 1,
            "needle": "race legs and flake job are incomplete",
        },
        {
            "label": "missing escalation checks",
            "runs": [good],
            "checks": {head: []},
            "code": 1,
            "needle": "race legs and flake job are incomplete",
        },
        {
            "label": "failed race leg in a successful run",
            "runs": [good],
            "checks": {head: [check_run("race (0/3)", "failure"),
                              *escalation_checks()[1:]]},
            "code": 1,
            "needle": "race legs and flake job are failed",
        },
        {
            "label": "failed flake job in a successful run",
            "runs": [good],
            "checks": {head: [*escalation_checks()[:-1],
                              check_run("flake", "failure")]},
            "code": 1,
            "needle": "race legs and flake job are failed",
        },
        {
            "label": "escalation checks in another suite",
            "runs": [good],
            "checks": {head: [check_run(name, suite=77)
                              for name in ESCALATION_CHECK_NAMES]},
            "code": 1,
            "needle": "race legs and flake job are incomplete",
        },
        {
            "label": "pending then success",
            "runs": [pending_run],
            "runs_pages": [[pending_run], [good]],
            "checks": {head: race_pending},
            "checks_pages": {head: [race_pending, escalation_checks()]},
            "code": 0,
            "needle": "escalation run and its race legs and flake job succeeded",
        },
    )
    with tempfile.TemporaryDirectory(prefix="millivolt-escalation-") as temp:
        root = Path(temp)
        for index, scenario in enumerate(scenarios):
            case = root / str(index)
            fixtures = case / "fixtures"
            fixtures.mkdir(parents=True)
            shas = {head} | {record["head_sha"] for record in scenario["runs"]}
            runs_pages = scenario.get("runs_pages") or []
            checks_pages = scenario.get("checks_pages") or {}
            for sha in shas:
                if sha == head and runs_pages:
                    for page_index, page in enumerate(runs_pages, 1):
                        write_fixture(fixtures / f"runs-{sha}-{page_index}.json",
                                      [workflow_run_page(page)])
                pages = [workflow_run_page(scenario["runs"])] if sha == head else []
                write_fixture(fixtures / f"runs-{sha}.json", pages or [workflow_run_page([])])
                if sha in checks_pages:
                    for page_index, page_checks in enumerate(checks_pages[sha], 1):
                        write_fixture(fixtures / f"checks-{sha}-{page_index}.json",
                                      [check_run_page(page_checks)])
                checks = scenario["checks"].get(sha)
                write_fixture(fixtures / f"checks-{sha}.json",
                              [check_run_page(checks)] if checks is not None
                              else [check_run_page([])])
            env = {**os.environ, "FIXTURES": str(fixtures), "REPO": "owner/repo",
                   "HEAD_SHA": head}
            try:
                result = subprocess.run(["bash", "-c", script], env=env, cwd=case,
                                        capture_output=True, text=True, timeout=30,
                                        check=False)
            except (OSError, subprocess.TimeoutExpired) as error:
                return [f"workflows self-check: escalation {scenario['label']} proof: {error}"]
            if result.returncode != scenario["code"]:
                return [f"workflows self-check: escalation {scenario['label']} must exit "
                        f"{scenario['code']}, got {result.returncode}: "
                        f"{(result.stderr or result.stdout).strip()}"]
            if scenario["needle"].lower() not in (result.stdout + result.stderr).lower():
                return [f"workflows self-check: escalation {scenario['label']} must report "
                        f"{scenario['needle']!r}"]
    return []


def escalation_run_record(sha: str, *, suite: int = 1, status: str = "completed",
                          conclusion: str | None = "success",
                          path: str = ".github/workflows/escalation.yml",
                          event: str = "pull_request", branch: str = "testing",
                          created: str = "2026-01-01T00:00:00Z", run_id: int = 1) -> dict:
    return run_record(sha, suite=suite, status=status, conclusion=conclusion, path=path,
                      event=event, branch=branch, created=created, run_id=run_id)


def escalation_workflow_errors(workflow: dict) -> list[str]:
    """Pin the escalation workflow's triggers, single job and sweep commands."""
    errors = []
    on = trigger(workflow) or {}
    if set(on) != {"schedule", "workflow_dispatch", "pull_request"}:
        errors.append("escalation.yml: triggers must be exactly schedule, "
                      "workflow_dispatch and pull_request to main")
    schedule = on.get("schedule")
    if not isinstance(schedule, list) or len(schedule) != 1:
        errors.append("escalation.yml: nightly schedule must declare exactly one cron")
    elif not isinstance(schedule[0], dict) or not schedule[0].get("cron"):
        errors.append("escalation.yml: nightly schedule must declare a cron expression")
    pull_request = on.get("pull_request")
    if not isinstance(pull_request, dict) or pull_request.get("branches") != ["main"]:
        errors.append("escalation.yml: pull_request must target main only")
    elif pull_request.get("types") != ["opened", "synchronize", "reopened"]:
        errors.append("escalation.yml: pull_request types must be exactly "
                      "opened, synchronize and reopened")
    jobs = workflow.get("jobs") or {}
    if set(jobs) != {"race", "flake"}:
        errors.append("escalation.yml: jobs must be exactly race and flake; "
                      "it must not publish or release")
    race = jobs.get("race") or {}
    if race.get("name") != "race (${{ matrix.shard }})":
        errors.append("escalation.yml: race legs must be named race (${{ matrix.shard }})")
    race_if = " ".join(str(race.get("if", "")).split())
    if race_if != ESCALATION_JOB_IF:
        errors.append("escalation.yml: race condition must be exactly " + ESCALATION_JOB_IF)
    if race.get("timeout-minutes") != 30:
        errors.append("escalation.yml: each race leg must keep its thirty-minute budget")
    if race.get("runs-on") != "ubuntu-24.04":
        errors.append("escalation.yml: race must run on ubuntu-24.04")
    matrix = (race.get("strategy") or {}).get("matrix") or {}
    if matrix.get("shard") != ["0/3", "1/3", "2/3"]:
        errors.append("escalation.yml: race must run the three disjoint shards 0/3, 1/3 and 2/3")
    if (race.get("strategy") or {}).get("fail-fast") is not False:
        errors.append("escalation.yml: race must report every shard")
    race_text = "\n".join(str(step.get("run", "")) for step in steps(race))
    if missing_commands(race_text, (ESCALATION_RACE_COMMAND,)):
        errors.append("escalation.yml: race is missing the command line "
                      + ESCALATION_RACE_COMMAND)
    if not missing_commands(comment_commands(race_text, (ESCALATION_RACE_COMMAND,)),
                            (ESCALATION_RACE_COMMAND,)):
        errors.append("workflows self-check: a commented-out escalation command "
                      f"must fail: {ESCALATION_RACE_COMMAND}")

    flake = jobs.get("flake") or {}
    if flake.get("name") != "flake":
        errors.append("escalation.yml: flake job must be named flake")
    flake_if = " ".join(str(flake.get("if", "")).split())
    if flake_if != ESCALATION_JOB_IF:
        errors.append("escalation.yml: flake condition must be exactly " + ESCALATION_JOB_IF)
    if flake.get("timeout-minutes") != 20:
        errors.append("escalation.yml: flake must keep its twenty-minute budget")
    if flake.get("runs-on") != "ubuntu-24.04":
        errors.append("escalation.yml: flake must run on ubuntu-24.04")
    flake_text = "\n".join(str(step.get("run", "")) for step in steps(flake))
    if missing_commands(flake_text, (ESCALATION_FLAKE_COMMAND,)):
        errors.append("escalation.yml: flake is missing the command line "
                      + ESCALATION_FLAKE_COMMAND)

    escalation_text = race_text + "\n" + flake_text
    for forbidden in ("docker/build-push-action", "docker/login-action", "gh release",
                      "git push", "npm ", "playwright", "check.sh browser",
                      "gh workflow run"):
        if forbidden in escalation_text:
            errors.append("escalation.yml: escalation must not run " + forbidden)
    for job_name, job in (("race", race), ("flake", flake)):
        checkout = next((step for step in steps(job)
                         if str(step.get("uses", "")).startswith("actions/checkout@")), {})
        options = checkout.get("with") or {}
        if options.get("ref") != "${{ github.event.pull_request.head.sha || github.sha }}":
            errors.append(f"escalation.yml: {job_name} checkout must pin the reviewed "
                          "pull-request head")
        if options.get("persist-credentials") is not False:
            errors.append(f"escalation.yml: {job_name} checkout must set "
                          "persist-credentials: false")
        verify = next((step for step in steps(job)
                       if step.get("name") == "Verify the checked-out revision"), {})
        verify_run = str(verify.get("run", ""))
        if "git rev-parse HEAD" not in verify_run or '!= "$EXPECTED"' not in verify_run:
            errors.append(f"escalation.yml: {job_name} must verify the checked-out revision")
        if verify.get("env", {}).get("EXPECTED") != (
                "${{ github.event.pull_request.head.sha || github.sha }}"):
            errors.append(f"escalation.yml: {job_name} revision check must compare "
                          "the reviewed head")
        if any(str(step.get("uses", "")).startswith("actions/setup-node@")
               for step in steps(job)):
            errors.append(f"escalation.yml: {job_name} must not set up Node")
    return errors


def flake_sweep_errors(script: str) -> list[str]:
    """Pin the escalation flake entry point and prove every named test exists.

    The sweep list is the single owner of the repeated clock-sensitive set.
    Exact test names (not wildcards) mean a rename cannot silently shrink the
    sweep: every declared name must still be a `func` in its package's test
    sources, and every command line is pinned.
    """
    errors = []
    if not re.search(r"(?m)^  flake\)$", script):
        errors.append("scripts/check.sh: escalation flake entry point is missing")
        return errors
    if not re.search(r"(?m)^usage=.*\bflake\b", script):
        errors.append("scripts/check.sh: usage must document the flake entry point")
    for package, directory in (("proxy", "internal/proxy"),
                               ("scheduler", "internal/scheduler"),
                               ("cmd_proxy", "cmd/proxy")):
        match = re.search(rf"(?m)^\s*flake_{package}='([^']*)'$", script)
        if not match:
            errors.append(f"scripts/check.sh: flake sweep for {directory} is missing")
            continue
        names = re.findall(r"\bTest[A-Za-z0-9_]+\b", match.group(1))
        if not names:
            errors.append(f"scripts/check.sh: flake sweep for {directory} is empty")
            continue
        if len(set(names)) != len(names):
            errors.append(f"scripts/check.sh: flake sweep for {directory} repeats a test")
        sources = "\n".join(path.read_text(encoding="utf-8")
                            for path in sorted((ROOT / "tests/_go" / directory).glob("*.go")))
        for name in names:
            if not re.search(rf"(?m)^func {re.escape(name)}\(", sources):
                errors.append(f"scripts/check.sh: flake sweep names a missing test: "
                              f"{directory} {name}")
        pattern = match.group(1)
        if not (pattern.startswith("^(") and pattern.endswith(")$")):
            errors.append(f"scripts/check.sh: flake sweep for {directory} must use "
                          "exact anchored test names")
    for command in (
        'python3 -B -m tests.go test -race -count=5 -run "$flake_proxy" ./internal/proxy',
        'python3 -B -m tests.go test -race -count=5 -run "$flake_scheduler" ./internal/scheduler',
        'python3 -B -m tests.go test -race -count=5 -run "$flake_cmd_proxy" ./cmd/proxy',
    ):
        if missing_commands(script, (command,)):
            errors.append("scripts/check.sh: flake sweep must keep the command line " + command)
    return errors


def demos_sweep_errors(script: str) -> list[str]:
    """Pin the plugin demos gate: its entry point, its usage line and the
    fifteen command lines that give the gate its content.

    The mode can be emptied while every contract suite stays green, and the
    CI unit job then runs a block that checks nothing. The block is checked
    on its own text, so a command elsewhere in scripts/check.sh cannot stand
    in for one the gate dropped.
    """
    errors = []
    if not re.search(r"(?m)^  demos\)$", script):
        errors.append("scripts/check.sh: demos entry point is missing")
        return errors
    if not re.search(r"(?m)^usage=.*\bdemos\b", script):
        errors.append("scripts/check.sh: usage must document the demos entry point")
    match = re.search(r"(?ms)^  demos\)\n(.*?)^    ;;", script)
    if not match:
        errors.append("scripts/check.sh: demos block has no end")
        return errors
    for label, pattern in (
        ("the SDK generation check", r"(?m)^\s*\(cd sdk && go run -mod=readonly \./cmd/gen -check\)"),
        ("the skill reference check", r"(?m)^\s*\(cd sdk && go run -mod=readonly \./cmd/gen -skill -check\)"),
        ("the WASI cross vet", r"(?m)^\s*GOOS=wasip1 GOARCH=wasm go vet -mod=readonly \./\.\.\."),
        ("the core ABI mirror parity", r"(?m)^\s*scripts/check\.sh go test -count=1 -run TestABIContract \./internal/plugins"),
        ("the first producer build", r"(?m)^\s*go run -mod=readonly \./cmd/pluginpkg -dir \"\$demo\" -out \"\$demo_dir/a\" \\"),
        ("the producer rebuild", r"(?m)^\s*go run -mod=readonly \./cmd/pluginpkg -dir \"\$demo\" -out \"\$demo_dir/b\" \\"),
        ("the signing key save", r"-save-key \"\$demo_dir/key\" -signer gate"),
        ("the signing key reuse", r"-key \"\$demo_dir/key\" -signer gate"),
        ("the per-module gofmt", r"(?m)^\s*unformatted=\"\$\(gofmt -l \.\)\""),
        ("the per-module build", r"(?m)^\s*go build -mod=readonly \./\.\.\."),
        ("the per-module vet", r"(?m)^\s*go vet -mod=readonly \./\.\.\."),
        ("the per-module test", r"(?m)^\s*go test -mod=readonly -count=1 \./\.\.\."),
        ("the archive digest comparison", r"sha256sum \"\$archive_a\""),
        ("the archive digest refusal", r"die \"archive digest drift: \$demo\""),
        ("the module digest comparison", r"jq -r \.module_sha256 \"\$demo_dir/a\.json\""),
        ("the module digest refusal", r"die \"module digest drift: \$demo\""),
    ):
        if not re.search(pattern, match.group(1)):
            errors.append(f"scripts/check.sh: demos gate must keep {label}")
    return errors


def check_escalation_suite(errors: list[str]) -> None:
    escalation = load(WORKFLOWS / "escalation.yml")
    errors.extend(escalation_workflow_errors(escalation))
    for label, mutate in (
        ("dropping the nightly schedule",
         lambda workflow: trigger(workflow).pop("schedule")),
        ("targeting testing instead of main",
         lambda workflow: trigger(workflow)["pull_request"].update({"branches": ["testing"]})),
        ("adding a push trigger",
         lambda workflow: trigger(workflow).update({"push": {"branches": ["testing"]}})),
        ("adding a publish job",
         lambda workflow: workflow["jobs"].update(
             {"publish": {"runs-on": "ubuntu-24.04", "steps": []}})),
        ("renaming the race job",
         lambda workflow: workflow["jobs"]["race"].update({"name": "escalate"})),
        ("dropping the pull-request skip",
         lambda workflow: workflow["jobs"]["race"].pop("if")),
        ("dropping the flake pull-request skip",
         lambda workflow: workflow["jobs"]["flake"].pop("if")),
        ("dropping a race shard",
         lambda workflow: workflow["jobs"]["race"]["strategy"]["matrix"].update(
             {"shard": ["0/2", "1/2"]})),
        ("dropping the full-race command",
         lambda workflow: next(step for step in steps(workflow["jobs"]["race"])
                               if step.get("name") == "Run the forced full-race sweep")
         .update({"run": "true"})),
        ("dropping the flake command",
         lambda workflow: next(step for step in steps(workflow["jobs"]["flake"])
                               if step.get("name") == "Run the clock-sensitive flake sweep")
         .update({"run": "true"})),
        ("dispatching itself",
         lambda workflow: next(step for step in steps(workflow["jobs"]["flake"])
                               if step.get("name") == "Run the clock-sensitive flake sweep")
         .update({"run": "gh workflow run escalation.yml\nbash scripts/check.sh flake"})),
    ):
        mutated = copy.deepcopy(escalation)
        mutate(mutated)
        if not escalation_workflow_errors(mutated):
            errors.append(f"workflows self-check: {label} in escalation.yml must fail")
    errors.extend(flake_sweep_errors((ROOT / "scripts/check.sh").read_text(encoding="utf-8")))
    script = (ROOT / "scripts/check.sh").read_text(encoding="utf-8")
    errors.extend(demos_sweep_errors(script))
    # The pin must be red on a dropped gate and on an emptied one; the flake
    # block is a different owner and must leave the demos pin green.
    for label, mutate in (
        ("dropping the plugin demos mode", lambda text: re.sub(r"(?ms)^  demos\)\n.*?^    ;;\n", "", text)),
        ("emptying the plugin demos mode", lambda text: re.sub(
            r"(?ms)(^  demos\)\n(?:(?:(?!\n).)*\n)*?\s*\(cd sdk && go run -mod=readonly \./cmd/gen -skill -check\)[^\n]*\n).*?(^    ;;)",
            r"\1\2", text)),
        ("dropping the demos usage word", lambda text: re.sub(r"(?m)^(usage=.*)\| demos ", r"\1", text)),
    ):
        if not demos_sweep_errors(mutate(script)):
            errors.append(f"workflows self-check: {label} in scripts/check.sh must fail")
    dropped_flake = re.sub(r"(?ms)^  flake\)\n.*?^    ;;\n", "", script)
    if demos_sweep_errors(dropped_flake):
        errors.append("workflows self-check: the demos pin must not depend on the flake block")
