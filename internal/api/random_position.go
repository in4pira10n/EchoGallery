package api

import (
	"math/rand/v2"
	"net/http"
	"sync"

	"echogallery/internal/config"
	"echogallery/internal/storage"
	"github.com/gin-gonic/gin"
)

type randomAlbumPosition struct {
	UUID string `json:"uuid"`
	Kind string `json:"kind"`
}

type randomAlbumPositionKey struct {
	Username  string
	LibraryID string
}

type randomAlbumSession struct {
	seed      int64
	positions map[randomAlbumPositionKey]randomAlbumPosition
	mu        sync.Mutex
}

func newRandomAlbumSession() *randomAlbumSession {
	return &randomAlbumSession{
		seed:      rand.Int64N(2147483646) + 1,
		positions: make(map[randomAlbumPositionKey]randomAlbumPosition),
	}
}

func randomAlbumRestarted(c *gin.Context) {
	c.JSON(http.StatusConflict, gin.H{"reason": "random_album_restarted"})
}

func (s *randomAlbumSession) position(key randomAlbumPositionKey, update *randomAlbumPosition) randomAlbumPosition {
	s.mu.Lock()
	defer s.mu.Unlock()
	if update != nil {
		s.positions[key] = *update
	}
	return s.positions[key]
}

func (s *randomAlbumSession) handlePosition(cfg *config.Config, fallback videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		c.Header("Cache-Control", "no-store")
		var req struct {
			randomAlbumPosition
			LibraryID string `json:"library_id"`
			Seed      int64  `json:"seed"`
		}
		if c.Request.Method == http.MethodGet {
			req.LibraryID = c.Query("library_id")
		} else if err := c.ShouldBindJSON(&req); err != nil {
			c.Status(http.StatusBadRequest)
			return
		}
		if req.LibraryID != cfg.ActiveLibraryID {
			c.Status(http.StatusConflict)
			return
		}
		username := currentUsername(c)
		userID, err := currentLibraryUserID(c, cfg)
		if username == "" || err != nil {
			c.Status(http.StatusUnauthorized)
			return
		}
		registrar := requestRegistrar(c, fallback)
		if registrar == nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		var update *randomAlbumPosition
		if c.Request.Method == http.MethodPut {
			if req.Seed != s.seed {
				randomAlbumRestarted(c)
				return
			}
			if req.UUID == "" {
				c.Status(http.StatusBadRequest)
				return
			}
			switch req.Kind {
			case "", storage.MediaKindImage, storage.MediaKindVideo, storage.MediaKindBook:
			default:
				c.Status(http.StatusBadRequest)
				return
			}
			photo, err := registrar.GetPhotoByUUIDAny(req.UUID, userID)
			if err != nil {
				c.Status(http.StatusInternalServerError)
				return
			}
			if photo == nil || photo.DeletedAt != nil || (req.Kind != "" && photo.MediaKind != req.Kind) {
				c.Status(http.StatusNotFound)
				return
			}
			update = &req.randomAlbumPosition
		}
		key := randomAlbumPositionKey{Username: username, LibraryID: cfg.ActiveLibraryID}
		c.JSON(http.StatusOK, struct {
			randomAlbumPosition
			Seed int64 `json:"seed"`
		}{s.position(key, update), s.seed})
	}
}
