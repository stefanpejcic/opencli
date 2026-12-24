package email

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opencli/internal/sh"
)

var trTestOwners = map[string]trOwner{"a.com": {"1", "ana", 0}, "b.com": {"2", "bob", 0}, "new.com": {"3", "newuser", 1 << 40}}

func trTestLines(body string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(body), "\n") {
		out = append(out, "2026-12-18T12:00:0"+strings.TrimSpace(l))
	}
	return out
}

func trParse(p *trParser, body string) map[string][]trRow {
	for _, l := range trTestLines(body) {
		p.line(l)
	}
	out := map[string][]trRow{}
	for _, m := range p.Msgs {
		if m.dirty && !m.Inner {
			m.dirty = false
			for u, r := range trRows(p, m, trTestOwners) {
				out[u] = append(out[u], r...)
			}
		}
	}
	for _, r := range p.rejects {
		if u, row, ok := trRejectRow(r, trTestOwners); ok {
			out[u] = append(out[u], row)
		}
	}
	p.rejects = nil
	p.forget()
	return out
}

const trAccepted = `
0.1+00:00 server postfix/submission/smtpd[1]: AAAAAAAAAA1: client=host.example[1.2.3.4], sasl_method=PLAIN, sasl_username=info@a.com
0.2+00:00 server postfix/sender-cleanup/cleanup[2]: AAAAAAAAAA1: message-id=<m1@a.com>
0.3+00:00 server postfix/qmgr[3]: AAAAAAAAAA1: from=<info@a.com>, size=471, nrcpt=1 (queue active)
`

const trInner = `
1.1+00:00 server postfix/smtpd-amavis/smtpd[4]: BBBBBBBBBB2: client=localhost[127.0.0.1]
1.2+00:00 server postfix/cleanup[5]: BBBBBBBBBB2: message-id=<m1@a.com>
1.3+00:00 server postfix/qmgr[3]: BBBBBBBBBB2: from=<info@a.com>, size=1222, nrcpt=1 (queue active)
1.4+00:00 server amavis[6]: (1-1) Passed CLEAN {RelayedOutbound}, [1.2.3.4]:5 <info@a.com> -> <x@gmail.com>, Queue-ID: AAAAAAAAAA1, Message-ID: <m1@a.com>, mail_id: x, Hits: -, size: 471, queued_as: BBBBBBBBBB2, 200 ms
1.5+00:00 server postfix/smtp-amavis/smtp[7]: AAAAAAAAAA1: to=<x@gmail.com>, relay=127.0.0.1[127.0.0.1]:10024, delay=0.5, delays=0.1/0/0/0.3, dsn=2.0.0, status=sent (250 2.0.0 from MTA(smtp:[127.0.0.1]:10025): 250 2.0.0 Ok: queued as BBBBBBBBBB2)
1.6+00:00 server postfix/qmgr[3]: AAAAAAAAAA1: removed
`

func TestTrackSentThroughFilter(t *testing.T) {
	p := newTrParser()
	if got := trParse(p, trAccepted); len(got) != 0 {
		t.Fatalf("no recipient known yet: %+v", got)
	}
	got := trParse(p, trInner)["ana"]
	if len(got) != 1 || got[0].Status != "queued" || got[0].Dir != "out" || got[0].Login != "info@a.com" || got[0].Size != 471 {
		t.Fatalf("after the filter: %+v", got)
	}
	id := got[0].ID
	got = trParse(p, `2.0+00:00 server postfix/smtp[8]: BBBBBBBBBB2: to=<x@gmail.com>, relay=mx.google.com[9.9.9.9]:25, delay=1, delays=0/0/0/1, dsn=4.7.28, status=deferred (host mx.google.com[9.9.9.9] said: 421 4.7.28 try later)`)["ana"]
	if len(got) != 1 || got[0].Status != "queued" || got[0].Tries != 1 || got[0].ID != id {
		t.Fatalf("deferred: %+v", got)
	}
	got = trParse(p, `3.0+00:00 server postfix/smtp[8]: BBBBBBBBBB2: to=<x@gmail.com>, relay=mx.google.com[9.9.9.9]:25, delay=1, delays=0/0/0/1, dsn=2.0.0, status=sent (250 2.0.0 OK)
3.1+00:00 server postfix/qmgr[3]: BBBBBBBBBB2: removed`)["ana"]
	if len(got) != 1 || got[0].Status != "delivered" || got[0].ID != id || len(got[0].Events) != 4 {
		t.Fatalf("delivered: %+v", got)
	}
	if len(p.Msgs) != 0 || len(p.Parents) != 0 {
		t.Fatalf("left in the state: %+v %+v", p.Msgs, p.Parents)
	}
}

