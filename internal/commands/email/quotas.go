// ##############################################################################
// Script Name: internal/commands/email/quotas.go
// Description: Fixes the owner of mailboxes, for all domains or only the given ones.
// Usage: opencli email-quotas [<EMAIL|DOMAIN>...] [--check [--json]]
// Author: Stefan Pejcic
// Created: 03.12.2025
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
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/ojson"
	"opencli/internal/podman"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
	"opencli/internal/text"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "email-quotas",
		Desc:  "Fixes the owner of mailboxes, for all domains or only the given ones.",
		Usage: "opencli email-quotas [<EMAIL|DOMAIN>...] [--check [--json]]",
		Run:   quotas,
	})
}

// vars so tests can point them elsewhere
var (
	quotasLog      = "/var/log/openpanel/admin/email-quotas.log"
	quotasAccounts = suAccounts
	quotasHomes    = "/home"
	quotasOwner    = quotasOwnerOf
	quotasSettle   = quotasWaitDovecot
)

func quotasLogf(format string, a ...any) {
	line := time.Now().Format("2006-01-02 15:04:05") + " : " + fmt.Sprintf(format, a...)
	fmt.Println(line)
	if f, err := os.OpenFile(quotasLog, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
		fmt.Fprintln(f, line)
		f.Close()
	} else {
		fmt.Fprintf(os.Stderr, "tee: %s: No such file or directory\n", quotasLog)
	}
}

var whoRe = rx.New(`^(\S+) (\S+)$`)

func quotasHelp() {
	fmt.Println("Usage: opencli email-quotas [<EMAIL|DOMAIN>...] [--check [--json]]")
	fmt.Println("Docs: https://openpanel.com/docs/opencli/email/#fix-mail-permissions")
	cli.Exit(1)
}

func quotas(args []string) int {
	emailGate()
	check, asJSON := false, false
	var targets []string
	for _, a := range args {
		switch {
		case a == "--check":
			check = true
		case a == "--json":
			asJSON = true
		case suEmailRe.MatchString(a), strings.Contains(a, ".") && !strings.Contains(a, "..") && suDomainDirRe.MatchString(a):
			targets = append(targets, strings.ToLower(a))
		default:
			fmt.Printf("Error: '%s' is not an email address or a domain.\n", a)
			quotasHelp()
		}
	}
	if asJSON && !check {
		quotasHelp()
	}
	v, _ := conf.Raw(conf.AdminINI, "email_storage_location")
	store := text.Xargs(v)
	accounts, err := quotasReadAccounts()
	if err != nil {
		cli.Failerr("Error: could not read %s: %v", quotasAccounts, err)
	}
	if check {
		return quotasCheck(store, targets, accounts, asJSON)
	}
	return quotasFix(store, targets, accounts)
}

// quotasReadAccounts is address to uid, empty when the line has none
func quotasReadAccounts() (map[string]string, error) {
	b, err := os.ReadFile(quotasAccounts)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, l := range recLines(string(b)) {
		f := strings.Split(l, "|")
		if len(f) < 2 || !strings.Contains(f[0], "@") {
			continue
		}
		uid := ""
		if len(f) > 2 {
			uid = strings.TrimSpace(f[2])
		}
		out[strings.ToLower(strings.TrimSpace(f[0]))] = uid
	}
	return out, nil
}

// quotasOwnerOf is the username, context and uid a domain belongs to, or why there is none
func quotasOwnerOf(domain string) (string, string, int, error) {
	who, _ := sh.Opencli("domains-whoowns", domain, "--context").Out()
	m := whoRe.FindStringSubmatch(who)
	if m == nil {
		return "", "", 0, fmt.Errorf("No owner detected for domain: %s", domain)
	}
	var st syscall.Stat_t
	if syscall.Stat("/home/"+m[2], &st) != nil {
		return "", "", 0, fmt.Errorf("/home/%s not found for domain: %s", m[2], domain)
	}
	return m[1], m[2], int(st.Uid), nil
}

// quotasBox is one domain with its mail folder and the accounts on it
type quotasBox struct {
	domain string
	dirs   []string // more than one only when a copy is left in another home
	emails []string // accounts to look at
	whole  bool     // false when only some of its mailboxes were asked for
}

