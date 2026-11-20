package boundedread

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// acceptSuffix keeps entries whose name ends in suffix: the consumers' filter
// shape (plugin suffixes, pack extensions) in miniature.
func acceptSuffix(suffix string) func(os.DirEntry) bool {
	return func(entry os.DirEntry) bool { return strings.HasSuffix(entry.Name(), suffix) }
}

func writeListDirEntry(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestListDirCapsMatchingEntries is the M17 semantics table: the cap counts
// MATCHING entries, never total directory entries, so unrelated neighbors
// never refuse a listing. Under and at the cap the accepted entries come back
// sorted by name; the first match beyond the cap refuses through the caller's
// tooMany wording, returned unwrapped.
func TestListDirCapsMatchingEntries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		matches   int
		unrelated int
		limit     int
		wantErr   bool
	}{
		{"under cap", 2, 3, 4, false},
		{"exact cap", 4, 3, 4, false},
		{"over cap", 5, 3, 4, true},
		{"zero cap refuses the first match", 1, 0, 0, true},
		{"empty directory", 0, 0, 4, false},
		{"unrelated only", 0, 5, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for i := 0; i < tc.matches; i++ {
				writeListDirEntry(t, dir, fmt.Sprintf("match-%02d.plugin", i))
			}
			for i := 0; i < tc.unrelated; i++ {
				writeListDirEntry(t, dir, fmt.Sprintf("other-%02d.txt", i))
			}
			tooMany := errors.New("too many matching entries")
			entries, err := ListDir(dir, tc.limit, acceptSuffix(".plugin"), func() error { return tooMany })
			if tc.wantErr {
				if !errors.Is(err, tooMany) {
					t.Fatalf("over-cap error = %v, want the caller's tooMany refusal", err)
				}
				if entries != nil {
					t.Fatalf("over-cap listing returned entries: %v", entries)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != tc.matches {
				t.Fatalf("accepted %d entries, want %d", len(entries), tc.matches)
			}
			for i, entry := range entries {
				if !strings.HasSuffix(entry.Name(), ".plugin") {
					t.Fatalf("unaccepted entry returned: %s", entry.Name())
				}
				if i > 0 && entries[i-1].Name() >= entry.Name() {
					t.Fatalf("entries not sorted by name: %s then %s", entries[i-1].Name(), entry.Name())
				}
			}
		})
	}
}

// TestListDirRawErrors pins the error contract consumers wrap: a missing
// directory keeps the *os.PathError chain os.IsNotExist matches, and a
// non-directory path is refused with the readdir not-a-directory shape instead
// of being opened.
func TestListDirRawErrors(t *testing.T) {
	dir := t.TempDir()
	_, err := ListDir(filepath.Join(dir, "absent"), 4, acceptSuffix(".plugin"),
		func() error { return errors.New("too many") })
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing directory error = %v, want the os.ErrNotExist chain", err)
	}
	file := filepath.Join(dir, "regular")
	writeListDirEntry(t, dir, "regular")
	_, err = ListDir(file, 4, acceptSuffix(".plugin"), func() error { return errors.New("too many") })
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("non-directory error = %v, want the not-a-directory refusal", err)
	}
}

// TestListDirStopsAtTheExcessMatch is the mechanical early-stop proof (the +1
// read): with every entry matching, the (limit+1)th match refuses and accept
// is never called on the rest of the directory. A read-all-then-filter
// implementation calls accept on every entry and reddens this count, and the
// retained memory of this owner stays at the match cap plus one batch.
func TestListDirStopsAtTheExcessMatch(t *testing.T) {
	dir := t.TempDir()
	const total = 600
	const limit = 3
	for i := 0; i < total; i++ {
		writeListDirEntry(t, dir, fmt.Sprintf("m-%03d.plugin", i))
	}
	calls := 0
	tooMany := errors.New("too many matching entries")
	_, err := ListDir(dir, limit, func(os.DirEntry) bool { calls++; return true },
		func() error { return tooMany })
	if !errors.Is(err, tooMany) {
		t.Fatalf("over-cap error = %v, want the tooMany refusal", err)
	}
	if calls != limit+1 {
		t.Fatalf("accept called %d times, want exactly %d: the listing must stop at the excess match", calls, limit+1)
	}
}

// TestListDirHugeDirectoryBoundsRetention is the huge-directory bound: tens of
// thousands of unrelated entries stream through the filter without counting
// against the match cap and without being retained, so the listing succeeds
// and returns exactly the few matching entries. A total-entry cap at the match
// limit over-refuses this directory and reddens here; the under-cap listing
// must still visit every entry to know no further match exists.
func TestListDirHugeDirectoryBoundsRetention(t *testing.T) {
	dir := t.TempDir()
	const unrelated = 20000
	for i := 0; i < unrelated; i++ {
		writeListDirEntry(t, dir, fmt.Sprintf("noise-%05d.txt", i))
	}
	writeListDirEntry(t, dir, "b.plugin")
	writeListDirEntry(t, dir, "a.plugin")
	calls := 0
	entries, err := ListDir(dir, 4, func(entry os.DirEntry) bool {
		calls++
		return strings.HasSuffix(entry.Name(), ".plugin")
	}, func() error { return errors.New("too many matching entries") })
	if err != nil {
		t.Fatalf("huge directory with two matches refused: %v", err)
	}
	if len(entries) != 2 || entries[0].Name() != "a.plugin" || entries[1].Name() != "b.plugin" {
		t.Fatalf("entries = %v, want exactly the two sorted matches", entries)
	}
	if calls != unrelated+2 {
		t.Fatalf("accept called %d times, want %d: an under-cap listing visits every entry", calls, unrelated+2)
	}
}
