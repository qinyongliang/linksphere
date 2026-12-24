package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	pathpkg "path"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pkg/sftp"
	"github.com/qinyongliang/linksphere/internal/store"
)

const (
	mcpReadImageMaxBytes  = 10 << 20  // 10 MiB
	mcpUploadURLMaxBytes  = 512 << 20 // 512 MiB
	mcpTransferDefaultTTL = 300       // 5 minutes
	mcpTransferMinTTL     = 30
	mcpTransferMaxTTL     = 3600
	mcpTransferMaxActive  = 1024
)

type mcpRequestBaseURLKey struct{}

type mcpFileTransfer struct {
	Direction string // "download" or "upload"
	Target    store.SSHTarget
	FilePath  string
	Filename  string
	Size      int64
	UserID    string
	TargetID  string
	OrgID     string
	SessionID string
	SourceIP  string
	ExpiresAt time.Time
}

type mcpFileTransferManager struct {
	mu      sync.Mutex
	entries map[string]mcpFileTransfer
}

func newMCPFileTransferManager() *mcpFileTransferManager {
	return &mcpFileTransferManager{entries: map[string]mcpFileTransfer{}}
}

func (m *mcpFileTransferManager) create(entry mcpFileTransfer) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	now := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, existing := range m.entries {
		if !existing.ExpiresAt.After(now) {
			delete(m.entries, k)
		}
	}
	if len(m.entries) >= mcpTransferMaxActive {
		return "", errors.New("too many active file transfer links; try again shortly")
	}
	m.entries[token] = entry
	return token, nil
}

func (m *mcpFileTransferManager) claim(token, direction string) (mcpFileTransfer, int, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return mcpFileTransfer{}, http.StatusNotFound, errors.New("transfer link not found")
	}
	now := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[token]
	if !ok || entry.Direction != direction {
		return mcpFileTransfer{}, http.StatusNotFound, errors.New("transfer link not found or already used")
	}
	delete(m.entries, token)
	if !entry.ExpiresAt.After(now) {
		return mcpFileTransfer{}, http.StatusGone, errors.New("transfer link expired")
	}
	return entry, http.StatusOK, nil
}

type mcpReadImageInput struct {
	TargetID  string `json:"target_id,omitempty" jsonschema:"Target ID owning the filesystem (required when session_id is omitted)"`
	SessionID string `json:"session_id,omitempty" jsonschema:"Optional terminal session ID (allows relative paths resolved against session cwd)"`
	Path      string `json:"path" jsonschema:"Path to the image file on the target (absolute, or relative when session_id is provided)"`
}

type mcpReadImageMetadata struct {
	Path     string `json:"path"`
	MIMEType string `json:"mime_type"`
	Bytes    int    `json:"bytes"`
}

type mcpCreateDownloadURLInput struct {
	TargetID   string `json:"target_id,omitempty" jsonschema:"Target ID owning the filesystem (required when session_id is omitted)"`
	SessionID  string `json:"session_id,omitempty" jsonschema:"Optional terminal session ID (allows relative paths resolved against session cwd)"`
	Path       string `json:"path" jsonschema:"Path to the file to download from the target"`
	TTLSeconds int    `json:"ttl_seconds,omitempty" jsonschema:"Optional link lifetime in seconds (default 300, range 30-3600)"`
}

type mcpCreateDownloadURLOutput struct {
	URL       string `json:"url"`
	Path      string `json:"path"`
	Filename  string `json:"filename"`
	Size      int64  `json:"size"`
	ExpiresAt string `json:"expires_at"`
	SingleUse bool   `json:"single_use"`
	Method    string `json:"method"`
}

