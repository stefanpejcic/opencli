// ##############################################################################
// Script Name: internal/commands/useracct/transfer_sync.go
// Description: Last copies of a transfer: databases without half written files and email that arrived meanwhile.
// Usage: imported by user-transfer
// Author: Stefan Pejcic
// Created: 25.12.2026
// Last Modified: 25.12.2026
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

package useracct

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/podman"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
	"opencli/internal/text"
)

const (
	dbPauseMax = 60 * time.Second
)

var (
	mailStateDir = "/var/lib/openpanel-transfer" // a var for tests

	dbImageRe     = rx.New(`(^|[/_-])(mysql|mariadb|percona|postgres|postgresql)([:@_-]|$)`)
	dbVolumes     = []string{"_mysql_data", "_pg_data"}
	containerRe   = rx.New(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	mailMessageRe = regexp.MustCompile(`(^|/)(new|cur)/[^/]+$`)
)

// syncDatabases makes the database folders there the same as here, files gone here have to go there too or the server won't start with them
func (t *transferJob) syncDatabases(limit time.Duration) bool {
	ok := true
	for _, v := range dbVolumes {
		dir := "/home/" + t.context + "/docker-data/volumes/" + t.context + v
		if !conf.IsDir(dir) {
			continue
		}
		// two writes in one second look the same without -1, it compares nanoseconds
		c := t.bulk("--delete", "--modify-window=-1", dir+"/", t.remote(dir+"/"))
		if limit > 0 {
			c.Timeout(limit)
		}
		if err := c.Quiet().Run(); err != nil && sh.Code(err) != 24 {
			ok = false
		}
	}
	return ok
}

// copyDatabases is for an account that keeps running, its databases stand still for the last few seconds of their copy
func (t *transferJob) copyDatabases() {
	var names []string
	for _, l := range text.Lines(podman.User(t.context, "ps", "--format", "{{.Names}} {{.Image}}").NoErr().Timeout(20 * time.Second).Str()) {
		if f := strings.Fields(l); len(f) == 2 && containerRe.MatchString(f[0]) && dbImageRe.MatchString(f[1]) {
			names = append(names, f[0])
		}
	}
	if len(names) == 0 {
		t.syncDatabases(0)
		return
	}
	t.syncDatabases(0) // the slow part, so the pause below is short
	sock, err := podman.Socket(t.context)
	if err != nil {
		t.log("[!] Warning: the databases were copied while running, start the transfer with --live-transfer for a safe copy.")
		return
	}
	// systemd wakes them up even if this process gets killed in between
	args := append([]string{"--quiet", "--collect", fmt.Sprintf("--on-active=%d", int(dbPauseMax/time.Second)+30), "--setenv=CONTAINER_HOST=" + sock, "podman", "--remote", "unpause"}, names...)
	if sh.Quiet("systemd-run", args...) != nil {
		t.log("[!] Warning: the databases were copied while running, start the transfer with --live-transfer for a safe copy.")
		return
	}
	t.speed.urgent()
	start := time.Now()
	ok := false
	func() {
		defer func() {
			podman.User(t.context, append([]string{"unpause"}, names...)...).Quiet().Timeout(20 * time.Second).Run()
			t.speed.relax()
		}()
		if podman.User(t.context, append([]string{"pause"}, names...)...).Quiet().Timeout(20*time.Second).Run() == nil {
			ok = t.syncDatabases(dbPauseMax/time.Duration(len(dbVolumes)) - 5*time.Second)
		}
	}()
	if !ok {
		t.log("[!] Warning: the last copy of the databases didn't finish, check them on the destination or use --live-transfer.")
		return
	}
	t.log(fmt.Sprintf("Databases copied, they were paused for %.1f seconds.", time.Since(start).Seconds()))
}

// mailRoots says where this server and the destination keep the account's email
func (t *transferJob) mailRoots() (src, dst string) {
	store, _ := conf.Raw(conf.AdminINI, "email_storage_location")
	store = strings.TrimSuffix(text.Xargs(store), "/")
	if !strings.HasPrefix(store, "/") {
		home := "/home/" + t.context + "/mail"
		return home, home
	}
	there := t.ssh("grep -E '^email_storage_location=' /etc/openpanel/openadmin/config/admin.ini 2>/dev/null | cut -d'=' -f2- | xargs").Stdin("").NoErr().Str()
	if !strings.HasPrefix(there, "/") {
		return store, store
	}
	return store, strings.TrimSuffix(there, "/")
}

func (t *transferJob) domainList() []string {
	var out []string
	for _, d := range strings.Split(t.q("SELECT d.domain_url FROM domains d JOIN users u ON d.user_id = u.id WHERE u.username = '"+t.username+"' OR u.username LIKE 'SUSPENDED\\_%\\_"+strings.ReplaceAll(t.username, "_", `\_`)+"';"), "\n") {
		if d != "" {
			out = append(out, d)
		}
	}
	return out
}

// mailBase is a message's name without its flags, reading it changes those and moves it from new to cur
func mailBase(path string) string {
	name := path[strings.LastIndexByte(path, '/')+1:]
	base, _, _ := strings.Cut(name, ":2,")
	return base
}

// listMail returns every message under these domains, and whether they're all in maildir format
func (t *transferJob) listMail(root string, domains []string) (files []string, maildir bool) {
	maildir = true
	for _, d := range domains {
		if !conf.IsDir(root + "/" + d) {
			continue
		}
		var b bytes.Buffer
		sh.LowPrio("find", root+"/"+d, "-type", "f", "-printf", d+`/%P\0`).Stdout(&b).NoErr().Run()
		for _, f := range strings.Split(b.String(), "\x00") {
			switch {
			case mailMessageRe.MatchString(f):
				files = append(files, f)
			case strings.Contains(f, "/dbox-Mails/"), strings.Contains(f, "/mdbox/"):
				maildir = false
			}
		}
	}
	return files, maildir
}

func (t *transferJob) mailState() string {
	return mailStateDir + "/" + t.username + "_" + strings.ReplaceAll(t.host, ":", "_") + ".mail"
}

// saveMailState remembers what was copied, so a message deleted on the destination isn't brought back later
func (t *transferJob) saveMailState(files []string) {
	os.MkdirAll(mailStateDir, 0o700)
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = mailBase(f)
	}
	conf.WriteTmp(t.mailState(), []byte(strings.Join(names, "\n")+"\n"), 0o600)
}

