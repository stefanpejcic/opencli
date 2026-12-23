// ##############################################################################
// Script Name: internal/commands/waf/waf_pull.go
// Description: Update a git clone of WAF rules, also after an update that was interrupted.
// Usage: opencli waf update
// Author: Stefan Pejcic
// Created: 23.12.2026
// Last Modified: 23.12.2026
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

package waf

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"opencli/internal/sh"
)

// pullRules is git pull. An update that was interrupted (reboot, killed process) leaves new files git doesn't know yet and a lock,
// and every later pull then refuses to overwrite them, so those are cleaned up and the pull is tried once more.
func pullRules(dir string) bool {
	removeStaleLock(dir)
	if sh.C("git", "-C", dir, "pull", "--quiet", "--ff-only").Quiet().Run() == nil {
		return true
	}
	if sh.C("git", "-C", dir, "fetch", "--quiet").Run() != nil {
		return false
	}
	if n := clearInterrupted(dir); n > 0 {
		fmt.Printf("- Cleaned up %d files of an interrupted update\n", n)
	}
	return sh.C("git", "-C", dir, "merge", "--quiet", "--ff-only", "@{u}").Run() == nil
}

func removeStaleLock(dir string) {
	lock := dir + "/.git/index.lock"
	if st, err := os.Stat(lock); err == nil && time.Since(st.ModTime()) > 10*time.Minute {
		os.Remove(lock)
	}
}

// clearInterrupted puts back files that already have the content of a newer version, or its beginning when the write was cut off.
// Files with any other content are changes made by the admin and stay, git names them in its error.
func clearInterrupted(dir string) int {
	out, err := exec.Command("git", "-C", dir, "diff", "--name-status", "--no-renames", "-z", "HEAD", "@{u}").Output()
	if err != nil {
		return 0
	}
	n := 0
	f := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	for i := 0; i+1 < len(f); i += 2 {
		status, name := f[i], f[i+1]
		path := filepath.Join(dir, name)
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() || (status != "A" && status != "M") {
			continue
		}
		local, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if status == "M" {
			if old, err := exec.Command("git", "-C", dir, "show", "HEAD:"+name).Output(); err != nil || bytes.Equal(old, local) {
				continue
			}
		}
		if !fromUpstream(dir, name, local) {
			continue
		}
		if status == "A" {
			// a file git already tracks was added by a finished step, only leftovers are unknown to it
			if exec.Command("git", "-C", dir, "ls-files", "--error-unmatch", "--", name).Run() == nil {
				continue
			}
			if os.Remove(path) == nil {
				n++
			}
		} else if exec.Command("git", "-C", dir, "checkout", "--quiet", "HEAD", "--", name).Run() == nil {
			n++
		}
	}
	return n
}

// fromUpstream is true when local is the file, or its beginning, in any version after ours, the interrupted update could have been months ago
func fromUpstream(dir, name string, local []byte) bool {
	out, err := exec.Command("git", "-C", dir, "log", "--format=%H", "HEAD..@{u}", "--", name).Output()
	if err != nil {
		return false
	}
	for _, c := range append([]string{"@{u}"}, strings.Fields(string(out))...) {
		if b, err := exec.Command("git", "-C", dir, "show", c+":"+name).Output(); err == nil && bytes.HasPrefix(b, local) {
			return true
		}
	}
	return false
}
