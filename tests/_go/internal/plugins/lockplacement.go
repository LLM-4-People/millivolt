package plugins

// R4-C1 ported neutral fixtures (from the round-4 D4 security probe, sandbox
// method.md). The probe proved the co-located lock arms at the owner level:
// Locks.Save follows a planted link flipped to an outside victim (decoy and
// dangling reads pass first), boot recovery commits through the flipped link
// under a normal healing line, and a failed Save embeds the attacker-chosen
// target raw in the boot error. The adjudicated fix is the validatePlugins
// placement gate, not a no-follow lock commit (which would break legitimate
// deployment symlinks). These ports therefore take the gate branch: each
// scene plants the co-located link and flips it, then asserts the config
// boundary refuses the placement fail-closed naming both keys, so the
// production boot/mutation never commits through the plantable link and the
// outside victim stays byte-identical. Before the placement gate,
// validatePlugins was length-only and accepted every co-located placement
// below.

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/config"
)

const lockPlacementSentinel = "victim-original-content-do-not-touch"

// lockPlacementConfig builds the operator config that co-locates the lock
// with the plugin directory, the layout the gate must refuse.
func lockPlacementConfig(dir, lockPath string) *config.Config {
	cfg := config.Default()
	cfg.PluginDir = dir
	cfg.PluginLockFile = lockPath
	return cfg
}

// requireLockPlacementRefusal asserts the gate refused the co-located lock,
// naming both keys, with no raw C0/DEL in the boot-facing refusal.
func requireLockPlacementRefusal(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("placement gate accepted a co-located lock, want a fail-closed refusal")
	}
	if !strings.Contains(err.Error(), "plugin_lock_file:") || !strings.Contains(err.Error(), "plugin_dir") {
		t.Fatalf("refusal must name both plugin_lock_file and plugin_dir: %v", err)
	}
	requireNeutralExternalText(t, err.Error())
}

// flipLockLink replaces the planted lock link with one pointing at target,
// the attacker action inside the read-to-commit window.
func flipLockLink(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func requireVictimUntouched(t *testing.T, victim string) {
	t.Helper()
	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != lockPlacementSentinel {
		t.Fatalf("outside victim was overwritten through the co-located lock: %q", got)
	}
}

// TestLockPlacementGateRefusesDecoyArm ports the D4 P1 decoy arm: the
// co-located lock link reads as a valid decoy document, the attacker flips it
// to an outside victim, and the gate refuses the placement at config load so
// the commit never follows the flipped link.
func TestLockPlacementGateRefusesDecoyArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "plugins.lock.json")
	decoy := filepath.Join(dir, "decoy-lock.json")
	locks := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if err := locks.SetPin("evil.mvplugin", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(decoy); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, lockPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// The read side follows the planted link and sees a valid lock document.
	if _, err := LoadLocks(lockPath); err != nil {
		t.Fatalf("decoy read must pass: %v", err)
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	flipLockLink(t, lockPath, victim)
	// The production boundary refuses the co-located placement, so no boot or
	// mutation ever commits through the flipped link.
	requireLockPlacementRefusal(t, lockPlacementConfig(dir, lockPath).Validate())
	requireVictimUntouched(t, victim)
}

// TestLockPlacementGateRefusesDanglingArm ports the D4 P2 dangling arm: a
// dangling co-located link reads as absence (the install/pin tolerance), the
// attacker flips it to an existing victim, and the gate refuses the placement.
func TestLockPlacementGateRefusesDanglingArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "plugins.lock.json")
	absent := filepath.Join(root, "not-created-yet.json")
	if err := os.Symlink(absent, lockPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	loaded, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatalf("dangling read must yield empty locks: %v", err)
	}
	if len(loaded.Pins) != 0 || len(loaded.Installs) != 0 {
		t.Fatal("expected empty locks from the dangling read")
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	flipLockLink(t, lockPath, victim)
	requireLockPlacementRefusal(t, lockPlacementConfig(dir, lockPath).Validate())
	requireVictimUntouched(t, victim)
}

