package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
	"github.com/LLM-4-People/millivolt/internal/metrics"
	"github.com/LLM-4-People/millivolt/internal/plugincred"
	"github.com/LLM-4-People/millivolt/internal/plugins"
	"github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"
	"github.com/LLM-4-People/millivolt/internal/proxy"
)

// newDeliveryTestRuntime builds a real runtime with an empty plugin dir: the
// delivery mechanics are tested with an injected fan-out boundary, and the
// runtime's Close still runs through the real shutdown path. The delivery
// owns the Close (no separate cleanup close).
func newDeliveryTestRuntime(t *testing.T) *plugins.Runtime {
	t.Helper()
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.LoadDir(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	return runtime
}

func deliveryRecord() *metrics.Record {
	now := time.Now()
	return &metrics.Record{
		ID:         "req-delivery",
		Provider:   "example.test",
		Model:      "model-a",
		StatusCode: 200,
		Start:      now,
		End:        now.Add(time.Millisecond),
	}
}

// TestPluginDeliveryPublishNeverBlocks is the R1-4 regression: the enqueue
// returns immediately even while the fan-out is blocked in a guest call. The
// PR wired runtime.PublishRecord synchronously into the finalize defer, so a
// slow guest held the request path (failing-first evidence captured with a
// synchronous publish).
func TestPluginDeliveryPublishNeverBlocks(t *testing.T) {
	d := newPluginDelivery(newDeliveryTestRuntime(t))
	t.Cleanup(d.shutdown)
	started := make(chan struct{}, 1)
	d.fanOut = func(ctx context.Context, rec *metrics.Record) {
		select {
		case started <- struct{}{}:
		default:
		}
		// A guest call bound to the call context: it terminates when the
		// drain context cancels, exactly like WithCloseOnContextDone.
		<-ctx.Done()
	}

	done := make(chan struct{})
	go func() {
		for i := 0; i < 10; i++ {
			d.publish(context.Background(), deliveryRecord())
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("publish did not return promptly: a synchronous fan-out holds the request path")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the dispatcher never picked up the event")
	}
	// The nine events behind the blocked dispatch stay queued; shutdown
	// accounts them as drops.
	d.shutdown()
	if drops := d.dropped(); drops < 9 {
		t.Fatalf("queued events not accounted on shutdown: drops = %d, want >= 9", drops)
	}
}

// blockingLogWriter blocks every Write until released, so a test can prove a
// code path never logs synchronously on the caller. release is closed once.
type blockingLogWriter struct {
	release chan struct{}
	once    sync.Once
}

func (w *blockingLogWriter) Write(p []byte) (int, error) {
	<-w.release
	return len(p), nil
}

func (w *blockingLogWriter) unblock() { w.once.Do(func() { close(w.release) }) }

// TestPluginDeliveryPublishNeverBlocksOnDropLog is the M3 regression: the
// queue-full drop arm called logging.Printf synchronously on the request
// finalize, so a blocked log sink held the publish (and thus the finalize) for
// as long as the sink blocked. countDrop is now pure counting and the
// rate-limited line is emitted off the request path, so even with the log sink
// blocked the overflow publishes return promptly.
func TestPluginDeliveryPublishNeverBlocksOnDropLog(t *testing.T) {
	w := &blockingLogWriter{release: make(chan struct{})}
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(w)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(oldOut); log.SetFlags(oldFlags) })

	d := newPluginDelivery(newDeliveryTestRuntime(t))
	t.Cleanup(d.shutdown)
	// LIFO: unblock the sink BEFORE d.shutdown runs, so a shutdown sweep log
	// line never waits on the blocked writer (also on the failure path).
	t.Cleanup(w.unblock)
	started := make(chan struct{}, 1)
	d.fanOut = func(ctx context.Context, rec *metrics.Record) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
	}
	// One event occupies the dispatcher; wait for pickup so the queue count
	// below is exact, then fill the queue and overflow it into the drop arm.
	d.publish(context.Background(), deliveryRecord())
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatch never started")
	}
	const overflow = 50
	done := make(chan struct{})
	go func() {
		for i := 0; i < pluginEventQueueCap+overflow; i++ {
			d.publish(context.Background(), deliveryRecord())
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("overflow publish did not return promptly: the drop log blocks the request path")
	}
	if drops := d.dropped(); drops != overflow {
		t.Fatalf("queue-full drops = %d, want %d", drops, overflow)
	}
	// Release the sink and shut down: the deferred drop line and the sweep
	// accounting now run off the request path.
	w.unblock()
	d.shutdown()
	if drops := d.dropped(); drops != overflow+pluginEventQueueCap {
		t.Fatalf("shutdown drops = %d, want %d (overflow + queued)", drops, overflow+pluginEventQueueCap)
	}
}

