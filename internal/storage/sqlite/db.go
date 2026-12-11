package sqlite

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

// DB SQLite 数据库封装
type DB struct {
	closeMu       sync.Mutex
	db            *sql.DB
	libraryUserID int64
	portableCopy  *portableCopyCoordinator
}

// New 打开 SQLite 数据库并执行迁移
func New(dsn string) (*DB, error) {
	return newDirect(dsn)
}

func newDirect(dsn string) (*DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}

	// SQLite 在高并发写入下容易出现 SQLITE_BUSY。
	// 这里限制为单连接写入，并设置 busy_timeout，让短暂锁竞争自动等待。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	// Set the timeout before journal mode: that PRAGMA can itself need a lock.
	if _, err := db.Exec(`PRAGMA busy_timeout=10000`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("设置数据库锁等待失败: %w", err)
	}

	// SQLite 最佳实践设置
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		return nil, fmt.Errorf("设置 WAL 模式失败: %w", err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		return nil, fmt.Errorf("启用外键失败: %w", err)
	}
	store := &DB{db: db}
	if err := store.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("数据库迁移失败: %w", err)
	}
	if filepath.Base(dsn) == "metadata.sqlite" {
		if err := store.initializePortableMetadata(); err != nil {
			db.Close()
			return nil, fmt.Errorf("初始化资源库元数据失败: %w", err)
		}
	}

	return store, nil
}

func (s *DB) LibraryUserID(fallback int64) int64 {
	if s.libraryUserID > 0 {
		return s.libraryUserID
	}
	return fallback
}

// Close 关闭数据库连接
func (s *DB) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.portableCopy != nil {
		if err := s.portableCopy.sync(); err != nil {
			return err
		}
	}
	err := s.db.Close()
	portableCopy := s.portableCopy
	copyErr := releasePortableCopy(portableCopy)
	if copyErr == nil {
		s.portableCopy = nil
	}
	if err != nil {
		return err
	}
	return copyErr
}

