package workflow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	pluginpipeline "github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
	pluginstorage "github.com/GoCodeAlone/workflow/plugins/storage"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Follow the existing live PostgreSQL IaC fixture contract: one disposable
// database, a unique schema per test, a separate observing connection, and
// bounded cleanup restricted to that schema.
type queryContractFixture struct {
	ctx         context.Context
	dsn         string
	application string
	observer    *pgx.Conn
}

func newQueryContractFixture(t *testing.T) queryContractFixture {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_URL")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_URL requires a disposable PostgreSQL database")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatal("POSTGRES_TEST_URL must be a PostgreSQL URL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	t.Cleanup(cancel)
	observer, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("cannot connect to disposable PostgreSQL database")
	}
	schema := "query_contract_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := observer.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		_ = observer.Close(context.Background())
		t.Fatal("cannot create isolated schema:", err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := observer.Exec(cleanup, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error("cannot drop owned schema:", err)
		}
		if err := observer.Close(cleanup); err != nil {
			t.Error("cannot close owned observer:", err)
		}
	})
	if _, err := observer.Exec(ctx, "CREATE TABLE "+quoted+".records (id text PRIMARY KEY, state text NOT NULL, payload text NOT NULL DEFAULT '', details jsonb NOT NULL DEFAULT '{}'::jsonb)"); err != nil {
		t.Fatal(err)
	}
	if _, err := observer.Exec(ctx, "INSERT INTO "+quoted+".records (id,state,payload) VALUES ('claim','pending',''),('blocked','pending',''),('failure','pending',''),('ignored','pending',''),('cached','pending','cached-value')"); err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	q.Set("search_path", schema)
	q.Set("application_name", schema)
	parsed.RawQuery = q.Encode()
	return queryContractFixture{ctx: ctx, dsn: parsed.String(), application: schema, observer: observer}
}

func queryContractState(t *testing.T, ctx context.Context, db *module.WorkflowDatabase, id, want string) {
	t.Helper()
	result, err := db.Query(ctx, "SELECT state FROM records WHERE id=$1", id)
	if err != nil || result.Count != 1 || result.Rows[0]["state"] != want {
		t.Fatalf("record %s must be %s; got %v, err=%v", id, want, result, err)
	}
}

func queryContractAffected(t *testing.T, got int64, err error) {
	t.Helper()
	if err != nil || got != 1 {
		t.Fatalf("expected one affected row, got %d, err=%v", got, err)
	}
}

func queryContractRow(t *testing.T, row map[string]any, value string) {
	t.Helper()
	details, ok := row["details"].(map[string]any)
	if row["id"] != "crud" || row["payload"] != value || !ok || details["kind"] != "synthetic" {
		t.Fatalf("unexpected returned row: %v", row)
	}
}

// Both callers race the same conditional transition. An error never counts as
// a loser: two successful statements must report exactly one winning update.
func queryContractConcurrentClaim(t *testing.T, update func() (int64, error)) {
	t.Helper()
	type outcome struct {
		count int64
		err   error
	}
	start := make(chan struct{})
	done := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			n, err := update()
			done <- outcome{n, err}
		}()
	}
	close(start)
	var total int64
	for range 2 {
		select {
		case out := <-done:
			if out.err != nil || out.count < 0 || out.count > 1 {
				t.Errorf("conditional update result: %d, %v", out.count, out.err)
			}
			total += out.count
		case <-t.Context().Done():
			t.Fatal("concurrent update exceeded test deadline")
		}
	}
	if total != 1 {
		t.Fatalf("conditional update must have one winner; got %d", total)
	}
}