// TestPluginDeliveryQueueFullDropsAccounted proves the bounded queue drops
// the newest events when full, counts every drop exactly, and logs the
// condition rate-limited OFF the request path: no drop line is emitted while
// the dispatcher is blocked in a fan-out, and the line appears once the
// dispatcher exits and shutdown sweeps (M3).
func TestPluginDeliveryQueueFullDropsAccounted(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)

	d := newPluginDelivery(newDeliveryTestRuntime(t))
	t.Cleanup(d.shutdown)
	started := make(chan struct{}, 1)
	d.fanOut = func(ctx context.Context, rec *metrics.Record) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
	}
	// One event occupies the dispatcher; wait for the pickup so the queue
	// count below is exact, then fill the queue and overflow it.
	d.publish(context.Background(), deliveryRecord())
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatch never started")
	}
	const overflow = 50
	for i := 0; i < pluginEventQueueCap+overflow; i++ {
		d.publish(context.Background(), deliveryRecord())
	}
	if drops := d.dropped(); drops != overflow {
		t.Fatalf("queue-full drops = %d, want %d", drops, overflow)
	}
	// The drop log is off the request path: nothing logged while the
	// dispatcher is blocked in the fan-out and the drops only counted.
	if strings.Contains(logs.String(), "record event queue full") {
		t.Fatalf("queue-full drop log ran on the request path: %q", logs.String())
	}
	d.shutdown()
	if drops := d.dropped(); drops != overflow+pluginEventQueueCap {
		t.Fatalf("shutdown drops = %d, want %d (overflow + queued)", drops, overflow+pluginEventQueueCap)
	}
	if !strings.Contains(logs.String(), "record event queue full") {
		t.Fatalf("queue-full condition not logged off the request path: %q", logs.String())
	}
	if !strings.Contains(logs.String(), "queued record events on shutdown") {
		t.Fatalf("shutdown drop line missing: %q", logs.String())
	}
}

// TestPluginDeliveryDropsOverCapCredential is the F1 regression: the queue
// retains a request credential only inside the carrier's value cap. An
// attacker-sized client key must not be kept for the dispatcher, while a
// value exactly at the cap still crosses the delivery boundary.
func TestPluginDeliveryDropsOverCapCredential(t *testing.T) {
	d := newPluginDelivery(newDeliveryTestRuntime(t))
	t.Cleanup(d.shutdown)
	seen := make(chan *plugincred.Credential, 2)
	d.fanOut = func(ctx context.Context, rec *metrics.Record) {
		seen <- plugincred.From(ctx)
	}

	overCap := strings.Repeat("x", plugincred.MaxValueBytes+1)
	d.publish(plugincred.With(context.Background(), "Authorization", overCap, "provider.example.test:443"), deliveryRecord())
	select {
	case cred := <-seen:
		if cred != nil {
			t.Fatalf("over-cap credential retained: %d bytes", len(cred.Value))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the dispatcher never picked up the over-cap event")
	}

	atCap := strings.Repeat("x", plugincred.MaxValueBytes)
	d.publish(plugincred.With(context.Background(), "Authorization", atCap, "provider.example.test:443"), deliveryRecord())
	select {
	case cred := <-seen:
		if cred == nil || len(cred.Value) != plugincred.MaxValueBytes {
			t.Fatal("a value at the cap must survive delivery")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the dispatcher never picked up the at-cap event")
	}
}

// TestPluginDeliveryShutdownCancelsAndCloses proves the shutdown choreography:
// the drain cancel terminates the in-flight fan-out, the dispatcher exits,
// Close completes inside the drain budget, shutdown is idempotent, and a
// late enqueue is refused and counted.
func TestPluginDeliveryShutdownCancelsAndCloses(t *testing.T) {
	d := newPluginDelivery(newDeliveryTestRuntime(t))
	started := make(chan struct{}, 1)
	var fanCtxErr error
	fanDone := make(chan struct{})
	d.fanOut = func(ctx context.Context, rec *metrics.Record) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		fanCtxErr = ctx.Err()
		close(fanDone)
	}
	d.publish(context.Background(), deliveryRecord())
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatch never started")
	}

	shutdownDone := make(chan struct{})
	go func() {
		d.shutdown()
		close(shutdownDone)
	}()
	select {
	case <-shutdownDone:
	case <-time.After(pluginCloseBudget + 2*time.Second):
		t.Fatal("shutdown did not complete inside the drain budget")
	}
	select {
	case <-fanDone:
	default:
		t.Fatal("the drain cancel did not terminate the in-flight fan-out")
	}
	if fanCtxErr == nil {
		t.Fatal("the fan-out context was not canceled by the drain")
	}
	// Idempotent: a second shutdown returns without touching the runtime.
	d.shutdown()
	// A late enqueue refuses and counts.
	before := d.dropped()
	d.publish(context.Background(), deliveryRecord())
	if d.dropped() != before+1 {
		t.Fatal("post-shutdown enqueue was not refused and counted")
	}
}

