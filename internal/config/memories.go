package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const MemoryLimit = 120

// Memories belong to a server user, independently of a device or library DB.
// UUIDs prevent reused numeric IDs from pointing history at unrelated media.
type MemoryEntry struct {
	UUID     string    `json:"uuid"`
	ViewedAt time.Time `json:"viewed_at"`
}

var memoriesMu sync.Mutex

func memoryLibraryKey(cfg *Config) string {
	if id := strings.TrimSpace(cfg.ActiveLibraryID); id != "" {
		return id
	}
	return filepath.Clean(cfg.StoragePath)
}

// UpdateMemories serializes read/modify/write across requests and devices. A nil
// update only reads; a missing file is an empty history, never a seeded list.
func UpdateMemories(cfg *Config, username string, update func([]MemoryEntry) []MemoryEntry) ([]MemoryEntry, error) {
	memoriesMu.Lock()
	defer memoriesMu.Unlock()
	appDataDir := cfg.AppDataDir
	if appDataDir == "" {
		var err error
		appDataDir, err = DefaultAppDataDir()
		if err != nil {
			return nil, err
		}
	}
	// Resolving history must not normalize/mutate the active library config.
	dir := filepath.Join(appDataDir, profilesDirName, ProfileSlug(username))
	path := filepath.Join(dir, "memories.json")
	libraries := map[string][]MemoryEntry{}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(data, &libraries); err != nil {
			return nil, err
		}
		if libraries == nil {
			libraries = map[string][]MemoryEntry{}
		}
	}
	key := memoryLibraryKey(cfg)
	entries := append([]MemoryEntry{}, libraries[key]...)
	if update == nil {
		return entries, nil
	}
	entries = update(entries)
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].ViewedAt.After(entries[j].ViewedAt) })
	seen := map[string]bool{}
	clean := make([]MemoryEntry, 0, MemoryLimit)
	for _, entry := range entries {
		if entry.UUID == "" || seen[entry.UUID] || entry.ViewedAt.IsZero() {
			continue
		}
		seen[entry.UUID] = true
		clean = append(clean, entry)
		if len(clean) == MemoryLimit {
			break
		}
	}
	libraries[key] = clean
	data, err = json.Marshal(libraries)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, ".memories-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return nil, err
	}
	return clean, nil
}
