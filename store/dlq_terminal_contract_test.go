package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GoCodeAlone/modular/statetest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func strictDLQStoreFactories() []dlqStoreFactory {
	return []dlqStoreFactory{
		{name: "InMemory", create: func(*testing.T) DLQStore { return NewStrictInMemoryDLQStore() }},
		{name: "SQLite", create: func(t *testing.T) DLQStore {
			t.Helper()
			return optInOpen(t, filepath.Join(t.TempDir(), "strict.db"))
		}},
	}
}

func dlqIntent() *DLQEntry {
	return &DLQEntry{
		ID:           uuid.MustParse("c84f59a3-2124-4a42-9504-1cdcc1324d7e"),
		PipelineName: "orders", StepName: "send", ErrorType: "temporary", ErrorMessage: "busy",
		MaxRetries: 5, OriginalEvent: json.RawMessage(`{"id":7, "items":["a","b"]}`),
		Metadata: map[string]any{"priority": 3, "trace": []any{map[string]any{"source": "fixture"}}},
	}
}

// Keep the exact event bytes too. Marshaling a RawMessage alone would silently
// compact it, concealing rewrites of the original evidence on a semantic replay.
type dlqEvidence struct {
	DLQEntry
	EventBytes []byte
}

func freezeDLQ(entry *DLQEntry) (string, error) {
	b, err := json.Marshal(dlqEvidence{*entry, entry.OriginalEvent})
	return string(b), err
}

func readDLQ(ctx context.Context, s DLQStore) (statetest.Snapshot, error) {
	entry, err := s.Get(ctx, dlqIntent().ID)
	if err != nil {
		return statetest.Snapshot{}, err
	}
	evidence, err := freezeDLQ(entry)
	if err != nil {
		return statetest.Snapshot{}, err
	}
	entries, err := s.List(ctx, DLQFilter{})
	if err != nil {
		return statetest.Snapshot{}, err
	}
	count, err := s.Count(ctx, DLQFilter{})
	if err != nil {
		return statetest.Snapshot{}, err
	}
	if len(entries) != 1 || count != 1 {
		return statetest.Snapshot{}, fmt.Errorf("list/count = %d/%d, want one row", len(entries), count)
	}
	listed, err := freezeDLQ(entries[0])
	if err != nil || listed != evidence {
		return statetest.Snapshot{}, errors.New("List and Get disagree")
	}
	return statetest.Snapshot{State: string(entry.Status), Evidence: evidence}, nil
}

