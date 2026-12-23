package server

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/qinyongliang/linksphere/internal/store"
)

type apiMCPToken struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	TokenValue       string   `json:"token_value,omitempty"`
	ToolGroups       []string `json:"tool_groups"`
	AllowedTargetIDs []string `json:"allowed_target_ids,omitempty"`
	AllowedFolderIDs []string `json:"allowed_folder_ids,omitempty"`
	AllowedTags      []string `json:"allowed_tags,omitempty"`
	ReadOnlyHint     bool     `json:"read_only_hint"`
	CreatedAt        string   `json:"created_at"`
	LastUsedAt       string   `json:"last_used_at,omitempty"`
}

type apiMCPTokensResponse struct {
	Tokens []apiMCPToken `json:"tokens"`
}

type apiCreateMCPTokenResponse struct {
	Token      apiMCPToken    `json:"token"`
	TokenValue string         `json:"token_value"`
	MCPJSON    map[string]any `json:"mcp_json"`
}

func (a *App) handleListMCPTokens(w http.ResponseWriter, r *http.Request, user store.User) {
	tokens, err := a.store.Repository().ListMCPTokensForUser(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := apiMCPTokensResponse{}
	for _, token := range tokens {
		out.Tokens = append(out.Tokens, apiMCPTokenFromStore(token))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleCreateMCPToken(w http.ResponseWriter, r *http.Request, user store.User) {
	var req struct {
		Name             string   `json:"name"`
		ToolGroups       []string `json:"tool_groups"`
		AllowedTargetIDs []string `json:"allowed_target_ids"`
		AllowedFolderIDs []string `json:"allowed_folder_ids"`
		AllowedTags      []string `json:"allowed_tags"`
		ReadOnlyHint     bool     `json:"read_only_hint"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	name := strings.TrimSpace(req.Name)
	if len(name) > 80 {
		writeError(w, http.StatusBadRequest, "token name must be at most 80 characters")
		return
	}
	value, hash, err := randomMCPToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	token, err := a.store.Repository().CreateMCPToken(r.Context(), store.CreateMCPTokenParams{
		UserID:           user.ID,
		Name:             name,
		TokenHash:        hash,
		TokenValue:       value,
		ToolGroups:       req.ToolGroups,
		AllowedTargetIDs: req.AllowedTargetIDs,
		AllowedFolderIDs: req.AllowedFolderIDs,
		AllowedTags:      req.AllowedTags,
		ReadOnlyHint:     req.ReadOnlyHint,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, apiCreateMCPTokenResponse{
		Token:      apiMCPTokenFromStore(token),
		TokenValue: value,
		MCPJSON:    mcpClientJSON(publicBaseURL(r, a.cfg.publicHost()), value),
	})
}

func (a *App) handleDeleteMCPToken(w http.ResponseWriter, r *http.Request, user store.User) {
	if err := a.store.Repository().DeleteMCPToken(r.Context(), user.ID, r.PathValue("id")); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleUpdateMCPToken(w http.ResponseWriter, r *http.Request, user store.User) {
	var req struct {
		ToolGroups       []string `json:"tool_groups"`
		AllowedTargetIDs []string `json:"allowed_target_ids"`
		AllowedFolderIDs []string `json:"allowed_folder_ids"`
		AllowedTags      []string `json:"allowed_tags"`
		ReadOnlyHint     bool     `json:"read_only_hint"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	token, err := a.store.Repository().UpdateMCPToken(r.Context(), store.UpdateMCPTokenParams{
		UserID:           user.ID,
		TokenID:          r.PathValue("id"),
		ToolGroups:       req.ToolGroups,
		AllowedTargetIDs: req.AllowedTargetIDs,
		AllowedFolderIDs: req.AllowedFolderIDs,
		AllowedTags:      req.AllowedTags,
		ReadOnlyHint:     req.ReadOnlyHint,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Token apiMCPToken `json:"token"`
	}{Token: apiMCPTokenFromStore(token)})
}

func apiMCPTokenFromStore(token store.MCPToken) apiMCPToken {
	out := apiMCPToken{
		ID:               token.ID,
		Name:             token.Name,
		TokenValue:       token.TokenValue,
		ToolGroups:       append([]string(nil), token.ToolGroups...),
		AllowedTargetIDs: append([]string(nil), token.AllowedTargetIDs...),
		AllowedFolderIDs: append([]string(nil), token.AllowedFolderIDs...),
		AllowedTags:      append([]string(nil), token.AllowedTags...),
		ReadOnlyHint:     token.ReadOnlyHint,
		CreatedAt:        token.CreatedAt.Format(time.RFC3339),
	}
	if token.LastUsedAt != nil {
		out.LastUsedAt = token.LastUsedAt.Format(time.RFC3339)
	}
	return out
}

func randomMCPToken() (string, []byte, error) {
	code, _, err := randomCode()
	if err != nil {
		return "", nil, err
	}
	value := "gosshd_mcp_" + code
	return value, codeHash(value), nil
}

func mcpClientJSON(baseURL, token string) map[string]any {
	endpoint := strings.TrimRight(baseURL, "/") + "/mcp"
	if strings.TrimSpace(token) != "" {
		endpoint += "?token=" + url.QueryEscape(strings.TrimSpace(token))
	}
	return map[string]any{
		"mcpServers": map[string]any{
			"linksphere": map[string]any{
				"url": endpoint,
			},
		},
	}
}
