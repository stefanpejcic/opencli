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

	"opencli/internal/conf"
	"opencli/internal/podman"
)

// hash of the Dockerfile, a different one means the container needs the new image's packages too
const panelRuntimeLabel = "com.openpanel.runtime"

// panelVersion is VERSION from /root/.env
func panelVersion() string {
	for _, l := range conf.Lines(conf.RootEnv) {
		if v, ok := strings.CutPrefix(l, "VERSION="); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

// switchOpenpanel puts the binary from img in the running container and has its pid 1 start it next to the old one
// when false, why is podman.PanelWaiting, podman.PanelFailed plus the reason, or empty when the container has to be recreated
func (u *updater) switchOpenpanel(img string) (switched bool, why string) {
	state, count := podman.PanelStatus()
	if state == "" {
		return false, ""
	}
	label := func(args ...string) string {
		out, _ := podman.PanelPodman(append(args, "--format", `{{index .Config.Labels "`+panelRuntimeLabel+`"}}`)...)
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
	id, err := podman.PanelPodman("create", "--network", "none", img)
	if err != nil {
		return false, ""
	}
	_, err = podman.PanelPodman("cp", id+":/openpanel", tmp+"/openpanel")
	podman.PanelPodman("rm", "-f", id)
	if err != nil {
		return false, ""
	}
	if _, err := podman.PanelPodman("cp", tmp+"/openpanel", "openpanel:/openpanel.new"); err != nil {
		return false, ""
	}
	// .old is there already when an earlier switch still waits, pid 1 deletes it after a good switch and puts it back after a bad one
	if _, err := podman.PanelPodman("exec", "openpanel", "sh", "-c", "chmod 755 /openpanel.new && { [ -e /openpanel.old ] || ln /openpanel /openpanel.old; } && mv -f /openpanel.new /openpanel"); err != nil {
		return false, ""
	}
	return podman.StartNewPanel(count)
}
