//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd || illumos

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/plugins"
)

const (
	handoffClaimEnv     = "MILLIVOLT_TEST_HANDOFF_CLAIM_ROLE"
	handoffClaimDirEnv  = "MILLIVOLT_TEST_HANDOFF_CLAIM_DIR"
	handoffClaimMarkEnv = "MILLIVOLT_TEST_HANDOFF_CLAIM_MARKER"
	handoffClaimBinEnv  = "MILLIVOLT_TEST_HANDOFF_CLAIM_BINARY"
)

func appendHandoffClaimMarker(path, event string) error {
	var events []string
	if body, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(body, &events); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	events = append(events, event)
	body, err := json.Marshal(events)
	if err != nil {
		return err
	}
	return os.WriteFile(path, body, 0o600)
}

// TestRestartReleasesPluginDirClaimBeforeSpawn drives the real handoff with a
// child test process standing in for the rebuilt proxy. The child can load the
// same plugin_dir and signal readiness only if the parent released its claim
// after flush and before spawn. The marker pins that exact order.
func TestRestartReleasesPluginDirClaimBeforeSpawn(t *testing.T) {
	role := os.Getenv(handoffClaimEnv)
	if role == "child" {
		dir, marker := os.Getenv(handoffClaimDirEnv), os.Getenv(handoffClaimMarkEnv)
		r, err := plugins.NewRuntime(context.Background())
		if err == nil {
			err = r.LoadDir(context.Background(), dir)
		}
		_ = r.Close(context.Background())
		if err != nil {
			_ = appendHandoffClaimMarker(marker, "child-refused: "+err.Error())
			os.Exit(7)
		}
		if err := appendHandoffClaimMarker(marker, "child-claim"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		signalReady()
		os.Exit(0)
	}
	if role == "parent" {
		dir, marker := os.Getenv(handoffClaimDirEnv), os.Getenv(handoffClaimMarkEnv)
		if err := os.Mkdir(dir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		r, err := plugins.NewRuntime(context.Background())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if err := r.LoadDir(context.Background(), dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		body := `#!/bin/sh
export MILLIVOLT_TEST_HANDOFF_CLAIM_ROLE=child
exec "$MILLIVOLT_TEST_HANDOFF_CLAIM_BINARY" -test.run=^TestRestartReleasesPluginDirClaimBeforeSpawn$ -test.timeout=60s
`
		rs, _ := restartRunFixture(t, body, func(context.Context) error {
			if err := appendHandoffClaimMarker(marker, "flush"); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			return nil
		})
		rs.deps.claimPluginDir = func() error { return plugins.ClaimDir(dir) }
		rs.deps.releasePluginDir = func() error {
			if err := appendHandoffClaimMarker(marker, "release"); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			return plugins.ReleaseDir(dir)
		}
		if ok, why := rs.request(); !ok {
			fmt.Fprintln(os.Stderr, "restart request refused:", why)
			os.Exit(4)
		}
		select {
		case <-time.After(75 * time.Second):
		}
		fmt.Fprintln(os.Stderr, "the handoff never exited")
		os.Exit(3)
	}
	if role != "" {
		t.Fatalf("unknown handoff claim role %q", role)
	}

	root := t.TempDir()
	marker := filepath.Join(root, "claim-order.json")
	cmd := exec.Command(os.Args[0], "-test.run=^TestRestartReleasesPluginDirClaimBeforeSpawn$", "-test.timeout=90s")
	cmd.Env = append(os.Environ(),
		"TMPDIR="+root,
		handoffClaimEnv+"=parent",
		handoffClaimDirEnv+"="+filepath.Join(root, "plugins"),
		handoffClaimMarkEnv+"="+marker,
		handoffClaimBinEnv+"="+os.Args[0],
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("handoff parent: %v; output: %s", err, out)
	}
	body, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	if err := json.Unmarshal(body, &events); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(events, ","), "flush,release,child-claim"; got != want {
		t.Fatalf("handoff claim order = %v, want %v", events, want)
	}
}

// TestFailedHandoffReclaimsPluginDirClaim pins the resume half: a failed spawn
// releases before the attempt and re-claims before serving resumes. A fresh
// process must then refuse the directory, proving the resumed parent really
// owns the kernel claim rather than merely recording a callback.
func TestFailedHandoffReclaimsPluginDirClaim(t *testing.T) {
	role := os.Getenv(handoffClaimEnv)
	if role == "verify" {
		r, err := plugins.NewRuntime(context.Background())
		if err == nil {
			err = r.LoadDir(context.Background(), os.Getenv(handoffClaimDirEnv))
		}
		_ = r.Close(context.Background())
		if err == nil || !strings.Contains(err.Error(), "plugin_dir") {
			fmt.Fprintln(os.Stderr, "resumed parent left plugin_dir unclaimed:", err)
			os.Exit(3)
		}
		os.Exit(0)
	}
	dir := filepath.Join(t.TempDir(), "plugins")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := plugins.ClaimDir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plugins.ReleaseDir(dir) })
	var events []string
	rs, _ := restartRunFixture(t, "not a program", func(context.Context) error {
		events = append(events, "flush")
		return nil
	})
	rs.deps.claimPluginDir = func() error {
		events = append(events, "claim")
		return plugins.ClaimDir(dir)
	}
	rs.deps.releasePluginDir = func() error {
		events = append(events, "release")
		return plugins.ReleaseDir(dir)
	}
	rs.run()
	if got, want := strings.Join(events, ","), "flush,release,claim"; got != want {
		t.Fatalf("failed handoff claim order = %v, want %v", events, want)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFailedHandoffReclaimsPluginDirClaim$", "-test.timeout=60s")
	cmd.Env = append(os.Environ(), handoffClaimEnv+"=verify", handoffClaimDirEnv+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("independent writer after resume: %v; output: %s", err, out)
	}
}
