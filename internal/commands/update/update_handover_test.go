// ##############################################################################
// Script Name: internal/commands/update/update_handover_test.go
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
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"opencli/internal/conf"
)

func TestHandOverOpenadmin(t *testing.T) {
	origFile, origErr, origPID, origSig, origWait := handoverFile, handoverErrFile, adminMainPID, signalAdmin, handoverWait
	defer func() {
		handoverFile, handoverErrFile, adminMainPID, signalAdmin, handoverWait = origFile, origErr, origPID, origSig, origWait
	}()

	for name, c := range map[string]struct {
		answer string
		ok     bool
		bin    string
	}{
		"switched": {"", true, "new"},
		"failed":   {"failed: exited while starting", false, "old"},
		"silent":   {"none", false, "old"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			handoverFile, handoverErrFile = filepath.Join(dir, "h"), filepath.Join(dir, "h.err")
			handoverWait = 1200 * time.Millisecond
			bin := filepath.Join(dir, "openadmin")
			os.WriteFile(bin, []byte("old"), 0o755)
			os.WriteFile(bin+".new", []byte("new"), 0o755)
			os.WriteFile(handoverFile, []byte("10\n"), 0o644)
			main := "10"
			adminMainPID = func() string { return main }
			signalAdmin = func(pid string) bool {
				switch c.answer {
				case "":
					main = "11"
					os.WriteFile(handoverFile, []byte("11\n"), 0o644)
				case "none":
				default:
					os.WriteFile(handoverErrFile, []byte(c.answer+"\n"), 0o644)
				}
				return true
			}
			if handoverPID() != "10" {
				t.Fatal("should be able to hand over")
			}
			u := &updater{out: io.Discard, errw: io.Discard}
			if got := u.handOverOpenadmin("10", bin+".new", bin, true); got != c.ok {
				t.Fatalf("got %v", got)
			}
			if got := conf.Read(bin); got != c.bin {
				t.Fatalf("binary on disk is %q", got)
			}
			if _, err := os.Stat(bin + ".old"); err == nil {
				t.Fatal(".old left behind")
			}
			if c.ok != (len(u.errors) == 0) {
				t.Fatalf("errors: %v", u.errors)
			}
		})
	}

	// an older OpenAdmin never wrote the file, SIGHUP would kill it
	os.Remove(handoverFile)
	adminMainPID = func() string { return "10" }
	if handoverPID() != "" {
		t.Fatal("must fall back to a restart")
	}
}
