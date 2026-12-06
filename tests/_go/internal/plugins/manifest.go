package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt"
	"github.com/LLM-4-People/millivolt/internal/config"
)

// fixtureMinMillivolt is the one floor literal for the plugins test package;
// every manifest fixture reads it so the value cannot drift per file.
const fixtureMinMillivolt = "0.1.0"

// fixtureFutureFloor is above every running release, for the boundary
// regressions that must refuse a candidate or stored archive requiring a
// newer millivolt (GAP3).
const fixtureFutureFloor = "99.0.0"

func fixtureManifest() *PluginManifest {
	sum := sha256.Sum256([]byte("module bytes"))
	return &PluginManifest{
		ID:           "fixture",
		Version:      "0.1.0",
		ABI:          "v1",
		MinMillivolt: fixtureMinMillivolt,
		Capabilities: []string{"log"},
		Module:       "module.wasm",
		ModuleSHA256: hex.EncodeToString(sum[:]),
		License:      "MIT",
	}
}

func mustManifestJSON(t testing.TB, m *PluginManifest) string {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func writeManifestFile(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestPluginManifestValidate drives every field rule at both sides of its
// boundary, including the canonical release grammar owned by version.go.
func TestPluginManifestValidate(t *testing.T) {
	digest := strings.Repeat("a", 64)
	tests := []struct {
		name   string
		mutate func(*PluginManifest)
		valid  bool
	}{
		{"baseline", func(m *PluginManifest) {}, true},
		{"id empty", func(m *PluginManifest) { m.ID = "" }, false},
		{"id uppercase", func(m *PluginManifest) { m.ID = "Fixture" }, false},
		{"id leading punctuation", func(m *PluginManifest) { m.ID = ".fixture" }, false},
		{"id too long", func(m *PluginManifest) { m.ID = strings.Repeat("a", 65) }, false},
		{"id at the cap", func(m *PluginManifest) { m.ID = strings.Repeat("a", 64) }, true},
		{"version empty", func(m *PluginManifest) { m.Version = "" }, false},
		{"version two components", func(m *PluginManifest) { m.Version = "1.0" }, false},
		{"version four components", func(m *PluginManifest) { m.Version = "1.0.0.0" }, false},
		{"version v prefix", func(m *PluginManifest) { m.Version = "v1.0.0" }, false},
		{"version build metadata", func(m *PluginManifest) { m.Version = "1.0.0+build.5" }, false},
		{"version leading zero", func(m *PluginManifest) { m.Version = "01.0.0" }, false},
		{"version prerelease leading zero", func(m *PluginManifest) { m.Version = "1.0.0-01" }, false},
		{"version empty prerelease", func(m *PluginManifest) { m.Version = "1.0.0-" }, false},
		{"version empty prerelease identifier", func(m *PluginManifest) { m.Version = "1.0.0-alpha..1" }, false},
		{"version whitespace", func(m *PluginManifest) { m.Version = " 1.0.0" }, false},
		{"version prerelease", func(m *PluginManifest) { m.Version = "1.0.0-alpha.1" }, true},
		{"version zero prerelease", func(m *PluginManifest) { m.Version = "1.0.0-0" }, true},
		{"version huge component", func(m *PluginManifest) { m.Version = "18446744073709551616.0.0" }, true},
		{"abi empty", func(m *PluginManifest) { m.ABI = "" }, false},
		{"abi v2", func(m *PluginManifest) { m.ABI = "v2" }, false},
		{"min_millivolt v prefix", func(m *PluginManifest) { m.MinMillivolt = "v0.1.0" }, false},
		{"min_millivolt build metadata", func(m *PluginManifest) { m.MinMillivolt = "0.1.0+meta" }, false},
		{"min_millivolt leading zero", func(m *PluginManifest) { m.MinMillivolt = "0.01.0" }, false},
		{"capabilities empty", func(m *PluginManifest) { m.Capabilities = nil }, false},
		{"capabilities over cap", func(m *PluginManifest) {
			m.Capabilities = make([]string, MaxCapabilities+1)
			for i := range m.Capabilities {
				m.Capabilities[i] = "log"
			}
		}, false},
		{"capabilities duplicate", func(m *PluginManifest) { m.Capabilities = []string{"log", "log"} }, false},
		{"capabilities unknown", func(m *PluginManifest) { m.Capabilities = []string{"exec"} }, false},
		{"capabilities whole vocabulary", func(m *PluginManifest) { m.Capabilities = append([]string(nil), PluginCapabilities...) }, true},
		{"module without wasm suffix", func(m *PluginManifest) { m.Module = "module.wat" }, false},
		{"module path separator", func(m *PluginManifest) { m.Module = "dir/module.wasm" }, false},
		{"module empty", func(m *PluginManifest) { m.Module = "" }, false},
		{"digest short", func(m *PluginManifest) { m.ModuleSHA256 = strings.Repeat("a", 63) }, false},
		{"digest long", func(m *PluginManifest) { m.ModuleSHA256 = strings.Repeat("a", 65) }, false},
		{"digest uppercase", func(m *PluginManifest) { m.ModuleSHA256 = strings.Repeat("A", 64) }, false},
		{"digest non hex", func(m *PluginManifest) { m.ModuleSHA256 = strings.Repeat("z", 64) }, false},
		{"license empty", func(m *PluginManifest) { m.License = "" }, false},
		{"license whitespace", func(m *PluginManifest) { m.License = "   " }, false},
		{"signer without signature", func(m *PluginManifest) { m.Signer = "release" }, false},
		{"signature without signer", func(m *PluginManifest) { m.Signature = strings.Repeat("a", 128) }, false},
		{"signer uppercase", func(m *PluginManifest) {
			m.Signer = "Release"
			m.Signature = strings.Repeat("a", 128)
		}, false},
		{"signature short", func(m *PluginManifest) {
			m.Signer = "release"
			m.Signature = strings.Repeat("a", 127)
		}, false},
		{"signature uppercase", func(m *PluginManifest) {
			m.Signer = "release"
			m.Signature = strings.Repeat("A", 128)
		}, false},
		{"signature non hex", func(m *PluginManifest) {
			m.Signer = "release"
			m.Signature = strings.Repeat("z", 128)
		}, false},
		{"signed pair", func(m *PluginManifest) {
			m.Signer = "release"
			m.Signature = strings.Repeat("a", 128)
		}, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := fixtureManifest()
			m.ModuleSHA256 = digest
			test.mutate(m)
			err := m.Validate()
			if test.valid && err != nil {
				t.Fatalf("valid manifest rejected: %v", err)
			}
			if !test.valid && err == nil {
				t.Fatal("invalid manifest accepted")
			}
		})
	}
	var nilManifest *PluginManifest
	if err := nilManifest.Validate(); err == nil {
		t.Fatal("nil manifest accepted")
	}
}

// TestPluginManifestDecodeRejectsMalformedDocuments drives the strict JSON
// boundary: wrong types, missing fields, unknown fields, trailing data and
// non-object documents all fail before Validate answers.
func TestPluginManifestDecodeRejectsMalformedDocuments(t *testing.T) {
	valid := mustManifestJSON(t, fixtureManifest())
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "", "EOF"},
		// Only zero bytes mean EOF; whitespace is not an empty-body command.
		{"whitespace only", "   \n", "JSON object required"},
		{"array", "[]", "JSON object required"},
		{"scalar", `"manifest"`, "JSON object required"},
		{"null", "null", "JSON object required"},
		{"malformed", `{"id":`, "invalid JSON"},
		{"missing every field", "{}", "id:"},
		{"missing version", `{"id":"fixture"}`, "version:"},
		{"id number", strings.Replace(valid, `"id":"fixture"`, `"id":123`, 1), "cannot unmarshal number"},
		// null leaves the string field empty; Validate owns that refusal.
		{"version null", strings.Replace(valid, `"version":"0.1.0"`, `"version":null`, 1), "version:"},
		{"capabilities string", strings.Replace(valid, `"capabilities":["log"]`, `"capabilities":"log"`, 1), "cannot unmarshal string"},
		{"capabilities number entry", strings.Replace(valid, `"capabilities":["log"]`, `"capabilities":[1]`, 1), "cannot unmarshal number"},
		{"module boolean", strings.Replace(valid, `"module":"module.wasm"`, `"module":true`, 1), "cannot unmarshal bool"},
		{"unknown field", strings.Replace(valid, `"license":"MIT"`, `"license":"MIT","extra":true`, 1), "unknown field"},
		{"trailing object", valid + "{}", "exactly one JSON object"},
		{"trailing garbage", valid + "garbage", "exactly one JSON object"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := LoadPluginManifest(writeManifestFile(t, test.raw))
			if err == nil {
				t.Fatal("malformed manifest accepted")
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %q, want substring %q", err, test.want)
			}
		})
	}
}

