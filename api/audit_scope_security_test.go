package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/store"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// unscopedAuditStore simulates a legacy/custom injected AuditStore that honors
// existing filters (action, resource_type, resource_id, user_id, since) but
// ignores AuditFilter.CompanyID. AuditHandler must still refuse to disclose
// foreign or unscoped entries.
type unscopedAuditStore struct{ store.AuditStore }

func (s unscopedAuditStore) Query(ctx context.Context, f store.AuditFilter) ([]*store.AuditEntry, error) {
	f.CompanyID = nil
	return s.AuditStore.Query(ctx, f)
}

type errorAuditStore struct{ err error }

func (s errorAuditStore) Record(_ context.Context, _ *store.AuditEntry) error { return s.err }
func (s errorAuditStore) Query(_ context.Context, _ store.AuditFilter) ([]*store.AuditEntry, error) {
	return nil, s.err
}

type companyAuditHTTPFixture struct {
	signingKey     string
	router         http.Handler
	audit          store.AuditStore
	permissions    *PermissionService
	companyA       uuid.UUID
	companyB       uuid.UUID
	orgUnderA      uuid.UUID
	projInA        uuid.UUID
	projInOrg      uuid.UUID
	wfInOrg        uuid.UUID
	adminA         *store.User
	ownerA         *store.User
	editorA        *store.User
	viewerA        *store.User
	projAdminA     *store.User
	ownerB         *store.User
	orgAdmin       *store.User
	outsider       *store.User
	inactiveAdminA *store.User
	// record writes an audit entry through the backing AuditStore.
	// For real PostgreSQL, CompanyID is intentionally spoofed and derived by SQL.
	record func(ctx context.Context, e *store.AuditEntry, expectedScope *uuid.UUID) error
	// restart, when non-nil, closes and reopens the durable backing store and
	// constructs a fresh HTTP router (simulating full server restart).
	restart func(t *testing.T) http.Handler
}

type companyAuditHTTPFactory func(*testing.T) companyAuditHTTPFixture

func signAuditTestToken(t *testing.T, key string, userID uuid.UUID) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":  userID.String(),
		"exp":  time.Now().Add(time.Hour).Unix(),
		"type": "access",
	}).SignedString([]byte(key))
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return signed
}

