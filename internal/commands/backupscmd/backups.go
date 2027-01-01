// ##############################################################################
// Script Name: internal/commands/backupscmd/backups.go
// Description: Commands of Backups v2, the incremental backups of accounts.
// Usage: opencli backups-<config|accounts|run|list|files|restore|...> [--account=USERNAME] [--json]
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

package backupscmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	v2 "opencli/internal/backupsv2"
	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/ojson"
	"opencli/internal/podman"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
)

const docs = "https://openpanel.com/docs/opencli/backups/"

func init() {
	for _, c := range []struct {
		name, desc, usage string
		run               func(args []string) (any, error)
	}{
		{"backups-config", "Shows, saves, tests or imports the settings of Backups v2, and sets up the SSH key.", "opencli backups-config <get|set|test|import|ssh-key|ssh-install> [--reseller=NAME] [--json]", config},
		{"backups-accounts", "Lists accounts with the state of their backups.", "opencli backups-accounts [--reseller=NAME] [--json]", accountsList},
		{"backups-enable", "Turns Backups v2 on for an account.", "opencli backups-enable --account=USERNAME", enroll("enable")},
		{"backups-disable", "Turns Backups v2 off for an account, its backups are kept.", "opencli backups-disable --account=USERNAME", enroll("disable")},
		{"backups-pause", "Stops scheduled backups of an account.", "opencli backups-pause --account=USERNAME", enroll("pause")},
		{"backups-resume", "Continues scheduled backups of an account.", "opencli backups-resume --account=USERNAME", enroll("resume")},
		{"backups-run", "Backs up one account now, or all that are due.", "opencli backups-run <--account=USERNAME | --due> [--quiet]", run},
		{"backups-cancel", "Stops the backup or restore that is running for an account.", "opencli backups-cancel --account=USERNAME", cancel},
		{"backups-list", "Lists the backups of an account.", "opencli backups-list --account=USERNAME [--json]", list},
		{"backups-files", "Lists a folder in a backup.", "opencli backups-files --account=USERNAME --snapshot=ID [--path=/html] [--json]", files},
		{"backups-restore", "Restores from a backup.", "opencli backups-restore --account=USERNAME --snapshot=ID --type=<files|database|mailbox|dns|vhost|crons|all> [--item=NAME]... [--mode=<overwrite|exact>]", restore},
		{"backups-download", "Writes a file, folder, database or mailbox from a backup to the output.", "opencli backups-download --account=USERNAME --snapshot=ID --type=TYPE --item=NAME > FILE", download},
		{"backups-delete", "Deletes one backup of an account.", "opencli backups-delete --account=USERNAME --snapshot=ID", remove},
		{"backups-prune", "Removes backups past their time and frees the space.", "opencli backups-prune --account=USERNAME", maintain("prune")},
		{"backups-check", "Checks that the backups of an account can be read.", "opencli backups-check --account=USERNAME", maintain("check")},
		{"backups-unlock", "Removes locks a stopped run left at the destination.", "opencli backups-unlock --account=USERNAME", maintain("unlock")},
		{"backups-reindex", "Reads the list of backups from the destination again.", "opencli backups-reindex --account=USERNAME", maintain("reindex")},
		{"backups-stats", "Shows how much space the backups of an account take.", "opencli backups-stats --account=USERNAME [--json]", stats},
		{"backups-key", "Shows the encryption keys, keep them somewhere off this server.", "opencli backups-key <--account=USERNAME | --all>", key},
		{"backups-log", "Shows what was done with the backups of an account.", "opencli backups-log --account=USERNAME [--lines=N] [--json]", history},
		{"backups-status", "Shows if an account is backed up and what runs now, without anything about the destination.", "opencli backups-status --account=USERNAME [--json]", status},
		{"backups-kit", "Shows the key and destination another server needs to read an account's backups.", "opencli backups-kit <--account=USERNAME | --all | --deleted> --json", kit},
		{"backups-handoff", "Stops an account's backups here so another server can continue them.", "opencli backups-handoff --account=USERNAME [--undo] --json", handoff},
		{"backups-takeover", "Continues the backups an account had on another server, the kit comes on stdin.", "opencli backups-takeover --account=USERNAME < KIT", takeover},
		{"backups-recover", "Makes a lost or deleted account again from its backups, the kit comes on stdin.", "opencli backups-recover --account=USERNAME [--snapshot=ID] [--as=NEWNAME] < KIT", recoverAccount},
	} {
		run := c.run
		cli.Register(&cli.Command{Name: c.name, Desc: c.desc, Usage: c.usage, Docs: docs, Run: func(args []string) int { return answer(c.name, args, run) }})
	}
}

