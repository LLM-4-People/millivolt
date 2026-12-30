"""The single owner of which Go tests run under the race detector.

Race coverage follows evidence of concurrency, not package boundaries. A
package keeps ``-race`` for the tests that exercise its goroutines, channels,
locks or atomic state; every other test in the same package runs plain in the
same gate. The split is default-deny: a test name that no selector below
matches runs in the plain pass, so a new test is never silently dropped and
never gains race coverage by accident.

Every name returned by ``go test -list`` is assigned to exactly one pass by
``tasks_for_package`` in ``tests/shard.py``, which fails the run when the union
of both passes differs from the listing. ``audit`` additionally proves that a
package whose production sources contain concurrency primitives declares race
coverage, and that its selectors match at least one listed test.

Patterns are matched with :func:`fnmatch.fnmatchcase` against the top-level
test name. A package's selectors describe behaviour areas (stream, hold,
retry, projection, ...), so a future test named for the same area inherits
race coverage without maintaining a second list.
"""

from __future__ import annotations

import fnmatch
import re
from pathlib import Path
from typing import Iterable, Mapping, Sequence

MODULE = "github.com/LLM-4-People/millivolt"

# The production constructs that prove a package owns concurrency primitives.
# The audit lexes non-test Go sources in the package directory, blanking
# comments and string/rune literal bodies first, so prose and data can never
# fake evidence. Any package with a hit must declare a race selector, unless
# AUDIT_EXEMPTIONS documents why the primitive cannot be exercised
# concurrently by a test.
SYNC_MEMBERS: tuple[tuple[str, str], ...] = (
    ("sync.Mutex", r"Mutex"),
    ("sync.RWMutex", r"RWMutex"),
    ("sync.WaitGroup", r"WaitGroup"),
    # OnceFunc, OnceValue and OnceValues synchronize one initialization the
    # same way Once does, and share its evidence label.
    ("sync.Once*", r"Once(?:Func|Value|Values)?"),
    ("sync.Cond", r"Cond"),
    ("sync.Map", r"Map"),
    ("sync.Pool", r"Pool"),
)

PRIMITIVE_PATTERNS: tuple[tuple[str, re.Pattern[str]], ...] = (
    ("go statement", re.compile(r"\bgo\s+\S")),
    ("chan", re.compile(r"\bchan\b")),
    (".Go(func", re.compile(r"\.Go\(func")),
    ("errgroup.", re.compile(r"\berrgroup\.")),
) + tuple(
    (label, re.compile(r"\bsync\." + member + r"\b"))
    for label, member in SYNC_MEMBERS
) + (
    ("atomic.", re.compile(r"\batomic\.")),
)

# Import declarations, read from the source text because the lexer blanks
# string bodies. A commented or raw-string "import" can only register an alias;
# evidence still requires the alias to be used in lexed code, where comments
# and literals are blank.
_IMPORT_BLOCK = re.compile(r"(?ms)^\s*import\s*\((.*?)^\s*\)")
_IMPORT_SINGLE = re.compile(
    r'(?m)^\s*import\s+(?:([A-Za-z_][A-Za-z0-9_]*|\.|_)\s+)?"([^"]+)"')
_IMPORT_SPEC = re.compile(
    r'(?m)^\s*(?:([A-Za-z_][A-Za-z0-9_]*|\.|_)\s+)?"([^"]+)"')