// copyMaildirs copies the shared mail folder's domains, mail in the home goes with the home
func (t *transferJob) copyMaildirs(domains []string) {
	src, dst := t.mailRoots()
	if strings.HasPrefix(src, "/home/"+t.context+"/") {
		return
	}
	for _, d := range domains {
		if !conf.IsDir(src + "/" + d) {
			continue
		}
		t.log("Syncing maildir " + src + "/" + d + " → " + dst + "/" + d + " ...")
		t.ssh("mkdir -p " + dst + "/" + d).Stdin("").Run()
		if !t.finalSync {
			t.prewarm(t.scan(src+"/"+d), src+"/"+d, dst+"/"+d, nil, nil)
		}
		// 24 is mail that was read or deleted meanwhile
		if err := t.bulk(src+"/"+d, t.remote(dst+"/")).Run(); err != nil && sh.Code(err) != 24 {
			t.log(fmt.Sprintf("[✘] ERROR: Copying mail of %s failed (rsync exit %d), aborting.", d, sh.Code(err)))
			cli.Exit(1)
		}
		t.startMail = true
	}
}

// newMail leaves out what was copied before and what the destination already has
func newMail(files []string, copied, there map[string]bool) []string {
	var out []string
	for _, f := range files {
		if b := mailBase(f); !copied[b] && !there[b] {
			out = append(out, f)
		}
	}
	return out
}

// trNewMail gives new messages and folders the owner of their mailbox, rsync doesn't take it from here since ids can differ
const trNewMail = `
cd "$ROOT" || exit 1
while IFS= read -r -d '' dir; do
    box=$(echo "$dir" | cut -d/ -f1-2)
    folder=${dir%/*}
    ref=$box
    if [ ! -d "$box" ]; then ref=${box%%/*}; [ -d "$ref" ] || ref=.; fi
    owner=$(stat -c %u:%g "$ref")
    if [ "$1" = dirs ]; then
        for d in "$box" "$folder" "$folder/new" "$folder/cur" "$folder/tmp"; do
            [ -d "$d" ] || { mkdir -p -m 700 "$d" && chown -h "$owner" "$d"; }
        done
    else
        find "$dir" -maxdepth 1 -type f -user 0 -exec chown -h "$owner" {} +
    fi
done
`

