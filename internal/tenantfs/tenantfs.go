// ##############################################################################
// Script Name: internal/tenantfs/tenantfs.go
// Description: Root file operations inside a user's volume that refuse symlinks pointing outside of it.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 21.10.2026
// Last Modified: 11.12.2026
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package tenantfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"opencli/internal/sh"
)

// Volume is the data dir of a user's podman volume, e.g. Volume(ctx, "html_data")
func Volume(ctx, name string) string {
	return "/home/" + ctx + "/docker-data/volumes/" + ctx + "_" + name + "/_data"
}

var errOutside = errors.New("path is outside of the tenant root")

// Resolve returns the physical path of dir when it's still under root, like tenant_cd
func Resolve(root, dir string) (string, error) {
	realRoot, err := realRootOf(root)
	if err != nil {
		return "", err
	}
	abs := dir
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(root, dir)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(real); err != nil || !st.IsDir() {
		return "", errors.New("not a directory")
	}
	if !strings.HasPrefix(real+"/", realRoot+"/") {
		return "", errOutside
	}
	return real, nil
}

var homes = "/home" // a var for tests

// realRootOf is root without symlinks. The account owns everything in its home, so there a folder on the way to root may only lead outside
// through a link root made, like a docker-data the administrator moved to another disk
func realRootOf(root string) (string, error) {
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	home, rest := homeOf(root)
	if home == "" {
		return real, nil
	}
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(real+"/", realHome+"/") {
		return real, nil
	}
	p := home
	for _, part := range strings.Split(rest, "/") {
		p = filepath.Join(p, part)
		st, err := os.Lstat(p)
		if err != nil {
			return "", err
		}
		if sys, ok := st.Sys().(*syscall.Stat_t); st.Mode()&fs.ModeSymlink != 0 && (!ok || sys.Uid != 0) {
			return "", errOutside
		}
	}
	return real, nil
}

// homeOf splits a path in an account's home into the home and the rest, "" when it isn't in one
func homeOf(path string) (home, rest string) {
	r, ok := strings.CutPrefix(filepath.Clean(path), homes+"/")
	if !ok {
		return "", ""
	}
	name, rest, _ := strings.Cut(r, "/")
	return homes + "/" + name, rest
}

// openReal opens a folder realRootOf returned, through the home when it's in one so it can't be swapped in between
func openReal(root, real string) (*os.Root, error) {
	if home, _ := homeOf(root); home != "" {
		if realHome, err := filepath.EvalSymlinks(home); err == nil && strings.HasPrefix(real, realHome+"/") {
			h, err := os.OpenRoot(realHome)
			if err != nil {
				return nil, err
			}
			defer h.Close()
			return h.OpenRoot(strings.TrimPrefix(real, realHome+"/"))
		}
	}
	return os.OpenRoot(real)
}

// open pins root and walks to dir through it, a folder swapped for a symlink after the check still can't lead outside root
func open(root, dir string) (*os.Root, string, error) {
	real, err := Resolve(root, dir)
	if err != nil {
		return nil, "", err
	}
	realRoot, err := realRootOf(root)
	if err != nil {
		return nil, "", err
	}
	top, err := openReal(root, realRoot)
	if err != nil {
		return nil, "", err
	}
	if real == realRoot {
		return top, ".", nil
	}
	defer top.Close()
	r, err := top.OpenRoot(strings.TrimPrefix(real, realRoot+"/"))
	if err != nil {
		return nil, "", err
	}
	return r, ".", nil
}

// OpenDir returns a handle on dir that can't leave root, use it instead of Resolve when acting on the folder
func OpenDir(root, dir string) (*os.Root, error) {
	r, _, err := open(root, dir)
	return r, err
}

func owner(spec string) (int, int, error) {
	u, g, _ := strings.Cut(spec, ":")
	uid, err := strconv.Atoi(u)
	if err != nil {
		return 0, 0, err
	}
	gid := -1
	if g != "" {
		if gid, err = strconv.Atoi(g); err != nil {
			return 0, 0, err
		}
	}
	return uid, gid, nil
}

// ChownR is chown -R -h inside root, links get their own owner changed and are never followed
func ChownR(root, dir, spec string) error {
	uid, gid, err := owner(spec)
	if err != nil {
		return err
	}
	r, _, err := open(root, dir)
	if err != nil {
		return err
	}
	defer r.Close()
	var first error
	fs.WalkDir(r.FS(), ".", func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if first == nil {
				first = werr
			}
			return nil
		}
		if err := r.Lchown(p, uid, gid); err != nil && first == nil {
			first = err
		}
		return nil
	})
	return first
}

// Chown changes just the dir itself
func Chown(root, dir, spec string) error {
	uid, gid, err := owner(spec)
	if err != nil {
		return err
	}
	r, _, err := open(root, dir)
	if err != nil {
		return err
	}
	defer r.Close()
	return r.Lchown(".", uid, gid)
}

