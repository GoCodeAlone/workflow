package module

import (
	"errors"
	"maps"
	"net/http"
	"strings"
)

// RequireCurrentAdmin protects a delegate at its actual HTTP service boundary.
// Token claims authenticate a specific subject, but the current user store
// supplies the role. A stale signed admin claim is not current authorization.
func (j *JWTAuthModule) RequireCurrentAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if next == nil {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		user, err := j.currentAccessPrincipal(r)
		if err != nil {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if !j.isAdmin(user) {
			http.Error(w, "admin role required", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

var errCurrentAccessPrincipal = errors.New("authentication required")

// currentAccessPrincipal is deliberately narrower than the legacy generic
// Authenticate contract: interactive profile/admin operations require an
// access token for the exact current account, not a refresh credential.
func (j *JWTAuthModule) currentAccessPrincipal(r *http.Request) (*User, error) {
	if j == nil || r == nil {
		return nil, errCurrentAccessPrincipal
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return nil, errCurrentAccessPrincipal
	}
	valid, claims, err := j.Authenticate(token)
	if err != nil || !valid {
		return nil, errCurrentAccessPrincipal
	}
	if kind, present := claims["type"]; present {
		if value, ok := kind.(string); !ok || value != "access" {
			return nil, errCurrentAccessPrincipal
		}
	}
	email, _ := claims["email"].(string)
	id, _ := claims["sub"].(string)
	jti, _ := claims["jti"].(string)
	if email == "" || id == "" || jti == "" {
		return nil, errCurrentAccessPrincipal
	}
	user, ok := j.currentUserSnapshot(email, id)
	if !ok {
		return nil, errCurrentAccessPrincipal
	}
	return user, nil
}

// Snapshot current identity and role at the owning mutex. Do not return the
// mutable store pointer to a request which can outlive that observation.
func (j *JWTAuthModule) currentUserSnapshot(email, id string) (*User, bool) {
	copyUser := func(u *User) (*User, bool) {
		if u == nil || id == "" || u.ID != id || u.Email != email {
			return nil, false
		}
		next := *u
		next.Metadata = maps.Clone(u.Metadata)
		return &next, true
	}
	if s := j.userStore; s != nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return copyUser(s.users[email])
	}
	j.mu.RLock()
	defer j.mu.RUnlock()
	return copyUser(j.users[email])
}

// Both profile and role writers reload exact current identity under the same
// owning mutex, copy on write, and persist before releasing that mutex. In
// particular, a delayed profile request cannot save an earlier admin role.
func (j *JWTAuthModule) updateCurrentUser(email, id string, change func(*User)) (*User, bool, error) {
	copyUpdate := func(u *User) *User {
		next := *u
		next.Metadata = maps.Clone(u.Metadata)
		change(&next)
		return &next
	}
	result := func(u *User) *User {
		next := *u
		next.Metadata = maps.Clone(u.Metadata)
		return &next
	}
	if s := j.userStore; s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		u := s.users[email]
		if u == nil || id == "" || u.ID != id || u.Email != email {
			return nil, false, nil
		}
		next := copyUpdate(u)
		if err := persistCurrentUser(s.persistence, next); err != nil {
			return nil, true, err
		}
		s.users[email] = next
		return result(next), true, nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	u := j.users[email]
	if u == nil || id == "" || u.ID != id || u.Email != email {
		return nil, false, nil
	}
	next := copyUpdate(u)
	if err := persistCurrentUser(j.persistence, next); err != nil {
		return nil, true, err
	}
	j.users[email] = next
	return result(next), true, nil
}

// Persist before publishing the replacement. A failed durable write cannot
// be reported as a successful role change or exposed as committed memory.
func persistCurrentUser(store *PersistenceStore, user *User) error {
	if store == nil {
		return nil
	}
	return store.SaveUser(UserRecord{
		ID: user.ID, Email: user.Email, Name: user.Name, PasswordHash: user.PasswordHash,
		Metadata: user.Metadata, CreatedAt: user.CreatedAt,
	})
}

func (j *JWTAuthModule) setCurrentUserRole(email, id, role string) (*User, bool, error) {
	return j.updateCurrentUser(email, id, func(next *User) {
		if next.Metadata == nil {
			next.Metadata = make(map[string]any)
		}
		next.Metadata["role"] = role
	})
}