// syncNewMail copies only the messages that arrived here since the transfer, whatever was read, moved or deleted on the destination stays that way
func (t *transferJob) syncNewMail(domains []string, src, dst string) int {
	files, maildir := t.listMail(src, domains)
	if !maildir {
		t.log("Email isn't stored as maildir, all of it is compared.")
		for _, d := range domains {
			if conf.IsDir(src + "/" + d) {
				if err := t.bulk(src+"/"+d, t.remote(dst+"/")).Run(); err != nil && sh.Code(err) != 24 {
					t.log("[✘] ERROR: Copying mail of " + d + " failed.")
					return 1
				}
			}
		}
		return 0
	}
	copied, there := map[string]bool{}, map[string]bool{}
	for _, l := range conf.Lines(t.mailState()) {
		copied[l] = true
	}
	var list strings.Builder
	for _, d := range domains {
		list.WriteString(" " + bashQuote(dst+"/"+d))
	}
	if len(domains) > 0 {
		out, err := t.ssh("find" + list.String() + ` -type f \( -path '*/new/*' -o -path '*/cur/*' \) -printf '%f\0' 2>/dev/null; echo end`).Stdin("").Raw()
		if err != nil || !strings.HasSuffix(out, "end\n") {
			t.log("[✘] ERROR: Could not read the email on the destination.")
			return 1
		}
		for _, f := range strings.Split(out, "\x00") {
			there[mailBase(f)] = true
		}
	}
	missing := newMail(files, copied, there)
	byDir := map[string][]string{}
	var dirs []string
	for _, f := range missing {
		i := strings.LastIndexByte(f, '/')
		if byDir[f[:i]] == nil {
			dirs = append(dirs, f[:i])
		}
		byDir[f[:i]] = append(byDir[f[:i]], f[i+1:])
	}
	slices.Sort(dirs)
	script := func(mode string) bool {
		return t.ssh("ROOT="+bashQuote(dst), "bash", "-c", shellQuote(trNewMail), "_", mode).Stdin(strings.Join(dirs, "\x00") + "\x00").Quiet().OK()
	}
	if len(dirs) > 0 && !script("dirs") {
		t.log("[✘] ERROR: Could not create the mail folders on the destination.")
		return 1
	}
	failed := false
	for _, dir := range dirs {
		if !t.copyMessages(src, dst, dir, byDir[dir]) {
			failed = true
		}
	}
	if len(dirs) > 0 && !script("owner") {
		failed = true
	}
	if failed {
		t.log("[✘] ERROR: Some new email was not copied, run it again.")
		return 1
	}
	for _, f := range files {
		copied[mailBase(f)] = true
	}
	t.saveMailState(slices.Sorted(maps.Keys(copied)))
	t.log(fmt.Sprintf("SUCCESS: %d new message(s) copied.", len(missing)))
	return 0
}

func (t *transferJob) copyMessages(src, dst, dir string, names []string) bool {
	root, err := tenantfs.OpenDir(src, src+"/"+dir)
	if err != nil {
		return false
	}
	defer root.Close()
	f, err := root.Open(".")
	if err != nil {
		return false
	}
	defer f.Close()
	err = t.bulk("-s", "--no-owner", "--no-group", "--ignore-existing", "--from0", "--files-from=-", "./", t.remote(dst+"/"+dir+"/")).
		Dir(fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), f.Fd())).Stdin(strings.Join(names, "\x00") + "\x00").Quiet().Run()
	// 23 and 24 are messages that were read or deleted since they were listed, the next run finds them under the new name
	return err == nil || sh.Code(err) == 24 || sh.Code(err) == 23 && t.stillThere(src+"/"+dir, names) == 0
}

func (t *transferJob) stillThere(dir string, names []string) int {
	n := 0
	for _, f := range names {
		if conf.Exists(dir + "/" + f) {
			n++
		}
	}
	return n
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
