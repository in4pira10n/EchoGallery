package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"echogallery/internal/config"
	"echogallery/internal/image"
	"echogallery/internal/media"
	"echogallery/internal/pagesession"
	"echogallery/internal/service"
	"echogallery/internal/sessionlock"
	"echogallery/internal/storage"
	"echogallery/internal/storage/sqlite"
)

const authCookieName = "echogallery_token"
const pageSessionHeader = "X-EG-Page-Session"
const pageSessionQuery = "eg_page_session"

func authCookieNameForConfig(cfg *config.Config) string {
	if cfg == nil || cfg.Port <= 0 {
		return authCookieName
	}
	return fmt.Sprintf("%s_%d", authCookieName, cfg.Port)
}

func authCookieNamesForConfig(cfg *config.Config) []string {
	scopedName := authCookieNameForConfig(cfg)
	if scopedName == authCookieName {
		return []string{authCookieName}
	}
	return []string{scopedName, authCookieName}
}

func setAuthCookie(w http.ResponseWriter, cfg *config.Config, token string) {
	http.SetCookie(w, &http.Cookie{Name: authCookieNameForConfig(cfg), Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: time.Now().Add(7 * 24 * time.Hour)})
	if authCookieNameForConfig(cfg) != authCookieName {
		clearAuthCookieName(w, authCookieName)
	}
}

