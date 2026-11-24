package plugins

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"time"

	"github.com/LLM-4-People/millivolt"
	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/atomicfile"
	"github.com/LLM-4-People/millivolt/internal/errtext"
	"github.com/LLM-4-People/millivolt/internal/logging"
)

// Trust and lock documents are small operator-owned JSON. The caps bound the
// read before decoding; they are abuse guardrails, not user-tunable settings.
const (
	maxTrustBytes      = 16 << 10
	maxLockBytes       = 128 << 10
	maxTrustKeys       = 64
	maxPinFiles        = 64
	maxInstallSource   = 512
	maxInstallStateStr = 256
)

var packagePinPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}` + regexp.QuoteMeta(PackageArchiveSuffix) + `$`)

// SigningPayload is the exact byte sequence a signer signs. Both core and SDK
// must use this order; adding a field requires an ABI version bump. The order
// is byte-compatible with the published PR packages: id, version, abi,
// min_millivolt, module, module_sha256, comma-joined capabilities, license,
// separated by newlines.
func (m *PluginManifest) SigningPayload() []byte {
	if m == nil {
		return nil
	}
	return []byte(strings.Join([]string{
		m.ID,
		m.Version,
		m.ABI,
		m.MinMillivolt,
		m.Module,
		m.ModuleSHA256,
		strings.Join(m.Capabilities, ","),
		m.License,
	}, "\n"))
}

type trustFile struct {
	Keys []trustKey `json:"keys"`
}

type trustKey struct {
	ID            string `json:"id"`
	Ed25519Public string `json:"ed25519_public"`
}

// Trust is the bounded set of signers this process accepts. Development mode
// is NO trust file (empty path) or a nil Trust: unsigned manifests are
// allowed. A configured file must name at least one key; a zero-key file is
// a misconfiguration refused at load, never a silent fail-open (H2).
type Trust struct {
	keys map[string]ed25519.PublicKey
}

// LoadTrust reads one bounded JSON document through the strict adminjson
// boundary. An empty path means no verifiers (development mode). A configured
// path with zero keys is refused so boot fails closed instead of admitting
// unsigned plugins and rule packs beside an operator who configured trust.
func LoadTrust(path string) (*Trust, error) {
	trust := &Trust{keys: map[string]ed25519.PublicKey{}}
	if path == "" {
		return trust, nil
	}
	raw, err := ReadBoundedFile(path, maxTrustBytes)
	if err != nil {
		return nil, fmt.Errorf("plugin trust %q: %w", path, err)
	}
	var file trustFile
	if err := adminjson.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("plugin trust %q: %w", path, err)
	}
	if len(file.Keys) == 0 {
		return nil, fmt.Errorf("plugin trust %q: a configured trust file must name at least one key; remove plugin_trust_file for development mode", path)
	}
	if len(file.Keys) > maxTrustKeys {
		return nil, fmt.Errorf("plugin trust %q: more than %d keys", path, maxTrustKeys)
	}
	for i, key := range file.Keys {
		if !pluginIDPattern.MatchString(key.ID) {
			return nil, fmt.Errorf("plugin trust[%d]: invalid id", i)
		}
		decoded, ok := decodeEd25519Hex(key.Ed25519Public, ed25519.PublicKeySize)
		if !ok {
			return nil, fmt.Errorf("plugin trust[%d]: ed25519_public must be %d lowercase hex characters", i, ed25519.PublicKeySize*2)
		}
		if _, exists := trust.keys[key.ID]; exists {
			return nil, fmt.Errorf("plugin trust[%d]: duplicate id %q", i, key.ID)
		}
		trust.keys[key.ID] = ed25519.PublicKey(decoded)
	}
	return trust, nil
}

// Configured reports whether at least one verifier was loaded.
func (t *Trust) Configured() bool {
	return t != nil && len(t.keys) > 0
}

// Verify enforces signatures when trust is configured. With no trust store,
// unsigned development manifests remain loadable. Every refusal is one
// operator-visible line through the logging owner; the line carries the
// manifest identity and the reason, never key material.
func (t *Trust) Verify(m *PluginManifest) error {
	if !t.Configured() {
		return nil
	}
	id := ""
	if m != nil {
		id = m.ID
	}
	if m == nil || m.Signer == "" || m.Signature == "" {
		return trustRefusal("manifest", id, fmt.Errorf("manifest is unsigned but plugin trust is configured"))
	}
	key, ok := t.keys[m.Signer]
	if !ok {
		return trustRefusal("manifest", id, fmt.Errorf("manifest signer %q is not trusted", m.Signer))
	}
	sig, ok := decodeEd25519Hex(m.Signature, ed25519.SignatureSize)
	if !ok {
		return trustRefusal("manifest", id, fmt.Errorf("manifest signature is malformed"))
	}
	if !ed25519.Verify(key, m.SigningPayload(), sig) {
		return trustRefusal("manifest", id, fmt.Errorf("manifest signature is invalid"))
	}
	return nil
}

// trustRefusal logs one trust verification failure with the subject identity
// and the escaped reason, never key material, and returns the escaped error
// for the caller's gate. The reason can embed external text verbatim (a
// planted pack filename in a read PathError, a sidecar decode refusal), so it
// is neutralized once here before BOTH the log line and the returned error
// reach a host sink (R2-C1, R3-C2). Manifests and rule packs share this one
// owner (B3).
func trustRefusal(subject, id string, err error) error {
	reason := errtext.Escape(err)
	logging.Printf("", "plugin trust: %s %q: %s", subject, id, reason)
	return NewRefusal(errors.New(reason))
}

type lockFile struct {
	Pins     map[string]string       `json:"pins"`
	Installs map[string]InstallState `json:"installs,omitempty"`
}

// PreviousInstallState records the last known-good archive before an update.
type PreviousInstallState struct {
	Version       string `json:"version"`
	Archive       string `json:"archive"`
	ArchiveSHA256 string `json:"archive_sha256"`
	Source        string `json:"source"`
}

// InstallState is the bounded install record for one active plugin archive.
type InstallState struct {
	Version         string                `json:"version"`
	Archive         string                `json:"archive"`
	Source          string                `json:"source"`
	ResolvedVersion string                `json:"resolved_version"`
	ArchiveSHA256   string                `json:"archive_sha256"`
	InstalledAt     string                `json:"installed_at"`
	Previous        *PreviousInstallState `json:"previous,omitempty"`
}

// storedArchive is the identity projection of a recorded archive: the fields
// InstallState and PreviousInstallState share for verification. Projecting both
// onto one shape lets a single owner verify either side without duplicating the
// read-match-verify chain (A2).
type storedArchive struct {
	version string
	archive string
	digest  string
}

func (s InstallState) stored() storedArchive {
	return storedArchive{version: s.Version, archive: s.Archive, digest: s.ArchiveSHA256}
}

func (s *PreviousInstallState) stored() storedArchive {
	return storedArchive{version: s.Version, archive: s.Archive, digest: s.ArchiveSHA256}
}

// stampInstallState stamps the one RFC3339 install timestamp. Every mutation
// that records an InstallState reads this owner, so the format and the UTC
// clock live in one place beside the type (A2).
func stampInstallState(s InstallState) InstallState {
	s.InstalledAt = time.Now().UTC().Format(time.RFC3339)
	return s
}

// verifyStoredPackage is the one "verify a recorded archive" owner shared by
// Update's current side, Rollback's previous and active sides, and boot
// recovery. It reads the package, matches the recorded id/version/digest,
// enforces any committed pin, then verifies the signature and the version
// floor. Reading the on-disk bytes through this owner (rather than an id-only
// check) is what closes the capability-confirmation bypass and the rollback
// pollution: a tampered active archive can never be staged as a rollback
// source or diffed for capability changes (F1, A2).
func verifyStoredPackage(raw []byte, id string, rec storedArchive, trust *Trust, locks *Locks) (*Package, error) {
	pkg, err := ReadPackage(raw)
	if err != nil {
		return nil, err
	}
	if err := verifyPackageIdentity(pkg, id, rec); err != nil {
		return nil, err
	}
	if err := locks.Check(rec.archive, pkg.ArchiveSHA256); err != nil {
		return nil, err
	}
	if err := verifyPackagePolicy(pkg, trust); err != nil {
		return nil, err
	}
	return pkg, nil
}

// verifyPackageIdentity matches one decoded archive to its recorded role. The
// pending-transaction preflight uses this for both committed and uncommitted
// roles without applying the current pin to the role boot will not select.
func verifyPackageIdentity(pkg *Package, id string, rec storedArchive) error {
	if pkg.Manifest.ID != id || pkg.Manifest.Version != rec.version || pkg.ArchiveSHA256 != rec.digest {
		return NewRefusal(fmt.Errorf("archive does not match install state"))
	}
	return nil
}

// verifyPackagePolicy is the static trust and version-floor owner shared by
// stored-package verification, pending-transaction preflight and boot recovery.
func verifyPackagePolicy(pkg *Package, trust *Trust) error {
	if err := trust.Verify(pkg.Manifest); err != nil {
		return err
	}
	return CheckMinMillivolt(pkg.Manifest.MinMillivolt)
}

// Locks is a filename→digest pin set plus bounded install metadata. A missing
// pin means unpinned; a present pin must match the archive or module exactly.
type Locks struct {
	Pins     map[string]string
	Installs map[string]InstallState
}

// LoadLocks reads one bounded pin document through the strict adminjson
// boundary. An empty path means no pins. A missing document is empty
// committed state: boot, the operator mutations and Verify all read the lock
// through this one loader, so a configured lock path that the first install
// has not created yet never blocks boot. Every document that exists is
// fail-closed: malformed, oversized, duplicate-key and invalid shapes are
// refused. Absence is empty committed state, so deleting the document drops
// every pin and install record until a mutation recreates it.
func LoadLocks(path string) (*Locks, error) {
	locks := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if path == "" {
		return locks, nil
	}
	raw, err := ReadBoundedFile(path, maxLockBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return locks, nil
		}
		return nil, fmt.Errorf("plugin locks %q: %w", path, err)
	}
	var file lockFile
	if err := adminjson.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("plugin locks %q: %w", path, err)
	}
	locks.Pins = file.Pins
	if locks.Pins == nil {
		locks.Pins = map[string]string{}
	}
	locks.Installs = file.Installs
	if locks.Installs == nil {
		locks.Installs = map[string]InstallState{}
	}
	if err := locks.validate(); err != nil {
		return nil, fmt.Errorf("plugin locks %q: %w", path, err)
	}
	return locks, nil
}

func (l *Locks) validate() error {
	if l == nil {
		return fmt.Errorf("nil locks")
	}
	if len(l.Pins) > maxPinFiles {
		return fmt.Errorf("more than %d pins", maxPinFiles)
	}
	for name, digest := range l.Pins {
		if !validPinName(name) || !pluginValidDigest(digest) {
			return fmt.Errorf("invalid pin %q", name)
		}
	}
	if len(l.Installs) > maxPinFiles {
		return fmt.Errorf("more than %d installs", maxPinFiles)
	}
	for id, state := range l.Installs {
		if err := state.Validate(id); err != nil {
			return fmt.Errorf("install %q: %w", id, err)
		}
		if want, ok := l.Pins[state.Archive]; ok && want != state.ArchiveSHA256 {
			return fmt.Errorf("install %q pin does not match its archive digest", id)
		}
	}
	return nil
}

// Validate checks one install record at the config boundary. Versions follow
// the canonical release grammar owned by version.go.
func (s InstallState) Validate(id string) error {
	if !pluginIDPattern.MatchString(id) {
		return fmt.Errorf("invalid id")
	}
	if want := PackageArchiveName(id); s.Archive != want {
		return fmt.Errorf("archive must be %q", want)
	}
	if err := millivolt.ValidateVersion(s.Version); err != nil {
		return fmt.Errorf("version: %w", err)
	}
	if len(s.Source) == 0 || len(s.Source) > maxInstallSource {
		return fmt.Errorf("source must be 1..%d bytes", maxInstallSource)
	}
	if s.ResolvedVersion != "" {
		if err := millivolt.ValidateVersion(s.ResolvedVersion); err != nil {
			return fmt.Errorf("resolved_version: %w", err)
		}
	}
	if !pluginValidDigest(s.ArchiveSHA256) {
		return fmt.Errorf("archive_sha256 must be lowercase hex")
	}
	if len(s.InstalledAt) == 0 || len(s.InstalledAt) > maxInstallStateStr {
		return fmt.Errorf("installed_at is out of range")
	}
	if _, err := time.Parse(time.RFC3339, s.InstalledAt); err != nil {
		return fmt.Errorf("installed_at must be RFC3339")
	}
	if s.Previous == nil {
		return nil
	}
	return s.Previous.Validate(id)
}

// Validate checks one previous-install record at the config boundary.
func (s *PreviousInstallState) Validate(id string) error {
	if s == nil {
		return fmt.Errorf("nil previous install")
	}
	if err := millivolt.ValidateVersion(s.Version); err != nil {
		return fmt.Errorf("previous version: %w", err)
	}
	if want := previousArchiveName(id); s.Archive != want {
		return fmt.Errorf("previous archive must be %q", want)
	}
	if !pluginValidDigest(s.ArchiveSHA256) {
		return fmt.Errorf("previous archive_sha256 must be lowercase hex")
	}
	if len(s.Source) == 0 || len(s.Source) > maxInstallSource {
		return fmt.Errorf("previous source must be 1..%d bytes", maxInstallSource)
	}
	return nil
}

// previousArchiveSuffix is the one rollback-artifact suffix fact:
// previousArchiveName and the boot sweep's staging matcher compose from it,
// so the retained name and its reconciliation cannot drift apart.
const previousArchiveSuffix = ".prev"

func previousArchiveName(id string) string { return PackageArchiveName(id) + previousArchiveSuffix }

func validPinName(name string) bool {
	return pluginModulePattern.MatchString(name) || packagePinPattern.MatchString(name)
}

// Check enforces an existing pin without adding one. A mismatch is one
// operator-visible line through the logging owner; digests are public
// hashes, never secrets.
func (l *Locks) Check(name, digest string) error {
	if l == nil || l.Pins == nil {
		return nil
	}
	want, ok := l.Pins[name]
	if !ok {
		return nil
	}
	if want != digest {
		err := fmt.Errorf("plugin %q is pinned to %s, found %s", name, want, digest)
		logging.Printf("", "plugin locks: %v", err)
		return NewRefusal(err)
	}
	return nil
}

// SetPin validates and records one module or archive digest.
func (l *Locks) SetPin(name, digest string) error {
	if l == nil {
		return fmt.Errorf("nil locks")
	}
	if !validPinName(name) || !pluginValidDigest(digest) {
		return fmt.Errorf("invalid pin %q", name)
	}
	if l.Pins == nil {
		l.Pins = map[string]string{}
	}
	if _, exists := l.Pins[name]; !exists && len(l.Pins) >= maxPinFiles {
		return fmt.Errorf("more than %d pins", maxPinFiles)
	}
	l.Pins[name] = digest
	return nil
}

// RemovePin removes one pin.
func (l *Locks) RemovePin(name string) {
	if l != nil {
		delete(l.Pins, name)
	}
}

// Install returns the recorded state for one plugin id.
func (l *Locks) Install(id string) (InstallState, bool) {
	if l == nil {
		return InstallState{}, false
	}
	state, ok := l.Installs[id]
	return state, ok
}

// SetInstall validates and records one plugin install state.
func (l *Locks) SetInstall(id string, state InstallState) error {
	if l == nil {
		return fmt.Errorf("nil locks")
	}
	if err := state.Validate(id); err != nil {
		return err
	}
	if l.Installs == nil {
		l.Installs = map[string]InstallState{}
	}
	if _, exists := l.Installs[id]; !exists && len(l.Installs) >= maxPinFiles {
		return fmt.Errorf("more than %d installs", maxPinFiles)
	}
	l.Installs[id] = state
	return nil
}

// RemoveInstall removes one plugin install record.
func (l *Locks) RemoveInstall(id string) {
	if l != nil {
		delete(l.Installs, id)
	}
}

// Clone makes a private deep copy so failed commits cannot mutate live state.
func (l *Locks) Clone() *Locks {
	out := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if l == nil {
		return out
	}
	for name, digest := range l.Pins {
		out.Pins[name] = digest
	}
	for id, state := range l.Installs {
		if state.Previous != nil {
			previous := *state.Previous
			state.Previous = &previous
		}
		out.Installs[id] = state
	}
	return out
}

// Save atomically replaces the lock file with private permissions through
// internal/atomicfile, the one atomic whole-file replacement owner: a temp
// beside the target and a rename-over, with no remove-before-rename window.
// A failed commit leaves the live document untouched. The receiver is never
// mutated: callers clone before staging a commit.
func (l *Locks) Save(path string) error {
	if path == "" {
		return fmt.Errorf("plugin lock path is empty")
	}
	if l == nil {
		l = &Locks{}
	}
	if err := l.validate(); err != nil {
		return err
	}
	pins, installs := l.Pins, l.Installs
	if pins == nil {
		pins = map[string]string{}
	}
	if installs == nil {
		installs = map[string]InstallState{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(lockFile{Pins: pins, Installs: installs}); err != nil {
		return err
	}
	if buf.Len() > maxLockBytes {
		return fmt.Errorf("plugin lock document exceeds the %d byte cap", maxLockBytes)
	}
	return atomicfile.WriteFile(path, buf.Bytes(), 0o600)
}