# Package import path -> test-name patterns that run under -race. Everything
# else in the package runs plain. Keep each entry tied to the production
# primitive or executor it covers, and keep the comment with the entry.
PACKAGE_SELECTORS: dict[str, tuple[str, ...]] = {
    # Child processes, a real listener and reload/restart/restore fences. Only
    # the lifecycle serialization surface races; argument, handler, admin and
    # doc tests are plain. All tasks in this package are serialized by the
    # fixed-port lock, so the race and plain passes never overlap.
    f"{MODULE}/cmd/proxy": (
        "*Handoff*",
        "*Drain*",
        "*Serializ*",
        "*Concurrent*",
        "*SettingsSave*",
        "*FailAndResume*",
        "*Restore*FailsClosed",
        "*RestartHandoff*",
        "*RestartChild*",
        "*RestartWatch*",
        # The choreography helpers start the reload server from one goroutine
        # and the restart run from another against the same listener.
        "*RestartRun*",
        "*HandleRestart*",
        "*TryReload*",
        "*ReloadPublishes*",
        "*ReloadStatus*",
        # In-process HTTP dispatch owns a handler goroutine, a deadline
        # transport and a bounded recorder; the restart progress watcher
        # publishes from its ticker; the real operator mux and pprof listener
        # serve concurrent requests; the deadline handler owns body-read
        # timers. These named areas exercise those production primitives.
        "*InProcessTransport*",
        "*MCPHTTPEndpoint*",
        "*RestartProgress*",
        "*OperatorNamespace*",
        # Both pprof areas serve concurrent requests from the real listener,
        # and one drives two captures at once to prove the single-flight.
        "*Pprof*",
        "*DeadlineHandler*",
        # The reclaimer parses a live child listener while the parent inspects
        # the same process table from its own goroutine.
        "*ClaimPort*",
        # The staged restore uploads from a goroutine while the handler holds
        # reloadMu and asserts the fence stays closed; the refusal twin races
        # save and reload against that same held fence, and the ring purge test
        # finalizes a matching record from a goroutine between the count
        # boundary and the removal.
        "*RestoreHolds*",
        "*RestoreUploadRefuses*",
        "*PurgeRingRemoval*",
        # The plugin event delivery owns a bounded queue, one dispatcher
        # goroutine, atomic drop/stopping state and a drain-cancel shutdown;
        # these tests drive the enqueue beside a blocked fan-out and the
        # shutdown choreography, and the end-to-end case races the request
        # finalize against the in-flight slot release.
        "*PluginDelivery*",
        # The plugin_dir kernel claim is released after drain and flush,
        # acquired by the handoff child before readiness, and re-acquired on
        # a failed spawn. These self-exiting child proofs exercise the same
        # listener and restart fences under the race detector.
        "*PluginDirClaim*",
        # Both upload refusals stream the multipart body from a pipe-writer
        # goroutine while the handler reads it: the oversized one refuses and
        # cleans up the staged temp file, and the body-cap one crosses the
        # envelope cap with no file part. Both run under the race detector.
        "TestAdminPluginUploadOversizedRefused",
        "TestAdminPluginUploadBodyCapRefused",
    ),
    # The stress client owns worker goroutines and atomics; the whole package
    # is small and is serialized by the fixed-port lock.
    f"{MODULE}/cmd/stress": ("*",),
    # The bounded-read FIFO refusal runs ListDir in a goroutine because a
    # missing pre-open stat would block that goroutine forever in open(2).
    f"{MODULE}/internal/boundedread": ("*RefusesFIFO",),
    # One mutex guards settings revision publication. The listed tests start
    # goroutines that write and read it concurrently, and the payload memo
    # coalesces concurrent polls behind one payload; YAML parsing is plain.
    # The bounded-read FIFO refusals bound a blocking open in a goroutine.
    f"{MODULE}/internal/config": (
        "TestSettingsConcurrentRevisionAndReadIsolation",
        "TestWriteYAMLStringIdentityAndPrivateMode",
        "TestPayloadMemo*",
        "*RefusesFIFO",
    ),
    # Cursor pump, turn publisher and the streaming reader own the package's
    # only goroutines and mutexes. The translation tables are pure functions
    # and run plain.
    f"{MODULE}/internal/format": (
        "TestCursorRun*",
        "TestCursorTurnEndedField14*",
        "TestCursorUsageFromCheckpoint*",
        "TestTurnPublisher*",
        "TestTurnDrains*",
        "TestTurnSettling*",
        "TestTurnSettle*",
        "TestReaderExit*",
        "TestRunTurnEmitFailure*",
        "TestProtoFieldBudget*",
        "TestAnthropicErrorEventTerminates*",
        "TestAnthropicMessageStopTerminates*",
    ),
    # Encoding and decoding are pure I/O in production. The staging tests run
    # concurrent writers, and the capped/streamed readers exercise the shared
    # source guards; the archive codecs run plain.
    f"{MODULE}/internal/backup": (
        "*Concurrent*",
        "*Stream*",
        "TestZstdStream*",
        "TestReadCapped*",
    ),
    # Load decodes the embedded index once behind sync.Once; every test reads
    # through that shared holder, so the whole small package races.
    f"{MODULE}/internal/docs": ("Test*",),
    # The shared log-capture owner guards its sink with a mutex. The
    # concurrent-fixture regressions drive fixture goroutine writes beside
    # test goroutine reads and resets, the raw-buffer race class reproduced
    # red before this owner landed; only the race pass proves the guard.
    f"{MODULE}/internal/logging/logtest": ("*Concurrent*",),
    # The in-process and live transports dispatch tool calls through the MCP
    # server and its mutex. Schema and documentation tests are plain.
    f"{MODULE}/internal/mcp": (
        "TestInProcess*",
        "TestLive*",
        "TestRegisteredTool*",
        # The scoped-registration contracts drive real in-memory SDK sessions
        # (server and client goroutines) for every grant shape, the same
        # executor the registered-surface tests use.
        "TestScoped*",
        "TestMCPBoundary*",
        "TestConcurrentAudit*",
        "TestErrorPaths*",
        "TestToolErrors*",
        "TestTokenNeverAppears*",
        "TestListingTools*",
        "TestCannedResponses*",
        "TestReadToolsRequestShape",
    ),
    # Ring buffer, live views and the stream handlers are built on mutexes,
    # atomics and per-subscriber goroutines. Small enough to race completely.
    f"{MODULE}/internal/metrics": ("*",),
    # The WASM runtime serializes guest calls per instance (callMu) beside
    # the instances snapshot mutex and atomic failure/denial counters, and
    # the mutation fence serializes install/update/pin check-and-commit. The
    # concurrent publish, mutation-race and presence regressions and the
    # Close-versus-publish choreography exercise those primitives; manifest,
    # trust and status tables are single-goroutine and run plain, as do the
    # fetch-boundary tables except the log-capture regression named below.
    # The plugin_dir claim registry shares mutationMu; the cross-process
    # single-writer, in-process idempotency and kernel-release proofs all run
    # in this pass.
    f"{MODULE}/internal/plugins": (
        "*Concurrent*",
        "*Serializ*",
        "*Claim*",
        # The cross-process proof has its own name instead of ClaimDir, but
        # exercises the same claim registry from independent test binaries.
        "TestPluginDirSingleWriterAcrossProcesses",
        # The transport-error regression captures the global logger while a
        # TLS fixture server's connection goroutine logs the handshake
        # refusal through it; the capture sink must stay synchronized, and
        # only the race pass can prove that (reproduced fixture race).
        "*FetchTransportErrorNeverEchoesURL*",
        # The bounded-read FIFO refusal bounds a blocking open in a goroutine.
        "*RefusesFIFO",
    ),
    # Per-request goroutines, stream pump, SSE fan-out, retry pacing, holds,
    # throttles and storm scheduling. The named areas cover the concurrent
    # executors; parsing and pure translation stay plain where they do not
    # enter those paths.
    f"{MODULE}/internal/proxy": (
        "*Stream*",
        "*Hook*",
        "*Hold*",
        "*Throttle*",
        "*Scheduler*",
        "*Concurrency*",
        "*Concurrent*",
        "*Pause*",
        "*Budget*",
        "*Retry*",
        "*Storm*",
        "*Pacer*",
        "*Quota*",
        "*Keepalive*",
        "*Park*",
        "*Tail*",
        "*Bridge*",
        "*DebugCapture*",
        "*Cancel*",
        "*Disconnect*",
        "*Continuation*",
        "*Live*",
        "*DuplicateClientRequestIDs*",
        "*RequestID*",
        # Cursor resume drives the pump and the turn publisher from a test
        # goroutine; the pacing area starts one goroutine per queued sibling;
        # the pre-commit and committed-status envelopes are produced by a
        # handler goroutine while the test reads the recorder. Name pins and
        # the persistence warning are published from a competing goroutine.
        "TestCursorResume*",
        "TestCursorWaits*",
        "TestCursorUnparked*",
        "TestCursorRetried*",
        "TestTranslatedNonChatPreCommit*",
        "TestCommittedNonOKStatus*",
        "TestNamePins*",
        "TestOperatorPersistence*",
        "TestPacingWindow*",
        "TestClientAbort*",
        # The fail-closed rewrite fixtures capture the global logger while a
        # real server goroutine writes the asserted skip line through it and
        # the test goroutine reads the sink; the shared synchronized capture
        # owner must hold under the detector (GAP7 migration).
        "TestRequestOverridesInvalidJSONFailsClosed",
        "TestRequestOverridesOversizeRewriteFailsClosed",
        "TestSubConversationsStripAndOverrideShareOneRewrite",
        "TestSubConversationsStripOnlySkipNamesItsFeature",
        # The dialer policy test accepts its allowed loopback connection from
        # a fixture goroutine while the guarded dial runs on the test goroutine.
        "TestGuardedDialer*",
    ),
    # Cond-var wait/send, storm backoff, holds and leases. Cheap enough to run
    # the complete package under race.
    f"{MODULE}/internal/scheduler": ("*",),
    # Store.Record/PublishLive/Clear fences, the writer goroutine, the health
    # counters the writer and producers share, and concurrent purge, restore
    # and snapshot work. Schema, query and migration-only tests are plain.
    f"{MODULE}/internal/storage": (
        "*Concurrent*",
        "*Fence*",
        "*Clear*",
        "*Purge*",
        "*BusyTimeout*",
        "*Snapshot*",
        "*Serializ*",
        "*Writer*",
        "*Flush*",
        "*DataVersion*",
        "*Health*",
        "*Ready*",
        # The markerless-recovery warning is captured while Open starts the
        # store's writer goroutine, which may log beside the test's read;
        # the shared synchronized capture owner must hold (GAP7 migration).
        "TestMarkerlessRecoveryWarnsBeforeDiscardingPreviousWAL",
    ),
    # Projection publisher, chart aggregation, pooled buffers, stream handlers,
    # single-flight folds, and the lineage payload read lease. Allocation-only
    # lineage measurements stay plain: they pin sync.Pool byte reuse under
    # GC-off sampling and are perturbed by concurrent load, not by a race.
    f"{MODULE}/internal/web": (
        "*Stream*",
        "*Projection*",
        "*Chart*",
        "*Pool*",
        "*Publish*",
        "*Cancel*",
        "*Concurrent*",
        "*Flight*",
        "*Memo*",
        "*Lease*",
        "TestExplorerLineagePayload*",
    ),
}

