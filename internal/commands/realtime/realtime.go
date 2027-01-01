// ##############################################################################
// Script Name: internal/commands/realtime/realtime.go
// Description: Real-time malware scanning: the command, its settings and the service loop.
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
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/sh"
)

const usageLine = "opencli malware-realtime <status [--json]|enable [--scanner=<name>] [--action=<name>]|disable|scanner <auto|imunify|clamav|maldet>|action <quarantine|notify>|exclude <list|add <folder>|remove <folder>>|notify-user <yes|no>>"

func init() {
	cli.Register(&cli.Command{
		Name:  "malware-realtime",
		Desc:  "Scan website files for malware the moment they are uploaded or changed.",
		Usage: usageLine,
		Run:   run,
	})
}

var stateFile = runDir + "/state.json"

// deferredFile has the slow lane while the service is stopped
func deferredFile() string { return stateDir + "/deferred.json" }

// retryFile has the files waiting for another try while the service is stopped
func retryFile() string { return stateDir + "/retry.json" }

// pendingFile keeps changed files that weren't scanned yet when the daemon stopped
func pendingFile() string { return stateDir + "/pending.json" }

const (
	cfgFile  = "/etc/openpanel/openadmin/config/realtime_scan.ini"
	unitName = "openpanel-realtime-scan"
	unitFile = "/etc/systemd/system/" + unitName + ".service"
	// how often a scanner that failed is tried again, and how many times one batch is retried
	retryWait = 30 * time.Second
)

type config struct {
	scanner  string
	onDetect string
	ext      extSet
	delay    time.Duration
	excludes []string
	// accounts get their own detection email unless notify_user=no, opencli#284
	notifyUser bool
}

func loadConfig() config {
	c := config{scanner: conf.Get(cfgFile, "scanner"), onDetect: conf.Get(cfgFile, "on_detect")}
	if c.scanner == "" {
		c.scanner = "auto"
	}
	if c.onDetect != "notify" {
		c.onDetect = "quarantine"
	}
	list := conf.Get(cfgFile, "extensions")
	if list == "" {
		list = defaultExtensions
	}
	c.ext = parseExtensions(list)
	secs, _ := strconv.Atoi(conf.Get(cfgFile, "delay"))
	if secs < 1 || secs > 60 {
		secs = 2
	}
	c.delay = time.Duration(secs) * time.Second
	// no key at all means the defaults, an empty one means nothing is excluded
	list, ok := conf.Raw(cfgFile, "excludes")
	if !ok {
		list = defaultExcludes
	}
	c.excludes = parseExcludes(list)
	c.notifyUser = notifyUserOn()
	return c
}

// read every call since the ImunifyAV hook sends digests from its own process
func notifyUserOn() bool { return conf.Get(cfgFile, "notify_user") != "no" }

