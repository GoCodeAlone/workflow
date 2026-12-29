package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/GoCodeAlone/modular/modules/auth"
	"github.com/google/uuid"
)

// The existing in-memory implementation owns the actual rows. Wrap only
// errors it really returned, as a persistence implementation may do.
type authAdapter425WrappedStore struct {
	*MockUserStore
	createErrors, updateErrors, deleteErrors int
}

func (s *authAdapter425WrappedStore) Create(ctx context.Context, u *User) error {
	if err := s.MockUserStore.Create(ctx, u); err != nil {
		s.createErrors++
		return fmt.Errorf("fixture create: %w", err)
	}
	return nil
}

func (s *authAdapter425WrappedStore) Update(ctx context.Context, u *User) error {
	if err := s.MockUserStore.Update(ctx, u); err != nil {
		s.updateErrors++
		return fmt.Errorf("fixture update: %w", err)
	}
	return nil
}

func (s *authAdapter425WrappedStore) Delete(ctx context.Context, id uuid.UUID) error {
	if err := s.MockUserStore.Delete(ctx, id); err != nil {
		s.deleteErrors++
		return fmt.Errorf("fixture delete: %w", err)
	}
	return nil
}

func authAdapter425Snapshot(t *testing.T, s *MockUserStore, id uuid.UUID) User {
	t.Helper()
	row, err := s.Get(t.Context(), id)
	if err != nil || row == nil {
		t.Fatal("fixture row unavailable")
	}
	// Detach mutable fields so later comparison is not a shared-pointer
	// oracle. The existing synthetic store returns shallow copies.
	cp := *row
	cp.Metadata = bytes.Clone(cp.Metadata)
	if cp.LastLoginAt != nil {
		stamp := *cp.LastLoginAt
		cp.LastLoginAt = &stamp
	}
	return cp
}

func authAdapter425AssertUnchanged(t *testing.T, s *MockUserStore, before User) {
	t.Helper()
	rows, err := s.List(t.Context(), UserFilter{})
	if err != nil || len(rows) != 1 || !reflect.DeepEqual(authAdapter425Snapshot(t, s, before.ID), before) {
		t.Fatal("failed adapter operation changed or added a stored user")
	}
}

func authAdapter425User(id string) *auth.User {
	login := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return &auth.User{
		ID:           id,
		Email:        "fixture@example.invalid",
		PasswordHash: "synthetic-password-hash",
		Active:       false,
		LastLoginAt:  &login,
		Metadata: map[string]any{
			"region": "fixture",
			"count":  float64(7),
			"nested": map[string]any{"enabled": true},
		},
	}
}

func authAdapter425AssertFields(t *testing.T, got, want *auth.User) {
	t.Helper()
	if got == nil || got.ID != want.ID || got.Email != want.Email ||
		got.PasswordHash != want.PasswordHash || got.Active != want.Active ||
		!got.CreatedAt.Equal(want.CreatedAt) || !got.UpdatedAt.Equal(want.UpdatedAt) ||
		got.LastLoginAt == nil || want.LastLoginAt == nil || !got.LastLoginAt.Equal(*want.LastLoginAt) ||
		!reflect.DeepEqual(got.Metadata, want.Metadata) {
		t.Fatal("adapter user fields or timestamp round trip differ")
	}
}

