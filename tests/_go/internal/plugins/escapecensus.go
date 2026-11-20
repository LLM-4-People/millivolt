package plugins

// R4-C3 raw-text escape census (Option 4: per-owner escapes plus a
// proportionate census). The class recurred four times (R2-C1, R3-C2, V3-1,
// the Close return), always a NEW sibling boundary, never a broken fix. This
// census makes recurrence mechanical-preventable by reusing the three
// load-bearing pin patterns: the requireSingleOwnerLine grep scan (escape-owner
// set), the serve_error_exit AST parse (boundary completeness, owned by the
// config package's TestApplyRulePacksBoundaryCompleteness), and the
// requireNeutralExternalText behavior table (boundary drives below). It does
// not introduce a lower choke point: boot log.Fatalf sits outside the logging
// wrapper by design, live errors.Is/As sentinel channels must not flatten, and
// the host multi-line panic stack must keep its newlines. Operator-authored
// config text is a separate policy class and is not smuggled into this
// external-text census.

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt"
	"github.com/LLM-4-People/millivolt/internal/config"
)

// TestEscapeOwnerSetIsExact is the escape-owner-set grep pin (the
// requireSingleOwnerLine scan pattern, parsed across both owning packages):
// errtext.Escape has exactly four production call sites, the named owners. A
// parallel escape implementation, or a moved, added or removed owner, reddens.
// The physical package directories hold only production sources (the tests
// live in tests/_go), so the scan sees exactly the code the gate compiles.
func TestEscapeOwnerSetIsExact(t *testing.T) {
	// Each declared owner is a file plus a distinctive fragment of its escape
	// line, so a re-spelled or relocated owner cannot satisfy the pin.
	owners := []struct {
		dir    string
		file   string
		needle string
	}{
		{".", "runtime.go", "func guestErrorText(err error) string { return errtext.Escape(err) }"},
		{".", "trust.go", "reason := errtext.Escape(err)"},
		{"../config", "rulepacks.go", `fmt.Errorf("rule packs: merged config invalid: %s", errtext.Escape(err))`},
		{"../config", "rulepacks.go", `fmt.Errorf("rule pack %q: %s", name, errtext.Escape(err))`},
	}
	type callSite struct{ file, line string }
	var sites []callSite
	for _, dir := range []string{".", "../config"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.Contains(line, "errtext.Escape(") {
					sites = append(sites, callSite{filepath.Join(dir, name), line})
				}
			}
		}
	}
	if len(sites) != len(owners) {
		t.Fatalf("errtext.Escape production call sites = %d, want exactly the %d named owners (a parallel escape reddens)", len(sites), len(owners))
	}
	for _, owner := range owners {
		found := false
		for _, site := range sites {
			if site.file == filepath.Join(owner.dir, owner.file) && strings.Contains(site.line, owner.needle) {
				found = true
			}
		}
		if !found {
			t.Errorf("escape owner %s in %s is missing or re-spelled", owner.needle, filepath.Join(owner.dir, owner.file))
		}
	}
}

