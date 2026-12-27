package domains

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"opencli/internal/sh"
)

func TestListQueryStopsWaiting(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "mariadb"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o755)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	old := listTimeout
	listTimeout = 200 * time.Millisecond
	defer func() { listTimeout = old }()

	start := time.Now()
	if _, err := listQuery("SELECT 1"); !errors.Is(err, sh.ErrTimeout) {
		t.Fatalf("got %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("waited %s", d)
	}
}
