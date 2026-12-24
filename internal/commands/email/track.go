// ##############################################################################
// Script Name: internal/commands/email/track.go
// Description: Sent and received emails of every account, read from the mail server log into one database per user.
// Usage: opencli email-track sync [--quiet] | list --user=<user>[,<user>...]|--all [--search=<text>] [--direction=in|out] [--status=<status>] [--from=<unix time>] [--to=<unix time>] [--limit=<n>] [--offset=<n>] [--json] | status [--json] | clear --user=<user>|--all | rebuild
// Author: Stefan Pejcic
// Created: 18.12.2026
// Last Modified: 18.12.2026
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
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/ojson"
	"opencli/internal/sh"
)

const (
	trModule      = "email_track"
	trDaysKey     = "email_track_days"
	trDefaultDays = 10
	trMaxDays     = 365
	trDBName      = "email_track.db"
	// a spam run shouldn't fill the disk, the newest ones stay
	trMaxRejected = 20000
	trMaxRows     = 200000
	// the first run reads at most this much of the log
	trMaxBackfill = 512 << 20
	trBatch       = 20000
	trMaxOffset   = 50000
)

// vars so tests can point them somewhere else
var (
	trLog      = mailDir + "/docker-data/dms/mail-logs/mail.log"
	trState    = "/var/lib/openpanel/email-track.json"
	trUsersDir = conf.UsersDir
)

const trUsage = `Usage: opencli email-track <command>

Commands:
  sync [--quiet]                       Read new lines of the mail server log into the databases, runs from cron every minute.
  list --user=<user>[,<user>] | --all  Show sent and received emails of one, several or all users.
      --search=<text>                  Only emails with this text in an address, message ID or server answer.
      --direction=in|out               Only received or only sent emails.
      --status=<status>                delivered, queued, failed, rejected or blocked.
      --from=<time> --to=<time>        Only emails between these unix times.
      --limit=<n> --offset=<n>         50 emails from the newest by default, 500 at most.
      --json                           Print JSON.
  status [--json]                      Show how many emails and how much disk every user has.
  clear --user=<user> | --all          Delete the history of one or all users.
  rebuild                              Delete everything and read it again from the logs the mail server still has.
`

func init() {
	cli.Register(&cli.Command{
		Name:  "email-track",
		Desc:  "Sent and received emails of every account, read from the mail server log into one database per user.",
		Usage: "opencli email-track sync [--quiet] | list --user=<user>[,<user>...]|--all [--search=<text>] [--direction=in|out] [--status=<status>] [--from=<unix time>] [--to=<unix time>] [--limit=<n>] [--offset=<n>] [--json] | status [--json] | clear --user=<user>|--all | rebuild",
		Run:   emailTrack,
	})
}

type trStateFile struct {
	Offset int64
	First  string // start of the log, tells a rotated file from a grown one
	Days   int
	Pruned int64
	Parser *trParser
}

type trOwner struct {
	id, name string
	since    int64
}

func emailTrack(args []string) int {
	action := ""
	if len(args) > 0 {
		action, args = args[0], args[1:]
	}
	opt := map[string]string{}
	for _, a := range args {
		k, v, _ := strings.Cut(a, "=")
		switch k {
		case "--user", "--search", "--direction", "--status", "--from", "--to", "--limit", "--offset", "--json", "--quiet", "--all":
			opt[k] = v
		default:
			fmt.Println("Unknown option: " + a)
			fmt.Print(trUsage)
			return 1
		}
	}
	has := func(k string) bool { _, ok := opt[k]; return ok }

	switch action {
	case "sync":
		if !conf.ModuleEnabled(trModule) {
			trExpire()
			if !has("--quiet") {
				fmt.Println("The " + trModule + " module is not enabled, nothing is collected.")
			}
			return 0
		}
		n, err := trSync()
		if err != nil {
			cli.Errf("ERROR: %s", err)
			return 1
		}
		if !has("--quiet") {
			fmt.Printf("Saved or updated %d emails.\n", n)
		}
		return 0
	case "list":
		return trList(opt, has("--json"))
	case "status":
		return trStatus(has("--json"))
	case "clear":
		if (opt["--user"] == "") == !has("--all") {
			fmt.Print(trUsage)
			return 1
		}
		return trClear(opt["--user"])
	case "rebuild":
		if !conf.ModuleEnabled(trModule) {
			fmt.Println("The " + trModule + " module is not enabled, nothing is collected.")
			return 1
		}
		if code := trClear(""); code != 0 {
			return code
		}
		os.Remove(trState)
		n, err := trSync()
		if err != nil {
			cli.Errf("ERROR: %s", err)
			return 1
		}
		fmt.Printf("Saved %d emails from the mail server logs.\n", n)
		return 0
	}
	fmt.Print(trUsage)
	return 1
}

