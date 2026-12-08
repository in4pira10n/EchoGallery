package sqlite

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"echogallery/internal/storage"
)

type sortedFavoriteCursor struct {
	Sort      string
	Direction string
	Value     any
	Super     any
	ID        int64
}

type favoriteSortValue struct{ value any }

func (v *favoriteSortValue) Scan(value any) error {
	if data, ok := value.([]byte); ok {
		v.value = string(data)
	} else {
		v.value = value
	}
	return nil
}

func favoriteCursorValue(value any) (any, error) {
	number, ok := value.(json.Number)
	if !ok {
		return value, nil
	}
	if integer, err := number.Int64(); err == nil {
		return integer, nil
	}
	return number.Float64()
}

func (s *DB) listSortedFavorites(params storage.ListPhotosParams) (*storage.PhotoPage, error) {
	limit := params.Limit
	if limit <= 0 {
		limit = 30
	}
	column := "taken_at"
	switch params.Sort {
	case "favorite_time":
		column = "favorited_at"
	case "size":
		column = "size"
	case "name":
		column = "original_name COLLATE NOCASE"
	}
	direction, comparison := "DESC", "<"
	if params.Reverse {
		direction, comparison = "ASC", ">"
	}
	where := "uploaded_by = ? AND deleted_at IS NULL AND is_favorite = 1"
	args := []any{params.UserID}
	if params.MediaKind != "" {
		where += " AND media_kind = ?"
		args = append(args, params.MediaKind)
	}

	var total int
	if !params.SkipTotal {
		if err := s.db.QueryRow("SELECT COUNT(*) FROM photos WHERE "+where, args...).Scan(&total); err != nil {
			return nil, err
		}
	}
	if params.Cursor != "" {
		encoded, err := base64.URLEncoding.DecodeString(params.Cursor)
		if err != nil {
			return nil, err
		}
		var cursor sortedFavoriteCursor
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		if err := decoder.Decode(&cursor); err != nil {
			return nil, err
		}
		if cursor.Sort != params.Sort || cursor.Direction != direction || cursor.ID <= 0 {
			return nil, fmt.Errorf("invalid favorites cursor")
		}
		group, err := favoriteCursorValue(cursor.Super)
		if err != nil {
			return nil, err
		}
		value, err := favoriteCursorValue(cursor.Value)
		if err != nil {
			return nil, err
		}
		where += " AND (is_super_favorite < ? OR (is_super_favorite = ? AND (" + column + ", id) " + comparison + " (?, ?)))"
		args = append(args, group, group, value, cursor.ID)
	}

	// Unary + preserves the underlying SQLite value without converting
	// legacy DATETIME strings through the driver's time.Time parser.
	rows, err := s.db.Query(`
		SELECT id, uuid, original_name, media_kind, mime_type, size, width, height, duration_ms,
		       storage_rel_path, source_rel_path, exif_json, is_favorite, is_super_favorite,
		       taken_at, uploaded_at, uploaded_by, deleted_at, deleted_by, +(`+column+`), is_super_favorite
		FROM photos WHERE `+where+`
		ORDER BY is_super_favorite DESC, `+column+" "+direction+", id "+direction+` LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, err
	}

	var boundary, group favoriteSortValue
	page, err := collectMediaPageWithScanner(rows, limit, func(row interface{ Scan(...interface{}) error }) (*storage.Photo, error) {
		return scanPhotoRecord(row, &boundary, &group)
	}, func(p *storage.Photo) string {
		encoded, _ := json.Marshal(sortedFavoriteCursor{Sort: params.Sort, Direction: direction, Value: boundary.value, Super: group.value, ID: p.ID})
		return base64.URLEncoding.EncodeToString(encoded)
	})
	if err != nil {
		return nil, err
	}
	if err := s.attachSharedPlaybackMetadata(page.Photos); err != nil {
		return nil, err
	}
	page.Total = total
	return page, nil
}
