// ##############################################################################
// Script Name: internal/backupsv2/run.go
// Description: Runs one backup and everything that follows it.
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
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Result is how a run ended
type Result struct {
	Status   string `json:"status"`
	Snapshot string `json:"snapshot"`
	Detail   string `json:"detail"`
}

type summary struct {
	Type     string  `json:"message_type"`
	Snapshot string  `json:"snapshot_id"`
	Files    int64   `json:"total_files_processed"`
	Bytes    int64   `json:"total_bytes_processed"`
	Added    int64   `json:"data_added_packed"`
	Duration float64 `json:"total_duration"`
}

// Run makes a backup. Nothing old is removed unless everything in this one is good
func (j *Job) Run() (res Result) {
	res.Status = "failed"
	fail := func(err error) Result {
		if errors.Is(err, ErrCancelled) || j.cancelled() {
			res.Status, res.Detail = "cancelled", "The backup was cancelled."
			return res
		}
		res.Detail = err.Error()
		j.Say("ERROR: %v", err)
		return res
	}
	j.state.LastRun = j.start
	if t := j.Config.target(j.key.Folder); t != j.state.Target {
		j.state.Target, j.state.LastCheck, j.state.LastPrune = t, time.Time{}, time.Time{}
	}
	j.state.Source = j.Config.Source()
	if j.Config.moved {
		j.state.Source = "kit"
	}
	defer func() {
		if res.Status == "failed" {
			j.state.LastError = res.Detail
		} else if res.Status != "cancelled" {
			j.state.LastError, j.state.LastOK = "", j.start
		}
	}()

	// settings that are off are not checked for this, a run by hand uses them too
	if j.Config.Include == (Include{}) {
		return fail(errNothing)
	}
	work, err := j.workDir()
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(work)
	j.step("collect", 0)
	m, mounts, err := j.collect(work)
	if err != nil {
		return fail(err)
	}
	if j.cancelled() {
		return fail(ErrCancelled)
	}

	sum, warn, err := j.backup(work, mounts, len(m.Failed) > 0)
	if err != nil {
		return fail(err)
	}
	res.Snapshot = sum.Snapshot
	var warnings []string
	if warn != "" {
		warnings = append(warnings, warn)
	}
	if j.Config.SkipIfUnchanged && len(m.Failed) == 0 && j.unchanged(sum.Snapshot) {
		if _, err := j.restic(call{}, "forget", sum.Snapshot); err != nil {
			return fail(err)
		}
		sum.Snapshot, res.Snapshot = "", ""
		j.Say("Nothing changed since the last backup")
	} else {
		j.Say("Backup %.8s: %d files, %s, %s sent", sum.Snapshot, sum.Files, Size(sum.Bytes), Size(sum.Added))
		if err := j.index(sum.Snapshot, &m); err != nil {
			warnings = append(warnings, "the file list could not be made: "+err.Error())
		}
	}
	if len(m.Failed) > 0 {
		j.refresh()
		return fail(fmt.Errorf("not everything was saved, failed databases: %s. Old backups were kept", strings.Join(m.Failed, ", ")))
	}

	if err := j.forget(); err != nil {
		if errors.Is(err, ErrCancelled) {
			return fail(err)
		}
		warnings = append(warnings, "old backups were not removed: "+err.Error())
	} else if err := j.maintain(); err != nil {
		if errors.Is(err, ErrCancelled) {
			return fail(err)
		}
		return fail(err)
	}
	if err := j.refresh(); err != nil {
		warnings = append(warnings, "the list of backups could not be refreshed: "+err.Error())
	}
	j.stats()
	res.Status, res.Detail = "ok", fmt.Sprintf("%d files, %s, %s sent", sum.Files, Size(sum.Bytes), Size(sum.Added))
	if sum.Snapshot == "" {
		res.Detail = "Nothing changed since the last backup."
	}
	if len(warnings) > 0 {
		res.Status, res.Detail = "warning", res.Detail+"; "+strings.Join(warnings, "; ")
		j.Say("WARNING: %s", strings.Join(warnings, "; "))
	}
	return res
}

func (j *Job) workDir() (string, error) {
	dir := accountState(j.Ctx) + "/work"
	os.RemoveAll(dir)
	return dir, os.MkdirAll(dir, 0o700)
}