// trDays is how long the history is kept, email_track_days in openpanel.config
func trDays() int {
	n, err := strconv.Atoi(strings.TrimSpace(conf.Get(conf.Panel, trDaysKey)))
	if err != nil || n < 1 {
		return trDefaultDays
	}
	return min(n, trMaxDays)
}

// trUserDB is the user's database, the name goes into a path so nothing but letters and numbers
func trUserDB(user string) (string, bool) {
	for _, r := range user {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return "", false
		}
	}
	return filepath.Join(trUsersDir, user, trDBName), user != ""
}

func trLock() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(trState), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(trState+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// trOwners maps every domain to its account, a var so tests don't need the database
var trOwners = func() (map[string]trOwner, error) {
	out, err := db.Query("SELECT d.domain_url, u.id, u.username, UNIX_TIMESTAMP(u.registered_date) FROM domains d JOIN users u ON u.id = d.user_id")
	if err != nil {
		return nil, errors.New("could not read domains from the database")
	}
	owners := map[string]trOwner{}
	for _, r := range db.Split(out) {
		if len(r) < 4 {
			continue
		}
		name := r[2]
		// SUSPENDED_<14 digits>_<name>
		if strings.HasPrefix(name, "SUSPENDED_") && len(name) > 25 {
			name = name[25:]
		}
		since, _ := strconv.ParseInt(strings.Split(r[3], ".")[0], 10, 64)
		owners[strings.ToLower(r[0])] = trOwner{r[1], name, since}
	}
	return owners, nil
}

func trSync() (int, error) {
	unlock, err := trLock()
	if err != nil {
		return 0, err
	}
	defer unlock()

	st := &trStateFile{}
	if b, err := os.ReadFile(trState); err == nil {
		if json.Unmarshal(b, st) != nil {
			st = &trStateFile{}
		}
	}
	if st.Parser == nil {
		st.Parser = newTrParser()
	}

	days, now := trDays(), time.Now()
	saved := 0
	// asked only when there is something to save, most minutes on a quiet server there isn't
	var owners map[string]trOwner
	cutoff := now.Unix() - int64(days)*86400
	flush := func() error {
		if owners == nil && st.Parser.pending() {
			if owners, err = trOwners(); err != nil {
				return err
			}
		}
		saved += trSave(st.Parser, owners, cutoff)
		st.Parser.forget()
		return nil
	}
	if err := trRead(st, flush); err != nil {
		return 0, err
	}
	if err := flush(); err != nil {
		return 0, err
	}

	// once an hour, and right away when the number of days was changed
	if st.Days != days || now.Unix()-st.Pruned > 3600 {
		for _, f := range trDBs() {
			trSQL(f, trPruneSQL(cutoff))
		}
		st.Days, st.Pruned = days, now.Unix()
	}

	b, err := json.Marshal(st)
	if err != nil {
		return saved, err
	}
	tmp := trState + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return saved, err
	}
	return saved, os.Rename(tmp, trState)
}

// trExpire keeps deleting old emails while the module is off, otherwise they would stay forever
func trExpire() {
	if len(trDBs()) == 0 {
		return
	}
	unlock, err := trLock()
	if err != nil {
		return
	}
	defer unlock()
	cutoff := time.Now().Unix() - int64(trDays())*86400
	for _, f := range trDBs() {
		if out, _ := trQuery(f, fmt.Sprintf("SELECT 1 FROM mail WHERE time < %d LIMIT 1;", cutoff)); strings.TrimSpace(out) != "" {
			trSQL(f, trPruneSQL(cutoff))
		}
	}
}

func trDBs() []string {
	files, _ := filepath.Glob(filepath.Join(trUsersDir, "*", trDBName))
	sort.Strings(files)
	return files
}

