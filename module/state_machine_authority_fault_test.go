package module

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// The fault wrapper delegates each transaction to an actual modernc SQLite
// connection. It only changes the next Commit acknowledgement in the test.
type authorityFaultConnector struct {
	path        string
	mode        atomic.Int32
	afterCommit func() error
}

func (c *authorityFaultConnector) Driver() driver.Driver { return &sqlite.Driver{} }
func (c *authorityFaultConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.path)
	if err != nil {
		return nil, err
	}
	return &authorityFaultConn{Conn: conn, owner: c}, nil
}

type authorityFaultConn struct {
	driver.Conn
	owner *authorityFaultConnector
}

func (c *authorityFaultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &authorityFaultTx{Tx: tx, owner: c.owner}, nil
}

type authorityFaultTx struct {
	driver.Tx
	owner *authorityFaultConnector
}

var errAuthorityLostACK = errors.New("synthetic acknowledgement lost")

func (t *authorityFaultTx) Commit() error {
	mode := t.owner.mode.Swap(0)
	if mode == 1 {
		if err := t.Tx.Rollback(); err != nil {
			return err
		}
		return errAuthorityLostACK
	}
	if err := t.Tx.Commit(); err != nil {
		return err
	}
	if mode == 2 {
		return errAuthorityLostACK
	}
	if mode == 3 && t.owner.afterCommit != nil {
		return t.owner.afterCommit()
	}
	return nil
}
func openFaultStrictFixture(t *testing.T, path string) (*PersistenceStore, *authorityFaultConnector) {
	t.Helper()
	connector := &authorityFaultConnector{path: path}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	p := NewPersistenceStore("fault-authority", "database")
	p.SetDB(db)
	p.SetEncryptor(nil)
	if err := p.migrate(); err != nil {
		t.Fatal(err)
	}
	if err := p.EnableStrictWorkflowAuthority(t.Context()); err != nil {
		t.Fatal(err)
	}
	return p, connector
}

func TestStrictWorkflowAuthorityCommitAcknowledgement(t *testing.T) {
	for _, phase := range []string{"claim", "finish"} {
		for _, mode := range []int32{1, 2} {
			t.Run(fmt.Sprintf("%s/%d", phase, mode), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "authority.sqlite")
				p, c := openFaultStrictFixture(t, path)
				e := strictEngine(t, p)
				if _, err := e.CreateWorkflow("order-workflow", "id", nil); err != nil {
					t.Fatal(err)
				}
				var effects int
				e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error {
					effects++
					if phase == "finish" {
						c.mode.Store(mode)
					}
					return nil
				}))
				if phase == "claim" {
					c.mode.Store(mode)
				}
				err := e.TriggerTransition(t.Context(), "id", "process", nil)
				wantSuccess := phase == "finish" && mode == 2
				if (err == nil) != wantSuccess {
					t.Fatalf("wrong acknowledgement result: %v", err)
				}
				wantEffects := 0
				if phase == "finish" {
					wantEffects = 1
				}
				if effects != wantEffects || c.mode.Load() != 0 {
					t.Fatalf("effect count %d / fault not consumed", effects)
				}
				rows, err := observeStrictRows(p, "order-workflow")
				if err != nil || len(rows) != 1 {
					t.Fatalf("canonical row: %v", err)
				}
				wantState := "new"
				if wantSuccess {
					wantState = "processing"
				}
				if rows[0].CurrentState != wantState {
					t.Fatalf("canonical state %s want %s", rows[0].CurrentState, wantState)
				}
				var pending, committed int
				if err := p.db.QueryRow("SELECT count(*) FILTER(WHERE status='pending'), count(*) FILTER(WHERE status='committed') FROM workflow_authority_claims").Scan(&pending, &committed); err != nil {
					t.Fatal(err)
				}
				wantPending, wantCommitted := 0, 0
				if wantSuccess {
					wantCommitted = 1
				} else if phase == "finish" || mode == 2 {
					wantPending = 1
				}
				if pending != wantPending || committed != wantCommitted {
					t.Fatalf("receipt counts pending=%d committed=%d", pending, committed)
				}
				local, err := e.GetInstance("id")
				if err != nil || local.CurrentState != wantState {
					t.Fatalf("unverified local publication: %+v %v", local, err)
				}
				if !wantSuccess {
					if err := e.TriggerTransition(t.Context(), "id", "process", nil); err == nil || effects != wantEffects {
						t.Fatal("uncertain attempt replayed")
					}
				}
			})
		}
	}
}

