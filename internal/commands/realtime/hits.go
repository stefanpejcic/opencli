// ##############################################################################
// Script Name: internal/commands/realtime/hits.go
// Description: Real-time malware scanning: quarantine, logging and notifications for detections.
// Usage: opencli malware-realtime <status [--json]|enable [--scanner=<name>] [--action=<name>]|disable|scanner <auto|imunify|clamav|maldet>|action <quarantine|notify>>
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
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/mail"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
)

// vars so the tests can point them at a temp folder
var (
	runDir     = "/run/openpanel-realtime-scan"
	queuedFile = runDir + "/imunify_queued"
)

const (
	hitLog = "/var/log/openpanel/admin/realtime_scan.log"
	// how long a queued path counts as ours, a busy ImunifyAV queue can sit on it for a while
	queuedFor = 6 * time.Hour
)

func stamp() string { return time.Now().Format("2006-01-02 15:04:05") }

// recordQueued notes the paths handed to ImunifyAV so its scan events can be told apart from manual scans
func recordQueued(paths []string) {
	os.MkdirAll(runDir, 0o700)
	if st, err := os.Stat(queuedFile); err == nil && st.Size() > 512*1024 {
		pruneQueued()
	}
	f, err := os.OpenFile(queuedFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	now := strconv.FormatInt(time.Now().Unix(), 10)
	for _, p := range paths {
		f.WriteString(now + "\t" + p + "\n")
	}
	f.Close()
}

func pruneQueued() {
	cut := time.Now().Add(-queuedFor).Unix()
	var keep []string
	for _, l := range conf.Lines(queuedFile) {
		if ts, _, ok := strings.Cut(l, "\t"); ok {
			if n, _ := strconv.ParseInt(ts, 10, 64); n >= cut {
				keep = append(keep, l)
			}
		}
	}
	tmp := queuedFile + ".tmp"
	if os.WriteFile(tmp, []byte(strings.Join(keep, "\n")+"\n"), 0o600) == nil {
		os.Rename(tmp, queuedFile)
	}
}

// Queued tells the ImunifyAV notify hook that a scan of path was started by real-time scanning
func Queued(path string) bool {
	if path == "" {
		return false
	}
	cut := time.Now().Add(-queuedFor).Unix()
	for _, l := range conf.Lines(queuedFile) {
		ts, p, ok := strings.Cut(l, "\t")
		if !ok || p != path {
			continue
		}
		if n, _ := strconv.ParseInt(ts, 10, 64); n >= cut {
			return true
		}
	}
	return false
}

type outcome struct {
	user, path, display, sig string
	quarantined              bool
	// the scanner already took the file away, maldet does that with quarantine_hits=1
	removed bool
}

var ctxRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// userOf is the panel username for a context, the context itself when the database has no answer
func userOf(ctx string) string {
	if !ctxRe.MatchString(ctx) {
		return ""
	}
	if u := db.Value("SELECT username FROM users WHERE server = '" + ctx + "' LIMIT 1"); u != "" {
		return u
	}
	return ctx
}

// excluded is true for files the user marked safe on the Malware Scanner page, same list the scheduled scan honors
func excluded(username, root, path string) bool {
	for _, rel := range conf.Lines(conf.UsersDir + "/" + username + "/malware_scan_excluded.txt") {
		if rel != "" && strings.Contains(path, root+"/"+rel) {
			return true
		}
	}
	return false
}

func jsonStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// quarantine moves the file into the volume's .quarantine in the layout the panel's Quarantine page reads
func quarantine(root, file, rel, sig string) bool {
	q := root + "/.quarantine"
	if tenantfs.Mkdir(root, q) != nil {
		return false
	}
	if tenantfs.Mv(root, file, filepath.Dir(q+"/"+rel)) != nil {
		return false
	}
	if dir, err := tenantfs.Resolve(root, q); err == nil {
		if f, err := os.OpenFile(dir+"/.metadata.jsonl", os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o666); err == nil {
			fmt.Fprintf(f, `{"path":%s,"signature":%s,"quarantined_at":%s}`+"\n", jsonStr(rel), jsonStr(sig), jsonStr(stamp()))
			f.Close()
		}
	}
	return true
}

// same line format as the panel's RecordUserAction
func activity(username, action string) {
	dir := conf.UsersDir + "/" + username
	if !conf.IsDir(dir) {
		return
	}
	if f, err := os.OpenFile(dir+"/activity.log", os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644); err == nil {
		fmt.Fprintf(f, "%s  %s User %s %s\n", stamp(), "127.0.0.1", username, action)
		f.Close()
	}
}

func logHit(scannerName string, o outcome) {
	os.MkdirAll(filepath.Dir(hitLog), 0o755)
	f, err := os.OpenFile(hitLog, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
	if err != nil {
		return
	}
	action := "reported"
	if o.quarantined {
		action = "quarantined"
	} else if o.removed {
		action = "removed by scanner"
	}
	fmt.Fprintf(f, `{"time":%s,"user":%s,"path":%s,"signature":%s,"scanner":%s,"action":%s}`+"\n",
		jsonStr(stamp()), jsonStr(o.user), jsonStr(o.path), jsonStr(o.sig), jsonStr(scannerName), jsonStr(action))
	f.Close()
}

// handle applies the configured action to every detection and records it
func handle(hits []hit, scannerName, action string) []outcome {
	var out []outcome
	for _, h := range hits {
		root, ctx, rel, ok := volume(h.path)
		if !ok || rel == "" || skipped(rel) {
			continue
		}
		user := userOf(ctx)
		if user == "" || excluded(user, root, h.path) {
			continue
		}
		o := outcome{user: user, path: h.path, display: "/var/www/html/" + rel, sig: h.sig}
		if _, err := os.Lstat(h.path); err != nil {
			o.removed = true
		} else if action == "quarantine" {
			o.quarantined = quarantine(root, h.path, rel, h.sig)
		}
		switch {
		case o.quarantined:
			activity(user, "Real-time malware scan quarantined "+o.display+" ("+h.sig+")")
		case o.removed:
			activity(user, "Real-time malware scan found malware in "+o.display+" ("+h.sig+"), "+scannerLabel[scannerName]+" removed it")
		default:
			activity(user, "Real-time malware scan found malware in "+o.display+" ("+h.sig+")")
		}
		logHit(scannerName, o)
		out = append(out, o)
	}
	return out
}

func countRemoved(out []outcome) int {
	n := 0
	for _, o := range out {
		if o.removed {
			n++
		}
	}
	return n
}

func countQuarantined(out []outcome) int {
	n := 0
	for _, o := range out {
		if o.quarantined {
			n++
		}
	}
	return n
}

type imunifyEntry struct {
	ID   int64  `json:"id"`
	File string `json:"file"`
	Type string `json:"type"`
}

// imunifyFound is ImunifyAV's own list of recently detected files by path, it has the signature names the scan event leaves out
func imunifyFound() map[string]imunifyEntry {
	since := strconv.FormatInt(time.Now().Add(-queuedFor).Unix(), 10)
	out, _ := sh.C("imunify-antivirus", "malware", "malicious", "list", "--since", since, "--limit", "1000", "--json").Timeout(time.Minute).NoErr().Out()
	var v struct {
		Items []imunifyEntry `json:"items"`
	}
	json.Unmarshal([]byte(out), &v)
	found := map[string]imunifyEntry{}
	for _, it := range v.Items {
		found[it.File] = it
	}
	return found
}

// ImunifyHits is called by the ImunifyAV notify hook for a finished real-time scan, it returns how many files went to quarantine
func ImunifyHits(paths []string) int {
	action := loadConfig().onDetect
	// with ImunifyAV+ the cleanup is ImunifyAV's job, moving the file away would get in its way
	if imunifyCleans(imunifyLicense()) {
		action = "notify"
	}
	found := imunifyFound()
	hits := make([]hit, len(paths))
	for i, p := range paths {
		hits[i] = hit{p, "ImunifyAV detection"}
		if e, ok := found[p]; ok && e.Type != "" {
			hits[i].sig = e.Type
		}
	}
	out := handle(hits, "imunify", action)
	// a quarantined file is gone from where ImunifyAV saw it, so its entry there would only be a dead one
	ids := []string{"malware", "malicious", "remove-from-list"}
	for _, o := range out {
		if e, ok := found[o.path]; ok && o.quarantined {
			ids = append(ids, strconv.FormatInt(e.ID, 10))
		}
	}
	if len(ids) > 3 {
		sh.C("imunify-antivirus", ids...).Timeout(time.Minute).Quiet().Run()
	}
	return countQuarantined(out)
}

var scannerLabel = map[string]string{"imunify": "ImunifyAV", "clamav": "ClamAV", "maldet": "maldet"}

// report sends the admin notification and the account emails for scanners that hand their detections back to us
func report(out []outcome, scannerName string) {
	byUser := map[string][]outcome{}
	for _, o := range out {
		byUser[o.user] = append(byUser[o.user], o)
	}
	users := make([]string, 0, len(byUser))
	for u := range byUser {
		users = append(users, u)
	}
	sort.Strings(users)
	for _, u := range users {
		own := byUser[u]
		q, r := countQuarantined(own), countRemoved(own)
		var files, lines []string
		for i, o := range own {
			files = append(files, o.path)
			if i < 20 {
				lines = append(lines, "- "+o.display+" ("+o.sig+")")
			}
		}
		if len(own) > 20 {
			lines = append(lines, "- and "+strconv.Itoa(len(own)-20)+" more")
		}
		s := ""
		if len(own) > 1 {
			s = "s"
		}
		first := files
		if len(first) > 5 {
			first = first[:5]
		}
		message := scannerLabel[scannerName] + " flagged files right after they changed: " + strings.Join(first, ", ")
		if len(own) > 5 {
			message += " and " + strconv.Itoa(len(own)-5) + " more"
		}
		tail, advice := "They were left in place.", "Remove or clean these files, or ask your hosting provider for help if you're not sure what they are."
		switch {
		case q == len(own):
			tail, advice = "They were moved to quarantine.", "Review the files on the Malware Scanner > Quarantine page in OpenPanel: delete them, or restore a file if it's a false positive."
		case r == len(own):
			tail, advice = scannerLabel[scannerName]+" moved them to its own quarantine.", "Ask your hosting provider if you need one of these files back."
		case q+r > 0:
			tail = fmt.Sprintf("%d moved to quarantine, %d removed by %s, %d left in place.", q, r, scannerLabel[scannerName], len(own)-q-r)
		}
		message += ". " + tail
		if len(files) > 20 {
			files = files[:20]
		}
		fj, _ := json.Marshal(files)
		details := fmt.Sprintf(`{"user":%s,"scanner":%s,"malicious":%d,"quarantined":%d,"malicious_files":%s}`, jsonStr(u), jsonStr(scannerName), len(own), q, fj)
		sh.Opencli("sentinel", "--action=realtime_scan", fmt.Sprintf("--title=Real-time scan found %d malicious file%s: %s", len(own), s, u),
			"--message="+message, "--severity=warning", "--details="+details).Quiet().Run()

		body := "Real-time malware scanning found " + strconv.Itoa(len(own)) + " infected file(s) on account " + u + " right after they were uploaded or changed. " + tail + "\n\n" +
			strings.Join(lines, "\n") + "\n\nScanned: " + time.Now().Format("2006-01-02 15:04:05 MST")
		mail.SendUser(u, "Malware found on account "+u, body, "notify_malware_found", "", "", "",
			advice+" Malware usually gets in through outdated plugins, themes or stolen passwords, so update your websites and change your FTP and admin passwords.")
	}
}
