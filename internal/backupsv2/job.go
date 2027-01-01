// ##############################################################################
// Script Name: internal/backupsv2/job.go
// Description: One account at work: its lock, its state file and the restic container.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 01.01.2027
// Last Modified: 01.01.2027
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

package backupsv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

// vars for tests
var (
	StateDir   = "/var/lib/openpanel/backups-v2"
	AccountDir = func() string { return Dir + "/accounts" }
	Image      = "docker.io/openpanel/backups:1"
)

// restic's own exit codes
const (
	codeSomeFiles = 3
	codeNoRepo    = 10
	codeLocked    = 11
	codePassword  = 12
)

// Enrolled is what the admin chose for one account
type Enrolled struct {
	Enabled bool      `json:"enabled"`
	Paused  bool      `json:"paused"`
	Since   time.Time `json:"since"`
	// OldOff is set once the first v2 backup passed its check, from then on the old backups leave the account alone
	OldOff bool `json:"old_off"`
	// Moved is set while another server has the account
	Moved *Moved `json:"moved,omitempty"`
}

type Running struct {
	Action  string    `json:"action"`
	Step    string    `json:"step"`
	Percent int       `json:"percent"`
	Started time.Time `json:"started"`
	PID     int       `json:"pid"`
}

type State struct {
	Running   *Running  `json:"running,omitempty"`
	LastRun   time.Time `json:"last_run"`
	LastOK    time.Time `json:"last_ok"`
	LastError string    `json:"last_error"`
	LastPrune time.Time `json:"last_prune"`
	LastCheck time.Time `json:"last_check"`
	RepoBytes int64     `json:"repo_bytes"`
	// Source is whose settings the last backup used, admin or reseller, its backups are read with those
	Source string `json:"source"`
	// Target changes when backups go to another place, a check of the old one says nothing about it
	Target string `json:"target"`
	// Unlock says a stopped run could have left its lock at the destination
	Unlock bool `json:"unlock"`
}

// LogEntry is one line of an account's history
type LogEntry struct {
	Time     time.Time `json:"time"`
	Action   string    `json:"action"`
	Status   string    `json:"status"` // ok, warning, failed or cancelled
	Duration int       `json:"duration"`
	Detail   string    `json:"detail"`
	Log      string    `json:"log"`
}

