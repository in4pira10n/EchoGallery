package sqlite

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"echogallery/internal/storage"
)

type albumPhotoCursor struct {
	Sort string    `json:"s"`
	Time time.Time `json:"t,omitempty"`
	Name string    `json:"n,omitempty"`
	Size int64     `json:"z,omitempty"`
	ID   int64     `json:"i"`
}

const legacyFolderAlbumDescription = "自动从文件夹导入"

func normalizeAlbumSourcePath(value string) string {
	return strings.Trim(strings.ReplaceAll(strings.TrimSpace(value), "\\", "/"), "/")
}

func normalizeAlbumPhotoSort(sort string) string {
	switch strings.TrimSpace(strings.ToLower(sort)) {
	case "name":
		return "name"
	case "size":
		return "size"
	case "timeline_asc":
		return "timeline_asc"
	default:
		return "timeline_desc"
	}
}

func reverseAlbumPhotos(photos []*storage.Photo) {
	for i, j := 0, len(photos)-1; i < j; i, j = i+1, j-1 {
		photos[i], photos[j] = photos[j], photos[i]
	}
}

func normalizeAlbumBeforePage(page *storage.PhotoPage, sort string) *storage.PhotoPage {
	if page == nil || len(page.Photos) <= 1 {
		return page
	}
	switch normalizeAlbumPhotoSort(sort) {
	case "timeline_desc", "timeline_asc", "size":
		reverseAlbumPhotos(page.Photos)
	}
	return page
}

func albumLocateCursorForPhoto(photo *storage.Photo, sort string) string {
	if photo == nil {
		return ""
	}
	sort = normalizeAlbumPhotoSort(sort)
	cursor := albumPhotoCursor{
		Sort: sort,
		Time: photo.TakenAt,
		Name: photo.OriginalName,
		Size: photo.Size,
		ID:   photo.ID,
	}
	return encodeAlbumPhotoCursor(cursor)
}

func (s *DB) buildAlbumPhotoScope(albumID int64, userID int64, mediaKind string) (string, string, []interface{}, error) {
	var sourceKind string
	var description string
	var sourceRelPath string
	var name string
	var smartMatchMode string
	var smartRulesJSON string
	if err := s.db.QueryRow(`
		SELECT name, source_kind, description, source_rel_path, smart_match_mode, smart_rules_json
		FROM albums
		WHERE id = ? AND created_by = ? AND deleted_at IS NULL`, albumID, userID).Scan(&name, &sourceKind, &description, &sourceRelPath, &smartMatchMode, &smartRulesJSON); err != nil {
		if err == sql.ErrNoRows {
			return "", "", nil, nil
		}
		return "", "", nil, fmt.Errorf("查询相册失败: %w", err)
	}
	isFolderAlbum := sourceKind == "folder" || (sourceKind == "" && description == legacyFolderAlbumDescription)
	sourceRelPath = normalizeAlbumSourcePath(sourceRelPath)
	isRootFolderAlbum := isFolderAlbum && sourceRelPath == "" && strings.TrimSpace(name) == "根目录"
	if isFolderAlbum && sourceRelPath == "" && !isRootFolderAlbum {
		sourceRelPath = normalizeAlbumSourcePath(name)
	}
	where := "p.uploaded_by = ? AND p.deleted_at IS NULL"
	args := []interface{}{userID}
	joinClause := ""
	if sourceKind == "smart" {
		var rules []storage.SmartAlbumRule
		if err := json.Unmarshal([]byte(smartRulesJSON), &rules); err != nil {
			return "", "", nil, fmt.Errorf("读取智能相册规则失败: %w", err)
		}
		predicate, ruleArgs, err := smartAlbumPredicate("p", smartMatchMode, rules)
		if err != nil {
			return "", "", nil, fmt.Errorf("智能相册规则无效: %w", err)
		}
		where += " AND " + predicate
		args = append(args, ruleArgs...)
	} else if isRootFolderAlbum {
		where += " AND instr(p.source_rel_path, '/') = 0"
	} else if isFolderAlbum && sourceRelPath != "" {
		where += ` AND (
			(substr(p.source_rel_path, 1, length(?) + 1) = ? || '/' AND instr(substr(p.source_rel_path, ?), '/') = 0)
			OR (
				p.source_rel_path = ''
				AND EXISTS (
					SELECT 1 FROM album_photos legacy_ap
					WHERE legacy_ap.album_id = ? AND legacy_ap.photo_id = p.id
				)
			)
		)`
		args = append(args, sourceRelPath, sourceRelPath, utf8.RuneCountInString(sourceRelPath)+2, albumID)
	} else {
		joinClause = "JOIN album_photos ap ON ap.photo_id = p.id"
		where += " AND ap.album_id = ?"
		args = append(args, albumID)
	}
	if mediaKind != "" {
		where += " AND p.media_kind = ?"
		args = append(args, mediaKind)
	}
	return where, joinClause, args, nil
}

func (s *DB) queryAlbumTarget(where string, joinClause string, args []interface{}, photoID int64) (*storage.Photo, error) {
	queryArgs := append([]interface{}{}, args...)
	queryArgs = append(queryArgs, photoID)
	row := s.db.QueryRow(`
		SELECT p.id, p.uuid, p.original_name, p.media_kind, p.mime_type, p.size, p.width, p.height, p.duration_ms,
		       p.storage_rel_path, p.source_rel_path, p.exif_json, p.is_favorite, p.is_super_favorite,
		       p.taken_at, p.uploaded_at, p.uploaded_by, p.deleted_at, p.deleted_by
		FROM photos p
		`+joinClause+`
		WHERE `+where+` AND p.id = ?
		LIMIT 1`, queryArgs...)
	target, err := scanPhoto(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("查询目标媒体失败: %w", err)
	}
	return target, nil
}

