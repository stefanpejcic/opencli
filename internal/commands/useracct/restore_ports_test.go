package useracct

import (
	"os"
	"strings"
	"testing"
)

func TestRestoreNotRunningSaysWhy(t *testing.T) {
	why, then := restoreNotRunning(true, true, "rootlessport listen tcp 127.0.0.1:32779:\nbind: address already in use", "httpd:alpine")
	if why != "rootlessport listen tcp 127.0.0.1:32779: bind: address already in use" || strings.Contains(then, "image") {
		t.Fatal(why, then)
	}
	if why, _ = restoreNotRunning(true, true, "", "httpd:alpine"); why != "it did not start" {
		t.Fatal(why)
	}
	if why, then = restoreNotRunning(true, false, "", "httpd:alpine"); !strings.Contains(why, "image httpd:alpine is not available") || !strings.Contains(then, "image") {
		t.Fatal(why, then)
	}
	if why, _ = restoreNotRunning(false, false, "", "httpd:alpine"); strings.Contains(why, "image") {
		t.Fatal(why)
	}
}

func TestRestoreUnderNewName(t *testing.T) {
	h := t.TempDir()
	os.MkdirAll(h+"/docker-data/volumes/ana_html_data/_data", 0o755)
	os.MkdirAll(h+"/docker-data/volumes/other", 0o755)
	os.MkdirAll(h+"/.config/containers", 0o755)
	os.WriteFile(h+"/.config/containers/storage.conf", []byte("graphroot = \"/home/ana/docker-data\"\n"), 0o644)
	os.WriteFile(h+"/.env", []byte("USERNAME=\"ana\"\nCONTEXT=\"ana\"\nDB=\"ana\"\n"), 0o640)
	os.Symlink("/home/ana/docker-data/volumes/ana_html_data/_data/", h+"/files")
	if err := renameRestoredHome(h, "ana", "bob"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(h + "/.config/containers/storage.conf"); string(b) != "graphroot = \"/home/bob/docker-data\"\n" {
		t.Fatal(string(b))
	}
	if b, _ := os.ReadFile(h + "/.env"); string(b) != "USERNAME=\"bob\"\nCONTEXT=\"bob\"\nDB=\"ana\"\n" {
		t.Fatal(string(b))
	}
	if l, _ := os.Readlink(h + "/files"); l != "/home/bob/docker-data/volumes/bob_html_data/_data/" {
		t.Fatal(l)
	}
	for _, d := range []string{"bob_html_data/_data", "other"} {
		if _, err := os.Stat(h + "/docker-data/volumes/" + d); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRestoredUserID(t *testing.T) {
	h := t.TempDir()
	os.WriteFile(h+"/.env", []byte("CONTEXT=\"ana\"\nUSER_ID=\"1016\"\nDB_USER_ID=\"1016\"\n"), 0o640)
	if err := setHomeUID(h, "1017"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(h + "/.env"); string(b) != "CONTEXT=\"ana\"\nUSER_ID=\"1017\"\nDB_USER_ID=\"1016\"\n" {
		t.Fatal(string(b))
	}
	// a link in an archive must not be followed
	os.WriteFile(h+"/other", []byte("USER_ID=1\n"), 0o644)
	os.Remove(h + "/.env")
	os.Symlink("other", h+"/.env")
	setHomeUID(h, "1017")
	if b, _ := os.ReadFile(h + "/other"); string(b) != "USER_ID=1\n" {
		t.Fatal(string(b))
	}
}