// trRead feeds new lines to the parser, with the end of the rotated file when the log was rotated in between
func trRead(st *trStateFile, flush func() error) error {
	f, err := os.Open(trLog)
	if err != nil {
		return errors.New("mail server log not found: " + trLog)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	head := make([]byte, 64)
	n, _ := io.ReadFull(f, head)
	first := string(head[:n])

	fresh := st.First == "" && st.Offset == 0
	rotated := !fresh && (info.Size() < st.Offset || !strings.HasPrefix(first, st.First))
	if fresh || rotated {
		if old, err := os.Open(trLog + ".1"); err == nil {
			from := st.Offset
			if fresh {
				if oi, err := old.Stat(); err == nil && oi.Size() > trMaxBackfill {
					from = oi.Size() - trMaxBackfill
				}
			}
			_, err = trFeed(old, from, st.Parser, flush)
			old.Close()
			if err != nil {
				return err
			}
		}
		st.Offset = 0
		if fresh && info.Size() > trMaxBackfill {
			st.Offset = info.Size() - trMaxBackfill
		}
	}
	st.First = first
	st.Offset, err = trFeed(f, st.Offset, st.Parser, flush)
	return err
}

// trFeed returns where the last full line ended, postfix may still be writing the next one
func trFeed(f *os.File, from int64, p *trParser, flush func() error) (int64, error) {
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return from, err
	}
	r := bufio.NewReaderSize(f, 1<<20)
	for n := 1; ; n++ {
		l, err := r.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return from, err
		}
		from += int64(len(l))
		p.line(strings.TrimRight(l, "\r\n"))
		if n%trBatch == 0 {
			if err := flush(); err != nil {
				return from, err
			}
		}
	}
}

type trRow struct {
	ID, Dir, Sender, Rcpt, Target, Login, MsgID, Status, Kind, Reason, Relay, Folder string
	T, Updated, Size                                                                 int64
	Tries                                                                            int
	Events                                                                           []trEvent
}

func trDomain(addr string) string {
	return strings.ToLower(addr[strings.LastIndexByte(addr, '@')+1:])
}

// trRows turns a message into what each account involved may see, user name to rows
func trRows(p *trParser, m *trMsg, owners map[string]trOwner) map[string][]trRow {
	out := map[string][]trRow{}
	if m.Owners == nil {
		m.Owners = map[string]string{}
	}
	// a domain that moved to another account meanwhile doesn't take the old mail with it
	own := func(addr string) (trOwner, bool) {
		d := trDomain(addr)
		o, ok := owners[d]
		if was, seen := m.Owners[d]; seen {
			return o, ok && was == o.id
		}
		// mail from before the account existed belonged to someone else
		if !ok || m.T < o.since {
			m.Owners[d] = "-"
			return o, false
		}
		m.Owners[d] = o.id
		return o, true
	}
	from, sent := trOwner{}, false
	if m.Login != "" {
		from, sent = own(m.Login)
	}
	id := m.QID + "." + strconv.FormatInt(m.T, 36)
	for _, r := range m.Rcpts {
		e := p.effective(r)
		// the address the sender wrote, not where an alias sends it
		shown := r.To
		if r.Orig != "" {
			if _, ok := owners[trDomain(r.Orig)]; ok {
				shown = r.Orig
			}
		}
		to, received := own(shown)
		if !received && shown != r.To {
			to, received = own(r.To)
		}

		events := []trEvent{}
		if m.Filter != "" {
			events = append(events, trEvent{T: m.FilterT, Code: "filtered", Text: m.Filter})
		}
		events = append(events, e.Events...)
		kind := ""
		switch {
		case e.Status == "blocked" && e.Text == "discarded by a mailbox filter":
			kind = "discarded"
		case e.Status == "blocked":
			kind = trFilterKind(m.Filter)
		case e.Status != "delivered":
			kind = trKind(e.DSN + " " + e.Text)
		}
		row := trRow{ID: id, Sender: m.From, Rcpt: shown, MsgID: strings.Trim(m.MsgID, "<>"), Status: e.Status, Kind: kind, Reason: e.Text, Relay: e.Relay,
			T: m.T, Updated: max(e.T, m.T), Size: m.Size, Tries: e.Tries}
		add := func(user string, row trRow, start string) {
			row.Events = append([]trEvent{{T: m.T, Code: "accepted", Text: start}}, events...)
			out[user] = append(out[user], row)
		}

		if received {
			in := row
			in.Dir, in.Folder = "in", e.Folder
			if shown != r.To {
				in.Target = r.To
			}
			start := m.Client
			if sent && from.id == to.id {
				in.Dir, in.Login, start = "both", m.Login, m.Login
			}
			add(to.name, in, start)
		}
		if sent && !(received && from.id == to.id) {
			o := row
			o.Dir, o.Login = "out", m.Login
			if _, local := owners[trDomain(shown)]; local {
				// another account on this server, its forwards and filters are none of the sender's business
				o.Relay, o.Reason = "", ""
				if kind == "discarded" {
					o.Status, o.Kind = "delivered", ""
				}
				clean := []trEvent{}
				for _, ev := range events {
					if ev.Code == "blocked" && kind == "discarded" {
						ev.Code = "delivered"
					}
					if ev.Code != "filtered" {
						ev.Text, ev.Relay = "", ""
					}
					clean = append(clean, ev)
				}
				keep := events
				events = clean
				add(from.name, o, m.Login)
				events = keep
				continue
			}
			add(from.name, o, m.Login)
		}
	}
	return out
}

