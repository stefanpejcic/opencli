// ##############################################################################
// Script Name: internal/commands/domains/transfer_copy.go
// Description: Copies a website's folder between two accounts for domains-transfer.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 27.12.2026
// Last Modified: 27.12.2026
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

package domains

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"syscall"

	"opencli/internal/conf"
)

// xferIDs maps owners from one account to the other, containers write files with ids from the account's subuid range
type xferIDs struct {
	uid, gid, toUID, toGID         int
	subUID, subUIDn, subGID, subGn int
	toSubUID, toSubUn              int
	toSubGID, toSubGn              int
}

var xferIDDir = "/etc"

func xferOwner(home string) (uid, gid int, err error) {
	st, err := os.Stat(home)
	if err != nil {
		return 0, 0, err
	}
	s := st.Sys().(*syscall.Stat_t)
	return int(s.Uid), int(s.Gid), nil
}

func newXferIDs(from, to *xferAccount) (m xferIDs, err error) {
	if m.uid, m.gid, err = xferOwner(from.home()); err != nil {
		return m, err
	}
	if m.toUID, m.toGID, err = xferOwner(to.home()); err != nil {
		return m, err
	}
	sub := func(file, name string) (int, int) {
		for _, l := range conf.Lines(xferIDDir + "/" + file) {
			f := strings.Split(l, ":")
			if len(f) == 3 && f[0] == name {
				a, err1 := strconv.Atoi(f[1])
				n, err2 := strconv.Atoi(f[2])
				if err1 == nil && err2 == nil {
					return a, n
				}
			}
		}
		return 0, 0
	}
	m.subUID, m.subUIDn = sub("subuid", from.ctx)
	m.subGID, m.subGn = sub("subgid", from.ctx)
	m.toSubUID, m.toSubUn = sub("subuid", to.ctx)
	m.toSubGID, m.toSubGn = sub("subgid", to.ctx)
	return m, nil
}

// an id from neither the account nor its range, root included, becomes the account's
func (m xferIDs) owner(uid, gid int) (int, int) {
	u, g := m.toUID, m.toGID
	if d := uid - m.subUID; m.subUIDn > 0 && d >= 0 && d < m.subUIDn && d < m.toSubUn {
		u = m.toSubUID + d
	}
	if d := gid - m.subGID; m.subGn > 0 && d >= 0 && d < m.subGn && d < m.toSubGn {
		g = m.toSubGID + d
	}
	return u, g
}

// xferCopy makes dst the same as src with the new owners, a second run copies only what changed since and deletes what's gone.
// Both folders belong to users, so everything goes through os.Root and no link is followed.
func xferCopy(src, dst *os.Root, ids xferIDs, stop func() error) error {
	type dirTime struct {
		p  string
		st os.FileInfo
	}
	var dirs []dirTime
	err := fs.WalkDir(src.FS(), ".", func(p string, _ fs.DirEntry, err error) error {
		if err == nil {
			err = stop()
			if err != nil {
				return err
			}
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		st, err := src.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		have, _ := dst.Lstat(p)
		sys := st.Sys().(*syscall.Stat_t)
		uid, gid := ids.owner(int(sys.Uid), int(sys.Gid))
		// setgid stays on folders, ftp folders have it
		mode := st.Mode().Perm() | st.Mode()&fs.ModeSticky
		switch {
		case st.IsDir():
			if have != nil && !have.IsDir() {
				if err := dst.Remove(p); err != nil {
					return err
				}
				have = nil
			}
			if have == nil {
				if err := dst.Mkdir(p, 0o700); err != nil {
					return err
				}
			}
			if err := dst.Lchown(p, uid, gid); err != nil {
				return err
			}
			dirs = append(dirs, dirTime{p, st})
			return dst.Chmod(p, mode|st.Mode()&fs.ModeSetgid)
		case st.Mode()&fs.ModeSymlink != 0:
			to, err := src.Readlink(p)
			if err != nil {
				return err
			}
			if have != nil {
				if err := dst.RemoveAll(p); err != nil {
					return err
				}
			}
			if err := dst.Symlink(to, p); err != nil {
				return err
			}
			return dst.Lchown(p, uid, gid)
		case !st.Mode().IsRegular():
			// sockets and pipes are made again by whatever uses them
			return nil
		}
		if have != nil && have.Mode().IsRegular() && have.Size() == st.Size() && have.ModTime().Equal(st.ModTime()) {
			if h := have.Sys().(*syscall.Stat_t); int(h.Uid) == uid && int(h.Gid) == gid && have.Mode().Perm() == st.Mode().Perm() {
				return nil
			}
		} else {
			if have != nil {
				if err := dst.RemoveAll(p); err != nil {
					return err
				}
			}
			if err := xferCopyFile(src, dst, p); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
		}
		if err := dst.Lchown(p, uid, gid); err != nil {
			return err
		}
		if err := dst.Chmod(p, mode); err != nil {
			return err
		}
		return dst.Chtimes(p, st.ModTime(), st.ModTime())
	})
	if err != nil {
		return err
	}
	var gone []string
	fs.WalkDir(dst.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if _, err := src.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			gone = append(gone, p)
			if d.IsDir() {
				return fs.SkipDir
			}
		}
		return nil
	})
	for _, p := range gone {
		if err := dst.RemoveAll(p); err != nil {
			return err
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		dst.Chtimes(dirs[i].p, dirs[i].st.ModTime(), dirs[i].st.ModTime())
	}
	return nil
}

func xferCopyFile(src, dst *os.Root, p string) error {
	in, err := src.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	if st, err := in.Stat(); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("%s changed while it was copied", p)
	}
	out, err := dst.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// xferMissing is the first part of rel that isn't there yet, "" when all of it is
func xferMissing(r *os.Root, rel string) string {
	cur := ""
	for _, part := range strings.Split(path.Clean(rel), "/") {
		cur = path.Join(cur, part)
		if _, err := r.Lstat(cur); errors.Is(err, fs.ErrNotExist) {
			return cur
		}
	}
	return ""
}

// xferEmpty takes away what a transfer copied: the first folder it made, or the content when the folder was there before
func xferEmpty(root *os.Root, rel, made string) error {
	if made != "" {
		return root.RemoveAll(made)
	}
	d, err := root.OpenRoot(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer d.Close()
	f, err := d.Open(".")
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	for _, n := range names {
		if rerr := d.RemoveAll(n); err == nil {
			err = rerr
		}
	}
	return err
}

// xferMkdirs makes a folder with its parents
func xferMkdirs(r *os.Root, rel string, uid, gid int) error {
	cur := ""
	for _, part := range strings.Split(path.Clean(rel), "/") {
		cur = path.Join(cur, part)
		st, err := r.Lstat(cur)
		if err == nil {
			if !st.IsDir() {
				return fmt.Errorf("%s is not a folder", cur)
			}
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := r.Mkdir(cur, 0o755); err != nil {
			return err
		}
		if err := r.Lchown(cur, uid, gid); err != nil {
			return err
		}
	}
	return nil
}
