package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/mcp"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

// TestProducerModeExclusivity drives the one dispatch owner: exactly one mode
// is required, and a flag that belongs to another mode is a named refusal,
// never a silent no-op (M9).
func TestProducerModeExclusivity(t *testing.T) {
	cases := []struct {
		name string
		opts producerOptions
	}{
		{"no mode", producerOptions{}},
		{"dir and rulepack", producerOptions{dir: "demo", rulepack: "pack.yaml"}},
		{"dir and credential", producerOptions{dir: "demo", credential: "analyzer"}},
		{"rulepack and credential", producerOptions{rulepack: "pack.yaml", credential: "analyzer"}},
		{"all three", producerOptions{dir: "demo", rulepack: "pack.yaml", credential: "analyzer"}},
		{"scopes with dir", producerOptions{dir: "demo", scopes: "read:metrics"}},
		{"scopes with rulepack", producerOptions{rulepack: "pack.yaml", scopes: "read:metrics"}},
		{"out with rulepack", producerOptions{rulepack: "pack.yaml", out: "out"}},
		{"out with credential", producerOptions{credential: "analyzer", scopes: "read:metrics", out: "out"}},
		{"key with credential", producerOptions{credential: "analyzer", scopes: "read:metrics", keyPath: "key"}},
		{"save-key with credential", producerOptions{credential: "analyzer", scopes: "read:metrics", saveKey: "key"}},
		{"signer with credential", producerOptions{credential: "analyzer", scopes: "read:metrics", signer: "release", signerSet: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := dispatch(tc.opts, strings.NewReader(""), &bytes.Buffer{}); err == nil {
				t.Fatal("invalid mode combination accepted")
			}
		})
	}
}

