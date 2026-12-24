# PostgreSQL statement cancellation

The Workflow `database.workflow` module's existing `pgx` and `pgx/v5`
drivers now request backend cancellation and, on a healthy connection, wait
for the server to respond instead of immediately abandoning the primary
socket. There is a five-second transport fallback (plus driver cleanup).
Other database drivers and successful SQL execution are unchanged. Ordinary
malformed PostgreSQL DSNs now fail during module Open rather than at the
first connection attempt. Programmatic callers supplying an opaque token
from `stdlib.RegisterConnConfig` retain their caller-owned configuration
and cancellation watcher; that path does not acquire the new watcher
guarantee, but observed PostgreSQL errors use the same classification.
This is not a cross-statement transaction or an automatic retry policy.

Programmatic callers using `WorkflowDatabase.Query` or `Execute` (including
the integration connector) and declarative `step.db_query`,
`step.db_exec` and `step.db_query_cached` paths preserve a confirmed
PostgreSQL query-cancellation SQLSTATE 57014 and the caller's context
cancellation/deadline error. Cancellation of an individual statement does
not undo earlier independently committed work.

If cancellation interrupts observation without an authoritative backend
response, the error is conservatively marked
`module.ErrPostgresStatementOutcomeUnknown`. For example:

```go
if errors.Is(err, module.ErrPostgresStatementOutcomeUnknown) {
    // Reconcile actual persisted state before deciding whether retry is safe.
}
```

An error matching `context.Canceled` or `context.DeadlineExceeded` alone
does not prove there were no side effects. Low-level callers using the
underlying `DB()` directly remain responsible for interpreting driver
errors and managing their transaction/commit boundaries.

YAML `step.db_exec` with `ignore_error: true` still ignores ordinary SQL
errors, but an uncertain PostgreSQL statement outcome is returned as an
error rather than falsely reporting zero affected rows. Handle that failure
with the workflow's existing error strategy and reconcile before any
potential replay.
