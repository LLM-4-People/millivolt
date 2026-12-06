package plugins

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestWasmFixtureHasNoProductionImporter keeps the shared guest builder out of
// the shipped binary. The relocated tests/_go tree intentionally omits _test.go
// suffixes, so path ownership, not the filename alone, decides what is a test.
func TestWasmFixtureHasNoProductionImporter(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	const fixtureImport = "github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"
	importers := 0
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", ".venv", "agents", "node_modules", "site":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		usesFixture := false
		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			if importPath == fixtureImport {
				usesFixture = true
				break
			}
		}
		if !usesFixture {
			return nil
		}
		importers++
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if !strings.HasPrefix(relative, "tests/_go/") && !strings.HasSuffix(relative, "_test.go") {
			t.Errorf("production source imports the test-only WASM fixture: %s", relative)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if importers == 0 {
		t.Fatal("no fixture importers found; the census must not pass vacuously")
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("fixture import census did not start at the repository root: %v", err)
	}
}
