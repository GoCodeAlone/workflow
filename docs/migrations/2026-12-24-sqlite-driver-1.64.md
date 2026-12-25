# SQLite driver migration: modernc.org/sqlite v1.53.0 → v1.64.0

This applies to the first Workflow release that selects `modernc.org/sqlite`
**v1.64.0** (previously v1.53.0), including downstream applications rebuilding
with the updated library. The embedded SQLite engine moves from 3.53.2 to
3.54.1; keep `modernc.org/libc` at the driver's matching v1.80.1 when cascading
the dependency upgrade. PostgreSQL and other drivers are unchanged. This does
not introduce a new locking policy, change the scope of a Workflow transaction,
or enable a new VFS, encryption, or file-lock option.

## Review SQLite DSNs and existing databases

Since driver v1.55, the previously ignored sqlite3-style shorthand DSN keys
`_journal_mode` / `_journal`, `_busy_timeout` / `_timeout`, `_foreign_keys` /
`_fk`, `_synchronous` / `_sync`, `_auto_vacuum` / `_vacuum`, and `_query_only`
take effect. The existing `_pragma=...` form remains supported. Use only one
clear setting for each PRAGMA. Recognized shorthand values are validated; an
invalid value that formerly went unnoticed can now fail a connection attempt.
Busy timeout is in integer milliseconds (e.g. `5000`, not `5s`).

Workflow's existing SQLite storage, API v1, DLQ, environment, audit and server
idempotency stores already request `_journal_mode=WAL&_busy_timeout=5000`.
Those settings now work on physical connections as intended: an existing
rollback-journal file may be converted persistently to WAL on first use, and
lock waits may use the configured timeout. Check externally supplied
`database.workflow` DSNs as well, including whether newly effective foreign
key enforcement is appropriate. No data migration is needed merely to use the
new driver; test representative files and constraints before rollout.

WAL may have `-wal` and `-shm` sidecar files. Copying only the main database
while writers are active is not a safe backup. Use a SQLite-consistent online
backup, or stop all database users cleanly and verify a completed checkpoint
before copying a quiescent database. Preserve the live database and its
required WAL files for normal SQLite recovery; never delete a WAL as a cleanup
or recovery shortcut. Downgrading the binary does not revert persistent
journal mode. If a return to rollback journaling is required, schedule a
separate backed-up maintenance operation after exclusive access and a
successful checkpoint; verify the resulting mode and readback before service
resumes. Do not change journal mode on a live shared file.

## Observe terminal errors and typed values

Since driver v1.61.1, a lock-blocked `database/sql` `Tx.Commit` observes the
context passed to `BeginTx`, and `Rows.Next` / `Rows.Close` observe the query's
context; a canceled wait returns the context error rather than waiting for
the full `busy_timeout` and reporting `SQLITE_BUSY`. Use `errors.Is` with
`context.Canceled` or `context.DeadlineExceeded`, not just SQLite error codes.
Check the terminal operation and `Rows.Err()`. A context error alone is not a
universal proof that earlier work was not committed; reconcile the actual
outcome before retrying a mutating operation. Workflow's YAML database steps
remain independently autocommitted unless an explicitly supported transaction
boundary is used; cancellation does not reverse earlier successful steps.

Since v1.63, reading a zero-length BLOB returns a non-nil empty `[]byte`, not
nil; SQL NULL remains nil. Workflow's Go `WorkflowDatabase.Query` and YAML
`step.db_query` convert empty BLOBs to an empty string, distinct from NULL.
Adapt callers that compared empty BLOBs to nil or serialized them as JSON
`null`. Writing a scanned empty BLOB back to a NOT NULL BLOB is now valid.
Normal typed scans retain their values, including integers above 2⁵³.

The driver now opens connections without SQLite's per-connection mutex. It
was never safe to use a raw driver connection concurrently or outside its
`database/sql.Conn.Raw` callback; keep those operations serialized and scoped.
Using `database/sql` pools normally does not require changes. Do not share a
raw SQLite handle to work around pool limits or cancellation.

See the upstream [driver changelog](https://gitlab.com/cznic/sqlite/-/blob/v1.64.0/CHANGELOG.md)
for the version-specific behavior and [SQLite's WAL documentation](https://sqlite.org/wal.html)
for checkpoint and backup considerations.