func clearAuthCookieName(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

func clearAuthCookies(w http.ResponseWriter, cfg *config.Config) {
	for _, name := range authCookieNamesForConfig(cfg) {
		clearAuthCookieName(w, name)
	}
}

func readAuthCookie(c *gin.Context, cfg *config.Config) (string, error) {
	var lastErr error
	for _, name := range authCookieNamesForConfig(cfg) {
		value, err := c.Cookie(name)
		if err == nil {
			return value, nil
		}
		lastErr = err
	}
	return "", lastErr
}

type thumbnailRequestTask struct {
	done chan struct{}
	path string
	err  error
}

type thumbnailRequestCoordinator struct {
	sem   chan struct{}
	mu    sync.Mutex
	tasks map[string]*thumbnailRequestTask
}

func newThumbnailRequestCoordinator() *thumbnailRequestCoordinator {
	limit := runtime.GOMAXPROCS(0) / 3
	if limit < 1 {
		limit = 1
	}
	if limit > 3 {
		limit = 3
	}
	return &thumbnailRequestCoordinator{
		sem:   make(chan struct{}, limit),
		tasks: make(map[string]*thumbnailRequestTask),
	}
}

func (c *thumbnailRequestCoordinator) Do(key string, fn func() (string, error)) (string, error) {
	c.mu.Lock()
	if task, ok := c.tasks[key]; ok {
		c.mu.Unlock()
		<-task.done
		return task.path, task.err
	}
	task := &thumbnailRequestTask{done: make(chan struct{})}
	c.tasks[key] = task
	c.mu.Unlock()

	c.sem <- struct{}{}
	path, err := fn()
	<-c.sem

	c.mu.Lock()
	task.path = path
	task.err = err
	close(task.done)
	delete(c.tasks, key)
	c.mu.Unlock()
	return path, err
}

var onDemandThumbnailCoordinator = newThumbnailRequestCoordinator()
var thumbnailPathCache sync.Map

type videoRegistrar interface {
	AddPhoto(albumID int64, photoID int64, userID int64) error
	CreateAlbum(name, description string, userID int64) (*storage.Album, error)
	CreateShare(input service.CreateShareInput) (*storage.ShareLink, error)
	DeleteAlbum(id int64, userID int64) error
	DeleteShare(id int64, userID int64) error
	GetAlbum(id int64, userID int64) (*storage.Album, error)
	GetAlbumDownloadEntries(albumID int64, userID int64) (string, []service.DownloadEntry, error)
	GetShareByToken(token string) (*storage.ShareLink, error)
	ListAlbums(userID int64) ([]*storage.Album, error)
	ListAlbumsForPhoto(photoID int64, userID int64) ([]*storage.Album, error)
	ListShares(userID int64) ([]*storage.ShareLink, error)
	RemovePhoto(albumID int64, photoID int64, userID int64) error
	UpdateAlbum(id int64, name, description string, coverPhotoID *int64, userID int64) (*storage.Album, error)
	RegisterUploadedVideo(input service.RegisterUploadedVideoInput) (*storage.Photo, error)
	DeletePhoto(id int64, userID int64) error
	EmptyTrash(userID int64) error
	GetPhoto(id int64, userID int64) (*storage.Photo, error)
	GetPhotoByUUIDAny(uuid string, userID int64) (*storage.Photo, error)
	GetDownloadEntries(photoIDs []int64, userID int64) ([]service.DownloadEntry, error)
	GetAlbumMedia(params storage.ListAlbumPhotosParams) (*storage.PhotoPage, error)
	GetFavorites(params storage.ListPhotosParams) (*storage.PhotoPage, error)
	GetTrash(params storage.ListPhotosParams) (*storage.PhotoPage, error)
	GetTrashAlbums(userID int64) ([]*storage.FolderAlbumTrashEntry, error)
	GetRandomMedia(params storage.RandomPhotosParams) (*storage.PhotoPage, error)
	SearchMedia(params storage.SearchPhotosParams) (*storage.PhotoPage, error)
	PermanentlyDeletePhoto(id int64, userID int64) error
	RestoreFolderAlbum(groupID string, userID int64) error
	PermanentlyDeleteFolderAlbum(groupID string, userID int64) error
	PlayWithSystemPlayer(id int64, userID int64) error
	RevealAlbumInFinder(id int64, userID int64) error
	RevealInFinder(id int64, userID int64) error
	RestorePhoto(id int64, userID int64) error
	RefreshVideoThumbnails(userID int64) (*service.VideoThumbnailRefreshResult, error)
	StartVideoThumbnailRefresh(userID int64) (service.VideoThumbnailRefreshStatus, error)
	GetVideoThumbnailRefreshStatus(userID int64) service.VideoThumbnailRefreshStatus
	CancelVideoThumbnailRefresh(userID int64) (service.VideoThumbnailRefreshStatus, error)
	ListPlaybackCaches(userID int64) ([]service.PlaybackCacheEntry, error)
	BuildBrowserPlaybackCache(photoID int64, userID int64) (*service.PlaybackCacheEntry, error)
	DeletePlaybackCaches(userID int64, uuids []string) (int, error)
	StartPlaybackCacheBuild(userID int64) service.PlaybackCacheBuildStatus
	GetPlaybackCacheBuildStatus(userID int64) service.PlaybackCacheBuildStatus
	CancelPlaybackCacheBuild(userID int64) service.PlaybackCacheBuildStatus
	SetPhotoFavorite(id int64, userID int64, favorite bool, superFavorite bool) error
	GetTimeline(params storage.ListPhotosParams) (*storage.PhotoPage, error)
	LocateTimelineWindow(params storage.LocateTimelineParams) (*storage.TimelineLocateResult, error)
	GetTimelineBefore(params storage.LocateTimelineParams) (*storage.PhotoPage, error)
	LocateAlbumWindow(params storage.LocateAlbumParams) (*storage.TimelineLocateResult, error)
	GetAlbumBefore(params storage.LocateAlbumParams) (*storage.PhotoPage, error)
	Upload(input service.UploadInput) (*service.UploadResult, error)
	MediaPath(photo *storage.Photo) string
	BrowserPlaybackPath(photo *storage.Photo) (string, string, error)
	PosterPath(photo *storage.Photo) string
	ThumbnailPath(photo *storage.Photo) string
	ThumbnailCandidates(photo *storage.Photo) []string
}

type mediaDownloadRequest struct {
	MediaIDs []int64 `json:"media_ids"`
	PhotoIDs []int64 `json:"photo_ids"`
}

type albumMediaRequest struct {
	MediaID int64 `json:"media_id"`
	PhotoID int64 `json:"photo_id"`
}

type albumMediaBatchRequest struct {
	MediaIDs []int64 `json:"media_ids"`
}

type favoriteRequest struct {
	Favorite      bool `json:"favorite"`
	SuperFavorite bool `json:"super_favorite"`
}

type videoPlaybackPreferenceRequest struct {
	Volume       *float64                           `json:"volume"`
	Muted        *bool                              `json:"muted"`
	ResumeTime   *int64                             `json:"resume_time"`
	ReadingPage  *int                               `json:"reading_page"`
	BookBookmark *bookBookmarkRequest               `json:"book_bookmark"`
	Bookmarks    *[]storage.VideoPlaybackBookmark   `json:"bookmarks"`
	AudioTrack   *storage.VideoAudioTrackPreference `json:"audio_track"`
}

type bookBookmarkRequest struct {
	Slot int    `json:"slot" binding:"gte=1,lte=10"`
	Page *int   `json:"page" binding:"required,gte=0"`
	Name string `json:"name" binding:"max=256"`
}

type thumbnailWarmRequest struct {
	UUIDs []string `json:"uuids"`
}

type loginHeroMediaItem struct {
	Kind string `json:"kind"`
	URL  string `json:"url"`
}

type loginHeroLibraryPreview struct {
	Name   string             `json:"name"`
	Avatar loginHeroMediaItem `json:"avatar"`
}

type loginHeroResponse struct {
	Avatar         loginHeroMediaItem       `json:"avatar"`
	Photos         []loginHeroMediaItem     `json:"photos"`
	AccountLibrary *loginHeroLibraryPreview `json:"account_library,omitempty"`
}

type albumRequest struct {
	DuplicateSmartAlbumID int64                    `json:"duplicate_smart_album_id"`
	Name                  string                   `json:"name"`
	Description           string                   `json:"description"`
	CoverPhotoID          *int64                   `json:"cover_photo_id"`
	SourceKind            string                   `json:"source_kind"`
	SmartMatchMode        string                   `json:"smart_match_mode"`
	SmartRules            []storage.SmartAlbumRule `json:"smart_rules"`
}

type shareRequest struct {
	Type     string `json:"type"`
	TargetID int64  `json:"target_id"`
}

type shareDetailResponse struct {
	*storage.ShareLink
	TargetUUID         string             `json:"target_uuid,omitempty"`
	TargetOriginalName string             `json:"target_original_name,omitempty"`
	TargetMediaKind    string             `json:"target_media_kind,omitempty"`
	TargetMimeType     string             `json:"target_mime_type,omitempty"`
	TargetSize         int64              `json:"target_size,omitempty"`
	TargetWidth        int                `json:"target_width,omitempty"`
	TargetHeight       int                `json:"target_height,omitempty"`
	TargetDurationMS   int64              `json:"target_duration_ms,omitempty"`
	TargetTakenAt      string             `json:"target_taken_at,omitempty"`
	TargetPageCount    int                `json:"target_page_count,omitempty"`
	TargetEXIF         *storage.PhotoEXIF `json:"target_exif,omitempty"`
}

type thumbnailWarmer interface {
	WarmThumbnailsByUUIDs(uuids []string, userID int64) (int, error)
}

type authLoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type authRegisterRequest struct {
	Username        string `json:"username"`
	Password        string `json:"password"`
	ConfirmPassword string `json:"confirm_password"`
	Role            string `json:"role"`
	AdminUsername   string `json:"admin_username"`
	AdminPassword   string `json:"admin_password"`
}

type contextKey string

const userContextKey contextKey = "user"
const pageSessionContextKey contextKey = "page_session_id"
const requestConfigContextKey contextKey = "request_config"
const requestRegistrarContextKey contextKey = "request_registrar"

// Claims JWT claims。
type Claims struct {
	Username string `json:"username"`
	jwt.RegisteredClaims
}

type RouterOptions struct {
	ForcedUsername  string
	PageSessions    *pagesession.Store
	LockStore       *sessionlock.Store
	RuntimeProvider *libraryRuntimeProvider
}

// NewRouter 创建 Gin HTTP 入口。
func NewRouter(cfg *config.Config, registrar videoRegistrar) http.Handler {
	return NewRouterWithOptions(cfg, registrar, RouterOptions{})
}

func NewRouterWithOptions(cfg *config.Config, registrar videoRegistrar, options RouterOptions) http.Handler {
	return NewRouterWithStaticWithRestartAndOptions(cfg, nil, registrar, nil, options)
}

func NewRouterWithStatic(cfg *config.Config, staticFS fs.FS, registrar videoRegistrar) http.Handler {
	return NewRouterWithStaticWithRestartAndOptions(cfg, staticFS, registrar, nil, RouterOptions{})
}

func NewRouterWithStaticWithRestart(cfg *config.Config, staticFS fs.FS, registrar videoRegistrar, restart func() error) http.Handler {
	return NewRouterWithStaticWithRestartAndOptions(cfg, staticFS, registrar, restart, RouterOptions{})
}

func NewRouterWithStaticWithRestartAndOptions(cfg *config.Config, staticFS fs.FS, registrar videoRegistrar, restart func() error, options RouterOptions) http.Handler {
	return NewRouterWithStaticWithLifecycleAndOptions(cfg, staticFS, registrar, restart, nil, options)
}

func NewRouterWithStaticWithLifecycle(cfg *config.Config, staticFS fs.FS, registrar videoRegistrar, restart func() error, shutdown func() error) http.Handler {
	return NewRouterWithStaticWithLifecycleAndOptions(cfg, staticFS, registrar, restart, shutdown, RouterOptions{})
}

func NewRouterWithStaticWithLifecycleAndOptions(cfg *config.Config, staticFS fs.FS, registrar videoRegistrar, restart func() error, shutdown func() error, options RouterOptions) http.Handler {
	return NewRouterWithStaticWithLifecycleAndBuild(cfg, staticFS, registrar, restart, shutdown, LibraryBuildHooks{}, LibraryBatchBuildHooks{}, LibraryBatchThumbnailBuildHooks{}, LibraryAvailabilityHooks{}, options)
}

func NewRouterWithStaticWithLifecycleAndBuild(cfg *config.Config, staticFS fs.FS, registrar videoRegistrar, restart func() error, shutdown func() error, buildHooks LibraryBuildHooks, batchBuildHooks LibraryBatchBuildHooks, batchThumbnailBuildHooks LibraryBatchThumbnailBuildHooks, libraryHooks LibraryAvailabilityHooks, options RouterOptions) http.Handler {
	gin.SetMode(gin.ReleaseMode)

	r := gin.New()
	r.Use(compactGinLogger(), gin.Recovery(), apiResponseKeyMiddleware())
	authRequired := authMiddleware(cfg, options)
	libraryRuntimeRequired := libraryRuntimeMiddleware(cfg, options)
	adminRequired := requireAdmin(cfg)
	adminOrRootRequired := requireAdminOrRoot(cfg)
	rootRequired := requireRoot(cfg)
	writableRequired := requireWritable(cfg)

	r.GET("/static/*filepath", gin.WrapH(buildStaticHandler(staticFS)))
	r.GET("/pages/*filepath", gin.WrapH(buildPagesHandler(staticFS)))
	r.GET("/manifest.webmanifest", handleWebManifest(staticFS, cfg))
	r.GET("/sw.js", handleServiceWorker(staticFS))

	r.GET("/", pageAuthMiddleware(cfg, options), handleAppPage(staticFS, cfg))
	r.GET("/albums", pageAuthMiddleware(cfg, options), handleAppPage(staticFS, cfg))
	r.GET("/albums/:id", pageAuthMiddleware(cfg, options), handleAppPage(staticFS, cfg))
	r.GET("/trash", pageAuthMiddleware(cfg, options), handleAppPage(staticFS, cfg))
	r.GET("/login", handleLoginPage(staticFS, cfg))
	r.GET("/register", handleRegisterPage(staticFS, cfg))
	r.GET("/api/login/hero", handleLoginHero(cfg, registrar))
	r.GET("/api/login/hero/:kind/:name", handleServeLoginHeroAsset(cfg, registrar))
	r.GET("/api/auth/account-library", handleLoginAccountLibrary(cfg))
	r.POST("/api/auth/login", handleLogin(cfg, options))
	r.POST("/api/auth/register", handleRegister(cfg))
	r.POST("/api/auth/logout", handleLogout(cfg, options))
	r.POST("/api/auth/session/ping", authRequired, handlePageSessionPing(cfg, options))
	r.POST("/api/auth/library-fallback", authRequired, handleFallbackLibrary(cfg, options))
	r.POST("/api/auth/session/release", handlePageSessionRelease(cfg, options))
	r.GET("/api/settings", authRequired, handleGetSettings(cfg, libraryHooks))
	r.GET("/api/settings/libraries", authRequired, handleGetSettingsLibraries(cfg, libraryHooks))
	r.PUT("/api/settings/active-library", authRequired, handleSelectActiveLibrary(cfg, libraryHooks))
	r.PUT("/api/settings", authRequired, handleUpdateSettings(cfg, libraryHooks))
	r.GET("/api/settings/transfer/export", authRequired, adminOrRootRequired, handleExportConfigTransfer(cfg))
	r.POST("/api/settings/transfer/import", authRequired, adminOrRootRequired, handleImportConfigTransfer(cfg, restart))
	r.GET("/api/root/users", authRequired, rootRequired, handleListRootUsers(cfg))
	r.POST("/api/root/users", authRequired, rootRequired, handleCreateRootUser(cfg))
	r.PUT("/api/root/users/:username", authRequired, rootRequired, handleUpdateRootUser(cfg))
	r.DELETE("/api/root/users/:username", authRequired, rootRequired, handleDeleteRootUser(cfg))
	r.GET("/api/root/debug-media/:id", authRequired, rootRequired, handleServeRootDebugMedia())
	r.POST("/api/settings/restart", authRequired, adminRequired, handleRestartApp(restart))
	r.POST("/api/settings/shutdown", authRequired, adminRequired, handleShutdownApp(shutdown))
	r.GET("/api/library-build/status", authRequired, adminRequired, handleGetLibraryBuildStatus(buildHooks))
	r.POST("/api/library-scan/refresh", authRequired, libraryRuntimeRequired, handleRefreshCurrentLibrary(cfg, registrar))
	r.PUT("/api/library-build/exit-after-complete", authRequired, adminRequired, handleSetLibraryBuildExitAfterComplete(buildHooks))
	r.POST("/api/library-build/retry", authRequired, adminRequired, handleRetryLibraryBuild(buildHooks))
	r.DELETE("/api/library-build", authRequired, adminRequired, handleCancelLibraryBuild(buildHooks))
	r.GET("/api/settings/libraries/build-all", authRequired, adminOrRootRequired, handleGetLibraryBatchBuildStatus(cfg, batchBuildHooks))
	r.POST("/api/settings/libraries/build-all", authRequired, adminOrRootRequired, handleStartLibraryBatchBuild(cfg, batchBuildHooks))
	r.DELETE("/api/settings/libraries/build-all", authRequired, adminOrRootRequired, handleCancelLibraryBatchBuild(cfg, batchBuildHooks))
	r.PUT("/api/settings/libraries/build-all/exit-after-complete", authRequired, adminOrRootRequired, handleSetLibraryBatchBuildExitAfterComplete(cfg, batchBuildHooks))
	r.PUT("/api/settings/libraries/build-all/selection", authRequired, adminOrRootRequired, handleSetLibraryBatchBuildSelection(cfg, batchBuildHooks))
	r.GET("/api/settings/libraries/thumbnails/build-all", authRequired, adminOrRootRequired, handleGetLibraryBatchThumbnailBuildStatus(cfg, batchThumbnailBuildHooks))
	r.POST("/api/settings/libraries/thumbnails/build-all", authRequired, adminOrRootRequired, handleStartLibraryBatchThumbnailBuild(cfg, batchThumbnailBuildHooks))
	r.DELETE("/api/settings/libraries/thumbnails/build-all", authRequired, adminOrRootRequired, handleCancelLibraryBatchThumbnailBuild(cfg, batchThumbnailBuildHooks))
	r.PUT("/api/settings/libraries/thumbnails/build-all/exit-after-complete", authRequired, adminOrRootRequired, handleSetLibraryBatchThumbnailBuildExitAfterComplete(cfg, batchThumbnailBuildHooks))
	r.PUT("/api/settings/libraries/thumbnails/build-all/selection", authRequired, adminOrRootRequired, handleSetLibraryBatchThumbnailBuildSelection(cfg, batchThumbnailBuildHooks))
	r.POST("/api/settings/libraries/logos/refresh", authRequired, adminRequired, handleRefreshLibraryLogos(cfg))
	r.POST("/api/settings/libraries/discover", authRequired, adminRequired, handleDiscoverLibraryDirectories())
	r.POST("/api/settings/libraries/inspect", authRequired, adminRequired, handleInspectPortableLibrary())
	r.POST("/api/settings/libraries/:index/logo", authRequired, adminRequired, handleUploadLibraryLogo(cfg))
	r.DELETE("/api/settings/libraries/:index/logo", authRequired, adminRequired, handleDeleteLibraryLogo(cfg))
	r.GET("/api/settings/libraries/:index/logo", authRequired, handleServeLibraryLogo(cfg))
	r.POST("/api/settings/pwa/icon", authRequired, adminRequired, handleUploadPWAIcon(cfg))
	r.GET("/api/settings/pwa/icon", handleServePWAIcon(cfg))
	r.PUT("/api/settings/local-update-config", authRequired, adminOrRootRequired, handleSaveLocalUpdateConfig(cfg))
	r.GET("/api/settings/local-update/scan", authRequired, adminOrRootRequired, handleScanLocalUpdate)
	r.GET("/api/settings/local-update/avatar", authRequired, adminOrRootRequired, handleLocalUpdateAvatar)
	r.GET("/api/settings/local-update/check", authRequired, adminOrRootRequired, handleCheckLocalUpdate(cfg))
	r.POST("/api/settings/local-update/apply", authRequired, adminOrRootRequired, handleApplyLocalUpdate(cfg, shutdown))
	r.GET("/api/settings/thumbnails/build", authRequired, libraryRuntimeRequired, adminRequired, handleGetThumbnailBuildStatus(cfg, registrar))
	r.POST("/api/settings/thumbnails/build", authRequired, libraryRuntimeRequired, adminRequired, handleStartThumbnailBuild(cfg, registrar))
	r.DELETE("/api/settings/thumbnails/build", authRequired, libraryRuntimeRequired, adminRequired, handleCancelThumbnailBuild(cfg, registrar))
	r.GET("/api/settings/video-thumbnails/refresh", authRequired, libraryRuntimeRequired, adminRequired, handleGetVideoThumbnailRefreshStatus(cfg, registrar))
	r.POST("/api/settings/video-thumbnails/refresh", authRequired, libraryRuntimeRequired, adminRequired, handleStartVideoThumbnailRefresh(cfg, registrar))
	r.DELETE("/api/settings/video-thumbnails/refresh", authRequired, libraryRuntimeRequired, adminRequired, handleCancelVideoThumbnailRefresh(cfg, registrar))
	r.GET("/api/settings/playback-cache", authRequired, libraryRuntimeRequired, adminRequired, handleListPlaybackCaches(cfg, registrar))
	r.DELETE("/api/settings/playback-cache", authRequired, libraryRuntimeRequired, adminRequired, handleDeletePlaybackCaches(cfg, registrar))
	r.GET("/api/settings/playback-cache/build", authRequired, libraryRuntimeRequired, adminRequired, handleGetPlaybackCacheBuildStatus(cfg, registrar))
	r.POST("/api/settings/playback-cache/build", authRequired, libraryRuntimeRequired, adminRequired, handleStartPlaybackCacheBuild(cfg, registrar))
	r.DELETE("/api/settings/playback-cache/build", authRequired, libraryRuntimeRequired, adminRequired, handleCancelPlaybackCacheBuild(cfg, registrar))
	r.GET("/api/settings/exif/backfill", authRequired, libraryRuntimeRequired, adminRequired, handleGetBackfillPhotoEXIFStatus(cfg, registrar))
	r.POST("/api/settings/exif/backfill", authRequired, libraryRuntimeRequired, adminRequired, handleBackfillPhotoEXIF(cfg, registrar))
	r.DELETE("/api/settings/exif/backfill", authRequired, libraryRuntimeRequired, adminRequired, handleCancelBackfillPhotoEXIF(cfg, registrar))
	r.GET("/api/player/keymap", authRequired, libraryRuntimeRequired, handleGetPlayerKeymap(cfg))
	r.GET("/api/danmaku", authRequired, libraryRuntimeRequired, handleListDanmaku(cfg, options))
	r.POST("/api/danmaku/search", authRequired, libraryRuntimeRequired, handleSearchDanmaku())
	r.GET("/api/danmaku/:bvid", authRequired, libraryRuntimeRequired, handleGetDanmaku(cfg, options))
	r.POST("/api/danmaku/fetch", authRequired, libraryRuntimeRequired, writableRequired, handleFetchDanmaku(cfg, options))
	r.GET("/api/danmaku/tasks/:id", authRequired, libraryRuntimeRequired, handleGetDanmakuTask(cfg, options))
	r.DELETE("/api/danmaku/tasks/:id", authRequired, libraryRuntimeRequired, handleCancelDanmakuTask(cfg, options))
	r.DELETE("/api/danmaku/:bvid", authRequired, libraryRuntimeRequired, writableRequired, handleDeleteDanmaku(cfg, options))
	r.DELETE("/api/media/:id/danmaku-match", authRequired, libraryRuntimeRequired, writableRequired, handleRemoveDanmakuMatch(cfg, options))
	r.GET("/api/media/:id/danmaku", authRequired, libraryRuntimeRequired, handleMediaDanmaku(cfg, options))

	media := r.Group("/api/media", authRequired, libraryRuntimeRequired)
	{
		media.GET("/memories", handleMemories(cfg, registrar))
		media.POST("/memories", handleMemories(cfg, registrar))
		media.DELETE("/memories", handleMemories(cfg, registrar))
		media.GET("/albums", handleListAlbumsMedia(cfg, registrar))
		media.POST("/albums", writableRequired, handleCreateAlbumMedia(cfg, registrar))
		media.POST("/folders", writableRequired, handleCreateFolderMedia(cfg, registrar))
		media.GET("/albums/:id/detail", handleGetAlbumDetail(cfg, registrar))
		media.GET("/albums/:id/download", handleDownloadAlbumMedia(cfg, registrar))
		media.GET("/albums/:id/locate", handleLocateAlbumMedia(cfg, registrar))
		media.GET("/albums/:id/before", handleListAlbumMediaBefore(cfg, registrar))
		media.GET("/albums/:id", handleListAlbumMedia(cfg, registrar))
		media.POST("/albums/:id/reveal", adminRequired, handleRevealAlbumInFinder(cfg, registrar))
		media.POST("/albums/:id", writableRequired, handleAddMediaToAlbum(cfg, registrar))
		media.POST("/albums/:id/batch", writableRequired, handleAddMediaBatchToAlbum(cfg, registrar))
		media.PUT("/albums/:id", writableRequired, handleUpdateAlbumMedia(cfg, registrar))
		media.DELETE("/albums/:id", writableRequired, handleDeleteAlbumMedia(cfg, registrar))
		media.DELETE("/albums/:id/:mediaId", writableRequired, handleRemoveMediaFromAlbum(cfg, registrar))
		media.GET("/shares", adminRequired, handleListSharesMedia(cfg, registrar))
		media.POST("/shares", writableRequired, handleCreateShareMedia(cfg, registrar))
		media.DELETE("/shares/:id", writableRequired, handleDeleteShareMedia(cfg, registrar))
		media.GET("", handleListMedia(cfg, registrar))
		media.GET("/timeline/before", handleListTimelineMediaBefore(cfg, registrar))
		media.GET("/timeline/locate", handleLocateTimelineMedia(cfg, registrar))
		media.GET("/search", handleSearchMedia(cfg, registrar))
		randomAlbum := newRandomAlbumSession()
		media.GET("/random", handleListRandomMedia(cfg, registrar, randomAlbum.seed))
		media.GET("/random/position", randomAlbum.handlePosition(cfg, registrar))
		media.PUT("/random/position", randomAlbum.handlePosition(cfg, registrar))
		media.POST("/thumbnails/warm", handleWarmVisibleThumbnails(cfg, registrar))
		media.POST("/:id/thumbnail/refresh", adminRequired, handleRefreshVideoThumbnail(cfg, registrar))
		media.POST("/:id/playback-error", handleReportPlaybackError(cfg, registrar))
		media.GET("/favorites", handleListFavoriteMedia(cfg, registrar))
		media.GET("/trash", handleListTrashMedia(cfg, registrar))
		media.GET("/trash/albums", handleListTrashAlbums(cfg, registrar))
		media.POST("/trash/albums/:groupID/restore", writableRequired, handleRestoreTrashAlbum(cfg, registrar))
		media.DELETE("/trash/albums/:groupID", writableRequired, handleHardDeleteTrashAlbum(cfg, registrar))
		media.GET("/:id/albums", handleListMediaAlbums(cfg, registrar))
		media.GET("/:id/soundtracks", handleVideoSoundtracks(cfg, registrar, false))
		media.POST("/:id/soundtracks", handleVideoSoundtracks(cfg, registrar, true))
		media.GET("/:id/subtitles", handleVideoSubtitles(cfg, registrar, false))
		media.POST("/:id/subtitles", handleVideoSubtitles(cfg, registrar, true))
		media.GET("/:id/playback", handleGetVideoPlaybackPreference(cfg, registrar))
		media.PUT("/:id/playback", handleSaveVideoPlaybackPreference(cfg, registrar))
		media.POST("/:id/playback-cache", writableRequired, handleBuildBrowserPlaybackCache(cfg, registrar))
		media.DELETE("/:id/playback-cache", writableRequired, handleDeleteMediaPlaybackCache(cfg, registrar))
		media.PATCH("/:id/rename", writableRequired, handleRenameMedia(cfg, registrar))
		media.POST("/move", writableRequired, handleMoveMediaToFolder(cfg, registrar))
		media.GET("/:id", handleGetMedia(cfg, registrar))
		media.GET("/:id/download", handleDownloadMedia(cfg, registrar))
		media.POST("/:id/play", adminRequired, handlePlayMediaWithSystemPlayer(cfg, registrar))
		media.POST("/:id/reveal", adminRequired, handleRevealMediaInFinder(cfg, registrar))
		media.POST("/download", handleDownloadMediaBatch(cfg, registrar))
		media.POST("/:id/restore", writableRequired, handleRestoreMedia(cfg, registrar))
		media.PUT("/:id/favorite", writableRequired, handleSetMediaFavorite(cfg, registrar))
		media.DELETE("/:id", writableRequired, handleDeleteMedia(cfg, registrar))
		media.DELETE("/trash", writableRequired, handleEmptyTrashMedia(cfg, registrar))
		media.DELETE("/trash/:id", writableRequired, handleHardDeleteMedia(cfg, registrar))
		media.POST("/upload", writableRequired, handleUploadPlaceholder(cfg, registrar))
	}

	r.GET("/media/files/:uuid", authRequired, libraryRuntimeRequired, handleServeMediaFile(cfg, registrar))
	r.GET("/media/playback/:uuid", authRequired, libraryRuntimeRequired, handleServeBrowserPlaybackFile(cfg, registrar))
	r.GET("/media/subtitles/:uuid", authRequired, libraryRuntimeRequired, handleServeSubtitleFile(cfg, registrar))
	r.GET("/media/photos/:uuid", authRequired, libraryRuntimeRequired, handleServePhotoFile(cfg, registrar))
	r.GET("/media/thumbnails/:uuid", authRequired, libraryRuntimeRequired, handleServeThumbnailFile(cfg, registrar))
	r.GET("/media/posters/:uuid", authRequired, libraryRuntimeRequired, handleServePoster(cfg, registrar))
	r.GET("/media/s/:token/:uuid", handleServeSharedMediaFile(cfg, registrar))
	r.GET("/api/s/:token", handleGetShareByToken(cfg, registrar))
	r.GET("/api/s/:token/photos", handleGetSharedAlbumMedia(cfg, registrar))
	r.GET("/s/:token/download", handleDownloadSharedMedia(cfg, registrar))
	r.GET("/s/:token", handleSharePage(staticFS))

	r.NoRoute(func(c *gin.Context) {
		c.JSON(http.StatusNotFound, gin.H{"error": "接口不存在"})
	})
	r.NoMethod(func(c *gin.Context) {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "不支持的请求方法"})
	})

	return r
}