// backup sends the snapshot and makes the repository first when there is none
func (j *Job) backup(work string, mounts []string, incomplete bool) (summary, string, error) {
	args := []string{"backup", "/backup", "--json", "--host", j.host(), "--group-by", "host"}
	if incomplete {
		// its own group in forget, so a week of failures can't push the good ones out
		args = append(args, "--tag", "incomplete")
	}
	for _, p := range j.Config.Exclude {
		args = append(args, "--exclude="+scoped(p))
	}
	for _, p := range j.Config.IExclude {
		args = append(args, "--iexclude="+scoped(p))
	}
	if j.Config.ExcludeRegexp != "" && j.Config.Include.Files {
		n, err := j.regexpExcludes(work, mounts)
		if err != nil {
			return summary{}, "", err
		}
		if n > 0 {
			args = append(args, "--exclude-file", "/exclude")
			mounts = append(mounts, work+"-exclude:/exclude:ro")
			defer os.Remove(work + "-exclude")
		}
	}
	var sum summary
	out := j.progress("upload", func(l []byte) {
		var s summary
		if json.Unmarshal(l, &s) == nil && s.Type == "summary" {
			sum = s
		}
	})
	warn := ""
	j.step("upload", 0)
	code, err := j.restic(call{mounts: mounts, stdout: out}, args...)
	if code == codeNoRepo {
		if len(Snapshots(j.Ctx)) > 0 {
			warn = "the earlier backups are not at this destination, a new full backup was made"
		}
		j.Say("Creating the repository %s", j.key.Folder)
		if _, err := j.restic(call{}, "init"); err != nil {
			return sum, "", err
		}
		code, err = j.restic(call{mounts: mounts, stdout: out}, args...)
	}
	if code == codeSomeFiles && sum.Snapshot != "" {
		return sum, strings.TrimPrefix(warn+"; some files could not be read, see the log", "; "), nil
	}
	return sum, warn, err
}

// scoped keeps a pattern to the website files, "*.sql" must not drop our own database dumps
func scoped(p string) string {
	if strings.HasPrefix(p, "/") {
		return "/backup/html" + p
	}
	return "/backup/html/**/" + p
}

