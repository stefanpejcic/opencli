// Package fsagent is the file agent of one account: it runs as the account inside its rootless user namespace,
// so it can touch every file of the account (its own uid and its subuids) and nothing else, and the OpenPanel
// container needs no file capabilities for /home. Files are opened here and the open fd goes back to the panel.
package fsagent

import (
	"context"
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
	"sync/atomic"
	"syscall"
	"time"

	"opencli/internal/grant"
	"opencli/internal/rx"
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
	Max   int64    `json:"max,omitempty"` // extract: bytes it may write, 0 is no cap
	Grant string   `json:"gr,omitempty"`  // grant: a login the broker signed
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
	N     int64  `json:"n,omitempty"` // extract: bytes written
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
	// system is the root-run agent of the panel's write dirs outside homes, it gets no exec, chown, links or setuid bits
	system []sysRoot
	// seen is how each system dir looked at start, Landlock and systemd only open the ones that were there
	seen map[string]os.FileInfo
	// stale is set once a system dir changed, Serve then ends and the socket starts a new agent
	stale atomic.Bool
	// ops is held for reading by every running request
	ops sync.RWMutex
	// grants are the logins the panel showed, with grant.enforce on nothing runs for an account without one
	grants grant.Set
}

type sysRoot struct {
	dir  string
	root *os.Root
}

// SystemDirs are what the panel writes outside homes that root's opencli writes too, the panel keeps the same list in core/fsagent
var SystemDirs = []string{
	"/etc/openpanel/caddy",
	"/etc/openpanel/openpanel/core",
	"/etc/openpanel/openpanel/websites",
	"/etc/openpanel/ftp/users",
	"/etc/bind/zones",
	"/var/mail",
	"/var/log/caddy",
	"/usr/local/mail/openmail/docker-data/dms/config", // default addresses (postfix-regex.cf) and suspended addresses, root 0600 files
}

// NewSystem serves dirs as root, a missing one is skipped
func NewSystem(dirs []string) (*Agent, error) {
	a := &Agent{Home: "/", Logf: func(string, ...any) {}, uids: idMap{{0, 0, 1<<32 - 1}}, gids: idMap{{0, 0, 1<<32 - 1}}}
	a.seen = map[string]os.FileInfo{}
	for _, d := range dirs {
		// before the open, a dir made in between counts as changed
		a.seen[filepath.Clean(d)], _ = os.Stat(d)
		r, err := os.OpenRoot(filepath.Clean(d))
		if err != nil {
			continue
		}
		a.system = append(a.system, sysRoot{filepath.Clean(d), r})
	}
	if len(a.system) == 0 {
		return nil, errors.New("none of the system dirs exists")
	}
	// longest first, so a nested dir wins over its parent
	slices.SortFunc(a.system, func(x, y sysRoot) int { return len(y.dir) - len(x.dir) })
	return a, nil
}

// changed reports whether a system dir r is about was made or replaced after the start, like /etc/bind/zones with a server's first domain
func (a *Agent) changed(r Request) bool {
	for _, p := range []string{r.Path, r.Path2} {
		c := filepath.Clean(p)
		for d, old := range a.seen {
			if !under(c, d) {
				continue
			}
			if now, err := os.Stat(d); err == nil && (old == nil || !os.SameFile(old, now)) {
				return true
			}
		}
	}
	return false
}

// SystemHomeFiles are the root-owned files in a home the system agent serves, /home/<user>/<name>
var SystemHomeFiles = []string{"backup.env"}

var homeFileRE = rx.New(`^/home/([a-z0-9_][a-z0-9_.-]{0,63})/([^/]+)$`)

// homeFile is a SystemHomeFiles path, the root of its home is opened for the one op and closed after
func (a *Agent) homeFile(p string) (*os.Root, string, bool) {
	m := homeFileRE.FindStringSubmatch(p)
	if m == nil || m[1] == "." || m[1] == ".." || !slices.Contains(SystemHomeFiles, m[2]) {
		return nil, "", false
	}
	r, err := os.OpenRoot("/home/" + m[1])
	if err != nil {
		return nil, "", false
	}
	return r, m[2], true
}