# Documented exemptions from the primitive audit. A package only belongs here
# when its primitive cannot be reached by a concurrent test, and the reason
# must name the evidence. The gate rejects an empty reason.
AUDIT_EXEMPTIONS: dict[str, str] = {}


def selectors_for(package: str) -> tuple[str, ...]:
    """Return the declared race selectors for a package, empty when unlisted."""
    return PACKAGE_SELECTORS.get(package, ())


def matches(name: str, selectors: Iterable[str]) -> bool:
    return any(fnmatch.fnmatchcase(name, selector) for selector in selectors)


def select(package: str, names: Sequence[str], *, all_race: bool = False
           ) -> tuple[list[str], list[str]]:
    """Partition a package's listed tests into the race and plain passes.

    ``plain`` is the exact complement of ``race`` over ``names``, so every
    name lands in one pass even when the package has no selectors. Callers
    verify the partition against the listing again before running.
    """
    if all_race:
        return list(names), []
    selectors = selectors_for(package)
    race = [name for name in names if matches(name, selectors)]
    raced = set(race)
    plain = [name for name in names if name not in raced]
    return race, plain


def _strip_comments_and_literals(text: str) -> str:
    """Blank comment and string/rune literal bodies, preserving newlines.

    Lexing in one pass means a ``//`` inside a string is data, not a comment,
    and a quote inside a comment cannot start a literal. Newlines survive so
    multi-line comments and raw strings keep their line shape.
    """
    blanked: list[str] = []
    index = 0
    length = len(text)

    def blank(start: int, end: int) -> str:
        return "".join("\n" if char == "\n" else " " for char in text[start:end])

    while index < length:
        char = text[index]
        if text.startswith("//", index):
            end = text.find("\n", index)
            end = length if end < 0 else end
            blanked.append(blank(index, end))
            index = end
        elif text.startswith("/*", index):
            end = text.find("*/", index + 2)
            end = length if end < 0 else end + 2
            blanked.append(blank(index, end))
            index = end
        elif char in {'"', "'"}:
            end = index + 1
            while end < length:
                if text[end] == "\\":
                    end += 2
                    continue
                if text[end] == char:
                    end += 1
                    break
                end += 1
            end = min(end, length)
            blanked.append(blank(index, end))
            index = end
        elif char == "`":
            end = text.find("`", index + 1)
            end = length if end < 0 else end + 1
            blanked.append(blank(index, end))
            index = end
        else:
            blanked.append(char)
            index += 1
    return "".join(blanked)


