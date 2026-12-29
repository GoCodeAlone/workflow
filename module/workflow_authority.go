package module

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

const strictAuthorityVersion = 1

const strictSchema = `CREATE TABLE IF NOT EXISTS workflow_authority (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), version INTEGER NOT NULL, encryption_check TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS workflow_authority_graphs (
 workflow_type TEXT PRIMARY KEY, digest TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS workflow_authority_revisions (
 instance_id TEXT PRIMARY KEY, revision INTEGER NOT NULL CHECK(revision>0), row_digest TEXT NOT NULL, graph_digest TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS workflow_authority_claims (
 token TEXT PRIMARY KEY, instance_id TEXT NOT NULL, source_revision INTEGER NOT NULL, graph_digest TEXT NOT NULL,
 edge TEXT NOT NULL, from_state TEXT NOT NULL, to_state TEXT NOT NULL, source_digest TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('pending','committed')),
 next_digest TEXT NOT NULL DEFAULT '', next_revision INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS workflow_authority_pending ON workflow_authority_claims(instance_id) WHERE status='pending';`

type authorityQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func strictMarker(ctx context.Context, q authorityQuery) (bool, error) {
	var count, matched int
	var version sql.NullInt64
	if err := q.QueryRowContext(ctx, "SELECT count(*),count(CASE WHEN singleton=1 THEN 1 END),min(version) FROM workflow_authority").Scan(&count, &matched, &version); err != nil {
		return false, fmt.Errorf("read workflow authority marker: %w", err)
	}
	if count == 0 {
		var residual int
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_authority_graphs) OR EXISTS(SELECT 1 FROM workflow_authority_revisions) OR EXISTS(SELECT 1 FROM workflow_authority_claims)`).Scan(&residual); err != nil {
			return false, fmt.Errorf("validate unmarked workflow authority: %w", err)
		}
		if residual != 0 {
			return false, fmt.Errorf("workflow authority marker missing with residual authority state")
		}
		return false, nil
	}
	if count != 1 || matched != 1 || !version.Valid {
		return false, fmt.Errorf("workflow authority marker cardinality or singleton identity invalid")
	}
	if version.Int64 != strictAuthorityVersion {
		return false, fmt.Errorf("unsupported workflow authority marker %d", version.Int64)
	}
	return true, nil
}

// EnableStrictWorkflowAuthority explicitly opens strict ordinary-only SQLite
// authority. First enable requires an empty workflow database and exclusive,
// quiesced homogeneous writer custody; an old binary can ignore the marker.
// This is configuration, not automatic migration of existing instances.
func (p *PersistenceStore) EnableStrictWorkflowAuthority(ctx context.Context) error {
	p.authorityMu.Lock()
	defer p.authorityMu.Unlock()
	if p.authorityFault {
		return fmt.Errorf("workflow authority requires reconciliation")
	}
	if p.db == nil {
		return fmt.Errorf("workflow database not initialized")
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin workflow authority: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := requireAuthoritySchema(ctx, tx); err != nil {
		return err
	}
	marked, err := strictMarker(ctx, tx)
	if err != nil {
		return err
	}
	if !marked {
		if p.authorityStrict {
			p.authorityFault = true
			return fmt.Errorf("strict workflow authority marker disappeared")
		}
		check, err := p.newAuthorityEncryptionCheck()
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO workflow_authority(singleton,version,encryption_check) SELECT 1,?,?
   WHERE NOT EXISTS(SELECT 1 FROM workflow_instances) AND NOT EXISTS(SELECT 1 FROM workflow_recovery_holds)
   AND NOT EXISTS(SELECT 1 FROM workflow_authority_graphs) AND NOT EXISTS(SELECT 1 FROM workflow_authority_revisions)
   AND NOT EXISTS(SELECT 1 FROM workflow_authority_claims)`, strictAuthorityVersion, check)
		if err := requireInstanceWrite(result, err); err != nil {
			return fmt.Errorf("strict enable requires empty workflow authority: %w", err)
		}
	}
	if err := p.verifyAuthorityEncryption(ctx, tx); err != nil {
		return err
	}
	// A marked database may not coexist with historical recovery or missing revision rows.
	var invalid int
	if err := tx.QueryRowContext(ctx, `SELECT
  EXISTS(SELECT 1 FROM workflow_recovery_holds) OR
  EXISTS(SELECT 1 FROM workflow_instances i LEFT JOIN workflow_authority_revisions r ON i.id=r.instance_id WHERE r.instance_id IS NULL) OR
  EXISTS(SELECT 1 FROM workflow_authority_revisions r LEFT JOIN workflow_instances i ON i.id=r.instance_id WHERE i.id IS NULL)`).Scan(&invalid); err != nil {
		return fmt.Errorf("validate workflow authority: %w", err)
	}
	if invalid != 0 {
		return fmt.Errorf("workflow authority has incompatible historical state")
	}
	if err := tx.Commit(); err != nil {
		p.authorityFault = true
		return fmt.Errorf("strict enable commit uncertain: %w", err)
	}
	p.authorityStrict = true
	return nil
}