// answer prints the result, errors are JSON too so a page can show them
func answer(name string, args []string, fn func([]string) (any, error)) int {
	out, err := fn(args)
	var dest v2.DestError
	if err != nil && forUser() && errors.As(err, &dest) {
		err = errUserDest
	}
	if err != nil {
		switch {
		case cli.HasFlag(args, "--json") && name == "backups-download":
			// the output is the file itself
			json.NewEncoder(os.Stderr).Encode(map[string]string{"error": err.Error()})
		case cli.HasFlag(args, "--json"):
			json.NewEncoder(os.Stdout).Encode(map[string]string{"error": err.Error()})
		default:
			fmt.Fprintln(os.Stderr, "Error: "+err.Error())
		}
		return 1
	}
	if s, ok := out.(string); ok {
		if cli.HasFlag(args, "--json") {
			out = map[string]any{"success": true, "message": s}
		} else {
			if s != "" && !cli.HasFlag(args, "--quiet") {
				fmt.Println(s)
			}
			return 0
		}
	}
	if out != nil {
		e := json.NewEncoder(os.Stdout)
		e.SetEscapeHTML(false)
		if !cli.HasFlag(args, "--json") {
			e.SetIndent("", "  ")
		}
		e.Encode(out)
	}
	return 0
}

// forUser tells if the user panel runs this, its users don't get to know where the backups are
func forUser() bool { return os.Getenv("OPENCLI_CALLER") == "openpanel" }

var errUserDest = errors.New("the backup storage could not be used, please tell your hosting provider")

type account struct {
	name, ctx, owner string // owner is empty for the administrator's
}

func (a account) suspended() bool { return strings.HasPrefix(a.name, "SUSPENDED_") }

var ctxRe = rx.New(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)

// readAccounts is swapped in tests
var readAccounts = func() ([]account, error) {
	out, err := db.Query("SELECT u.username, u.server, IFNULL(u.owner, '') FROM users u ORDER BY u.username")
	if err != nil {
		return nil, errors.New("could not read the accounts from the database")
	}
	var list []account
	for _, r := range db.Split(out) {
		if len(r) < 2 {
			continue
		}
		a := account{name: r[0], ctx: r[1]}
		if a.ctx == "" || a.ctx == "NULL" {
			a.ctx = a.name
		}
		if len(r) > 2 && r[2] != "NULL" && r[2] != "root" {
			a.owner = r[2]
		}
		if ctxRe.MatchString(a.ctx) {
			list = append(list, a)
		}
	}
	return list, nil
}

// pick finds --account, with --reseller only that reseller's own accounts exist
func pick(args []string) (account, error) {
	name, _ := cli.Value(args, "--account=")
	if name == "" {
		return account{}, errors.New("--account=USERNAME is missing")
	}
	reseller, limited := cli.Value(args, "--reseller=")
	all, err := readAccounts()
	if err != nil {
		return account{}, err
	}
	for _, a := range all {
		plain := a.name
		if a.suspended() && len(plain) > 25 {
			plain = plain[25:]
		}
		if (a.name == name || plain == name) && (!limited || (reseller != "" && a.owner == reseller)) {
			return a, nil
		}
	}
	return account{}, fmt.Errorf("account %s does not exist", name)
}

var errNowhere = errors.New("the backup destination is not set yet")

func settingsFor(a account) (v2.Config, error) {
	c, ok, err := v2.ForAccount(a.ctx, a.owner)
	if err == nil && !ok {
		err = errNowhere
	}
	return c, err
}

func readingFor(a account) (v2.Config, error) {
	c, ok, err := v2.ForReading(a.ctx, a.owner)
	if err == nil && !ok {
		err = errNowhere
	}
	return c, err
}

