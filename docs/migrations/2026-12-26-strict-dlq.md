# Opt in to strict dead letter queue storage in Go

Existing constructors and defaults retain their behavior. To adopt strict
storage, select one constructor in the Workflow `store` package and pass the
same instance to all producers and consumers of that queue.

| Constructor | Ownership |
| --- | --- |
| `NewStrictInMemoryDLQStore()` | Start a fresh queue after draining the legacy queue. |
| `NewStrictSQLiteDLQStore(path)` | The store owns the pool. Call `Close` when finished. |
| `NewStrictSQLiteDLQStoreFromDB(db)` | The caller owns the pool. Store `Close` leaves it open. Legacy `NewSQLiteDLQStoreFromDB` closes its pool. |

For a retained ID, repeating `Add` with the same pipeline, step, error type
and message, maximum retries, event and metadata leaves the row unchanged.
JSON comparison preserves exact numbers and array order. Lifecycle fields
are excluded. Different or ambiguous stored intent returns `ErrConflict`.
Resolving or discarding is terminal. Repeating that decision preserves the
retention timestamp. Purge ends replay protection.

Strict memory reads are detached. Convert opaque mutable metadata to
independently copyable Go values before inserting and update readers first.
Use deterministic, side-effect-free JSON encoders. Encoders that depend on
slice capacity, shared aliases or object identity are unsupported. Detached
copies can change those properties. A matching replay can succeed even when
a fresh insert of that opaque value would fail.

Use a dedicated SQLite file or stop all writers, including purge, and
[back up the database](2026-12-24-sqlite-driver-1.64.md) before switching.
Keep ambiguous legacy rows for reconciliation. Empty event text cannot
distinguish a missing event from an empty one. In both strict stores, pass
a nil event for absence or supply a complete JSON value. A nonnil empty
event is rejected. SQLite stores absence as SQL NULL and preserves JSON
`null` as text. Reconcile non-TEXT statuses before migration. Strict SQLite
transitions reject them even when repeating a terminal decision.
Do not mix strict and legacy writers.

Before a retryable SQLite insert, persist a nonzero UUID and the original
intent. Both legacy and strict SQLite `Get` and `List` decode metadata
numbers as `float64`. Large integers can round. An out-of-range number
such as `1e400` can leave metadata incomplete without a read error.
Strict replay compares the stored JSON directly. Never reconstruct intent
from those reads. After an uncertain commit, pause writes and purge for that
ID and compare durable evidence with the producer record. Absence alone
cannot establish rollback. Hold unresolved attempts. Reconcile new writes
and purges before reverting to the previous owner.
