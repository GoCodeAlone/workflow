# Saga and webhook custody

Applies to the first Workflow release containing these changes. The exported
Go signatures and webhook HTTP paths remain the same; the following behavior
changes are intentional. Use the release's compatibility guidance rather than
assuming that an existing pointer is a live state handle.

## Sagas

- `StartSaga` with an existing ID returns its existing detached state and does
  not overwrite it. Use a new ID for a distinct execution.
- `RecordStepCompleted` requires a nonempty, unique step name within that saga;
  the existing compensation API identifies work by step name. Use unique
  execution-step names when repeating a logical operation.
- Trigger compensation before recording outcomes. Record one outcome for each
  planned action; same-step/same-outcome replay during compensation is a no-op,
  and a conflicting outcome or non-planned step is rejected. A nonnil error,
  including one with an empty message, means compensation failure.
- Finish after all planned actions have an outcome (the explicitly triggered
  empty plan is valid). Missing outcomes do not mark a saga complete. Fully
  recorded failures result in `failed`, otherwise `compensated`. A finish or
  new receipt after terminal completion is rejected; read the existing state
  to reconcile late or repeated callbacks.
- `StartSaga`, `GetState` and `ListSagas` return detached lifecycle fields,
  step/receipt slices and completion times. Maps, slices, and arrays, including
  named types and nested conventional Go/YAML data (for example
  `[]map[string]any`, `json.RawMessage`, and `map[string][]string`), are
  copied across recording and snapshot/compensation-plan boundaries without
  serializing or changing their concrete types. Shared or cyclic collection
  references are handled safely. Map keys retain their identity; opaque
  custom values (including structs, pointers, channels, and functions)
  embedded in step output or compensation config must be treated as immutable
  by the caller. Mutating a snapshot does not update
  coordinator state; use coordinator methods.

Existing forward/reverse plan order is unchanged. This is in-memory
coordinator custody, not durable execution, distributed compensation, or
exactly-once delivery. Callers must still handle side effects and retries
according to their own idempotency contract.

## Webhook dead letters

`DeadLetterStore.Add` stores a detached copy of the full delivery, including
payload, headers and timestamp pointers. `Get` and `List` return detached
snapshots. `Remove` transfers the sole retained record out atomically.
`RetryManager.Send` copies input payload and headers; mutations after
submission or to failed-send/replay results do not affect retained delivery.
A failed replay is returned to the store; successful replay removes it, and
concurrent replay cannot acquire the same retained record while it is out of
the store. Retry behavior, routes and HTTP responses remain unchanged.

Callers that previously mutated a returned delivery to edit the store must
instead use its explicit Add/Remove API or create a new delivery. Do not
treat this in-memory guarantee as remote exactly-once delivery or process-crash
recovery. The receiver should tolerate retried side effects.
