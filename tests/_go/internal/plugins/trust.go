package plugins

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTrust(t *testing.T, dir, signer string, pub ed25519.PublicKey) string {
	t.Helper()
	path := filepath.Join(dir, "trust.json")
	body := map[string]any{
		"keys": []map[string]string{{
			"id":             signer,
			"ed25519_public": hex.EncodeToString(pub),
		}},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeTrustDocument(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trust.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// signManifest stamps the manifest with a real signature over the exact
// SigningPayload bytes.
func signManifest(m *PluginManifest, signer string, key ed25519.PrivateKey) {
	m.Signer = signer
	m.Signature = hex.EncodeToString(ed25519.Sign(key, m.SigningPayload()))
}

func TestTrustVerifiesSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trust, err := LoadTrust(writeTrust(t, dir, "release", pub))
	if err != nil || !trust.Configured() {
		t.Fatalf("LoadTrust = %v, %v", trust, err)
	}
	m := fixtureManifest()
	signManifest(m, "release", priv)
	// The full file boundary round trip keeps the signature valid.
	path := filepath.Join(dir, "signed.json")
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPluginManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := trust.Verify(loaded); err != nil {
		t.Fatalf("Verify signed manifest: %v", err)
	}

	loaded.Signature = strings.Repeat("0", 128)
	if err := trust.Verify(loaded); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("tampered signature accepted: %v", err)
	}
}

func TestTrustRejectsUnsignedAndUnknownSigner(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trust, err := LoadTrust(writeTrust(t, dir, "release", pub))
	if err != nil {
		t.Fatal(err)
	}
	unsigned := fixtureManifest()
	if err := trust.Verify(unsigned); err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Fatalf("unsigned manifest accepted: %v", err)
	}
	unsigned.Signer = "other"
	unsigned.Signature = strings.Repeat("0", 128)
	if err := trust.Verify(unsigned); err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("unknown signer accepted: %v", err)
	}
	if err := trust.Verify(nil); err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Fatalf("nil manifest accepted: %v", err)
	}
}

// TestTrustRejectsWrongKeyUnderTrustedSigner is the T6 gap: a signature made
// with a different private key must fail even when the signer id is trusted.
func TestTrustRejectsWrongKeyUnderTrustedSigner(t *testing.T) {
	pubA, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, privB, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := LoadTrust(writeTrust(t, t.TempDir(), "release", pubA))
	if err != nil {
		t.Fatal(err)
	}
	m := fixtureManifest()
	signManifest(m, "release", privB)
	if err := trust.Verify(m); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("wrong-key signature under a trusted signer accepted: %v", err)
	}
}

// TestTrustVerifyRequiresLowercaseSignatureHex pins the unified ed25519-hex
// shape owner (B3): Verify previously decoded uppercase hex without the
// lowercase check the manifest, trust-key and sidecar boundaries enforced,
// so one signature spelling was judged differently per boundary.
func TestTrustVerifyRequiresLowercaseSignatureHex(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := LoadTrust(writeTrust(t, t.TempDir(), "release", pub))
	if err != nil {
		t.Fatal(err)
	}
	m := fixtureManifest()
	signManifest(m, "release", priv)
	m.Signature = strings.ToUpper(m.Signature)
	if err := trust.Verify(m); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("uppercase signature hex accepted: %v", err)
	}
}

