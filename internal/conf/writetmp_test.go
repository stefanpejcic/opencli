// ##############################################################################
// Script Name: internal/conf/writetmp_test.go
// Description: Tests for writing files at fixed names in /tmp.
// Usage: go test ./internal/conf/
// Author: Stefan Pejcic
// Created: 24.12.2026
// Last Modified: 24.12.2026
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
	"errors"
	"os"
	"testing"
)

func TestWriteTmp(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(dir+"/target", []byte("keep"), 0o600)
	os.Symlink(dir+"/target", dir+"/link")
	if WriteTmp(dir+"/link", []byte("x"), 0o644) == nil || Read(dir+"/target") != "keep" {
		t.Error("a symlink was followed")
	}
	if err := WriteTmp(dir+"/new", []byte("longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteTmp(dir+"/new", []byte("x"), 0o600); err != nil || Read(dir+"/new") != "x" {
		t.Errorf("%v, got %q", err, Read(dir+"/new"))
	}
}

// fullDisk takes only the first bytes past the old end of the file
type fullDisk struct {
	*os.File
	room int64
}

func (d fullDisk) WriteAt(p []byte, off int64) (int, error) {
	if over := off + int64(len(p)) - d.room; over > 0 {
		n, _ := d.File.WriteAt(p[:int64(len(p))-over], off)
		return n, errors.New("no space left on device")
	}
	return d.File.WriteAt(p, off)
}

func TestOverwrite(t *testing.T) {
	path := t.TempDir() + "/f"
	for _, c := range []struct {
		old, content, want string
		room               int64
	}{
		{"one\ntwo\n", "three\n", "three\n", 100}, {"a", "longer", "longer", 100}, {"text", "", "", 100},
		{"one\ntwo\n", "much longer than before\n", "one\ntwo\n", 12},
	} {
		os.WriteFile(path, []byte(c.old), 0o600)
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		err = overwrite(fullDisk{f, c.room}, c.content)
		f.Close()
		if got := Read(path); got != c.want || (err != nil) != (c.want != c.content) {
			t.Errorf("%q over %q: %q, %v", c.content, c.old, got, err)
		}
	}
	if err := WriteInPlace(path+"new", "x"); err != nil || Read(path+"new") != "x" {
		t.Errorf("a new file: %v", err)
	}
}
