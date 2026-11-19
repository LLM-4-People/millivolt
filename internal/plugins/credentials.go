package plugins

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
)

// CredentialsMaxBytes and CredentialsMaxEntries bound the credential file
// before it is read or decoded. The file stores SHA-256 digests and scopes,
// never raw tokens, so a settings backup cannot export a usable credential.
const (
	CredentialsMaxBytes   = 64 << 10
	CredentialsMaxEntries = 64
	credentialMaxIDBytes  = 128
)

// credentialScopes is the closed scope vocabulary a credential file may
// grant; an unknown scope fails the whole load, never a silently ignored
// string. The MCP capability layer consumes these exact strings at admission
// and owns the authoritative vocabulary once it lands; a contract test must
// pin the two lists together so a scope cannot exist here without a consumer.
var credentialScopes = []string{
	"read:metrics",
	"read:records",
	"read:audit",
	"read:config",
	"control:pause",
	"control:audit",
	"admin:config",
	"admin:history",
	"plugin:manage",
}

type credentialFile struct {
	Credentials []credentialEntry `json:"credentials"`
}

type credentialEntry struct {
	ID     string   `json:"id"`
	Hash   string   `json:"hash"`
	Scopes []string `json:"scopes"`
}

type credential struct {
	id     string
	hash   [sha256.Size]byte
	scopes []string
}

// Credentials is an immutable set of scoped plugin tokens loaded at boot.
type Credentials struct {
	entries []credential
}

// LoadCredentials reads one bounded JSON document through the strict
// adminjson boundary: unknown fields, duplicate keys (including case
// aliases) and trailing content are rejected before any entry is trusted.
// An empty path disables scoped credentials entirely. Any malformed entry
// fails the whole load: there is no partial allowlist that could grant more
// than the operator intended.
func LoadCredentials(path string) (*Credentials, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := readBoundedFile(path, CredentialsMaxBytes)
	if err != nil {
		return nil, fmt.Errorf("plugin credentials %q: %w", path, err)
	}
	var doc credentialFile
	if err := adminjson.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("plugin credentials %q: %w", path, err)
	}
	if len(doc.Credentials) == 0 {
		return nil, fmt.Errorf("plugin credentials %q: no credentials", path)
	}
	if len(doc.Credentials) > CredentialsMaxEntries {
		return nil, fmt.Errorf("plugin credentials %q: more than %d credentials", path, CredentialsMaxEntries)
	}
	store := &Credentials{entries: make([]credential, 0, len(doc.Credentials))}
	seenID := make(map[string]bool, len(doc.Credentials))
	seenHash := make(map[[sha256.Size]byte]bool, len(doc.Credentials))
	for i, entry := range doc.Credentials {
		if entry.ID == "" || len(entry.ID) > credentialMaxIDBytes || strings.ContainsAny(entry.ID, " \t\r\n") {
			return nil, fmt.Errorf("plugin credentials[%d]: invalid id", i)
		}
		if seenID[entry.ID] {
			return nil, fmt.Errorf("plugin credentials[%d]: duplicate id %q", i, entry.ID)
		}
		seenID[entry.ID] = true
		if !pluginValidDigest(entry.Hash) {
			return nil, fmt.Errorf("plugin credentials[%d]: hash must be %d lowercase hex characters", i, sha256.Size*2)
		}
		decoded, _ := hex.DecodeString(entry.Hash)
		var hash [sha256.Size]byte
		copy(hash[:], decoded)
		if seenHash[hash] {
			return nil, fmt.Errorf("plugin credentials[%d]: duplicate hash", i)
		}
		seenHash[hash] = true
		if len(entry.Scopes) == 0 {
			return nil, fmt.Errorf("plugin credentials[%d]: at least one scope is required", i)
		}
		scopes := make([]string, 0, len(entry.Scopes))
		for _, scope := range entry.Scopes {
			if !slices.Contains(credentialScopes, scope) {
				return nil, fmt.Errorf("plugin credentials[%d]: unknown capability %q", i, scope)
			}
			if !slices.Contains(scopes, scope) {
				scopes = append(scopes, scope)
			}
		}
		store.entries = append(store.entries, credential{id: entry.ID, hash: hash, scopes: scopes})
	}
	return store, nil
}

// Lookup returns the granted scopes for a presented token. The comparison is
// over digests and constant-time for every stored entry, so neither token
// content nor length leaks through the credential store. The returned slice
// is a private copy; the store stays immutable.
func (c *Credentials) Lookup(token string) ([]string, bool) {
	if c == nil || token == "" {
		return nil, false
	}
	sum := sha256.Sum256([]byte(token))
	for _, entry := range c.entries {
		if subtle.ConstantTimeCompare(sum[:], entry.hash[:]) == 1 {
			return append([]string(nil), entry.scopes...), true
		}
	}
	return nil, false
}

// Len is the number of loaded scoped credentials.
func (c *Credentials) Len() int {
	if c == nil {
		return 0
	}
	return len(c.entries)
}
