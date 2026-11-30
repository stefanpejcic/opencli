// ##############################################################################
// Script Name: internal/commands/realtime/realtime.go
// Description: Real-time malware scanning: the command, its settings and the service loop.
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
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/sh"
)

const usageLine = "opencli malware-realtime <status [--json]|enable [--scanner=<name>] [--action=<name>]|disable|scanner <auto|imunify|clamav|maldet>|action <quarantine|notify>>"

func init() {
	cli.Register(&cli.Command{
		Name:  "malware-realtime",
		Desc:  "Scan website files for malware the moment they are uploaded or changed.",
		Usage: usageLine,
		Run:   run,
	})
}

var stateFile = runDir + "/state.json"

const (
	cfgFile  = "/etc/openpanel/openadmin/config/realtime_scan.ini"
	unitName = "openpanel-realtime-scan"
	unitFile = "/etc/systemd/system/" + unitName + ".service"
	// how often a scanner that failed is tried again, and how many times one batch is retried
	retryWait = 30 * time.Second
	maxTries  = 3
)

type config struct {
	scanner  string
	onDetect string
	ext      extSet
	delay    time.Duration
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
	return c
}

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
	if scannerName == "imunify" {
		if license == "" {
			license = imunifyLicense()
		}
		if imunifyCleans(license) {
			return "ImunifyAV cleans detected files itself (license: " + license + ")."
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
	ImunifyLicense string        `json:"imunify_license,omitempty"`
	Note           string        `json:"note"`
	Scanners       []scannerInfo `json:"scanners"`
	State          *state        `json:"state,omitempty"`
	LastDetection  any           `json:"last_detection,omitempty"`
}

func status(asJSON bool) int {
	c := loadConfig()
	out := statusOut{Enabled: active(), Configured: c.scanner, OnDetect: c.onDetect}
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
	w, err := newWatcher(c.ext)
	if err != nil {
		cli.Errf("ERROR: %v", err)
		return 1
	}
	p := newPending(c.delay)
	var matched atomic.Int64
	go func() {
		err := w.run(func(path string, dir bool) {
			matched.Add(1)
			p.add(path, dir, time.Now())
		})
		cli.Errf("ERROR: %v", err)
		os.Exit(1)
	}()

	st := &state{PID: os.Getpid(), Started: stamp()}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)

	var cur scanner
	var picked time.Time
	tries := map[string]int{}
	lastSave, lastFlush := time.Time{}, time.Now()
	fmt.Println("Watching the html volumes under " + homeBase + " for changed files.")
	for {
		select {
		case <-sig:
			return 0
		case <-time.After(500 * time.Millisecond):
		}
		st.Events, st.Matched, st.Overflows, st.Pending = w.events.Load(), matched.Load(), w.overflow.Load(), p.size()
		if time.Since(lastSave) > 5*time.Second {
			st.save()
			lastSave = time.Now()
		}
		if time.Since(lastFlush) > 15*time.Second {
			lastFlush = time.Now()
			go flushDigest()
		}
		batch := existing(p.due(time.Now()))
		if len(batch) == 0 {
			continue
		}
		// picked again now and then so auto follows a scanner that was installed or went away
		if cur == nil || time.Since(picked) > 10*time.Minute {
			if cur, err = pickScanner(c.scanner); err != nil {
				cur = nil
			}
			picked = time.Now()
		}
		var hits []hit
		n := 0
		if cur != nil {
			st.Scanner = cur.name()
			hits, n, err = cur.scan(batch, c.ext)
		}
		if err != nil {
			st.LastError = stamp() + " " + err.Error()
			fmt.Println("ERROR: " + err.Error())
			cur = nil
			for _, t := range batch {
				if tries[t.path]++; tries[t.path] < maxTries {
					p.add(t.path, t.dir, time.Now())
				} else {
					delete(tries, t.path)
				}
			}
			st.save()
			select {
			case <-sig:
				return 0
			case <-time.After(retryWait):
			}
			continue
		}
		for _, t := range batch {
			delete(tries, t.path)
		}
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
			go report(out, cur.name())
		}
		st.save()
		lastSave = time.Now()
	}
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
