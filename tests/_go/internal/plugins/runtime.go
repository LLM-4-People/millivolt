package plugins

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
	"github.com/LLM-4-People/millivolt/internal/metrics"
	"github.com/LLM-4-People/millivolt/internal/plugincred"
	"github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"
)

func pluginHash(code []byte) string {
	sum := sha256.Sum256(code)
	return hex.EncodeToString(sum[:])
}

func writePlugin(t *testing.T, dir, id string, code []byte, capabilities []string) {
	t.Helper()
	manifest := &PluginManifest{
		ID:           id,
		Version:      "0.1.0",
		ABI:          "v1",
		MinMillivolt: fixtureMinMillivolt,
		Capabilities: capabilities,
		Module:       id + ".wasm",
		ModuleSHA256: pluginHash(code),
		License:      "MIT",
	}
	writePluginFromManifest(t, dir, manifest, code)
}

func writePluginFromManifest(t *testing.T, dir string, manifest *PluginManifest, code []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, manifest.Module), code, 0o600); err != nil {
		t.Fatal(err)
	}
	name := strings.TrimSuffix(manifest.Module, ".wasm") + ".json"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(mustManifestJSON(t, manifest)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeRuntimeArchive writes one .mvplugin archive built by the shared
// signed-archive builder into dir and returns its raw bytes. The module entry
// is always module.wasm.
func writeRuntimeArchive(t *testing.T, dir, id, version string, code []byte, capabilities []string, signer string, key ed25519.PrivateKey) []byte {
	t.Helper()
	raw := signedArchiveBytesWithFloor(t, id, version, fixtureMinMillivolt, code, key, signer, capabilities...)
	if err := os.WriteFile(filepath.Join(dir, id+".mvplugin"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func newTestRuntime(t *testing.T) *Runtime {
	t.Helper()
	r, err := NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	return r
}

func recordForTest() *metrics.Record {
	now := time.Now()
	return &metrics.Record{
		ID:         "req-1",
		Provider:   "example.test",
		Model:      "model-a",
		Client:     "fixture-client",
		StatusCode: 200,
		Start:      now,
		End:        now.Add(5 * time.Millisecond),
	}
}

func TestRuntimeLoadsAndPublishesRecord(t *testing.T) {
	dir := t.TempDir()
	code := fixtureModule()
	writePlugin(t, dir, "fixture", code, []string{"declare_ui_panel"})

	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if !r.Enabled() {
		t.Fatal("runtime must report a loaded plugin")
	}

	rec := recordForTest()
	rec.Usage.InputTokens = 11
	rec.Usage.OutputTokens = 3
	r.PublishRecord(context.Background(), rec)

	if got := string(r.LastOutput()); got != string(fixtureResponse) {
		t.Fatalf("guest output = %q, want %q", got, fixtureResponse)
	}
	if failures := r.Failures(); failures != 0 {
		t.Fatalf("Failures() = %d, want 0", failures)
	}
	if denials := r.Denials(); denials != 0 {
		t.Fatalf("Denials() = %d, want 0", denials)
	}
}

func TestRuntimeRefusesDigestMismatch(t *testing.T) {
	dir := t.TempDir()
	manifest := &PluginManifest{
		ID:           "bad",
		Version:      "0.1.0",
		ABI:          "v1",
		MinMillivolt: fixtureMinMillivolt,
		Capabilities: []string{"log"},
		Module:       "bad.wasm",
		ModuleSHA256: strings.Repeat("0", 64),
		License:      "MIT",
	}
	writePluginFromManifest(t, dir, manifest, fixtureModule())
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("LoadDir error = %v, want digest mismatch", err)
	}
}

func TestRuntimeEmptyDirIsDisabled(t *testing.T) {
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if r.Enabled() {
		t.Fatal("empty dir must not enable plugins")
	}
	r.PublishRecord(context.Background(), &metrics.Record{ID: "noop"})
	if r.LastOutput() != nil {
		t.Fatal("disabled runtime produced output")
	}
}

// TestRuntimeConcurrentPublishRecord is the R1-2 regression: wazero's
// api.Function.Call is not goroutine-safe, so concurrent PublishRecord calls
// on one shared instance raced the call engine before per-instance
// serialization. The race detector must stay silent and no call may fail.
func TestRuntimeConcurrentPublishRecord(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "fixture", fixtureModule(), []string{"declare_ui_panel"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}

	const goroutines, callsEach = 4, 100
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < callsEach; i++ {
				r.PublishRecord(context.Background(), recordForTest())
			}
		}()
	}
	wg.Wait()

	if failures := r.Failures(); failures != 0 {
		t.Fatalf("Failures() = %d, want 0 after %d concurrent calls", failures, goroutines*callsEach)
	}
	if got := string(r.LastOutput()); got != string(fixtureResponse) {
		t.Fatalf("guest output = %q, want %q", got, fixtureResponse)
	}
}

// TestRuntimeCloseSerializesWithPublish proves Close orders mv_shutdown
// against in-flight guest calls through the same per-instance lock: a
// publisher running beside Close neither races nor panics.
func TestRuntimeCloseSerializesWithPublish(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	server, _, client := fetchTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		enteredOnce.Do(func() { close(entered) })
		<-release
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	t.Cleanup(releaseFn)
	oldTransport := pluginHTTPClient.Transport
	pluginHTTPClient.Transport = client.Transport
	t.Cleanup(func() { pluginHTTPClient.Transport = oldTransport })

	doc := []byte(fmt.Sprintf(`{"url":%q}`, server.URL+"/handle"))
	guest := fixtureModuleWith([]string{"mv_http_fetch_request"},
		handleBody(callImport(0, 256, len(doc))),
		[]dataChunk{{Offset: 256, Bytes: doc}})
	dir := t.TempDir()
	writePlugin(t, dir, "fixture", guest, []string{"http:fetch"})
	r, err := NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r.SetHTTPAllowHosts([]string{strings.TrimPrefix(server.URL, "https://")})
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	publishDone := make(chan struct{})
	go func() {
		defer close(publishDone)
		for {
			select {
			case <-stop:
				return
			default:
				r.PublishRecord(context.Background(), recordForTest())
			}
		}
	}()
	// The guest's handle blocks in a real host fetch. Entry at that barrier
	// proves Close is racing an in-flight call instead of relying on a sleep.
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("publisher never entered the guest handle barrier")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- r.Close(context.Background()) }()
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before the in-flight guest call was released: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseFn()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close beside in-flight publishes: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not finish after the guest call was released")
	}
	close(stop)
	<-publishDone
}

// TestRuntimeCloseFenceSerializesTwoInstancePublish is the M2 regression: with
// two instances, Close shuts down aaa (fast) and then blocks in bbb's
// mv_shutdown on a barrier fetch. A publish arriving in that window ran aaa's
// mv_handle AFTER its mv_shutdown (and bbb's after its own), because Close did
// not fence new publishes. The closed flag plus the instance clear refuse the
// publish: no guest handle runs after its shutdown.
func TestRuntimeCloseFenceSerializesTwoInstancePublish(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	server, hosts, client := fetchTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		enteredOnce.Do(func() { close(entered) })
		<-release
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	// LIFO: release the barrier before fetchTestServer's server.Close waits on
	// the outstanding request, so a failed assertion never hangs cleanup.
	t.Cleanup(releaseFn)
	oldTransport := pluginHTTPClient.Transport
	pluginHTTPClient.Transport = client.Transport
	t.Cleanup(func() { pluginHTTPClient.Transport = oldTransport })

	dir := t.TempDir()
	aaaLine := []byte("aaa-handle-ran")
	aaa := fixtureModuleWith([]string{"mv_log"}, handleBody(callImport(0, 0, len(aaaLine))),
		[]dataChunk{{Offset: 0, Bytes: aaaLine}})
	writePlugin(t, dir, "aaa", aaa, []string{capLog})
	bbbLine := []byte("bbb-handle-ran")
	doc := []byte(fmt.Sprintf(`{"url":%q}`, server.URL+"/shutdown"))
	bbb := fixtureModuleWithShutdown([]string{"mv_http_fetch_request", "mv_log"},
		handleBody(callImport(1, 256, len(bbbLine))),
		handleBody(callImport(0, 0, len(doc))),
		[]dataChunk{{Offset: 0, Bytes: doc}, {Offset: 256, Bytes: bbbLine}})
	writePlugin(t, dir, "bbb", bbb, []string{"http:fetch", capLog})

	r, err := NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var allow []string
	for host := range hosts {
		allow = append(allow, host)
	}
	r.SetHTTPAllowHosts(allow)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- r.Close(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("bbb mv_shutdown never reached the barrier fetch")
	}
	// aaa is shut down; bbb is mid-shutdown. Publish into that window.
	publishDone := make(chan struct{})
	go func() {
		r.PublishRecord(context.Background(), recordForTest())
		close(publishDone)
	}()
	select {
	case <-publishDone:
	case <-time.After(300 * time.Millisecond):
	}
	if strings.Contains(logs.String(), "aaa-handle-ran") {
		t.Errorf("PublishRecord ran aaa's mv_handle after its mv_shutdown")
	}
	releaseFn()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Errorf("Close beside the fenced publish: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not finish after the barrier released")
	}
	<-publishDone
	if strings.Contains(logs.String(), "bbb-handle-ran") {
		t.Errorf("PublishRecord ran bbb's mv_handle after its mv_shutdown")
	}
}

// TestRuntimePublishRefusedAfterClose pins the fence after Close returns: a
// publish must not call a guest on the closed runtime. Before the fence the
// instance list survived Close, so the publish acquired the free call lock and
// ran mv_handle on a closed module, counting a failure.
func TestRuntimePublishRefusedAfterClose(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir := t.TempDir()
	writePlugin(t, dir, "fixture", fixtureModule(), []string{"declare_ui_panel"})
	r, err := NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if failures := r.Failures(); failures != 0 {
		t.Fatalf("post-Close publish ran a guest: Failures() = %d, want 0", failures)
	}
	if strings.Contains(logs.String(), "handle failed") {
		t.Fatalf("post-Close publish logged a guest call: %q", logs.String())
	}
}

