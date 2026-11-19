package plugins

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

type packageZipEntry struct {
	name string
	data []byte
	mode os.FileMode
}

// TestWritePackageIsDeterministicAndReadable pins the producer owner beside
// the reader (A6): two runs over identical inputs are byte-identical, the
// produced bytes pass ReadPackage with exactly the closed entry names, and
// the archive-name rule accepts the id's name and refuses any other.
func TestWritePackageIsDeterministicAndReadable(t *testing.T) {
	module := fixtureModule()
	manifest := &PluginManifest{
		ID:           "fixture",
		Version:      "0.1.0",
		ABI:          "v1",
		MinMillivolt: fixtureMinMillivolt,
		Capabilities: []string{capLog},
		Module:       PackageModuleName,
		ModuleSHA256: pluginHash(module),
		License:      "MIT",
	}
	raw1, err := WritePackage([]byte(mustManifestJSON(t, manifest)), module)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := WritePackage([]byte(mustManifestJSON(t, manifest)), module)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatal("WritePackage is not deterministic over identical inputs")
	}
	pkg, err := ReadPackage(raw1)
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Manifest.ID != "fixture" || string(pkg.Module) != string(module) {
		t.Fatalf("produced package = %+v", pkg)
	}
	if strings.Join(pkg.Entries, ",") != PackageManifestName+","+PackageModuleName {
		t.Fatalf("entries = %v, want the closed producer names", pkg.Entries)
	}
	if err := CheckArchiveName(PackageArchiveName("fixture"), pkg.Manifest); err != nil {
		t.Fatalf("the id's archive name refused: %v", err)
	}
	if err := CheckArchiveName("other.mvplugin", pkg.Manifest); err == nil {
		t.Fatal("a mismatched archive name accepted")
	}
}

// TestReadPackageRefusesAmplifiedDirectoryCheaply pins the H5 pre-parse
// bound: a lying end-of-central-directory record declaring more entries or a
// larger central directory than the format allows is refused on the declared
// counts alone, before zip.NewReader parses the directory into memory. The
// fixture carries no real directory bytes, so the old path could only fail
// as an invalid zip after attempting the parse.
func TestReadPackageRefusesAmplifiedDirectoryCheaply(t *testing.T) {
	eocd := func(entries uint16, dirSize uint32, dirOffset uint32) []byte {
		record := make([]byte, 22)
		copy(record, []byte{0x50, 0x4b, 0x05, 0x06})
		binary.LittleEndian.PutUint16(record[8:10], entries)
		binary.LittleEndian.PutUint16(record[10:12], entries)
		binary.LittleEndian.PutUint32(record[12:16], dirSize)
		binary.LittleEndian.PutUint32(record[16:20], dirOffset)
		return append([]byte("PK\x03\x04fixture-local-header"), record...)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
		want string
	}{
		{"declared entry amplification", eocd(100, 64, 0), "more than 8 entries"},
		{"zip64 entry sentinel", eocd(0xFFFF, 64, 0), "more than 8 entries"},
		{"declared directory amplification", eocd(2, 1<<20, 0), "central directory exceeds"},
		{"zip64 directory sentinel", eocd(2, 0xFFFFFFFF, 0), "central directory exceeds"},
		{"zip64 offset sentinel", eocd(2, 64, 0xFFFFFFFF), "ZIP64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReadPackage(tc.raw)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("amplified directory = %v, want the pre-parse refusal %q", err, tc.want)
			}
		})
	}
}