func TestTrackBlockedByFilter(t *testing.T) {
	got := trParse(newTrParser(), trAccepted+`
1.0+00:00 server amavis[6]: (1-1) Blocked BAD-HEADER-0 {BouncedInbound,Quarantined}, [1.2.3.4]:5 <info@a.com> -> <x@gmail.com>, quarantine: s/badh-x, Queue-ID: AAAAAAAAAA1, mail_id: x, Hits: -, size: 617, 151 ms
1.1+00:00 server postfix/smtp-amavis/smtp[7]: AAAAAAAAAA1: to=<x@gmail.com>, relay=127.0.0.1[127.0.0.1]:10024, delay=0.35, delays=0.1/0/0/0.2, dsn=2.5.0, status=sent (250 2.5.0 Ok, id=1-1, BOUNCE)
1.2+00:00 server postfix/qmgr[3]: AAAAAAAAAA1: removed`)["ana"]
	if len(got) != 1 || got[0].Status != "blocked" || got[0].Kind != "header" {
		t.Fatalf("%+v", got)
	}
}

func TestTrackReceived(t *testing.T) {
	got := trParse(newTrParser(), `
0.1+00:00 server postfix/smtpd[1]: CCCCCCCCCC3: client=mail.out.net[8.8.8.8]
0.2+00:00 server postfix/cleanup[2]: CCCCCCCCCC3: message-id=<m3@out.net>
0.3+00:00 server postfix/qmgr[3]: CCCCCCCCCC3: from=<SRS0=hO+T=KF=out.net=joe@server.example>, size=10, nrcpt=2 (queue active)
0.4+00:00 server dovecot: lmtp(info@a.com)<1326><2qjb/0g>: sieve: msgid=<m3@out.net>: stored mail into mailbox 'Junk'
0.5+00:00 server postfix/lmtp[4]: CCCCCCCCCC3: to=<info@a.com>, orig_to=<sales@a.com>, relay=server[/var/run/dovecot/lmtp], delay=0.06, delays=0/0/0/0, dsn=2.0.0, status=sent (250 2.0.0 <info@a.com> x Saved)
0.6+00:00 server postfix/smtp[4]: CCCCCCCCCC3: to=<private@gmail.com>, orig_to=<team@b.com>, relay=none, delay=1, delays=0/0/0/0, dsn=5.1.1, status=bounced (host g said: 550 5.1.1 <private@gmail.com> User unknown)`)
	a, b := got["ana"], got["bob"]
	if len(a) != 1 || a[0].Dir != "in" || a[0].Rcpt != "sales@a.com" || a[0].Target != "info@a.com" || a[0].Folder != "Junk" || a[0].Sender != "joe@out.net" {
		t.Fatalf("ana: %+v", a)
	}
	if len(b) != 1 || b[0].Status != "failed" || b[0].Kind != "nouser" || b[0].Target != "private@gmail.com" {
		t.Fatalf("bob: %+v", b)
	}
}

func TestTrackOtherAccountForwardIsHidden(t *testing.T) {
	got := trParse(newTrParser(), trAccepted+`
1.0+00:00 server postfix/smtp[4]: AAAAAAAAAA1: to=<private@gmail.com>, orig_to=<team@b.com>, relay=g[1.1.1.1]:25, delay=1, delays=0/0/0/0, dsn=5.1.1, status=bounced (host g said: 550 5.1.1 <private@gmail.com> User unknown)`)
	a := got["ana"]
	if len(a) != 1 || a[0].Rcpt != "team@b.com" || a[0].Status != "failed" || a[0].Kind != "nouser" {
		t.Fatalf("%+v", a)
	}
	if strings.Contains(trInsertSQL(a), "private@") {
		t.Fatal("bob's forward address leaked to ana")
	}
	if b := got["bob"]; len(b) != 1 || b[0].Login != "" || strings.Contains(trInsertSQL(b), "private@gmail.com") == false {
		t.Fatalf("bob: %+v", b)
	}
}

func TestTrackSameAccountIsOneRow(t *testing.T) {
	got := trParse(newTrParser(), trAccepted+`
1.0+00:00 server postfix/lmtp[4]: AAAAAAAAAA1: to=<two@a.com>, relay=server[/var/run/dovecot/lmtp], delay=1, delays=0/0/0/0, dsn=2.0.0, status=sent (250 2.0.0 Saved)`)["ana"]
	if len(got) != 1 || got[0].Dir != "both" || got[0].Login != "info@a.com" || got[0].Relay != "local" {
		t.Fatalf("%+v", got)
	}
}

