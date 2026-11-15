package api

import (
	"net/http"
	"time"

	"echogallery/internal/config"
	"echogallery/internal/storage"
	"github.com/gin-gonic/gin"
)

func handleMemories(cfg *config.Config, fallback videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := requestConfig(c, cfg)
		registrar := requestRegistrar(c, fallback)
		username := currentUsername(c)
		if username == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}
		var req struct {
			LibraryID string `json:"library_id"`
			UUID      string `json:"uuid"`
		}
		if c.Request.Method == http.MethodGet {
			req.LibraryID = c.Query("library_id")
		} else if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid memories request"})
			return
		}
		// Reject late requests from a page that has since changed libraries.
		if req.LibraryID != cfg.ActiveLibraryID {
			c.JSON(http.StatusConflict, gin.H{"error": "Library changed"})
			return
		}
		userID, err := currentLibraryUserID(c, cfg)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		if registrar == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Media service unavailable"})
			return
		}
		var update func([]config.MemoryEntry) []config.MemoryEntry
		if c.Request.Method == http.MethodPost {
			photo, err := registrar.GetPhotoByUUIDAny(req.UUID, userID)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			if photo == nil || photo.DeletedAt != nil || req.UUID == "" {
				c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
				return
			}
			update = func(entries []config.MemoryEntry) []config.MemoryEntry {
				return append([]config.MemoryEntry{{UUID: photo.UUID, ViewedAt: time.Now().UTC()}}, entries...)
			}
		} else if c.Request.Method == http.MethodDelete {
			update = func([]config.MemoryEntry) []config.MemoryEntry { return nil }
		}
		entries, err := config.UpdateMemories(cfg, username, update)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if c.Request.Method != http.MethodGet {
			c.JSON(http.StatusOK, gin.H{"ok": true})
			return
		}
		type memoryPhoto struct {
			*storage.Photo
			ViewedAt time.Time `json:"memory_viewed_at"`
		}
		photos := make([]memoryPhoto, 0, len(entries))
		for _, entry := range entries {
			if c.Request.Context().Err() != nil {
				return
			}
			photo, err := registrar.GetPhotoByUUIDAny(entry.UUID, userID)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			if photo == nil || photo.DeletedAt != nil {
				continue
			}
			enrichPhotoThumbnailFields(registrar, photo)
			photos = append(photos, memoryPhoto{Photo: photo, ViewedAt: entry.ViewedAt})
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"photos": photos})
	}
}
