// ##############################################################################
// Script Name: internal/commands/email/hold.go
// Description: Holds email of suspended domains that is already in the queue, and lets it go when they are unsuspended.
// Author: Stefan Pejcic
// Created: 26.12.2026
// Last Modified: 26.12.2026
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
	"encoding/json"
	"os"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/domainlock"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

// only what a suspension held is let go again, an administrator or sentinel may have held other email
var suHeldFile = "/etc/openpanel/openadmin/config/held_mail.json"

type queuedMail struct {
	Queue  string `json:"queue_name"`
	ID     string `json:"queue_id"`
	Sender string `json:"sender"`
}

var queueIDRe = rx.New(`^[A-Za-z0-9]{5,40}$`)

func (m queuedMail) domain() string {
	return strings.ToLower(m.Sender[strings.LastIndex(m.Sender, "@")+1:])
}

// suHoldPlan says which email to hold and which to let go. held is id to domain and is updated, email that left the queue is dropped from it
// gone domains were deleted while suspended, their email stays on hold for the administrator
func suHoldPlan(queue []queuedMail, held map[string]string, off, gone func(domain string) bool) (hold, release []string) {
	in := map[string]bool{}
	for _, m := range queue {
		if !queueIDRe.MatchString(m.ID) || !strings.Contains(m.Sender, "@") {
			continue
		}
		d := m.domain()
		locked := off(d)
		switch {
		case m.Queue != "hold" && locked:
			hold = append(hold, m.ID)
			held[m.ID] = d
			in[m.ID] = true
		case m.Queue == "hold" && held[m.ID] == d && !locked && !gone(d):
			release = append(release, m.ID)
		case m.Queue == "hold" && held[m.ID] == d && locked:
			in[m.ID] = true
		}
	}
	for id := range held {
		if !in[id] {
			delete(held, id)
		}
	}
	return hold, release
}

func parseQueue(out string) []queuedMail {
	var q []queuedMail
	dec := json.NewDecoder(strings.NewReader(out))
	for {
		var m queuedMail
		if dec.Decode(&m) != nil {
			return q
		}
		q = append(q, m)
	}
}

// suHoldQueue brings the queue in line with what's suspended now
func suHoldQueue() {
	defer conf.Lock(suHeldFile)()
	out, err := sh.C("podman", "exec", container, "postqueue", "-j").Timeout(time.Minute).NoErr().Out()
	if err != nil {
		return
	}
	held := map[string]string{}
	json.Unmarshal([]byte(conf.Read(suHeldFile)), &held)
	hold, release := suHoldPlan(parseQueue(out), held, func(d string) bool { return domainlock.Load(d).MailOff() },
		func(d string) bool {
			return db.Value("SELECT COUNT(*) FROM domains WHERE domain_url = '"+db.Escape(d)+"'") == "0"
		})
	// written first, email held by a run that dies here would otherwise stay held forever
	if len(held) == 0 {
		os.Remove(suHeldFile)
	} else if b, err := json.Marshal(held); err != nil || conf.WriteTmp(suHeldFile, append(b, '\n'), 0o600) != nil {
		return
	}
	for flag, ids := range map[string][]string{"-h": hold, "-H": release} {
		if len(ids) > 0 {
			sh.C("podman", "exec", "-i", container, "postsuper", flag, "-").Stdin(strings.Join(ids, "\n") + "\n").Timeout(time.Minute).Quiet().Run()
		}
	}
}
