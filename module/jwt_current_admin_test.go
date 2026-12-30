package module

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/environment"
	"github.com/golang-jwt/jwt/v5"
)

type environmentAdminCountingStore struct {
	calls int
}

func (s *environmentAdminCountingStore) Create(context.Context, *environment.Environment) error {
	s.calls++
	return nil
}
func (s *environmentAdminCountingStore) Get(context.Context, string) (*environment.Environment, error) {
	s.calls++
	return &environment.Environment{ID: "env", Name: "test", Secrets: map[string]string{"token": "synthetic-secret"}}, nil
}
func (s *environmentAdminCountingStore) List(context.Context, environment.Filter) ([]environment.Environment, error) {
	s.calls++
	return []environment.Environment{{ID: "env", Secrets: map[string]string{"token": "synthetic-secret"}}}, nil
}
func (s *environmentAdminCountingStore) Update(context.Context, *environment.Environment) error {
	s.calls++
	return nil
}
func (s *environmentAdminCountingStore) Delete(context.Context, string) error {
	s.calls++
	return nil
}

func TestEnvironmentAdminDelegateAuthorization(t *testing.T) {
	for _, backend := range []string{"local", "user_store"} {
		t.Run(backend, func(t *testing.T) {
			j := NewJWTAuthModule("admin-auth", "synthetic-test-secret", time.Hour, "workflow-admin")
			admin := &User{ID: "a", Email: "admin@example.invalid", Metadata: map[string]any{"role": "admin"}}
			operator := &User{ID: "b", Email: "operator@example.invalid", Metadata: map[string]any{"role": "admin"}}
			member := &User{ID: "m", Email: "member@example.invalid", Metadata: map[string]any{"role": "user"}}
			users := j.users
			if backend == "user_store" {
				j.userStore = NewUserStore("test-users")
				users = j.userStore.users
			}
			for _, u := range []*User{admin, operator, member} {
				users[u.Email] = u
			}
			blacklist := NewTokenBlacklistModule("test-blacklist", "memory", "", time.Minute)
			j.SetTokenBlacklist(blacklist)
			mint := func(u *User) string {
				t.Helper()
				token, err := j.generateToken(u)
				if err != nil {
					t.Fatal(err)
				}
				return token
			}
			adminToken, operatorToken, memberToken := mint(admin), mint(operator), mint(member)
			revokedToken := mint(admin)
			valid, claims, err := j.Authenticate(revokedToken)
			jti, _ := claims["jti"].(string)
			if err != nil || !valid || jti == "" {
				t.Fatal("invalid blacklist fixture")
			}
			blacklist.Add(jti, time.Now().Add(time.Hour))

			store := new(environmentAdminCountingStore)
			mux := http.NewServeMux()
			environment.NewHandler(store).RegisterRoutes(mux)
			middleware := NewAuthMiddleware("admin-auth-middleware", "Bearer")
			middleware.RegisterProvider(j)
			h := middleware.Process(j.RequireCurrentAdmin(mux))
			request := func(method, path, token, body string, status int, wantCalls int, wantSecret bool) {
				t.Helper()
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				if token != "" {
					r.Header.Set("Authorization", "Bearer "+token)
				}
				out := httptest.NewRecorder()
				before := store.calls
				h.ServeHTTP(out, r)
				if out.Code != status || store.calls-before != wantCalls || strings.Contains(out.Body.String(), "synthetic-secret") != wantSecret {
					t.Fatalf("%s %s: status=%d calls=%d secret=%t", method, path, out.Code, store.calls-before, strings.Contains(out.Body.String(), "synthetic-secret"))
				}
			}
			const base = "/api/v1/admin/environments"
			for _, route := range []struct{ method, path string }{
				{"GET", base}, {"GET", base + "/env"}, {"POST", base},
				{"PUT", base + "/env"}, {"DELETE", base + "/env"}, {"POST", base + "/env/test"},
			} {
				request(route.method, route.path, "", "{}", http.StatusUnauthorized, 0, false)
				request(route.method, route.path, "invalid", "{}", http.StatusUnauthorized, 0, false)
				request(route.method, route.path, revokedToken, "{}", http.StatusUnauthorized, 0, false)
				request(route.method, route.path, memberToken, "{}", http.StatusForbidden, 0, false)
			}
			request("GET", base, adminToken, "", http.StatusOK, 1, true)
			request("GET", base+"/env", adminToken, "", http.StatusOK, 1, true)
			request("POST", base, adminToken, `{"name":"test","provider":"test","workflow_id":"wf"}`, http.StatusCreated, 1, false)
			request("PUT", base+"/env", adminToken, `{"name":"updated"}`, http.StatusOK, 2, true)
			request("DELETE", base+"/env", adminToken, "", http.StatusOK, 1, false)
			request("POST", base+"/env/test", adminToken, "", http.StatusOK, 1, false)

			// Actual existing role update handler, not a fabricated role claim.
			r := httptest.NewRequest(http.MethodPut, "/api/v1/auth/users/a/role", strings.NewReader(`{"role":"user"}`))
			r.Header.Set("Authorization", "Bearer "+operatorToken)
			out := httptest.NewRecorder()
			middleware.Process(http.HandlerFunc(j.Handle)).ServeHTTP(out, r)
			if out.Code != http.StatusOK {
				t.Fatalf("role update status=%d", out.Code)
			}
			request("GET", base+"/env", adminToken, "", http.StatusForbidden, 0, false)
			request("GET", base+"/env", operatorToken, "", http.StatusOK, 1, true)
			// A token for a deleted/replaced subject must not adopt the new ID.
			replaced := &User{ID: "replacement", Email: admin.Email, Metadata: map[string]any{"role": "admin"}}
			users[admin.Email] = replaced
			request("GET", base+"/env", adminToken, "", http.StatusUnauthorized, 0, false)
		})
	}
}