// TestPluginManifestRejectsDuplicateKeys is the R1-14 differential: the PR's
// hand-rolled decoder accepted duplicate keys last-wins at the signature
// trust boundary, so a document could carry one version for review and
// another for the load. The canonical adminjson boundary rejects duplicates,
// including case aliases of struct fields.
func TestPluginManifestRejectsDuplicateKeys(t *testing.T) {
	valid := mustManifestJSON(t, fixtureManifest())
	sum := sha256.Sum256([]byte("module bytes"))
	digest := hex.EncodeToString(sum[:])
	tests := []struct {
		name string
		raw  string
	}{
		{"duplicate version", strings.Replace(valid, `"version":"0.1.0"`, `"version":"0.1.0","version":"9.9.9"`, 1)},
		{"case alias version", strings.Replace(valid, `"version":"0.1.0"`, `"version":"0.1.0","Version":"9.9.9"`, 1)},
		{"duplicate capabilities", strings.Replace(valid, `"capabilities":["log"]`, `"capabilities":["log"],"capabilities":["http:fetch"]`, 1)},
		{"duplicate module_sha256", strings.Replace(valid,
			`"module_sha256":"`+digest+`"`,
			`"module_sha256":"`+digest+`","module_sha256":"`+strings.Repeat("0", 64)+`"`, 1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := LoadPluginManifest(writeManifestFile(t, test.raw))
			if err == nil {
				t.Fatal("duplicate JSON keys accepted last-wins")
			}
			if !strings.Contains(err.Error(), "duplicate JSON key") {
				t.Fatalf("error = %q, want the duplicate-key refusal", err)
			}
		})
	}
}

