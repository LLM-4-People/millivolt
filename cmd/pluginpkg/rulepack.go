package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

// rulePackSidecar is the producer's view of the <pack filename>.sig document
// the core verifier decodes: {"signer":"<id>","signature":"<128 lowercase
// hex>"}. The round-trip through Trust.RulePackVerifier below proves the
// shape against the real decoder before anything is written, so the producer
// cannot drift from the trust boundary (M9).
type rulePackSidecar struct {
	Signer    string `json:"signer"`
	Signature string `json:"signature"`
}

// runRulePack signs one rule pack in place. The payload is the shared
// domain-separated owner (plugins.RulePackSigningPayload), the read is bounded
// by the same cap the boot merge enforces, and the sidecar is verified through
// the real core trust boundary before it is written beside the pack. The
// stdout summary carries the public key for the operator trust file.
func runRulePack(path, keyPath, saveKey, signer string, stdout io.Writer) error {
	name := filepath.Base(path)
	if ext := strings.ToLower(filepath.Ext(name)); ext != ".yaml" && ext != ".yml" {
		return fmt.Errorf("rule pack %q must be a .yaml or .yml file the merge will read", name)
	}
	data, err := plugins.ReadBoundedFile(path, config.RulePackMaxBytes)
	if err != nil {
		return fmt.Errorf("rule pack: %w", err)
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
	pub := key.Public().(ed25519.PublicKey)
	sidecar := rulePackSidecar{
		Signer:    signer,
		Signature: hex.EncodeToString(ed25519.Sign(key, plugins.RulePackSigningPayload(name, data))),
	}
	raw, err := json.MarshalIndent(sidecar, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	// Verify through the real core host before writing, the package flow's
	// discipline: stage the sidecar privately, load a trust document naming
	// this signer's public key (LoadTrust owns the signer id grammar), and
	// run the same verifier the boot merge applies to the exact pack bytes.
	staging, err := os.MkdirTemp("", "millivolt-rulepack-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := os.WriteFile(filepath.Join(staging, name+".sig"), raw, 0o600); err != nil {
		return err
	}
	trustRaw, err := json.Marshal(map[string]any{
		"keys": []map[string]string{{"id": signer, "ed25519_public": hex.EncodeToString(pub)}},
	})
	if err != nil {
		return err
	}
	trustPath := filepath.Join(staging, "trust.json")
	if err := os.WriteFile(trustPath, trustRaw, 0o600); err != nil {
		return err
	}
	trust, err := plugins.LoadTrust(trustPath)
	if err != nil {
		return fmt.Errorf("signer: %w", err)
	}
	if err := trust.RulePackVerifier(staging)(name, data); err != nil {
		return fmt.Errorf("rule pack verification refused: %w", err)
	}

	sidecarPath := path + ".sig"
	if err := os.WriteFile(sidecarPath, raw, 0o644); err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	summary := map[string]any{
		"pack":           path,
		"sidecar":        sidecarPath,
		"signer":         signer,
		"ed25519_public": hex.EncodeToString(pub),
		"pack_sha256":    hex.EncodeToString(sum[:]),
	}
	encoded, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, string(encoded))
	return nil
}
