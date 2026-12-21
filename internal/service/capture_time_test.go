package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCaptureTimeForFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	check := func(modified time.Time, want time.Time) {
		t.Helper()
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := captureTime(path, info, time.Time{}); !got.Equal(want) {
			t.Fatalf("fallback = %v, want %v", got, want)
		}
		embedded := modified.Add(48 * time.Hour)
		if got := captureTime(path, info, embedded); !got.Equal(embedded) {
			t.Fatalf("metadata timestamp lost: got %v, want %v", got, embedded)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	created := fileCreationTime(path, info)
	future := time.Now().Truncate(time.Second).Add(24 * time.Hour)
	if created.IsZero() {
		check(future, future)
		return
	}
	check(future, created)
	older := created.Truncate(time.Second).Add(-24 * time.Hour)
	check(older, older)
}
