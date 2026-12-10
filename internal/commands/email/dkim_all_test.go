package email

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestDkimMissing(t *testing.T) {
	domains, keys := t.TempDir(), t.TempDir()+"/"
	for _, f := range []string{"b.example.com.conf", "a.example.com.conf", "has-key.com.conf", "notes.txt", "bad name.conf"} {
		os.WriteFile(filepath.Join(domains, f), nil, 0o644)
	}
	// a suspended domain is a symlink, may not work on every filesystem
	os.Symlink(filepath.Join(domains, "a.example.com.conf"), filepath.Join(domains, "suspended.com.conf"))
	os.MkdirAll(keys+"has-key.com", 0o755)
	os.WriteFile(keys+"has-key.com/mail.txt", []byte("x"), 0o644)
	// a key folder without mail.txt still counts as missing
	os.MkdirAll(keys+"b.example.com", 0o755)

	got := dkimMissing(domains, keys)
	want := []string{"a.example.com", "b.example.com"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := dkimMissing(domains+"/nope", keys); len(got) != 0 {
		t.Fatalf("missing dir gave %v", got)
	}
}
