// ##############################################################################
// Script Name: internal/commands/realtime/digest.go
// Description: Real-time malware scanning: detections rolled into one notification so an outbreak doesn't flood the admin.
// Usage: opencli malware-realtime <status [--json]|enable [--scanner=<name>] [--action=<name>]|disable|scanner <auto|imunify|clamav|maldet>|action <quarantine|notify>|exclude <list|add <folder>|remove <folder>>|notify-user <yes|no>>
// Author: Stefan Pejcic
// Created: 30.11.2026
// Last Modified: 30.11.2026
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

package realtime

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/mail"
	"opencli/internal/sh"
)

const (
	// no detection for this long and the next one starts a new notification
	digestGap = 30 * time.Minute
	// no detection for this long and the summary email goes out
	digestQuiet = 10 * time.Minute
	// while detections keep coming a summary goes out this often
	digestEvery = time.Hour
	// the first email waits this long so it carries the first wave and not just one file
	digestFirst  = time.Minute
	digestMaxAge = 24 * time.Hour
	digestFiles  = 20
)

// what one account got in the current digest, the New* fields are what its last email didn't cover yet
type digestUser struct {
	Found       int      `json:"found"`
	Quarantined int      `json:"quarantined"`
	Removed     int      `json:"removed"`
	First       int64    `json:"first"`
	Mailed      bool     `json:"mailed"`
	New         int      `json:"new"`
	NewQ        int      `json:"new_q"`
	NewR        int      `json:"new_r"`
	Files       []string `json:"files"`
}

// one admin notification that grows while detections keep coming
type digest struct {
	ID       string                 `json:"id"`
	Start    int64                  `json:"start"`
	Last     int64                  `json:"last"`
	Sent     int64                  `json:"sent"`
	SentAt   int                    `json:"sent_at"`
	Scanners []string               `json:"scanners"`
	Users    map[string]*digestUser `json:"users"`
	Files    []string               `json:"files"`
}

func digestPath() string { return stateDir + "/digest.json" }

// the daemon and the ImunifyAV hook are two processes writing the same digest
func lockDigest() func() {
	os.MkdirAll(runDir, 0o700)
	f, err := os.OpenFile(runDir+"/digest.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	return func() { f.Close() }
}

func loadDigest() *digest {
	var d digest
	if raw, err := os.ReadFile(digestPath()); err != nil || json.Unmarshal(raw, &d) != nil || d.ID == "" {
		return nil
	}
	return &d
}

func (d *digest) save() {
	raw, _ := json.Marshal(d)
	os.MkdirAll(stateDir, 0o700)
	tmp := digestPath() + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		os.Rename(tmp, digestPath())
	}
}

func (d *digest) open(now time.Time) bool {
	return d != nil && now.Sub(time.Unix(d.Last, 0)) < digestGap && now.Sub(time.Unix(d.Start, 0)) < digestMaxAge
}

func (d *digest) total() (found, quarantined, removed int) {
	for _, u := range d.Users {
		found += u.Found
		quarantined += u.Quarantined
		removed += u.Removed
	}
	return
}

// add puts a batch of detections into the digest
func (d *digest) add(out []outcome, scannerName string, now time.Time) {
	d.Last = now.Unix()
	if !slices.Contains(d.Scanners, scannerName) {
		d.Scanners = append(d.Scanners, scannerName)
	}
	if d.Users == nil {
		d.Users = map[string]*digestUser{}
	}
	for _, o := range out {
		u := d.Users[o.user]
		if u == nil {
			u = &digestUser{First: now.Unix()}
			d.Users[o.user] = u
		}
		u.Found++
		u.New++
		if o.quarantined {
			u.Quarantined++
			u.NewQ++
		} else if o.removed {
			u.Removed++
			u.NewR++
		}
		if len(u.Files) < digestFiles {
			u.Files = append(u.Files, o.display+" ("+o.sig+")")
		}
		if len(d.Files) < digestFiles {
			d.Files = append(d.Files, o.path)
		}
	}
}

// due is true when it's time for an email: a minute after the first detection, later once detections went quiet or an hour passed
func (d *digest) due(now time.Time) bool {
	found, _, _ := d.total()
	if d.Sent == 0 {
		return found > 0 && now.Sub(time.Unix(d.Start, 0)) >= digestFirst
	}
	if found <= d.SentAt {
		return false
	}
	return now.Sub(time.Unix(d.Last, 0)) >= digestQuiet || now.Sub(time.Unix(d.Sent, 0)) >= digestEvery
}

