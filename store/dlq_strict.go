package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// NewStrictInMemoryDLQStore creates a queue with detached reads and immutable
// terminal decisions. Add on a retained ID compares event and metadata by
// unambiguous JSON intent, ignoring lifecycle fields. Matching replays leave
// the entry and caller unchanged. Different intent returns ErrConflict.
// Purge ends replay protection.
//
// New inserts need metadata that can be copied in its original Go types.
// Convert opaque mutable values to an independently copyable representation
// before insertion. Custom encoders must be deterministic and side-effect free.
// Encodings that depend on slice capacity, shared aliases or object identity
// are unsupported. Detached copies need not preserve those properties.
func NewStrictInMemoryDLQStore() *InMemoryDLQStore {
	s := NewInMemoryDLQStore()
	s.strictMetadata = make(map[uuid.UUID]map[string]any)
	return s
}

// NewStrictSQLiteDLQStore opens an owned SQLite pool with strict replay and
// terminal decisions. Use a dedicated queue without legacy writers. New nil
// events use SQL NULL. Empty event TEXT cannot establish unambiguous replay.
// Use deterministic, side-effect-free encoders independent of slice capacity,
// aliasing and object identity. Get and List retain legacy float64 decoding.
// Large integers can round and overflow can silently leave metadata incomplete.
// Replay compares the stored JSON. Never derive retry input from readback.
// Persist the original intent and a nonzero ID before a retryable Add.
// On uncertain commit, pause writes and purge for that ID and reconcile
// against durable evidence before retrying. Close releases the pool.
func NewStrictSQLiteDLQStore(dbPath string) (*SQLiteDLQStore, error) {
	s, err := NewSQLiteDLQStore(dbPath)
	if err != nil {
		return nil, err
	}
	s.strict = true
	return s, nil
}

// NewStrictSQLiteDLQStoreFromDB applies NewStrictSQLiteDLQStore semantics
// using a borrowed pool. Close is a no-op. The caller owns the pool for
// its entire lifetime. Legacy NewSQLiteDLQStoreFromDB still closes its pool.
func NewStrictSQLiteDLQStoreFromDB(db *sql.DB) (*SQLiteDLQStore, error) {
	if db == nil {
		return nil, errors.New("nil sqlite dlq pool")
	}
	s, err := NewSQLiteDLQStoreFromDB(db)
	if err != nil {
		return nil, err
	}
	s.strict, s.borrowed = true, true
	return s, nil
}

func validDLQStatus(status DLQStatus) bool {
	return status == DLQStatusPending || status == DLQStatusRetrying || terminalDLQStatus(status)
}

func terminalDLQStatus(status DLQStatus) bool {
	return status == DLQStatusResolved || status == DLQStatusDiscarded
}

// Repeating a terminal decision must not extend the retention window.
func dlqTransition(from, to DLQStatus) (bool, error) {
	if !validDLQStatus(from) || !validDLQStatus(to) {
		return false, ErrConflict
	}
	if terminalDLQStatus(from) {
		if from == to {
			return false, nil
		}
		return false, ErrConflict
	}
	return true, nil
}

