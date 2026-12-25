package conf

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestSedFileKeepsChangesMadeAtOnce(t *testing.T) {
	old := LockDir
	LockDir = t.TempDir()
	defer func() { LockDir = old }()
	f := filepath.Join(t.TempDir(), "x.conf")
	if err := os.WriteFile(f, []byte("start\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			SedFile(f, func(l []string) []string { return append(l, "line "+strconv.Itoa(i)) })
		})
	}
	wg.Wait()
	if n := strings.Count(Read(f), "\n"); n != 41 {
		t.Fatalf("%d lines, a change was lost", n)
	}
}