func (d *digest) names() []string {
	names := make([]string, 0, len(d.Users))
	for n := range d.Users {
		names = append(names, n)
	}
	// the worst hit accounts first
	sort.Slice(names, func(i, j int) bool {
		a, b := d.Users[names[i]], d.Users[names[j]]
		if a.Found != b.Found {
			return a.Found > b.Found
		}
		return names[i] < names[j]
	})
	return names
}

// label names every scanner in the digest, "ClamAV and ImunifyAV"
func (d *digest) label() string {
	var names []string
	for _, s := range d.Scanners {
		names = append(names, scannerLabel[s])
	}
	switch len(names) {
	case 0:
		return "The scanner"
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// remover is the scanner that takes files away itself, maldet or ImunifyAV with a license that cleans
func (d *digest) remover() string {
	if len(d.Scanners) > 1 && slices.Contains(d.Scanners, "maldet") {
		return scannerLabel["maldet"]
	}
	return d.label()
}

func outcomeTail(label string, found, q, r int) string {
	switch {
	case q == found:
		return "They were moved to quarantine."
	case r == found && label == scannerLabel["imunify"]:
		return label + " cleaned them and kept a copy of each original."
	case r == found:
		return label + " moved them to its own quarantine."
	case q+r > 0 && label == scannerLabel["imunify"]:
		return fmt.Sprintf("%d moved to quarantine, %d cleaned by %s, %d left in place.", q, r, label, found-q-r)
	case q+r > 0:
		return fmt.Sprintf("%d moved to quarantine, %d removed by %s, %d left in place.", q, r, label, found-q-r)
	}
	return "They were left in place."
}

// text is the admin notification for the digest as it stands
func (d *digest) text() (title, message, details string) {
	found, q, r := d.total()
	names := d.names()
	label, remover := d.label(), d.remover()
	s := ""
	if found > 1 {
		s = "s"
	}
	first := d.Files
	if len(first) > 5 {
		first = first[:5]
	}
	files := strings.Join(first, ", ")
	if found > len(first) {
		files += " and " + strconv.Itoa(found-len(first)) + " more"
	}
	// the title stays the same so a snooze in OpenAdmin keeps matching while the counts change
	title = "Real-time scan found malware"
	if len(names) == 1 {
		message = fmt.Sprintf("%d malicious file%s on account %s. %s flagged them right after they changed: %s. %s", found, s, names[0], label, files, outcomeTail(remover, found, q, r))
	} else {
		var per []string
		for i, n := range names {
			if i == 10 {
				per = append(per, "and "+strconv.Itoa(len(names)-10)+" more")
				break
			}
			per = append(per, n+" ("+strconv.Itoa(d.Users[n].Found)+")")
		}
		message = fmt.Sprintf("%d malicious files on %d accounts: %s. %s flagged them right after they changed. %s First files: %s.", found, len(names), strings.Join(per, ", "), label, outcomeTail(remover, found, q, r), files)
	}
	message += " New detections in the next " + strconv.Itoa(int(digestGap.Minutes())) + " minutes are added to this notification."
	if len(names) > 50 {
		names = names[:50]
	}
	if d.Files == nil {
		d.Files = []string{}
	}
	fj, _ := json.Marshal(d.Files)
	nj, _ := json.Marshal(names)
	sj, _ := json.Marshal(d.Scanners)
	user := ""
	if len(names) == 1 {
		user = names[0]
	}
	details = fmt.Sprintf(`{"digest_id":%s,"user":%s,"users":%s,"accounts":%d,"scanners":%s,"malicious":%d,"quarantined":%d,"malicious_files":%s}`,
		jsonStr(d.ID), jsonStr(user), nj, len(d.Users), sj, found, q, fj)
	return
}

// post writes or updates the notification in OpenAdmin, email and webhook only go with send
func (d *digest) post(send bool) {
	title, message, details := d.text()
	args := []string{"sentinel", "--action=realtime_scan", "--title=" + title, "--message=" + message, "--severity=warning", "--details=" + details, "--merge-key=digest_id"}
	if send {
		found, _, _ := d.total()
		d.Sent, d.SentAt = time.Now().Unix(), found
	} else {
		args = append(args, "--no-send")
	}
	sh.Opencli(args...).Quiet().Run()
}

// mailUser sends one account what its last email didn't cover
func (d *digest) mailUser(name string) {
	u := d.Users[name]
	if u == nil || u.New == 0 {
		return
	}
	// notify_user=no: the admin still gets the digest, the account's counters are cleared as if it was mailed
	// https://github.com/stefanpejcic/opencli/pull/284#issuecomment-7379522117
	if !notifyUserOn() {
		u.New, u.NewQ, u.NewR, u.Files = 0, 0, 0, nil
		return
	}
	label := d.remover()
	lines := make([]string, 0, len(u.Files)+1)
	for _, f := range u.Files {
		lines = append(lines, "- "+f)
	}
	if u.New > len(u.Files) {
		lines = append(lines, "- and "+strconv.Itoa(u.New-len(u.Files))+" more")
	}
	advice := "Remove or clean these files, or ask your hosting provider for help if you're not sure what they are."
	switch {
	case u.NewQ == u.New:
		advice = "Review the files on the Malware Scanner > Quarantine page in OpenPanel: delete them, or restore a file if it's a false positive."
	case u.NewR == u.New:
		advice = "Ask your hosting provider if you need one of these files back."
	}
	intro := "Real-time malware scanning found " + strconv.Itoa(u.New) + " infected file(s) on account " + name + " right after they were uploaded or changed. "
	if u.Mailed {
		intro = "Real-time malware scanning found " + strconv.Itoa(u.New) + " more infected file(s) on account " + name + " since the last email, " + strconv.Itoa(u.Found) + " in total. "
	}
	body := intro + outcomeTail(label, u.New, u.NewQ, u.NewR) + "\n\n" + strings.Join(lines, "\n") + "\n\nScanned: " + time.Now().Format("2006-01-02 15:04:05 MST")
	mail.SendUser(name, "Malware found on account "+name, body, "notify_malware_found", "", "", "",
		advice+" Malware usually gets in through outdated plugins, themes or stolen passwords, so update your websites and change your FTP and admin passwords.")
	u.Mailed, u.New, u.NewQ, u.NewR, u.Files = true, 0, 0, 0, nil
}

// summary is the email for the admin and for every account with files its last email didn't cover
func (d *digest) summary() {
	d.post(true)
	for _, n := range d.names() {
		d.mailUser(n)
	}
}

// flush sends what is due and says whether anything went out, without hold nothing waits for the first wave
func (d *digest) flush(now time.Time, hold bool) bool {
	if d.due(now) || (!hold && d.Sent == 0) {
		d.summary()
		return true
	}
	// an account that got hit after the admin email shouldn't wait for the next summary to hear about it
	sent := false
	for _, n := range d.names() {
		u := d.Users[n]
		if !u.Mailed && u.New > 0 && (!hold || now.Sub(time.Unix(u.First, 0)) >= digestFirst) {
			d.mailUser(n)
			sent = true
		}
	}
	return sent
}

// report adds detections to the running digest and updates its notification, the emails go out from flush
func report(out []outcome, scannerName string) {
	if len(out) == 0 {
		return
	}
	// with the service stopped nobody would send the held email later, the ImunifyAV hook can still land here then
	hold := active()
	unlock := lockDigest()
	defer unlock()
	now := time.Now()
	d := loadDigest()
	if !d.open(now) {
		// the old one may still owe an email when the service wasn't running to send it
		if d != nil && d.due(now) {
			d.summary()
		}
		d = &digest{ID: "realtime-" + strconv.FormatInt(now.UnixNano(), 10), Start: now.Unix()}
	}
	d.add(out, scannerName, now)
	before := d.Sent
	d.flush(now, hold)
	if d.Sent == before {
		d.post(false)
	}
	d.save()
}

// flushDigest is called by the service every few seconds to send what is due
func flushDigest() {
	unlock := lockDigest()
	defer unlock()
	d := loadDigest()
	if d == nil || !d.flush(time.Now(), true) {
		return
	}
	d.save()
}

// ErrorDue lets one failed-scan notification through per hour, a broken ImunifyAV would otherwise send one for every changed file
func ErrorDue() bool {
	unlock := lockDigest()
	defer unlock()
	f := stateDir + "/error_notified"
	if st, err := os.Stat(f); err == nil && time.Since(st.ModTime()) < time.Hour {
		return false
	}
	os.MkdirAll(stateDir, 0o700)
	return os.WriteFile(f, nil, 0o600) == nil
}