func TestStrictWorkflowAuthorityLaterCanonicalRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authority.sqlite")
	p, c := openFaultStrictFixture(t, path)
	a := strictEngine(t, p)
	b := strictEngine(t, openStrictFixture(t, path, true))
	if _, err := a.CreateWorkflow("order-workflow", "id", nil); err != nil {
		t.Fatal(err)
	}
	c.afterCommit = func() error {
		if err := b.LoadAllPersistedInstances(); err != nil {
			return err
		}
		return b.TriggerTransition(t.Context(), "id", "ship", nil)
	}
	a.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { c.mode.Store(3); return nil }))
	if err := a.TriggerTransition(t.Context(), "id", "process", nil); err == nil {
		t.Fatal("old completion returned current authority after successor")
	}
	canonical, err := observeStrictRows(p, "order-workflow")
	if err != nil || len(canonical) != 1 || canonical[0].CurrentState != "shipped" {
		t.Fatalf("successor missing: %+v %v", canonical, err)
	}
	local, err := a.GetInstance("id")
	if err != nil || local.CurrentState != "new" {
		t.Fatalf("stale completion published: %+v %v", local, err)
	}
	var count int
	if err := p.db.QueryRow("SELECT count(*) FROM workflow_authority_claims WHERE status='committed'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("immutable receipts %d %v", count, err)
	}
}

func TestStrictWorkflowAuthoritySetterAndInputRefusal(t *testing.T) {
	for _, mutation := range []string{"engine-store", "store-db", "store-encryptor"} {
		t.Run(mutation, func(t *testing.T) {
			p := openStrictFixture(t, filepath.Join(t.TempDir(), "authority.sqlite"), true)
			e := strictEngine(t, p)
			if _, err := e.CreateWorkflow("order-workflow", "id", nil); err != nil {
				t.Fatal(err)
			}
			effects := 0
			e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error {
				effects++
				switch mutation {
				case "engine-store":
					e.SetPersistence(nil)
				case "store-db":
					p.SetDB(nil)
				case "store-encryptor":
					p.SetEncryptor(NewFieldEncryptor("synthetic"))
				}
				return nil
			}))
			if err := e.TriggerTransition(t.Context(), "id", "process", nil); err == nil || effects != 1 {
				t.Fatal("incompatible setter allowed finish")
			}
			rows, err := observeStrictRows(p, "order-workflow")
			if err != nil || len(rows) != 1 || rows[0].CurrentState != "new" {
				t.Fatalf("canonical source lost %+v %v", rows, err)
			}
			if err := e.TriggerTransition(t.Context(), "id", "process", nil); err == nil || effects != 1 {
				t.Fatal("incompatible setter enabled fallback")
			}
		})
	}
	t.Run("invalid-input-and-auto-definition", func(t *testing.T) {
		p := openStrictFixture(t, filepath.Join(t.TempDir(), "authority.sqlite"), true)
		e := strictEngine(t, p)
		auto := newTestDefinition()
		auto.Transitions["ship"].AutoTransform = true
		if err := e.RegisterDefinition(auto); err == nil {
			t.Fatal("unqualified automatic transition accepted")
		}
		if _, err := e.CreateWorkflow("order-workflow", "id", nil); err != nil {
			t.Fatal(err)
		}
		effects := 0
		e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effects++; return nil }))
		cyclic := map[string]any{}
		cyclic["self"] = cyclic
		for _, data := range []map[string]any{{"invalid": func() {}}, cyclic} {
			if err := e.TriggerTransition(t.Context(), "id", "process", data); err == nil || effects != 0 {
				t.Fatal("unsupported input admitted")
			}
		}
		if err := e.TriggerTransition(t.Context(), "id", "process", nil); err != nil || effects != 1 {
			t.Fatalf("refusal poisoned valid edge: %v", err)
		}
	})
}

