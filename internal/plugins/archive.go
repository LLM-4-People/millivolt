package plugins

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	// MaxPackageArchiveBytes is the one byte cap for a .mvplugin archive.
	// The operator upload routes reference this owner instead of restating
	// the limit, so the read gate and the upload gate cannot drift apart.
	MaxPackageArchiveBytes = 32 << 20
	maxPackageEntries      = 8
	// maxPackageCentralDirBytes bounds the declared central-directory size
	// before the zip reader parses it. Eight closed-name entries need a tiny
	// directory; the cap refuses an amplified or lying directory cheaply (H5).
	maxPackageCentralDirBytes = 64 << 10

	// maxModuleBytes bounds one uncompressed guest module. Go WASI guests
	// are multi-megabyte; the runtime loader reads the same owner.
	maxModuleBytes = 16 << 20

	// PackageManifestName and PackageModuleName are the closed entry names
	// the archive format owns. The producer writes them through WritePackage
	// and the manifest's Module field reads the same constant, so the format
	// fact has one owner (A6).
	PackageManifestName = "manifest.json"
	PackageModuleName   = "module" + PackageModuleSuffix
	packageLicenseName  = "LICENSE"
	packageReadmeName   = "README.md"

	// PackageArchiveSuffix and PackageModuleSuffix are the one filename
	// suffix facts of the plugin format: every boundary filter, pattern and
	// id-from-stem derivation composes from them, so a format change cannot
	// drift past a re-spelled literal (R2-C16). The package suite pins the
	// quoted literals to these declarations and the patterns to the
	// composition.
	PackageArchiveSuffix = ".mvplugin"
	PackageModuleSuffix  = ".wasm"
)

// PackageArchiveName is the one archive filename for a plugin id: the
// package-format fact every load, pin, verify, install and producer path
// reads (A1/A6).
func PackageArchiveName(id string) string { return id + PackageArchiveSuffix }

// archiveID derives the plugin id from an archive filename, the one
// id-from-stem fact the scan's duplicate-id computation and boot recovery
// share (R2-C16).
func archiveID(name string) string { return strings.TrimSuffix(name, PackageArchiveSuffix) }

// CheckArchiveName enforces the archive-name-matches-id rule beside the
// package reader, so every boundary that accepts a named archive shares one
// refusal (A1).
func CheckArchiveName(name string, manifest *PluginManifest) (err error) {
	defer func() {
		if err != nil {
			err = NewRefusal(err)
		}
	}()
	if name != PackageArchiveName(manifest.ID) {
		return fmt.Errorf("archive name %q does not match manifest id %q", name, manifest.ID)
	}
	return nil
}

// Package is the validated in-memory form of one .mvplugin archive. The
// manifest and module slices belong to the returned value; the archive bytes
// are never retained.
type Package struct {
	Manifest      *PluginManifest
	ManifestBytes []byte
	Module        []byte
	ArchiveSHA256 string
	Entries       []string
}

// ReadPackage validates one bounded .mvplugin archive and returns its manifest
// and module bytes. It never extracts files to disk. The entry-name set is
// closed, traversal/symlink/duplicate entries are refused, every entry is
// size-capped before and during the read, and the module digest is verified
// against the manifest before the package is returned.
func ReadPackage(raw []byte) (pkg *Package, err error) {
	defer func() {
		if err != nil {
			err = NewRefusal(err)
		}
	}()
	if len(raw) == 0 {
		return nil, fmt.Errorf("plugin package: empty archive")
	}
	if len(raw) > MaxPackageArchiveBytes {
		return nil, fmt.Errorf("plugin package: archive exceeds the %d byte cap", MaxPackageArchiveBytes)
	}
	if err := checkPackageDirectory(raw); err != nil {
		return nil, err
	}
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("plugin package: invalid zip: %w", err)
	}
	if len(reader.File) > maxPackageEntries {
		return nil, fmt.Errorf("plugin package: more than %d entries", maxPackageEntries)
	}
	files := make(map[string]*zip.File, maxPackageEntries)
	entries := make([]string, 0, maxPackageEntries)
	for _, file := range reader.File {
		if err := validatePackageEntry(file.Name); err != nil {
			return nil, err
		}
		if !file.Mode().IsRegular() {
			return nil, fmt.Errorf("plugin package entry %q: not a regular file", packageEntryLabel(file.Name))
		}
		if _, exists := files[file.Name]; exists {
			return nil, fmt.Errorf("plugin package entry %q: duplicate", packageEntryLabel(file.Name))
		}
		files[file.Name] = file
		entries = append(entries, file.Name)
	}

	manifestFile, ok := files[PackageManifestName]
	if !ok {
		return nil, fmt.Errorf("plugin package: missing %s", PackageManifestName)
	}
	moduleFile, ok := files[PackageModuleName]
	if !ok {
		return nil, fmt.Errorf("plugin package: missing %s", PackageModuleName)
	}

	manifestBytes, err := readPackageEntry(manifestFile, MaxManifestBytes, "manifest")
	if err != nil {
		return nil, err
	}
	manifest, err := decodePluginManifest(manifestBytes)
	if err != nil {
		return nil, fmt.Errorf("plugin package manifest: %w", err)
	}
	if manifest.Module != PackageModuleName {
		return nil, fmt.Errorf("plugin package: manifest names module %q, want %q",
			packageEntryLabel(manifest.Module), PackageModuleName)
	}

	module, err := readPackageEntry(moduleFile, maxModuleBytes, "module")
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(module)
	digest := hex.EncodeToString(sum[:])
	if digest != manifest.ModuleSHA256 {
		return nil, fmt.Errorf("plugin package: module digest mismatch")
	}

	archiveSum := sha256.Sum256(raw)
	return &Package{
		Manifest:      manifest,
		ManifestBytes: manifestBytes,
		Module:        module,
		ArchiveSHA256: hex.EncodeToString(archiveSum[:]),
		Entries:       entries,
	}, nil
}