func (p *PersistenceStore) authorityMode(ctx context.Context) (bool, error) {
	p.authorityMu.Lock()
	defer p.authorityMu.Unlock()
	return p.authorityModeLocked(ctx)
}
func (p *PersistenceStore) authorityModeLocked(ctx context.Context) (bool, error) {
	if p.authorityFault {
		return false, fmt.Errorf("workflow authority requires reconciliation")
	}
	if p.db == nil {
		if p.authorityStrict {
			return false, fmt.Errorf("strict workflow database missing")
		}
		return false, nil
	}
	if err := requireAuthoritySchema(ctx, p.db); err != nil {
		return false, err
	}
	marked, err := strictMarker(ctx, p.db)
	if err != nil {
		return false, err
	}
	if marked != p.authorityStrict {
		return false, fmt.Errorf("workflow authority mode does not match durable marker")
	}
	if marked {
		if err := p.verifyAuthorityEncryption(ctx, p.db); err != nil {
			return false, err
		}
	}
	return marked, nil
}
func (p *PersistenceStore) strictEnabled() bool {
	p.authorityMu.Lock()
	defer p.authorityMu.Unlock()
	return p.authorityStrict || p.authorityFault
}
func (p *PersistenceStore) requireStrictWorkflowAuthorityLocked(ctx context.Context) error {
	strict, err := p.authorityModeLocked(ctx)
	if err != nil {
		return err
	}
	if !strict {
		return fmt.Errorf("strict workflow authority unavailable")
	}
	return nil
}

func (p *PersistenceStore) requireLegacyWorkflowAuthority(ctx context.Context) error {
	strict, err := p.authorityMode(ctx)
	if err != nil {
		return err
	}
	if strict {
		return fmt.Errorf("legacy workflow writer refused by strict authority")
	}
	return nil
}
func (p *PersistenceStore) strictRequireMarker(ctx context.Context, q authorityQuery) error {
	if err := requireAuthoritySchema(ctx, q); err != nil {
		return err
	}
	marked, err := strictMarker(ctx, q)
	if err != nil {
		return err
	}
	if !marked {
		return fmt.Errorf("strict workflow authority marker missing")
	}
	return p.verifyAuthorityEncryption(ctx, q)
}
func strictDigest(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("encode workflow authority: %w", err)
	}
	if len(b) > 4<<20 {
		return "", fmt.Errorf("workflow authority value exceeds bound")
	}
	hash := sha256.Sum256(b)
	return hex.EncodeToString(hash[:]), nil
}
func strictGraph(ctx context.Context, q authorityQuery, kind, digest string) error {
	var got string
	if err := q.QueryRowContext(ctx, "SELECT digest FROM workflow_authority_graphs WHERE workflow_type=?", kind).Scan(&got); err != nil {
		return fmt.Errorf("read workflow graph: %w", err)
	}
	if got != digest {
		return fmt.Errorf("workflow graph identity changed")
	}
	return nil
}
func (p *PersistenceStore) bindStrictGraph(ctx context.Context, kind, digest string) error {
	p.authorityMu.Lock()
	defer p.authorityMu.Unlock()
	if err := p.requireStrictWorkflowAuthorityLocked(ctx); err != nil {
		return err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin graph authority: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := p.strictRequireMarker(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_authority_graphs(workflow_type,digest) VALUES(?,?) ON CONFLICT(workflow_type) DO NOTHING", kind, digest); err != nil {
		return fmt.Errorf("pin workflow graph: %w", err)
	}
	if err := strictGraph(ctx, tx, kind, digest); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("graph authority commit uncertain: %w", err)
	}
	return nil
}

type strictWorkflowRow struct {
	instance *WorkflowInstance
	revision int64
	digest   string
	graph    string
	pending  bool
}
type authorityRowScanner interface{ Scan(...any) error }

