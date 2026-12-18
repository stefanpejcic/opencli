// ##############################################################################
// Script Name: internal/commands/update/update_panel.go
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
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

const (
	// /run in the container, written by its pid 1: "<ready|waiting|starting|failed> <number of switches> [reason]"
	panelStatusFile = "/run/openpanel.handover"
	// hash of the Dockerfile, a different one means the container needs the new image's packages too
	panelRuntimeLabel = "com.openpanel.runtime"

	panelWaiting = "waiting"
	panelFailed  = "failed: "
)

// vars so tests can change them
var (
	panelPodman     = func(args ...string) (string, error) { return sh.C("podman", args...).NoErr().Out() }
	panelSwitchWait = 2 * time.Minute
	panelHoldWait   = 30 * time.Second
)

// panelVersion is VERSION from /root/.env
func panelVersion() string {
	for _, l := range conf.Lines(conf.RootEnv) {
		if v, ok := strings.CutPrefix(l, "VERSION="); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

func panelStatus() (state, count, reason string) {
	out, err := panelPodman("exec", "openpanel", "cat", panelStatusFile)
	if err != nil {
		return "", "", ""
	}
	f := append(strings.SplitN(strings.TrimSpace(out), " ", 3), "", "")
	return f[0], f[1], f[2]
}

// switchOpenpanel puts the binary from img in the running container and has its pid 1 start it next to the old one
// when false, why is panelWaiting, panelFailed plus the reason, or empty when the container has to be recreated
func (u *updater) switchOpenpanel(img string) (switched bool, why string) {
	state, count, _ := panelStatus()
	if state == "" {
		return false, ""
	}
	label := func(args ...string) string {
		out, _ := panelPodman(append(args, "--format", `{{index .Config.Labels "`+panelRuntimeLabel+`"}}`)...)
		return strings.TrimSpace(out)
	}
	if l := label("image", "inspect", img); l == "" || l == "<no value>" || l != label("container", "inspect", "openpanel") {
		return false, ""
	}

	tmp, err := os.MkdirTemp("", "openpanel.")
	if err != nil {
		return false, ""
	}
	defer os.RemoveAll(tmp)
	id, err := panelPodman("create", "--network", "none", img)
	if err != nil {
		return false, ""
	}
	_, err = panelPodman("cp", id+":/openpanel", tmp+"/openpanel")
	panelPodman("rm", "-f", id)
	if err != nil {
		return false, ""
	}
	if _, err := panelPodman("cp", tmp+"/openpanel", "openpanel:/openpanel.new"); err != nil {
		return false, ""
	}
	// .old is there already when an earlier switch still waits, pid 1 deletes it after a good switch and puts it back after a bad one
	if _, err := panelPodman("exec", "openpanel", "sh", "-c", "chmod 755 /openpanel.new && { [ -e /openpanel.old ] || ln /openpanel /openpanel.old; } && mv -f /openpanel.new /openpanel"); err != nil {
		return false, ""
	}
	return startNewPanel(count)
}

// startNewPanel has pid 1 in the container start /openpanel again next to the running one, count is the number of switches before it
func startNewPanel(count string) (switched bool, why string) {
	if _, err := panelPodman("kill", "-s", "HUP", "openpanel"); err != nil {
		return false, ""
	}
	start := time.Now()
	// a failed status from an earlier try stays there until pid 1 gets the signal
	time.Sleep(500 * time.Millisecond)
	for time.Since(start) < panelSwitchWait {
		s, c, reason := panelStatus()
		switch {
		case s == "ready" && c != count:
			return true, ""
		case s == "failed":
			return false, panelFailed + reason
		case s == "waiting" && time.Since(start) > panelHoldWait:
			return false, panelWaiting
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false, panelFailed + "no answer from the container"
}

// reloadOpenpanel starts the panel process again without a container restart, panels before 2.0.39 get the restart
func reloadOpenpanel() bool {
	if state, count, _ := panelStatus(); state != "" {
		if switched, why := startNewPanel(count); switched || why == panelWaiting {
			return true
		}
	}
	_, err := panelPodman("restart", "openpanel")
	return err == nil
}