// TestCheckMinMillivolt pins the one floor comparison owner: older and equal
// floors pass, newer floors fail, invalid floors are rejected by the
// canonical grammar, and oversized numeric components order exactly instead
// of falling back to lexicographic comparison.
func TestCheckMinMillivolt(t *testing.T) {
	tests := []struct {
		name    string
		min     string
		running string
		wantErr bool
	}{
		{"older", "0.1.0", "0.4.24", false},
		{"equal", "0.4.24", "0.4.24", false},
		{"newer patch", "0.4.25", "0.4.24", true},
		{"newer minor", "0.5.0", "0.4.24", true},
		{"newer major", "1.0.0", "0.4.24", true},
		{"zero floor", "0.0.0", "0.4.24", false},
		{"prerelease below release", "0.4.24-alpha", "0.4.24", false},
		{"release below prerelease floor", "0.4.24", "0.4.24-alpha", true},
		{"prerelease ordering", "0.4.24-alpha.2", "0.4.24-alpha.10", false},
		{"huge component orders exactly", "2.0.0", "18446744073709551616.0.0", false},
		{"huge floor above small running", "18446744073709551616.0.0", "2.0.0", true},
		{"invalid floor", "latest", "0.4.24", true},
		{"v prefix floor", "v0.1.0", "0.4.24", true},
		{"build metadata floor", "0.1.0+meta", "0.4.24", true},
		{"leading zero floor", "00.1.0", "0.4.24", true},
		{"empty floor", "", "0.4.24", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := checkMinMillivolt(test.min, test.running)
			if test.wantErr && err == nil {
				t.Fatalf("floor %q against running %q accepted", test.min, test.running)
			}
			if !test.wantErr && err != nil {
				t.Fatalf("floor %q against running %q rejected: %v", test.min, test.running, err)
			}
		})
	}
	// The exported owner compares against the real running version.
	if err := CheckMinMillivolt("0.0.0"); err != nil {
		t.Fatalf("zero floor against running %s: %v", millivolt.Version(), err)
	}
	if err := CheckMinMillivolt(millivolt.Version()); err != nil {
		t.Fatalf("equal floor against running %s: %v", millivolt.Version(), err)
	}
	if err := CheckMinMillivolt("999999.0.0"); err == nil {
		t.Fatal("floor above every running release accepted")
	}
	if err := CheckMinMillivolt("not-a-version"); err == nil {
		t.Fatal("invalid floor accepted")
	}
}

