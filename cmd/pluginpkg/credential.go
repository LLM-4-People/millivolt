package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/LLM-4-People/millivolt/internal/mcp"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

// credentialEntry and credentialDoc mirror the boot credential file's JSON
// shape ({"credentials":[{"id","hash","scopes"}]}). The round-trip through
// plugins.LoadCredentials below proves the emitted entry against the real
// loader before it reaches stdout, so the producer cannot drift from the
// boot boundary (M9).
type credentialEntry struct {
	ID     string   `json:"id"`
	Hash   string   `json:"hash"`
	Scopes []string `json:"scopes"`
}

type credentialDoc struct {
	Credentials []credentialEntry `json:"credentials"`
}

// credentialReadWindow is the stdin read bound, derived from the operator
// credential band owner. The longest valid input is a band-maximum token plus
// one trailing CRLF (MaxLen+2); one extra byte lets the reader detect content
// beyond that window and refuse it explicitly. A MaxLen+2 window silently
// truncated at the CRLF edge: a 512-byte token + CRLF + extra filled the window
// exactly, the strip normalized it into the band, and the extra bytes were
// never read (V-P8-1).
const credentialReadWindow = mcp.OperatorTokenMaxLen + 3

// runCredential provisions one scoped MCP credential entry. The raw token is
// read from stdin, never from a flag or an argument, so it stays out of the
// process list and shell history; one trailing newline is stripped so echo
// pipelines hash the token the client will present. The token must fit the
// operator credential band, the scopes must come from the closed MCP
// vocabulary, and the entry must load and authenticate through the real boot
// store before it is emitted. The stdout carries only the {id,hash,scopes}
// entry to merge into the credentials file, never the token.
func runCredential(id, scopes string, stdin io.Reader, stdout io.Writer) error {
	if id == "" {
		return fmt.Errorf("-credential requires a credential id")
	}
	if strings.TrimSpace(scopes) == "" {
		return fmt.Errorf("-scopes is required with -credential")
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, credentialReadWindow))
	if err != nil {
		return err
	}
	// Input past a band-maximum token plus one trailing CRLF is over-band or
	// carries extra content: refuse it explicitly rather than silently
	// truncating at the read window (V-P8-1).
	if len(raw) > mcp.OperatorTokenMaxLen+2 {
		return fmt.Errorf("credential token: input exceeds the %d-byte band", mcp.OperatorTokenMaxLen)
	}
	token := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if err := mcp.ValidateOperatorToken(token); err != nil {
		return fmt.Errorf("credential token: %w", err)
	}
	scopeList := strings.Split(scopes, ",")
	for i, scope := range scopeList {
		scopeList[i] = strings.TrimSpace(scope)
	}
	if _, err := mcp.ParseCapabilities(scopeList); err != nil {
		return fmt.Errorf("credential scopes: %w", err)
	}
	sum := sha256.Sum256([]byte(token))
	entry := credentialEntry{ID: id, Hash: hex.EncodeToString(sum[:]), Scopes: scopeList}
	docRaw, err := json.MarshalIndent(credentialDoc{Credentials: []credentialEntry{entry}}, "", "  ")
	if err != nil {
		return err
	}

	// Round-trip through the real boot loader before emission: the document
	// must load through the strict boundary and the entry must authenticate
	// the exact token with the requested scopes.
	staging, err := os.MkdirTemp("", "millivolt-credential-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	path := filepath.Join(staging, "credentials.json")
	if err := os.WriteFile(path, append(docRaw, '\n'), 0o600); err != nil {
		return err
	}
	store, err := plugins.LoadCredentials(path)
	if err != nil {
		return fmt.Errorf("credential entry refused by the boot loader: %w", err)
	}
	granted, ok := store.Lookup(token)
	if !ok {
		return fmt.Errorf("credential entry does not authenticate its token")
	}
	for _, scope := range scopeList {
		if !granted.Allows(mcp.Capability(scope)) {
			return fmt.Errorf("credential entry does not grant scope %q", scope)
		}
	}

	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(entry)
}