func handleRefreshVideoThumbnail(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid media id"})
			return
		}
		activeRegistrar := requestRegistrar(c, registrar)
		if activeRegistrar == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "media service unavailable"})
			return
		}
		refresher, ok := activeRegistrar.(interface {
			RefreshVideoThumbnail(int64, int64) (int64, error)
		})
		if !ok {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "video thumbnail refresh is unavailable"})
			return
		}
		userID, err := currentLibraryUserID(c, requestConfig(c, cfg))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		version, err := refresher.RefreshVideoThumbnail(id, userID)
		if err != nil {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
			return
		}
		photo, err := activeRegistrar.GetPhoto(id, userID)
		if err != nil || photo == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "refreshed thumbnail could not be mapped"})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"uuid":          photo.UUID,
			"version":       version,
			"thumbnail_url": fmt.Sprintf("/media/thumbnails/%s?v=%d", url.PathEscape(photo.UUID), version),
		})
		thumbnailPathCache.Range(func(key, value any) bool {
			for _, candidate := range activeRegistrar.ThumbnailCandidates(photo) {
				if path, ok := value.(string); ok && filepath.Clean(path) == filepath.Clean(candidate) {
					thumbnailPathCache.Delete(key)
					break
				}
			}
			return true
		})
	}
}

func compactGinLogger() gin.HandlerFunc {
	return gin.LoggerWithFormatter(func(p gin.LogFormatterParams) string {
		if shouldSuppressCompactLog(p.Method, p.Path) {
			return ""
		}
		path := compactLogPath(p.Path)
		timeText := p.TimeStamp.Format("15:04:05")
		statusText := fmt.Sprintf("%3d", p.StatusCode)
		methodText := fmt.Sprintf("%-6s", p.Method)
		latencyText := compactLogLatency(p.Latency)
		if p.IsOutputColor() {
			prefixPlain := fmt.Sprintf("%s %s %s %s", timeText, statusText, strings.TrimSpace(methodText), path)
			padding := compactLogLatencyPadding(prefixPlain, latencyText)
			line := fmt.Sprintf("%s %s%s%s %s%s%s %s%s%s",
				timeText,
				p.StatusCodeColor(),
				statusText,
				p.ResetColor(),
				p.MethodColor(),
				methodText,
				p.ResetColor(),
				path,
				padding,
				latencyText,
			)
			if p.ErrorMessage != "" {
				line += " | " + strings.TrimSpace(p.ErrorMessage)
			}
			return line + "\n"
		}
		prefixPlain := fmt.Sprintf("%s %s %s %s", timeText, statusText, strings.TrimSpace(methodText), path)
		padding := compactLogLatencyPadding(prefixPlain, latencyText)
		line := fmt.Sprintf("%s %s %s %s%s%s",
			timeText,
			statusText,
			methodText,
			path,
			padding,
			latencyText,
		)
		if p.ErrorMessage != "" {
			line += " | " + strings.TrimSpace(p.ErrorMessage)
		}
		return line + "\n"
	})
}

func shouldSuppressCompactLog(method, path string) bool {
	if strings.TrimSpace(strings.ToUpper(method)) != http.MethodGet {
		return false
	}
	switch strings.TrimSpace(path) {
	case "/api/library-build/status",
		"/api/settings/libraries/build-all",
		"/api/settings/libraries/thumbnails/build-all",
		"/api/settings/thumbnails/build",
		"/api/settings/video-thumbnails/refresh",
		"/api/settings/playback-cache/build",
		"/api/setup/state":
		return true
	default:
		return false
	}
}

func compactLogPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return "/"
	}
	const maxLen = 46
	if len(path) <= maxLen {
		return path
	}
	const head = 28
	const tail = maxLen - head - 3
	return path[:head] + "..." + path[len(path)-tail:]
}

func compactLogLatency(latency time.Duration) string {
	switch {
	case latency >= time.Second:
		return fmt.Sprintf("%.2fs", latency.Seconds())
	case latency >= time.Millisecond:
		return fmt.Sprintf("%.1fms", float64(latency)/float64(time.Millisecond))
	case latency >= time.Microsecond:
		return fmt.Sprintf("%dus", latency.Microseconds())
	default:
		return fmt.Sprintf("%dns", latency.Nanoseconds())
	}
}

func compactLogLatencyPadding(prefix, latency string) string {
	const targetWidth = 96
	padding := targetWidth - len(prefix) - len(latency)
	if padding < 2 {
		padding = 2
	}
	return strings.Repeat(" ", padding)
}

func buildStaticHandler(staticFS fs.FS) http.Handler {
	if staticFS != nil {
		sub, err := fs.Sub(staticFS, "web/static")
		if err == nil {
			return http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
		}
	}
	return http.StripPrefix("/static/", http.FileServer(http.Dir("web/static")))
}

func buildPagesHandler(staticFS fs.FS) http.Handler {
	if staticFS != nil {
		sub, err := fs.Sub(staticFS, "web/pages")
		if err == nil {
			return http.StripPrefix("/pages/", http.FileServer(http.FS(sub)))
		}
	}
	return http.StripPrefix("/pages/", http.FileServer(http.Dir("web/pages")))
}

func pageSessionIDFromHeader(c *gin.Context) string {
	if c == nil {
		return ""
	}
	if sessionID := strings.TrimSpace(c.GetHeader(pageSessionHeader)); sessionID != "" {
		return sessionID
	}
	return strings.TrimSpace(c.Query(pageSessionQuery))
}

func currentPageSessionID(c *gin.Context) string {
	value, _ := c.Get(string(pageSessionContextKey))
	sessionID, _ := value.(string)
	return strings.TrimSpace(sessionID)
}

func requestConfig(c *gin.Context, fallback *config.Config) *config.Config {
	if c != nil {
		if value, ok := c.Get(string(requestConfigContextKey)); ok {
			if cfg, ok := value.(*config.Config); ok && cfg != nil {
				return cfg
			}
		}
	}
	return fallback
}

func requestRegistrar(c *gin.Context, fallback videoRegistrar) videoRegistrar {
	if c != nil {
		if value, ok := c.Get(string(requestRegistrarContextKey)); ok {
			if registrar, ok := value.(videoRegistrar); ok && registrar != nil {
				return registrar
			}
		}
	}
	return fallback
}

func writeStructuredAuthError(c *gin.Context, status int, reason string, message string) {
	payload := gin.H{
		"error":  message,
		"reason": strings.TrimSpace(reason),
	}
	switch strings.TrimSpace(reason) {
	case "duplicate_page_session", "user_already_online":
		payload["error_key"] = "pages.login.reasons.duplicate"
	case "session_missing", "session_expired":
		payload["error_key"] = "pages.login.reasons.expired"
	case "no_accessible_library":
		payload["error_key"] = "pages.login.reasons.noLibrary"
	}
	c.JSON(status, payload)
}

func writeAuthError(c *gin.Context, status int, key, message string) {
	c.JSON(status, gin.H{"error": message, "error_key": key})
}

func findAccessibleLibraryForLogin(cfg *config.Config, lockStore *sessionlock.Store, username, role, pageSessionID string, profile *config.Profile) (config.Library, bool, error) {
	if cfg == nil {
		return config.Library{}, false, nil
	}
	visible := cfg.VisibleLibrariesForUser(username)
	if len(visible) == 0 {
		return config.Library{}, false, nil
	}
	startIndex := 0
	if profile != nil {
		if current, ok := cfg.ResolveUserLibrarySelection(username, profile.ActiveLibraryID, profile.StoragePath); ok {
			for index, library := range visible {
				if strings.TrimSpace(library.ID) == strings.TrimSpace(current.ID) {
					startIndex = index
					break
				}
			}
		}
	}
	for offset := 0; offset < len(visible); offset++ {
		library := visible[(startIndex+offset)%len(visible)]
		status := strings.TrimSpace(library.Status)
		if status == "" {
			status = config.DetectLibraryStatus(library.Path)
		}
		if status == config.LibraryStatusMissing {
			continue
		}
		occupied, leaseErr := sqlite.PortableLibraryOccupied(filepath.Join(config.LibraryDataRoot(library.Path), "metadata.sqlite"))
		if leaseErr != nil && !occupied {
			return config.Library{}, false, leaseErr
		}
		if occupied {
			continue
		}
		if lockStore == nil {
			return library, true, nil
		}
		conflict, err := lockStore.LockedByOther(library.ID, username, role, pageSessionID, "browse")
		if err != nil {
			return config.Library{}, false, err
		}
		if conflict == nil {
			return library, true, nil
		}
	}
	return config.Library{}, false, nil
}