// ChmodR is chmod -R inside root, symlinks are skipped like chmod's own walk does
func ChmodR(root, dir, mode string) error {
	r, _, err := open(root, dir)
	if err != nil {
		return err
	}
	defer r.Close()
	var first error
	fs.WalkDir(r.FS(), ".", func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if first == nil {
				first = werr
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		st, err := r.Lstat(p)
		if err != nil {
			return nil
		}
		m, err := ApplyMode(st.Mode(), mode)
		if err == nil {
			err = r.Chmod(p, m)
		}
		if err != nil && first == nil {
			first = err
		}
		return nil
	})
	return first
}

// ApplyMode turns an octal ("2775") or simple symbolic ("g+w", "u+rwX") chmod mode into a FileMode
func ApplyMode(cur fs.FileMode, mode string) (fs.FileMode, error) {
	perm := uint32(cur.Perm())
	if cur&fs.ModeSetuid != 0 {
		perm |= 0o4000
	}
	if cur&fs.ModeSetgid != 0 {
		perm |= 0o2000
	}
	if cur&fs.ModeSticky != 0 {
		perm |= 0o1000
	}
	if n, err := strconv.ParseUint(mode, 8, 32); err == nil {
		perm = uint32(n)
		// GNU chmod keeps setgid on dirs unless the octal mode has 5 digits
		if cur.IsDir() && len(mode) < 5 && cur&fs.ModeSetgid != 0 && n&0o2000 == 0 {
			perm |= 0o2000
		}
	} else {
		for _, clause := range strings.Split(mode, ",") {
			i := strings.IndexAny(clause, "+-=")
			if i < 0 {
				return cur, errors.New("bad mode " + mode)
			}
			who, op, what := clause[:i], clause[i], clause[i+1:]
			if who == "" || who == "a" {
				who = "ugo"
			}
			var bits uint32
			for _, c := range what {
				switch c {
				case 'r':
					bits |= 0o444
				case 'w':
					bits |= 0o222
				case 'x':
					bits |= 0o111
				case 'X':
					if cur.IsDir() || perm&0o111 != 0 {
						bits |= 0o111
					}
				case 's':
					bits |= 0o6000
				case 't':
					bits |= 0o1000
				}
			}
			var mask uint32
			for _, w := range who {
				switch w {
				case 'u':
					mask |= 0o4700
				case 'g':
					mask |= 0o2070
				case 'o':
					mask |= 0o1007
				}
			}
			bits &= mask
			switch op {
			case '+':
				perm |= bits
			case '-':
				perm &^= bits
			case '=':
				perm = perm&^(mask&0o777) | bits
			}
		}
	}
	m := fs.FileMode(perm & 0o777)
	if perm&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if perm&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if perm&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m, nil
}

// Mkdir is mkdir -p under root one component at a time, a symlink on the way is refused
func Mkdir(root, dir string) error {
	if dir != root && !strings.HasPrefix(dir, root+"/") {
		return errOutside
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(dir, root), "/")
	r, _, err := open(root, root)
	if err != nil {
		return err
	}
	defer r.Close()
	cur := "."
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return errOutside
		}
		next := cur + "/" + part
		st, err := r.Lstat(next)
		switch {
		case err == nil && st.Mode()&fs.ModeSymlink != 0:
			return errors.New("symlink in path")
		case err == nil && !st.IsDir():
			return errors.New("not a directory")
		case err != nil:
			if err := r.Mkdir(next, 0o777&^umask()); err != nil {
				return err
			}
		}
		cur = next
	}
	return nil
}

func umask() fs.FileMode {
	m := syscall.Umask(0)
	syscall.Umask(m)
	return fs.FileMode(m)
}

func split(root, file string) (*os.Root, string, error) {
	r, _, err := open(root, filepath.Dir(file))
	if err != nil {
		return nil, "", err
	}
	return r, filepath.Base(file), nil
}