const strictRowColumns = `i.id,i.workflow_type,i.current_state,i.previous_state,i.data,i.start_time,i.last_updated,i.completed,i.error_msg,
 r.revision,r.row_digest,r.graph_digest,EXISTS(SELECT 1 FROM workflow_authority_claims c WHERE c.instance_id=i.id AND c.status='pending')`
const strictRowJoin = ` FROM workflow_instances i LEFT JOIN workflow_authority_revisions r ON r.instance_id=i.id `

func (p *PersistenceStore) scanStrictRow(row authorityRowScanner) (strictWorkflowRow, error) {
	var out strictWorkflowRow
	var inst WorkflowInstance
	var raw, start, updated string
	var completed int
	if err := row.Scan(&inst.ID, &inst.WorkflowType, &inst.CurrentState, &inst.PreviousState, &raw, &start, &updated, &completed, &inst.Error,
		&out.revision, &out.digest, &out.graph, &out.pending); err != nil {
		return out, fmt.Errorf("read strict workflow row: %w", err)
	}
	for _, field := range []string{inst.ID, inst.WorkflowType, inst.CurrentState, inst.PreviousState, raw, start, updated, inst.Error} {
		if !utf8.ValidString(field) {
			return out, fmt.Errorf("strict workflow row contains invalid UTF-8")
		}
	}
	digest, err := strictDigest([]any{inst.ID, inst.WorkflowType, inst.CurrentState, inst.PreviousState, raw, start, updated, completed, inst.Error})
	if err != nil {
		return out, err
	}
	if digest != out.digest || out.revision < 1 || (completed != 0 && completed != 1) {
		return out, fmt.Errorf("strict workflow row identity changed")
	}
	if len(raw) > 4<<20 {
		return out, fmt.Errorf("strict workflow data exceeds bound")
	}
	if err := json.Unmarshal([]byte(raw), &inst.Data); err != nil {
		return out, fmt.Errorf("decode workflow data: %w", err)
	}
	if p.encryptor != nil && p.encryptor.Enabled() && inst.Data != nil {
		data, err := p.encryptor.DecryptPIIFields(inst.Data)
		if err != nil {
			return out, fmt.Errorf("decrypt workflow data: %w", err)
		}
		inst.Data = data
	}
	inst.StartTime, err = time.Parse(time.RFC3339Nano, start)
	if err != nil {
		return out, fmt.Errorf("decode workflow start: %w", err)
	}
	inst.LastUpdated, err = time.Parse(time.RFC3339Nano, updated)
	if err != nil {
		return out, fmt.Errorf("decode workflow update: %w", err)
	}
	inst.Completed = completed == 1
	if _, err := strictCloneData(inst.Data); err != nil {
		return out, err
	}
	out.instance = &inst
	return out, nil
}
func (p *PersistenceStore) readStrictRow(ctx context.Context, q authorityQuery, id string) (strictWorkflowRow, error) {
	return p.scanStrictRow(q.QueryRowContext(ctx, "SELECT "+strictRowColumns+strictRowJoin+" WHERE i.id=?", id))
}
func (p *PersistenceStore) createStrictWorkflow(ctx context.Context, inst *WorkflowInstance, graph string) (strictWorkflowRow, error) {
	p.authorityMu.Lock()
	defer p.authorityMu.Unlock()
	var empty strictWorkflowRow
	if err := p.requireStrictWorkflowAuthorityLocked(ctx); err != nil {
		return empty, err
	}
	values, err := p.workflowInstanceValues(inst)
	if err != nil {
		return empty, err
	}
	digest, err := strictDigest(values)
	if err != nil {
		return empty, err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, fmt.Errorf("begin strict creation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := p.strictRequireMarker(ctx, tx); err != nil {
		return empty, err
	}
	if err := strictGraph(ctx, tx, inst.WorkflowType, graph); err != nil {
		return empty, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO workflow_instances(id,workflow_type,current_state,previous_state,data,start_time,last_updated,completed,error_msg)
 VALUES(?,?,?,?,?,?,?,?,?)`, values...)
	if err := requireInstanceWrite(result, err); err != nil {
		return empty, fmt.Errorf("strict create: %w", err)
	}
	result, err = tx.ExecContext(ctx, "INSERT INTO workflow_authority_revisions(instance_id,revision,row_digest,graph_digest) VALUES(?,1,?,?)", inst.ID, digest, graph)
	if err := requireInstanceWrite(result, err); err != nil {
		return empty, fmt.Errorf("strict create revision: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return empty, fmt.Errorf("strict create commit uncertain: %w", err)
	}
	readTx, err := p.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return empty, fmt.Errorf("strict create readback: %w", err)
	}
	defer func() { _ = readTx.Rollback() }()
	if err := p.strictRequireMarker(ctx, readTx); err != nil {
		return empty, err
	}
	latest, err := p.readStrictRow(ctx, readTx, inst.ID)
	if err != nil {
		return empty, err
	}
	if latest.revision != 1 || latest.digest != digest || latest.graph != graph || latest.pending {
		return empty, fmt.Errorf("strict creation committed but canonical revision changed; fresh reconciliation required")
	}
	if err := readTx.Commit(); err != nil {
		return empty, fmt.Errorf("strict create readback uncertain: %w", err)
	}
	return latest, nil
}

type strictWorkflowClaim struct {
	token, edge, from, to, graph string
	source                       strictWorkflowRow
}

func (p *PersistenceStore) claimStrictWorkflow(ctx context.Context, id, edge string, def *StateMachineDefinition, graph string, expected int64, input map[string]any) (strictWorkflowClaim, error) {
	p.authorityMu.Lock()
	defer p.authorityMu.Unlock()
	var claim strictWorkflowClaim
	if err := p.requireStrictWorkflowAuthorityLocked(ctx); err != nil {
		return claim, err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return claim, fmt.Errorf("begin strict claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := p.strictRequireMarker(ctx, tx); err != nil {
		return claim, err
	}
	source, err := p.readStrictRow(ctx, tx, id)
	if err != nil {
		return claim, err
	}
	if source.pending || source.revision != expected || source.revision == math.MaxInt64 || source.graph != graph ||
		source.instance.WorkflowType != def.Name {
		return claim, fmt.Errorf("strict workflow claim refused: pending, stale, or changed source")
	}
	if err := strictGraph(ctx, tx, def.Name, graph); err != nil {
		return claim, err
	}
	merged, err := strictCloneData(source.instance.Data)
	if err != nil {
		return claim, err
	}
	if merged == nil {
		merged = make(map[string]any)
	}
	maps.Copy(merged, input)
	if _, err := strictCloneData(merged); err != nil {
		return claim, err
	}
	if _, err := strictDigest(merged); err != nil {
		return claim, err
	}
	trans := def.Transitions[edge]
	state := def.States[source.instance.CurrentState]
	if trans == nil || state == nil || state.IsFinal || source.instance.Completed || trans.FromState != source.instance.CurrentState || def.States[trans.ToState] == nil {
		return claim, fmt.Errorf("strict workflow edge refused")
	}
	claim = strictWorkflowClaim{token: rand.Text(), edge: edge, from: trans.FromState, to: trans.ToState, graph: graph, source: source}
	result, err := tx.ExecContext(ctx, `INSERT INTO workflow_authority_claims(token,instance_id,source_revision,graph_digest,edge,from_state,to_state,source_digest,status)
 SELECT ?,?,?,?,?,?,?,?,'pending' WHERE EXISTS(SELECT 1 FROM workflow_authority_revisions WHERE instance_id=? AND revision=? AND row_digest=? AND graph_digest=?)`,
		claim.token, id, source.revision, graph, edge, claim.from, claim.to, source.digest, id, source.revision, source.digest, graph)
	if err := requireInstanceWrite(result, err); err != nil {
		return strictWorkflowClaim{}, fmt.Errorf("strict claim refused: %w", err)
	}
	// A failed commit never confers callback authority, even if readback could show a pending row.
	if err := tx.Commit(); err != nil {
		return claim, fmt.Errorf("strict claim commit uncertain: %w", err)
	}
	return claim, nil
}
func (p *PersistenceStore) finishStrictWorkflow(ctx context.Context, claim strictWorkflowClaim, next *WorkflowInstance) (strictWorkflowRow, error) {
	p.authorityMu.Lock()
	defer p.authorityMu.Unlock()
	var empty strictWorkflowRow
	if err := p.requireStrictWorkflowAuthorityLocked(ctx); err != nil {
		return empty, err
	}
	source := claim.source
	if next.ID != source.instance.ID || next.WorkflowType != source.instance.WorkflowType || next.PreviousState != claim.from || next.CurrentState != claim.to || !next.StartTime.Equal(source.instance.StartTime) {
		return empty, fmt.Errorf("strict completion identity changed")
	}
	values, err := p.workflowInstanceValues(next)
	if err != nil {
		return empty, err
	}
	digest, err := strictDigest(values)
	if err != nil {
		return empty, err
	}
	revision := source.revision + 1
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, fmt.Errorf("begin strict finish: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := p.strictRequireMarker(ctx, tx); err != nil {
		return empty, err
	}
	if err := strictGraph(ctx, tx, next.WorkflowType, claim.graph); err != nil {
		return empty, err
	}
	current, err := p.readStrictRow(ctx, tx, next.ID)
	if err != nil {
		return empty, err
	}
	if !current.pending || current.revision != source.revision || current.digest != source.digest || current.graph != claim.graph {
		return empty, fmt.Errorf("strict completion source changed")
	}
	result, err := tx.ExecContext(ctx, `UPDATE workflow_authority_claims SET status='committed',next_digest=?,next_revision=?
 WHERE token=? AND instance_id=? AND source_revision=? AND graph_digest=? AND edge=? AND from_state=? AND to_state=? AND source_digest=? AND status='pending'`,
		digest, revision, claim.token, next.ID, source.revision, claim.graph, claim.edge, claim.from, claim.to, source.digest)
	if err := requireInstanceWrite(result, err); err != nil {
		return empty, fmt.Errorf("strict completion receipt refused: %w", err)
	}
	result, err = tx.ExecContext(ctx, `UPDATE workflow_instances SET current_state=?,previous_state=?,data=?,last_updated=?,completed=?,error_msg=? WHERE id=?`,
		values[2], values[3], values[4], values[6], values[7], values[8], next.ID)
	if err := requireInstanceWrite(result, err); err != nil {
		return empty, fmt.Errorf("strict completion write refused: %w", err)
	}
	result, err = tx.ExecContext(ctx, `UPDATE workflow_authority_revisions SET revision=?,row_digest=? WHERE instance_id=? AND revision=? AND row_digest=? AND graph_digest=?`,
		revision, digest, next.ID, source.revision, source.digest, claim.graph)
	if err := requireInstanceWrite(result, err); err != nil {
		return empty, fmt.Errorf("strict revision write refused: %w", err)
	}
	commitErr := tx.Commit()
	// Verify exact attempted bytes and immutable receipt, including a failed
	// commit acknowledgement. Never encode/encrypt the attempted row again.
	readTx, err := p.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return empty, fmt.Errorf("strict completion requires reconciliation: %w", errors.Join(commitErr, err))
	}
	defer func() { _ = readTx.Rollback() }()
	if err := p.strictRequireMarker(ctx, readTx); err != nil {
		return empty, err
	}
	var seenDigest string
	var seenRevision int64
	err = readTx.QueryRowContext(ctx, `SELECT next_digest,next_revision FROM workflow_authority_claims WHERE token=? AND instance_id=? AND source_revision=? AND graph_digest=? AND edge=? AND from_state=? AND to_state=? AND source_digest=? AND status='committed'`,
		claim.token, next.ID, source.revision, claim.graph, claim.edge, claim.from, claim.to, source.digest).Scan(&seenDigest, &seenRevision)
	if err != nil {
		return empty, fmt.Errorf("strict completion receipt unconfirmed: %w", errors.Join(commitErr, err))
	}
	if seenDigest != digest || seenRevision != revision {
		return empty, fmt.Errorf("strict completion receipt identity mismatch")
	}
	latest, err := p.readStrictRow(ctx, readTx, next.ID)
	if err != nil {
		return empty, err
	}
	if latest.revision != revision || latest.digest != digest || latest.graph != claim.graph || latest.pending {
		return empty, fmt.Errorf("strict completion committed but canonical revision advanced; fresh reconciliation required")
	}
	if err := readTx.Commit(); err != nil {
		return empty, fmt.Errorf("strict completion readback uncertain: %w", err)
	}
	return latest, nil
}

func authoritySchemaCount(ctx context.Context, q authorityQuery) (int, error) {
	var count int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE (type='table' AND name IN ('workflow_authority','workflow_authority_graphs','workflow_authority_revisions','workflow_authority_claims')) OR (type='index' AND name='workflow_authority_pending')`).Scan(&count); err != nil {
		return 0, fmt.Errorf("inspect workflow authority schema: %w", err)
	}
	return count, nil
}

// Canonicalize only formatting and SQLite's documented removal of IF NOT EXISTS
// from the exact static DDL. Alternate constraints, defaults, keys and indexes
// are not equivalent authority, even if the object names match.
func canonicalAuthorityDDL(sqlText string) string {
	normalized := strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(sqlText), ";")), " ")
	for _, prefix := range []string{"CREATE TABLE ", "CREATE UNIQUE INDEX "} {
		if strings.HasPrefix(normalized, prefix+"IF NOT EXISTS ") {
			return prefix + strings.TrimPrefix(normalized, prefix+"IF NOT EXISTS ")
		}
	}
	return normalized
}
func requireAuthoritySchema(ctx context.Context, q authorityQuery) error {
	count, err := authoritySchemaCount(ctx, q)
	if err != nil {
		return err
	}
	if count != 5 {
		return fmt.Errorf("partial workflow authority schema refused")
	}
	objects := []struct{ kind, name, table string }{
		{"table", "workflow_authority", "workflow_authority"},
		{"table", "workflow_authority_graphs", "workflow_authority_graphs"},
		{"table", "workflow_authority_revisions", "workflow_authority_revisions"},
		{"table", "workflow_authority_claims", "workflow_authority_claims"},
		{"index", "workflow_authority_pending", "workflow_authority_claims"},
	}
	statements := strings.Split(strings.TrimSuffix(strictSchema, ";"), ";")
	if len(statements) != len(objects) {
		return fmt.Errorf("invalid built-in workflow authority schema")
	}
	for i, obj := range objects {
		var actual string
		if err := q.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type=? AND name=? AND tbl_name=?", obj.kind, obj.name, obj.table).Scan(&actual); err != nil {
			return fmt.Errorf("inspect workflow authority object %s: %w", obj.name, err)
		}
		if canonicalAuthorityDDL(actual) != canonicalAuthorityDDL(statements[i]) {
			return fmt.Errorf("workflow authority object %s definition changed", obj.name)
		}
	}
	return nil
}

