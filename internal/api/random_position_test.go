package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"echogallery/internal/storage"
	"github.com/gin-gonic/gin"
)

func TestRandomAlbumOrderAndPositionAreScopedToServerRun(t *testing.T) {
	cfg := testConfig()
	cfg.ActiveLibraryID = "library-a"
	username := "alice"
	var listedSeed int64
	registrar := stubRegistrar{
		getByUUID: func(uuid string, _ int64) (*storage.Photo, error) {
			return &storage.Photo{UUID: uuid, MediaKind: storage.MediaKindImage}, nil
		},
		getRandomMedia: func(params storage.RandomPhotosParams) (*storage.PhotoPage, error) {
			listedSeed = params.Seed
			return &storage.PhotoPage{}, nil
		},
	}

	start := func(seed int64) http.Handler {
		session := newRandomAlbumSession()
		session.seed = seed
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set(string(userContextKey), username) })
		router.GET("/random", handleListRandomMedia(cfg, registrar, session.seed))
		router.GET("/random/position", session.handlePosition(cfg, registrar))
		router.PUT("/random/position", session.handlePosition(cfg, registrar))
		return router
	}
	request := func(router http.Handler, method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, res.Code, status, res.Body)
		}
		return res
	}
	checkPosition := func(router http.Handler, seed int64, uuid string) {
		t.Helper()
		res := request(router, http.MethodGet, "/random/position?library_id="+cfg.ActiveLibraryID, "", http.StatusOK)
		var position struct {
			Seed int64
			UUID string
		}
		if err := json.Unmarshal(res.Body.Bytes(), &position); err != nil || position.Seed != seed || position.UUID != uuid {
			t.Fatalf("position = %+v, %v, want seed %d and UUID %q", position, err, seed, uuid)
		}
	}

	first := start(42)
	checkPosition(first, 42, "")
	body := fmt.Sprintf(`{"library_id":%q,"uuid":"viewed","seed":42,"kind":"image"}`, cfg.ActiveLibraryID)
	request(first, http.MethodPut, "/random/position", body, http.StatusOK)
	checkPosition(first, 42, "viewed")
	cfg.ActiveLibraryID = "library-b"
	checkPosition(first, 42, "")
	cfg.ActiveLibraryID = "library-a"
	request(first, http.MethodGet, "/random?random_album=1&seed=42&cursor=next", "", http.StatusOK)
	if listedSeed != 42 {
		t.Fatalf("pagination used seed %d, want 42", listedSeed)
	}

	second := start(43)
	checkPosition(second, 43, "")
	request(second, http.MethodPut, "/random/position", body, http.StatusConflict)
	request(second, http.MethodGet, "/random?random_album=1&seed=42&cursor=next", "", http.StatusConflict)
	request(second, http.MethodGet, "/random?random_album=1", "", http.StatusOK)
	if listedSeed != 43 {
		t.Fatalf("new album used seed %d, want 43", listedSeed)
	}
	request(second, http.MethodGet, "/random?echo_frame=1&seed=99", "", http.StatusOK)
	if listedSeed != 99 {
		t.Fatalf("EchoFrame used seed %d, want 99", listedSeed)
	}
}
