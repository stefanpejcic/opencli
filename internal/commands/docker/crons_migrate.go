// ##############################################################################
// Script Name: internal/commands/docker/crons_migrate.go
// Description: Moves accounts from their own cron container to opencli docker-crons.
// Usage: opencli docker-crons migrate <username|--all>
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

package docker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"opencli/internal/conf"
	"opencli/internal/crons"
	"opencli/internal/podman"
	"opencli/internal/sh"
)

var (
	// copies of the files as they were, removed with the account
	cronBackupDir = func(ctx string) string { return "/etc/openpanel/openpanel/core/users/" + ctx + "/cron-before-migrate" }
	cronTemplate  = autoComposeFile
	// opencli docker-backup starts docker-proxy before its backup container exists
	cronBackupGoing = func() bool { return sh.C("pgrep", "-f", `opencli[^ ]*( broker --exec)? docker-backu[p]`).Quiet().OK() }
	// replaced in tests
	cronPodman = func(ctx string, args ...string) bool {
		return podman.User(ctx, args...).Timeout(90 * time.Second).Quiet().OK()
	}
)

// cronFreed is the memory the containers that aren't needed anymore used right before they were stopped
var cronFreed atomic.Int64

// cronMemory is what cron uses now, with docker-proxy when no backup needs it
func (a *cronAccount) cronMemory(list []cronContainer) (bytes int64, proxy bool) {
	names := []string{"cron", "docker-proxy"}
	for _, c := range list {
		if strings.Contains(strings.Join(c.Names, " "), "backup") {
			names = names[:1]
		}
	}
	if cronBackupGoing() {
		names = names[:1]
	}
	for _, n := range names {
		var s struct {
			Memory struct{ Usage int64 } `json:"memory_stats"`
		}
		for _, c := range list {
			if c.named(n) && a.call("GET", "/containers/"+c.ID+"/stats?stream=false&one-shot=true", nil, &s, 10*time.Second) == nil {
				bytes += s.Memory.Usage
				proxy = proxy || n == "docker-proxy"
			}
		}
	}
	return bytes, proxy
}

func memoryText(bytes int64) string {
	if mb := float64(bytes) / (1 << 20); mb < 1000 {
		return fmt.Sprintf("%.0f MB", mb)
	}
	return fmt.Sprintf("%.1f GB", float64(bytes)/(1<<30))
}

