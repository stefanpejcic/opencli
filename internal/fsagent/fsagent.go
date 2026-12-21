// Package fsagent is the file agent of one account: it runs as the account inside its rootless user namespace,
// so it can touch every file of the account (its own uid and its subuids) and nothing else, and the OpenPanel
// container needs no file capabilities for /home. Files are opened here and the open fd goes back to the panel.
package fsagent

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Dir holds one socket per account, <user>.sock, made by openpanel-fsagent@<user>.socket
const Dir = "/run/openpanel/fs"

const maxFrame = 4 << 20

// Request is one operation, host uids/gids and host paths
type Request struct {
	Op    string   `json:"op"`
	Path  string   `json:"p,omitempty"`
	Path2 string   `json:"p2,omitempty"`
	Flag  int      `json:"flag,omitempty"`
	Mode  uint32   `json:"mode,omitempty"`
	UID   int      `json:"uid,omitempty"`
	GID   int      `json:"gid,omitempty"`
	Time  int64    `json:"t,omitempty"` // chtimes, unix ns
	Argv  []string `json:"argv,omitempty"`
	Env   []string `json:"env,omitempty"`
}

// Stat is what lstat/stat give back, uids already mapped to the host
type Stat struct {
	Name  string `json:"n"`
	Mode  uint32 `json:"m"` // fs.FileMode
	Size  int64  `json:"s"`
	MTime int64  `json:"t"` // unix ns
	UID   int    `json:"u"`
	GID   int    `json:"g"`
	Nlink uint64 `json:"l"`
	Ino   uint64 `json:"i"`
	Dev   uint64 `json:"d"`
}

// Response carries an errno (0 = fine) and the result of the op, an fd travels next to it
type Response struct {
	Errno int    `json:"e,omitempty"`
	Msg   string `json:"msg,omitempty"`
	Stat  *Stat  `json:"st,omitempty"`
	Ents  []Stat `json:"ents,omitempty"`
	Str   string `json:"str,omitempty"`
	Code  int    `json:"code,omitempty"`
	HasFD bool   `json:"fd,omitempty"`
}

// WriteFrame sends v as a length-prefixed JSON frame, fds ride along as SCM_RIGHTS
func WriteFrame(c *net.UnixConn, v any, fds ...int) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxFrame {
		return errors.New("frame too large")
	}
	msg := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(msg, uint32(len(b)))
	copy(msg[4:], b)
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	n, oobn, err := c.WriteMsgUnix(msg, oob, nil)
	if err == nil && (n != len(msg) || oobn != len(oob)) {
		err = io.ErrShortWrite
	}
	return err
}

// ReadFrame reads one frame into v and returns the fds that came with it
func ReadFrame(c *net.UnixConn, v any) ([]int, error) {
	head := make([]byte, 4)
	oob := make([]byte, syscall.CmsgSpace(4*4))
	n, oobn, _, _, err := c.ReadMsgUnix(head, oob)
	if err != nil {
		return nil, err
	}
	var fds []int
	if oobn > 0 {
		msgs, perr := syscall.ParseSocketControlMessage(oob[:oobn])
		if perr == nil {
			for _, m := range msgs {
				if got, rerr := syscall.ParseUnixRights(&m); rerr == nil {
					fds = append(fds, got...)
				}
			}
		}
	}
	closeAll := func() {
		for _, fd := range fds {
			syscall.Close(fd)
		}
	}
	if n < 4 {
		if _, err := io.ReadFull(c, head[n:]); err != nil {
			closeAll()
			return nil, err
		}
	}
	size := binary.BigEndian.Uint32(head)
	if size > maxFrame {
		closeAll()
		return nil, errors.New("frame too large")
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(c, body); err != nil {
		closeAll()
		return nil, err
	}
	if err := json.Unmarshal(body, v); err != nil {
		closeAll()
		return nil, err
	}
	return fds, nil
}

// idMap turns host ids into the ids of this user namespace and back, from /proc/self/{uid,gid}_map
type idMap [][3]int64 // inside, outside, count

func readMap(p string) (idMap, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var m idMap
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(l)
		if len(f) != 3 {
			continue
		}
		var e [3]int64
		for i := range f {
			if e[i], err = strconv.ParseInt(f[i], 10, 64); err != nil {
				return nil, err
			}
		}
		m = append(m, e)
	}
	return m, nil
}

const overflow = 65534

func (m idMap) toHost(in int) int {
	for _, e := range m {
		if int64(in) >= e[0] && int64(in) < e[0]+e[2] {
			return int(e[1] + int64(in) - e[0])
		}
	}
	return overflow
}

