package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/mcp"
)

const pluginTestToken = "plugin-scoped-credential-0123456789"

func writeCredentials(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func TestLoadCredentialsAndLookup(t *testing.T) {
	path := writeCredentials(t, fmt.Sprintf(
		`{"credentials":[{"id":"analyzer","hash":%q,"scopes":["read:metrics","read:records"]}]}`,
		tokenHash(pluginTestToken),
	))
	store, err := LoadCredentials(path)
	if err != nil {
		t.Fatal(err)
	}
	if store.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", store.Len())
	}
	scopes, ok := store.Lookup(pluginTestToken)
	if !ok || len(scopes) != 2 || !scopes.Allows(mcp.CapabilityMetrics) || !scopes.Allows(mcp.CapabilityRecords) {
		t.Fatalf("Lookup scopes = %v, ok = %v", scopes.Strings(), ok)
	}
	if _, ok := store.Lookup("wrong-token"); ok {
		t.Fatal("wrong token must not authenticate")
	}
	// The returned set is a private copy: a caller cannot widen the store.
	scopes[mcp.CapabilityAdminConfig] = true
	again, _ := store.Lookup(pluginTestToken)
	if again.Allows(mcp.CapabilityAdminConfig) {
		t.Fatalf("Lookup aliases the stored scopes: %v", again.Strings())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), pluginTestToken) {
		t.Fatal("credential file must contain only a digest, never the token")
	}
}

func TestLoadCredentialsRefusesBadEntries(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"unknown capability", fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"scopes":["read:all"]}]}`, tokenHash(pluginTestToken)), "unknown capability"},
		{"bad hash", `{"credentials":[{"id":"a","hash":"xyz","scopes":["read:metrics"]}]}`, "hash must be"},
		{"uppercase hash", fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"scopes":["read:metrics"]}]}`, strings.ToUpper(tokenHash(pluginTestToken))), "hash must be"},
		{"empty scopes", fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"scopes":[]}]}`, tokenHash(pluginTestToken)), "at least one scope"},
		{"duplicate id", fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"scopes":["read:metrics"]},{"id":"a","hash":%q,"scopes":["read:metrics"]}]}`, tokenHash(pluginTestToken), tokenHash("other-token-0123456789")), "duplicate id"},
		{"duplicate hash", fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"scopes":["read:metrics"]},{"id":"b","hash":%q,"scopes":["read:metrics"]}]}`, tokenHash(pluginTestToken), tokenHash(pluginTestToken)), "duplicate hash"},
		{"empty id", fmt.Sprintf(`{"credentials":[{"id":"","hash":%q,"scopes":["read:metrics"]}]}`, tokenHash(pluginTestToken)), "invalid id"},
		{"whitespace id", fmt.Sprintf(`{"credentials":[{"id":"a b","hash":%q,"scopes":["read:metrics"]}]}`, tokenHash(pluginTestToken)), "invalid id"},
		// The help promises a whitespace-free id: every Unicode whitespace is
		// refused, not only the four ASCII spellings (R9-C10).
		{"form feed id", fmt.Sprintf(`{"credentials":[{"id":"a\fb","hash":%q,"scopes":["read:metrics"]}]}`, tokenHash(pluginTestToken)), "invalid id"},
		{"no-break space id", fmt.Sprintf(`{"credentials":[{"id":"a\u00a0b","hash":%q,"scopes":["read:metrics"]}]}`, tokenHash(pluginTestToken)), "invalid id"},
		// Two whitespace classes outside Latin-1: a fixed six-character list
		// lets both through (R10-C9).
		{"ideographic space id", fmt.Sprintf(`{"credentials":[{"id":"a\u3000b","hash":%q,"scopes":["read:metrics"]}]}`, tokenHash(pluginTestToken)), "invalid id"},
		{"line separator id", fmt.Sprintf(`{"credentials":[{"id":"a\u2028b","hash":%q,"scopes":["read:metrics"]}]}`, tokenHash(pluginTestToken)), "invalid id"},
		{"oversized id", fmt.Sprintf(`{"credentials":[{"id":%q,"hash":%q,"scopes":["read:metrics"]}]}`, strings.Repeat("a", credentialMaxIDBytes+1), tokenHash(pluginTestToken)), "invalid id"},
		{"unknown field", fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"scopes":["read:metrics"],"note":"x"}]}`, tokenHash(pluginTestToken)), "unknown field"},
		{"trailing JSON", fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"scopes":["read:metrics"]}]} {}`, tokenHash(pluginTestToken)), "exactly one JSON object"},
		{"duplicate key", fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"hash":%q,"scopes":["read:metrics"]}]}`, tokenHash(pluginTestToken), tokenHash("other-token-0123456789")), "duplicate JSON key"},
		{"no credentials", `{"credentials":[]}`, "no credentials"},
		{"missing credentials", `{}`, "no credentials"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadCredentials(writeCredentials(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadCredentials error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLoadCredentialsBoundsFile(t *testing.T) {
	path := writeCredentials(t, strings.Repeat("x", CredentialsMaxBytes+1))
	if _, err := LoadCredentials(path); err == nil || !strings.Contains(err.Error(), "byte cap") {
		t.Fatalf("LoadCredentials error = %v, want the byte cap", err)
	}
}

func TestLoadCredentialsBoundsEntries(t *testing.T) {
	var entries []string
	for i := 0; i <= CredentialsMaxEntries; i++ {
		entries = append(entries, fmt.Sprintf(`{"id":"c%d","hash":%q,"scopes":["read:metrics"]}`, i, tokenHash(fmt.Sprintf("token-%d", i))))
	}
	path := writeCredentials(t, `{"credentials":[`+strings.Join(entries, ",")+`]}`)
	if _, err := LoadCredentials(path); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("LoadCredentials error = %v, want the entry cap", err)
	}
}

func TestLoadCredentialsEmptyPathDisables(t *testing.T) {
	store, err := LoadCredentials("")
	if err != nil || store != nil {
		t.Fatalf("LoadCredentials(\"\") = %v, %v, want nil, nil", store, err)
	}
	if _, ok := store.Lookup(pluginTestToken); ok {
		t.Fatal("nil store must not authenticate")
	}
	if store.Len() != 0 {
		t.Fatal("nil store must report zero credentials")
	}
}

func TestLoadCredentialsMissingFileFails(t *testing.T) {
	if _, err := LoadCredentials(filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("a configured but missing credential file must fail the load")
	}
}

// TestCredentialVocabularyMatchesTheMCPOwner is the reconciliation contract:
// the store admits exactly the canonical MCP vocabulary, driven through the
// real load boundary for every capability the owner declares, and the load
// decision agrees with ParseCapabilities on spellings outside it. The
// interim credentialScopes list is gone; a scope cannot exist in the store
// without a consumer on the MCP boundary, and plugin:manage (no consumer)
// must fail the load.
func TestCredentialVocabularyMatchesTheMCPOwner(t *testing.T) {
	for _, capability := range mcp.Vocabulary() {
		body := fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"scopes":[%q]}]}`, tokenHash(pluginTestToken), string(capability))
		store, err := LoadCredentials(writeCredentials(t, body))
		if err != nil {
			t.Fatalf("vocabulary capability %q rejected: %v", capability, err)
		}
		scopes, ok := store.Lookup(pluginTestToken)
		if !ok || !scopes.Allows(capability) || len(scopes) != 1 {
			t.Fatalf("capability %q: Lookup = %v, ok = %v", capability, scopes.Strings(), ok)
		}
	}
	// The load boundary and the canonical parser agree on every spelling,
	// including the removed dead capability and near-miss spellings.
	for _, spelling := range []string{
		"plugin:manage", "read:all", "read:metrics ", "READ:METRICS",
		"read:metric", "admin:config", "control:audit", "", "read:metrics,read:records",
	} {
		body := fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"scopes":[%q]}]}`, tokenHash(pluginTestToken), spelling)
		_, loadErr := LoadCredentials(writeCredentials(t, body))
		_, parseErr := mcp.ParseCapabilities([]string{spelling})
		if (loadErr == nil) != (parseErr == nil) {
			t.Fatalf("spelling %q: load error = %v, parse error = %v; the store must admit exactly the canonical vocabulary", spelling, loadErr, parseErr)
		}
	}
}