func handleLogin(cfg *config.Config, options RouterOptions) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req authLoginRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeAuthError(c, http.StatusBadRequest, "pages.login.errors.invalidRequest", "无效的请求体")
			return
		}
		verifyCfg := &config.Config{Users: cfg.Users}
		user, err := config.VerifyPassword(verifyCfg, req.Username, req.Password)
		if err != nil {
			writeAuthError(c, http.StatusUnauthorized, "pages.login.errors.invalidCredentials", "用户名或密码错误")
			return
		}
		pageSessionID := pageSessionIDFromHeader(c)
		if options.PageSessions != nil && pageSessionID == "" {
			writeStructuredAuthError(c, http.StatusUnauthorized, "session_missing", "页面会话已失效，请刷新后重试")
			return
		}
		if config.UserIsRoot(user) {
			writeAuthError(c, http.StatusForbidden, "pages.login.errors.rootConsoleOnly", "root 仅可通过 ./EchoGallery root 进入控制台")
			return
		}
		role := config.NormalizeUserRole(user.Role)
		if role == config.UserRoleVisitor && len(cfg.VisibleLibrariesForUser(user.Username)) == 0 {
			writeStructuredAuthError(c, http.StatusForbidden, "no_accessible_library", "当前访客账号尚未获得资源库授权，请联系 root 开通后再登录")
			return
		}
		if options.PageSessions != nil {
			if _, err := options.PageSessions.Register(user.Username, pageSessionID); err != nil {
				if _, ok := err.(*pagesession.ConflictError); ok {
					writeStructuredAuthError(c, http.StatusUnauthorized, "user_already_online", "当前用户已在其他页面登录，请先关闭原页面")
					return
				}
				writeAuthError(c, http.StatusInternalServerError, "pages.login.errors.sessionRegisterFailed", "页面会话登记失败")
				return
			}
		}
		profile, err := config.EnsureProfile(cfg, user.Username)
		if err != nil {
			writeAuthError(c, http.StatusInternalServerError, "pages.login.errors.profileLoadFailed", "加载用户配置失败")
			return
		}
		library, ok, err := findAccessibleLibraryForLogin(cfg, options.LockStore, user.Username, role, pageSessionID, profile)
		if err != nil {
			writeAuthError(c, http.StatusInternalServerError, "pages.login.errors.libraryCheckFailed", "检查资源库占用失败")
			return
		}
		if !ok {
			if options.PageSessions != nil {
				_ = options.PageSessions.Release(user.Username, pageSessionID)
			}
			writeStructuredAuthError(c, http.StatusForbidden, "no_accessible_library", "当前没有可进入的资源库，请稍后再试")
			return
		}
		if profile == nil {
			profile = config.NewUserProfileTemplate(cfg)
		}
		if strings.TrimSpace(profile.ActiveLibraryID) != strings.TrimSpace(library.ID) || config.NormalizeStoragePath(profile.StoragePath) != config.NormalizeStoragePath(library.Path) {
			profile.ActiveLibraryID = library.ID
			profile.StoragePath = library.Path
			if err := config.SaveProfile(cfg, user.Username, profile); err != nil {
				if options.PageSessions != nil {
					_ = options.PageSessions.Release(user.Username, pageSessionID)
				}
				writeAuthError(c, http.StatusInternalServerError, "pages.login.errors.librarySaveFailed", "保存登录资源库失败")
				return
			}
		}
		token, err := generateAuthToken(cfg.JWTSecret, user.Username)
		if err != nil {
			if options.PageSessions != nil {
				_ = options.PageSessions.Release(user.Username, pageSessionID)
			}
			writeAuthError(c, http.StatusInternalServerError, "pages.login.errors.tokenGenerationFailed", "生成令牌失败")
			return
		}
		setAuthCookie(c.Writer, cfg, token)
		c.JSON(http.StatusOK, gin.H{
			"message":           "登录成功",
			"message_key":       "pages.login.messages.loginSuccess",
			"active_library_id": library.ID,
		})
	}
}

func handleRegister(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req authRegisterRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeAuthError(c, http.StatusBadRequest, "pages.register.errors.invalidRequest", "无效的请求体")
			return
		}
		req.Username = strings.TrimSpace(req.Username)
		role := strings.ToLower(strings.TrimSpace(req.Role))
		if role == "" {
			role = config.UserRoleVisitor
		}
		if role != config.UserRoleVisitor && role != config.UserRoleAdmin {
			writeAuthError(c, http.StatusBadRequest, "pages.register.errors.invalidRole", "无效的用户角色")
			return
		}
		if strings.EqualFold(req.Username, "root") {
			writeAuthError(c, http.StatusBadRequest, "pages.register.errors.reservedUsername", "root 用户名已保留")
			return
		}
		if req.Password != req.ConfirmPassword {
			writeAuthError(c, http.StatusBadRequest, "pages.register.errors.passwordMismatch", "两次输入的密码不一致")
			return
		}
		if role == config.UserRoleAdmin && config.HasAdminUser(cfg) {
			verifyCfg := &config.Config{Users: cfg.Users}
			adminUser, err := config.VerifyPassword(verifyCfg, req.AdminUsername, req.AdminPassword)
			if err != nil || !config.UserIsAdmin(adminUser) {
				writeAuthError(c, http.StatusForbidden, "pages.register.errors.adminAuthorizationRequired", "创建管理员账户需要现有管理员授权")
				return
			}
		}
		if _, err := config.RegisterUser(cfg, req.Username, req.Password, role); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		message := "访客账号创建成功，请登录后继续"
		if role == config.UserRoleAdmin {
			message = "管理员账号创建成功，请登录后继续"
		}
		c.JSON(http.StatusOK, gin.H{"message": message})
	}
}

func handleLogout(cfg *config.Config, options RouterOptions) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := options.RuntimeProvider.SyncBeforeRelease(options.LockStore, pageSessionIDFromHeader(c), ""); err != nil {
			_ = c.Error(err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "资源库同步失败，暂未释放占用，请重试"})
			return
		}
		if options.PageSessions != nil {
			if cookie, err := readAuthCookie(c, cfg); err == nil {
				if username, err := parseToken(cfg.JWTSecret, cookie); err == nil {
					_ = options.PageSessions.Release(username, pageSessionIDFromHeader(c))
				}
			}
		}
		if options.LockStore != nil {
			_ = options.LockStore.ReleaseScopeForSessionExcept(pageSessionIDFromHeader(c), "browse", "")
			_ = options.LockStore.ReleaseSession(pageSessionIDFromHeader(c))
		}
		clearAuthCookies(c.Writer, cfg)
		options.RuntimeProvider.rememberSession(pageSessionIDFromHeader(c), "")
		c.JSON(http.StatusOK, gin.H{"message": "已退出登录"})
	}
}

func handlePageSessionPing(cfg *config.Config, options RouterOptions) gin.HandlerFunc {
	return func(c *gin.Context) {
		if options.PageSessions == nil {
			c.JSON(http.StatusOK, gin.H{"ok": true})
			return
		}
		sessionID := currentPageSessionID(c)
		username := currentUsername(c)
		if sessionID == "" || username == "" {
			writeStructuredAuthError(c, http.StatusUnauthorized, "session_missing", "页面会话已失效，请刷新后重试")
			return
		}
		if _, err := options.PageSessions.Register(username, sessionID); err != nil {
			if _, ok := err.(*pagesession.ConflictError); ok {
				writeStructuredAuthError(c, http.StatusUnauthorized, "duplicate_page_session", "当前页面已失效，请返回登录")
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "刷新页面会话失败"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

func handlePageSessionRelease(cfg *config.Config, options RouterOptions) gin.HandlerFunc {
	return func(c *gin.Context) {
		sessionID := pageSessionIDFromHeader(c)
		if err := options.RuntimeProvider.SyncBeforeRelease(options.LockStore, sessionID, ""); err != nil {
			_ = c.Error(err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "资源库同步失败，暂未释放占用，请重试"})
			return
		}
		username := currentUsername(c)
		if options.PageSessions != nil && sessionID != "" {
			if username != "" {
				_ = options.PageSessions.Release(username, sessionID)
			} else {
				_ = options.PageSessions.ReleaseSession(sessionID)
			}
		}
		if options.LockStore != nil && sessionID != "" {
			_ = options.LockStore.ReleaseSession(sessionID)
		}
		options.RuntimeProvider.rememberSession(sessionID, "")
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

func generateAuthToken(secret, username string) (string, error) {
	claims := Claims{Username: username, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(7 * 24 * time.Hour)), IssuedAt: jwt.NewNumericDate(time.Now())}}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(secret))
}

func handleGetMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		photo, err := registrar.GetPhoto(id, userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if photo == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "照片/视频不存在"})
			return
		}
		enrichPhotoThumbnailFields(registrar, photo)
		c.JSON(http.StatusOK, photo)
	}
}

func handleDownloadMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		photo, err := registrar.GetPhoto(id, userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if photo == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "照片/视频不存在"})
			return
		}

		c.Header("Content-Type", photo.MimeType)
		c.Header("Content-Disposition", contentDispositionAttachment(photo.OriginalName))
		c.File(registrar.MediaPath(photo))
	}
}

func handleRevealMediaInFinder(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		if err := registrar.RevealInFinder(id, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "已在文件管理器中定位"})
	}
}

func handleRevealAlbumInFinder(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册 ID 无效"})
			return
		}
		if err := registrar.RevealAlbumInFinder(id, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "已在文件管理器中定位"})
	}
}

func handlePlayMediaWithSystemPlayer(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		if err := registrar.PlayWithSystemPlayer(id, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "已使用系统播放器打开"})
	}
}

func handleDeleteMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		if err := registrar.DeletePhoto(id, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "已移入回收站"})
	}
}

func handleRestoreMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		if err := registrar.RestorePhoto(id, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "恢复成功"})
	}
}

func handleListTrashMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		page, err := registrar.GetTrash(storage.ListPhotosParams{
			UserID:    userID,
			Cursor:    c.Query("cursor"),
			Limit:     mediaPageLimit(c),
			MediaKind: mediaSearchKind(c),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, enrichPhotoPageThumbnailFields(registrar, page))
	}
}

func handleListTrashAlbums(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albums, err := registrar.GetTrashAlbums(userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"albums": albums})
	}
}

func handleRestoreTrashAlbum(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		groupID := strings.TrimSpace(c.Param("groupID"))
		if groupID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "文件夹回收站批次无效"})
			return
		}
		if err := registrar.RestoreFolderAlbum(groupID, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "文件夹及其内容已恢复"})
	}
}

func handleHardDeleteTrashAlbum(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		groupID := strings.TrimSpace(c.Param("groupID"))
		if groupID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "文件夹回收站批次无效"})
			return
		}
		if err := registrar.PermanentlyDeleteFolderAlbum(groupID, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "文件夹及其内容已永久删除"})
	}
}

func handleListFavoriteMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		list := registrar.GetFavorites
		if c.Query("echo_frame") == "1" {
			list = registrar.GetTimeline
		}
		page, err := list(storage.ListPhotosParams{
			UserID:       userID,
			Reverse:      mediaPageReverse(c),
			OnlyFavorite: true,
			SkipTotal:    strings.TrimSpace(c.Query("cursor")) != "",
			Cursor:       c.Query("cursor"),
			Limit:        mediaPageLimit(c),
			MediaKind:    mediaSearchKind(c),
			Sort:         c.Query("sort"),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, enrichPhotoPageThumbnailFields(registrar, page))
	}
}

func handleSetMediaFavorite(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		var req favoriteRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求体"})
			return
		}
		if req.SuperFavorite {
			req.Favorite = true
		}
		if err := registrar.SetPhotoFavorite(id, userID, req.Favorite, req.SuperFavorite); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		message := "已取消收藏"
		if req.SuperFavorite {
			message = "已加入特别喜欢"
		} else if req.Favorite {
			message = "已加入个人收藏"
		}
		c.JSON(http.StatusOK, gin.H{"message": message})
	}
}

func handleGetVideoPlaybackPreference(cfg *config.Config, registrar interface{}) gin.HandlerFunc {
	type playbackGetter interface {
		GetVideoPlaybackPreference(photoID int64, userID int64) (*storage.VideoPlaybackPreference, error)
	}
	return func(c *gin.Context) {
		scopedRegistrar := requestRegistrar(c, nil)
		if scopedRegistrar == nil {
			if fallback, ok := registrar.(videoRegistrar); ok {
				scopedRegistrar = fallback
			}
		}
		getter, ok := any(scopedRegistrar).(playbackGetter)
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "视频播放偏好服务未配置"})
			return
		}
		libraryUserID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		pref, err := getter.GetVideoPlaybackPreference(id, libraryUserID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if pref == nil {
			c.JSON(http.StatusOK, (*storage.VideoPlaybackPreference)(nil))
			return
		}
		resp := *pref
		resp.Bookmarks = append([]storage.VideoPlaybackBookmark(nil), pref.Bookmarks...)
		c.JSON(http.StatusOK, &resp)
	}
}