// toNS is -1 for a host id this namespace doesn't have, chown refuses those
func (m idMap) toNS(host int) int {
	for _, e := range m {
		if int64(host) >= e[1] && int64(host) < e[1]+e[2] {
			return int(e[0] + int64(host) - e[1])
		}
	}
	return -1
}

// Agent serves one account
type Agent struct {
	Home string // /home/<user>, every path must be under it
	// every op goes through it: a symlink the account made can't lead the agent out of the home, to host files the account's uid could read
	root *os.Root
	uids idMap
	gids idMap
	Logf func(string, ...any)
}

// New reads the id maps of the namespace it runs in
func New(home string) (*Agent, error) {
	a := &Agent{Home: filepath.Clean(home), Logf: func(string, ...any) {}}
	var err error
	if a.root, err = os.OpenRoot(a.Home); err != nil {
		return nil, err
	}
	if a.uids, err = readMap("/proc/self/uid_map"); err != nil {
		return nil, err
	}
	if a.gids, err = readMap("/proc/self/gid_map"); err != nil {
		return nil, err
	}
	return a, nil
}

// Serve answers on l until it closes, after idle with no connection open it returns so systemd can start it again on demand
func (a *Agent) Serve(l *net.UnixListener, idle time.Duration) error {
	var mu sync.Mutex
	open := 0
	last := time.Now()
	for {
		if idle > 0 {
			_ = l.SetDeadline(time.Now().Add(idle))
		}
		c, err := l.AcceptUnix()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				mu.Lock()
				quiet := open == 0 && time.Since(last) >= idle
				mu.Unlock()
				if quiet {
					return nil
				}
				continue
			}
			return err
		}
		mu.Lock()
		open++
		mu.Unlock()
		go func() {
			a.handle(c)
			mu.Lock()
			open--
			last = time.Now()
			mu.Unlock()
		}()
	}
}

func (a *Agent) handle(c *net.UnixConn) {
	defer c.Close()
	for {
		var req Request
		fds, err := ReadFrame(c, &req)
		if err != nil {
			return
		}
		resp, out := a.do(req, fds)
		for _, fd := range fds {
			syscall.Close(fd)
		}
		var send []int
		if out != nil {
			send = []int{int(out.Fd())}
			resp.HasFD = true
		}
		err = WriteFrame(c, resp, send...)
		if out != nil {
			out.Close()
		}
		if err != nil {
			return
		}
	}
}

// rel turns a host path into one relative to the home, the namespace keeps the agent to this account's files and the root to its home
func (a *Agent) rel(p string) (string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", syscall.EINVAL
	}
	for _, c := range strings.Split(p, "/") {
		if c == ".." {
			return "", syscall.EACCES
		}
	}
	c := filepath.Clean(p)
	if c == a.Home {
		return ".", nil
	}
	r, ok := strings.CutPrefix(c, a.Home+"/")
	if !ok {
		return "", syscall.EACCES
	}
	return r, nil
}

func errnoOf(err error) (int, string) {
	if err == nil {
		return 0, ""
	}
	var en syscall.Errno
	if errors.As(err, &en) {
		return int(en), err.Error()
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return int(syscall.ENOENT), err.Error()
	case errors.Is(err, fs.ErrExist):
		return int(syscall.EEXIST), err.Error()
	case errors.Is(err, fs.ErrPermission):
		return int(syscall.EACCES), err.Error()
	}
	return int(syscall.EIO), err.Error()
}

func (a *Agent) stat(name string, fi fs.FileInfo) *Stat {
	s := &Stat{Name: name, Mode: uint32(fi.Mode()), Size: fi.Size(), MTime: fi.ModTime().UnixNano()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		s.UID, s.GID = a.uids.toHost(int(st.Uid)), a.gids.toHost(int(st.Gid))
		s.Nlink, s.Ino, s.Dev = uint64(st.Nlink), st.Ino, uint64(st.Dev)
	}
	return s
}

func (a *Agent) ids(uid, gid int) (int, int, error) {
	nu, ng := -1, -1
	if uid >= 0 {
		if nu = a.uids.toNS(uid); nu < 0 {
			return 0, 0, syscall.EPERM
		}
	}
	if gid >= 0 {
		if ng = a.gids.toNS(gid); ng < 0 {
			return 0, 0, syscall.EPERM
		}
	}
	return nu, ng, nil
}