// TestLoadPluginManifestFileBounds pins the file boundary: a missing file,
// an oversized document and a non-regular file all fail closed.
func TestLoadPluginManifestFileBounds(t *testing.T) {
	if _, err := LoadPluginManifest(filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("missing manifest accepted")
	}
	valid := mustManifestJSON(t, fixtureManifest())
	dir := t.TempDir()
	oversized := filepath.Join(dir, "big.json")
	body := strings.Replace(valid, `"license":"MIT"`, `"license":"`+strings.Repeat("x", MaxManifestBytes)+`"`, 1)
	if err := os.WriteFile(oversized, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPluginManifest(oversized); err == nil || !strings.Contains(err.Error(), "byte cap") {
		t.Fatalf("oversized manifest = %v, want the byte cap", err)
	}
	// A directory named like a manifest is refused before any read.
	notRegular := filepath.Join(dir, "dir.json")
	if err := os.Mkdir(notRegular, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPluginManifest(notRegular); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory manifest = %v, want the regular-file refusal", err)
	}
	// A valid round trip keeps every field.
	m, err := LoadPluginManifest(writeManifestFile(t, valid))
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "fixture" || m.Version != "0.1.0" || m.Module != "module.wasm" {
		t.Fatalf("round trip = %+v", m)
	}
}

// TestPluginManifestHostContract pins the install manifest to its host owner
// (M16). The manifest never crosses the guest wire: sdk/abi/v1/schema.json
// owns the capability vocabulary and the guest messages and has no Manifest
// definition. The JSON field names and order, the signing payload order
// (byte-compatible with the published packages) and the documented field list
// are one host contract; a unilateral field drift reddens here instead of
// silently invalidating every published package's signature.
func TestPluginManifestHostContract(t *testing.T) {
	wantFields := []string{"id", "version", "abi", "min_millivolt", "capabilities", "module", "module_sha256", "license", "signer", "signature"}
	typ := reflect.TypeOf(PluginManifest{})
	if typ.NumField() != len(wantFields) {
		t.Fatalf("manifest has %d fields, the contract pins %d", typ.NumField(), len(wantFields))
	}
	for i, want := range wantFields {
		field := typ.Field(i)
		name, opts, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name != want {
			t.Errorf("field %d JSON name = %q, the contract pins %q", i, name, want)
		}
		wantOmit := want == "signer" || want == "signature"
		if strings.Contains(opts, "omitempty") != wantOmit {
			t.Errorf("field %q omitempty placement drifted from the contract", want)
		}
	}
	// The signing payload order is byte-compatible with published packages:
	// id, version, abi, min_millivolt, module, module_sha256, comma-joined
	// capabilities, license, newline-separated. The literal pins the canonical
	// fixture's exact bytes (module digest of "module bytes"), not a
	// re-derivation of the owner.
	m := fixtureManifest()
	wantPayload := "fixture\n0.1.0\nv1\n0.1.0\nmodule.wasm\n5c073b6de205a83e4df87dcd07111be224ad4435a8c08ca0ba10e68dcf38fe92\nlog\nMIT"
	if got := string(m.SigningPayload()); got != wantPayload {
		t.Errorf("SigningPayload = %q, the contract pins %q", got, wantPayload)
	}
	multi := fixtureManifest()
	multi.Capabilities = []string{"log", "emit_metric", "http:fetch"}
	if !strings.Contains(string(multi.SigningPayload()), "\nlog,emit_metric,http:fetch\n") {
		t.Errorf("capability join lost its declaration order: %q", multi.SigningPayload())
	}
	// The documented field list is the same contract in prose.
	raw, err := os.ReadFile("../../docs/plugin-package.md")
	if err != nil {
		t.Fatal(err)
	}
	sentence := regexp.MustCompile(`The manifest fields are ([^.]+)\.`).FindSubmatch(raw)
	if sentence == nil {
		t.Fatal("docs/plugin-package.md no longer states the manifest field list")
	}
	var documented []string
	for _, match := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(string(sentence[1]), -1) {
		documented = append(documented, match[1])
	}
	if strings.Join(documented, ",") != strings.Join(wantFields, ",") {
		t.Errorf("docs field list = %v, the contract pins %v", documented, wantFields)
	}
}

// TestPluginPackageBoundsTableMatchesOwners pins every numeric row of the
// bounds table in docs/plugin-package.md to the Go constant that enforces it
// (R7-C12), the same way the manifest field list is pinned above, so a hand
// edit of the table cannot state a limit the code does not enforce.
func TestPluginPackageBoundsTableMatchesOwners(t *testing.T) {
	raw, err := os.ReadFile("../../docs/plugin-package.md")
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		cells := strings.Split(line, "|")
		if len(cells) != 4 { // | item | limit |
			continue
		}
		rows[strings.TrimSpace(cells[1])] = strings.TrimSpace(cells[2])
	}
	for _, tc := range []struct {
		item string
		want string
	}{
		{"Archive file", fmt.Sprintf("%d MiB", MaxPackageArchiveBytes>>20)},
		{"Uncompressed `module.wasm`", fmt.Sprintf("%d MiB", maxModuleBytes>>20)},
		{"Archive entries", fmt.Sprintf("%d", maxPackageEntries)},
		{"Manifest", fmt.Sprintf("%d KiB", MaxManifestBytes>>10)},
		{"Active plugins", fmt.Sprintf("%d,", MaxPluginFiles)},
		{"Trust keys", fmt.Sprintf("%d", maxTrustKeys)},
		{"Digest pins", fmt.Sprintf("%d", maxPinFiles)},
		// "Previous archives per plugin" has no count constant: the one
		// retained rollback artifact is the fixed name <id>.mvplugin plus
		// previousArchiveSuffix, overwritten by every commit, so the row is
		// pinned to that owner and must stay at 1.
		{"Previous archives per plugin", "1"},
	} {
		if got := rows[tc.item]; !strings.HasPrefix(got, tc.want) {
			t.Errorf("bounds row %q = %q, its Go owner states %q", tc.item, got, tc.want)
		}
	}
	// The rule pack cap is a config owner. The sentence wraps, so it is read
	// whitespace-collapsed.
	want := fmt.Sprintf("the same %d KiB cap the boot merge enforces", config.RulePackMaxBytes>>10)
	if text := strings.Join(strings.Fields(string(raw)), " "); !strings.Contains(text, want) {
		t.Errorf("docs/plugin-package.md does not state %q", want)
	}
	if got := previousArchiveName("id"); got != "id.mvplugin"+previousArchiveSuffix {
		t.Errorf("the previous archive is one fixed name, got %q", got)
	}
}

