package sqlite

import (
	"slices"
	"testing"
	"time"

	"echogallery/internal/storage"
)

func TestSortedFavoritesKeepTheirOrderAcrossPages(t *testing.T) {
	db := newTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	names := []string{"Zoo.jpg", "apple.jpg", "Apple.JPG", "Hidden.jpg", "Boat.jpg"}
	sizes := []int64{25, 10, 25, 40, 30}
	dates := []int64{0, 200, 100, 300, 150}
	ids := make([]int64, len(names))
	for i, name := range names {
		photo := makePhoto(1, now.Add(time.Duration(i)*time.Second))
		photo.OriginalName, photo.Size = name, sizes[i]
		if err := db.SavePhoto(photo); err != nil {
			t.Fatal(err)
		}
		ids[i] = photo.ID
		if _, err := db.db.Exec("UPDATE photos SET is_favorite=1, favorited_at=? WHERE id=?", dates[i], photo.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.db.Exec("UPDATE photos SET is_super_favorite=1 WHERE id IN (?, ?)", ids[0], ids[4]); err != nil {
		t.Fatal(err)
	}
	if err := db.SoftDeletePhoto(ids[3], 1, 1); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sort string
		asc  bool
		want []int64
	}{
		{"media_time", true, []int64{ids[0], ids[4], ids[1], ids[2]}},
		{"media_time", false, []int64{ids[4], ids[0], ids[2], ids[1]}},
		{"favorite_time", false, []int64{ids[4], ids[0], ids[1], ids[2]}},
		{"size", false, []int64{ids[4], ids[0], ids[2], ids[1]}},
		{"name", true, []int64{ids[4], ids[0], ids[1], ids[2]}},
	} {
		t.Run(tc.sort, func(t *testing.T) {
			params := storage.ListPhotosParams{UserID: 1, Sort: tc.sort, Reverse: tc.asc, Limit: 1}
			var got []int64
			for range tc.want {
				page, err := db.ListFavoritePhotos(params)
				if err != nil || len(page.Photos) != 1 {
					t.Fatalf("page=%+v err=%v", page, err)
				}
				got = append(got, page.Photos[0].ID)
				params.Cursor, params.SkipTotal = page.NextCursor, true
			}
			if !slices.Equal(got, tc.want) || params.Cursor != "" {
				t.Fatalf("got %v, want %v (remaining cursor: %q)", got, tc.want, params.Cursor)
			}
		})
	}
	// Changing the super-favorite flag must preserve when it was first added.
	if err := db.SetPhotoFavorite(ids[1], 1, true, true); err != nil {
		t.Fatal(err)
	}
	var upgradedDate int64
	if err := db.db.QueryRow("SELECT favorited_at FROM photos WHERE id=?", ids[1]).Scan(&upgradedDate); err != nil || upgradedDate != dates[1] {
		t.Fatalf("upgraded date=%d err=%v", upgradedDate, err)
	}
	if err := db.SetPhotoFavorite(ids[0], 1, false, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPhotoFavorite(ids[0], 1, true, false); err != nil {
		t.Fatal(err)
	}
	var readdedDate int64
	if err := db.db.QueryRow("SELECT favorited_at FROM photos WHERE id=?", ids[0]).Scan(&readdedDate); err != nil || readdedDate <= 0 {
		t.Fatalf("re-added date=%d err=%v", readdedDate, err)
	}
}
