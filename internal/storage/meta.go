package storage

import (
	"context"
	"database/sql"
	"errors"
)

const (
	pauseMetaKey    = "pause"
	throttleMetaKey = "throttle"
	debugMetaKey    = "debug"
	// attemptsRepairMetaKey marks the one-time attempts-'' repair as done
	// (migrate writes it after a clean probe or after the repair itself), so
	// later boots skip the unindexed full-table probe.
	attemptsRepairMetaKey = "attempts_repaired"
	// toolNamesRepairMetaKey marks the one-time tool_names-'' repair as done.
	// The empty spelling is not valid JSON, so json_each over the raw column
	// fails; 'null' is the writer's canonical no-value document.
	toolNamesRepairMetaKey = "tool_names_repaired"
	// ttftAnchorRepairMetaKey marks the one-time pre-0.3.34 TTFT-anchor repair
	// as done. Releases up to v0.3.33 stored ttft_ms anchored at request start
	// (upload, queueing and retry backoff included) and never stamped
	// final_attempt_at, so such a row is exactly "ttft_ms > 0 AND
	// final_attempt_at = 0". Current writers stamp every sent attempt and
	// Record.TTFT refuses to report without one, so the signature cannot
	// recur; the original anchor was not stored, so migrate zeroes the
	// unrecoverable value once and records this marker so later boots read
	// one meta row instead of rescanning for the signature.
	ttftAnchorRepairMetaKey = "ttft_anchor_repaired"
	// inBandStatusRepairMetaKey marks the one-time in_band_status backfill as
	// done. Legacy rows either carry the one in-band 429 attempt the old
	// writer minted or a committed 2xx/typed-499 record with the provider's
	// structured error; both shapes predate the column.
	inBandStatusRepairMetaKey = "in_band_status_repaired"
)

// SaveMeta writes a durable key/value (operator state, not request rows).
// Synchronous on the writer connection so a reboot sees the latest value.
func (s *Store) SaveMeta(ctx context.Context, key, value string) error {
	if key == "" {
		return errors.New("meta key required")
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES (?, ?)`, key, value)
	return err
}

// LoadMeta returns the value for key, or "" if the key is absent.
func (s *Store) LoadMeta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// loadMetaDoc returns one persisted operator document, or nil when the key
// is absent. A read failure returns the error with a nil doc. Shared by the
// Load* wrappers; the Save* wrappers stay one-liners over SaveMeta.
func (s *Store) loadMetaDoc(ctx context.Context, key string) ([]byte, error) {
	v, err := s.LoadMeta(ctx, key)
	if err != nil || v == "" {
		return nil, err
	}
	return []byte(v), nil
}

// SavePause persists operator-pause JSON. Implements proxy.pausePersist.
func (s *Store) SavePause(ctx context.Context, raw []byte) error {
	return s.SaveMeta(ctx, pauseMetaKey, string(raw))
}

// LoadPause returns persisted operator-pause JSON, or nil if none.
func (s *Store) LoadPause(ctx context.Context) ([]byte, error) {
	return s.loadMetaDoc(ctx, pauseMetaKey)
}

// SaveThrottle persists provider-throttle JSON. Implements proxy.pausePersist.
func (s *Store) SaveThrottle(ctx context.Context, raw []byte) error {
	return s.SaveMeta(ctx, throttleMetaKey, string(raw))
}

// LoadThrottle returns persisted provider-throttle JSON, or nil if none.
func (s *Store) LoadThrottle(ctx context.Context) ([]byte, error) {
	return s.loadMetaDoc(ctx, throttleMetaKey)
}

// ListClients returns distinct non-empty Record.Client values from history.
func (s *Store) ListClients(ctx context.Context) ([]string, error) {
	return s.listDistinct(ctx, `SELECT DISTINCT client FROM requests WHERE client != '' ORDER BY client`)
}

// ListProviders returns distinct non-empty Record.Provider values from history.
func (s *Store) ListProviders(ctx context.Context) ([]string, error) {
	return s.listDistinct(ctx, `SELECT DISTINCT provider FROM requests WHERE provider != '' ORDER BY provider`)
}

// ListModels returns distinct non-empty Record.Model values from history.
func (s *Store) ListModels(ctx context.Context) ([]string, error) {
	return s.listDistinct(ctx, `SELECT DISTINCT model FROM requests WHERE model != '' ORDER BY model`)
}

// SaveDebugSessions persists operator-debug session JSON. Implements proxy.pausePersist.
func (s *Store) SaveDebugSessions(ctx context.Context, raw []byte) error {
	return s.SaveMeta(ctx, debugMetaKey, string(raw))
}

// LoadDebugSessions returns persisted operator-debug session JSON, or nil if none.
func (s *Store) LoadDebugSessions(ctx context.Context) ([]byte, error) {
	return s.loadMetaDoc(ctx, debugMetaKey)
}

func (s *Store) listDistinct(ctx context.Context, q string) ([]string, error) {
	ctx, cancel := s.withQueryTimeout(ctx)
	defer cancel()
	rows, err := s.rdb.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
