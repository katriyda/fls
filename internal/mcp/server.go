// Package mcp exposes FLS to AI agents over the Model Context Protocol.
package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"time"

	"fls/internal/config"
	"fls/internal/model"
	"fls/internal/service"
	"fls/internal/tus"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxToolUploadSize caps inline tool payloads; larger files should use the TUS endpoint.
const maxToolUploadSize = 8 << 20

type Deps struct {
	AgentToken string
	Files      *service.FileService
	Shares     *service.ShareService
	Uploads    *tus.Handler
	Cfg        *config.Config
}

func Handler(d Deps) http.Handler {
	t := &tools{d: d}

	s := sdk.NewServer(&sdk.Implementation{Name: "fls", Version: "1.0"}, &sdk.ServerOptions{
		Instructions: "FLS 是自托管的文件分享服务。典型流程：有现成文件用 list_files 拿 file_id，或直接上传一段内容，然后 create_share 生成链接，把返回的 url 发给用户。不指定 expires_in_hours 时分享永久有效；删除不可恢复。",
	})

	sdk.AddTool(s, &sdk.Tool{
		Name:        "list_files",
		Description: "列出已上传的文件（可能带 query 过滤）。先拿到 file_id，再用 create_share 生成分享链接。",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, t.listFiles)

	sdk.AddTool(s, &sdk.Tool{
		Name:        "upload_file",
		Description: "把一段文本或 base64 内容保存成文件（≤8MB）。content_text 和 content_base64 二选一。返回的 id 可传给 create_share。",
		Annotations: &sdk.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, t.uploadFile)

	sdk.AddTool(s, &sdk.Tool{
		Name:        "create_share",
		Description: "为文件（file_id）或一段文本（text）创建分享链接，返回 url 和 download_url。file_id 与 text 二选一；password 可选；expires_in_hours 为 0 表示永久。",
		Annotations: &sdk.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, t.createShare)

	handler := sdk.NewStreamableHTTPHandler(
		func(*http.Request) *sdk.Server { return s },
		&sdk.StreamableHTTPOptions{Stateless: true},
	)
	return requireToken(d.AgentToken, handler)
}

type tools struct {
	d Deps
}

type fileView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Size      int64     `json:"size"`
	MimeType  string    `json:"mime_type"`
	CreatedAt time.Time `json:"created_at"`
}

func newFileView(f *model.File) fileView {
	return fileView{
		ID:        f.ID,
		Name:      f.OriginalName,
		Size:      f.Size,
		MimeType:  f.MimeType,
		CreatedAt: f.CreatedAt,
	}
}

type listFilesInput struct {
	Query string `json:"query,omitempty" jsonschema:"按文件名过滤，可选"`
	Limit int    `json:"limit,omitempty" jsonschema:"最多返回条数，默认 20，最大 100"`
}

type listFilesOutput struct {
	Files []fileView `json:"files"`
	Total int        `json:"total"`
}

func (t *tools) listFiles(_ context.Context, _ *sdk.CallToolRequest, in listFilesInput) (*sdk.CallToolResult, listFilesOutput, error) {
	files, total, err := t.d.Files.List(in.Query, in.Limit, 0)
	if err != nil {
		return toolErr("读取文件列表失败: " + err.Error()), listFilesOutput{}, nil
	}

	out := listFilesOutput{Files: make([]fileView, 0, len(files)), Total: total}
	for _, f := range files {
		out.Files = append(out.Files, newFileView(f))
	}
	return nil, out, nil
}

type uploadFileInput struct {
	Filename      string `json:"filename" jsonschema:"保存的文件名，例如 report.md"`
	ContentText   string `json:"content_text,omitempty" jsonschema:"文本内容；与 content_base64 二选一"`
	ContentBase64 string `json:"content_base64,omitempty" jsonschema:"base64 编码的二进制内容；与 content_text 二选一"`
}

type uploadFileOutput struct {
	File fileView `json:"file"`
}

func (t *tools) uploadFile(_ context.Context, _ *sdk.CallToolRequest, in uploadFileInput) (*sdk.CallToolResult, uploadFileOutput, error) {
	if strings.TrimSpace(in.Filename) == "" {
		return toolErr("filename 不能为空"), uploadFileOutput{}, nil
	}
	if in.ContentText != "" && in.ContentBase64 != "" {
		return toolErr("content_text 和 content_base64 只能二选一"), uploadFileOutput{}, nil
	}

	var data []byte
	switch {
	case in.ContentText != "":
		data = []byte(in.ContentText)
	case in.ContentBase64 != "":
		decoded, err := base64.StdEncoding.DecodeString(in.ContentBase64)
		if err != nil {
			return toolErr("content_base64 解码失败: " + err.Error()), uploadFileOutput{}, nil
		}
		data = decoded
	default:
		return toolErr("需要 content_text 或 content_base64"), uploadFileOutput{}, nil
	}

	if len(data) > maxToolUploadSize {
		return toolErr("内容超过 8MB，请改用 TUS 上传接口 POST /api/upload/tus"), uploadFileOutput{}, nil
	}

	f, err := t.d.Uploads.StoreUpload(in.Filename, bytes.NewReader(data))
	if err != nil {
		return toolErr("保存文件失败: " + err.Error()), uploadFileOutput{}, nil
	}
	return nil, uploadFileOutput{File: newFileView(f)}, nil
}

type createShareInput struct {
	FileID         string `json:"file_id,omitempty" jsonschema:"已有文件的 id；与 text 二选一"`
	Text           string `json:"text,omitempty" jsonschema:"要分享的文本；与 file_id 二选一"`
	Password       string `json:"password,omitempty" jsonschema:"可选的访问密码"`
	ExpiresInHours int    `json:"expires_in_hours,omitempty" jsonschema:"多少小时后过期；0 表示永久"`
	MaxDownloads   int    `json:"max_downloads,omitempty" jsonschema:"最多下载次数；0 表示不限"`
}

type shareView struct {
	ID                string     `json:"id"`
	Token             string     `json:"token"`
	Type              string     `json:"type"`
	URL               string     `json:"url"`
	DownloadURL       string     `json:"download_url"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
	MaxDownloads      int        `json:"max_downloads"`
	PasswordProtected bool       `json:"password_protected"`
}

type createShareOutput struct {
	Share shareView `json:"share"`
}

func (t *tools) createShare(ctx context.Context, _ *sdk.CallToolRequest, in createShareInput) (*sdk.CallToolResult, createShareOutput, error) {
	if in.FileID != "" && in.Text != "" {
		return toolErr("file_id 和 text 只能二选一"), createShareOutput{}, nil
	}
	if in.FileID == "" && in.Text == "" {
		return toolErr("需要 file_id 或 text"), createShareOutput{}, nil
	}
	if in.ExpiresInHours < 0 || in.MaxDownloads < 0 {
		return toolErr("expires_in_hours 和 max_downloads 不能为负数"), createShareOutput{}, nil
	}

	var expiresAt *time.Time
	if in.ExpiresInHours > 0 {
		expires := time.Now().Add(time.Duration(in.ExpiresInHours) * time.Hour)
		expiresAt = &expires
	}

	share, err := t.d.Shares.Create(service.CreateParams{
		FileID:       in.FileID,
		TextContent:  in.Text,
		Password:     in.Password,
		ExpiresAt:    expiresAt,
		MaxDownloads: in.MaxDownloads,
	})
	if err != nil {
		return toolErr("创建分享失败: " + err.Error()), createShareOutput{}, nil
	}

	base := t.baseURL(ctx)
	out := createShareOutput{Share: shareView{
		ID:                share.ID,
		Token:             share.Token,
		Type:              share.ContentType,
		URL:               base + "/s/" + share.Token,
		DownloadURL:       base + "/s/" + share.Token + "/download",
		ExpiresAt:         share.ExpiresAt,
		MaxDownloads:      share.MaxDownloads,
		PasswordProtected: share.PasswordHash != "",
	}}
	return nil, out, nil
}

// baseURL prefers the configured public URL, then the origin of the HTTP request.
func (t *tools) baseURL(ctx context.Context) string {
	if u := strings.TrimSuffix(t.d.Cfg.GetPublicBaseURL(), "/"); u != "" {
		return u
	}
	if u, ok := ctx.Value(baseURLKey{}).(string); ok {
		return u
	}
	return ""
}

func toolErr(msg string) *sdk.CallToolResult {
	return &sdk.CallToolResult{
		IsError: true,
		Content: []sdk.Content{&sdk.TextContent{Text: msg}},
	}
}

type baseURLKey struct{}

func requireToken(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got string
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			got = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
		gotSum := sha256.Sum256([]byte(got))

		if got == "" || subtle.ConstantTimeCompare(gotSum[:], want[:]) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("WWW-Authenticate", `Bearer realm="fls"`)
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintln(w, `{"error":"unauthorized"}`)
			return
		}

		ctx := context.WithValue(r.Context(), baseURLKey{}, requestOrigin(r))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func requestOrigin(r *http.Request) string {
	host := r.Host
	if forwarded := r.Header.Get("X-Forwarded-Host"); forwarded != "" {
		host = forwarded
	}
	if host == "" {
		return ""
	}

	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + host
}

func boolPtr(b bool) *bool { return &b }