func (s *InMemoryDLQStore) addStrict(ctx context.Context, entry *DLQEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	candidate, _, err := prepareDLQEntry(entry)
	if err != nil {
		return err
	}
	// A retained replay can match even when the caller's Go value is opaque.
	// Check copyErr only on insertion, including a fresh Add after purge.
	typed, copyErr := cloneDLQMetadata(entry.Metadata)
	if candidate.ID == uuid.Nil {
		candidate.ID = uuid.New()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if existing, ok := s.entries[candidate.ID]; ok {
		same := sameDLQIntent(existing, candidate)
		if err := ctx.Err(); err != nil {
			return err
		}
		if !same {
			return ErrConflict
		}
		return nil
	}
	if copyErr != nil {
		return copyErr
	}
	now := time.Now()
	candidate.CreatedAt, candidate.UpdatedAt = now, now
	s.entries[candidate.ID] = candidate
	s.strictMetadata[candidate.ID] = typed
	entry.ID, entry.Status = candidate.ID, candidate.Status
	entry.CreatedAt, entry.UpdatedAt = now, now
	return nil
}

func (s *InMemoryDLQStore) transition(ctx context.Context, id uuid.UUID, status DLQStatus, retry bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	entry, ok := s.entries[id]
	if !ok {
		return ErrNotFound
	}
	if change, err := dlqTransition(entry.Status, status); !change {
		return err
	}
	now := time.Now()
	entry.Status, entry.UpdatedAt = status, now
	if retry {
		entry.RetryCount++
	}
	if status == DLQStatusResolved {
		entry.ResolvedAt = &now
	}
	return nil
}

func (s *InMemoryDLQStore) purgeStrict(ctx context.Context, olderThan time.Duration) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().Add(-olderThan)
	var expired []uuid.UUID
	for id, entry := range s.entries {
		if terminalDLQStatus(entry.Status) && !entry.UpdatedAt.IsZero() && entry.UpdatedAt.Before(cutoff) {
			expired = append(expired, id)
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	for _, id := range expired {
		delete(s.entries, id)
		delete(s.strictMetadata, id)
	}
	return int64(len(expired)), nil
}

func (s *SQLiteDLQStore) addStrict(ctx context.Context, entry *DLQEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	candidate, metadata, err := prepareDLQEntry(entry)
	if err != nil {
		return err
	}
	if candidate.ID == uuid.Nil {
		candidate.ID = uuid.New()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.pinWrite(ctx)
	if err != nil {
		return err
	}
	defer tx.close()
	now := time.Now().UTC()
	stamp := now.Format(time.RFC3339Nano)
	// INSERT acquires write authority even on conflict. Preserve historical
	// initial status and NULL resolved_at.
	result, err := tx.ExecContext(ctx, `
        INSERT INTO dlq_entries (id,original_event,pipeline_name,step_name,error_message,error_type,
            retry_count,max_retries,status,created_at,updated_at,resolved_at,metadata)
        VALUES (?,?,?,?,?,?,?,?,?,?,?,NULL,?) ON CONFLICT(id) DO NOTHING`,
		candidate.ID.String(), nullString(candidate.OriginalEvent), candidate.PipelineName, candidate.StepName,
		candidate.ErrorMessage, candidate.ErrorType, candidate.RetryCount, candidate.MaxRetries,
		string(candidate.Status), stamp, stamp, nullString(metadata))
	if err != nil {
		return fmt.Errorf("insert dlq entry: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		err = checkSQLiteDLQIntent(ctx, tx.Tx, candidate)
		if cancelErr := ctx.Err(); cancelErr != nil {
			return cancelErr
		}
		if err != nil {
			return err
		}
	} else if inserted != 1 {
		return fmt.Errorf("unexpected dlq insert count: %d", inserted)
	}
	if err := tx.commit(ctx); err != nil {
		return err
	}
	if inserted == 1 {
		entry.ID, entry.Status = candidate.ID, candidate.Status
		entry.CreatedAt, entry.UpdatedAt = now, now
	}
	return nil
}

// Read original TEXT rather than Get's decoded map. SQLite's implicit scan
// conversions would otherwise admit non-text legacy values as JSON evidence.
func checkSQLiteDLQIntent(ctx context.Context, tx *sql.Tx, candidate *DLQEntry) error {
	var existing DLQEntry
	var event, metadata sql.NullString
	err := tx.QueryRowContext(ctx, `
        SELECT original_event,pipeline_name,step_name,error_message,error_type,max_retries,metadata
        FROM dlq_entries WHERE id=? AND typeof(original_event) IN ('text','null')
        AND typeof(pipeline_name)='text' AND typeof(step_name)='text'
        AND typeof(error_message)='text' AND typeof(error_type)='text'
        AND typeof(max_retries)='integer' AND typeof(metadata) IN ('text','null')`,
		candidate.ID.String()).Scan(&event, &existing.PipelineName, &existing.StepName,
		&existing.ErrorMessage, &existing.ErrorType, &existing.MaxRetries, &metadata)
	if err == sql.ErrNoRows {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("read dlq intent: %w", err)
	}
	if event.Valid {
		// Older writers collapsed nil and empty events into empty TEXT.
		// New nil events use SQL NULL. Never infer intent from empty TEXT.
		if event.String == "" {
			return ErrConflict
		}
		existing.OriginalEvent = json.RawMessage(event.String)
	}
	if metadata.Valid {
		var ok bool
		existing.Metadata, ok = parseDLQMetadata([]byte(metadata.String))
		if !ok {
			return ErrConflict
		}
	}
	if !sameDLQIntent(&existing, candidate) {
		return ErrConflict
	}
	return nil
}

// A reader-held rollback journal can leave a write transaction open after
// COMMIT returns SQLITE_BUSY. database/sql has already marked the Tx done.
// Pin its connection until rollback succeeds or we discard that connection.
type dlqWrite struct {
	*sql.Tx
	conn *sql.Conn
}

func (s *SQLiteDLQStore) pinWrite(ctx context.Context) (*dlqWrite, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := conn.BeginTx(ctx, nil)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &dlqWrite{Tx: raw, conn: conn}, nil
}

func (s *SQLiteDLQStore) beginWrite(ctx context.Context) (*dlqWrite, error) {
	tx, err := s.pinWrite(ctx)
	if err != nil {
		return nil, err
	}
	// Acquire write authority before reading candidates across handles.
	if _, err := tx.ExecContext(ctx, "UPDATE dlq_entries SET status=status WHERE 0"); err != nil {
		tx.close()
		return nil, fmt.Errorf("acquire dlq writer: %w", err)
	}
	return tx, nil
}

func (tx *dlqWrite) close() {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		_ = tx.conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	_ = tx.conn.Close()
}

func (tx *dlqWrite) commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Tx.Commit(); err != nil {
		// Never replay an uncertain write. A concurrent cancellation cannot
		// be used as the cleanup context, or as evidence of a rollback.
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, rollbackErr := tx.conn.ExecContext(cleanup, "ROLLBACK"); rollbackErr != nil {
			_ = tx.conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		return fmt.Errorf("commit dlq write: %w", errors.Join(err, ctx.Err()))
	}
	return nil
}

func (s *SQLiteDLQStore) transition(ctx context.Context, id uuid.UUID, status DLQStatus, retry bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer tx.close()
	var from DLQStatus
	var storageClass string
	err = tx.QueryRowContext(ctx, "SELECT status, typeof(status) FROM dlq_entries WHERE id=?", id.String()).Scan(&from, &storageClass)
	if cancelErr := ctx.Err(); cancelErr != nil {
		return cancelErr
	}
	if err == sql.ErrNoRows {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	// Scan can convert a BLOB to a string. Even terminal no-ops must verify
	// the original storage class because they never reach the guarded UPDATE.
	if storageClass != "text" {
		return ErrConflict
	}
	change, err := dlqTransition(from, status)
	if err != nil {
		return err
	}
	if change {
		stamp := time.Now().UTC().Format(time.RFC3339Nano)
		result, err := tx.ExecContext(ctx, `
            UPDATE dlq_entries SET status=?,updated_at=?,
              retry_count=CASE WHEN ? THEN retry_count+1 ELSE retry_count END,
              resolved_at=CASE WHEN ? THEN ? ELSE resolved_at END
            WHERE id=? AND status=? AND typeof(status)='text'`,
			string(status), stamp, retry, status == DLQStatusResolved, stamp, id.String(), string(from))
		if err != nil {
			return fmt.Errorf("update dlq status: %w", err)
		}
		if err := expectDLQRow(result); err != nil {
			return err
		}
	}
	return tx.commit(ctx)
}

func expectDLQRow(result sql.Result) error {
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("unexpected dlq write count: %d", n)
	}
	return nil
}

func (s *SQLiteDLQStore) purgeBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.close()
	rows, err := tx.QueryContext(ctx, `
        SELECT id,status,updated_at FROM dlq_entries WHERE status IN (?,?)
        AND typeof(id)='text' AND typeof(updated_at)='text'`,
		string(DLQStatusResolved), string(DLQStatusDiscarded))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type row struct{ id, status, updated string }
	var expired []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.status, &r.updated); err != nil {
			return 0, err
		}
		if dlqBefore(r.updated, cutoff) {
			expired = append(expired, r)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, r := range expired {
		result, err := tx.ExecContext(ctx, "DELETE FROM dlq_entries WHERE id=? AND status=? AND updated_at=?", r.id, r.status, r.updated)
		if err != nil {
			return 0, fmt.Errorf("purge dlq entries: %w", err)
		}
		if err := expectDLQRow(result); err != nil {
			return 0, err
		}
	}
	if err := tx.commit(ctx); err != nil {
		return 0, err
	}
	return int64(len(expired)), nil
}

// RFC3339Nano text has variable precision and offsets. Parse instants and
// reject values that Parse would silently truncate or accept leniently.
func dlqBefore(raw string, cutoff time.Time) bool {
	instant, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || instant.IsZero() || !instant.Before(cutoff) || raw[13] != ':' {
		return false
	}
	zone := len(raw) - 1
	if raw[zone] != 'Z' {
		zone = len(raw) - 6
		if raw[zone+1:zone+3] > "23" || raw[zone+4:] > "59" {
			return false
		}
	}
	const seconds = len("2006-01-02T15:04:05")
	return zone == seconds || (zone > seconds+1 && zone <= seconds+10 && raw[seconds] == '.')
}
