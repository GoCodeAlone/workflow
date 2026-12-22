package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/store"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

type hierarchyReadVersions struct{ *mockWorkflowStore }

func (m hierarchyReadVersions) GetVersion(ctx context.Context, id uuid.UUID, version int) (*store.WorkflowRecord, error) {
	wf, err := m.Get(ctx, id)
	if err != nil || version != 1 {
		return nil, store.ErrNotFound
	}
	return wf, nil
}
func (m hierarchyReadVersions) ListVersions(ctx context.Context, id uuid.UUID) ([]*store.WorkflowRecord, error) {
	wf, err := m.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return []*store.WorkflowRecord{wf}, nil
}

// Match the real PostgreSQL list filters so foreign rows in the fixtures
// exercise the actual query parameters supplied by the handlers.
type hierarchyReadMemberships struct{ *mockMembershipStore }

func (m hierarchyReadMemberships) List(ctx context.Context, f store.MembershipFilter) ([]*store.Membership, error) {
	rows, err := m.mockMembershipStore.List(ctx, f)
	if err != nil {
		return nil, err
	}
	var result []*store.Membership
	for _, row := range rows {
		if f.ProjectID != nil && (row.ProjectID == nil || *row.ProjectID != *f.ProjectID) {
			continue
		}
		result = append(result, row)
	}
	return result, nil
}

type hierarchyReadProjects struct{ *mockProjectStore }

func (m hierarchyReadProjects) List(ctx context.Context, f store.ProjectFilter) ([]*store.Project, error) {
	rows, err := m.mockProjectStore.List(ctx, f)
	if err != nil {
		return nil, err
	}
	var result []*store.Project
	for _, row := range rows {
		if f.CompanyID != nil && row.CompanyID != *f.CompanyID {
			continue
		}
		result = append(result, row)
	}
	return result, nil
}

func TestHierarchyReadsRequireScopedViewerViaRouter(t *testing.T) {
	const signingKey = "synthetic-hierarchy-read-test-signing-key"
	const marker = "synthetic-private-configuration"
	companies := newMockCompanyStore()
	users := newMockUserStore()
	memberships := hierarchyReadMemberships{&mockMembershipStore{}}
	parentID, orgID, projectID, workflowID, otherID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	companies.companies[parentID] = &store.Company{ID: parentID, OwnerID: uuid.New(), Name: marker}
	companies.companies[orgID] = &store.Company{ID: orgID, OwnerID: parentID, Name: marker}
	companies.companies[otherID] = &store.Company{ID: otherID, OwnerID: uuid.New(), Name: "other"}
	foreignOrgID, foreignProjectID, foreignWorkflowID, orphanID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	companies.companies[foreignOrgID] = &store.Company{ID: foreignOrgID, OwnerID: otherID, Name: "foreign"}
	companies.companies[orphanID] = &store.Company{ID: orphanID, OwnerID: uuid.New(), Name: "orphan"}
	projects := hierarchyReadProjects{&mockProjectStore{projects: map[uuid.UUID]*store.Project{
		projectID:        {ID: projectID, CompanyID: orgID, Name: marker},
		foreignProjectID: {ID: foreignProjectID, CompanyID: foreignOrgID, Name: "foreign"},
	}}}
	workflows := hierarchyReadVersions{&mockWorkflowStore{workflows: map[uuid.UUID]*store.WorkflowRecord{
		workflowID:        {ID: workflowID, ProjectID: projectID, CreatedBy: uuid.New(), Name: marker, ConfigYAML: marker, Version: 1},
		foreignWorkflowID: {ID: foreignWorkflowID, ProjectID: foreignProjectID, CreatedBy: uuid.New(), Name: "foreign"},
	}}}
	newUser := func(company uuid.UUID, proj *uuid.UUID) *store.User {
		user := &store.User{ID: uuid.New(), Active: true}
		users.users[user.ID] = user
		if company != uuid.Nil {
			if err := memberships.Create(context.Background(), &store.Membership{
				ID: uuid.New(), UserID: user.ID, CompanyID: company, ProjectID: proj, Role: store.RoleViewer,
			}); err != nil {
				t.Fatal(err)
			}
		}
		return user
	}
	parentViewer := newUser(parentID, nil)
	orgViewer := newUser(orgID, nil)
	projectViewer := newUser(orgID, &projectID)
	otherViewer := newUser(otherID, nil)
	ordinary := newUser(uuid.Nil, nil)
	// Separate foreign company/project and a historical mismatched ancestry
	// membership must not appear in a correctly scoped member list.
	foreignMember := newUser(otherID, &foreignProjectID)
	inconsistentMember := newUser(otherID, &projectID)
	orphanViewer := newUser(orphanID, nil)
	router := NewRouter(Stores{
		Users: users, Sessions: newMockSessionStore(), Companies: companies,
		Memberships: memberships, Projects: projects, Workflows: workflows,
	}, Config{JWTSecret: signingKey})

	cases := []struct {
		name, path     string
		allowed        []*store.User
		containsMarker bool
	}{
		{"company detail", "/companies/" + parentID.String(), []*store.User{parentViewer}, true},
		{"company members", "/companies/" + parentID.String() + "/members", []*store.User{parentViewer}, false},
		{"organization list", "/companies/" + parentID.String() + "/organizations", []*store.User{parentViewer}, true},
		{"organization detail", "/organizations/" + orgID.String(), []*store.User{orgViewer, parentViewer}, true},
		{"project list", "/organizations/" + orgID.String() + "/projects", []*store.User{orgViewer}, true},
		{"project detail", "/projects/" + projectID.String(), []*store.User{orgViewer, projectViewer}, true},
		{"project members", "/projects/" + projectID.String() + "/members", []*store.User{orgViewer, projectViewer}, false},
		{"workflow list", "/projects/" + projectID.String() + "/workflows", []*store.User{orgViewer, projectViewer}, true},
		{"workflow detail", "/workflows/" + workflowID.String(), []*store.User{orgViewer, projectViewer}, true},
		{"workflow status", "/workflows/" + workflowID.String() + "/status", []*store.User{orgViewer, projectViewer}, false},
		{"workflow versions", "/workflows/" + workflowID.String() + "/versions", []*store.User{orgViewer, projectViewer}, true},
		{"workflow historical version", "/workflows/" + workflowID.String() + "/versions/1", []*store.User{orgViewer, projectViewer}, true},
		{"workflow permissions", "/workflows/" + workflowID.String() + "/permissions", []*store.User{orgViewer, projectViewer}, false},
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/organizations/"+orphanID.String(), nil)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": orphanViewer.ID.String(), "exp": time.Now().Add(time.Hour).Unix(), "type": "access",
	}).SignedString([]byte(signingKey))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("orphan organization: status = %d, want 404", rec.Code)
	}

	for _, tc := range cases {
		for name, user := range map[string]*store.User{
			"parent": parentViewer, "organization": orgViewer, "project": projectViewer,
			"unrelated": otherViewer, "ordinary": ordinary, "anonymous": nil,
		} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1"+tc.path, nil)
				want := http.StatusForbidden
				if user == nil {
					want = http.StatusUnauthorized
				} else {
					tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
						"sub": user.ID.String(), "exp": time.Now().Add(time.Hour).Unix(), "type": "access",
					}).SignedString([]byte(signingKey))
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("Authorization", "Bearer "+tok)
					for _, allowed := range tc.allowed {
						if user == allowed {
							want = http.StatusOK
						}
					}
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != want {
					t.Errorf("status = %d, want %d", rec.Code, want)
				}
				if want != http.StatusOK && strings.Contains(rec.Body.String(), marker) {
					t.Fatal("unauthorized response contained tenant data")
				}
				if want == http.StatusOK {
					for _, foreign := range []string{foreignOrgID.String(), foreignProjectID.String(), foreignWorkflowID.String(), foreignMember.ID.String(), inconsistentMember.ID.String()} {
						if strings.Contains(rec.Body.String(), foreign) {
							t.Fatal("authorized list contained foreign tenant data")
						}
					}
				}
				if want == http.StatusOK && tc.containsMarker && !strings.Contains(rec.Body.String(), marker) {
					t.Fatal("authorized response did not contain expected data")
				}
			})
		}
	}
}