// wasmPageSize is the WebAssembly linear memory page, 64 KiB (2^16), the
// unit maxMemoryPages counts. It is a specification constant; wazero v1.12.0
// declares its copy in the engine's internal package, which this module
// never imports, so the value is named here once.
const wasmPageSize = 64 << 10

// numberWords spells the small counts the documents state in prose. The
// table is shared by every guide test below, so one count reads the same
// word everywhere and a count past the table is refused, never mis-spelled.
var numberWords = [...]string{"zero", "one", "two", "three", "four", "five", "six", "seven",
	"eight", "nine", "ten", "eleven", "twelve"}

// numberWord spells count as a document does.
func numberWord(t *testing.T, count int) string {
	t.Helper()
	if count >= len(numberWords) {
		t.Fatalf("count %d has no number word in the test table", count)
	}
	return numberWords[count]
}

// documentStates reports whether the document at path, read
// whitespace-collapsed because the guides wrap, contains want.
func documentStates(t *testing.T, path, want string) bool {
	t.Helper()
	raw, err := os.ReadFile("../../" + path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(strings.Join(strings.Fields(string(raw)), " "), want)
}

// TestPluginCapabilityCountGuidesMatchOwner pins the capability count in the
// documents that state it to len(PluginCapabilities), the list that owns it.
// A count spelled by hand goes stale the day a capability is added, and no
// other test reads these sentences: the ABI mirror compares names, not the
// count. Each document wraps, so it is read whitespace-collapsed.
func TestPluginCapabilityCountGuidesMatchOwner(t *testing.T) {
	word := numberWord(t, len(PluginCapabilities))
	for _, tc := range []struct{ path, want string }{
		{"docs/plugin-ecosystem.md", fmt.Sprintf("has %s capabilities", word)},
		{"demo-plugins/opencode-usage-limits/README.md", fmt.Sprintf("all %s v1 capabilities", word)},
		{"docs/plugin-system.md", fmt.Sprintf("vocabulary of %s capabilities gating those imports", word)},
		// The census joins a number to its unit with whitespace, so it
		// cannot read a hyphenated compound. These two spellings state the
		// count that way, and the authoring guide states it nowhere else.
		{"docs/plugin-authoring.md", fmt.Sprintf("closed %s-capability vocabulary", word)},
		{"demo-plugins/opencode-usage-limits/README.md", fmt.Sprintf("the full %s-capability v1 vocabulary", word)},
	} {
		t.Run(tc.path, func(t *testing.T) {
			if !documentStates(t, tc.path, tc.want) {
				t.Errorf("%s does not state %q", tc.path, tc.want)
			}
		})
	}
}

// TestPluginHostImportCountGuidesMatchOwner pins the host import count in
// every document that states it to len(hostImports), the list that owns it.
// The authoring guide states it in a table row, which the figure census
// skips by design, so this test is that row's only reader.
func TestPluginHostImportCountGuidesMatchOwner(t *testing.T) {
	word := numberWord(t, len(hostImports))
	for _, tc := range []struct{ path, want string }{
		{"docs/plugin-system.md", fmt.Sprintf("%s bounded host imports", word)},
		{"docs/architecture.md", fmt.Sprintf("the %s capability-gated host imports", word)},
		{"docs/plugin-authoring.md", fmt.Sprintf("binding the %s host imports", word)},
	} {
		t.Run(tc.path, func(t *testing.T) {
			if !documentStates(t, tc.path, tc.want) {
				t.Errorf("%s does not state %q", tc.path, tc.want)
			}
		})
	}
}

// TestPluginLifecycleExportCountGuideMatchesOwner pins the authoring guide's
// lifecycle method count to len(lifecycleExports), the list that owns it.
func TestPluginLifecycleExportCountGuideMatchesOwner(t *testing.T) {
	want := fmt.Sprintf("A guest implements %s lifecycle methods", numberWord(t, len(lifecycleExports)))
	if !documentStates(t, "docs/plugin-authoring.md", want) {
		t.Errorf("docs/plugin-authoring.md does not state %q", want)
	}
}

// TestPluginStagingBoundGuideMatchesOwner pins the package guide's staging
// bound to maxUninstallStagingFiles, expressed per active plugin as the
// document states it.
func TestPluginStagingBoundGuideMatchesOwner(t *testing.T) {
	want := fmt.Sprintf("More staging entries than the bound (%s per active plugin cap)",
		numberWord(t, maxUninstallStagingFiles/MaxPluginFiles))
	if !documentStates(t, "docs/plugin-package.md", want) {
		t.Errorf("docs/plugin-package.md does not state %q", want)
	}
}

// TestDemoOverflowBucketGuideMatchesOwner pins the demo README's overflow
// bucket figure to maxModels, the unexported constant in the demo's nested
// module that bounds the per-plugin totals table. No package here can import
// it, so the constant is read from usage.go as text. The sentence wraps
// across lines, so the README is read whitespace-collapsed.
func TestDemoOverflowBucketGuideMatchesOwner(t *testing.T) {
	raw, err := os.ReadFile("../../demo-plugins/opencode-usage-limits/usage.go")
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`(?m)^\s*maxModels\s*=\s*(\d+)\s*$`).FindSubmatch(raw)
	if match == nil {
		t.Fatal("demo-plugins/opencode-usage-limits/usage.go does not declare maxModels = <n>")
	}
	want := "overflow bucket beyond " + string(match[1]) + " models"
	readme, err := os.ReadFile("../../demo-plugins/opencode-usage-limits/README.md")
	if err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(strings.Fields(string(readme)), " "); !strings.Contains(text, want) {
		t.Errorf("demo-plugins/opencode-usage-limits/README.md does not state %q", want)
	}
}

