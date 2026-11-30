package service

import (
	"database/sql"
	"fmt"

	"fls/internal/model"
)

type FileService struct {
	db *sql.DB
}

func NewFileService(db *sql.DB) *FileService {
	return &FileService{db: db}
}

func (s *FileService) List(search string, limit, offset int) ([]*model.File, int, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	var total int
	countQuery := "SELECT COUNT(*) FROM files"
	args := []interface{}{}
	if search != "" {
		countQuery += " WHERE original_name LIKE ?"
		args = append(args, "%"+search+"%")
	}
	if err := s.db.QueryRow(countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count files: %w", err)
	}

	listQuery := `SELECT id, filename, original_name, size, mime_type, storage_path, created_at, updated_at FROM files`
	listArgs := []interface{}{}
	if search != "" {
		listQuery += " WHERE original_name LIKE ?"
		listArgs = append(listArgs, "%"+search+"%")
	}
	listQuery += " ORDER BY created_at DESC LIMIT ? OFFSET ?"
	listArgs = append(listArgs, limit, offset)

	rows, err := s.db.Query(listQuery, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list files: %w", err)
	}
	defer rows.Close()

	files := make([]*model.File, 0)
	for rows.Next() {
		var f model.File
		if err := rows.Scan(&f.ID, &f.Filename, &f.OriginalName, &f.Size, &f.MimeType, &f.StoragePath, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan file: %w", err)
		}
		files = append(files, &f)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate files: %w", err)
	}

	return files, total, nil
}
