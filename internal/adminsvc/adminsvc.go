// ##############################################################################
// Script Name: internal/adminsvc/adminsvc.go
// Description: Apply OpenAdmin settings without a restart: the running OpenAdmin hands its port to a fresh process.
// Usage: imported by opencli api, license and db-password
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

package adminsvc

import (
	"os"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

// Result of Reload
type Result int

const (
	// Reloaded: a fresh OpenAdmin took over the port, admins stayed logged in and open requests finished
	Reloaded Result = iota
	// Restarted: the running OpenAdmin can't hand over (before 2.0.39, or the handover failed), the service was restarted
	Restarted
	// Later: OpenAdmin is moving an account between servers, a restart would break it, the restart notice is set
	Later
	// Failed: the restart failed too
	Failed
	// Stopped: OpenAdmin isn't running, it reads the settings when it starts
	Stopped
)

// vars so tests can change them
var (
	HandoverFile    = "/run/openadmin.handover"
	HandoverErrFile = "/run/openadmin.handover.err"
	RestartFlag     = "/root/openadmin_restart_needed"
	// openadmin itself gives up after 90s
	HandoverWait = 2 * time.Minute

	MainPID = func() string {
		return sh.C("systemctl", "show", "-p", "MainPID", "--value", "admin").NoErr().Str()
	}
	Signal  = func(pid string) bool { return sh.C("kill", "-HUP", pid).Quiet().OK() }
	Restart = func() bool { return sh.C("systemctl", "restart", "admin").Quiet().Run() == nil }
	Active  = func() bool { return sh.C("systemctl", "is-active", "--quiet", "admin").OK() }
)

// handoverPID is the running OpenAdmin's pid when it can hand over, SIGHUP would just kill an older one
func handoverPID() string {
	pid := strings.TrimSpace(MainPID())
	if pid == "" || pid == "0" || strings.TrimSpace(conf.Read(HandoverFile)) != pid {
		return ""
	}
	return pid
}

// Reload makes OpenAdmin read its settings again, a stopped OpenAdmin is left stopped
func Reload() Result {
	if !Active() {
		return Stopped
	}
	pid := handoverPID()
	if pid == "" {
		return restart()
	}
	os.Remove(HandoverErrFile)
	if !Signal(pid) {
		return restart()
	}
	for end := time.Now().Add(HandoverWait); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if now := handoverPID(); now != "" && now != pid {
			os.Remove(RestartFlag)
			return Reloaded
		}
		if r := strings.TrimSpace(conf.Read(HandoverErrFile)); r != "" {
			if strings.HasPrefix(r, "busy: ") {
				os.WriteFile(RestartFlag, []byte("Restart needed\n"), 0o644)
				return Later
			}
			break
		}
	}
	return restart()
}

func restart() Result {
	if Restart() {
		os.Remove(RestartFlag)
		return Restarted
	}
	return Failed
}

// Message describes r for the command's output
func Message(r Result) string {
	switch r {
	case Reloaded:
		return "OpenAdmin reloaded without a restart"
	case Restarted:
		return "OpenAdmin restarted"
	case Stopped:
		return "OpenAdmin is not running, it applies the change when it starts"
	case Later:
		return "OpenAdmin is moving an account between servers, restart the 'admin' service after it to apply the change"
	}
	return "Failed to restart OpenAdmin, run: systemctl restart admin"
}
