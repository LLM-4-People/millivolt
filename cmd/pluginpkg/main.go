// Command pluginpkg is the one producer of installable plugin packages: it
// builds a demo's WASI guest, stamps the manifest from the repository
// release identity, signs it with ed25519, packages manifest.json and
// module.wasm within the archive owner's bounds, and verifies the result
// through the real core host before writing anything.
//
// Go owns this flow because the standard library provides ed25519 and the
// root module already owns the manifest, archive, trust and runtime
// boundaries a package must satisfy; a Python producer would need a
// third-party crypto dependency and a second copy of every format rule.
//
// Usage, from the repository root:
//
//	go run ./cmd/pluginpkg -dir demo-plugins/dashboard-focus -out /tmp/packages
//	go run ./cmd/pluginpkg -dir demo-plugins/dashboard-focus -out /tmp/packages \
//	  -key operator.key -signer release
//
// Without -key a scratch development key is generated; -save-key persists
// its seed so a second run can reproduce the exact archive. The summary on
// stdout carries the public key for the operator trust file.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/LLM-4-People/millivolt/internal/plugins"
)

func main() {
	dir := flag.String("dir", "", "demo module directory containing plugin.json")
	out := flag.String("out", "", "output directory for the .mvplugin archive")
	keyPath := flag.String("key", "", "ed25519 private key file (32-byte seed or 64-byte key); omit for a scratch dev key")
	saveKey := flag.String("save-key", "", "write the generated scratch key seed to this path")
	signer := flag.String("signer", "dev", "signer identity recorded in the manifest and trust file")
	flag.Parse()
	if err := run(*dir, *out, *keyPath, *saveKey, *signer); err != nil {
		fmt.Fprintln(os.Stderr, "pluginpkg:", err)
		os.Exit(1)
	}
}

func run(dir, out, keyPath, saveKey, signer string) error {
	if dir == "" || out == "" {
		return fmt.Errorf("-dir and -out are required")
	}
	src, err := loadSource(dir)
	if err != nil {
		return err
	}
	modulePath, err := readModulePath(dir)
	if err != nil {
		return err
	}

	var key ed25519.PrivateKey
	if keyPath != "" {
		key, err = loadKey(keyPath)
		if err != nil {
			return err
		}
	} else {
		_, key, err = ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
	}
	if saveKey != "" {
		if err := saveKeySeed(saveKey, key); err != nil {
			return err
		}
	}

	staging, err := os.MkdirTemp("", "millivolt-pluginpkg-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	wasmPath := filepath.Join(staging, plugins.PackageModuleName)
	if err := buildGuest(dir, src.Main, wasmPath, modulePath, src.Version); err != nil {
		return err
	}
	module, err := os.ReadFile(wasmPath)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(module)
	digest := hex.EncodeToString(sum[:])

	manifest, manifestBytes, err := assembleManifest(src, digest, signer, key)
	if err != nil {
		return err
	}
	raw, err := plugins.WritePackage(manifestBytes, module)
	if err != nil {
		return err
	}
	if len(raw) > plugins.MaxPackageArchiveBytes {
		return fmt.Errorf("package exceeds the %d byte archive cap", plugins.MaxPackageArchiveBytes)
	}
	archiveName := plugins.PackageArchiveName(manifest.ID)
	report, err := verifyPackage(raw, archiveName, signer, key.Public().(ed25519.PublicKey), src.VerifyProvider)
	if err != nil {
		return fmt.Errorf("package verification refused: %w", err)
	}

	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	archivePath := filepath.Join(out, archiveName)
	if err := os.WriteFile(archivePath, raw, 0o644); err != nil {
		return err
	}
	archiveSum := sha256.Sum256(raw)
	summary := map[string]any{
		"id":             manifest.ID,
		"version":        manifest.Version,
		"abi":            manifest.ABI,
		"min_millivolt":  manifest.MinMillivolt,
		"signer":         manifest.Signer,
		"ed25519_public": hex.EncodeToString(key.Public().(ed25519.PublicKey)),
		"archive":        archivePath,
		"archive_sha256": hex.EncodeToString(archiveSum[:]),
		"module_sha256":  digest,
		"descriptors":    report.Descriptors,
		"failures":       report.Failures,
		"denials":        report.Denials,
	}
	encoded, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(encoded))
	return nil
}