type mcpCreateUploadURLInput struct {
	TargetID   string `json:"target_id,omitempty" jsonschema:"Target ID owning the filesystem (required when session_id is omitted)"`
	SessionID  string `json:"session_id,omitempty" jsonschema:"Optional terminal session ID (allows relative paths resolved against session cwd)"`
	Path       string `json:"path" jsonschema:"Destination file path on the target (parent directories will be created automatically)"`
	TTLSeconds int    `json:"ttl_seconds,omitempty" jsonschema:"Optional link lifetime in seconds (default 300, range 30-3600)"`
}

type mcpCreateUploadURLOutput struct {
	URL       string   `json:"url"`
	Path      string   `json:"path"`
	ExpiresAt string   `json:"expires_at"`
	SingleUse bool     `json:"single_use"`
	Methods   []string `json:"methods"`
}

func (a *App) addMCPFileTransferTools(s *mcp.Server, actor store.User) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "read_image",
		Description: "Read an image file (PNG, JPEG, WebP, GIF, BMP, ICO, AVIF; up to 10 MiB) on a target over SSH or Agent and return it as an MCP image content block. Pass target_id or session_id plus path. Requires file download permission.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpReadImageInput) (*mcp.CallToolResult, any, error) {
		var meta mcpReadImageMetadata
		var data []byte
		err := a.withMCPTargetFile(ctx, actor, in.TargetID, in.SessionID, in.Path, "read_image", true, false, func(_ context.Context, client *sftp.Client, filePath string) error {
			info, err := client.Stat(filePath)
			if err != nil {
				return err
			}
			if info.IsDir() {
				return errors.New("path is a directory, not an image file")
			}
			if info.Size() > mcpReadImageMaxBytes {
				return fmt.Errorf("image exceeds maximum size of %d MiB", mcpReadImageMaxBytes>>20)
			}
			f, err := client.Open(filePath)
			if err != nil {
				return err
			}
			defer f.Close()
			raw, err := io.ReadAll(io.LimitReader(f, mcpReadImageMaxBytes+1))
			if err != nil {
				return err
			}
			if len(raw) > mcpReadImageMaxBytes {
				return fmt.Errorf("image exceeds maximum size of %d MiB", mcpReadImageMaxBytes>>20)
			}
			mimeType, ok := detectMCPImageMIME(filePath, raw)
			if !ok {
				return errors.New("file is not a supported image (PNG, JPEG, WebP, GIF, BMP, ICO, AVIF)")
			}
			data = raw
			meta = mcpReadImageMetadata{Path: filePath, MIMEType: mimeType, Bytes: len(raw)}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		metaBytes, _ := json.Marshal(meta)
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: string(metaBytes)},
				&mcp.ImageContent{MIMEType: meta.MIMEType, Data: data},
			},
		}, nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "create_download_url",
		Description: "Generate a single-use temporary HTTP download URL for a file on a target (over SSH or Agent). Pass target_id or session_id plus path. Requires file download permission.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpCreateDownloadURLInput) (*mcp.CallToolResult, mcpCreateDownloadURLOutput, error) {
		var out mcpCreateDownloadURLOutput
		baseURL := a.mcpBaseURLFromContext(ctx)
		if baseURL == "" {
			return nil, out, errors.New("public base URL is not configured; set MCP Base URL in System Settings")
		}
		ttl, err := normalizeMCPTransferTTL(in.TTLSeconds)
		if err != nil {
			return nil, out, err
		}
		var transfer mcpFileTransfer
		err = a.withMCPTargetFile(ctx, actor, in.TargetID, in.SessionID, in.Path, "download_url_create", true, false, func(_ context.Context, client *sftp.Client, filePath string) error {
			info, err := client.Stat(filePath)
			if err != nil {
				return err
			}
			if info.IsDir() {
				return errors.New("cannot create download URL for a directory")
			}
			transfer.FilePath = filePath
			transfer.Filename = pathpkg.Base(filePath)
			transfer.Size = info.Size()
			return nil
		})
		if err != nil {
			return nil, out, err
		}
		target, sessionID, sourceIP, err := a.resolvePinnedMCPTransferTarget(ctx, actor, in.TargetID, in.SessionID)
		if err != nil {
			return nil, out, err
		}
		expiresAt := time.Now().UTC().Add(time.Duration(ttl) * time.Second)
		transfer.Direction = "download"
		transfer.Target = target
		transfer.UserID = actor.ID
		transfer.TargetID = target.ID
		transfer.OrgID = organizationIDForTarget(target)
		transfer.SessionID = sessionID
		transfer.SourceIP = sourceIP
		transfer.ExpiresAt = expiresAt
		token, err := a.mcpFileTransfers.create(transfer)
		if err != nil {
			return nil, out, err
		}
		out = mcpCreateDownloadURLOutput{
			URL:       strings.TrimRight(baseURL, "/") + "/api/mcp/files/download/" + token,
			Path:      transfer.FilePath,
			Filename:  transfer.Filename,
			Size:      transfer.Size,
			ExpiresAt: expiresAt.Format(time.RFC3339),
			SingleUse: true,
			Method:    http.MethodGet,
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "create_upload_url",
		Description: "Generate a single-use temporary HTTP upload URL that saves an uploaded file (PUT raw body or POST raw/multipart form) to the specified path on a target (over SSH or Agent). Pass target_id or session_id plus path. Requires file upload permission.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpCreateUploadURLInput) (*mcp.CallToolResult, mcpCreateUploadURLOutput, error) {
		var out mcpCreateUploadURLOutput
		baseURL := a.mcpBaseURLFromContext(ctx)
		if baseURL == "" {
			return nil, out, errors.New("public base URL is not configured; set MCP Base URL in System Settings")
		}
		ttl, err := normalizeMCPTransferTTL(in.TTLSeconds)
		if err != nil {
			return nil, out, err
		}
		var resolvedPath string
		err = a.withMCPTargetFile(ctx, actor, in.TargetID, in.SessionID, in.Path, "upload_url_create", false, true, func(_ context.Context, _ *sftp.Client, filePath string) error {
			resolvedPath = filePath
			return nil
		})
		if err != nil {
			return nil, out, err
		}
		target, sessionID, sourceIP, err := a.resolvePinnedMCPTransferTarget(ctx, actor, in.TargetID, in.SessionID)
		if err != nil {
			return nil, out, err
		}
		expiresAt := time.Now().UTC().Add(time.Duration(ttl) * time.Second)
		token, err := a.mcpFileTransfers.create(mcpFileTransfer{
			Direction: "upload",
			Target:    target,
			FilePath:  resolvedPath,
			Filename:  pathpkg.Base(resolvedPath),
			UserID:    actor.ID,
			TargetID:  target.ID,
			OrgID:     organizationIDForTarget(target),
			SessionID: sessionID,
			SourceIP:  sourceIP,
			ExpiresAt: expiresAt,
		})
		if err != nil {
			return nil, out, err
		}
		out = mcpCreateUploadURLOutput{
			URL:       strings.TrimRight(baseURL, "/") + "/api/mcp/files/upload/" + token,
			Path:      resolvedPath,
			ExpiresAt: expiresAt.Format(time.RFC3339),
			SingleUse: true,
			Methods:   []string{http.MethodPut, http.MethodPost},
		}
		return nil, out, nil
	})
}

