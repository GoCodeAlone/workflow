package environment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow/tenant"
)

const lifecycleSchema = `
CREATE TABLE IF NOT EXISTS environment_lifecycle (
	environment_id TEXT PRIMARY KEY NOT NULL,
	tenant_id TEXT NOT NULL,
	binding BLOB NOT NULL,
	generation INTEGER NOT NULL,
	deadline TEXT NOT NULL,
	desired TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS environment_operations (
	tenant_id TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	operation_id TEXT NOT NULL,
	digest BLOB NOT NULL,
	generation INTEGER NOT NULL,
	deadline TEXT NOT NULL,
	desired TEXT NOT NULL,
	PRIMARY KEY (tenant_id, environment_id, operation_id)
);`

var (
	ErrLifecycleDenied   = errors.New("environment lifecycle authorization required")
	ErrLifecycleConflict = errors.New("environment lifecycle binding or operation conflict")
	ErrLifecycleStale    = errors.New("stale environment generation")
	ErrLifecycleDeadline = errors.New("environment deadline precondition failed")
)

type LifecycleGrant struct {
	ID      string
	Version int64
}

// LifecycleResource identifies one incarnation. Journal is an optional opaque
// reference to recovery evidence, never a credential or disposal grant.
type LifecycleResource struct {
	Owner, ID, Incarnation, Journal string
}

// LifecycleBinding is immutable. Retained and External have lifetimes
// independent of the environment and never enter a deletion plan here.
type LifecycleBinding struct {
	TenantID, EnvironmentID, WorkflowID, Provider, Region string
	Revision, PlanScope                                   string
	Budget, Retention                                     LifecycleGrant
	Compute, Retained, External                           LifecycleResource
}

type LifecycleRequest struct {
	Binding             LifecycleBinding
	OperationID, Action string
	ExpectedGeneration  int64
	Deadline            time.Time
}

// LifecycleReceipt records desired state at commit, not provider status.
type LifecycleReceipt struct {
	Generation int64
	Deadline   time.Time
	Desired    string
}

type LifecycleWriter struct {
	store     *SQLiteStore
	authorize func(context.Context, LifecycleRequest, time.Time) (string, error)
	now       func() time.Time
}

// NewLifecycleWriter requires a trusted policy that authenticates the caller,
// checks its tenant, action, revision, budget, retention and resource bindings
// at writer time and returns a stable subject. A tenant header alone grants
// nothing. The policy runs under the write lock and must not reenter the store.
func NewLifecycleWriter(store *SQLiteStore, authorize func(context.Context, LifecycleRequest, time.Time) (string, error)) *LifecycleWriter {
	return &LifecycleWriter{store: store, authorize: authorize, now: time.Now}
}

func lifecycleID(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s)
}

func (b LifecycleBinding) valid() bool {
	for _, id := range []string{b.TenantID, b.EnvironmentID, b.WorkflowID, b.Provider, b.Region, b.Revision, b.PlanScope, b.Budget.ID, b.Retention.ID} {
		if !lifecycleID(id) {
			return false
		}
	}
	for _, ref := range []LifecycleResource{b.Compute, b.Retained, b.External} {
		if !lifecycleID(ref.Owner) || !lifecycleID(ref.ID) || !lifecycleID(ref.Incarnation) || !utf8.ValidString(ref.Journal) {
			return false
		}
	}
	return b.Budget.Version > 0 && b.Retention.Version > 0
}