func TestStrictWorkflowAuthorityEncryptedReceipt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authority.sqlite")
	connector := &authorityFaultConnector{path: path}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	p := NewPersistenceStore("encrypted-authority", "database")
	p.SetDB(db)
	p.SetEncryptor(NewFieldEncryptor("synthetic-key"))
	if err := p.migrate(); err != nil {
		t.Fatal(err)
	}
	if err := p.EnableStrictWorkflowAuthority(t.Context()); err != nil {
		t.Fatal(err)
	}
	e := strictEngine(t, p)
	if _, err := e.CreateWorkflow("order-workflow", "id", map[string]any{"email": "synthetic@example.invalid"}); err != nil {
		t.Fatal(err)
	}
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { connector.mode.Store(2); return nil }))
	if err := e.TriggerTransition(t.Context(), "id", "process", nil); err != nil {
		t.Fatal(err)
	}
	var stored, committedDigest, canonicalDigest string
	if err := db.QueryRow("SELECT data FROM workflow_instances WHERE id='id'").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "synthetic@example.invalid") || !strings.Contains(stored, encryptedPrefix) {
		t.Fatal("encrypted row plaintext custody failed")
	}
	if err := db.QueryRow("SELECT next_digest FROM workflow_authority_claims WHERE instance_id='id' AND status='committed'").Scan(&committedDigest); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT row_digest FROM workflow_authority_revisions WHERE instance_id='id'").Scan(&canonicalDigest); err != nil {
		t.Fatal(err)
	}
	if committedDigest == "" || committedDigest != canonicalDigest {
		t.Fatal("ciphertext receipt does not match exact attempted row")
	}
	other := openStrictFixture(t, path, false)
	if err := other.EnableStrictWorkflowAuthority(t.Context()); err == nil {
		t.Fatal("disabled encryption opened encrypted authority")
	}
	other.SetEncryptor(NewFieldEncryptor("different-synthetic-key"))
	if err := other.EnableStrictWorkflowAuthority(t.Context()); err == nil {
		t.Fatal("wrong encryption key opened authority")
	}
	other.SetEncryptor(NewFieldEncryptor("synthetic-key"))
	if err := other.EnableStrictWorkflowAuthority(t.Context()); err != nil {
		t.Fatal(err)
	}
	reopened := strictEngine(t, other)
	if err := reopened.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	got, err := reopened.GetInstance("id")
	if err != nil || got.CurrentState != "processing" || got.Data["email"] != "synthetic@example.invalid" {
		t.Fatalf("wrong encrypted readback %+v %v", got, err)
	}
}

// A wrong opaque claim cannot commit even if source/target and revision agree.
func TestStrictWorkflowAuthorityWrongClaimAndPartialSchema(t *testing.T) {
	t.Run("wrong-claim", func(t *testing.T) {
		p := openStrictFixture(t, filepath.Join(t.TempDir(), "authority.sqlite"), true)
		e := strictEngine(t, p)
		if _, err := e.CreateWorkflow("order-workflow", "id", nil); err != nil {
			t.Fatal(err)
		}
		def := e.definitions["order-workflow"]
		claim, err := p.claimStrictWorkflow(t.Context(), "id", "process", def, e.authorityGraphs[def.Name], 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		next := *claim.source.instance
		next.PreviousState = claim.from
		next.CurrentState = claim.to
		wrong := claim
		wrong.token += "foreign"
		if _, err := p.finishStrictWorkflow(t.Context(), wrong, &next); err == nil {
			t.Fatal("foreign opaque receipt committed")
		}
		var status string
		if err := p.db.QueryRow("SELECT status FROM workflow_authority_claims WHERE token=?", claim.token).Scan(&status); err != nil || status != "pending" {
			t.Fatalf("owned pending receipt changed: %s %v", status, err)
		}
		if _, err := p.finishStrictWorkflow(t.Context(), claim, &next); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("partial-schema", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "authority.sqlite")
		p := openStrictFixture(t, path, true)
		e := strictEngine(t, p)
		if _, err := e.CreateWorkflow("order-workflow", "id", nil); err != nil {
			t.Fatal(err)
		}
		effects := 0
		e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effects++; return nil }))
		// Synthetic corruption only: the supported production APIs have no marker
		// removal or schema repair path.
		if _, err := p.db.Exec("DROP INDEX workflow_authority_pending"); err != nil {
			t.Fatal(err)
		}
		if err := p.ensureAuthoritySchema(); err == nil {
			t.Fatal("partial authority schema silently recreated")
		}
		if err := p.EnableStrictWorkflowAuthority(t.Context()); err == nil {
			t.Fatal("explicit enable accepted partial authority schema")
		}
		if err := e.TriggerTransition(t.Context(), "id", "process", nil); err == nil || effects != 0 {
			t.Fatal("partial authority admitted hook")
		}
		if _, err := p.db.Exec("CREATE INDEX workflow_authority_pending ON workflow_authority_claims(instance_id)"); err != nil {
			t.Fatal(err)
		}
		if err := p.EnableStrictWorkflowAuthority(t.Context()); err == nil {
			t.Fatal("wrong index identity accepted")
		}
		if err := e.TriggerTransition(t.Context(), "id", "process", nil); err == nil || effects != 0 {
			t.Fatal("wrong index admitted hook")
		}
	})
}