func normalizeMCPTransferTTL(seconds int) (int, error) {
	if seconds == 0 {
		return mcpTransferDefaultTTL, nil
	}
	if seconds < mcpTransferMinTTL || seconds > mcpTransferMaxTTL {
		return 0, fmt.Errorf("ttl_seconds must be between %d and %d", mcpTransferMinTTL, mcpTransferMaxTTL)
	}
	return seconds, nil
}

func (a *App) mcpBaseURLFromContext(ctx context.Context) string {
	if value, ok := ctx.Value(mcpRequestBaseURLKey{}).(string); ok && strings.TrimSpace(value) != "" {
		return strings.TrimRight(strings.TrimSpace(value), "/")
	}
	if cfg, err := a.loadMCPSettings(ctx); err == nil && cfg.BaseURL != "" {
		return cfg.BaseURL
	}
	if host := strings.TrimSpace(a.cfg.publicHost()); host != "" {
		if strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
			return strings.TrimRight(host, "/")
		}
		return "http://" + strings.TrimRight(host, "/")
	}
	return ""
}

func (a *App) resolvePinnedMCPTransferTarget(ctx context.Context, actor store.User, targetID, sessionID string) (store.SSHTarget, string, string, error) {
	sourceIP, _ := ctx.Value(mcpSessionSourceIPKey{}).(string)
	sessionID = strings.TrimSpace(sessionID)
	targetID = strings.TrimSpace(targetID)
	if sessionID != "" {
		session, err := a.mcpSessionForUser(ctx, actor, sessionID)
		if err != nil {
			return store.SSHTarget{}, "", "", err
		}
		targetID = session.target.ID
		if sourceIP == "" {
			sourceIP = session.sourceIP
		}
	}
	if targetID == "" {
		return store.SSHTarget{}, "", "", errors.New("either target_id or session_id is required")
	}
	target, _, _, _, err := a.targetSFTPAccess(ctx, targetID, actor, sourceIP)
	if err != nil {
		return store.SSHTarget{}, "", "", err
	}
	if err := a.requireMCPTargetInScope(ctx, target); err != nil {
		return store.SSHTarget{}, "", "", err
	}
	if target.CredentialID != "" {
		credential, err := a.store.Repository().GetSSHCredential(ctx, target.CredentialID)
		if err != nil {
			return store.SSHTarget{}, "", "", err
		}
		if credential.OwnerType != target.OwnerType || credential.OwnerID != target.OwnerID {
			return store.SSHTarget{}, "", "", errOwnerAccess
		}
		target.RemoteUsername, target.AuthType = credential.Username, credential.AuthType
		target.EncryptedSecret = credential.EncryptedSecret
		target.CredentialID = ""
	}
	return target, sessionID, sourceIP, nil
}

