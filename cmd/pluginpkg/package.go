package main

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/LLM-4-People/millivolt"
	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

// sourceDecl is the tracked install declaration one demo ships. The digest,
// signature and min_millivolt floor are producer output, never hand-written:
// plugin.json owns identity, version, license, capabilities and the guest
// main package, and the producer derives everything else. VerifyProvider is
// the optional provider label the demo filters on; the producer delivers it
// so a filtering guest's declaration path is exercised during verification.
type sourceDecl struct {
	ID             string   `json:"id"`
	Version        string   `json:"version"`
	License        string   `json:"license"`
	Capabilities   []string `json:"capabilities"`
	Main           string   `json:"main"`
	VerifyProvider string   `json:"verify_provider,omitempty"`
}

func loadSource(dir string) (*sourceDecl, error) {
	file, err := os.Open(filepath.Join(dir, "plugin.json"))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, plugins.MaxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > plugins.MaxManifestBytes {
		return nil, fmt.Errorf("plugin.json exceeds the %d byte cap", plugins.MaxManifestBytes)
	}
	var src sourceDecl
	if err := adminjson.Unmarshal(raw, &src); err != nil {
		return nil, fmt.Errorf("plugin.json: %w", err)
	}
	if !strings.HasPrefix(src.Main, "./") || strings.Contains(src.Main, "..") {
		return nil, fmt.Errorf("plugin.json main must be a relative package path under the module, got %q", src.Main)
	}
	return &src, nil
}

// readModulePath reads the demo module's declared path from go.mod, the one
// owner of its import identity, for the linker version stamp.
func readModulePath(dir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.TrimSpace(rest), nil
		}
	}
	return "", fmt.Errorf("%s/go.mod declares no module path", dir)
}

// assembleManifest builds the signed install manifest. min_millivolt is
// stamped from the repository VERSION, the release identity owner, so a
// package never claims a hand-picked floor. The ABI string is accepted or
// refused by plugins.PluginManifest.Validate, the host's own boundary.
func assembleManifest(src *sourceDecl, moduleDigest, signer string, key ed25519.PrivateKey) (*plugins.PluginManifest, []byte, error) {
	manifest := &plugins.PluginManifest{
		ID:           src.ID,
		Version:      src.Version,
		ABI:          "v1",
		MinMillivolt: millivolt.Version(),
		Capabilities: src.Capabilities,
		Module:       "module.wasm",
		ModuleSHA256: moduleDigest,
		License:      src.License,
	}
	if err := manifest.Validate(); err != nil {
		return nil, nil, err
	}
	if key != nil {
		manifest.Signer = signer
		manifest.Signature = hex.EncodeToString(ed25519.Sign(key, manifest.SigningPayload()))
		if err := manifest.Validate(); err != nil {
			return nil, nil, err
		}
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return manifest, append(raw, '\n'), nil
}

// writeArchive packages exactly manifest.json and module.wasm, the entry
// names internal/plugins/archive.go accepts. Determinism is deliberate:
// fixed entry order, the ZIP epoch timestamp and fixed modes make two runs
// over identical inputs byte-identical, which the reproducibility gate
// compares. ReadPackage revalidates every shape rule on the produced bytes.
func writeArchive(manifestBytes, module []byte) ([]byte, error) {
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{"manifest.json", manifestBytes},
		{"module.wasm", module},
	} {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		header.SetModTime(time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC))
		header.SetMode(0o644)
		part, err := writer.CreateHeader(header)
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(entry.data); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// loadKey accepts a raw 32-byte seed or a raw 64-byte ed25519 private key.
func loadKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(raw), nil
	default:
		return nil, fmt.Errorf("key file %s must hold a %d-byte seed or a %d-byte private key, got %d bytes",
			path, ed25519.SeedSize, ed25519.PrivateKeySize, len(raw))
	}
}

// saveKeySeed persists the scratch key seed with private permissions so a
// later run can reproduce the exact signed archive.
func saveKeySeed(path string, key ed25519.PrivateKey) error {
	return os.WriteFile(path, key.Seed(), 0o600)
}
