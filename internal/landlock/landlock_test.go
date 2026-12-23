package landlock

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// the limits can't be undone, so they are tried in a child process
func TestMain(m *testing.M) {
	d := os.Getenv("LANDLOCK_DIR")
	if d == "" {
		os.Exit(m.Run())
	}
	if err := Restrict([]Rule{{d + "/full", Full}, {d + "/edit", Edit}, {d + "/one", Read}, {d + "/missing", Full}, {"/usr", Read}, {"/lib", Read}, {"/lib64", Read}, {"/bin", Read}}); err != nil {
		if errors.Is(err, ErrUnsupported) {
			os.Exit(77)
		}
		fmt.Println(err)
		os.Exit(1)
	}
	bad := false
	check := func(what string, err error, want bool) {
		if (err == nil) != want {
			fmt.Printf("%s: %v\n", what, err)
			bad = true
		}
	}
	read := func(p string) error { _, err := os.ReadFile(p); return err }
	check("write full", os.WriteFile(d+"/full/a", []byte("x"), 0o600), true)
	check("mkdir full", os.Mkdir(d+"/full/sub", 0o700), true)
	check("move between dirs", os.Rename(d+"/full/a", d+"/full/sub/a"), true)
	check("remove full", os.RemoveAll(d+"/full/sub"), true)
	check("edit existing", os.WriteFile(d+"/edit/f", []byte("y"), 0o600), true)
	check("make in edit", os.WriteFile(d+"/edit/new", nil, 0o600), false)
	check("remove in edit", os.Remove(d+"/edit/f"), false)
	check("read one", read(d+"/one"), true)
	check("read secret", read(d+"/secret"), false)
	check("write outside", os.WriteFile(d+"/new", nil, 0o600), false)
	check("child reads secret", exec.Command("cat", d+"/secret").Run(), false)
	// every thread has it, not only the one that asked
	done := make(chan error)
	for range 50 {
		go func() { done <- read(d + "/secret") }()
	}
	for range 50 {
		check("goroutine reads secret", <-done, false)
	}
	if bad {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestRestrict(t *testing.T) {
	d := t.TempDir()
	for _, s := range []string{"full", "edit"} {
		os.Mkdir(filepath.Join(d, s), 0o700)
	}
	for _, f := range []string{"edit/f", "one", "secret"} {
		os.WriteFile(filepath.Join(d, f), []byte("s"), 0o600)
	}
	c := exec.Command(os.Args[0])
	c.Env = append(os.Environ(), "LANDLOCK_DIR="+d)
	out, err := c.CombinedOutput()
	if c.ProcessState.ExitCode() == 77 {
		t.Skip("this kernel has no usable landlock")
	}
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
