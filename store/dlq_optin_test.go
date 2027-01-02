package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Keep constructor function values compatible. The three strict names are
// deliberately absent on the baseline. No optional lookup or legacy fallback.
var (
	_ func() *InMemoryDLQStore               = NewInMemoryDLQStore
	_ func(string) (*SQLiteDLQStore, error)  = NewSQLiteDLQStore
	_ func(*sql.DB) (*SQLiteDLQStore, error) = NewSQLiteDLQStoreFromDB
	_ func() *InMemoryDLQStore               = NewStrictInMemoryDLQStore
	_ func(string) (*SQLiteDLQStore, error)  = NewStrictSQLiteDLQStore
	_ func(*sql.DB) (*SQLiteDLQStore, error) = NewStrictSQLiteDLQStoreFromDB
)

type optInOpaque struct{ labels []string }

func (v optInOpaque) MarshalJSON() ([]byte, error) { return json.Marshal(v.labels) }

type optInEncoderFailure struct{ called *bool }

func (v optInEncoderFailure) MarshalJSON() ([]byte, error) {
	*v.called = true
	return nil, errors.New("fixture encoding failure")
}

func optInGet(t *testing.T, s DLQStore, id uuid.UUID) *DLQEntry {
	t.Helper()
	got, err := s.Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, id, got.ID)
	return got
}

func optInList(t *testing.T, s DLQStore, id uuid.UUID) *DLQEntry {
	t.Helper()
	rows, err := s.List(t.Context(), DLQFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, id, rows[0].ID)
	return rows[0]
}

