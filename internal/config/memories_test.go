package config

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestMemoriesIsolationAndConcurrentMerge(t *testing.T) {
	cfg := &Config{AppDataDir: t.TempDir(), ActiveLibraryID: "one"}
	entries, err := UpdateMemories(cfg, "alice", nil)
	if err != nil || len(entries) != 0 {
		t.Fatalf("fresh history = %v, %v", entries, err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := UpdateMemories(cfg, "alice", func(entries []MemoryEntry) []MemoryEntry {
				return append(entries, MemoryEntry{UUID: fmt.Sprint(i), ViewedAt: time.Now().UTC()})
			})
			if err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	entries, err = UpdateMemories(cfg, "alice", nil)
	if err != nil || len(entries) != 20 {
		t.Fatalf("merged history = %d, %v", len(entries), err)
	}
	for _, scope := range []struct{ user, library string }{{"bob", "one"}, {"alice", "two"}} {
		other := *cfg
		other.ActiveLibraryID = scope.library
		entries, err := UpdateMemories(&other, scope.user, nil)
		if err != nil || len(entries) != 0 {
			t.Fatalf("scope %#v leaked history: %v, %v", scope, entries, err)
		}
	}
	_, err = UpdateMemories(cfg, "alice", func([]MemoryEntry) []MemoryEntry { return nil })
	if err != nil {
		t.Fatal(err)
	}
	entries, err = UpdateMemories(cfg, "alice", nil)
	if err != nil || len(entries) != 0 {
		t.Fatalf("clear did not persist: %v, %v", entries, err)
	}
}

func TestMemoriesBoundAndRevisit(t *testing.T) {
	cfg := &Config{AppDataDir: t.TempDir(), ActiveLibraryID: "one"}
	now := time.Now().UTC()
	entries, err := UpdateMemories(cfg, "alice", func([]MemoryEntry) []MemoryEntry {
		entries := []MemoryEntry{{UUID: "0", ViewedAt: now.Add(time.Hour)}}
		for i := 0; i < 130; i++ {
			entries = append(entries, MemoryEntry{UUID: fmt.Sprint(i), ViewedAt: now.Add(time.Duration(i) * time.Second)})
		}
		return entries
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != MemoryLimit || entries[0].UUID != "0" {
		t.Fatalf("incorrect bound/revisit: %v", entries)
	}
	entries, err = UpdateMemories(cfg, "alice", nil)
	if err != nil || len(entries) != MemoryLimit || !entries[0].ViewedAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("persistence: %v, %v", entries, err)
	}
}