func readJSON(p string, v any) error {
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func LoadEnrolled(ctx string) Enrolled {
	var e Enrolled
	if dirRe.MatchString(ctx) {
		readJSON(AccountDir()+"/"+ctx+".json", &e)
	}
	return e
}

func SaveEnrolled(ctx string, e Enrolled) error {
	if !dirRe.MatchString(ctx) {
		return fmt.Errorf("invalid account name %q", ctx)
	}
	return writeJSON(AccountDir()+"/"+ctx+".json", e)
}

// EnrollNew turns backups on for an account that was just made, when the settings that apply to it are on. It has no old backups to wait for
func EnrollNew(ctx, owner string) (bool, error) {
	c, ok, err := For(owner)
	if err != nil || !ok || !c.Enabled {
		return false, err
	}
	// whatever a deleted account with this name left is not about this one
	return true, SaveEnrolled(ctx, Enrolled{Enabled: true, Since: time.Now(), OldOff: true})
}

// TakesOver tells the old backups to leave an account alone
func TakesOver(ctx string) bool {
	e := LoadEnrolled(ctx)
	return (e.Enabled || e.Moved != nil) && e.OldOff
}

func accountState(ctx string) string { return StateDir + "/" + ctx }

func LoadState(ctx string) State {
	var s State
	readJSON(accountState(ctx)+"/state.json", &s)
	return s
}

// Busy is what runs for the account right now, a process that is gone doesn't count
func (s State) Busy() *Running {
	if s.Running == nil || !conf.IsDir("/proc/"+strconv.Itoa(s.Running.PID)) {
		return nil
	}
	return s.Running
}

// Job holds the account's lock until Close
type Job struct {
	Ctx    string
	Config Config
	Log    *bytes.Buffer
	Echo   io.Writer

	key    Key
	repo   Repo
	hosts  []string
	state  State
	mu     sync.Mutex
	unlock func()
	start  time.Time
	binds  []string // the account's folders as podman gets them
	action string
	saved  time.Time
	// name of the container when it isn't the account's own
	name string
	// the last run died without removing its restic lock
	interrupted bool
	// when the connection test gives up, restic tries a server that doesn't answer for 15 minutes
	deadline time.Time
}

var (
	ErrBusy      = errors.New("another backup or restore of this account is running")
	ErrCancelled = errors.New("cancelled")
)

// DestError is about the destination, its text can have the server's name and login in it
type DestError struct{ Err error }

func (e DestError) Error() string { return e.Err.Error() }
func (e DestError) Unwrap() error { return e.Err }

// severalErrors is one text that still knows what it is made of
type severalErrors struct {
	text string
	list []error
}

func (e severalErrors) Error() string   { return e.text }
func (e severalErrors) Unwrap() []error { return e.list }

// Open locks an account and gets its repository ready
func Open(ctx, action string, c Config, echo io.Writer) (*Job, error) {
	if !dirRe.MatchString(ctx) {
		return nil, fmt.Errorf("invalid account name %q", ctx)
	}
	unlock, ok := conf.TryLock("backups-v2/" + ctx)
	if !ok {
		return nil, ErrBusy
	}
	// checked with the lock, a handoff waits for it
	if LoadEnrolled(ctx).Moved != nil {
		unlock()
		return nil, ErrMoved
	}
	j := &Job{Ctx: ctx, Config: c, Log: &bytes.Buffer{}, Echo: echo, unlock: unlock, start: time.Now(), action: action}
	if err := j.open(); err != nil {
		unlock()
		return nil, err
	}
	return j, nil
}

func (j *Job) open() error {
	if err := os.MkdirAll(accountState(j.Ctx)+"/cache", 0o700); err != nil {
		return err
	}
	// a run that was killed could have left its mounts
	j.release()
	left, _ := filepath.Glob(accountState(j.Ctx) + "/secrets-*")
	for _, d := range left {
		os.RemoveAll(d)
	}
	j.state = LoadState(j.Ctx)
	j.interrupted = j.state.Running != nil || j.state.Unlock
	if err := j.connect(); err != nil {
		return DestError{err}
	}
	os.Remove(j.cancelFile())
	j.state.Running = &Running{Action: j.action, Started: j.start, PID: os.Getpid()}
	return j.saveState()
}

func (j *Job) connect() (err error) {
	// the settings could have been saved before a limit, and a name can point somewhere else by now
	if err = j.Config.Validate(); err != nil {
		return err
	}
	if j.key, err = EnsureKey(j.Ctx); err != nil {
		return err
	}
	if j.repo, err = j.Config.Repo(j.key.Folder); err != nil {
		return err
	}
	j.hosts, err = j.Config.pins()
	return err
}

func (j *Job) saveState() error {
	j.saved = time.Now()
	return writeJSON(accountState(j.Ctx)+"/state.json", j.state)
}

func (j *Job) cancelFile() string { return accountState(j.Ctx) + "/cancel" }
func (j *Job) cancelled() bool    { return Stopped() || conf.Exists(j.cancelFile()) }

// Say writes to the run's log
func (j *Job) Say(format string, a ...any) {
	line := time.Now().Format("2006-01-02 15:04:05") + " " + fmt.Sprintf(format, a...) + "\n"
	j.mu.Lock()
	defer j.mu.Unlock()
	j.Log.WriteString(line)
	if j.Echo != nil {
		io.WriteString(j.Echo, line)
	}
}

func (j *Job) step(name string, percent int) {
	r := j.state.Running
	if r == nil || (r.Step == name && (r.Percent == percent || time.Since(j.saved) < 3*time.Second)) {
		return
	}
	r.Step, r.Percent = name, percent
	j.saveState()
}

const keepLogs = 200

// Close writes the result into the history and lets the account go
func (j *Job) Close(status, detail string) {
	j.state.Running = nil
	j.saveState()
	os.Remove(j.cancelFile())
	text := j.Log.String()
	if len(text) > 64<<10 {
		text = "...\n" + text[len(text)-64<<10:]
	}
	e := LogEntry{Time: j.start, Action: j.action, Status: status, Duration: int(time.Since(j.start).Seconds()), Detail: detail, Log: text}
	old := History(j.Ctx, keepLogs-1)
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for i := len(old) - 1; i >= 0; i-- {
		enc.Encode(old[i])
	}
	enc.Encode(e)
	if err := replaceFile(accountState(j.Ctx)+"/log.jsonl", b.Bytes()); err != nil {
		fmt.Fprintln(os.Stderr, "Warning: the history was not saved: "+err.Error())
	}
	j.release()
	j.unlock()
}

// History is the account's last n actions, newest first
func History(ctx string, n int) []LogEntry {
	out := []LogEntry{}
	lines := conf.Lines(accountState(ctx) + "/log.jsonl")
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		var e LogEntry
		if json.Unmarshal([]byte(lines[i]), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

// Cancel stops what runs for the account, or only the given actions, restic removes its own lock on the way out
func Cancel(ctx string, only ...string) error {
	r := LoadState(ctx).Busy()
	if r == nil || (len(only) > 0 && !slices.Contains(only, r.Action)) {
		return errors.New("nothing that can be stopped is running for this account")
	}
	if err := os.WriteFile(accountState(ctx)+"/cancel", nil, 0o600); err != nil {
		return err
	}
	stopContainer(containerName(ctx))
	return nil
}

// stopContainer gives restic ten seconds to take its lock back, with a slow upload it would finish what it has in memory first
var stopContainer = func(name string) {
	sh.C("podman", "stop", "-t", "10", name).Quiet().Run()
}

func containerName(ctx string) string { return "backupsv2-" + ctx }

var (
	stopped atomic.Bool
	// containers that run right now, by name
	containers sync.Map
)

// Stopped tells if this whole command was told to stop
func Stopped() bool { return stopped.Load() }

// StopAll ends everything this command started
func StopAll() {
	stopped.Store(true)
	var wg sync.WaitGroup
	containers.Range(func(name, _ any) bool {
		wg.Add(1)
		go func() { defer wg.Done(); stopContainer(name.(string)) }()
		return true
	})
	wg.Wait()
}

// NoteFailure is for a run that could not even start, without it the schedule would try again every few minutes
func NoteFailure(ctx string, err error) {
	unlock, ok := conf.TryLock("backups-v2/" + ctx)
	if !ok || os.MkdirAll(accountState(ctx), 0o700) != nil {
		return
	}
	j := &Job{Ctx: ctx, Log: &bytes.Buffer{}, start: time.Now(), action: "backup", state: LoadState(ctx), unlock: unlock}
	j.state.LastRun, j.state.LastError = j.start, err.Error()
	j.Say("ERROR: %v", err)
	j.Close("failed", err.Error())
}

// call is one restic command, mounts are podman -v values
type call struct {
	mounts []string
	stdout io.Writer
	name   string // another container name for reads next to a running job
}

// runContainer is swapped in tests
var runContainer = func(args, env []string, stdout, stderr io.Writer) int {
	return sh.C("podman", args...).Env(env...).Stdout(stdout).Stderr(stderr).Timeout(24 * time.Hour).Code()
}

// containerArgs is the whole podman command, secrets are only named here and come from the environment
func (j *Job) containerArgs(c call, secrets string, restic []string) (args, env []string) {
	l := j.Config.Limits
	name := c.name
	if name == "" {
		name = j.name
	}
	if name == "" {
		name = containerName(j.Ctx)
	}
	args = []string{"run", "--rm", "--replace", "--name", name, "--hostname", "opbackup", "--stop-signal", "SIGINT", "--log-driver", "none",
		"--cap-drop", "all", "--cap-add", "CHOWN,DAC_OVERRIDE,FOWNER,FSETID", "--security-opt", "no-new-privileges", "--security-opt", "label=disable",
		"--memory", l.Memory, "--cpus", l.CPU, "--pids-limit", "200", "-v", accountState(j.Ctx) + "/cache:/cache"}
	if secrets != "" {
		args = append(args, "-v", secrets+":/secrets:ro")
	}
	if j.repo.Local != "" {
		args = append(args, "-v", j.repo.Local+":/dest")
	}
	for _, m := range c.mounts {
		args = append(args, "-v", m)
	}
	for _, h := range j.hosts {
		args = append(args, "--add-host", h)
	}
	vars := map[string]string{"RESTIC_PASSWORD": j.key.Password, "RESTIC_REPOSITORY": j.repo.URL, "RESTIC_CACHE_DIR": "/cache", "RESTIC_PROGRESS_FPS": "0.3"}
	for k, v := range j.repo.Env {
		vars[k] = v
	}
	names := make([]string, 0, len(vars))
	for k := range vars {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		args, env = append(args, "-e", k), append(env, k+"="+vars[k])
	}
	args = append(args, Image)
	if l.LowPriority {
		args = append(args, "nice", "-n", "19", "ionice", "-c", "3")
	}
	args = append(append(args, "restic", "--cleanup-cache"), j.repo.Args...)
	if l.UploadKiB > 0 {
		args = append(args, "--limit-upload", strconv.Itoa(l.UploadKiB))
	}
	if l.DownloadKiB > 0 {
		args = append(args, "--limit-download", strconv.Itoa(l.DownloadKiB))
	}
	return append(args, restic...), env
}

// restic runs one command, what it says on stderr goes to the log and the last line of it into the error
func (j *Job) restic(c call, args ...string) (int, error) {
	secrets := ""
	if len(j.repo.Files) > 0 {
		dir, err := secretsDir(accountState(j.Ctx), j.repo.Files)
		if err != nil {
			return 1, err
		}
		defer os.RemoveAll(dir)
		secrets = dir
	}
	if j.repo.Local != "" {
		if err := os.MkdirAll(j.repo.Local, 0o700); err != nil {
			return 1, err
		}
	}
	if j.interrupted && args[0] != "unlock" {
		// only this server writes here and it holds the account's lock, so what is left is from the run that died
		j.interrupted = false
		if code, err := j.restic(call{}, "unlock", "--remove-all"); err != nil && code != codeNoRepo {
			return code, err
		}
		j.state.Unlock = false
	}
	if c.stdout == nil {
		c.stdout = io.Discard
	}
	var stderr tail
	podman, env := j.containerArgs(c, secrets, args)
	name := podman[4]
	containers.Store(name, true)
	defer containers.Delete(name)
	if Stopped() {
		return 130, ErrCancelled
	}
	var late atomic.Bool
	if !j.deadline.IsZero() {
		t := time.AfterFunc(time.Until(j.deadline), func() { late.Store(true); stopContainer(name) })
		defer t.Stop()
	}
	code := runContainer(podman, env, c.stdout, &stderr)
	if text := j.hide(stderr.String()); text != "" && code != codeNoRepo {
		j.Say("restic %s: %s", args[0], text)
	}
	if code == 0 {
		return 0, nil
	}
	if late.Load() {
		text, msg := j.hide(stderr.String()), "the storage did not answer in time"
		if m := refusedRe.FindStringSubmatch(text); m != nil {
			msg = "the storage refused the request: " + strings.TrimSpace(m[1])
		} else if why := retryReason(text); why != "" {
			msg += ": " + why
		}
		return code, DestError{errors.New(msg)}
	}
	if j.cancelled() {
		j.state.Unlock = true
		return code, ErrCancelled
	}
	switch code {
	case codeNoRepo:
		return code, errors.New("there are no backups at the destination")
	case codeLocked:
		return code, errors.New("the backups are locked by another run, unlock them if nothing is running")
	case codePassword:
		return code, errors.New("the key of this account doesn't open its backups")
	case 137:
		return code, errors.New("the backup was stopped, it may need more memory")
	}
	return code, DestError{errors.New(lastLine(j.hide(stderr.String()), "restic stopped with code "+strconv.Itoa(code)))}
}

// hide takes passwords out of messages, some servers repeat the address they were asked for
func (j *Job) hide(s string) string {
	if j.key.Password != "" {
		s = strings.ReplaceAll(s, j.key.Password, Mask)
	}
	for k, v := range j.Config.Destination.Values {
		if secretKeys[k] && len(v) > 3 {
			s = strings.ReplaceAll(s, v, Mask)
		}
	}
	return strings.TrimSpace(s)
}

var retryErr = regexp.MustCompile(`returned error, retrying after [^:]+: (.+)`)

// azure prints the whole answer over many lines
var refusedRe = regexp.MustCompile(`(?m)^RESPONSE \d+: (.+)$`)

// retryReason is why restic kept trying
func retryReason(s string) string {
	all := retryErr.FindAllStringSubmatch(s, -1)
	if len(all) == 0 {
		return ""
	}
	return strings.TrimSpace(all[len(all)-1][1])
}

var rcloneErr = regexp.MustCompile(`(?m)^rclone: .*?(?:CRITICAL|ERROR)\s*: (.+)$`)

func lastLine(s, or string) string {
	// restic only says that rclone stopped, the reason is in rclone's own line
	if e := sshError(s); e != "" {
		return e
	}
	if m := rcloneErr.FindStringSubmatch(s); m != nil {
		return strings.TrimSpace(m[1])
	}
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		var m struct{ Message string }
		if strings.HasPrefix(l, "{") && json.Unmarshal([]byte(l), &m) == nil && m.Message != "" {
			l = m.Message
		}
		if l != "" && !strings.HasPrefix(l, "{") {
			return strings.TrimPrefix(strings.TrimPrefix(l, "Fatal: "), "Fatal: ")
		}
	}
	return or
}

// tail keeps the end of what was written
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 32<<10 {
		t.b = append([]byte{}, t.b[len(t.b)-16<<10:]...)
	}
	return len(p), nil
}
func (t *tail) String() string { return string(t.b) }

// lineWriter hands over whole lines
type lineWriter struct {
	buf []byte
	fn  func([]byte)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		w.fn(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
}

// progress reads the percent out of restic's --json status lines
func (j *Job) progress(step string, other func([]byte)) io.Writer {
	return &lineWriter{fn: func(l []byte) {
		var m struct {
			Type    string  `json:"message_type"`
			Percent float64 `json:"percent_done"`
		}
		if json.Unmarshal(l, &m) != nil {
			return
		}
		if m.Type == "status" {
			j.step(step, int(m.Percent*100))
		} else if other != nil {
			other(l)
		}
	}}
}