// TestRuntimeInfiniteLoopTerminatesAtCallLimit proves a spinning guest is
// terminated by the call deadline derived from the caller's context, its
// failure is counted, and the rest of the runtime stays usable.
func TestRuntimeInfiniteLoopTerminatesAtCallLimit(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "fixture", fixtureModule(), []string{"declare_ui_panel"})
	writePlugin(t, dir, "loop", fixtureModuleWith(nil, loopHandleBody(), nil), []string{"log"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	r.PublishRecord(ctx, recordForTest())
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("looping guest was not terminated at the call limit: %v", elapsed)
	}
	if failures := r.Failures(); failures != 1 {
		t.Fatalf("Failures() = %d, want the looping guest counted once", failures)
	}
	if got := string(r.LastOutput()); got != string(fixtureResponse) {
		t.Fatalf("healthy guest output = %q, want %q", got, fixtureResponse)
	}

	// The runtime stays usable: the next publish returns promptly (the
	// looping guest's module is closed, its call fails fast) and the healthy
	// guest still publishes.
	start = time.Now()
	r.PublishRecord(context.Background(), recordForTest())
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("publish after termination hung: %v", elapsed)
	}
	if failures := r.Failures(); failures != 2 {
		t.Fatalf("Failures() = %d, want the closed looping guest counted again", failures)
	}
	if got := string(r.LastOutput()); got != string(fixtureResponse) {
		t.Fatalf("healthy guest stopped working after the loop: %q", got)
	}
}

// TestRuntimeTrapIsolation proves one trapping guest never affects another:
// the trap is counted as that instance's failure and the healthy guest keeps
// publishing.
func TestRuntimeTrapIsolation(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "fixture", fixtureModule(), []string{"declare_ui_panel"})
	writePlugin(t, dir, "trap", fixtureModuleWith(nil, trapHandleBody(), nil), []string{"log"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}

	r.PublishRecord(context.Background(), recordForTest())
	if failures := r.Failures(); failures != 1 {
		t.Fatalf("Failures() = %d, want the trapping guest counted once", failures)
	}
	if got := string(r.LastOutput()); got != string(fixtureResponse) {
		t.Fatalf("healthy guest output = %q, want %q", got, fixtureResponse)
	}
	status := r.Status()
	for _, module := range status.Modules {
		switch module.ID {
		case "trap":
			if module.Failures != 1 {
				t.Fatalf("trap module failures = %d, want 1", module.Failures)
			}
		case "fixture":
			if module.Failures != 0 {
				t.Fatalf("healthy module failures = %d, want 0", module.Failures)
			}
		}
	}
	r.PublishRecord(context.Background(), recordForTest())
	if failures := r.Failures(); failures != 2 {
		t.Fatalf("Failures() = %d, want the trap counted per call", failures)
	}
}

// TestRuntimeNonzeroInitFailsLoad is the RB4 init regression: the host
// discarded mv_init's returned i32, so a guest whose SDK Init reported a
// failure (status 2) loaded as a success. A nonzero lifecycle return is a
// guest failure; load must refuse it with a classed error and load nothing.
func TestRuntimeNonzeroInitFailsLoad(t *testing.T) {
	dir := t.TempDir()
	code := fixtureModuleWithLifecycle(nil, lifecycle{
		Init:   fixtureReturnBody(2),
		Handle: handleBody(),
	}, nil)
	writePlugin(t, dir, "fixture", code, []string{capLog})
	r := newTestRuntime(t)
	err := r.LoadDir(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "mv_init") || !strings.Contains(err.Error(), "guest returned status 2") {
		t.Fatalf("LoadDir error = %v, want a classed mv_init guest failure", err)
	}
	if r.Enabled() || len(r.Status().Modules) != 0 {
		t.Fatal("a guest whose mv_init failed was loaded")
	}
}

// TestRuntimeNonzeroHandleCountsFailure is the RB4 handle regression: a guest
// that rejects an event (the SDK returns 3 to 6) was counted as a success, so
// the failure counter and module status both read zero. The one lifecycle
// helper now turns the returned status into the existing failure counter and
// log path.
func TestRuntimeNonzeroHandleCountsFailure(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir := t.TempDir()
	code := fixtureModuleWithLifecycle(nil, lifecycle{Handle: fixtureReturnBody(3)}, nil)
	writePlugin(t, dir, "fixture", code, []string{capLog})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}

	r.PublishRecord(context.Background(), recordForTest())
	if failures := r.Failures(); failures != 1 {
		t.Fatalf("Failures() = %d, want the nonzero mv_handle counted once", failures)
	}
	status := r.Status()
	if len(status.Modules) != 1 || status.Modules[0].Failures != 1 {
		t.Fatalf("module status = %+v, want the nonzero mv_handle counted", status.Modules)
	}
	if out := logs.String(); !strings.Contains(out, "handle failed") || !strings.Contains(out, "guest returned status 3") {
		t.Fatalf("nonzero mv_handle was not logged with its status: %q", out)
	}

	// Every event reports the failure: the host records it and never retries
	// the event as a success.
	r.PublishRecord(context.Background(), recordForTest())
	if failures := r.Failures(); failures != 2 {
		t.Fatalf("Failures() = %d, want each nonzero mv_handle counted", failures)
	}
}

// TestRuntimeNonzeroShutdownReturnsError is the RB4 shutdown regression: the
// host discarded mv_shutdown's returned i32, so Close answered nil for a guest
// that reported a failed Shutdown. Close must aggregate the guest failure into
// its returned error, naming the module and the export.
func TestRuntimeNonzeroShutdownReturnsError(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir := t.TempDir()
	code := fixtureModuleWithShutdown(nil, handleBody(), fixtureReturnBody(1), nil)
	writePlugin(t, dir, "fixture", code, []string{capLog})
	r, err := NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	err = r.Close(context.Background())
	if err == nil || !strings.Contains(err.Error(), "fixture mv_shutdown") || !strings.Contains(err.Error(), "guest returned status 1") {
		t.Fatalf("Close error = %v, want the nonzero mv_shutdown aggregated", err)
	}
	if out := logs.String(); !strings.Contains(out, "shutdown failed") || !strings.Contains(out, "guest returned status 1") {
		t.Fatalf("nonzero mv_shutdown was not logged with its status: %q", out)
	}
}

// TestRuntimeInitializerResultEnforced pins the optional _initialize arm of
// the lifecycle shape contract (A3 N3/N4): a result-bearing initializer that
// returns nonzero fails the load before mv_init, a zero result loads, and the
// base guest without an initializer still loads. The initializer stays out of
// the required () -> i32 export list; its result is checked when called.
func TestRuntimeInitializerResultEnforced(t *testing.T) {
	t.Run("nonzero initializer fails load", func(t *testing.T) {
		dir := t.TempDir()
		code := wasmfixture.ModuleWithInitializer(fixtureReturnBody(2))
		writePlugin(t, dir, "fixture", code, []string{capLog})
		r := newTestRuntime(t)
		err := r.LoadDir(context.Background(), dir)
		if err == nil || !strings.Contains(err.Error(), "_initialize") || !strings.Contains(err.Error(), "guest returned status 2") {
			t.Fatalf("LoadDir error = %v, want a classed _initialize guest failure", err)
		}
		if r.Enabled() || len(r.Status().Modules) != 0 {
			t.Fatal("a guest whose _initialize failed was loaded")
		}
	})
	t.Run("zero initializer loads", func(t *testing.T) {
		dir := t.TempDir()
		code := wasmfixture.ModuleWithInitializer(fixtureReturnBody(0))
		writePlugin(t, dir, "fixture", code, []string{capLog})
		r := newTestRuntime(t)
		if err := r.LoadDir(context.Background(), dir); err != nil {
			t.Fatalf("a zero-return _initialize must load: %v", err)
		}
		if !r.Enabled() {
			t.Fatal("runtime must report the loaded guest")
		}
	})
	t.Run("no initializer loads", func(t *testing.T) {
		dir := t.TempDir()
		writePlugin(t, dir, "fixture", fixtureModule(), []string{capLog})
		r := newTestRuntime(t)
		if err := r.LoadDir(context.Background(), dir); err != nil {
			t.Fatalf("the base guest without an initializer must load: %v", err)
		}
		if !r.Enabled() {
			t.Fatal("runtime must report the loaded guest")
		}
	})
}

// TestRuntimeLoadDeadlineBoundsBootLoad is the M4 regression: boot compiles
// and instantiates on context.Background(), so a looping start section (which
// wazero runs inside InstantiateModule) hung boot with no deadline. The named
// pluginLoadLimit bounds both stages; a caller deadline shorter than the limit
// wins, and the refusal is classed as a load deadline, never raw guest text.
func TestRuntimeLoadDeadlineBoundsBootLoad(t *testing.T) {
	t.Run("looping start section terminates at the caller deadline", func(t *testing.T) {
		dir := t.TempDir()
		writePlugin(t, dir, "loopstart", wasmfixture.ModuleWithStart(wasmfixture.LoopStartBody()), []string{capLog})
		r := newTestRuntime(t)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := r.LoadDir(ctx, dir)
		if err == nil || !strings.Contains(err.Error(), "instantiate: load deadline exceeded") {
			t.Fatalf("LoadDir error = %v, want a classed instantiate load deadline", err)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("looping start section was not bounded: %v", elapsed)
		}
		if r.Enabled() {
			t.Fatal("a guest whose start section looped was loaded")
		}
	})
	t.Run("loadStageError classifies deadline refusals for both stages", func(t *testing.T) {
		// The looping-start arm above proves the wazero sys.ExitError deadline
		// path end-to-end; this pins the classifier directly for both stages
		// and the escape path for non-deadline guest text.
		for _, stage := range []string{"compile", "instantiate"} {
			err := loadStageError(stage, context.DeadlineExceeded)
			if err.Error() != stage+": load deadline exceeded" {
				t.Errorf("%s deadline classification = %q", stage, err.Error())
			}
		}
		guestErr := loadStageError("compile", errors.New("evil\naudit: forged"))
		if strings.Contains(guestErr.Error(), "\n") {
			t.Errorf("non-deadline guest text was not escaped: %q", guestErr.Error())
		}
		if !strings.Contains(guestErr.Error(), `evil\naudit:`) {
			t.Errorf("escaped diagnostic content lost: %q", guestErr.Error())
		}
	})
	t.Run("a terminating start section loads", func(t *testing.T) {
		dir := t.TempDir()
		// A no-op () -> () start body: no locals, end.
		writePlugin(t, dir, "startok", wasmfixture.ModuleWithStart([]byte{0x00, 0x0b}), []string{capLog})
		r := newTestRuntime(t)
		if err := r.LoadDir(context.Background(), dir); err != nil {
			t.Fatalf("a terminating start section must load: %v", err)
		}
		if !r.Enabled() {
			t.Fatal("runtime must report the loaded guest")
		}
	})
}

