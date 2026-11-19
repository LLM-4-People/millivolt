package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if !ok || len(scopes) != 2 || scopes[0] != "read:metrics" || scopes[1] != "read:records" {
		t.Fatalf("Lookup scopes = %v, ok = %v", scopes, ok)
	}
	if _, ok := store.Lookup("wrong-token"); ok {
		t.Fatal("wrong token must not authenticate")
	}
	// The returned slice is a private copy: a caller cannot widen the store.
	scopes[0] = "admin:config"
	again, _ := store.Lookup(pluginTestToken)
	if again[0] != "read:metrics" {
		t.Fatalf("Lookup aliases the stored scopes: %v", again)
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

func TestCredentialScopeVocabularyIsClosed(t *testing.T) {
	// Every scope the store accepts is a bounded lowercase namespaced string;
	// the table drives the whole vocabulary through the real load boundary so
	// a scope cannot be added to the list without surviving validation.
	for _, scope := range credentialScopes {
		body := fmt.Sprintf(`{"credentials":[{"id":"a","hash":%q,"scopes":[%q]}]}`, tokenHash(pluginTestToken), scope)
		if _, err := LoadCredentials(writeCredentials(t, body)); err != nil {
			t.Fatalf("vocabulary scope %q rejected: %v", scope, err)
		}
	}
}