// doHomeFile serves one SystemHomeFiles file: stat, readlink and opening it, never a link, fifo or hard linked file
func (a *Agent) doHomeFile(hr *os.Root, name string, r Request) (resp Response, _ *os.File) {
	fail := func(err error) (Response, *os.File) {
		resp.Errno, resp.Msg = errnoOf(err)
		return resp, nil
	}
	fi, err := hr.Lstat(name)
	switch r.Op {
	case "stat", "lstat":
		if err != nil {
			return fail(err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 && r.Op == "stat" {
			return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: syscall.ELOOP})
		}
		resp.Stat = a.stat(fi.Name(), fi)
		return resp, nil
	case "readlink":
		t, err := hr.Readlink(name)
		if err != nil {
			return fail(err)
		}
		resp.Str = t
		return resp, nil
	case "open":
		if err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: syscall.ELOOP})
		}
		f, err := hr.OpenFile(name, r.Flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, fs.FileMode(r.Mode).Perm())
		if err != nil {
			return fail(err)
		}
		st, err := f.Stat()
		sys, ok := st.Sys().(*syscall.Stat_t)
		if err != nil || !st.Mode().IsRegular() || !ok || sys.Nlink != 1 {
			f.Close()
			return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: syscall.EPERM})
		}
		return resp, f
	}
	return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: syscall.EPERM})
}

// resolve finds the root p is in and p relative to it
func (a *Agent) resolve(p string) (*os.Root, string, error) {
	if a.system == nil {
		r, err := a.rel(p)
		return a.root, r, err
	}
	if p == "" || !filepath.IsAbs(p) {
		return nil, "", syscall.EINVAL
	}
	for _, c := range strings.Split(p, "/") {
		if c == ".." {
			return nil, "", syscall.EACCES
		}
	}
	c := filepath.Clean(p)
	for _, sr := range a.system {
		if c == sr.dir {
			return sr.root, ".", nil
		}
		if r, ok := strings.CutPrefix(c, sr.dir+"/"); ok {
			return sr.root, r, nil
		}
	}
	return nil, "", syscall.EACCES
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
		if a.stale.Load() {
			// running requests get a moment to finish
			for i := 0; i < 50 && !a.ops.TryLock(); i++ {
				time.Sleep(100 * time.Millisecond)
			}
			return nil
		}
		c, err := l.AcceptUnix()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				mu.Lock()
				quiet := open == 0 && time.Since(last) >= idle
				mu.Unlock()
				if quiet && !a.stale.Load() {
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
			a.handle(c, l)
			mu.Lock()
			open--
			last = time.Now()
			mu.Unlock()
		}()
	}
}