func TestEnvironmentAdminDelegateMissingAuthority(t *testing.T) {
	store := new(environmentAdminCountingStore)
	mux := http.NewServeMux()
	environment.NewHandler(store).RegisterRoutes(mux)
	var missing *JWTAuthModule
	out := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/api/v1/admin/environments", nil)
	r.Header.Set("Authorization", "Bearer synthetic")
	missing.RequireCurrentAdmin(mux).ServeHTTP(out, r)
	if out.Code != http.StatusUnauthorized || store.calls != 0 {
		t.Fatal("missing authority reached environment store")
	}
}

type currentPrincipalBody struct {
	before func()
	body   io.Reader
}

func (b *currentPrincipalBody) Read(p []byte) (int, error) {
	if b.before != nil {
		before := b.before
		b.before = nil
		before()
	}
	return b.body.Read(p)
}

func TestCurrentAccessPrincipalAdminAndProfile(t *testing.T) {
	for _, backend := range []string{"local", "user_store"} {
		t.Run(backend, func(t *testing.T) {
			j := NewJWTAuthModule("admin-auth", "synthetic-test-secret", time.Hour, "workflow-admin")
			persist := newTestPersistenceStore(t)
			users := j.users
			if backend == "user_store" {
				j.userStore = NewUserStore("test-users")
				j.userStore.persistence = persist
				users = j.userStore.users
			} else {
				j.persistence = persist
			}
			admin := &User{ID: "admin-old", Email: "admin@example.invalid", Name: "Old", Metadata: map[string]any{"role": "admin"}}
			operator := &User{ID: "operator", Email: "operator@example.invalid", Metadata: map[string]any{"role": "admin"}}
			member := &User{ID: "member", Email: "member@example.invalid", Metadata: map[string]any{"role": "user"}}
			for _, u := range []*User{admin, operator, member} {
				users[u.Email] = u
			}
			blacklist := NewTokenBlacklistModule("test-blacklist", "memory", "", time.Minute)
			j.SetTokenBlacklist(blacklist)
			mint := func(u *User) string {
				t.Helper()
				token, err := j.generateToken(u)
				if err != nil {
					t.Fatal(err)
				}
				return token
			}
			adminToken, operatorToken, memberToken := mint(admin), mint(operator), mint(member)
			refresh, err := j.generateRefreshToken(admin)
			if err != nil {
				t.Fatal(err)
			}
			malformed := func(kind any, jti string) string {
				t.Helper()
				claims := jwt.MapClaims{"sub": admin.ID, "email": admin.Email, "iss": j.issuer, "exp": time.Now().Add(time.Hour).Unix()}
				if kind != nil {
					claims["type"] = kind
				}
				if jti != "" {
					claims["jti"] = jti
				}
				token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(j.secret))
				if err != nil {
					t.Fatal(err)
				}
				return token
			}
			revoked := mint(admin)
			valid, claims, err := j.Authenticate(revoked)
			jti, _ := claims["jti"].(string)
			if err != nil || !valid || jti == "" {
				t.Fatal("invalid revocation fixture")
			}
			blacklist.Add(jti, time.Now().Add(time.Hour))
			invalid := []string{"", "invalid", refresh, malformed(nil, ""), malformed([]string{"access"}, "malformed-kind"), malformed("refresh", "refresh-jti"), revoked}
			middleware := NewAuthMiddleware("admin-auth-middleware", "Bearer")
			middleware.RegisterProvider(j)
			h := middleware.Process(http.HandlerFunc(j.Handle))
			request := func(method, path, token string, body io.Reader, want int) *httptest.ResponseRecorder {
				t.Helper()
				r := httptest.NewRequest(method, path, body)
				if token != "" {
					r.Header.Set("Authorization", "Bearer "+token)
				}
				out := httptest.NewRecorder()
				h.ServeHTTP(out, r)
				if out.Code != want {
					t.Fatalf("%s %s status=%d want=%d", method, path, out.Code, want)
				}
				return out
			}
			for _, route := range []struct{ method, path, body string }{
				{"GET", "/api/v1/auth/users", ""},
				{"POST", "/api/v1/auth/users", `{"email":"new@example.invalid","password":"synthetic"}`},
				{"DELETE", "/api/v1/auth/users/member", ""},
				{"PUT", "/api/v1/auth/users/member/role", `{"role":"admin"}`},
			} {
				for _, token := range invalid {
					request(route.method, route.path, token, strings.NewReader(route.body), http.StatusUnauthorized)
				}
				request(route.method, route.path, memberToken, strings.NewReader(route.body), http.StatusForbidden)
			}
			if len(users) != 3 || !j.isAdmin(users[admin.Email]) || j.isAdmin(users[member.Email]) {
				t.Fatal("refused admin request changed users")
			}
			for _, token := range invalid {
				request("GET", "/api/v1/auth/me", token, nil, http.StatusUnauthorized)
				request("PUT", "/api/v1/auth/me", token, strings.NewReader(`{"name":"bad"}`), http.StatusUnauthorized)
			}
			request("GET", "/api/v1/auth/me", memberToken, nil, http.StatusOK)
			request("PUT", "/api/v1/auth/me", memberToken, strings.NewReader(`{"name":"member-updated"}`), http.StatusOK)
			request("GET", "/api/v1/auth/users", operatorToken, nil, http.StatusOK)
			request("POST", "/api/v1/auth/users", operatorToken, strings.NewReader(`{"email":"new@example.invalid","password":"synthetic"}`), http.StatusCreated)
			created := users["new@example.invalid"]
			if created == nil {
				t.Fatal("matched admin create did not write")
			}
			request("DELETE", "/api/v1/auth/users/"+created.ID, operatorToken, nil, http.StatusNoContent)
			if users["new@example.invalid"] != nil {
				t.Fatal("matched admin delete did not write")
			}
			// Decode is after principal resolution. Demotion happens at that
			// exact boundary; the profile must persist the new current role.
			body := &currentPrincipalBody{body: strings.NewReader(`{"name":"Updated"}`), before: func() {
				request("PUT", "/api/v1/auth/users/admin-old/role", operatorToken, strings.NewReader(`{"role":"user"}`), http.StatusOK)
			}}
			out := request("PUT", "/api/v1/auth/me", adminToken, body, http.StatusOK)
			if !strings.Contains(out.Body.String(), `"role":"user"`) || j.isAdmin(users[admin.Email]) || users[admin.Email].Name != "Updated" {
				t.Fatal("profile resurrected a stale role or lost the update")
			}
			rows, err := persist.LoadUsers()
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, row := range rows {
				if row.ID == admin.ID {
					found = row.Name == "Updated" && row.Metadata["role"] == "user"
				}
			}
			if !found {
				t.Fatal("durable profile row resurrected stale authority")
			}
			request("GET", "/api/v1/auth/users", adminToken, nil, http.StatusForbidden)
			refreshBody, err := json.Marshal(map[string]string{"refresh_token": refresh})
			if err != nil {
				t.Fatal(err)
			}
			refreshOut := httptest.NewRecorder()
			j.Handle(refreshOut, httptest.NewRequest("POST", "/api/v1/auth/refresh", strings.NewReader(string(refreshBody))))
			if refreshOut.Code != http.StatusOK {
				t.Fatal("current matching subject refresh refused")
			}
			// Replacing the email must not grant the old token its new identity.
			users[admin.Email] = &User{ID: "replacement", Email: admin.Email, Metadata: map[string]any{"role": "admin"}}
			request("GET", "/api/v1/auth/users", adminToken, nil, http.StatusUnauthorized)
			request("GET", "/api/v1/auth/me", adminToken, nil, http.StatusUnauthorized)
			request("POST", "/api/v1/auth/users", adminToken, strings.NewReader(`{"email":"forbidden@example.invalid","password":"synthetic"}`), http.StatusUnauthorized)
			request("DELETE", "/api/v1/auth/users/member", adminToken, nil, http.StatusUnauthorized)
			request("PUT", "/api/v1/auth/users/member/role", adminToken, strings.NewReader(`{"role":"admin"}`), http.StatusUnauthorized)
			if users["forbidden@example.invalid"] != nil || users[member.Email] == nil || j.isAdmin(users[member.Email]) {
				t.Fatal("replaced identity mutated users")
			}
			refreshOut = httptest.NewRecorder()
			j.Handle(refreshOut, httptest.NewRequest("POST", "/api/v1/auth/refresh", strings.NewReader(string(refreshBody))))
			if refreshOut.Code != http.StatusUnauthorized || strings.Contains(refreshOut.Body.String(), "access_token") {
				t.Fatal("old refresh minted authority for replacement account")
			}
		})
	}
}