def _concurrency_aliases(text: str) -> dict[str, str]:
    """Return non-default aliases for sync and sync/atomic in one source file."""
    specs: list[tuple[str, str]] = []
    for block in _IMPORT_BLOCK.finditer(text):
        specs.extend(_IMPORT_SPEC.findall(block.group(1)))
    specs.extend(_IMPORT_SINGLE.findall(text))
    aliases: dict[str, str] = {}
    for alias, path in specs:
        if alias in {".", "_"}:
            continue
        if path == "sync":
            name = alias or "sync"
            if name != "sync":
                aliases[name] = "sync"
        elif path == "sync/atomic":
            name = alias or "atomic"
            if name != "atomic":
                aliases[name] = "atomic"
    return aliases


def primitive_evidence(directory: Path) -> dict[str, int]:
    """Count production concurrency constructs in a package directory."""
    evidence: dict[str, int] = {}
    for source in sorted(directory.glob("*.go")):
        if source.name.endswith("_test.go"):
            continue
        try:
            text = source.read_text(encoding="utf-8")
        except OSError as error:
            raise RuntimeError(f"cannot scan production source {source}") from error
        code = _strip_comments_and_literals(text)
        for label, pattern in PRIMITIVE_PATTERNS:
            count = len(pattern.findall(code))
            if count:
                evidence[label] = evidence.get(label, 0) + count
        for alias, package in _concurrency_aliases(text).items():
            if package == "atomic":
                count = len(re.findall(r"\b" + re.escape(alias) + r"\.", code))
                if count:
                    evidence["atomic."] = evidence.get("atomic.", 0) + count
                continue
            for label, member in SYNC_MEMBERS:
                count = len(re.findall(
                    r"\b" + re.escape(alias) + r"\." + member + r"\b", code))
                if count:
                    evidence[label] = evidence.get(label, 0) + count
    return evidence


