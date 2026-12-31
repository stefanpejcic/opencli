package update

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCleanOpencliDirKeepsFileAgent(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"opencli", "opencli-fsagent", "aliases.txt", "old.sh"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cleanOpencliDir(dir)
	for f, want := range map[string]bool{"opencli": true, "opencli-fsagent": true, "aliases.txt": true, "old.sh": false} {
		if _, err := os.Stat(filepath.Join(dir, f)); (err == nil) != want {
			t.Errorf("%s: kept %v, want %v", f, err == nil, want)
		}
	}
}

// a bad download keeps the working agent
func TestUpdateFSAgent(t *testing.T) {
	asset := "opencli-fsagent-" + runtime.GOARCH
	good, broken := "#!/bin/sh\necho new\n", "#!/bin/sh\nexit 3\n"
	sum := func(s string) string { return fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(s)), asset) }
	for _, tc := range []struct{ name, body, sums, want string }{
		{"good", good, sum(good), good},
		{"wrong checksum", good, sum("x"), "old"},
		{"not in the release yet", good, "", "old"},
		{"doesn't run", broken, sum(broken), "old"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/" + asset:
				fmt.Fprint(w, tc.body)
			case "/SHA256SUMS":
				fmt.Fprint(w, tc.sums)
			default:
				http.NotFound(w, r)
			}
		}))
		dir := t.TempDir()
		bin := filepath.Join(dir, "opencli-fsagent")
		if err := os.WriteFile(bin, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
		(&updater{out: io.Discard, errw: io.Discard}).updateFSAgent(srv.URL+"/", dir)
		srv.Close()
		if b, _ := os.ReadFile(bin); string(b) != tc.want {
			t.Errorf("%s: %q", tc.name, b)
		}
		if left, _ := os.ReadDir(dir); len(left) != 1 {
			t.Errorf("%s: files left behind", tc.name)
		}
	}
}