func handleSaveVideoPlaybackPreference(cfg *config.Config, registrar interface{}) gin.HandlerFunc {
	type playbackSaver interface {
		GetVideoPlaybackPreference(photoID int64, userID int64) (*storage.VideoPlaybackPreference, error)
		SaveVideoPlaybackPreference(photoID int64, userID int64, volume float64, muted bool, resumeTime int64, bookmarks []storage.VideoPlaybackBookmark, audioTrack ...*storage.VideoAudioTrackPreference) (*storage.VideoPlaybackPreference, error)
	}
	return func(c *gin.Context) {
		scopedRegistrar := requestRegistrar(c, nil)
		if scopedRegistrar == nil {
			if fallback, ok := registrar.(videoRegistrar); ok {
				scopedRegistrar = fallback
			}
		}
		saver, ok := any(scopedRegistrar).(playbackSaver)
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "视频播放偏好服务未配置"})
			return
		}
		libraryUserID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		var req videoPlaybackPreferenceRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求体"})
			return
		}
		if (req.Bookmarks != nil || req.BookBookmark != nil) && currentUserRole(cfg, currentUsername(c)) != config.UserRoleAdmin {
			c.JSON(http.StatusForbidden, gin.H{"error": "访客用户无权执行此操作"})
			return
		}
		if req.BookBookmark != nil {
			bookSaver, ok := any(scopedRegistrar).(interface {
				SaveBookBookmark(photoID, userID int64, bookmark storage.VideoPlaybackBookmark) error
			})
			if !ok {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "book bookmark service is unavailable"})
				return
			}
			bookmark := storage.VideoPlaybackBookmark{
				Slot: req.BookBookmark.Slot,
				Page: *req.BookBookmark.Page,
				Name: req.BookBookmark.Name,
			}
			if err := bookSaver.SaveBookBookmark(id, libraryUserID, bookmark); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.Status(http.StatusNoContent)
			return
		}
		if req.ReadingPage != nil {
			bookSaver, ok := any(scopedRegistrar).(interface {
				SaveBookReadingPage(photoID, userID int64, page int) error
			})
			if !ok {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "书籍阅读进度服务未配置"})
				return
			}
			if err := bookSaver.SaveBookReadingPage(id, libraryUserID, *req.ReadingPage); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, gin.H{"photo_id": id, "reading_page": *req.ReadingPage})
			return
		}
		volume := 1.0
		muted := false
		resumeTime := int64(0)
		var bookmarks []storage.VideoPlaybackBookmark
		if existing, err := saver.GetVideoPlaybackPreference(id, libraryUserID); err == nil && existing != nil {
			volume = existing.Volume
			muted = existing.Muted
			resumeTime = existing.ResumeTime
			bookmarks = append([]storage.VideoPlaybackBookmark(nil), existing.Bookmarks...)
		}
		if req.Volume != nil {
			volume = *req.Volume
		}
		if req.Muted != nil {
			muted = *req.Muted
		}
		if req.ResumeTime != nil {
			resumeTime = *req.ResumeTime
		}
		if req.Bookmarks != nil {
			bookmarks = append([]storage.VideoPlaybackBookmark(nil), (*req.Bookmarks)...)
		}
		pref, err := saver.SaveVideoPlaybackPreference(id, libraryUserID, volume, muted, resumeTime, bookmarks, req.AudioTrack)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		resp := &storage.VideoPlaybackPreference{PhotoID: id}
		if pref != nil {
			*resp = *pref
			resp.Bookmarks = append([]storage.VideoPlaybackBookmark(nil), pref.Bookmarks...)
		}
		c.JSON(http.StatusOK, resp)
	}
}

func handleListAlbumMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albumID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || albumID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册ID 无效"})
			return
		}
		page, err := registrar.GetAlbumMedia(storage.ListAlbumPhotosParams{
			AlbumID:   albumID,
			UserID:    userID,
			Cursor:    c.Query("cursor"),
			Limit:     mediaPageLimit(c),
			MediaKind: mediaSearchKind(c),
			Sort:      albumMediaSort(c),
		})
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, enrichPhotoPageThumbnailFields(registrar, page))
	}
}

func handleLocateAlbumMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albumID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || albumID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册ID 无效"})
			return
		}
		photoID, err := strconv.ParseInt(strings.TrimSpace(c.Query("id")), 10, 64)
		if err != nil || photoID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "媒体ID 无效"})
			return
		}
		limit := mediaPageLimit(c)
		if limit <= 0 {
			limit = 30
		}
		result, err := registrar.LocateAlbumWindow(storage.LocateAlbumParams{
			AlbumID:   albumID,
			UserID:    userID,
			PhotoID:   photoID,
			Limit:     limit,
			MediaKind: mediaSearchKind(c),
			Sort:      albumMediaSort(c),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if result == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "媒体不存在"})
			return
		}
		page := &storage.PhotoPage{Photos: result.Photos}
		page = enrichPhotoPageThumbnailFields(registrar, page)
		result.Photos = page.Photos
		c.JSON(http.StatusOK, result)
	}
}

func handleListAlbumMediaBefore(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albumID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || albumID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册ID 无效"})
			return
		}
		photoID, err := strconv.ParseInt(strings.TrimSpace(c.Query("id")), 10, 64)
		if err != nil || photoID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "媒体ID 无效"})
			return
		}
		page, err := registrar.GetAlbumBefore(storage.LocateAlbumParams{
			AlbumID:   albumID,
			UserID:    userID,
			PhotoID:   photoID,
			Limit:     mediaPageLimit(c),
			MediaKind: mediaSearchKind(c),
			Sort:      albumMediaSort(c),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, enrichPhotoPageThumbnailFields(registrar, page))
	}
}

func albumMediaSort(c *gin.Context) string {
	raw := strings.TrimSpace(strings.ToLower(c.Query("sort")))
	switch raw {
	case "name", "media_name", "filename":
		return "name"
	case "size", "file_size":
		return "size"
	case "timeline", "time_desc", "date_desc", "desc":
		return "timeline_desc"
	case "timeline_asc", "time_asc", "date_asc", "asc":
		return "timeline_asc"
	default:
		return "timeline_desc"
	}
}

func handleAddMediaToAlbum(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albumID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || albumID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册ID 无效"})
			return
		}

		var req albumMediaRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求体"})
			return
		}
		mediaID := req.MediaID
		if mediaID <= 0 {
			mediaID = req.PhotoID
		}
		if mediaID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "media_id 不能为空"})
			return
		}
		if err := registrar.AddPhoto(albumID, mediaID, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "已添加到相册"})
	}
}

func handleAddMediaBatchToAlbum(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albumID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || albumID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册ID 无效"})
			return
		}
		var req albumMediaBatchRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求体"})
			return
		}
		ids := make([]int64, 0, len(req.MediaIDs))
		seen := make(map[int64]struct{}, len(req.MediaIDs))
		for _, id := range req.MediaIDs {
			if id <= 0 {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "media_ids 不能为空"})
			return
		}
		if batcher, ok := registrar.(interface {
			AddPhotosToAlbum(albumID int64, mediaIDs []int64, userID int64) error
		}); ok {
			if err := batcher.AddPhotosToAlbum(albumID, ids, userID); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, gin.H{"added": len(ids), "failed": 0})
			return
		}
		added, failed := 0, 0
		for _, id := range ids {
			if err := registrar.AddPhoto(albumID, id, userID); err != nil {
				failed++
				continue
			}
			added++
		}
		c.JSON(http.StatusOK, gin.H{"added": added, "failed": failed})
	}
}

func handleRemoveMediaFromAlbum(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albumID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || albumID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册ID 无效"})
			return
		}
		mediaID, err := strconv.ParseInt(c.Param("mediaId"), 10, 64)
		if err != nil || mediaID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		if err := registrar.RemovePhoto(albumID, mediaID, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "已从相册移除"})
	}
}

func handleGetAlbumDetail(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albumID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || albumID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册ID 无效"})
			return
		}
		album, err := registrar.GetAlbum(albumID, userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if album == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "相册不存在"})
			return
		}
		c.JSON(http.StatusOK, album)
	}
}

func handleListAlbumsMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albums, err := registrar.ListAlbums(userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, albums)
	}
}

func handleListMediaAlbums(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		mediaID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || mediaID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		albums, err := registrar.ListAlbumsForPhoto(mediaID, userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, albums)
	}
}

func handleCreateAlbumMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		var req albumRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求体"})
			return
		}
		if req.DuplicateSmartAlbumID != 0 {
			duplicator, ok := registrar.(interface {
				DuplicateSmartAlbum(ctx context.Context, id int64, name, description string, userID int64) (*storage.Album, error)
			})
			if !ok {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "当前媒体服务不支持复制智能相册"})
				return
			}
			album, err := duplicator.DuplicateSmartAlbum(c.Request.Context(), req.DuplicateSmartAlbumID, req.Name, req.Description, userID)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusCreated, album)
			return
		}
		if req.SourceKind == "smart" {
			smartRegistrar, ok := registrar.(interface {
				CreateSmartAlbum(name, description, matchMode string, rules []storage.SmartAlbumRule, userID int64) (*storage.Album, error)
			})
			if !ok {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "当前媒体服务不支持智能相册"})
				return
			}
			album, err := smartRegistrar.CreateSmartAlbum(req.Name, req.Description, req.SmartMatchMode, req.SmartRules, userID)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusCreated, album)
			return
		}
		album, err := registrar.CreateAlbum(req.Name, req.Description, userID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusCreated, album)
	}
}

func handleCreateFolderMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		creator, ok := registrar.(interface {
			CreateFolder(name string, userID int64) (*storage.Album, error)
		})
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "当前媒体服务不支持创建文件夹"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求体"})
			return
		}
		album, err := creator.CreateFolder(req.Name, userID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusCreated, album)
	}
}

func handleUpdateAlbumMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albumID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || albumID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册ID 无效"})
			return
		}
		var req albumRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求体"})
			return
		}
		if req.SourceKind == "smart" {
			smartRegistrar, ok := registrar.(interface {
				UpdateSmartAlbum(id int64, name, description, matchMode string, rules []storage.SmartAlbumRule, userID int64) (*storage.Album, error)
			})
			if !ok {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "当前媒体服务不支持智能相册"})
				return
			}
			album, err := smartRegistrar.UpdateSmartAlbum(albumID, req.Name, req.Description, req.SmartMatchMode, req.SmartRules, userID)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, album)
			return
		}
		album, err := registrar.UpdateAlbum(albumID, req.Name, req.Description, req.CoverPhotoID, userID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, album)
	}
}

func handleDeleteAlbumMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albumID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || albumID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册ID 无效"})
			return
		}
		if err := registrar.DeleteAlbum(albumID, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "相册已删除"})
	}
}

func handleListSharesMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		links, err := registrar.ListShares(userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, links)
	}
}

func handleCreateShareMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		var req shareRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求体"})
			return
		}
		link, err := registrar.CreateShare(service.CreateShareInput{
			Type:     req.Type,
			TargetID: req.TargetID,
			UserID:   userID,
		})
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusCreated, link)
	}
}

func handleGetShareByToken(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		link, err := registrar.GetShareByToken(c.Param("token"))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if link == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "分享链接不存在或已过期"})
			return
		}
		resp := shareDetailResponse{ShareLink: link}
		if link.Type == storage.ShareTypePhoto {
			photo, err := registrar.GetPhoto(link.TargetID, link.CreatedBy)
			if err == nil && photo != nil {
				resp.TargetUUID = photo.UUID
				resp.TargetOriginalName = photo.OriginalName
				resp.TargetMediaKind = photo.MediaKind
				resp.TargetMimeType = photo.MimeType
				resp.TargetSize = photo.Size
				resp.TargetWidth = photo.Width
				resp.TargetHeight = photo.Height
				resp.TargetDurationMS = photo.DurationMS
				if photo.MediaKind == storage.MediaKindBook {
					resp.TargetPageCount = photo.PageCount
					resp.TargetEXIF = photo.EXIF
				}
				if !photo.TakenAt.IsZero() {
					resp.TargetTakenAt = photo.TakenAt.Format(time.RFC3339)
				}
			}
		}
		c.JSON(http.StatusOK, resp)
	}
}

func handleGetSharedAlbumMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		link, err := registrar.GetShareByToken(c.Param("token"))
		if err != nil || link == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "分享链接不存在或已过期"})
			return
		}
		if link.Type != storage.ShareTypeAlbum {
			c.JSON(http.StatusBadRequest, gin.H{"error": "当前分享不是相册类型"})
			return
		}
		page, err := registrar.GetAlbumMedia(storage.ListAlbumPhotosParams{
			AlbumID: link.TargetID,
			UserID:  link.CreatedBy,
			Cursor:  c.Query("cursor"),
			Limit:   mediaPageLimit(c),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, enrichPhotoPageThumbnailFields(registrar, page))
	}
}

func handleServePhotoFile(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		uuid := strings.TrimSuffix(c.Param("uuid"), filepath.Ext(c.Param("uuid")))
		photo, err := registrar.GetPhotoByUUIDAny(uuid, userID)
		if err != nil || photo == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "照片/视频不存在"})
			return
		}
		if serveHEIFOriginalPreview(c, registrar, photo) {
			return
		}
		c.File(registrar.MediaPath(photo))
	}
}

func serveHEIFOriginalPreview(c *gin.Context, registrar videoRegistrar, photo *storage.Photo) bool {
	if photo == nil || !(image.IsHEIFMimeType(photo.MimeType) || image.IsHEIFFilename(photo.OriginalName)) {
		return false
	}
	provider, ok := registrar.(interface {
		OriginalPreviewPath(*storage.Photo) string
	})
	if !ok {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "HEIF 原图预览缓存不可用，请安装 FFmpeg 并构建缩略图", "error_key": "api.errors.heifPreviewUnavailable"})
		return true
	}
	path := provider.OriginalPreviewPath(photo)
	if path == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "HEIF 原图预览缓存不可用，请安装 FFmpeg 并构建缩略图", "error_key": "api.errors.heifPreviewUnavailable"})
		return true
	}
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		builder, canBuild := registrar.(interface {
			EnsureHEIFPreview(*storage.Photo) (string, error)
		})
		if !canBuild {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "HEIF 原图预览尚未生成，请安装 FFmpeg 并构建缩略图", "error_key": "api.errors.heifPreviewUnavailable"})
			return true
		}
		generated, buildErr := builder.EnsureHEIFPreview(photo)
		if buildErr != nil || generated == "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "HEIF 原图预览尚未生成，请安装 FFmpeg 并构建缩略图", "error_key": "api.errors.heifPreviewUnavailable"})
			return true
		}
		path = generated
	}
	c.Header("Content-Type", "image/jpeg")
	c.Header("Cache-Control", "private, no-cache")
	c.File(path)
	return true
}