// trRejectRow finds whose refused mail it was: the mailbox that logged in, a website of the sender, or the recipient
func trRejectRow(r trReject, owners map[string]trOwner) (string, trRow, bool) {
	kind := trKind(r.Text)
	row := trRow{ID: r.ID, Sender: r.From, Rcpt: r.To, Login: r.Login, Status: "rejected", Kind: kind, Reason: r.Text, T: r.T, Updated: r.T}
	addr := r.To
	switch {
	case r.Login != "":
		row.Dir, addr = "out", r.Login
	case r.Internal && kind == "relay" && owners[trDomain(r.To)].id == "":
		// a website that sends through the mail server without logging in
		row.Dir, row.Kind, addr = "out", "nologin", r.From
	default:
		row.Dir = "in"
		if kind == "relay" {
			row.Kind = "nomail"
		}
	}
	o, ok := owners[trDomain(addr)]
	if !ok || r.T < o.since {
		return "", row, false
	}
	start := r.Login
	if start == "" {
		start = r.Client
	}
	row.Events = []trEvent{{T: r.T, Code: "connected", Text: start}, {T: r.T, Code: "rejected", Text: r.Text}}
	return o.name, row, true
}

// pending is true when trSave has something to look at
func (p *trParser) pending() bool {
	if len(p.rejects) > 0 {
		return true
	}
	for _, m := range p.Msgs {
		if m.dirty {
			return true
		}
	}
	return false
}

func trSave(p *trParser, owners map[string]trOwner, cutoff int64) int {
	rows := map[string][]trRow{}
	for _, m := range p.Msgs {
		if !m.dirty {
			continue
		}
		m.dirty = false
		if m.Inner || m.T < cutoff {
			continue
		}
		for u, r := range trRows(p, m, owners) {
			rows[u] = append(rows[u], r...)
		}
	}
	for _, r := range p.rejects {
		if u, row, ok := trRejectRow(r, owners); ok && r.T >= cutoff {
			rows[u] = append(rows[u], row)
		}
	}
	p.rejects = nil
	n := 0
	for u, list := range rows {
		file, ok := trUserDB(u)
		if !ok || !conf.IsDir(filepath.Dir(file)) {
			continue
		}
		if err := trSQL(file, trInsertSQL(list)); err != nil {
			cli.Errf("%s: %s", u, err)
			continue
		}
		n += len(list)
	}
	return n
}

const trSchema = `PRAGMA auto_vacuum = FULL;
CREATE TABLE IF NOT EXISTS mail (id TEXT, rcpt TEXT, target TEXT, time INTEGER, updated INTEGER, dir TEXT, sender TEXT, login TEXT, msgid TEXT, size INTEGER,
 status TEXT, kind TEXT, reason TEXT, relay TEXT, folder TEXT, tries INTEGER, events TEXT, PRIMARY KEY (id, rcpt, target));
CREATE INDEX IF NOT EXISTS mail_time ON mail (time);
CREATE INDEX IF NOT EXISTS mail_status ON mail (status, dir, time);
`