// Reach each state through real writers. Only then age the fixture so even a
// timestamp-only rewrite is observable, including on coarse clocks.
func prepareDLQ(ctx context.Context, s DLQStore, state string) error {
	want := dlqIntent()
	if err := s.Add(ctx, dlqIntent()); err != nil {
		return err
	}
	if state != "pending" {
		if err := s.Retry(ctx, want.ID); err != nil {
			return err
		}
		want.RetryCount = 1
	}
	switch state {
	case "resolved":
		if err := s.Resolve(ctx, want.ID); err != nil {
			return err
		}
	case "discarded":
		if err := s.Discard(ctx, want.ID); err != nil {
			return err
		}
	case "pending", "retrying":
	default:
		return fmt.Errorf("unknown DLQ fixture state %q", state)
	}
	want.Status = DLQStatus(state)
	got, err := s.Get(ctx, want.ID)
	if err != nil {
		return err
	}
	if got.CreatedAt.IsZero() || got.UpdatedAt.Before(got.CreatedAt) {
		return errors.New("invalid fixture timestamps")
	}
	want.CreatedAt, want.UpdatedAt = got.CreatedAt, got.UpdatedAt
	if state == "resolved" {
		want.ResolvedAt = &want.UpdatedAt
	}
	check := func() error {
		expected, err := freezeDLQ(want)
		if err != nil {
			return err
		}
		actual, err := readDLQ(ctx, s)
		if err != nil {
			return err
		}
		if actual.State != state || actual.Evidence != expected {
			return errors.New("unexpected fixture state or evidence")
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	want.UpdatedAt = time.Now().UTC().Truncate(time.Second).Add(-72 * time.Hour)
	want.CreatedAt = want.UpdatedAt.Add(-24 * time.Hour)
	switch db := s.(type) {
	case *InMemoryDLQStore:
		db.mu.Lock()
		row := db.entries[want.ID]
		row.CreatedAt, row.UpdatedAt = want.CreatedAt, want.UpdatedAt
		if row.ResolvedAt != nil {
			stamp := want.UpdatedAt
			row.ResolvedAt = &stamp
		}
		db.mu.Unlock()
	case *SQLiteDLQStore:
		_, err := db.db.ExecContext(ctx, `UPDATE dlq_entries SET created_at = ?, updated_at = ?,
			resolved_at = CASE WHEN resolved_at IS NOT NULL THEN ? END WHERE id = ?`,
			want.CreatedAt.Format(time.RFC3339Nano), want.UpdatedAt.Format(time.RFC3339Nano),
			want.UpdatedAt.Format(time.RFC3339Nano), want.ID.String())
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported DLQ fixture %T", s)
	}
	return check()
}

func applyDLQ(ctx context.Context, s DLQStore, event string) error {
	entry := dlqIntent()
	switch event {
	case "add-replay":
		// Same intent, different JSON spelling and stale lifecycle fields.
		entry.OriginalEvent = json.RawMessage(`{"items":["a","b"],"id":7}`)
		entry.Metadata["priority"] = json.Number("3")
		entry.Status, entry.RetryCount = DLQStatusPending, 2
		entry.CreatedAt, entry.UpdatedAt = time.Unix(1, 0), time.Unix(2, 0)
		return s.Add(ctx, entry)
	case "add-conflict":
		entry.OriginalEvent = json.RawMessage(`{"id":"7", "items":["a","b"]}`)
		return s.Add(ctx, entry)
	case "retry":
		return s.Retry(ctx, entry.ID)
	case "resolve":
		return s.Resolve(ctx, entry.ID)
	case "discard":
		return s.Discard(ctx, entry.ID)
	case "set-pending", "set-retrying", "set-resolved", "set-discarded":
		return s.UpdateStatus(ctx, entry.ID, DLQStatus(event[len("set-"):]))
	default:
		return fmt.Errorf("unknown DLQ event %q", event)
	}
}

func checkDLQEffect(before, after statetest.Snapshot, event string) error {
	if event == "add-replay" || before.State == "resolved" || before.State == "discarded" {
		if before != after {
			return errors.New("idempotent replay changed evidence or retention")
		}
		return nil
	}
	var want, got dlqEvidence
	if err := json.Unmarshal([]byte(before.Evidence), &want); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(after.Evidence), &got); err != nil {
		return err
	}
	if got.UpdatedAt.Before(want.UpdatedAt) || got.UpdatedAt.After(time.Now()) {
		return errors.New("invalid update time")
	}
	if (before.State != after.State || event == "retry") && got.UpdatedAt.Equal(want.UpdatedAt) {
		return errors.New("transition retained the backdated update time")
	}
	want.Status, want.UpdatedAt = DLQStatus(after.State), got.UpdatedAt
	if event == "retry" {
		want.RetryCount++
	}
	if after.State == "resolved" {
		want.ResolvedAt = &want.UpdatedAt
	}
	if !reflect.DeepEqual(want, got) {
		return errors.New("unexpected DLQ evidence or lifecycle effect")
	}
	return nil
}

func dlqTerminalMatrix() statetest.Spec {
	spec := statetest.Spec{
		States: []string{"pending", "retrying", "resolved", "discarded"},
		Events: []string{"add-replay", "add-conflict", "retry", "resolve", "discard",
			"set-pending", "set-retrying", "set-resolved", "set-discarded"},
	}
	// Empty targets require a classified conflict and byte-identical readback.
	targets := [][]string{
		{"pending", "", "retrying", "resolved", "discarded", "pending", "retrying", "resolved", "discarded"},
		{"retrying", "", "retrying", "resolved", "discarded", "pending", "retrying", "resolved", "discarded"},
		{"resolved", "", "", "resolved", "", "", "", "resolved", ""},
		{"discarded", "", "", "", "discarded", "", "", "", "discarded"},
	}
	for i, from := range spec.States {
		for j, event := range spec.Events {
			cell := statetest.Cell{From: from, Event: event}
			if to := targets[i][j]; to != "" {
				cell.Outcome, cell.To = statetest.Accept, to
				cell.Check = func(before, after statetest.Snapshot) error {
					return checkDLQEffect(before, after, event)
				}
			} else {
				cell.Outcome = statetest.Refuse
				cell.MatchError = func(err error) bool { return errors.Is(err, ErrConflict) }
			}
			spec.Cells = append(spec.Cells, cell)
		}
	}
	return spec
}

func TestDLQTerminalContract(t *testing.T) {
	for _, factory := range strictDLQStoreFactories() {
		t.Run(factory.name, func(t *testing.T) {
			ctx := t.Context()
			adapter := statetest.Adapter{Name: factory.name, Setup: func(state string) (statetest.Driver, error) {
				s := factory.create(t)
				driver := statetest.Driver{
					Apply: func(event string) error { return applyDLQ(ctx, s, event) },
					Read:  func() (statetest.Snapshot, error) { return readDLQ(ctx, s) },
					Close: func() error {
						if db, ok := s.(*SQLiteDLQStore); ok {
							return db.Close()
						}
						return nil
					},
				}
				return driver, prepareDLQ(ctx, s, state)
			}}
			report, err := statetest.RunMatrix(dlqTerminalMatrix(), adapter)
			var accepted, refused int
			for _, row := range report.Results {
				switch row.Outcome {
				case statetest.Accept:
					accepted++
				case statetest.Refuse:
					refused++
				}
			}
			if report.Executed != 36 || accepted != 22 || refused != 14 || report.Excluded != 0 || report.Failed != 0 || err != nil {
				t.Fatalf("executed=%d accept=%d refuse=%d excluded=%d failed=%d: %v",
					report.Executed, accepted, refused, report.Excluded, report.Failed, err)
			}
		})
	}
}

func TestDLQTerminalAddIntent(t *testing.T) {
	for _, factory := range strictDLQStoreFactories() {
		for _, tc := range []struct {
			name   string
			change func(*DLQEntry)
		}{
			{"original", nil},
			{"pipeline", func(e *DLQEntry) { e.PipelineName = "other" }},
			{"step", func(e *DLQEntry) { e.StepName = "other" }},
			{"error-message", func(e *DLQEntry) { e.ErrorMessage = "other" }},
			{"error-type", func(e *DLQEntry) { e.ErrorType = "other" }},
			{"max-retries", func(e *DLQEntry) { e.MaxRetries++ }},
			{"metadata-type", func(e *DLQEntry) { e.Metadata["priority"] = "3" }},
			{"event-order", func(e *DLQEntry) { e.OriginalEvent = json.RawMessage(`{"id":7,"items":["b","a"]}`) }},
			{"ambiguous", func(e *DLQEntry) { e.OriginalEvent = json.RawMessage(`{"id":8,"id":7,"items":["a","b"]}`) }},
		} {
			t.Run(factory.name+"/"+tc.name, func(t *testing.T) {
				ctx, s := t.Context(), factory.create(t)
				require.NoError(t, prepareDLQ(ctx, s, "resolved"))
				before, err := readDLQ(ctx, s)
				require.NoError(t, err)
				entry := dlqIntent()
				if tc.change != nil {
					tc.change(entry)
				}
				err = s.Add(ctx, entry)
				if tc.change == nil && err != nil {
					t.Errorf("original intent refused: %v", err)
				}
				if tc.change != nil && !errors.Is(err, ErrConflict) {
					t.Errorf("expected conflict, got %v", err)
				}
				after, err := readDLQ(ctx, s)
				require.NoError(t, err)
				require.Equal(t, before, after)
			})
		}
	}
}

func TestDLQTerminalDetachedEvidence(t *testing.T) {
	for _, factory := range strictDLQStoreFactories() {
		for _, source := range []string{"Add", "Get", "List"} {
			t.Run(factory.name+"/"+source, func(t *testing.T) {
				ctx, s := t.Context(), factory.create(t)
				input := dlqIntent()
				require.NoError(t, s.Add(ctx, input))
				require.NoError(t, s.Resolve(ctx, input.ID))
				before, err := readDLQ(ctx, s)
				require.NoError(t, err)

				caller := input
				switch source {
				case "Get":
					caller, err = s.Get(ctx, input.ID)
					require.NoError(t, err)
				case "List":
					rows, err := s.List(ctx, DLQFilter{})
					require.NoError(t, err)
					require.Len(t, rows, 1)
					caller = rows[0]
				}
				// Keep the JSON valid so readback can detect the actual mutation.
				id := bytes.IndexByte(caller.OriginalEvent, '7')
				require.GreaterOrEqual(t, id, 0)
				caller.OriginalEvent[id] = '9'
				caller.Metadata["priority"] = 19
				trace := caller.Metadata["trace"].([]any)
				trace[0].(map[string]any)["source"] = "changed"
				caller.UpdatedAt = time.Time{}
				if source != "Add" {
					require.NotNil(t, caller.ResolvedAt)
					*caller.ResolvedAt = time.Time{}
				}
				after, err := readDLQ(ctx, s)
				require.NoError(t, err)
				require.Equal(t, before, after, "caller mutated stored evidence through %s", source)
			})
		}
	}
}

func TestDLQTerminalPurge(t *testing.T) {
	for _, factory := range strictDLQStoreFactories() {
		for _, state := range dlqTerminalMatrix().States {
			t.Run(factory.name+"/"+state, func(t *testing.T) {
				ctx, s := t.Context(), factory.create(t)
				require.NoError(t, prepareDLQ(ctx, s, state))
				before, err := readDLQ(ctx, s)
				require.NoError(t, err)
				// Created 96h ago, updated 72h ago. Purge uses UpdatedAt.
				n, err := s.Purge(ctx, 84*time.Hour)
				require.NoError(t, err)
				require.Zero(t, n)
				kept, err := readDLQ(ctx, s)
				require.NoError(t, err)
				require.Equal(t, before, kept)

				terminal := state == "resolved" || state == "discarded"
				if terminal {
					require.NoError(t, applyDLQ(ctx, s, "set-"+state))
				}
				n, err = s.Purge(ctx, 48*time.Hour)
				require.NoError(t, err)
				if terminal {
					require.Equal(t, int64(1), n, "repeating a decision must not postpone purge")
					_, err := s.Get(ctx, dlqIntent().ID)
					require.ErrorIs(t, err, ErrNotFound)
				} else {
					require.Zero(t, n)
					after, err := readDLQ(ctx, s)
					require.NoError(t, err)
					require.Equal(t, before, after)
				}
				n, err = s.Purge(ctx, 48*time.Hour)
				require.NoError(t, err)
				require.Zero(t, n)
			})
		}
	}
}

func TestDLQTerminalPurgeExactMemoryCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, s := t.Context(), NewStrictInMemoryDLQStore()
		entry := dlqIntent()
		require.NoError(t, s.Add(ctx, entry))
		require.NoError(t, s.Resolve(ctx, entry.ID))
		time.Sleep(time.Hour) // virtual time
		n, err := s.Purge(ctx, time.Hour)
		require.NoError(t, err)
		require.Zero(t, n, "equal to cutoff")
		time.Sleep(time.Nanosecond)
		n, err = s.Purge(ctx, time.Hour)
		require.NoError(t, err)
		require.Equal(t, int64(1), n, "strictly older than cutoff")
	})
}