func (a *App) withMCPTargetFile(ctx context.Context, actor store.User, targetID, sessionID, inputPath, action string, needDownload, needUpload bool, operation func(context.Context, *sftp.Client, string) error) (opErr error) {
	sessionID = strings.TrimSpace(sessionID)
	targetID = strings.TrimSpace(targetID)
	if sessionID != "" {
		return a.withMCPSessionFileAccess(ctx, actor, sessionID, inputPath, action, needDownload, needUpload, operation)
	}
	if targetID == "" {
		return errors.New("either target_id or session_id is required")
	}
	if strings.TrimSpace(inputPath) == "" || strings.ContainsAny(inputPath, "\x00\r\n\x1b") {
		return errors.New("a valid file path is required")
	}
	if err := a.ensureServices(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	started := time.Now().UTC()
	sourceIP, _ := ctx.Value(mcpSessionSourceIPKey{}).(string)
	target, decision, upload, download, err := a.targetSFTPAccess(ctx, targetID, actor, sourceIP)
	if err != nil {
		return err
	}
	if err := a.requireMCPTargetInScope(ctx, target); err != nil {
		return err
	}
	resolvedPath := inputPath
	defer func() {
		code, reason := 0, decision.Reason
		if opErr != nil {
			code, reason = 255, opErr.Error()
		}
		if decision.Action == store.DecisionDeny {
			code = 126
		}
		ended := time.Now().UTC()
		_, _ = a.createAuditLog(context.WithoutCancel(ctx), store.CreateCommandAuditLogParams{
			UserID: actor.ID, TargetID: target.ID, OrganizationID: organizationIDForTarget(target),
			PublicKeyName: "MCP file", Command: "sftp " + action + " " + resolvedPath,
			RequestType: store.RequestSFTP, PolicyDecision: decision.Action, PolicyReason: reason,
			ExitCode: &code, StartedAt: started, EndedAt: &ended, RemoteAddress: sourceIP,
		})
	}()
	if decision.Action == store.DecisionDeny {
		return fmt.Errorf("file access denied: %s", decision.Reason)
	}
	if (needDownload && !download) || (needUpload && !upload) {
		decision.Action = store.DecisionDeny
		return errors.New("file operation is not allowed by upload/download policy")
	}
	if target.CredentialID != "" {
		credential, err := a.store.Repository().GetSSHCredential(ctx, target.CredentialID)
		if err != nil {
			return err
		}
		if credential.OwnerType != target.OwnerType || credential.OwnerID != target.OwnerID {
			return errOwnerAccess
		}
		target.RemoteUsername, target.AuthType = credential.Username, credential.AuthType
		target.EncryptedSecret = credential.EncryptedSecret
		target.CredentialID = ""
	}
	client, closeClient, err := a.openSFTPClient(ctx, target)
	if err != nil {
		return err
	}
	var once sync.Once
	cleanup := func() { once.Do(closeClient) }
	stopIO := context.AfterFunc(ctx, cleanup)
	defer cleanup()
	defer stopIO()

	cwd := ""
	if !mcpSessionPathIsAbsolute(inputPath) {
		cwd, err = client.Getwd()
		if err != nil {
			return fmt.Errorf("resolve working directory: %w", err)
		}
	}
	resolvedPath, err = resolveMCPSessionPath(cwd, inputPath)
	if err != nil {
		return err
	}
	if err := operation(ctx, client, resolvedPath); err != nil {
		return err
	}
	return ctx.Err()
}

func (a *App) withMCPSessionFileAccess(ctx context.Context, actor store.User, sessionID, inputPath, action string, needDownload, needUpload bool, operation func(context.Context, *sftp.Client, string) error) error {
	permAction := "read"
	if needDownload && needUpload {
		permAction = "edit"
	} else if needUpload {
		permAction = "write"
	}
	return a.withMCPSessionFile(ctx, actor, sessionID, inputPath, permAction, operation)
}

func (a *App) handleMCPFileDownload(w http.ResponseWriter, r *http.Request) {
	if err := a.ensureServices(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	token := r.PathValue("token")
	entry, status, err := a.mcpFileTransfers.claim(token, "download")
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	started := time.Now().UTC()
	var opErr error
	defer func() {
		code, reason := 0, ""
		if opErr != nil {
			code, reason = 255, opErr.Error()
		}
		ended := time.Now().UTC()
		_, _ = a.createAuditLog(context.WithoutCancel(r.Context()), store.CreateCommandAuditLogParams{
			UserID: entry.UserID, TargetID: entry.TargetID, OrganizationID: entry.OrgID,
			PublicKeyName: "MCP download URL", SessionID: entry.SessionID,
			Command:     "sftp download_url " + entry.FilePath,
			RequestType: store.RequestSFTP, PolicyDecision: store.DecisionAllow, PolicyReason: reason,
			ExitCode: &code, StartedAt: started, EndedAt: &ended, RemoteAddress: sshSourceIPFromRequest(r),
		})
	}()
	client, closeClient, err := a.openSFTPClient(r.Context(), entry.Target)
	if err != nil {
		opErr = err
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer closeClient()
	f, err := client.Open(entry.FilePath)
	if err != nil {
		opErr = err
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		opErr = err
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if info.IsDir() {
		opErr = errors.New("path is a directory")
		writeError(w, http.StatusBadRequest, opErr.Error())
		return
	}
	contentType := mime.TypeByExtension(strings.ToLower(pathpkg.Ext(entry.Filename)))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", formatContentDisposition(entry.Filename))
	if info.Size() >= 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size()))
	}
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, f); err != nil {
		opErr = err
	}
}

