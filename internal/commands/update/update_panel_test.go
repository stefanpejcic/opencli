// ##############################################################################
// Script Name: internal/commands/update/update_panel_test.go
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
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"opencli/internal/podman"
)

func TestSwitchOpenpanel(t *testing.T) {
	origSettle, settled := settlePanel, false
	settlePanel = func(old, bin, count string) { settled = true }
	defer func() { settlePanel = origSettle }()
	origPodman, origWait, origHold := podman.PanelPodman, podman.PanelSwitchWait, podman.PanelHoldWait
	defer func() {
		podman.PanelPodman, podman.PanelSwitchWait, podman.PanelHoldWait = origPodman, origWait, origHold
	}()
	podman.PanelSwitchWait, podman.PanelHoldWait = 1500*time.Millisecond, 600*time.Millisecond

	for name, c := range map[string]struct {
		status, after, imgLabel, ctrLabel string
		switched                          bool
		why                               string
		killed                            bool
	}{
		"switched":            {"ready 3", "ready 4", "a", "a", true, "", true},
		"old panel":           {"", "", "a", "a", false, "", false},
		"new packages":        {"ready 0", "", "b", "a", false, "", false},
		"image without label": {"ready 0", "", "<no value>", "<no value>", false, "", false},
		"restore running":     {"ready 0", "waiting 0", "a", "a", false, podman.PanelWaiting, true},
		"broken":              {"ready 0", "failed 0 the new version didn't start", "a", "a", false, podman.PanelFailed + "the new version didn't start", true},
		"stuck":               {"ready 0", "starting 0", "a", "a", false, podman.PanelFailed + "no answer from the container", true},
	} {
		t.Run(name, func(t *testing.T) {
			status, killed, removed := c.status, false, false
			settled = false
			root := t.TempDir()
			os.WriteFile(root+"/openpanel", []byte("running"), 0o755)
			// left from a switch that ended while nobody looked
			os.WriteFile(root+"/openpanel.old", []byte("stale"), 0o755)
			podman.PanelPodman = func(args ...string) (string, error) {
				switch all := strings.Join(args, " "); {
				case strings.HasPrefix(all, "exec openpanel sh -c cat "):
					if status == "" {
						return "", errors.New("no file")
					}
					return status, nil
				case strings.HasPrefix(all, "image inspect"):
					return c.imgLabel, nil
				case strings.HasPrefix(all, "container inspect"):
					return c.ctrLabel, nil
				case args[0] == "cp" && args[2] == "openpanel:/openpanel.new":
					os.WriteFile(root+"/openpanel.new", []byte("new"), 0o644)
				case all == "mount openpanel":
					return root + "\n", nil
				case args[0] == "create":
					return "tmpid", nil
				case all == "rm -f tmpid":
					removed = true
				case strings.HasSuffix(all, "kill -HUP 1"):
					killed, status = true, c.after
				}
				return "", nil
			}
			switched, why := (&updater{}).switchOpenpanel("openpanel/openpanel:2.0.40")
			if switched != c.switched || why != c.why || killed != c.killed || removed != c.killed {
				t.Fatalf("switched=%v why=%q killed=%v removed=%v", switched, why, killed, removed)
			}
			if !c.killed {
				return
			}
			bin, _ := os.ReadFile(root + "/openpanel")
			old, _ := os.ReadFile(root + "/openpanel.old")
			wantBin, wantOld := "new", ""
			if strings.HasPrefix(c.why, podman.PanelFailed) {
				wantBin = "running"
			} else if c.why == podman.PanelWaiting {
				wantOld = "running"
			}
			if string(bin) != wantBin || string(old) != wantOld || settled != (wantOld != "") {
				t.Fatalf("bin=%q old=%q settled=%v", bin, old, settled)
			}
		})
	}
}