func resolveExistingThumbnailPath(preferredPath string) string {
	if _, err := os.Stat(preferredPath); err == nil {
		return preferredPath
	}
	return ""
}

func resolveExistingThumbnailCandidates(paths ...string) string {
	path, _ := resolveExistingThumbnailCandidate(paths...)
	return path
}

func resolveExistingThumbnailCandidate(paths ...string) (string, os.FileInfo) {
	keyParts := make([]string, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		keyParts = append(keyParts, path)
	}
	if len(keyParts) == 0 {
		return "", nil
	}
	key := strings.Join(keyParts, "\x00")
	if cached, ok := thumbnailPathCache.Load(key); ok {
		if path, ok := cached.(string); ok {
			if info, err := os.Stat(path); err == nil && !info.IsDir() {
				return path, info
			}
		}
		thumbnailPathCache.Delete(key)
	}
	for _, path := range keyParts {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			thumbnailPathCache.Store(key, path)
			return path, info
		}
	}
	return "", nil
}

func thumbnailCandidatePaths(registrar videoRegistrar, photo *storage.Photo) []string {
	if registrar == nil || photo == nil {
		return nil
	}
	return registrar.ThumbnailCandidates(photo)
}

func mediaThumbURLForUUID(uuid string) string {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return ""
	}
	return "/media/thumbnails/" + url.PathEscape(uuid)
}

func enrichPhotoThumbnailFields(registrar videoRegistrar, photo *storage.Photo) {
	if registrar == nil || photo == nil || strings.TrimSpace(photo.UUID) == "" {
		return
	}
	thumbURL := mediaThumbURLForUUID(photo.UUID)
	photo.ThumbnailURL = thumbURL
	thumbPath, thumbInfo := resolveExistingThumbnailCandidate(thumbnailCandidatePaths(registrar, photo)...)
	photo.ThumbnailReady = thumbPath != ""
	if photo.ThumbnailReady && thumbInfo != nil {
		photo.ThumbnailURL += "?v=" + strconv.FormatInt(thumbInfo.ModTime().UnixNano(), 10)
	} else if photo.MediaKind == storage.MediaKindBook {
		photo.ThumbnailURL += "?v=" + image.PDFCoverThumbnailKey
	}
	if photo.ThumbnailReady && (image.IsHEIFMimeType(photo.MimeType) || image.IsHEIFFilename(photo.OriginalName)) {
		provider, ok := registrar.(interface {
			OriginalPreviewPath(*storage.Photo) string
		})
		if !ok || resolveExistingThumbnailPath(provider.OriginalPreviewPath(photo)) == "" {
			photo.ThumbnailReady = false
		}
	}
	if photo.MediaKind == storage.MediaKindVideo {
		photo.PosterURL = photo.ThumbnailURL
		photo.PosterReady = photo.ThumbnailReady
	}
}

func enrichPhotoPageThumbnailFields(registrar videoRegistrar, page *storage.PhotoPage) *storage.PhotoPage {
	if page == nil {
		return page
	}
	for _, photo := range page.Photos {
		enrichPhotoThumbnailFields(registrar, photo)
	}
	return page
}

func setDerivedImageCacheHeaders(c *gin.Context) {
	c.Header("Cache-Control", "public, max-age=31536000, immutable")
}

func generateThumbnailOnDemand(ctx context.Context, cfg *config.Config, registrar videoRegistrar, photo *storage.Photo) (string, error) {
	if photo == nil {
		return "", fmt.Errorf("媒体不存在")
	}
	imagePath := registrar.MediaPath(photo)
	mimeType := photo.MimeType
	if photo.MediaKind != storage.MediaKindVideo && (image.IsHEIFMimeType(mimeType) || image.IsHEIFFilename(photo.OriginalName)) {
		provider, ok := registrar.(interface {
			EnsureHEIFPreview(*storage.Photo) (string, error)
		})
		if !ok {
			return "", fmt.Errorf("HEIF 预览转换不可用，请安装 FFmpeg 并构建缩略图")
		}
		var err error
		imagePath, err = provider.EnsureHEIFPreview(photo)
		if err != nil {
			return "", err
		}
		mimeType = "image/jpeg"
	}
	thumbPath := resolveExistingThumbnailCandidates(thumbnailCandidatePaths(registrar, photo)...)
	if thumbPath != "" {
		return thumbPath, nil
	}
	previewSize := cfg.ThumbnailSize
	preferredThumbPath := registrar.ThumbnailPath(photo)
	if photo.MediaKind == storage.MediaKindBook {
		if err := image.GeneratePDFCoverThumbnail(ctx, imagePath, preferredThumbPath, previewSize); err != nil {
			return "", err
		}
		return resolveExistingThumbnailPath(preferredThumbPath), nil
	}
	if legacyOnly, ok := registrar.(interface{ LegacyThumbnailReadOnly() bool }); ok && legacyOnly.LegacyThumbnailReadOnly() {
		return "", fmt.Errorf("旧版缩略图仅可读取，请从设置页启动缩略图构建")
	}
	if photo.MediaKind == storage.MediaKindVideo {
		if err := media.GeneratePoster(registrar.MediaPath(photo), preferredThumbPath, previewSize); err != nil {
			return "", err
		}
		return resolveExistingThumbnailPath(preferredThumbPath), nil
	}
	file, err := os.Open(imagePath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if err := image.GenerateThumbnail(file, mimeType, preferredThumbPath, previewSize); err != nil {
		return "", err
	}
	return resolveExistingThumbnailPath(preferredThumbPath), nil
}

func handleWarmVisibleThumbnails(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		profile, ok := requestProfile(c, cfg)
		if !ok {
			return
		}
		if !profile.Preferences.WarmEnabled {
			c.JSON(http.StatusOK, gin.H{"queued": 0, "disabled": true})
			return
		}
		registrar := requestRegistrar(c, registrar)
		warmer, ok := registrar.(thumbnailWarmer)
		if !ok {
			c.JSON(http.StatusNotImplemented, gin.H{"error": "缩略图预热不可用"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		var req thumbnailWarmRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求体"})
			return
		}
		queued, err := warmer.WarmThumbnailsByUUIDs(req.UUIDs, userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"queued": queued})
	}
}

func handleServeThumbnailFile(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		uuid := strings.TrimSuffix(c.Param("uuid"), filepath.Ext(c.Param("uuid")))
		photo, err := registrar.GetPhotoByUUIDAny(uuid, userID)
		if err != nil || photo == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "照片/视频不存在"})
			return
		}
		thumbPath := resolveExistingThumbnailCandidates(thumbnailCandidatePaths(registrar, photo)...)
		var thumbErr error
		if thumbPath == "" {
			thumbPath, thumbErr = onDemandThumbnailCoordinator.Do(photo.UUID, func() (string, error) {
				return generateThumbnailOnDemand(c.Request.Context(), cfg, registrar, photo)
			})
		}
		profile, ok := requestProfile(c, cfg)
		if ok && profile.Preferences.WarmEnabled {
			if warmer, ok := registrar.(thumbnailWarmer); ok {
				_, _ = warmer.WarmThumbnailsByUUIDs([]string{photo.UUID}, userID)
			}
		}
		if thumbPath == "" {
			if thumbErr != nil && (image.IsHEIFMimeType(photo.MimeType) || image.IsHEIFFilename(photo.OriginalName)) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": thumbErr.Error(), "error_key": "api.errors.heifPreviewUnavailable"})
				return
			}
			if photo.MediaKind == storage.MediaKindImage {
				if serveHEIFOriginalPreview(c, registrar, photo) {
					return
				}
				c.File(registrar.MediaPath(photo))
				return
			}
			if photo.MediaKind == storage.MediaKindBook && thumbErr != nil && c.Request.Context().Err() == nil {
				_ = c.Error(fmt.Errorf("render PDF thumbnail %s: %w", photo.UUID, thumbErr))
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "缩略图不存在"})
			return
		}
		setDerivedImageCacheHeaders(c)
		c.File(thumbPath)
	}
}

func handleServeSharedMediaFile(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		link, err := registrar.GetShareByToken(c.Param("token"))
		if err != nil || link == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "分享链接不存在或已过期"})
			return
		}
		serveSharedFile := func(photo *storage.Photo) {
			if photo != nil && strings.TrimSpace(photo.MimeType) != "" {
				c.Header("Content-Type", photo.MimeType)
			}
			c.Header("Accept-Ranges", "bytes")
			c.File(registrar.MediaPath(photo))
		}

		switch link.Type {
		case storage.ShareTypePhoto:
			photo, err := registrar.GetPhoto(link.TargetID, link.CreatedBy)
			if err != nil || photo == nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "照片/视频不存在"})
				return
			}
			if serveHEIFOriginalPreview(c, registrar, photo) {
				return
			}
			serveSharedFile(photo)
		case storage.ShareTypeAlbum:
			uuid := strings.TrimSuffix(c.Param("uuid"), filepath.Ext(c.Param("uuid")))
			if checker, ok := registrar.(interface {
				AlbumContainsMedia(albumID, photoID, userID int64) (bool, error)
			}); ok {
				photo, err := registrar.GetPhotoByUUIDAny(uuid, link.CreatedBy)
				if err != nil || photo == nil {
					c.JSON(http.StatusNotFound, gin.H{"error": "照片/视频不存在"})
					return
				}
				belongs, err := checker.AlbumContainsMedia(link.TargetID, photo.ID, link.CreatedBy)
				if err != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
					return
				}
				if !belongs {
					c.JSON(http.StatusNotFound, gin.H{"error": "照片/视频不存在"})
					return
				}
				if serveHEIFOriginalPreview(c, registrar, photo) {
					return
				}
				serveSharedFile(photo)
				return
			}
			page, err := registrar.GetAlbumMedia(storage.ListAlbumPhotosParams{AlbumID: link.TargetID, UserID: link.CreatedBy, Limit: 10000})
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			for _, photo := range page.Photos {
				if photo.UUID == uuid {
					if serveHEIFOriginalPreview(c, registrar, photo) {
						return
					}
					serveSharedFile(photo)
					return
				}
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "照片/视频不存在"})
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "当前分享不支持该媒体访问"})
		}
	}
}

func handleDownloadSharedMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		link, err := registrar.GetShareByToken(c.Param("token"))
		if err != nil || link == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "分享链接不存在或已过期"})
			return
		}
		if link.Type != storage.ShareTypePhoto {
			c.JSON(http.StatusBadRequest, gin.H{"error": "当前分享不支持下载"})
			return
		}
		photo, err := registrar.GetPhoto(link.TargetID, link.CreatedBy)
		if err != nil || photo == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "照片/视频不存在"})
			return
		}
		c.Header("Content-Type", photo.MimeType)
		c.Header("Content-Disposition", contentDispositionAttachment(photo.OriginalName))
		c.File(registrar.MediaPath(photo))
	}
}

func handleDeleteShareMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "分享ID 无效"})
			return
		}
		if err := registrar.DeleteShare(id, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "分享链接已删除"})
	}
}

func handleDownloadAlbumMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		albumID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || albumID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "相册ID 无效"})
			return
		}
		albumName, entries, err := registrar.GetAlbumDownloadEntries(albumID, userID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.Header("Content-Type", "application/zip")
		c.Header("Content-Disposition", contentDispositionAttachment(sanitizeZipName(albumName)))
		if err := writeZipResponse(c.Request.Context(), c.Writer, entries); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "打包下载失败"})
			return
		}
	}
}

func handleEmptyTrashMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		if err := registrar.EmptyTrash(userID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "回收站已清空"})
	}
}

func handleHardDeleteMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		if err := registrar.PermanentlyDeletePhoto(id, userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "已永久删除"})
	}
}

func handleDownloadMediaBatch(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}

		var req mediaDownloadRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求体"})
			return
		}

		ids := req.MediaIDs
		if len(ids) == 0 {
			ids = req.PhotoIDs
		}
		if len(ids) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "media_ids 不能为空"})
			return
		}

		entries, err := registrar.GetDownloadEntries(ids, userID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		zipName := time.Now().Format("echogallery-selection-20060102-150405.zip")
		c.Header("Content-Type", "application/zip")
		c.Header("Content-Disposition", contentDispositionAttachment(zipName))
		if err := writeZipResponse(c.Request.Context(), c.Writer, entries); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "打包下载失败"})
			return
		}
	}
}

func contentDispositionAttachment(filename string) string {
	trimmed := strings.ReplaceAll(filename, "\"", "")
	trimmed = strings.ReplaceAll(trimmed, "\n", "")
	trimmed = strings.ReplaceAll(trimmed, "\r", "")
	if trimmed == "" {
		trimmed = "download"
	}
	return fmt.Sprintf("attachment; filename=%q; filename*=UTF-8''%s", trimmed, url.PathEscape(trimmed))
}

func handleListMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		page, err := registrar.GetTimeline(storage.ListPhotosParams{
			UserID:    userID,
			Cursor:    c.Query("cursor"),
			Limit:     mediaPageLimit(c),
			Reverse:   mediaPageReverse(c),
			SkipTotal: strings.TrimSpace(c.Query("cursor")) != "",
			MediaKind: mediaSearchKind(c),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, enrichPhotoPageThumbnailFields(registrar, page))
	}
}

func handleLocateTimelineMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		photoID, err := strconv.ParseInt(strings.TrimSpace(c.Query("id")), 10, 64)
		if err != nil || photoID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "媒体ID 无效"})
			return
		}
		limit := mediaPageLimit(c)
		if limit <= 0 {
			limit = 30
		}
		result, err := registrar.LocateTimelineWindow(storage.LocateTimelineParams{
			UserID:    userID,
			PhotoID:   photoID,
			Limit:     limit,
			Reverse:   mediaPageReverse(c),
			MediaKind: mediaSearchKind(c),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if result == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "媒体不存在"})
			return
		}
		page := &storage.PhotoPage{Photos: result.Photos}
		page = enrichPhotoPageThumbnailFields(registrar, page)
		result.Photos = page.Photos
		c.JSON(http.StatusOK, result)
	}
}

