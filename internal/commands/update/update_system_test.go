// ##############################################################################
// Script Name: internal/commands/update/update_system_test.go
// Description: Tests for the system package update.
// Usage: go test ./internal/commands/update
// Author: Stefan Pejcic
// Created: 28.12.2026
// Last Modified: 28.12.2026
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
	"strings"
	"testing"
)

func TestUpdateSystemPackagesReportsFailures(t *testing.T) {
	for _, c := range []struct {
		name, tool, fail string
		ok               bool
		errors           int
		cleanup          bool
	}{
		{"apt works", "apt-get", "none", true, 0, true},
		{"apt repo is broken", "apt-get", "update", true, 1, true},
		{"apt upgrade fails, full-upgrade works", "apt-get", "upgrade", true, 0, true},
		{"apt full-upgrade fails", "apt-get", "full-upgrade", false, 1, false},
		{"dnf works", "dnf", "none", true, 0, true},
		{"dnf update fails", "dnf", "update", false, 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			fake := "#!/bin/sh\necho \"$*\" >> " + calls + "\nfor a in \"$@\"; do [ \"$a\" = " + c.fail + " ] && exit 100; done\nexit 0\n"
			names := []string{c.tool}
			if c.tool == "apt-get" {
				names = append(names, "apt", "dpkg")
			}
			for _, n := range names {
				if err := os.WriteFile(filepath.Join(dir, n), []byte(fake), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir)

			u := &updater{out: io.Discard, errw: io.Discard, logFile: filepath.Join(dir, "update.log")}
			if ok := u.updateSystemPackages(); ok != c.ok || len(u.errors) != c.errors {
				t.Errorf("got ok=%v errors=%v", ok, u.errors)
			}
			b, _ := os.ReadFile(calls)
			if got := strings.Contains(string(b), "autoremove"); got != c.cleanup {
				t.Errorf("autoremove ran: %v, want %v, calls:\n%s", got, c.cleanup, b)
			}
		})
	}
}