func TestDLQTerminalSQLiteMetadataOverflow(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "overflow.db")
	s := optInOpen(t, path)
	row := func(n json.Number) *DLQEntry {
		e := dlqIntent()
		e.Metadata = map[string]any{"seq": n}
		return e
	}
	original := row("1e400")
	require.NoError(t, s.Add(ctx, original))
	require.NoError(t, s.Resolve(ctx, original.ID))
	require.NoError(t, s.Close())

	s = optInOpen(t, path)
	before := optInReadRaw(t, s.db, original.ID)
	require.NotNil(t, before)
	require.Equal(t, `{"seq":1e400}`, before.intent.metadata)
	require.Equal(t, string(DLQStatusResolved), before.status)
	unchanged := func() {
		t.Helper()
		require.Equal(t, before, optInReadRaw(t, s.db, original.ID))
	}
	for _, read := range []func(*testing.T, DLQStore, uuid.UUID) *DLQEntry{optInGet, optInList} {
		// The convenience read cannot reproduce this number as a float64.
		got := read(t, s, original.ID)
		require.NotEqual(t, before.intent.metadata, optInFields(t, got).metadata)
		require.ErrorIs(t, s.Add(ctx, got), ErrConflict)
		unchanged()
	}
	require.NoError(t, s.Add(ctx, row("10e399")))
	unchanged()
	require.ErrorIs(t, s.Add(ctx, row("2e400")), ErrConflict)
	unchanged()
}