// TestTrustRejectsTamperedPayload is the T6 gap: every SigningPayload field
// is signature-bound, so changing any one of them after signing must fail
// verification even though the signature bytes are untouched.
func TestTrustRejectsTamperedPayload(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := LoadTrust(writeTrust(t, t.TempDir(), "release", pub))
	if err != nil {
		t.Fatal(err)
	}
	tamper := []struct {
		name   string
		mutate func(*PluginManifest)
	}{
		{"id", func(m *PluginManifest) { m.ID = "other" }},
		{"version", func(m *PluginManifest) { m.Version = "9.9.9" }},
		{"abi", func(m *PluginManifest) { m.ABI = "v2" }},
		{"min_millivolt", func(m *PluginManifest) { m.MinMillivolt = "99.0.0" }},
		{"module", func(m *PluginManifest) { m.Module = "other.wasm" }},
		{"module_sha256", func(m *PluginManifest) { m.ModuleSHA256 = strings.Repeat("b", 64) }},
		{"capabilities", func(m *PluginManifest) { m.Capabilities = []string{"log", "http:fetch"} }},
		{"license", func(m *PluginManifest) { m.License = "Apache-2.0" }},
	}
	for _, test := range tamper {
		t.Run(test.name, func(t *testing.T) {
			m := fixtureManifest()
			signManifest(m, "release", priv)
			test.mutate(m)
			if err := trust.Verify(m); err == nil || !strings.Contains(err.Error(), "invalid") {
				t.Fatalf("tampered %s accepted with the original signature: %v", test.name, err)
			}
		})
	}
}

// TestTrustDevModeAllowsUnsigned pins the development-mode semantics: NO
// trust file (empty path) or a nil Trust leaves unsigned manifests loadable.
// A configured file with zero keys is a misconfiguration, not dev mode:
// LoadTrust refuses it so boot fails closed instead of silently admitting
// unsigned plugins and packs (H2).
func TestTrustDevModeAllowsUnsigned(t *testing.T) {
	trust, err := LoadTrust("")
	if err != nil {
		t.Fatalf("LoadTrust with no path: %v", err)
	}
	if trust.Configured() {
		t.Fatal("LoadTrust with no path reports configured")
	}
	if err := trust.Verify(fixtureManifest()); err != nil {
		t.Fatalf("dev mode refused an unsigned manifest: %v", err)
	}
	var nilTrust *Trust
	if nilTrust.Configured() {
		t.Fatal("nil trust reports configured")
	}
	if err := nilTrust.Verify(fixtureManifest()); err != nil {
		t.Fatalf("nil trust refused an unsigned manifest: %v", err)
	}
	if _, err := LoadTrust(writeTrustDocument(t, `{"keys":[]}`)); err == nil || !strings.Contains(err.Error(), "at least one key") {
		t.Fatalf("configured zero-key trust file accepted: %v", err)
	}
}

