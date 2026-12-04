// Package plugins owns the signed plugin platform: the trust and lock
// owners, the package format, and the runtime and install boundaries.
package plugins

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/LLM-4-People/millivolt"
	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/boundedread"
)

// Plugin manifests are data-only install declarations owned by the host: the
// manifest never crosses the guest wire, and sdk/abi/v1/schema.json has no
// Manifest definition. Only the capability vocabulary mirrors the canonical
// ABI owner (pinned by the ABI contract tests); the field names, their order
// and the signing payload are pinned to this host owner by the manifest
// contract test and the package contract's field list (M16). Keeping the
// decoder here avoids a source dependency from the proxy image to the SDK
// module.
const (
	// MaxManifestBytes bounds one manifest document. A manifest is a small
	// install declaration; the cap leaves room for long license identifiers
	// while bounding the decode before any field is trusted.
	MaxManifestBytes = 16 << 10
	// MaxPluginFiles caps the active modules one plugin directory may load.
	MaxPluginFiles = 16
	// MaxCapabilities caps one manifest's capability list; the closed
	// vocabulary below is shorter, so the cap bounds duplicates abuse too.
	MaxCapabilities = 16
	// pluginIDMaxBytes bounds a manifest id and signer name; the pattern
	// and the guide's sentence are both derived from it.
	pluginIDMaxBytes = 64
)