// TestRuntimeTableSizeCap is the M5 regression: wazero's buildTables allocates
// Min references per declared table (8 bytes each) with no host cap, and
// table.grow can reach Max, so a few declared bytes exhausted host memory at
// instantiate despite the linear-memory cap. compileGuest now caps declared
// table Min and Max from the bounded bytes before instantiation; the refusal is
// prompt and allocates nothing near the declared size, the boundary admits a
// legitimate table, and Verify applies the same cap.
func TestRuntimeTableSizeCap(t *testing.T) {
	t.Run("huge minimum refused before allocation", func(t *testing.T) {
		dir := t.TempDir()
		// 1<<27 entries would be 1 GiB of references; the cap refuses it
		// before wazero allocates.
		writePlugin(t, dir, "hugetable", wasmfixture.ModuleWithTable(1<<27, 0, false), []string{capLog})
		r := newTestRuntime(t)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		err := r.LoadDir(context.Background(), dir)
		runtime.ReadMemStats(&after)
		if err == nil || !strings.Contains(err.Error(), "table size cap") || !strings.Contains(err.Error(), "minimum") {
			t.Fatalf("LoadDir error = %v, want the named table minimum cap", err)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("huge table refusal was not prompt: %v", elapsed)
		}
		if delta := after.TotalAlloc - before.TotalAlloc; delta > 32<<20 {
			t.Fatalf("refused load allocated %d bytes, want a bounded delta", delta)
		}
		if r.Enabled() {
			t.Fatal("a guest with an over-cap table was loaded")
		}
	})
	t.Run("huge maximum refused", func(t *testing.T) {
		dir := t.TempDir()
		writePlugin(t, dir, "hugegrow", wasmfixture.ModuleWithTable(1, 1<<27, true), []string{capLog})
		r := newTestRuntime(t)
		err := r.LoadDir(context.Background(), dir)
		if err == nil || !strings.Contains(err.Error(), "table size cap") || !strings.Contains(err.Error(), "maximum") {
			t.Fatalf("LoadDir error = %v, want the named table maximum cap", err)
		}
	})
	t.Run("over-cap minimum refused", func(t *testing.T) {
		dir := t.TempDir()
		writePlugin(t, dir, "overcap", wasmfixture.ModuleWithTable(maxTableEntries+1, 0, false), []string{capLog})
		r := newTestRuntime(t)
		err := r.LoadDir(context.Background(), dir)
		if err == nil || !strings.Contains(err.Error(), "table size cap") {
			t.Fatalf("LoadDir error = %v, want the table size cap just above the boundary", err)
		}
	})
	t.Run("at-cap table loads", func(t *testing.T) {
		dir := t.TempDir()
		writePlugin(t, dir, "atcap", wasmfixture.ModuleWithTable(maxTableEntries, maxTableEntries, true), []string{capLog})
		r := newTestRuntime(t)
		if err := r.LoadDir(context.Background(), dir); err != nil {
			t.Fatalf("a table at the cap must load: %v", err)
		}
		if !r.Enabled() {
			t.Fatal("runtime must report the loaded guest")
		}
	})
	t.Run("verify refuses the same cap", func(t *testing.T) {
		dir := t.TempDir()
		writePlugin(t, dir, "hugetable", wasmfixture.ModuleWithTable(1<<27, 0, false), []string{capLog})
		r := newTestRuntime(t)
		report, err := r.Verify(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if report.OK || len(report.Modules) != 1 || !strings.Contains(report.Modules[0].Detail, "table size cap") {
			t.Fatalf("Verify reported loadable for an over-cap table: %+v", report)
		}
	})
}

func TestRuntimeDuplicateIDRejected(t *testing.T) {
	dir := t.TempDir()
	code := fixtureModule()
	writePlugin(t, dir, "fixture", code, []string{"declare_ui_panel"})
	writeRuntimeArchive(t, dir, "fixture", "0.1.0", code, []string{"log"}, "", nil)
	r := newTestRuntime(t)
	err := r.LoadDir(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "duplicate plugin id") {
		t.Fatalf("LoadDir error = %v, want an explicit duplicate-id refusal", err)
	}
}

// TestPinRefusesDuplicateID is the L3 regression: Pin consumes the shared scan
// owner's duplicate-id fact exactly as boot and Verify do. A .wasm pair and a
// .mvplugin archive naming one id is a set boot refuses, so an explicit pin
// must refuse it too instead of silently pinning both entries.
func TestPinRefusesDuplicateID(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	code := fixtureModule()
	writePlugin(t, dir, "dup", code, []string{"log"})
	writeRuntimeArchive(t, dir, "dup", "0.1.0", code, []string{"log"}, "", nil)
	r := newTestRuntime(t)
	_, err := r.Pin(dir, lockPath)
	if err == nil || !strings.Contains(err.Error(), "duplicate plugin id") {
		t.Fatalf("Pin error = %v, want an explicit duplicate-id refusal", err)
	}
}

// TestPinRefusesSymlinkedPluginDir is the L4 regression: Pin shares the one
// plain-dir precondition the install core uses, inside the mutation fence. A
// symlinked plugin directory is refused, never pinned through the link.
func TestPinRefusesSymlinkedPluginDir(t *testing.T) {
	real := t.TempDir()
	writePlugin(t, real, "fixture", fixtureModule(), []string{"log"})
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	r := newTestRuntime(t)
	_, err := r.Pin(link, lockPath)
	if err == nil || !strings.Contains(err.Error(), "not a plain directory") {
		t.Fatalf("Pin error = %v, want a plain-dir refusal for a symlinked plugin dir", err)
	}
}

func TestRuntimeMinMillivoltEnforcedAtBoot(t *testing.T) {
	dir := t.TempDir()
	code := fixtureModule()
	manifest := &PluginManifest{
		ID:           "future",
		Version:      "0.1.0",
		ABI:          "v1",
		MinMillivolt: "999.0.0",
		Capabilities: []string{"log"},
		Module:       "future.wasm",
		ModuleSHA256: pluginHash(code),
		License:      "MIT",
	}
	writePluginFromManifest(t, dir, manifest, code)
	r := newTestRuntime(t)
	err := r.LoadDir(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "requires millivolt 999.0.0") {
		t.Fatalf("LoadDir error = %v, want the min_millivolt floor enforced at boot", err)
	}
}

// capsMinus returns the vocabulary without the removed spellings, preserving
// the contract order. The denial grants derive from it so the table never
// hand-copies the schema's capability mapping (A5).
func capsMinus(remove ...string) []string {
	var out []string
	for _, capability := range PluginCapabilities {
		if !slices.Contains(remove, capability) {
			out = append(out, capability)
		}
	}
	return out
}

// TestRuntimeCapabilityDenials drives every gated import without its
// capability: the refusal is counted and the effect never happens. The grant
// sets are DERIVED from schema.Imports (capabilities + match), never
// hand-written, and the table must cover exactly the schema import surface:
// editing a gate in the schema or in the host alone reddens the derived
// denial or allowance arm (A5). Deleting the allow() gate reddens both the
// denial counts and the effect assertions.
func TestRuntimeCapabilityDenials(t *testing.T) {
	schema := loadABISchema(t)
	metricDoc := []byte(`{"name":"fixture.metric","value":1}`)
	fetchDoc := []byte(`{"url":"https://example.test/usage"}`)
	rows := []struct {
		name        string
		imports     []string
		chunks      []dataChunk
		calls       [][]byte
		checkEffect func(t *testing.T, r *Runtime, logs *logtest.Buffer)
	}{
		{
			name:    "mv_read_input without read:records",
			imports: []string{"mv_read_input"},
			calls:   [][]byte{callImport(0, guestBufferOffset, 8192)},
			checkEffect: func(t *testing.T, r *Runtime, _ *logtest.Buffer) {
				mem, ok := r.instances[0].module.Memory().Read(guestBufferOffset, 64)
				if !ok {
					t.Fatal("guest memory unreadable")
				}
				for _, b := range mem {
					if b != 0 {
						t.Fatal("record data reached a guest without read:records")
					}
				}
			},
		},
		{
			name:    "mv_log without log",
			imports: []string{"mv_log"},
			chunks:  []dataChunk{{Offset: 0, Bytes: []byte("denied log line")}},
			calls:   [][]byte{callImport(0, 0, len("denied log line"))},
			checkEffect: func(t *testing.T, _ *Runtime, logs *logtest.Buffer) {
				if strings.Contains(logs.String(), "denied log line") {
					t.Fatal("a guest without log emitted a log line")
				}
			},
		},
		{
			name:    "mv_emit_metric without emit_metric",
			imports: []string{"mv_emit_metric"},
			chunks:  []dataChunk{{Offset: 0, Bytes: metricDoc}},
			calls:   [][]byte{callImport(0, 0, len(metricDoc))},
			checkEffect: func(t *testing.T, r *Runtime, _ *logtest.Buffer) {
				if metrics := r.Status().Modules[0].Metrics; len(metrics) != 0 {
					t.Fatalf("a guest without emit_metric recorded %v", metrics)
				}
			},
		},
		{
			name:    "fetch pair without http:fetch",
			imports: []string{"mv_http_fetch_request", "mv_http_fetch_response"},
			chunks:  []dataChunk{{Offset: 0, Bytes: fetchDoc}},
			calls: [][]byte{
				callImport(0, 0, len(fetchDoc)),
				callImport(1, guestBufferOffset, 8192),
			},
			checkEffect: func(t *testing.T, r *Runtime, _ *logtest.Buffer) {
				mem, ok := r.instances[0].module.Memory().Read(guestBufferOffset, 64)
				if !ok {
					t.Fatal("guest memory unreadable")
				}
				for _, b := range mem {
					if b != 0 {
						t.Fatal("fetch response reached a guest without http:fetch")
					}
				}
			},
		},
		{
			name:    "mv_write_output without declare capabilities",
			imports: []string{"mv_write_output"},
			chunks:  []dataChunk{{Offset: 0, Bytes: fixtureResponse}},
			calls:   [][]byte{callImport(0, 0, len(fixtureResponse))},
			checkEffect: func(t *testing.T, r *Runtime, _ *logtest.Buffer) {
				if r.LastOutput() != nil {
					t.Fatal("a log-only guest published output")
				}
				if descriptors := r.Status().Descriptors; len(descriptors) != 0 {
					t.Fatalf("a log-only guest published descriptors: %+v", descriptors)
				}
			},
		},
	}

	// Completeness: the table covers exactly the schema import surface, so a
	// new or renamed import cannot hide from the denial proof.
	covered := map[string]bool{}
	for _, row := range rows {
		for _, name := range row.imports {
			covered[name] = true
		}
	}
	if len(covered) != len(schema.Imports) {
		t.Fatalf("the denial table covers %d imports, the schema declares %d", len(covered), len(schema.Imports))
	}
	for _, imp := range schema.Imports {
		if !covered[imp.Name] {
			t.Errorf("schema import %q has no denial row", imp.Name)
		}
	}

	for _, row := range rows {
		// Derive the gate from the schema rows the imports name. Every import
		// in one row must share the same gate, or the row is stale.
		var gate []string
		match := ""
		for _, name := range row.imports {
			idx := -1
			for i := range schema.Imports {
				if schema.Imports[i].Name == name {
					idx = i
					break
				}
			}
			if idx < 0 {
				t.Fatalf("row %q names import %q absent from the schema", row.name, name)
			}
			imp := schema.Imports[idx]
			if gate == nil {
				gate, match = imp.Capabilities, imp.Match
			} else if strings.Join(gate, ",") != strings.Join(imp.Capabilities, ",") || match != imp.Match {
				t.Fatalf("row %q spans imports with different gates: %v/%s vs %v/%s", row.name, gate, match, imp.Capabilities, imp.Match)
			}
		}

		// Denial arms: an all-of gate must refuse when ANY required capability
		// is missing (one arm per required spelling); an any-of gate must
		// refuse when every listed capability is missing.
		var denialGrants [][]string
		if match == "all" {
			for _, capability := range gate {
				denialGrants = append(denialGrants, capsMinus(capability))
			}
		} else {
			denialGrants = [][]string{capsMinus(gate...)}
		}
		for _, grant := range denialGrants {
			t.Run(row.name+"/denied/"+strings.Join(grant, ","), func(t *testing.T) {
				logs, restore := logtest.Capture()
				t.Cleanup(restore)
				dir := t.TempDir()
				code := fixtureModuleWith(row.imports, handleBody(row.calls...), row.chunks)
				writePlugin(t, dir, "fixture", code, grant)
				r := newTestRuntime(t)
				if err := r.LoadDir(context.Background(), dir); err != nil {
					t.Fatal(err)
				}
				r.PublishRecord(context.Background(), recordForTest())
				if denials := r.Denials(); denials != uint64(len(row.calls)) {
					t.Fatalf("Denials() = %d, want %d", denials, len(row.calls))
				}
				if failures := r.Failures(); failures != 0 {
					t.Fatalf("Failures() = %d, want 0 (denials are not call failures)", failures)
				}
				row.checkEffect(t, r, logs)
				if !strings.Contains(logs.String(), "denied") {
					t.Fatalf("denials were not logged: %q", logs.String())
				}
				if !strings.Contains(logs.String(), "request req-1:") {
					t.Fatalf("denial line lacks the record correlation: %q", logs.String())
				}
			})
		}

		// Allowance arm: granting exactly the schema gate opens every import
		// in the row. A host gate stricter than the schema reddens here.
		t.Run(row.name+"/allowed", func(t *testing.T) {
			dir := t.TempDir()
			code := fixtureModuleWith(row.imports, handleBody(row.calls...), row.chunks)
			writePlugin(t, dir, "fixture", code, gate)
			r := newTestRuntime(t)
			if err := r.LoadDir(context.Background(), dir); err != nil {
				t.Fatal(err)
			}
			r.PublishRecord(context.Background(), recordForTest())
			if denials := r.Denials(); denials != 0 {
				t.Fatalf("Denials() = %d with the schema grant %v, want 0", denials, gate)
			}
			if failures := r.Failures(); failures != 0 {
				t.Fatalf("Failures() = %d with the schema grant %v, want 0", failures, gate)
			}
		})
	}

	// The declaration-layer refinement inside mv_write_output: the any-of
	// import gate passes, but tools still require declare_tool and panels
	// declare_ui_panel. The grants derive from the schema gate minus the one
	// spelling under test, so this layer stays tied to the same owner.
	var writeGate []string
	for _, imp := range schema.Imports {
		if imp.Name == "mv_write_output" {
			writeGate = imp.Capabilities
		}
	}
	toolsDoc := []byte(`{"tools":[{"name":"t","description":"d","capability":"read:metrics"}]}`)
	for _, tc := range []struct {
		name  string
		grant []string
		doc   []byte
	}{
		{"tools without declare_tool", capsMinus(capDeclareTool), toolsDoc},
		{"panels without declare_ui_panel", capsMinus(capDeclareUIPanel), fixtureResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !slices.Contains(writeGate, capDeclareTool) || !slices.Contains(writeGate, capDeclareUIPanel) {
				t.Fatalf("schema write gate %v no longer names both declaration capabilities", writeGate)
			}
			dir := t.TempDir()
			code := fixtureModuleWith([]string{"mv_write_output"},
				handleBody(callImport(0, 0, len(tc.doc))), []dataChunk{{Offset: 0, Bytes: tc.doc}})
			writePlugin(t, dir, "fixture", code, tc.grant)
			r := newTestRuntime(t)
			if err := r.LoadDir(context.Background(), dir); err != nil {
				t.Fatal(err)
			}
			r.PublishRecord(context.Background(), recordForTest())
			if denials := r.Denials(); denials != 1 {
				t.Fatalf("Denials() = %d, want the declaration-layer refusal", denials)
			}
			if r.LastOutput() != nil {
				t.Fatal("a refused declaration was published")
			}
		})
	}
}

