// ##############################################################################
// Script Name: internal/domlog/domlog_test.go
// Description: Tests for domlog.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 22.12.2026
// Last Modified: 22.12.2026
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

package domlog

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestRemove(t *testing.T) {
	base := t.TempDir()
	for _, d := range []string{"open.tld", "closed.tld", "other.tld"} {
		os.MkdirAll(filepath.Join(base, d), 0o755)
		os.WriteFile(filepath.Join(base, d, "access.log"), []byte("old\n"), 0o644)
		os.WriteFile(filepath.Join(base, d, "access.log.1.gz"), []byte("x"), 0o644)
	}
	log := filepath.Join(base, "open.tld", "access.log")
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	remove(base, openFiles(strconv.Itoa(os.Getpid())), []string{"open.tld", "closed.tld", "gone.tld", "", "..", "a/../other.tld"})

	if b, err := os.ReadFile(log); err != nil || len(b) != 0 {
		t.Fatalf("a log that is open must be emptied and kept: %q %v", b, err)
	}
	if _, err := os.Stat(log + ".1.gz"); err == nil {
		t.Fatal("the rotated log stayed")
	}
	if _, err := os.Stat(filepath.Join(base, "closed.tld")); err == nil {
		t.Fatal("a log nobody has open must be removed")
	}
	if _, err := os.Stat(filepath.Join(base, "other.tld", "access.log.1.gz")); err != nil {
		t.Fatal("another domain was touched")
	}
	// the domain is back: what the old handle writes is in the file the panel reads
	f.WriteString("new\n")
	if b, _ := os.ReadFile(log); string(b) != "new\n" {
		t.Fatalf("got %q", b)
	}
}
