package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/store"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func TestOrgMutationAuthorizationViaRouter(t *testing.T) {
	const signingKey = "synthetic-org-mutation-test-signing-key"
	cases := []struct {
		name, scope    string
		role           store.Role
		update, remove int
	}{
		{"no membership", "", "", 403, 403},
		{"unrelated owner", "other", store.RoleOwner, 403, 403},
		{"parent viewer", "parent", store.RoleViewer, 403, 403},
		{"parent editor", "parent", store.RoleEditor, 403, 403},
		{"parent admin", "parent", store.RoleAdmin, 200, 403},
		{"parent owner", "parent", store.RoleOwner, 200, 204},
		{"org viewer", "org", store.RoleViewer, 403, 403},
		{"org admin", "org", store.RoleAdmin, 200, 403},
		{"org owner", "org", store.RoleOwner, 200, 204},
		{"project owner", "project", store.RoleOwner, 403, 403},
		{"root company alias", "root-alias", store.RoleOwner, 404, 404},
		{"orphan organization", "orphan", store.RoleOwner, 404, 404},
		{"no authentication", "anonymous", "", 401, 401},
	}
	for _, tc := range cases {
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				users := newMockUserStore()
				companies := newMockCompanyStore()
				memberships := &mockMembershipStore{}
				parentID, orgID, otherID := uuid.New(), uuid.New(), uuid.New()
				user := &store.User{ID: uuid.New(), Active: true}
				users.users[user.ID] = user
				parent := &store.Company{ID: parentID, OwnerID: uuid.New(), Name: "parent"}
				org := &store.Company{ID: orgID, OwnerID: parentID, Name: "original", Slug: "original", Metadata: []byte(`{"safe":"original"}`)}
				companies.companies[parentID] = parent
				companies.companies[orgID] = org
				companies.companies[otherID] = &store.Company{ID: otherID, OwnerID: uuid.New()}
				mem := &store.Membership{ID: uuid.New(), UserID: user.ID, Role: tc.role}
				switch tc.scope {
				case "parent":
					mem.CompanyID = parentID
				case "org":
					mem.CompanyID = orgID
				case "other":
					mem.CompanyID = otherID
				case "project":
					projectID := uuid.New()
					mem.CompanyID = orgID
					mem.ProjectID = &projectID
				case "root-alias":
					org.OwnerID = user.ID
					mem.CompanyID = orgID
				case "orphan":
					delete(companies.companies, parentID)
					mem.CompanyID = orgID
				}
				if tc.role != "" {
					if err := memberships.Create(context.Background(), mem); err != nil {
						t.Fatal(err)
					}
				}
				r := NewRouter(Stores{
					Users: users, Sessions: newMockSessionStore(),
					Companies: companies, Memberships: memberships,
					Projects:  &mockProjectStore{projects: make(map[uuid.UUID]*store.Project)},
					Workflows: &mockWorkflowStore{workflows: make(map[uuid.UUID]*store.WorkflowRecord)},
				}, Config{JWTSecret: signingKey})
				req := httptest.NewRequest(method, "/api/v1/organizations/"+orgID.String(), makeJSON(map[string]any{
					"name": "changed", "slug": "changed", "metadata": map[string]string{"safe": "changed"},
					"owner_id": otherID.String(), // client-supplied ancestry must not affect authority
				}))
				if tc.scope != "anonymous" {
					token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
						"sub": user.ID.String(), "exp": time.Now().Add(time.Hour).Unix(), "type": "access",
					}).SignedString([]byte(signingKey))
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				want := tc.update
				if method == http.MethodDelete {
					want = tc.remove
				}
				if rec.Code != want {
					t.Errorf("status = %d, want %d", rec.Code, want)
				}
				persisted := companies.companies[orgID]
				if want == http.StatusNoContent {
					if persisted != nil {
						t.Fatal("authorized deletion did not delete")
					}
				} else if want == http.StatusOK {
					if persisted == nil || persisted.Name != "changed" || persisted.Slug != "changed" || string(persisted.Metadata) != `{"safe":"changed"}` || persisted.OwnerID != parentID {
						t.Fatal("authorized update did not preserve stored ancestry and fields")
					}
				} else if persisted == nil || persisted.Name != "original" || persisted.Slug != "original" || string(persisted.Metadata) != `{"safe":"original"}` {
					t.Fatal("denied request changed or deleted stored organization")
				}
			})
		}
	}
}