// makeZip64OffsetBypass crafts an archive whose trailing EOCD declares <=8
// entries and a tiny central directory (passing the count and size gates)
// but sets the central-directory OFFSET to the ZIP64 sentinel 0xFFFFFFFF.
// Go's zip reader follows ZIP64 when any of records/size/offset is a
// sentinel, so it parses the LARGE real central directory the EOCD's small
// counts never described (R2-C5).
func makeZip64OffsetBypass(t *testing.T, entries int) []byte {
	t.Helper()
	// Local file header for one stored entry, so offset 0 is a plausible
	// archive start; the central directory follows.
	var local bytes.Buffer
	nameB := []byte(PackageManifestName)
	hdr := make([]byte, 30)
	copy(hdr[0:4], []byte{0x50, 0x4b, 0x03, 0x04})
	binary.LittleEndian.PutUint16(hdr[4:6], 20)
	binary.LittleEndian.PutUint16(hdr[8:10], 0) // stored
	binary.LittleEndian.PutUint16(hdr[26:28], uint16(len(nameB)))
	local.Write(hdr)
	local.Write(nameB)
	dataLen := local.Len()

	// Central directory: `entries` minimal 46-byte records with empty names.
	var cd bytes.Buffer
	for i := 0; i < entries; i++ {
		rec := make([]byte, 46)
		copy(rec[0:4], []byte{0x50, 0x4b, 0x01, 0x02})
		binary.LittleEndian.PutUint16(rec[4:6], 20)
		binary.LittleEndian.PutUint16(rec[6:8], 20)
		binary.LittleEndian.PutUint16(rec[10:12], 0) // stored
		cd.Write(rec)
	}
	cdSize := cd.Len()
	cdStart := dataLen

	// ZIP64 end of central directory record (56 bytes).
	z64 := make([]byte, 56)
	copy(z64[0:4], []byte{0x50, 0x4b, 0x06, 0x06})
	binary.LittleEndian.PutUint64(z64[4:12], 44) // size of remaining record
	binary.LittleEndian.PutUint16(z64[12:14], 45)
	binary.LittleEndian.PutUint16(z64[14:16], 45)
	// diskNbr=0, dirDiskNbr=0 at 16:20, 20:24
	binary.LittleEndian.PutUint64(z64[24:32], uint64(entries))
	binary.LittleEndian.PutUint64(z64[32:40], uint64(entries))
	binary.LittleEndian.PutUint64(z64[40:48], uint64(cdSize))
	binary.LittleEndian.PutUint64(z64[48:56], uint64(cdStart))
	z64Start := cdStart + cdSize

	// ZIP64 locator (20 bytes), immediately before the EOCD.
	loc := make([]byte, 20)
	copy(loc[0:4], []byte{0x50, 0x4b, 0x06, 0x07})
	binary.LittleEndian.PutUint32(loc[4:8], 0)
	binary.LittleEndian.PutUint64(loc[8:16], uint64(z64Start))
	binary.LittleEndian.PutUint32(loc[16:20], 1)

	// EOCD (22 bytes): small counts + small dir size, OFFSET sentinel.
	eocd := make([]byte, 22)
	copy(eocd[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
	binary.LittleEndian.PutUint16(eocd[8:10], 2)           // entries this disk
	binary.LittleEndian.PutUint16(eocd[10:12], 2)          // total entries
	binary.LittleEndian.PutUint32(eocd[12:16], 100)        // dir size (small)
	binary.LittleEndian.PutUint32(eocd[16:20], 0xFFFFFFFF) // dir offset sentinel

	var out bytes.Buffer
	out.Write(local.Bytes())
	out.Write(cd.Bytes())
	out.Write(z64)
	out.Write(loc)
	out.Write(eocd)
	return out.Bytes()
}

// TestReadPackageRefusesZip64OffsetSentinelCheaply is the R2-C5 regression:
// the offset sentinel with small declared counts slipped past the count and
// size gates, and zip.NewReader then parsed the amplified real directory
// before the entry cap refused it. The cheap gate must refuse the crafted
// archive before any parse; the mechanism arm proves the amplification the
// gate prevents is real.
func TestReadPackageRefusesZip64OffsetSentinelCheaply(t *testing.T) {
	raw := makeZip64OffsetBypass(t, 20000)
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("crafted archive no longer exercises the ZIP64 path: %v", err)
	}
	if len(zr.File) <= maxPackageEntries {
		t.Fatalf("crafted archive parsed %d entries, want more than the %d cap", len(zr.File), maxPackageEntries)
	}
	if err := checkPackageDirectory(raw); err == nil || !strings.Contains(err.Error(), "ZIP64") {
		t.Fatalf("checkPackageDirectory on the offset-sentinel archive = %v, want the cheap ZIP64 refusal", err)
	}
	if _, err := ReadPackage(raw); err == nil || !strings.Contains(err.Error(), "ZIP64") {
		t.Fatalf("ReadPackage on the offset-sentinel archive = %v, want the cheap ZIP64 refusal", err)
	}
}

// TestPackageSuffixPatternsComposeFromTheConstants is the R2-C16 contract
// pin: every suffix-bearing pattern equals the composition from the format
// constants, so a suffix change a filter misses reddens here instead of
// silently filtering the wrong names.
func TestPackageSuffixPatternsComposeFromTheConstants(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{"packagePinPattern", packagePinPattern.String(),
			`^[a-z0-9][a-z0-9._-]{0,63}` + regexp.QuoteMeta(PackageArchiveSuffix) + `$`},
		{"pluginAssetPattern", pluginAssetPattern.String(),
			`^[a-z0-9][a-z0-9._-]{0,127}` + regexp.QuoteMeta(PackageArchiveSuffix) + `$`},
		{"pluginModulePattern", pluginModulePattern.String(),
			`^[A-Za-z0-9._-]+` + regexp.QuoteMeta(PackageModuleSuffix) + `$`},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want the suffix-constant composition %q", tc.name, tc.got, tc.want)
		}
	}
}

