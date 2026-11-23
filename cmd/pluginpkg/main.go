// Command pluginpkg is the one producer of installable plugin packages: it
// builds a demo's WASI guest, stamps the manifest from the repository
// release identity, signs it with ed25519, packages manifest.json and
// module.wasm within the archive owner's bounds, and verifies the result
// through the real core host before writing anything. It also signs rule-pack
// sidecars (-rulepack) and provisions scoped MCP credential entries
// (-credential) through the same core trust and loader boundaries (M9).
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
//	go run ./cmd/pluginpkg -rulepack packs/overrides.yaml -key operator.key -signer release
//	printf '%s' "$PLUGIN_TOKEN" | go run ./cmd/pluginpkg -credential analyzer -scopes read:metrics,read:records
//
// The three modes are mutually exclusive. -dir builds, signs, packages and
// verifies one module archive; -rulepack signs one rule pack in place and
// writes its <name>.sig sidecar beside it; -credential provisions one scoped
// MCP credential entry from a raw token read on stdin. Without -key a scratch
// development key is generated; -save-key persists its seed so a second run
// can reproduce the exact signature. The summary on stdout carries the public
// key for the operator trust file.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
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
	rulepack := flag.String("rulepack", "", "sign one .yaml/.yml rule pack and write its <name>.sig sidecar beside it")
	credential := flag.String("credential", "", "provision one scoped credential entry with this id; the raw token is read from stdin")
	scopes := flag.String("scopes", "", "comma-separated MCP capability scopes for -credential")
	flag.Parse()
	opts := producerOptions{
		dir: *dir, out: *out, keyPath: *keyPath, saveKey: *saveKey, signer: *signer,
		rulepack: *rulepack, credential: *credential, scopes: *scopes,
	}
	// -signer defaults to a non-empty "dev", so only flag.Visit distinguishes an
	// explicit -signer from the default; -credential refuses the foreign flag
	// instead of silently ignoring it (V-P8-2).
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "signer" {
			opts.signerSet = true
		}
	})
	if err := dispatch(opts, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "pluginpkg:", err)
		os.Exit(1)
	}
}

// producerOptions carries every producer flag. The modes are mutually
// exclusive and each mode refuses the flags that belong to another, so a
// mistaken combination is a named refusal instead of a silent no-op (M9).
type producerOptions struct {
	dir, out, keyPath, saveKey, signer string
	rulepack, credential, scopes       string
	// signerSet records an explicit -signer (flag.Visit): the default "dev" is
	// non-empty, so the value alone cannot distinguish it from a foreign flag.
	signerSet bool
}

func dispatch(opts producerOptions, stdin io.Reader, stdout io.Writer) error {
	modes := 0
	for _, set := range []bool{opts.dir != "", opts.rulepack != "", opts.credential != ""} {
		if set {
			modes++
		}
	}
	if modes != 1 {
		return fmt.Errorf("exactly one of -dir, -rulepack or -credential is required")
	}
	switch {
	case opts.dir != "":
		if opts.scopes != "" {
			return fmt.Errorf("-scopes belongs to -credential")
		}
		return run(opts.dir, opts.out, opts.keyPath, opts.saveKey, opts.signer)
	case opts.rulepack != "":
		if opts.out != "" {
			return fmt.Errorf("-out belongs to -dir; the sidecar is written beside the pack")
		}
		if opts.scopes != "" {
			return fmt.Errorf("-scopes belongs to -credential")
		}
		return runRulePack(opts.rulepack, opts.keyPath, opts.saveKey, opts.signer, stdout)
	default:
		if opts.out != "" || opts.keyPath != "" || opts.saveKey != "" {
			return fmt.Errorf("-out, -key and -save-key belong to the signing modes")
		}
		if opts.signerSet {
			return fmt.Errorf("-signer belongs to the signing modes")
		}
		return runCredential(opts.credential, opts.scopes, stdin, stdout)
	}
}

// signingKey is the one key lifecycle for both signing modes: an explicit
// key file loads through loadKey, otherwise a scratch development key is
// generated. saveKeySeed persists the scratch seed when asked.
func signingKey(keyPath string) (ed25519.PrivateKey, error) {
	if keyPath != "" {
		return loadKey(keyPath)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	return key, err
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

	key, err := signingKey(keyPath)
	if err != nil {
		return err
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
