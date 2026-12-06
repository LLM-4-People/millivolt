#!/usr/bin/env bash
# One local/CI check list. dev.sh owns host proxy lifecycle; container mode owns
# only its disposable, network-isolated Docker fixture.
set -euo pipefail
cd "$(dirname "$0")/.."

die() { echo "check: $*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "required tool not found: $1"; }
usage="usage: scripts/check.sh [core | static | shard [INDEX/TOTAL] | race [INDEX/TOTAL] | flake | demos | go COMMAND [ARGS...] | browser --target URL | container --image SHA256 | release -revision SHA [-tag vVERSION]]"
mode="${1:-core}"

check_dir=""
background_pids=()
background_names=()
cleanup() {
  if [ -n "$check_dir" ]; then rm -rf -- "$check_dir"; fi
}
trap cleanup EXIT

start_check_dir() {
  check_dir="$(mktemp -d /tmp/millivolt-check.XXXXXX)"
}

run_background() {
  local name=$1
  shift
  "$@" >"$check_dir/$name.log" 2>&1 &
  background_pids+=("$!")
  background_names+=("$name")
}

python_suites() {
  python3 -B -O -m tests.python.repository
  # The figure mutation gate: every pinned census row's named test must fail
  # when its figure changes. One scratch clone per run, about one minute;
  # opt-in outside core because of that cost.
  MILLIVOLT_FIGURE_MUTATION=1 python3 -B -O -m tests.python.repository PublishedContracts.test_plugin_document_pins_are_load_bearing
  python3 -B -m tests.repository_check
  python3 -B -O -m tests.python.site
  python3 -B -O -m tests.python.mcp_docs
  python3 -B -O -m tests.python.docs_readability
  python3 -B -O -m tests.python.gallery
  python3 -m scripts.brand.build --check
  python3 -B -O -m tests.python.workflows
  python3 -B -O -m tests.python.release
  python3 -B -O -m tests.python.backup_db
  python3 -B -O -m tests.python.dev_scripts
  python3 -B -O -m tests.python.performance
  python3 -B -O -m tests.python.promotion
  python3 -B -O -m tests.python.security
  python3 -B -O -m tests.python.go
  python3 -B -O -m tests.python.shard
}

static_checks() {
  unformatted="$(gofmt -l version.go cmd internal scripts/licenses tests)"
  [ -z "$unformatted" ] || die "gofmt required: $unformatted"
  for script in scripts/*.sh; do bash -n "$script"; done
  go mod verify
  # -diff reports a stale module file without rewriting it: a requirement left
  # unused by a deleted import is invisible to `go mod verify` (which checks
  # downloaded hashes) and to -mod=readonly (which only fails on a missing
  # requirement). tests/README.md names this as the tidy owner; this is the
  # gate that actually runs it.
  python3 -B -m tests.go mod tidy -diff
  # Explicit command paths make missing command source fail on a fresh checkout.
  go list ./cmd/proxy ./cmd/stress ./cmd/release ./cmd/mvctl ./cmd/pluginpkg
  go build -mod=readonly -o "$check_dir/" ./...
  python3 -B -m tests.go vet -mod=readonly ./...
}

start_static_suites() {
  # Independent suites do not share source state. Start them while the race
  # shards use the cores; collect failures after the gate.
  run_background python python_suites
  run_background npm npm test
}

wait_background() {
  local failed=0 index
  for index in "${!background_pids[@]}"; do
    if ! wait "${background_pids[$index]}"; then
      echo "check: ${background_names[$index]} failed" >&2
      cat "$check_dir/${background_names[$index]}.log" >&2
      failed=1
    fi
  done
  (( failed == 0 )) || exit 1
}

run_shard() {
  # The shard runs two passes over the same overlay: tests declared by
  # tests/race_scope.py under the race detector, the rest plain. Every test
  # runs exactly once, and fixed-port packages stay serial and locked.
  #
  # The status is captured by the caller rather than left to `set -e`: aborting
  # here skipped wait_background, so the two background suites' captured logs
  # were deleted by the exit trap and never printed - precisely when a run has
  # two causes to show. Every suite reports whatever the first failure was.
  if (( $# == 0 )); then
    python3 -B -O -m tests.shard
  else
    python3 -B -O -m tests.shard --shard "$1"
  fi
}

need_static_tools() {
  for tool in go gofmt node npm python3 git jq; do need "$tool"; done
}

print_versions() {
  go version
  node --version
  npm --version
  python3 --version
}

case "$mode" in
  core)
    (( $# <= 1 )) || die "$usage"
    need_static_tools
    # A promotion PR is rejected when origin/main is not an ancestor of the
    # testing tip. Fail the local push gate with the remedy instead of losing
    # the whole gate to a workflow rule minutes later.
    scripts/promote.sh check
    print_versions
    start_check_dir
    static_checks
    start_static_suites
    shard_status=0
    run_shard || shard_status=$?
    wait_background
    (( shard_status == 0 )) || exit "$shard_status"
    ;;
  static)
    (( $# == 1 )) || die "$usage"
    need_static_tools
    scripts/promote.sh check
    print_versions
    start_check_dir
    static_checks
    start_static_suites
    wait_background
    ;;
  shard)
    (( $# <= 2 )) || die "$usage"
    need python3
    need go
    need git
    if (( $# == 2 )); then
      run_shard "$2"
    else
      run_shard
    fi
    ;;
  race)
    (( $# <= 2 )) || die "$usage"
    need python3
    need go
    need git
    # Forced full-race pass for the scheduled escalation job: identical to the
    # core shard, but every test runs under -race. Never part of the default
    # gate; the scheduled job owns when it runs. The shard argument lets CI
    # split the sweep across independent runners with the same assignment
    # proof as the default gate.
    if (( $# == 2 )); then
      python3 -B -O -m tests.shard --all-race --shard "$2"
    else
      python3 -B -O -m tests.shard --all-race
    fi
    ;;
  flake)
    (( $# == 1 )) || die "$usage"
    need python3
    need go
    need git
    # Escalation flake sweep: the clock-sensitive tests whose assertions
    # observe real pacing, so the duration is the behaviour under test. Five
    # repetitions each under the race detector, because this sweep is the
    # safety net for every evidence-based plain-test decision in the default
    # gate. Names are exact, not patterns: a rename must not silently shrink
    # the sweep, and tests/python/workflows.py fails when a name declared here
    # no longer exists in its package. Extend this list when a fixed sleep is
    # replaced by a condition wait and the test keeps a timing contract.
    flake_proxy='^(TestConsecutiveFailuresDoubleBackoff|TestRecoveredRequestResetsBackoff|TestConsecutiveExhausted429sDoubleBackoff|TestExhaustedRetriesPaceNextFirstSend|TestRetryAfterNotClampedToMaxBackoff|TestShortRetryAfterDoesNotResetAttemptBackoff|TestQuota429OnLastAttemptDoesNotPace|TestQuota429DoesNotPaceSibling|TestQuota429MaxRetriesZeroDoesNotPace|TestQuotaPauseRetryHonorsRetryAfterAndOperatorRelease)$'
    flake_scheduler='^(TestRateLimitPacing|TestAdaptiveBackoff|TestBackoffForShortHintKeepsGrowing|TestBackoffForHonorsLongRetryAfter|TestBackoffForCapsPathologicalHint|TestWaitSendRetryAfterRemainingAcrossPause|TestWaitSendRetryAfterRemainingAfterShortPause|TestBackoffForDoesNotTripGroup|TestFailSendDoublesRequestBackoff|TestFailSendOwnClearsAttemptBackoff|TestQuotaGatePacingGrowsOnProbeFailuresAndHonorsRetryAfter|TestMixedFacetCloseKeepsTheQuotaProbePaced|TestAddHoldWakesCapWaiter|TestReplaceHoldWakesCapWaiter)$'
    flake_cmd_proxy='^(TestReloadPublishesNewConfigObject)$'
    python3 -B -m tests.go test -race -count=5 -run "$flake_proxy" ./internal/proxy
    python3 -B -m tests.go test -race -count=5 -run "$flake_scheduler" ./internal/scheduler
    python3 -B -m tests.go test -race -count=5 -run "$flake_cmd_proxy" ./cmd/proxy
    ;;
  demos)
    (( $# <= 1 )) || die "$usage"
    for tool in go gofmt jq python3; do need "$tool"; done
    # The plugin ecosystem gate: SDK generation byte-check, the generated skill
    # references byte-check, every nested module's format/build/vet/tests, the
    # core ABI mirror parity, and the producer reproducibility proof. The CI
    # static job runs it.
    (cd sdk && go run -mod=readonly ./cmd/gen -check) || die "sdk generation drift"
    (cd sdk && go run -mod=readonly ./cmd/gen -skill -check) || die "skill reference drift"
    # Module discovery is mechanical: a new demo module cannot hide from the
    # gate, and the layout guard's nested-module exception matches it.
    modules=(sdk)
    for manifest in demo-plugins/*/go.mod; do
      [ -e "$manifest" ] || continue
      modules+=("$(dirname "$manifest")")
    done
    for module in "${modules[@]}"; do
      (
        cd "$module"
        unformatted="$(gofmt -l .)"
        [ -z "$unformatted" ] || die "gofmt required in $module: $unformatted"
        go build -mod=readonly ./...
        go vet -mod=readonly ./...
        # The WASI adapter only compiles for wasip1/wasm; native vet never
        # sees it, so the cross target is vetted explicitly.
        GOOS=wasip1 GOARCH=wasm go vet -mod=readonly ./...
        go test -mod=readonly -count=1 ./...
      ) || die "nested module checks failed: $module"
    done
    # The host side of the same contract: the core mirror pinned to schema.json.
    scripts/check.sh go test -count=1 -run TestABIContract ./internal/plugins || die "core ABI mirror parity failed"
    # Reproducibility: produce each demo twice under one key and compare the
    # archive and module digests. The producer itself verifies every package
    # through the real core host in both trust arms before writing it.
    if compgen -G "demo-plugins/*/plugin.json" >/dev/null; then
      demo_dir="$(mktemp -d /tmp/millivolt-demos.XXXXXX)"
      trap 'rm -rf -- "$demo_dir"' EXIT
      for declaration in demo-plugins/*/plugin.json; do
        demo="$(dirname "$declaration")"
        go run -mod=readonly ./cmd/pluginpkg -dir "$demo" -out "$demo_dir/a" \
          -save-key "$demo_dir/key" -signer gate >"$demo_dir/a.json" || die "producer failed: $demo"
        go run -mod=readonly ./cmd/pluginpkg -dir "$demo" -out "$demo_dir/b" \
          -key "$demo_dir/key" -signer gate >"$demo_dir/b.json" || die "producer rebuild failed: $demo"
        archive_a="$(jq -r .archive "$demo_dir/a.json")"
        archive_b="$(jq -r .archive "$demo_dir/b.json")"
        [ "$(sha256sum "$archive_a" | cut -d' ' -f1)" = "$(sha256sum "$archive_b" | cut -d' ' -f1)" ] ||
          die "archive digest drift: $demo"
        [ "$(jq -r .module_sha256 "$demo_dir/a.json")" = "$(jq -r .module_sha256 "$demo_dir/b.json")" ] ||
          die "module digest drift: $demo"
        echo "demos: $demo reproducible (archive $(jq -r .archive_sha256 "$demo_dir/a.json"))"
      done
    fi
    ;;
  go)
    (( $# >= 2 )) || die "$usage"
    need python3
    need go
    need git
    python3 -B -m tests.go "${@:2}"
    ;;
  browser)
    (( $# == 3 )) && [ "$2" = --target ] || die "$usage"
    need python3
    # -B leaves no bytecode in the source tree; -O proves guards stay enabled.
    # The docs-site module owns its disposable static build and ephemeral
    # loopback server, so it runs without the dev instance.
    python3 -B -O -m tests.browser_docs_site
    python3 -B -O -m tests.python.browser
    python3 -B -O -m tests.browser_check --target "$3"
    python3 -B -O -m tests.explorer_check --target "$3"
    ;;
  container)
    (( $# == 3 )) && [ "$2" = --image ] || die "$usage"
    need go
    need docker
    check_dir="$(mktemp -d /tmp/millivolt-container.XXXXXX)"
    trap 'rm -rf -- "$check_dir"' EXIT
    CGO_ENABLED=0 go build -mod=readonly -trimpath -o "$check_dir/containercheck" ./tests/containercheck
    "$check_dir/containercheck" -image "$3"
    ;;
  release)
    (( $# == 3 || $# == 5 )) && [ "$2" = -revision ] || die "$usage"
    if (( $# == 5 )); then [ "$4" = -tag ] || die "$usage"; fi
    need go
    need git
    # Inherited Git routing/configuration must not validate a different checkout
    # or alter the Go tool's source identity. The repository owns ignore rules.
    while IFS= read -r variable; do
      if [[ "$variable" == GIT_* ]]; then unset "$variable"; fi
    done < <(compgen -e)
    export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
    # cmd/release alone owns SemVer, tag spelling and revision syntax.
    metadata="$(go run -mod=readonly ./cmd/release "${@:2}")"
    [ "$(git rev-parse --verify HEAD)" = "$3" ] || die "revision does not match checked-out HEAD"
    [ -z "$(git status --porcelain --untracked-files=all)" ] || die "release checkout contains nonignored changes"
    if (( $# == 5 )); then
      [ "$(git rev-parse --verify --end-of-options "$5^{commit}")" = "$3" ] || die "release tag does not identify HEAD"
    fi
    printf '%s\n' "$metadata"
    ;;
  *) die "$usage" ;;
esac