// trQ quotes a value, addresses and server answers come from anyone on the internet
func trQ(s string) string {
	s = strings.ToValidUTF8(s, "?")
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, s)
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func trCut(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "") + "..."
	}
	return s
}

func trInsertSQL(rows []trRow) string {
	var b strings.Builder
	b.WriteString(trSchema + "BEGIN IMMEDIATE;\n")
	for _, r := range rows {
		for i := range r.Events {
			r.Events[i].Text = trCut(r.Events[i].Text, 500)
		}
		ev, _ := json.Marshal(r.Events)
		fmt.Fprintf(&b, "INSERT OR REPLACE INTO mail VALUES (%s,%s,%s,%d,%d,%s,%s,%s,%s,%d,%s,%s,%s,%s,%s,%d,%s);\n",
			trQ(r.ID), trQ(trCut(r.Rcpt, 320)), trQ(trCut(r.Target, 320)), r.T, r.Updated, trQ(r.Dir), trQ(trCut(r.Sender, 320)), trQ(trCut(r.Login, 320)), trQ(trCut(r.MsgID, 300)), r.Size,
			trQ(r.Status), trQ(r.Kind), trQ(trCut(r.Reason, 500)), trQ(trCut(r.Relay, 200)), trQ(trCut(r.Folder, 200)), r.Tries, trQ(string(ev)))
	}
	fmt.Fprintf(&b, "DELETE FROM mail WHERE status='rejected' AND dir='in' AND time < (SELECT time FROM mail WHERE status='rejected' AND dir='in' ORDER BY time DESC LIMIT 1 OFFSET %d);\n", trMaxRejected)
	fmt.Fprintf(&b, "DELETE FROM mail WHERE time < (SELECT time FROM mail ORDER BY time DESC LIMIT 1 OFFSET %d);\nCOMMIT;\n", trMaxRows)
	return b.String()
}

func trPruneSQL(cutoff int64) string {
	return trSchema + fmt.Sprintf("DELETE FROM mail WHERE time < %d;\n", cutoff)
}

// trSQL runs statements on one database, they go over stdin so they can be any length
func trSQL(file, sql string) error {
	out, err := sh.C("sqlite3", "-batch", "-bail", "-cmd", ".timeout 10000", file).Stdin(sql).Combined()
	if err != nil {
		return fmt.Errorf("sqlite3: %s %w", trCut(out, 300), err)
	}
	return os.Chmod(file, 0o600)
}

func trQuery(file, sql string) (string, error) {
	return sh.C("sqlite3", "-batch", "-readonly", "-cmd", ".timeout 10000", file).NoErr().Stdin(sql).Out()
}

func trInt(s string, def, lo, hi int64) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return def
	}
	return max(lo, min(n, hi))
}