var (
	pluginIDPattern     = regexp.MustCompile(fmt.Sprintf("^[a-z0-9][a-z0-9._-]{0,%d}$", pluginIDMaxBytes-1))
	pluginModulePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+` + regexp.QuoteMeta(PackageModuleSuffix) + `$`)
)

// Capability spellings. PluginCapabilities is the closed set of host imports
// a module may request, and these named constants are the one spelling each
// gate reads, so a gate literal cannot drift from the vocabulary (B7). The
// ABI contract test pins the list to sdk/abi/v1/schema.json.
const (
	capLog            = "log"
	capEmitMetric     = "emit_metric"
	capReadRecords    = "read:records"
	capDeclareTool    = "declare_tool"
	capDeclareUIPanel = "declare_ui_panel"
	capHTTPFetch      = "http:fetch"
)

// PluginCapabilities is the closed set of host imports a module may request.
// Every capability names a real gated effect: read:records gates mv_read_input,
// declare_tool and declare_ui_panel gate the mv_write_output declarations,
// log and emit_metric gate their imports, and http:fetch gates the fetch
// pair. No config-view capability exists: the host never exposes config to
// guests (R1-9).
var PluginCapabilities = []string{
	capLog,
	capEmitMetric,
	capReadRecords,
	capDeclareTool,
	capDeclareUIPanel,
	capHTTPFetch,
}

// PluginManifest is the complete install-time declaration for one module.
// Version and MinMillivolt follow the release grammar owned by version.go
// (millivolt.ValidateVersion): MAJOR.MINOR.PATCH with an optional SemVer
// prerelease, no leading v, no build metadata and no leading zeros in numeric
// identifiers. Numeric components are unbounded and compared exactly by the
// canonical owner, so an oversized component is ordered, never wrapped or
// compared lexicographically.
type PluginManifest struct {
	ID           string   `json:"id"`
	Version      string   `json:"version"`
	ABI          string   `json:"abi"`
	MinMillivolt string   `json:"min_millivolt"`
	Capabilities []string `json:"capabilities"`
	Module       string   `json:"module"`
	ModuleSHA256 string   `json:"module_sha256"`
	License      string   `json:"license"`
	Signer       string   `json:"signer,omitempty"`
	Signature    string   `json:"signature,omitempty"`
}

// LoadPluginManifest reads one bounded manifest file and refuses unknown
// fields, duplicate keys, trailing content and invalid field values. A
// malformed manifest fails boot before any code is instantiated.
func LoadPluginManifest(path string) (*PluginManifest, error) {
	raw, err := readBoundedInput(path, MaxManifestBytes)
	if err != nil {
		return nil, fmt.Errorf("plugin manifest %q: %w", path, err)
	}
	manifest, err := decodePluginManifest(raw)
	if err != nil {
		return nil, NewRefusal(fmt.Errorf("plugin manifest %q: %w", path, err))
	}
	return manifest, nil
}

// decodePluginManifest applies the one strict administrative JSON boundary:
// unknown fields, duplicate keys (including case aliases), trailing data and
// excessive nesting are rejected before any field is trusted. A hand-rolled
// decoder here would accept duplicate keys last-wins at the signature trust
// boundary (R1-14).
func decodePluginManifest(raw []byte) (*PluginManifest, error) {
	var manifest PluginManifest
	if err := adminjson.Unmarshal(raw, &manifest); err != nil {
		return nil, err
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// Validate checks every manifest field at the boot boundary.
func (m *PluginManifest) Validate() (err error) {
	defer func() {
		if err != nil {
			err = NewRefusal(err)
		}
	}()
	if m == nil {
		return fmt.Errorf("nil plugin manifest")
	}
	if !pluginIDPattern.MatchString(m.ID) {
		return fmt.Errorf("id: must be a lowercase identifier of at most %d characters", pluginIDMaxBytes)
	}
	if err := millivolt.ValidateVersion(m.Version); err != nil {
		return fmt.Errorf("version: %w", err)
	}
	if m.ABI != "v1" {
		return fmt.Errorf("abi: must be \"v1\", got %q", m.ABI)
	}
	if err := millivolt.ValidateVersion(m.MinMillivolt); err != nil {
		return fmt.Errorf("min_millivolt: %w", err)
	}
	if len(m.Capabilities) == 0 || len(m.Capabilities) > MaxCapabilities {
		return fmt.Errorf("capabilities: must contain 1..%d entries", MaxCapabilities)
	}
	seen := map[string]bool{}
	for _, capability := range m.Capabilities {
		if seen[capability] {
			return fmt.Errorf("capabilities: duplicate %q", capability)
		}
		seen[capability] = true
		if !slices.Contains(PluginCapabilities, capability) {
			return fmt.Errorf("capabilities: unknown %q", capability)
		}
	}
	if !pluginModulePattern.MatchString(m.Module) {
		return fmt.Errorf("module: must be a %s filename", PackageModuleSuffix)
	}
	if !pluginValidDigest(m.ModuleSHA256) {
		return fmt.Errorf("module_sha256: must be 64 lowercase hex characters")
	}
	if strings.TrimSpace(m.License) == "" {
		return fmt.Errorf("license: must be a non-empty identifier")
	}
	if (m.Signer == "") != (m.Signature == "") {
		return fmt.Errorf("signer and signature must be set together")
	}
	if m.Signer != "" {
		if !pluginIDPattern.MatchString(m.Signer) {
			return fmt.Errorf("signer: must be a lowercase identifier of at most %d characters", pluginIDMaxBytes)
		}
		if _, ok := decodeEd25519Hex(m.Signature, ed25519.SignatureSize); !ok {
			return fmt.Errorf("signature: must be %d lowercase hex characters", ed25519.SignatureSize*2)
		}
	}
	return nil
}

// CheckMinMillivolt enforces a manifest's min_millivolt floor against the
// running release version. It is the one comparison owner for every load,
// install and update boundary; the canonical SemVer precedence in version.go
// answers, so an invalid floor is rejected instead of ordered lexically.
func CheckMinMillivolt(minMillivolt string) error {
	return checkMinMillivolt(minMillivolt, millivolt.Version())
}

func checkMinMillivolt(minMillivolt, running string) (err error) {
	defer func() {
		if err != nil {
			err = NewRefusal(err)
		}
	}()
	comparison, err := millivolt.CompareVersions(minMillivolt, running)
	if err != nil {
		return fmt.Errorf("min_millivolt: %w", err)
	}
	if comparison > 0 {
		return fmt.Errorf("plugin requires millivolt %s or newer (running %s)", minMillivolt, running)
	}
	return nil
}

func (m *PluginManifest) allows(capability string) bool {
	if m == nil {
		return false
	}
	return slices.Contains(m.Capabilities, capability)
}

// pluginValidDigest reports the one SHA-256 digest shape the platform
// accepts: exactly 64 lowercase hex characters. Manifests, pins and install
// records all read this owner.
func pluginValidDigest(digest string) bool {
	if len(digest) != sha256.Size*2 || strings.ToLower(digest) != digest {
		return false
	}
	decoded, err := hex.DecodeString(digest)
	return err == nil && len(decoded) == sha256.Size
}

// decodeEd25519Hex is the one lowercase-hex decode/shape owner for ed25519
// key and signature material, matching the pluginValidDigest pattern:
// exactly size*2 lowercase hex characters decoding to size bytes. Manifest
// signatures, trust keys and rule-pack sidecars all read it, so the shape
// cannot drift between boundaries (B3).
func decodeEd25519Hex(s string, size int) ([]byte, bool) {
	if len(s) != size*2 || strings.ToLower(s) != s {
		return nil, false
	}
	decoded, err := hex.DecodeString(s)
	if err != nil || len(decoded) != size {
		return nil, false
	}
	return decoded, true
}

// IsRegularFileInfo reports whether info names a regular file, refusing
// symlinks and special files: IsRegular tests the whole ModeType mask, which
// includes ModeSymlink, so one predicate covers every non-regular kind.
// Plugin mutations, directory scans and the inbox scan validate the entry
// they will stage or read with this one predicate (B4). It pairs with Lstat:
// the caller must not follow a symlink before asking.
func IsRegularFileInfo(info os.FileInfo) bool {
	return info.Mode().IsRegular()
}

// ReadBoundedFile reads one regular file under an explicit byte cap through
// the shared bounded-read contract (internal/boundedread): the pre-open stat
// rejects a FIFO, device or directory before os.Open, which would block
// indefinitely on a FIFO with no writer; the post-open stat repeats the check
// for the stat-to-open race, and the capped read keeps the limit even if the
// file grows after the check. The manifest, trust, lock, package and producer
// readers share this one exported owner (B12).
//
// Trust context: the shared owner uses Stat, which follows symlinks, because
// its callers read operator-configured paths (trust, lock and manifest files)
// where a deployment symlink is legitimate. Untrusted plugin-directory
// entries are validated with Lstat through IsRegularFileInfo instead, so a
// planted symlink is refused before anything reads it (B4).
func ReadBoundedFile(path string, limit int) ([]byte, error) {
	return readBoundedFile(path, limit, func(err error) error { return err })
}

// readBoundedInput is the untrusted package/manifest variant of the shared
// bounded reader. Shape and byte-cap refusals belong to the submitted plugin
// input, while stat, open and read failures remain operational. Both variants
// share the same wording and boundedread owner so their bounds cannot drift.
func readBoundedInput(path string, limit int) ([]byte, error) {
	return readBoundedFile(path, limit, NewRefusal)
}

func readBoundedFile(path string, limit int, classify func(error) error) ([]byte, error) {
	return boundedread.Read(path, limit,
		func() error { return classify(fmt.Errorf("%s: not a regular file", path)) },
		func(int64) error { return classify(fmt.Errorf("file exceeds the %d byte cap", limit)) })
}
