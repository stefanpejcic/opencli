package fsagent

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestJoinSlice(t *testing.T) {
	root := t.TempDir()
	if err := joinSlice(root, 1002); err == nil {
		t.Fatal("no slice of the account, nothing would limit it")
	}
	if _, err := os.Stat(filepath.Join(root, "user.slice")); err == nil {
		t.Fatal("made the slice itself")
	}
	leaf := filepath.Join(root, "user.slice/user-1002.slice/openpanel-fsagent")
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		t.Fatal(err)
	}
	// the kernel makes this one in a real cgroup
	procs := filepath.Join(leaf, "cgroup.procs")
	if err := os.WriteFile(procs, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := joinSlice(root, 1002); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(procs); string(b) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("cgroup.procs: %q", b)
	}
}

func TestReadPause(t *testing.T) {
	f := filepath.Join(t.TempDir(), "pause.pid")
	if _, err := readPause(f); err == nil {
		t.Fatal("missing file")
	}
	// this test itself is a process that isn't podman's namespace
	for _, s := range []string{"", "abc", "0", "1", "-5", "999999999", fmt.Sprint(os.Getpid())} {
		if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		if pid, err := readPause(f); err == nil {
			t.Errorf("%q taken as pid %d", s, pid)
		}
	}
}

func TestValidUser(t *testing.T) {
	for u, want := range map[string]bool{"demo": true, "a.b-c_1": true, "": false, "../x": false, "-t": false, "a b": false, strings.Repeat("a", 65): false} {
		if ValidUser(u) != want {
			t.Errorf("%q", u)
		}
	}
}
