package storage

import (
	"fmt"

	"github.com/LLM-4-People/millivolt/internal/physpath"
)

// ResolveDatabasePath returns the file identity SQLite actually opens for a
// configured db_path, through the shared kernel-mirroring physpath resolver
// (the one owner the plugin placement gates and the atomic writers share).
// db_path may be a symlink: SQLite follows it, while os.Rename operates on the
// directory entry, so admission derived from the link spelling would replace
// the link and leave the real file (and its row data) untouched. Resolving once
// at every boundary that derives admission names keeps the pending slot,
// rollback set and state marker beside the real file, and leaves the operator's
// link in place pointing at the replacement.
//
// A final symlink whose target does not exist yet is resolved to that
// destination so a first boot creates the configured target. An ordinary
// missing file is returned with its existing parent resolved and the absent
// components appended literally (Open owns its directory diagnosis). Symlink
// loops and unreadable components fail closed instead of guessing. A relative
// path resolves against the working directory and is returned absolute, which
// is the same file SQLite opens.
func ResolveDatabasePath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("database path is empty")
	}
	resolved, err := physpath.ResolveTarget(path)
	if err != nil {
		return "", fmt.Errorf("resolve database path %q: %w", path, err)
	}
	return resolved, nil
}