// TestPackageSuffixLiteralsHaveOneOwner is the R2-C16 drift detector: the
// quoted suffix literals live exactly once, on their constant declarations;
// a re-spelled literal at a filter site reddens the pin.
func TestPackageSuffixLiteralsHaveOneOwner(t *testing.T) {
	requireSingleOwnerLine(t, map[string]string{
		`".mvplugin"`: "PackageArchiveSuffix",
		`".wasm"`:     "PackageModuleSuffix",
	})
}

func makePackageZip(t testing.TB, entries ...packageZipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		if entry.mode != 0 {
			header.SetMode(entry.mode)
		}
		w, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(entry.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func packageTestModule() []byte {
	return []byte("module bytes")
}

func packageTestManifest(t *testing.T, module []byte) []byte {
	t.Helper()
	sum := sha256.Sum256(module)
	return []byte(fmt.Sprintf(
		`{"id":"fixture","version":"0.1.0","abi":"v1","min_millivolt":%q,`+
			`"capabilities":["log"],"module":"module.wasm","module_sha256":%q,"license":"MIT"}`,
		fixtureMinMillivolt, hex.EncodeToString(sum[:])))
}

func standardPackageEntries(t *testing.T) []packageZipEntry {
	t.Helper()
	module := packageTestModule()
	return []packageZipEntry{
		{name: PackageManifestName, data: packageTestManifest(t, module)},
		{name: PackageModuleName, data: module},
		{name: packageLicenseName, data: []byte("MIT")},
		{name: packageReadmeName, data: []byte("fixture")},
	}
}

func TestReadPackageValid(t *testing.T) {
	raw := makePackageZip(t, standardPackageEntries(t)...)
	pkg, err := ReadPackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Manifest == nil || pkg.Manifest.ID != "fixture" {
		t.Fatalf("manifest = %+v", pkg.Manifest)
	}
	if !bytes.Equal(pkg.ManifestBytes, standardPackageEntries(t)[0].data) {
		t.Fatal("manifest bytes were not retained")
	}
	if !bytes.Equal(pkg.Module, packageTestModule()) {
		t.Fatalf("module = %q", pkg.Module)
	}
	wantEntries := []string{PackageManifestName, PackageModuleName, packageLicenseName, packageReadmeName}
	if strings.Join(pkg.Entries, ",") != strings.Join(wantEntries, ",") {
		t.Fatalf("entries = %q", pkg.Entries)
	}
	sum := sha256.Sum256(raw)
	if want := hex.EncodeToString(sum[:]); pkg.ArchiveSHA256 != want {
		t.Fatalf("archive digest = %q, want %q", pkg.ArchiveSHA256, want)
	}
}

func TestReadPackageRejectsInvalidArchives(t *testing.T) {
	module := packageTestModule()
	manifest := packageTestManifest(t, module)
	moduleSum := sha256.Sum256(module)
	moduleDigest := hex.EncodeToString(moduleSum[:])
	wrongDigest := strings.Repeat("0", 64)

	tooMany := []packageZipEntry{
		{name: "extra0", data: []byte("x")},
		{name: "extra1", data: []byte("x")},
		{name: "extra2", data: []byte("x")},
		{name: "extra3", data: []byte("x")},
		{name: "extra4", data: []byte("x")},
		{name: "extra5", data: []byte("x")},
		{name: "extra6", data: []byte("x")},
		{name: "extra7", data: []byte("x")},
		{name: "extra8", data: []byte("x")},
	}

	oversizedModule := bytes.Repeat([]byte("m"), maxModuleBytes+1)
	oversizedModuleManifest := packageTestManifest(t, oversizedModule)
	longLicense := strings.Repeat("x", MaxManifestBytes+1)
	oversizedManifest := []byte(fmt.Sprintf(
		`{"id":"fixture","version":"0.1.0","abi":"v1","min_millivolt":%q,`+
			`"capabilities":["log"],"module":"module.wasm","module_sha256":%q,"license":%q}`,
		fixtureMinMillivolt, moduleDigest, longLicense))
	manifestWith := func(old, new string) []byte {
		return []byte(strings.Replace(string(manifest), old, new, 1))
	}

	tests := []struct {
		name string
		raw  []byte
		want string
	}{
		{"empty", nil, "empty archive"},
		{"not zip", []byte("not a zip"), "invalid zip"},
		{"oversized archive", make([]byte, MaxPackageArchiveBytes+1), "archive exceeds"},
		{"too many entries", makePackageZip(t, tooMany...), "more than 8 entries"},
		{"duplicate entry", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: manifest},
			packageZipEntry{name: PackageManifestName, data: manifest},
			packageZipEntry{name: PackageModuleName, data: module}), "duplicate"},
		{"directory entry", makePackageZip(t, append(standardPackageEntries(t),
			packageZipEntry{name: "dir/", data: nil})...), "directory"},
		{"symlink entry", makePackageZip(t, append(standardPackageEntries(t)[:3],
			packageZipEntry{name: packageReadmeName, data: []byte("link"), mode: os.ModeSymlink | 0o777})...), "not a regular file"},
		{"path traversal", makePackageZip(t, append(standardPackageEntries(t),
			packageZipEntry{name: "../extra.txt", data: []byte("x")})...), "path traversal"},
		{"absolute path", makePackageZip(t, append(standardPackageEntries(t),
			packageZipEntry{name: "/extra.txt", data: []byte("x")})...), "absolute path"},
		{"backslash", makePackageZip(t, append(standardPackageEntries(t),
			packageZipEntry{name: `..\extra.txt`, data: []byte("x")})...), "backslash"},
		{"unknown entry", makePackageZip(t, append(standardPackageEntries(t),
			packageZipEntry{name: "extra.txt", data: []byte("x")})...), "unknown name"},
		{"missing manifest", makePackageZip(t,
			packageZipEntry{name: PackageModuleName, data: module}), "missing manifest.json"},
		{"missing module", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: manifest}), "missing module.wasm"},
		{"manifest unknown field", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: manifestWith(`"license":"MIT"`, `"license":"MIT","extra":true`)},
			packageZipEntry{name: PackageModuleName, data: module}), "unknown field"},
		{"manifest trailing json", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: append(append([]byte(nil), manifest...), []byte("{}")...)},
			packageZipEntry{name: PackageModuleName, data: module}), "exactly one JSON object"},
		{"manifest duplicate key", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: manifestWith(`"version":"0.1.0"`, `"version":"0.1.0","version":"9.9.9"`)},
			packageZipEntry{name: PackageModuleName, data: module}), "duplicate JSON key"},
		{"manifest case alias duplicate", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: manifestWith(`"version":"0.1.0"`, `"version":"0.1.0","Version":"9.9.9"`)},
			packageZipEntry{name: PackageModuleName, data: module}), "duplicate JSON key"},
		{"manifest empty", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: nil},
			packageZipEntry{name: PackageModuleName, data: module}), "EOF"},
		{"manifest names other module", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: manifestWith(`"module":"module.wasm"`, `"module":"other.wasm"`)},
			packageZipEntry{name: PackageModuleName, data: module}), "manifest names module"},
		{"manifest digest mismatch", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: manifestWith(moduleDigest, wrongDigest)},
			packageZipEntry{name: PackageModuleName, data: module}), "digest mismatch"},
		{"oversized manifest", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: oversizedManifest},
			packageZipEntry{name: PackageModuleName, data: module}), "manifest: uncompressed size exceeds"},
		{"oversized module", makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: oversizedModuleManifest},
			packageZipEntry{name: PackageModuleName, data: oversizedModule}), "module: uncompressed size exceeds"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := ReadPackage(test.raw)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %q, want substring %q", err, test.want)
			}
		})
	}
}
