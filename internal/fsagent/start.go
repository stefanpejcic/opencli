package fsagent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"opencli/internal/rx"
)

// Bin is the small binary with only the agent, a server without it runs opencli fs-agent under podman unshare
const Bin = "/usr/local/opencli/opencli-fsagent"

var userRE = rx.New(`^[a-z0-9_][a-z0-9_.-]{0,63}$`)

// ValidUser is true for a name that can be an account
func ValidUser(u string) bool { return userRE.MatchString(u) }

// RunAccount serves the socket systemd passed in, inside the account's user namespace
func RunAccount(user string) int {
	logger := log.New(os.Stderr, "", 0)
	fail := func(err error) int {
		logger.Println("fs-agent:", err)
		return 1
	}
	// root here is the account itself
	if os.Getuid() != 0 {
		return fail(errors.New("not in the account's user namespace"))
	}
	home := "/home/" + user
	// tests point it elsewhere, the namespace is what limits the agent anyway
	if h := os.Getenv("OPENCLI_FSAGENT_HOME"); h != "" {
		home = h
	}
	a, err := New(home)
	if err != nil {
		return fail(err)
	}
	a.Logf = logger.Printf
	l, err := Listener()
	if err != nil {
		return fail(err)
	}
	// quits after 10 minutes without the panel, the socket starts it again
	if err := a.Serve(l, 10*time.Minute); err != nil {
		return fail(err)
	}
	return 0
}

// Start runs as the account with CAP_DAC_OVERRIDE for the cgroup move, then turns into the agent inside podman's own namespace.
// Nothing stays behind as its parent, and joining a namespace isn't stopped by AppArmor like making one is.
func Start(user string) int {
	uid := os.Getuid()
	cgErr := joinSlice("/sys/fs/cgroup", uid)
	// before anything of the account is read or run
	if err := dropCaps(); err != nil {
		fmt.Fprintln(os.Stderr, "fs-agent: can't drop capabilities:", err)
		return 1
	}
	if uid == 0 {
		fmt.Fprintln(os.Stderr, "opencli-fsagent start runs as the account")
		return 1
	}
	err := cgErr
	if err == nil {
		var pid int
		if pid, err = pausePID(); err == nil {
			err = syscall.Exec("/usr/bin/nsenter", []string{"nsenter", "-U", "-m", "-t", strconv.Itoa(pid), "--", Bin, "run", user}, os.Environ())
		}
	}
	fmt.Fprintln(os.Stderr, "fs-agent: using podman unshare:", err)
	err = syscall.Exec("/usr/bin/podman", []string{"podman", "unshare", "/usr/local/opencli/opencli", "fs-agent", user}, os.Environ())
	fmt.Fprintln(os.Stderr, "fs-agent:", err)
	return 1
}

// joinSlice moves this process under user-<uid>.slice, what the agent runs then counts to the account's limits
func joinSlice(root string, uid int) error {
	slice := filepath.Join(root, "user.slice", fmt.Sprintf("user-%d.slice", uid))
	if _, err := os.Stat(slice); err != nil {
		return err
	}
	dir := filepath.Join(slice, "openpanel-fsagent")
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(strconv.Itoa(os.Getpid())), 0)
}

// dropCaps leaves no capability in any thread, podman run by it reads the account's own config
func dropCaps() error {
	const prCapAmbient, clearAll = 47, 4
	if _, _, e := syscall.AllThreadsSyscall6(syscall.SYS_PRCTL, prCapAmbient, clearAll, 0, 0, 0, 0); e != 0 {
		return e
	}
	hdr := struct {
		version uint32
		pid     int32
	}{0x20080522, 0}
	var data [6]uint32
	if _, _, e := syscall.AllThreadsSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0); e != 0 {
		return e
	}
	return nil
}

// pausePID is the process that holds podman's namespaces of the account, podman makes one when there is none
func pausePID() (int, error) {
	file := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "libpod/tmp/pause.pid")
	pid, err := readPause(file)
	if err == nil {
		return pid, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "/usr/bin/podman", "unshare", "true").CombinedOutput(); err != nil {
		return 0, fmt.Errorf("podman unshare: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return readPause(file)
}

// readPause checks the process still is a podman namespace with the account's subuids, a pid can be reused after a crash
func readPause(file string) (int, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid < 2 {
		return 0, errors.New("no pid in " + file)
	}
	m, err := readMap(fmt.Sprintf("/proc/%d/uid_map", pid))
	if err != nil {
		return 0, err
	}
	if len(m) < 2 || m[0][0] != 0 || m[0][1] != int64(os.Getuid()) {
		return 0, fmt.Errorf("process %d is not podman's namespace", pid)
	}
	return pid, nil
}