func (a *Agent) handle(c *net.UnixConn, l *net.UnixListener) {
	defer c.Close()
	for {
		var req Request
		fds, err := ReadFrame(c, &req)
		if err != nil {
			return
		}
		if a.stale.Load() || a.changed(req) {
			// no answer: the panel asks again on a new connection, which the next agent takes
			a.stale.Store(true)
			_ = l.SetDeadline(time.Now())
			for _, fd := range fds {
				syscall.Close(fd)
			}
			return
		}
		if req.Op == "grant" {
			var resp Response
			if err := a.addGrant(req.Grant); err != nil {
				resp.Errno, resp.Msg = errnoOf(err)
			}
			for _, fd := range fds {
				syscall.Close(fd)
			}
			if WriteFrame(c, resp) != nil {
				return
			}
			continue
		}
		if err := a.permit(req); err != nil {
			var resp Response
			resp.Errno, resp.Msg = errnoOf(err)
			for _, fd := range fds {
				syscall.Close(fd)
			}
			if WriteFrame(c, resp) != nil {
				return
			}
			continue
		}
		if req.Op == "extract" {
			// like exec its connection isn't reused, the panel closing it stops the extraction
			resp := a.extract(req, fds, c)
			for _, fd := range fds {
				syscall.Close(fd)
			}
			WriteFrame(c, resp)
			return
		}
		if req.Op == "exec" {
			// an exec connection isn't reused, the panel closing it kills the command
			resp, _ := a.exec(req, fds, c)
			for _, fd := range fds {
				syscall.Close(fd)
			}
			WriteFrame(c, resp)
			return
		}
		a.ops.RLock()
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
		a.ops.RUnlock()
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
	if a.system != nil && r.Op != "ping" {
		if hr, name, ok := a.homeFile(filepath.Clean(r.Path)); ok && !strings.Contains(r.Path, "..") {
			defer hr.Close()
			return a.doHomeFile(hr, name, r)
		}
	}
	var p, p2 string
	var rt, rt2 *os.Root
	if r.Op != "ping" {
		var err error
		if rt, p, err = a.resolve(r.Path); err != nil {
			return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: err})
		}
		// a symlink's target is only text, the root decides later whether following it stays inside
		if r.Path2 != "" && r.Op != "symlink" {
			if rt2, p2, err = a.resolve(r.Path2); err != nil {
				return fail(&fs.PathError{Op: r.Op, Path: r.Path2, Err: err})
			}
			if rt2 != rt {
				return fail(&fs.PathError{Op: r.Op, Path: r.Path2, Err: syscall.EXDEV})
			}
		}
	}
	if a.system != nil {
		switch r.Op {
		case "exec", "podman", "dial", "chown", "lchown", "chownr", "chmodr", "symlink", "link":
			// root runs these, the panel gets only plain file ops
			return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: syscall.EPERM})
		case "chmod", "chtimes", "remove", "removeall", "rename":
			// only what is in a served dir, the dir itself is shared by every account
			if p == "." || p2 == "." || r.Op == "chmod" && fs.FileMode(r.Mode)&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
				return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: syscall.EPERM})
			}
		}
		// a setuid file made by root here would make the panel root once it runs it
		r.Mode &^= uint32(fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	}
	if a.system != nil && r.Op != "ping" {
		// the files in a mailbox are the account's: go through the domain's own folder, a link in it then can't leave it
		in1, q1, ok1 := ownDir(filepath.Clean(r.Path))
		in2, q2, ok2 := ownDir(filepath.Clean(r.Path2))
		if ok1 && r.Path2 != "" && r.Op == "rename" && (!ok2 || in1 != in2) || !ok1 && ok2 {
			return fail(&fs.PathError{Op: r.Op, Path: r.Path2, Err: syscall.EXDEV})
		}
		if ok1 {
			if sub, err := rt.OpenRoot(strings.TrimSuffix(p, "/"+q1)); err == nil {
				defer sub.Close()
				rt, p = sub, q1
				if ok2 {
					p2 = q2
				}
			} else if !(errors.Is(err, fs.ErrNotExist) && r.Op == "mkdirall") {
				return fail(err)
			}
		}
	}
	mode := fs.FileMode(r.Mode)
	switch r.Op {
	case "ping":
		resp.Str = a.Home
	case "open":
		f, err := rt.OpenFile(p, r.Flag, mode)
		if err != nil {
			return fail(err)
		}
		// the panel could openat its way from a dir fd to the rest of the host, readdir lists one
		if fi, err := f.Stat(); err != nil || fi.IsDir() {
			f.Close()
			return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: syscall.EISDIR})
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
	case "hasdir":
		// stops at the first folder, a full readdir is slow on big upload dirs
		d, err := rt.Open(p)
		if err != nil {
			return fail(err)
		}
		defer d.Close()
		for {
			ents, err := d.ReadDir(256)
			if slices.ContainsFunc(ents, fs.DirEntry.IsDir) {
				resp.Code = 1
				return resp, nil
			}
			if err == io.EOF {
				return resp, nil
			}
			if err != nil {
				return fail(err)
			}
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
	case "chownr":
		// one request for a whole tree, a symlink is changed itself and never followed
		u, g, err := a.ids(r.UID, r.GID)
		if err != nil {
			return fail(&fs.PathError{Op: r.Op, Path: r.Path, Err: err})
		}
		return fail(walkRoot(rt, p, func(q string, _ fs.DirEntry) { _ = rt.Lchown(q, u, g) }))
	case "chmodr":
		return fail(walkRoot(rt, p, func(q string, d fs.DirEntry) {
			if d.Type()&fs.ModeSymlink == 0 {
				_ = rt.Chmod(q, mode)
			}
		}))
	case "chtimes":
		t := time.Unix(0, r.Time)
		return fail(rt.Chtimes(p, t, t))
	case "exec":
		return a.exec(r, fds, nil)
	case "podman":
		return a.podman()
	case "dial":
		// the agent is the account, a planted symlink only reaches sockets the account can reach anyway
		return a.dial(filepath.Join(a.Home, p))
	default:
		return fail(fmt.Errorf("unknown op %q", r.Op))
	}
	return resp, nil
}

