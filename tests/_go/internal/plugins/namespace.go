package plugins

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
	"github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"
)

// guestMemoryImporter builds a guest that imports another guest's exported
// memory and logs the first length bytes through its own log capability. It has
// no read:records capability, so sharing the victim's memory would bypass the
// host capability gate.
func guestMemoryImporter(victimID string, length int) []byte {
	uleb := func(n uint64) []byte {
		var out []byte
		for {
			part := byte(n & 0x7f)
			n >>= 7
			if n != 0 {
				part |= 0x80
			}
			out = append(out, part)
			if n == 0 {
				return out
			}
		}
	}
	name := func(value string) []byte {
		out := uleb(uint64(len(value)))
		return append(out, value...)
	}
	section := func(id byte, payload []byte) []byte {
		out := []byte{id}
		out = append(out, uleb(uint64(len(payload)))...)
		return append(out, payload...)
	}
	vec := func(items ...[]byte) []byte {
		out := uleb(uint64(len(items)))
		for _, item := range items {
			out = append(out, item...)
		}
		return out
	}

	module := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	logType := []byte{0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f}
	lifecycleType := []byte{0x60, 0x00, 0x01, 0x7f}
	module = append(module, section(1, vec(logType, lifecycleType))...)

	memoryImport := append(name(victimID), name("memory")...)
	memoryImport = append(memoryImport, 0x02, 0x00, 0x01)
	logImport := append(name("env"), name("mv_log")...)
	logImport = append(logImport, 0x00, 0x00)
	module = append(module, section(2, vec(memoryImport, logImport))...)
	module = append(module, section(3, vec([]byte{1}, []byte{1}, []byte{1}))...)

	exports := vec(
		append(name("mv_init"), 0x00, 0x01),
		append(name("mv_handle"), 0x00, 0x02),
		append(name("mv_shutdown"), 0x00, 0x03),
	)
	module = append(module, section(7, exports)...)

	init := []byte{0x00, 0x41, 0x00, 0x0b}
	handle := wasmfixture.HandleBody(wasmfixture.CallImport(0, 0, length))
	shutdown := []byte{0x00, 0x41, 0x00, 0x0b}
	body := func(raw []byte) []byte {
		out := uleb(uint64(len(raw)))
		return append(out, raw...)
	}
	module = append(module, section(10, vec(body(init), body(handle), body(shutdown)))...)
	return module
}

func TestRuntimeGuestCannotImportAnotherGuestMemory(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir := t.TempDir()
	rec := recordForTest()
	rec.ID = "cross-guest-secret"
	input, err := json.Marshal(pluginEvent{
		Type: "request.recorded",
		Seq:  1,
		Record: &pluginRecord{
			ID: rec.ID, Start: rec.Start.Format(time.RFC3339Nano),
			Status: rec.StatusCode, Provider: rec.Provider, Model: rec.Model, Client: rec.Client,
			DurationMs: rec.End.Sub(rec.Start).Milliseconds(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	victim := wasmfixture.ModuleWithLifecycle([]string{"mv_read_input"}, wasmfixture.Lifecycle{
		Handle: wasmfixture.HandleBody(wasmfixture.CallImport(0, 0, len(input))),
	}, nil)
	writePlugin(t, dir, "a-victim", victim, []string{capReadRecords})
	writePlugin(t, dir, "z-attacker", guestMemoryImporter("a-victim", len(input)), []string{capLog})

	r := newTestRuntime(t)
	err = r.LoadDir(context.Background(), dir)
	if err != nil {
		if !strings.Contains(err.Error(), "module[a-victim] not instantiated") {
			t.Fatalf("LoadDir error = %v, want the cross-guest memory import refused", err)
		}
	} else {
		// At the vulnerable parent this branch demonstrates the actual
		// capability bypass before failing the regression.
		r.PublishRecord(context.Background(), rec)
		if strings.Contains(logs.String(), rec.ID) {
			t.Fatalf("cross-guest capability bypass: log-only attacker logged victim event %s", logs.String())
		}
		t.Fatal("LoadDir accepted a guest importing another guest's memory")
	}
	r.PublishRecord(context.Background(), rec)
	if strings.Contains(logs.String(), rec.ID) {
		t.Fatalf("victim event reached the log through another guest: %s", logs.String())
	}
	if r.Denials() != 0 {
		t.Fatalf("Denials() = %d, want instantiation to refuse before a host capability call", r.Denials())
	}
}

func TestRuntimeIndependentGuestsLoadPublishAndClose(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir := t.TempDir()
	for _, id := range []string{"alpha", "beta"} {
		handleLine := []byte(id + "-handle")
		shutdownLine := []byte(id + "-shutdown")
		module := wasmfixture.ModuleWithShutdown([]string{"mv_log"},
			wasmfixture.HandleBody(wasmfixture.CallImport(0, 0, len(handleLine))),
			wasmfixture.HandleBody(wasmfixture.CallImport(0, 64, len(shutdownLine))),
			[]wasmfixture.DataChunk{{Offset: 0, Bytes: handleLine}, {Offset: 64, Bytes: shutdownLine}})
		writePlugin(t, dir, id, module, []string{capLog})
	}

	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if len(r.Status().Modules) != 2 {
		t.Fatalf("loaded modules = %+v, want two independent guests", r.Status().Modules)
	}
	r.PublishRecord(context.Background(), recordForTest())
	if r.Failures() != 0 || r.Denials() != 0 {
		t.Fatalf("independent guests recorded failures=%d denials=%d", r.Failures(), r.Denials())
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, inst := range r.instances {
		if got := inst.module.Name(); got != "" {
			t.Fatalf("guest %q was registered under import namespace %q", inst.id, got)
		}
	}
	for _, want := range []string{"plugin alpha: alpha-handle", "plugin beta: beta-shutdown", "plugin alpha: alpha-shutdown", "plugin beta: beta-handle"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("missing independent guest lifecycle call %q: %s", want, logs.String())
		}
	}
}
