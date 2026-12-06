package plugins

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestScanPluginDirModuleCountCapBoundary pins MaxPluginFiles at both sides of
// the shared listing owner: the cap counts matching .wasm/.mvplugin entries,
// and the first match beyond it refuses the whole scan with the one named
// directory-level wording.
func TestScanPluginDirModuleCountCapBoundary(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < MaxPluginFiles; i++ {
		id := fmt.Sprintf("fixture-%02d", i)
		raw := signedArchiveBytes(t, id, "0.1.0", nil, "")
		if err := os.WriteFile(filepath.Join(dir, PackageArchiveName(id)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scanned, err := scanPluginDir(dir)
	if err != nil || len(scanned) != MaxPluginFiles {
		t.Fatalf("scan at the cap = %d entries, %v", len(scanned), err)
	}
	for _, entry := range scanned {
		if entry.err != nil {
			t.Fatalf("valid archive refused at the cap: %s: %v", entry.name, entry.err)
		}
	}
	extra := signedArchiveBytes(t, "fixture-extra", "0.1.0", nil, "")
	if err := os.WriteFile(filepath.Join(dir, PackageArchiveName("fixture-extra")), extra, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = scanPluginDir(dir)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("more than %d modules", MaxPluginFiles)) {
		t.Fatalf("scan above the cap = %v, want the module-count refusal", err)
	}
}

// TestScanPluginDirUnrelatedNeighborsDoNotCountAgainstTheCap is the M17
// no-over-refusal regression: a directory holding many unrelated files plus a
// few matching archives scans cleanly, because the cap counts matching entries
// only. A total-entry cap at MaxPluginFiles reddens here.
func TestScanPluginDirUnrelatedNeighborsDoNotCountAgainstTheCap(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 300; i++ {
		name := fmt.Sprintf("note-%03d.txt", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("not a plugin"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"alpha", "beta"} {
		raw := signedArchiveBytes(t, id, "0.1.0", nil, "")
		if err := os.WriteFile(filepath.Join(dir, PackageArchiveName(id)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scanned, err := scanPluginDir(dir)
	if err != nil {
		t.Fatalf("many unrelated neighbors refused the scan: %v", err)
	}
	if len(scanned) != 2 || scanned[0].name != "alpha.mvplugin" || scanned[1].name != "beta.mvplugin" {
		t.Fatalf("scanned = %v, want exactly the two sorted archives", scanned)
	}
	for _, entry := range scanned {
		if entry.err != nil {
			t.Fatalf("valid archive refused beside unrelated neighbors: %s: %v", entry.name, entry.err)
		}
	}
}
