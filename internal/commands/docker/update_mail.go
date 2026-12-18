// ##############################################################################
// Script Name: internal/commands/docker/update_mail.go
// Description: docker-update for the mail stack: the new mailserver is checked first and the old one comes back if it does not start.
// Usage: opencli docker-update ghcr.io/docker-mailserver/docker-mailserver:latest
// Author: Stefan Pejcic
// Created: 18.12.2026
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

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"opencli/internal/podman"
	"opencli/internal/sh"
)

const (
	updMailCompose   = "/usr/local/mail/openmail/compose.yml"
	updMailContainer = "openadmin_mailserver"
)

var (
	updMailQueueWait = 2 * time.Minute
	updMailStartWait = 3 * time.Minute
)

// root's containers come from /root/docker-compose.yml or the mail stack, compose has to run where the container was created
func updComposeDir(ctx, cname string) string {
	dir := filepath.Dir(podman.ComposeFile(ctx))
	if ctx != "root" {
		return dir
	}
	wd := podman.Ctx(ctx, "inspect", "-f", `{{index .Config.Labels "com.docker.compose.project.working_dir"}}`, cname).NoErr().Str()
	for _, f := range []string{"compose.yml", "docker-compose.yml"} {
		if st, err := os.Stat(filepath.Join(wd, f)); wd != "" && err == nil && st.Mode().IsRegular() {
			return wd
		}
	}
	return dir
}

// the last line of a command's output, what explains a failure
func updLastLine(out string) string {
	ls := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(ls[len(ls)-1])
}

// how many messages postfix is receiving or sending right now, deferred ones wait in the mail-state volume and survive the recreate
func updMailInFlight(queueJSON string) int {
	n := 0
	for _, l := range strings.Split(queueJSON, "\n") {
		if strings.Contains(l, `"queue_name": "active"`) || strings.Contains(l, `"queue_name": "incoming"`) ||
			strings.Contains(l, `"queue_name":"active"`) || strings.Contains(l, `"queue_name":"incoming"`) {
			n++
		}
	}
	return n
}

// the reason the new image can't run the mailserver, empty when postfix and dovecot are in it
func (u *updState) mailImageBroken(store, image string) string {
	id := u.imageID(store, image)
	if id == "" {
		return "the image is not in the store"
	}
	for _, c := range [][]string{{"postconf", "-h", "mail_version"}, {"dovecot", "--version"}} {
		args := append([]string{"run", "--rm", "--network", "none", "--entrypoint", c[0], id}, c[1:]...)
		if !u.storePodman(store, args...).Timeout(60 * time.Second).Quiet().OK() {
			return c[0] + " doesn't run in it"
		}
	}
	return ""
}

func (u *updState) mailWaitQueue() {
	end, told := time.Now().Add(updMailQueueWait), false
	for {
		n := updMailInFlight(sh.C("podman", "exec", updMailContainer, "postqueue", "-j").Timeout(20 * time.Second).NoErr().Str())
		if n == 0 {
			return
		}
		if time.Now().After(end) {
			u.log(fmt.Sprintf("  %d message(s) still being sent after %v, postfix finishes them after the restart", n, updMailQueueWait))
			return
		}
		if !told {
			told = true
			u.log(fmt.Sprintf("  waiting for %d message(s) being sent", n))
		}
		time.Sleep(3 * time.Second)
	}
}

// running and its healthcheck (smtp listening) passes, false right away when the container stops
func updMailHealthy(wait time.Duration) bool {
	for end := time.Now().Add(wait); ; time.Sleep(3 * time.Second) {
		if podman.IsRunning(updMailContainer) && sh.C("podman", "healthcheck", "run", updMailContainer).Timeout(30*time.Second).Quiet().OK() {
			return true
		}
		// one that exited won't pass, no need to wait for the rest of the time
		if st := podman.State(updMailContainer); time.Now().After(end) || st == "exited" || st == "stopped" || st == "dead" {
			return false
		}
	}
}

// fail2ban ignores the webmail network again, like email-server start does
func updMailAfterStart() {
	sh.Opencli("email-server", "fail2ban-ignore").Timeout(120 * time.Second).Quiet().Run()
}

// puts the mailserver back on oldImage after the new one didn't start
func (u *updState) mailRollback(store, image, oldImage, dir string) bool {
	if oldImage == "" || !u.storePodman(store, "tag", oldImage, updQualify(image)).Quiet().OK() {
		return false
	}
	sh.C("podman", "rm", "-f", "-t", "10", updMailContainer).Quiet().Run()
	if !podman.ComposeCtx("root", "up", "-d", "--no-deps", "mailserver").Dir(dir).Quiet().OK() || !updMailHealthy(updMailStartWait) {
		return false
	}
	updMailAfterStart()
	return true
}
