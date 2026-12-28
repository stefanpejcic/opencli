// ##############################################################################
// Script Name: internal/commands/email/quotas_test.go
// Description: Tests for email-quotas.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 27.12.2026
// Last Modified: 28.12.2026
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

package email

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// quotasFixture is a mail store where x.com belongs to uid 1003 and y.com to 1004, gone.com to nobody
func quotasFixture(t *testing.T) (store string, uidOf func(p string) int) {
	if os.Getuid() != 0 {
		t.Skip("chown needs root")
	}
	dir := t.TempDir()
	log, acc, homes, owner, settle := quotasLog, quotasAccounts, quotasHomes, quotasOwner, quotasSettle
	t.Cleanup(func() {
		quotasLog, quotasAccounts, quotasHomes, quotasOwner, quotasSettle = log, acc, homes, owner, settle
	})
	quotasLog, quotasAccounts, quotasHomes = filepath.Join(dir, "log"), filepath.Join(dir, "accounts"), filepath.Join(dir, "home")
	quotasSettle = func(map[string]string) bool { return true }
	quotasOwner = func(d string) (string, string, int, error) {
		switch d {
		case "x.com":
			return "ana", "ana", 1003, nil
		case "y.com":
			return "bob", "bob", 1004, nil
		}
		return "", "", 0, errors.New("No owner detected for domain: " + d)
	}
	store = filepath.Join(dir, "mail")
	for p, uid := range map[string]int{"x.com/info": 1003, "x.com/sales": 1003, "y.com/bob": 1004, "gone.com/old": 7} {
		os.MkdirAll(filepath.Join(store, p, "cur"), 0o755)
		os.WriteFile(filepath.Join(store, p, "cur/1.mail"), nil, 0o600)
		for _, s := range []string{"..", ".", "cur", "cur/1.mail"} {
			os.Chown(filepath.Join(store, p, s), uid, uid)
		}
	}
	os.WriteFile(quotasAccounts, []byte("info@x.com|h1|1003\nsales@x.com|h2|1003\nbob@y.com|h3|1004\n"), 0o640)
	return store, func(p string) int {
		var st syscall.Stat_t
		if err := syscall.Lstat(p, &st); err != nil {
			t.Fatal(err)
		}
		return int(st.Uid)
	}
}

func quotasOut(t *testing.T, fn func() int) (string, int) {
	orig := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	code := fn()
	w.Close()
	os.Stdout = orig
	b, _ := io.ReadAll(r)
	return string(b), code
}