// WritePackage is the producer owner beside ReadPackage: it packages exactly
// the manifest and module entries under the closed entry names, with the
// deterministic-zip rules (fixed entry order, the ZIP epoch timestamp and
// fixed modes) that make two runs over identical inputs byte-identical, which
// the reproducibility gate compares. ReadPackage revalidates every shape rule
// on the produced bytes (A6).
func WritePackage(manifestBytes, module []byte) ([]byte, error) {
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{PackageManifestName, manifestBytes},
		{PackageModuleName, module},
	} {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		header.SetModTime(time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC))
		header.SetMode(0o644)
		part, err := writer.CreateHeader(header)
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(entry.data); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// checkPackageDirectory refuses an archive whose end-of-central-directory
// record declares more entries or a larger central directory than the format
// allows, BEFORE zip.NewReader parses the whole directory into per-entry
// structures. A 32MiB archive can declare tens of thousands of entries;
// parsing them all only to refuse at the entry cap is transient-memory
// amplification on operator-authenticated upload and boot (H5). The ZIP64
// entry-count and directory-size sentinels exceed their caps, and the
// directory-offset sentinel is refused explicitly: Go's zip reader follows
// ZIP64 when ANY of the three fields is a sentinel, so an offset sentinel
// with small declared counts would otherwise slip past the count gates and
// parse the amplified real directory (R2-C5). The producer never writes
// ZIP64. A missing or truncated record falls through to the zip reader,
// which refuses it as an invalid archive (the boot-recovery path depends on
// that refusal).
func checkPackageDirectory(raw []byte) error {
	const eocdLen = 22
	// The record sits in the last 22 bytes plus up to 65535 comment bytes.
	start := len(raw) - eocdLen - 65535
	if start < 0 {
		start = 0
	}
	tail := raw[start:]
	idx := bytes.LastIndex(tail, []byte{0x50, 0x4b, 0x05, 0x06})
	if idx < 0 || idx+eocdLen > len(tail) {
		return nil
	}
	eocd := tail[idx : idx+eocdLen]
	diskEntries := uint64(binary.LittleEndian.Uint16(eocd[8:10]))
	totalEntries := uint64(binary.LittleEndian.Uint16(eocd[10:12]))
	dirSize := uint64(binary.LittleEndian.Uint32(eocd[12:16]))
	dirOffset := uint64(binary.LittleEndian.Uint32(eocd[16:20]))
	if diskEntries > maxPackageEntries || totalEntries > maxPackageEntries {
		return fmt.Errorf("plugin package: more than %d entries", maxPackageEntries)
	}
	if dirSize > maxPackageCentralDirBytes {
		return fmt.Errorf("plugin package: central directory exceeds the %d byte cap", maxPackageCentralDirBytes)
	}
	if dirOffset == 0xFFFFFFFF {
		return fmt.Errorf("plugin package: ZIP64 central directory offset is not supported")
	}
	return nil
}

func validatePackageEntry(name string) error {
	switch {
	case strings.HasPrefix(name, "/"):
		return fmt.Errorf("plugin package entry %q: absolute path", packageEntryLabel(name))
	case strings.Contains(name, "\\"):
		return fmt.Errorf("plugin package entry %q: backslash", packageEntryLabel(name))
	case strings.HasSuffix(name, "/"):
		return fmt.Errorf("plugin package entry %q: directory", packageEntryLabel(name))
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return fmt.Errorf("plugin package entry %q: path traversal", packageEntryLabel(name))
		}
	}
	switch name {
	case PackageManifestName, PackageModuleName, packageLicenseName, packageReadmeName:
		return nil
	default:
		return fmt.Errorf("plugin package entry %q: unknown name", packageEntryLabel(name))
	}
}

// readPackageEntry caps the declared uncompressed size before opening and
// the actual read with a LimitReader, so a lying central directory cannot
// make the reader allocate past the cap.
func readPackageEntry(file *zip.File, limit int, label string) ([]byte, error) {
	if file.UncompressedSize64 > uint64(limit) {
		return nil, fmt.Errorf("plugin package %s: uncompressed size exceeds the %d byte cap", label, limit)
	}
	reader, err := file.Open()
	if err != nil {
		return nil, fmt.Errorf("plugin package %s: open: %w", label, err)
	}
	defer reader.Close()
	raw, err := io.ReadAll(io.LimitReader(reader, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("plugin package %s: read: %w", label, err)
	}
	if len(raw) > limit {
		return nil, fmt.Errorf("plugin package %s: exceeds the %d byte cap", label, limit)
	}
	return raw, nil
}

func packageEntryLabel(name string) string {
	const maxLabelBytes = 64
	if len(name) <= maxLabelBytes {
		return name
	}
	return name[:maxLabelBytes] + "..."
}
