// ##############################################################################
// Script Name: internal/commands/email/track_parse.go
// Description: Follows messages through the Postfix, Amavis and Dovecot lines of mail.log.
// Usage: used by opencli email-track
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
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// trEvent is one step of a message, Code is accepted, filtered, delivered, queued, failed, rejected or blocked
type trEvent struct {
	T     int64  `json:"t"`
	Code  string `json:"code"`
	Text  string `json:"text,omitempty"`
	Relay string `json:"relay,omitempty"`
}

type trRcpt struct {
	To, Orig string
	Status   string
	DSN      string `json:",omitempty"`
	Text     string `json:",omitempty"`
	Relay    string `json:",omitempty"`
	Child    string `json:",omitempty"` // queue id amavis gave it when handing it back to postfix
	Folder   string `json:",omitempty"`
	T        int64
	Tries    int
	Events   []trEvent `json:",omitempty"`
}

// trMsg is one postfix queue id, Inner ones are the second pass after amavis and only shown through their parent
type trMsg struct {
	QID, From, Login, MsgID, Client string
	Inner                           bool `json:",omitempty"`
	T, Size                         int64
	Filter                          string `json:",omitempty"`
	FilterT                         int64  `json:",omitempty"`
	Removed                         int64  `json:",omitempty"`
	Rcpts                           []*trRcpt
	Owners                          map[string]string `json:",omitempty"` // domain to user id when the mail was first saved

	dirty bool
}

// trReject is a mail refused before it got a queue id
type trReject struct {
	ID, From, To, Login, Client, Text, DSN string
	Internal                               bool
	T                                      int64
}

type trFolder struct {
	Name string
	T    int64
}

// trParser keeps the messages still on their way between runs
type trParser struct {
	Msgs    map[string]*trMsg
	Parents map[string]string   // inner queue id to the first one
	Folders map[string]trFolder // message id and mailbox to the folder sieve picked
	Last    int64

	rejects []trReject
}

func newTrParser() *trParser {
	return &trParser{Msgs: map[string]*trMsg{}, Parents: map[string]string{}, Folders: map[string]trFolder{}}
}

var (
	trLineRe    = regexp.MustCompile(`^(\S+) \S+ ([^\s\[:]+)(?:\[(\d+)\])?: (.*)$`)
	trQidRe     = regexp.MustCompile(`^([0-9A-Za-z]{6,25}): (.*)$`)
	trClientRe  = regexp.MustCompile(`^client=([^\[]*)\[([^\]]*)\]`)
	trSaslRe    = regexp.MustCompile(`sasl_username=<?([^\s,>]+)`)
	trToRe      = regexp.MustCompile(`^to=<([^>]*)>, (?:orig_to=<([^>]*)>, )?relay=([^,]*), .*?dsn=([0-9.]+), status=(\w+) \((.*)\)$`)
	trFromRe    = regexp.MustCompile(`^from=<([^>]*)>, (?:size=(\d+)|status=(\w+))`)
	trQueuedRe  = regexp.MustCompile(`queued as ([0-9A-Za-z]{6,25})`)
	trRejectRe  = regexp.MustCompile(`^(?:milter-)?reject: \S+ from ([^\[]*)\[([^\]]*)\](?::\d+)?: (.*); from=<([^>]*)>,? to=<([^>]*)>(.*)$`)
	trAmavisRe  = regexp.MustCompile(`(Passed|Blocked) ([A-Z][A-Z-]*).*?Queue-ID: ([0-9A-Za-z]+)`)
	trSieveRe   = regexp.MustCompile(`^(?:lmtp|lda)\(([^)]+)\).*?sieve: msgid=(\S+): (.*)$`)
	trMailboxRe = regexp.MustCompile(`stored mail into mailbox '(.*)'`)
	trSRSRe     = regexp.MustCompile(`(?i)^SRS0[=+-][^=]+=[^=]+=([^=]+)=(.+)@[^@]+$`)
	trDSNRe     = regexp.MustCompile(`\b([245]\.\d{1,3}\.\d{1,3})\b`)
)

