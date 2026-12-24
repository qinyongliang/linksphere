package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.RGBA{R: 24, G: 144, B: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestMCPSettingsBaseURLAndTokenConfig(t *testing.T) {
	srv, httpClient, _ := newAPITestServer(t)
	defer srv.Close()
	postJSON(t, httpClient, srv.URL+"/api/auth/login", map[string]string{"email": "admin", "password": "admin-pass"}, http.StatusOK, nil)

	customBase := "https" + "://" + "ssh.example.invalid"
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/api/admin/settings/mcp", strings.NewReader(`{"base_url":"`+customBase+`/"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("PUT /api/admin/settings/mcp status=%d body=%s", resp.StatusCode, body)
	}

	var settings struct {
		MCP struct {
			BaseURL string `json:"base_url"`
		} `json:"mcp"`
	}
	getResp, err := httpClient.Get(srv.URL + "/api/admin/settings")
	if err != nil {
		t.Fatal(err)
	}
	defer getResp.Body.Close()
	if err := json.NewDecoder(getResp.Body).Decode(&settings); err != nil {
		t.Fatal(err)
	}
	if settings.MCP.BaseURL != customBase {
		t.Fatalf("settings.mcp.base_url = %q, want %q", settings.MCP.BaseURL, customBase)
	}

	var token apiCreateMCPTokenResponse
	postJSON(t, httpClient, srv.URL+"/api/mcp-tokens", map[string]any{
		"name":        "desktop-only",
		"tool_groups": []string{"desktop"},
	}, http.StatusCreated, &token)
	mcpJSONBytes, _ := json.Marshal(token.MCPJSON)
	if !strings.Contains(string(mcpJSONBytes), customBase+"/mcp?token=") {
		t.Fatalf("mcp_json did not use configured base_url: %s", mcpJSONBytes)
	}

	// Invalid scheme must be rejected.
	badReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/admin/settings/mcp", strings.NewReader(`{"base_url":"ftp`+`://bad.invalid"}`))
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := httpClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid base_url scheme, got %d", badResp.StatusCode)
	}
}