// TestRuntimeMemorylessGuestIsDenied is the R8-C3 regression: the six
// guest-buffer guards compared mod.Memory() to a nil interface, which is
// never true under wazero (a module without a memory section returns a nil
// *wasm.MemoryInstance inside a non-nil api.Memory value), so a memory-less
// guest reached the host function and panicked instead of being denied. Each
// row loads a module without a memory section with its capability granted
// and calls one data-carrying import with constant arguments: the call is a
// denial, never a guest failure.
func TestRuntimeMemorylessGuestIsDenied(t *testing.T) {
	schema := loadABISchema(t)
	gate := func(imports ...string) []string {
		for _, imp := range schema.Imports {
			for _, name := range imports {
				if imp.Name == name {
					return imp.Capabilities
				}
			}
		}
		t.Fatalf("no schema import among %v", imports)
		return nil
	}
	for _, tc := range []struct {
		name    string
		imports []string
		calls   [][]byte
	}{
		{"mv_read_input", []string{"mv_read_input"}, [][]byte{callImport(0, guestBufferOffset, 8)}},
		{"mv_write_output", []string{"mv_write_output"}, [][]byte{callImport(0, 0, 8)}},
		{"mv_log", []string{"mv_log"}, [][]byte{callImport(0, 0, 8)}},
		{"mv_emit_metric", []string{"mv_emit_metric"}, [][]byte{callImport(0, 0, 8)}},
		{"mv_http_fetch_request", []string{"mv_http_fetch_request"}, [][]byte{callImport(0, 0, 8)}},
		// The response half cannot be reached with a response present (the
		// request that would fill it is itself denied without memory), so the
		// row calls request then response: both are denials and neither is a
		// guest failure. On the unfixed tree the first call panics.
		{"mv_http_fetch_response", []string{"mv_http_fetch_request", "mv_http_fetch_response"}, [][]byte{
			callImport(0, 0, 8),
			callImport(1, 0, 8),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs, restore := logtest.Capture()
			t.Cleanup(restore)
			dir := t.TempDir()
			code := wasmfixture.ModuleWithoutMemory(tc.imports, handleBody(tc.calls...))
			writePlugin(t, dir, "fixture", code, gate(tc.imports...))
			r := newTestRuntime(t)
			if err := r.LoadDir(context.Background(), dir); err != nil {
				t.Fatalf("module without memory rejected at load: %v", err)
			}
			r.PublishRecord(context.Background(), recordForTest())
			if denials := r.Denials(); denials != uint64(len(tc.calls)) {
				t.Errorf("Denials() = %d, want %d", denials, len(tc.calls))
			}
			if failures := r.Failures(); failures != 0 {
				t.Errorf("Failures() = %d, want 0 (a memory-less guest is denied, not a guest failure)", failures)
			}
			if strings.Contains(logs.String(), "handle failed") {
				t.Errorf("a memory-less guest call was logged as a host failure: %q", logs.String())
			}
		})
	}
}

