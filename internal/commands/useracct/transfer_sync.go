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
	"errors"
	"fmt"
	"io"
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
func (t *transferJob) syncDatabases() bool {
	ok := true
	for _, v := range dbVolumes {
		dir := "/home/" + t.context + "/docker-data/volumes/" + t.context + v
		if !conf.IsDir(dir) {
			continue
		}
		// two writes in one second look the same without -1, it compares nanoseconds
		if err := t.bulk("--delete", "--modify-window=-1", dir+"/", t.remote(dir+"/")).Quiet().Run(); err != nil && sh.Code(err) != 24 {
			ok = false
		}
	}
	return ok
}

func (t *transferJob) runningDatabases() (names, volumes []string) {
	for _, l := range text.Lines(podman.User(t.context, "ps", "--format", "{{.Names}} {{.Image}}").NoErr().Timeout(20 * time.Second).Str()) {
		if f := strings.Fields(l); len(f) == 2 && containerRe.MatchString(f[0]) && dbImageRe.MatchString(f[1]) {
			names = append(names, f[0])
			if strings.Contains(f[1], "postgres") {
				volumes = append(volumes, "_pg_data")
			} else {
				volumes = append(volumes, "_mysql_data")
			}
		}
	}
	return names, volumes
}

const (
	// over tcp, the image's first start also runs a temporary server that only listens on the socket
	dbReady = `for i in $(seq 60); do if command -v pg_isready >/dev/null; then pg_isready -q -h 127.0.0.1 && exit 0; elif command -v mariadb-admin >/dev/null; then mariadb-admin ping -h 127.0.0.1 --silent && exit 0; else mysqladmin ping -h 127.0.0.1 --silent && exit 0; fi; sleep 1; done; exit 1`

	// a snapshot of everything with its users, taken without locks so the websites don't notice
	dbDump = `if command -v pg_dumpall >/dev/null; then exec pg_dumpall -U "${POSTGRES_USER:-postgres}"; fi
O="--all-databases --single-transaction --skip-lock-tables --quick --routines --events --triggers --hex-blob --flush-privileges"
if command -v mariadb-dump >/dev/null; then exec mariadb-dump $O; fi
mysqldump --help 2>/dev/null | grep -q set-gtid-purged && O="$O --set-gtid-purged=OFF"
exec mysqldump $O`

	dbImport = `if command -v pg_dumpall >/dev/null; then exec psql -q -U "${POSTGRES_USER:-postgres}" -d postgres >/dev/null; fi
C=$(command -v mariadb || command -v mysql)
"$C" -e "SELECT 1" >/dev/null 2>&1 || export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"
exec "$C" -uroot`
)

var dbDumpEnd = regexp.MustCompile(`-- (Dump completed|PostgreSQL database cluster dump complete)`)

// tail keeps the end of a dump, a cut off one has no last line
type tail struct {
	w io.Writer
	b []byte
	n int64
}

func (t *tail) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	t.n += int64(n)
	t.b = append(t.b, p[:n]...)
	if len(t.b) > 4096 {
		t.b = append([]byte{}, t.b[len(t.b)-1024:]...)
	}
	return n, err
}

// pipeDump streams a dump into the import, both have to finish and the dump has to be whole
func pipeDump(from, to *sh.Cmd) (int64, error) {
	pr, pw := io.Pipe()
	res := make(chan error, 1)
	var msg bytes.Buffer
	go func() {
		err := to.StdinReader(pr).NoOut().Stderr(&msg).Run()
		pr.CloseWithError(io.ErrClosedPipe)
		res <- err
	}()
	end := &tail{w: pw}
	err := from.Stdout(end).NoErr().Run()
	if err == nil && !dbDumpEnd.Match(end.b) {
		err = errors.New("the dump is incomplete")
	}
	if err != nil {
		// an import that sees the end would look fine
		pw.CloseWithError(err)
	} else {
		pw.Close()
	}
	if ierr := <-res; ierr != nil {
		return end.n, fmt.Errorf("import failed: %v %s", ierr, strings.TrimSpace(text.FirstLine(msg.String())))
	}
	return end.n, err
}

func (t *transferJob) podmanThere(args string) string {
	return "remote_uid=$(stat -c '%u' /home/" + t.context + "); CONTAINER_HOST=unix:///hostfs/run/user/${remote_uid}/podman/podman.sock podman --remote " + args
}

func (t *transferJob) execThere(name, script string) string {
	return t.podmanThere("exec -i " + name + " sh -c " + shellQuote(script))
}

// phpReady waits for php-fpm on its socket or on port 9000 (2328 in hex), all versions share /run/php
func phpReady(name string) string {
	sock := "/run/php/" + name + "/www.sock"
	return "for i in $(seq 60); do if [ -S " + sock + " ] && grep -qF " + sock + " /proc/net/unix; then exit 0; fi; " +
		"grep -qi ':2328 .* 0A ' /proc/net/tcp /proc/net/tcp6 2>/dev/null && exit 0; sleep 0.5; done; exit 1"
}

func (t *transferJob) dbReadyThere(name string) bool {
	return t.ssh(t.execThere(name, dbReady)).Stdin("").Quiet().OK()
}

// importDatabases fills fresh databases on the destination from the ones running here, nothing stops or waits on this server
func (t *transferJob) importDatabases() {
	for _, n := range t.dumpDBs {
		t.log("Copying the databases of " + n + " while it keeps running ...")
		if !t.remoteCompose("podman-compose up -d "+n) || !t.dbReadyThere(n) {
			t.log("[✘] ERROR: " + n + " didn't start on the destination.")
			cli.Exit(1)
		}
		size, err := pipeDump(podman.User(t.context, "exec", n, "sh", "-c", dbDump),
			sh.C(t.bulkSSH[0], append(append([]string{}, t.bulkSSH[1:]...), "-C", t.execThere(n, dbImport))...))
		if err != nil {
			t.log("[✘] ERROR: Copying the databases of " + n + " failed: " + err.Error())
			cli.Exit(1)
		}
		t.log("Databases of " + n + " copied, " + checkGB(size) + ".")
	}
}

// dumped is true for a database folder that isn't copied as files, its server is running and the files would be half written
func (t *transferJob) dumped(volume string) bool {
	return !t.live && slices.Contains(t.dumpVolumes, volume)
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
func (t *transferJob) copyMaildirs(domains []string) bool {
	src, dst := t.mailRoots()
	if strings.HasPrefix(src, "/home/"+t.context+"/") {
		return true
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
			t.log(fmt.Sprintf("[✘] ERROR: Copying mail of %s failed (rsync exit %d).", d, sh.Code(err)))
			return false
		}
		t.startMail = true
	}
	return true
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