func optInMissing(t *testing.T, s DLQStore, id uuid.UUID) {
	t.Helper()
	_, err := s.Get(t.Context(), id)
	require.ErrorIs(t, err, ErrNotFound)
	n, err := s.Count(t.Context(), DLQFilter{})
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestDLQOptInLegacyMemory(t *testing.T) {
	ctx := t.Context()
	s := NewInMemoryDLQStore()
	opaque := optInOpaque{[]string{"before"}}
	ch := make(chan int)
	row := &DLQEntry{OriginalEvent: json.RawMessage(`[1]`), Metadata: map[string]any{
		"opaque": opaque, "channel": ch,
		"count": 3, "bytes": []byte("ABC"), "labels": []string{"one"},
	}}
	require.NoError(t, s.Add(ctx, row))
	require.NotEqual(t, uuid.Nil, row.ID)
	require.Equal(t, DLQStatusPending, row.Status)
	require.False(t, row.CreatedAt.IsZero())
	require.Equal(t, row.CreatedAt, row.UpdatedAt)
	row.Metadata["count"] = 4
	row.OriginalEvent[1] = '2'
	opaque.labels[0] = "shared"
	require.NoError(t, s.Resolve(ctx, row.ID))
	got := optInGet(t, s, row.ID)
	require.Equal(t, 3, got.Metadata["count"])
	require.Equal(t, json.RawMessage(`[1]`), got.OriginalEvent)
	require.Equal(t, ch, got.Metadata["channel"])
	require.Equal(t, optInOpaque{[]string{"shared"}}, got.Metadata["opaque"])
	// Sequential characterization only. Legacy callers cannot assume isolation.
	got.Metadata["via_get"] = 5
	require.NotContains(t, row.Metadata, "via_get")
	got.Metadata["labels"].([]string)[0] = "changed"
	got.Metadata["bytes"].([]byte)[0] = 'D'
	got.OriginalEvent[1] = '3'
	require.NotNil(t, got.ResolvedAt)
	*got.ResolvedAt = time.Unix(123, 0)
	listed := optInList(t, s, row.ID)
	require.Equal(t, 5, listed.Metadata["via_get"])
	listed.Metadata["via_list"] = 6
	require.Equal(t, 6, optInGet(t, s, row.ID).Metadata["via_list"])
	require.NotContains(t, row.Metadata, "via_list")
	require.Equal(t, []string{"changed"}, listed.Metadata["labels"])
	require.Equal(t, []byte("DBC"), listed.Metadata["bytes"])
	require.Equal(t, json.RawMessage(`[3]`), listed.OriginalEvent)
	require.Equal(t, time.Unix(123, 0), *listed.ResolvedAt)
	listed.Metadata["opaque"].(optInOpaque).labels[0] = "listed"
	require.Equal(t, "listed", opaque.labels[0])
	replacement := &DLQEntry{ID: row.ID, PipelineName: "replacement"}
	require.NoError(t, s.Add(ctx, replacement))
	require.Equal(t, replacement, optInGet(t, s, row.ID))
}

func TestDLQOptInLegacyEncoder(t *testing.T) {
	// No channel or other unsupported value can short-circuit encoding.
	called := false
	s := NewInMemoryDLQStore()
	row := &DLQEntry{Metadata: map[string]any{"encoder": optInEncoderFailure{&called}}}
	require.NoError(t, s.Add(t.Context(), row))
	for _, read := range []func(*testing.T, DLQStore, uuid.UUID) *DLQEntry{optInGet, optInList} {
		got := read(t, s, row.ID)
		require.Same(t, &called, got.Metadata["encoder"].(optInEncoderFailure).called)
	}
	require.False(t, called)
}

type optInLabels []string

func TestDLQOptInStrictMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, s := t.Context(), NewStrictInMemoryDLQStore()
		id := uuid.New()
		makeRow := func(label any) *DLQEntry {
			return &DLQEntry{ID: id, OriginalEvent: json.RawMessage(`[1]`), Metadata: map[string]any{
				"labels": label, "bytes": []byte("ABC"), "count": 3, "named": optInLabels{"n"}, "nested": map[string][]int{"k": {1, 2}},
			}}
		}
		opaque := func(value string) *DLQEntry { return makeRow(optInOpaque{[]string{value}}) }
		converted := func() *DLQEntry {
			source := optInOpaque{[]string{"blue"}}
			return makeRow(slices.Clone(source.labels))
		}
		rejectFresh := func() {
			in := opaque("blue")
			require.Error(t, s.Add(ctx, in))
			require.Equal(t, opaque("blue"), in)
			optInMissing(t, s, id)
		}
		rejectFresh()
		row := converted()
		require.NoError(t, s.Add(ctx, row))
		require.Equal(t, DLQStatusPending, row.Status)
		require.False(t, row.CreatedAt.IsZero())
		require.Equal(t, row.CreatedAt, row.UpdatedAt)
		mutate := func(r *DLQEntry) {
			r.Metadata["labels"].([]string)[0] = "changed"
			r.Metadata["bytes"].([]byte)[0] = 'Z'
			r.Metadata["named"].(optInLabels)[0] = "other"
			r.Metadata["nested"].(map[string][]int)["k"][0] = 99
			r.Metadata["count"] = 9
			r.OriginalEvent[1] = '5'
		}
		mutate(row)
		require.NoError(t, s.UpdateStatus(ctx, id, DLQStatusResolved))
		before := optInGet(t, s, id)
		require.NotNil(t, before.ResolvedAt)
		require.False(t, before.ResolvedAt.IsZero())
		require.Equal(t, converted().Metadata, before.Metadata)
		require.Equal(t, converted().OriginalEvent, before.OriginalEvent)
		// Build the oracle independently of either returned pointer.
		want := converted()
		want.CreatedAt, want.UpdatedAt, want.Status = row.CreatedAt, before.UpdatedAt, DLQStatusResolved
		resolved := *before.ResolvedAt
		want.ResolvedAt = &resolved
		for _, read := range []func(*testing.T, DLQStore, uuid.UUID) *DLQEntry{optInGet, optInList} {
			got := read(t, s, id)
			require.Equal(t, want, got)
			mutate(got)
			*got.ResolvedAt = time.Time{}
			require.Equal(t, want, optInGet(t, s, id))
		}
		time.Sleep(2 * time.Hour) // virtual clock, strictly past the retention window
		for _, value := range []string{"blue", "red"} {
			replay := opaque(value)
			err := s.Add(ctx, replay)
			if value == "blue" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrConflict)
			}
			require.Equal(t, opaque(value), replay)
			require.Equal(t, want, optInGet(t, s, id))
		}
		require.NoError(t, s.Resolve(ctx, id))
		require.ErrorIs(t, s.Retry(ctx, id), ErrConflict)
		require.Equal(t, want, optInGet(t, s, id))
		n, err := s.Purge(ctx, time.Hour)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		optInMissing(t, s, id)
		rejectFresh()
		require.NoError(t, s.Add(ctx, converted()))
		require.Equal(t, DLQStatusPending, optInGet(t, s, id).Status)
	})
}