func TestTrackRejects(t *testing.T) {
	got := trParse(newTrParser(), `
0.1+00:00 server postfix/submission/smtpd[1]: NOQUEUE: reject: RCPT from h[1.2.3.4]: 553 5.7.1 <x@b.com>: Sender address rejected: not owned by user info@a.com; from=<x@b.com> to=<y@gmail.com> proto=ESMTP helo=<h> sasl_method=PLAIN sasl_username=info@a.com
0.2+00:00 server postfix/smtpd[1]: NOQUEUE: reject: RCPT from host.containers.internal[10.89.0.1]: 554 5.7.1 <y@gmail.com>: Relay access denied; from=<web@b.com> to=<y@gmail.com> proto=ESMTP helo=<h>
0.3+00:00 server postfix/postscreen[1]: NOQUEUE: reject: RCPT from [5.6.7.8]:4242: 550 5.7.1 Service unavailable; client [5.6.7.8] blocked using zen.spamhaus.org; from=<spam@x.net>, to=<info@a.com>, proto=ESMTP, helo=<x>
0.4+00:00 server postfix/smtpd[1]: NOQUEUE: reject: RCPT from unknown[5.6.7.8]: 554 5.7.1 <y@gmail.com>: Relay access denied; from=<web@b.com> to=<y@gmail.com> proto=ESMTP helo=<h>
0.5+00:00 server postfix/submission/smtpd[1]: NOQUEUE: reject: RCPT from h[1.2.3.4]: 450 4.7.1 <y@gmail.com>: Recipient address rejected: sorry, OpenPanel account reached limit of 2 emails per hour; from=<info@a.com> to=<y@gmail.com> proto=ESMTP helo=<h> sasl_method=PLAIN sasl_username=info@a.com`)
	a, b := got["ana"], got["bob"]
	if len(a) != 3 || a[0].Kind != "spoof" || a[0].Dir != "out" || a[1].Kind != "blocklist" || a[1].Dir != "in" || a[2].Kind != "limit" {
		t.Fatalf("ana: %+v", a)
	}
	// the second relay attempt came from outside, anyone can write bob's address there
	if len(b) != 1 || b[0].Kind != "nologin" || b[0].Dir != "out" {
		t.Fatalf("bob: %+v", b)
	}
}

func TestTrackExpiredAndReusedID(t *testing.T) {
	p := newTrParser()
	got := trParse(p, trAccepted+`
1.0+00:00 server postfix/smtp[4]: AAAAAAAAAA1: to=<x@gone.net>, relay=none, delay=1, delays=0/0/0/0, dsn=4.4.1, status=deferred (connect to gone.net[1.1.1.1]:25: Connection timed out)
2.0+00:00 server postfix/qmgr[3]: AAAAAAAAAA1: from=<info@a.com>, status=expired, returned to sender
2.1+00:00 server postfix/qmgr[3]: AAAAAAAAAA1: removed`)["ana"]
	if len(got) != 1 || got[0].Status != "failed" || got[0].Kind != "noconnect" {
		t.Fatalf("%+v", got)
	}
	trParse(p, trAccepted)
	if m := p.Msgs["AAAAAAAAAA1"]; m == nil || len(m.Rcpts) != 0 {
		t.Fatalf("a reused queue id starts clean: %+v", m)
	}
}

func TestTrackOldMailOfAReusedDomain(t *testing.T) {
	body := strings.ReplaceAll(trAccepted, "a.com", "new.com") + `
1.0+00:00 server postfix/smtp[4]: AAAAAAAAAA1: to=<x@gmail.com>, relay=g[1.1.1.1]:25, delay=1, delays=0/0/0/0, dsn=4.0.0, status=deferred (x)`
	p := newTrParser()
	for i := 0; i < 2; i++ {
		if got := trParse(p, body[strings.LastIndex(body, "\n")*i:]); len(got) != 0 {
			t.Fatalf("the account is newer than the mail: %+v", got)
		}
	}
}

func TestTrackQuoting(t *testing.T) {
	if got := trQ("it's\n.shell rm'); DROP"); got != "'it''s.shell rm''); DROP'" {
		t.Fatal(got)
	}
	if w := trWhere(map[string]string{"--search": "50%_x'", "--status": "a' OR 1"}, true); !strings.Contains(w, `'%50\%\_x''%'`) || !strings.Contains(w, "status = 'a'' OR 1'") {
		t.Fatal(w)
	}
	for _, u := range []string{"", "../x", "a/b", "a.b"} {
		if _, ok := trUserDB(u); ok {
			t.Fatal(u)
		}
	}
}