func seedCompanyAuditActorsAndRows(
	t *testing.T,
	users store.UserStore,
	companies store.CompanyStore,
	projects store.ProjectStore,
	workflows store.WorkflowStore,
	memberships store.MembershipStore,
	record func(ctx context.Context, e *store.AuditEntry, expectedScope *uuid.UUID) error,
) companyAuditHTTPFixture {
	t.Helper()
	ctx := context.Background()
	f := companyAuditHTTPFixture{
		signingKey: "synthetic-audit-http-test-signing-key",
		companyA:   uuid.New(),
		companyB:   uuid.New(),
		orgUnderA:  uuid.New(),
		projInA:    uuid.New(),
		projInOrg:  uuid.New(),
		wfInOrg:    uuid.New(),
		record:     record,
	}

	makeUser := func(tag string, active bool) *store.User {
		u := &store.User{
			ID:     uuid.New(),
			Email:  fmt.Sprintf("%s-%s@example.invalid", tag, uuid.NewString()[:8]),
			Active: active,
		}
		if err := users.Create(ctx, u); err != nil {
			t.Fatalf("create user %s: %v", tag, err)
		}
		return u
	}

	f.adminA = makeUser("admin-a", true)
	f.ownerA = makeUser("owner-a", true)
	f.editorA = makeUser("editor-a", true)
	f.viewerA = makeUser("viewer-a", true)
	f.projAdminA = makeUser("proj-admin-a", true)
	f.ownerB = makeUser("owner-b", true)
	f.orgAdmin = makeUser("org-admin", true)
	f.outsider = makeUser("outsider", true)
	f.inactiveAdminA = makeUser("inactive-admin-a", false)

	for _, c := range []*store.Company{
		{ID: f.companyA, Name: "Company A", Slug: "co-a-" + f.companyA.String()[:8], OwnerID: f.ownerA.ID},
		{ID: f.companyB, Name: "Company B", Slug: "co-b-" + f.companyB.String()[:8], OwnerID: f.ownerB.ID},
		{ID: f.orgUnderA, Name: "Org Under A", Slug: "org-a-" + f.orgUnderA.String()[:8], OwnerID: f.companyA},
	} {
		if err := companies.Create(ctx, c); err != nil {
			t.Fatalf("create company %s: %v", c.Name, err)
		}
	}

	for _, p := range []*store.Project{
		{ID: f.projInA, CompanyID: f.companyA, Name: "Project A", Slug: "pa-" + f.projInA.String()[:8]},
		{ID: f.projInOrg, CompanyID: f.orgUnderA, Name: "Project Org", Slug: "po-" + f.projInOrg.String()[:8]},
	} {
		if err := projects.Create(ctx, p); err != nil {
			t.Fatalf("create project %s: %v", p.Name, err)
		}
	}

	if err := workflows.Create(ctx, &store.WorkflowRecord{
		ID: f.wfInOrg, ProjectID: f.projInOrg, Name: "Workflow Org", Slug: "wfo-" + f.wfInOrg.String()[:8],
		ConfigYAML: "{}", Status: store.WorkflowStatusDraft, CreatedBy: f.orgAdmin.ID, UpdatedBy: f.orgAdmin.ID,
	}); err != nil {
		t.Fatalf("create workflow: %v", err)
	}

	for _, m := range []*store.Membership{
		{ID: uuid.New(), UserID: f.adminA.ID, CompanyID: f.companyA, Role: store.RoleAdmin},
		{ID: uuid.New(), UserID: f.ownerA.ID, CompanyID: f.companyA, Role: store.RoleOwner},
		{ID: uuid.New(), UserID: f.editorA.ID, CompanyID: f.companyA, Role: store.RoleEditor},
		{ID: uuid.New(), UserID: f.viewerA.ID, CompanyID: f.companyA, Role: store.RoleViewer},
		{ID: uuid.New(), UserID: f.projAdminA.ID, CompanyID: f.companyA, ProjectID: &f.projInA, Role: store.RoleAdmin},
		{ID: uuid.New(), UserID: f.ownerB.ID, CompanyID: f.companyB, Role: store.RoleOwner},
		{ID: uuid.New(), UserID: f.orgAdmin.ID, CompanyID: f.orgUnderA, Role: store.RoleAdmin},
		{ID: uuid.New(), UserID: f.inactiveAdminA.ID, CompanyID: f.companyA, Role: store.RoleAdmin},
	} {
		if err := memberships.Create(ctx, m); err != nil {
			t.Fatalf("create membership: %v", err)
		}
	}

	seedEntries := []struct {
		entry *store.AuditEntry
		scope *uuid.UUID
	}{
		{&store.AuditEntry{Action: "allowed-a", ResourceType: "company", ResourceID: &f.companyA, UserID: &f.adminA.ID, Details: json.RawMessage(`{"note":"a"}`)}, &f.companyA},
		{&store.AuditEntry{Action: "allowed-a-project", ResourceType: "project", ResourceID: &f.projInA, UserID: &f.adminA.ID}, &f.companyA},
		// Deliberately use adminA as actor on a Company B event so ?user_id=adminA tests tenant scoping.
		{&store.AuditEntry{Action: "forbidden-b", ResourceType: "company", ResourceID: &f.companyB, UserID: &f.adminA.ID}, &f.companyB},
		{&store.AuditEntry{Action: "allowed-org", ResourceType: "organization", ResourceID: &f.orgUnderA, UserID: &f.orgAdmin.ID}, &f.orgUnderA},
		{&store.AuditEntry{Action: "allowed-org-workflow", ResourceType: "workflow", ResourceID: &f.wfInOrg, UserID: &f.orgAdmin.ID}, &f.orgUnderA},
		{&store.AuditEntry{Action: "forbidden-unscoped", ResourceType: "unknown", ResourceID: &f.companyA, UserID: &f.adminA.ID, Details: json.RawMessage(`{"company_id":"spoofed"}`)}, nil},
	}
	for _, s := range seedEntries {
		if err := record(ctx, s.entry, s.scope); err != nil {
			t.Fatalf("seed audit entry %s: %v", s.entry.Action, err)
		}
	}

	return f
}

