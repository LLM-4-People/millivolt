package plugins

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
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

	// maxModuleBytes bounds one uncompressed guest module. Go WASI guests
	// are multi-megabyte; the runtime loader reads the same owner.
	maxModuleBytes = 16 << 20

	// PackageManifestName and PackageModuleName are the closed entry names
	// the archive format owns. The producer writes them through WritePackage
	// and the manifest's Module field reads the same constant, so the format
	// fact has one owner (A6).
	PackageManifestName = "manifest.json"
	PackageModuleName   = "module.wasm"
	packageLicenseName  = "LICENSE"
	packageReadmeName   = "README.md"
)

// PackageArchiveName is the one archive filename for a plugin id: the
// package-format fact every load, pin, verify, install and producer path
// reads (A1/A6).
func PackageArchiveName(id string) string { return id + ".mvplugin" }

// CheckArchiveName enforces the archive-name-matches-id rule beside the
// package reader, so every boundary that accepts a named archive shares one
// refusal (A1).
func CheckArchiveName(name string, manifest *PluginManifest) error {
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
func ReadPackage(raw []byte) (*Package, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("plugin package: empty archive")
	}
	if len(raw) > MaxPackageArchiveBytes {
		return nil, fmt.Errorf("plugin package: archive exceeds the %d byte cap", MaxPackageArchiveBytes)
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
		if len(entries) == maxPackageEntries {
			return nil, fmt.Errorf("plugin package: more than %d entries", maxPackageEntries)
		}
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
