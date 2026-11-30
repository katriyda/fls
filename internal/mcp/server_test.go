package mcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"fls/internal/config"
	"fls/internal/database"
	mcpsrv "fls/internal/mcp"
	"fls/internal/service"
	"fls/internal/tus"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func newTestHandler(t *testing.T, token string) http.Handler {
	t.Helper()

	dataDir := t.TempDir()
	db, err := database.New(filepath.Join(dataDir, "fls.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	cfg := config.New(db.DB)
	shares := service.NewShareService(db.DB, cfg)
	files := service.NewFileService(db.DB)
	uploads := tus.New(db.DB, dataDir, cfg)

	return mcpsrv.Handler(mcpsrv.Deps{
		AgentToken: token,
		Files:      files,
		Shares:     shares,
		Uploads:    uploads,
		Cfg:        cfg,
	})
}

type authTransport struct {
	token string
}

func (a authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+a.token)
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, endpoint, token string) *sdk.ClientSession {
	t.Helper()

	transport := &sdk.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: &http.Client{Transport: authTransport{token: token}},
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1.0"}, nil)
	session, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func callTool(t *testing.T, session *sdk.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()

	res, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("%s returned error: %+v", name, res.Content)
	}

	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal %s result: %v", name, err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal %s result: %v", name, err)
	}
	return out
}

func TestUploadShareListFlow(t *testing.T) {
	handler := newTestHandler(t, "test-token")
	server := httptest.NewServer(handler)
	defer server.Close()

	session := connect(t, server.URL, "test-token")

	uploaded := callTool(t, session, "upload_file", map[string]any{
		"filename":     "note.txt",
		"content_text": "hello from agent",
	})
	file, ok := uploaded["file"].(map[string]any)
	if !ok {
		t.Fatalf("missing file in upload result: %+v", uploaded)
	}
	if file["name"] != "note.txt" {
		t.Fatalf("unexpected file name: %v", file["name"])
	}

	created := callTool(t, session, "create_share", map[string]any{
		"file_id": file["id"],
	})
	share, ok := created["share"].(map[string]any)
	if !ok {
		t.Fatalf("missing share in create result: %+v", created)
	}
	url, _ := share["url"].(string)
	if !strings.HasPrefix(url, server.URL) || !strings.Contains(url, "/s/") {
		t.Fatalf("unexpected share url: %q", url)
	}

	listed := callTool(t, session, "list_files", map[string]any{"query": "note"})
	files, _ := listed["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("expected 1 file, got %+v", listed)
	}
}

func TestRequireToken(t *testing.T) {
	handler := newTestHandler(t, "right-token")

	for _, tc := range []struct {
		name   string
		header string
	}{
		{"missing", ""},
		{"wrong", "Bearer wrong-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/mcp", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d", rec.Code)
			}
		})
	}
}