// trUnSRS gives back the sender postsrsd rewrote
func trUnSRS(a string) string {
	if m := trSRSRe.FindStringSubmatch(a); m != nil {
		return m[2] + "@" + m[1]
	}
	return a
}

func trInternal(host, ip string) bool {
	if host == "host.containers.internal" {
		return true
	}
	p := net.ParseIP(ip)
	return p != nil && (p.IsPrivate() || p.IsLoopback())
}

func (p *trParser) msg(qid string, t int64) *trMsg {
	m := p.Msgs[qid]
	if m == nil {
		m = &trMsg{QID: qid, T: t}
		p.Msgs[qid] = m
	}
	return m
}

func (p *trParser) touch(m *trMsg) {
	m.dirty = true
	if parent := p.Msgs[p.Parents[m.QID]]; parent != nil {
		parent.dirty = true
	}
}

// line reads one mail.log line, anything it doesn't know is skipped
func (p *trParser) line(l string) {
	f := trLineRe.FindStringSubmatch(l)
	if f == nil {
		return
	}
	when, err := time.Parse(time.RFC3339Nano, f[1])
	if err != nil {
		return
	}
	t, prog, body := when.Unix(), f[2], f[4]
	p.Last = t
	switch {
	case prog == "amavis":
		if m := trAmavisRe.FindStringSubmatch(body); m != nil && p.Msgs[m[3]] != nil {
			msg := p.Msgs[m[3]]
			msg.Filter, msg.FilterT = m[1]+" "+strings.TrimSuffix(m[2], "-"), t
			p.touch(msg)
		}
	case prog == "dovecot":
		p.sieve(body, t)
	case strings.HasPrefix(prog, "postfix/"):
		if rest, ok := strings.CutPrefix(body, "NOQUEUE: "); ok {
			p.reject(rest, t, strconv.FormatInt(when.UnixMicro(), 36)+f[3])
			return
		}
		if q := trQidRe.FindStringSubmatch(body); q != nil {
			p.postfix(prog, q[1], q[2], t, strconv.FormatInt(when.UnixMicro(), 36)+f[3])
		}
	}
}

func (p *trParser) sieve(body string, t int64) {
	m := trSieveRe.FindStringSubmatch(body)
	if m == nil {
		return
	}
	key := m[2] + " " + strings.ToLower(m[1])
	if b := trMailboxRe.FindStringSubmatch(m[3]); b != nil {
		p.Folders[key] = trFolder{b[1], t}
	} else if strings.Contains(m[3], "discard") {
		p.Folders[key] = trFolder{"", t}
	}
}

func (p *trParser) reject(rest string, t int64, id string) {
	m := trRejectRe.FindStringSubmatch(rest)
	if m == nil {
		return
	}
	r := trReject{ID: "r" + id, Text: m[3], From: trUnSRS(m[4]), To: m[5], Client: trClient(m[1], m[2]), Internal: trInternal(m[1], m[2]), T: t}
	if s := trSaslRe.FindStringSubmatch(m[6]); s != nil {
		r.Login = s[1]
	}
	if d := trDSNRe.FindString(m[3]); d != "" {
		r.DSN = d
	}
	p.rejects = append(p.rejects, r)
}

func trClient(host, ip string) string {
	if host == "" || host == "unknown" {
		return ip
	}
	return host + " [" + ip + "]"
}

