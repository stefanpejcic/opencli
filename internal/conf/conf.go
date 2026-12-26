// ##############################################################################
// Script Name: internal/conf/conf.go
// Description: Reading and writing key=value config files the way grep, cut and sed did.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 20.11.2026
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

package conf

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Common config file paths
const (
	Panel     = "/etc/openpanel/openpanel/conf/openpanel.config"
	AdminINI  = "/etc/openpanel/openadmin/config/admin.ini"
	UsersDir  = "/etc/openpanel/openpanel/core/users"
	Caddyfile = "/etc/openpanel/caddy/Caddyfile"
	RootEnv   = "/root/.env"
)

// ComposeTemplateDir has the docker-compose.yml, .env and autostart.services new accounts are made from
const ComposeTemplateDir = "/etc/openpanel/docker/compose/2.0"

// legacyComposeTemplateDir is where installs before 2.0.35 keep the templates
const legacyComposeTemplateDir = "/etc/openpanel/docker/compose/1.0"

// EnsureComposeTemplateDir moves an older 1.0 template folder to 2.0 and leaves 1.0 as a symlink, so old scripts and custom ones still find it
func EnsureComposeTemplateDir() {
	if _, err := os.Lstat(ComposeTemplateDir); err == nil {
		return
	}
	st, err := os.Lstat(legacyComposeTemplateDir)
	if err != nil || !st.IsDir() {
		return
	}
	if os.Rename(legacyComposeTemplateDir, ComposeTemplateDir) == nil {
		os.Symlink(filepath.Base(ComposeTemplateDir), legacyComposeTemplateDir)
	}
}

// Lines reads a file into lines, nil when it can't be read
func Lines(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// Raw is `grep "^key=" file | cut -d= -f2-` keeping only the first match, ok tells if the key exists
func Raw(path, key string) (string, bool) {
	for _, l := range Lines(path) {
		if strings.HasPrefix(l, key+"=") {
			return l[len(key)+1:], true
		}
	}
	return "", false
}

// Last is the same as Raw but takes the last match, like `| tail -n1`
func Last(path, key string) (string, bool) {
	val, found := "", false
	for _, l := range Lines(path) {
		if strings.HasPrefix(l, key+"=") {
			val, found = l[len(key)+1:], true
		}
	}
	return val, found
}

// Get returns the value with surrounding quotes and spaces stripped, "" when missing
func Get(path, key string) string {
	v, _ := Raw(path, key)
	return Unquote(v)
}

// Unquote trims spaces and one pair of matching quotes
func Unquote(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		v = v[1 : len(v)-1]
	}
	return v
}

// StripQuotes deletes every quote, like `tr -d '"' | tr -d "'"`
func StripQuotes(v string) string {
	return strings.NewReplacer(`"`, "", `'`, "").Replace(v)
}

// Env reads KEY from an .env file the way the scripts did: last match, quotes and whitespace removed
func Env(path, key string) string {
	v, _ := Last(path, key)
	v = StripQuotes(v)
	return strings.Join(strings.Fields(v), "")
}

// WriteTmp is os.WriteFile that refuses a symlink somebody left at a fixed /tmp name
func WriteTmp(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// WriteInPlace overwrites a file keeping its inode, owner and mode, like `cat tmp > file`. When the disk is full the old text is put back
func WriteInPlace(path, content string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	err = overwrite(f, content)
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// WriteInPlaceOwned is WriteInPlace for files in an account's home, a symlink or fifo there is refused instead of followed
func WriteInPlaceOwned(path, content string) error {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return overwrite(f, content)
}

// overwrite writes over the old bytes and cuts the rest off after, emptying the file first would leave it empty on a full disk
func overwrite(f file, content string) error {
	old, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	if _, err = f.WriteAt([]byte(content), 0); err == nil {
		err = f.Truncate(int64(len(content)))
	}
	if err != nil {
		// the old text fits, its blocks are still there
		f.WriteAt(old, 0)
		f.Truncate(int64(len(old)))
	}
	return err
}

type file interface {
	io.Reader
	io.WriterAt
	Truncate(size int64) error
}

func Exists(path string) bool { _, err := os.Stat(path); return err == nil }

// IsFile reports whether path is a regular file, like [[ -f ]]
func IsFile(path string) bool { st, err := os.Stat(path); return err == nil && st.Mode().IsRegular() }

// IsDir reports whether path is a directory, like [[ -d ]]
func IsDir(path string) bool { st, err := os.Stat(path); return err == nil && st.IsDir() }

// Read returns a file's content or ""
func Read(path string) string { b, _ := os.ReadFile(path); return string(b) }

// ModuleEnabled checks enabled_modules in openpanel.config for a module name
func ModuleEnabled(name string) bool {
	v, _ := Raw(Panel, "enabled_modules")
	for _, m := range strings.Split(StripQuotes(v), ",") {
		if strings.TrimSpace(m) == name {
			return true
		}
	}
	return false
}

// SetModule adds a module to enabled_modules in openpanel.config or removes it, the list is kept inside its quotes. False means nothing changed
func SetModule(name string, on bool) bool {
	changed := false
	SedFile(Panel, func(lines []string) []string {
		for i, l := range lines {
			v, ok := strings.CutPrefix(l, "enabled_modules=")
			if !ok {
				continue
			}
			if n := "enabled_modules=" + setModule(v, name, on); n != l {
				lines[i], changed = n, true
			}
		}
		return lines
	})
	return changed
}

// setModule edits the list itself, a value with nothing to change comes back as it was unless a module stands outside the quotes
func setModule(v, name string, on bool) string {
	var mods []string
	has := false
	for _, m := range strings.Split(StripQuotes(v), ",") {
		m = strings.TrimSpace(m)
		if m == name {
			if !on || has {
				continue
			}
			has = true
		}
		if m != "" {
			mods = append(mods, m)
		}
	}
	if on && !has {
		mods = append(mods, name)
	}
	out := strings.Join(mods, ",")
	if strings.ContainsAny(v, `"'`) {
		out = `"` + out + `"`
	}
	return out
}

// WriteFileKeep writes content like sed -i does: a new file renamed over the old one with the same mode and owner, skip when unchanged and lazy is set
func WriteFileKeep(path, content string, lazy bool) error {
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if lazy && string(old) == content {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	// random name made with O_EXCL, a fixed name next to the file could be a planted symlink
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".opencli-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.WriteString(content)
	if werr == nil {
		werr = f.Chmod(st.Mode().Perm())
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(tmp)
		return werr
	}
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		os.Lchown(tmp, int(s.Uid), int(s.Gid))
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// SedFile edits a file line by line like sed -i, prints sed's error and returns false when it can't be read
func SedFile(path string, edit func(lines []string) []string) bool {
	defer Lock(path)()
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sed: can't read %s: No such file or directory\n", path)
		return false
	}
	s := string(b)
	nl := strings.HasSuffix(s, "\n")
	s = strings.TrimSuffix(s, "\n")
	var lines []string
	if s != "" || nl {
		lines = strings.Split(s, "\n")
	}
	lines = edit(lines)
	out := strings.Join(lines, "\n")
	if nl && len(lines) > 0 {
		out += "\n"
	}
	if err := WriteFileKeep(path, out, false); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s was not changed: %v\n", path, err)
		return false
	}
	return true
}