func handleListTimelineMediaBefore(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		photoID, err := strconv.ParseInt(strings.TrimSpace(c.Query("id")), 10, 64)
		if err != nil || photoID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "媒体ID 无效"})
			return
		}
		page, err := registrar.GetTimelineBefore(storage.LocateTimelineParams{
			UserID:    userID,
			PhotoID:   photoID,
			Limit:     mediaPageLimit(c),
			Reverse:   mediaPageReverse(c),
			MediaKind: mediaSearchKind(c),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, enrichPhotoPageThumbnailFields(registrar, page))
	}
}

func activeLibraryIndex(cfg *config.Config) int {
	activeID := strings.TrimSpace(cfg.ActiveLibraryID)
	if activeID != "" {
		for index, library := range cfg.Libraries {
			if strings.TrimSpace(library.ID) == activeID {
				return index
			}
		}
	}
	active := config.NormalizeStoragePath(cfg.StoragePath)
	for index, library := range cfg.Libraries {
		if config.NormalizeStoragePath(library.Path) == active {
			return index
		}
	}
	return 0
}

func libraryIndex(cfg *config.Config, target config.Library) int {
	if cfg == nil {
		return -1
	}
	targetID := strings.TrimSpace(target.ID)
	targetPath := config.NormalizeStoragePath(target.Path)
	for index, library := range cfg.Libraries {
		if targetID != "" && strings.TrimSpace(library.ID) == targetID {
			return index
		}
		if targetPath != "" && config.NormalizeStoragePath(library.Path) == targetPath {
			return index
		}
	}
	return -1
}

func loginAccountLibrary(cfg *config.Config, username string) (config.Library, int, bool) {
	username = strings.TrimSpace(username)
	if cfg == nil || username == "" {
		return config.Library{}, -1, false
	}
	if user, _ := config.FindUser(cfg, username); user != nil {
		library, ok := cfg.ResolveUserLibrarySelection(user.Username, "", "")
		if ok {
			return library, libraryIndex(cfg, library), true
		}
	}
	return config.Library{}, -1, false
}

func buildLoginAccountLibraryPreview(cfg *config.Config, username string) *loginHeroLibraryPreview {
	accountLibrary, index, ok := loginAccountLibrary(cfg, username)
	if !ok {
		return nil
	}
	preview := &loginHeroLibraryPreview{Name: accountLibrary.Name}
	if index >= 0 {
		if logoPath, asset := resolveLibraryLogoPath(cfg, accountLibrary); asset != "" {
			version := asset
			if info, err := os.Stat(logoPath); err == nil {
				version = fmt.Sprintf("%d", info.ModTime().UnixNano())
			}
			preview.Avatar = loginHeroMediaItem{
				Kind: "avatar",
				URL:  fmt.Sprintf("/api/login/hero/avatar/%d?v=%s", index, url.QueryEscape(version)),
			}
		}
	}
	return preview
}

func handleLoginAccountLibrary(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"account_library": buildLoginAccountLibraryPreview(cfg, c.Query("username"))})
	}
}

func loginHeroUserID(cfg *config.Config) int64 {
	if len(cfg.Users) == 0 {
		return 0
	}
	return 1
}

func handleLoginHero(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		resp := loginHeroResponse{}
		resp.AccountLibrary = buildLoginAccountLibraryPreview(cfg, c.Query("username"))
		index := activeLibraryIndex(cfg)
		if index >= 0 && index < len(cfg.Libraries) {
			if logoPath, asset := resolveLibraryLogoPath(cfg, cfg.Libraries[index]); asset != "" {
				version := asset
				if info, err := os.Stat(logoPath); err == nil {
					version = fmt.Sprintf("%d", info.ModTime().UnixNano())
				}
				resp.Avatar = loginHeroMediaItem{
					Kind: "avatar",
					URL:  fmt.Sprintf("/api/login/hero/avatar/%d?v=%s", index, url.QueryEscape(version)),
				}
			}
		}

		if registrar != nil {
			userID := loginHeroUserID(cfg)
			if userID > 0 {
				page, err := registrar.GetRandomMedia(storage.RandomPhotosParams{
					UserID:    userID,
					Seed:      time.Now().UnixNano(),
					Limit:     2,
					SkipTotal: true,
					MediaKind: storage.MediaKindImage,
				})
				if err == nil && page != nil {
					resp.Photos = make([]loginHeroMediaItem, 0, len(page.Photos))
					for _, photo := range page.Photos {
						if photo == nil || strings.TrimSpace(photo.UUID) == "" {
							continue
						}
						resp.Photos = append(resp.Photos, loginHeroMediaItem{
							Kind: "photo",
							URL:  fmt.Sprintf("/api/login/hero/photo/%s", url.PathEscape(photo.UUID)),
						})
						if len(resp.Photos) == 2 {
							break
						}
					}
				}
			}
		}

		c.JSON(http.StatusOK, resp)
	}
}

func handleServeLoginHeroAsset(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		registrar := requestRegistrar(c, registrar)
		switch c.Param("kind") {
		case "avatar":
			index, err := strconv.Atoi(strings.TrimSuffix(c.Param("name"), filepath.Ext(c.Param("name"))))
			if err != nil || index < 0 || index >= len(cfg.Libraries) {
				c.JSON(http.StatusNotFound, gin.H{"error": "资源不存在"})
				return
			}
			logoPath, _ := resolveLibraryLogoPath(cfg, cfg.Libraries[index])
			if logoPath == "" {
				c.JSON(http.StatusNotFound, gin.H{"error": "资源不存在"})
				return
			}
			setDerivedImageCacheHeaders(c)
			c.File(logoPath)
		case "photo":
			if registrar == nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
				return
			}
			userID := loginHeroUserID(cfg)
			if userID <= 0 {
				c.JSON(http.StatusNotFound, gin.H{"error": "媒体不存在"})
				return
			}
			uuid := strings.TrimSuffix(c.Param("name"), filepath.Ext(c.Param("name")))
			photo, err := registrar.GetPhotoByUUIDAny(uuid, userID)
			if err != nil || photo == nil || photo.MediaKind != storage.MediaKindImage {
				c.JSON(http.StatusNotFound, gin.H{"error": "媒体不存在"})
				return
			}
			thumbPath := resolveExistingThumbnailCandidates(thumbnailCandidatePaths(registrar, photo)...)
			if thumbPath == "" {
				thumbPath, _ = onDemandThumbnailCoordinator.Do(photo.UUID, func() (string, error) {
					return generateThumbnailOnDemand(c.Request.Context(), cfg, registrar, photo)
				})
			}
			if thumbPath != "" {
				setDerivedImageCacheHeaders(c)
				c.File(thumbPath)
				return
			}
			c.File(registrar.MediaPath(photo))
		default:
			c.JSON(http.StatusNotFound, gin.H{"error": "资源不存在"})
		}
	}
}

func handleSearchMedia(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		query := strings.TrimSpace(c.Query("q"))
		if len([]rune(query)) > 80 {
			query = string([]rune(query)[:80])
		}
		if query == "" {
			c.JSON(http.StatusOK, &storage.PhotoPage{})
			return
		}
		limit := mediaPageLimit(c)
		if limit > 60 {
			limit = 60
		}
		page, err := registrar.SearchMedia(storage.SearchPhotosParams{
			UserID:        userID,
			Query:         query,
			Cursor:        c.Query("cursor"),
			Limit:         limit,
			MediaKind:     mediaSearchKind(c),
			OnlyFavorite:  mediaSearchFavorite(c),
			OnlyBookmarks: c.Query("bookmarks") == "1",
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, enrichPhotoPageThumbnailFields(registrar, page))
	}
}

func handleListRandomMedia(cfg *config.Config, registrar videoRegistrar, albumSeed int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		seed := time.Now().UnixNano()
		if raw := strings.TrimSpace(c.Query("seed")); raw != "" {
			if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil {
				seed = parsed
			}
		}
		randomAlbum := c.Query("random_album") == "1"
		cursor := c.Query("cursor")
		if randomAlbum {
			c.Header("Cache-Control", "no-store")
			if (cursor != "" || c.Query("start_uuid") != "") && seed != albumSeed {
				randomAlbumRestarted(c)
				return
			}
			seed = albumSeed
		}
		var albumIDs []int64
		if raw := strings.TrimSpace(c.Query("album_ids")); raw != "" {
			parts := strings.Split(raw, ",")
			if len(parts) > 32 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "最多选择 32 个相册"})
				return
			}
			for _, part := range parts {
				id, parseErr := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
				if parseErr != nil || id <= 0 {
					c.JSON(http.StatusBadRequest, gin.H{"error": "相册 ID 无效"})
					return
				}
				albumIDs = append(albumIDs, id)
			}
		}
		page, err := registrar.GetRandomMedia(storage.RandomPhotosParams{
			OnlyFavorite: mediaSearchFavorite(c),
			AlbumIDs:     albumIDs,
			UserID:       userID,
			Seed:         seed,
			Cursor:       cursor,
			StartUUID:    c.Query("start_uuid"),
			Limit:        mediaPageLimit(c),
			SkipTotal:    strings.TrimSpace(cursor) != "",
			MediaKind:    mediaSearchKind(c),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		page = enrichPhotoPageThumbnailFields(registrar, page)
		if randomAlbum {
			c.JSON(http.StatusOK, struct {
				*storage.PhotoPage
				Seed int64 `json:"seed"`
			}{page, seed})
			return
		}
		c.JSON(http.StatusOK, page)
	}
}

func mediaPageLimit(c *gin.Context) int {
	limit := 30
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			limit = parsed
		}
	}
	if limit < 1 {
		return 1
	}
	if limit > 300 {
		return 300
	}
	return limit
}

func mediaSearchKind(c *gin.Context) string {
	raw := strings.TrimSpace(strings.ToLower(c.Query("kind")))
	if raw == "" {
		raw = strings.TrimSpace(strings.ToLower(c.Query("type")))
	}
	switch raw {
	case "photo", "image", "photos", "images":
		return storage.MediaKindImage
	case "video", "videos":
		return storage.MediaKindVideo
	case "book", "books", "pdf", "pdfs":
		return storage.MediaKindBook
	default:
		return ""
	}
}

func mediaSearchFavorite(c *gin.Context) bool {
	raw := strings.TrimSpace(strings.ToLower(c.Query("favorite")))
	return raw == "1" || raw == "true" || raw == "yes"
}

func mediaPageReverse(c *gin.Context) bool {
	raw := strings.TrimSpace(strings.ToLower(c.Query("order")))
	return raw == "asc" || raw == "oldest"
}

func handleServeMediaFile(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		uuid := strings.TrimSuffix(c.Param("uuid"), filepath.Ext(c.Param("uuid")))
		photo, err := registrar.GetPhotoByUUIDAny(uuid, userID)
		if err != nil || photo == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "媒体不存在"})
			return
		}
		if strings.TrimSpace(photo.MimeType) != "" {
			c.Header("Content-Type", photo.MimeType)
		}
		c.Header("Accept-Ranges", "bytes")
		c.File(registrar.MediaPath(photo))
	}
}

func handleServeBrowserPlaybackFile(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		uuid := strings.TrimSuffix(c.Param("uuid"), filepath.Ext(c.Param("uuid")))
		photo, err := registrar.GetPhotoByUUIDAny(uuid, userID)
		if err != nil || photo == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "媒体不存在"})
			return
		}
		if raw, exists := c.GetQuery("soundtrack"); exists {
			index, parseErr := strconv.Atoi(raw)
			if parseErr != nil || index < 0 || index > 1023 {
				soundtrackError(c, service.ErrSoundtrackNotFound)
				return
			}
			provider, ok := registrar.(interface {
				SoundtrackPlaybackPath(*storage.Photo, int) (string, error)
			})
			if !ok {
				soundtrackError(c, service.ErrSoundtrackNotFound)
				return
			}
			path, err := provider.SoundtrackPlaybackPath(photo, index)
			if err != nil {
				soundtrackError(c, service.ErrSoundtrackNotFound)
				return
			}
			c.Header("Content-Type", "video/mp4")
			c.Header("Accept-Ranges", "bytes")
			c.Header("Cache-Control", "private, no-cache")
			c.File(path)
			return
		}
		playbackPath, mimeType, err := registrar.BrowserPlaybackPath(photo)
		if err != nil {
			logServerPlaybackFailure(c, cfg, registrar, photo, "server_playback_path_error", err)
			c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "当前浏览器暂不支持直接播放该文件，请先在“更多操作”里转换为受支持的格式"})
			return
		}
		if strings.TrimSpace(mimeType) != "" {
			c.Header("Content-Type", mimeType)
		} else if strings.TrimSpace(photo.MimeType) != "" {
			c.Header("Content-Type", photo.MimeType)
		}
		c.Header("Accept-Ranges", "bytes")
		c.File(playbackPath)
	}
}

func handleBuildBrowserPlaybackCache(cfg *config.Config, registrar interface{}) gin.HandlerFunc {
	type playbackBuilder interface {
		BuildBrowserPlaybackCache(photoID int64, userID int64) (*service.PlaybackCacheEntry, error)
	}
	return func(c *gin.Context) {
		builderSource := registrar
		if scoped := requestRegistrar(c, nil); scoped != nil {
			builderSource = scoped
		}
		builder, ok := builderSource.(playbackBuilder)
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "播放兼容转换服务未配置"})
			return
		}
		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "照片/视频ID 无效"})
			return
		}
		entry, err := builder.BuildBrowserPlaybackCache(id, userID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"message": "已转换为受支持的格式",
			"data":    entry,
		})
	}
}