func openMockCompanyAuditFixture(wrapAudit func(store.AuditStore) store.AuditStore) companyAuditHTTPFactory {
	return func(t *testing.T) companyAuditHTTPFixture {
		t.Helper()
		users := store.NewMockUserStore()
		sessions := store.NewMockSessionStore()
		companies := store.NewMockCompanyStore()
		projects := store.NewMockProjectStore()
		workflows := store.NewMockWorkflowStore()
		memberships := store.NewMockMembershipStore()
		rawAudit := store.NewMockAuditStore()

		var audit store.AuditStore = rawAudit
		if wrapAudit != nil {
			audit = wrapAudit(rawAudit)
		}

		record := func(ctx context.Context, e *store.AuditEntry, expectedScope *uuid.UUID) error {
			if expectedScope != nil {
				cid := *expectedScope
				e.CompanyID = &cid
			} else {
				e.CompanyID = nil
			}
			return rawAudit.Record(ctx, e)
		}

		f := seedCompanyAuditActorsAndRows(t, users, companies, projects, workflows, memberships, record)
		f.audit = audit
		f.permissions = NewPermissionService(memberships, workflows, projects)
		f.router = NewRouter(Stores{
			Users:       users,
			Sessions:    sessions,
			Companies:   companies,
			Projects:    projects,
			Workflows:   workflows,
			Memberships: memberships,
			Audit:       audit,
		}, Config{JWTSecret: f.signingKey})
		return f
	}
}

