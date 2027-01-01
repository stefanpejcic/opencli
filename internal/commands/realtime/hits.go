// ##############################################################################
// Script Name: internal/commands/realtime/hits.go
// Description: Real-time malware scanning: quarantine, logging and notifications for detections.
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
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/notify"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
)

// vars so the tests can point them at a temp folder, runDir has the locks and stats, stateDir what has to outlive a reboot
var (
	runDir     = "/run/openpanel-realtime-scan"
	stateDir   = "/var/lib/openpanel/realtime-scan"
	queuedFile = stateDir + "/imunify_queued"
)

const (
	hitLog = "/var/log/openpanel/admin/realtime_scan.log"
	// a queued path whose scan never finished stops counting as ours after this, a busy ImunifyAV queue can sit on it for a while
	queuedFor = 6 * time.Hour
)

func stamp() string { return time.Now().Format("2006-01-02 15:04:05") }

// lockQueued serializes the daemon adding lines and the notify hook taking them out
func lockQueued() func() {
	os.MkdirAll(runDir, 0o700)
	f, err := os.OpenFile(runDir+"/imunify_queued.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	return func() { f.Close() }
}

// recordQueued notes the paths handed to ImunifyAV so its scan events can be told apart from manual scans
func recordQueued(paths []string) {
	unlock := lockQueued()
	defer unlock()
	os.MkdirAll(filepath.Dir(queuedFile), 0o700)
	if st, err := os.Stat(queuedFile); err == nil && st.Size() > 512*1024 {
		writeQueued(conf.Lines(queuedFile))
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

// writeQueued saves the lines that haven't expired
func writeQueued(lines []string) {
	cut := time.Now().Add(-queuedFor).Unix()
	var keep []string
	for _, l := range lines {
		if ts, _, ok := strings.Cut(l, "\t"); ok {
			if n, _ := strconv.ParseInt(ts, 10, 64); n >= cut {
				keep = append(keep, l)
			}
		}
	}
	content := ""
	if len(keep) > 0 {
		content = strings.Join(keep, "\n") + "\n"
	}
	tmp := queuedFile + ".tmp"
	if os.WriteFile(tmp, []byte(content), 0o600) == nil {
		os.Rename(tmp, queuedFile)
	}
}

// Queued tells the ImunifyAV notify hook that a scan of path was started by real-time scanning, a finished scan uses up its line
func Queued(path string, started int64, finished bool) bool {
	if path == "" {
		return false
	}
	unlock := lockQueued()
	defer unlock()
	cut := time.Now().Add(-queuedFor).Unix()
	lines := conf.Lines(queuedFile)
	// lines are in queue order, so the oldest one that fits is this scan's, ImunifyAV runs every put as its own scan
	for i, l := range lines {
		ts, p, ok := strings.Cut(l, "\t")
		if !ok || p != path {
			continue
		}
		n, _ := strconv.ParseInt(ts, 10, 64)
		// queued after this scan started means it belongs to a later one
		if n < cut || (started > 0 && n > started+1) {
			continue
		}
		if finished {
			writeQueued(append(lines[:i:i], lines[i+1:]...))
		}
		return true
	}
	return false
}

type outcome struct {
	user, path, display, sig string
	quarantined              bool
	// the scanner already took the file away, maldet does that with quarantine_hits=1
	removed bool
	// ImunifyAV cleaned it in place, counted as removed too
	cleaned bool
}

var ctxRe = rx.New(`^[A-Za-z0-9_.-]+$`)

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
	if tenantfs.Mv(root, file, filepath.Dir(q+"/"+rel)) != nil {
		return false
	}
	// the folder is the tenant's, Append won't follow a link or hang on a fifo planted as the metadata file
	line := fmt.Sprintf(`{"path":%s,"signature":%s,"quarantined_at":%s}`+"\n", jsonStr(rel), jsonStr(sig), jsonStr(stamp()))
	tenantfs.Append(root, q+"/.metadata.jsonl", 0o666, []byte(line))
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
	} else if o.cleaned {
		action = "cleaned by scanner"
	} else if o.removed {
		action = "removed by scanner"
	}
	fmt.Fprintf(f, `{"time":%s,"user":%s,"path":%s,"signature":%s,"scanner":%s,"action":%s}`+"\n",
		jsonStr(stamp()), jsonStr(o.user), jsonStr(o.path), jsonStr(o.sig), jsonStr(scannerName), jsonStr(action))
	f.Close()
}

// logUnscanned records a file the service gave up on, so it can be scanned by hand
func logUnscanned(path, scannerName string, err error) {
	os.MkdirAll(filepath.Dir(hitLog), 0o755)
	f, ferr := os.OpenFile(hitLog, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
	if ferr != nil {
		return
	}
	user := ""
	if _, ctx, _, ok := volume(path); ok {
		user = userOf(ctx)
	}
	fmt.Fprintf(f, `{"time":%s,"user":%s,"path":%s,"signature":"","scanner":%s,"action":"not scanned","error":%s}`+"\n",
		jsonStr(stamp()), jsonStr(user), jsonStr(path), jsonStr(scannerName), jsonStr(err.Error()))
	f.Close()
}

const scanFailedTitle = "Real-time scan is failing"

// scanFailed tells the admin the scanner is failing, at most once an hour
func scanFailed(err error, waiting, gaveUp int) {
	message := "Real-time malware scanning can't scan changed files: " + err.Error() + ". " + strconv.Itoa(waiting) + " files are waiting for another try, they are retried for 24 hours."
	if gaveUp > 0 {
		message += " " + strconv.Itoa(gaveUp) + " files were given up on, they are listed in " + hitLog + " as \"not scanned\"."
	}
	sh.Opencli("sentinel", "--action=realtime_scan", "--title="+scanFailedTitle, "--message="+message, "--severity=critical").Quiet().Run()
}

// scanWorks closes that alert once files are scanned again
func scanWorks() { notify.Resolve(scanFailedTitle, false) }

// handle applies the configured action to every detection and records it
func handle(hits []hit, scannerName, action string) []outcome {
	return handleCleaned(hits, scannerName, action, nil)
}

// handleCleaned is handle for files the scanner may already have cleaned in place
func handleCleaned(hits []hit, scannerName, action string, cleaned map[string]bool) []outcome {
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
		if cleaned[h.path] {
			o.removed, o.cleaned = true, true
		} else if _, err := os.Lstat(h.path); err != nil {
			o.removed = true
		} else if action == "quarantine" {
			o.quarantined = quarantine(root, h.path, rel, h.sig)
		}
		switch {
		case o.quarantined:
			activity(user, "Real-time malware scan quarantined "+o.display+" ("+h.sig+")")
		case o.cleaned:
			activity(user, "Real-time malware scan found malware in "+o.display+" ("+h.sig+"), "+scannerLabel[scannerName]+" cleaned it")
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
	ID     int64  `json:"id"`
	File   string `json:"file"`
	Type   string `json:"type"`
	Status string `json:"status"`
}

// how long to wait for ImunifyAV's cleanup before quarantining what it left
var cleanupWait = 90 * time.Second

// imunifyCleanup asks ImunifyAV to clean the detected files and returns the ones it did clean
func imunifyCleanup(paths []string, found map[string]imunifyEntry) map[string]bool {
	args := []string{"malware", "malicious", "cleanup"}
	for _, p := range paths {
		if e, ok := found[p]; ok && e.Status == "found" {
			args = append(args, strconv.FormatInt(e.ID, 10))
		}
	}
	cleaned := map[string]bool{}
	if len(args) == 3 {
		return cleaned
	}
	// a license with cleanup doesn't mean ImunifyAV runs it after an on-demand scan, so ask for it
	sh.C("imunify-antivirus", args...).Timeout(time.Minute).Quiet().Run()
	for end := time.Now().Add(cleanupWait); ; time.Sleep(3 * time.Second) {
		busy := false
		now := imunifyFound()
		for _, p := range paths {
			switch now[p].Status {
			case "cleanup_done", "cleanup_removed":
				cleaned[p] = true
			case "found", "cleanup_pending", "cleanup_started":
				busy = true
			}
		}
		if !busy || time.Now().After(end) {
			return cleaned
		}
	}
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

// ImunifyHits is called by the ImunifyAV notify hook for a finished real-time scan that found something
func ImunifyHits(paths []string) {
	action := loadConfig().onDetect
	found := imunifyFound()
	// with a license that cleans, ImunifyAV cleans first and whatever it couldn't still goes to quarantine
	var cleaned map[string]bool
	if action == "quarantine" && imunifyCleans(imunifyLicense()) {
		cleaned = imunifyCleanup(paths, found)
	}
	hits := make([]hit, len(paths))
	for i, p := range paths {
		hits[i] = hit{p, "ImunifyAV detection"}
		if e, ok := found[p]; ok && e.Type != "" {
			hits[i].sig = e.Type
		}
	}
	out := handleCleaned(hits, "imunify", action, cleaned)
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
	report(out, "imunify")
}

var scannerLabel = map[string]string{"imunify": "ImunifyAV", "clamav": "ClamAV", "maldet": "maldet"}