// Apply supports bind (generation zero), extend and expire. Expiry records
// desired sleep only. Retries of a committed request return its original receipt
// after current authorization, even when a later transition has advanced state.
func (w *LifecycleWriter) Apply(ctx context.Context, r LifecycleRequest) (LifecycleReceipt, error) {
	var zero LifecycleReceipt
	b := r.Binding
	if w == nil || w.store == nil || w.authorize == nil || tenant.TenantFromContext(ctx) != b.TenantID {
		return zero, ErrLifecycleDenied
	}
	r.Deadline = r.Deadline.UTC()
	if !b.valid() || !lifecycleID(r.OperationID) || r.Deadline.IsZero() {
		return zero, ErrLifecycleConflict
	}
	tx, err := w.store.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback() }()
	now := w.now().UTC()
	subject, err := w.authorize(ctx, r, now)
	if err != nil || !lifecycleID(subject) {
		return zero, ErrLifecycleDenied
	}
	payload, err := json.Marshal(struct {
		Subject string
		Request LifecycleRequest
	}{subject, r})
	if err != nil {
		return zero, err
	}
	digest := sha256.Sum256(payload)
	var saved []byte
	var result LifecycleReceipt
	var deadline string
	err = tx.QueryRowContext(ctx, `SELECT digest,generation,deadline,desired FROM environment_operations
		WHERE tenant_id=? AND environment_id=? AND operation_id=?`, b.TenantID, b.EnvironmentID, r.OperationID).
		Scan(&saved, &result.Generation, &deadline, &result.Desired)
	if err == nil {
		if !bytes.Equal(saved, digest[:]) {
			return zero, ErrLifecycleConflict
		}
		result.Deadline, err = time.Parse(time.RFC3339Nano, deadline)
		if err != nil {
			return zero, err
		}
		return result, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return zero, err
	}
	result, err = writeLifecycle(ctx, tx, r, now)
	if err != nil {
		return zero, err
	}
	if err := lifecycleWriteOne(tx.ExecContext(ctx, `INSERT INTO environment_operations
		(tenant_id,environment_id,operation_id,digest,generation,deadline,desired) VALUES (?,?,?,?,?,?,?)`,
		b.TenantID, b.EnvironmentID, r.OperationID, digest[:], result.Generation, result.Deadline.Format(time.RFC3339Nano), result.Desired)); err != nil {
		return zero, err
	}
	if err := tx.Commit(); err != nil {
		return zero, err
	}
	return result, nil
}

func writeLifecycle(ctx context.Context, tx *sql.Tx, r LifecycleRequest, now time.Time) (LifecycleReceipt, error) {
	var zero LifecycleReceipt
	b := r.Binding
	binding, err := json.Marshal(b)
	if err != nil {
		return zero, err
	}
	next := LifecycleReceipt{Generation: 1, Deadline: r.Deadline, Desired: "running"}
	if r.Action == "bind" {
		if r.ExpectedGeneration != 0 || !now.Before(r.Deadline) {
			return zero, ErrLifecycleConflict
		}
		err := lifecycleWriteOne(tx.ExecContext(ctx, `INSERT INTO environment_lifecycle
			(environment_id,tenant_id,binding,generation,deadline,desired)
			SELECT id,?,?,1,?,? FROM environments WHERE id=? AND workflow_id=? AND provider=? AND region=?
			ON CONFLICT(environment_id) DO NOTHING`, b.TenantID, binding, r.Deadline.Format(time.RFC3339Nano),
			next.Desired, b.EnvironmentID, b.WorkflowID, b.Provider, b.Region))
		return next, err
	}

	var generation int64
	var deadline, desired string
	err = tx.QueryRowContext(ctx, `SELECT generation,deadline,desired FROM environment_lifecycle
		WHERE tenant_id=? AND environment_id=? AND binding=?`, b.TenantID, b.EnvironmentID, binding).
		Scan(&generation, &deadline, &desired)
	if errors.Is(err, sql.ErrNoRows) {
		return zero, ErrLifecycleConflict
	}
	if err != nil {
		return zero, err
	}
	if generation != r.ExpectedGeneration || generation < 1 || generation == math.MaxInt64 || desired != "running" {
		return zero, ErrLifecycleStale
	}
	current, err := time.Parse(time.RFC3339Nano, deadline)
	if err != nil {
		return zero, err
	}
	switch r.Action {
	case "extend":
		if !now.Before(current) || !r.Deadline.After(current) {
			return zero, ErrLifecycleDeadline
		}
	case "expire":
		if now.Before(current) || !r.Deadline.Equal(current) {
			return zero, ErrLifecycleDeadline
		}
		next.Desired = "sleep"
	default:
		return zero, ErrLifecycleConflict
	}
	next.Generation = generation + 1
	err = lifecycleWriteOne(tx.ExecContext(ctx, `UPDATE environment_lifecycle SET generation=?,deadline=?,desired=?
		WHERE tenant_id=? AND environment_id=? AND generation=?`,
		next.Generation, next.Deadline.Format(time.RFC3339Nano), next.Desired, b.TenantID, b.EnvironmentID, generation))
	return next, err
}

func lifecycleWriteOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrLifecycleConflict
	}
	return nil
}