// quotasBoxes lists domains that have a mail folder or an account, only the asked ones when there are targets
func quotasBoxes(store string, targets []string, accounts map[string]string) []*quotasBox {
	pattern := quotasHomes + "/*/mail/*"
	if strings.HasPrefix(store, "/") {
		pattern = strings.TrimSuffix(store, "/") + "/*"
	}
	byName := map[string]*quotasBox{}
	get := func(d string) *quotasBox {
		if byName[d] == nil {
			byName[d] = &quotasBox{domain: d, whole: len(targets) == 0}
		}
		return byName[d]
	}
	dirs, _ := filepath.Glob(pattern)
	for _, d := range dirs {
		name := filepath.Base(d)
		if !strings.HasPrefix(name, ".") && conf.IsDir(d) {
			b := get(name)
			b.dirs = append(b.dirs, d)
		}
	}
	for a := range accounts {
		_, d, _ := strings.Cut(a, "@")
		get(d)
	}
	for _, t := range targets {
		if _, d, isMail := strings.Cut(t, "@"); isMail {
			if b := get(d); !b.whole {
				b.emails = append(b.emails, t)
			}
			continue
		}
		get(t).whole = true
	}
	var out []*quotasBox
	for _, b := range byName {
		if b.whole {
			b.emails = nil
			for a := range accounts {
				if strings.HasSuffix(a, "@"+b.domain) {
					b.emails = append(b.emails, a)
				}
			}
		} else if len(b.emails) == 0 {
			continue
		}
		sort.Strings(b.emails)
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].domain < out[j].domain })
	return out
}

// quotasServerStore is whether mail is in one place for the whole server, a path with * can lead into the homes of users
func quotasServerStore(store string) bool {
	return strings.HasPrefix(store, "/") && !strings.Contains(store, "*")
}

// quotasOpen opens the mail folder of a domain. A folder moved elsewhere with a symlink is followed only in the
// server's own storage, in a home the user could point it at anything.
func quotasOpen(store, ctx, dir string) (*os.Root, error) {
	if quotasServerStore(store) {
		return os.OpenRoot(dir)
	}
	home := quotasHomes + "/" + ctx
	if !strings.HasPrefix(dir, home+"/") {
		return nil, fmt.Errorf("%s is not in the home of the domain's owner", dir)
	}
	if st, err := os.Lstat(dir); err != nil {
		return nil, err
	} else if st.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symlink, not followed", dir)
	}
	return tenantfs.OpenDir(home, dir)
}

// quotasWalk goes over p, fn gets every file with a wrong owner. Mail moves between folders all the time, so files that are gone are fine
func quotasWalk(r *os.Root, p string, uid int, fn func(p string, st *syscall.Stat_t) error) []error {
	var errs []error
	if st, err := r.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return []error{err}
	} else if st.Mode()&fs.ModeSymlink != 0 {
		return []error{fmt.Errorf("%s is a symlink, not followed", p)}
	}
	fs.WalkDir(r.FS(), p, func(p string, _ fs.DirEntry, err error) error {
		if err == nil {
			var fi os.FileInfo
			if fi, err = r.Lstat(p); err == nil {
				if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
					err = fn(p, st)
				}
			}
		}
		if err == fs.SkipAll {
			return err
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
		return nil
	})
	return errs
}

func quotasCheck(store string, targets []string, accounts map[string]string, asJSON bool) int {
	wrong, failed := []any{}, []any{}
	checked := 0
	for _, b := range quotasBoxes(store, targets, accounts) {
		// a domain that isn't on this server anymore has no right owner
		_, ctx, uid, err := quotasOwner(b.domain)
		if err != nil {
			if len(targets) > 0 {
				failed = append(failed, err.Error())
			}
			continue
		}
		var roots []*os.Root
		for _, d := range b.dirs {
			r, err := quotasOpen(store, ctx, d)
			if err != nil {
				failed = append(failed, err.Error())
				continue
			}
			roots = append(roots, r)
		}
		for _, email := range b.emails {
			have, isAccount := accounts[email]
			if !isAccount {
				failed = append(failed, email+" does not exist")
				continue
			}
			checked++
			reason := ""
			if have != strconv.Itoa(uid) {
				reason = fmt.Sprintf("the mail server delivers as UID %s, should be %d", have, uid)
				if have == "" {
					reason = fmt.Sprintf("the mail server has no UID for it, should be %d", uid)
				}
			}
			user, _, _ := strings.Cut(email, "@")
			for _, r := range roots {
				if reason != "" {
					break
				}
				for _, e := range quotasWalk(r, user, uid, func(p string, st *syscall.Stat_t) error {
					reason = fmt.Sprintf("%s/%s belongs to UID %d, should be %d", b.domain, p, st.Uid, uid)
					return fs.SkipAll
				}) {
					failed = append(failed, email+": "+e.Error())
				}
			}
			if reason != "" {
				wrong = append(wrong, ojson.New().Set("email", email).Set("reason", reason))
				if !asJSON {
					fmt.Printf("%s: %s\n", email, reason)
				}
			}
		}
		for _, r := range roots {
			r.Close()
		}
	}
	if asJSON {
		fmt.Println(ojson.Compact(ojson.New().Set("checked", checked).Set("wrong", wrong).Set("errors", failed)))
	} else {
		for _, f := range failed {
			cli.Errf("Error: %v", f)
		}
		fmt.Printf("Checked %d mailboxes, %d with a wrong owner.\n", checked, len(wrong))
	}
	if len(wrong)+len(failed) > 0 {
		return 1
	}
	return 0
}

