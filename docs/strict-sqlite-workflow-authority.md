# Experimental strict SQLite workflow transition authority

The default state-machine engine and existing unmarked SQLite workflow
instances retain legacy semantics. Legacy local reservations do not establish
cross-process authority. This opt-in, ordinary-edge-only slice is intended for
a new, empty workflow database with cooperating writer processes. It is not
a migration of deployed workflows, a PostgreSQL adapter, a Compute lease
authority, or an exactly-once external effect guarantee.

## Owner prerequisites and configuration

All processes with workflow state or hook-writing authority must be inventoried
and exclusively quiesced before first enable. Only the same qualified new
implementation, approved immutable definitions, handlers, and encryption
configuration may resume. Older binaries ignore the marker and can run a hook
before SQL: mixed versions, external SQL writers, marker removal, downgrade and
rollback by restoring a stale database are unsupported. Keep exclusive database
ownership and require operator evidence before any future reconciliation or
migration. No existing workflow rows or historical recovery receipts can be
promoted by this slice.

Programmatic Go wiring only: initialize the existing SQLite PersistenceStore,
then explicitly call `EnableStrictWorkflowAuthority(ctx)` (also required on
every new store opened against a marked database). Attach this store using
`SetPersistence` before registering definitions or creating/loading instances.
There is no YAML/CLI activation configuration, no automatic adoption, and no
legacy fallback for a marked database. Partial authority schema, unknown marker,
incompatible encryption configuration and mismatched per-type graph refuse.
Incompatible engine-store, DB or encryptor replacement latches a hold. Use the
same exact authorized graph, handler implementation and encryption settings
across processes; configuration does not authenticate the operating system.

Strict definitions use only explicit ordinary edges and nonterminal sources.
Auto-transform, historical recovery and recovery continuation are refused; they
do not silently drop or replay effects. Strict data accepts bounded JSON values
(string-keyed objects, heterogeneous arrays, strings, booleans, finite numeric
values and null); integers are normalized to exact supported JSON numeric
values. Arbitrary Go objects, marshaler callbacks and cyclic values are refused.
Strict instance getters return detached local snapshots, not a cross-process
live read. The legacy PersistenceStore workflow-row and recovery-ID load APIs
refuse marked or unknown authority, even on an explicitly enrolled store; use
the strict engine load and detached snapshots instead. Refresh on an
independently reopened or explicitly loaded canonical
store before accepting a different generation. Existing legacy shallow and
live pointer contracts remain unchanged.

## Admission and outcome

The versioned marker, pinned complete graph, serialized row digest, revision
and immutable opaque claim receipt are stored in the existing SQLite database.
A fresh transaction checks the exact loaded revision and legal canonical edge
and durably commits one pending claim before admitting the callback. A failed
or unknown claim commit confers no callback permission. No transaction remains
open across the callback. Its detached event mutations are included in the
proposed next row; an error, panic, cancellation, unsupported post-callback
data or uncertain finish leaves the pending receipt held without replay or
expiry takeover. Strict callback admission is ordered against store ownership
changes. An incompatible change after callback admission prevents later finish
unless the finish had already acquired the same authority fence.

Finish serializes/encrypts the next row once, then atomically changes the
canonical state, increments the source revision and commits the exact claim
receipt. Fresh readback verifies the same immutable receipt and attempted raw
row digest (including encrypted bytes), not newly encrypted bytes. An observed
later revision or another pending owner produces a reconciliation error rather
than publishing an outdated next state. A later external commit after that
read observation is possible; stale local revisions are not eligible for a
subsequent edge. No generic recovery, expiry, retry, rollback of an external
effect, or automatic clearing of pending receipts is provided.

The built-in `state.connector` updates its local tracker only after strict
finish and readback succeed. A refused or uncertain finish leaves the tracked
source in place. The transition update carries a detached copy of the event
edits. Business handlers and public transition listeners still run before
finish, so receiving an event does not confirm a commit. The engine checks
its registered composite chain after callbacks, including connectors started
during a callback. Replacing the chain detaches the connector. Calling a saved
handler from a custom wrapper cannot publish a strict update. Use an
unambiguous engine mapping per resource at startup. Tracker notifications
remain asynchronous. Unmarked engines retain their existing connector timing.

The strict read/write path shares the existing SQLite PersistenceStore and
state-machine definitions. It does not change the existing Workflow recovery
receipt semantics on unmarked databases and does not make external side
effects exactly once. Actual independent-connection SQLite race tests, API and
parsed YAML qualification of any future configuration entrypoint, and a
separately reviewed migration/reconciliation procedure remain necessary.
