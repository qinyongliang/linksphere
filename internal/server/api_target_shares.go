package server

import (
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/qinyongliang/linksphere/internal/store"
)

type apiTargetShare struct {
	OrganizationID    string `json:"organization_id"`
	OrganizationName  string `json:"organization_name"`
	OrganizationSlug  string `json:"organization_slug"`
	AllowSSH          bool   `json:"allow_ssh"`
	AllowWebTerminal  bool   `json:"allow_web_terminal"`
	AllowFileTransfer bool   `json:"allow_file_transfer"`
	AllowPortForward  bool   `json:"allow_port_forward"`
	AllowDesktop      bool   `json:"allow_desktop"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
}

type apiTargetSharesResponse struct {
	Shares []apiTargetShare `json:"shares"`
}

type apiTargetShareOptionsResponse struct {
	Organizations []apiOrganization `json:"organizations"`
}

type apiTargetShareResponse struct {
	Share apiTargetShare `json:"share"`
}

func (a *App) handleListTargetShares(w http.ResponseWriter, r *http.Request, user store.User) {
	target, ok := a.targetShareAdminTarget(w, r, user)
	if !ok {
		return
	}
	shares, err := a.store.Repository().ListTargetShares(r.Context(), target.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := apiTargetSharesResponse{Shares: []apiTargetShare{}}
	for _, share := range shares {
		org, err := a.store.Repository().GetOrganization(r.Context(), share.OrganizationID)
		if err != nil {
			continue
		}
		out.Shares = append(out.Shares, apiTargetShareFromStore(share, org))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleListTargetShareOptions(w http.ResponseWriter, r *http.Request, user store.User) {
	target, ok := a.targetShareAdminTarget(w, r, user)
	if !ok {
		return
	}
	orgs, err := a.store.Repository().ListOrganizations(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := apiTargetShareOptionsResponse{Organizations: []apiOrganization{}}
	for _, org := range orgs {
		if org.IsPersonal || org.ID == target.OwnerID {
			continue
		}
		out.Organizations = append(out.Organizations, apiOrganizationFromStore(org))
	}
	sort.Slice(out.Organizations, func(i, j int) bool {
		return strings.ToLower(out.Organizations[i].Name) < strings.ToLower(out.Organizations[j].Name)
	})
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleUpsertTargetShare(w http.ResponseWriter, r *http.Request, user store.User) {
	target, ok := a.targetShareAdminTarget(w, r, user)
	if !ok {
		return
	}
	var req struct {
		OrganizationID    string `json:"organization_id"`
		AllowSSH          *bool  `json:"allow_ssh"`
		AllowWebTerminal  *bool  `json:"allow_web_terminal"`
		AllowFileTransfer *bool  `json:"allow_file_transfer"`
		AllowPortForward  *bool  `json:"allow_port_forward"`
		AllowDesktop      *bool  `json:"allow_desktop"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	orgID := strings.TrimSpace(r.PathValue("organization_id"))
	if orgID == "" {
		orgID = strings.TrimSpace(req.OrganizationID)
	}
	if orgID == "" {
		writeError(w, http.StatusBadRequest, "organization_id is required")
		return
	}
	org, err := a.store.Repository().GetOrganization(r.Context(), orgID)
	if err != nil {
		writeOwnerError(w, err)
		return
	}
	if org.IsPersonal {
		writeError(w, http.StatusBadRequest, "targets can only be shared to shared organizations")
		return
	}
	if org.ID == target.OwnerID {
		writeError(w, http.StatusBadRequest, "target owner organization cannot receive a share")
		return
	}
	permissions := store.TargetSharePermissions{}
	if r.Method == http.MethodPatch {
		if existing, err := a.store.Repository().GetTargetShare(r.Context(), target.ID, org.ID); err == nil {
			permissions = store.TargetSharePermissions{
				AllowSSH:          existing.AllowSSH,
				AllowWebTerminal:  existing.AllowWebTerminal,
				AllowFileTransfer: existing.AllowFileTransfer,
				AllowPortForward:  existing.AllowPortForward,
				AllowDesktop:      existing.AllowDesktop,
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	applyPermission := func(value *bool, target *bool) {
		if value != nil {
			*target = *value
		}
	}
	applyPermission(req.AllowSSH, &permissions.AllowSSH)
	applyPermission(req.AllowWebTerminal, &permissions.AllowWebTerminal)
	applyPermission(req.AllowFileTransfer, &permissions.AllowFileTransfer)
	applyPermission(req.AllowPortForward, &permissions.AllowPortForward)
	applyPermission(req.AllowDesktop, &permissions.AllowDesktop)
	if !permissions.Any() {
		writeError(w, http.StatusBadRequest, "at least one target permission is required")
		return
	}
	share, err := a.store.Repository().UpsertTargetShare(r.Context(), store.UpsertTargetShareParams{
		TargetID:          target.ID,
		OrganizationID:    org.ID,
		AllowSSH:          permissions.AllowSSH,
		AllowWebTerminal:  permissions.AllowWebTerminal,
		AllowFileTransfer: permissions.AllowFileTransfer,
		AllowPortForward:  permissions.AllowPortForward,
		AllowDesktop:      permissions.AllowDesktop,
		CreatedBy:         user.ID,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, apiTargetShareResponse{Share: apiTargetShareFromStore(share, org)})
}

func (a *App) handleDeleteTargetShare(w http.ResponseWriter, r *http.Request, user store.User) {
	target, ok := a.targetShareAdminTarget(w, r, user)
	if !ok {
		return
	}
	if err := a.store.Repository().DeleteTargetShare(r.Context(), target.ID, r.PathValue("organization_id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) targetShareAdminTarget(w http.ResponseWriter, r *http.Request, user store.User) (store.SSHTarget, bool) {
	target, err := a.store.Repository().GetSSHTarget(r.Context(), r.PathValue("id"))
	if err != nil {
		writeOwnerError(w, err)
		return store.SSHTarget{}, false
	}
	if err := a.requireOrganizationAdmin(r.Context(), target.OwnerID, user); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return store.SSHTarget{}, false
	}
	return target, true
}

func apiTargetShareFromStore(share store.TargetShare, org store.Organization) apiTargetShare {
	return apiTargetShare{
		OrganizationID:    org.ID,
		OrganizationName:  org.Name,
		OrganizationSlug:  org.Slug,
		AllowSSH:          share.AllowSSH,
		AllowWebTerminal:  share.AllowWebTerminal,
		AllowFileTransfer: share.AllowFileTransfer,
		AllowPortForward:  share.AllowPortForward,
		AllowDesktop:      share.AllowDesktop,
		CreatedAt:         formatAPITime(share.CreatedAt),
		UpdatedAt:         formatAPITime(share.UpdatedAt),
	}
}