func TestTrackReadRotation(t *testing.T) {
	dir := t.TempDir()
	old := trLog
	trLog = filepath.Join(dir, "mail.log")
	t.Cleanup(func() { trLog = old })
	line := func(q string) string {
		return "2026-12-18T12:00:00+00:00 server postfix/smtpd[1]: " + q + ": client=h[1.1.1.1]\n"
	}
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st := &trStateFile{Parser: newTrParser()}
	read := func(want int) {
		t.Helper()
		if err := trRead(st, func() error { return nil }); err != nil || len(st.Parser.Msgs) != want {
			t.Fatalf("want %d messages, got %d, err %v", want, len(st.Parser.Msgs), err)
		}
	}
	write("mail.log", "x first\n"+line("AAAAAAAAAA1")+"2026-12-18T12:00:00+00:00 server postfix/smtpd[1]: AAAAAA")
	read(1)
	read(1)
	// grows, gets rotated with copytruncate, and the new file is already longer than the old offset
	write("mail.log.1", "x first\n"+line("AAAAAAAAAA1")+line("AAAAAAAAAA2"))
	write("mail.log", "y other\n"+line("AAAAAAAAAA3")+line("AAAAAAAAAA4")+line("AAAAAAAAAA5"))
	read(5)
}

func TestTrackDatabase(t *testing.T) {
	if !sh.Has("sqlite3") {
		t.Skip("no sqlite3")
	}
	dir := t.TempDir()
	old := trUsersDir
	trUsersDir = dir
	t.Cleanup(func() { trUsersDir = old })
	if err := os.Mkdir(filepath.Join(dir, "ana"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := newTrParser()
	for _, l := range trTestLines(trAccepted + `
1.0+00:00 server postfix/smtp[4]: AAAAAAAAAA1: to=<o'x@gmail.com>, relay=g[1.1.1.1]:25, delay=1, delays=0/0/0/0, dsn=2.0.0, status=sent (250 it's "ok" .quit)
1.1+00:00 server postfix/smtpd[1]: NOQUEUE: reject: RCPT from u[5.6.7.8]: 550 5.1.1 <no@a.com>: Recipient address rejected: User unknown; from=<s@x.net> to=<no@a.com> proto=ESMTP helo=<x>`) {
		p.line(l)
	}
	if !p.pending() {
		t.Fatal("new messages have to be saved")
	}
	if n := trSave(p, trTestOwners, 0); n != 2 {
		t.Fatalf("saved %d", n)
	}
	if p.pending() {
		t.Fatal("saved ones are not saved again")
	}
	res, err := trFind([]string{"ana"}, map[string]string{})
	if err != nil || res.Total != 2 || len(res.Rows) != 2 || res.Counts["delivered"] != 1 || res.Counts["rejected"] != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if res, _ = trFind([]string{"ana"}, map[string]string{"--search": "o'x", "--direction": "out"}); len(res.Rows) != 1 || !strings.Contains(string(res.Rows[0]), `"ok\" .quit`) {
		t.Fatalf("%+v", res)
	}
	if res, _ = trFind([]string{"ana"}, map[string]string{"--status": "rejected"}); res.Total != 1 || res.Counts["delivered"] != 1 {
		t.Fatalf("%+v", res)
	}
	// several users are one list
	if err := os.Mkdir(filepath.Join(dir, "bob"), 0o700); err != nil {
		t.Fatal(err)
	}
	rows := []trRow{{ID: "b1", T: 1, Status: "delivered", Dir: "in"}, {ID: "b2", T: 1 << 39, Status: "delivered", Dir: "in"}}
	if err := trSQL(filepath.Join(dir, "bob", trDBName), trInsertSQL(rows)); err != nil {
		t.Fatal(err)
	}
	res, err = trFind([]string{"ana", "bob", "gone"}, map[string]string{"--limit": "3"})
	if err != nil || res.Total != 4 || res.Counts["delivered"] != 3 || len(res.Rows) != 3 || !strings.HasPrefix(string(res.Rows[0]), `{"user":"bob","id":"b2"`) || !strings.HasPrefix(string(res.Rows[2]), `{"user":"ana"`) {
		t.Fatalf("merged: %+v %v", res, err)
	}
	if res, _ = trFind([]string{"ana", "bob"}, map[string]string{"--limit": "3", "--offset": "3"}); len(res.Rows) != 1 || !strings.Contains(string(res.Rows[0]), `"id":"b1"`) {
		t.Fatalf("second page: %+v", res)
	}
	if err := trSQL(filepath.Join(dir, "ana", trDBName), trPruneSQL(1<<40)); err != nil {
		t.Fatal(err)
	}
	if res, _ = trFind([]string{"ana"}, map[string]string{}); res.Total != 0 {
		t.Fatalf("pruned: %+v", res)
	}
}