def audit(packages: Mapping[str, Path | str],
          tests: Mapping[str, Sequence[str]] | None = None,
          *,
          selectors: Mapping[str, Sequence[str]] = PACKAGE_SELECTORS,
          exemptions: Mapping[str, str] = AUDIT_EXEMPTIONS) -> list[str]:
    """Return failures for primitive packages without usable race coverage.

    With ``tests`` omitted the audit checks declarations only, which is the
    cheap guard for the real tree. When a listing is supplied it also proves
    the declared selectors match at least one test that will actually run.
    """
    failures: list[str] = []
    for package, reason in sorted(exemptions.items()):
        if not reason.strip():
            failures.append(f"{package}: race audit exemption has no evidence")
    for package, directory in sorted(packages.items()):
        if package in exemptions:
            continue
        evidence = primitive_evidence(Path(directory))
        if not evidence:
            continue
        declared = selectors.get(package, ())
        summary = ", ".join(f"{token}={count}" for token, count in sorted(evidence.items()))
        if not declared:
            failures.append(f"{package}: ships concurrency primitives ({summary}) "
                            "but declares no race selector")
            continue
        if tests is None:
            continue
        race, _ = select(package, list(tests.get(package, ())))
        if not race:
            failures.append(f"{package}: race selectors match no listed test "
                            f"({summary}); update the selector or document an exemption")
    return failures
