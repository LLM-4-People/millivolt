package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/plugins"
	"github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"
)

// fixturePackage builds one signed archive around a real hand-assembled
// core-WASM guest from the shared fixture owner, so the verification chain
// runs against the actual runtime without a WASM toolchain build.
func fixturePackage(t *testing.T, module []byte, capabilities []string, floor string, key ed25519.PrivateKey) ([]byte, string) {
	t.Helper()
	src := testSource()
	src.Capabilities = capabilities
	manifest, manifestBytes, err := assembleManifest(src, testDigest(module), "release", key)
	if err != nil {
		t.Fatal(err)
	}
	if floor != "" {
		manifest.MinMillivolt = floor
		manifest.Signature = hex.EncodeToString(ed25519.Sign(key, manifest.SigningPayload()))
		manifestBytes = marshalManifest(t, manifest)
	}
	raw, err := plugins.WritePackage(manifestBytes, module)
	if err != nil {
		t.Fatal(err)
	}
	return raw, manifest.ID + ".mvplugin"
}

func TestVerifyPackageLoadsBothTrustArms(t *testing.T) {
	key := testKey(t)
	raw, name := fixturePackage(t, wasmfixture.Module(), []string{"declare_ui_panel"}, "", key)
	report, err := verifyPackage(raw, name, "release", key.Public().(ed25519.PublicKey), "")
	if err != nil {
		t.Fatalf("verification refused a valid package: %v", err)
	}
	// One descriptor per arm: trust-configured and development mode.
	if report.Descriptors != 2 || report.Failures != 0 {
		t.Fatalf("report = %+v, want two descriptor publications and zero failures", report)
	}
}

func TestVerifyPackageRefusesWrongSigner(t *testing.T) {
	key := testKey(t)
	_, wrongKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, name := fixturePackage(t, wasmfixture.Module(), []string{"declare_ui_panel"}, "", key)
	if _, err := verifyPackage(raw, name, "release", wrongKey.Public().(ed25519.PublicKey), ""); err == nil {
		t.Fatal("a package signed by an untrusted key must be refused")
	}
}

func TestVerifyPackageRefusesTamperedModule(t *testing.T) {
	key := testKey(t)
	module := wasmfixture.Module()
	raw, name := fixturePackage(t, module, []string{"declare_ui_panel"}, "", key)
	// Rebuild the archive around a tampered module while keeping the
	// original manifest digest: the reader must refuse the drift.
	tampered := append([]byte(nil), module...)
	tampered[len(tampered)-1] ^= 0xff
	_, manifestBytes, err := assembleManifest(testSource(), testDigest(module), "release", key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = plugins.WritePackage(manifestBytes, tampered)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyPackage(raw, name, "release", key.Public().(ed25519.PublicKey), ""); err == nil ||
		!strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("tampered package must fail the digest check, got %v", err)
	}
}

func TestVerifyPackageRefusesFutureFloor(t *testing.T) {
	key := testKey(t)
	raw, name := fixturePackage(t, wasmfixture.Module(), []string{"declare_ui_panel"}, "999.0.0", key)
	if _, err := verifyPackage(raw, name, "release", key.Public().(ed25519.PublicKey), ""); err == nil ||
		!strings.Contains(err.Error(), "requires millivolt 999.0.0") {
		t.Fatalf("a future version floor must be refused, got %v", err)
	}
}

func TestVerifyPackageRefusesFailingGuest(t *testing.T) {
	key := testKey(t)
	trapping := wasmfixture.ModuleWith([]string{"mv_write_output"}, wasmfixture.TrapHandleBody(), nil)
	raw, name := fixturePackage(t, trapping, []string{"declare_ui_panel"}, "", key)
	if _, err := verifyPackage(raw, name, "release", key.Public().(ed25519.PublicKey), ""); err == nil ||
		!strings.Contains(err.Error(), "failed") {
		t.Fatalf("a trapping guest must refuse the package, got %v", err)
	}
}