func saveKey(key, value string) error {
	lines := conf.Lines(cfgFile)
	done := false
	for i, l := range lines {
		if strings.HasPrefix(l, key+"=") {
			lines[i], done = key+"="+value, true
		}
	}
	if !done {
		lines = append(lines, key+"="+value)
	}
	return os.WriteFile(cfgFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

func validScanner(n string) bool {
	return n == "auto" || scannerByName(n) != nil
}

func validAction(n string) bool { return n == "quarantine" || n == "notify" }

func run(args []string) int {
	switch cli.Arg(args, 0) {
	case "status":
		return status(cli.HasFlag(args, "--json"))
	case "enable":
		return enable(args[1:])
	case "disable":
		return disable()
	case "scanner":
		return setScanner(cli.Arg(args, 1))
	case "action":
		return setAction(cli.Arg(args, 1))
	case "exclude":
		return exclude(cli.Arg(args, 1), cli.Arg(args, 2), cli.HasFlag(args, "--json"))
	case "notify-user":
		return setNotifyUser(cli.Arg(args, 1))
	case "run":
		return daemon()
	}
	fmt.Println("Usage: " + usageLine)
	return 1
}

func active() bool { return sh.C("systemctl", "is-active", "--quiet", unitName).Quiet().OK() }

func restartIfActive() {
	if active() {
		sh.C("systemctl", "restart", unitName).Run()
	}
}

func setScanner(name string) int {
	if !validScanner(name) {
		fmt.Println("Usage: opencli malware-realtime scanner <auto|" + strings.Join(scannerNames, "|") + ">")
		return 1
	}
	if _, err := pickScanner(name); err != nil {
		fmt.Println("ERROR: " + err.Error())
		return 1
	}
	if err := saveKey("scanner", name); err != nil {
		fmt.Println("ERROR: " + err.Error())
		return 1
	}
	restartIfActive()
	fmt.Println("Real-time scanner set to " + name + ".")
	return 0
}

func setAction(name string) int {
	if !validAction(name) {
		fmt.Println("Usage: opencli malware-realtime action <quarantine|notify>")
		return 1
	}
	if err := saveKey("on_detect", name); err != nil {
		fmt.Println("ERROR: " + err.Error())
		return 1
	}
	restartIfActive()
	if name == "quarantine" {
		fmt.Println("Detected files will be moved to quarantine.")
	} else {
		fmt.Println("Detected files will be reported and left in place.")
	}
	return 0
}

// setNotifyUser turns the account's own detection emails on or off, the admin one is realtime_scan in notifications.ini
func setNotifyUser(v string) int {
	if v != "yes" && v != "no" {
		fmt.Println("Usage: opencli malware-realtime notify-user <yes|no>")
		return 1
	}
	if err := saveKey("notify_user", v); err != nil {
		fmt.Println("ERROR: " + err.Error())
		return 1
	}
	if v == "yes" {
		fmt.Println("Accounts will get an email when real-time scanning finds malware in their files.")
	} else {
		fmt.Println("Accounts will no longer get an email when real-time scanning finds malware, the admin notification is not changed.")
	}
	return 0
}

func exclude(op, folder string, asJSON bool) int {
	usage := "Usage: opencli malware-realtime exclude <list [--json]|add <folder>|remove <folder>>"
	list := loadConfig().excludes
	switch op {
	case "list":
		if asJSON {
			if list == nil {
				list = []string{}
			}
			b, _ := json.MarshalIndent(map[string]any{"excludes": list, "rescan_minutes": int(slowEvery.Minutes())}, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		if len(list) == 0 {
			fmt.Println("No folders are excluded, every change is scanned right away.")
			return 0
		}
		fmt.Printf("Changes in these folders are scanned once every %d minutes instead of right away:\n", int(slowEvery.Minutes()))
		for _, x := range list {
			fmt.Println("  " + x)
		}
		return 0
	case "add", "remove":
		x := cleanExclude(folder)
		if x == "" {
			fmt.Println(usage)
			return 1
		}
		has := slices.Contains(list, x)
		if op == "add" && has {
			fmt.Println(x + " is already excluded.")
			return 0
		}
		if op == "remove" && !has {
			fmt.Println("ERROR: " + x + " is not in the list, see: opencli malware-realtime exclude list")
			return 1
		}
		if op == "add" {
			list = append(list, x)
		} else {
			list = slices.DeleteFunc(list, func(s string) bool { return s == x })
		}
		if err := saveKey("excludes", strings.Join(list, ",")); err != nil {
			fmt.Println("ERROR: " + err.Error())
			return 1
		}
		restartIfActive()
		if op == "add" {
			fmt.Printf("Changes in %s folders are now scanned once every %d minutes instead of right away.\n", x, int(slowEvery.Minutes()))
		} else {
			fmt.Println("Changes in " + x + " folders are scanned right away again.")
		}
		return 0
	}
	fmt.Println(usage)
	return 1
}

// quarantineGlob is every account's quarantine folder, in ImunifyAV's ignore list format
const quarantineGlob = "/home/*/docker-data/volumes/*_html_data/_data/.quarantine"

// ignoreQuarantine keeps ImunifyAV's own scans out of the quarantine folders, or every manual and scheduled scan reports those files again
func ignoreQuarantine() {
	if !sh.Has("imunify-antivirus") {
		return
	}
	out, _ := sh.C("imunify-antivirus", "malware", "ignore", "list", "--json", "--limit", "1000").Timeout(time.Minute).NoErr().Out()
	if strings.Contains(out, `"`+quarantineGlob+`"`) {
		return
	}
	if sh.C("imunify-antivirus", "malware", "ignore", "add", quarantineGlob).Timeout(time.Minute).Quiet().Run() != nil {
		fmt.Println("WARNING: couldn't add " + quarantineGlob + " to ImunifyAV's ignore list, its scans will report quarantined files.")
	}
}

func enable(args []string) int {
	if v, ok := cli.Value(args, "--scanner="); ok {
		if !validScanner(v) {
			fmt.Println("ERROR: unknown scanner " + v + ", use one of: auto, " + strings.Join(scannerNames, ", "))
			return 1
		}
		saveKey("scanner", v)
	}
	if v, ok := cli.Value(args, "--action="); ok {
		if !validAction(v) {
			fmt.Println("ERROR: unknown action " + v + ", use quarantine or notify")
			return 1
		}
		saveKey("on_detect", v)
	}
	c := loadConfig()
	s, err := pickScanner(c.scanner)
	if err != nil {
		fmt.Println("ERROR: " + err.Error())
		return 1
	}
	// fail here with a clear message instead of a service that keeps restarting
	w, err := newWatcher(c.ext)
	if err != nil {
		fmt.Println("ERROR: " + err.Error())
		return 1
	}
	w.close()
	ignoreQuarantine()

	os.WriteFile(unitFile, []byte(`[Unit]
Description=OpenPanel real-time malware scanning
After=network-online.target

[Service]
ExecStart=`+sh.Self()+` malware-realtime run
Restart=always
RestartSec=10
RuntimeDirectory=openpanel-realtime-scan
RuntimeDirectoryPreserve=yes

[Install]
WantedBy=multi-user.target
`), 0o644)
	sh.C("systemctl", "daemon-reload").Run()
	if sh.C("systemctl", "enable", "--now", unitName).Quiet().Run() != nil {
		fmt.Println("ERROR: the " + unitName + " service didn't start, check: journalctl -u " + unitName)
		return 1
	}
	sh.C("systemctl", "restart", unitName).Quiet().Run()
	fmt.Println("Real-time malware scanning is on, using " + scannerLabel[s.name()] + ".")
	fmt.Println(actionNote(s.name(), c.onDetect, ""))
	return 0
}

// actionNote says in one line what happens to a detected file
func actionNote(scannerName, onDetect, license string) string {
	if scannerName == "imunify" && onDetect == "quarantine" {
		if license == "" {
			license = imunifyLicense()
		}
		if imunifyCleans(license) {
			return "ImunifyAV cleans detected files (license: " + license + "), files it can't clean are moved to the account's quarantine."
		}
	}
	if onDetect == "quarantine" {
		return "Detected files are moved to the account's quarantine."
	}
	return "Detected files are reported and left in place."
}

func disable() int {
	sh.C("systemctl", "disable", "--now", unitName).Quiet().Run()
	os.Remove(unitFile)
	sh.C("systemctl", "daemon-reload").Run()
	os.Remove(stateFile)
	fmt.Println("Real-time malware scanning is off.")
	return 0
}

type state struct {
	PID         int    `json:"pid"`
	Started     string `json:"started"`
	Scanner     string `json:"scanner"`
	Events      int64  `json:"events"`
	Matched     int64  `json:"matched"`
	Scanned     int64  `json:"scanned"`
	Batches     int64  `json:"batches"`
	Detections  int64  `json:"detections"`
	Quarantined int64  `json:"quarantined"`
	Pending     int    `json:"pending"`
	Deferred    int    `json:"deferred"`
	Retrying    int    `json:"retrying"`
	GaveUp      int64  `json:"gave_up"`
	Overflows   int64  `json:"overflows"`
	LastScan    string `json:"last_scan"`
	LastError   string `json:"last_error"`
}

func (s *state) save() {
	b, _ := json.Marshal(s)
	tmp := stateFile + ".tmp"
	if os.WriteFile(tmp, append(b, '\n'), 0o644) == nil {
		os.Rename(tmp, stateFile)
	}
}

type scannerInfo struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

type statusOut struct {
	Enabled        bool          `json:"enabled"`
	Configured     string        `json:"configured_scanner"`
	Scanner        string        `json:"scanner"`
	OnDetect       string        `json:"on_detect"`
	NotifyUser     bool          `json:"notify_user"`
	ImunifyLicense string        `json:"imunify_license,omitempty"`
	Note           string        `json:"note"`
	Scanners       []scannerInfo `json:"scanners"`
	Excludes       []string      `json:"excludes"`
	State          *state        `json:"state,omitempty"`
	LastDetection  any           `json:"last_detection,omitempty"`
}

func status(asJSON bool) int {
	c := loadConfig()
	out := statusOut{Enabled: active(), Configured: c.scanner, OnDetect: c.onDetect, NotifyUser: c.notifyUser, Excludes: c.excludes}
	if out.Excludes == nil {
		out.Excludes = []string{}
	}
	for _, n := range scannerNames {
		info := scannerInfo{Name: n, Available: true}
		if err := scannerByName(n).ready(); err != nil {
			info.Available, info.Reason = false, err.Error()
		}
		out.Scanners = append(out.Scanners, info)
	}
	if out.Scanners[0].Available {
		out.ImunifyLicense = imunifyLicense()
	}
	if s, err := pickScannerFrom(c.scanner, out.Scanners); err == nil {
		out.Scanner = s
		out.Note = actionNote(s, c.onDetect, out.ImunifyLicense)
	} else {
		out.Note = err.Error()
	}
	if out.Enabled {
		var st state
		if json.Unmarshal([]byte(conf.Read(stateFile)), &st) == nil && st.PID != 0 {
			out.State = &st
		}
	}
	if lines := conf.Lines(hitLog); len(lines) > 0 {
		var last map[string]any
		if json.Unmarshal([]byte(lines[len(lines)-1]), &last) == nil {
			out.LastDetection = last
		}
		// ImunifyAV detections come in through its notify hook, so the counts are taken from the log
		if st := out.State; st != nil {
			st.Detections, st.Quarantined = 0, 0
			for _, l := range lines {
				var d struct{ Time, Action string }
				if json.Unmarshal([]byte(l), &d) == nil && d.Time >= st.Started {
					st.Detections++
					if d.Action == "quarantined" {
						st.Quarantined++
					}
				}
			}
		}
	}
	if asJSON {
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	onOff := "off"
	if out.Enabled {
		onOff = "on"
	}
	fmt.Println("Real-time malware scanning: " + onOff)
	if out.Scanner != "" {
		line := "Scanner: " + scannerLabel[out.Scanner]
		if c.scanner == "auto" {
			line += " (picked automatically)"
		}
		fmt.Println(line)
	} else {
		fmt.Println("Scanner: none (" + out.Note + ")")
	}
	if out.ImunifyLicense != "" {
		fmt.Println("ImunifyAV license: " + out.ImunifyLicense)
	}
	if out.Scanner != "" {
		fmt.Println("On detection: " + out.Note)
	}
	if c.notifyUser {
		fmt.Println("Account emails: on")
	} else {
		fmt.Println("Account emails: off")
	}
	if len(c.excludes) > 0 {
		fmt.Printf("Excluded folders (scanned every %d minutes): %s\n", int(slowEvery.Minutes()), strings.Join(c.excludes, ", "))
	}
	fmt.Println("Available scanners:")
	for _, s := range out.Scanners {
		if s.Available {
			fmt.Printf("  %-8s yes\n", s.Name)
		} else {
			fmt.Printf("  %-8s no (%s)\n", s.Name, s.Reason)
		}
	}
	if st := out.State; st != nil {
		fmt.Printf("Since %s: %d file changes seen, %d matched, %d scanned, %d detections, %d quarantined\n", st.Started, st.Events, st.Matched, st.Scanned, st.Detections, st.Quarantined)
		if st.Deferred > 0 {
			fmt.Printf("Waiting in excluded folders: %d files\n", st.Deferred)
		}
		if st.Retrying > 0 {
			fmt.Printf("Waiting for another try after a failed scan: %d files\n", st.Retrying)
		}
		if st.GaveUp > 0 {
			fmt.Printf("Not scanned, given up after 24 hours of failed scans: %d files\n", st.GaveUp)
		}
		if st.LastError != "" {
			fmt.Println("Last error: " + st.LastError)
		}
	}
	if d, ok := out.LastDetection.(map[string]any); ok {
		fmt.Printf("Last detection: %v %v %v (%v, %v)\n", d["time"], d["user"], d["path"], d["signature"], d["action"])
	}
	return 0
}

// pickScannerFrom is pickScanner over readiness that was already checked
func pickScannerFrom(want string, infos []scannerInfo) (string, error) {
	for _, i := range infos {
		if (want == "auto" || want == i.Name) && i.Available {
			return i.Name, nil
		}
		if want == i.Name {
			return "", fmt.Errorf("%s", i.Reason)
		}
	}
	return "", fmt.Errorf("no scanner is available")
}

// daemon is what the systemd unit runs
func daemon() int {
	c := loadConfig()
	os.MkdirAll(runDir, 0o700)
	w, err := inheritedWatcher(c.ext), error(nil)
	if w == nil {
		w, err = newWatcher(c.ext)
	}
	if err != nil {
		cli.Errf("ERROR: %v", err)
		return 1
	}
	p := newPending(c.delay)
	p.load(pendingFile(), time.Now())
	// files in excluded folders, each one scanned once slowEvery after its first change
	slow := newPendingFor(slowEvery, slowEvery)
	excludes = c.excludes
	if n := slow.load(deferredFile(), time.Now()); n > 0 {
		fmt.Printf("Picked up %d files from excluded folders that were waiting before the restart.\n", n)
	}
	retry := newRetries()
	works := false
	if n := retry.load(retryFile(), time.Now()); n > 0 {
		fmt.Printf("Picked up %d files whose scan failed before the restart.\n", n)
	}
	stop := func() {
		p.save(pendingFile())
		slow.save(deferredFile())
		retry.save(retryFile())
	}
	var matched atomic.Int64
	go func() {
		err := w.run(func(path string, dir bool) {
			matched.Add(1)
			// a folder moved in is scanned right away wherever it lands, only file writes are slowed down
			if !dir && inExcludedFolder(path) {
				slow.add(path, false, time.Now())
				return
			}
			p.add(path, dir, time.Now())
		})
		cli.Errf("ERROR: %v", err)
		os.Exit(1)
	}()

	// notifications being sent, a switch to a new version waits for them
	var sending atomic.Int64
	send := func(fn func()) {
		sending.Add(1)
		go func() {
			defer sending.Add(-1)
			fn()
		}()
	}

	st := &state{PID: os.Getpid(), Started: stamp()}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)

	// ready before the first upload, loading the signatures takes a while
	go func() {
		if s, err := pickScanner(c.scanner); err == nil && s.name() == "clamav" {
			if err := holdClamav(); err != nil {
				fmt.Println("ERROR: " + err.Error())
			}
		}
	}()

	var cur scanner
	var picked time.Time
	lastSave, lastFlush := time.Time{}, time.Now()
	fmt.Println("Watching the html volumes under " + homeBase + " for changed files.")
	for {
		select {
		case <-sig:
			stop()
			return 0
		case <-time.After(500 * time.Millisecond):
		}
		if sh.Replaced() && sending.Load() == 0 {
			w.switchBinary(func() {
				stop()
				st.Events, st.Matched = w.events.Load(), matched.Load()
				st.save()
			})
		}
		st.Events, st.Matched, st.Overflows, st.Pending, st.Deferred, st.Retrying = w.events.Load(), matched.Load(), w.overflow.Load(), p.size(), slow.size(), retry.size()
		if time.Since(lastSave) > 5*time.Second {
			st.save()
			lastSave = time.Now()
		}
		if time.Since(lastFlush) > 15*time.Second {
			lastFlush = time.Now()
			send(flushDigest)
		}
		retried := retry.due(time.Now())
		batch := existing(append(append(p.due(time.Now()), slow.due(time.Now())...), retried...))
		// a file deleted while it waited for a retry has nothing left to scan
		retry.done(gone(retried, batch))
		if len(batch) == 0 {
			continue
		}
		// picked again now and then so auto follows a scanner that was installed or went away
		if cur == nil || time.Since(picked) > 10*time.Minute {
			if cur, err = pickScanner(c.scanner); err != nil {
				cur = nil
			}
			if cur == nil || cur.name() != "clamav" {
				dropClamav()
			}
			picked = time.Now()
		}
		var hits []hit
		n := 0
		if cur != nil {
			st.Scanner = cur.name()
			var stopped bool
			if hits, n, stopped, err = scanUnlessStopped(cur, batch, c.ext, sig); stopped {
				p.putBack(batch, time.Now())
				stop()
				return 0
			}
		}
		if err != nil {
			st.LastError = stamp() + " " + err.Error()
			fmt.Println("ERROR: " + err.Error())
			cur, works = nil, false
			// deleted during the scan, there is nothing to try again
			gaveUp := retry.failed(existing(batch), time.Now())
			retry.dropGone()
			for _, path := range gaveUp {
				logUnscanned(path, st.Scanner, err)
			}
			st.GaveUp += int64(len(gaveUp))
			st.Retrying = retry.size()
			if ErrorDue() {
				scanErr, waiting := err, st.Retrying
				send(func() { scanFailed(scanErr, waiting, len(gaveUp)) })
			}
			st.save()
			select {
			case <-sig:
				stop()
				return 0
			case <-time.After(retryWait):
			}
			continue
		}
		retry.done(batch)
		if !works {
			works = true
			send(scanWorks)
		}
		st.Retrying = retry.size()
		st.Batches++
		st.Scanned += int64(n)
		st.LastScan = stamp()
		if len(hits) > 0 {
			out := handle(hits, cur.name(), c.onDetect)
			for _, o := range out {
				what := "found"
				if o.quarantined {
					what = "quarantined"
				} else if o.removed {
					what = "removed by " + cur.name()
				}
				fmt.Printf("%s: %s (%s)\n", what, o.path, o.sig)
			}
			st.Detections += int64(len(out))
			st.Quarantined += int64(countQuarantined(out))
			// in the background, the notification and emails take a few seconds and the next scan shouldn't wait for them
			name := cur.name()
			send(func() { report(out, name) })
		}
		st.save()
		lastSave = time.Now()
	}
}

// scanUnlessStopped returns early when the service is stopped, starting ClamAV or a big scan can take longer than systemd waits
func scanUnlessStopped(s scanner, batch []target, ext extSet, sig <-chan os.Signal) (hits []hit, n int, stopped bool, err error) {
	type result struct {
		hits []hit
		n    int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		h, n, err := s.scan(batch, ext)
		done <- result{h, n, err}
	}()
	select {
	case r := <-done:
		return r.hits, r.n, false, r.err
	case <-sig:
		return nil, 0, true, nil
	}
}

// switchBinary continues as the opencli that's on disk now, same pid and same fanotify queue so no change is missed, only returns when that isn't possible
func (w *watcher) switchBinary(save func()) {
	bin := sh.Self()
	if st, err := os.Stat(bin); err != nil || !st.Mode().IsRegular() {
		return
	}
	// the reader waits here, changes from now on stay in the queue
	w.mu.Lock()
	save()
	fmt.Println("opencli was updated, continuing with the new version.")
	syscall.Syscall(syscall.SYS_FCNTL, uintptr(w.fd), syscall.F_SETFD, 0)
	err := syscall.Exec(bin, os.Args, append(os.Environ(), watchFDEnv+"="+strconv.Itoa(w.fd)))
	// systemd starts the new version, what was waiting is saved
	cli.Errf("ERROR: can't continue with the new version: %v", err)
	os.Exit(1)
}

// gone is what of in isn't in batch any more
func gone(in, batch []target) []target {
	kept := map[string]bool{}
	for _, t := range batch {
		kept[t.path] = true
	}
	var out []target
	for _, t := range in {
		if !kept[t.path] {
			out = append(out, t)
		}
	}
	return out
}

// existing drops targets that were deleted again before their scan
func existing(in []target) []target {
	var out []target
	for _, t := range in {
		if st, err := os.Lstat(t.path); err == nil && (st.Mode().IsRegular() || st.IsDir()) {
			out = append(out, target{t.path, st.IsDir()})
		}
	}
	return out
}