// Witness a real backend blocked on the exact fixture's row before canceling.
// No sleep-based assumption about the statement's admission is sufficient.
func queryContractCancelBlocked(t *testing.T, f queryContractFixture, db *module.WorkflowDatabase, update func(context.Context) error) {
	t.Helper()
	tx, err := db.DB().BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(f.ctx, "UPDATE records SET state='owner' WHERE id='blocked'"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- update(ctx) }()
	wait, stop := context.WithTimeout(f.ctx, 5*time.Second)
	defer stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var blocked bool
		err := f.observer.QueryRow(wait, `SELECT EXISTS (
		  SELECT 1 FROM pg_stat_activity WHERE datname=current_database()
		  AND application_name=$1 AND wait_event_type='Lock')`, f.application).Scan(&blocked)
		if err != nil {
			t.Fatal("observe blocked statement:", err)
		}
		if blocked {
			break
		}
		select {
		case <-tick.C:
		case err := <-done:
			t.Fatalf("statement ended before cancellation: %v", err)
		case <-wait.Done():
			t.Fatal("did not witness actual lock wait")
		}
	}
	cancel()
	select {
	case err := <-done:
		var backend *pgconn.PgError
		if !errors.Is(err, context.Canceled) || errors.Is(err, module.ErrPostgresStatementOutcomeUnknown) || !errors.As(err, &backend) || backend.Code != "57014" {
			t.Fatalf("expected confirmed backend cancellation, got %v", err)
		}
	case <-f.ctx.Done():
		t.Fatal("canceled statement did not return while rightful owner retained lock")
	}
	// The server must have cleared the waiter before the rightful owner releases.
	var waiting bool
	if err := f.observer.QueryRow(f.ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_stat_activity WHERE datname=current_database()
		AND application_name=$1 AND wait_event_type='Lock')`, f.application).Scan(&waiting); err != nil || waiting {
		t.Fatalf("backend waiter remains at cancellation return: %v, %v", waiting, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	queryContractState(t, f.ctx, db, "blocked", "pending")
	if err := db.Ping(f.ctx); err != nil {
		t.Fatal("pool unusable after cancellation:", err)
	}
}

const queryContractPayload = "value'); DROP TABLE records; --"
const queryContractJSON = `{"kind":"synthetic"}`

type queryContractCommand struct {
	name, sql, kind string
	params          int
}

var (
	contractInsert        = queryContractCommand{"insert", "INSERT INTO records(id,state,payload,details) VALUES ($1,$2,$3,$4::jsonb) RETURNING id,payload,details", "returning", 4}
	contractOrdinal       = queryContractCommand{"ordinal", "SELECT $2::text AS second,$1::text AS first,$1::text AS repeated", "query", 2}
	contractRead          = queryContractCommand{"read", "SELECT id,payload,details FROM records WHERE id=$1", "query", 1}
	contractUpdate        = queryContractCommand{"update", "UPDATE records SET payload=$1 WHERE id=$2", "exec", 2}
	contractDelete        = queryContractCommand{"delete", "DELETE FROM records WHERE id=$1", "exec", 1}
	contractClaim         = queryContractCommand{"claim", "UPDATE records SET state=$1 WHERE id=$2 AND state=$3", "exec", 3}
	contractBlocked       = queryContractCommand{"blocked", "UPDATE records SET state=$1 WHERE id=$2", "exec", 2}
	queryContractCommands = []queryContractCommand{contractInsert, contractOrdinal, contractRead, contractUpdate, contractDelete, contractClaim, contractBlocked}
)

type queryContractResult struct {
	rows     []map[string]any
	affected int64
}

type queryContractCall func(context.Context, queryContractCommand, ...string) (queryContractResult, error)

// The same commands, bind order, arguments, state checks and failure
// interleavings execute through both production entrypoints. The adapters only
// translate their native result envelope; no duplicated behavioral suites.
func runQueryContract(t *testing.T, f queryContractFixture, db *module.WorkflowDatabase, call queryContractCall) {
	t.Helper()
	t.Run("parameters-crud-returning-jsonb", func(t *testing.T) {
		query := func(command queryContractCommand, args ...string) []map[string]any {
			t.Helper()
			got, err := call(f.ctx, command, args...)
			if err != nil {
				t.Fatalf("%s: %v", command.name, err)
			}
			return got.rows
		}
		mutate := func(command queryContractCommand, args ...string) {
			t.Helper()
			got, err := call(f.ctx, command, args...)
			queryContractAffected(t, got.affected, err)
		}
		inserted := query(contractInsert, "crud", "pending", queryContractPayload, queryContractJSON)
		if len(inserted) != 1 {
			t.Fatal("insert returning did not return one row")
		}
		queryContractRow(t, inserted[0], queryContractPayload)
		ordinal := query(contractOrdinal, "one", "two")
		if len(ordinal) != 1 || ordinal[0]["first"] != "one" || ordinal[0]["second"] != "two" || ordinal[0]["repeated"] != "one" {
			t.Fatalf("ordinal binding: %v", ordinal)
		}
		read := query(contractRead, "crud")
		if len(read) != 1 {
			t.Fatal("inserted row not found")
		}
		queryContractRow(t, read[0], queryContractPayload)
		mutate(contractUpdate, "updated", "crud")
		read = query(contractRead, "crud")
		if len(read) != 1 {
			t.Fatal("updated row not found")
		}
		queryContractRow(t, read[0], "updated")
		mutate(contractDelete, "crud")
		if rows := query(contractRead, "crud"); len(rows) != 0 {
			t.Fatalf("deleted row remains: %v", rows)
		}
	})
	t.Run("concurrent-state-transition", func(t *testing.T) {
		queryContractConcurrentClaim(t, func() (int64, error) {
			got, err := call(f.ctx, contractClaim, "claimed", "claim", "pending")
			return got.affected, err
		})
		queryContractState(t, f.ctx, db, "claim", "claimed")
	})
	t.Run("cancel-lock-wait", func(t *testing.T) {
		queryContractCancelBlocked(t, f, db, func(ctx context.Context) error {
			_, err := call(ctx, contractBlocked, "unexpected", "blocked")
			return err
		})
	})
}

func TestWorkflowDatabase_PostgresQueryContractLive(t *testing.T) {
	f := newQueryContractFixture(t)
	db := module.NewWorkflowDatabase("contract-db", module.DatabaseConfig{Driver: "pgx", DSN: f.dsn, MaxOpenConns: 4, MaxIdleConns: 2})
	connector := module.NewDatabaseIntegrationConnector("contract-connector", db)
	if err := connector.Connect(f.ctx); err != nil {
		t.Fatal("connect disposable database failed")
	}
	t.Cleanup(func() {
		if err := connector.Disconnect(context.Background()); err != nil {
			t.Error(err)
		}
	})
	runQueryContract(t, f, db, func(ctx context.Context, command queryContractCommand, args ...string) (queryContractResult, error) {
		values := make([]any, len(args))
		for i, arg := range args {
			values[i] = arg
		}
		// Integration connector actions delegate to the programmatic
		// WorkflowDatabase.Query and Execute entrypoints. Exercise both
		// public layers rather than direct driver SQL for these operations.
		action := "query"
		if command.kind == "exec" {
			action = "execute"
		}
		got, err := connector.Execute(ctx, action, map[string]any{"sql": command.sql, "args": values})
		if err != nil {
			return queryContractResult{}, err
		}
		if action == "execute" {
			n, ok := got["rowsAffected"].(int64)
			if !ok {
				return queryContractResult{}, errors.New("unexpected Go affected row count type")
			}
			return queryContractResult{affected: n}, nil
		}
		rows, ok := got["rows"].([]map[string]any)
		count, countOK := got["count"].(int)
		if !ok || !countOK || count != len(rows) {
			return queryContractResult{}, errors.New("unexpected Go row result")
		}
		return queryContractResult{rows: rows}, nil
	})
	t.Run("owned-transaction-commit-and-rollback", func(t *testing.T) {
		run := func(commit bool) {
			t.Helper()
			state := "rolled-back"
			if commit {
				state = "committed"
			}
			tx, err := db.DB().BeginTx(f.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			r, err := tx.ExecContext(f.ctx, "UPDATE records SET state=$1 WHERE id=$2", state, "failure")
			if err != nil {
				t.Fatal(err)
			}
			n, err := r.RowsAffected()
			queryContractAffected(t, n, err)
			if commit {
				err = tx.Commit()
			} else {
				err = tx.Rollback()
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		run(false)
		queryContractState(t, f.ctx, db, "failure", "pending")
		run(true)
		queryContractState(t, f.ctx, db, "failure", "committed")
	})
}

// Produce real declarative pipeline definitions directly from the shared SQL
// contract. The production YAML parser, storage/pipelinesteps registrations,
// engine build/start, template binding and pipeline handler are all exercised.
func queryContractYAML() string {
	var b strings.Builder
	for _, command := range queryContractCommands {
		step := "step.db_exec"
		if command.kind == "query" {
			step = "step.db_query"
		}
		fmt.Fprintf(&b, "  %s:\n    steps:\n      - name: result\n        type: %s\n        config:\n          database: contract-db\n          query: %s\n", command.name, step, strconv.Quote(command.sql))
		if command.kind == "returning" {
			b.WriteString("          returning: true\n")
		}
		if command.kind != "exec" {
			b.WriteString("          mode: list\n")
		}
		b.WriteString("          params: [")
		for i := range command.params {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Quote(fmt.Sprintf("{{ .trigger.arg%d }}", i)))
		}
		b.WriteString("]\n")
	}
	return b.String()
}

func newQueryContractEngine(t *testing.T, ctx context.Context, driver, dsn string, extra string) (*StdEngine, *module.WorkflowDatabase) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := modular.NewStdApplication(nil, logger)
	engine := NewStdEngine(app, logger)
	if err := engine.LoadPlugin(pluginstorage.New()); err != nil {
		t.Fatal(err)
	}
	if err := engine.LoadPlugin(pluginpipeline.New()); err != nil {
		t.Fatal(err)
	}
	yaml := "modules:\n  - name: contract-db\n    type: database.workflow\n    config:\n      driver: " + strconv.Quote(driver) + "\n      dsn: " + strconv.Quote(dsn) + "\n      maxOpenConns: 4\n      maxIdleConns: 2\npipelines:\n" + queryContractYAML() + extra
	cfg, err := config.LoadFromString(yaml)
	if err != nil {
		t.Fatal("database contract YAML parse failed")
	}
	if err := engine.BuildFromConfig(cfg); err != nil {
		t.Fatal("database contract YAML build failed:", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := engine.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	if err := engine.Start(ctx); err != nil {
		t.Fatal("database contract engine start failed")
	}
	db, ok := app.SvcRegistry()["contract-db"].(*module.WorkflowDatabase)
	if !ok || db.DB() == nil {
		t.Fatal("registered YAML database service did not start")
	}
	return engine, db
}

func queryContractYAMLCall(engine *StdEngine) queryContractCall {
	return func(ctx context.Context, command queryContractCommand, args ...string) (queryContractResult, error) {
		data := make(map[string]any, len(args))
		for i, arg := range args {
			data[fmt.Sprintf("arg%d", i)] = arg
		}
		pc, err := engine.ExecutePipelineContext(ctx, command.name, data)
		if err != nil {
			return queryContractResult{}, err
		}
		out := pc.StepOutputs["result"]
		if command.kind == "exec" {
			n, ok := out["affected_rows"].(int64)
			if !ok {
				return queryContractResult{}, errors.New("unexpected YAML affected row count type")
			}
			return queryContractResult{affected: n}, nil
		}
		rows, ok := out["rows"].([]map[string]any)
		count, countOK := out["count"].(int)
		if !ok || !countOK || count != len(rows) {
			return queryContractResult{}, errors.New("unexpected YAML row result")
		}
		return queryContractResult{rows: rows}, nil
	}
}

// YAML has a cached-read step and independent statement-level autocommit,
// not a cross-step transaction. Only these intentional differences need
// separate assertions; ordinary SQL uses the common contract above.
const queryContractYAMLOnly = `  cached:
    steps:
      - name: lookup
        type: step.db_query_cached
        config:
          database: contract-db
          query: "SELECT payload FROM records WHERE id=$1"
          params: ["{{ .trigger.id }}"]
          cache_key: "record:{{ .trigger.id }}"
  failed:
    on_error: stop
    steps:
      - name: committed
        type: step.db_exec
        config:
          database: contract-db
          query: "UPDATE records SET state='committed' WHERE id='failure'"
      - name: duplicate
        type: step.db_exec
        config:
          database: contract-db
          query: "INSERT INTO records(id,state) VALUES ('failure','duplicate')"
      - name: never
        type: step.db_exec
        config:
          database: contract-db
          query: "UPDATE records SET state='unexpected' WHERE id='failure'"
  ignored:
    steps:
      - name: duplicate
        type: step.db_exec
        config:
          database: contract-db
          query: "INSERT INTO records(id,state) VALUES ('ignored','duplicate')"
          ignore_error: true
      - name: continued
        type: step.db_exec
        config:
          database: contract-db
          query: "UPDATE records SET state='continued' WHERE id='ignored'"