// Use the existing registered Go admin mux against the actual supplied store.
// Equal IDs make a mispaired or globally switched instance observable.
func TestDLQOptInInstancePairing(t *testing.T) {
	ctx, id := t.Context(), uuid.New()
	legacy := NewInMemoryDLQStore()
	strict := NewStrictInMemoryDLQStore()
	for _, s := range []DLQStore{legacy, strict} {
		require.NoError(t, s.Add(ctx, &DLQEntry{ID: id}))
	}
	mux := http.NewServeMux()
	NewDLQHandler(strict, nil).RegisterRoutes(mux)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/admin/dlq/"+id.String()+"/resolve", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, DLQStatusResolved, optInGet(t, strict, id).Status)
	require.Equal(t, DLQStatusPending, optInGet(t, legacy, id).Status)
	require.NoError(t, legacy.Add(ctx, &DLQEntry{ID: id, StepName: "new"}))
	require.Equal(t, "new", optInGet(t, legacy, id).StepName)
	require.ErrorIs(t, strict.Add(ctx, &DLQEntry{ID: id, StepName: "new"}), ErrConflict)
}

func TestDLQOptInSQLiteTypes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		open   func(string) (*SQLiteDLQStore, error)
		strict bool
	}{{"legacy", NewSQLiteDLQStore, false}, {"strict", NewStrictSQLiteDLQStore, true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, err := tc.open(filepath.Join(t.TempDir(), "types.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			failed := false
			bad := &DLQEntry{Metadata: map[string]any{"bad": optInEncoderFailure{&failed}}}
			require.Error(t, s.Add(ctx, bad))
			require.True(t, failed)
			require.Equal(t, tc.strict, bad.ID == uuid.Nil)
			require.Equal(t, tc.strict, bad.CreatedAt.IsZero())
			require.Equal(t, tc.strict, bad.UpdatedAt.IsZero())
			if tc.strict {
				require.Empty(t, bad.Status)
			} else {
				require.Equal(t, DLQStatusPending, bad.Status)
			}
			optInMissing(t, s, bad.ID)
			id := uuid.New()
			fresh := func() *DLQEntry {
				return &DLQEntry{ID: id, Metadata: map[string]any{
					"opaque": optInOpaque{[]string{"blue"}}, "bytes": []byte("ABC"), "count": 3,
				}}
			}
			row := fresh()
			require.NoError(t, s.Add(ctx, row))
			require.Equal(t, DLQStatusPending, row.Status)
			require.False(t, row.CreatedAt.IsZero())
			row.Metadata["opaque"].(optInOpaque).labels[0] = "changed"
			for _, read := range []func(*testing.T, DLQStore, uuid.UUID) *DLQEntry{optInGet, optInList} {
				got := read(t, s, id)
				require.Equal(t, map[string]any{"opaque": []any{"blue"}, "bytes": "QUJD", "count": float64(3)}, got.Metadata)
				got.Metadata["opaque"].([]any)[0] = "mutated"
			}
			require.Equal(t, []any{"blue"}, optInGet(t, s, id).Metadata["opaque"])
			replay := fresh()
			err = s.Add(ctx, replay)
			if tc.strict {
				require.NoError(t, err)
				require.Equal(t, fresh(), replay)
				require.Nil(t, optInGet(t, s, id).OriginalEvent)
			} else {
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrConflict)
				require.False(t, replay.CreatedAt.IsZero())
				require.Equal(t, DLQStatusPending, replay.Status)
				require.Equal(t, json.RawMessage{}, optInGet(t, s, id).OriginalEvent)
			}
		})
	}
}
