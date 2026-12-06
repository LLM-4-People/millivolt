package plugins

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
)

// requireNeutralExternalText asserts no raw C0/DEL byte survives in text that
// reached (or is about to reach) a host log, stderr or audit sink: a forged
// audit shape can then never become a physical line (R2-C1, R3-C2). The one
// check owner every external-text regression shares.
func requireNeutralExternalText(t *testing.T, text string) {
	t.Helper()
	for i := 0; i < len(guestControlBytes); i++ {
		if strings.ContainsRune(text, rune(guestControlBytes[i])) {
			t.Fatalf("raw control byte %#x survives in external text: %q", guestControlBytes[i], text)
		}
	}
}

func writeRulePack(t *testing.T, dir, name, body string) []byte {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return []byte(body)
}

// signRulePack writes the <pack>.sig sidecar for the exact pack bytes.
func signRulePack(t *testing.T, dir, name string, data []byte, signer string, key ed25519.PrivateKey) {
	t.Helper()
	sidecar := rulePackSignature{
		Signer:    signer,
		Signature: hex.EncodeToString(ed25519.Sign(key, RulePackSigningPayload(name, data))),
	}
	raw, err := json.Marshal(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".sig"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeRawSidecar(t *testing.T, dir, name, raw string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".sig"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

// packBase builds the operator config for a pack directory with a configured
// trust file, the shape W4 wires at boot and on reload.
func packBase(dir, trustPath string) *config.Config {
	base := config.Default()
	base.PluginsEnabled = true
	base.PluginDir = dir
	base.PluginTrustFile = trustPath
	return base
}

// packTrust writes the operator trust file in its own directory, outside the
// plugin directory. The placement gate refuses a trust file co-located with
// attacker-writable plugin entries (H1), so the pack fixtures model the
// supported layout: trust beside the operator config, packs in plugin_dir.
func packTrust(t *testing.T, signer string, pub ed25519.PublicKey) string {
	t.Helper()
	return writeTrust(t, t.TempDir(), signer, pub)
}

func TestRulePackSigningPayloadShape(t *testing.T) {
	data := []byte("model_rules: []\n")
	got := string(RulePackSigningPayload("a.yaml", data))
	if !strings.HasPrefix(got, "millivolt-rulepack:a.yaml:") {
		t.Fatalf("payload %q lacks the domain-separated prefix and filename", got)
	}
	digest := strings.TrimPrefix(got, "millivolt-rulepack:a.yaml:")
	if len(digest) != 64 || strings.ToLower(digest) != digest {
		t.Fatalf("payload digest %q is not 64 lowercase hex characters", digest)
	}
	// The filename is signature-bound: the same bytes under another name
	// produce a different payload.
	if string(RulePackSigningPayload("b.yaml", data)) == got {
		t.Fatal("payload does not bind the pack filename")
	}
}

// TestRulePackVerifierSignedPackAccepted is the positive trust path: a pack
// with a valid sidecar merges and stamps its origins.
func TestRulePackVerifierSignedPackAccepted(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trustPath := packTrust(t, "release", pub)
	trust, err := LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	body := writeRulePack(t, dir, "pack.yaml", "model_rules:\n  - mode: lower\n")
	signRulePack(t, dir, "pack.yaml", body, "release", priv)

	merged, origins, err := config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
	if err != nil {
		t.Fatalf("signed pack refused: %v", err)
	}
	if len(merged.ModelRules) != len(config.Default().ModelRules)+1 {
		t.Fatalf("model_rules = %d, want the pack rule appended", len(merged.ModelRules))
	}
	if len(origins) != 1 || origins[0].File != "pack.yaml" {
		t.Fatalf("origins = %+v", origins)
	}
}

// TestRulePackVerifierUnsignedRefused is the R1-11 regression: with trust
// configured, a pack without a sidecar must fail closed. The PR-style apply
// merged it regardless of the trust file.
func TestRulePackVerifierUnsignedRefused(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trustPath := packTrust(t, "release", pub)
	trust, err := LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	writeRulePack(t, dir, "pack.yaml", "model_rules:\n  - mode: lower\n")
	cfg, origins, err := config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
	if err == nil {
		t.Fatalf("unsigned pack merged under configured trust: %+v", cfg)
	}
	if cfg != nil || origins != nil {
		t.Fatalf("refused merge returned data: %+v %+v", cfg, origins)
	}
	if !strings.Contains(err.Error(), "unsigned") || !strings.Contains(err.Error(), `rule pack "pack.yaml"`) {
		t.Fatalf("error %q must name the pack and the unsigned refusal", err)
	}
}

// TestRulePackVerifierTamperedPackRefused pins the digest binding: changed
// pack bytes under the original sidecar fail verification.
func TestRulePackVerifierTamperedPackRefused(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trustPath := packTrust(t, "release", pub)
	trust, err := LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	body := writeRulePack(t, dir, "pack.yaml", "model_rules:\n  - mode: lower\n")
	signRulePack(t, dir, "pack.yaml", body, "release", priv)
	// Tamper: an extra traffic-affecting rule the signer never approved.
	writeRulePack(t, dir, "pack.yaml", "model_rules:\n  - mode: lower\n  - mode: exact\n    from: a\n    to: b\n")
	_, _, err = config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
	if err == nil || !strings.Contains(err.Error(), "signature is invalid") {
		t.Fatalf("tampered pack = %v, want the signature refusal", err)
	}
}

// TestRulePackVerifierWrongSignerRefused covers both wrong-signer shapes: an
// untrusted signer id, and a trusted id backed by the wrong private key.
func TestRulePackVerifierWrongSignerRefused(t *testing.T) {
	pubA, privA, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, privB, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trustPath := packTrust(t, "release", pubA)
	trust, err := LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	body := writeRulePack(t, dir, "pack.yaml", "model_rules: []\n")

	signRulePack(t, dir, "pack.yaml", body, "intruder", privB)
	_, _, err = config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
	if err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("untrusted signer = %v, want the signer refusal", err)
	}

	signRulePack(t, dir, "pack.yaml", body, "release", privB)
	_, _, err = config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
	if err == nil || !strings.Contains(err.Error(), "signature is invalid") {
		t.Fatalf("wrong key under a trusted signer = %v, want the signature refusal", err)
	}

	// A sidecar copied from another filename never verifies: the payload
	// binds the name.
	signRulePack(t, dir, "pack.yaml", body, "release", privA)
	writeRulePack(t, dir, "other.yaml", "model_rules: []\n")
	sidecar, err := os.ReadFile(filepath.Join(dir, "pack.yaml.sig"))
	if err != nil {
		t.Fatal(err)
	}
	writeRawSidecar(t, dir, "other.yaml", string(sidecar))
	_, _, err = config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
	if err == nil || !strings.Contains(err.Error(), `rule pack "other.yaml"`) {
		t.Fatalf("replayed sidecar = %v, want the other pack named", err)
	}
}

// TestRulePackVerifierMalformedSidecar drives the sidecar's strict boundary.
func TestRulePackVerifierMalformedSidecar(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trustPath := packTrust(t, "release", pub)
	trust, err := LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	body := writeRulePack(t, dir, "pack.yaml", "model_rules: []\n")
	validSig := hex.EncodeToString(ed25519.Sign(priv, RulePackSigningPayload("pack.yaml", body)))
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"missing signature", `{"signer":"release"}`, "malformed"},
		{"missing signer", `{"signature":"` + validSig + `"}`, "not trusted"},
		{"unknown field", `{"signer":"release","signature":"` + validSig + `","extra":true}`, "unknown field"},
		{"duplicate key", `{"signer":"release","signer":"release","signature":"` + validSig + `"}`, "duplicate JSON key"},
		{"trailing json", `{"signer":"release","signature":"` + validSig + `"` + "}{}}", "exactly one JSON object"},
		{"non hex signature", `{"signer":"release","signature":"` + strings.Repeat("z", 128) + `"}`, "malformed"},
		{"uppercase signature", `{"signer":"release","signature":"` + strings.ToUpper(validSig) + `"}`, "malformed"},
		{"short signature", `{"signer":"release","signature":"` + validSig[:127] + `"}`, "malformed"},
		{"empty", "", "signature sidecar"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			writeRawSidecar(t, dir, "pack.yaml", test.raw)
			_, _, err := config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("sidecar %s = %v, want substring %q", test.name, err, test.want)
			}
		})
	}
}