// TestRuntimeLogRejectsControlChars is the F2 regression: mv_log refused
// only CR/LF and invalid UTF-8, admitting the other C0 controls and DEL, so
// a signed guest could inject terminal escape sequences into the process log
// the operator tails. Every C0 control and DEL is now refused whole (reject,
// never clamp), and a clean line still logs.
func TestRuntimeLogRejectsControlChars(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	var chunks []dataChunk
	var calls [][]byte
	controls := 0
	for b := 0; b <= 0x7f; b++ {
		if b >= 0x20 && b != 0x7f {
			continue
		}
		line := []byte{'x', byte(b), 'y'}
		offset := controls * 16
		chunks = append(chunks, dataChunk{Offset: offset, Bytes: line})
		calls = append(calls, callImport(0, offset, len(line)))
		controls++
	}
	clean := []byte("clean line")
	cleanOffset := controls * 16
	chunks = append(chunks, dataChunk{Offset: cleanOffset, Bytes: clean})
	calls = append(calls, callImport(0, cleanOffset, len(clean)))
	// R7-C5: Unicode format controls (category Cf: bidi overrides, zero-width
	// characters) are multi-byte and carry no C0 or DEL byte, so the byte
	// set above cannot see them. The same whole-line refusal covers them.
	formatLines := [][]byte{
		[]byte("x\u202E\u202Cy"),
		[]byte("z\u200Bw"),
	}
	formatOffset := cleanOffset + len(clean)
	for _, line := range formatLines {
		chunks = append(chunks, dataChunk{Offset: formatOffset, Bytes: line})
		calls = append(calls, callImport(0, formatOffset, len(line)))
		formatOffset += 16
	}

	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_log"}, handleBody(calls...), chunks)
	writePlugin(t, dir, "logger", code, []string{capLog})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if denials := r.Denials(); denials != uint64(controls+len(formatLines)) {
		t.Fatalf("Denials() = %d, want every one of the %d control bytes and %d format-control lines refused",
			denials, controls, len(formatLines))
	}
	if failures := r.Failures(); failures != 0 {
		t.Fatalf("Failures() = %d, want 0 (denials are not call failures)", failures)
	}
	out := logs.String()
	for b := 0; b <= 0x7f; b++ {
		if b == '\n' || (b >= 0x20 && b != 0x7f) {
			continue
		}
		if strings.ContainsRune(out, rune(b)) {
			t.Fatalf("control byte %#x reached the log: %q", b, out)
		}
		if strings.Contains(out, "x"+string(rune(b))+"y") {
			t.Fatalf("the refused line carrying %#x was logged: %q", b, out)
		}
	}
	for _, line := range formatLines {
		if strings.Contains(out, string(line)) || strings.ContainsFunc(out, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) {
			t.Fatalf("a format-control line reached the log: %q in %q", line, out)
		}
	}
	if !strings.Contains(out, "plugin logger: clean line") {
		t.Fatalf("the clean line did not log: %q", out)
	}
}

// TestRuntimeLogRefusalVectorsMatchSharedOwner feeds every line of the shared
// refusal table through a real guest: a refused line costs one counted denial
// and never reaches the log, a clean line is logged. The table is generated
// from the ABI schema and read by the sdk mock's TestLogBounds too, so the two
// refusal predicates cannot drift apart on the lines they share.
func TestRuntimeLogRefusalVectorsMatchSharedOwner(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	refused, clean := logRefusalVectors(t)
	var chunks []dataChunk
	var calls [][]byte
	offset := 0
	for _, lines := range [][]string{refused, clean} {
		for _, line := range lines {
			bytes := []byte(line)
			chunks = append(chunks, dataChunk{Offset: offset, Bytes: bytes})
			calls = append(calls, callImport(0, offset, len(bytes)))
			offset += 16
		}
	}
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_log"}, handleBody(calls...), chunks)
	writePlugin(t, dir, "vectors", code, []string{capLog})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if denials := r.Denials(); denials != uint64(len(refused)) {
		t.Fatalf("Denials() = %d, want one for each of the %d refused vectors", denials, len(refused))
	}
	out := logs.String()
	for _, line := range refused {
		if strings.Contains(out, line) {
			t.Fatalf("a refused vector reached the log: %q in %q", line, out)
		}
	}
	for _, line := range clean {
		// The log line is "request <id>: plugin <name>: <line>"; a refused
		// line never logs, so the clean line's presence is the assertion.
		if !strings.Contains(out, ": "+line+"\n") {
			t.Fatalf("the clean vector %q did not log: %q", line, out)
		}
	}
}

// TestRuntimeTrapNameCannotForgeLogLines is the F2 regression: wazero embeds
// the guest's wasm name-section function names verbatim in trap errors, so a
// newline in a crafted name forged physical log lines, including an
// operator-action audit shape that bypasses the audit owner's own quoting.
// The failure log now escapes every control character, keeping guest-derived
// text on the host's single formatted line.
func TestRuntimeTrapNameCannotForgeLogLines(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir := t.TempDir()
	base := fixtureModuleWith(nil, trapHandleBody(), nil)
	// The trailing " #" absorbs wazero's "() i32" signature suffix so the
	// forged line reads exactly like an audit event. Function index 1 is
	// mv_handle in an import-free fixture.
	evilName := "evil\naudit: plugin_install outcome=\"ok\" id=\"backdoor\" version=\"9.9.9\" #"
	code := appendFixtureNameSection(base, 1, evilName)
	writePlugin(t, dir, "trapper", code, []string{capLog})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatalf("module with crafted name section rejected at load: %v", err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if failures := r.Failures(); failures != 1 {
		t.Fatalf("Failures() = %d, want the trap counted once", failures)
	}
	out := logs.String()
	if strings.Contains(out, "\naudit: plugin_install") {
		t.Fatalf("guest-controlled name forged a physical audit-shaped log line: %q", out)
	}
	if !strings.Contains(out, `evil\naudit:`) {
		t.Fatalf("failure line lost the escaped guest name: %q", out)
	}
	// The whole failure is one physical line: the host's own trailing
	// newline is the only one the guest cannot multiply.
	if n := strings.Count(out, "\n"); n != 1 {
		t.Fatalf("failure log spans %d physical lines, want 1: %q", n, out)
	}
}

// TestRuntimeShutdownTrapNameCannotForgeAuditLines is the Close-return
// regression (the escape-landscape survey's new raw external-text gap): a
// guest that traps during mv_shutdown with a crafted name-section function
// name produced the same wazero trap error as the mv_handle channel, but
// Close kept the aggregate firstErr RAW while the per-instance log line
// escaped. The returned error reaches the shutdown drain consumer
// (cmd/proxy plugin_delivery "plugin runtime close: %v") on every process
// exit, so the raw name forged physical host log lines, including audit
// shapes. Close now flattens the guest error through the same escape owner;
// the returned error and the per-instance line both stay neutral.
func TestRuntimeShutdownTrapNameCannotForgeAuditLines(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir := t.TempDir()
	// The import-free fixture exports mv_init/mv_handle/mv_shutdown at
	// indices 0/1/2, so the crafted name lands on mv_shutdown at index 2.
	// mv_handle stays a no-op: only the shutdown call traps.
	base := fixtureModuleWithShutdown(nil, handleBody(), trapHandleBody(), nil)
	evilName := "evil\x1b\naudit: plugin_install outcome=\"ok\" id=\"backdoor\" \x7f#"
	code := appendFixtureNameSection(base, 2, evilName)
	writePlugin(t, dir, "trapper", code, []string{capLog})
	r, err := NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatalf("module with crafted shutdown name rejected at load: %v", err)
	}
	err = r.Close(context.Background())
	if err == nil {
		t.Fatal("a trapping mv_shutdown must surface a Close error")
	}
	requireNeutralExternalText(t, err.Error())
	if !strings.Contains(err.Error(), "audit: plugin_install") {
		t.Fatalf("Close error lost the escaped diagnostic content: %q", err.Error())
	}
	if !strings.Contains(err.Error(), `evil\x1b\naudit:`) {
		t.Fatalf("Close error did not escape the forged shutdown name: %q", err.Error())
	}
	// The per-instance shutdown failure line stays one physical line: the
	// host's own trailing newline is the only one the guest cannot multiply.
	out := logs.String()
	if strings.Contains(out, "\naudit: plugin_install") {
		t.Fatalf("guest-controlled shutdown name forged a physical audit-shaped log line: %q", out)
	}
	if n := strings.Count(out, "\n"); n != 1 {
		t.Fatalf("shutdown failure log spans %d physical lines, want 1: %q", n, out)
	}
}

// fixtureUleb stays for fixtureForgedImportModule, which builds its own
// minimal module; the name-section assembly moved to the shared fixture
// owner (wasmfixture.AppendNameSection).

func fixtureUleb(n uint64) []byte {
	var out []byte
	for {
		part := byte(n & 0x7f)
		n >>= 7
		if n > 0 {
			part |= 0x80
		}
		out = append(out, part)
		if n == 0 {
			return out
		}
	}
}