// TestLockPlacementGateRefusesBootRecoveryColocatedLock ports the D4 P3
// end-to-end boot-recovery arm: a real signed previous archive, a garbage
// active archive (attacker-forceable recovery), a co-located decoy lock link
// flipped to an outside victim. The gate refuses the co-located config at
// load, so boot never reaches the recovery commit and the victim stays
// byte-identical (boot refuses rather than heals through the plantable link).
func TestLockPlacementGateRefusesBootRecoveryColocatedLock(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	trustPath := writeTrust(t, root, "release", pub)
	if _, err := LoadTrust(trustPath); err != nil {
		t.Fatal(err)
	}
	code := fixtureModule()
	prevRaw := writeRuntimeArchive(t, dir, "evil", "0.1.0", code, []string{"log"}, "release", priv)
	if err := os.Rename(filepath.Join(dir, "evil.mvplugin"), filepath.Join(dir, "evil.mvplugin.prev")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "evil.mvplugin"), []byte("invalid-active-archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "plugins.lock.json")
	decoy := filepath.Join(dir, "decoy-lock.json")
	locks := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if err := locks.SetPin("evil.mvplugin", pluginHash(prevRaw)); err != nil {
		t.Fatal(err)
	}
	if err := locks.SetInstall("evil", InstallState{
		Version: "0.1.0", Archive: "evil.mvplugin", Source: "local",
		ResolvedVersion: "0.1.0", ArchiveSHA256: pluginHash(prevRaw),
		InstalledAt: "2026-01-01T00:00:00Z",
		Previous: &PreviousInstallState{
			Version: "0.1.0", Archive: "evil.mvplugin.prev",
			ArchiveSHA256: pluginHash(prevRaw), Source: "local",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(decoy); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, lockPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := LoadLocks(lockPath); err != nil {
		t.Fatalf("boot decoy read must pass: %v", err)
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	flipLockLink(t, lockPath, victim)
	requireLockPlacementRefusal(t, lockPlacementConfig(dir, lockPath).Validate())
	requireVictimUntouched(t, victim)
	// The refused config never boots, so the active archive is not healed.
	active, err := os.ReadFile(filepath.Join(dir, "evil.mvplugin"))
	if err != nil || string(active) != "invalid-active-archive" {
		t.Fatalf("refused config healed the active archive: %q (%v)", active, err)
	}
}

// TestLockPlacementGateRefusesFailedSaveForgeryArm ports the D4 P4 raw-text
// arm b: the co-located lock link is flipped to a target whose name carries a
// newline plus a forged operator-action audit shape under a nonexistent
// parent. A failed Save would embed that target raw in writeError, returned
// through the raw recoveryErr %v (runtime.go) to the boot log.Fatalf. The gate
// refuses the co-located config at load, so the plantable channel is closed
// and the boot-facing refusal carries no raw C0/DEL. The recoveryErr
// neutrality this proves is conditional on the gate is classified explicitly
// in the R4-C3 escape census.
func TestLockPlacementGateRefusesFailedSaveForgeryArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "plugins.lock.json")
	decoy := filepath.Join(dir, "decoy-lock.json")
	locks := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if err := locks.SetPin("evil.mvplugin", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(decoy); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, lockPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := LoadLocks(lockPath); err != nil {
		t.Fatalf("boot decoy read must pass: %v", err)
	}
	forgedTarget := filepath.Join(root, "no-such-dir", "x\naudit: plugin_install outcome=\"ok\" id=\"backdoor\"")
	flipLockLink(t, lockPath, forgedTarget)
	err := lockPlacementConfig(dir, lockPath).Validate()
	requireLockPlacementRefusal(t, err)
	// The forged target is never created: the gate refuses before any commit.
	if _, statErr := os.Lstat(forgedTarget); !os.IsNotExist(statErr) {
		t.Fatalf("forged target created despite the gate refusal: %v", statErr)
	}
}

// TestLockPlacementGateRefusesLexicalDotDotArm ports the V4-1 lexical
// dot-dot-after-symlink probe: the raw lock spelling "<root>/link/../lock.json"
// with link -> plugin_dir/sub physically commits inside plugin_dir, while a
// lexical Clean before resolution sees an outside path and accepts it. The
// gate must resolve the raw spelling physically and refuse the co-located
// placement, so the planted flip never overwrites the outside victim.
func TestLockPlacementGateRefusesLexicalDotDotArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(sub, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	lockPath := root + "/link/../lock.json" // raw YAML-style spelling, no Clean
	physical := filepath.Join(dir, "lock.json")
	decoy := filepath.Join(dir, "decoy-lock.json")
	locks := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if err := locks.SetPin("evil.mvplugin", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(decoy); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, physical); err != nil {
		t.Fatal(err)
	}
	// The read side follows the raw spelling physically and sees the decoy.
	if _, err := LoadLocks(lockPath); err != nil {
		t.Fatalf("decoy read through the raw spelling must pass: %v", err)
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	flipLockLink(t, physical, victim)
	requireLockPlacementRefusal(t, lockPlacementConfig(dir, lockPath).Validate())
	requireVictimUntouched(t, victim)
}

// TestLockPlacementGateRefusesDanglingIntoArm ports the V4-2a dangling probe:
// an outside lock symlink whose destination inside plugin_dir does not exist
// yet. The first Save would create the lock inside through the link and a
// planted flip would then overwrite an outside victim. The gate must resolve
// the dangling leaf's destination and refuse the placement at load.
func TestLockPlacementGateRefusesDanglingIntoArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	cfgDir := filepath.Join(root, "config")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(cfgDir, "plugins.lock.json")
	physical := filepath.Join(dir, "plugins.lock.json")
	if err := os.Symlink(physical, lockPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// The dangling read tolerates absence (the install/pin tolerance).
	if _, err := LoadLocks(lockPath); err != nil {
		t.Fatalf("dangling read must yield empty locks: %v", err)
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	requireLockPlacementRefusal(t, lockPlacementConfig(dir, lockPath).Validate())
	requireVictimUntouched(t, victim)
}

// TestLockPlacementGateRefusesPlantedHopArm ports the V4-2b planted-hop probe:
// the attacker plants the in-dir destination as a link to an outside victim
// before boot, so the lock's link chain hops the attacker-writable plugin_dir
// entry while the final target lands outside. The gate must refuse any in-dir
// hop of the leaf's chain, not just the literal entry and the final target.
func TestLockPlacementGateRefusesPlantedHopArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	cfgDir := filepath.Join(root, "config")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	hop := filepath.Join(dir, "plugins.lock.json")
	if err := os.Symlink(victim, hop); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	lockPath := filepath.Join(cfgDir, "plugins.lock.json")
	if err := os.Symlink(hop, lockPath); err != nil {
		t.Fatal(err)
	}
	requireLockPlacementRefusal(t, lockPlacementConfig(dir, lockPath).Validate())
	requireVictimUntouched(t, victim)
}

// TestLockPlacementGateRefusesReverseTraversalArm ports the V4F-1 arm a probe:
// the raw spelling plugin_dir/link/../lock.json with link -> outside resolves
// physically outside, but the walk reads the attacker-writable in-dir link.
// The gate must refuse the traversal at load, before any flip, so the
// production Locks.Save never commits through a spelling whose in-dir entry
// the attacker can flip to redirect the ".." over an outside victim.
func TestLockPlacementGateRefusesReverseTraversalArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	lockPath := dir + "/link/../lock.json" // raw YAML-style spelling, no Clean
	victim := filepath.Join(root, "victimdir", "lock.json")
	if err := os.MkdirAll(filepath.Dir(victim), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	// The benign-looking scene is already refused: the traversal reads the
	// in-dir link, so no flip is needed to make the placement unsafe.
	requireLockPlacementRefusal(t, lockPlacementConfig(dir, lockPath).Validate())
	// The attacker flip inside plugin_dir redirects the ".." over the victim;
	// the refused config never boots or commits, so the victim stays intact.
	if err := os.MkdirAll(filepath.Join(root, "victimdir", "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	flipLockLink(t, link, filepath.Join(root, "victimdir", "a"))
	requireVictimUntouched(t, victim)
}

// TestLockPlacementGateRefusesRealEntryPassThroughArm ports the V4F-1 arm b
// probe: plugin_dir/sub/../../config/lock.json with sub a REAL in-dir
// directory resolves outside, but the walk reads dir/sub, which the attacker
// can replace with a link to any victim. The gate must refuse the traversal at
// load so the production Save never commits through the flippable entry.
func TestLockPlacementGateRefusesRealEntryPassThroughArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	sub := filepath.Join(dir, "sub")
	cfgDir := filepath.Join(root, "config")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := dir + "/sub/../../config/lock.json" // raw spelling, no Clean
	victim := filepath.Join(root, "victimdir", "config", "lock.json")
	if err := os.MkdirAll(filepath.Dir(victim), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	requireLockPlacementRefusal(t, lockPlacementConfig(dir, lockPath).Validate())
	// The attacker replaces the real in-dir entry with a link (a write inside
	// plugin_dir); the refused config never commits through it.
	if err := os.MkdirAll(filepath.Join(root, "victimdir", "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	flipLockLink(t, sub, filepath.Join(root, "victimdir", "a", "b"))
	requireVictimUntouched(t, victim)
}

// TestLockPlacementGateRefusesMissingNonfinalArm ports the V4F-1 arm c probe:
// plugin_dir/newdir/../../lock.json with newdir ABSENT at load appends the
// missing component literally and resolves outside, but the attacker can
// create newdir as a link inside plugin_dir before Save. The gate must refuse
// the in-dir traversal at load; the literally-appended prefix is itself
// contained, so no separate missing-nonfinal rule is needed.
func TestLockPlacementGateRefusesMissingNonfinalArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := dir + "/newdir/../../lock.json" // raw spelling, no Clean
	victim := filepath.Join(root, "victimdir", "lock.json")
	if err := os.MkdirAll(filepath.Dir(victim), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	requireLockPlacementRefusal(t, lockPlacementConfig(dir, lockPath).Validate())
	// The attacker creates the missing in-dir component as a link (only
	// possible inside plugin_dir); the refused config never commits through it.
	if err := os.MkdirAll(filepath.Join(root, "victimdir", "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "victimdir", "a", "b"), filepath.Join(dir, "newdir")); err != nil {
		t.Fatal(err)
	}
	requireVictimUntouched(t, victim)
}

// TestLockPlacementGateRefusesLeafDestinationTraversalArm ports the V4F-1
// arm d probe: an outside lock symlink whose destination routes through the
// REAL in-dir plugin_dir/sub and exits via ".." to an outside target. Literal,
// resolved target and leaf hops are all outside, so only full traversal
// containment refuses it at load. Production Save never re-validates (the gate
// is load-time only), so the load-time refusal is what keeps the flipped
// in-dir entry from redirecting the commit over an outside victim.
func TestLockPlacementGateRefusesLeafDestinationTraversalArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	sub := filepath.Join(dir, "sub")
	cfgDir := filepath.Join(root, "config")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(cfgDir, "lock.json")
	if err := os.Symlink(dir+"/sub/../../safe.json", lockPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	victim := filepath.Join(root, "victimdir", "safe.json")
	if err := os.MkdirAll(filepath.Dir(victim), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	requireLockPlacementRefusal(t, lockPlacementConfig(dir, lockPath).Validate())
	// The attacker flips the real in-dir entry the destination walk reads; the
	// refused config never boots, so Save never follows the redirected chain.
	if err := os.MkdirAll(filepath.Join(root, "victimdir", "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	flipLockLink(t, sub, filepath.Join(root, "victimdir", "a", "b"))
	requireVictimUntouched(t, victim)
}
