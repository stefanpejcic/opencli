// ##############################################################################
// Script Name: internal/commands/update/update_scripts_test.go
// Description: Update scripts run in order, once, and the ones left are remembered.
// Usage: go test ./internal/commands/update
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
package update

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersionsBetween(t *testing.T) {
	tags := func() []string {
		return []string{"latest", "2.0.40", "2.1.0", "2.0.41", "2.0.41-beta", "2.1.1", "3.0.0", "2.0.9"}
	}
	none := func() []string { return nil }
	next := func() []string { return []string{"latest", "2.0.39", "2.0.40", "2.1.0"} }
	for _, c := range []struct {
		from, to string
		tags     func() []string
		want     string
	}{
		{"2.0.37", "2.0.40", none, "2.0.38 2.0.39 2.0.40"},
		{"2.0.40", "2.0.40", none, ""},
		{"2.0.41", "2.0.40", none, ""},
		{"2.0.40", "2.1.0", next, "2.1.0"},
		{"2.0.39", "2.1.0", next, "2.0.40 2.1.0"},
		{"2.0.40", "2.1.1", tags, "2.0.41 2.1.0 2.1.1"},
		{"2.0.40", "3.0.0", tags, "2.0.41 2.1.0 2.1.1 3.0.0"},
	} {
		got, err := versionsBetween(c.from, c.to, c.tags)
		if err != nil || strings.Join(got, " ") != c.want {
			t.Errorf("%s to %s: got %v %v", c.from, c.to, got, err)
		}
	}
	if _, err := versionsBetween("2.0.40", "2.1.1", none); err == nil {
		t.Error("an unreachable registry must stop the update, not skip the scripts")
	}
}

func TestPendingScripts(t *testing.T) {
	origFile, origFetch, origTouch := pendingFile, fetchScript, touchLock
	t.Cleanup(func() { pendingFile, fetchScript, touchLock = origFile, origFetch, origTouch })
	touchLock = func() {}
	dir := t.TempDir()
	pendingFile = filepath.Join(dir, "upgrade", "pending_scripts")
	ran := filepath.Join(dir, "ran")
	offline, broken := "", ""
	fetchScript = func(url, dest string) (bool, error) {
		v := strings.TrimSuffix(strings.TrimPrefix(url, scriptsURL), "/UPDATE.sh")
		if v == offline {
			return false, errors.New("timeout")
		}
		if v == "2.0.2" {
			return false, nil
		}
		s := "echo " + v + " >> " + ran + "\n"
		if v == broken {
			s += "exit 3\n"
		}
		return true, os.WriteFile(dest, []byte(s), 0o600)
	}
	step := func(name, version, wantRan, wantLeft string, wantErrs int) {
		t.Helper()
		os.Remove(ran)
		u := &updater{out: io.Discard, errw: io.Discard, logFile: filepath.Join(dir, "log")}
		u.runPendingScripts(version)
		r, _ := os.ReadFile(ran)
		left, _ := os.ReadFile(pendingFile)
		if got := strings.Join(strings.Fields(string(r)), " "); got != wantRan {
			t.Errorf("%s: ran %q", name, got)
		}
		if got := strings.Join(strings.Fields(string(left)), " "); got != wantLeft {
			t.Errorf("%s: left %q", name, got)
		}
		if len(u.errors) != wantErrs {
			t.Errorf("%s: errors %v", name, u.errors)
		}
	}

	writePending(mergePending([]pendingScript{{"2.0.10", 0}}, []string{"2.0.1", "2.0.2", "2.0.3", "2.0.4", "2.0.10"}))
	offline, broken = "2.0.4", "2.0.3"
	step("stops where GitHub doesn't answer", "2.0.10", "2.0.1 2.0.3", "2.0.3 1 2.0.4 0 2.0.10 0", 2)
	offline = ""
	step("goes on from there, not past the installed version", "2.0.9", "2.0.3 2.0.4", "2.0.3 2 2.0.10 0", 1)
	step("gives up on one that keeps failing", "2.0.10", "2.0.3 2.0.10", "", 2)
	step("nothing left", "2.0.10", "", "", 0)
	if _, err := os.Stat(pendingFile); !os.IsNotExist(err) {
		t.Error("the empty list was left behind")
	}
}

func TestFetchUpdateScript(t *testing.T) {
	origRetry := scriptsRetry
	t.Cleanup(func() { scriptsRetry = origRetry })
	scriptsRetry = 0
	busy := 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/busy":
			if busy > 0 {
				busy--
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			io.WriteString(w, "ok")
		case "/limit":
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "s")
	if ok, err := fetchUpdateScript(srv.URL+"/busy", dest); !ok || err != nil {
		t.Errorf("busy: %v %v", ok, err)
	}
	if ok, err := fetchUpdateScript(srv.URL+"/none", dest); ok || err != nil {
		t.Errorf("404: %v %v", ok, err)
	}
	if _, err := fetchUpdateScript(srv.URL+"/limit", dest); err == nil {
		t.Error("a rate limit was taken for a version without a script")
	}
}

func TestStoppedUpdateIsRemembered(t *testing.T) {
	old := startedFile
	startedFile = filepath.Join(t.TempDir(), "upgrade", "started")
	t.Cleanup(func() { startedFile = old })
	if v, n := startedVersion(); v != "" || n != 0 {
		t.Errorf("nothing was started: %q %d", v, n)
	}
	markStarted("2.1.1")
	markStarted("2.1.1")
	if v, n := startedVersion(); v != "2.1.1" || n != 2 {
		t.Errorf("got %q %d", v, n)
	}
	markStarted("2.1.2")
	if v, n := startedVersion(); v != "2.1.2" || n != 1 {
		t.Errorf("another version starts from one: %q %d", v, n)
	}
	markEnded()
	if v, _ := startedVersion(); v != "" {
		t.Errorf("still there: %q", v)
	}
	os.WriteFile(startedFile, []byte("../x 1"), 0o600)
	if v, _ := startedVersion(); v != "" {
		t.Errorf("a broken file gives %q", v)
	}
}

func TestCopyFileKeepsTheTarget(t *testing.T) {
	dir := t.TempDir()
	src, dst := dir+"/src", dir+"/dst"
	os.WriteFile(src, []byte("new"), 0o755)
	os.WriteFile(dst, []byte("older text"), 0o600)
	before, _ := os.Stat(dst)
	if err := copyFile(src, dst, false); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(dst)
	if b, _ := os.ReadFile(dst); string(b) != "new" || !os.SameFile(before, after) || after.Mode().Perm() != 0o600 {
		t.Errorf("%q %v", b, after.Mode())
	}
	if err := copyFile(src, dir+"/fresh", false); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir + "/fresh"); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("a new file: %v %v", st, err)
	}
	if copyFile(dir+"/missing", dst, false) == nil {
		t.Error("no error")
	}
	if b, _ := os.ReadFile(dst); string(b) != "new" {
		t.Error("a missing source changed the target")
	}
}

func TestBetaCountsAsItsRelease(t *testing.T) {
	tags := []string{"2.1.2", "2.1.3", "2.2.0-beta"}
	got, err := versionsBetween("2.1.3", releaseOf("2.2.0-beta"), func() []string { return addBeta(tags, "2.2.0") })
	if err != nil || len(got) != 1 || got[0] != "2.2.0" {
		t.Errorf("got %v, %v", got, err)
	}
	if len(addBeta(tags, "2.3.0")) != 3 {
		t.Error("a version nobody released was added")
	}
}
