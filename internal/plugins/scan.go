package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/LLM-4-People/millivolt/internal/boundedread"
)

// scannedPlugin is one plugin-directory entry after the shared shape/read
// chain. err carries the entry's refusal instead of aborting the scan: boot
// load recovers invalid archives and Verify reports every row, so each caller
// decides what an entry error means (A1). manifest, module and digest are set
// only when err is nil. duplicate carries the one duplicate-id refusal for the
// second and later entries naming an id, so boot and Verify report the same
// cause from the same fact (H1).
type scannedPlugin struct {
	name      string
	manifest  *PluginManifest
	module    []byte
	digest    string
	err       error
	duplicate error
}

// scanPluginDir is the one enumeration/read owner for the plugin directory:
// the suffix filter, the module-count cap, the regular-file and byte-cap
// pre-checks, the bounded read, the package-or-manifest dispatch, the
// archive-name rule, the digest match and the duplicate-id fact.
// LoadDirWithPolicy, Pin and Verify all read it and keep their distinct
// policies (load: recovery, pins, instantiation; pin: signatures and SetPin;
// verify: report rows). Directory-level failures abort; entry failures travel
// on the entry. The listing goes through the shared bounded-read owner, which
// caps MATCHING entries (not total directory entries) and stops at the first
// match beyond the cap (M17).
func scanPluginDir(dir string) ([]scannedPlugin, error) {
	tooMany := NewRefusal(fmt.Errorf("plugin dir: more than %d modules", MaxPluginFiles))
	entries, err := boundedread.ListDir(dir, MaxPluginFiles,
		func(entry os.DirEntry) bool {
			name := entry.Name()
			return strings.HasSuffix(name, PackageModuleSuffix) || strings.HasSuffix(name, PackageArchiveSuffix)
		},
		func() error { return tooMany })
	if err != nil {
		if errors.Is(err, tooMany) {
			return nil, err
		}
		return nil, fmt.Errorf("plugin dir %q: %w", dir, err)
	}
	out := make([]scannedPlugin, 0, len(entries))
	for _, entry := range entries {
		isArchive := strings.HasSuffix(entry.Name(), PackageArchiveSuffix)
		out = append(out, scanPluginEntry(dir, entry, isArchive))
	}
	markDuplicateIDs(out)
	return out, nil
}

// markDuplicateIDs computes the one duplicate-id fact every caller shares:
// the second and later entries naming an id carry the refusal boot reports.
// The effective id of an unreadable archive is its filename stem, the id
// recovery verifies, so the flag matches boot's post-recovery check; an
// unreadable legacy pair has no known id and boot refuses it on its own
// error before any duplicate could matter.
func markDuplicateIDs(scanned []scannedPlugin) {
	seen := make(map[string]string, len(scanned))
	for i := range scanned {
		entry := &scanned[i]
		id := ""
		if entry.manifest != nil {
			id = entry.manifest.ID
		} else if strings.HasSuffix(entry.name, PackageArchiveSuffix) {
			id = archiveID(entry.name)
		}
		if id == "" {
			continue
		}
		if other, exists := seen[id]; exists {
			entry.duplicate = NewRefusal(fmt.Errorf("duplicate plugin id %q already loaded from %q", id, other))
		} else {
			seen[id] = entry.name
		}
	}
}

// guestEntryError neutralizes one guest-derived error before it travels to a
// host log or stderr sink as a returned error value: the scan entry refusals
// (raw *PathError chains embedding guest-controlled filenames verbatim, and
// package/manifest decode errors carrying guest text) and Runtime.Close's
// aggregate shutdown error (a wazero trap embedding the guest's name-section
// function names verbatim). Flattening to escaped text is the same contract
// the trust and guest call sites use. A domain refusal keeps its classification
// around the neutralized text so Pin can still answer 400; filesystem and
// unknown causes stay operational. The original chain is intentionally not
// retained because these consumers format text rather than match sentinels.
func guestEntryError(err error) error {
	neutral := errors.New(guestErrorText(err))
	var refusal *RefusalError
	if errors.As(err, &refusal) {
		return NewRefusal(neutral)
	}
	return neutral
}

// scanPluginEntry validates one entry through the shared chain. The digest is
// the module SHA-256 for a .wasm pair and the whole-archive SHA-256 for a
// .mvplugin package, the same fact the pins record.
func scanPluginEntry(dir string, entry os.DirEntry, isArchive bool) scannedPlugin {
	name := entry.Name()
	scanned := scannedPlugin{name: name}
	limit := maxModuleBytes
	if isArchive {
		limit = MaxPackageArchiveBytes
	}
	info, err := entry.Info()
	switch {
	case err != nil:
		scanned.err = guestEntryError(err)
		return scanned
	case !IsRegularFileInfo(info) || info.Size() > int64(limit):
		scanned.err = NewRefusal(fmt.Errorf("not a regular file under the %d byte cap", limit))
		return scanned
	}
	raw, err := readBoundedInput(filepath.Join(dir, name), limit)
	if err != nil {
		scanned.err = guestEntryError(err)
		return scanned
	}
	if isArchive {
		return scanArchiveBytes(name, raw)
	}
	manifest, err := LoadPluginManifest(filepath.Join(dir, strings.TrimSuffix(name, PackageModuleSuffix)+".json"))
	if err != nil {
		scanned.err = guestEntryError(err)
		return scanned
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	switch {
	case manifest.Module != name:
		scanned.err = NewRefusal(fmt.Errorf("manifest names %q", manifest.Module))
	case digest != manifest.ModuleSHA256:
		scanned.err = NewRefusal(fmt.Errorf("digest mismatch"))
	default:
		scanned.manifest, scanned.module, scanned.digest = manifest, raw, digest
	}
	return scanned
}

// scanArchiveBytes applies the same archive shape, name and digest chain to
// bytes from the live directory or from a read-only pending/staging recovery
// plan. The static preflight can therefore validate the effective next-boot
// entry without copying files or maintaining a second package parser.
func scanArchiveBytes(name string, raw []byte) scannedPlugin {
	scanned := scannedPlugin{name: name}
	pkg, err := ReadPackage(raw)
	if err == nil {
		err = CheckArchiveName(name, pkg.Manifest)
	}
	if err != nil {
		scanned.err = guestEntryError(err)
		return scanned
	}
	scanned.manifest, scanned.module = pkg.Manifest, pkg.Module
	scanned.digest = pkg.ArchiveSHA256
	return scanned
}

// sortScannedPlugins keeps the effective set in the same filename order as the
// directory scan after read-only recovery overlays add or replace entries.
func sortScannedPlugins(scanned []scannedPlugin) {
	sort.Slice(scanned, func(i, j int) bool { return scanned[i].name < scanned[j].name })
}