`

func TestYAMLDatabase_PostgresQueryContractLive(t *testing.T) {
	f := newQueryContractFixture(t)
	engine, db := newQueryContractEngine(t, f.ctx, "pgx", f.dsn, queryContractYAMLOnly)
	runQueryContract(t, f, db, queryContractYAMLCall(engine))
	t.Run("cached-query", func(t *testing.T) {
		for _, hit := range []bool{false, true} {
			pc, err := engine.ExecutePipelineContext(f.ctx, "cached", map[string]any{"id": "cached"})
			if err != nil {
				t.Fatal(err)
			}
			out := pc.StepOutputs["lookup"]
			if out["cache_hit"] != hit || out["payload"] != "cached-value" {
				t.Fatalf("cache contract: %v", out)
			}
		}
	})
	t.Run("step-autocommit-and-error-strategy", func(t *testing.T) {
		if _, err := engine.ExecutePipelineContext(f.ctx, "failed", nil); err == nil {
			t.Fatal("duplicate insert must fail the pipeline")
		}
		queryContractState(t, f.ctx, db, "failure", "committed")
		pc, err := engine.ExecutePipelineContext(f.ctx, "ignored", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := pc.StepOutputs["duplicate"]["ignored_error"].(string); !ok {
			t.Fatal("ignored error not reported")
		}
		if pc.StepOutputs["continued"]["affected_rows"] != int64(1) {
			t.Fatal("ignored error did not continue")
		}
		queryContractState(t, f.ctx, db, "ignored", "continued")
	})
}