func migrateCrons(who string) int {
	cronFreed.Store(0)
	var list []string
	if who == "--all" {
		files, _ := filepath.Glob(cronHomes + "/*/docker-compose.yml")
		for _, f := range files {
			list = append(list, filepath.Base(filepath.Dir(f)))
		}
	} else if list = []string{backupContext(who)}; list[0] != filepath.Base(list[0]) || strings.HasPrefix(list[0], ".") {
		fmt.Fprintln(os.Stderr, "ERROR: invalid username")
		return 1
	}
	if crons.Scheduled() && !cronRunnerAlive() {
		fmt.Println("Nothing was moved, the system cron does not start opencli docker-crons. Check the cron service.")
		return 1
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	moved, failed := 0, 0
	atOnce := make(chan struct{}, 8) // stopping the containers one by one takes minutes on a full server
	one := func(ctx string) {
		atOnce <- struct{}{}
		did, err := migrateCron(ctx)
		<-atOnce
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err != nil:
			failed++
			fmt.Printf("%s: NOT moved, its jobs still run in its own cron container: %v\n", ctx, err)
		case did:
			moved++
			fmt.Printf("%s: cron jobs moved to opencli docker-crons\n", ctx)
		case who != "--all":
			fmt.Printf("%s: already uses opencli docker-crons\n", ctx)
		}
	}
	for _, ctx := range list {
		wg.Go(func() { one(ctx) })
	}
	wg.Wait()
	if who == "--all" {
		if err := migrateCronTemplate(); err != nil {
			failed++
			fmt.Printf("New accounts still get a cron container, %s was not changed: %v\n", cronTemplate, err)
		}
		fmt.Printf("Moved %d account(s), %d could not be moved\n", moved, failed)
	}
	if freed := cronFreed.Load(); freed > 0 {
		fmt.Printf("Memory saved: %s, used until now by the cron and docker-proxy containers of moved accounts\n", memoryText(freed))
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// migrateCronTemplate takes the service out of the file new accounts start from, the admin may have edited it
func migrateCronTemplate() error {
	old := conf.Read(cronTemplate)
	if !crons.HasService(old) || !crons.Scheduled() {
		return nil
	}
	s, err := crons.RemoveService(old)
	if err != nil {
		return err
	}
	return conf.WriteInPlace(cronTemplate, s)
}

// migrateCron checks everything first, and when a step fails it puts the files and the container back.
// sentinel would stop docker-proxy an hour later, and it starts it again for an account with its own backup
func migrateCron(ctx string) (moved bool, err error) {
	home := cronHomes + "/" + ctx
	compose, ini, envFile := home+"/docker-compose.yml", home+"/crons.ini", home+"/.env"
	// a job that's in the middle of something would be started again next to itself, nothing is read or locked while waiting
	if s, err := crons.ReadHome(compose); err == nil && crons.HasService(s) && crons.Scheduled() {
		for end := time.Now().Add(cronJobWait); time.Now().Before(end); time.Sleep(5 * time.Second) {
			if !oldCronGoing(cronOldLog(ctx), time.Now()) {
				break
			}
		}
	}
	defer conf.Lock(compose)()
	defer conf.Lock(ini)()
	oldCompose, err := crons.ReadHome(compose)
	if err != nil {
		return false, err
	}
	oldIni, iniErr := crons.ReadHome(ini)
	if iniErr != nil && !os.IsNotExist(iniErr) {
		return false, iniErr
	}
	newIni := crons.NormalizeFile(oldIni)
	if !crons.HasService(oldCompose) {
		// only the file came from an older backup
		if newIni != oldIni {
			return false, conf.WriteInPlaceOwned(ini, newIni)
		}
		return false, nil
	}
	// opencli is updated before the panel, until the update adds the line nothing would run the jobs
	if !crons.Scheduled() {
		return false, errors.New("opencli docker-crons is not in " + crons.Table)
	}
	newCompose, err := crons.RemoveService(oldCompose)
	if err != nil {
		return false, err
	}
	if l := crons.Unsupported(oldIni); l != "" {
		return false, fmt.Errorf("crons.ini has a setting only the cron container supports: %s", oneLine(l))
	}
	for _, j := range crons.Parse(newIni) {
		if _, err := crons.Due(j.Schedule, time.Now(), ""); err != nil {
			return false, fmt.Errorf("job %q has an invalid schedule %q", oneLine(j.Name), oneLine(j.Schedule))
		}
	}
	jobs := crons.Parse(oldIni)
	for _, j := range jobs {
		// the container reads the first one as seconds, here it would run at other times than before
		if !strings.HasPrefix(j.Schedule, "@") && len(strings.Fields(j.Schedule)) == 5 {
			return false, fmt.Errorf("job %q has 5 fields (%s) and would run at other times than now, save it again in Cron Jobs first", oneLine(j.Name), oneLine(j.Schedule))
		}
	}
	oldEnv, err := crons.ReadHome(envFile)
	if err != nil {
		return false, err
	}
	newEnv := oldEnv
	if tz := crons.Zone(oldCompose, oldEnv); tz != "UTC" {
		newEnv = crons.SetEnv(oldEnv, "CRON_TZ", tz)
	}
	a, err := openCronAccount(ctx)
	if err != nil {
		return false, err
	}
	list, err := a.running()
	if err != nil {
		return false, err
	}
	wasUp := false
	for _, c := range list {
		wasUp = wasUp || c.named("cron")
	}
	if err := a.probe(jobs, list); err != nil {
		return false, err
	}
	dir := cronBackupDir(ctx)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	for name, text := range map[string]string{"docker-compose.yml": oldCompose, "crons.ini": oldIni, ".env": oldEnv} {
		if err := os.WriteFile(dir+"/"+name, []byte(text), 0o600); err != nil {
			return false, err
		}
	}

	freed, proxy := a.cronMemory(list)
	// stopped and not removed until the files are written, so it can be started again
	if wasUp && !cronPodman(ctx, "stop", "-t", "10", "cron") {
		cronPodman(ctx, "start", "cron")
		return false, errors.New("the cron container could not be stopped")
	}
	type edit struct{ path, old, new string }
	// the compose file is last, docker-crons takes the account over once the service isn't there
	edits := []edit{{envFile, oldEnv, newEnv}, {ini, oldIni, newIni}, {compose, oldCompose, newCompose}}
	for i, e := range edits {
		if e.new == e.old {
			continue
		}
		// the panel can save something between our read and now
		now, err := crons.ReadHome(e.path)
		if err == nil && now != e.old {
			err = errors.New(filepath.Base(e.path) + " was changed just now, try again")
		}
		if err == nil {
			err = conf.WriteInPlaceOwned(e.path, e.new)
		}
		if err != nil {
			for _, b := range edits[:i] {
				if b.new != b.old {
					conf.WriteInPlaceOwned(b.path, b.old)
				}
			}
			if wasUp {
				cronPodman(ctx, "start", "cron")
			}
			return false, err
		}
	}
	if !cronPodman(ctx, "rm", "-f", "cron") && wasUp {
		fmt.Printf("%s: the stopped cron container could not be removed, remove it with: opencli podman %s rm -f cron\n", ctx, ctx)
	}
	if proxy {
		cronPodman(ctx, "stop", "-t", "5", "docker-proxy")
	}
	cronFreed.Add(freed)
	return true, nil
}