func (s *DB) listAlbumNaturalScope(where string, joinClause string, args []interface{}) ([]*storage.Photo, error) {
	queryArgs := append([]interface{}{}, args...)
	rows, err := s.db.Query(`
			SELECT p.id, p.uuid, p.original_name, p.media_kind, p.mime_type, p.size, p.width, p.height, p.duration_ms,
			       p.storage_rel_path, p.source_rel_path, p.exif_json, p.is_favorite, p.is_super_favorite,
			       p.taken_at, p.uploaded_at, p.uploaded_by, p.deleted_at, p.deleted_by
			FROM photos p
			`+joinClause+`
			WHERE `+where+`
			ORDER BY lower(p.original_name) ASC, p.id ASC`, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("查询相册图片失败: %w", err)
	}
	defer rows.Close()

	var photos []*storage.Photo
	for rows.Next() {
		p, err := scanPhoto(rows)
		if err != nil {
			if skipInvalidMediaRow(err) {
				continue
			}
			return nil, err
		}
		photos = append(photos, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortPhotosByNaturalName(photos)
	return photos, nil
}

func findAlbumNaturalCursorStart(photos []*storage.Photo, cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	c, err := decodeAlbumPhotoCursor(cursor, "name")
	if err != nil {
		return 0, err
	}
	start := 0
	for start < len(photos) {
		cmp := compareNaturalStrings(photos[start].OriginalName, c.Name)
		if cmp > 0 || (cmp == 0 && photos[start].ID > c.ID) {
			break
		}
		start++
	}
	return start, nil
}

func trimAlbumPagePhotos(photos []*storage.Photo, limit int, sort string) *storage.PhotoPage {
	page := &storage.PhotoPage{}
	if len(photos) > limit {
		page.HasMore = true
		photos = photos[:limit]
	}
	page.Photos = photos
	if len(photos) > 0 {
		page.NextCursor = albumLocateCursorForPhoto(photos[len(photos)-1], sort)
	}
	return page
}

func (s *DB) queryAlbumLocatePage(query string, args []interface{}, limit int, sort string, reverse bool) (*storage.PhotoPage, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询相册定位页面失败: %w", err)
	}
	defer rows.Close()

	page, err := collectAlbumPhotoPage(rows, limit, sort)
	if err != nil {
		return nil, err
	}
	if reverse {
		reverseAlbumPhotos(page.Photos)
	}
	return page, nil
}

func (s *DB) countAlbumBefore(where string, joinClause string, args []interface{}, target *storage.Photo, sort string) (int, error) {
	column, fallback := "taken_at", any(target.TakenAt)
	if normalizeAlbumPhotoSort(sort) == "size" {
		column, fallback = "size", target.Size
	}
	boundary, err := s.mediaSortBoundary(context.Background(), target.ID, column, fallback)
	if err != nil {
		return 0, err
	}
	queryArgs := append([]interface{}{}, args...)
	var condition string
	switch normalizeAlbumPhotoSort(sort) {
	case "timeline_asc":
		condition = " AND (p.taken_at < ? OR (p.taken_at = ? AND p.id < ?))"
		queryArgs = append(queryArgs, boundary, boundary, target.ID)
	case "size":
		condition = " AND (p.size > ? OR (p.size = ? AND p.id > ?))"
		queryArgs = append(queryArgs, boundary, boundary, target.ID)
	default:
		condition = " AND (p.taken_at > ? OR (p.taken_at = ? AND p.id > ?))"
		queryArgs = append(queryArgs, boundary, boundary, target.ID)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM photos p `+joinClause+` WHERE `+where+condition, queryArgs...).Scan(&count); err != nil {
		return 0, fmt.Errorf("统计相册目标前媒体失败: %w", err)
	}
	return count, nil
}

func (s *DB) locateAlbumPages(where string, joinClause string, args []interface{}, target *storage.Photo, limit int, sort string) (*storage.PhotoPage, *storage.PhotoPage, error) {
	column, fallback := "taken_at", any(target.TakenAt)
	if normalizeAlbumPhotoSort(sort) == "size" {
		column, fallback = "size", target.Size
	}
	boundary, err := s.mediaSortBoundary(context.Background(), target.ID, column, fallback)
	if err != nil {
		return nil, nil, err
	}
	baseArgs := append([]interface{}{}, args...)
	var beforeQuery string
	var afterQuery string
	var beforeArgs []interface{}
	var afterArgs []interface{}
	beforeArgs = append([]interface{}{}, baseArgs...)
	afterArgs = append([]interface{}{}, baseArgs...)
	switch normalizeAlbumPhotoSort(sort) {
	case "timeline_asc":
		beforeArgs = append(beforeArgs, boundary, boundary, target.ID, limit+1)
		beforeQuery = `
			SELECT p.id, p.uuid, p.original_name, p.media_kind, p.mime_type, p.size, p.width, p.height, p.duration_ms,
			       p.storage_rel_path, p.source_rel_path, p.exif_json, p.is_favorite, p.is_super_favorite,
			       p.taken_at, p.uploaded_at, p.uploaded_by, p.deleted_at, p.deleted_by
			FROM photos p
			` + joinClause + `
			WHERE ` + where + `
			  AND (p.taken_at < ? OR (p.taken_at = ? AND p.id < ?))
			ORDER BY p.taken_at DESC, p.id DESC
			LIMIT ?`
		afterArgs = append(afterArgs, boundary, boundary, target.ID, limit+1)
		afterQuery = `
			SELECT p.id, p.uuid, p.original_name, p.media_kind, p.mime_type, p.size, p.width, p.height, p.duration_ms,
			       p.storage_rel_path, p.source_rel_path, p.exif_json, p.is_favorite, p.is_super_favorite,
			       p.taken_at, p.uploaded_at, p.uploaded_by, p.deleted_at, p.deleted_by
			FROM photos p
			` + joinClause + `
			WHERE ` + where + `
			  AND (p.taken_at > ? OR (p.taken_at = ? AND p.id > ?))
			ORDER BY p.taken_at ASC, p.id ASC
			LIMIT ?`
	case "size":
		beforeArgs = append(beforeArgs, boundary, boundary, target.ID, limit+1)
		beforeQuery = `
			SELECT p.id, p.uuid, p.original_name, p.media_kind, p.mime_type, p.size, p.width, p.height, p.duration_ms,
			       p.storage_rel_path, p.source_rel_path, p.exif_json, p.is_favorite, p.is_super_favorite,
			       p.taken_at, p.uploaded_at, p.uploaded_by, p.deleted_at, p.deleted_by
			FROM photos p
			` + joinClause + `
			WHERE ` + where + `
			  AND (p.size > ? OR (p.size = ? AND p.id > ?))
			ORDER BY p.size ASC, p.id ASC
			LIMIT ?`
		afterArgs = append(afterArgs, boundary, boundary, target.ID, limit+1)
		afterQuery = `
			SELECT p.id, p.uuid, p.original_name, p.media_kind, p.mime_type, p.size, p.width, p.height, p.duration_ms,
			       p.storage_rel_path, p.source_rel_path, p.exif_json, p.is_favorite, p.is_super_favorite,
			       p.taken_at, p.uploaded_at, p.uploaded_by, p.deleted_at, p.deleted_by
			FROM photos p
			` + joinClause + `
			WHERE ` + where + `
			  AND (p.size < ? OR (p.size = ? AND p.id < ?))
			ORDER BY p.size DESC, p.id DESC
			LIMIT ?`
	default:
		beforeArgs = append(beforeArgs, boundary, boundary, target.ID, limit+1)
		beforeQuery = `
			SELECT p.id, p.uuid, p.original_name, p.media_kind, p.mime_type, p.size, p.width, p.height, p.duration_ms,
			       p.storage_rel_path, p.source_rel_path, p.exif_json, p.is_favorite, p.is_super_favorite,
			       p.taken_at, p.uploaded_at, p.uploaded_by, p.deleted_at, p.deleted_by
			FROM photos p
			` + joinClause + `
			WHERE ` + where + `
			  AND (p.taken_at > ? OR (p.taken_at = ? AND p.id > ?))
			ORDER BY p.taken_at ASC, p.id ASC
			LIMIT ?`
		afterArgs = append(afterArgs, boundary, boundary, target.ID, limit+1)
		afterQuery = `
			SELECT p.id, p.uuid, p.original_name, p.media_kind, p.mime_type, p.size, p.width, p.height, p.duration_ms,
			       p.storage_rel_path, p.source_rel_path, p.exif_json, p.is_favorite, p.is_super_favorite,
			       p.taken_at, p.uploaded_at, p.uploaded_by, p.deleted_at, p.deleted_by
			FROM photos p
			` + joinClause + `
			WHERE ` + where + `
			  AND (p.taken_at < ? OR (p.taken_at = ? AND p.id < ?))
			ORDER BY p.taken_at DESC, p.id DESC
			LIMIT ?`
	}

	beforePage, err := s.queryAlbumLocatePage(beforeQuery, beforeArgs, limit, sort, true)
	if err != nil {
		return nil, nil, err
	}
	afterPage, err := s.queryAlbumLocatePage(afterQuery, afterArgs, limit, sort, false)
	if err != nil {
		return nil, nil, err
	}
	return beforePage, afterPage, nil
}

func encodeAlbumPhotoCursor(c albumPhotoCursor) string {
	b, _ := json.Marshal(c)
	return base64.URLEncoding.EncodeToString(b)
}

func decodeAlbumPhotoCursor(value string, sort string) (*albumPhotoCursor, error) {
	b, err := base64.URLEncoding.DecodeString(value)
	if err != nil {
		return nil, fmt.Errorf("无效的相册游标: %w", err)
	}
	var c albumPhotoCursor
	if err := json.Unmarshal(b, &c); err == nil && c.ID > 0 {
		if c.Sort == "" {
			c.Sort = normalizeAlbumPhotoSort(sort)
		}
		return &c, nil
	}
	legacy, err := decodeCursor(value)
	if err != nil {
		return nil, fmt.Errorf("无效的相册游标: %w", err)
	}
	return &albumPhotoCursor{Sort: normalizeAlbumPhotoSort(sort), Time: legacy.TakenAt, ID: legacy.ID}, nil
}

// CreateAlbum 创建相册
func (s *DB) CreateAlbum(album *storage.Album) error {
	rulesJSON, err := json.Marshal(album.SmartRules)
	if err != nil {
		return fmt.Errorf("编码智能相册规则失败: %w", err)
	}
	result, err := s.db.Exec(`
		INSERT INTO albums (name, description, cover_photo_id, source_kind, source_rel_path, smart_match_mode, smart_rules_json, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		album.Name, album.Description, album.CoverPhotoID,
		album.SourceKind, album.SourceRelPath, album.SmartMatchMode, string(rulesJSON),
		album.CreatedBy, album.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("创建相册失败: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	album.ID = id
	return nil
}

// GetAlbumByID 按 ID 查询相册，附带图片数量（不含已软删除的图片）
func (s *DB) GetAlbumByID(id int64, userID int64) (*storage.Album, error) {
	row := s.db.QueryRow(`
		SELECT a.id, a.name, a.description, a.cover_photo_id, a.source_kind, a.source_rel_path, a.smart_match_mode, a.smart_rules_json, a.created_by, a.created_at,
		       COUNT(p.id) as photo_count,
		       COALESCE(
		         (SELECT ph.uuid FROM photos ph
		          WHERE ph.id = a.cover_photo_id AND ph.deleted_at IS NULL LIMIT 1),
		         (SELECT ph.uuid FROM photos ph
		          INNER JOIN album_photos ap2 ON ap2.photo_id = ph.id
		          WHERE ap2.album_id = a.id AND ph.deleted_at IS NULL
		          ORDER BY ph.taken_at DESC LIMIT 1)
		       ) as cover_uuid
		FROM albums a
		LEFT JOIN album_photos ap ON ap.album_id = a.id
		LEFT JOIN photos p ON p.id = ap.photo_id AND p.deleted_at IS NULL
		WHERE a.id = ? AND a.created_by = ? AND a.deleted_at IS NULL
		GROUP BY a.id`, id, userID)

	album, err := scanAlbum(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err == nil && album != nil && (album.SourceKind == "folder" || (album.SourceKind == "" && album.Description == legacyFolderAlbumDescription)) {
		album.PhotoCount, err = s.countFolderAlbumPhotos(album)
	}
	if err == nil && album != nil && album.SourceKind == "smart" {
		err = s.refreshSmartAlbumStats(album)
	}
	return album, err
}

func (s *DB) countFolderAlbumPhotos(album *storage.Album) (int, error) {
	path := normalizeAlbumSourcePath(album.SourceRelPath)
	if path == "" && strings.TrimSpace(album.Name) != "根目录" {
		path = normalizeAlbumSourcePath(album.Name)
	}
	where := "instr(source_rel_path, '/') = 0"
	args := []interface{}{album.CreatedBy}
	if path != "" {
		where = `(p.source_rel_path >= ? AND p.source_rel_path < ?
			AND instr(substr(p.source_rel_path, ?), '/') = 0)
			OR (p.source_rel_path = '' AND EXISTS (
				SELECT 1 FROM album_photos ap WHERE ap.album_id = ? AND ap.photo_id = p.id
			))`
		args = []interface{}{album.CreatedBy, path + "/", path + "0", utf8.RuneCountInString(path) + 2, album.ID}
	}
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM photos p WHERE p.uploaded_by = ? AND p.deleted_at IS NULL AND (`+where+`)`, args...).Scan(&count)
	return count, err
}

// ListAlbums 查询用户所有相册（photo_count 不含已软删除的图片，附带封面 UUID）
func (s *DB) ListAlbums(userID int64) ([]*storage.Album, error) {
	rows, err := s.db.Query(`
		WITH ranked_user_albums AS (
			SELECT id, name, description, cover_photo_id, source_kind, source_rel_path, smart_match_mode, smart_rules_json, created_by, created_at,
			       ROW_NUMBER() OVER (
				       PARTITION BY CASE
					       WHEN source_kind = 'folder' AND trim(name) = '根目录' AND COALESCE(source_rel_path, '') = '' THEN 'root'
					       ELSE printf('album:%lld', id)
				       END
				       ORDER BY id
			       ) AS duplicate_rank
			FROM albums
			WHERE created_by = ? AND deleted_at IS NULL
		),
		user_albums AS (
			SELECT id, name, description, cover_photo_id, source_kind, source_rel_path, smart_match_mode, smart_rules_json, created_by, created_at
			FROM ranked_user_albums
			WHERE duplicate_rank = 1
		),
		photo_count_parts AS (
			SELECT ap.album_id, COUNT(p.id) AS photo_count
			FROM album_photos ap
			INNER JOIN user_albums ua ON ua.id = ap.album_id
			INNER JOIN photos p ON p.id = ap.photo_id AND p.deleted_at IS NULL
			WHERE ua.source_kind <> 'folder'
			GROUP BY ap.album_id
			UNION ALL
			SELECT ua.id AS album_id,
			       (SELECT COUNT(*) FROM photos p
			        WHERE p.uploaded_by = ua.created_by AND p.deleted_at IS NULL
			          AND p.source_rel_path >= (CASE WHEN ua.source_rel_path <> '' THEN ua.source_rel_path ELSE trim(ua.name) END) || '/'
			          AND p.source_rel_path < (CASE WHEN ua.source_rel_path <> '' THEN ua.source_rel_path ELSE trim(ua.name) END) || '0'
			          AND instr(substr(p.source_rel_path, length(CASE WHEN ua.source_rel_path <> '' THEN ua.source_rel_path ELSE trim(ua.name) END) + 2), '/') = 0) AS photo_count
			FROM user_albums ua
			WHERE ua.source_kind = 'folder'
			  AND NOT (trim(ua.name) = '根目录' AND ua.source_rel_path = '')
			UNION ALL
			SELECT ua.id AS album_id, COUNT(p.id) AS photo_count
			FROM user_albums ua
			INNER JOIN photos p ON p.uploaded_by = ua.created_by
			WHERE ua.source_kind = 'folder'
			  AND trim(ua.name) = '根目录'
			  AND ua.source_rel_path = ''
			  AND p.deleted_at IS NULL
			  AND instr(p.source_rel_path, '/') = 0
			GROUP BY ua.id
		),
		photo_counts AS (
			SELECT album_id, SUM(photo_count) AS photo_count
			FROM photo_count_parts
			GROUP BY album_id
		)
		SELECT ua.id, ua.name, ua.description, ua.cover_photo_id, ua.source_kind, ua.source_rel_path, ua.smart_match_mode, ua.smart_rules_json, ua.created_by, ua.created_at,
		       COALESCE(pc.photo_count, 0) AS photo_count,
		       COALESCE(cover.uuid, (
		           SELECT ph.uuid
		           FROM album_photos ap
		           INNER JOIN photos ph ON ph.id = ap.photo_id AND ph.deleted_at IS NULL
		           WHERE ap.album_id = ua.id
		           ORDER BY ph.taken_at DESC, ph.id DESC
		           LIMIT 1
		       )) AS cover_uuid
		FROM user_albums ua
		LEFT JOIN photo_counts pc ON pc.album_id = ua.id
		LEFT JOIN photos cover ON cover.id = ua.cover_photo_id AND cover.deleted_at IS NULL
		ORDER BY ua.created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("查询相册失败: %w", err)
	}
	defer rows.Close()

	var albums []*storage.Album
	for rows.Next() {
		a, err := scanAlbum(rows)
		if err != nil {
			return nil, err
		}
		albums = append(albums, a)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, rowsErr
	}
	for _, album := range albums {
		if err := s.refreshSmartAlbumStats(album); err != nil {
			return nil, err
		}
	}
	return albums, nil
}

// ListAlbumsForPhoto 查询包含指定图片/视频的相册。
func (s *DB) ListAlbumsForPhoto(photoID int64, userID int64) ([]*storage.Album, error) {
	rows, err := s.db.Query(`
		WITH target_photo AS (
			SELECT id, source_rel_path
			FROM photos
			WHERE id = ? AND uploaded_by = ? AND deleted_at IS NULL
		)
		SELECT a.id, a.name, a.description, a.cover_photo_id, a.source_kind, a.source_rel_path, a.smart_match_mode, a.smart_rules_json, a.created_by, a.created_at,
		       COUNT(p.id) as photo_count,
		       COALESCE(
		         (SELECT ph.uuid FROM photos ph
		          WHERE ph.id = a.cover_photo_id AND ph.deleted_at IS NULL LIMIT 1),
		         (SELECT ph.uuid FROM photos ph
		          INNER JOIN album_photos ap2 ON ap2.photo_id = ph.id
		          WHERE ap2.album_id = a.id AND ph.deleted_at IS NULL
		          ORDER BY ph.taken_at DESC LIMIT 1)
		       ) as cover_uuid
		FROM target_photo
		INNER JOIN albums a ON a.created_by = ? AND a.deleted_at IS NULL
			AND (a.source_kind <> 'folder' OR trim(a.name) <> '根目录' OR COALESCE(a.source_rel_path, '') <> ''
				OR a.id = (SELECT MIN(root.id) FROM albums root
					WHERE root.created_by = a.created_by AND root.deleted_at IS NULL
					AND root.source_kind = 'folder' AND trim(root.name) = '根目录'
					AND COALESCE(root.source_rel_path, '') = ''))
		LEFT JOIN album_photos target_ap ON target_ap.album_id = a.id AND target_ap.photo_id = target_photo.id
		LEFT JOIN album_photos ap ON ap.album_id = a.id
		LEFT JOIN photos p ON p.id = ap.photo_id AND p.deleted_at IS NULL
		WHERE (
			a.source_kind = 'smart'
			OR (
				(
					target_ap.photo_id IS NOT NULL
					AND (
						NOT (a.source_kind = 'folder' OR (a.source_kind = '' AND a.description = '自动从文件夹导入'))
						OR target_photo.source_rel_path = ''
						OR (
							(CASE WHEN a.source_rel_path <> '' THEN a.source_rel_path ELSE trim(a.name) END) <> ''
							AND substr(target_photo.source_rel_path, 1, length(CASE WHEN a.source_rel_path <> '' THEN a.source_rel_path ELSE trim(a.name) END) + 1) = (CASE WHEN a.source_rel_path <> '' THEN a.source_rel_path ELSE trim(a.name) END) || '/'
							AND instr(substr(target_photo.source_rel_path, length(CASE WHEN a.source_rel_path <> '' THEN a.source_rel_path ELSE trim(a.name) END) + 2), '/') = 0
						)
					)
				)
				OR (
					(a.source_kind = 'folder' OR (a.source_kind = '' AND a.description = '自动从文件夹导入'))
					AND (CASE WHEN a.source_rel_path <> '' THEN a.source_rel_path ELSE trim(a.name) END) <> ''
					AND substr(target_photo.source_rel_path, 1, length(CASE WHEN a.source_rel_path <> '' THEN a.source_rel_path ELSE trim(a.name) END) + 1) = (CASE WHEN a.source_rel_path <> '' THEN a.source_rel_path ELSE trim(a.name) END) || '/'
					AND instr(substr(target_photo.source_rel_path, length(CASE WHEN a.source_rel_path <> '' THEN a.source_rel_path ELSE trim(a.name) END) + 2), '/') = 0
				)
				OR (
					(a.source_kind = 'folder' OR (a.source_kind = '' AND a.description = '自动从文件夹导入'))
					AND trim(a.name) = '根目录'
					AND COALESCE(a.source_rel_path, '') = ''
					AND instr(target_photo.source_rel_path, '/') = 0
				)
			)
		)
		GROUP BY a.id
		ORDER BY a.created_at DESC`, photoID, userID, userID)
	if err != nil {
		return nil, fmt.Errorf("查询媒体所在相册失败: %w", err)
	}
	var albums []*storage.Album
	for rows.Next() {
		a, err := scanAlbum(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		albums = append(albums, a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	matching := albums[:0]
	for _, album := range albums {
		if album.SourceKind == "folder" || (album.SourceKind == "" && album.Description == legacyFolderAlbumDescription) {
			album.PhotoCount, err = s.countFolderAlbumPhotos(album)
			if err != nil {
				return nil, err
			}
		}
		if album.SourceKind == "smart" {
			belongs, err := s.IsMediaInAlbum(album.ID, photoID, userID)
			if err != nil {
				return nil, err
			}
			if !belongs {
				continue
			}
			if err := s.refreshSmartAlbumStats(album); err != nil {
				return nil, err
			}
		}
		matching = append(matching, album)
	}
	return matching, nil
}

// UpdateAlbum 更新相册信息
func (s *DB) UpdateAlbum(album *storage.Album) error {
	rulesJSON, err := json.Marshal(album.SmartRules)
	if err != nil {
		return fmt.Errorf("编码智能相册规则失败: %w", err)
	}
	result, err := s.db.Exec(`
		UPDATE albums SET name = ?, description = ?, cover_photo_id = ?, smart_match_mode = ?, smart_rules_json = ?
		WHERE id = ? AND created_by = ? AND deleted_at IS NULL`,
		album.Name, album.Description, album.CoverPhotoID, album.SmartMatchMode, string(rulesJSON),
		album.ID, album.CreatedBy,
	)
	if err != nil {
		return fmt.Errorf("更新相册失败: %w", err)
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return fmt.Errorf("相册不存在")
	}
	return nil
}

// RefreshFolderAlbumCovers 刷新文件夹相册封面，避免每次查询相册列表时递归计算。
func (s *DB) RefreshFolderAlbumCovers(userID int64) error {
	return refreshFolderAlbumCovers(s.db, userID, nil)
}

const folderAlbumPathSQL = "(CASE WHEN a.source_rel_path <> '' THEN a.source_rel_path WHEN trim(a.name) = '根目录' THEN '' ELSE trim(a.name) END)"

func refreshFolderAlbumCovers(db interface {
	Exec(string, ...any) (sql.Result, error)
}, userID int64, affectedPaths map[string]bool) error {
	query := `
		UPDATE albums AS a
		SET cover_photo_id = COALESCE(
			(SELECT ph.id FROM photos ph
			 INNER JOIN album_photos ap ON ap.photo_id = ph.id
			 WHERE ap.album_id = a.id AND ph.deleted_at IS NULL
			 ORDER BY ph.taken_at DESC, ph.id DESC LIMIT 1),
			(SELECT ph.id FROM photos ph
			 WHERE ph.uploaded_by = a.created_by AND ph.deleted_at IS NULL
			   AND ((` + folderAlbumPathSQL + ` = '' AND instr(ph.source_rel_path, '/') = 0)
			     OR (` + folderAlbumPathSQL + ` <> ''
			         AND ph.source_rel_path >= ` + folderAlbumPathSQL + ` || '/'
			         AND ph.source_rel_path < ` + folderAlbumPathSQL + ` || '0'))
			 ORDER BY ph.taken_at DESC, ph.id DESC LIMIT 1)
		)
		WHERE a.created_by = ? AND a.deleted_at IS NULL
		  AND (a.source_kind = 'folder' OR (a.source_kind = '' AND a.description = '自动从文件夹导入'))`
	args := []any{userID}
	if affectedPaths != nil {
		paths, err := json.Marshal(affectedPaths)
		if err != nil {
			return err
		}
		query += " AND " + folderAlbumPathSQL + " IN (SELECT key FROM json_each(?))"
		args = append(args, string(paths))
	}
	_, err := db.Exec(query, args...)
	if err != nil {
		return fmt.Errorf("刷新文件夹相册封面失败: %w", err)
	}
	return nil
}

// MovePhotosToFolder keeps user album links and replaces only the folder links.
func (s *DB) MovePhotosToFolder(userID, albumID int64, photos []storage.Photo, affectedPaths map[string]bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if albumID == 0 {
		err = tx.QueryRow(`
			SELECT id FROM albums a WHERE created_by = ? AND deleted_at IS NULL
			  AND (source_kind = 'folder' OR (source_kind = '' AND description = '自动从文件夹导入'))
			  AND trim(name) = '根目录' AND source_rel_path = '' ORDER BY id LIMIT 1
		`, userID).Scan(&albumID)
		if err == sql.ErrNoRows {
			result, insertErr := tx.Exec(`
				INSERT INTO albums (name, description, source_kind, created_by, created_at)
				VALUES ('根目录', ?, 'folder', ?, ?)
			`, legacyFolderAlbumDescription, userID, time.Now())
			if insertErr != nil {
				return insertErr
			}
			albumID, err = result.LastInsertId()
		}
	} else {
		err = tx.QueryRow(`
			SELECT id FROM albums WHERE id = ? AND created_by = ? AND deleted_at IS NULL
			  AND (source_kind = 'folder' OR (source_kind = '' AND description = '自动从文件夹导入'))
		`, albumID, userID).Scan(&albumID)
	}
	if err != nil {
		return err
	}
	addedAt := time.Now()
	for _, photo := range photos {
		var occupied bool
		err := tx.QueryRow(`
			SELECT EXISTS(SELECT 1 FROM photos WHERE uploaded_by = ? AND source_rel_path = ? AND id <> ?)
		`, userID, photo.SourceRelPath, photo.ID).Scan(&occupied)
		if err != nil {
			return err
		}
		if occupied {
			return storage.ErrMediaPathConflict
		}
		if err := updatePhotoMediaPath(tx, photo.ID, userID, photo.SourceRelPath, photo.StorageRelPath, photo.OriginalName, photo.Size, photo.SourceModUnix); err != nil {
			return err
		}
		if _, err := tx.Exec(`
			DELETE FROM album_photos WHERE photo_id = ? AND album_id IN (
				SELECT id FROM albums WHERE created_by = ? AND deleted_at IS NULL
				  AND (source_kind = 'folder' OR (source_kind = '' AND description = '自动从文件夹导入'))
			)`, photo.ID, userID); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO album_photos (album_id, photo_id, added_at) VALUES (?, ?, ?)", albumID, photo.ID, addedAt); err != nil {
			return err
		}
	}
	if err := refreshFolderAlbumCovers(tx, userID, affectedPaths); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteAlbum 删除相册（级联删除 album_photos 关联，不删除图片本身）
func (s *DB) DeleteAlbum(id int64, userID int64) error {
	result, err := s.db.Exec(`DELETE FROM albums WHERE id = ? AND created_by = ? AND deleted_at IS NULL`, id, userID)
	if err != nil {
		return fmt.Errorf("删除相册失败: %w", err)
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return fmt.Errorf("相册不存在")
	}
	return nil
}

// SoftDeleteFolderAlbumTree 将文件夹相册、子文件夹相册以及目录树中的有效媒体
// 放入同一个回收站批次。真实媒体文件不会在这里移动，永久删除时由 PhotoService 处理。
func (s *DB) SoftDeleteFolderAlbumTree(id int64, userID int64, deletedBy int64, groupID string) (*storage.FolderAlbumTrashEntry, error) {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return nil, fmt.Errorf("文件夹相册回收站批次无效")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("开始删除文件夹相册事务失败: %w", err)
	}
	defer tx.Rollback()

	var (
		name          string
		sourceKind    string
		description   string
		sourceRelPath string
		createdAt     time.Time
	)
	err = tx.QueryRow(`
		SELECT name, source_kind, description, source_rel_path, created_at
		FROM albums
		WHERE id = ? AND created_by = ? AND deleted_at IS NULL`, id, userID).
		Scan(&name, &sourceKind, &description, &sourceRelPath, &createdAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("相册不存在")
	}
	if err != nil {
		return nil, fmt.Errorf("查询待删除相册失败: %w", err)
	}
	if sourceKind != "folder" && description != legacyFolderAlbumDescription {
		return nil, fmt.Errorf("个人相册不会删除内部媒体")
	}
	sourceRelPath = normalizeAlbumSourcePath(sourceRelPath)
	if sourceRelPath == "" && strings.TrimSpace(name) == "根目录" {
		return nil, fmt.Errorf("资源库根目录不能删除")
	}
	if sourceRelPath == "" {
		sourceRelPath = normalizeAlbumSourcePath(name)
	}
	if sourceRelPath == "" {
		return nil, fmt.Errorf("文件夹相册路径为空")
	}

	deletedAt := time.Now()
	pathPrefix := sourceRelPath + "/"
	// Use instr instead of LIKE so folder names containing '%' or '_' are
	// treated literally and cannot cause an unrelated directory to be deleted.
	albumPredicate := `(source_rel_path = ? OR instr(source_rel_path, ?) = 1)`
	if _, err := tx.Exec(`
		UPDATE albums
		SET deleted_at = ?, deleted_by = ?, deleted_group_id = ?
		WHERE created_by = ?
		  AND deleted_at IS NULL
		  AND (source_kind = 'folder' OR (source_kind = '' AND description = ?))
		  AND `+albumPredicate,
		deletedAt, deletedBy, groupID, userID, legacyFolderAlbumDescription,
		sourceRelPath, pathPrefix); err != nil {
		return nil, fmt.Errorf("删除文件夹相册树失败: %w", err)
	}

	if _, err := tx.Exec(`
		UPDATE photos
		SET deleted_at = ?, deleted_by = ?, deleted_group_id = ?
		WHERE uploaded_by = ?
		  AND deleted_at IS NULL
		  AND (source_rel_path = ? OR instr(source_rel_path, ?) = 1)`,
		deletedAt, deletedBy, groupID, userID, sourceRelPath, pathPrefix); err != nil {
		return nil, fmt.Errorf("删除文件夹媒体失败: %w", err)
	}

	var photoCount, folderCount int
	if err := tx.QueryRow(`
		SELECT COUNT(*) FROM photos
		WHERE uploaded_by = ? AND deleted_group_id = ? AND deleted_at IS NOT NULL`, userID, groupID).Scan(&photoCount); err != nil {
		return nil, fmt.Errorf("统计文件夹媒体失败: %w", err)
	}
	if err := tx.QueryRow(`
		SELECT COUNT(*) FROM albums
		WHERE created_by = ? AND deleted_group_id = ? AND deleted_at IS NOT NULL`, userID, groupID).Scan(&folderCount); err != nil {
		return nil, fmt.Errorf("统计文件夹相册失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交文件夹相册删除失败: %w", err)
	}

	return &storage.FolderAlbumTrashEntry{
		GroupID:       groupID,
		AlbumID:       id,
		Name:          name,
		SourceRelPath: sourceRelPath,
		DeletedAt:     deletedAt,
		PhotoCount:    photoCount,
		FolderCount:   folderCount,
	}, nil
}

// ListTrashedFolderAlbumPaths 返回扫描时需要跳过的已删除文件夹路径。
func (s *DB) ListTrashedFolderAlbumPaths(userID int64) (map[string]bool, error) {
	rows, err := s.db.Query(`
		SELECT source_rel_path, name, description
		FROM albums
		WHERE created_by = ? AND deleted_at IS NOT NULL
		  AND (source_kind = 'folder' OR (source_kind = '' AND description = ?))`, userID, legacyFolderAlbumDescription)
	if err != nil {
		return nil, fmt.Errorf("查询已删除文件夹路径失败: %w", err)
	}
	defer rows.Close()

	paths := make(map[string]bool)
	for rows.Next() {
		var sourceRelPath, name, description string
		if err := rows.Scan(&sourceRelPath, &name, &description); err != nil {
			return nil, err
		}
		path := normalizeAlbumSourcePath(sourceRelPath)
		if path == "" && description == legacyFolderAlbumDescription && strings.TrimSpace(name) != "根目录" {
			path = normalizeAlbumSourcePath(name)
		}
		if path != "" {
			paths[path] = true
		}
	}
	return paths, rows.Err()
}

// ListTrashedFolderAlbums 将同一批次的父文件夹和子文件夹聚合为一条回收站记录。
func (s *DB) ListTrashedFolderAlbums(userID int64) ([]*storage.FolderAlbumTrashEntry, error) {
	rows, err := s.db.Query(`
		SELECT a.deleted_group_id, a.id, a.name, a.source_rel_path, a.description, a.deleted_at,
		       (SELECT p.uuid
		        FROM photos p
		        WHERE p.uploaded_by = a.created_by
		          AND p.deleted_group_id = a.deleted_group_id
		          AND p.deleted_at IS NOT NULL
		        ORDER BY p.taken_at DESC, p.id DESC
		        LIMIT 1) AS cover_uuid,
		       (SELECT COUNT(*) FROM photos p
		        WHERE p.uploaded_by = a.created_by
		          AND p.deleted_group_id = a.deleted_group_id
		          AND p.deleted_at IS NOT NULL) AS photo_count,
		       (SELECT COUNT(*) FROM albums child
		        WHERE child.created_by = a.created_by
		          AND child.deleted_group_id = a.deleted_group_id
		          AND child.deleted_at IS NOT NULL) AS folder_count
		FROM albums a
		WHERE a.created_by = ? AND a.deleted_at IS NOT NULL
		  AND a.deleted_group_id <> ''
		  AND (a.source_kind = 'folder' OR (a.source_kind = '' AND a.description = ?))
		ORDER BY a.deleted_at DESC,
		         CASE WHEN a.source_rel_path = '' THEN 0 ELSE length(a.source_rel_path) END ASC,
		         a.id ASC`, userID, legacyFolderAlbumDescription)
	if err != nil {
		return nil, fmt.Errorf("查询文件夹回收站失败: %w", err)
	}
	defer rows.Close()

	entries := make([]*storage.FolderAlbumTrashEntry, 0)
	seen := make(map[string]bool)
	for rows.Next() {
		var (
			groupID       string
			albumID       int64
			name          string
			sourceRelPath string
			description   string
			coverUUID     sql.NullString
			deletedAt     sql.NullTime
			photoCount    int
			folderCount   int
		)
		if err := rows.Scan(&groupID, &albumID, &name, &sourceRelPath, &description, &deletedAt, &coverUUID, &photoCount, &folderCount); err != nil {
			return nil, err
		}
		if !deletedAt.Valid || groupID == "" || seen[groupID] {
			continue
		}
		seen[groupID] = true
		path := normalizeAlbumSourcePath(sourceRelPath)
		if path == "" && description == legacyFolderAlbumDescription && strings.TrimSpace(name) != "根目录" {
			path = normalizeAlbumSourcePath(name)
		}
		entries = append(entries, &storage.FolderAlbumTrashEntry{
			GroupID:       groupID,
			AlbumID:       albumID,
			Name:          name,
			SourceRelPath: path,
			CoverUUID:     coverUUID.String,
			DeletedAt:     deletedAt.Time,
			PhotoCount:    photoCount,
			FolderCount:   folderCount,
		})
	}
	return entries, rows.Err()
}

// RestoreFolderAlbumTrash 恢复一个文件夹删除批次，包括相册树和媒体记录。
func (s *DB) RestoreFolderAlbumTrash(groupID string, userID int64) error {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return fmt.Errorf("文件夹回收站批次无效")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`
		UPDATE photos SET deleted_at = NULL, deleted_by = NULL, deleted_group_id = ''
		WHERE uploaded_by = ? AND deleted_group_id = ? AND deleted_at IS NOT NULL`, userID, groupID); err != nil {
		return fmt.Errorf("恢复文件夹媒体失败: %w", err)
	}
	result, err := tx.Exec(`
		UPDATE albums SET deleted_at = NULL, deleted_by = NULL, deleted_group_id = ''
		WHERE created_by = ? AND deleted_group_id = ? AND deleted_at IS NOT NULL`, userID, groupID)
	if err != nil {
		return fmt.Errorf("恢复文件夹相册失败: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return fmt.Errorf("文件夹相册不在回收站中")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交文件夹相册恢复失败: %w", err)
	}
	return nil
}

// HardDeleteFolderAlbumTrash 永久删除一个文件夹回收站批次，返回需要清理磁盘的媒体记录。
func (s *DB) HardDeleteFolderAlbumTrash(groupID string, userID int64) ([]*storage.Photo, error) {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return nil, fmt.Errorf("文件夹回收站批次无效")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`
		SELECT id, uuid, original_name, media_kind, mime_type, size, width, height, duration_ms,
		       storage_rel_path, source_rel_path, exif_json, is_favorite, is_super_favorite,
		       taken_at, uploaded_at, uploaded_by, deleted_at, deleted_by
		FROM photos
		WHERE uploaded_by = ? AND deleted_group_id = ? AND deleted_at IS NOT NULL`, userID, groupID)
	if err != nil {
		return nil, err
	}
	photos := make([]*storage.Photo, 0)
	for rows.Next() {
		photo, scanErr := scanPhoto(rows)
		if scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		photos = append(photos, photo)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`
		DELETE FROM photos
		WHERE uploaded_by = ? AND deleted_group_id = ? AND deleted_at IS NOT NULL`, userID, groupID); err != nil {
		return nil, fmt.Errorf("永久删除文件夹媒体失败: %w", err)
	}
	if _, err := tx.Exec(`
		DELETE FROM albums
		WHERE created_by = ? AND deleted_group_id = ? AND deleted_at IS NOT NULL`, userID, groupID); err != nil {
		return nil, fmt.Errorf("永久删除文件夹相册失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交文件夹永久删除失败: %w", err)
	}
	return photos, nil
}

// HardDeleteTrashedFolderAlbums 删除所有已在回收站中的文件夹相册记录。
// 媒体记录由 HardDeleteTrashedPhotos 负责清理。
func (s *DB) HardDeleteTrashedFolderAlbums(userID int64) error {
	_, err := s.db.Exec(`
		DELETE FROM albums
		WHERE created_by = ? AND deleted_at IS NOT NULL AND deleted_group_id <> ''`, userID)
	if err != nil {
		return fmt.Errorf("清空文件夹相册回收站失败: %w", err)
	}
	return nil
}

// AddPhotoToAlbum 将图片添加到相册
func (s *DB) AddPhotoToAlbum(albumID int64, photoID int64, userID int64) error {
	var sourceKind string
	if err := s.db.QueryRow(`SELECT source_kind FROM albums WHERE id = ? AND created_by = ? AND deleted_at IS NULL`,
		albumID, userID).Scan(&sourceKind); err != nil {
		return fmt.Errorf("相册不存在")
	}
	if sourceKind == "smart" {
		return fmt.Errorf("智能相册由匹配规则动态生成，不能手动添加媒体")
	}
	_, err := s.db.Exec(`
		INSERT OR IGNORE INTO album_photos (album_id, photo_id, added_at) VALUES (?, ?, ?)`,
		albumID, photoID, time.Now())
	if err != nil {
		return fmt.Errorf("添加图片到相册失败: %w", err)
	}
	return nil
}

func (s *DB) AddPhotosToAlbum(albumID int64, photoIDs []int64, userID int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("开始批量添加相册媒体失败: %w", err)
	}
	defer tx.Rollback()
	var sourceKind string
	if err := tx.QueryRow(`SELECT source_kind FROM albums WHERE id = ? AND created_by = ? AND deleted_at IS NULL`, albumID, userID).Scan(&sourceKind); err != nil {
		return fmt.Errorf("相册不存在")
	}
	if sourceKind == "smart" {
		return fmt.Errorf("智能相册由匹配规则动态生成，不能手动添加媒体")
	}
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO album_photos (album_id, photo_id, added_at) VALUES (?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("准备批量添加相册媒体失败: %w", err)
	}
	defer stmt.Close()
	addedAt := time.Now()
	for _, photoID := range photoIDs {
		if photoID <= 0 {
			continue
		}
		if _, err := stmt.Exec(albumID, photoID, addedAt); err != nil {
			return fmt.Errorf("批量添加媒体到相册失败: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交批量添加相册媒体失败: %w", err)
	}
	return nil
}

// RemovePhotoFromAlbum 从相册移除图片
func (s *DB) RemovePhotoFromAlbum(albumID int64, photoID int64, userID int64) error {
	var sourceKind string
	if err := s.db.QueryRow(`SELECT source_kind FROM albums WHERE id = ? AND created_by = ? AND deleted_at IS NULL`,
		albumID, userID).Scan(&sourceKind); err != nil {
		return fmt.Errorf("相册不存在")
	}
	if sourceKind == "smart" {
		return fmt.Errorf("智能相册由匹配规则动态生成，不能手动移除媒体")
	}
	_, err := s.db.Exec(`DELETE FROM album_photos WHERE album_id = ? AND photo_id = ?`,
		albumID, photoID)
	return err
}

// ListAlbumPhotos 查询相册内图片（游标分页，支持相册详情页排序）。
func (s *DB) ListAlbumPhotos(params storage.ListAlbumPhotosParams) (*storage.PhotoPage, error) {
	limit := params.Limit
	if limit <= 0 {
		limit = 30
	}
	sort := normalizeAlbumPhotoSort(params.Sort)
	where, joinClause, args, err := s.buildAlbumPhotoScope(params.AlbumID, params.UserID, params.MediaKind)
	if err != nil {
		return nil, err
	}
	if where == "" {
		return &storage.PhotoPage{}, nil
	}
	if sort == "name" {
		return s.listAlbumPhotosByNaturalName(where, joinClause, args, params.Cursor, limit)
	}

	orderBy := "p.taken_at DESC, p.id DESC"
	if params.Cursor != "" {
		c, err := decodeAlbumPhotoCursor(params.Cursor, sort)
		if err != nil {
			return nil, err
		}
		column, fallback := "taken_at", any(c.Time)
		if sort == "size" {
			column, fallback = "size", c.Size
		}
		boundary, err := s.mediaSortBoundary(context.Background(), c.ID, column, fallback)
		if err != nil {
			return nil, err
		}
		switch sort {
		case "timeline_asc":
			where += " AND (p.taken_at > ? OR (p.taken_at = ? AND p.id > ?))"
			args = append(args, boundary, boundary, c.ID)
		case "size":
			where += " AND (p.size < ? OR (p.size = ? AND p.id < ?))"
			args = append(args, boundary, boundary, c.ID)
		default:
			where += " AND (p.taken_at < ? OR (p.taken_at = ? AND p.id < ?))"
			args = append(args, boundary, boundary, c.ID)
		}
	}
	switch sort {
	case "timeline_asc":
		orderBy = "p.taken_at ASC, p.id ASC"
	case "size":
		orderBy = "p.size DESC, p.id DESC"
	}

	queryArgs := append([]interface{}{}, args...)
	queryArgs = append(queryArgs, limit+1)
	rows, err := s.db.Query(`
			SELECT p.id, p.uuid, p.original_name, p.media_kind, p.mime_type, p.size, p.width, p.height, p.duration_ms,
			       p.storage_rel_path, p.source_rel_path, p.exif_json, p.is_favorite, p.is_super_favorite,
			       p.taken_at, p.uploaded_at, p.uploaded_by, p.deleted_at, p.deleted_by
			FROM photos p
			`+joinClause+`
			WHERE `+where+`
			ORDER BY `+orderBy+`
			LIMIT ?`, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("查询相册图片失败: %w", err)
	}
	defer rows.Close()

	page, err := collectAlbumPhotoPage(rows, limit, sort)
	if err != nil {
		return nil, err
	}
	if err := s.attachSharedPlaybackMetadata(page.Photos); err != nil {
		return nil, err
	}
	return page, nil
}

func (s *DB) LocateAlbumWindow(params storage.LocateAlbumParams) (*storage.TimelineLocateResult, error) {
	limit := params.Limit
	if limit <= 0 {
		limit = 30
	}
	sort := normalizeAlbumPhotoSort(params.Sort)
	where, joinClause, args, err := s.buildAlbumPhotoScope(params.AlbumID, params.UserID, params.MediaKind)
	if err != nil {
		return nil, err
	}
	if where == "" {
		return nil, nil
	}
	if sort == "name" {
		photos, err := s.listAlbumNaturalScope(where, joinClause, args)
		if err != nil {
			return nil, err
		}
		targetIndex := -1
		for i, photo := range photos {
			if photo != nil && photo.ID == params.PhotoID {
				targetIndex = i
				break
			}
		}
		if targetIndex < 0 {
			return nil, nil
		}
		start := targetIndex - limit
		if start < 0 {
			start = 0
		}
		end := targetIndex + limit + 1
		if end > len(photos) {
			end = len(photos)
		}
		windowPhotos := append([]*storage.Photo(nil), photos[start:end]...)
		if err := s.attachSharedPlaybackMetadata(windowPhotos); err != nil {
			return nil, err
		}
		result := &storage.TimelineLocateResult{
			Photos:             windowPhotos,
			TargetIndex:        targetIndex - start,
			HasBefore:          start > 0,
			HasAfter:           end < len(photos),
			MissingBeforeCount: start,
		}
		if len(windowPhotos) > 0 {
			result.PrevCursor = albumLocateCursorForPhoto(windowPhotos[0], sort)
			result.NextCursor = albumLocateCursorForPhoto(windowPhotos[len(windowPhotos)-1], sort)
		}
		return result, nil
	}

	target, err := s.queryAlbumTarget(where, joinClause, args, params.PhotoID)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, nil
	}
	missingBeforeCount, err := s.countAlbumBefore(where, joinClause, args, target, sort)
	if err != nil {
		return nil, err
	}
	beforePage, afterPage, err := s.locateAlbumPages(where, joinClause, args, target, limit, sort)
	if err != nil {
		return nil, err
	}
	photos := make([]*storage.Photo, 0, len(beforePage.Photos)+1+len(afterPage.Photos))
	photos = append(photos, beforePage.Photos...)
	targetIndex := len(photos)
	photos = append(photos, target)
	photos = append(photos, afterPage.Photos...)
	if err := s.attachSharedPlaybackMetadata(photos); err != nil {
		return nil, err
	}
	result := &storage.TimelineLocateResult{
		Photos:             photos,
		TargetIndex:        targetIndex,
		HasBefore:          beforePage.HasMore,
		HasAfter:           afterPage.HasMore,
		MissingBeforeCount: max(0, missingBeforeCount-len(beforePage.Photos)),
	}
	if beforePage.BoundaryCursor != "" {
		result.PrevCursor = beforePage.BoundaryCursor
	} else {
		result.PrevCursor = albumLocateCursorForPhoto(target, sort)
	}
	if afterPage.BoundaryCursor != "" {
		result.NextCursor = afterPage.BoundaryCursor
	} else {
		result.NextCursor = albumLocateCursorForPhoto(target, sort)
	}
	return result, nil
}

func (s *DB) ListAlbumPhotosBefore(params storage.LocateAlbumParams) (*storage.PhotoPage, error) {
	limit := params.Limit
	if limit <= 0 {
		limit = 30
	}
	sort := normalizeAlbumPhotoSort(params.Sort)
	where, joinClause, args, err := s.buildAlbumPhotoScope(params.AlbumID, params.UserID, params.MediaKind)
	if err != nil {
		return nil, err
	}
	if where == "" {
		return &storage.PhotoPage{}, nil
	}
	if sort == "name" {
		photos, err := s.listAlbumNaturalScope(where, joinClause, args)
		if err != nil {
			return nil, err
		}
		targetIndex := -1
		for i, photo := range photos {
			if photo != nil && photo.ID == params.PhotoID {
				targetIndex = i
				break
			}
		}
		if targetIndex <= 0 {
			return &storage.PhotoPage{}, nil
		}
		start := targetIndex - limit
		if start < 0 {
			start = 0
		}
		page := &storage.PhotoPage{
			Photos:     append([]*storage.Photo(nil), photos[start:targetIndex]...),
			HasMore:    start > 0,
			NextCursor: "",
		}
		if err := s.attachSharedPlaybackMetadata(page.Photos); err != nil {
			return nil, err
		}
		return page, nil
	}
	target, err := s.queryAlbumTarget(where, joinClause, args, params.PhotoID)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return &storage.PhotoPage{}, nil
	}
	beforePage, err := readPastInvalidMediaIDs(target, func(boundary *storage.Photo) (*storage.PhotoPage, error) {
		page, _, err := s.locateAlbumPages(where, joinClause, args, boundary, limit, sort)
		return page, err
	})
	if err != nil {
		return nil, err
	}
	if err := s.attachSharedPlaybackMetadata(beforePage.Photos); err != nil {
		return nil, err
	}
	return beforePage, nil
}

func (s *DB) listAlbumPhotosByNaturalName(where string, joinClause string, args []interface{}, cursor string, limit int) (*storage.PhotoPage, error) {
	photos, err := s.listAlbumNaturalScope(where, joinClause, args)
	if err != nil {
		return nil, err
	}
	start, err := findAlbumNaturalCursorStart(photos, cursor)
	if err != nil {
		return nil, err
	}
	end := start + limit
	if end > len(photos) {
		end = len(photos)
	}
	page := trimAlbumPagePhotos(append([]*storage.Photo(nil), photos[start:end]...), limit, "name")
	if start+limit < len(photos) && len(page.Photos) > 0 {
		page.HasMore = true
		page.NextCursor = albumLocateCursorForPhoto(page.Photos[len(page.Photos)-1], "name")
	}
	if err := s.attachSharedPlaybackMetadata(page.Photos); err != nil {
		return nil, err
	}
	return page, nil
}

func collectAlbumPhotoPage(rows *sql.Rows, limit int, sort string) (*storage.PhotoPage, error) {
	return collectMediaPage(rows, limit, func(p *storage.Photo) string { return albumLocateCursorForPhoto(p, sort) })
}

// IsPhotoInAlbum 检查图片是否在相册中
func (s *DB) IsPhotoInAlbum(albumID int64, photoID int64) (bool, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM album_photos WHERE album_id = ? AND photo_id = ?`,
		albumID, photoID).Scan(&count)
	return count > 0, err
}

// IsMediaInAlbum checks membership in either a stored or rule-driven album.
func (s *DB) IsMediaInAlbum(albumID, photoID, userID int64) (bool, error) {
	where, joinClause, args, err := s.buildAlbumPhotoScope(albumID, userID, "")
	if err != nil || where == "" {
		return false, err
	}
	photo, err := s.queryAlbumTarget(where, joinClause, args, photoID)
	return photo != nil, err
}

// scanAlbum 从数据库行扫描 Album 对象
func scanAlbum(row interface {
	Scan(...interface{}) error
}) (*storage.Album, error) {
	var a storage.Album
	var coverPhotoID sql.NullInt64
	var coverUUID sql.NullString
	var rulesJSON string
	err := row.Scan(
		&a.ID, &a.Name, &a.Description, &coverPhotoID,
		&a.SourceKind, &a.SourceRelPath,
		&a.SmartMatchMode, &rulesJSON,
		&a.CreatedBy, &a.CreatedAt, &a.PhotoCount, &coverUUID,
	)
	if err != nil {
		return nil, err
	}
	if coverPhotoID.Valid {
		a.CoverPhotoID = &coverPhotoID.Int64
	}
	if coverUUID.Valid {
		a.CoverUUID = coverUUID.String
	}
	if err := json.Unmarshal([]byte(rulesJSON), &a.SmartRules); err != nil {
		return nil, fmt.Errorf("解析智能相册规则失败: %w", err)
	}
	return &a, nil
}