func (a *Agent) do(r Request, fds []int) (resp Response, out *os.File) {
	fail := func(err error) (Response, *os.File) {
		resp.Errno, resp.Msg = errnoOf(err)
		return resp, nil
	}
	var p, p2 string
	if r.Op != "ping" {
		var err error
		if p, err = a.rel(r.Path); err != nil {
			return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: err})
		}
		// a symlink's target is only text, the root decides later whether following it stays inside
		if r.Path2 != "" && r.Op != "symlink" {
			if p2, err = a.rel(r.Path2); err != nil {
				return fail(&fs.PathError{Op: r.Op, Path: r.Path2, Err: err})
			}
		}
	}
	rt := a.root
	mode := fs.FileMode(r.Mode)
	switch r.Op {
	case "ping":
		resp.Str = a.Home
	case "open":
		f, err := rt.OpenFile(p, r.Flag, mode)
		if err != nil {
			return fail(err)
		}
		return resp, f
	case "stat", "lstat":
		var fi fs.FileInfo
		var err error
		if r.Op == "stat" {
			fi, err = rt.Stat(p)
		} else {
			fi, err = rt.Lstat(p)
		}
		if err != nil {
			return fail(err)
		}
		resp.Stat = a.stat(fi.Name(), fi)
	case "readdir":
		d, err := rt.Open(p)
		if err != nil {
			return fail(err)
		}
		ents, err := d.ReadDir(-1)
		d.Close()
		if err != nil {
			return fail(err)
		}
		// sorted like os.ReadDir, callers count on it
		slices.SortFunc(ents, func(x, y fs.DirEntry) int { return strings.Compare(x.Name(), y.Name()) })
		resp.Ents = make([]Stat, 0, len(ents))
		for _, e := range ents {
			fi, ierr := e.Info()
			if ierr != nil {
				continue // gone between the read and the stat
			}
			resp.Ents = append(resp.Ents, *a.stat(e.Name(), fi))
		}
	case "readlink":
		s, err := rt.Readlink(p)
		if err != nil {
			return fail(err)
		}
		resp.Str = s
	case "mkdir":
		return fail(rt.Mkdir(p, mode))
	case "mkdirall":
		return fail(rt.MkdirAll(p, mode))
	case "remove":
		return fail(rt.Remove(p))
	case "removeall":
		return fail(rt.RemoveAll(p))
	case "rename":
		return fail(rt.Rename(p, p2))
	case "symlink":
		return fail(rt.Symlink(r.Path2, p))
	case "link":
		return fail(rt.Link(p, p2))
	case "chmod":
		return fail(rt.Chmod(p, mode))
	case "chown", "lchown":
		u, g, err := a.ids(r.UID, r.GID)
		if err != nil {
			return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: err})
		}
		if r.Op == "chown" {
			return fail(rt.Chown(p, u, g))
		}
		return fail(rt.Lchown(p, u, g))
	case "chtimes":
		t := time.Unix(0, r.Time)
		return fail(rt.Chtimes(p, t, t))
	case "exec":
		return a.exec(r, fds)
	default:
		return fail(fmt.Errorf("unknown op %q", r.Op))
	}
	return resp, nil
}

// exec runs a tool as the account with the panel's stdin, stdout and stderr, Path is the working directory
func (a *Agent) exec(r Request, fds []int) (resp Response, _ *os.File) {
	if len(r.Argv) == 0 || len(fds) != 3 {
		resp.Errno, resp.Msg = int(syscall.EINVAL), "exec needs argv and three fds"
		return resp, nil
	}
	files := make([]*os.File, 3)
	for i, fd := range fds {
		// dup so handle can close the originals
		nfd, err := syscall.Dup(fd)
		if err != nil {
			resp.Errno, resp.Msg = errnoOf(err)
			return resp, nil
		}
		files[i] = os.NewFile(uintptr(nfd), "fd")
		defer files[i].Close()
	}
	cmd := exec.Command(r.Argv[0], r.Argv[1:]...)
	cmd.Dir = r.Path
	cmd.Env = append([]string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=" + a.Home, "LANG=C.UTF-8"}, r.Env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = files[0], files[1], files[2]
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		resp.Code = ee.ExitCode()
	default:
		resp.Errno, resp.Msg = errnoOf(err)
	}
	return resp, nil
}

// Listener is the socket systemd passed in (fd 3), podman unshare keeps it but not LISTEN_PID, so that one isn't checked
func Listener() (*net.UnixListener, error) {
	if os.Getenv("LISTEN_FDS") != "1" {
		return nil, errors.New("no socket from systemd (LISTEN_FDS)")
	}
	f := os.NewFile(3, "systemd-socket")
	l, err := net.FileListener(f)
	f.Close()
	if err != nil {
		return nil, err
	}
	ul, ok := l.(*net.UnixListener)
	if !ok {
		l.Close()
		return nil, errors.New("fd 3 is not a unix socket")
	}
	return ul, nil
}