// TestCredentialsGuideEntryCapFigureMatchesOwner pins every credential file
// figure the documents state to the constant that enforces it: the entry cap
// in SECURITY.md and in the MCP guide, and the file and id caps in the MCP
// guide. The sentences wrap, so each document is read whitespace-collapsed.
// The plugin_credentials_file help states the same two figures and feeds the
// settings reference, the example config and the capture config, so it is
// pinned to the constants too (R11-C6).
func TestCredentialsGuideEntryCapFigureMatchesOwner(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"SECURITY.md", fmt.Sprintf("holds at most %d entries", CredentialsMaxEntries)},
		{"docs/mcp.md", fmt.Sprintf("holds at most %d entries", CredentialsMaxEntries)},
		{"docs/mcp.md", fmt.Sprintf("at most %d KiB", CredentialsMaxBytes>>10)},
		{"docs/mcp.md", fmt.Sprintf("at most %d bytes without whitespace", credentialMaxIDBytes)},
	} {
		t.Run(tc.path+" "+tc.want, func(t *testing.T) {
			raw, err := os.ReadFile("../../" + tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if text := strings.Join(strings.Fields(string(raw)), " "); !strings.Contains(text, tc.want) {
				t.Errorf("%s does not state %q", tc.path, tc.want)
			}
		})
	}
	want := fmt.Sprintf("at most %d entries in %d KiB", CredentialsMaxEntries, CredentialsMaxBytes>>10)
	field := config.FieldByKey("plugin_credentials_file")
	if field == nil {
		t.Fatal("plugin_credentials_file is not a config field")
	}
	if !strings.Contains(field.Help, want) {
		t.Errorf("plugin_credentials_file help does not state %q", want)
	}
}