func TestDLQTerminalEventPresence(t *testing.T) {
	for _, factory := range strictDLQStoreFactories() {
		t.Run(factory.name, func(t *testing.T) {
			ctx, s := t.Context(), factory.create(t)
			empty := &DLQEntry{OriginalEvent: json.RawMessage{}}
			require.ErrorIs(t, s.Add(ctx, empty), ErrConflict)
			require.Equal(t, &DLQEntry{OriginalEvent: json.RawMessage{}}, empty)
			optInMissing(t, s, uuid.Nil)

			row := dlqIntent()
			row.OriginalEvent = nil
			require.NoError(t, s.Add(ctx, row))
			require.NoError(t, s.Resolve(ctx, row.ID))
			if db, ok := s.(*SQLiteDLQStore); ok {
				var kind string
				require.NoError(t, db.db.QueryRowContext(ctx,
					"SELECT typeof(original_event) FROM dlq_entries WHERE id=?", row.ID.String()).Scan(&kind))
				require.Equal(t, "null", kind)
			}
			before := optInGet(t, s, row.ID)
			require.Nil(t, before.OriginalEvent)
			replay := dlqIntent()
			replay.OriginalEvent = nil
			require.NoError(t, s.Add(ctx, replay))
			replay.OriginalEvent = json.RawMessage("null")
			require.ErrorIs(t, s.Add(ctx, replay), ErrConflict)
			require.Equal(t, before, optInGet(t, s, row.ID))
		})
	}
}