// TestPluginIDBoundGuideMatchesOwner pins the id length sentence of the
// authoring guide to pluginIDMaxBytes, the constant the id pattern and the
// refusal text are derived from.
func TestPluginIDBoundGuideMatchesOwner(t *testing.T) {
	raw, err := os.ReadFile("../../docs/plugin-authoring.md")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("a lowercase identifier of at most %d characters", pluginIDMaxBytes)
	if text := strings.Join(strings.Fields(string(raw)), " "); !strings.Contains(text, want) {
		t.Errorf("docs/plugin-authoring.md does not state %q", want)
	}
}

// TestPluginContainersAndGuidesMemoryFiguresMatchOwner pins the per-guest
// linear memory figure in every document that states it to the constant that
// enforces it (maxMemoryPages, applied per guest as the linear memory limit),
// and the sum over the module count in docs/containers.md. The documents wrap,
// so each is read whitespace-collapsed. The archive and ingress figures of the
// same paragraph are pinned in cmd/proxy, the package that owns
// pluginUploadBodyCap.
func TestPluginContainersAndGuidesMemoryFiguresMatchOwner(t *testing.T) {
	guestMiB := maxMemoryPages * wasmPageSize >> 20
	for _, tc := range []struct{ path, want string }{
		{"docs/containers.md", fmt.Sprintf("linear memory is capped at %d MiB", guestMiB)},
		{"docs/plugin-ecosystem.md", fmt.Sprintf("Memory is capped at %d MiB per guest", guestMiB)},
		{"docs/plugin-system.md", fmt.Sprintf("(%d MiB of linear memory per guest)", guestMiB)},
		{"SECURITY.md", fmt.Sprintf("Linear memory is capped at %d MiB per guest", guestMiB)},
		{"docs/architecture.md", fmt.Sprintf("a hard %d MiB linear-memory ceiling", guestMiB)},
		// The sum sentence wraps between the guest count and the sum; the
		// collapsed read joins the two halves.
		{"docs/containers.md", fmt.Sprintf("so %d guests add up to %d MiB on top of the documented steady state", MaxPluginFiles, MaxPluginFiles*guestMiB)},
	} {
		t.Run(tc.path+" "+tc.want, func(t *testing.T) {
			raw, err := os.ReadFile("../../" + tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if text := strings.Join(strings.Fields(string(raw)), " "); !strings.Contains(text, tc.want) {
				t.Errorf("%s does not state %q", tc.path, tc.want)
			}
		})
	}
}