// trustKeysDocument builds a trust document with n well-formed keys.
func trustKeysDocument(n int) string {
	var body strings.Builder
	body.WriteString(`{"keys":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			body.WriteByte(',')
		}
		fmt.Fprintf(&body, `{"id":"signer-%02d","ed25519_public":"%s"}`, i, strings.Repeat("a", 64))
	}
	body.WriteString("]}")
	return body.String()
}

// TestLoadTrustRejectionBranches drives every LoadTrust refusal: the key
// count cap, signer id shape, key encoding, duplicate ids, the strict JSON
// boundary and the file size cap.
func TestLoadTrustRejectionBranches(t *testing.T) {
	valid := trustKeysDocument(1)
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"over the key cap", trustKeysDocument(maxTrustKeys + 1), "more than 64 keys"},
		{"invalid id uppercase", `{"keys":[{"id":"Release","ed25519_public":"` + strings.Repeat("a", 64) + `"}]}`, "invalid id"},
		{"invalid id empty", `{"keys":[{"id":"","ed25519_public":"` + strings.Repeat("a", 64) + `"}]}`, "invalid id"},
		{"invalid id leading dash", `{"keys":[{"id":"-release","ed25519_public":"` + strings.Repeat("a", 64) + `"}]}`, "invalid id"},
		{"non hex key", `{"keys":[{"id":"release","ed25519_public":"` + strings.Repeat("z", 64) + `"}]}`, "lowercase hex"},
		{"uppercase key", `{"keys":[{"id":"release","ed25519_public":"` + strings.Repeat("A", 64) + `"}]}`, "lowercase hex"},
		{"short key", `{"keys":[{"id":"release","ed25519_public":"` + strings.Repeat("a", 63) + `"}]}`, "lowercase hex"},
		{"long key", `{"keys":[{"id":"release","ed25519_public":"` + strings.Repeat("a", 65) + `"}]}`, "lowercase hex"},
		{"duplicate id", `{"keys":[{"id":"release","ed25519_public":"` + strings.Repeat("a", 64) + `"},{"id":"release","ed25519_public":"` + strings.Repeat("b", 64) + `"}]}`, "duplicate id"},
		{"trailing json", valid + "{}", "exactly one JSON object"},
		{"unknown field", `{"keys":[],"extra":true}`, "unknown field"},
		{"duplicate json key", `{"keys":[],"keys":[]}`, "duplicate JSON key"},
		{"case alias duplicate", `{"keys":[],"Keys":[]}`, "duplicate JSON key"},
		{"non object", `[]`, "JSON object required"},
		{"malformed", `{"keys":`, "invalid JSON"},
		{"empty", "", "EOF"},
		{"oversized", valid + strings.Repeat(" ", maxTrustBytes), "byte cap"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := LoadTrust(writeTrustDocument(t, test.raw)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LoadTrust error = %v, want substring %q", err, test.want)
			}
		})
	}
	// The exact cap is admitted.
	trust, err := LoadTrust(writeTrustDocument(t, trustKeysDocument(maxTrustKeys)))
	if err != nil || !trust.Configured() || len(trust.keys) != maxTrustKeys {
		t.Fatalf("LoadTrust at the key cap = %v, %v", trust, err)
	}
	if _, err := LoadTrust(filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("missing trust file accepted")
	}
}

func writeLockDocument(t *testing.T, body any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "plugins.lock.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func fixtureInstallState(id string) InstallState {
	return InstallState{
		Version:       "0.1.0",
		Archive:       id + ".mvplugin",
		Source:        "local",
		ArchiveSHA256: strings.Repeat("a", 64),
		InstalledAt:   "2026-01-01T00:00:00Z",
	}
}

func TestLocksPinDigests(t *testing.T) {
	dir := t.TempDir()
	digest := strings.Repeat("a", 64)
	lockPath := filepath.Join(dir, "plugins.lock.json")

	locks := &Locks{}
	if err := locks.SetPin("fixture.wasm", digest); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := loaded.Check("fixture.wasm", digest); err != nil {
		t.Fatalf("matching digest refused: %v", err)
	}
	if err := loaded.Check("fixture.wasm", strings.Repeat("1", 64)); err == nil || !strings.Contains(err.Error(), "pinned") {
		t.Fatalf("changed digest accepted: %v", err)
	}
	if err := loaded.Check("unpinned.wasm", digest); err != nil {
		t.Fatalf("unpinned module refused: %v", err)
	}
	var nilLocks *Locks
	if err := nilLocks.Check("fixture.wasm", digest); err != nil {
		t.Fatalf("nil locks refused a check: %v", err)
	}
}

func TestLocksLoadLegacyPinsAndArchiveInstallState(t *testing.T) {
	digest := strings.Repeat("a", 64)
	previousDigest := strings.Repeat("b", 64)
	path := writeLockDocument(t, map[string]any{
		"pins": map[string]string{
			"legacy.wasm":      strings.Repeat("1", 64),
			"fixture.mvplugin": digest,
		},
		"installs": map[string]any{
			"fixture": map[string]any{
				"version":          "0.2.0",
				"archive":          "fixture.mvplugin",
				"source":           "github:owner/repo@v0.2.0",
				"resolved_version": "0.2.0",
				"archive_sha256":   digest,
				"installed_at":     "2026-01-01T00:00:00Z",
				"previous": map[string]any{
					"version":        "0.1.0",
					"archive":        "fixture.mvplugin.prev",
					"archive_sha256": previousDigest,
					"source":         "local",
				},
			},
		},
	})

	locks, err := LoadLocks(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := locks.Check("legacy.wasm", strings.Repeat("1", 64)); err != nil {
		t.Fatalf("legacy pin rejected: %v", err)
	}
	if err := locks.Check("fixture.mvplugin", digest); err != nil {
		t.Fatalf("archive pin rejected: %v", err)
	}
	state, ok := locks.Install("fixture")
	if !ok || state.Version != "0.2.0" || state.ResolvedVersion != "0.2.0" {
		t.Fatalf("install state = %+v, %v", state, ok)
	}
	if state.Previous == nil || state.Previous.Version != "0.1.0" || state.Previous.ArchiveSHA256 != previousDigest {
		t.Fatalf("previous state = %+v", state.Previous)
	}

	roundTrip := filepath.Join(t.TempDir(), "round-trip.json")
	if err := locks.Save(roundTrip); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadLocks(roundTrip)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Install("fixture"); !ok {
		t.Fatal("install metadata lost on save/load")
	}
}

func TestLocksRejectInvalidInstallState(t *testing.T) {
	valid := func() map[string]any {
		return map[string]any{
			"version":        "0.1.0",
			"archive":        "fixture.mvplugin",
			"source":         "local",
			"archive_sha256": strings.Repeat("a", 64),
			"installed_at":   "2026-01-01T00:00:00Z",
		}
	}
	with := func(key string, value any) map[string]any {
		body := valid()
		body[key] = value
		return body
	}
	tests := []struct {
		name string
		id   string
		body map[string]any
	}{
		{"bad id", "Bad", valid()},
		{"bad version", "fixture", with("version", "old")},
		{"v prefix version", "fixture", with("version", "v0.1.0")},
		{"build metadata version", "fixture", with("version", "0.1.0+meta")},
		{"leading zero version", "fixture", with("version", "00.1.0")},
		{"bad archive", "fixture", with("archive", "fixture.wasm")},
		{"empty source", "fixture", with("source", "")},
		{"oversized source", "fixture", with("source", strings.Repeat("s", maxInstallSource+1))},
		{"bad digest", "fixture", with("archive_sha256", strings.Repeat("A", 64))},
		{"bad timestamp", "fixture", with("installed_at", "yesterday")},
		{"empty timestamp", "fixture", with("installed_at", "")},
		{"v prefix resolved version", "fixture", with("resolved_version", "v0.1.0")},
		{"bad resolved version", "fixture", with("resolved_version", "latest")},
		{"bad previous archive", "fixture", with("previous", map[string]any{
			"version": "0.0.9", "archive": "other.mvplugin.prev",
			"archive_sha256": strings.Repeat("b", 64), "source": "local",
		})},
		{"bad previous version", "fixture", with("previous", map[string]any{
			"version": "v0.0.9", "archive": "fixture.mvplugin.prev",
			"archive_sha256": strings.Repeat("b", 64), "source": "local",
		})},
		{"unknown field", "fixture", with("mystery", true)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeLockDocument(t, map[string]any{
				"pins":     map[string]string{},
				"installs": map[string]any{test.id: test.body},
			})
			if _, err := LoadLocks(path); err == nil {
				t.Fatal("invalid install state accepted")
			}
		})
	}
}

// TestLoadLocksRejectionBranches drives the lock document boundary: strict
// JSON, pin shape, the count caps and the pin/install digest cross-check.
func TestLoadLocksRejectionBranches(t *testing.T) {
	digest := strings.Repeat("a", 64)
	pins := func(n int) map[string]string {
		out := map[string]string{}
		for i := 0; i < n; i++ {
			out[fmt.Sprintf("m%02d.wasm", i)] = digest
		}
		return out
	}
	installs := func(n int) map[string]any {
		out := map[string]any{}
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("p%02d", i)
			out[id] = fixtureInstallState(id)
		}
		return out
	}
	tests := []struct {
		name string
		body any
		want string
	}{
		{"over the pin cap", map[string]any{"pins": pins(maxPinFiles + 1)}, "more than 64 pins"},
		{"over the install cap", map[string]any{"installs": installs(maxPinFiles + 1)}, "more than 64 installs"},
		{"traversal pin name", map[string]any{"pins": map[string]string{"../escape.wasm": digest}}, "invalid pin"},
		{"uppercase pin digest", map[string]any{"pins": map[string]string{"fixture.wasm": strings.Repeat("A", 64)}}, "invalid pin"},
		{"short pin digest", map[string]any{"pins": map[string]string{"fixture.wasm": strings.Repeat("a", 63)}}, "invalid pin"},
		{"pin install digest mismatch", map[string]any{
			"pins":     map[string]string{"fixture.mvplugin": strings.Repeat("b", 64)},
			"installs": map[string]any{"fixture": fixtureInstallState("fixture")},
		}, "pin does not match"},
		{"unknown field", map[string]any{"pins": map[string]string{}, "extra": true}, "unknown field"},
		{"non object", []any{}, "JSON object required"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := LoadLocks(writeLockDocument(t, test.body)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LoadLocks error = %v, want substring %q", err, test.want)
			}
		})
	}
	for _, test := range []struct {
		name string
		raw  string
		want string
	}{
		{"trailing json", `{"pins":{}}{}`, "exactly one JSON object"},
		{"duplicate json key", `{"pins":{},"pins":{}}`, "duplicate JSON key"},
		{"empty", "", "EOF"},
		{"oversized", `{"pins":{}}` + strings.Repeat(" ", maxLockBytes), "byte cap"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "plugins.lock.json")
			if err := os.WriteFile(path, []byte(test.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadLocks(path); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LoadLocks error = %v, want substring %q", err, test.want)
			}
		})
	}
	// Empty path and empty document both mean no pins.
	for _, path := range []string{"", writeLockDocument(t, map[string]any{})} {
		locks, err := LoadLocks(path)
		if err != nil || locks == nil || len(locks.Pins) != 0 || len(locks.Installs) != 0 {
			t.Fatalf("LoadLocks(%q) = %+v, %v", path, locks, err)
		}
	}
}

// TestLoadLocksMissingDocumentIsEmptyCommittedState is the RB2 regression: a
// configured plugin_lock_file that does not exist yet failed the boot loader
// with the raw read error, so the documented first install could not start.
// The one committed-lock loader now treats absence as empty state, exactly as
// the install and pin mutation paths always did, while a document that exists
// with any invalid shape stays fail-closed.
func TestLoadLocksMissingDocumentIsEmptyCommittedState(t *testing.T) {
	for _, path := range []string{
		filepath.Join(t.TempDir(), "plugins.lock.json"),
		filepath.Join(t.TempDir(), "missing-parent", "plugins.lock.json"),
	} {
		locks, err := LoadLocks(path)
		if err != nil {
			t.Fatalf("LoadLocks(%q) = %v, want empty committed state for the missing document boot reads", path, err)
		}
		if locks == nil || locks.Pins == nil || locks.Installs == nil || len(locks.Pins) != 0 || len(locks.Installs) != 0 {
			t.Fatalf("LoadLocks(%q) = %+v, want zero pins and installs", path, locks)
		}
	}

	// Fail-closed is unchanged for a document that exists.
	for _, test := range []struct {
		name string
		raw  string
		want string
	}{
		{"malformed", `{"pins":`, "invalid JSON"},
		{"duplicate json key", `{"pins":{},"pins":{}}`, "duplicate JSON key"},
		{"oversized", `{"pins":{}}` + strings.Repeat(" ", maxLockBytes), "byte cap"},
		{"invalid pin", `{"pins":{"../escape.wasm":"` + strings.Repeat("a", 64) + `"}}`, "invalid pin"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "plugins.lock.json")
			if err := os.WriteFile(path, []byte(test.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadLocks(path); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LoadLocks error = %v, want substring %q", err, test.want)
			}
		})
	}
}

func TestSetPinRejectsInvalidArchiveName(t *testing.T) {
	locks := &Locks{}
	if err := locks.SetPin("../escape.mvplugin", strings.Repeat("a", 64)); err == nil {
		t.Fatal("path traversal pin accepted")
	}
	if err := locks.SetPin("fixture.mvplugin", strings.Repeat("a", 64)); err != nil {
		t.Fatalf("valid archive pin rejected: %v", err)
	}
	if err := locks.SetPin("fixture.wasm", strings.Repeat("a", 64)); err != nil {
		t.Fatalf("valid module pin rejected: %v", err)
	}
	if err := locks.SetPin("fixture.mvplugin", strings.Repeat("A", 64)); err == nil {
		t.Fatal("uppercase digest accepted")
	}
	var nilLocks *Locks
	if err := nilLocks.SetPin("fixture.wasm", strings.Repeat("a", 64)); err == nil {
		t.Fatal("nil locks accepted a pin")
	}
}

// TestLocksMutationCaps pins both count caps at their boundaries and the
// remove-then-add path back under the cap.
func TestLocksMutationCaps(t *testing.T) {
	digest := strings.Repeat("a", 64)
	locks := &Locks{}
	for i := 0; i < maxPinFiles; i++ {
		if err := locks.SetPin(fmt.Sprintf("m%02d.wasm", i), digest); err != nil {
			t.Fatalf("pin %d: %v", i, err)
		}
	}
	if err := locks.SetPin("one-too-many.wasm", digest); err == nil {
		t.Fatal("pin over the cap accepted")
	}
	// Updating an existing pin at the cap is allowed.
	if err := locks.SetPin("m00.wasm", strings.Repeat("b", 64)); err != nil {
		t.Fatalf("existing pin update at the cap refused: %v", err)
	}
	locks.RemovePin("m00.wasm")
	if err := locks.SetPin("one-too-many.wasm", digest); err != nil {
		t.Fatalf("pin after a removal refused: %v", err)
	}

	installs := &Locks{}
	for i := 0; i < maxPinFiles; i++ {
		id := fmt.Sprintf("p%02d", i)
		if err := installs.SetInstall(id, fixtureInstallState(id)); err != nil {
			t.Fatalf("install %d: %v", i, err)
		}
	}
	if err := installs.SetInstall("one-too-many", fixtureInstallState("one-too-many")); err == nil {
		t.Fatal("install over the cap accepted")
	}
	if err := installs.SetInstall("p00", fixtureInstallState("p00")); err != nil {
		t.Fatalf("existing install update at the cap refused: %v", err)
	}
	installs.RemoveInstall("p00")
	if err := installs.SetInstall("one-too-many", fixtureInstallState("one-too-many")); err != nil {
		t.Fatalf("install after a removal refused: %v", err)
	}
	if _, ok := installs.Install("p00"); ok {
		t.Fatal("removed install still reported")
	}
	var nilLocks *Locks
	if err := nilLocks.SetInstall("fixture", fixtureInstallState("fixture")); err == nil {
		t.Fatal("nil locks accepted an install")
	}
	if _, ok := nilLocks.Install("fixture"); ok {
		t.Fatal("nil locks reported an install")
	}
}

// TestLocksCloneIsolation pins clone-before-mutate: a staged copy shares no
// map or previous-state pointer with the live locks.
func TestLocksCloneIsolation(t *testing.T) {
	live := &Locks{}
	if err := live.SetPin("fixture.wasm", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	state := fixtureInstallState("fixture")
	state.Previous = &PreviousInstallState{
		Version: "0.0.9", Archive: "fixture.mvplugin.prev",
		ArchiveSHA256: strings.Repeat("b", 64), Source: "local",
	}
	if err := live.SetInstall("fixture", state); err != nil {
		t.Fatal(err)
	}
	clone := live.Clone()
	if err := clone.SetPin("fixture.wasm", strings.Repeat("c", 64)); err != nil {
		t.Fatal(err)
	}
	clone.Installs["fixture"].Previous.Version = "9.9.9"
	clone.RemoveInstall("fixture")
	if live.Pins["fixture.wasm"] != strings.Repeat("a", 64) {
		t.Fatal("clone pin write leaked into live locks")
	}
	liveState, ok := live.Install("fixture")
	if !ok || liveState.Previous == nil || liveState.Previous.Version != "0.0.9" {
		t.Fatalf("clone install write leaked into live locks: %+v", liveState)
	}
	nilClone := (*Locks)(nil).Clone()
	if nilClone == nil || nilClone.Pins == nil || nilClone.Installs == nil {
		t.Fatal("nil clone must yield empty non-nil maps")
	}
}

// TestLocksSaveAtomicity pins the commit pipeline: a successful save is a
// private regular file that round trips, and every failed commit leaves the
// live document byte-identical with no temp residue.
func TestLocksSaveAtomicity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugins.lock.json")
	locks := &Locks{}
	if err := locks.SetPin("fixture.wasm", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("lock file mode = %v, want a regular 0600 file", info.Mode())
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Failure one: the target directory does not exist.
	if err := locks.Save(filepath.Join(dir, "absent", "plugins.lock.json")); err == nil {
		t.Fatal("save into a missing directory accepted")
	}
	// Failure two: the target path is an existing directory, so the publish
	// rename fails after the temp was written.
	dirTarget := filepath.Join(dir, "sub")
	if err := os.Mkdir(dirTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(dirTarget); err == nil {
		t.Fatal("save onto a directory accepted")
	}
	// Failure three: an empty path.
	if err := locks.Save(""); err == nil {
		t.Fatal("save with an empty path accepted")
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, after) {
		t.Fatal("failed commits mutated the live lock document")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name() != "plugins.lock.json" || entries[1].Name() != "sub" {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("temp residue after failed commits: %v", names)
	}
	// The failed directory target is still a directory, not a replaced file.
	if info, err := os.Stat(dirTarget); err != nil || !info.IsDir() {
		t.Fatalf("directory target changed: %v %v", info, err)
	}
	// A nil receiver saves an empty document; the live file keeps its perms.
	var nilLocks *Locks
	if err := nilLocks.Save(path); err != nil {
		t.Fatalf("nil locks save: %v", err)
	}
	loaded, err := LoadLocks(path)
	if err != nil || len(loaded.Pins) != 0 {
		t.Fatalf("nil save round trip = %+v, %v", loaded, err)
	}
}

// TestLocksSaveRejectsOversizedDocument pins the write-side cap: validated
// install records with unbounded-but-legal version strings can still exceed
// the lock document cap, and Save refuses before touching the file.
func TestLocksSaveRejectsOversizedDocument(t *testing.T) {
	locks := &Locks{}
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("p%d", i)
		state := fixtureInstallState(id)
		state.Version = strings.Repeat("9", 50000) + ".0.0"
		if err := locks.SetInstall(id, state); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "plugins.lock.json")
	if err := locks.Save(path); err == nil || !strings.Contains(err.Error(), "byte cap") {
		t.Fatalf("oversized lock document = %v, want the byte cap", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("oversized save created the file: %v", err)
	}
}

// TestLocksSaveRejectsInvalidState pins validate-before-write: an invalid
// staged record never reaches the disk.
func TestLocksSaveRejectsInvalidState(t *testing.T) {
	locks := &Locks{Pins: map[string]string{"../escape.wasm": strings.Repeat("a", 64)}}
	path := filepath.Join(t.TempDir(), "plugins.lock.json")
	if err := locks.Save(path); err == nil {
		t.Fatal("invalid pin set saved")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("invalid save created the file: %v", err)
	}
}