func TestDLQTerminalHistoricalEmptyEvent(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := NewSQLiteDLQStore(path)
	require.NoError(t, err)
	row := dlqIntent()
	row.OriginalEvent = json.RawMessage{}
	require.NoError(t, legacy.Add(ctx, row))
	require.NoError(t, legacy.Close())

	strict := optInOpen(t, path)
	before := optInReadRaw(t, strict.db, row.ID)
	require.NotNil(t, before)
	require.Empty(t, before.intent.event)
	for _, event := range []json.RawMessage{nil, {}, json.RawMessage("null")} {
		replay := dlqIntent()
		replay.OriginalEvent = event
		require.ErrorIs(t, strict.Add(ctx, replay), ErrConflict)
		require.Equal(t, before, optInReadRaw(t, strict.db, row.ID))
	}
}

func TestDLQTerminalSQLiteStatusClass(t *testing.T) {
	for _, kind := range []string{"text", "blob"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			s := optInOpen(t, filepath.Join(t.TempDir(), "status.db"))
			row := dlqIntent()
			require.ErrorIs(t, s.Resolve(ctx, row.ID), ErrNotFound)
			require.NoError(t, s.Add(ctx, row))
			require.NoError(t, s.Resolve(ctx, row.ID))
			if kind == "blob" {
				_, err := s.db.ExecContext(ctx, "UPDATE dlq_entries SET status=CAST(status AS BLOB) WHERE id=?", row.ID.String())
				require.NoError(t, err)
			}
			snapshot := func() [4]string {
				t.Helper()
				var data [4]string
				err := s.db.QueryRowContext(ctx, "SELECT typeof(status), CAST(status AS TEXT), updated_at, resolved_at FROM dlq_entries WHERE id=?",
					row.ID.String()).Scan(&data[0], &data[1], &data[2], &data[3])
				require.NoError(t, err)
				return data
			}
			before := snapshot()
			require.Equal(t, kind, before[0])
			require.Equal(t, string(DLQStatusResolved), before[1])
			err := s.Resolve(ctx, row.ID)
			if kind == "blob" {
				require.ErrorIs(t, err, ErrConflict)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, before, snapshot())
			require.ErrorIs(t, s.Discard(ctx, row.ID), ErrConflict)
			require.Equal(t, before, snapshot())
		})
	}
}
