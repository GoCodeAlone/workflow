package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/GoCodeAlone/workflow/store"
	"github.com/google/uuid"
)

// OrgHandler handles organization CRUD endpoints.
// Organizations are companies nested under a parent company.
// The store treats Company and Organization as the same type.
type OrgHandler struct {
	companies   store.CompanyStore
	memberships store.MembershipStore
	permissions *PermissionService
}

// NewOrgHandler creates a new OrgHandler.
func NewOrgHandler(companies store.CompanyStore, memberships store.MembershipStore, permissions *PermissionService) *OrgHandler {
	return &OrgHandler{
		companies:   companies,
		memberships: memberships,
		permissions: permissions,
	}
}

// Create handles POST /api/v1/companies/{cid}/organizations.
func (h *OrgHandler) Create(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	parentID, err := uuid.Parse(r.PathValue("cid"))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid company id")
		return
	}

	// Verify parent company exists
	if _, err := h.companies.Get(r.Context(), parentID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, http.StatusNotFound, "company not found")
			return
		}
		WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Check permission on parent company
	if !h.permissions.CanAccess(r.Context(), user.ID, "company", parentID, store.RoleEditor) {
		WriteError(w, http.StatusForbidden, "forbidden")
		return
	}

	var req struct {
		Name     string          `json:"name"`
		Slug     string          `json:"slug"`
		Metadata json.RawMessage `json:"metadata,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name == "" {
		WriteError(w, http.StatusBadRequest, "name is required")
		return
	}
	if req.Slug == "" {
		req.Slug = slugify(req.Name)
	}

	now := time.Now()
	org := &store.Company{
		ID:        uuid.New(),
		Name:      req.Name,
		Slug:      req.Slug,
		OwnerID:   parentID, // Parent company ID stored as OwnerID for orgs
		Metadata:  req.Metadata,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := h.companies.Create(r.Context(), org); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			WriteError(w, http.StatusConflict, "organization slug already exists")
			return
		}
		WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}

	WriteJSON(w, http.StatusCreated, org)
}

// List handles GET /api/v1/companies/{cid}/organizations.
func (h *OrgHandler) List(w http.ResponseWriter, r *http.Request) {
	parentID, err := uuid.Parse(r.PathValue("cid"))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid company id")
		return
	}

	orgs, err := h.companies.List(r.Context(), store.CompanyFilter{
		OwnerID: &parentID,
	})
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	WriteJSON(w, http.StatusOK, orgs)
}

// Get handles GET /api/v1/organizations/{id}.
func (h *OrgHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid organization id")
		return
	}
	org, err := h.companies.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, http.StatusNotFound, "organization not found")
			return
		}
		WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	WriteJSON(w, http.StatusOK, org)
}

// requireOrganizationRole authorizes the organization itself or its stored
// parent company. Organization creation does not create a separate membership,
// so parent-company authority must continue to apply.
func (h *OrgHandler) requireOrganizationRole(w http.ResponseWriter, r *http.Request, minRole store.Role) *store.Company {
	user := UserFromContext(r.Context())
	if user == nil {
		WriteError(w, http.StatusUnauthorized, "unauthorized")
		return nil
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid organization id")
		return nil
	}
	org, err := h.companies.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, http.StatusNotFound, "organization not found")
			return nil
		}
		WriteError(w, http.StatusInternalServerError, "internal error")
		return nil
	}
	// Companies and organizations share storage. A real organization has
	// a parent company ID in OwnerID, not a top-level company's user ID.
	if org == nil || org.ID != id || org.OwnerID == uuid.Nil || org.OwnerID == id {
		WriteError(w, http.StatusNotFound, "organization not found")
		return nil
	}
	parent, err := h.companies.Get(r.Context(), org.OwnerID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (parent == nil || parent.ID != org.OwnerID)) {
		WriteError(w, http.StatusNotFound, "organization not found")
		return nil
	}
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "internal error")
		return nil
	}
	if !h.permissions.CanAccess(r.Context(), user.ID, "organization", org.ID, minRole) &&
		!h.permissions.CanAccess(r.Context(), user.ID, "company", parent.ID, minRole) {
		WriteError(w, http.StatusForbidden, "forbidden")
		return nil
	}
	return org
}

// Update handles PUT /api/v1/organizations/{id}.
func (h *OrgHandler) Update(w http.ResponseWriter, r *http.Request) {
	org := h.requireOrganizationRole(w, r, store.RoleAdmin)
	if org == nil {
		return
	}

	var req struct {
		Name     *string          `json:"name"`
		Slug     *string          `json:"slug"`
		Metadata *json.RawMessage `json:"metadata"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name != nil {
		org.Name = *req.Name
	}
	if req.Slug != nil {
		org.Slug = *req.Slug
	}
	if req.Metadata != nil {
		org.Metadata = *req.Metadata
	}
	org.UpdatedAt = time.Now()

	if err := h.companies.Update(r.Context(), org); err != nil {
		WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	WriteJSON(w, http.StatusOK, org)
}

// Delete handles DELETE /api/v1/organizations/{id}.
func (h *OrgHandler) Delete(w http.ResponseWriter, r *http.Request) {
	org := h.requireOrganizationRole(w, r, store.RoleOwner)
	if org == nil {
		return
	}
	if err := h.companies.Delete(r.Context(), org.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, http.StatusNotFound, "organization not found")
			return
		}
		WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
