package service

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"echogallery/internal/media"
	"echogallery/internal/storage"
)

var (
	ErrMoveFolder              = errors.New("invalid destination folder")
	ErrMediaRelocationConflict = errors.New("destination file or media record already exists")
	ErrRelocationMediaMissing  = errors.New("source media is unavailable")
	ErrMediaRelocationBusy     = errors.New("library is busy scanning or moving files")
)

type mediaFileMove struct {
	from, to   string
	sharedWith []string
}

func (s *PhotoService) RenameMedia(id int64, userID int64, name string) (*storage.Photo, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || strings.HasSuffix(name, ".") {
		return nil, fmt.Errorf("文件名无效")
	}
	for _, r := range name {
		if unicode.IsControl(r) || strings.ContainsRune(`/\\:*?"<>|`, r) {
			return nil, fmt.Errorf("文件名包含不支持的字符")
		}
	}
	upper := strings.ToUpper(strings.TrimRight(name, " ."))
	base := upper
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	if base == "CON" || base == "PRN" || base == "AUX" || base == "NUL" || (len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '1' && base[3] <= '9') {
		return nil, fmt.Errorf("文件名是系统保留名称")
	}
	if filepath.Ext(name) != "" {
		return nil, fmt.Errorf("请只输入文件名，不要输入扩展名")
	}
	if !s.scanMu.TryLock() {
		return nil, ErrMediaRelocationBusy
	}
	defer s.scanMu.Unlock()
	photo, oldPath, info, fromSource, err := s.mediaForRelocation(id, userID)
	if err != nil {
		return nil, err
	}
	newName := name + filepath.Ext(photo.OriginalName)
	if newName == filepath.Base(oldPath) {
		return photo, nil
	}
	newPath := filepath.Join(filepath.Dir(oldPath), newName)
	files, err := relocationFiles(photo, oldPath, newPath, cacheRelocationDirectories())
	if err != nil {
		return nil, err
	}
	sourceRelPath, storageRelPath := photo.SourceRelPath, photo.StorageRelPath
	if fromSource {
		sourceRelPath = filepath.ToSlash(filepath.Join(filepath.Dir(sourceRelPath), newName))
		existing, err := s.repo.GetPhotoBySourceRelPath(sourceRelPath, userID)
		if err != nil {
			return nil, err
		}
		if existing != nil && existing.ID != photo.ID {
			return nil, ErrMediaRelocationConflict
		}
	} else {
		sourceRelPath = ""
		storageRelPath, err = filepath.Rel(s.dataPath, newPath)
		if err != nil {
			return nil, err
		}
		storageRelPath = filepath.ToSlash(storageRelPath)
	}
	err = relocateMediaFiles(files, func() error {
		return s.repo.UpdatePhotoMediaPath(id, userID, sourceRelPath, storageRelPath, newName, info.Size(), info.ModTime().UnixNano())
	})
	if err != nil {
		return nil, err
	}
	photo.SourceRelPath, photo.StorageRelPath, photo.OriginalName = sourceRelPath, storageRelPath, newName
	photo.Size, photo.SourceModUnix = info.Size(), info.ModTime().UnixNano()
	return photo, s.scheduleAlbumDatabaseSync()
}

// MoveMediaToFolder moves files within the selected library. Album ID zero identifies its physical root.
func (s *PhotoService) MoveMediaToFolder(ids []int64, userID, albumID int64) ([]int64, error) {
	if !s.scanMu.TryLock() {
		return nil, ErrMediaRelocationBusy
	}
	defer s.scanMu.Unlock()
	folder := "."
	if albumID != 0 {
		album, err := s.repo.GetAlbumByID(albumID, userID)
		if err != nil {
			return nil, err
		}
		if !isAutoFolderAlbum(album) {
			return nil, ErrMoveFolder
		}
		if album.SourceRelPath == "" && strings.TrimSpace(album.Name) == rootFolderAlbumName {
			albumID = 0
		} else {
			folder = filepath.FromSlash(autoFolderAlbumPath(album))
			if folder == "" || folder == "." || !filepath.IsLocal(folder) {
				return nil, ErrMoveFolder
			}
		}
	}
	root, err := filepath.EvalSymlinks(s.sourcePath)
	if err != nil {
		return nil, errors.Join(ErrMoveFolder, err)
	}
	if err := verifyMediaDirectory(root, folder); err != nil {
		return nil, errors.Join(ErrMoveFolder, err)
	}
	paths := make(map[string]bool)
	seen := make(map[int64]bool)
	var moved []int64
	var updates []storage.Photo
	var files []mediaFileMove
	readDir := cacheRelocationDirectories()
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		photo, oldPath, info, fromSource, err := s.mediaForRelocation(id, userID)
		if err != nil {
			return nil, err
		}
		name := filepath.Base(oldPath)
		if filepath.Dir(oldPath) == filepath.Join(s.sourcePath, folder) {
			continue
		}
		if !fromSource {
			name = photo.OriginalName
			if !filepath.IsLocal(name) || name != filepath.Base(name) {
				return nil, ErrRelocationMediaMissing
			}
		}
		newPath := filepath.Join(s.sourcePath, folder, name)
		newRel := filepath.ToSlash(filepath.Join(folder, name))
		pair, err := relocationFiles(photo, oldPath, newPath, readDir)
		if err != nil {
			return nil, err
		}
		files = append(files, pair...)
		for _, rel := range []string{photo.SourceRelPath, newRel} {
			if filepath.Dir(rel) == "." {
				paths[""] = true
			}
			for _, path := range folderAlbumPathsForSourceRelPath(rel) {
				paths[path] = true
			}
		}
		if !fromSource {
			photo.StorageRelPath = ""
		}
		photo.SourceRelPath = newRel
		photo.Size, photo.SourceModUnix = info.Size(), info.ModTime().UnixNano()
		updates = append(updates, *photo)
		moved = append(moved, id)
	}
	if len(updates) == 0 {
		return []int64{}, nil
	}
	if err := relocateMediaFiles(files, func() error {
		return s.repo.MovePhotosToFolder(userID, albumID, updates, paths)
	}); err != nil {
		return nil, err
	}
	return moved, s.scheduleAlbumDatabaseSync()
}