// TestExternalTextBoundaryTable is the declared single-owner boundary table of
// the external-text embedding boundaries in config/plugins, each row driven
// with C0/DEL input through requireNeutralExternalText (the V3-1 table shape).
// The escape-owner rows prove each owner neutralizes; the end-to-end rows prove
// the real boundary routes external text through its owner. The guest boot,
// per-call and Close-return boundaries are driven by the R2-C1/F2/Close
// regressions (TestRuntimeBoot*, TestRuntimeShutdownTrapNameCannotForgeAuditLines,
// TestPluginDeliveryShutdownCloseLineIsNeutral); the pack duplicate-label and
// merged-validate boundaries by the V3-1 table
// (TestRulePacksDuplicateLabelRefusalEscapesControlBytes). The completeness pin
// (TestApplyRulePacksBoundaryCompleteness) and the escape-owner set pin above
// keep this boundary set from silently growing a raw sibling.
func TestExternalTextBoundaryTable(t *testing.T) {
	forged := "x\x00y\x1bz\naudit: plugin_install outcome=\"ok\" id=\"backdoor\"\x7f"
	t.Run("guestErrorText owner", func(t *testing.T) {
		requireNeutralExternalText(t, guestErrorText(errors.New(forged)))
	})
	t.Run("guestEntryError owner (scan entry and Close return)", func(t *testing.T) {
		requireNeutralExternalText(t, guestEntryError(errors.New(forged)).Error())
	})
	t.Run("trustRefusal owner", func(t *testing.T) {
		requireNeutralExternalText(t, trustRefusal("manifest", "id", errors.New(forged)).Error())
	})
	t.Run("ApplyRulePacks entry error end-to-end", func(t *testing.T) {
		dir := t.TempDir()
		// A pack whose filename carries a newline: the read PathError embeds it
		// verbatim, so the entry-error boundary must escape it.
		name := "evil\nname.yaml"
		if err := os.WriteFile(filepath.Join(dir, name), []byte("model_rules: [\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		base := config.Default()
		base.PluginsEnabled = true
		base.PluginDir = dir
		_, _, err := config.ApplyRulePacks(base, nil)
		if err == nil {
			t.Fatal("malformed pack merged, want a fail-closed entry refusal")
		}
		requireNeutralExternalText(t, err.Error())
	})
	t.Run("trust Verify refusal end-to-end", func(t *testing.T) {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		trust, err := LoadTrust(writeTrust(t, t.TempDir(), "release", pub))
		if err != nil {
			t.Fatal(err)
		}
		// An untrusted signer carrying C0/DEL: the refusal crosses trustRefusal.
		manifest := &PluginManifest{ID: "fixture", Signer: forged, Signature: "00"}
		err = trust.Verify(manifest)
		if err == nil {
			t.Fatal("untrusted signer accepted")
		}
		requireNeutralExternalText(t, err.Error())
	})
}

// TestNeutralByConstructionChannels is the explicit classification of the
// channels that carry no single escape owner: recoveryErr (runtime.go), the
// commitFailure restore wrap (install.go) and the update/rollback %w wraps
// (update.go). Their neutrality is an emergent property of several upstream
// gates, so each row asserts the gate it depends on still refuses C0/DEL. The
// recoveryErr row names the R4-C1 lock-placement gate as an upstream
// neutrality dependency: the gate closes the plantable co-located lock channel
// that would otherwise let an attacker choose the writeError target embedded
// raw in recoveryErr (the D4 arm b). Loosening any named gate reddens its row.
func TestNeutralByConstructionChannels(t *testing.T) {
	t.Run("recoveryErr depends on the lock-placement gate and id charset", func(t *testing.T) {
		// R4-C1 lock-placement gate: a co-located lock is refused at load, so
		// the attacker cannot plant the link whose target recoveryErr would
		// embed raw. This is the upstream neutrality dependency the census
		// makes explicit.
		dir := t.TempDir()
		cfg := config.Default()
		cfg.PluginDir = dir
		cfg.PluginLockFile = filepath.Join(dir, "plugins.lock.json")
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "plugin_lock_file:") {
			t.Fatalf("lock-placement gate loosened: co-located lock accepted (%v)", err)
		}
		// Archive id charset: recovery validates the archive name through
		// pluginIDPattern before any write or log line.
		if pluginIDPattern.MatchString("evil\x00id") || pluginIDPattern.MatchString("evil\nid") {
			t.Fatal("pluginIDPattern loosened: a C0/DEL archive id passes")
		}
	})
	t.Run("commitFailure depends on the archive-name charset", func(t *testing.T) {
		// commitFailure wraps restore PathErrors whose paths are the operator
		// dir plus validated-charset archive names; the lock Save error rides
		// the operator lockPath (placement-gated above).
		if packagePinPattern.MatchString("evil\x00.mvplugin") || packagePinPattern.MatchString("evil\n.mvplugin") {
			t.Fatal("packagePinPattern loosened: a C0/DEL archive name passes")
		}
		state := InstallState{
			Version: "0.1.0", Archive: "evil\n.mvplugin", Source: "local",
			ResolvedVersion: "0.1.0", ArchiveSHA256: strings.Repeat("a", 64),
			InstalledAt: "2026-01-01T00:00:00Z",
		}
		if err := state.Validate("evil"); err == nil {
			t.Fatal("InstallState.Validate loosened: a C0/DEL archive name passes")
		}
	})
	t.Run("update/rollback wraps depend on the version grammar", func(t *testing.T) {
		// The %w wraps carry verifyStoredPackage errors (escaped/validated
		// internally) and ReadBoundedFile PathErrors on validated archive
		// names; version strings cross ValidateVersion before any raw %s.
		if err := millivolt.ValidateVersion("1.0.0\x00"); err == nil {
			t.Fatal("version grammar loosened: a C0/DEL version passes")
		}
		if pluginIDPattern.MatchString("evil\x1bid") {
			t.Fatal("pluginIDPattern loosened: a C0/DEL id passes")
		}
	})
}
