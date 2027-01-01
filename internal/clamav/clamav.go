// ##############################################################################
// Script Name: internal/clamav/clamav.go
// Description: Starts the clamav container when a scan needs it and stops it once nothing used it for a while
// Usage: used by files-malware_scan, malware-realtime, panel-svc, sentinel and clamav
// Author: Stefan Pejcic
// Created: 31.12.2026
// Last Modified: 31.12.2026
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

package clamav

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/notify"
	"opencli/internal/podman"
	"opencli/internal/sh"
)

const (
	Container = "clamav"
	timerUnit = "openpanel-clamav-idle"
	// first start downloads every signature before clamd answers, later ones only load them
	readyWait      = 5 * time.Minute
	firstReadyWait = 20 * time.Minute
	failTitle      = "ClamAV doesn't start"
)

var (
	// every scan holds useLock shared, whoever stops the container takes it exclusively. The kernel drops it when a scan crashes
	useLock = "/run/opencli-clamav.lock"
	// one starter at a time, the others wait for it and then find clamd running
	startLock = "/run/opencli-clamav-start.lock"
	// when freshclam last ran while clamd was stopped
	sigStamp    = "/run/opencli-clamav-signatures"
	envFile     = "/root/.env"
	composeFile = "/root/docker-compose.yml"
)

// what Acquire is busy with, the panel translates these
const (
	StepImage      = "image"
	StepSignatures = "signatures"
	StepStart      = "start"
	StepLoad       = "load"
)

// StepText is the line for people
var StepText = map[string]string{
	StepImage:      "Downloading ClamAV, this is only needed once...",
	StepSignatures: "Updating malware signatures...",
	StepStart:      "Starting ClamAV, it only runs while files are scanned...",
	StepLoad:       "Loading malware signatures...",
}

// IdleMinutes is how long ClamAV stays up after the last scan, CLAMAV_IDLE_STOP=0 in /root/.env keeps it running all the time
func IdleMinutes() int { return idleMinutes(conf.Env(envFile, "CLAMAV_IDLE_STOP")) }

func idleMinutes(v string) int {
	v = strings.TrimSpace(conf.StripQuotes(v))
	// the update to 2.2.0 adds it, panels before that can't start a stopped ClamAV
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 10
	}
	return n
}

func OnDemand() bool { return IdleMinutes() > 0 }

type box struct {
	exists, running  bool
	policy, image    string
	created, started time.Time
}

func parseBox(out string) box {
	f := strings.Split(strings.TrimSpace(out), "|")
	if len(f) != 5 {
		return box{}
	}
	unix := func(s string) time.Time {
		n, _ := strconv.ParseInt(s, 10, 64)
		return time.Unix(n, 0)
	}
	return box{exists: true, running: f[0] == "true", policy: f[1], image: f[2], created: unix(f[3]), started: unix(f[4])}
}

// swapped in tests
var inspect = func() box {
	return parseBox(sh.C("podman", "inspect", "--type", "container", Container, "--format",
		"{{.State.Running}}|{{.HostConfig.RestartPolicy.Name}}|{{.Image}}|{{.Created.Unix}}|{{.State.StartedAt.Unix}}").Timeout(20 * time.Second).NoErr().Str())
}

// Running tells if the container is up right now
func Running() bool { return inspect().running }

// Available is nil when a scan can count on ClamAV, running or not
func Available() error { return available(inspect(), conf.ModuleEnabled("malware_scan")) }

func available(b box, module bool) error {
	switch {
	case b.exists && !b.running && b.policy == "no":
		return errors.New("ClamAV is turned off on this server (restart policy no)")
	case !b.exists && !module:
		return errors.New("ClamAV is not enabled on this server")
	}
	return nil
}

// Resting is true when ClamAV is stopped because nothing needs it, sentinel leaves it alone then
func Resting() bool { return OnDemand() && !inUse() && Available() == nil && !Running() }

func open(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
}

func flock(f *os.File, how int) error {
	for {
		if err := syscall.Flock(int(f.Fd()), how); err != syscall.EINTR {
			return err
		}
	}
}

func inUse() bool {
	f, err := open(useLock)
	if err != nil {
		return false
	}
	defer f.Close()
	return flock(f, syscall.LOCK_EX|syscall.LOCK_NB) != nil
}

func touch(path string) {
	now := time.Now()
	_ = os.Chtimes(path, now, now)
}

