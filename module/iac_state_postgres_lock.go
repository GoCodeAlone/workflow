package module

import (
	"context"
	"errors"
	"sync"

	"github.com/GoCodeAlone/workflow/pkg/postgreslock"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgxRealConn reserves one connection's worth of capacity for state CRUD.
type pgxRealConn struct {
	pool       *pgxpool.Pool
	mu         sync.Mutex
	locks      map[int64]*postgreslock.Lease // nil means an acquisition or release is in progress
	slots      chan struct{}
	lifetime   context.Context
	cancel     context.CancelFunc
	closing    bool
	operations sync.WaitGroup
	closeOnce  sync.Once
}

func newPGXRealConn(pool *pgxpool.Pool) (*pgxRealConn, error) {
	if pool.Config().MaxConns < 2 {
		return nil, errors.New("iac postgres state: pool_max_conns must be at least 2 for advisory locks and state operations")
	}
	life, cancel := context.WithCancel(context.Background())
	return &pgxRealConn{pool: pool, locks: make(map[int64]*postgreslock.Lease), slots: make(chan struct{}, int(pool.Config().MaxConns)-1), lifetime: life, cancel: cancel}, nil
}

func (c *pgxRealConn) AcquireAdvisoryLock(ctx context.Context, key int64) error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return errors.New("postgres advisory lock connection is closing")
	}
	if _, exists := c.locks[key]; exists {
		c.mu.Unlock()
		return errors.New("postgres advisory lock already held or in progress")
	}
	select {
	case c.slots <- struct{}{}:
	default:
		c.mu.Unlock()
		return errors.New("postgres advisory lock capacity exhausted; one pool connection is reserved for state operations")
	}
	c.locks[key] = nil
	c.operations.Add(1)
	c.mu.Unlock()
	defer c.operations.Done()
	work, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.lifetime, cancel)
	defer stop()
	defer cancel()
	lease, err := postgreslock.Acquire(work, c.pool, key, postgreslock.Exclusive)
	c.mu.Lock()
	if err == nil && !c.closing && work.Err() == nil {
		c.locks[key] = lease
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	if lease != nil {
		reason := work.Err()
		if reason == nil {
			reason = errors.New("postgres advisory lock connection is closing")
		}
		// Unpublished private lease; clean even if original context expired.
		err = errors.Join(reason, lease.Release(context.Background()))
	}
	c.mu.Lock()
	delete(c.locks, key)
	<-c.slots
	c.mu.Unlock()
	return err
}

func (c *pgxRealConn) ReleaseAdvisoryLock(ctx context.Context, key int64) (bool, error) {
	c.mu.Lock()
	lease := c.locks[key]
	if c.closing || lease == nil {
		c.mu.Unlock()
		return false, errors.New("postgres advisory lock is not held or is already being released")
	}
	c.locks[key] = nil
	c.operations.Add(1)
	c.mu.Unlock()
	defer c.operations.Done()
	work, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.lifetime, cancel)
	defer stop()
	defer cancel()
	err := lease.Release(work)
	released := lease.Released()
	c.mu.Lock()
	if released {
		delete(c.locks, key)
		<-c.slots
	} else {
		// Canceled before admission: keep exact lease and slot for a later
		// owning Unlock, including the Close race.
		c.locks[key] = lease
	}
	c.mu.Unlock()
	return released, err
}

func (c *pgxRealConn) Close() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closing = true
		c.cancel()
		c.mu.Unlock()
		c.operations.Wait()
		c.mu.Lock()
		locks := c.locks
		c.locks = nil
		c.mu.Unlock()
		for _, lease := range locks {
			if lease != nil {
				// Private leases are uncontested after draining operations. Release
				// bounds its own SQL and discard; legacy Close cannot report errors.
				_ = lease.Release(context.Background())
			}
		}
		c.pool.Close()
	})
}