func TestModularAuthUserStoreAdapter425(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"generated_uuid_round_trip", ""},
		{"explicit_uuid_round_trip", "d537d1c0-33ea-4d7d-8a43-570b58f05956"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewMockUserStore()
			var a auth.UserStore = NewAuthUserStoreAdapter(s)
			u := authAdapter425User(tc.id)
			started := time.Now()
			if err := a.CreateUser(t.Context(), u); err != nil {
				t.Fatal(err)
			}
			finished := time.Now()
			id, err := uuid.Parse(u.ID)
			if err != nil || id == uuid.Nil || (tc.id != "" && u.ID != tc.id) ||
				u.CreatedAt.Before(started) || u.CreatedAt.After(finished) ||
				!u.UpdatedAt.Equal(u.CreatedAt) {
				t.Fatal("create did not return assigned UUID and store timestamps")
			}
			row := authAdapter425Snapshot(t, s, id)
			var metadata map[string]any
			if err := json.Unmarshal(row.Metadata, &metadata); err != nil ||
				row.Email != u.Email || row.PasswordHash != u.PasswordHash || row.Active != u.Active ||
				row.LastLoginAt == nil || !row.LastLoginAt.Equal(*u.LastLoginAt) ||
				!row.CreatedAt.Equal(u.CreatedAt) || !row.UpdatedAt.Equal(u.UpdatedAt) ||
				!reflect.DeepEqual(metadata, u.Metadata) {
				t.Fatal("create did not store exact adapter fields")
			}
			for _, lookup := range []func() (*auth.User, error){
				func() (*auth.User, error) { return a.GetUser(t.Context(), u.ID) },
				func() (*auth.User, error) { return a.GetUserByEmail(t.Context(), u.Email) },
			} {
				got, err := lookup()
				if err != nil {
					t.Fatal(err)
				}
				authAdapter425AssertFields(t, got, u)
			}
		})
	}
	t.Run("update_and_delete_round_trip", func(t *testing.T) {
		s := NewMockUserStore()
		var a auth.UserStore = NewAuthUserStoreAdapter(s)
		u := authAdapter425User("")
		if err := a.CreateUser(t.Context(), u); err != nil {
			t.Fatal(err)
		}
		id := uuid.MustParse(u.ID)
		before := authAdapter425Snapshot(t, s, id)
		u.Email = "updated@example.invalid"
		u.Active = true
		login := u.LastLoginAt.Add(time.Hour)
		u.LastLoginAt = &login
		u.Metadata = map[string]any{"region": "updated", "count": float64(8)}
		started := time.Now()
		if err := a.UpdateUser(t.Context(), u); err != nil {
			t.Fatal(err)
		}
		finished := time.Now()
		row := authAdapter425Snapshot(t, s, id)
		got, err := a.GetUserByEmail(t.Context(), u.Email)
		if err != nil || !row.CreatedAt.Equal(before.CreatedAt) ||
			row.UpdatedAt.Before(started) || row.UpdatedAt.After(finished) {
			t.Fatal("update did not preserve creation time and persist store update time")
		}
		// The adapter exposes persisted update time on readback. Its
		// existing UpdateUser contract does not copy the timestamp back.
		want := *u
		want.UpdatedAt = row.UpdatedAt
		authAdapter425AssertFields(t, got, &want)
		if err := a.DeleteUser(t.Context(), u.ID); err != nil {
			t.Fatal(err)
		}
		if got, err := a.GetUser(t.Context(), u.ID); got != nil || !errors.Is(err, auth.ErrUserNotFound) {
			t.Fatal("deleted UUID remained visible")
		}
		rows, err := s.List(t.Context(), UserFilter{})
		if err != nil || len(rows) != 0 {
			t.Fatal("delete did not remove exact stored row")
		}
	})
	t.Run("wrapped_duplicate_create", func(t *testing.T) {
		s := NewMockUserStore()
		wrapped := &authAdapter425WrappedStore{MockUserStore: s}
		var a auth.UserStore = NewAuthUserStoreAdapter(wrapped)
		u := authAdapter425User("")
		if err := a.CreateUser(t.Context(), u); err != nil {
			t.Fatal(err)
		}
		before := authAdapter425Snapshot(t, s, uuid.MustParse(u.ID))
		duplicate := authAdapter425User("")
		duplicate.PasswordHash = "different-synthetic-hash"
		duplicate.Metadata = map[string]any{"candidate": "duplicate"}
		want := authAdapter425User("")
		want.PasswordHash = "different-synthetic-hash"
		want.Metadata = map[string]any{"candidate": "duplicate"}
		err := a.CreateUser(t.Context(), duplicate)
		if !errors.Is(err, auth.ErrUserAlreadyExists) || wrapped.createErrors != 1 {
			t.Fatal("actual wrapped store duplicate did not map to auth duplicate")
		}
		if !reflect.DeepEqual(duplicate, want) {
			t.Fatal("failed create mutated the caller-owned candidate")
		}
		authAdapter425AssertUnchanged(t, s, before)
	})

	missing := "91c3f48e-eb63-49a1-9e13-aea68ee7243a"
	for _, tc := range []struct {
		name, method, id string
		wrap             bool
	}{
		{"lookup_missing_uuid", "get", missing, false},
		{"lookup_invalid_uuid", "get", "not-a-uuid", false},
		{"lookup_missing_email", "email", missing, false},
		{"update_missing_uuid", "update", missing, false},
		{"update_invalid_uuid", "update", "not-a-uuid", false},
		{"wrapped_missing_update", "update", missing, true},
		{"delete_missing_uuid", "delete", missing, false},
		{"delete_invalid_uuid", "delete", "not-a-uuid", false},
		{"wrapped_missing_delete", "delete", missing, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewMockUserStore()
			wrapped := &authAdapter425WrappedStore{MockUserStore: s}
			var a auth.UserStore = NewAuthUserStoreAdapter(s)
			if tc.wrap {
				a = NewAuthUserStoreAdapter(wrapped)
			}
			seed := authAdapter425User("d537d1c0-33ea-4d7d-8a43-570b58f05956")
			if err := a.CreateUser(t.Context(), seed); err != nil {
				t.Fatal(err)
			}
			before := authAdapter425Snapshot(t, s, uuid.MustParse(seed.ID))
			var err error
			var got *auth.User
			switch tc.method {
			case "get":
				got, err = a.GetUser(t.Context(), tc.id)
			case "email":
				got, err = a.GetUserByEmail(t.Context(), "missing@example.invalid")
			case "update":
				update := authAdapter425User(tc.id)
				update.Email = "must-not-be-stored@example.invalid"
				err = a.UpdateUser(t.Context(), update)
			case "delete":
				err = a.DeleteUser(t.Context(), tc.id)
			default:
				t.Fatal("unknown fixture operation")
			}
			if tc.wrap {
				if tc.method == "update" && wrapped.updateErrors != 1 ||
					tc.method == "delete" && wrapped.deleteErrors != 1 {
					t.Fatal("fixture did not observe the actual wrapped missing store error")
				}
			}
			if got != nil || !errors.Is(err, auth.ErrUserNotFound) {
				// Keep the independent unchanged-row assertion running
				// even when the expected adapter error mapping fails.
				t.Errorf("missing user did not map to auth.ErrUserNotFound: %v", err)
			}
			authAdapter425AssertUnchanged(t, s, before)
		})
	}
}