// TestVerifyPackageRefusesNonzeroGuestStatus is the RB4 producer regression:
// the release gate refused a package only when a guest call trapped, while a
// guest that returned a nonzero lifecycle status, the SDK's ordinary error
// path, passed verification. The host now counts that status as a failure, so
// the producer refuses the package too.
func TestVerifyPackageRefusesNonzeroGuestStatus(t *testing.T) {
	key := testKey(t)
	failing := wasmfixture.ModuleWithLifecycle([]string{"mv_write_output"}, wasmfixture.Lifecycle{
		Handle: wasmfixture.ReturnBody(6),
	}, nil)
	raw, name := fixturePackage(t, failing, []string{"declare_ui_panel"}, "", key)
	if _, err := verifyPackage(raw, name, "release", key.Public().(ed25519.PublicKey), ""); err == nil ||
		!strings.Contains(err.Error(), "guest failed 1 calls") {
		t.Fatalf("a guest returning a nonzero mv_handle must refuse the package, got %v", err)
	}
}

// TestVerifyPackageRefusesShutdownOnlyFailure is the A3 N2 producer
// regression: loadAndPublish discarded runtime.Close's error, so a guest
// whose only nonzero lifecycle return is mv_shutdown passed verification and
// left the producer. The deferred close error must refuse the package too.
func TestVerifyPackageRefusesShutdownOnlyFailure(t *testing.T) {
	key := testKey(t)
	failing := wasmfixture.ModuleWithLifecycle([]string{"mv_write_output"}, wasmfixture.Lifecycle{
		Shutdown: wasmfixture.ReturnBody(1),
	}, nil)
	raw, name := fixturePackage(t, failing, []string{"declare_ui_panel"}, "", key)
	if _, err := verifyPackage(raw, name, "release", key.Public().(ed25519.PublicKey), ""); err == nil ||
		!strings.Contains(err.Error(), "mv_shutdown") {
		t.Fatalf("a guest failing only mv_shutdown must refuse the package, got %v", err)
	}
}

// TestVerifyPackagePrimaryErrorWinsOverCloseError pins the N2 priority arm:
// when the guest fails mv_handle AND mv_shutdown, the primary publish error
// refuses the package and the deferred close error never masks it. The
// shutdown-only arm above proves the close error refuses on its own; this
// arm proves the two failures report the first cause, not the last.
func TestVerifyPackagePrimaryErrorWinsOverCloseError(t *testing.T) {
	key := testKey(t)
	failing := wasmfixture.ModuleWithLifecycle([]string{"mv_write_output"}, wasmfixture.Lifecycle{
		Handle:   wasmfixture.ReturnBody(6),
		Shutdown: wasmfixture.ReturnBody(1),
	}, nil)
	raw, name := fixturePackage(t, failing, []string{"declare_ui_panel"}, "", key)
	_, err := verifyPackage(raw, name, "release", key.Public().(ed25519.PublicKey), "")
	if err == nil || !strings.Contains(err.Error(), "guest failed 1 calls") {
		t.Fatalf("the primary publish error must refuse the package, got %v", err)
	}
	if strings.Contains(err.Error(), "mv_shutdown") {
		t.Fatalf("the close error masked the primary error: %v", err)
	}
}

func TestVerifyPackageRefusesMismatchedArchiveName(t *testing.T) {
	key := testKey(t)
	raw, _ := fixturePackage(t, wasmfixture.Module(), []string{"declare_ui_panel"}, "", key)
	if _, err := verifyPackage(raw, "other-name.mvplugin", "release", key.Public().(ed25519.PublicKey), ""); err == nil {
		t.Fatal("an archive name that does not match the manifest id must be refused")
	}
}

// TestProducerLoadsTheRealCSharedDemo proves the lifecycle signature
// pre-flight keeps the real reactor shape loadable (A3 N3/N4): the producer
// builds the shipped demo with -buildmode=c-shared, whose void _initialize
// stays outside the required () -> i32 export list, and the full verification
// chain loads it in both trust arms.
func TestProducerLoadsTheRealCSharedDemo(t *testing.T) {
	out := t.TempDir()
	if err := run("../../demo-plugins/opencode-usage-limits", out, "", "", "release"); err != nil {
		t.Fatalf("producer refused the real c-shared demo: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "opencode-usage-limits.mvplugin")); err != nil {
		t.Fatalf("producer did not write the demo archive: %v", err)
	}
}

// marshalManifest re-encodes a mutated manifest for the floor test.
func marshalManifest(t *testing.T, manifest *plugins.PluginManifest) []byte {
	t.Helper()
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(raw, '\n')
}
