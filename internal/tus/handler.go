package tus

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"fls/internal/config"
	"fls/internal/middleware"
	"fls/internal/model"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type uploadInfo struct {
	mu          sync.Mutex
	id          string
	size        int64
	offset      int64
	metadata    map[string]string
	storagePath string
	isFinished  bool
	isCancelled bool
	tempDir     string
}

type Handler struct {
	db      *sql.DB
	dataDir string
	uploads sync.Map
	cfg     *config.Config
}

func New(db *sql.DB, dataDir string, cfg *config.Config) *Handler {
	return &Handler{db: db, dataDir: dataDir, cfg: cfg}
}

func (h *Handler) Mount() http.Handler {
	r := chi.NewRouter()
	r.Post("/tus", h.TusCreateUpload)
	r.Patch("/tus/{id}", h.TusPatchUpload)
	r.Head("/tus/{id}", h.TusHeadUpload)
	r.Delete("/tus/{id}", h.TusDeleteUpload)
	r.Post("/simple", h.SimpleUpload)
	return r
}

func (h *Handler) SimpleUpload(w http.ResponseWriter, r *http.Request) {
	maxSize := int64(10 << 30) // default 10GB
	if h.cfg != nil {
		if cfgMax := h.cfg.GetMaxUploadSize(); cfgMax > 0 {
			maxSize = cfgMax
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSize)

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, "failed to parse form: "+err.Error(), http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "missing file field: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()

	f, err := h.StoreUpload(header.Filename, file)
	if err != nil {
		http.Error(w, "failed to store upload: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"id":            f.ID,
		"filename":      f.Filename,
		"original_name": f.OriginalName,
		"size":          f.Size,
		"mime_type":     f.MimeType,
	})
}

// StoreUpload persists the uploaded content under data-dir/uploads and records it in the files table.
func (h *Handler) StoreUpload(filename string, content io.Reader) (*model.File, error) {
	id := uuid.New().String()
	now := time.Now()
	storageDir := filepath.Join(h.dataDir, "uploads", now.Format("2006-01"), id)
	if err := os.MkdirAll(storageDir, 0755); err != nil {
		return nil, fmt.Errorf("create storage: %w", err)
	}

	cleanFilename := filepath.Base(strings.ReplaceAll(filename, "\\", "/"))
	cleanFilename = strings.ReplaceAll(cleanFilename, "/", "")
	cleanFilename = strings.ReplaceAll(cleanFilename, "\\", "")
	if cleanFilename == "" || cleanFilename == "." {
		cleanFilename = "file"
	}
	storedName := id + "_" + cleanFilename
	storagePath := filepath.Join(storageDir, storedName)
	if err := middleware.ValidatePath(storageDir, storagePath); err != nil {
		return nil, fmt.Errorf("invalid filename: %w", err)
	}

	dst, err := os.Create(storagePath)
	if err != nil {
		return nil, fmt.Errorf("create file: %w", err)
	}
	defer dst.Close()

	written, err := io.Copy(dst, content)
	if err != nil {
		os.Remove(storagePath)
		return nil, fmt.Errorf("save file: %w", err)
	}

	buf := make([]byte, 512)
	dst.Seek(0, 0)
	n, _ := dst.Read(buf)
	mimeType := http.DetectContentType(buf[:n])

	_, err = h.db.Exec(
		`INSERT INTO files (id, filename, original_name, size, mime_type, storage_path, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		id, storedName, cleanFilename, written, mimeType, storagePath,
	)
	if err != nil {
		os.Remove(storagePath)
		return nil, fmt.Errorf("save record: %w", err)
	}

	slog.Info("file uploaded", "id", id, "name", cleanFilename, "size", written)

	return &model.File{
		ID:           id,
		Filename:     storedName,
		OriginalName: cleanFilename,
		Size:         written,
		MimeType:     mimeType,
		StoragePath:  storagePath,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}
