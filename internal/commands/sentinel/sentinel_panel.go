// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_panel.go
// Description: Starts the OpenPanel broker and file agents again when they do not answer.
// Usage: opencli sentinel
// Author: Stefan Pejcic
// Created: 22.12.2026
// Last Modified: 22.12.2026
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
package sentinel

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"opencli/internal/sh"
)

const (
	brokerUnit      = "openpanel-broker.service"
	systemAgentUnit = "openpanel-fsagent-system.socket"
	panelHelperBin  = "/usr/local/opencli/opencli"
)

// vars so tests can change them
var (
	panelHelperRun  = func(args ...string) bool { return tmo(20, args[0], args[1:]...).Quiet().Run() == nil }
	agentSocketDir  = "/run/openpanel/fs"
	panelHelperWait = time.Second
)

// brokerAnswers runs a harmless command through the broker, active in systemd doesn't mean it still answers
func brokerAnswers() bool {
	return panelHelperRun("env", "OPENCLI_BROKER=/run/openpanel/broker/broker.sock", panelHelperBin, "version")
}

// panelHelper is a unit OpenPanel can't work without and how to tell that it does
type panelHelper struct {
	unit, name string
	ok         func() bool
}

// panelSocketsUp are the active ones of units, swapped out in tests
var panelSocketsUp = func(units []string) map[string]bool {
	if len(units) == 0 {
		return nil
	}
	return activeUnits(units, sh.C("systemctl", append([]string{"is-active"}, units...)...).NoErr().Str())
}

// activeUnits reads what systemctl is-active prints, one state per unit in the same order
func activeUnits(units []string, out string) map[string]bool {
	up := map[string]bool{}
	states := lines(out)
	// anything else can't be matched to units, each is then asked on its own
	if len(states) != len(units) {
		return up
	}
	for i, u := range units {
		if strings.TrimSpace(states[i]) == "active" {
			up[u] = true
		}
	}
	return up
}

// panelHelpers are the enabled ones, a disabled unit is left alone and servers before 2.0.40 have none
func panelHelpers() []panelHelper {
	var out []panelHelper
	enabled := func(unit string) bool { return panelHelperRun("systemctl", "is-enabled", "--quiet", unit) }
	if enabled(brokerUnit) {
		out = append(out, panelHelper{brokerUnit, "broker", brokerAnswers})
	}
	if enabled(systemAgentUnit) {
		out = append(out, panelHelper{systemAgentUnit, "system file agent", func() bool {
			return panelHelperRun(panelHelperBin, "fs-agent", "--ping", agentSocketDir+"/.system.sock")
		}})
	}
	// the accounts' agents start on demand, so only their sockets are looked at and not one agent per account started
	units, _ := filepath.Glob("/etc/systemd/system/sockets.target.wants/openpanel-fsagent@*.socket")
	sort.Strings(units)
	for i, u := range units {
		units[i] = filepath.Base(u)
	}
	// one question for all accounts, systemctl for each of them took seconds
	up := panelSocketsUp(units)
	for _, unit := range units {
		user := strings.TrimSuffix(strings.TrimPrefix(unit, "openpanel-fsagent@"), ".socket")
		out = append(out, panelHelper{unit, "file agent of " + user, func() bool {
			if _, err := os.Stat(agentSocketDir + "/" + user + ".sock"); err != nil {
				return false
			}
			// later calls are after a restart, or a second look at one that was down
			if up[unit] {
				delete(up, unit)
				return true
			}
			return panelHelperRun("systemctl", "is-active", "--quiet", unit)
		}})
	}
	return out
}

// revive starts a unit again, reset-failed first since systemd stops trying after a few quick crashes
func (h panelHelper) revive() bool {
	service := strings.TrimSuffix(strings.TrimSuffix(h.unit, ".socket"), ".service") + ".service"
	panelHelperRun("systemctl", "reset-failed", h.unit, service)
	if service != h.unit {
		// a socket doesn't start while its service runs
		panelHelperRun("systemctl", "stop", service)
	}
	panelHelperRun("systemctl", "restart", h.unit)
	for range 5 {
		if h.ok() {
			return true
		}
		time.Sleep(panelHelperWait)
	}
	return false
}

// checkPanelHelpers starts the broker (logins, every command of OpenPanel) and the file agents again when they don't work
func (r *run) checkPanelHelpers() {
	r.checkHelpers(panelHelpers())
}

func (r *run) checkHelpers(helpers []panelHelper) {
	if len(helpers) == 0 {
		return
	}
	const title = "OpenPanel can't log users in or open their files!"
	var fixed, broken []string
	firstBroken := ""
	for _, h := range helpers {
		// asked twice, one slow answer on a busy server is no reason to restart
		if h.ok() || h.ok() {
			continue
		}
		r.printf("%s OpenPanel's %s doesn't answer, restarting %s.\n", cFail, h.name, h.unit)
		if h.revive() {
			fixed = append(fixed, h.name)
		} else {
			broken = append(broken, h.name)
			if firstBroken == "" {
				firstBroken = h.unit
			}
		}
	}
	if len(broken) == 0 {
		r.resolveNotification(title, false)
	}
	if len(fixed) > 0 {
		r.warn++
		r.printf("%s Working again: %s.\n", cOK, strings.Join(fixed, ", "))
		writeInfoNotification("service", "OpenPanel service restarted", fmt.Sprintf("OpenPanel's %s didn't answer. Sentinel restarted it and it works again.", strings.Join(fixed, ", ")))
	}
	if len(broken) > 0 {
		r.fail++
		r.status = 2
		r.printf("%s Still down: %s.\n", cFail, strings.Join(broken, ", "))
		log := sh.C("journalctl", "-n", "5", "-u", firstBroken, "--no-pager").NoErr().Str()
		r.writeNotification("critical", "service", title, alertDetails("OpenPanel's "+strings.Join(broken, ", ")+" didn't answer.", "Sentinel restarted it, but it still doesn't answer.", "systemctl status "+firstBroken+" and journalctl -u "+firstBroken+" -n 50", log), unitFacts(firstBroken))
	}
	if len(fixed)+len(broken) == 0 {
		r.pass++
		r.printf("%s OpenPanel's broker and file agents answer.\n", cOK)
	}
}
