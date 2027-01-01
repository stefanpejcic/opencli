// ##############################################################################
// Script Name: internal/backupsv2/index.go
// Description: The local list of backups and their files, made again from the repository when it is lost.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 01.01.2027
// Last Modified: 01.01.2027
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

package backupsv2

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Snapshot is one backup in the list
type Snapshot struct {
	ID         string     `json:"id"`
	Time       time.Time  `json:"time"`
	Bytes      int64      `json:"bytes"`
	AddedBytes int64      `json:"added_bytes"`
	Files      int64      `json:"files"`
	Duration   int        `json:"duration"`
	Types      []string   `json:"types"`
	Databases  []DBInfo   `json:"databases"`
	Mailboxes  []MailInfo `json:"mailboxes"`
	Domains    []string   `json:"domains"`
	Incomplete bool       `json:"incomplete"`
}

// Entry is a file or folder in a backup, its path starts with the kind, like /html or /emails
type Entry struct {
	Path  string    `json:"p"`
	Dir   bool      `json:"d,omitempty"`
	Bytes int64     `json:"s,omitempty"`
	MTime time.Time `json:"t"`
}

const accountPath = "/account"

var idRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

func snapshotsFile(ctx string) string { return accountState(ctx) + "/snapshots.json" }
func metaFile(ctx, id string) string  { return accountState(ctx) + "/" + id + ".meta.json" }
func filesFile(ctx, id string) string { return accountState(ctx) + "/" + id + ".files.gz" }

// Snapshots is the local list, newest first
func Snapshots(ctx string) []Snapshot {
	out := []Snapshot{}
	readJSON(snapshotsFile(ctx), &out)
	return out
}

// Find takes a full or a short id
func Find(ctx, id string) (Snapshot, error) {
	if !idRe.MatchString(id) {
		return Snapshot{}, errors.New("the backup id is not valid")
	}
	for _, s := range Snapshots(ctx) {
		if strings.HasPrefix(s.ID, id) {
			return s, nil
		}
	}
	return Snapshot{}, errors.New("there is no such backup")
}

// index saves what one backup has, m is nil when it has to be read from the backup itself
func (j *Job) index(id string, m *Meta) error {
	j.step("list", 0)
	if m == nil {
		var b bytes.Buffer
		if _, err := j.restic(call{stdout: &b}, "dump", id, "/backup/meta.json"); err != nil {
			return err
		}
		m = &Meta{}
		if err := json.Unmarshal(b.Bytes(), m); err != nil {
			return err
		}
	}
	tmp := filesFile(j.Ctx, id) + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	gz := gzip.NewWriter(f)
	enc := json.NewEncoder(gz)
	var bad error
	out := &lineWriter{fn: func(l []byte) {
		var n struct {
			Kind  string    `json:"message_type"`
			Type  string    `json:"type"`
			Path  string    `json:"path"`
			Size  int64     `json:"size"`
			MTime time.Time `json:"mtime"`
		}
		if json.Unmarshal(l, &n) != nil || n.Kind != "node" {
			return
		}
		p, ok := strings.CutPrefix(n.Path, "/backup/")
		if ok && (n.Type == "dir" || n.Type == "file" || n.Type == "symlink") {
			if err := enc.Encode(Entry{"/" + p, n.Type == "dir", n.Size, n.MTime}); err != nil {
				bad = err
			}
		}
	}}
	_, err = j.restic(call{stdout: out}, "ls", "--json", id)
	for _, e := range []error{bad, gz.Close(), f.Close()} {
		if err == nil {
			err = e
		}
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, filesFile(j.Ctx, id)); err != nil {
		return err
	}
	return writeJSON(metaFile(j.Ctx, id), m)
}

