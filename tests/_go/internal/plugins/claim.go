//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd || illumos

package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const claimChildEnv = "MILLIVOLT_TEST_PLUGIN_CLAIM_CHILD"

// TestPluginDirSingleWriterAcrossProcesses is the C-4 cross-process proof:
// eight independently started writers contend for one plugin_dir and install
// distinct ids. Exactly one boot may claim the directory; every other boot
// must refuse before sweep, adoption or install. Children self-exit and the
// parent reaps each with cmd.Wait, so the proof never terminates a process.
func TestPluginDirSingleWriterAcrossProcesses(t *testing.T) {
	if os.Getenv(claimChildEnv) != "" {
		claimInstallChild(t)
		return
	}

	const writers = 8
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	type child struct {
		cmd    *exec.Cmd
		stdout bytes.Buffer
		stderr bytes.Buffer
	}
	children := make([]*child, 0, writers)
	startR, startW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer startR.Close()
	ackR, ackW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ackR.Close()
	holdR, holdW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer holdR.Close()
	for i := range writers {
		id := fmt.Sprintf("writer-%d", i)
		src := writeSourceArchive(t, id, signedArchiveBytes(t, id, "0.1.0", nil, ""))
		cmd := exec.Command(os.Args[0], "-test.run=^TestPluginDirSingleWriterAcrossProcesses$", "-test.timeout=60s")
		cmd.Env = append(os.Environ(),
			claimChildEnv+"=1",
			"MILLIVOLT_TEST_CLAIM_DIR="+dir,
			"MILLIVOLT_TEST_CLAIM_LOCK="+lockPath,
			"MILLIVOLT_TEST_CLAIM_SOURCE="+src,
		)
		cmd.Stdin = startR
		cmd.ExtraFiles = []*os.File{ackW, holdR}
		item := &child{cmd: cmd}
		cmd.Stdout = &item.stdout
		cmd.Stderr = &item.stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		children = append(children, item)
	}
	if _, err := startW.Write(make([]byte, writers)); err != nil {
		t.Fatal(err)
	}
	if err := startW.Close(); err != nil {
		t.Fatal(err)
	}
	_ = startR.Close()
	_ = ackW.Close()
	_ = holdR.Close()
	if _, err := io.ReadFull(ackR, make([]byte, writers)); err != nil {
		t.Fatal(err)
	}
	if _, err := holdW.Write(make([]byte, writers)); err != nil {
		t.Fatal(err)
	}
	_ = holdW.Close()

	installed, refused := 0, 0
	var failures []string
	for _, item := range children {
		err := item.cmd.Wait()
		if err != nil {
			failures = append(failures, fmt.Sprintf("child exit: %v; stderr: %s", err, item.stderr.String()))
			continue
		}
		stdout := item.stdout.Bytes()
		var result struct {
			Loaded  bool   `json:"loaded"`
			Install string `json:"install"`
		}
		if err := json.Unmarshal(stdout, &result); err != nil {
			failures = append(failures, fmt.Sprintf("child result %q: %v", stdout, err))
			continue
		}
		switch {
		case result.Loaded && result.Install == "":
			installed++
		case !result.Loaded && strings.Contains(result.Install, "plugin_dir"):
			refused++
		default:
			failures = append(failures, fmt.Sprintf("unexpected child result: %+v", result))
		}
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	committed := 0
	for i := range writers {
		if _, ok := locks.Install(fmt.Sprintf("writer-%d", i)); ok {
			committed++
		}
	}
	if installed != 1 || refused != writers-1 || committed != 1 || len(failures) != 0 {
		t.Fatalf("single-writer proof: installed=%d refused=%d committed=%d failures=%v; want 1/%d/1/none",
			installed, refused, committed, failures, writers-1)
	}
}

// TestClaimDirIdempotentAndReleased proves the registry reuses one open file
// description in-process while an independent open still conflicts, and that
// ReleaseDir makes the path claimable again. R7-C8: a regular file is not a
// claimable plugin_dir, so the claim refuses it (the kernel would otherwise
// lock the file and report success) and the real directory still claims.
func TestClaimDirIdempotentAndReleased(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ClaimDir(file); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("claiming a regular file = %v, want ENOTDIR", err)
	}
	if err := ClaimDir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ReleaseDir(dir) })
	if err := ClaimDir(dir); err != nil {
		t.Fatalf("idempotent claim: %v", err)
	}
	independent, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer independent.Close()
	if err := syscall.Flock(int(independent.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("independent flock = %v, want a contention refusal", err)
	}
	if err := ReleaseDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(independent.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("flock after release: %v", err)
	}
	if err := syscall.Flock(int(independent.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := ClaimDir(dir); err != nil {
		t.Fatalf("claim after release: %v", err)
	}
}

// TestClaimDirKernelReleasesOnChildExit proves a crashed claimant cannot leave
// a stale-owner sentinel: the child self-exits, cmd.Wait reaps it, and the
// parent obtains a fresh claim on the same directory.
func TestClaimDirKernelReleasesOnChildExit(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPluginDirSingleWriterAcrossProcesses$", "-test.timeout=60s")
	cmd.Env = append(os.Environ(), claimChildEnv+"=1", "MILLIVOLT_TEST_PLUGIN_CLAIM_EXIT=1", "MILLIVOLT_TEST_CLAIM_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("claim child: %v; output: %s", err, out)
	}
	if err := ClaimDir(dir); err != nil {
		t.Fatalf("claim after child exit: %v", err)
	}
	t.Cleanup(func() { _ = ReleaseDir(dir) })
}

func claimInstallChild(t *testing.T) {
	if os.Getenv("MILLIVOLT_TEST_PLUGIN_CLAIM_EXIT") != "" {
		r, err := NewRuntime(context.Background())
		if err == nil {
			err = r.LoadDir(context.Background(), os.Getenv("MILLIVOLT_TEST_CLAIM_DIR"))
		}
		_ = r.Close(context.Background())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(0)
	}
	if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
		fmt.Fprintln(os.Stderr, "start barrier:", err)
		os.Exit(2)
	}
	trust, err := LoadTrust("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	locks, err := LoadLocks(os.Getenv("MILLIVOLT_TEST_CLAIM_LOCK"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	r, err := NewRuntime(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	result := struct {
		Loaded  bool   `json:"loaded"`
		Install string `json:"install"`
	}{}
	if err := r.LoadDirWithPolicy(context.Background(), os.Getenv("MILLIVOLT_TEST_CLAIM_DIR"), trust, locks); err != nil {
		result.Install = err.Error()
	} else {
		result.Loaded = true
		_, err = InstallFile(os.Getenv("MILLIVOLT_TEST_CLAIM_SOURCE"), os.Getenv("MILLIVOLT_TEST_CLAIM_DIR"), os.Getenv("MILLIVOLT_TEST_CLAIM_LOCK"), trust, true)
		if err != nil {
			result.Install = err.Error()
		}
	}
	_ = r.Close(context.Background())
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if _, err := os.NewFile(3, "claim-ack").Write([]byte{1}); err != nil {
		fmt.Fprintln(os.Stderr, "claim acknowledgement:", err)
		os.Exit(2)
	}
	if _, err := io.ReadFull(os.NewFile(4, "claim-hold"), make([]byte, 1)); err != nil {
		fmt.Fprintln(os.Stderr, "claim release:", err)
		os.Exit(2)
	}
	os.Exit(0)
}