func config(args []string) (any, error) {
	reseller, given := cli.Value(args, "--reseller=")
	if given && reseller == "" {
		return nil, errors.New("--reseller has no name")
	}
	old, _, err := v2.LoadConfig(reseller)
	if err != nil && cli.Arg(args, 0) != "set" && cli.Arg(args, 0) != "import" {
		return nil, err
	}
	switch cli.Arg(args, 0) {
	case "get":
		return old.Masked(), nil
	case "set", "test":
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			return nil, err
		}
		c := old
		if cli.Arg(args, 0) == "set" || strings.TrimSpace(string(b)) != "" {
			if c, err = v2.DecodeConfig(b, reseller, old); err != nil {
				return nil, err
			}
		}
		if cli.Arg(args, 0) == "set" {
			defer conf.Lock("backups-v2-config")()
			if err := v2.SaveConfig(c); err != nil {
				return nil, err
			}
			if left := c.Include.Missing(); len(left) > 0 {
				return "Backup settings saved. Not backed up: " + strings.Join(left, ", ") + ".", nil
			}
			return "Backup settings saved.", nil
		}
		if c.Destination.Type == "" {
			return nil, errNowhere
		}
		defer stopOnSignal()()
		if err := c.Test(); err != nil {
			return nil, err
		}
		return "The destination works, a test backup was written and removed.", nil
	case "ssh-key", "ssh-install":
		defer stopOnSignal()()
		defer conf.Lock("backups-v2-config")()
		c, _, err := v2.LoadConfig(reseller)
		if err != nil {
			return nil, err
		}
		if cli.Arg(args, 0) == "ssh-key" {
			public, changed, err := c.SSHKey()
			if err == nil && changed {
				err = v2.SaveConfig(c)
			}
			if err != nil {
				return nil, err
			}
			return map[string]string{"public_key": public}, nil
		}
		var in struct {
			Password string `json:"password"`
		}
		if json.NewDecoder(io.LimitReader(os.Stdin, 64<<10)).Decode(&in) != nil {
			return nil, errors.New("send the password as {\"password\":\"...\"}")
		}
		changed, err := c.SSHInstall(in.Password)
		if changed {
			// the key may be on the server already, so it is kept even when the rest failed
			if e := v2.SaveConfig(c); err == nil {
				err = e
			}
		}
		if err != nil {
			return nil, err
		}
		return "The key was added to the server and works, the password was not saved.", nil
	case "import":
		if given {
			return nil, errors.New("only the administrator can import the old settings")
		}
		defer conf.Lock("backups-v2-config")()
		// the update script runs this on every server once, what the administrator saved since then stays
		if _, saved, err := v2.LoadConfig(""); saved || err != nil {
			return "The backup settings are already saved, nothing was imported.", nil
		}
		c, notes, err := v2.FromOld(conf.Read(oldEnv), oldSchedule(), oldKey)
		if err != nil {
			return nil, err
		}
		// never set up, the file only has the shipped values and those keep backups forever
		if c.Destination.Type == "" {
			if s, _ := v2.Parse(conf.Read(oldEnv)); s.Unsupported != "" {
				return map[string]any{"settings": nil, "notes": notes[:1]}, nil
			}
			return "The old backups have no destination, nothing was imported.", nil
		}
		if err := v2.SaveConfig(c); err != nil {
			return nil, err
		}
		if notes == nil {
			notes = []string{}
		}
		return map[string]any{"settings": c.Masked(), "notes": notes}, nil
	}
	return nil, errors.New("use get, set, test, import, ssh-key or ssh-install")
}

var (
	oldEnv    = "/etc/openpanel/backups/backup.env"
	cronFile  = "/etc/cron.d/openpanel"
	oldOff    = "59 23 31 2 *" // February 31st
	oldCronRe = rx.New(`^\s*((?:\S+\s+){4}\S+)\s+root\s+\S*opencli docker-backup\b`)
)

func oldSchedule() string {
	for _, l := range conf.Lines(cronFile) {
		if m := oldCronRe.FindStringSubmatch(l); m != nil {
			return strings.Join(strings.Fields(m[1]), " ")
		}
	}
	return ""
}

