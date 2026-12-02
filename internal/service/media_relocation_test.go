package service

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"echogallery/internal/media"
	"echogallery/internal/storage"
	"echogallery/internal/storage/sqlite"
)

func TestMoveAndRenameMediaWithSubtitle(t *testing.T) {
	root := t.TempDir()
	db, err := sqlite.New(filepath.Join(t.TempDir(), "metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := NewPhotoServiceWithoutWarmup(db, root, t.TempDir(), "")
	const userID = 1
	now := time.Now()
	folder := &storage.Album{Name: "🐱", SourceRelPath: "🐱", SourceKind: "folder", CreatedBy: userID, CreatedAt: now}
	personal := &storage.Album{Name: "Favorites", CreatedBy: userID, CreatedAt: now}
	for _, album := range []*storage.Album{folder, personal} {
		if err := db.CreateAlbum(album); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, folder.Name), 0755); err != nil {
		t.Fatal(err)
	}
	photo := &storage.Photo{
		UUID: "test-video", OriginalName: "café.mp4", SourceRelPath: folder.Name + "/café.mp4",
		MediaKind: storage.MediaKindVideo, UploadedBy: userID, TakenAt: now, UploadedAt: now,
	}
	video := filepath.Join(root, photo.SourceRelPath)
	subtitle := filepath.Join(filepath.Dir(video), "cafe\u0301.SRT")
	for path, contents := range map[string]string{video: "video bytes", subtitle: "subtitle bytes"} {
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SavePhoto(photo); err != nil {
		t.Fatal(err)
	}
	for _, album := range []*storage.Album{folder, personal} {
		if err := db.AddPhotoToAlbum(album.ID, photo.ID, userID); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RefreshFolderAlbumCovers(userID); err != nil {
		t.Fatal(err)
	}

	// A subtitle collision must leave both the original files and the index untouched.
	blocker := filepath.Join(filepath.Dir(video), "after.srt")
	if err := os.WriteFile(blocker, []byte("other captions"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RenameMedia(photo.ID, userID, "after"); !errors.Is(err, ErrMediaRelocationConflict) {
		t.Fatalf("expected subtitle conflict, got %v", err)
	}
	assertFile := func(path, contents string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || string(data) != contents {
			t.Fatalf("read %q: %q, %v", path, data, err)
		}
	}
	assertFile(video, "video bytes")
	assertFile(subtitle, "subtitle bytes")
	assertFile(blocker, "other captions")
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	renamed, err := svc.RenameMedia(photo.ID, userID, "after")
	if err != nil {
		t.Fatal(err)
	}
	renamedVideo := svc.MediaPath(renamed)
	renamedSubtitle := filepath.Join(filepath.Dir(video), "after.SRT")
	assertFile(renamedSubtitle, "subtitle bytes")
	if renamed.UUID != photo.UUID || renamed.OriginalName != "after.mp4" {
		t.Fatalf("unexpected renamed media: %+v", renamed)
	}
	if id := media.ExternalSRTPath(renamedVideo); filepath.Base(id) != "after.SRT" && filepath.Base(id) != "after.srt" {
		t.Fatalf("renamed video did not match its subtitle: %s", id)
	}

	// A database path already owned by another record must roll back both moves.
	occupied := *photo
	occupied.ID, occupied.UUID, occupied.SourceRelPath = 0, "occupied", "after.mp4"
	if err := db.SavePhoto(&occupied); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MoveMediaToFolder([]int64{photo.ID}, userID, 0); !errors.Is(err, storage.ErrMediaPathConflict) {
		t.Fatalf("expected database path conflict, got %v", err)
	}
	assertFile(renamedVideo, "video bytes")
	assertFile(renamedSubtitle, "subtitle bytes")
	if _, err := os.Stat(filepath.Join(root, "after.mp4")); !os.IsNotExist(err) {
		t.Fatalf("target video was left behind: %v", err)
	}
	if err := db.HardDeletePhoto(occupied.ID, userID); err != nil {
		t.Fatal(err)
	}

	moved, err := svc.MoveMediaToFolder([]int64{photo.ID, photo.ID}, userID, 0)
	if err != nil || !slices.Equal(moved, []int64{photo.ID}) {
		t.Fatalf("move to root: %v, %v", moved, err)
	}
	assertFile(filepath.Join(root, "after.mp4"), "video bytes")
	assertFile(filepath.Join(root, "after.SRT"), "subtitle bytes")
	for _, path := range []string{renamedVideo, renamedSubtitle} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("old file still exists: %s (%v)", path, err)
		}
	}
	albums, err := db.ListAlbumsForPhoto(photo.ID, userID)
	if err != nil {
		t.Fatal(err)
	}
	var rootAlbum *storage.Album
	for _, a := range albums {
		if a.Name == rootFolderAlbumName {
			rootAlbum = a
		}
	}
	if rootAlbum == nil || !slices.ContainsFunc(albums, func(a *storage.Album) bool { return a.ID == personal.ID }) {
		t.Fatalf("root and personal links were not both present: %v", albums)
	}
	oldFolder, err := db.GetAlbumByID(folder.ID, userID)
	if err != nil || oldFolder.PhotoCount != 0 || oldFolder.CoverUUID != "" {
		t.Fatalf("old folder still references the moved video: %+v (%v)", oldFolder, err)
	}
	page, err := db.ListAlbumPhotos(storage.ListAlbumPhotosParams{AlbumID: rootAlbum.ID, UserID: userID, Limit: 10})
	if err != nil || len(page.Photos) != 1 || page.Photos[0].UUID != photo.UUID {
		t.Fatalf("moved video is missing in the root album: %+v (%v)", page, err)
	}

	// Another video may share the same subtitle. Moving only one video keeps
	// the original subtitle available to the video that stayed behind.
	sibling := filepath.Join(root, "after.mov")
	if err := os.WriteFile(sibling, []byte("other video"), 0600); err != nil {
		t.Fatal(err)
	}
	moved, err = svc.MoveMediaToFolder([]int64{photo.ID}, userID, folder.ID)
	if err != nil || !slices.Equal(moved, []int64{photo.ID}) {
		t.Fatalf("move to existing folder: %v, %v", moved, err)
	}
	assertFile(filepath.Join(root, "after.SRT"), "subtitle bytes")
	assertFile(renamedSubtitle, "subtitle bytes")
	assertFile(renamedVideo, "video bytes")
	page, err = db.ListAlbumPhotos(storage.ListAlbumPhotosParams{AlbumID: folder.ID, UserID: userID, Limit: 10})
	if err != nil || len(page.Photos) != 1 || page.Photos[0].UUID != photo.UUID {
		t.Fatalf("moved video is missing in the destination folder: %+v (%v)", page, err)
	}
}
