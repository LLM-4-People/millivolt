package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/atomicfile"
	"github.com/LLM-4-People/millivolt/internal/backup"
	backupparams "github.com/LLM-4-People/millivolt/internal/backup/params"
	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging"
	"github.com/LLM-4-People/millivolt/internal/mcp"
	"github.com/LLM-4-People/millivolt/internal/plugins"
	"github.com/LLM-4-People/millivolt/internal/proxy"
	"github.com/LLM-4-People/millivolt/internal/storage"
)

func registerBackupRoutes(mux *http.ServeMux) {
	mux.HandleFunc(string(mcp.RouteBackup), handleBackup)
	mux.HandleFunc(string(mcp.RouteRestore), handleRestore)
}

const (
	// restoreUploadBuffer bounds the streaming upload copy, so the request body
	// never becomes one heap-sized slice.
	restoreUploadBuffer = 32 << 10
)

func handleBackup(w http.ResponseWriter, r *http.Request) {
	// The audit owner sits above every gate: each terminal outcome writes one
	// line, including a refusal that never reached the member selection.
	members := "unparsed"
	fail := func(why string) {
		auditLog("backup", "outcome", "failed", "members", members, "error", why)
	}
	if refusal := rejectUnless(w, r, http.MethodGet); refusal != "" {
		fail(refusal)
		return
	}
	q, err := adminjson.StrictQuery(r)
	if err != nil {
		fail("invalid query")
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, "invalid query")
		return
	}
	if err := adminjson.DuplicateQueryKey(q, backupparams.BackupQueryKeys()...); err != nil {
		fail(err.Error())
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	// A mutating route rejects unknown keys outright: an ignored key would
	// silently select the default, broader action (?CONFIG=1 would broaden
	// the archive the same way). The gate order is parse error, duplicates,
	// unknown keys, then the value grammar.
	if err := adminjson.UnknownQueryKey(q, backupparams.BackupQueryKeys()...); err != nil {
		fail(err.Error())
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	wantConfig, wantDB, err := parseBackupParts(q)
	if err != nil {
		fail(err.Error())
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	members = describeMembers(wantConfig, wantDB)
	arch, cleanup, err := buildBackup(r.Context(), wantConfig, wantDB)
	if err != nil {
		fail(err.Error())
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	// The database member is a private packed snapshot file. Remove it after
	// encoding, on every path: an encode error, an open/stream failure, or a
	// client disconnect. The encoded archive is independent of the source.
	defer cleanup()
	// A database member is staged for the self-check: capacity must follow
	// the database volume, not a generic /tmp sized independently of
	// backup_max_bytes. The artifact itself streams into that same staging
	// directory (the process temp directory for a config-only archive), so
	// the download never retains a second full archive copy in memory.
	stageDir, ok := stageDirOr400(w, wantDB)
	if !ok {
		fail("staging directory unavailable")
		return
	}
	path, size, err := backup.EncodeFile(stageDir, arch, backupCap())
	if err != nil {
		if errors.Is(err, backup.ErrTooLarge) {
			fail("backup exceeds backup_max_bytes")
			adminjson.WriteErrorJSON(w, http.StatusRequestEntityTooLarge, "backup exceeds backup_max_bytes")
			return
		}
		logging.Printf("", "backup: encode failed: %v", err)
		fail("encode: " + err.Error())
		adminjson.WriteErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	// EncodeFile removed every failure path; the caller owns this file and
	// removes it after the response, including a client disconnect or a
	// write failure.
	defer os.Remove(path)
	f, err := os.Open(path)
	if err != nil {
		logging.Printf("", "backup: open encoded archive: %v", err)
		fail("open archive: " + err.Error())
		adminjson.WriteErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	// The one artifact-header owner composes the name (millivolt-backup-<
	// UTC stamp>.mvb), disposition, content type and no-store.
	proxy.WriteArtifactHeaders(w, "backup", "mvb", "application/octet-stream", time.Now(), "")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	// Success is recorded before the body streams: a client that disconnects
	// mid-download still leaves the fact that the archive was built and how
	// large it was.
	auditLog("backup", "outcome", "ok", "members", members, "bytes", size)
	if _, err := io.Copy(w, f); err != nil {
		logging.Printf("", "backup: download failed: %v", err)
	}
}

func handleRestore(w http.ResponseWriter, r *http.Request) {
	// One audit owner for the whole transaction, above every gate: each
	// terminal outcome names the members, modes and inspect flag that were
	// actually requested, so a lost response is diagnosable and a retry can be
	// compared. Fields stay "unparsed" until their grammar accepts a value, so
	// even the earliest refusal leaves a line.
	members, configMode, dbMode := "unparsed", "unparsed", "unparsed"
	inspect := false
	audit := func(outcome string, extra ...any) {
		fields := []any{"outcome", outcome, "members", members,
			"config_mode", configMode, "database_mode", dbMode, "inspect", inspect}
		auditLog("restore", append(fields, extra...)...)
	}
	fail := func(err error) {
		audit("failed", "error", err.Error())
	}
	if refusal := rejectUnless(w, r, http.MethodPost); refusal != "" {
		fail(errors.New(refusal))
		return
	}
	q, err := adminjson.StrictQuery(r)
	if err != nil {
		fail(errors.New("invalid query"))
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, "invalid query")
		return
	}
	if err := adminjson.DuplicateQueryKey(q, backupparams.RestoreQueryKeys()...); err != nil {
		fail(err)
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	// A mutating route rejects unknown keys outright: an ignored key would
	// silently select the default, broader action (?INSPECT=1 would run the
	// real restore where ?inspect=1 previews; ?CONFIG_MODE=merge would
	// silently become the replace default). The gate order is parse error,
	// duplicates, unknown keys, then the value grammar.
	if err := adminjson.UnknownQueryKey(q, backupparams.RestoreQueryKeys()...); err != nil {
		fail(err)
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	inspect, err = queryFlag(q, backupparams.ParamInspect)
	if err != nil {
		fail(err)
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, "inspect: "+err.Error())
		return
	}
	wantConfig, wantDB, err := parseBackupParts(q)
	if err != nil {
		fail(err)
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	members = describeMembers(wantConfig, wantDB)
	mode, err := parseRestoreMode(q, backupparams.ParamConfigMode)
	if err != nil {
		fail(err)
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	configMode = mode
	mode, err = parseRestoreMode(q, backupparams.ParamDatabaseMode)
	if err != nil {
		fail(err)
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	dbMode = mode
	cap := backupCap()
	// The upload is streamed into one private file, never read whole into heap.
	// A database archive stages that file on the live database's volume so the
	// compressed upload follows the same capacity contract as the decoded
	// member; a config-only restore without a live store may use the process
	// temp directory. The decoder owns the decoded database's staging
	// directory and removes it on every error.
	uploadDir := os.TempDir()
	decodeDir := ""
	storeAvailable := false
	if dir, err := dbStageDir(); err == nil {
		uploadDir, decodeDir, storeAvailable = dir, dir, true
	}
	// A database member can only be decoded and validated when the live store
	// owns a staging volume. A config-only apply or a store-less preview skips
	// that member: its framing and outer hash are still checked, but it is not
	// staged or semantically validated. A restore that actually requests the
	// database still fails closed below when no volume exists.
	decodeDatabase := storeAvailable && (wantDB || inspect)
	if wantDB && !inspect && !storeAvailable {
		audit("failed", "error", storage.ErrStorageDisabled.Error())
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, storage.ErrStorageDisabled.Error())
		return
	}
	// One restore owns the whole transaction, including the upload staging and
	// the decode: concurrent restores would otherwise each materialize a full
	// member on the database volume at once and then queue for the same
	// admission slot. A shared staging budget would bound the bytes more
	// tightly, but it needs its own accounting and queue; widening the existing
	// reload transaction over the decode reuses the one ownership mechanism
	// that already serializes every apply phase. Inspect is serialized too
	// because it stages and integrity-checks the same members.
	unlock := lockRestoreTransaction()
	defer unlock()
	body := http.MaxBytesReader(w, r.Body, cap)
	defer body.Close()
	uploadFile, err := stageRestoreUpload(uploadDir, body, cap)
	if err != nil {
		// The endpoint's existing upload contract answers 413 for an over-cap
		// body and for a client that disappears mid-upload; local staging
		// failures stay server errors instead of being misreported as a cap.
		var readErr *restoreUploadReadError
		if isUploadTimeout(err) {
			// A deadline expiry used to answer the archive-cap 413, so a slow
			// but perfectly valid restore read as "your backup is too big".
			audit("failed", "error", "upload timed out")
			adminjson.WriteErrorJSON(w, http.StatusRequestTimeout, "upload timed out; resend the archive")
			return
		}
		if errors.Is(err, backup.ErrTooLarge) || errors.As(err, &readErr) {
			audit("failed", "error", "backup exceeds backup_max_bytes")
			adminjson.WriteErrorJSON(w, http.StatusRequestEntityTooLarge, "backup exceeds backup_max_bytes")
			return
		}
		logging.Printf("", "restore: stage upload: %v", err)
		audit("failed", "error", "stage upload: "+err.Error())
		adminjson.WriteErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	uploadPath := uploadFile.Name()
	defer func() {
		if err := uploadFile.Close(); err != nil {
			logging.Printf("", "restore: close staged upload %s: %v", uploadPath, err)
		}
		if err := os.Remove(uploadPath); err != nil && !os.IsNotExist(err) {
			logging.Printf("", "restore: remove staged upload %s: %v", uploadPath, err)
		}
	}()
	// Decode the staged descriptor, never its path: the bytes validated are
	// then exactly the bytes this handler wrote. The decode is held to the same
	// backup_max_bytes ceiling as the upload: a compressed body well under the
	// cap can expand far past it, and the pending snapshot must not be
	// published larger than the operator configured.
	arch, err := backup.DecodeFileReader(decodeDir, uploadFile, decodeDatabase, cap)
	if err != nil {
		// Without a live store there is no volume for a decoded database
		// member; keep the endpoint's existing storage-disabled answer while a
		// config-only archive above still decodes and applies.
		if errors.Is(err, backup.ErrSnapshotStaging) {
			audit("failed", "error", storage.ErrStorageDisabled.Error())
			adminjson.WriteErrorJSON(w, http.StatusBadRequest, storage.ErrStorageDisabled.Error())
			return
		}
		if errors.Is(err, backup.ErrPayloadTooLarge) {
			audit("failed", "error", "backup payload exceeds backup_max_bytes")
			adminjson.WriteErrorJSON(w, http.StatusRequestEntityTooLarge, "backup payload exceeds backup_max_bytes")
			return
		}
		audit("failed", "error", "decode: "+err.Error())
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	// The decoded database member is one private staging directory. Remove it
	// after inspect or apply on every path, including a validation failure, an
	// apply failure, or a client disconnect while the response is written.
	if arch.DatabasePath != "" {
		defer func() {
			dir := filepath.Dir(arch.DatabasePath)
			if err := os.RemoveAll(dir); err != nil {
				logging.Printf("", "restore: remove decoded database staging %s: %v", dir, err)
			}
		}()
	}
	// A file-backed database member is integrity-checked in place, so the
	// legacy staging-directory argument is empty.
	if err := backup.ValidateSelected("", arch, decodeDatabase); err != nil {
		audit("failed", "error", "validate: "+err.Error())
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	if inspect {
		writeRestoreInspect(w, r, arch)
		return
	}
	if wantConfig && len(arch.Config) == 0 {
		audit("failed", "error", "archive has no config member")
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, "archive has no config member")
		return
	}
	if wantDB && len(arch.Database) == 0 && arch.DatabasePath == "" {
		audit("failed", "error", "archive has no database member")
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, "archive has no database member")
		return
	}
	// Apply as one ordered transaction. The database phase runs before the
	// config phase, so a failed stage or merge never leaves a config written
	// against a database that was not applied. A replace stage only publishes
	// PendingSnapshotPath and is fully reversible; a live merge rewrites rows
	// in place and has no rollback. A config write/reload failure therefore
	// rolls the config back but leaves a completed merge applied. That is the
	// remaining merge limitation, not an atomicity guarantee.
	restart := []string{}
	var configPlan *restoreConfigPlan
	var dbGuard *restorePendingGuard
	dbRestart := false
	// reloadMu is already held from before the upload. A database-only replace
	// publishes the same PendingSnapshotPath admission slot a combined restore
	// stages, so without the lock a failed combined restore could roll back
	// (delete) a later publication. The same lock keeps config reads, writes,
	// reloads and rollbacks serialized with SIGHUP, Settings saves, and
	// /admin/reload, and makes each guard rollback own only its own slot.
	if wantConfig {
		plan, err := prepareRestoreConfig(arch.Config, configMode)
		if err != nil {
			audit("failed", "error", "config: "+err.Error())
			adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		configPlan = plan
	}
	if wantDB {
		dbPath := ""
		var store *storage.Store
		if configPlan != nil {
			// Stage at the path the next boot will open after the prepared
			// config and CLI overrides take effect.
			dbPath = configPlan.dbPath
		} else {
			// No config member: the next boot opens the persisted document's
			// db_path, not the live snapshot's running boot value (M1).
			next, err := nextBootDBPath()
			if err != nil {
				audit("failed", "error", "database: "+err.Error())
				adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
				return
			}
			dbPath = next
		}
		if dbMode == backupparams.ModeMerge {
			liveMu.Lock()
			store = liveStore
			liveMu.Unlock()
			// A combined merge writes into the running store, but the restored
			// config would make the next boot open a different file and strand
			// those rows. Reject it before a config byte or row changes.
			if err := validateRestoreMergePath(configPlan, store); err != nil {
				audit("failed", "error", "merge path: "+err.Error())
				adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		needRestart, guard, err := applyRestoreDatabase(r.Context(), dbPath, arch.DatabasePath, dbMode, store)
		if err != nil {
			audit("failed", "error", "database: "+err.Error())
			adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		dbRestart, dbGuard = needRestart, guard
	}
	if configPlan != nil {
		skipped, err := applyRestoreConfig(configPlan)
		if err != nil {
			if dbGuard != nil {
				if rbErr := dbGuard.rollback(); rbErr != nil {
					err = fmt.Errorf("%w; %v", err, rbErr)
				}
			}
			audit("failed", "error", "config apply: "+err.Error())
			adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		restart = appendRestartRequired(restart, skipped...)
	}
	if dbGuard != nil {
		dbGuard.discard()
	}
	if dbRestart {
		restart = appendRestartRequired(restart, "db_path")
	}
	// ok is the operator action plane's shared success marker (the dashboard
	// trusts the HTTP status; the restore tests pin it,
	// tests/_go/cmd/proxy/backup_restore_stage.go).
	restartText := strings.Join(restart, ",")
	if restartText == "" {
		restartText = "none"
	}
	audit("ok", "restart_required", restartText)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "restart_required": restart})
}

// appendRestartRequired merges restart-required keys without duplicates. A
// restore's config reload already reports db_path when it changed, while the
// database phase appends its own db_path; the operator must see each restart
// requirement exactly once.
func appendRestartRequired(list []string, keys ...string) []string {
	seen := make(map[string]struct{}, len(list)+len(keys))
	for _, key := range list {
		seen[key] = struct{}{}
	}
	for _, key := range keys {
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		list = append(list, key)
	}
	return list
}

func parseBackupParts(q url.Values) (wantConfig, wantDB bool, err error) {
	_, hasC := q[backupparams.ParamConfig]
	_, hasD := q[backupparams.ParamDatabase]
	if !hasC && !hasD {
		return backupparams.DefaultConfig, backupparams.DefaultDatabase, nil
	}
	if hasC {
		wantConfig, err = queryBool(q.Get(backupparams.ParamConfig))
		if err != nil {
			return false, false, fmt.Errorf("config: %w", err)
		}
	}
	if hasD {
		wantDB, err = queryBool(q.Get(backupparams.ParamDatabase))
		if err != nil {
			return false, false, fmt.Errorf("database: %w", err)
		}
	}
	if !wantConfig && !wantDB {
		return false, false, fmt.Errorf("select config, database, or both")
	}
	return wantConfig, wantDB, nil
}

func queryBool(v string) (bool, error) {
	value, err := backupparams.ParseBoolParam(v)
	if err != nil {
		return false, err
	}
	return value, nil
}

func queryFlag(q url.Values, key string) (bool, error) {
	if _, ok := q[key]; !ok {
		return false, nil
	}
	return queryBool(q.Get(key))
}

func parseRestoreMode(q url.Values, key string) (string, error) {
	if _, present := q[key]; !present {
		return backupparams.DefaultRestoreMode, nil
	}
	// An explicit empty value is not the absent default: it names no mode, so
	// accepting it would silently select the broader replace action. The
	// grammar owner reports that as the same "want merge or replace" error.
	mode, err := backupparams.ParseRestoreMode(q.Get(key))
	if err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	return mode, nil
}

func backupCap() int64 {
	liveMu.Lock()
	defer liveMu.Unlock()
	if liveCfg == nil {
		return int64(config.Default().BackupMaxBytes)
	}
	return int64(liveCfg.BackupMaxBytes)
}

// dbStageDir is where transient SQLite snapshot files are staged for operator
// backup and restore: the live database's own volume, contractually sized to
// hold the database and a packed copy of it. A generic /tmp is a small tmpfs
// in hardened deployments and must not cap the backup contract. The live
// database belongs to the store, not the reloadable config: db_path is
// startup-bound, so after a reload changes it the running store keeps its
// boot path, and the staging volume follows the store's own file. No store
// means no live database to size the contract against, so staging answers
// ErrStorageDisabled.
func dbStageDir() (string, error) {
	liveMu.Lock()
	defer liveMu.Unlock()
	if liveStore == nil {
		return "", storage.ErrStorageDisabled
	}
	return filepath.Dir(liveStore.DBPath()), nil
}

// stageDirOr400 stages a database member for the self-check when one is
// requested, answering a staging failure with the endpoint's 400 JSON error.
// ok is false when the response is complete.
func stageDirOr400(w http.ResponseWriter, stage bool) (string, bool) {
	if !stage {
		return "", true
	}
	dir, err := dbStageDir()
	if err != nil {
		adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
		return "", false
	}
	return dir, true
}

// restoreUploadReadError marks a failure while reading the request body, so
// the handler keeps the endpoint's existing 413 contract for a client that
// disconnects mid-upload while local staging write failures stay 500.
type restoreUploadReadError struct{ err error }

func (e *restoreUploadReadError) Error() string { return e.err.Error() }
func (e *restoreUploadReadError) Unwrap() error { return e.err }

// isUploadTimeout reports whether a staging failure was the delivery deadline
// rather than a size or transport refusal. net/http surfaces an expired read
// deadline as os.ErrDeadlineExceeded wrapped in the connection's net.OpError;
// a transport timeout of any other origin is the same class for this answer.
func isUploadTimeout(err error) bool {
	var readErr *restoreUploadReadError
	if errors.As(err, &readErr) {
		err = readErr.err
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// stageRestoreUpload copies the bounded request body into one private file and
// returns it open and rewound, with its path owned by the caller for removal.
// The handler decodes that same descriptor rather than re-opening the path: a
// second writer with access to the staging directory could otherwise rename a
// different archive into place between the write and the decode, and every
// admission check would then run on the substitute. On error this owner
// removes its staging file and returns no handle.
func stageRestoreUpload(dir string, body io.Reader, limit int64) (*os.File, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("backup size limit is invalid")
	}
	f, err := os.CreateTemp(dir, backup.RestoreUploadStagingPattern)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return nil, err
	}
	if err := copyRestoreUpload(f, body, limit); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	committed = true
	return f, nil
}

// copyRestoreUpload streams the body in bounded chunks and refuses the chunk
// that would cross the archive ceiling. The destination is the staged file,
// not an arbitrary writer, so this upload path cannot become a response write.
// http.MaxBytesReader owns the same cap at the transport; this count keeps a
// non-HTTP reader equally bounded.
func copyRestoreUpload(dst *os.File, src io.Reader, limit int64) error {
	buf := make([]byte, restoreUploadBuffer)
	var n int64
	for {
		nr, readErr := src.Read(buf)
		if nr > 0 {
			if n+int64(nr) > limit {
				return backup.ErrTooLarge
			}
			if err := writeRestoreChunk(dst, buf[:nr]); err != nil {
				return err
			}
			n += int64(nr)
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(readErr, &maxErr) {
				return backup.ErrTooLarge
			}
			return &restoreUploadReadError{err: readErr}
		}
	}
}

func writeRestoreChunk(dst *os.File, b []byte) error {
	n, err := dst.Write(b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}

// buildBackup assembles the requested members. A database member is staged as
// a private packed snapshot file (store.SnapshotFile) and returned by path, so
// backup.EncodeFile streams it in bounded chunks instead of the handler
// retaining a whole-database copy. The returned cleanup removes that snapshot
// directory and must run after encoding on every handler path; config-only
// returns a no-op. On error the snapshot owner has already cleaned up.
func buildBackup(ctx context.Context, wantConfig, wantDB bool) (backup.Archive, func(), error) {
	cleanup := func() {}
	var a backup.Archive
	if wantConfig {
		liveMu.Lock()
		path := liveConfigPath
		liveMu.Unlock()
		if path == "" {
			return backup.Archive{}, cleanup, fmt.Errorf("no config file; start with -config to back up settings")
		}
		cfg, _, err := config.LoadFileStrict(path)
		if err != nil {
			return backup.Archive{}, cleanup, err
		}
		var buf bytes.Buffer
		if err := config.WriteYAML(&buf, cfg); err != nil {
			return backup.Archive{}, cleanup, err
		}
		a.Config = buf.Bytes()
	}
	if wantDB {
		liveMu.Lock()
		store := liveStore
		liveMu.Unlock()
		if store == nil {
			return backup.Archive{}, cleanup, storage.ErrStorageDisabled
		}
		path, remove, err := store.SnapshotFile(ctx)
		if err != nil {
			return backup.Archive{}, cleanup, err
		}
		cleanup = remove
		a.DatabasePath = path
	}
	return a, cleanup, nil
}

// restoreConfigPlan is the prepared, not-yet-applied config member of a
// restore. Preparation is read-only: it loads and validates the incoming
// config, applies merge/CLI overrides, validates the effective config,
// preflights the restored plugin documents with the boot order (M10), and
// computes the db_path the next boot will open. previousBytes/previousLive are
// the exact pre-restore state a failed write or reload must put back.
type restoreConfigPlan struct {
	path           string
	next           *config.Config
	dbPath         string
	previousLive   *config.Config
	previousBytes  []byte
	previousMode   os.FileMode
	previousExists bool
}

// prepareRestoreConfig owns the read-only config phase. It never writes or
// reloads; the caller stages the database against dbPath, then calls
// applyRestoreConfig. The caller must hold reloadMu so the file it read cannot
// change between preparation and application.
func prepareRestoreConfig(raw []byte, mode string) (*restoreConfigPlan, error) {
	incoming, skipped, err := config.LoadBytes(raw)
	if err != nil {
		return nil, err
	}
	if len(skipped) > 0 {
		return nil, fmt.Errorf("config backup dropped keys: %s", strings.Join(skipped, ", "))
	}
	if err := incoming.Validate(); err != nil {
		return nil, err
	}
	liveMu.Lock()
	path := liveConfigPath
	previousLive := liveCfg
	overrides := map[string]struct{}{}
	if liveListenOverride != "" {
		overrides["listen"] = struct{}{}
	}
	if liveDBOverride != "" {
		overrides["db_path"] = struct{}{}
	}
	liveMu.Unlock()
	if path == "" {
		return nil, fmt.Errorf("no config file; start with -config to restore settings")
	}
	// Capture the file before loading it: a merge needs the parsed current
	// config, while a failed write/reload must restore the exact bytes, not a
	// re-rendered document that would lose the operator's formatting.
	previousBytes, previousMode, previousExists, err := readRestoreConfigFile(path)
	if err != nil {
		return nil, err
	}
	cur, _, err := config.LoadFileStrict(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		cur = config.Default()
	}
	keep := map[string]any{}
	if len(overrides) > 0 {
		cm := cur.Map()
		for k := range overrides {
			keep[k] = cm[k]
		}
	}
	next := incoming.Clone()
	if mode == backupparams.ModeMerge {
		if err := config.OverlayNonDefault(cur, incoming); err != nil {
			return nil, err
		}
		next = cur
	}
	if len(keep) > 0 {
		if err := next.Apply(keep); err != nil {
			return nil, err
		}
	}
	if err := next.Validate(); err != nil {
		return nil, err
	}
	// reloadConfig applies the CLI overrides to the loaded file. Compute the
	// same effective snapshot here so a config+database replace stages at the
	// path the next boot will actually open.
	effective := next.Clone()
	applyCLIOverrides(effective)
	// Preflight the restored plugin state with the same document order boot
	// runs after CLI overrides (credentials -> trust -> rule packs -> locks),
	// then the shared read-only static plugin-set policy. This is the
	// ValidatePendingSnapshot principle: check the pending state before writing.
	// It stays outside config.Validate, which owns path shape, not document
	// reads. A disabled platform opens no document or archive; a missing lock is
	// empty committed state. The verifier neither claims the live plugin
	// directory nor adopts, sweeps, recovers, saves locks or executes guests.
	// Independent of db_path: the database member has its own preflight.
	documents, err := loadPluginDocuments(effective)
	if err != nil {
		return nil, fmt.Errorf("plugin state preflight: %w", err)
	}
	pluginCfg := documents.cfg
	if pluginCfg.PluginsEnabled {
		if err := plugins.CheckStaticPluginSet(context.Background(), pluginCfg.PluginDir, plugins.StaticPolicy{
			Trust:        documents.trust,
			Locks:        documents.locks,
			BootRecovery: pluginCfg.PluginBootRecovery,
			LockPath:     pluginCfg.PluginLockFile,
		}); err != nil {
			return nil, fmt.Errorf("plugin state preflight: %w", err)
		}
	}
	return &restoreConfigPlan{
		path:           path,
		next:           next,
		dbPath:         effective.DBPath,
		previousLive:   previousLive,
		previousBytes:  previousBytes,
		previousMode:   previousMode,
		previousExists: previousExists,
	}, nil
}

// readRestoreConfigFile captures the live config file for rollback. A missing
// file is not an error for this capture: the caller's strict load substitutes
// defaults on fs.ErrNotExist and the restore may create it. Any other read
// failure aborts before the restore writes anything.
func readRestoreConfigFile(path string) (raw []byte, mode os.FileMode, exists bool, err error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, false, nil
		}
		return nil, 0, false, err
	}
	raw, err = config.ReadDocument(path)
	if err != nil {
		return nil, 0, false, err
	}
	return raw, info.Mode().Perm(), true, nil
}

// applyRestoreConfig writes the prepared config and reloads it. The caller must
// hold reloadMu. On either failure it puts the previous file bytes and the
// previous live config snapshot back; the caller then rolls back the database
// admission slot.
func applyRestoreConfig(plan *restoreConfigPlan) ([]string, error) {
	if err := writeRestoreConfig(plan.path, plan.next); err != nil {
		return nil, rollbackRestoreConfig(plan, err)
	}
	skipped, err := reloadRestoreConfig()
	if err != nil {
		return nil, rollbackRestoreConfig(plan, err)
	}
	return skipped, nil
}

// restoreConfigWriteHook and restoreConfigReloadHook are test seams (production
// nil). The reload hook runs with reloadMu held and must not call reloadConfig.
var (
	restoreConfigWriteHook  func(string, *config.Config) error
	restoreConfigReloadHook func() ([]string, error)
)

// writeRestoreConfig uses the existing atomic config writer; the hook only
// injects the write failure a test cannot produce after database staging.
func writeRestoreConfig(path string, cfg *config.Config) error {
	if restoreConfigWriteHook != nil {
		return restoreConfigWriteHook(path, cfg)
	}
	return config.WriteFile(path, cfg)
}

// reloadRestoreConfig is reloadConfigLocked with a test seam for a post-staging
// reload failure. The caller holds reloadMu.
func reloadRestoreConfig() ([]string, error) {
	if restoreConfigReloadHook != nil {
		return restoreConfigReloadHook()
	}
	return reloadConfigLocked()
}

// rollbackRestoreConfig restores the live snapshot and the exact previous file
// bytes. It always attempts the file restore even when the reload failed after
// a successful write.
func rollbackRestoreConfig(plan *restoreConfigPlan, cause error) error {
	liveMu.Lock()
	liveCfg = plan.previousLive
	liveMu.Unlock()
	if err := restoreConfigFile(plan.path, plan.previousBytes, plan.previousMode, plan.previousExists); err != nil {
		return fmt.Errorf("%w; roll back config file: %v", cause, err)
	}
	return cause
}

// restoreConfigFile atomically replaces path with the captured pre-restore
// bytes, or removes it when the restore created it. It publishes through the
// same atomic writer as the forward config owner, which follows a symlinked
// path to its target: a plain rename at the link path would replace the link
// with a regular file while the linked target kept the restored document, and
// the next boot would read the stale bytes.
func restoreConfigFile(path string, raw []byte, mode os.FileMode, exists bool) error {
	if !exists {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return atomicfile.WriteFile(path, raw, mode)
}

// restorePendingGuard owns a pre-existing admission slot while a replace
// restore stages a new snapshot. A pending snapshot is one self-contained
// rollback-journal file: the staging owner removes superseded -wal/-shm/
// -journal sidecars before publish, so the slot is a single file.
type restorePendingGuard struct {
	pending string
	backup  string
}

// restorePendingLinkHook is a test seam for os.Link: production is nil, so the
// hard-link preserve owner runs unchanged. A test substitutes a failing link to
// exercise volumes without hard links.
var restorePendingLinkHook func(oldname, newname string) error

// captureRestorePending preserves a pre-existing pending snapshot so a failed
// config phase can restore it byte-for-byte instead of deleting it, and so a
// crash cannot lose it either. The preserved copy is a hard link made BEFORE
// the successor replaces the slot: both names then exist for the whole stage,
// where a rename-aside-then-stage window left the queue empty and a crash in
// that window let the orphan expire in the 24 h sweep. No pending file means
// the guard only owns removing its newly staged successor.
func captureRestorePending(dbPath string) (*restorePendingGuard, error) {
	// The configured db_path may be a symlink. Staging and boot admission
	// resolve it, so the preserved pending slot must be the same real-file
	// name or rollback would restore beside the link instead of over the
	// database.
	resolved, err := storage.ResolveDatabasePath(dbPath)
	if err != nil {
		return nil, err
	}
	pending := storage.PendingSnapshotPath(resolved)
	g := &restorePendingGuard{pending: pending}
	if _, err := os.Lstat(pending); err != nil {
		if os.IsNotExist(err) {
			return g, nil
		}
		return nil, fmt.Errorf("inspect pending snapshot: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(pending), backup.RestorePendingStagingPattern)
	if err != nil {
		return nil, fmt.Errorf("preserve pending snapshot: %w", err)
	}
	backup := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(backup)
		return nil, fmt.Errorf("preserve pending snapshot: %w", err)
	}
	// CreateTemp reserved a unique name; link needs the name free.
	if err := os.Remove(backup); err != nil {
		return nil, fmt.Errorf("preserve pending snapshot: %w", err)
	}
	// Link rather than rename: the slot keeps its file while the preserved
	// name points at the same inode, so the stage rename below is the only
	// transition and a crash on either side still leaves a queued snapshot.
	// The snapshot-sized bytes are never copied.
	//
	// A volume without hard links (exFAT/vfat, several FUSE and SMB mounts)
	// rejects link(2). Fall back to moving the slot aside, which duplicates no
	// bytes: the queue is briefly empty until the successor publishes, and a
	// crash there leaves the preserved sibling for the boot re-admission.
	link := os.Link
	if restorePendingLinkHook != nil {
		link = restorePendingLinkHook
	}
	if err := link(pending, backup); err != nil {
		if errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrNotExist) {
			_ = os.Remove(backup)
			return nil, fmt.Errorf("preserve pending snapshot: %w", err)
		}
		if rerr := os.Rename(pending, backup); rerr != nil {
			_ = os.Remove(backup)
			return nil, fmt.Errorf("preserve pending snapshot: %w", errors.Join(err, rerr))
		}
	}
	g.backup = backup
	return g, nil
}

// rollback restores the pre-existing pending snapshot, or removes the newly
// staged one when the slot was empty. The preserved inode is moved back by
// rename when an old snapshot exists, so no failure window deletes it.
func (g *restorePendingGuard) rollback() error {
	if g == nil {
		return nil
	}
	if g.backup != "" {
		if err := os.Rename(g.backup, g.pending); err != nil {
			return fmt.Errorf("restore preserved pending snapshot: %w", err)
		}
		// A stage that failed before publish's rename leaves slot and preserved
		// name as two links of one inode, so the rename above is a no-op. Remove
		// the sibling either way; when it already moved, this is the ignored
		// not-exist case.
		if err := os.Remove(g.backup); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove preserved pending snapshot: %w", err)
		}
		g.backup = ""
		return nil
	}
	// A -journal is part of the pending set too: preflight runs in
	// rollback-journal mode, and a crash can leave a hot journal that must not
	// attach to a later snapshot. storage owns the sidecar set and ordering.
	if err := storage.RemovePendingSnapshot(g.pending); err != nil {
		return fmt.Errorf("remove staged pending snapshot: %w", err)
	}
	return nil
}

// discard drops the preserved name after every later restore phase has
// succeeded; the inode stays reachable through the admission slot, so the
// snapshot itself is not removed.
func (g *restorePendingGuard) discard() {
	if g == nil || g.backup == "" {
		return
	}
	if err := os.Remove(g.backup); err != nil && !os.IsNotExist(err) {
		logging.Printf("", "restore: remove preserved pending snapshot %s: %v", g.backup, err)
	}
	g.backup = ""
}

// validateRestoreMergePath is the single gate for a combined config+database
// merge. Merge writes into the running store, but the restored config's
// effective db_path is what the next boot opens; when they differ, the merge
// would be stranded in the old file while the process reopens the new one.
// Rejecting before the config write and the merge leaves config, live state,
// and the pending slot unchanged. A database-only merge (plan nil) keeps its
// documented behavior: it merges into the running store regardless of the
// current config's startup-bound db_path.
func validateRestoreMergePath(plan *restoreConfigPlan, store *storage.Store) error {
	if store == nil {
		return storage.ErrStorageDisabled
	}
	if plan == nil {
		return nil
	}
	// Compare file identities, not spellings: db_path may be a symlink, a
	// relative spelling or a hardlink of the running store. SameFile answers
	// all three; the cleaned-path fallback covers a path that does not exist
	// yet but spells the same name. A genuinely different path fails below.
	resolved, err := storage.ResolveDatabasePath(plan.dbPath)
	if err != nil {
		return err
	}
	planInfo, planErr := os.Stat(resolved)
	storeInfo, storeErr := os.Stat(store.DBPath())
	if planErr == nil && storeErr == nil && os.SameFile(planInfo, storeInfo) {
		return nil
	}
	if filepath.Clean(resolved) == filepath.Clean(store.DBPath()) {
		return nil
	}
	return fmt.Errorf("config and database merge cannot change db_path: the restored config selects %q but the running store is %q; merge the database separately or use database_mode=replace", plan.dbPath, store.DBPath())
}

// rollbackRestorePending restores the admission slot owned by guard and joins
// a rollback failure onto the cause. It is the one rollback owner for the
// replace stage and its preflight.
func rollbackRestorePending(guard *restorePendingGuard, cause error) error {
	if rbErr := guard.rollback(); rbErr != nil {
		return fmt.Errorf("%w; %v", cause, rbErr)
	}
	return cause
}

// applyRestoreDatabase applies the database member at dbPath. Replace stages
// and preflights the validated snapshot at PendingSnapshotPath and returns the
// guard that owns the admission slot; the caller must discard it after a later
// config phase succeeds or roll it back on failure. Merge writes through the
// live store and cannot be rolled back.
func applyRestoreDatabase(ctx context.Context, dbPath, source, mode string, store *storage.Store) (restart bool, guard *restorePendingGuard, err error) {
	if dbPath == "" {
		return false, nil, storage.ErrStorageDisabled
	}
	if mode == backupparams.ModeMerge {
		if store == nil {
			return false, nil, storage.ErrStorageDisabled
		}
		_, _, err := store.MergeSnapshotFile(ctx, source)
		return false, nil, err
	}
	guard, err = captureRestorePending(dbPath)
	if err != nil {
		return false, nil, err
	}
	if err := storage.StageSnapshotFile(dbPath, source); err != nil {
		return false, nil, rollbackRestorePending(guard, err)
	}
	// Boot preflights the pending file before admitting it; a restore that
	// stops at integrity staging would return 200 for a database the next
	// boot rejects. Run the same preflight now, before the config is written.
	if err := storage.ValidatePendingSnapshot(ctx, dbPath); err != nil {
		return false, nil, rollbackRestorePending(guard, err)
	}
	return true, guard, nil
}

// nextBootDBPath computes the db_path the next boot will open: the persisted
// config document under the CLI overrides, the same computation
// prepareRestoreConfig stages a combined replace against. The live snapshot
// reports the RUNNING value for this startup-bound key (M1), so a next-boot
// fact must come from the file, never from liveCfg: a reload that persisted a
// new db_path stages the new volume while the store keeps the old one. With
// no config path, or a missing document, the running boot value is the
// process's next-boot fact (boot ran from defaults or a since-removed file,
// and no reload can move a startup-bound key without a document). A present
// but unreadable or invalid document fails closed rather than guessing a slot.
func nextBootDBPath() (string, error) {
	liveMu.Lock()
	path, live := liveConfigPath, liveCfg
	liveMu.Unlock()
	if path == "" {
		if live == nil {
			return "", nil
		}
		return live.DBPath, nil
	}
	cfg, _, err := config.LoadFileStrict(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && live != nil {
			return live.DBPath, nil
		}
		return "", err
	}
	if err := applyCLIOverrides(cfg); err != nil {
		return "", err
	}
	return cfg.DBPath, nil
}

// restoreDatabase is the standalone database-only path. It stages at the path
// the next boot will open (nextBootDBPath), not the running store's boot file:
// the staged snapshot applies at the next restart, which opens the persisted
// db_path (startup-bound). The decoded member streams into a destination-side
// temporary file, so the database never returns to the heap.
func restoreDatabase(ctx context.Context, path, mode string) (restart bool, err error) {
	// Standalone database-only restores share the admission slot with the
	// HTTP restore phase, so they take the same serialization lock before
	// reading the live config or staging anything. The caller must not already
	// hold reloadMu.
	defer lockRestoreTransaction()()
	dbPath, err := nextBootDBPath()
	if err != nil {
		return false, err
	}
	liveMu.Lock()
	store := liveStore
	liveMu.Unlock()
	restart, guard, err := applyRestoreDatabase(ctx, dbPath, path, mode, store)
	if err != nil {
		return false, err
	}
	guard.discard()
	return restart, nil
}

// restoreInspectLiveConfig loads the config an inspect compares the archive
// against. A configured path that is missing or unreadable fails closed: the
// document must never present a diff against fabricated defaults. Only an
// instance started without -config (path == "") compares against Default(),
// which is then its effective config.
func restoreInspectLiveConfig(path string) (*config.Config, error) {
	if path == "" {
		return config.Default(), nil
	}
	// Inspect compares against the same strict document the restore apply
	// path will load. Repair semantics (LoadBytes) would omit unknown fields and
	// extra documents that LoadFileStrict rejects, presenting a diff against a
	// view the apply can never produce.
	cur, _, err := config.LoadFileStrict(path)
	if err != nil {
		return nil, fmt.Errorf("live config unavailable: %w", err)
	}
	return cur, nil
}

func writeRestoreInspect(w http.ResponseWriter, r *http.Request, arch backup.Archive) {
	// ok is the operator action plane's shared success marker (the dashboard
	// trusts the HTTP status; the inspect tests pin it,
	// tests/_go/cmd/proxy/backup_inspect.go).
	out := map[string]any{
		"ok":      true,
		"created": arch.Created.UTC().Format(time.RFC3339),
	}
	if len(arch.Config) > 0 {
		cfg, skipped, err := config.LoadBytes(arch.Config)
		if err != nil || len(skipped) > 0 {
			adminjson.WriteErrorJSON(w, http.StatusBadRequest, "backup config is invalid")
			return
		}
		liveMu.Lock()
		path := liveConfigPath
		liveMu.Unlock()
		live, err := restoreInspectLiveConfig(path)
		if err != nil {
			adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		out["config"] = map[string]any{
			"present":  true,
			"bytes":    len(arch.Config),
			"values":   cfg.Map(),
			"modified": config.DiffKeys(cfg, config.Default()),
			"vs_live":  config.DiffKeys(cfg, live),
		}
	} else {
		out["config"] = map[string]any{"present": false}
	}
	if arch.DatabasePresent && arch.DatabasePath == "" {
		// A store-less preview can report the member's presence and decoded
		// size, but not its request span. The selection must stay off: there is
		// no volume to apply it to.
		out["database"] = map[string]any{
			"present": true, "bytes": arch.DatabaseBytes, "inspectable": false,
			"reason": "durable storage is disabled",
		}
	} else if arch.DatabasePath != "" {
		size, err := arch.DatabaseMemberSize()
		if err != nil {
			adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		info, err := backup.InspectDatabaseFile(arch.DatabasePath)
		if err != nil {
			adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		db := map[string]any{
			"present":   true,
			"bytes":     size,
			"requests":  info.Requests,
			"debug":     info.Debug,
			"oldest_ms": info.OldestMs,
			"newest_ms": info.NewestMs,
		}
		liveMu.Lock()
		store := liveStore
		liveMu.Unlock()
		if store != nil {
			n, err := store.SnapshotOverlapFile(r.Context(), arch.DatabasePath)
			if err != nil {
				adminjson.WriteErrorJSON(w, http.StatusBadRequest, err.Error())
				return
			}
			db["overlap"] = n
		}
		out["database"] = db
	} else {
		out["database"] = map[string]any{"present": false}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func backupStatus() map[string]any {
	liveMu.Lock()
	path := liveConfigPath
	store := liveStore
	haveCfg := liveCfg != nil
	liveMu.Unlock()
	dbPath := ""
	dbPathErr := ""
	if haveCfg {
		// This reports the NEXT boot's slot: the persisted document's db_path
		// under the CLI overrides. The live snapshot carries the RUNNING boot
		// value for this startup-bound key (M1), so reading it here would hide
		// a staged restore at a persisted new path (and report a stale slot
		// the next boot will ignore).
		next, err := nextBootDBPath()
		if err != nil {
			logging.Printf("", "backup status: %v", err)
			dbPathErr = err.Error()
		} else {
			dbPath = next
		}
	} else if store != nil {
		// No live config document: the running store is the only path owner.
		// An explicit `db_path: ""` in a present document means the next boot
		// opens no store, so it must not fall back to this one's stale slot.
		dbPath = store.DBPath()
	}
	pending := false
	if dbPath != "" {
		resolved, err := storage.ResolveDatabasePath(dbPath)
		if err != nil {
			logging.Printf("", "backup status: %v", err)
			dbPathErr = err.Error()
		} else {
			_, statErr := os.Stat(storage.PendingSnapshotPath(resolved))
			pending = statErr == nil
		}
	}
	var requests int64
	if store != nil {
		requests = store.Totals().Requests
	}
	out := map[string]any{
		"config":           path != "",
		"database":         store != nil,
		"pending_database": pending,
		"requests":         requests,
	}
	if dbPathErr != "" {
		// The next-boot slot is unknown (an unreadable/invalid persisted
		// document or an unresolvable path), so the staged-snapshot check above
		// could not run and pending_database cannot be trusted. Surface the
		// cause instead of silently reporting no pending restore (M1
		// fail-closed, V-N2). The operator wire carries the text; the MCP
		// surface redacts it for model context (config.RedactBackupStatus),
		// like last_reload.error.
		out["db_path_error"] = dbPathErr
	}
	return out
}