func handleServePoster(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		uuid := strings.TrimSuffix(c.Param("uuid"), filepath.Ext(c.Param("uuid")))
		photo, err := registrar.GetPhotoByUUIDAny(uuid, userID)
		if err != nil || photo == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "媒体不存在"})
			return
		}
		posterPath := resolveExistingThumbnailCandidates(thumbnailCandidatePaths(registrar, photo)...)
		if posterPath == "" {
			c.JSON(http.StatusNotFound, gin.H{"error": "poster 不存在"})
			return
		}
		setDerivedImageCacheHeaders(c)
		c.File(posterPath)
	}
}

func handleUploadPlaceholder(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		registrar := requestRegistrar(c, registrar)
		if registrar == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "媒体上传服务未配置"})
			return
		}
		file, err := c.FormFile("media")
		isVideoUpload := true
		if err != nil {
			file, err = c.FormFile("photo")
			isVideoUpload = false
		}
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "缺少媒体文件字段"})
			return
		}
		if file.Size <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "上传文件不能为空"})
			return
		}
		videoMimeType := media.DetectVideoMimeType(file.Filename)
		if isVideoUpload && videoMimeType == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "当前仅支持常见媒体格式上传（mp4/m4v/mov/webm/mkv/avi/wmv/wma/mpeg/ts/3gp/ogv）"})
			return
		}

		src, err := file.Open()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "打开上传文件失败"})
			return
		}
		defer src.Close()

		userID, err := currentUserID(cfg, currentUsername(c))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}

		fileModTime := parseClientLastModified(c.PostForm("client_last_modified_ms"))
		if !isVideoUpload {
			readSeeker, ok := src.(io.ReadSeeker)
			if !ok {
				c.JSON(http.StatusBadRequest, gin.H{"error": "上传文件不支持 seek"})
				return
			}
			result, err := registrar.Upload(service.UploadInput{
				Reader:       readSeeker,
				OriginalName: file.Filename,
				Size:         file.Size,
				UploadedBy:   userID,
				FileModTime:  fileModTime,
			})
			if err != nil {
				payload := gin.H{"error": err.Error()}
				if image.IsHEIFFilename(file.Filename) {
					payload["error_key"] = "api.errors.heifImportFailed"
				}
				c.JSON(http.StatusBadRequest, payload)
				return
			}
			c.JSON(http.StatusCreated, result.Photo)
			return
		}

		uuid := uuid.NewString()
		sourceRelPath := service.UploadedMediaRelPath(uuid, file.Filename, time.Now())
		finalPath := filepath.Join(cfg.StoragePath, sourceRelPath)
		if err := saveUploadedMedia(finalPath, src); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if !fileModTime.IsZero() {
			_ = os.Chtimes(finalPath, fileModTime, fileModTime)
		}

		meta := &media.VideoMeta{FormatName: strings.TrimPrefix(strings.ToLower(filepath.Ext(file.Filename)), ".")}
		probeError := ""
		if probed, err := media.ProbeVideo(finalPath); err == nil && probed != nil {
			meta = probed
		} else if err != nil {
			probeError = err.Error()
		}

		takenAt := fileModTime
		if meta != nil && !meta.TakenAt.IsZero() {
			takenAt = meta.TakenAt
		}

		photo, err := registrar.RegisterUploadedVideo(service.RegisterUploadedVideoInput{
			UUID:          uuid,
			OriginalName:  file.Filename,
			MimeType:      videoMimeType,
			Size:          file.Size,
			UploadedBy:    userID,
			TakenAt:       takenAt,
			SourceRelPath: sourceRelPath,
			SourceModUnix: fileModTime.UnixNano(),
			Meta:          meta,
		})
		if err != nil {
			_ = os.Remove(finalPath)
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		posterPath := ""
		posterError := ""
		if err := media.GeneratePoster(finalPath, registrar.PosterPath(photo), cfg.ThumbnailSize); err == nil {
			posterPath = registrar.PosterPath(photo)
		} else if err != nil {
			posterError = err.Error()
		}

		c.JSON(http.StatusCreated, gin.H{
			"message":      "视频上传成功",
			"filename":     file.Filename,
			"path":         finalPath,
			"poster_path":  posterPath,
			"poster_error": posterError,
			"probe_error":  probeError,
			"meta":         meta,
			"photo":        photo,
		})
	}
}

func saveUploadedMedia(destPath string, src io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return fmt.Errorf("创建上传目录失败: %w", err)
	}
	dst, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("创建上传媒体文件失败: %w", err)
	}
	defer dst.Close()

	if _, err := io.Copy(dst, src); err != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("保存上传媒体文件失败: %w", err)
	}

	return nil
}

func parseClientLastModified(value string) time.Time {
	ms, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || ms <= 0 {
		return time.Now()
	}
	return time.UnixMilli(ms)
}

func authMiddleware(cfg *config.Config, options RouterOptions) gin.HandlerFunc {
	return func(c *gin.Context) {
		if strings.TrimSpace(options.ForcedUsername) != "" {
			c.Set(string(userContextKey), strings.TrimSpace(options.ForcedUsername))
			c.Next()
			return
		}
		cookie, err := readAuthCookie(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "未登录或登录已过期"})
			c.Abort()
			return
		}

		username, err := parseToken(cfg.JWTSecret, cookie)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "未登录或登录已过期"})
			c.Abort()
			return
		}
		if !usernameExists(cfg.Users, username) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "用户不存在"})
			c.Abort()
			return
		}

		sessionID := pageSessionIDFromHeader(c)
		if options.PageSessions != nil {
			if sessionID == "" {
				writeStructuredAuthError(c, http.StatusUnauthorized, "session_missing", "页面会话已失效，请刷新后重试")
				c.Abort()
				return
			}
			if err := options.PageSessions.Validate(username, sessionID); err != nil {
				if active, activeErr := options.PageSessions.ActiveSession(sessionID); activeErr != nil {
					writeStructuredAuthError(c, http.StatusUnauthorized, "session_expired", "页面会话已过期，请重新登录")
					c.Abort()
					return
				} else if active != nil {
					sessionUsername := strings.TrimSpace(active.Username)
					if !usernameExists(cfg.Users, sessionUsername) {
						c.JSON(http.StatusUnauthorized, gin.H{"error": "用户不存在"})
						c.Abort()
						return
					}
					if validateErr := options.PageSessions.Validate(sessionUsername, sessionID); validateErr == nil {
						username = sessionUsername
						c.Set(string(userContextKey), username)
						c.Set(string(pageSessionContextKey), sessionID)
						c.Next()
						return
					} else if _, ok := validateErr.(*pagesession.ConflictError); ok {
						writeStructuredAuthError(c, http.StatusUnauthorized, "duplicate_page_session", "该账号已在新页面登录，当前页面已退出")
						c.Abort()
						return
					}
				}
				if conflict, conflictErr := options.PageSessions.ActiveOther(username, sessionID); conflictErr != nil {
					writeStructuredAuthError(c, http.StatusUnauthorized, "session_expired", "页面会话已过期，请重新登录")
					c.Abort()
					return
				} else if conflict != nil {
					writeStructuredAuthError(c, http.StatusUnauthorized, "duplicate_page_session", "该账号已在新页面登录，当前页面已退出")
					c.Abort()
					return
				}
				// A full page reload keeps the same sessionStorage page id, but the
				// previous page may have already released its heartbeat on pagehide.
				// In that case we allow the same page id to register itself again.
				if _, registerErr := options.PageSessions.Register(username, sessionID); registerErr == nil {
					c.Set(string(userContextKey), username)
					c.Set(string(pageSessionContextKey), sessionID)
					c.Next()
					return
				} else if _, ok := registerErr.(*pagesession.ConflictError); ok {
					writeStructuredAuthError(c, http.StatusUnauthorized, "duplicate_page_session", "该账号已在新页面登录，当前页面已退出")
				} else {
					writeStructuredAuthError(c, http.StatusUnauthorized, "session_expired", "页面会话已过期，请重新登录")
				}
				c.Abort()
				return
			}
		}

		c.Set(string(userContextKey), username)
		if sessionID != "" {
			c.Set(string(pageSessionContextKey), sessionID)
		}
		c.Next()
	}
}

func pageAuthMiddleware(cfg *config.Config, options RouterOptions) gin.HandlerFunc {
	return func(c *gin.Context) {
		if strings.TrimSpace(options.ForcedUsername) != "" {
			c.Set(string(userContextKey), strings.TrimSpace(options.ForcedUsername))
			c.Next()
			return
		}
		cookie, err := readAuthCookie(c, cfg)
		if err != nil {
			c.Redirect(http.StatusSeeOther, "/login")
			c.Abort()
			return
		}
		username, err := parseToken(cfg.JWTSecret, cookie)
		if err != nil || !usernameExists(cfg.Users, username) {
			c.Redirect(http.StatusSeeOther, "/login")
			c.Abort()
			return
		}
		c.Set(string(userContextKey), username)
		c.Next()
	}
}

func libraryRuntimeMiddleware(cfg *config.Config, options RouterOptions) gin.HandlerFunc {
	return func(c *gin.Context) {
		if options.RuntimeProvider == nil && options.LockStore == nil {
			c.Next()
			return
		}
		if strings.TrimSpace(options.ForcedUsername) != "" {
			c.Next()
			return
		}
		username := currentUsername(c)
		if username == "" || isRootConsoleSession(username) {
			c.Next()
			return
		}
		profile, err := config.EnsureProfile(cfg, username)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "加载用户配置失败"})
			c.Abort()
			return
		}
		library, ok := cfg.ResolveUserLibrarySelection(username, profile.ActiveLibraryID, profile.StoragePath)
		if !ok {
			writeStructuredAuthError(c, http.StatusUnauthorized, "no_accessible_library", "当前没有可进入的资源库，请重新登录")
			c.Abort()
			return
		}
		role := currentUserRole(cfg, username)
		sessionID := currentPageSessionID(c)
		trace := func(string, ...any) {}
		if options.RuntimeProvider.sessionLibraryChanged(sessionID, library.ID) {
			trace = librarySwitchLogger("enter-library")
			trace("begin", "user=", username, " library=", library.ID, " path=", library.Path, " request=", c.Request.URL.Path)
			defer func() { trace("finished", "status=", c.Writer.Status(), " errors=", c.Errors.String()) }()
		}
		if options.LockStore != nil {
			trace("sync-previous-start")
			if err := options.RuntimeProvider.SyncBeforeRelease(options.LockStore, sessionID, library.ID); err != nil {
				_ = c.Error(err)
				c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "旧资源库同步失败，暂未释放占用，请重试"})
				return
			}
			trace("sync-previous-complete")
			trace("acquire-browse-lease")
			if _, err := options.LockStore.Acquire(library, username, role, sessionID, "browse"); err != nil {
				_ = c.Error(fmt.Errorf("library %s lock: %w", library.ID, err))
				if _, ok := err.(*sessionlock.ConflictError); ok {
					c.JSON(http.StatusConflict, gin.H{"error": "当前资源库正被其他用户占用", "reason": "library_occupied", "library_id": library.ID})
				} else {
					c.JSON(http.StatusInternalServerError, gin.H{"error": "资源库占用状态检查失败"})
				}
				c.Abort()
				return
			}
			trace("browse-lease-acquired")
			if err := options.LockStore.ReleaseScopeForSessionExcept(sessionID, "browse", library.ID); err != nil {
				trace("release-old-lease-failed", "error=", err)
			} else {
				trace("old-lease-released")
			}
		}

		reqCfg := *cfg
		reqCfg.ApplyProfileForUser(username, profile)
		reqCfg.ActiveLibraryID = library.ID
		reqCfg.StoragePath = library.Path
		c.Set(string(requestConfigContextKey), &reqCfg)
		if options.RuntimeProvider != nil {
			trace("wait-runtime-request")
			releaseRequest := options.RuntimeProvider.beginRequest(library.ID)
			defer releaseRequest()
			trace("runtime-resolve-start")
			registrar, err := options.RuntimeProvider.forLibrary(&reqCfg, library)
			if err != nil {
				_ = c.Error(fmt.Errorf("load library %s at %s: %w", library.ID, library.Path, err))
				if errors.Is(err, sqlite.ErrPortableLibraryOccupied) {
					c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "资源库正由其他 Gallery 使用", "reason": "library_occupied", "library_id": library.ID})
					return
				}
				c.JSON(http.StatusInternalServerError, gin.H{"error": "加载资源库服务失败"})
				c.Abort()
				return
			}
			trace("runtime-ready")
			c.Set(string(requestRegistrarContextKey), registrar)
			if options.RuntimeProvider.enterSessionLibrary(sessionID, library.ID) {
				// Settings use library_metrics.json while fresh SQLite statistics
				// are collected after the foreground response has been produced.
				defer func() {
					if c.Request.Context().Err() == nil {
						scheduleLibraryMetricsRefresh(cfg, library, options.RuntimeProvider)
					}
				}()
			}
		}
		trace("request-handler-start")
		c.Next()
	}
}

func currentUsername(c *gin.Context) string {
	username, _ := c.Get(string(userContextKey))
	v, _ := username.(string)
	return v
}

func currentUserID(cfg *config.Config, username string) (int64, error) {
	_, index, err := currentUser(cfg, username)
	if err == nil {
		return int64(index + 1), nil
	}
	return 0, err
}

func parseToken(secret, tokenString string) (string, error) {
	token, err := jwt.ParseWithClaims(tokenString, &Claims{}, func(token *jwt.Token) (any, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, errors.New("unexpected signing method")
		}
		return []byte(secret), nil
	})
	if err != nil {
		return "", err
	}
	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return "", errors.New("invalid token")
	}
	if claims.ExpiresAt != nil && claims.ExpiresAt.Time.Before(time.Now()) {
		return "", errors.New("token expired")
	}
	return claims.Username, nil
}
