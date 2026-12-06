package plugins

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/mcp"
)

// CredentialsMaxBytes and CredentialsMaxEntries bound the credential file
// before it is read or decoded. The file stores SHA-256 digests and scopes,
// never raw tokens, so a settings backup cannot export a usable credential.
const (
	CredentialsMaxBytes   = 64 << 10
	CredentialsMaxEntries = 64
	credentialMaxIDBytes  = 128
)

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
	scopes mcp.CapabilitySet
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
	raw, err := ReadBoundedFile(path, CredentialsMaxBytes)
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
		if entry.ID == "" || len(entry.ID) > credentialMaxIDBytes || strings.ContainsFunc(entry.ID, unicode.IsSpace) {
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
		// The MCP capability owner is the one vocabulary authority: the
		// store admits exactly the spellings ParseCapabilities accepts, so a
		// scope cannot exist here without a consumer on the MCP boundary.
		scopes, err := mcp.ParseCapabilities(entry.Scopes)
		if err != nil {
			return nil, fmt.Errorf("plugin credentials[%d]: %w", i, err)
		}
		store.entries = append(store.entries, credential{id: entry.ID, hash: hash, scopes: scopes})
	}
	return store, nil
}

// Lookup returns the granted capability set for a presented token. The
// comparison is over digests and constant-time for every stored entry, so
// neither token content nor length leaks through the credential store. The
// returned set is a private copy; the store stays immutable.
func (c *Credentials) Lookup(token string) (mcp.CapabilitySet, bool) {
	if c == nil || token == "" {
		return nil, false
	}
	// The documented presentation band is enforced here, at the one read
	// every caller uses to classify a token, so no caller can disagree.
	if len(token) < mcp.OperatorTokenMinLen {
		return nil, false
	}
	sum := sha256.Sum256([]byte(token))
	for _, entry := range c.entries {
		if subtle.ConstantTimeCompare(sum[:], entry.hash[:]) == 1 {
			scopes := make(mcp.CapabilitySet, len(entry.scopes))
			for capability, granted := range entry.scopes {
				scopes[capability] = granted
			}
			return scopes, true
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