func TestCurrentUserWriteFailureDoesNotPublish(t *testing.T) {
	for _, backend := range []string{"local", "user_store"} {
		t.Run(backend, func(t *testing.T) {
			j := NewJWTAuthModule("admin-auth", "synthetic-test-secret", time.Hour, "workflow-admin")
			persist := newTestPersistenceStore(t)
			users := j.users
			if backend == "user_store" {
				j.userStore = NewUserStore("test-users")
				j.userStore.persistence = persist
				users = j.userStore.users
			} else {
				j.persistence = persist
			}
			target := &User{ID: "target", Email: "target@example.invalid", Name: "Original", Metadata: map[string]any{"role": "admin"}}
			operator := &User{ID: "operator", Email: "operator@example.invalid", Metadata: map[string]any{"role": "admin"}}
			for _, u := range []*User{target, operator} {
				users[u.Email] = u
				if err := persistCurrentUser(persist, u); err != nil {
					t.Fatal("cannot seed durable user fixture")
				}
			}
			if _, err := persist.db.Exec(`CREATE TRIGGER reject_target_update BEFORE UPDATE ON users
				WHEN OLD.id = 'target' BEGIN SELECT RAISE(ABORT, 'private-synthetic-persistence-failure'); END`); err != nil {
				t.Fatal("cannot create deterministic update failure")
			}
			mint := func(u *User) string {
				t.Helper()
				token, err := j.generateToken(u)
				if err != nil {
					t.Fatal("cannot mint synthetic credential")
				}
				return token
			}
			targetToken, operatorToken := mint(target), mint(operator)
			middleware := NewAuthMiddleware("admin-auth-middleware", "Bearer")
			middleware.RegisterProvider(j)
			h := middleware.Process(http.HandlerFunc(j.Handle))
			request := func(method, path, token, body string, want int) {
				t.Helper()
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer "+token)
				out := httptest.NewRecorder()
				h.ServeHTTP(out, r)
				if out.Code != want || strings.Contains(out.Body.String(), "private-synthetic-persistence-failure") {
					t.Fatalf("unexpected status/redaction: %s %s status=%d", method, path, out.Code)
				}
				if want == http.StatusInternalServerError && !strings.Contains(out.Body.String(), "user update could not be persisted") {
					t.Fatal("write failure was not reported")
				}
			}
			assertCurrent := func(name, role string) {
				t.Helper()
				current, ok := j.currentUserSnapshot(target.Email, target.ID)
				if !ok || current.Name != name || current.Metadata["role"] != role {
					t.Fatal("in-memory user changed unexpectedly")
				}
				rows, err := persist.LoadUsers()
				if err != nil {
					t.Fatal("cannot read durable user")
				}
				for _, row := range rows {
					if row.ID == target.ID {
						if row.Name != name || row.Metadata["role"] != role {
							t.Fatal("durable user changed unexpectedly")
						}
						return
					}
				}
				t.Fatal("durable user missing")
			}
			request("PUT", "/api/v1/auth/users/target/role", operatorToken, `{"role":"user"}`, http.StatusInternalServerError)
			assertCurrent("Original", "admin")
			request("PUT", "/api/v1/auth/me", targetToken, `{"name":"Updated"}`, http.StatusInternalServerError)
			assertCurrent("Original", "admin")
			if _, err := persist.db.Exec("DROP TRIGGER reject_target_update"); err != nil {
				t.Fatal("cannot release deterministic failure")
			}
			request("PUT", "/api/v1/auth/users/target/role", operatorToken, `{"role":"user"}`, http.StatusOK)
			assertCurrent("Original", "user")
			request("PUT", "/api/v1/auth/me", targetToken, `{"name":"Updated"}`, http.StatusOK)
			assertCurrent("Updated", "user")
			request("GET", "/api/v1/auth/users", targetToken, "", http.StatusForbidden)
		})
	}
}