func openPostgresCompanyAuditFixture(t *testing.T) companyAuditHTTPFixture {
	t.Helper()
	dsn := os.Getenv("PG_URL")
	if dsn == "" {
		dsn = os.Getenv("POSTGRES_TEST_URL")
	}
	if dsn == "" {
		t.Skip("PG_URL or POSTGRES_TEST_URL not set")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatalf("PostgreSQL test URL must use postgres/postgresql scheme")
	}

	ctx := context.Background()
	base, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	if err := base.Ping(ctx); err != nil {
		base.Close()
		t.Fatalf("ping postgres: %v", err)
	}
	t.Cleanup(base.Close)

	schema := "api_audit_scope_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatalf("create isolated schema: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := base.Exec(cleanupCtx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Errorf("drop isolated schema %s: %v", schema, err)
		}
	})

	q := parsed.Query()
	q.Set("search_path", schema)
	q.Set("application_name", schema)
	parsed.RawQuery = q.Encode()
	schemaDSN := parsed.String()

	runMigrations := func(t *testing.T) {
		t.Helper()
		migCfg, err := pgxpool.ParseConfig(schemaDSN)
		if err != nil {
			t.Fatalf("parse mig config: %v", err)
		}
		migCfg.MaxConns = 1
		migPool, err := pgxpool.NewWithConfig(context.Background(), migCfg)
		if err != nil {
			t.Fatalf("open mig pool: %v", err)
		}
		defer migPool.Close()
		if err := store.NewMigrator(migPool).Migrate(context.Background()); err != nil {
			t.Fatalf("migrate isolated schema: %v", err)
		}
	}
	runMigrations(t)

	openRouter := func(t *testing.T, signingKey string) (*store.PGStore, http.Handler, *PermissionService) {
		t.Helper()
		pg, err := store.NewPGStore(context.Background(), store.PGConfig{URL: schemaDSN, MaxConns: 8})
		if err != nil {
			t.Fatalf("NewPGStore: %v", err)
		}
		t.Cleanup(pg.Close)
		perms := NewPermissionService(pg.Memberships(), pg.Workflows(), pg.Projects())
		router := NewRouter(Stores{
			Users:       pg.Users(),
			Sessions:    pg.Sessions(),
			Companies:   pg.Companies(),
			Projects:    pg.Projects(),
			Workflows:   pg.Workflows(),
			Memberships: pg.Memberships(),
			Links:       pg.CrossWorkflowLinks(),
			Executions:  pg.Executions(),
			Logs:        pg.Logs(),
			Audit:       pg.Audit(),
			IAM:         pg.IAM(),
		}, Config{JWTSecret: signingKey})
		return pg, router, perms
	}

	const key = "synthetic-audit-http-test-signing-key"
	pg, router, perms := openRouter(t, key)
	activePG := pg

	record := func(ctx context.Context, e *store.AuditEntry, expectedScope *uuid.UUID) error {
		// Deliberately spoof CompanyID before calling PostgreSQL Record; the
		// database must derive authoritative scope solely from resource ancestry.
		spoof := uuid.New()
		e.CompanyID = &spoof
		if err := activePG.Audit().Record(ctx, e); err != nil {
			return err
		}
		if (e.CompanyID == nil) != (expectedScope == nil) || (expectedScope != nil && *e.CompanyID != *expectedScope) {
			return fmt.Errorf("pg derived scope for %s = %v, want %v", e.Action, e.CompanyID, expectedScope)
		}
		return nil
	}

	f := seedCompanyAuditActorsAndRows(t, pg.Users(), pg.Companies(), pg.Projects(), pg.Workflows(), pg.Memberships(), record)
	f.audit = pg.Audit()
	f.permissions = perms
	f.router = router
	f.restart = func(t *testing.T) http.Handler {
		t.Helper()
		activePG.Close()
		runMigrations(t)
		reopened, newRouter, _ := openRouter(t, f.signingKey)
		activePG = reopened
		return newRouter
	}
	return f
}

