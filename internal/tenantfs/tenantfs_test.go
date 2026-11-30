// ##############################################################################
// Script Name: internal/tenantfs/tenantfs_test.go
// Description: Tests for tenantfs.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 21.11.2026
// Last Modified: 20.11.2026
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
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestApplyMode(t *testing.T) {
	m, _ := ApplyMode(0o644, "g+w")
	if m != 0o664 {
		t.Errorf("g+w: %o", m)
	}
	m, _ = ApplyMode(fs.ModeDir|0o755, "2775")
	if m.Perm() != 0o775 || m&fs.ModeSetgid == 0 {
		t.Errorf("2775: %v", m)
	}
}

func TestMv(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(root+"/site/inc", 0o755)
	src := root + "/site/inc/bad.php"
	os.WriteFile(src, []byte("x"), 0o644)
	if err := Mv(root, src, root+"/.quarantine/site/inc"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(root + "/.quarantine/site/inc/bad.php"); string(b) != "x" {
		t.Fatal("file didn't arrive")
	}
	if _, err := os.Lstat(src); err == nil {
		t.Fatal("source is still there")
	}
}

func TestMvRefusesLinksAndOutsidePaths(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	os.WriteFile(root+"/a.php", []byte("x"), 0o644)
	// a quarantine folder that points out of the volume
	os.Symlink(outside, root+"/.quarantine")
	if Mv(root, root+"/a.php", root+"/.quarantine") == nil {
		t.Error("moved into a symlinked folder")
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Error("file left the root")
	}
	os.Remove(root + "/.quarantine")
	// a symlink as the source
	os.Symlink("/etc/hostname", root+"/link.php")
	if Mv(root, root+"/link.php", root+"/.quarantine") == nil {
		t.Error("moved a symlink")
	}
	if Mv(root, outside+"/x", root+"/.quarantine") == nil || Mv(root, root+"/a.php", outside) == nil {
		t.Error("accepted a path outside root")
	}
	if Mv(root, root+"/a.php", root+"/../"+filepath.Base(outside)) == nil {
		t.Error("accepted .. in the destination")
	}
}

func TestAppend(t *testing.T) {
	root := t.TempDir()
	os.Mkdir(root+"/.quarantine", 0o755)
	meta := root + "/.quarantine/.metadata.jsonl"
	if err := Append(root, meta, 0o644, []byte("one\n")); err != nil {
		t.Fatal(err)
	}
	Append(root, meta, 0o644, []byte("two\n"))
	if b, _ := os.ReadFile(meta); string(b) != "one\ntwo\n" {
		t.Fatalf("got %q", b)
	}
}

func TestAppendRefusesFifoAndSymlink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	fifo := root + "/.metadata.jsonl"
	if err := syscall.Mkfifo(fifo, 0o666); err != nil {
		t.Skip("no mkfifo here")
	}
	// with and without a reader on the other end, a plain open would hang on the second
	for _, withReader := range []bool{true, false} {
		if withReader {
			r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
		}
		done := make(chan error, 1)
		go func() { done <- Append(root, fifo, 0o644, []byte("x\n")) }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("wrote into a fifo (reader: %v)", withReader)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("Append blocked on a fifo (reader: %v)", withReader)
		}
	}
	os.WriteFile(outside+"/target", nil, 0o644)
	os.Symlink(outside+"/target", root+"/link")
	if Append(root, root+"/link", 0o644, []byte("x")) == nil {
		t.Error("followed a symlink")
	}
	if b, _ := os.ReadFile(outside + "/target"); len(b) != 0 {
		t.Error("wrote through a symlink")
	}
}