func requireLegacyReadRefusal(t *testing.T, p *PersistenceStore) {
	t.Helper()
	if rows, err := p.LoadWorkflowInstances("order-workflow"); err == nil || rows != nil {
		t.Fatal("legacy row read returned marked or unknown authority")
	}
	if ids, err := p.LoadPendingWorkflowRecoveryIDs(); err == nil || ids != nil {
		t.Fatal("legacy pending read returned marked or unknown authority")
	}
}

func TestStrictWorkflowAuthorityExactSchemaAndSingleton(t *testing.T) {
	variants := []struct {
		name     string
		index    int
		from, to string
	}{
		{"marker-check", 0, " CHECK(singleton=1)", ""},
		{"graph-primary-key", 1, "workflow_type TEXT PRIMARY KEY", "workflow_type TEXT NOT NULL"},
		{"revision-check", 2, " CHECK(revision>0)", ""},
		{"claim-status-check", 3, " CHECK(status IN ('pending','committed'))", ""},
		{"claim-default", 3, "next_revision INTEGER NOT NULL DEFAULT 0", "next_revision INTEGER NOT NULL DEFAULT 1"},
	}
	tables := []string{"workflow_authority", "workflow_authority_graphs", "workflow_authority_revisions", "workflow_authority_claims"}
	ddl := strings.Split(strings.TrimSuffix(strictSchema, ";"), ";")
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "authority.sqlite")
			p := openStrictFixture(t, path, true)
			e := strictEngine(t, p)
			if _, err := e.CreateWorkflow("order-workflow", "id", nil); err != nil {
				t.Fatal(err)
			}
			unopened := openStrictFixture(t, path, false)
			effects := 0
			e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effects++; return nil }))
			table := tables[v.index]
			replacement := strings.Replace(ddl[v.index], v.from, v.to, 1)
			if replacement == ddl[v.index] {
				t.Fatal("wrong-schema fixture not constructed")
			}
			// Real temporary SQLite DDL, preserving the actual previous rows. The
			// object count and spellings remain correct, but the constraint differs.
			tx, err := p.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			// Fixed test-only table names selected from constants above, not user input.
			for _, stmt := range []string{
				"ALTER TABLE " + table + " RENAME TO old_authority_fixture",
				replacement,
				"INSERT INTO " + table + " SELECT * FROM old_authority_fixture",
				"DROP TABLE old_authority_fixture",
			} {
				if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
					t.Fatal(err)
				}
			}
			if v.index == 3 {
				if _, err := tx.ExecContext(t.Context(), ddl[4]); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if count, err := authoritySchemaCount(t.Context(), p.db); err != nil || count != 5 {
				t.Fatalf("need same five named objects: %d %v", count, err)
			}
			if err := p.EnableStrictWorkflowAuthority(t.Context()); err == nil {
				t.Fatal("wrong table schema accepted by explicit enable")
			}
			if err := unopened.EnableStrictWorkflowAuthority(t.Context()); err == nil {
				t.Fatal("wrong table schema accepted by reopening store")
			}
			if err := p.ensureAuthoritySchema(); err == nil {
				t.Fatal("wrong table schema silently repaired")
			}
			if err := e.TriggerTransition(t.Context(), "id", "process", nil); err == nil || effects != 0 {
				t.Fatal("wrong table schema admitted real callback")
			}
			requireLegacyReadRefusal(t, p)
			requireLegacyReadRefusal(t, unopened)
			rows, err := observeStrictRows(p, "order-workflow")
			if err != nil || len(rows) != 1 || rows[0].CurrentState != "new" {
				t.Fatalf("wrong schema changed canonical row: %+v %v", rows, err)
			}
		})
	}
	for _, removeOriginal := range []bool{false, true} {
		t.Run(fmt.Sprintf("singleton/remove-original=%t", removeOriginal), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "authority.sqlite")
			p := openStrictFixture(t, path, true)
			e := strictEngine(t, p)
			if _, err := e.CreateWorkflow("order-workflow", "id", nil); err != nil {
				t.Fatal(err)
			}
			unopened := openStrictFixture(t, path, false)
			// Inject corrupt cardinality without replacing any schema object.
			if _, err := p.db.Exec("PRAGMA ignore_check_constraints=ON"); err != nil {
				t.Fatal(err)
			}
			if _, err := p.db.Exec("INSERT INTO workflow_authority(singleton,version,encryption_check) VALUES(2,1,'')"); err != nil {
				t.Fatal(err)
			}
			if removeOriginal {
				if _, err := p.db.Exec("DELETE FROM workflow_authority WHERE singleton=1"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := p.db.Exec("PRAGMA ignore_check_constraints=OFF"); err != nil {
				t.Fatal(err)
			}
			if err := requireAuthoritySchema(t.Context(), p.db); err != nil {
				t.Fatalf("fixture must retain exact schema: %v", err)
			}
			if err := p.EnableStrictWorkflowAuthority(t.Context()); err == nil {
				t.Fatal("wrong marker cardinality/identity accepted")
			}
			if err := unopened.EnableStrictWorkflowAuthority(t.Context()); err == nil {
				t.Fatal("wrong singleton accepted on reopen")
			}
			effects := 0
			e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effects++; return nil }))
			if err := e.TriggerTransition(t.Context(), "id", "process", nil); err == nil || effects != 0 {
				t.Fatal("wrong singleton admitted real callback")
			}
			requireLegacyReadRefusal(t, p)
			requireLegacyReadRefusal(t, unopened)
		})
	}
}

