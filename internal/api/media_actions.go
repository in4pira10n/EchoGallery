package api

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"echogallery/internal/config"
	"echogallery/internal/service"
	"echogallery/internal/storage"
)

type mediaRenamer interface {
	RenameMedia(id int64, userID int64, name string) (*storage.Photo, error)
}

type mediaRenameRequest struct {
	Name string `json:"name"`
}

func handleRenameMedia(cfg *config.Config, registrar interface{}) gin.HandlerFunc {
	return func(c *gin.Context) {
		source := registrar
		if scoped := requestRegistrar(c, nil); scoped != nil {
			source = scoped
		}
		renamer, ok := source.(mediaRenamer)
		if !ok {
			c.JSON(http.StatusNotImplemented, gin.H{"error": "媒体重命名服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, requestConfig(c, cfg))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "媒体 ID 无效"})
			return
		}
		var req mediaRenameRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		photo, err := renamer.RenameMedia(id, userID, strings.TrimSpace(req.Name))
		if err != nil && photo == nil {
			if errors.Is(err, service.ErrMediaRelocationBusy) {
				c.JSON(http.StatusConflict, gin.H{"code": "library_busy"})
				return
			}
			if errors.Is(err, service.ErrMediaRelocationConflict) {
				c.JSON(http.StatusConflict, gin.H{"code": "destination_conflict"})
				return
			}
			if errors.Is(err, service.ErrRelocationMediaMissing) {
				c.JSON(http.StatusNotFound, gin.H{"code": "media_missing"})
				return
			}
			log.Printf("Rename media: %v", err)
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "error_key": "app.interface.runtime.mediaRenameFailed"})
			return
		}
		if err != nil {
			log.Printf("Schedule renamed media database sync: %v", err)
		}
		c.JSON(http.StatusOK, gin.H{"message": "媒体已重命名", "data": photo, "sync_failed": err != nil})
	}
}

type mediaFolderMover interface {
	MoveMediaToFolder(ids []int64, userID, albumID int64) ([]int64, error)
}

func handleMoveMediaToFolder(cfg *config.Config, registrar interface{}) gin.HandlerFunc {
	return func(c *gin.Context) {
		source := registrar
		if scoped := requestRegistrar(c, nil); scoped != nil {
			source = scoped
		}
		mover, ok := source.(mediaFolderMover)
		if !ok {
			c.JSON(http.StatusNotImplemented, gin.H{"code": "move_unavailable"})
			return
		}
		userID, err := currentLibraryUserID(c, requestConfig(c, cfg))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		var req struct {
			MediaIDs []int64 `json:"media_ids" binding:"required,min=1,dive,gt=0"`
			AlbumID  *int64  `json:"album_id" binding:"required,gte=0"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_move"})
			return
		}
		moved, err := mover.MoveMediaToFolder(req.MediaIDs, userID, *req.AlbumID)
		if err != nil && moved == nil {
			status, code := http.StatusInternalServerError, "move_failed"
			switch {
			case errors.Is(err, service.ErrMediaRelocationBusy):
				status, code = http.StatusConflict, "library_busy"
			case errors.Is(err, service.ErrMoveFolder):
				status, code = http.StatusBadRequest, "invalid_folder"
			case errors.Is(err, service.ErrRelocationMediaMissing):
				status, code = http.StatusNotFound, "media_missing"
			case errors.Is(err, service.ErrMediaRelocationConflict), errors.Is(err, storage.ErrMediaPathConflict):
				status, code = http.StatusConflict, "destination_conflict"
			}
			log.Printf("Move media to folder: %v", err)
			c.JSON(status, gin.H{"code": code})
			return
		}
		if err != nil {
			log.Printf("Schedule moved media database sync: %v", err)
		}
		c.JSON(http.StatusOK, gin.H{"moved_ids": moved, "sync_failed": err != nil})
	}
}

func handleDeleteMediaPlaybackCache(cfg *config.Config, registrar videoRegistrar) gin.HandlerFunc {
	return func(c *gin.Context) {
		source := registrar
		if scoped := requestRegistrar(c, nil); scoped != nil {
			source = scoped
		}
		manager, ok := source.(playbackCacheManager)
		if !ok {
			c.JSON(http.StatusNotImplemented, gin.H{"error": "播放兼容缓存服务未配置"})
			return
		}
		userID, err := currentLibraryUserID(c, requestConfig(c, cfg))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "媒体 ID 无效"})
			return
		}
		photo, err := registrar.GetPhoto(id, userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if photo == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "媒体不存在"})
			return
		}
		deleted, err := manager.DeletePlaybackCaches(userID, []string{strings.TrimSpace(photo.UUID)})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"deleted": deleted})
	}
}