// Resolve the source once and reject symlinked entries so writes stay in the selected library.
func (s *PhotoService) mediaForRelocation(id, userID int64) (*storage.Photo, string, os.FileInfo, bool, error) {
	photo, err := s.repo.GetPhotoByID(id, userID)
	if err != nil {
		return nil, "", nil, false, err
	}
	if photo == nil {
		return nil, "", nil, false, ErrRelocationMediaMissing
	}
	if photo.SourceRelPath != "" {
		path, info, err := relocationSource(s.sourcePath, filepath.FromSlash(photo.SourceRelPath))
		if err == nil {
			return photo, path, info, true, nil
		}
		if !os.IsNotExist(err) {
			return nil, "", nil, false, errors.Join(ErrRelocationMediaMissing, err)
		}
	}
	rel := filepath.FromSlash(photo.StorageRelPath)
	if rel == "" {
		rel = photo.UUID + filepath.Ext(photo.OriginalName)
	}
	path, info, err := relocationSource(s.dataPath, rel)
	if err != nil {
		return nil, "", nil, false, errors.Join(ErrRelocationMediaMissing, err)
	}
	return photo, path, info, false, nil
}

func relocationSource(root, rel string) (string, os.FileInfo, error) {
	if !filepath.IsLocal(rel) {
		return "", nil, ErrRelocationMediaMissing
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", nil, err
	}
	if err := verifyMediaDirectory(realRoot, filepath.Dir(rel)); err != nil {
		return "", nil, err
	}
	path := filepath.Join(root, rel)
	info, err := os.Lstat(path)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, ErrRelocationMediaMissing
	}
	return path, info, nil
}

func verifyMediaDirectory(root, rel string) error {
	dir := filepath.Join(root, rel)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if resolved != dir {
		return ErrMoveFolder
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return ErrMoveFolder
	}
	return nil
}

func cacheRelocationDirectories() func(string) ([]os.DirEntry, error) {
	cache := make(map[string][]os.DirEntry)
	return func(dir string) ([]os.DirEntry, error) {
		if entries, ok := cache[dir]; ok {
			return entries, nil
		}
		entries, err := os.ReadDir(dir)
		if err == nil {
			cache[dir] = entries
		}
		return entries, err
	}
}