// TestRulePackVerifierDevMode pins the development-mode parity with modules:
// no trust file (or a nil trust) leaves unsigned packs loadable through the
// same adapter. A configured zero-key trust file is refused at load, so the
// pack path can never fail open beside the module path (H2).
func TestRulePackVerifierDevMode(t *testing.T) {
	dir := t.TempDir()
	writeRulePack(t, dir, "pack.yaml", "model_rules:\n  - mode: lower\n")
	base := packBase(dir, "")
	devTrust, err := LoadTrust("")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := config.ApplyRulePacks(base, devTrust.RulePackVerifier(dir)); err != nil {
		t.Fatalf("dev-mode pack refused with no trust file: %v", err)
	}
	var nilTrust *Trust
	if _, _, err := config.ApplyRulePacks(base, nilTrust.RulePackVerifier(dir)); err != nil {
		t.Fatalf("dev-mode pack refused with a nil trust: %v", err)
	}
	if _, err := LoadTrust(writeTrustDocument(t, `{"keys":[]}`)); err == nil || !strings.Contains(err.Error(), "at least one key") {
		t.Fatalf("configured zero-key trust file accepted on the pack path: %v", err)
	}
}

// TestRulePackVerifierMultiplePacks pins the all-or-nothing policy across a
// directory: one unsigned pack fails the whole merge even when its neighbour
// is validly signed.
func TestRulePackVerifierMultiplePacks(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trustPath := packTrust(t, "release", pub)
	trust, err := LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	signed := writeRulePack(t, dir, "a.yaml", "model_rules:\n  - mode: lower\n")
	signRulePack(t, dir, "a.yaml", signed, "release", priv)
	writeRulePack(t, dir, "b.yaml", "provider_aliases:\n  old.example: new.example\n")
	_, _, err = config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
	if err == nil || !strings.Contains(err.Error(), `rule pack "b.yaml"`) {
		t.Fatalf("mixed directory = %v, want the unsigned pack named", err)
	}
	// Sign the second pack too: both merge in sorted order.
	second := writeRulePack(t, dir, "b.yaml", "provider_aliases:\n  old.example: new.example\n")
	signRulePack(t, dir, "b.yaml", second, "release", priv)
	merged, origins, err := config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
	if err != nil {
		t.Fatalf("fully signed directory refused: %v", err)
	}
	if len(origins) != 2 || origins[0].File != "a.yaml" || origins[1].File != "b.yaml" {
		t.Fatalf("origins = %+v", origins)
	}
	if merged.ProviderAliases["old.example"] != "new.example" {
		t.Fatalf("aliases = %+v", merged.ProviderAliases)
	}
}