// migrate 执行数据库建表迁移（幂等）
func (s *DB) migrate() error {
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "media_kind", `ALTER TABLE photos ADD COLUMN media_kind TEXT NOT NULL DEFAULT 'image'`); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "duration_ms", `ALTER TABLE photos ADD COLUMN duration_ms INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "storage_rel_path", `ALTER TABLE photos ADD COLUMN storage_rel_path TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "source_rel_path", `ALTER TABLE photos ADD COLUMN source_rel_path TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "exif_json", `ALTER TABLE photos ADD COLUMN exif_json TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "source_mod_unix", `ALTER TABLE photos ADD COLUMN source_mod_unix INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "random_sort_key", `ALTER TABLE photos ADD COLUMN random_sort_key INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "is_favorite", `ALTER TABLE photos ADD COLUMN is_favorite INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "is_super_favorite", `ALTER TABLE photos ADD COLUMN is_super_favorite INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "favorited_at", `ALTER TABLE photos ADD COLUMN favorited_at INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := s.ensureColumn("photos", "deleted_group_id", `ALTER TABLE photos ADD COLUMN deleted_group_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := s.ensureColumn("albums", "source_kind", `ALTER TABLE albums ADD COLUMN source_kind TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := s.ensureColumn("albums", "source_rel_path", `ALTER TABLE albums ADD COLUMN source_rel_path TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := s.ensureColumn("albums", "smart_match_mode", `ALTER TABLE albums ADD COLUMN smart_match_mode TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := s.ensureColumn("albums", "smart_rules_json", `ALTER TABLE albums ADD COLUMN smart_rules_json TEXT NOT NULL DEFAULT '[]'`); err != nil {
		return err
	}
	if err := s.ensureColumn("albums", "deleted_at", `ALTER TABLE albums ADD COLUMN deleted_at DATETIME`); err != nil {
		return err
	}
	if err := s.ensureColumn("albums", "deleted_by", `ALTER TABLE albums ADD COLUMN deleted_by INTEGER`); err != nil {
		return err
	}
	if err := s.ensureColumn("albums", "deleted_group_id", `ALTER TABLE albums ADD COLUMN deleted_group_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		UPDATE albums
		SET source_kind = 'folder',
		    source_rel_path = trim(replace(name, '\', '/'))
		WHERE description = '自动从文件夹导入'
		  AND trim(name) <> ''
		  AND (source_kind = '' OR source_kind IS NULL)
		  AND (source_rel_path = '' OR source_rel_path IS NULL)`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		UPDATE photos
		SET source_rel_path = trim(replace(source_rel_path, '\', '/'), '/')
		WHERE source_rel_path <> ''
		  AND source_rel_path <> trim(replace(source_rel_path, '\', '/'), '/')`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		UPDATE albums
		SET source_rel_path = trim(replace(source_rel_path, '\', '/'), '/')
		WHERE source_rel_path <> ''
		  AND source_rel_path <> trim(replace(source_rel_path, '\', '/'), '/')`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		UPDATE photos
		SET random_sort_key = ((id * 1103515245 + 12345) % 2147483647) + 1
		WHERE random_sort_key = 0`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_photos_uploaded_by_source_rel_path
		ON photos(uploaded_by, source_rel_path)`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_photos_uploaded_by_source_taken
		ON photos(uploaded_by, source_rel_path, taken_at DESC, id DESC)
		WHERE deleted_at IS NULL`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_photos_uploaded_by_random_sort_key
		ON photos(uploaded_by, random_sort_key, id)
		WHERE deleted_at IS NULL`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_photos_active_kind_taken
		ON photos(uploaded_by, media_kind, taken_at DESC, id DESC)
		WHERE deleted_at IS NULL`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_photos_active_video_duration
		ON photos(uploaded_by, duration_ms, taken_at DESC, id DESC)
		WHERE deleted_at IS NULL AND media_kind = 'video'`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_photos_favorite_taken
		ON photos(uploaded_by, is_super_favorite DESC, taken_at DESC, id DESC)
		WHERE deleted_at IS NULL AND is_favorite = 1`); err != nil {
		return err
	}
	for _, statement := range []string{
		`CREATE INDEX IF NOT EXISTS idx_photos_favorite_group_date ON photos(uploaded_by, is_super_favorite DESC, favorited_at DESC, id DESC) WHERE deleted_at IS NULL AND is_favorite = 1`,
		`CREATE INDEX IF NOT EXISTS idx_photos_favorite_group_size ON photos(uploaded_by, is_super_favorite DESC, size DESC, id DESC) WHERE deleted_at IS NULL AND is_favorite = 1`,
		`CREATE INDEX IF NOT EXISTS idx_photos_favorite_group_name ON photos(uploaded_by, is_super_favorite DESC, original_name COLLATE NOCASE ASC, id ASC) WHERE deleted_at IS NULL AND is_favorite = 1`,
		`CREATE INDEX IF NOT EXISTS idx_photos_favorite_group_media_time ON photos(uploaded_by, is_super_favorite DESC, taken_at ASC, id ASC) WHERE deleted_at IS NULL AND is_favorite = 1`,
	} {
		if _, err := s.db.Exec(statement); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_photos_trashed_at
		ON photos(uploaded_by, deleted_at DESC, id DESC)
		WHERE deleted_at IS NOT NULL`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_photos_deleted_group
		ON photos(uploaded_by, deleted_group_id, deleted_at)
		WHERE deleted_at IS NOT NULL`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_albums_created_by_source
		ON albums(created_by, source_kind, source_rel_path)`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_albums_deleted_group
		ON albums(created_by, deleted_group_id, deleted_at)
		WHERE deleted_at IS NOT NULL`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_album_photos_album_photo
		ON album_photos(album_id, photo_id)`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS video_playback_preferences (
		    photo_id   INTEGER NOT NULL PRIMARY KEY,
		    volume     REAL    NOT NULL DEFAULT 1,
		    muted      INTEGER NOT NULL DEFAULT 0,
		    resume_time INTEGER NOT NULL DEFAULT 0,
		    bookmarks_json TEXT NOT NULL DEFAULT '',
		    updated_at DATETIME NOT NULL,
		    FOREIGN KEY (photo_id) REFERENCES photos(id) ON DELETE CASCADE
		)`); err != nil {
		return err
	}
	if err := s.migrateVideoPlaybackPreferencesToShared(); err != nil {
		return err
	}
	if err := s.ensureColumn("video_playback_preferences", "resume_time", `ALTER TABLE video_playback_preferences ADD COLUMN resume_time INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := s.ensureColumn("video_playback_preferences", "bookmarks_json", `ALTER TABLE video_playback_preferences ADD COLUMN bookmarks_json TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := s.ensureColumn("video_playback_preferences", "audio_track_json", `ALTER TABLE video_playback_preferences ADD COLUMN audio_track_json TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := s.ensureColumn("video_playback_preferences", "reading_page", `ALTER TABLE video_playback_preferences ADD COLUMN reading_page INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := s.ensurePhotoSearchIndex(); err != nil {
		return err
	}
	return nil
}

func (s *DB) migrateVideoPlaybackPreferencesToShared() error {
	rows, err := s.db.Query(`PRAGMA table_info(video_playback_preferences)`)
	if err != nil {
		return err
	}
	defer rows.Close()

	hasUserID := false
	for rows.Next() {
		var (
			cid        int
			name       string
			dataType   string
			notNull    int
			defaultV   any
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &dataType, &notNull, &defaultV, &primaryKey); err != nil {
			return err
		}
		if strings.EqualFold(name, "user_id") {
			hasUserID = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !hasUserID {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`ALTER TABLE video_playback_preferences RENAME TO video_playback_preferences_legacy`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		CREATE TABLE video_playback_preferences (
		    photo_id   INTEGER NOT NULL PRIMARY KEY,
		    volume     REAL    NOT NULL DEFAULT 1,
		    muted      INTEGER NOT NULL DEFAULT 0,
		    resume_time INTEGER NOT NULL DEFAULT 0,
		    bookmarks_json TEXT NOT NULL DEFAULT '',
		    updated_at DATETIME NOT NULL,
		    FOREIGN KEY (photo_id) REFERENCES photos(id) ON DELETE CASCADE
		)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT INTO video_playback_preferences (photo_id, volume, muted, resume_time, bookmarks_json, updated_at)
		SELECT legacy.photo_id, legacy.volume, legacy.muted, legacy.resume_time, legacy.bookmarks_json, legacy.updated_at
		FROM video_playback_preferences_legacy legacy
		WHERE legacy.rowid = (
			SELECT newer.rowid
			FROM video_playback_preferences_legacy newer
			WHERE newer.photo_id = legacy.photo_id
			ORDER BY newer.updated_at DESC, newer.rowid DESC
			LIMIT 1
		)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE video_playback_preferences_legacy`); err != nil {
		return err
	}
	return tx.Commit()
}

// schema 数据库建表 SQL
const schema = `
CREATE TABLE IF NOT EXISTS photos (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    uuid          TEXT    NOT NULL UNIQUE,
    original_name TEXT    NOT NULL,
    media_kind    TEXT    NOT NULL DEFAULT 'image',
    mime_type     TEXT    NOT NULL,
    size          INTEGER NOT NULL,
    width         INTEGER NOT NULL DEFAULT 0,
    height        INTEGER NOT NULL DEFAULT 0,
    duration_ms   INTEGER NOT NULL DEFAULT 0,
    storage_rel_path TEXT NOT NULL DEFAULT '',
    source_rel_path  TEXT NOT NULL DEFAULT '',
    exif_json        TEXT NOT NULL DEFAULT '',
    source_mod_unix  INTEGER NOT NULL DEFAULT 0,
    random_sort_key  INTEGER NOT NULL DEFAULT 0,
    is_favorite   INTEGER NOT NULL DEFAULT 0,
    is_super_favorite INTEGER NOT NULL DEFAULT 0,
    favorited_at INTEGER NOT NULL DEFAULT 0,
    taken_at      DATETIME NOT NULL,
    uploaded_at   DATETIME NOT NULL,
    uploaded_by   INTEGER  NOT NULL,
    deleted_at    DATETIME,
    deleted_by    INTEGER,
    deleted_group_id TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_photos_uploaded_by_taken_at
    ON photos(uploaded_by, taken_at DESC)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_photos_uploaded_by_deleted_at
    ON photos(uploaded_by, deleted_at DESC)
    WHERE deleted_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS albums (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    name           TEXT    NOT NULL,
    description    TEXT    NOT NULL DEFAULT '',
    cover_photo_id INTEGER,
    source_kind    TEXT    NOT NULL DEFAULT '',
    source_rel_path TEXT   NOT NULL DEFAULT '',
    smart_match_mode TEXT NOT NULL DEFAULT '',
    smart_rules_json TEXT NOT NULL DEFAULT '[]',
    created_by     INTEGER NOT NULL,
    created_at     DATETIME NOT NULL,
    deleted_at     DATETIME,
    deleted_by     INTEGER,
    deleted_group_id TEXT NOT NULL DEFAULT '',
    FOREIGN KEY (cover_photo_id) REFERENCES photos(id) ON DELETE SET NULL
);

CREATE INDEX IF NOT EXISTS idx_albums_created_by
    ON albums(created_by);

CREATE TABLE IF NOT EXISTS album_photos (
    album_id INTEGER NOT NULL,
    photo_id INTEGER NOT NULL,
    added_at DATETIME NOT NULL,
    PRIMARY KEY (album_id, photo_id),
    FOREIGN KEY (album_id) REFERENCES albums(id) ON DELETE CASCADE,
    FOREIGN KEY (photo_id) REFERENCES photos(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_album_photos_photo_id
    ON album_photos(photo_id);

CREATE TABLE IF NOT EXISTS share_links (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    token      TEXT    NOT NULL UNIQUE,
    type       TEXT    NOT NULL CHECK(type IN ('photo', 'album')),
    target_id  INTEGER NOT NULL,
    created_by INTEGER NOT NULL,
    expires_at DATETIME,
    created_at DATETIME NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_share_links_token
    ON share_links(token);

CREATE INDEX IF NOT EXISTS idx_share_links_created_by
    ON share_links(created_by);

CREATE TABLE IF NOT EXISTS video_playback_preferences (
    photo_id   INTEGER NOT NULL PRIMARY KEY,
    volume     REAL    NOT NULL DEFAULT 1,
    muted      INTEGER NOT NULL DEFAULT 0,
    resume_time INTEGER NOT NULL DEFAULT 0,
    bookmarks_json TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL,
    FOREIGN KEY (photo_id) REFERENCES photos(id) ON DELETE CASCADE
);
`

func (s *DB) ensureColumn(table, column, alterSQL string) error {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid        int
			name       string
			dataType   string
			notNull    int
			defaultV   any
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &dataType, &notNull, &defaultV, &primaryKey); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	_, err = s.db.Exec(alterSQL)
	return err
}