// regexpExcludes lists the files the old style expression skips
func (j *Job) regexpExcludes(work string, mounts []string) (int, error) {
	re, err := regexp.Compile(j.Config.ExcludeRegexp)
	if err != nil {
		return 0, err
	}
	f, err := os.OpenFile(work+"-exclude", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	total := 0
	// dumps and our own files are not the account's choice, the old backups matched only what was mounted
	for _, m := range mounts[1:] {
		p := strings.Split(m, ":")
		n, err := WriteExcludes(f, p[0], p[1], re)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// forget applies the retention, it never removes the newest backup
func (j *Job) forget() error {
	if s := Snapshots(j.Ctx); j.action != "backup" && len(s) > 0 && s[0].Incomplete {
		return errors.New("the last backup is not complete, so the old ones are kept")
	}
	keep := j.Config.Retention.args()
	if len(keep) == 0 {
		return nil
	}
	j.step("cleanup", 0)
	_, err := j.restic(call{}, append([]string{"forget", "--group-by", "host,tags", "--host", j.host()}, keep...)...)
	return err
}

// maintain prunes and checks when it is time, a check that fails makes the run fail
func (j *Job) maintain() error {
	if time.Since(j.state.LastPrune) >= days(j.Config.Prune.EveryDays) {
		if j.state.LastPrune.IsZero() {
			// nothing to remove yet on a new repository
			j.state.LastPrune = j.start
		} else if err := j.Prune(); err != nil {
			return fmt.Errorf("cleanup failed: %w", err)
		}
	}
	if time.Since(j.state.LastCheck) >= days(j.Config.Check.EveryDays) {
		if err := j.Check(); err != nil {
			return fmt.Errorf("the check of the backups failed: %w", err)
		}
	}
	return nil
}

func days(n int) time.Duration { return time.Duration(n)*24*time.Hour - time.Hour }

// Prune frees the space of removed backups
func (j *Job) Prune() error {
	j.step("cleanup", 0)
	_, err := j.restic(call{}, "prune", "--max-unused", strconv.Itoa(j.Config.Prune.MaxUnusedPercent)+"%")
	if err == nil {
		j.state.LastPrune = time.Now()
		j.Say("Space of removed backups was freed")
	}
	return err
}

// Forget applies the retention now
func (j *Job) Forget() error { return j.forget() }

// Check verifies the repository and reads part of its data back
func (j *Job) Check() error {
	j.step("check", 0)
	args := []string{"check"}
	if p := j.Config.Check.ReadPercent; p > 0 {
		args = append(args, "--read-data-subset", strconv.Itoa(p)+"%")
	}
	_, err := j.restic(call{}, args...)
	if err == nil {
		j.state.LastCheck = time.Now()
		j.Say("The backups were checked")
	}
	return err
}

// Unlock removes restic's locks, the account's own lock proves nothing of ours uses them
func (j *Job) Unlock() error {
	_, err := j.restic(call{}, "unlock", "--remove-all")
	return err
}

// Checked tells if the backups passed a check since the account moved to v2
func (j *Job) Checked() bool { return !j.state.LastCheck.IsZero() }

// Delete removes one backup, its space is freed by the next cleanup
func (j *Job) Delete(id string) error {
	s, err := Find(j.Ctx, id)
	if err != nil {
		return err
	}
	if _, err := j.restic(call{}, "forget", s.ID); err != nil {
		return err
	}
	return j.refresh()
}

// Refresh reads the list of backups again
func (j *Job) Refresh() error { return j.refresh() }

// unchanged compares a new backup with the one before. Restic's own option looks at the times of our dump files, which are always new
func (j *Job) unchanged(id string) bool {
	old := Snapshots(j.Ctx)
	if len(old) == 0 || old[0].Incomplete {
		return false
	}
	same, seen := false, false
	out := &lineWriter{fn: func(l []byte) {
		var d struct {
			Type string `json:"message_type"`
			Path string `json:"path"`
		}
		if json.Unmarshal(l, &d) != nil {
			return
		}
		switch {
		case d.Type == "statistics" && !seen:
			same = true
		// it has the time of the backup
		case d.Type == "change" && d.Path != "/backup/account/manifest.env":
			seen = true
		}
	}}
	_, err := j.restic(call{stdout: out}, "diff", "--json", old[0].ID, id)
	return err == nil && same
}

// Stats asks the repository how much it takes
func Stats(ctx string, c Config) (map[string]any, error) {
	j := &Job{Ctx: ctx, Config: c, Log: &bytes.Buffer{}, state: LoadState(ctx), name: fmt.Sprintf("backupsv2-%s-stats-%d", ctx, os.Getpid())}
	if err := j.connect(); err != nil {
		return nil, err
	}
	return j.stats()
}

func (j *Job) stats() (map[string]any, error) {
	var b strings.Builder
	if _, err := j.restic(call{stdout: &b}, "stats", "--no-lock", "--mode", "raw-data", "--json"); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(b.String())), &out); err != nil {
		return nil, err
	}
	if n, ok := out["total_size"].(float64); ok {
		j.state.RepoBytes = int64(n)
	}
	out["last_check"], out["last_prune"], out["folder"] = j.state.LastCheck, j.state.LastPrune, j.key.Folder
	return out, nil
}

// testTime is less than the 2 minutes OpenAdmin waits for an answer
const testTime = 45 * time.Second

// Test writes a tiny backup to the destination and removes it, so a login that can only read fails here
func (c Config) Test() error {
	dir, err := os.MkdirTemp("", "backupsv2-test-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	j := &Job{Ctx: "connection-test", Config: c, Log: &bytes.Buffer{}, name: fmt.Sprintf("backupsv2-test-%d", os.Getpid()), key: Key{Folder: "connection-test", Password: "openpanel-test"}, deadline: time.Now().Add(testTime)}
	old := StateDir
	StateDir = dir
	defer func() { StateDir = old }()
	if err := os.MkdirAll(accountState(j.Ctx)+"/cache", 0o700); err != nil {
		return err
	}
	if j.repo, err = c.Repo(j.key.Folder); err != nil {
		return err
	}
	if j.hosts, err = c.pins(); err != nil {
		return err
	}
	if code, err := j.restic(call{}, "cat", "config"); code == codeNoRepo {
		if _, err := j.restic(call{}, "init"); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if _, err := j.restic(call{}, "backup", "/etc/hostname", "--host", "connection-test"); err != nil {
		return err
	}
	_, err = j.restic(call{}, "forget", "--keep-last", "1", "--host", "connection-test", "--group-by", "host", "--prune")
	return err
}

// Size is a number of bytes for people
func Size(n int64) string {
	if n < 1024 {
		return strconv.FormatInt(n, 10) + " B"
	}
	f, i := float64(n)/1024, 0
	for ; f >= 1024 && i < 4; i++ {
		f /= 1024
	}
	return fmt.Sprintf("%.1f %ciB", f, "KMGTP"[i])
}