type accountRow struct {
	Username   string      `json:"username"`
	Context    string      `json:"context"`
	Owner      string      `json:"owner"`
	Source     string      `json:"source"`
	Enabled    bool        `json:"enabled"`
	Paused     bool        `json:"paused"`
	Running    bool        `json:"running"`
	Progress   *v2.Running `json:"progress"`
	LastRun    *time.Time  `json:"last_run"`
	LastOK     *time.Time  `json:"last_ok"`
	LastError  string      `json:"last_error"`
	Snapshots  int         `json:"snapshots"`
	RepoBytes  int64       `json:"repo_bytes"`
	OldBackups bool        `json:"old_backups"`
	Moved      bool        `json:"moved"`
}

func accountsList(args []string) (any, error) {
	all, err := readAccounts()
	if err != nil {
		return nil, err
	}
	reseller, limited := cli.Value(args, "--reseller=")
	old := oldBackups()
	rows, sources := []accountRow{}, map[string]string{}
	for _, a := range all {
		if limited && (reseller == "" || a.owner != reseller) {
			continue
		}
		src, ok := sources[a.owner]
		if !ok {
			src = "none"
			if c, ok, err := v2.For(a.owner); err == nil && ok {
				src = c.Source()
			}
			sources[a.owner] = src
		}
		if src == "none" {
			if c, ok, err := v2.ForAccount(a.ctx, a.owner); err == nil && ok {
				src = c.Source()
			}
		}
		e, s := v2.LoadEnrolled(a.ctx), v2.LoadState(a.ctx)
		busy := s.Busy()
		rows = append(rows, accountRow{a.name, a.ctx, a.owner, src, e.Enabled, e.Paused, busy != nil, busy, when(s.LastRun), when(s.LastOK), s.LastError,
			len(v2.Snapshots(a.ctx)), s.RepoBytes, old(a.ctx) && !v2.TakesOver(a.ctx), e.Moved != nil})
	}
	return rows, nil
}

// when is null in JSON for something that never happened
func when(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

var (
	usersCore = "/etc/openpanel/openpanel/core/users"
	homes     = "/home"
)

// oldBackups is who the old system still backs up: the hosting provider for everybody with a marker, or the account's own backup container.
// backup.env is not read here, only the import does that
func oldBackups() func(ctx string) bool {
	cron := oldSchedule()
	central := cron != "" && cron != oldOff
	own := map[uint32]bool{}
	procs, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, p := range procs {
		if strings.TrimSpace(conf.Read(p)) != "backup" {
			continue
		}
		if st, err := os.Stat(filepath.Dir(p)); err == nil {
			own[st.Sys().(*syscall.Stat_t).Uid] = true
		}
	}
	return func(ctx string) bool {
		if conf.Exists(usersCore + "/" + ctx + "/admin.backups") {
			return central && !conf.Exists(homes+"/"+ctx+"/backup.off")
		}
		st, err := os.Stat(homes + "/" + ctx)
		return err == nil && own[st.Sys().(*syscall.Stat_t).Uid]
	}
}

// oldKey finds the SSH key of the old backups, their container had the website files of the account at /var/www/html
func oldKey(path string) (string, error) {
	rel, ok := strings.CutPrefix(filepath.Clean(path), "/var/www/html/")
	if !ok {
		return "", fmt.Errorf("%s is not a file the old backups could read", path)
	}
	marked, _ := filepath.Glob(usersCore + "/*/admin.backups")
	key := ""
	for _, m := range marked {
		ctx := filepath.Base(filepath.Dir(m))
		if !ctxRe.MatchString(ctx) {
			continue
		}
		home := homes + "/" + ctx
		b, err := tenantfs.Read(home, home+"/docker-data/volumes/"+ctx+"_html_data/_data/"+rel)
		if err != nil || len(b) > 64<<10 || !strings.Contains(string(b), "PRIVATE KEY") {
			continue
		}
		if key != "" && key != string(b) {
			return "", errors.New("accounts have different keys at " + path)
		}
		key = string(b)
	}
	if key == "" {
		return "", errors.New("it was not found at " + path + " in any account")
	}
	return key, nil
}

func enroll(action string) func([]string) (any, error) {
	return func(args []string) (any, error) {
		a, err := pick(args)
		if err != nil {
			return nil, err
		}
		defer conf.Lock("backups-v2-enroll/" + a.ctx)()
		e := v2.LoadEnrolled(a.ctx)
		if e.Moved != nil {
			return nil, v2.ErrMoved
		}
		msg := ""
		switch action {
		case "enable":
			if _, err := settingsFor(a); err != nil {
				return nil, err
			}
			if !e.Enabled {
				e = v2.Enrolled{Enabled: true, Since: time.Now()}
			}
			msg = "Backups are on for " + a.name + "."
		case "disable":
			// sentinel starts the account's old backups again once this is off
			e.Enabled, e.Paused, e.OldOff = false, false, false
			msg = "Backups are off for " + a.name + ", the ones already made are kept."
		case "pause", "resume":
			if !e.Enabled {
				return nil, errors.New("backups are not on for this account")
			}
			e.Paused = action == "pause"
			if action == "resume" {
				e.Since = time.Now()
			}
			msg = map[bool]string{true: "Backups are paused for ", false: "Backups continue for "}[e.Paused] + a.name + "."
		}
		return msg, v2.SaveEnrolled(a.ctx, e)
	}
}

// stopOnSignal stops our containers when the command is told to stop
func stopOnSignal() (end func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		for range ch {
			v2.StopAll()
		}
	}()
	return func() { signal.Stop(ch); close(ch) }
}

