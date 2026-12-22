package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/store"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

type unscopedAuditStore struct{ store.AuditStore }

func (s unscopedAuditStore) Query(ctx context.Context, _ store.AuditFilter) ([]*store.AuditEntry, error) {
	return s.AuditStore.Query(ctx, store.AuditFilter{})
}

func TestCompanyAuditNeverReturnsOtherTenantsOrUnscopedRows(t *testing.T) {
	const key = "synthetic-audit-http-test-signing-key"
	a, b := uuid.New(), uuid.New()
	users := newMockUserStore()
	memberships := &mockMembershipStore{}
	makeUser := func(company uuid.UUID, role store.Role) *store.User {
		u := &store.User{ID: uuid.New(), Active: true}
		users.users[u.ID] = u
		if err := memberships.Create(context.Background(), &store.Membership{
			ID: uuid.New(), UserID: u.ID, CompanyID: company, Role: role,
		}); err != nil {
			t.Fatal(err)
		}
		return u
	}
	adminA, ownerB, viewerA := makeUser(a, store.RoleAdmin), makeUser(b, store.RoleOwner), makeUser(a, store.RoleViewer)
	companies := newMockCompanyStore()
	companies.companies[a] = &store.Company{ID: a}
	companies.companies[b] = &store.Company{ID: b}
	audits := store.NewMockAuditStore()
	for _, entry := range []*store.AuditEntry{
		{Action: "allowed-a", ResourceType: "company", ResourceID: &a, CompanyID: &a},
		{Action: "forbidden-b", ResourceType: "company", ResourceID: &b, CompanyID: &b},
		{Action: "forbidden-unscoped", ResourceType: "unknown", UserID: &adminA.ID, Details: json.RawMessage(`{"company_id":"spoofed"}`)},
	} {
		if err := audits.Record(context.Background(), entry); err != nil {
			t.Fatal(err)
		}
	}
	for name, impl := range map[string]store.AuditStore{"normal": audits, "ignores filter": unscopedAuditStore{audits}} {
		t.Run(name, func(t *testing.T) {
			router := NewRouter(Stores{
				Users: users, Sessions: newMockSessionStore(), Companies: companies,
				Memberships: memberships, Audit: impl, Projects: &mockProjectStore{}, Workflows: &mockWorkflowStore{},
			}, Config{JWTSecret: key})
			for _, tc := range []struct {
				name           string
				user           *store.User
				company        uuid.UUID
				status         int
				want, unwanted string
			}{
				{"admin own", adminA, a, 200, "allowed-a", "forbidden-"},
				{"owner own", ownerB, b, 200, "forbidden-b", "allowed-a"},
				{"admin foreign", adminA, b, 403, "", "forbidden-"},
				{"viewer own", viewerA, a, 403, "", "allowed-a"},
				{"anonymous", nil, a, 401, "", "allowed-a"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodGet, "/api/v1/companies/"+tc.company.String()+"/audit?company_id="+b.String(), nil)
					if tc.user != nil {
						signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": tc.user.ID.String(), "exp": time.Now().Add(time.Hour).Unix(), "type": "access"}).SignedString([]byte(key))
						if err != nil {
							t.Fatal(err)
						}
						req.Header.Set("Authorization", "Bearer "+signed)
					}
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					if rec.Code != tc.status {
						t.Fatalf("status = %d, want %d", rec.Code, tc.status)
					}
					body := rec.Body.String()
					if tc.want != "" && !strings.Contains(body, tc.want) {
						t.Error("authorized scoped row missing")
					}
					if strings.Contains(body, tc.unwanted) || strings.Contains(body, "forbidden-unscoped") {
						t.Error("foreign or unscoped audit row disclosed")
					}
					if tc.status == 200 && strings.Contains(body, "\"company_id\"") {
						t.Error("internal scope or spoofed details exposed")
					}
				})
			}
		})
	}
}