func (p *trParser) postfix(prog, qid, rest string, t int64, id string) {
	switch {
	case strings.HasPrefix(rest, "client="):
		// queue ids get reused once a message is gone
		m := &trMsg{QID: qid, T: t, Inner: strings.Contains(prog, "amavis")}
		if c := trClientRe.FindStringSubmatch(rest); c != nil {
			m.Client = trClient(c[1], c[2])
		}
		if s := trSaslRe.FindStringSubmatch(rest); s != nil {
			m.Login = s[1]
		}
		p.drop(qid)
		p.Msgs[qid] = m
	case strings.HasPrefix(rest, "uid="):
		p.drop(qid)
		p.msg(qid, t).Client = "localhost"
	case strings.HasPrefix(rest, "message-id="):
		p.msg(qid, t).MsgID = strings.TrimPrefix(rest, "message-id=")
	case strings.HasPrefix(rest, "from="):
		m := trFromRe.FindStringSubmatch(rest)
		if m == nil {
			return
		}
		msg := p.msg(qid, t)
		msg.From = trUnSRS(m[1])
		if m[2] != "" {
			msg.Size, _ = strconv.ParseInt(m[2], 10, 64)
		}
		if m[3] == "expired" {
			for _, r := range msg.Rcpts {
				if r.Status == "queued" {
					r.set(t, "failed", r.DSN, r.Text, r.Relay)
				}
			}
			p.touch(msg)
		}
	case rest == "removed":
		msg := p.Msgs[qid]
		if msg == nil {
			return
		}
		msg.Removed = t
		for _, r := range msg.Rcpts {
			// only happens when an admin deletes it from the queue
			if r.Status == "queued" {
				r.set(t, "failed", "", "Removed from the mail queue", "")
			}
		}
		p.touch(msg)
	case strings.HasPrefix(rest, "to="):
		if m := trToRe.FindStringSubmatch(rest); m != nil {
			p.delivery(p.msg(qid, t), m, t, strings.Contains(prog, "amavis"))
		}
	case strings.HasPrefix(rest, "milter-reject: "), strings.HasPrefix(rest, "reject: "):
		n := len(p.rejects)
		p.reject(rest, t, id)
		if msg := p.Msgs[qid]; msg != nil && len(p.rejects) > n && p.rejects[n].Login == "" {
			p.rejects[n].Login = msg.Login
		}
	}
}

// drop forgets a queue id, with the inner one pointing to it
func (p *trParser) drop(qid string) {
	if m := p.Msgs[qid]; m != nil {
		for _, r := range m.Rcpts {
			if r.Child != "" && p.Parents[r.Child] == qid {
				delete(p.Parents, r.Child)
			}
		}
	}
	delete(p.Msgs, qid)
	delete(p.Parents, qid)
}

func (r *trRcpt) set(t int64, status, dsn, text, relay string) {
	if status == "queued" {
		r.Tries++
	}
	r.T, r.Status, r.DSN, r.Text, r.Relay = t, status, dsn, text, relay
	r.Events = append(r.Events, trEvent{t, status, text, relay})
	// a mail is retried for days, the first few and the last tries are enough
	if len(r.Events) > 12 {
		r.Events = append(r.Events[:3:3], r.Events[4:]...)
	}
}

func (p *trParser) delivery(msg *trMsg, m []string, t int64, toFilter bool) {
	to, orig, relay, dsn, status, text := m[1], m[2], m[3], m[4], m[5], m[6]
	switch status {
	case "sent":
		status = "delivered"
	case "bounced", "undeliverable", "expired":
		status = "failed"
	case "deferred":
		status = "queued"
	default:
		return
	}
	var r *trRcpt
	for _, x := range msg.Rcpts {
		if x.To == to && x.Orig == orig {
			r = x
		}
	}
	if r == nil {
		r = &trRcpt{To: to, Orig: orig}
		msg.Rcpts = append(msg.Rcpts, r)
	}
	if toFilter && status == "delivered" {
		if q := trQueuedRe.FindStringSubmatch(text); q != nil {
			r.T, r.Child, r.Status = t, q[1], "filter"
			p.Parents[q[1]] = msg.QID
			p.touch(msg)
			return
		}
		// amavis took the message and didn't hand it back
		status = "blocked"
	}
	if i := strings.IndexByte(relay, '['); i > 0 && strings.Contains(relay, "/dovecot/") {
		relay = "local"
	}
	key := msg.MsgID + " " + strings.ToLower(to)
	if f, ok := p.Folders[key]; ok && status == "delivered" {
		r.Folder = f.Name
		if f.Name == "" {
			status = "blocked"
			text = "discarded by a mailbox filter"
		}
		delete(p.Folders, key)
	}
	r.set(t, status, dsn, text, relay)
	p.touch(msg)
}