func TestStrictWorkflowAuthorityLegacyReadCustody(t *testing.T) {
	t.Run("unmarked", func(t *testing.T) {
		p := openStrictFixture(t, filepath.Join(t.TempDir(), "authority.sqlite"), false)
		e := strictEngine(t, p)
		if _, err := e.CreateWorkflow("order-workflow", "id", nil); err != nil {
			t.Fatal(err)
		}
		rows, err := p.LoadWorkflowInstances("order-workflow")
		if err != nil || len(rows) != 1 || rows[0].CurrentState != "new" {
			t.Fatalf("legacy canonical control %+v %v", rows, err)
		}
		ids, err := p.LoadPendingWorkflowRecoveryIDs()
		if err != nil || len(ids) != 0 {
			t.Fatalf("legacy empty recovery control %+v %v", ids, err)
		}
	})
	t.Run("marked-pending-and-corrupt-row", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "authority.sqlite")
		p := openStrictFixture(t, path, true)
		e := strictEngine(t, p)
		if _, err := e.CreateWorkflow("order-workflow", "id", nil); err != nil {
			t.Fatal(err)
		}
		legacy := openStrictFixture(t, path, false)
		requireLegacyReadRefusal(t, p)
		requireLegacyReadRefusal(t, legacy)
		e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { return errAuthorityLostACK }))
		if err := e.TriggerTransition(t.Context(), "id", "process", nil); !errors.Is(err, errAuthorityLostACK) {
			t.Fatalf("pending effect fixture %v", err)
		}
		requireLegacyReadRefusal(t, p)
		requireLegacyReadRefusal(t, legacy)
		fresh := strictEngine(t, openStrictFixture(t, path, true))
		if err := fresh.LoadAllPersistedInstances(); err != nil {
			t.Fatal(err)
		}
		got, err := fresh.GetInstance("id")
		if err != nil || got.CurrentState != "new" {
			t.Fatalf("validated pending snapshot %+v %v", got, err)
		}
		if _, err := p.db.Exec("UPDATE workflow_instances SET data='{\"foreign\":true}' WHERE id='id'"); err != nil {
			t.Fatal(err)
		}
		requireLegacyReadRefusal(t, p)
		requireLegacyReadRefusal(t, legacy)
		corrupt := strictEngine(t, openStrictFixture(t, path, true))
		if err := corrupt.LoadAllPersistedInstances(); err == nil {
			t.Fatal("corrupt row digest published")
		}
	})
	t.Run("unknown-marker", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "authority.sqlite")
		p := openStrictFixture(t, path, true)
		legacy := openStrictFixture(t, path, false)
		if _, err := p.db.Exec("UPDATE workflow_authority SET version=99"); err != nil {
			t.Fatal(err)
		}
		requireLegacyReadRefusal(t, p)
		requireLegacyReadRefusal(t, legacy)
		if err := legacy.EnableStrictWorkflowAuthority(t.Context()); err == nil {
			t.Fatal("unknown marker opened")
		}
	})
	t.Run("partial-schema", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "authority.sqlite")
		p := openStrictFixture(t, path, true)
		legacy := openStrictFixture(t, path, false)
		if _, err := p.db.Exec("DROP INDEX workflow_authority_pending"); err != nil {
			t.Fatal(err)
		}
		requireLegacyReadRefusal(t, p)
		requireLegacyReadRefusal(t, legacy)
		if err := legacy.EnableStrictWorkflowAuthority(t.Context()); err == nil {
			t.Fatal("partial schema opened")
		}
	})
	t.Run("unmarked-wrong-schema", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "authority.sqlite")
		p := openStrictFixture(t, path, false)
		if _, err := p.db.Exec("DROP TABLE workflow_authority_graphs"); err != nil {
			t.Fatal(err)
		}
		if _, err := p.db.Exec("CREATE TABLE workflow_authority_graphs (workflow_type TEXT NOT NULL,digest TEXT NOT NULL)"); err != nil {
			t.Fatal(err)
		}
		if err := p.EnableStrictWorkflowAuthority(t.Context()); err == nil {
			t.Fatal("initial strict enable accepted wrong empty schema")
		}
		requireLegacyReadRefusal(t, p)
		if err := p.ensureAuthoritySchema(); err == nil {
			t.Fatal("initial malformed schema repaired")
		}
	})
}