// Read returns a regular file under root, refusing a symlink at the file itself
func Read(root, file string) ([]byte, error) {
	r, base, err := split(root, file)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	st, err := r.Lstat(base)
	if err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := r.OpenFile(base, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// Write puts content into file under root via a temp file and a rename, a symlink there gets replaced
func Write(root, file string, mode fs.FileMode, content []byte) error {
	r, base, err := split(root, file)
	if err != nil {
		return err
	}
	defer r.Close()
	return replace(r, base, content, mode, nil)
}

func replace(r *os.Root, base string, content []byte, mode fs.FileMode, ref fs.FileInfo) error {
	tmp := "." + base + "." + strconv.Itoa(os.Getpid()) + randSuffix()
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(content)
	f.Close()
	if werr == nil {
		if ref != nil {
			r.Chmod(tmp, ref.Mode())
			if st, ok := ref.Sys().(*syscall.Stat_t); ok {
				r.Lchown(tmp, int(st.Uid), int(st.Gid))
			}
		} else {
			werr = r.Chmod(tmp, mode)
			// a new file belongs to whoever owns its dir: the OpenPanel container writes accounts' files as the account
			// (file agent), a root-owned vhost or index.html made here would be read-only for it
			if st, err := r.Stat("."); werr == nil && err == nil {
				if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys.Uid != 0 {
					werr = r.Lchown(tmp, int(sys.Uid), int(sys.Gid))
				}
			}
		}
	}
	if werr == nil {
		werr = r.Rename(tmp, base)
	}
	if werr != nil {
		r.Remove(tmp)
	}
	return werr
}

func randSuffix() string {
	b := make([]byte, 6)
	f, err := os.Open("/dev/urandom")
	if err == nil {
		f.Read(b)
		f.Close()
	}
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b)
}

// Edit rewrites a regular file under root through fn, keeping its mode and owner
func Edit(root, file string, fn func([]byte) ([]byte, error)) error {
	r, base, err := split(root, file)
	if err != nil {
		return err
	}
	defer r.Close()
	st, err := r.Lstat(base)
	if err != nil || !st.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	f, err := r.OpenFile(base, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return err
	}
	out, err := fn(data)
	if err != nil {
		return err
	}
	return replace(r, base, out, 0, st)
}

// SedI runs sed over a file under root without reading through a symlink, like tenant_sed_i
func SedI(root, file string, sedArgs ...string) error {
	return Edit(root, file, func(in []byte) ([]byte, error) {
		out, err := sh.C("sed", sedArgs...).Stdin(string(in)).Raw()
		return []byte(out), err
	})
}

// rel is p relative to root, anything that isn't under it by name is refused
func rel(root, p string) (string, error) {
	if p == root {
		return ".", nil
	}
	if !strings.HasPrefix(p, root+"/") {
		return "", errOutside
	}
	r := filepath.Clean(strings.TrimPrefix(p, root+"/"))
	if r == ".." || strings.HasPrefix(r, "../") {
		return "", errOutside
	}
	return r, nil
}

// Mv moves a regular file under root into dstdir under root, creating dstdir first
func Mv(root, src, dstdir string) error {
	if err := Mkdir(root, dstdir); err != nil {
		return err
	}
	srcRel, err := rel(root, src)
	if err != nil {
		return err
	}
	dstRel, err := rel(root, dstdir)
	if err != nil {
		return err
	}
	// one handle for the check and the move, a folder swapped for a symlink in between can't take the file out of root
	r, _, err := open(root, root)
	if err != nil {
		return err
	}
	defer r.Close()
	st, err := r.Lstat(srcRel)
	if err != nil || !st.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	dst := dstRel + "/" + filepath.Base(srcRel)
	if err := r.Rename(srcRel, dst); err == nil || !errors.Is(err, syscall.EXDEV) {
		return err
	}
	return copyOver(r, srcRel, dst, st.Mode().Perm())
}

// copyOver is the rename fallback across filesystems, still through the pinned root
func copyOver(r *os.Root, src, dst string, mode fs.FileMode) error {
	in, err := r.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := r.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		r.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return r.Remove(src)
}

// Append adds content to a regular file under root and creates it when missing, a symlink or fifo at that name is refused without blocking
func Append(root, file string, mode fs.FileMode, content []byte) error {
	fileRel, err := rel(root, file)
	if err != nil {
		return err
	}
	r, _, err := open(root, root)
	if err != nil {
		return err
	}
	defer r.Close()
	f, err := r.OpenFile(fileRel, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, mode)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	_, err = f.Write(content)
	return err
}

// HomeForFTP adds +rx on the path down to html_data so FTP users get there, without following a swapped in symlink
func HomeForFTP(ctx string) bool {
	home := "/home/" + ctx
	ok := LockDockerData(ctx)
	// phpmyadmin (uid 33) walks every home for pma.token, .env and the mysql socket, so the home itself stays open
	for _, p := range []string{home, home + "/docker-data/volumes", home + "/docker-data/volumes/" + ctx + "_html_data", Volume(ctx, "html_data")} {
		if !chmodNoFollow(p, func(m fs.FileMode) fs.FileMode { return m | 0o555 }) {
			ok = false
		}
	}
	return ok
}

// LockSockets lets only the account rename or replace the folders in its sockets folder, services write into those and not next to them
func LockSockets(ctx string) bool {
	return lockSockets("/home/" + ctx + "/sockets")
}

func lockSockets(dir string) bool {
	return chmodNoFollow(dir, func(m fs.FileMode) fs.FileMode { return m &^ 0o022 })
}

// LockDockerData makes docker-data 0750 with the account's group, vsftpd enters an FTP folder as the FTP user so other accounts' FTP users can't follow a symlink into it
func LockDockerData(ctx string) bool {
	home := "/home/" + ctx
	hst, err := os.Lstat(home)
	if err != nil || !hst.IsDir() {
		return false
	}
	hs, _ := hst.Sys().(*syscall.Stat_t)
	f, err := os.OpenFile(home+"/docker-data", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false
	}
	ds, _ := st.Sys().(*syscall.Stat_t)
	m := st.Mode() | 0o750
	// the FTP users' group is the home's group, if docker-data has another one shutting others out would lock them out too
	if hs != nil && ds != nil && ds.Gid == hs.Gid {
		m &^= 0o007
	} else {
		m |= 0o005
	}
	return f.Chmod(m&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)) == nil
}

func chmodNoFollow(p string, mode func(fs.FileMode) fs.FileMode) bool {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return f.Chmod(mode(st.Mode())&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)) == nil
}
