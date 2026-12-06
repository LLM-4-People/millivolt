package plugins

import (
	"context"
	"testing"
)

// TestSlowRevisionNilReceiver: the accessor is nil-safe like every other
// Runtime read, so the disabled platform's document builder never panics.
func TestSlowRevisionNilReceiver(t *testing.T) {
	var r *Runtime
	if r.SlowRevision() != 0 {
		t.Fatalf("nil runtime SlowRevision() = %d, want 0", r.SlowRevision())
	}
}

// TestSlowRevisionBumpMatrix is the F16 revision-owner contract: the counter
// bumps ONLY on slow-content changes (module load, boot-recovery append, guest
// output publication, the Close clear) and never on the fast facts (failures,
// denials, metrics, logs) the document carries per tick. Each row measures the
// delta across one operation, so a bump added to a fast path or dropped from a
// slow path reddens its own row.
func TestSlowRevisionBumpMatrix(t *testing.T) {
	t.Run("load bumps once per module", func(t *testing.T) {
		dir := t.TempDir()
		writePlugin(t, dir, "first", fixtureModule(), []string{"declare_ui_panel"})
		writePlugin(t, dir, "second", fixtureModule(), []string{"declare_ui_panel"})
		r := newTestRuntime(t)
		before := r.SlowRevision()
		if err := r.LoadDir(context.Background(), dir); err != nil {
			t.Fatal(err)
		}
		if delta := r.SlowRevision() - before; delta != 2 {
			t.Fatalf("load delta = %d, want one bump per loaded module (2)", delta)
		}
	})

	t.Run("output publication bumps", func(t *testing.T) {
		dir := t.TempDir()
		writePlugin(t, dir, "fixture", fixtureModule(), []string{"declare_ui_panel"})
		r := newTestRuntime(t)
		if err := r.LoadDir(context.Background(), dir); err != nil {
			t.Fatal(err)
		}
		before := r.SlowRevision()
		r.PublishRecord(context.Background(), recordForTest())
		if delta := r.SlowRevision() - before; delta != 1 {
			t.Fatalf("publication delta = %d, want 1 (the guest wrote output)", delta)
		}
		if len(r.Status().Descriptors) != 1 {
			t.Fatal("fixture publication produced no descriptors")
		}
		// A second publication bumps again: the revision tracks content
		// changes, not just the first declaration.
		before = r.SlowRevision()
		r.PublishRecord(context.Background(), recordForTest())
		if delta := r.SlowRevision() - before; delta != 1 {
			t.Fatalf("second publication delta = %d, want 1", delta)
		}
	})

	t.Run("recovery append bumps beyond the load", func(t *testing.T) {
		dir, lockPath, trust, _, _ := recoveryFixture(t)
		locks, err := LoadLocks(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		r := newTestRuntime(t)
		r.SetLockPath(lockPath)
		r.SetBootRecovery(true)
		before := r.SlowRevision()
		if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
			t.Fatal(err)
		}
		if len(r.Status().Recoveries) != 1 {
			t.Fatal("the fixture did not trigger a boot recovery")
		}
		// One recovery append plus one load of the healed archive.
		if delta := r.SlowRevision() - before; delta != 2 {
			t.Fatalf("recovery boot delta = %d, want 2 (recovery append + load)", delta)
		}
	})

	t.Run("close clear bumps", func(t *testing.T) {
		dir := t.TempDir()
		writePlugin(t, dir, "fixture", fixtureModule(), []string{"declare_ui_panel"})
		r := newTestRuntime(t)
		if err := r.LoadDir(context.Background(), dir); err != nil {
			t.Fatal(err)
		}
		before := r.SlowRevision()
		if err := r.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if delta := r.SlowRevision() - before; delta != 1 {
			t.Fatalf("close delta = %d, want 1 (the instance list cleared)", delta)
		}
	})

	t.Run("failures do not bump", func(t *testing.T) {
		dir := t.TempDir()
		code := fixtureModuleWithLifecycle(nil, lifecycle{Handle: fixtureReturnBody(3)}, nil)
		writePlugin(t, dir, "fixture", code, []string{"log"})
		r := newTestRuntime(t)
		if err := r.LoadDir(context.Background(), dir); err != nil {
			t.Fatal(err)
		}
		before := r.SlowRevision()
		r.PublishRecord(context.Background(), recordForTest())
		if r.Failures() != 1 {
			t.Fatal("the nonzero handle did not count a failure")
		}
		if delta := r.SlowRevision() - before; delta != 0 {
			t.Fatalf("failure delta = %d, want 0 (failures are a fast fact)", delta)
		}
	})

	t.Run("denials do not bump", func(t *testing.T) {
		bad := []byte(`{"panels":`)
		dir := t.TempDir()
		code := fixtureModuleWith([]string{"mv_write_output"},
			handleBody(callImport(0, 0, len(bad))), []dataChunk{{Offset: 0, Bytes: bad}})
		writePlugin(t, dir, "fixture", code, []string{"declare_ui_panel"})
		r := newTestRuntime(t)
		if err := r.LoadDir(context.Background(), dir); err != nil {
			t.Fatal(err)
		}
		before := r.SlowRevision()
		r.PublishRecord(context.Background(), recordForTest())
		if r.Denials() != 1 {
			t.Fatal("the malformed output did not count a denial")
		}
		if delta := r.SlowRevision() - before; delta != 0 {
			t.Fatalf("denial delta = %d, want 0 (denials are a fast fact)", delta)
		}
	})

	t.Run("metrics and logs do not bump", func(t *testing.T) {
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
		before := r.SlowRevision()
		r.PublishRecord(context.Background(), recordForTest())
		if metrics := r.Status().Modules[0].Metrics; len(metrics) != 1 {
			t.Fatalf("metrics = %+v, want the fixture observation", metrics)
		}
		if delta := r.SlowRevision() - before; delta != 0 {
			t.Fatalf("metric/log delta = %d, want 0 (observations are fast facts)", delta)
		}
	})
}
