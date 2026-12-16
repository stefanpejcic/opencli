// ##############################################################################
// Script Name: internal/waflog/waflog_test.go
// Description: Tests for waflog.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 16.12.2026
// Last Modified: 16.12.2026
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

package waflog

import (
	"bytes"
	"compress/gzip"
	"os"
	"strings"
	"syscall"
	"testing"
)

func entry(host, id string) string {
	return `{"transaction":{"id":"` + id + `","server_id":"` + host + `","is_interrupted":true}}`
}

func write(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
}

func ids(lines [][]byte) string {
	var out []string
	for _, l := range lines {
		i := bytes.Index(l, []byte(`"id":"`))
		out = append(out, string(l[i+6:i+8]))
	}
	return strings.Join(out, ",")
}

func TestHostAndBelongs(t *testing.T) {
	l := []byte(entry("WWW.Example.com", "01"))
	if Host(l) != "WWW.Example.com" {
		t.Fatalf("host %q", Host(l))
	}
	for d, want := range map[string]bool{"example.com": true, "Example.COM": true, "www.example.com": true, "ample.com": false, "sub.example.com": false} {
		if Belongs(l, d) != want {
			t.Errorf("Belongs(%q) = %v", d, !want)
		}
	}
	if Belongs([]byte(`{"transaction":{}}`), "example.com") {
		t.Error("entry without server_id belongs to a domain")
	}
}

func TestByDomainReadsLegacyThenShared(t *testing.T) {
	Dir = t.TempDir()
	write(t, Legacy("a.com"), entry("a.com", "01"))
	write(t, Shared(), entry("b.com", "02"), entry("www.a.com", "03"), entry("www.b.com", "04"), entry("A.com", "05"), entry("c.com", "06"))
	got := ByDomain([]string{"a.com", "b.com"})
	if ids(got["a.com"]) != "01,03,05" || ids(got["b.com"]) != "02,04" {
		t.Fatalf("a=%s b=%s", ids(got["a.com"]), ids(got["b.com"]))
	}
	// an account that owns both names gets each entry once, under the exact one
	got = ByDomain([]string{"b.com", "www.b.com"})
	if ids(got["b.com"]) != "02" || ids(got["www.b.com"]) != "04" {
		t.Fatalf("b=%s www=%s", ids(got["b.com"]), ids(got["www.b.com"]))
	}
	if Size("c.com") != int64(len(entry("c.com", "06"))+1) {
		t.Fatalf("size %d", Size("c.com"))
	}
}

func TestExtract(t *testing.T) {
	Dir = t.TempDir()
	write(t, Shared(), entry("a.com", "01"), entry("b.com", "02"), entry("a.com", "03"))
	dst := t.TempDir() + "/waf/a.com.log"
	if ok, err := Extract("a.com", dst); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if b, _ := os.ReadFile(dst); string(b) != entry("a.com", "01")+"\n"+entry("a.com", "03")+"\n" {
		t.Fatalf("extract %q", b)
	}
	if ok, _ := Extract("none.com", t.TempDir()+"/x.log"); ok {
		t.Fatal("extracted entries for a domain without any")
	}
}

func TestPurge(t *testing.T) {
	Dir = t.TempDir()
	write(t, Legacy("a.com"), entry("a.com", "01"))
	write(t, Legacy("a.com")+".1", entry("a.com", "02"))
	write(t, Legacy("ab.com"), entry("ab.com", "03"))
	write(t, Shared(), entry("a.com", "04"), entry("b.com", "05"), entry("www.a.com", "06"))
	write(t, Shared()+".1", entry("a.com", "07"), entry("b.com", "08"))
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(entry("b.com", "09") + "\n" + entry("a.com", "10") + "\n"))
	zw.Close()
	os.WriteFile(Shared()+".2.gz", gz.Bytes(), 0o640)
	st, _ := os.Stat(Shared())
	ino := st.Sys().(*syscall.Stat_t).Ino

	if err := Purge("a.com"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{Legacy("a.com"), Legacy("a.com") + ".1"} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("%s still there", f)
		}
	}
	if _, err := os.Stat(Legacy("ab.com")); err != nil {
		t.Error("purged a domain that only shares a prefix")
	}
	st, _ = os.Stat(Shared())
	if st.Sys().(*syscall.Stat_t).Ino != ino {
		t.Error("all.log got a new inode, caddy would keep writing to the old one")
	}
	check := func(path, want string) {
		t.Helper()
		var lines [][]byte
		each(path, func(l []byte) { lines = append(lines, append([]byte(nil), l...)) })
		if ids(lines) != want {
			t.Errorf("%s: %s, want %s", path, ids(lines), want)
		}
	}
	check(Shared(), "05")
	check(Shared()+".1", "08")
	check(Shared()+".2.gz", "09")
}
