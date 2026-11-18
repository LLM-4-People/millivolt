package plugins

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging"
)

// rulePackSigningPrefix domain-separates rule-pack signatures from module
// manifest signatures: a module signature can never be replayed as a pack
// signature, and the pack filename in the payload binds a signature to one
// exact file, not to any file with the same bytes.
const rulePackSigningPrefix = "millivolt-rulepack:"

// rulePackSignature is the sidecar document stored beside a rule pack as
// <pack filename>.sig: {"signer":"<id>","signature":"<128 lowercase hex>"}.
// It decodes through the same strict adminjson boundary as every other
// plugin trust document.
type rulePackSignature struct {
	Signer    string `json:"signer"`
	Signature string `json:"signature"`
}

// RulePackSigningPayload is the exact byte sequence a rule-pack signer signs:
// "millivolt-rulepack:<filename>:<sha256hex of the pack bytes>". The producer
// and the verifier share this owner so the payload cannot drift.
func RulePackSigningPayload(name string, data []byte) []byte {
	sum := sha256.Sum256(data)
	return []byte(rulePackSigningPrefix + name + ":" + hex.EncodeToString(sum[:]))
}

// RulePackVerifier adapts the trust owner to config.PackVerifier so rule
// packs pass the same trust policy as modules: with a configured trust store
// every pack needs a valid sidecar signature bound to its exact bytes; an
// empty trust store is the documented development mode and leaves unsigned
// packs loadable. config.ApplyRulePacks separately refuses a nil verifier
// whenever plugin_trust_file is set, so a configured trust can never be
// silently skipped. dir is the rule-pack directory the merge reads.
func (t *Trust) RulePackVerifier(dir string) config.PackVerifier {
	return func(name string, data []byte) error {
		if !t.Configured() {
			return nil
		}
		raw, err := readBoundedFile(filepath.Join(dir, name+".sig"), maxTrustBytes)
		if err != nil {
			return packRefusal(name, fmt.Errorf("unsigned but plugin trust is configured: %w", err))
		}
		var sidecar rulePackSignature
		if err := adminjson.Unmarshal(raw, &sidecar); err != nil {
			return packRefusal(name, fmt.Errorf("signature sidecar: %w", err))
		}
		key, ok := t.keys[sidecar.Signer]
		if !ok {
			return packRefusal(name, fmt.Errorf("signer %q is not trusted", sidecar.Signer))
		}
		sig, err := hex.DecodeString(sidecar.Signature)
		if err != nil || len(sig) != ed25519.SignatureSize || strings.ToLower(sidecar.Signature) != sidecar.Signature {
			return packRefusal(name, fmt.Errorf("signature is malformed"))
		}
		if !ed25519.Verify(key, RulePackSigningPayload(name, data), sig) {
			return packRefusal(name, fmt.Errorf("signature is invalid"))
		}
		return nil
	}
}

// packRefusal logs one pack verification failure with the pack identity and
// the reason, never key material, and returns the error for the merge gate.
func packRefusal(name string, err error) error {
	logging.Printf("", "plugin trust: rule pack %q: %v", name, err)
	return err
}