func requirePendingStrictSource(t *testing.T, p *PersistenceStore) {
	t.Helper()
	rows, err := observeStrictRows(p, "order-workflow")
	if err != nil || len(rows) != 1 || rows[0].CurrentState != "new" {
		t.Fatalf("pending source changed: %+v %v", rows, err)
	}
	var pending, committed int
	if err := p.db.QueryRow("SELECT count(*) FILTER(WHERE status='pending'),count(*) FILTER(WHERE status='committed') FROM workflow_authority_claims WHERE instance_id='id'").Scan(&pending, &committed); err != nil || pending != 1 || committed != 0 {
		t.Fatalf("pending custody count %d committed %d: %v", pending, committed, err)
	}
}

func TestStrictWorkflowAuthorityCancellationBeforeAdmission(t *testing.T) {
	for _, cancelAfterCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("after-claim-commit=%t", cancelAfterCommit), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "authority.sqlite")
			p, c := openFaultStrictFixture(t, path)
			a := strictEngine(t, p)
			other := openStrictFixture(t, path, true)
			b := strictEngine(t, other)
			if _, err := a.CreateWorkflow("order-workflow", "id", nil); err != nil {
				t.Fatal(err)
			}
			if err := b.LoadAllPersistedInstances(); err != nil {
				t.Fatal(err)
			}
			watchdog, stop := context.WithTimeout(t.Context(), 7*time.Second)
			defer stop()
			ctx, cancel := context.WithCancel(watchdog)
			defer cancel()
			effectsA, effectsB := 0, 0
			a.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effectsA++; return nil }))
			b.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effectsB++; return nil }))
			if cancelAfterCommit {
				c.afterCommit = func() error { cancel(); return nil }
				c.mode.Store(3)
			} else {
				cancel()
			}
			if err := a.TriggerTransition(ctx, "id", "process", nil); err == nil || effectsA != 0 {
				t.Fatalf("canceled request admitted callback: %v effects %d", err, effectsA)
			}
			if cancelAfterCommit {
				if c.mode.Load() != 0 {
					t.Fatal("commit cancellation seam was not reached")
				}
				requirePendingStrictSource(t, other)
				if err := b.TriggerTransition(watchdog, "id", "cancel", nil); err == nil || effectsB != 0 || watchdog.Err() != nil {
					t.Fatal("durable pending cancellation replayed or timed out")
				}
				fresh := strictEngine(t, openStrictFixture(t, path, true))
				if err := fresh.LoadAllPersistedInstances(); err != nil {
					t.Fatal(err)
				}
				fresh.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effectsB++; return nil }))
				if err := fresh.TriggerTransition(watchdog, "id", "process", nil); err == nil || effectsB != 0 {
					t.Fatal("pending cancellation replayed on reopen")
				}
			} else {
				var count int
				if err := other.db.QueryRow("SELECT count(*) FROM workflow_authority_claims").Scan(&count); err != nil || count != 0 {
					t.Fatalf("pre-canceled request claimed row: %d %v", count, err)
				}
				if err := b.TriggerTransition(watchdog, "id", "cancel", nil); err != nil || effectsB != 1 {
					t.Fatalf("known no-admission blocked valid competitor: %v", err)
				}
			}
		})
	}
}