func quotasAcc(t *testing.T) map[string]string {
	a, err := quotasReadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestQuotasCheck(t *testing.T) {
	store, uidOf := quotasFixture(t)
	check := func(targets ...string) (string, int) {
		return quotasOut(t, func() int { return quotasCheck(store, targets, quotasAcc(t), true) })
	}
	if out, code := check(); code != 0 || !strings.Contains(out, `"wrong":[]`) || !strings.Contains(out, `"checked":3`) {
		t.Fatalf("all fine: %d %s", code, out)
	}

	bad := filepath.Join(store, "x.com/sales/cur/1.mail")
	os.Chown(bad, 0, 0)
	os.WriteFile(quotasAccounts, []byte("info@x.com|h1|1003\nsales@x.com|h2|1003\nbob@y.com|h3\n"), 0o640)
	out, code := check()
	if code != 1 || !strings.Contains(out, "sales@x.com") || !strings.Contains(out, "bob@y.com") || strings.Contains(out, "info@x.com") {
		t.Fatalf("two wrong: %d %s", code, out)
	}
	if out, _ := check("x.com"); strings.Contains(out, "bob@y.com") || !strings.Contains(out, "sales@x.com") {
		t.Fatalf("only x.com: %s", out)
	}
	if out, code := check("info@x.com"); code != 0 {
		t.Fatalf("only info@x.com: %d %s", code, out)
	}
	if out, code := check("nobody@x.com"); code != 1 || !strings.Contains(out, "does not exist") {
		t.Fatalf("made up address: %d %s", code, out)
	}
	if uidOf(bad) != 0 {
		t.Fatal("--check changed a file")
	}
}

func TestQuotasFix(t *testing.T) {
	store, uidOf := quotasFixture(t)
	os.WriteFile(quotasAccounts, []byte("info@x.com|h1|5000\nsales@x.com|h2|1003\nbob@y.com|h3\n"), 0o640)
	var settled map[string]string
	quotasSettle = func(m map[string]string) bool {
		settled = m
		return true
	}
	for _, p := range []string{"x.com/info/cur/1.mail", "x.com/sales/cur", "y.com/bob"} {
		os.Chown(filepath.Join(store, p), 0, 0)
	}

	// one address leaves the rest alone
	if out, code := quotasOut(t, func() int { return quotasFix(store, []string{"info@x.com"}, quotasAcc(t)) }); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if uidOf(store+"/x.com/info/cur/1.mail") != 1003 || uidOf(store+"/x.com/sales/cur") != 0 {
		t.Fatal("only info@x.com should be fixed")
	}
	if a := quotasAcc(t); a["info@x.com"] != "1003" || a["bob@y.com"] != "" || len(settled) != 1 {
		t.Fatalf("accounts %v, waited for %v", a, settled)
	}

	if out, code := quotasOut(t, func() int { return quotasFix(store, nil, quotasAcc(t)) }); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if b, _ := os.ReadFile(quotasAccounts); string(b) != "info@x.com|h1|1003\nsales@x.com|h2|1003\nbob@y.com|h3|1004\n" {
		t.Fatalf("accounts file: %q", b)
	}
	if uidOf(store+"/x.com/sales/cur") != 1003 || uidOf(store+"/y.com/bob") != 1004 || uidOf(store+"/gone.com/old") != 7 {
		t.Fatal("wrong owners after fixing all")
	}
	if out, code := quotasOut(t, func() int { return quotasCheck(store, nil, quotasAcc(t), false) }); code != 0 {
		t.Fatalf("still wrong: %s", out)
	}
}

func TestQuotasFixReportsErrors(t *testing.T) {
	store, _ := quotasFixture(t)
	if out, _ := quotasOut(t, func() int { return quotasFix(store, []string{"gone.com"}, quotasAcc(t)) }); !strings.Contains(out, "Error: No owner detected for domain: gone.com") {
		t.Errorf("OpenAdmin shows the line with Error: %s", out)
	}
	fix := func(targets ...string) (string, int) {
		return quotasOut(t, func() int { return quotasFix(store, targets, quotasAcc(t)) })
	}
	for _, target := range []string{"nobody@x.com", "gone.com"} {
		if out, code := fix(target); code != 1 || !strings.Contains(out, "errors, not everything") {
			t.Errorf("%s: %d %s", target, code, out)
		}
	}
	quotasSettle = func(map[string]string) bool { return false }
	os.WriteFile(quotasAccounts, []byte("info@x.com|h1|5000\n"), 0o640)
	if out, code := fix(); code != 1 || !strings.Contains(out, "did not take the new UIDs") {
		t.Errorf("mailserver kept the old uid: %d %s", code, out)
	}
}

// moved mail is followed in the server's storage, a link inside a mailbox never is
func TestQuotasSymlinks(t *testing.T) {
	store, uidOf := quotasFixture(t)
	moved, outside := t.TempDir(), t.TempDir()
	os.Rename(filepath.Join(store, "x.com"), moved+"/x.com")
	os.Symlink(moved+"/x.com", filepath.Join(store, "x.com"))
	os.Chown(moved+"/x.com/info/cur/1.mail", 0, 0)
	os.WriteFile(outside+"/keep", nil, 0o600)
	os.Symlink(outside, moved+"/x.com/info/link")
	if out, code := quotasOut(t, func() int { return quotasFix(store, nil, quotasAcc(t)) }); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if uidOf(moved+"/x.com/info/cur/1.mail") != 1003 || uidOf(moved+"/x.com/info/link") != 1003 {
		t.Fatal("the moved folder was not fixed")
	}
	if uidOf(outside) != 0 || uidOf(outside+"/keep") != 0 {
		t.Fatal("a link in a mailbox was followed")
	}
}

// a user can put any link in their own home
func TestQuotasUserDir(t *testing.T) {
	_, uidOf := quotasFixture(t)
	outside := t.TempDir()
	os.WriteFile(outside+"/keep", nil, 0o600)
	os.MkdirAll(quotasHomes+"/ana/mail/x.com/info/cur", 0o755)
	os.MkdirAll(quotasHomes+"/bob/mail", 0o755)
	os.Symlink(outside, quotasHomes+"/bob/mail/y.com")
	out, code := quotasOut(t, func() int { return quotasFix("user_dir", nil, quotasAcc(t)) })
	if code != 1 || !strings.Contains(out, "is a symlink, not followed") {
		t.Fatalf("%d %s", code, out)
	}
	if uidOf(quotasHomes+"/ana/mail/x.com/info/cur") != 1003 {
		t.Fatal("ana's mailbox was not fixed")
	}
	if uidOf(outside) != 0 || uidOf(outside+"/keep") != 0 {
		t.Fatal("followed a link out of the home")
	}
	// the same folders written as a path
	out, code = quotasOut(t, func() int { return quotasFix(quotasHomes+"/*/mail/", nil, quotasAcc(t)) })
	if code != 1 || !strings.Contains(out, "is a symlink, not followed") || uidOf(outside) != 0 || uidOf(outside+"/keep") != 0 {
		t.Fatalf("followed a link out of the home: %d %s", code, out)
	}
}