// TestRulePackRefusalCannotForgeAuditLines is the R3-C2 regression, arm 1
// (ported from the security sandbox with neutral fixtures): trust configured,
// a planted regular pack file whose NAME carries a newline and a forged
// operator-action audit shape, no .sig sidecar. The refusal is deterministic
// (missing sidecar) and needs only plugin-dir write access, no signing
// capability. Both sinks must stay neutral: the trustRefusal log line and the
// returned ApplyRulePacks error (boot log.Fatalf / reload logging.Printf)
// carry no raw C0/DEL, so the forged shape can never become a physical audit
// line, while the refusal stays fail-closed and the diagnostic survives
// escaped.
func TestRulePackRefusalCannotForgeAuditLines(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trustPath := packTrust(t, "release", pub)
	trust, err := LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	forged := "x\naudit: plugin_install outcome=\"ok\" id=\"backdoor\" #"
	writeRulePack(t, dir, forged+".yaml", "model_rules: []\n")
	cfg, origins, err := config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
	if err == nil {
		t.Fatal("expected a fail-closed rule-pack refusal")
	}
	if cfg != nil || origins != nil {
		t.Fatalf("refused merge returned data: %+v %+v", cfg, origins)
	}
	requireNeutralExternalText(t, err.Error())
	if !strings.Contains(err.Error(), "unsigned") || !strings.Contains(err.Error(), `x\naudit:`) {
		t.Fatalf("refusal lost the escaped diagnostic content: %q", err.Error())
	}
	captured := logs.String()
	if strings.Contains(captured, "\naudit: plugin_install") {
		t.Fatalf("trust refusal forged a physical audit-shaped log line: %q", captured)
	}
	if !strings.Contains(captured, `x\naudit:`) {
		t.Fatalf("trust refusal log lost the escaped diagnostic: %q", captured)
	}
	// The whole refusal is one physical line: the host's own trailing
	// newline is the only one external text cannot multiply.
	if n := strings.Count(captured, "\n"); n != 1 {
		t.Fatalf("trust refusal spans %d physical lines, want 1: %q", n, captured)
	}
}

// TestRulePackYamlValueCannotForgeAuditLines is the R3-C2 regression, arm 2
// (ported from the security sandbox): a VALIDLY SIGNED pack whose
// double-quoted YAML scalar decodes to a value starting with a newline and a
// forged audit shape, typed against a nested list field
// (providers.<label>.cost_keys). Verification passes; yaml.v3's TypeError
// embeds the decoded scalar raw in backticks, so the parse refusal must be
// neutralized at the apply boundary before it reaches the boot/reload sinks.
// The same refusal is reachable unsigned in development mode.
func TestRulePackYamlValueCannotForgeAuditLines(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trustPath := packTrust(t, "release", pub)
	trust, err := LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	name := "signed.yaml"
	body := "providers:\n  evil:\n    cost_keys: \"\\naudit: plugin_install outcome=\\\"ok\\\" id=\\\"backdoor\\\" #\"\n"
	writeRulePack(t, dir, name, body)
	signRulePack(t, dir, name, []byte(body), "release", priv)
	cfg, origins, err := config.ApplyRulePacks(packBase(dir, trustPath), trust.RulePackVerifier(dir))
	if err == nil {
		t.Fatal("expected a fail-closed YAML value refusal")
	}
	if cfg != nil || origins != nil {
		t.Fatalf("refused merge returned data: %+v %+v", cfg, origins)
	}
	requireNeutralExternalText(t, err.Error())
	// yaml.v3 truncates long values to value[:7]+"...": the leading newline
	// plus "audit:" still splits a raw sink line, so the escaped spelling
	// must carry the diagnostic instead.
	if !strings.Contains(err.Error(), `\naudit:`) {
		t.Fatalf("YAML refusal lost the escaped diagnostic content: %q", err.Error())
	}
}