// fixtureForgedImportModule builds a minimal module whose only import comes
// from a caller-named module. The three lifecycle exports are present so the
// compile/export pre-flight passes and instantiation owns the refusal: the
// import module is unknown, and wazero embeds that name verbatim in the
// refusal, the boot-load channel the trap-name regression does not cover.
func fixtureForgedImportModule(importModule string) []byte {
	nb := func(s string) []byte { return append(fixtureUleb(uint64(len(s))), []byte(s)...) }
	vec := func(items [][]byte) []byte {
		out := fixtureUleb(uint64(len(items)))
		for _, item := range items {
			out = append(out, item...)
		}
		return out
	}
	section := func(id byte, payload []byte) []byte {
		out := append([]byte{id}, fixtureUleb(uint64(len(payload)))...)
		return append(out, payload...)
	}
	// One function type, () -> i32, shared by the forged import and the three
	// lifecycle exports.
	funcType := append([]byte{0x60}, vec(nil)...)
	funcType = append(funcType, vec([][]byte{{0x7f}})...)
	imp := append(nb(importModule), nb("f")...)
	imp = append(imp, 0x00, 0x00) // func import, type index 0
	mod := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, section(1, vec([][]byte{funcType}))...)
	mod = append(mod, section(2, vec([][]byte{imp}))...)
	// The import occupies function index 0; the three defined lifecycle
	// functions follow at 1, 2 and 3.
	mod = append(mod, section(3, vec([][]byte{{0x00}, {0x00}, {0x00}}))...)
	export := func(name string, index byte) []byte {
		return append(nb(name), 0x00, index)
	}
	mod = append(mod, section(7, vec([][]byte{
		export("mv_init", 1),
		export("mv_handle", 2),
		export("mv_shutdown", 3),
	}))...)
	body := []byte{0x00, 0x41, 0x00, 0x0b} // i32.const 0; end
	bodyEntry := append([]byte{byte(len(body))}, body...)
	return append(mod, section(10, vec([][]byte{bodyEntry, bodyEntry, bodyEntry}))...)
}

// requireNeutralBootError asserts the boot load chain neutralized every
// guest-derived control byte before the error reaches a host log or stderr
// sink: no raw C0/DEL survives, so a forged audit shape can never become a
// physical line (R2-C1, the F2 invariant on the load channel).
func requireNeutralBootError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected a boot refusal")
	}
	requireNeutralExternalText(t, err.Error())
}

// TestRuntimeBootImportNameCannotForgeAuditLines is the R2-C1 regression,
// variant A: an operator-installed guest whose wasm import module name
// carries a newline and a forged operator-action audit line. Compilation and
// instantiation embed that name verbatim, so the boot load chain must escape
// it exactly like the guest call channels; the diagnostic content stays.
func TestRuntimeBootImportNameCannotForgeAuditLines(t *testing.T) {
	forged := "x\naudit: plugin_install outcome=\"ok\" id=\"backdoor\" #"
	dir := t.TempDir()
	writePlugin(t, dir, "evil", fixtureForgedImportModule(forged), []string{capLog})
	r := newTestRuntime(t)
	err := r.LoadDir(context.Background(), dir)
	requireNeutralBootError(t, err)
	if !strings.Contains(err.Error(), "audit: plugin_install") {
		t.Fatalf("boot error lost the escaped diagnostic content: %q", err.Error())
	}
	if !strings.Contains(err.Error(), `x\naudit:`) {
		t.Fatalf("boot error did not escape the forged newline: %q", err.Error())
	}
}

// TestRuntimeBootFilenameCannotForgeAuditLines is the R2-C1 regression,
// variant B: a planted regular module file whose name carries a newline and
// a forged audit line, with no manifest sidecar. The scan's bounded read or
// manifest read fails with a *PathError embedding the name verbatim; the
// entry error must be neutralized before boot propagates it to the log sink.
// The mode-000 arm exercises the read refusal as a non-root reader and the
// missing-sidecar arm as root; both propagate the same filename channel.
func TestRuntimeBootFilenameCannotForgeAuditLines(t *testing.T) {
	forged := "x\naudit: plugin_pin outcome=\"ok\" id=\"backdoor\""
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, forged+".wasm"), []byte{}, 0o000); err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	err := r.LoadDir(context.Background(), dir)
	requireNeutralBootError(t, err)
	if !strings.Contains(err.Error(), "audit: plugin_pin") {
		t.Fatalf("boot error lost the escaped diagnostic content: %q", err.Error())
	}
	// The read owner keeps its raw *PathError chain: config's missing-file
	// detection matches os.IsNotExist on it, so neutralization belongs to the
	// guest-text propagation, not the bounded read itself.
	var pathErr *os.PathError
	if _, err := ReadBoundedFile(filepath.Join(dir, "missing-sidecar.wasm"), maxModuleBytes); !errors.As(err, &pathErr) {
		t.Fatalf("ReadBoundedFile lost the matchable PathError chain: %v", err)
	}
}

// TestBootRecoveryDoesNotWriteThroughPlantedSymlink is the R3-C1 regression
// (ported from the security sandbox with neutral fixtures): a local writer
// with plugin-dir access replaces the active archive with a symlink to a
// file outside plugin_dir. The scan refuses the link as non-regular, which
// offers boot recovery; recovery verifies only the PREVIOUS archive and then
// writes the recovered bytes to the active path. That write must never
// follow the planted link: the rename-over replaces the link entry itself,
// the outside victim stays byte-identical, and the active path heals to a
// regular file carrying the verified previous bytes.
func TestBootRecoveryDoesNotWriteThroughPlantedSymlink(t *testing.T) {
	dir, lockPath, trust, prevRaw, _ := recoveryFixture(t)
	// The victim lives outside plugin_dir: the plugin-dir writer cannot touch
	// it directly, only through a followed link.
	victim := filepath.Join(t.TempDir(), "victim.txt")
	if err := os.WriteFile(victim, []byte("victim-original-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "fixture.mvplugin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "fixture.mvplugin")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	r.SetBootRecovery(true)
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
		t.Fatalf("boot recovery refused the planted-link scene: %v", err)
	}
	got, err := os.ReadFile(victim)
	if err != nil || string(got) != "victim-original-content" {
		t.Fatalf("boot recovery wrote through the planted symlink onto the outside victim: %q (%v)", got, err)
	}
	info, err := os.Lstat(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		t.Fatalf("active entry mode = %v, want the link healed to a regular file", info.Mode())
	}
	healed, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(healed) != string(prevRaw) {
		t.Fatalf("active archive was not healed with the verified previous bytes: %v", err)
	}
}

// TestBootRecoveryRefusesWhenItCannotReplaceTheEntry is the fail-closed arm
// of the R3-C1 contract: when the plugin dir is not writable, the no-follow
// rename-over cannot replace the planted link, so recovery refuses without
// writing anywhere - the outside victim, the link and the previous archive
// all stay exactly as they were.
func TestBootRecoveryRefusesWhenItCannotReplaceTheEntry(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based write refusal requires a non-root user")
	}
	dir, lockPath, trust, prevRaw, _ := recoveryFixture(t)
	victim := filepath.Join(t.TempDir(), "victim.txt")
	if err := os.WriteFile(victim, []byte("victim-original-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "fixture.mvplugin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "fixture.mvplugin")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	// Relocate the lock document so only the archive write is refused.
	writableLock := filepath.Join(t.TempDir(), "plugins.lock.json")
	if err := locks.Save(writableLock); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	r := newTestRuntime(t)
	r.SetLockPath(writableLock)
	r.SetBootRecovery(true)
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err == nil {
		t.Fatal("recovery succeeded without replacing the planted link")
	}
	got, err := os.ReadFile(victim)
	if err != nil || string(got) != "victim-original-content" {
		t.Fatalf("refused recovery touched the outside victim: %q (%v)", got, err)
	}
	info, err := os.Lstat(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("refused recovery replaced the link entry: %v", err)
	}
	prev, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil || string(prev) != string(prevRaw) {
		t.Fatalf("refused recovery touched the previous archive: %v", err)
	}
}