func runCompanyAuditHTTPContract(t *testing.T, open companyAuditHTTPFactory) {
	t.Helper()

	assertHTTPContract := func(t *testing.T, router http.Handler, f companyAuditHTTPFixture) {
		t.Helper()
		cases := []struct {
			name        string
			user        *store.User
			rawToken    string
			path        string
			wantStatus  int
			wantActions []string
		}{
			// Authorized reads with spoofed query param and exact scoping.
			{
				name:        "admin own company ignores spoofed company_id",
				user:        f.adminA,
				path:        "/api/v1/companies/" + f.companyA.String() + "/audit?company_id=" + f.companyB.String(),
				wantStatus:  http.StatusOK,
				wantActions: []string{"allowed-a", "allowed-a-project"},
			},
			{
				name:        "owner own company",
				user:        f.ownerA,
				path:        "/api/v1/companies/" + f.companyA.String() + "/audit",
				wantStatus:  http.StatusOK,
				wantActions: []string{"allowed-a", "allowed-a-project"},
			},
			{
				name:        "owner B own company",
				user:        f.ownerB,
				path:        "/api/v1/companies/" + f.companyB.String() + "/audit",
				wantStatus:  http.StatusOK,
				wantActions: []string{"forbidden-b"},
			},
			{
				name:        "org admin own org sees org and descendant resources only",
				user:        f.orgAdmin,
				path:        "/api/v1/companies/" + f.orgUnderA.String() + "/audit",
				wantStatus:  http.StatusOK,
				wantActions: []string{"allowed-org", "allowed-org-workflow"},
			},
			// Query filters stay strictly within tenant scope.
			{
				name:        "filter by own action",
				user:        f.adminA,
				path:        "/api/v1/companies/" + f.companyA.String() + "/audit?action=allowed-a",
				wantStatus:  http.StatusOK,
				wantActions: []string{"allowed-a"},
			},
			{
				name:        "filter by foreign action returns empty array",
				user:        f.adminA,
				path:        "/api/v1/companies/" + f.companyA.String() + "/audit?action=forbidden-b",
				wantStatus:  http.StatusOK,
				wantActions: []string{},
			},
			{
				name:        "filter by foreign resource_id returns empty array",
				user:        f.adminA,
				path:        "/api/v1/companies/" + f.companyA.String() + "/audit?resource_id=" + f.companyB.String(),
				wantStatus:  http.StatusOK,
				wantActions: []string{},
			},
			{
				name:        "filter by shared user_id stays scoped to company A",
				user:        f.adminA,
				path:        "/api/v1/companies/" + f.companyA.String() + "/audit?user_id=" + f.adminA.ID.String(),
				wantStatus:  http.StatusOK,
				wantActions: []string{"allowed-a", "allowed-a-project"},
			},
			{
				name:        "filter by resource_type within org",
				user:        f.orgAdmin,
				path:        "/api/v1/companies/" + f.orgUnderA.String() + "/audit?resource_type=workflow",
				wantStatus:  http.StatusOK,
				wantActions: []string{"allowed-org-workflow"},
			},
			{
				name:        "filter by since within company A",
				user:        f.adminA,
				path:        "/api/v1/companies/" + f.companyA.String() + "/audit?since=" + url.QueryEscape(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)),
				wantStatus:  http.StatusOK,
				wantActions: []string{"allowed-a", "allowed-a-project"},
			},
			// Tenant-denial and authorization classification cases.
			{
				name:       "admin A denied foreign company B",
				user:       f.adminA,
				path:       "/api/v1/companies/" + f.companyB.String() + "/audit",
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "owner B denied foreign company A",
				user:       f.ownerB,
				path:       "/api/v1/companies/" + f.companyA.String() + "/audit",
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "parent company admin denied child org without org membership",
				user:       f.adminA,
				path:       "/api/v1/companies/" + f.orgUnderA.String() + "/audit",
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "parent company owner denied child org without org membership",
				user:       f.ownerA,
				path:       "/api/v1/companies/" + f.orgUnderA.String() + "/audit",
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "child org admin denied parent company",
				user:       f.orgAdmin,
				path:       "/api/v1/companies/" + f.companyA.String() + "/audit",
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "editor own company denied",
				user:       f.editorA,
				path:       "/api/v1/companies/" + f.companyA.String() + "/audit",
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "viewer own company denied",
				user:       f.viewerA,
				path:       "/api/v1/companies/" + f.companyA.String() + "/audit",
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "project-only admin denied company audit",
				user:       f.projAdminA,
				path:       "/api/v1/companies/" + f.companyA.String() + "/audit",
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "authenticated outsider denied",
				user:       f.outsider,
				path:       "/api/v1/companies/" + f.companyA.String() + "/audit",
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "inactive admin denied unauthorized",
				user:       f.inactiveAdminA,
				path:       "/api/v1/companies/" + f.companyA.String() + "/audit",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "anonymous request denied unauthorized",
				path:       "/api/v1/companies/" + f.companyA.String() + "/audit",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "wrong-secret token denied unauthorized",
				rawToken:   signAuditTestToken(t, "wrong-signing-key", f.adminA.ID),
				path:       "/api/v1/companies/" + f.companyA.String() + "/audit",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "invalid company uuid rejected with bad request",
				user:       f.adminA,
				path:       "/api/v1/companies/not-a-uuid/audit",
				wantStatus: http.StatusBadRequest,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, tc.path, nil)
				switch {
				case tc.rawToken != "":
					req.Header.Set("Authorization", "Bearer "+tc.rawToken)
				case tc.user != nil:
					req.Header.Set("Authorization", "Bearer "+signAuditTestToken(t, f.signingKey, tc.user.ID))
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
				}
				body := rec.Body.String()
				if tc.wantStatus != http.StatusOK {
					for _, sensitive := range []string{"allowed-a", "allowed-org", "forbidden-b", "forbidden-unscoped"} {
						if strings.Contains(body, sensitive) {
							t.Errorf("denied response leaked audit action %q", sensitive)
						}
					}
					return
				}

				if strings.Contains(body, `"company_id"`) {
					t.Errorf("internal scope or spoofed company_id exposed in wire response: %s", body)
				}
				var envelope struct {
					Data []store.AuditEntry `json:"data"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
					t.Fatalf("unmarshal audit envelope: %v (body=%s)", err, body)
				}
				if envelope.Data == nil {
					t.Fatalf("expected JSON array in data envelope, got null (body=%s)", body)
				}
				entries := envelope.Data
				want := make(map[string]bool, len(tc.wantActions))
				for _, a := range tc.wantActions {
					want[a] = true
				}
				if len(entries) != len(want) {
					t.Fatalf("got %d entries, want %d (body=%s)", len(entries), len(want), body)
				}
				for _, e := range entries {
					if !want[e.Action] {
						t.Errorf("unexpected audit action %q in response", e.Action)
					}
					if e.Action == "forbidden-unscoped" {
						t.Errorf("unscoped audit row disclosed")
					}
				}
			})
		}
	}

	t.Run("access-scoping-and-denials", func(t *testing.T) {
		f := open(t)
		assertHTTPContract(t, f.router, f)
	})

	t.Run("direct-handler-boundary", func(t *testing.T) {
		f := open(t)
		h := NewAuditHandler(f.audit, f.permissions)

		// Invalid company UUID directly to handler returns 400.
		reqBadID := httptest.NewRequest(http.MethodGet, "/api/v1/companies/not-a-uuid/audit", nil)
		reqBadID.SetPathValue("id", "not-a-uuid")
		reqBadID = reqBadID.WithContext(SetUserContext(reqBadID.Context(), f.adminA))
		rec := httptest.NewRecorder()
		h.Query(rec, reqBadID)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("direct handler bad id status = %d, want 400", rec.Code)
		}

		// Unauthenticated call directly to handler returns 401.
		reqNoAuth := httptest.NewRequest(http.MethodGet, "/api/v1/companies/"+f.companyA.String()+"/audit", nil)
		reqNoAuth.SetPathValue("id", f.companyA.String())
		rec = httptest.NewRecorder()
		h.Query(rec, reqNoAuth)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("direct handler unauth status = %d, want 401", rec.Code)
		}

		// Cross-tenant admin directly to handler returns 403.
		reqForeign := httptest.NewRequest(http.MethodGet, "/api/v1/companies/"+f.companyB.String()+"/audit", nil)
		reqForeign.SetPathValue("id", f.companyB.String())
		reqForeign = reqForeign.WithContext(SetUserContext(reqForeign.Context(), f.adminA))
		rec = httptest.NewRecorder()
		h.Query(rec, reqForeign)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("direct handler foreign admin status = %d, want 403", rec.Code)
		}

		// Backing store error returns 500 without leaking audit data.
		hErr := NewAuditHandler(errorAuditStore{err: fmt.Errorf("synthetic query failure")}, f.permissions)
		reqErr := httptest.NewRequest(http.MethodGet, "/api/v1/companies/"+f.companyA.String()+"/audit", nil)
		reqErr.SetPathValue("id", f.companyA.String())
		reqErr = reqErr.WithContext(SetUserContext(reqErr.Context(), f.adminA))
		rec = httptest.NewRecorder()
		hErr.Query(rec, reqErr)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("direct handler store error status = %d, want 500", rec.Code)
		}
	})

	t.Run("concurrent-http-reads-and-audit-writes", func(t *testing.T) {
		f := open(t)
		const iterations = 10
		var wg sync.WaitGroup
		errCh := make(chan error, iterations*10)

		tokenAdminA := signAuditTestToken(t, f.signingKey, f.adminA.ID)
		tokenOwnerB := signAuditTestToken(t, f.signingKey, f.ownerB.ID)
		tokenOrgAdmin := signAuditTestToken(t, f.signingKey, f.orgAdmin.ID)
		tokenProjAdminA := signAuditTestToken(t, f.signingKey, f.projAdminA.ID)

		writeLoop := func(prefix, resType string, rid *uuid.UUID, scope *uuid.UUID) {
			defer wg.Done()
			for i := range iterations {
				e := &store.AuditEntry{
					Action:       fmt.Sprintf("%s-%d", prefix, i),
					ResourceType: resType,
					ResourceID:   rid,
					UserID:       &f.adminA.ID,
				}
				if err := f.record(context.Background(), e, scope); err != nil {
					errCh <- fmt.Errorf("record %s: %w", e.Action, err)
					return
				}
			}
		}

		readAllowed := func(token string, company uuid.UUID, forbiddenSubstrings ...string) {
			defer wg.Done()
			for range iterations {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/companies/"+company.String()+"/audit", nil)
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				f.router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					errCh <- fmt.Errorf("allowed query for %s got status %d", company, rec.Code)
					return
				}
				body := rec.Body.String()
				if strings.Contains(body, `"company_id"`) {
					errCh <- fmt.Errorf("response leaked company_id field")
					return
				}
				for _, bad := range forbiddenSubstrings {
					if strings.Contains(body, bad) {
						errCh <- fmt.Errorf("tenant %s response leaked %q", company, bad)
						return
					}
				}
			}
		}

		readDenied := func(token string, company uuid.UUID) {
			defer wg.Done()
			for range iterations {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/companies/"+company.String()+"/audit", nil)
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				f.router.ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden {
					errCh <- fmt.Errorf("denied query for %s got status %d, want 403", company, rec.Code)
					return
				}
			}
		}

		wg.Add(9)
		go writeLoop("conc-a", "company", &f.companyA, &f.companyA)
		go writeLoop("conc-b", "company", &f.companyB, &f.companyB)
		go writeLoop("conc-org", "workflow", &f.wfInOrg, &f.orgUnderA)
		go writeLoop("conc-unscoped", "unknown", &f.companyA, nil)
		go readAllowed(tokenAdminA, f.companyA, "forbidden-b", "conc-b-", "allowed-org", "conc-org-", "forbidden-unscoped", "conc-unscoped-")
		go readAllowed(tokenOwnerB, f.companyB, "allowed-a", "conc-a-", "allowed-org", "conc-org-", "forbidden-unscoped", "conc-unscoped-")
		go readAllowed(tokenOrgAdmin, f.orgUnderA, "allowed-a", "conc-a-", "forbidden-b", "conc-b-", "forbidden-unscoped", "conc-unscoped-")
		go readDenied(tokenAdminA, f.companyB)
		go readDenied(tokenProjAdminA, f.companyA)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Error(err)
		}
	})

	t.Run("restart-preserves-http-audit-contract", func(t *testing.T) {
		f := open(t)
		if f.restart == nil {
			t.Skip("in-memory mock store does not persist across process restart")
		}
		restartedRouter := f.restart(t)
		assertHTTPContract(t, restartedRouter, f)
	})
}

func TestCompanyAuditContract_MockStore(t *testing.T) {
	runCompanyAuditHTTPContract(t, openMockCompanyAuditFixture(nil))
}

func TestCompanyAuditContract_FilterIgnoringStore(t *testing.T) {
	runCompanyAuditHTTPContract(t, openMockCompanyAuditFixture(func(inner store.AuditStore) store.AuditStore {
		return unscopedAuditStore{AuditStore: inner}
	}))
}

func TestCompanyAuditContract_Postgres(t *testing.T) {
	runCompanyAuditHTTPContract(t, openPostgresCompanyAuditFixture)
}