// trWhere builds the filters, without the status one for the numbers next to each status
func trWhere(opt map[string]string, status bool) string {
	w := []string{"1"}
	if s := opt["--search"]; s != "" {
		like := trQ("%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(s) + "%")
		var or []string
		for _, c := range []string{"sender", "rcpt", "target", "login", "msgid", "reason"} {
			or = append(or, c+" LIKE "+like+" ESCAPE '\\'")
		}
		w = append(w, "("+strings.Join(or, " OR ")+")")
	}
	if d := opt["--direction"]; d != "" {
		w = append(w, "dir IN ("+trQ(d)+",'both')")
	}
	if n := trInt(opt["--from"], 0, 0, 1<<40); n > 0 {
		w = append(w, fmt.Sprintf("time >= %d", n))
	}
	if n := trInt(opt["--to"], 0, 0, 1<<40); n > 0 {
		w = append(w, fmt.Sprintf("time <= %d", n))
	}
	if s := opt["--status"]; s != "" && status {
		w = append(w, "status = "+trQ(s))
	}
	return strings.Join(w, " AND ")
}

type trResult struct {
	Days   int               `json:"days"`
	Total  int               `json:"total"`
	Counts map[string]int    `json:"counts"`
	Rows   []json.RawMessage `json:"rows"`
}

// trFind merges the history of several users, newest first
func trFind(users []string, opt map[string]string) (trResult, error) {
	res := trResult{Days: trDays(), Counts: map[string]int{}, Rows: []json.RawMessage{}}
	files := map[string]string{}
	for _, u := range users {
		file, ok := trUserDB(u)
		if !ok || !conf.IsDir(filepath.Dir(file)) {
			// a list can have a user that was deleted a moment ago
			if len(users) > 1 {
				continue
			}
			return res, errors.New("User '" + u + "' not found.")
		}
		if conf.IsFile(file) {
			files[u] = file
		}
	}
	if len(files) == 0 {
		return res, nil
	}
	limit, offset := trInt(opt["--limit"], 50, 1, 500), trInt(opt["--offset"], 0, 0, trMaxOffset)

	// times first and the full rows only for the page, one sqlite3 goes through all databases
	var q strings.Builder
	for u, f := range files {
		trOpen(&q, f)
		fmt.Fprintf(&q, "SELECT 'c', status, count(*) FROM mail WHERE %s GROUP BY status;\n", trWhere(opt, false))
		fmt.Fprintf(&q, "SELECT 'r', time, rowid, '%s' FROM mail WHERE %s ORDER BY time DESC, id DESC LIMIT %d;\n", u, trWhere(opt, true), offset+limit)
	}
	out, err := trQuery(":memory:", q.String())
	if err != nil {
		return res, errors.New("Could not read the email history.")
	}
	type hit struct {
		time  int64
		rowid string
		user  string
	}
	var hits []hit
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(l, "|")
		switch {
		case len(f) == 3 && f[0] == "c":
			n, _ := strconv.Atoi(f[2])
			res.Counts[f[1]] += n
			if opt["--status"] == "" || opt["--status"] == f[1] {
				res.Total += n
			}
		case len(f) == 4 && f[0] == "r":
			t, _ := strconv.ParseInt(f[1], 10, 64)
			hits = append(hits, hit{t, f[2], f[3]})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].time != hits[j].time {
			return hits[i].time > hits[j].time
		}
		return hits[i].user < hits[j].user
	})
	hits = hits[min(int(offset), len(hits)):min(int(offset+limit), len(hits))]
	if len(hits) == 0 {
		return res, nil
	}

	ids := map[string][]string{}
	for _, h := range hits {
		ids[h.user] = append(ids[h.user], h.rowid)
	}
	q.Reset()
	for u, list := range ids {
		trOpen(&q, files[u])
		fmt.Fprintf(&q, "SELECT '%s '||rowid||' '||json_object('user','%s','id',id,'time',time,'updated',updated,'direction',dir,'from',sender,'to',rcpt,'forwarded_to',target,'login',login,'message_id',msgid,'size',size,"+
			"'status',status,'kind',kind,'reason',reason,'relay',relay,'folder',folder,'tries',tries,'events',json(events)) FROM mail WHERE rowid IN (%s);\n", u, u, strings.Join(list, ","))
	}
	if out, err = trQuery(":memory:", q.String()); err != nil {
		return res, errors.New("Could not read the email history.")
	}
	rows := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if f := strings.SplitN(l, " ", 3); len(f) == 3 && json.Valid([]byte(f[2])) {
			rows[f[0]+" "+f[1]] = f[2]
		}
	}
	for _, h := range hits {
		// gone when a sync rewrote the row between the two reads
		if r, ok := rows[h.user+" "+h.rowid]; ok {
			res.Rows = append(res.Rows, json.RawMessage(r))
		}
	}
	return res, nil
}

// trOpen switches sqlite3 to a user's database, the path only has letters, numbers, dashes and underscores
func trOpen(q *strings.Builder, file string) {
	fmt.Fprintf(q, ".open --readonly %s\n.timeout 10000\n", file)
}

