// ##############################################################################
// Script Name: internal/commands/update/update_handover.go
// Description: Check if update is available, install updates.
// Usage: opencli update [--check | --force [--no-restart] | --admin | --panel | --cli | --translations | --system | --modules | --compose | --env | --php | --wp | --ols | --litespeed | --apache | --clamav | --phpmyadmin | --postgres | --skeleton | --ssh | --varnish | --cron | --caddy]
// Author: Stefan Pejcic
// Created: 10.10.2023
// Last Modified: 18.12.2026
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

package update

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

// vars so tests can change them
var (
	handoverFile    = "/run/openadmin.handover"
	handoverErrFile = "/run/openadmin.handover.err"
	adminUnit       = "/etc/systemd/system/admin.service"
	handoverWait    = 2 * time.Minute // openadmin itself gives up after 90s

	adminMainPID = func() string {
		return sh.C("systemctl", "show", "-p", "MainPID", "--value", "admin").NoErr().Str()
	}
	signalAdmin = func(pid string) bool { return sh.C("kill", "-HUP", pid).Quiet().OK() }
)

// allowHandover lets OpenAdmin tell systemd its new pid, takes effect from the next start of the admin service
func (u *updater) allowHandover() {
	dropin := adminUnit + ".d/openpanel-handover.conf"
	if !isFile(adminUnit) || isFile(dropin) {
		return
	}
	os.MkdirAll(filepath.Dir(dropin), 0o755)
	if err := os.WriteFile(dropin, []byte("# lets opencli update switch OpenAdmin to a new version without a restart\n[Service]\nNotifyAccess=main\n"), 0o644); err != nil {
		u.warn("Could not write " + dropin + ": " + err.Error())
		return
	}
	sh.C("systemctl", "daemon-reload").Quiet().Run()
}

// handoverPID is the running OpenAdmin's pid when it can hand over, versions before 2.0.39 can't and SIGHUP would just kill them
func handoverPID() string {
	pid := adminMainPID()
	if pid == "" || pid == "0" || strings.TrimSpace(conf.Read(handoverFile)) != pid {
		return ""
	}
	return pid
}

// handOverOpenadmin swaps the binary and has the running OpenAdmin pass its port to it, admins stay logged in and open requests finish
func (u *updater) handOverOpenadmin(pid, newBin, path string, noLog bool) bool {
	old := path + ".old"
	os.Remove(old)
	if err := os.Link(path, old); err != nil {
		os.Remove(newBin)
		u.updateError("Failed to keep a copy of " + path + ", kept the previous OpenAdmin binary")
		return false
	}
	defer os.Remove(old)
	if os.Rename(newBin, path) != nil {
		os.Remove(newBin)
		u.updateError("Failed to replace " + path + ", kept the previous OpenAdmin binary")
		return false
	}
	os.Remove(handoverErrFile)

	reason := "no answer from the running OpenAdmin"
	if signalAdmin(pid) {
		for end := time.Now().Add(handoverWait); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
			if now := handoverPID(); now != "" && now != pid {
				os.Remove(openadminRestartFlag)
				u.say(noLog, "[✔] OpenAdmin switched to the new version without a restart")
				return true
			}
			if r := strings.TrimSpace(conf.Read(handoverErrFile)); r != "" {
				reason = r
				break
			}
		}
	}
	if why, busy := strings.CutPrefix(reason, "busy: "); busy {
		os.WriteFile(openadminRestartFlag, []byte("Restart needed\n"), 0o644)
		u.say(noLog, "[!] OpenAdmin updated, but "+why+", restart the 'admin' service later to apply it")
		return true
	}
	os.Rename(old, path)
	u.updateError("OpenAdmin could not switch to the new version (" + strings.TrimPrefix(reason, "failed: ") + "), the previous one keeps running")
	return false
}
