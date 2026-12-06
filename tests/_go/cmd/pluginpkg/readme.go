package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

var manifestKeyLine = regexp.MustCompile(`(?m)^\s*"([a-z_0-9]+)"\s*:`)

// TestDemoReadmeManifestExamples pins every demo README's manifest example
// to the producer's output shape: the same keys in the same order as the
// manifest struct encodes, valid digest and signature shapes, abi v1, known
// capabilities, and identity/version equal to the tracked plugin.json. The
// digest, signature and floor values are producer output, so the examples
// carry zero placeholders and the prose says so.
func TestDemoReadmeManifestExamples(t *testing.T) {
	var expected []string
	typ := reflect.TypeOf(plugins.PluginManifest{})
	for i := 0; i < typ.NumField(); i++ {
		tag := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
		if tag != "" && tag != "-" {
			expected = append(expected, tag)
		}
	}
	modules, err := filepath.Glob("../../demo-plugins/*/go.mod")
	if err != nil || len(modules) == 0 {
		t.Fatalf("no demo modules discovered: %v", err)
	}
	for _, module := range modules {
		dir := filepath.Dir(module)
		t.Run(filepath.Base(dir), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(dir, "README.md"))
			if err != nil {
				t.Fatal(err)
			}
			block := manifestExample(t, string(raw))
			var keys []string
			for _, match := range manifestKeyLine.FindAllStringSubmatch(block, -1) {
				keys = append(keys, match[1])
			}
			if strings.Join(keys, ",") != strings.Join(expected, ",") {
				t.Fatalf("README manifest keys = %v, producer encodes %v", keys, expected)
			}
			var example struct {
				ID           string   `json:"id"`
				Version      string   `json:"version"`
				ABI          string   `json:"abi"`
				MinMillivolt string   `json:"min_millivolt"`
				Capabilities []string `json:"capabilities"`
				Module       string   `json:"module"`
				ModuleSHA256 string   `json:"module_sha256"`
				License      string   `json:"license"`
				Signer       string   `json:"signer"`
				Signature    string   `json:"signature"`
			}
			if err := json.Unmarshal([]byte(block), &example); err != nil {
				t.Fatalf("README manifest example is not valid JSON: %v", err)
			}
			if example.ABI != "v1" || example.Module != "module.wasm" {
				t.Fatalf("example abi/module = %q/%q", example.ABI, example.Module)
			}
			if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(example.ModuleSHA256) {
				t.Fatalf("example module_sha256 shape = %q", example.ModuleSHA256)
			}
			if example.Signer == "" || !regexp.MustCompile(`^[0-9a-f]{128}$`).MatchString(example.Signature) {
				t.Fatalf("example signature shape = %q", example.Signature)
			}
			if err := millivolt.ValidateVersion(example.MinMillivolt); err != nil {
				t.Fatalf("example min_millivolt: %v", err)
			}
			// The producer stamps the floor from the repository VERSION, so
			// the prescribed example must carry exactly that release: a
			// future VERSION bump that leaves a stale floor behind is the
			// false-floor class (R1-24), and this row reddens then.
			if example.MinMillivolt != millivolt.Version() {
				t.Fatalf("example min_millivolt = %q, want the repository VERSION %q the producer stamps",
					example.MinMillivolt, millivolt.Version())
			}
			if len(example.Capabilities) == 0 {
				t.Fatal("example capabilities are empty")
			}
			for _, capability := range example.Capabilities {
				known := false
				for _, name := range plugins.PluginCapabilities {
					if capability == name {
						known = true
					}
				}
				if !known {
					t.Fatalf("example capability %q is outside the vocabulary", capability)
				}
			}
			declarationRaw, err := os.ReadFile(filepath.Join(dir, "plugin.json"))
			if err != nil {
				t.Fatal(err)
			}
			var declaration struct {
				ID      string `json:"id"`
				Version string `json:"version"`
			}
			if err := json.Unmarshal(declarationRaw, &declaration); err != nil {
				t.Fatal(err)
			}
			if example.ID != declaration.ID || example.Version != declaration.Version {
				t.Fatalf("example id/version = %q/%q, plugin.json declares %q/%q",
					example.ID, example.Version, declaration.ID, declaration.Version)
			}
		})
	}
}

// manifestExample extracts the fenced JSON block carrying module_sha256.
func manifestExample(t *testing.T, readme string) string {
	t.Helper()
	lines := strings.Split(readme, "\n")
	inFence := false
	var block []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence && strings.HasPrefix(trimmed, "```json") {
			inFence = true
			block = nil
			continue
		}
		if inFence && strings.HasPrefix(trimmed, "```") {
			inFence = false
			candidate := strings.Join(block, "\n")
			if strings.Contains(candidate, "module_sha256") {
				return candidate
			}
			continue
		}
		if inFence {
			block = append(block, line)
		}
	}
	t.Fatal("README carries no manifest example block")
	return ""
}