func TestStrictWorkflowAuthorityCancellationOrPanicAfterHook(t *testing.T) {
	for _, panicAfterHook := range []bool{false, true} {
		t.Run(fmt.Sprintf("panic=%t", panicAfterHook), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "authority.sqlite")
			a := strictEngine(t, openStrictFixture(t, path, true))
			other := openStrictFixture(t, path, true)
			b := strictEngine(t, other)
			if _, err := a.CreateWorkflow("order-workflow", "id", nil); err != nil {
				t.Fatal(err)
			}
			if err := b.LoadAllPersistedInstances(); err != nil {
				t.Fatal(err)
			}
			watchdog, stop := context.WithTimeout(t.Context(), 7*time.Second)
			defer stop()
			ctx, cancel := context.WithCancel(watchdog)
			defer cancel()
			entered, release := make(chan struct{}), make(chan struct{})
			var effectsA, effectsB atomic.Int32
			sentinel := errors.New("synthetic hook panic")
			a.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error {
				effectsA.Add(1)
				close(entered)
				select {
				case <-release:
					if panicAfterHook {
						panic(sentinel)
					}
				case <-ctx.Done():
				}
				return nil
			}))
			b.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effectsB.Add(1); return nil }))
			type outcome struct {
				err        error
				panicValue any
			}
			done := make(chan outcome, 1)
			received := false
			defer func() {
				cancel()
				if received {
					return
				}
				cleanup := time.NewTimer(time.Second)
				defer cleanup.Stop()
				select {
				case <-done:
				case <-cleanup.C:
					t.Error("callback goroutine did not exit after fixture cancellation")
				}
			}()
			go func() {
				var result outcome
				// Recover only in the fixture goroutine, so production must not swallow
				// the original hook panic or turn it into successful completion.
				defer func() { result.panicValue = recover(); done <- result }()
				result.err = a.TriggerTransition(ctx, "id", "process", nil)
			}()
			select {
			case <-entered:
			case result := <-done:
				received = true
				t.Fatalf("hook not admitted: %+v", result)
			case <-watchdog.Done():
				t.Fatal("hook admission watchdog")
			}
			requirePendingStrictSource(t, other)
			if err := b.TriggerTransition(watchdog, "id", "cancel", nil); err == nil || effectsB.Load() != 0 || watchdog.Err() != nil {
				t.Fatal("competitor admitted or blocked while callback held")
			}
			if panicAfterHook {
				close(release)
			} else {
				cancel()
			}
			var result outcome
			select {
			case result = <-done:
				received = true
			case <-watchdog.Done():
				t.Fatal("callback exit watchdog")
			}
			if panicAfterHook {
				if result.panicValue != sentinel {
					t.Fatalf("original panic not propagated: %+v", result)
				}
			} else if !errors.Is(result.err, context.Canceled) || result.panicValue != nil {
				t.Fatalf("cancellation not preserved: %+v", result)
			}
			requirePendingStrictSource(t, other)
			fresh := strictEngine(t, openStrictFixture(t, path, true))
			if err := fresh.LoadAllPersistedInstances(); err != nil {
				t.Fatal(err)
			}
			fresh.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effectsB.Add(1); return nil }))
			if err := fresh.TriggerTransition(watchdog, "id", "process", nil); err == nil || effectsA.Load() != 1 || effectsB.Load() != 0 {
				t.Fatal("uncertain effect replayed on reopen")
			}
		})
	}
}
