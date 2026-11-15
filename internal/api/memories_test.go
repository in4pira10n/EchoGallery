package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"echogallery/internal/config"
	"echogallery/internal/storage"
	"github.com/gin-gonic/gin"
)

func TestMemoriesAPIUserSyncAndClear(t *testing.T) {
	cfg := testConfig()
	cfg.AppDataDir = t.TempDir()
	cfg.ActiveLibraryID = "library-a"
	cfg.Libraries = []config.Library{
		{ID: "library-a", Path: cfg.AppDataDir + "/a", OwnerUsername: "alice"},
		{ID: "library-b", Path: cfg.AppDataDir + "/b", OwnerUsername: "alice"},
	}
	cfg.StoragePath = cfg.Libraries[0].Path
	username := "alice"
	deleted := false
	registrar := stubRegistrar{getByUUID: func(uuid string, userID int64) (*storage.Photo, error) {
		if uuid != "viewed" {
			return nil, nil
		}
		p := &storage.Photo{ID: 7, UUID: uuid}
		if deleted {
			now := time.Now()
			p.DeletedAt = &now
		}
		return p, nil
	}}
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(userContextKey), username); c.Next() })
	handler := handleMemories(cfg, registrar)
	r.GET("/memories", handler)
	r.POST("/memories", handler)
	r.DELETE("/memories", handler)
	request := func(method, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/memories?library_id="+cfg.ActiveLibraryID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	assertCount := func(w *httptest.ResponseRecorder, n int) {
		t.Helper()
		var result struct {
			Photos []struct {
				ID       int64     `json:"id"`
				UUID     string    `json:"uuid"`
				ViewedAt time.Time `json:"memory_viewed_at"`
			} `json:"photos"`
		}
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Photos) != n {
			t.Fatalf("expected %d memories: %s", n, w.Body)
		}
		if n > 0 && (result.Photos[0].UUID != "viewed" || result.Photos[0].ViewedAt.IsZero()) {
			t.Fatalf("missing memory metadata: %s", w.Body)
		}
	}
	assertCount(request(http.MethodGet, ""), 0)
	if w := request(http.MethodPost, `{"library_id":"library-a","uuid":"missing"}`); w.Code != 404 {
		t.Fatalf("invalid media: %d", w.Code)
	}
	for i := 0; i < 2; i++ {
		if w := request(http.MethodPost, `{"library_id":"library-a","uuid":"viewed"}`); w.Code != 200 {
			t.Fatalf("record: %s", w.Body)
		}
	}
	// A new client reads the same persisted server history.
	assertCount(request(http.MethodGet, ""), 1)
	deleted = true
	assertCount(request(http.MethodGet, ""), 0)
	deleted = false
	cfg.ActiveLibraryID = "library-b"
	assertCount(request(http.MethodGet, ""), 0)
	if w := request(http.MethodPost, `{"library_id":"library-a","uuid":"viewed"}`); w.Code != 409 {
		t.Fatalf("late old-library request: %d", w.Code)
	}
	cfg.ActiveLibraryID = "library-a"
	cfg.Users = append(cfg.Users, config.User{Username: "bob"})
	username = "bob"
	assertCount(request(http.MethodGet, ""), 0)
	username = "alice"
	if w := request(http.MethodDelete, `{"library_id":"library-a"}`); w.Code != 200 {
		t.Fatalf("clear: %s", w.Body)
	}
	assertCount(request(http.MethodGet, ""), 0)
	username = ""
	if w := request(http.MethodGet, ""); w.Code != 401 {
		t.Fatalf("unauthenticated: %d", w.Code)
	}
}