// refresh writes the list from what is really in the repository and drops files of removed backups
func (j *Job) refresh() error {
	var b bytes.Buffer
	if _, err := j.restic(call{stdout: &b}, "snapshots", "--json", "--host", j.host()); err != nil {
		return err
	}
	var raw []struct {
		ID      string    `json:"id"`
		Time    time.Time `json:"time"`
		Summary struct {
			Start time.Time `json:"backup_start"`
			End   time.Time `json:"backup_end"`
			Added int64     `json:"data_added_packed"`
			Files int64     `json:"total_files_processed"`
			Bytes int64     `json:"total_bytes_processed"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(b.Bytes(), &raw); err != nil {
		return err
	}
	list, have := []Snapshot{}, map[string]bool{}
	for _, r := range raw {
		if !idRe.MatchString(r.ID) {
			continue
		}
		s := Snapshot{ID: r.ID, Time: r.Time, Bytes: r.Summary.Bytes, AddedBytes: r.Summary.Added, Files: r.Summary.Files,
			Duration: int(r.Summary.End.Sub(r.Summary.Start).Seconds())}
		var m Meta
		readJSON(metaFile(j.Ctx, r.ID), &m)
		s.Types, s.Databases, s.Mailboxes, s.Domains, s.Incomplete = m.Types, m.Databases, m.Mailboxes, m.Domains, len(m.Failed) > 0
		if s.Types == nil {
			s.Types = []string{}
		}
		if s.Databases == nil {
			s.Databases = []DBInfo{}
		}
		if s.Mailboxes == nil {
			s.Mailboxes = []MailInfo{}
		}
		if s.Domains == nil {
			s.Domains = []string{}
		}
		list, have[r.ID] = append(list, s), true
	}
	sort.Slice(list, func(a, b int) bool { return list[a].Time.After(list[b].Time) })
	ents, _ := os.ReadDir(accountState(j.Ctx))
	for _, e := range ents {
		id, _, ok := strings.Cut(e.Name(), ".")
		if ok && len(id) == 64 && idRe.MatchString(id) && !have[id] {
			os.Remove(accountState(j.Ctx) + "/" + e.Name())
		}
	}
	return writeJSON(snapshotsFile(j.Ctx), list)
}

// Reindex reads the list and every missing file list from the repository
func (j *Job) Reindex() (int, error) {
	if err := j.refresh(); err != nil {
		return 0, err
	}
	n := 0
	for _, s := range Snapshots(j.Ctx) {
		if st, err := os.Stat(filesFile(j.Ctx, s.ID)); err == nil && st.Size() > 0 && readJSON(metaFile(j.Ctx, s.ID), &Meta{}) == nil {
			continue
		}
		if err := j.index(s.ID, nil); err != nil {
			return n, fmt.Errorf("backup %.8s: %w", s.ID, err)
		}
		n++
	}
	return n, j.refresh()
}

// ErrNoIndex means the file list has to be made again with backups-reindex
var ErrNoIndex = errors.New("the file list of this backup is not on the server, run a reindex")

// entries goes over a backup's files until fn returns false
func entries(ctx, id string, fn func(Entry) bool) error {
	f, err := os.Open(filesFile(ctx, id))
	if err != nil {
		return ErrNoIndex
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return ErrNoIndex
	}
	d := json.NewDecoder(bufio.NewReader(gz))
	for d.More() {
		var e Entry
		if d.Decode(&e) != nil {
			return ErrNoIndex
		}
		if !fn(e) {
			break
		}
	}
	return nil
}

type FileRow struct {
	Name  string    `json:"name"`
	Bytes int64     `json:"bytes"`
	MTime time.Time `json:"mtime"`
}

type DirRow struct {
	Name string `json:"name"`
}

type Listing struct {
	Dirs  []DirRow  `json:"dirs"`
	Files []FileRow `json:"files"`
}

// cleanPath is an absolute path inside a backup without any tricks in it
func cleanPath(p string) (string, error) {
	if p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\n\r") {
		return "", errors.New("the path is not valid")
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." || part == "." {
			return "", errors.New("the path is not valid")
		}
	}
	return path.Clean(p), nil
}

// List is one folder of a backup
func List(ctx, id, dir string) (Listing, error) {
	out := Listing{Dirs: []DirRow{}, Files: []FileRow{}}
	dir, err := cleanPath(dir)
	if err != nil {
		return out, err
	}
	// password hashes and certificates, only backups-recover reads them
	if dir == accountPath || strings.HasPrefix(dir, accountPath+"/") {
		return out, errors.New("there is no such folder in this backup")
	}
	found := dir == "/"
	err = entries(ctx, id, func(e Entry) bool {
		if e.Path == dir && e.Dir {
			found = true
		}
		if path.Dir(e.Path) != dir || e.Path == "/meta.json" || e.Path == accountPath {
			return true
		}
		if e.Dir {
			out.Dirs = append(out.Dirs, DirRow{path.Base(e.Path)})
		} else {
			out.Files = append(out.Files, FileRow{path.Base(e.Path), e.Bytes, e.MTime})
		}
		return true
	})
	if err == nil && !found {
		err = errors.New("there is no such folder in this backup")
	}
	return out, err
}

// lookup finds one path in a backup
func lookup(ctx, id, p string) (e Entry, err error) {
	found := false
	err = entries(ctx, id, func(x Entry) bool {
		if x.Path == p {
			e, found = x, true
		}
		return !found
	})
	if err == nil && !found {
		err = fmt.Errorf("%s is not in this backup", p)
	}
	return e, err
}