func echo(args []string) io.Writer {
	if cli.HasFlag(args, "--json") || cli.HasFlag(args, "--quiet") || forUser() {
		return nil
	}
	return os.Stdout
}

var errSuspended = errors.New("the account is suspended")

func run(args []string) (any, error) {
	defer stopOnSignal()()
	if cli.HasFlag(args, "--due") {
		if _, limited := cli.Value(args, "--reseller="); limited {
			return nil, errors.New("--due is for all accounts")
		}
		return runDue(time.Now())
	}
	a, err := pick(args)
	if err != nil {
		return nil, err
	}
	res, err := backupOne(a, echo(args))
	if err != nil {
		return nil, err
	}
	if res.Status == "failed" || res.Status == "cancelled" {
		return nil, errors.New(res.Detail)
	}
	if cli.HasFlag(args, "--json") {
		return res, nil
	}
	return "Backup finished: " + res.Detail, nil
}

// backupOne is one backup with everything around it: the old system's lock, messages and the switch from it
func backupOne(a account, out io.Writer) (v2.Result, error) {
	if a.suspended() {
		return v2.Result{}, errSuspended
	}
	if v2.LoadEnrolled(a.ctx).Moved != nil {
		return v2.Result{}, v2.ErrMoved
	}
	c, err := settingsFor(a)
	if err != nil {
		return v2.Result{}, err
	}
	if v2.LoadState(a.ctx).Busy() != nil {
		return v2.Result{}, v2.ErrBusy
	}
	// the old backup of the same account must not run at the same time
	old, err := os.OpenFile("/run/lock/openpanel-docker-backup-"+a.ctx+".lock", os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err == nil {
		defer old.Close()
		if syscall.Flock(int(old.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			return v2.Result{}, errors.New("the old backup of this account is running")
		}
	}
	j, err := v2.Open(a.ctx, "backup", c, out)
	if err != nil {
		if !errors.Is(err, v2.ErrBusy) {
			v2.NoteFailure(a.ctx, err)
			tell(a, c, v2.Result{Status: "failed", Detail: err.Error()})
		}
		return v2.Result{}, err
	}
	res := j.Run()
	if (res.Status == "ok" || res.Status == "warning") && j.Checked() {
		switchOld(a, j)
		j.Adopted()
	}
	j.Close(res.Status, res.Detail)
	tell(a, c, res)
	return res, nil
}

// switchOld turns the account's old backups off, now that a new one was made and checked
func switchOld(a account, j *v2.Job) {
	defer conf.Lock("backups-v2-enroll/" + a.ctx)()
	e := v2.LoadEnrolled(a.ctx)
	if !e.Enabled || e.OldOff {
		return
	}
	// the old backups save everything, so they stay for as long as these leave something out
	if left := j.Config.Include.Missing(); len(left) > 0 {
		j.Say("WARNING: the old backups stay on, these leave out: %s", strings.Join(left, ", "))
		return
	}
	e.OldOff = true
	if err := v2.SaveEnrolled(a.ctx, e); err != nil {
		j.Say("WARNING: the old backups are still on: %v", err)
		return
	}
	j.Say("The old backups of this account are off from now on")
	if podman.CtxIsRunning(a.ctx, "backup") {
		podman.Ctx(a.ctx, "stop", "backup").Quiet().Run()
	}
}

func tell(a account, c v2.Config, res v2.Result) {
	if res.Status == "cancelled" {
		return
	}
	title := map[string]string{"ok": "Backup finished", "warning": "Backup finished with warnings", "failed": "Backup failed"}[res.Status]
	c.Tell(res.Status != "ok", title+": "+a.name, res.Detail)
	if res.Status == "failed" && c.Source() == "admin" {
		sh.Opencli("sentinel", "--action=docker_backup", "--severity=critical", "--title=Backup failed",
			"--message=Backup failed for user "+a.name+". "+res.Detail, "--details="+ojson.Compact(ojson.New().Set("username", a.name))).Quiet().Background()
	}
}

// due are the enrolled accounts whose schedule came up since their last run
func due(all []account, now time.Time) []account {
	var out []account
	for _, a := range all {
		e := v2.LoadEnrolled(a.ctx)
		if !e.Enabled || e.Paused || a.suspended() {
			continue
		}
		c, ok, err := v2.ForAccount(a.ctx, a.owner)
		if err != nil || !ok || !c.Enabled {
			continue
		}
		s, err := v2.ParseSchedule(c.Schedule)
		if err != nil {
			continue
		}
		last := e.Since
		if t := v2.LoadState(a.ctx).LastRun; t.After(last) {
			last = t
		}
		if s.Due(last, now) {
			out = append(out, a)
		}
	}
	return out
}

var (
	clusterState = "/etc/openpanel/openadmin/cluster/cluster.json"
	// openadmin writes it after every boot, once the master said which accounts were recovered on another server
	returnChecked = "/run/openpanel-backups-checked"
	procUptime    = "/proc/uptime"
)

// waitsForMaster is true on a slave that just booted, an account recovered elsewhere meanwhile must not be backed up here too.
// A master that is down stops it for 30 minutes only
func waitsForMaster() bool {
	var st struct {
		Role string `json:"role"`
	}
	b, err := os.ReadFile(clusterState)
	if err != nil || json.Unmarshal(b, &st) != nil || st.Role != "slave" || conf.IsFile(returnChecked) {
		return false
	}
	b, _ = os.ReadFile(procUptime)
	up, _, _ := strings.Cut(string(b), " ")
	sec, err := strconv.ParseFloat(up, 64)
	return err == nil && sec < 30*60
}

func runDue(now time.Time) (any, error) {
	if waitsForMaster() {
		return "", nil
	}
	unlock, ok := conf.TryLock("backups-v2-due")
	if !ok {
		return "", nil
	}
	defer unlock()
	all, err := readAccounts()
	if err != nil {
		return nil, err
	}
	list := due(all, now)
	n := min(max(runtime.NumCPU()/2, 1), 4)
	if c, ok, _ := v2.LoadConfig(""); ok && c.Limits.Parallel > 0 {
		n = c.Limits.Parallel
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	failed := []string{}
	slots := make(chan struct{}, n)
	for _, a := range list {
		slots <- struct{}{}
		if v2.Stopped() {
			<-slots
			break
		}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			if res, err := backupOne(a, nil); err != nil || res.Status == "failed" {
				mu.Lock()
				failed = append(failed, a.name)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(list) == 0 {
		return "No backups are due.", nil
	}
	if len(failed) > 0 {
		slices.Sort(failed)
		return nil, fmt.Errorf("%d of %d backups failed: %s", len(failed), len(list), strings.Join(failed, ", "))
	}
	return fmt.Sprintf("Backed up %d accounts.", len(list)), nil
}

func cancel(args []string) (any, error) {
	a, err := pick(args)
	if err != nil {
		return nil, err
	}
	if forUser() {
		// scheduled backups are the administrator's
		return "The restore was told to stop.", v2.Cancel(a.ctx, "restore")
	}
	return "The running backup was told to stop.", v2.Cancel(a.ctx)
}

// status is small and quick, the user panel asks every few seconds
func status(args []string) (any, error) {
	a, err := pick(args)
	if err != nil {
		return nil, err
	}
	type progress struct {
		Action  string    `json:"action"`
		Step    string    `json:"step"`
		Percent int       `json:"percent"`
		Started time.Time `json:"started"`
	}
	e, s := v2.LoadEnrolled(a.ctx), v2.LoadState(a.ctx)
	out := struct {
		Enabled   bool       `json:"enabled"`
		Paused    bool       `json:"paused"`
		Progress  *progress  `json:"progress"`
		LastRun   *time.Time `json:"last_run"`
		LastOK    *time.Time `json:"last_ok"`
		Snapshots int        `json:"snapshots"`
	}{e.Enabled, e.Paused, nil, when(s.LastRun), when(s.LastOK), len(v2.Snapshots(a.ctx))}
	if r := s.Busy(); r != nil {
		out.Progress = &progress{r.Action, r.Step, r.Percent, r.Started}
	}
	return out, nil
}

func list(args []string) (any, error) {
	a, err := pick(args)
	if err != nil {
		return nil, err
	}
	return v2.Snapshots(a.ctx), nil
}

// pickSnapshot finds --account and --snapshot
func pickSnapshot(args []string) (account, v2.Snapshot, error) {
	a, err := pick(args)
	if err != nil {
		return a, v2.Snapshot{}, err
	}
	id, _ := cli.Value(args, "--snapshot=")
	s, err := v2.Find(a.ctx, id)
	return a, s, err
}

func files(args []string) (any, error) {
	a, s, err := pickSnapshot(args)
	if err != nil {
		return nil, err
	}
	p, _ := cli.Value(args, "--path=")
	return v2.List(a.ctx, s.ID, p)
}

// kindOf is the type as the engine calls it
func kindOf(args []string) (string, error) {
	k, _ := cli.Value(args, "--type=")
	if k == "vhost" {
		return "vhosts", nil
	}
	if k != "all" && (k == "vhosts" || !slices.Contains(v2.RestoreKinds, k)) {
		return "", errors.New("--type has to be files, database, mailbox, dns, vhost, crons or all")
	}
	return k, nil
}

func items(args []string) []string {
	var out []string
	for _, x := range args {
		if v, ok := strings.CutPrefix(x, "--item="); ok && v != "" {
			out = append(out, v)
		}
	}
	return out
}

func restore(args []string) (any, error) {
	a, s, err := pickSnapshot(args)
	if err != nil {
		return nil, err
	}
	kind, err := kindOf(args)
	if err != nil {
		return nil, err
	}
	for _, x := range args {
		// an item that got lost must not turn into everything
		if x == "--item=" || x == "--item" {
			return nil, errors.New("--item is empty")
		}
	}
	mode, given := cli.Value(args, "--mode=")
	if given && mode != "overwrite" && mode != "exact" {
		return nil, errors.New("--mode has to be overwrite or exact")
	}
	if a.suspended() {
		return nil, errSuspended
	}
	c, err := readingFor(a)
	if err != nil {
		return nil, err
	}
	defer stopOnSignal()()
	if mode == "exact" {
		// files that are not in the old backup get deleted, so the way back is made first
		res, err := backupOne(a, echo(args))
		if err != nil {
			return nil, fmt.Errorf("nothing was restored, a backup of the current state is needed first: %w", err)
		}
		if res.Status != "ok" && res.Status != "warning" {
			err := errors.New("nothing was restored, a backup of the current state is needed first: " + res.Detail)
			if forUser() {
				err = errors.New("nothing was restored, a backup of the current state is needed first and it failed")
			}
			return nil, err
		}
		if _, err := v2.Find(a.ctx, s.ID); err != nil {
			return nil, errors.New("this backup was just removed because of its age, nothing was restored")
		}
	}
	j, err := v2.Open(a.ctx, "restore", c, echo(args))
	if err != nil {
		return nil, err
	}
	what := kind
	if its := items(args); len(its) > 0 {
		what += " " + strings.Join(its, ", ")
	}
	j.Say("Restoring %s from backup %.8s of %s", what, s.ID, s.Time.Format("2006-01-02 15:04"))
	n, err := j.Restore(s, kind, items(args), mode == "exact")
	return finish(j, fmt.Sprintf("Restored %s, %d done.", what, n), err)
}

func finish(j *v2.Job, good string, err error) (any, error) {
	switch {
	case errors.Is(err, v2.ErrCancelled):
		j.Close("cancelled", "Cancelled.")
	case err != nil:
		j.Say("ERROR: %v", err)
		j.Close("failed", err.Error())
	default:
		j.Close("ok", good)
	}
	return good, err
}

func download(args []string) (any, error) {
	a, s, err := pickSnapshot(args)
	if err != nil {
		return nil, err
	}
	kind, err := kindOf(args)
	if err != nil {
		return nil, err
	}
	c, err := readingFor(a)
	if err != nil {
		return nil, err
	}
	item, _ := cli.Value(args, "--item=")
	defer stopOnSignal()()
	return nil, v2.Download(a.ctx, c, s, kind, item, os.Stdout)
}

func remove(args []string) (any, error) {
	a, s, err := pickSnapshot(args)
	if err != nil {
		return nil, err
	}
	return with(a, "delete", args, func(j *v2.Job) (string, error) {
		return "Backup " + s.ID[:8] + " was deleted.", j.Delete(s.ID)
	})
}

// with runs something on the account's backups where they are
func with(a account, action string, args []string, fn func(*v2.Job) (string, error)) (any, error) {
	c, err := readingFor(a)
	if err != nil {
		return nil, err
	}
	defer stopOnSignal()()
	j, err := v2.Open(a.ctx, action, c, echo(args))
	if err != nil {
		return nil, err
	}
	good, err := fn(j)
	return finish(j, good, err)
}

func maintain(action string) func([]string) (any, error) {
	return func(args []string) (any, error) {
		a, err := pick(args)
		if err != nil {
			return nil, err
		}
		return with(a, action, args, func(j *v2.Job) (string, error) {
			switch action {
			case "prune":
				if err := j.Forget(); err != nil {
					return "", err
				}
				if err := j.Prune(); err != nil {
					return "", err
				}
				return "Old backups were removed and their space was freed.", j.Refresh()
			case "check":
				return "The backups are fine.", j.Check()
			case "unlock":
				return "The backups are unlocked.", j.Unlock()
			}
			n, err := j.Reindex()
			return fmt.Sprintf("The list of backups was read again, %d file lists were made.", n), err
		})
	}
}

func stats(args []string) (any, error) {
	a, err := pick(args)
	if err != nil {
		return nil, err
	}
	c, err := readingFor(a)
	if err != nil {
		return nil, err
	}
	defer stopOnSignal()()
	return v2.Stats(a.ctx, c)
}

func key(args []string) (any, error) {
	if _, limited := cli.Value(args, "--reseller="); limited {
		return nil, errors.New("only the administrator can see the keys")
	}
	var list []account
	if cli.HasFlag(args, "--all") {
		all, err := readAccounts()
		if err != nil {
			return nil, err
		}
		list = all
	} else {
		a, err := pick(args)
		if err != nil {
			return nil, err
		}
		list = []account{a}
	}
	out := []v2.Key{}
	for _, a := range list {
		k, err := v2.LoadKey(a.ctx)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

func history(args []string) (any, error) {
	a, err := pick(args)
	if err != nil {
		return nil, err
	}
	n := 50
	if v, ok := cli.Value(args, "--lines="); ok {
		if n, err = strconv.Atoi(v); err != nil || n < 1 {
			return nil, errors.New("--lines has to be a number")
		}
	}
	return v2.History(a.ctx, n), nil
}