func quotasFix(store string, targets []string, accounts map[string]string) int {
	folder := quotasHomes + "/*/mail/"
	if strings.HasPrefix(store, "/") {
		folder = store
	}
	boxes := quotasBoxes(store, targets, accounts)
	total, failures := len(boxes), 0
	fail := func(format string, a ...any) {
		failures++
		quotasLogf("Error: "+format, a...)
	}
	quotasLogf("Total mail domains in %s: [%d]", folder, total)

	type job struct {
		*quotasBox
		username, ctx string
		uid           int
	}
	var jobs []job
	setUID := map[string]string{}
	for i, b := range boxes {
		quotasLogf("[*] DOMAIN: %s [%d/%d]", b.domain, i+1, total)
		username, ctx, uid, err := quotasOwner(b.domain)
		if err != nil {
			if len(targets) > 0 {
				fail("%v", err)
			} else {
				quotasLogf("%s skipped - %v", b.domain, err)
			}
			continue
		}
		quotasLogf("USERNAME: %s - CONTEXT: %s (UID: %d)", username, ctx, uid)
		for _, e := range b.emails {
			if have, ok := accounts[e]; !ok {
				fail("%s does not exist", e)
			} else if have != strconv.Itoa(uid) {
				setUID[e] = strconv.Itoa(uid)
			}
		}
		jobs = append(jobs, job{b, username, ctx, uid})
	}

	// the accounts file goes first, the mailserver sets the owner of mailboxes from it when it reloads
	if len(setUID) > 0 {
		quotasLogf("Setting the UID of %d accounts in %s", len(setUID), quotasAccounts)
		suEdit(quotasAccounts, func(l string) (string, bool) {
			email, _, _ := strings.Cut(l, "|")
			if uid := setUID[strings.ToLower(email)]; uid != "" {
				return suUIDLine(l, uid), true
			}
			return l, true
		})
		now, _ := quotasReadAccounts()
		for e, uid := range setUID {
			if now[e] != uid {
				fail("the UID of %s was not saved", e)
				delete(setUID, e)
			}
		}
		// after the reload, so nothing the mailserver does with the old UID is left behind
		if len(setUID) > 0 && !quotasSettle(setUID) {
			fail("the mail server did not take the new UIDs, restart it with: opencli email-server restart")
		}
	}

	for _, j := range jobs {
		for _, d := range j.dirs {
			r, err := quotasOpen(store, j.ctx, d)
			if err != nil {
				fail("%v", err)
				continue
			}
			paths := []string{"."}
			if !j.whole {
				paths = nil
				for _, e := range j.emails {
					if _, ok := accounts[e]; ok {
						user, _, _ := strings.Cut(e, "@")
						paths = append(paths, user)
					}
				}
			}
			changed := 0
			var errs []error
			for _, p := range paths {
				errs = append(errs, quotasWalk(r, p, j.uid, func(p string, _ *syscall.Stat_t) error {
					err := r.Lchown(p, j.uid, j.uid)
					if err == nil {
						changed++
					}
					return err
				})...)
			}
			r.Close()
			quotasLogf("%s: owner of %d files changed to %d:%d", d, changed, j.uid, j.uid)
			if len(errs) > 0 {
				fail("%d files in %s were not changed, first: %v", len(errs), d, errs[0])
			}
		}
	}
	quotasLogf("Finished processing a total of %d domains.", len(jobs))
	if failures > 0 {
		quotasLogf("%d errors, not everything was fixed.", failures)
		return 1
	}
	return 0
}

// quotasWaitDovecot waits until dovecot delivers as the new users, one reload takes all of them so the first that fails is enough
func quotasWaitDovecot(uids map[string]string) bool {
	if !podman.CanExec(container) {
		// it reads the file when it starts
		return true
	}
	for email, uid := range uids {
		if !suWaitOwner(email, uid) {
			return false
		}
	}
	return true
}