// The project may disappear or become unreadable after authorization, before
// the handler can resolve the company-scoped membership query.
type hierarchyReadSecondLookupFailure struct {
	*mockProjectStore
	failure error
	gets    int
}

func (m *hierarchyReadSecondLookupFailure) Get(ctx context.Context, id uuid.UUID) (*store.Project, error) {
	m.gets++
	if m.gets > 1 {
		return nil, m.failure
	}
	return m.mockProjectStore.Get(ctx, id)
}

type hierarchyReadNoListOnFailedScope struct {
	*mockMembershipStore
	lists int
}

func (m *hierarchyReadNoListOnFailedScope) List(ctx context.Context, f store.MembershipFilter) ([]*store.Membership, error) {
	m.lists++
	return m.mockMembershipStore.List(ctx, f)
}

func TestHierarchyMemberReadsFailClosedAfterAuthorization(t *testing.T) {
	const secret = "synthetic-hierarchy-scope-failure-key"
	const diagnostic = "synthetic-private-store-failure"
	for _, route := range []string{"members", "permissions"} {
		for _, failure := range []struct {
			name   string
			err    error
			status int
		}{
			{"deleted", store.ErrNotFound, http.StatusNotFound},
			{"unavailable", errors.New(diagnostic), http.StatusInternalServerError},
		} {
			t.Run(route+"/"+failure.name, func(t *testing.T) {
				companyID, projectID, workflowID, userID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
				users := newMockUserStore()
				users.users[userID] = &store.User{ID: userID, Active: true}
				projects := &hierarchyReadSecondLookupFailure{
					mockProjectStore: &mockProjectStore{projects: map[uuid.UUID]*store.Project{
						projectID: {ID: projectID, CompanyID: companyID},
					}},
					failure: failure.err,
				}
				memberships := &hierarchyReadNoListOnFailedScope{mockMembershipStore: &mockMembershipStore{}}
				if err := memberships.Create(t.Context(), &store.Membership{
					ID: uuid.New(), UserID: userID, CompanyID: companyID, Role: store.RoleViewer,
				}); err != nil {
					t.Fatal(err)
				}
				workflows := &mockWorkflowStore{workflows: map[uuid.UUID]*store.WorkflowRecord{
					workflowID: {ID: workflowID, ProjectID: projectID},
				}}
				router := NewRouter(Stores{
					Users: users, Sessions: newMockSessionStore(), Companies: newMockCompanyStore(),
					Projects: projects, Memberships: memberships, Workflows: workflows,
				}, Config{JWTSecret: secret})
				path := "/api/v1/projects/" + projectID.String() + "/members"
				if route == "permissions" {
					path = "/api/v1/workflows/" + workflowID.String() + "/permissions"
				}
				token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
					"sub": userID.String(), "exp": time.Now().Add(time.Hour).Unix(), "type": "access",
				}).SignedString([]byte(secret))
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != failure.status || projects.gets != 2 || memberships.lists != 0 {
					t.Fatalf("status=%d want=%d; project reads=%d want=2; member lists=%d want=0", rec.Code, failure.status, projects.gets, memberships.lists)
				}
				if strings.Contains(rec.Body.String(), diagnostic) {
					t.Fatal("response leaked internal store error")
				}
			})
		}
	}
}
