package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/plugins"
	"github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"
)

const handoffDrainMarkerEnv = "MILLIVOLT_TEST_HANDOFF_DRAIN_MARKER"

// TestRestartHandoffExitRunsTheProcessDrain is the W4-residual regression:
// the successful restart handoff exited with a bare os.Exit(0), skipping
// drainStore, so plugin guests never received mv_shutdown on a UI-triggered
// restart. The handoff exit must run the same process drain every other exit
// path runs. The child half drives the real run() choreography to its success
// exit with a loaded counting guest: its mv_shutdown emits one metric through
// the gated mv_emit_metric import, and the installed drain (mirroring main's
// drainStore wiring of pluginDelivery.shutdown) writes the observed count to
// a marker before the exit. A bare exit leaves no marker; a drain that never
// reaches the guest writes a zero count. Both fail here.
func TestRestartHandoffExitRunsTheProcessDrain(t *testing.T) {
	if marker := os.Getenv(handoffDrainMarkerEnv); marker != "" {
		// Child half: keep every temp file inside the parent's cleaned
		// marker directory, because os.Exit skips the testing cleanups.
		os.Setenv("TMPDIR", filepath.Dir(marker))

		// The counting guest: mv_shutdown emits shutdown_calls=1.
		metricDoc := []byte(`{"name":"shutdown_calls","value":1}`)
		code := wasmfixture.ModuleWithShutdown(
			[]string{"mv_emit_metric"},
			wasmfixture.HandleBody(),
			wasmfixture.HandleBody(wasmfixture.CallImport(0, 0, len(metricDoc))),
			[]wasmfixture.DataChunk{{Offset: 0, Bytes: metricDoc}},
		)
		dir := t.TempDir()
		sum := sha256.Sum256(code)
		manifest := plugins.PluginManifest{
			ID:           "shutdown-counter",
			Version:      "0.1.0",
			ABI:          "v1",
			MinMillivolt: "0.1.0",
			Capabilities: []string{"emit_metric"},
			Module:       "shutdown-counter.wasm",
			ModuleSHA256: hex.EncodeToString(sum[:]),
			License:      "MIT",
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			fmt.Fprintln(os.Stderr, "manifest:", err)
			os.Exit(5)
		}
		if err := os.WriteFile(filepath.Join(dir, manifest.Module), code, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "module:", err)
			os.Exit(5)
		}
		if err := os.WriteFile(filepath.Join(dir, "shutdown-counter.json"), manifestJSON, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "manifest write:", err)
			os.Exit(5)
		}
		runtime, err := plugins.NewRuntime(context.Background())
		if err != nil {
			fmt.Fprintln(os.Stderr, "runtime:", err)
			os.Exit(5)
		}
		if err := runtime.LoadDir(context.Background(), dir); err != nil {
			fmt.Fprintln(os.Stderr, "load:", err)
			os.Exit(5)
		}
		if !runtime.Enabled() {
			fmt.Fprintln(os.Stderr, "the counting guest did not load")
			os.Exit(5)
		}
		delivery := newPluginDelivery(runtime)

		// Mirror main's drainStore wiring: the process drain shuts the
		// delivery down through its one owner, then observes the guest's
		// own count and writes the marker. The write happens BEFORE the
		// handoff exit, so the marker's existence is the observation.
		processDrain = func() {
			delivery.shutdown()
			count := 0.0
			for _, module := range runtime.Status().Modules {
				for _, metric := range module.Metrics {
					if metric.Name == "shutdown_calls" {
						count = metric.Value
					}
				}
			}
			body, err := json.Marshal(map[string]float64{"shutdown_calls": count})
			if err != nil {
				os.Exit(2)
			}
			if err := os.WriteFile(marker, body, 0o600); err != nil {
				os.Exit(2)
			}
		}

		// Drive the real choreography: the fake toolchain builds a child
		// that signals readiness on fd 4 and exits, so run() reaches its
		// success exit.
		rs, _ := restartRunFixture(t, "#!/bin/sh\nprintf ok >&4\n", func(context.Context) error { return nil })
		if ok, why := rs.request(); !ok {
			fmt.Fprintln(os.Stderr, "restart request refused:", why)
			os.Exit(4)
		}
		select {
		case <-time.After(30 * time.Second):
		}
		fmt.Fprintln(os.Stderr, "the handoff never exited")
		os.Exit(3)
	}

	marker := filepath.Join(t.TempDir(), "handoff-drain.json")
	cmd := exec.Command(os.Args[0], "-test.run=^TestRestartHandoffExitRunsTheProcessDrain$", "-test.timeout=60s")
	cmd.Env = append(os.Environ(), handoffDrainMarkerEnv+"="+marker)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("handoff child failed: %v; stderr: %s", err, stderr.String())
	}
	if code := cmd.ProcessState.ExitCode(); code != 0 {
		t.Fatalf("handoff exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	body, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("the handoff exit skipped the process drain: no marker before exit (%v); stderr: %s", err, stderr.String())
	}
	var observed struct {
		ShutdownCalls float64 `json:"shutdown_calls"`
	}
	if err := json.Unmarshal(body, &observed); err != nil {
		t.Fatalf("marker %q: %v", body, err)
	}
	if observed.ShutdownCalls != 1 {
		t.Fatalf("mv_shutdown count = %v, want the loaded guest's exactly one shutdown call before exit", observed.ShutdownCalls)
	}
}
