// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_panel_test.go
// Description: The OpenPanel broker and file agents are restarted only when they do not answer.
// Usage: go test ./internal/commands/sentinel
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
	"strings"
	"testing"
)

func TestPanelHelperRevive(t *testing.T) {
	origRun, origWait := panelHelperRun, panelHelperWait
	t.Cleanup(func() { panelHelperRun, panelHelperWait = origRun, origWait })
	panelHelperWait = 0

	for name, c := range map[string]struct{ worksAfter, want bool }{"comes back": {true, true}, "stays down": {false, false}} {
		t.Run(name, func(t *testing.T) {
			var ran []string
			up := false
			panelHelperRun = func(args ...string) bool {
				ran = append(ran, strings.Join(args, " "))
				if args[0] == "systemctl" && args[1] == "restart" {
					up = c.worksAfter
				}
				return true
			}
			h := panelHelper{"openpanel-fsagent@ana.socket", "file agent of ana", func() bool { return up }}
			if got := h.revive(); got != c.want {
				t.Fatalf("got %v", got)
			}
			want := "systemctl reset-failed openpanel-fsagent@ana.socket openpanel-fsagent@ana.service|systemctl stop openpanel-fsagent@ana.service|systemctl restart openpanel-fsagent@ana.socket"
			if got := strings.Join(ran, "|"); got != want {
				t.Errorf("ran %s", got)
			}
		})
	}
}

func TestPanelHelpersNotInstalled(t *testing.T) {
	orig := panelHelperRun
	t.Cleanup(func() { panelHelperRun = orig })
	panelHelperRun = func(args ...string) bool { return false }
	if h := panelHelpers(); len(h) != 0 {
		t.Errorf("got %v on a server without them", h)
	}
}
