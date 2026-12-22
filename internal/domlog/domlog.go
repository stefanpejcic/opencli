// ##############################################################################
// Script Name: internal/domlog/domlog.go
// Description: Removes a deleted domain's Caddy access logs.
// Usage: imported by command packages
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

package domlog

import (
	"os"
	"path/filepath"
	"strings"

	"opencli/internal/sh"
)

const base = "/var/log/caddy/domlogs"

// Remove deletes the access logs of domains that are gone from Caddy's config, call it after the reload.
// Caddy never closes a log it has written to, not even in the reload that drops the domain: deleting the file left it
// writing into the deleted one when the domain was added back, and the new access.log stayed empty until Caddy restarted.
// A log Caddy still has open is emptied and stays, a later delete or the next one after a Caddy restart removes it.
func Remove(domains ...string) {
	remove(base, openFiles(caddyPID()), domains)
}

func remove(base string, open map[string]bool, domains []string) {
	for _, d := range domains {
		if d == "" || d == "." || d == ".." || strings.Contains(d, "/") {
			continue
		}
		dir := filepath.Join(base, d)
		log := filepath.Join(dir, "access.log")
		if !open[log] || os.Truncate(log, 0) != nil {
			os.RemoveAll(dir)
			continue
		}
		// the rotated ones
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.Name() != "access.log" {
				os.RemoveAll(filepath.Join(dir, e.Name()))
			}
		}
	}
}

func caddyPID() string {
	pid := strings.TrimSpace(sh.C("podman", "inspect", "--type", "container", "--format", "{{.State.Pid}}", "caddy").NoErr().Str())
	if pid == "0" {
		return ""
	}
	return pid
}

// openFiles are the files the process has open, a deleted one ends in " (deleted)" and matches no path
func openFiles(pid string) map[string]bool {
	open := map[string]bool{}
	if pid == "" {
		return open
	}
	fds, _ := filepath.Glob("/proc/" + pid + "/fd/*")
	for _, fd := range fds {
		if to, err := os.Readlink(fd); err == nil {
			open[to] = true
		}
	}
	return open
}