func (a *App) handleMCPFileUpload(w http.ResponseWriter, r *http.Request) {
	if err := a.ensureServices(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	token := r.PathValue("token")
	entry, status, err := a.mcpFileTransfers.claim(token, "upload")
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	started := time.Now().UTC()
	var opErr error
	defer func() {
		code, reason := 0, ""
		if opErr != nil {
			code, reason = 255, opErr.Error()
		}
		ended := time.Now().UTC()
		_, _ = a.createAuditLog(context.WithoutCancel(r.Context()), store.CreateCommandAuditLogParams{
			UserID: entry.UserID, TargetID: entry.TargetID, OrganizationID: entry.OrgID,
			PublicKeyName: "MCP upload URL", SessionID: entry.SessionID,
			Command:     "sftp upload_url " + entry.FilePath,
			RequestType: store.RequestSFTP, PolicyDecision: store.DecisionAllow, PolicyReason: reason,
			ExitCode: &code, StartedAt: started, EndedAt: &ended, RemoteAddress: sshSourceIPFromRequest(r),
		})
	}()
	r.Body = http.MaxBytesReader(w, r.Body, mcpUploadURLMaxBytes)
	var src io.Reader = r.Body
	contentType := r.Header.Get("Content-Type")
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err != nil {
			opErr = err
			writeError(w, http.StatusBadRequest, "invalid multipart upload: "+err.Error())
			return
		}
		var part io.Reader
		for {
			p, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				opErr = err
				writeError(w, http.StatusBadRequest, "read multipart upload: "+err.Error())
				return
			}
			if p.FileName() != "" || p.FormName() == "file" {
				part = p
				defer p.Close()
				break
			}
			_ = p.Close()
		}
		if part == nil {
			opErr = errors.New("multipart upload missing file part")
			writeError(w, http.StatusBadRequest, opErr.Error())
			return
		}
		src = part
	}

	client, closeClient, err := a.openSFTPClient(r.Context(), entry.Target)
	if err != nil {
		opErr = err
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer closeClient()
	if dir := mcpSessionPathDir(entry.FilePath); dir != "" && dir != "." {
		if err := client.MkdirAll(dir); err != nil {
			opErr = err
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	dst, err := client.OpenFile(entry.FilePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		opErr = err
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	written, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	if copyErr != nil {
		opErr = copyErr
		writeError(w, http.StatusBadRequest, copyErr.Error())
		return
	}
	if closeErr != nil {
		opErr = closeErr
		writeError(w, http.StatusInternalServerError, closeErr.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"path":          entry.FilePath,
		"bytes_written": written,
	})
}

func formatContentDisposition(filename string) string {
	clean := strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r == '\r' || r == '\n' {
			return '_'
		}
		return r
	}, filename)
	if clean == "" {
		clean = "download"
	}
	return fmt.Sprintf("attachment; filename=\"%s\"; filename*=UTF-8''%s", clean, url.PathEscape(filename))
}

func detectMCPImageMIME(filePath string, data []byte) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	if bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return "image/png", true
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "image/jpeg", true
	}
	if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
		return "image/gif", true
	}
	if len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp", true
	}
	if bytes.HasPrefix(data, []byte("BM")) {
		return "image/bmp", true
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte{0x00, 0x00, 0x01, 0x00}) {
		return "image/x-icon", true
	}
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		brand := string(data[8:12])
		if brand == "avif" || brand == "avis" || brand == "mif1" {
			return "image/avif", true
		}
	}
	detected := http.DetectContentType(data)
	switch detected {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/x-icon":
		return detected, true
	}
	switch strings.ToLower(pathpkg.Ext(filePath)) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".webp":
		return "image/webp", true
	case ".gif":
		return "image/gif", true
	case ".bmp":
		return "image/bmp", true
	case ".ico":
		return "image/x-icon", true
	case ".avif":
		return "image/avif", true
	}
	return "", false
}