func trList(opt map[string]string, asJSON bool) int {
	users := strings.FieldsFunc(opt["--user"], func(r rune) bool { return r == ',' })
	if _, all := opt["--all"]; all == (len(users) > 0) {
		fmt.Print(trUsage)
		return 1
	} else if all {
		for _, f := range trDBs() {
			users = append(users, filepath.Base(filepath.Dir(f)))
		}
	}
	if d := opt["--direction"]; d != "" && d != "in" && d != "out" {
		fmt.Println("ERROR: --direction is in or out.")
		return 1
	}
	res, err := trFind(users, opt)
	if err != nil {
		cli.Errf("ERROR: %s", err)
		return 1
	}
	if asJSON {
		fmt.Println(ojson.Compact(res))
		return 0
	}
	if len(res.Rows) == 0 {
		fmt.Printf("No emails found in the last %d days.\n", res.Days)
		return 0
	}
	fmt.Printf("%-19s  %-9s  %-9s  %s\n", "TIME", "DIRECTION", "STATUS", "FROM -> TO")
	for _, raw := range res.Rows {
		var r struct {
			Time                                      int64
			User, Direction, Status, From, To, Reason string
		}
		json.Unmarshal(raw, &r)
		if r.From == "" {
			r.From = "<>"
		}
		who := ""
		if len(users) > 1 {
			who = " (" + r.User + ")"
		}
		fmt.Printf("%-19s  %-9s  %-9s  %s -> %s\n", time.Unix(r.Time, 0).Format("2006-01-02 15:04:05"), r.Direction, r.Status, r.From, r.To+who)
		if r.Status != "delivered" && r.Reason != "" {
			fmt.Printf("%21s%s\n", "", r.Reason)
		}
	}
	fmt.Printf("%d of %d emails from the last %d days.\n", len(res.Rows), res.Total, res.Days)
	return 0
}

func trStatus(asJSON bool) int {
	type user struct {
		User   string `json:"user"`
		Emails int    `json:"emails"`
		Bytes  int64  `json:"bytes"`
		Oldest int64  `json:"oldest"`
	}
	res := struct {
		Enabled bool   `json:"enabled"`
		Days    int    `json:"days"`
		Synced  int64  `json:"synced"`
		Users   []user `json:"users"`
	}{Enabled: conf.ModuleEnabled(trModule), Days: trDays(), Users: []user{}}
	if st, err := os.Stat(trState); err == nil {
		res.Synced = st.ModTime().Unix()
	}
	for _, f := range trDBs() {
		u := user{User: filepath.Base(filepath.Dir(f))}
		if st, err := os.Stat(f); err == nil {
			u.Bytes = st.Size()
		}
		if out, err := trQuery(f, "SELECT count(*), coalesce(min(time),0) FROM mail;"); err == nil {
			n, t, _ := strings.Cut(out, "|")
			u.Emails, _ = strconv.Atoi(n)
			u.Oldest, _ = strconv.ParseInt(t, 10, 64)
		}
		res.Users = append(res.Users, u)
	}
	if asJSON {
		fmt.Println(ojson.Compact(res))
		return 0
	}
	on, synced := "enabled", "never"
	if !res.Enabled {
		on = "disabled"
	}
	if res.Synced > 0 {
		synced = time.Unix(res.Synced, 0).Format("2006-01-02 15:04:05")
	}
	fmt.Printf("Module: %s\nHistory: %d days\nLast sync: %s\n", on, res.Days, synced)
	if len(res.Users) == 0 {
		return 0
	}
	fmt.Printf("\n%-20s  %8s  %10s  %s\n", "USER", "EMAILS", "SIZE", "OLDEST")
	for _, u := range res.Users {
		oldest := "-"
		if u.Oldest > 0 {
			oldest = time.Unix(u.Oldest, 0).Format("2006-01-02")
		}
		fmt.Printf("%-20s  %8d  %7.1f MB  %s\n", u.User, u.Emails, float64(u.Bytes)/(1<<20), oldest)
	}
	return 0
}

// trClear deletes the history of one user, or everyone's when user is empty
func trClear(user string) int {
	files := trDBs()
	if user != "" {
		f, ok := trUserDB(user)
		if !ok {
			fmt.Println("ERROR: Invalid username.")
			return 1
		}
		files = []string{f}
	}
	// a sync that is running now would write the rows back
	unlock, err := trLock()
	if err != nil {
		cli.Errf("ERROR: %s", err)
		return 1
	}
	defer unlock()
	n := 0
	for _, f := range files {
		if os.Remove(f) == nil {
			n++
		}
		os.Remove(f + "-journal")
	}
	if user != "" {
		fmt.Printf("Email history of user %s deleted.\n", user)
	} else {
		fmt.Printf("Email history of %d users deleted.\n", n)
	}
	return 0
}