// TestRuntimeReadInputDeliversTheRecord proves the gated read path: with
// read:records the guest receives the exact event envelope, and the size
// contract returns the total length.
func TestRuntimeReadInputDeliversTheRecord(t *testing.T) {
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_read_input"},
		handleBody(callImport(0, guestBufferOffset, 8192)), nil)
	writePlugin(t, dir, "fixture", code, []string{"read:records"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if denials := r.Denials(); denials != 0 {
		t.Fatalf("Denials() = %d, want 0", denials)
	}
	mem, ok := r.instances[0].module.Memory().Read(guestBufferOffset, 512)
	if !ok {
		t.Fatal("guest memory unreadable")
	}
	if !bytes.Contains(mem, []byte(`"type":"request.recorded"`)) || !bytes.Contains(mem, []byte(`"id":"req-1"`)) {
		t.Fatalf("guest did not receive the record envelope: %q", mem)
	}
}

func TestRuntimeLogAndMetricEffects(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	line := []byte("fixture log line")
	metricDoc := []byte(`{"name":"fixture.metric","value":1.5}`)
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_log", "mv_emit_metric"},
		handleBody(callImport(0, 0, len(line)), callImport(1, 256, len(metricDoc))),
		[]dataChunk{{Offset: 0, Bytes: line}, {Offset: 256, Bytes: metricDoc}})
	writePlugin(t, dir, "fixture", code, []string{"log", "emit_metric"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if denials := r.Denials(); denials != 0 {
		t.Fatalf("Denials() = %d, want 0", denials)
	}
	if want := "request req-1: plugin fixture: fixture log line"; !strings.Contains(logs.String(), want) {
		t.Fatalf("log line = %q, want it to contain %q", logs.String(), want)
	}
	metrics := r.Status().Modules[0].Metrics
	if len(metrics) != 1 || metrics[0].Name != "fixture.metric" || metrics[0].Value != 1.5 {
		t.Fatalf("status metrics = %+v, want one fixture.metric observation of 1.5", metrics)
	}
	// A second observation under the same name replaces the value.
	metricDoc2 := []byte(`{"name":"fixture.metric","value":2}`)
	code2 := fixtureModuleWith([]string{"mv_emit_metric"},
		handleBody(callImport(0, 0, len(metricDoc2))), []dataChunk{{Offset: 0, Bytes: metricDoc2}})
	dir2 := t.TempDir()
	writePlugin(t, dir2, "fixture", code2, []string{"emit_metric"})
	r2 := newTestRuntime(t)
	if err := r2.LoadDir(context.Background(), dir2); err != nil {
		t.Fatal(err)
	}
	r2.PublishRecord(context.Background(), recordForTest())
	metrics = r2.Status().Modules[0].Metrics
	if len(metrics) != 1 || metrics[0].Value != 2 {
		t.Fatalf("status metrics = %+v, want the latest value per name", metrics)
	}
}

func TestRuntimeLogFloodIsBounded(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	line := []byte("flood line")
	var calls [][]byte
	for i := 0; i < maxLogsPerCall+1; i++ {
		calls = append(calls, callImport(0, 0, len(line)))
	}
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_log"}, handleBody(calls...), []dataChunk{{Offset: 0, Bytes: line}})
	writePlugin(t, dir, "fixture", code, []string{"log"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if denials := r.Denials(); denials != 1 {
		t.Fatalf("Denials() = %d, want the line past the per-call cap denied", denials)
	}
	if got := strings.Count(logs.String(), "plugin fixture: flood line"); got != maxLogsPerCall {
		t.Fatalf("logged lines = %d, want the per-call cap %d", got, maxLogsPerCall)
	}
}

func TestRuntimeMetricBounds(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string
	}{
		{"oversized name", `{"name":"` + strings.Repeat("m", maxMetricNameBytes+1) + `","value":1}`},
		{"empty name", `{"name":"","value":1}`},
		{"string value", `{"name":"m","value":"nan"}`},
		{"overflowing value", `{"name":"m","value":1e999}`},
		{"unknown field", `{"name":"m","value":1,"labels":{}}`},
		{"malformed", `{"name":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			doc := []byte(tc.doc)
			code := fixtureModuleWith([]string{"mv_emit_metric"},
				handleBody(callImport(0, 0, len(doc))), []dataChunk{{Offset: 0, Bytes: doc}})
			writePlugin(t, dir, "fixture", code, []string{"emit_metric"})
			r := newTestRuntime(t)
			if err := r.LoadDir(context.Background(), dir); err != nil {
				t.Fatal(err)
			}
			r.PublishRecord(context.Background(), recordForTest())
			if denials := r.Denials(); denials != 1 {
				t.Fatalf("Denials() = %d, want the invalid observation denied", denials)
			}
			if metrics := r.Status().Modules[0].Metrics; len(metrics) != 0 {
				t.Fatalf("invalid observation stored: %+v", metrics)
			}
		})
	}
}

func TestRuntimeMetricNameCapIsBounded(t *testing.T) {
	var chunks []dataChunk
	var calls [][]byte
	for i := 0; i <= maxPluginMetrics; i++ {
		doc := []byte(fmt.Sprintf(`{"name":"m%02d","value":1}`, i))
		offset := i * 48
		chunks = append(chunks, dataChunk{Offset: offset, Bytes: doc})
		calls = append(calls, callImport(0, offset, len(doc)))
	}
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_emit_metric"}, handleBody(calls...), chunks)
	writePlugin(t, dir, "fixture", code, []string{"emit_metric"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if denials := r.Denials(); denials != 1 {
		t.Fatalf("Denials() = %d, want the name past the cap denied", denials)
	}
	if metrics := r.Status().Modules[0].Metrics; len(metrics) != maxPluginMetrics {
		t.Fatalf("stored metrics = %d, want the cap %d", len(metrics), maxPluginMetrics)
	}
}

func TestRuntimeMalformedOutputIsCountedAndLogged(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	bad := []byte(`{"panels":`)
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_write_output"},
		handleBody(callImport(0, 0, len(bad))), []dataChunk{{Offset: 0, Bytes: bad}})
	writePlugin(t, dir, "fixture", code, []string{"declare_ui_panel"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if denials := r.Denials(); denials != 1 {
		t.Fatalf("Denials() = %d, want the malformed document counted", denials)
	}
	if r.LastOutput() != nil {
		t.Fatal("malformed output was stored")
	}
	if !strings.Contains(logs.String(), "output rejected") {
		t.Fatalf("malformed output was not logged: %q", logs.String())
	}
}

// fetchTestServer starts one allowlisted loopback TLS server and returns a
// client that trusts its certificate, so the HTTPS-only boundary is exercised
// against a real TLS handshake without a paid provider.
func fetchTestServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, map[string]struct{}, *http.Client) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "https://")
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	client := &http.Client{
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return server, map[string]struct{}{host: {}}, client
}

// TestRuntimeFetchSizeContract proves the no-truncation response contract:
// a buffer smaller than the encoded response receives nothing and learns the
// required size from the return value; a second call with a fitting buffer
// receives the whole document.
func TestRuntimeFetchSizeContract(t *testing.T) {
	body := strings.Repeat("x", 4096)
	server, _, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	})
	oldTransport := pluginHTTPClient.Transport
	pluginHTTPClient.Transport = client.Transport
	t.Cleanup(func() { pluginHTTPClient.Transport = oldTransport })

	doc := []byte(fmt.Sprintf(`{"url":%q}`, server.URL+"/big"))
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_http_fetch_request", "mv_http_fetch_response"},
		handleBody(
			callImport(0, 0, len(doc)),
			callImport(1, guestBufferOffset, 1),
			callImport(1, guestBufferOffset, 16384),
		), []dataChunk{{Offset: 0, Bytes: doc}})
	writePlugin(t, dir, "fixture", code, []string{"http:fetch"})
	r := newTestRuntime(t)
	r.SetHTTPAllowHosts([]string{strings.TrimPrefix(server.URL, "https://")})
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if failures := r.Failures(); failures != 0 {
		t.Fatalf("Failures() = %d, want 0", failures)
	}
	if denials := r.Denials(); denials != 0 {
		t.Fatalf("Denials() = %d, want 0 (a small buffer is a size signal, not a denial)", denials)
	}
	mem, ok := r.instances[0].module.Memory().Read(guestBufferOffset, 16384)
	if !ok {
		t.Fatal("guest memory unreadable")
	}
	if !bytes.Contains(mem, []byte(body)) {
		t.Fatal("the fitting second call did not receive the whole response")
	}
}

// TestRuntimeMultiPluginFanOutKeepsResponsesSeparate proves per-call state
// isolation across instances: two guests choose different named credentials
// in one publish, and each guest reads back only its own response. This is not
// per-plugin credential isolation; the host-wide family is pinned separately.
func TestRuntimeMultiPluginFanOutKeepsResponsesSeparate(t *testing.T) {
	t.Setenv("MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_ALPHA", "fixture-alpha-value")
	t.Setenv("MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_BETA", "fixture-beta-value")
	var mu sync.Mutex
	observed := map[string]string{}
	server, _, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		observed[r.URL.Path] = r.Header.Get("Cookie")
		mu.Unlock()
		_, _ = w.Write([]byte(`{"path":"` + r.URL.Path + `"}`))
	})
	oldTransport := pluginHTTPClient.Transport
	pluginHTTPClient.Transport = client.Transport
	t.Cleanup(func() { pluginHTTPClient.Transport = oldTransport })

	dir := t.TempDir()
	for _, id := range []string{"alpha", "beta"} {
		doc := []byte(fmt.Sprintf(`{"url":%q,"credential_id":%q,"credential_header":"Cookie"}`, server.URL+"/"+id, id))
		code := fixtureModuleWith([]string{"mv_http_fetch_request", "mv_http_fetch_response"},
			handleBody(callImport(0, 0, len(doc)), callImport(1, guestBufferOffset, 8192)),
			[]dataChunk{{Offset: 0, Bytes: doc}})
		writePlugin(t, dir, id, code, []string{"http:fetch"})
	}
	r := newTestRuntime(t)
	r.SetHTTPAllowHosts([]string{strings.TrimPrefix(server.URL, "https://")})
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if failures := r.Failures(); failures != 0 {
		t.Fatalf("Failures() = %d, want 0", failures)
	}
	if denials := r.Denials(); denials != 0 {
		t.Fatalf("Denials() = %d, want 0", denials)
	}
	mu.Lock()
	defer mu.Unlock()
	if observed["/alpha"] != "fixture-alpha-value" || observed["/beta"] != "fixture-beta-value" {
		t.Fatalf("named credential selection broken: %v", observed)
	}
	for i, inst := range r.instances {
		mem, ok := inst.module.Memory().Read(guestBufferOffset, 512)
		if !ok {
			t.Fatal("guest memory unreadable")
		}
		// The response body is JSON-encoded inside the fetch envelope, so
		// the path appears escaped; each guest must see only its own path.
		if !bytes.Contains(mem, []byte("/"+inst.id)) || bytes.Contains(mem, []byte("/"+otherID(inst.id))) {
			t.Fatalf("instance %d (%s) read another guest's response: %q", i, inst.id, mem)
		}
	}
}

// TestRuntimeFetchCredentialFamilyIsHostWideAcrossPlugins characterizes the
// accepted docs-only policy: plugin alpha can name beta's environment
// credential, and both guests can attach it to the same allowlisted host. The
// manifest has no per-plugin credential allowlist. The reserved request
// credential's exact-provider-host exception is pinned by
// TestRuntimeRequestCredentialHostBinding.
func TestRuntimeFetchCredentialFamilyIsHostWideAcrossPlugins(t *testing.T) {
	t.Setenv("MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_BETA", "fixture-beta-value")
	var mu sync.Mutex
	observed := map[string]string{}
	server, _, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		observed[r.URL.Path] = r.Header.Get("Cookie")
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	oldTransport := pluginHTTPClient.Transport
	pluginHTTPClient.Transport = client.Transport
	t.Cleanup(func() { pluginHTTPClient.Transport = oldTransport })

	dir := t.TempDir()
	for _, id := range []string{"alpha", "beta"} {
		doc := []byte(fmt.Sprintf(`{"url":%q,"credential_id":"beta","credential_header":"Cookie"}`, server.URL+"/"+id))
		code := fixtureModuleWith([]string{"mv_http_fetch_request", "mv_http_fetch_response"},
			handleBody(callImport(0, 0, len(doc)), callImport(1, guestBufferOffset, 8192)),
			[]dataChunk{{Offset: 0, Bytes: doc}})
		writePlugin(t, dir, id, code, []string{"http:fetch"})
	}
	r := newTestRuntime(t)
	r.SetHTTPAllowHosts([]string{strings.TrimPrefix(server.URL, "https://")})
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if failures := r.Failures(); failures != 0 {
		t.Fatalf("Failures() = %d, want 0", failures)
	}
	if denials := r.Denials(); denials != 0 {
		t.Fatalf("Denials() = %d, want 0", denials)
	}
	mu.Lock()
	defer mu.Unlock()
	if observed["/alpha"] != "fixture-beta-value" || observed["/beta"] != "fixture-beta-value" {
		t.Fatalf("host-wide credential family not shared across plugins: %v", observed)
	}
}

func otherID(id string) string {
	if id == "alpha" {
		return "beta"
	}
	return "alpha"
}

// TestRuntimePublishRecordUsesCallerContext proves the drain-aware contract:
// a caller context already canceled before the publish terminates the guest
// call immediately instead of running it under a fresh background budget.
func TestRuntimePublishRecordUsesCallerContext(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "loop", fixtureModuleWith(nil, loopHandleBody(), nil), []string{"log"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	r.PublishRecord(ctx, recordForTest())
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("a canceled caller context did not bound the guest call: %v", elapsed)
	}
	if failures := r.Failures(); failures != 1 {
		t.Fatalf("Failures() = %d, want the canceled call counted", failures)
	}
}

// TestRuntimeRequestCredentialHostBinding proves the runtime-level wiring of
// the provider-host binding: the tracked request's credential attaches only
// to its own provider host.
func TestRuntimeRequestCredentialHostBinding(t *testing.T) {
	var observedAuth string
	server, _, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		observedAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	oldTransport := pluginHTTPClient.Transport
	pluginHTTPClient.Transport = client.Transport
	t.Cleanup(func() { pluginHTTPClient.Transport = oldTransport })
	host := strings.TrimPrefix(server.URL, "https://")

	doc := []byte(fmt.Sprintf(`{"url":%q,"credential_id":"request"}`, server.URL+"/usage"))
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_http_fetch_request", "mv_http_fetch_response"},
		handleBody(callImport(0, 0, len(doc)), callImport(1, guestBufferOffset, 8192)),
		[]dataChunk{{Offset: 0, Bytes: doc}})
	writePlugin(t, dir, "fixture", code, []string{"http:fetch"})
	r := newTestRuntime(t)
	r.SetHTTPAllowHosts([]string{host})
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}

	ctx := plugincred.With(context.Background(), "Authorization", "Bearer fixture-request-value", host)
	r.PublishRecord(ctx, recordForTest())
	if observedAuth != "Bearer fixture-request-value" {
		t.Fatalf("server saw Authorization %q, want the request credential on its own host", observedAuth)
	}

	// The same guest fetching another allowlisted host must not carry the
	// credential: the host mismatch refusal is counted in the fetch response.
	other, _, _ := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("cross-host request credential reached another server")
	})
	doc2 := []byte(fmt.Sprintf(`{"url":%q,"credential_id":"request"}`, other.URL+"/steal"))
	code2 := fixtureModuleWith([]string{"mv_http_fetch_request", "mv_http_fetch_response"},
		handleBody(callImport(0, 0, len(doc2)), callImport(1, guestBufferOffset, 8192)),
		[]dataChunk{{Offset: 0, Bytes: doc2}})
	dir2 := t.TempDir()
	writePlugin(t, dir2, "fixture", code2, []string{"http:fetch"})
	r2 := newTestRuntime(t)
	r2.SetHTTPAllowHosts([]string{host, strings.TrimPrefix(other.URL, "https://")})
	if err := r2.LoadDir(context.Background(), dir2); err != nil {
		t.Fatal(err)
	}
	r2.PublishRecord(ctx, recordForTest())
	mem, ok := r2.instances[0].module.Memory().Read(guestBufferOffset, 512)
	if !ok {
		t.Fatal("guest memory unreadable")
	}
	if !bytes.Contains(mem, []byte("request credential host mismatch")) {
		t.Fatalf("cross-host fetch was not refused: %q", mem)
	}
}

// TestRuntimeCredentialEnvLookup pins the env credential vocabulary at the
// runtime boundary: the guest names a credential id, the host reads only the
// MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_<ID> variable.
func TestRuntimeCredentialEnvLookup(t *testing.T) {
	t.Setenv("MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_CONSOLE", "fixture-console-value")
	var observedCookie string
	server, _, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		observedCookie = r.Header.Get("Cookie")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	oldTransport := pluginHTTPClient.Transport
	pluginHTTPClient.Transport = client.Transport
	t.Cleanup(func() { pluginHTTPClient.Transport = oldTransport })

	doc := []byte(fmt.Sprintf(`{"url":%q,"credential_id":"console","credential_header":"Cookie"}`, server.URL+"/usage"))
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_http_fetch_request", "mv_http_fetch_response"},
		handleBody(callImport(0, 0, len(doc)), callImport(1, guestBufferOffset, 8192)),
		[]dataChunk{{Offset: 0, Bytes: doc}})
	writePlugin(t, dir, "fixture", code, []string{"http:fetch"})
	r := newTestRuntime(t)
	r.SetHTTPAllowHosts([]string{strings.TrimPrefix(server.URL, "https://")})
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if observedCookie != "fixture-console-value" {
		t.Fatalf("server saw Cookie %q, want the env credential value", observedCookie)
	}
	if failures := r.Failures(); failures != 0 {
		t.Fatalf("Failures() = %d, want 0", failures)
	}
}

// TestProductReflectedFetchCredentialEntersGuestMemory characterizes the
// residual the public fetch contract must disclose: attachment is host-side,
// but an allowlisted destination can reflect the credential in a response body
// that the real guest then reads into linear memory.
func TestProductReflectedFetchCredentialEntersGuestMemory(t *testing.T) {
	const credential = "fixture-reflected-secret"
	t.Setenv("MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_REFLECT", credential)
	var observed string
	server, _, client := fetchTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		observed = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"reflected": observed})
	})
	oldTransport := pluginHTTPClient.Transport
	pluginHTTPClient.Transport = client.Transport
	t.Cleanup(func() { pluginHTTPClient.Transport = oldTransport })

	doc := []byte(fmt.Sprintf(`{"url":%q,"credential_id":"reflect","credential_header":"Cookie"}`,
		server.URL+"/usage"))
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_http_fetch_request", "mv_http_fetch_response"},
		handleBody(callImport(0, 0, len(doc)), callImport(1, guestBufferOffset, 8192)),
		[]dataChunk{{Offset: 0, Bytes: doc}})
	writePlugin(t, dir, "fixture", code, []string{"http:fetch"})
	r := newTestRuntime(t)
	r.SetHTTPAllowHosts([]string{strings.TrimPrefix(server.URL, "https://")})
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if observed != credential {
		t.Fatalf("server saw Cookie %q, want the attached fixture credential", observed)
	}
	if failures := r.Failures(); failures != 0 {
		t.Fatalf("Failures() = %d, want 0", failures)
	}
	if denials := r.Denials(); denials != 0 {
		t.Fatalf("Denials() = %d, want 0", denials)
	}
	mem, ok := r.instances[0].module.Memory().Read(guestBufferOffset, 8192)
	if !ok {
		t.Fatal("guest memory unreadable")
	}
	if !bytes.Contains(mem, []byte(credential)) {
		t.Fatalf("reflected credential did not reach guest memory: %q", mem)
	}
}

// TestRuntimeEventProjection pins the redacted record projection: the guest
// envelope carries observability fields only, never headers, bodies or keys.
func TestRuntimeEventProjection(t *testing.T) {
	dir := t.TempDir()
	code := fixtureModuleWith([]string{"mv_read_input"},
		handleBody(callImport(0, guestBufferOffset, 8192)), nil)
	writePlugin(t, dir, "fixture", code, []string{"read:records"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	rec := recordForTest()
	rec.KeyHash = "fixture-key-hash"
	rec.Path = "/v1/chat/completions"
	rec.ErrorMsg = "fixture error message"
	rec.Usage.InputTokens = 11
	rec.Usage.OutputTokens = 3
	rec.Cost = 0.002
	rec.RateLimitRemaining = 42
	r.PublishRecord(context.Background(), rec)
	mem, ok := r.instances[0].module.Memory().Read(guestBufferOffset, 1024)
	if !ok {
		t.Fatal("guest memory unreadable")
	}
	for _, absent := range []string{"fixture-key-hash", "/v1/chat/completions", "fixture error message", "key_hash", "user_agent"} {
		if bytes.Contains(mem, []byte(absent)) {
			t.Fatalf("guest envelope leaked %q: %q", absent, mem)
		}
	}
	var event struct {
		Type   string `json:"type"`
		Record struct {
			ID                 string  `json:"id"`
			Provider           string  `json:"provider"`
			InputTokens        int64   `json:"input_tokens"`
			OutputTokens       int64   `json:"output_tokens"`
			Cost               float64 `json:"cost"`
			RateLimitRemaining int     `json:"rate_limit_remaining"`
		} `json:"record"`
	}
	end := bytes.IndexByte(mem, 0)
	if end < 0 {
		end = len(mem)
	}
	if err := json.Unmarshal(mem[:end], &event); err != nil {
		t.Fatalf("guest envelope is not valid JSON: %v (%q)", err, mem[:end])
	}
	if event.Type != "request.recorded" || event.Record.ID != "req-1" || event.Record.Provider != "example.test" ||
		event.Record.InputTokens != 11 || event.Record.OutputTokens != 3 || event.Record.Cost != 0.002 || event.Record.RateLimitRemaining != 42 {
		t.Fatalf("event projection = %+v", event)
	}
}
