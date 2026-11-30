package domains

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeGz(t *testing.T, p, s string) {
	t.Helper()
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	gz.Write([]byte(s))
	gz.Close()
	f.Close()
}

func TestStatsLogFiles(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "access.log")
	os.WriteFile(log, []byte("today\n"), 0o644)
	os.WriteFile(log+".1", []byte("yesterday\n"), 0o644)
	writeGz(t, log+".2.gz", "two days ago\n")
	writeGz(t, log+".4.gz", "past a gap\n")

	files, total := statsLogFiles(log, 7, 1<<30)
	want := []string{log + ".2.gz", log + ".1", log}
	if strings.Join(files, ",") != strings.Join(want, ",") || total != int64(len("today\nyesterday\ntwo days ago\n")) {
		t.Fatalf("got %v %d, want %v (a gap in the numbering ends the walk)", files, total, want)
	}
	in, closeAll := statsReader(files)
	b, _ := io.ReadAll(in)
	closeAll()
	if string(b) != "two days ago\nyesterday\ntoday\n" {
		t.Errorf("stream should run oldest first: %q", b)
	}

	if files, _ := statsLogFiles(log, 1, 1<<30); len(files) != 1 {
		t.Errorf("one day is just the current log: %v", files)
	}
	if files, _ := statsLogFiles(log, 7, 12); len(files) != 1 {
		t.Errorf("the byte budget should drop older days but keep the current one: %v", files)
	}

	// empty today, traffic yesterday still makes a report
	os.WriteFile(log, nil, 0o644)
	if _, total := statsLogFiles(log, 7, 1<<30); total == 0 {
		t.Error("yesterday's lines should count when today is still empty")
	}
}
