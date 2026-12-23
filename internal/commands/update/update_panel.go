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
	"opencli/internal/sh"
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
	// from the host, in the container the panel's user can't write in /
	out, err := podman.PanelPodman("mount", "openpanel")
	root := strings.TrimSpace(out)
	if err != nil || root == "" {
		return false, ""
	}
	bin, old := root+"/openpanel", root+"/openpanel.old"
	if state == "ready" {
		// nothing waits, so it's a leftover and not the version that runs
		os.Remove(old)
	}
	os.Chmod(bin+".new", 0o755)
	if _, err := os.Lstat(old); os.IsNotExist(err) {
		if err := os.Link(bin, old); err != nil {
			return false, ""
		}
	}
	if err := os.Rename(bin+".new", bin); err != nil {
		return false, ""
	}
	switched, why = podman.StartNewPanel(count)
	switch {
	case switched:
		os.Remove(old)
	case why == podman.PanelWaiting:
		settlePanel(old, bin, count)
	default:
		// a container restart must not pick up the version that didn't start
		os.Rename(old, bin)
	}
	return switched, why
}

// settlePanel does the same for a switch that still waits for a restore, in the background because that can take hours
var settlePanel = func(old, bin, count string) {
	sh.C("sh", "-c", `old=$1 bin=$2 count=$3 status=$4 wait=${5:-10} i=0
while [ $i -lt 8640 ] && [ -e "$old" ]; do
	i=$((i+1)); sleep "$wait"
	set -- $(podman exec openpanel sh -c "$status" 2>/dev/null)
	case "$1" in
	ready) [ "$2" = "$count" ] || rm -f "$old" ;;
	failed) mv -f "$old" "$bin" ;;
	esac
done`, "sh", old, bin, count, "cat "+podman.PanelStatusFile).Quiet().Background()
}