func (p *PersistenceStore) ensureAuthoritySchema() error {
	ctx := context.Background()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin workflow authority schema: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	count, err := authoritySchemaCount(ctx, tx)
	if err != nil {
		return err
	}
	if count != 0 && count != 5 {
		return fmt.Errorf("partial workflow authority schema refused")
	}
	if count == 0 {
		for _, stmt := range strings.Split(strictSchema, ";") {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("create workflow authority schema: %w", err)
			}
		}
	}
	if err := requireAuthoritySchema(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("workflow authority schema commit uncertain: %w", err)
	}
	return nil
}

func (p *PersistenceStore) admitStrictCallback(ctx context.Context) error {
	p.authorityMu.Lock()
	defer p.authorityMu.Unlock()
	return p.requireStrictWorkflowAuthorityLocked(ctx)
}

// Persist only an authenticated ciphertext of a fixed nonsecret sentinel to
// reject inconsistent encryption settings across independently opened stores.
const strictEncryptionSentinel = "workflow-authority-v1"

func (p *PersistenceStore) newAuthorityEncryptionCheck() (string, error) {
	if p.encryptor == nil || !p.encryptor.Enabled() {
		return "", nil
	}
	return p.encryptor.EncryptValue(strictEncryptionSentinel)
}
func (p *PersistenceStore) verifyAuthorityEncryption(ctx context.Context, q authorityQuery) error {
	var cipher string
	if err := q.QueryRowContext(ctx, "SELECT encryption_check FROM workflow_authority WHERE singleton=1").Scan(&cipher); err != nil {
		return fmt.Errorf("read workflow encryption authority: %w", err)
	}
	enabled := p.encryptor != nil && p.encryptor.Enabled()
	if !enabled && cipher == "" {
		return nil
	}
	if !enabled || !strings.HasPrefix(cipher, encryptedPrefix) {
		return fmt.Errorf("workflow encryption authority does not match")
	}
	plain, err := p.encryptor.DecryptValue(cipher)
	if err != nil || plain != strictEncryptionSentinel {
		return fmt.Errorf("workflow encryption authority does not match")
	}
	return nil
}

// Caller holds authorityMu across this transaction and readback. No legacy
// read API serves marked rows or mistakes unknown authority for an empty store.
func (p *PersistenceStore) beginLegacyWorkflowRead(ctx context.Context) (*sql.Tx, error) {
	if p.authorityStrict || p.authorityFault || p.db == nil {
		return nil, fmt.Errorf("legacy workflow read authority unavailable")
	}
	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin legacy workflow read: %w", err)
	}
	if err := requireAuthoritySchema(ctx, tx); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	marked, err := strictMarker(ctx, tx)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if marked {
		_ = tx.Rollback()
		return nil, fmt.Errorf("legacy workflow read refused by strict authority")
	}
	return tx, nil
}