// TestPluginDeliveryFinalizeDoesNotHoldTheInflightSlot is the end-to-end
// availability regression: with a blocking guest fan-out and one in-flight
// slot, the next request is still admitted because the finalize only
// enqueues. The PR's synchronous hook held the slot for the whole guest call
// (failing-first evidence: the second request answers 503 while the fan-out
// blocks).
func TestPluginDeliveryFinalizeDoesNotHoldTheInflightSlot(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"1","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()

	d := newPluginDelivery(newDeliveryTestRuntime(t))
	t.Cleanup(d.shutdown)
	started := make(chan struct{}, 1)
	d.fanOut = func(ctx context.Context, rec *metrics.Record) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
	}

	cfg := config.Default()
	cfg.MaxInflightRequests = 1
	buf := metrics.NewBuffer(100)
	srv := proxy.New(cfg, buf)
	srv.PluginHook = d.publish
	proxySrv := httptest.NewServer(srv)
	defer proxySrv.Close()

	send := func() int {
		req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer sk-delivery-fixture")
		req.Header.Set("X-Proxy-Base-URL", upstream.URL)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	if status := send(); status != http.StatusOK {
		t.Fatalf("first request status = %d", status)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the guest fan-out never started")
	}
	// The fan-out is still blocked; the slot must already be free. Retry
	// briefly to absorb the finalize-to-release window, never the guest call.
	deadline := time.Now().Add(3 * time.Second)
	status := http.StatusServiceUnavailable
	for time.Now().Before(deadline) {
		if status = send(); status == http.StatusOK {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status != http.StatusOK {
		t.Fatalf("second request status = %d while the guest fan-out blocks: the finalize held the in-flight slot", status)
	}
}

// TestPluginDeliveryShutdownCloseLineIsNeutral is the consumer-side half of
// the Close-return regression: the shutdown drain logs runtime.Close's error
// with "plugin runtime close: %v" on every process exit. A guest trapping
// mv_shutdown with a forged name-section name must not forge physical log
// lines through this consumer. The owner escape (Runtime.Close flattens the
// guest error) makes the line neutral; this pins the consumer so a future
// raw re-wrap reddens here even while the owner stays escaped.
func TestPluginDeliveryShutdownCloseLineIsNeutral(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	code := wasmfixture.ModuleWithShutdown(nil, wasmfixture.HandleBody(), wasmfixture.TrapHandleBody(), nil)
	// mv_shutdown is function index 2 in the import-free fixture.
	code = wasmfixture.AppendNameSection(code, 2, "evil\x1b\naudit: plugin_install outcome=\"ok\" id=\"backdoor\" \x7f#")
	sum := sha256.Sum256(code)
	manifest := plugins.PluginManifest{
		ID:           "shutdown-trapper",
		Version:      "0.1.0",
		ABI:          "v1",
		MinMillivolt: "0.1.0",
		Capabilities: []string{"log"},
		Module:       plugins.PackageModuleName,
		ModuleSHA256: hex.EncodeToString(sum[:]),
		License:      "MIT",
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := plugins.WritePackage(manifestJSON, code)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writePluginArchive(t, dir, "shutdown-trapper", raw)
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.LoadDir(context.Background(), dir); err != nil {
		t.Fatalf("trapping shutdown guest rejected at load: %v", err)
	}
	d := newPluginDelivery(runtime)
	// Isolate the shutdown lines: the per-instance failure line plus the
	// aggregate Close consumer line, each one physical line. The delivery
	// owns the Close through shutdown (no separate cleanup close).
	logs.Reset()
	d.shutdown()
	out := logs.String()
	if !strings.Contains(out, "plugin runtime close:") {
		t.Fatalf("shutdown did not log the Close error: %q", out)
	}
	if strings.Contains(out, "\naudit: plugin_install") {
		t.Fatalf("guest shutdown name forged a physical audit-shaped line through the Close consumer: %q", out)
	}
	if !strings.Contains(out, `evil\x1b\naudit:`) {
		t.Fatalf("Close consumer line lost the escaped guest name: %q", out)
	}
	if n := strings.Count(out, "\n"); n != 2 {
		t.Fatalf("shutdown close log spans %d physical lines, want 2 (per-instance + consumer): %q", n, out)
	}
}