// TestRulePackModeSignsAVerifiableSidecar is the M9 positive contract: the
// producer's sidecar is accepted by the real core verifier (Trust.
// RulePackVerifier) over the exact pack bytes, the summary carries the public
// key for the trust file, and a saved seed reproduces the identical sidecar.
func TestRulePackModeSignsAVerifiableSidecar(t *testing.T) {
	dir := t.TempDir()
	packPath := filepath.Join(dir, "pack.yaml")
	body := []byte("model_rules:\n  - mode: lower\n")
	if err := os.WriteFile(packPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "operator.key")
	var out bytes.Buffer
	if err := runRulePack(packPath, "", keyPath, "release", &out); err != nil {
		t.Fatal(err)
	}
	var summary struct {
		Pack          string `json:"pack"`
		Sidecar       string `json:"sidecar"`
		Signer        string `json:"signer"`
		Ed25519Public string `json:"ed25519_public"`
		PackSHA256    string `json:"pack_sha256"`
	}
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Pack != packPath || summary.Sidecar != packPath+".sig" || summary.Signer != "release" {
		t.Fatalf("summary = %+v", summary)
	}
	if len(summary.Ed25519Public) != 64 || len(summary.PackSHA256) != 64 {
		t.Fatalf("summary digests = %+v", summary)
	}
	raw, err := os.ReadFile(packPath + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	trustPath := writeTemp(t, "trust.json", []byte(
		`{"keys":[{"id":"release","ed25519_public":"`+summary.Ed25519Public+`"}]}`))
	trust, err := plugins.LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := trust.RulePackVerifier(dir)("pack.yaml", body); err != nil {
		t.Fatalf("core verifier refused the produced sidecar: %v", err)
	}
	// The signature binds the exact bytes: tampered pack content is refused.
	if err := trust.RulePackVerifier(dir)("pack.yaml", append(append([]byte(nil), body...), 'x')); err == nil {
		t.Fatal("verifier accepted tampered pack bytes")
	}
	// The saved seed reproduces the identical sidecar bytes.
	if err := runRulePack(packPath, keyPath, "", "release", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	again, err := os.ReadFile(packPath + ".sig")
	if err != nil || !bytes.Equal(raw, again) {
		t.Fatalf("saved seed did not reproduce the sidecar: %v", err)
	}
}

func TestRulePackModeRefusals(t *testing.T) {
	dir := t.TempDir()
	packPath := filepath.Join(dir, "pack.yaml")
	if err := os.WriteFile(packPath, []byte("model_rules: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oversized := filepath.Join(dir, "big.yaml")
	if err := os.WriteFile(oversized, bytes.Repeat([]byte("a"), config.RulePackMaxBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		path   string
		signer string
		want   string
	}{
		{"wrong suffix", filepath.Join(dir, "pack.txt"), "release", ".yaml or .yml"},
		{"missing file", filepath.Join(dir, "absent.yaml"), "release", "rule pack"},
		{"oversized", oversized, "release", "byte cap"},
		{"directory", dir, "release", "rule pack"},
		{"invalid signer", packPath, "Bad Signer", "signer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := runRulePack(tc.path, "", "", tc.signer, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
	// A refused run writes no sidecar beside the pack.
	if _, err := os.Stat(packPath + ".sig"); !os.IsNotExist(err) {
		t.Fatalf("refused runs left a sidecar: %v", err)
	}
}

// TestCredentialModeRoundTripsTheBootLoader is the M9 positive contract: the
// emitted entry loads through plugins.LoadCredentials and authenticates the
// exact token with the requested scopes; the raw token never reaches stdout.
func TestCredentialModeRoundTripsTheBootLoader(t *testing.T) {
	token := "scoped-credential-token-0123456789"
	var out bytes.Buffer
	if err := runCredential("analyzer", "read:metrics,read:records", strings.NewReader(token+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), token) {
		t.Fatal("the raw token reached stdout")
	}
	var entry credentialEntry
	if err := json.Unmarshal(out.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	if entry.ID != "analyzer" || len(entry.Scopes) != 2 {
		t.Fatalf("entry = %+v", entry)
	}
	path := writeTemp(t, "credentials.json", []byte(`{"credentials":[`+out.String()+`]}`))
	store, err := plugins.LoadCredentials(path)
	if err != nil {
		t.Fatalf("boot loader refused the emitted entry: %v", err)
	}
	scopes, ok := store.Lookup(token)
	if !ok || !scopes.Allows(mcp.CapabilityMetrics) || !scopes.Allows(mcp.CapabilityRecords) {
		t.Fatalf("Lookup = %v ok=%v, want the requested scopes", scopes.Strings(), ok)
	}
	if _, ok := store.Lookup("wrong-token"); ok {
		t.Fatal("a different token authenticated")
	}
}

func TestCredentialModeRefusals(t *testing.T) {
	validToken := "scoped-credential-token-0123456789"
	cases := []struct {
		name   string
		id     string
		scopes string
		stdin  string
		want   string
	}{
		{"empty id", "", "read:metrics", validToken, "credential id"},
		{"whitespace id", "bad id", "read:metrics", validToken, "boot loader"},
		{"empty scopes", "analyzer", "", validToken, "-scopes"},
		{"unknown scope", "analyzer", "read:everything", validToken, "unknown capability"},
		{"guest capability scope", "analyzer", "declare_tool", validToken, "unknown capability"},
		{"empty stdin", "analyzer", "read:metrics", "", "token"},
		{"short token", "analyzer", "read:metrics", "short", "token"},
		{"oversized token", "analyzer", "read:metrics", strings.Repeat("a", mcp.OperatorTokenMaxLen+1), "token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := runCredential(tc.id, tc.scopes, strings.NewReader(tc.stdin), &out)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
			if out.Len() != 0 {
				t.Fatalf("refused run emitted %q", out.String())
			}
		})
	}
}

// TestCredentialModeNormalizesInput pins the input ergonomics: one trailing
// CRLF or LF is stripped so echo pipelines hash the presented token, and
// scope spellings are trimmed to the closed vocabulary's exact forms.
func TestCredentialModeNormalizesInput(t *testing.T) {
	token := "scoped-credential-token-0123456789"
	for _, suffix := range []string{"\n", "\r\n"} {
		var out bytes.Buffer
		if err := runCredential("analyzer", "read:metrics, read:records", strings.NewReader(token+suffix), &out); err != nil {
			t.Fatal(err)
		}
		var entry credentialEntry
		if err := json.Unmarshal(out.Bytes(), &entry); err != nil {
			t.Fatal(err)
		}
		if strings.Join(entry.Scopes, ",") != "read:metrics,read:records" {
			t.Fatalf("scopes = %v, want the trimmed spellings", entry.Scopes)
		}
		path := writeTemp(t, "credentials.json", []byte(`{"credentials":[`+out.String()+`]}`))
		store, err := plugins.LoadCredentials(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := store.Lookup(token); !ok {
			t.Fatalf("suffix %q changed the hashed token", suffix)
		}
	}
}

// TestCredentialRefusesOverBandInput is the V-P8-1 regression: the stdin read
// window must not silently truncate input past a band-maximum token plus one
// trailing CRLF. The CRLF edge (512-byte token + CRLF + extra) once filled the
// old 514-byte window exactly, normalized into the band, and provisioned the
// prefix while the extra bytes were never read; the LF asymmetry already
// refused. Both edges and the over/under-band inputs are refused now, and the
// band-edge inputs still load.
func TestCredentialRefusesOverBandInput(t *testing.T) {
	max := strings.Repeat("a", mcp.OperatorTokenMaxLen)
	for _, stdin := range []string{max, max + "\n", max + "\r\n"} {
		var out bytes.Buffer
		if err := runCredential("analyzer", "read:metrics", strings.NewReader(stdin), &out); err != nil {
			t.Fatalf("band-edge stdin len %d refused: %v", len(stdin), err)
		}
	}
	for _, stdin := range []string{
		strings.Repeat("a", mcp.OperatorTokenMaxLen+1),
		max + "\n" + "x",
		max + "\r\n" + "x",
		max + "\r\nSECOND-LINE-SECRET",
		strings.Repeat("a", mcp.OperatorTokenMinLen-1),
	} {
		var out bytes.Buffer
		if err := runCredential("analyzer", "read:metrics", strings.NewReader(stdin), &out); err == nil {
			t.Fatalf("over-band/extra stdin len %d accepted", len(stdin))
		}
		if out.Len() != 0 {
			t.Fatalf("refused stdin len %d emitted %q", len(stdin), out.String())
		}
	}
}