func modTime(path string) time.Time {
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// Acquire starts ClamAV if it isn't running, waits until clamd answers and keeps it up until release is called. step can be nil
func Acquire(step func(string)) (release func(), err error) {
	if step == nil {
		step = func(string) {}
	}
	if err := Available(); err != nil {
		return nil, err
	}
	f, err := open(useLock)
	if err != nil {
		return nil, err
	}
	// waits while it's being stopped
	if err := flock(f, syscall.LOCK_SH); err != nil {
		f.Close()
		return nil, err
	}
	touch(useLock)
	armTimer()
	if err := ensure(step); err != nil {
		f.Close()
		if !notify.IsUnread(failTitle) {
			sh.Opencli("sentinel", "--action=clamav", "--title="+failTitle, "--message=A malware scan couldn't run: "+err.Error()+". Check with: podman logs clamav", "--severity=warning").Quiet().Run()
		}
		return nil, err
	}
	notify.Resolve(failTitle, false)
	return func() {
		touch(useLock)
		f.Close()
	}, nil
}

// swapped in tests
var answers = func() bool {
	return sh.C("podman", "--events-backend=none", "exec", Container, "clamdscan", "--ping", "1").Timeout(15 * time.Second).Quiet().OK()
}

// a killed clamd stays as a zombie, nothing in the container collects it
const clamdCheck = `for p in $(pidof clamd); do grep -q '^State:.*Z' /proc/$p/status || exit 0; done; ! ls /var/lib/clamav/bytecode.c*`

// also true while the first download runs, clamd starts after it
func clamdAlive() bool {
	return sh.C("podman", "--events-backend=none", "exec", Container, "sh", "-c", clamdCheck).Timeout(15 * time.Second).Quiet().OK()
}

// Answers tells if clamd takes scans, the container alone says nothing about that
func Answers() bool { return answers() }

func ensure(step func(string)) error {
	if inspect().running && answers() {
		return nil
	}
	l, err := open(startLock)
	if err != nil {
		return err
	}
	defer l.Close()
	if flock(l, syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		// another scan is starting it already
		step(StepStart)
		if err := flock(l, syscall.LOCK_EX); err != nil {
			return err
		}
	}
	b := inspect()
	if b.running && answers() {
		return nil
	}
	first := !b.exists
	// the container stays up when clamd in it was killed, e.g. by the OOM killer. A busy or loading one still has its process
	if b.running && time.Since(b.started) > time.Minute && !clamdAlive() {
		if sh.C("podman", "stop", "-t", "10", Container).Timeout(time.Minute).Quiet().Run() == nil {
			b = inspect()
		}
	}
	if !b.running {
		if err := start(b, step); err != nil {
			return err
		}
		if b = inspect(); !b.running {
			return errors.New("the clamav container didn't start")
		}
	}
	step(StepLoad)
	wait := readyWait
	if first || time.Since(signatures()) > 365*24*time.Hour {
		wait = firstReadyWait
	}
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(time.Second) {
		if answers() {
			return nil
		}
		if !inspect().running {
			return errors.New("the clamav container stopped while it was starting, check that the server has enough free memory")
		}
	}
	return fmt.Errorf("clamd didn't answer in %d minutes", int(wait.Minutes()))
}

func start(b box, step func(string)) error {
	// podman keeps a container it starts inside the systemd unit we run in and it would be killed together with it
	os.Unsetenv("INVOCATION_ID")
	os.Unsetenv("NOTIFY_SOCKET")
	dropDependency()
	img := image()
	if img != "" && !sh.OK("podman", "image", "exists", img) {
		step(StepImage)
		// podman-compose exits with 0 when the pull fails
		if out, err := sh.C("podman", "pull", "-q", img).Combined(); err != nil {
			lines := strings.Split(strings.TrimSpace(out), "\n")
			return errors.New("the ClamAV image couldn't be downloaded: " + lines[len(lines)-1])
		}
	}
	if b.exists {
		refreshSignatures(b, step)
	}
	step(StepStart)
	old := ""
	// it's started as it is unless the limits or the image changed since it was made
	if b.exists && outdated(b, img) {
		if sh.C("podman", "rm", "-f", Container).Timeout(time.Minute).Quiet().Run() == nil {
			old = b.image
		}
	}
	if !podman.EnsureRunning(Container, filepath.Dir(composeFile), Container, 180) {
		return errors.New("the clamav container didn't start")
	}
	if old != "" && inspect().image != old {
		// refused while something else still uses it
		sh.Quiet("podman", "rmi", old)
	}
	return nil
}

func outdated(b box, img string) bool {
	if modTime(envFile).After(b.created) || modTime(composeFile).After(b.created) {
		return true
	}
	id := sh.C("podman", "image", "inspect", img, "--format", "{{.Id}}").Timeout(20 * time.Second).NoErr().Str()
	return id != "" && id != b.image
}

var imageRe = regexp.MustCompile(`(?m)^\s*image:\s*["']?((?:docker\.io/)?clamav/clamav:[^"'\s]+)`)

// image is what the compose file names, with the version from .env
func image() string {
	m := imageRe.FindStringSubmatch(conf.Read(composeFile))
	if m == nil {
		return ""
	}
	v := conf.StripQuotes(conf.Env(envFile, "CLAMAV_VERSION"))
	if v == "" {
		v = "latest"
	}
	img := regexp.MustCompile(`\$\{CLAMAV_VERSION[^}]*\}`).ReplaceAllString(m[1], v)
	if !strings.HasPrefix(img, "docker.io/") {
		img = "docker.io/" + img
	}
	return img
}

func dbDir() string { return filepath.Join(filepath.Dir(composeFile), "clamav-db") }

// signatures is when the daily database last changed, zero when nothing was downloaded yet
func signatures() time.Time {
	var newest time.Time
	files, _ := filepath.Glob(dbDir() + "/daily.c[lv]d")
	for _, f := range files {
		if t := modTime(f); t.After(newest) {
			newest = t
		}
	}
	return newest
}

// refreshSignatures runs freshclam before clamd loads the database, its own freshclam would make clamd load everything twice.
// Once a day is enough, while clamd runs the container updates them itself
func refreshSignatures(b box, step func(string)) {
	if signatures().IsZero() || time.Since(modTime(sigStamp)) < 24*time.Hour {
		return
	}
	// the admin cut it off from the network (CLAMAV_DB_AUTOUPDATE="none" before 2.0.35), so no updates
	if sh.Str("podman", "inspect", "--type", "container", Container, "--format", "{{.HostConfig.NetworkMode}}") == "none" {
		return
	}
	step(StepSignatures)
	// on failure clamd starts with what it has, the scan is still worth more than none
	if sh.LowPrio("podman", "run", "--rm", "--volumes-from", Container, "--memory", "2g", "--pids-limit", "200", "--entrypoint", "freshclam", b.image, "--foreground", "--stdout").Timeout(5*time.Minute).Quiet().Run() != nil {
		fmt.Fprintln(os.Stderr, "WARNING: malware signatures couldn't be updated, using the ones from "+signatures().Format("2006-01-02")+".")
		return
	}
	_ = os.WriteFile(sigStamp, nil, 0o600)
}

var dependRe = regexp.MustCompile(`(?m)^(\s*)-\s*clamav[ \t]*$`)

// dropDependency comments out clamav under openpanel's depends_on, every start of the panel would start it too
func dropDependency() {
	if !OnDemand() || !dependRe.MatchString(conf.Read(composeFile)) {
		return
	}
	conf.SedFile(composeFile, func(lines []string) []string {
		for i, l := range lines {
			lines[i] = dependRe.ReplaceAllString(l, "${1}#- clamav")
		}
		return lines
	})
}

// armTimer checks every minute if ClamAV can stop, it's gone again once that happened. Nothing to do when it's already there
func armTimer() {
	m := IdleMinutes()
	if m == 0 || !sh.Has("systemd-run") {
		return
	}
	for range 3 {
		if sh.OK("systemctl", "is-active", "--quiet", timerUnit+".timer") {
			return
		}
		// refused for a moment while the last check is still ending
		if sh.C("systemd-run", "--quiet", "--collect", "--unit="+timerUnit, "--on-active="+strconv.Itoa(m)+"min", "--on-unit-active=1min", "--timer-property=AccuracySec=5s", "--setenv=OPENCLI_RAW=1",
			sh.Self(), "clamav", "idle-stop").Quiet().Run() == nil {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func disarmTimer() { sh.Quiet("systemctl", "stop", timerUnit+".timer") }

// idleFor is how long nothing used ClamAV, a start by hand counts as use
func idleFor(b box, lastUse, now time.Time) time.Duration {
	if b.started.After(lastUse) {
		lastUse = b.started
	}
	return now.Sub(lastUse)
}

// StopIdle stops ClamAV when no scan runs and the last one ended long enough ago, stopped tells if it did
func StopIdle() (stopped bool) {
	m := IdleMinutes()
	b := inspect()
	if m == 0 || !b.running {
		disarmTimer()
		return false
	}
	f, err := open(useLock)
	if err != nil {
		return false
	}
	defer f.Close()
	if flock(f, syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		// a scan that gets killed never writes when it ended
		touch(useLock)
		return false
	}
	if idleFor(b, modTime(useLock), time.Now()) < time.Duration(m)*time.Minute {
		return false
	}
	done, ok := podman.TouchContainers()
	if !ok {
		return false
	}
	defer done()
	dropDependency()
	if sh.C("podman", "stop", "-t", "20", Container).Timeout(time.Minute).Quiet().Run() != nil {
		return false
	}
	disarmTimer()
	return true
}

// Status is what opencli clamav status prints
type Status struct {
	State       string `json:"state"`
	OnDemand    bool   `json:"on_demand"`
	IdleMinutes int    `json:"idle_stop_minutes"`
	InUse       bool   `json:"in_use"`
	Signatures  string `json:"signatures,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// Current is running, starting, stopped (starts when needed), down (should be running) or off
func Current() Status {
	b := inspect()
	s := Status{IdleMinutes: IdleMinutes(), InUse: inUse()}
	s.OnDemand = s.IdleMinutes > 0
	if t := signatures(); !t.IsZero() {
		s.Signatures = t.Format("2006-01-02 15:04:05")
	}
	err := available(b, conf.ModuleEnabled("malware_scan"))
	switch {
	case err != nil:
		s.State, s.Reason = "off", err.Error()
	case b.running && answers():
		s.State = "running"
	case b.running:
		s.State = "starting"
	case s.OnDemand:
		s.State = "stopped"
	default:
		s.State = "down"
	}
	return s
}
