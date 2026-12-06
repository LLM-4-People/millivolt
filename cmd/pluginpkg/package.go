package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
	raw, err := plugins.ReadBoundedFile(filepath.Join(dir, "plugin.json"), plugins.MaxManifestBytes)
	if err != nil {
		return nil, fmt.Errorf("plugin.json: %w", err)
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
		Module:       plugins.PackageModuleName,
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
