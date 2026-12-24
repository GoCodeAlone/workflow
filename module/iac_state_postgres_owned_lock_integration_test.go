package module

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestPostgresIaCStateStore_OwnedSessionLive(t *testing.T) {
	dsn := os.Getenv("POSTGRES_TEST_URL")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_URL requires a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	observer, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("cannot connect to disposable database")
	}
	defer func() { _ = observer.Close(context.Background()) }()
	schema := "iac_lock_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := observer.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := observer.Exec(cleanup, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatal("POSTGRES_TEST_URL must be PostgreSQL URL")
	}
	q := parsed.Query()
	q.Set("search_path", quoted)
	q.Set("pool_max_conns", "1")
	parsed.RawQuery = q.Encode()
	if bad, err := NewPostgresIaCStateStore(ctx, parsed.String()); err == nil {
		bad.conn.Close()
		t.Fatal("impossible one-connection pool accepted")
	}
	q.Set("pool_max_conns", "2")
	parsed.RawQuery = q.Encode()
	store, err := NewPostgresIaCStateStore(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	defer store.conn.Close()
	resource := schema + "-resource"
	key := advisoryKey(resource)
	canLock := func(want bool) {
		t.Helper()
		var acquired bool
		if err := observer.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&acquired); err != nil {
			t.Fatal(err)
		}
		if acquired {
			var unlocked bool
			if err := observer.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", key).Scan(&unlocked); err != nil || !unlocked {
				t.Fatal("observer failed to release test key")
			}
		}
		if acquired != want {
			t.Fatalf("independent observer acquisition=%v want=%v", acquired, want)
		}
	}
	if err := store.Lock(ctx, resource); err != nil {
		t.Fatal(err)
	}
	canLock(false)
	if err := store.SaveState(ctx, &IaCState{ResourceID: resource, ResourceType: "test"}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetState(ctx, resource); err != nil || got == nil {
		t.Fatalf("read while lock held: present=%v err=%v", got != nil, err)
	}
	if err := store.Lock(ctx, resource+"-other"); err == nil {
		t.Fatal("reservation allowed exhaustion of CRUD capacity")
	}
	borrowed, err := store.conn.(*pgxRealConn).pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	releaseCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	err = store.Unlock(releaseCtx, resource)
	stop()
	borrowed.Release()
	if err != nil {
		t.Fatal("unlock with other pool session borrowed:", err)
	}
	canLock(true)
	if err := store.Lock(ctx, resource); err != nil {
		t.Fatal(err)
	}
	canceled, abort := context.WithCancel(ctx)
	abort()
	if err := store.Unlock(canceled, resource); err == nil {
		t.Fatal("canceled unlock reported success")
	}
	canLock(false)
	if err := store.Lock(ctx, resource); err == nil {
		t.Fatal("canceled unlock admitted successor")
	}
	if err := store.Unlock(ctx, resource); err != nil {
		t.Fatal("retry canceled unlock:", err)
	}
	canLock(true)
	if err := store.Lock(ctx, resource); err != nil {
		t.Fatal(err)
	}
	store.conn.Close()
	canLock(true)
}
