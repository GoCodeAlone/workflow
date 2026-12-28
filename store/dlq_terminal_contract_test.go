package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GoCodeAlone/modular/statetest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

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
	for _, factory := range dlqStoreFactories(t) {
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
	for _, factory := range dlqStoreFactories(t) {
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
	for _, factory := range dlqStoreFactories(t) {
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
	for _, factory := range dlqStoreFactories(t) {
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
		ctx, s := t.Context(), NewInMemoryDLQStore()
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
