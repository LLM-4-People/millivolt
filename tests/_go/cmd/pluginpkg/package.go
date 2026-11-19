package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

func testSource() *sourceDecl {
	return &sourceDecl{
		ID:           "fixture-demo",
		Version:      "0.1.0",
		License:      "MIT",
		Capabilities: []string{"declare_ui_panel"},
		Main:         "./cmd/fixture-wasm",
	}
}

func testKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func testDigest(module []byte) string {
	sum := sha256.Sum256(module)
	return hex.EncodeToString(sum[:])
}

func TestAssembleManifestStampsVersionAndSigns(t *testing.T) {
	key := testKey(t)
	module := []byte("fixture module bytes")
	manifest, raw, err := assembleManifest(testSource(), testDigest(module), "release", key)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.MinMillivolt != millivolt.Version() {
		t.Fatalf("min_millivolt = %q, want the repository VERSION %q", manifest.MinMillivolt, millivolt.Version())
	}
	if manifest.Module != "module.wasm" || manifest.ModuleSHA256 != testDigest(module) {
		t.Fatalf("manifest module fields = %+v", manifest)
	}
	if manifest.Signer != "release" {
		t.Fatalf("signer = %q", manifest.Signer)
	}
	sig, err := hex.DecodeString(manifest.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(key.Public().(ed25519.PublicKey), manifest.SigningPayload(), sig) {
		t.Fatal("signature does not verify over the canonical signing payload")
	}
	// The manifest bytes must decode through the host's own strict boundary.
	decoded, err := plugins.LoadPluginManifest(writeTemp(t, "manifest.json", raw))
	if err != nil {
		t.Fatalf("host manifest boundary refused the produced manifest: %v", err)
	}
	if decoded.ID != manifest.ID || decoded.Signature != manifest.Signature {
		t.Fatalf("decoded manifest = %+v", decoded)
	}
	// Deterministic encoding: identical inputs, identical bytes.
	_, again, err := assembleManifest(testSource(), testDigest(module), "release", key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, again) {
		t.Fatal("manifest encoding is not deterministic")
	}
}

func TestAssembleManifestRejectsInvalidSources(t *testing.T) {
	key := testKey(t)
	cases := []struct {
		name   string
		mutate func(*sourceDecl)
	}{
		{"bad_id", func(s *sourceDecl) { s.ID = "Bad ID" }},
		{"bad_version", func(s *sourceDecl) { s.Version = "v1.0" }},
		{"unknown_capability", func(s *sourceDecl) { s.Capabilities = []string{"read:config"} }},
		{"empty_capabilities", func(s *sourceDecl) { s.Capabilities = nil }},
		{"duplicate_capability", func(s *sourceDecl) { s.Capabilities = []string{"log", "log"} }},
		{"empty_license", func(s *sourceDecl) { s.License = " " }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := testSource()
			tc.mutate(src)
			if _, _, err := assembleManifest(src, strings.Repeat("0", 64), "dev", key); err == nil {
				t.Fatal("invalid source must be refused")
			}
		})
	}
}

func TestWriteArchiveIsDeterministicAndReadable(t *testing.T) {
	key := testKey(t)
	module := []byte("fixture module bytes")
	_, manifestBytes, err := assembleManifest(testSource(), testDigest(module), "dev", key)
	if err != nil {
		t.Fatal(err)
	}
	first, err := plugins.WritePackage(manifestBytes, module)
	if err != nil {
		t.Fatal(err)
	}
	second, err := plugins.WritePackage(manifestBytes, module)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("two runs over identical inputs produced different archives")
	}
	pkg, err := plugins.ReadPackage(first)
	if err != nil {
		t.Fatalf("the archive owner refused the produced package: %v", err)
	}
	if strings.Join(pkg.Entries, ",") != "manifest.json,module.wasm" {
		t.Fatalf("entries = %v", pkg.Entries)
	}
	if !bytes.Equal(pkg.Module, module) {
		t.Fatal("module bytes were not retained")
	}
}

func TestProducedPackageRefusesDigestDrift(t *testing.T) {
	key := testKey(t)
	module := []byte("fixture module bytes")
	_, manifestBytes, err := assembleManifest(testSource(), testDigest(module), "dev", key)
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), module...)
	tampered[0] ^= 0xff
	raw, err := plugins.WritePackage(manifestBytes, tampered)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plugins.ReadPackage(raw); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("tampered module must fail the digest check, got %v", err)
	}
}

func TestLoadKeyShapes(t *testing.T) {
	key := testKey(t)
	seedPath := writeTemp(t, "seed.key", key.Seed())
	fullPath := writeTemp(t, "full.key", key)
	for _, path := range []string{seedPath, fullPath} {
		loaded, err := loadKey(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(loaded, key) {
			t.Fatalf("loaded key from %s differs", path)
		}
	}
	badPath := writeTemp(t, "bad.key", []byte("short"))
	if _, err := loadKey(badPath); err == nil {
		t.Fatal("a malformed key file must be refused")
	}
}

func TestSaveKeySeedReproducesTheKey(t *testing.T) {
	key := testKey(t)
	path := filepath.Join(t.TempDir(), "saved.key")
	if err := saveKeySeed(path, key); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key permissions = %v, want 0600", info.Mode().Perm())
	}
	loaded, err := loadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(loaded, key) {
		t.Fatal("saved seed does not reproduce the key")
	}
}

func TestLoadSourceIsStrict(t *testing.T) {
	dir := t.TempDir()
	valid := `{"id":"fixture-demo","version":"0.1.0","license":"MIT","capabilities":["log"],"main":"./cmd/fixture-wasm"}`
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := loadSource(dir)
	if err != nil || src.ID != "fixture-demo" {
		t.Fatalf("loadSource = %+v err=%v", src, err)
	}
	cases := []struct {
		name string
		body string
	}{
		{"unknown_field", `{"id":"fixture-demo","version":"0.1.0","license":"MIT","capabilities":["log"],"main":"./cmd/x","extra":true}`},
		{"duplicate_key", `{"id":"fixture-demo","id":"other","version":"0.1.0","license":"MIT","capabilities":["log"],"main":"./cmd/x"}`},
		{"absolute_main", `{"id":"fixture-demo","version":"0.1.0","license":"MIT","capabilities":["log"],"main":"/cmd/x"}`},
		{"traversal_main", `{"id":"fixture-demo","version":"0.1.0","license":"MIT","capabilities":["log"],"main":"./../x"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadSource(dir); err == nil {
				t.Fatal("invalid plugin.json must be refused")
			}
		})
	}
}

func TestReadModulePath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.test/demo\n\ngo 1.27.2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := readModulePath(dir)
	if err != nil || path != "example.test/demo" {
		t.Fatalf("readModulePath = %q err=%v", path, err)
	}
}

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
