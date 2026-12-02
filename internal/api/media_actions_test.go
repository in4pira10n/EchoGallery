package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type moveMediaTestRegistrar struct {
	stubRegistrar
	called bool
}

func (r *moveMediaTestRegistrar) MoveMediaToFolder(ids []int64, userID, albumID int64) ([]int64, error) {
	r.called = userID > 0 && albumID == 0 && len(ids) == 1 && ids[0] == 42
	return ids, nil
}

func TestMoveMediaAPIRequiresAnExplicitDestination(t *testing.T) {
	cfg := testConfig()
	registrar := &moveMediaTestRegistrar{stubRegistrar: okRegistrar()}
	router := NewRouter(cfg, registrar)
	for _, c := range []struct {
		body string
		code int
	}{
		{`{"media_ids":[42]}`, http.StatusBadRequest},
		{`{"media_ids":[42],"album_id":0}`, http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/media/move", strings.NewReader(c.body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: authCookieName, Value: testToken(t, cfg.JWTSecret, "alice")})
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != c.code {
			t.Fatalf("move %s returned %d: %s", c.body, res.Code, res.Body)
		}
	}
	if !registrar.called {
		t.Fatal("explicit root destination did not reach the move service")
	}
}