func relocationFiles(photo *storage.Photo, oldPath, newPath string, readDir func(string) ([]os.DirEntry, error)) ([]mediaFileMove, error) {
	files := []mediaFileMove{{from: oldPath, to: newPath}}
	if photo.MediaKind != storage.MediaKindVideo {
		return files, nil
	}
	subtitle, err := media.MatchExternalSRT(oldPath, readDir)
	if err != nil {
		return nil, err
	}
	if subtitle == "" {
		return files, nil
	}
	info, err := os.Lstat(subtitle)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrRelocationMediaMissing
	}
	newSubtitle := strings.TrimSuffix(newPath, filepath.Ext(newPath)) + filepath.Ext(subtitle)
	if subtitle == newSubtitle {
		return files, nil
	}
	// Different video extensions can share a sidecar. Keep a copy for the other video.
	dir := filepath.Dir(oldPath)
	entries, err := readDir(dir)
	if err != nil {
		return nil, err
	}
	base := normalizedMediaStem(oldPath)
	var sharedWith []string
	for _, entry := range entries {
		name := entry.Name()
		if name == filepath.Base(oldPath) || entry.IsDir() || !media.IsSupportedVideoFilename(name) {
			continue
		}
		if !strings.EqualFold(base, normalizedMediaStem(name)) {
			continue
		}
		sibling := filepath.Join(dir, name)
		// Some filesystems return the same entry in a different Unicode form.
		if filepath.Ext(name) == filepath.Ext(oldPath) && norm.NFC.String(name) == norm.NFC.String(filepath.Base(oldPath)) {
			sourceInfo, sourceErr := os.Stat(oldPath)
			siblingInfo, siblingErr := entry.Info()
			if sourceErr == nil && siblingErr == nil && os.SameFile(sourceInfo, siblingInfo) {
				continue
			}
		}
		path, err := media.MatchExternalSRT(sibling, readDir)
		if err != nil {
			return nil, err
		}
		if path == "" {
			continue
		}
		match, err := os.Stat(path)
		if err == nil && os.SameFile(info, match) {
			sharedWith = append(sharedWith, sibling)
		}
	}
	// Check normalized matches as well as the exact destination, so an existing
	// NFD subtitle or a differently cased extension cannot get shadowed.
	existing, err := media.MatchExternalSRT(newPath, readDir)
	if err != nil {
		return nil, err
	}
	if existing != "" && existing != subtitle {
		return nil, ErrMediaRelocationConflict
	}
	return append(files, mediaFileMove{from: subtitle, to: newSubtitle, sharedWith: sharedWith}), nil
}

func normalizedMediaStem(path string) string {
	name := filepath.Base(path)
	return norm.NFC.String(strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name))))
}

func relocateMediaFiles(files []mediaFileMove, updateRecords func() error) error {
	mediaMoving := make(map[string]bool)
	for _, file := range files {
		if !strings.EqualFold(filepath.Ext(file.from), ".srt") {
			mediaMoving[file.from] = true
		}
	}
	unique := make(map[string]mediaFileMove, len(files))
	var plan []mediaFileMove
	lastBySource := make(map[string]string)
	for _, file := range files {
		if existing, ok := unique[file.to]; ok {
			if existing.from == file.from {
				continue
			}
			return ErrMediaRelocationConflict
		}
		if _, err := os.Lstat(file.to); err == nil {
			return ErrMediaRelocationConflict
		} else if !os.IsNotExist(err) {
			return err
		}
		unique[file.to] = file
		lastBySource[file.from] = file.to
		plan = append(plan, file)
	}
	keepSource := func(file mediaFileMove) bool {
		if file.to != lastBySource[file.from] {
			return true
		}
		for _, sibling := range file.sharedWith {
			if !mediaMoving[sibling] {
				return true
			}
		}
		return false
	}
	rollback := func(count int, cause error) error {
		for i := count - 1; i >= 0; i-- {
			file := plan[i]
			var err error
			if keepSource(file) {
				err = os.Remove(file.to)
			} else {
				err = moveMediaFile(file.to, file.from, false)
			}
			if err != nil {
				cause = errors.Join(cause, fmt.Errorf("restore %q: %w", file.from, err))
			}
		}
		return cause
	}
	for i, file := range plan {
		if err := moveMediaFile(file.from, file.to, keepSource(file)); err != nil {
			return rollback(i, err)
		}
	}
	if err := updateRecords(); err != nil {
		return rollback(len(plan), err)
	}
	return nil
}

// Reserve the target exclusively to avoid overwriting a file created after preflight.
func moveMediaFile(from, to string, keepSource bool) error {
	target, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if os.IsExist(err) {
		return ErrMediaRelocationConflict
	}
	if err != nil {
		return err
	}
	if keepSource {
		err = copyRelocatedFile(from, target)
	} else {
		err = target.Close()
		if err == nil {
			err = os.Rename(from, to)
		}
		// Windows reports ERROR_NOT_SAME_DEVICE (17) for a cross-volume rename.
		if errors.Is(err, syscall.EXDEV) || (runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(17))) {
			target, err = os.OpenFile(to, os.O_WRONLY, 0)
			if err == nil {
				err = copyRelocatedFile(from, target)
			}
			if err == nil {
				err = os.Remove(from)
			}
		}
	}
	if err != nil {
		return errors.Join(err, os.Remove(to))
	}
	return nil
}

func copyRelocatedFile(from string, target *os.File) error {
	source, err := os.Open(from)
	if err != nil {
		return errors.Join(err, target.Close())
	}
	defer source.Close()
	info, err := source.Stat()
	if err == nil {
		_, err = io.Copy(target, source)
	}
	if err = errors.Join(err, target.Close()); err != nil {
		return err
	}
	if err := os.Chmod(target.Name(), info.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(target.Name(), info.ModTime(), info.ModTime())
}