// extract unpacks the archive the panel sent as an fd under Path, Argv[0] is tar, tgz or zip, Flag is strip
func (a *Agent) extract(r Request, fds []int, c *net.UnixConn) (resp Response) {
	fail := func(err error) Response {
		resp.Errno, resp.Msg = errnoOf(err)
		return resp
	}
	if a.system != nil {
		return fail(&fs.PathError{Op: "extract", Path: r.Path, Err: syscall.EPERM})
	}
	if len(fds) != 1 || len(r.Argv) != 1 || r.Flag < 0 {
		return fail(&fs.PathError{Op: "extract", Path: r.Path, Err: syscall.EINVAL})
	}
	dest, err := a.rel(r.Path)
	if err != nil {
		return fail(&fs.PathError{Op: "extract", Path: r.Path, Err: err})
	}
	nfd, err := syscall.Dup(fds[0])
	if err != nil {
		return fail(err)
	}
	src := os.NewFile(uintptr(nfd), "archive")
	defer src.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		var b [1]byte
		c.Read(b[:])
		cancel()
	}()
	b := &budget{ctx: ctx, left: -1}
	if r.Max > 0 {
		b.left = r.Max
	}
	if err := a.root.MkdirAll(dest, 0o755); err != nil {
		return fail(err)
	}
	switch r.Argv[0] {
	case "tar", "tgz":
		err = extractTar(b, a.root, dest, src, r.Argv[0] == "tgz", r.Flag)
	case "zip":
		err = extractZip(b, a.root, dest, src, r.Flag)
	default:
		err = fmt.Errorf("unknown archive kind %q", r.Argv[0])
	}
	resp.N = b.written
	if err != nil {
		resp.Errno, resp.Msg = errnoOf(err)
		if errors.Is(err, errTooLarge) {
			resp.Errno = int(syscall.EFBIG)
		}
		resp.Msg = err.Error()
	}
	return resp
}

// walkRoot calls fn for dir and everything under it, best effort like chown -R
func walkRoot(rt *os.Root, dir string, fn func(string, fs.DirEntry)) error {
	if _, err := rt.Lstat(dir); err != nil {
		return err
	}
	return fs.WalkDir(rt.FS(), dir, func(q string, d fs.DirEntry, err error) error {
		if err == nil {
			fn(q, d)
		}
		return nil
	})
}

// podman connects to the account's own rootless podman socket and hands the connection over, the panel can't open /run/user/<uid>
func (a *Agent) podman() (resp Response, _ *os.File) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if a.system != nil || dir == "" {
		resp.Errno, resp.Msg = int(syscall.EPERM), "no podman socket for this agent"
		return resp, nil
	}
	return a.dial(filepath.Join(dir, "podman", "podman.sock"))
}

// dial connects to a unix socket and hands the connection over
func (a *Agent) dial(sock string) (resp Response, _ *os.File) {
	c, err := net.DialTimeout("unix", sock, 30*time.Second)
	if err != nil {
		resp.Errno, resp.Msg = errnoOf(err)
		return resp, nil
	}
	defer c.Close()
	f, err := c.(*net.UnixConn).File()
	if err != nil {
		resp.Errno, resp.Msg = errnoOf(err)
		return resp, nil
	}
	return resp, f
}

// exec runs a tool as the account with the panel's stdin, stdout and stderr, Path is the working directory
func (a *Agent) exec(r Request, fds []int, c *net.UnixConn) (resp Response, _ *os.File) {
	if a.system != nil {
		resp.Errno, resp.Msg = int(syscall.EPERM), "the system agent runs nothing"
		return resp, nil
	}
	if _, err := a.rel(r.Path); err != nil {
		resp.Errno, resp.Msg = errnoOf(&fs.PathError{Op: "exec", Path: r.Path, Err: err})
		return resp, nil
	}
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
	err := cmd.Start()
	if err == nil {
		stop := make(chan struct{})
		if c != nil {
			go func(pid int) {
				var b [1]byte
				c.Read(b[:])
				select {
				case <-stop:
				default:
					syscall.Kill(-pid, syscall.SIGKILL)
				}
			}(cmd.Process.Pid)
		}
		err = cmd.Wait()
		close(stop)
	}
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
