package plugins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// The untrusted plugin parsers face guest- or operator-supplied bytes at
// every load boundary. Each fuzz target pins the same contract: arbitrary
// input is refused with an error or accepted as a fully validated document,
// never a panic and never a partially trusted structure. The seeds carry one
// valid document and the malformed shapes the strict boundary must refuse;
// `go test` runs the seeds, `-fuzz` explores beyond them.

// fuzzWriteFile lands one fuzz input in a disposable file so the file-based
// loaders exercise their real bounded-read path, not a parallel decoder.
func fuzzWriteFile(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func FuzzPluginManifestDecode(f *testing.F) {
	f.Add(mustManifestJSON(f, fixtureManifest()))
	for _, raw := range []string{"", `{`, `{"id":`, `{"id":"x","id":"y"}`, `{"unknown":1}`, `null`, `{} {}`} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		manifest, err := decodePluginManifest([]byte(raw))
		if err != nil {
			if manifest != nil {
				t.Fatalf("refused manifest returned a document: %+v", manifest)
			}
			return
		}
		if err := manifest.Validate(); err != nil {
			t.Fatalf("accepted manifest fails validation: %v", err)
		}
	})
}

func FuzzReadPackage(f *testing.F) {
	f.Add(string(signedArchiveBytes(f, "fixture", "0.1.0", nil, "")))
	for _, raw := range []string{"", "PK", "PK\x03\x04", "not a zip", string(makePackageZip(f,
		packageZipEntry{name: PackageManifestName, data: []byte(`{`)},
		packageZipEntry{name: PackageModuleName, data: []byte("module")}))} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		pkg, err := ReadPackage([]byte(raw))
		if err != nil {
			if pkg != nil {
				t.Fatalf("refused package returned a document: %+v", pkg)
			}
			return
		}
		if err := pkg.Manifest.Validate(); err != nil {
			t.Fatalf("accepted package carries an invalid manifest: %v", err)
		}
		if pkg.ArchiveSHA256 != pluginHash([]byte(raw)) {
			t.Fatal("accepted package digest does not match the raw bytes")
		}
		if len(pkg.Entries) > maxPackageEntries {
			t.Fatalf("accepted package carries %d entries, above the %d cap", len(pkg.Entries), maxPackageEntries)
		}
	})
}

func FuzzLoadTrust(f *testing.F) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(`{"keys":[{"id":"release","ed25519_public":"` + hex.EncodeToString(pub) + `"}]}`)
	for _, raw := range []string{"", `{`, `{"keys":[]}`, `{"keys":[{"id":"x","ed25519_public":"zz"}]}`, `{"unknown":1}`} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		trust, err := LoadTrust(fuzzWriteFile(t, raw))
		if err != nil {
			if trust != nil {
				t.Fatalf("refused trust returned a store: %+v", trust)
			}
			return
		}
		if trust == nil {
			t.Fatal("accepted trust returned no store")
		}
		// Verification over a fixed unsigned manifest must answer, never panic.
		_ = trust.Verify(fixtureManifest())
	})
}

func FuzzLoadLocks(f *testing.F) {
	f.Add(`{"pins":{},"installs":{}}`)
	for _, raw := range []string{"", `{`, `{"pins":{"a":"zz"}}`, `{"pins":{},"installs":{"x":{}}}`, `{"unknown":1}`} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		locks, err := LoadLocks(fuzzWriteFile(t, raw))
		if err != nil {
			if locks != nil {
				t.Fatalf("refused locks returned a document: %+v", locks)
			}
			return
		}
		if err := locks.validate(); err != nil {
			t.Fatalf("accepted locks fail validation: %v", err)
		}
	})
}

func FuzzLoadCredentials(f *testing.F) {
	f.Add(`{"credentials":[{"id":"fixture","hash":"` + pluginHash([]byte("token")) + `","scopes":["read:metrics"]}]}`)
	for _, raw := range []string{"", `{`, `{"credentials":[]}`, `{"credentials":[{"id":"x","hash":"zz","scopes":["read:metrics"]}]}`, `{"unknown":1}`} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		store, err := LoadCredentials(fuzzWriteFile(t, raw))
		if err != nil {
			if store != nil {
				t.Fatalf("refused credentials returned a store: %+v", store)
			}
			return
		}
		if store == nil {
			t.Fatal("accepted credentials returned no store")
		}
		// A lookup over an arbitrary token must answer, never panic.
		_, _ = store.Lookup(raw)
	})
}

func FuzzFetchRequest(f *testing.F) {
	f.Add(`{"url":"https://example.test/x"}`)
	for _, raw := range []string{"", `{`, `{"url":""}`, `{"url":"http://example.test"}`, `{"url":"https://example.test","method":"POST"}`, `{"unknown":1}`} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		// The empty allowlist refuses every host before any network call, so
		// the fuzz explores the parse and validation chain only. The lookup
		// never resolves a credential, keeping expansion on its refusal path.
		got := fetchHTTPWithEnv(context.Background(), []byte(raw), map[string]struct{}{},
			func(string) (string, bool) { return "", false }, nil, nil)
		if got.Error == "" {
			t.Fatalf("fetch accepted a request under an empty allowlist: %+v", got)
		}
		if got.Status != 0 || got.Body != "" {
			t.Fatalf("refused fetch carries response material: %+v", got)
		}
	})
}

func FuzzGuestOutput(f *testing.F) {
	manifest := fixtureManifest()
	manifest.Capabilities = []string{capDeclareTool, capDeclareUIPanel}
	f.Add(`{"panels":[{"id":"p","title":"T","data":{"k":"v"}}]}`)
	f.Add(`{"tools":[{"name":"t","description":"d","capability":"read:metrics"}]}`)
	for _, raw := range []string{"", `{`, `{"panels":[]}`, `{"panels":[{"id":""}]}`, `{"unknown":1}`} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		doc, err := validateGuestOutput([]byte(raw), manifest)
		if err != nil {
			if doc != nil {
				t.Fatalf("refused output returned a document: %+v", doc)
			}
			return
		}
		if len(doc.Tools) > maxDescriptorTools || len(doc.Panels) > maxDescriptorPanels {
			t.Fatalf("accepted output exceeds the descriptor caps: %d tools, %d panels", len(doc.Tools), len(doc.Panels))
		}
		for _, panel := range doc.Panels {
			if len(panel.Data) > maxPanelDataEntries {
				t.Fatalf("accepted panel carries %d data entries, above the %d cap", len(panel.Data), maxPanelDataEntries)
			}
		}
	})
}
