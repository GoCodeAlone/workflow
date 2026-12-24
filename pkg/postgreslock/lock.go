// Package postgreslock provides ownership-safe PostgreSQL session advisory locks.
// It uses a caller-owned pool, never creates a separate pool, and requires
// direct or session-affine PostgreSQL transport, not transaction/statement pooling.
package postgreslock

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const closeTimeout = 5 * time.Second

// Mode selects the PostgreSQL session advisory lock mode.
type Mode uint8

const (
	Exclusive Mode = iota + 1
	Shared
)

// ErrReleased indicates an operation on a consumed lease.
var ErrReleased = errors.New("postgres advisory lock lease released")

func (m Mode) queries() (string, string, error) {
	switch m {
	case Exclusive:
		return "SELECT pg_advisory_lock($1)", "SELECT pg_advisory_unlock($1)", nil
	case Shared:
		return "SELECT pg_advisory_lock_shared($1)", "SELECT pg_advisory_unlock_shared($1)", nil
	default:
		return "", "", errors.New("invalid postgres advisory lock mode")
	}
}

// Lease owns one checked-out connection and one acquisition of a key; it must
// not be copied. A consumed lease cannot act on a successor acquisition.
type Lease struct {
	gate       chan struct{}
	released   atomic.Bool
	conn       *pgxpool.Conn
	key        int64
	unlockSQL  string
	releaseErr error
}

// Acquire waits for a session advisory lock until ctx expires. Budget for
// one leased pool connection per ownership for as long as the lock is held.
// A canceled acquisition returns no lease and discards its uncertain session.
// Driver transport cleanup is bounded; it does not acknowledge remote backend
// termination. PostgreSQL may still be processing cancellation and releasing
// session locks after this error returns, particularly on transport failure.
func Acquire(ctx context.Context, pool *pgxpool.Pool, key int64, mode Mode) (*Lease, error) {
	acquireSQL, unlockSQL, err := mode.queries()
	if err != nil {
		return nil, err
	}
	if pool == nil {
		return nil, errors.New("postgres advisory lock: nil pool")
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire postgres advisory lock connection: %w", err)
	}
	if _, err := conn.Exec(ctx, acquireSQL, key); err != nil {
		// A failed or canceled query may have acquired the lock on the server;
		// never return an uncertain session into the caller's pool.
		return nil, errors.Join(fmt.Errorf("acquire postgres advisory lock: %w", err), discard(conn))
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, discard(conn))
	}
	return &Lease{gate: make(chan struct{}, 1), conn: conn, key: key, unlockSQL: unlockSQL}, nil
}

// Released is monotonic and reports that ownership has been consumed,
// including when cleanup discarded the connection, not necessarily remote
// backend termination. Cancellation before
// admission does not consume the lease; arrange a later owning Release.
func (l *Lease) Released() bool { return l.gate == nil || l.released.Load() }

func (l *Lease) enter(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.gate == nil {
		return ErrReleased
	}
	select {
	case l.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			l.leave()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (l *Lease) leave() { <-l.gate }

// WithConn runs a trusted native pgx callback on the exact owning session.
// It must not retain, close, concurrently use or manipulate the advisory lock
// on the borrowed connection, or call Release on this lease. It must close
// rows and finish all transactions before returning. Admission honors ctx;
// callbacks use the supplied context to bound database work. Release and
// WithConn serialize through the gate. No raw pool connection is exposed.
func (l *Lease) WithConn(ctx context.Context, fn func(context.Context, *pgx.Conn) error) (retErr error) {
	if fn == nil {
		return errors.New("postgres advisory lock: nil native session callback")
	}
	if err := l.enter(ctx); err != nil {
		return err
	}
	defer l.leave()
	if l.conn == nil {
		return ErrReleased
	}
	conn := l.conn
	// Also check after a panicking callback; a non-idle session is unsafe.
	defer func() {
		raw := conn.Conn()
		if raw.IsClosed() || raw.PgConn().IsBusy() || raw.PgConn().TxStatus() != 'I' {
			l.conn = nil
			l.releaseErr = errors.Join(errors.New("postgres advisory lock native callback left an unusable or non-idle session"), discard(conn))
			retErr = errors.Join(retErr, l.releaseErr)
			l.released.Store(true)
		}
	}()
	return fn(ctx, conn.Conn())
}

// Release verifies unlock on the acquisition's physical session. It discards
// the session if an admitted operation cannot confirm unlock. A canceled
// admission leaves ownership intact and may be retried. A consumed lease
// returns the recorded cleanup result on later Release calls.
func (l *Lease) Release(ctx context.Context) error {
	if l.Released() {
		return l.releaseErr
	} // atomic publication follows its final write
	if err := l.enter(ctx); err != nil {
		return err
	}
	defer l.leave()
	if l.conn == nil {
		return l.releaseErr
	}
	conn := l.conn
	l.conn = nil
	work, cancel := context.WithTimeout(ctx, closeTimeout)
	defer cancel()
	var released bool
	err := conn.QueryRow(work, l.unlockSQL, l.key).Scan(&released)
	if err == nil && released {
		conn.Release()
		l.released.Store(true)
		return nil
	}
	if err == nil {
		err = errors.New("postgres advisory unlock returned false")
	}
	l.releaseErr = errors.Join(fmt.Errorf("release postgres advisory lock: %w", err), discard(conn))
	l.released.Store(true)
	return l.releaseErr
}

func discard(conn *pgxpool.Conn) error {
	raw := conn.Hijack()
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	// An interrupted query may already have marked the pgx connection closed
	// and started asynchronous cancellation. Close then returns without waiting
	// for that cancellation and transport cleanup. Never report cleanup as
	// complete until the driver's cleanup finishes or the bound expires.
	// This confirms client-side closure, not execution of the server's cancel
	// or termination request; an unreachable backend may retain its locks.
	closeErr := raw.Close(ctx)
	select {
	case <-raw.PgConn().CleanupDone():
	case <-ctx.Done():
		return errors.Join(closeErr, fmt.Errorf("await uncertain postgres advisory lock session cleanup: %w", ctx.Err()))
	}
	if closeErr != nil {
		return fmt.Errorf("close uncertain postgres advisory lock session: %w", closeErr)
	}
	return nil
}