// effective is where the mail to r really ended, through the second pass after amavis when there was one
func (p *trParser) effective(r *trRcpt) *trRcpt {
	if r.Child == "" {
		return r
	}
	out := &trRcpt{To: r.To, Orig: r.Orig, Status: "queued", T: r.T}
	rank := map[string]int{"delivered": 1, "queued": 2, "blocked": 3, "failed": 4}
	best := 0
	if c := p.Msgs[r.Child]; c != nil {
		for _, x := range c.Rcpts {
			if (x.To == r.To || x.Orig == r.To) && rank[x.Status] > best {
				best = rank[x.Status]
				cp := *x
				cp.To, cp.Orig = r.To, r.Orig
				out = &cp
			}
		}
	}
	return out
}

// forget drops messages that are done, the parent stays until what amavis handed back is done too
func (p *trParser) forget() {
	const grace, stuck = 600, 8 * 86400
	for q, m := range p.Msgs {
		if p.Last-m.T > stuck {
			p.drop(q)
			continue
		}
		if m.Removed == 0 {
			continue
		}
		if m.Inner {
			if p.Parents[q] == "" && p.Last-m.Removed > grace {
				p.drop(q)
			}
			continue
		}
		done := true
		var kids []string
		for _, r := range m.Rcpts {
			if r.Child == "" {
				continue
			}
			if c := p.Msgs[r.Child]; c == nil || c.Removed == 0 {
				done = c == nil && p.Last-m.Removed > grace && done
			} else {
				kids = append(kids, r.Child)
			}
		}
		if done {
			for _, k := range kids {
				p.drop(k)
			}
			p.drop(q)
		}
	}
	for k, f := range p.Folders {
		if p.Last-f.T > grace {
			delete(p.Folders, k)
		}
	}
}

var trKinds = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"spoof", regexp.MustCompile(`not owned by user`)},
	{"limit", regexp.MustCompile(`(?i)emails per hour|hourly|rate ?limit|too many (emails|messages|recipients)|limit (reached|exceeded)`)},
	{"removed", regexp.MustCompile(`^Removed from the mail queue$`)},
	{"suspended", regexp.MustCompile(`(Sender|Recipient) address rejected: Access denied`)},
	{"relay", regexp.MustCompile(`(?i)relay access denied|relaying denied|unable to relay`)},
	{"full", regexp.MustCompile(`(?i)over ?quota|quota exceeded|mailbox (is )?full|insufficient (system )?storage|\b[45]\.2\.2\b`)},
	{"nouser", regexp.MustCompile(`(?i)user unknown|unknown user|no such (user|recipient|mailbox)|(user|account|mailbox|address)[^;]{0,40}(does not|doesn't) exist|mailbox unavailable|\b5\.1\.1\b`)},
	{"auth", regexp.MustCompile(`(?i)\b(spf|dkim|dmarc)\b|unauthenticated|5\.7\.26`)},
	{"blocklist", regexp.MustCompile(`(?i)blocked using|block ?list|black ?list|spamhaus|barracuda|poor reputation`)},
	{"greylist", regexp.MustCompile(`(?i)gr[ea]y ?list`)},
	{"size", regexp.MustCompile(`(?i)message size exceeds|message (is )?too (large|big)|\b5\.3\.4\b`)},
	{"nodomain", regexp.MustCompile(`(?i)host or domain name not found|name service error|domain not found|null ?mx|does not accept mail`)},
	{"noconnect", regexp.MustCompile(`(?i)connection (timed out|refused|reset)|no route to host|network is unreachable|lost connection|conversation with .* timed out`)},
	{"virus", regexp.MustCompile(`(?i)\bvirus|infected|malware`)},
	{"spam", regexp.MustCompile(`(?i)\bspam`)},
}

// trKind puts a server answer in a group the panel has an explanation for, empty when there's none
func trKind(text string) string {
	for _, k := range trKinds {
		if k.re.MatchString(text) {
			return k.kind
		}
	}
	return ""
}

// trFilterKind is trKind for what amavis decided
func trFilterKind(verdict string) string {
	switch {
	case strings.Contains(verdict, "SPAM"):
		return "spam"
	case strings.Contains(verdict, "INFECTED"):
		return "virus"
	case strings.Contains(verdict, "BANNED"):
		return "attachment"
	case strings.Contains(verdict, "BAD-HEADER"):
		return "header"
	}
	return "filter"
}