func TestMCPDesktopFileTransferAndReadImage(t *testing.T) {
	srv, httpClient, app := newAPITestServer(t)
	defer srv.Close()
	postJSON(t, httpClient, srv.URL+"/api/auth/login", map[string]string{"email": "admin", "password": "admin-pass"}, http.StatusOK, nil)

	// Set MCP base_url to the test server's URL so returned URLs are directly callable.
	setReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/admin/settings/mcp", strings.NewReader(`{"base_url":"`+srv.URL+`"}`))
	setReq.Header.Set("Content-Type", "application/json")
	setResp, err := httpClient.Do(setReq)
	if err != nil {
		t.Fatal(err)
	}
	setResp.Body.Close()
	if setResp.StatusCode != http.StatusOK {
		t.Fatalf("set mcp base_url status=%d", setResp.StatusCode)
	}

	ctx := context.Background()
	user, _ := app.store.Repository().GetUserByEmail(ctx, "admin")
	org, _ := app.store.Repository().GetPersonalOrganizationForUser(ctx, user.ID)
	attachTunnelAgent(t, app, "mcp-transfer-agent")
	target := uploadAgentTarget(t, app, user, org, "mcp-transfer-agent")

	// Create a desktop-group-only token to verify the tools belong to the desktop group.
	var token apiCreateMCPTokenResponse
	postJSON(t, httpClient, srv.URL+"/api/mcp-tokens", map[string]any{
		"name":        "desktop-transfer",
		"tool_groups": []string{"desktop"},
	}, http.StatusCreated, &token)

	client := mcp.NewClient(&mcp.Implementation{Name: "transfer-test"}, nil)
	conn, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             srv.URL + "/mcp?token=" + token.TokenValue,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	tools, err := conn.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"read_image", "create_download_url", "create_upload_url"} {
		if !mcpHasTool(tools, name) {
			t.Fatalf("desktop tool group missing %s", name)
		}
	}

	dir := t.TempDir()
	imgPath := filepath.Join(dir, "nested", "sample.png")
	pngBytes := makeTestPNG(t)

	// 1. create_upload_url -> PUT raw PNG -> verify written -> second PUT returns 404.
	upRes, err := conn.CallTool(ctx, &mcp.CallToolParams{
		Name: "create_upload_url",
		Arguments: map[string]any{
			"target_id": target.ID,
			"path":      imgPath,
		},
	})
	if err != nil || upRes == nil || upRes.IsError {
		t.Fatalf("create_upload_url failed: %v %+v", err, upRes)
	}
	var upOut mcpCreateUploadURLOutput
	rawUp, _ := json.Marshal(upRes.StructuredContent)
	if err := json.Unmarshal(rawUp, &upOut); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(upOut.URL, srv.URL+"/api/mcp/files/upload/") {
		t.Fatalf("unexpected upload url: %s", upOut.URL)
	}

	putReq, _ := http.NewRequest(http.MethodPut, upOut.URL, bytes.NewReader(pngBytes))
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	putBody, _ := io.ReadAll(putResp.Body)
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("upload PUT status=%d body=%s", putResp.StatusCode, putBody)
	}
	gotDisk, err := os.ReadFile(imgPath)
	if err != nil || !bytes.Equal(gotDisk, pngBytes) {
		t.Fatalf("uploaded file mismatch: err=%v len=%d want=%d", err, len(gotDisk), len(pngBytes))
	}

	// Single-use check for upload URL.
	putReq2, _ := http.NewRequest(http.MethodPut, upOut.URL, bytes.NewReader(pngBytes))
	putResp2, err := http.DefaultClient.Do(putReq2)
	if err != nil {
		t.Fatal(err)
	}
	putResp2.Body.Close()
	if putResp2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on reused upload URL, got %d", putResp2.StatusCode)
	}

	// 2. read_image returns ImageContent with image/png and exact bytes.
	imgRes, err := conn.CallTool(ctx, &mcp.CallToolParams{
		Name: "read_image",
		Arguments: map[string]any{
			"target_id": target.ID,
			"path":      imgPath,
		},
	})
	if err != nil || imgRes == nil || imgRes.IsError {
		t.Fatalf("read_image failed: %v %+v", err, imgRes)
	}
	var foundImg *mcp.ImageContent
	for _, c := range imgRes.Content {
		if ic, ok := c.(*mcp.ImageContent); ok {
			foundImg = ic
			break
		}
	}
	if foundImg == nil || foundImg.MIMEType != "image/png" || !bytes.Equal(foundImg.Data, pngBytes) {
		t.Fatalf("read_image ImageContent mismatch: %+v", foundImg)
	}

	// 3. create_download_url -> GET matches PNG bytes -> second GET returns 404.
	dlRes, err := conn.CallTool(ctx, &mcp.CallToolParams{
		Name: "create_download_url",
		Arguments: map[string]any{
			"target_id": target.ID,
			"path":      imgPath,
		},
	})
	if err != nil || dlRes == nil || dlRes.IsError {
		t.Fatalf("create_download_url failed: %v %+v", err, dlRes)
	}
	var dlOut mcpCreateDownloadURLOutput
	rawDl, _ := json.Marshal(dlRes.StructuredContent)
	if err := json.Unmarshal(rawDl, &dlOut); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dlOut.URL, srv.URL+"/api/mcp/files/download/") {
		t.Fatalf("unexpected download url: %s", dlOut.URL)
	}

	dlResp, err := http.Get(dlOut.URL)
	if err != nil {
		t.Fatal(err)
	}
	dlBytes, _ := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || !bytes.Equal(dlBytes, pngBytes) {
		t.Fatalf("download GET status=%d len=%d want=%d", dlResp.StatusCode, len(dlBytes), len(pngBytes))
	}

	dlResp2, err := http.Get(dlOut.URL)
	if err != nil {
		t.Fatal(err)
	}
	dlResp2.Body.Close()
	if dlResp2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on reused download URL, got %d", dlResp2.StatusCode)
	}

	// 4. POST multipart upload to create_upload_url and verify non-image rejected by read_image.
	txtPath := filepath.Join(dir, "note.txt")
	upRes2, err := conn.CallTool(ctx, &mcp.CallToolParams{
		Name: "create_upload_url",
		Arguments: map[string]any{
			"target_id": target.ID,
			"path":      txtPath,
		},
	})
	if err != nil || upRes2 == nil || upRes2.IsError {
		t.Fatalf("create_upload_url (txt) failed: %v %+v", err, upRes2)
	}
	var upOut2 mcpCreateUploadURLOutput
	rawUp2, _ := json.Marshal(upRes2.StructuredContent)
	_ = json.Unmarshal(rawUp2, &upOut2)

	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, err := mw.CreateFormFile("file", "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("hello multipart upload"))
	_ = mw.Close()

	mpReq, _ := http.NewRequest(http.MethodPost, upOut2.URL, &mpBuf)
	mpReq.Header.Set("Content-Type", mw.FormDataContentType())
	mpResp, err := http.DefaultClient.Do(mpReq)
	if err != nil {
		t.Fatal(err)
	}
	mpResp.Body.Close()
	if mpResp.StatusCode != http.StatusOK {
		t.Fatalf("multipart POST status=%d", mpResp.StatusCode)
	}
	gotTxt, err := os.ReadFile(txtPath)
	if err != nil || string(gotTxt) != "hello multipart upload" {
		t.Fatalf("multipart file mismatch: %q err=%v", gotTxt, err)
	}

	nonImgRes, err := conn.CallTool(ctx, &mcp.CallToolParams{
		Name: "read_image",
		Arguments: map[string]any{
			"target_id": target.ID,
			"path":      txtPath,
		},
	})
	if err != nil || nonImgRes == nil || !nonImgRes.IsError {
		t.Fatalf("expected read_image error for text file, got err=%v res=%+v", err, nonImgRes)
	}
}
