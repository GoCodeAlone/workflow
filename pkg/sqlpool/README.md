# Shared SQL pool and PostgreSQL outcome policy

Configured Workflow database modules and Go callers use this package to
construct a caller-owned, lazy database/sql pool. It does not import the engine,
own a global pool, share connections across processes, or retry mutations.

For a PostgreSQL Go service, set an explicit validated process budget:

```go
db, err := sqlpool.Open(sqlpool.Config{
    Driver: "pgx",
    DSN: dsn, // already resolved by the application's configuration system
    MaxOpenConns: processBudget,
    MaxIdleConns: idleBudget,
    ConnMaxLifetime: 30 * time.Minute,
})
if err != nil {
    return err
}
defer db.Close() // after owned consumers have stopped and joined
```

Zero limits preserve historical database/sql defaults, including an unlimited
open pool. Production consumers must choose positive bounds and aggregate limits
across every process, replica, rollout overlap, separate listener and admin
reservation; a per-pool cap is not a cluster-wide capacity guarantee. Open
does not prove network readiness; use PingContext separately where required.

For PGX URL configuration, an explicit require, verify-ca or verify-full
TLS overlay rejects conflict/ambiguous URL query parameters, validates actual
primary/fallback TLS configuration, and rejects Unix socket paths. It rejects
registered opaque tokens, keyword DSNs, and non-PGX drivers when a secure
overlay is supplied; configure TLS directly in the DSN/registered config or
migrate to the supported PGX URL overlay. Empty and disable retain the legacy
no-overlay behavior; they do not force TLS disable. Redacted ConfigError
retains only safe categories, not raw driver parse errors.

For statement errors, use StatementError(ctx, db, err). The existing Workflow
ErrPostgresStatementOutcomeUnknown sentinel retains errors.Is identity. Canceled
observation is not proof of rollback and may be conservatively uncertain.

A first PGX transaction COMMIT needs a **distinct** policy:

```go
if err := tx.Commit(); err != nil {
    return sqlpool.CommitError(ctx, err)
}
```

ErrPostgresCommitOutcomeUnknown includes a lost COMMIT response even when the
caller context is still alive, unknown SQLSTATEs, fatal/session-loss errors and
canceled COMMIT without authoritative no-effect evidence. Known server rollback
or allowlisted authoritative rejection is not automatic retry authorization.
Reconcile an uncertain transaction with stable domain identifiers and a fresh
connection before considering replay; do not assume that cancellation implies
rollback or that this classifier provides exactly-once processing.
