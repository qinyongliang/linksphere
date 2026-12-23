package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/qinyongliang/linksphere/internal/store"
)

func TestMCPQueryTokenScopeAndReadOnlyHint(t *testing.T) {
	app := NewApp(Config{
		DatabasePath:           filepath.Join(t.TempDir(), "gosshd.db"),
		BootstrapAdminPassword: "admin-pass",
	})
	mux := http.NewServeMux()
	app.routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	t.Cleanup(func() {
		if app.store != nil {
			_ = app.Close()
		}
	})

	httpClient := apiClient(t)
	postJSON(t, httpClient, srv.URL+"/api/auth/login", map[string]string{
		"email":    "admin",
		"password": "admin-pass",
	}, http.StatusOK, nil)

	var me struct {
		User          apiUser           `json:"user"`
		Organizations []apiOrganization `json:"organizations"`
	}
	getJSON(t, httpClient, srv.URL+"/api/me", http.StatusOK, &me)
	orgID := me.Organizations[0].ID

	ctx := context.Background()
	parentFolder, err := app.store.Repository().CreateTargetFolder(ctx, store.CreateTargetFolderParams{
		OwnerType: store.OwnerOrganization,
		OwnerID:   orgID,
		Name:      "prod",
		CreatedBy: me.User.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	childFolder, err := app.store.Repository().CreateTargetFolder(ctx, store.CreateTargetFolderParams{
		OwnerType: store.OwnerOrganization,
		OwnerID:   orgID,
		ParentID:  parentFolder.ID,
		Name:      "prod-db",
		CreatedBy: me.User.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	makeTarget := func(alias, folderID string, tags []string) store.SSHTarget {
		target, err := app.store.Repository().CreateSSHTarget(ctx, store.CreateSSHTargetParams{
			OwnerType:       store.OwnerOrganization,
			OwnerID:         orgID,
			Name:            alias,
			Alias:           alias,
			TargetType:      store.TargetDirect,
			Host:            "127.0.0.1",
			Port:            22,
			RemoteUsername:  "root",
			AuthType:        store.AuthPassword,
			EncryptedSecret: []byte("secret"),
			FolderID:        folderID,
			Tags:            tags,
			CreatedBy:       me.User.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return target
	}

	tInFolder := makeTarget("db-in-subfolder", childFolder.ID, nil)
	tTagged := makeTarget("web-tagged", "", []string{"web"})
	tDirect := makeTarget("bastion-direct", "", nil)
	tOutside := makeTarget("outside-host", "", []string{"other"})

	var created apiCreateMCPTokenResponse
	postJSON(t, httpClient, srv.URL+"/api/mcp-tokens", map[string]any{
		"name":               "scoped-readonly",
		"tool_groups":        []string{"session", "target"},
		"allowed_folder_ids": []string{parentFolder.ID},
		"allowed_tags":       []string{"web"},
		"allowed_target_ids": []string{tDirect.ID},
		"read_only_hint":     true,
	}, http.StatusCreated, &created)

	servers, _ := created.MCPJSON["mcpServers"].(map[string]any)
	lsCfg, _ := servers["linksphere"].(map[string]any)
	urlStr, _ := lsCfg["url"].(string)
	if !strings.Contains(urlStr, "/mcp?token="+url.QueryEscape(created.TokenValue)) {
		t.Fatalf("expected url with query token, got %q", urlStr)
	}
	if _, hasHeaders := lsCfg["headers"]; hasHeaders {
		t.Fatalf("expected no headers in mcp_json, got %#v", lsCfg)
	}

	// Connect using ONLY URL query parameter ?token=... (no cookies, no Authorization header).
	client := mcp.NewClient(&mcp.Implementation{Name: "query-token-test"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             srv.URL + "/mcp?token=" + url.QueryEscape(created.TokenValue),
		HTTPClient:           &http.Client{},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect with query token: %v", err)
	}
	defer session.Close()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) == 0 {
		t.Fatal("expected tools")
	}
	for _, tool := range tools.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("expected ReadOnlyHint=true on tool %s, got %+v", tool.Name, tool.Annotations)
		}
		if tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
			t.Fatalf("expected DestructiveHint=false on tool %s, got %+v", tool.Name, tool.Annotations)
		}
	}

	// session_targets should only return targets matching folder (including subfolder), tag, or explicit target ID.
	listRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "session_targets",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("session_targets: %v", err)
	}
	var listOut mcpTargetListOutput
	raw, err := json.Marshal(listRes.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &listOut); err != nil {
		t.Fatal(err)
	}
	gotIDs := map[string]bool{}
	for _, item := range listOut.Targets {
		gotIDs[item.Target.ID] = true
	}
	for _, want := range []store.SSHTarget{tInFolder, tTagged, tDirect} {
		if !gotIDs[want.ID] {
			t.Fatalf("expected target %s (%s) in scoped session_targets, got %v", want.Alias, want.ID, gotIDs)
		}
	}
	if gotIDs[tOutside.ID] {
		t.Fatalf("did not expect out-of-scope target %s in session_targets", tOutside.Alias)
	}

	// Deleting an out-of-scope target must be rejected.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "target_delete",
		Arguments: map[string]any{"target_id": tOutside.ID},
	})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatalf("expected out-of-scope target_delete to fail, got res=%+v", res)
	}
}
