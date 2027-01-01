// ##############################################################################
// Script Name: internal/crons/account.go
// Description: The cron service in an account's compose file, the time zone of its jobs and the 5 field form of crons.ini.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 01.01.2027
// Last Modified: 01.01.2027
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

package crons

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

// LogDir has one log per account, outside the home so the account can't swap it for a symlink
const LogDir = "/var/log/openpanel/user/cron"

// OpenLogs opens dir for root and lets the panel's group read it. The folder above belongs to the panel, so nothing here may follow a link out of it
func OpenLogs(dir string) (*os.Root, error) {
	up, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return nil, err
	}
	defer up.Close()
	name := filepath.Base(dir)
	if err := up.Mkdir(name, 0o750); err != nil && !os.IsExist(err) {
		return nil, err
	}
	logs, err := up.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	above, err := up.Stat(".")
	if err == nil {
		err = ForPanel(logs, ".", int(above.Sys().(*syscall.Stat_t).Gid))
	}
	if err != nil {
		logs.Close()
		return nil, err
	}
	return logs, nil
}

// ForPanel gives name to the group when it has another one
func ForPanel(logs *os.Root, name string, gid int) error {
	st, err := logs.Lstat(name)
	if err != nil || int(st.Sys().(*syscall.Stat_t).Gid) == gid {
		return err
	}
	return logs.Lchown(name, -1, gid)
}

// ReadLog is the current log of an account
func ReadLog(ctx string) string {
	logs, err := OpenLogs(LogDir)
	if err != nil {
		return ""
	}
	defer logs.Close()
	b, _ := logs.ReadFile(ctx + ".log")
	return string(b)
}

// RemoveLogs removes the logs of a deleted account
func RemoveLogs(ctx string) {
	if logs, err := OpenLogs(LogDir); err == nil {
		logs.Remove(ctx + ".log")
		logs.Remove(ctx + ".log.1")
		logs.Close()
	}
}

// Table has the line that starts docker-crons, replaced in tests
var Table = "/etc/cron.d/openpanel"

// Scheduled is true when the server starts docker-crons every minute
func Scheduled() bool {
	return slices.ContainsFunc(conf.Lines(Table), func(l string) bool {
		return !strings.HasPrefix(strings.TrimSpace(l), "#") && strings.Contains(l, "opencli docker-crons")
	})
}

const maxFile = 1 << 20

// ReadHome reads a file the account owns, a symlink, a fifo or a huge file there is refused
func ReadHome(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || st.Size() > maxFile {
		return "", errors.New(path + " is not a regular file or is too big")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFile))
	return string(b), err
}

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }

func blank(l string) bool {
	t := strings.TrimSpace(l)
	return t == "" || t[0] == '#'
}

var keyRe = rx.New(`^[ \t]*["']?([A-Za-z0-9_.-]+)["']?[ \t]*:([ \t]|$)`)

// services returns the lines of a compose file and where each service starts, end is the first line after the services
func services(compose string) (lines, names []string, at []int, end int) {
	lines = strings.Split(compose, "\n")
	in, base := false, -1
	end = len(lines)
	for i, l := range lines {
		if blank(l) {
			continue
		}
		n := indent(l)
		if n == 0 {
			if in {
				end = i
				break
			}
			m := keyRe.FindStringSubmatch(l)
			in = m != nil && m[1] == "services"
			continue
		}
		if !in {
			continue
		}
		if base < 0 {
			base = n
		}
		if m := keyRe.FindStringSubmatch(l); n == base && m != nil {
			names, at = append(names, m[1]), append(at, i)
		}
	}
	return
}

// Services are the service names of a compose file
func Services(compose string) []string {
	_, names, _, _ := services(compose)
	return names
}

// block is the cron service as lines from-to, a comment above the next service stays with that one
func block(compose string) (lines []string, from, to int) {
	lines, names, at, end := services(compose)
	for i, n := range names {
		if n != "cron" {
			continue
		}
		from, to = at[i], at[i]+1
		for to < end && (strings.TrimSpace(lines[to]) == "" || indent(lines[to]) > indent(lines[from])) {
			to++
		}
		// the newline at the end of the file stays
		if to == len(lines) && to > from+1 && lines[to-1] == "" {
			to--
		}
		return lines, from, to
	}
	return lines, -1, -1
}

// HasService is true while the account's jobs still run in its own cron container
func HasService(compose string) bool {
	_, from, _ := block(compose)
	return from >= 0
}

// RemoveService takes the cron service out of a compose file, everything else stays as it was written
func RemoveService(compose string) (string, error) {
	lines, from, to := block(compose)
	if from < 0 {
		return compose, nil
	}
	out := strings.Join(append(append([]string{}, lines[:from]...), lines[to:]...), "\n")
	before, after := Services(compose), Services(out)
	if len(after) != len(before)-1 || len(after) == 0 || HasService(out) {
		return "", errors.New("the cron service can't be taken out of docker-compose.yml")
	}
	if dependsRe.MatchString(out) {
		return "", errors.New("another service in docker-compose.yml depends on cron")
	}
	return out, nil
}

var (
	dependsRe = rx.New(`(?m)^[ \t]+(-[ \t]+["']?cron["']?|cron:)[ \t]*$`)
	tzRe      = rx.New(`\bTZ["']?[ \t]*[=:][ \t]*(\S+)`)
	tzVarRe   = rx.New(`^\$\{([A-Za-z0-9_]+)(:?-([^}]*))?\}$`)
	tzNameRe  = rx.New(`^[A-Za-z0-9_+/-]+$`)
	schedRe   = rx.New(`^([ \t]*[#;]?[ \t]*schedule[ \t]*=[ \t]*)(.*?)[ \t\r]*$`)
)

// Zone is the time zone an account's schedules are in. An account with its own cron service has it there,
// as TZ or as the server's /etc/localtime, the others have CRON_TZ in .env. UTC when nothing is set
func Zone(compose, env string) string {
	lines, from, to := block(compose)
	tz := ""
	if from < 0 {
		tz = envValue(env, "CRON_TZ")
	} else {
		b := lines[from:to]
		for _, l := range b {
			if m := tzRe.FindStringSubmatch(l); m != nil && !blank(l) {
				tz = conf.StripQuotes(m[1])
				break
			}
		}
		if m := tzVarRe.FindStringSubmatch(tz); m != nil {
			if tz = envValue(env, m[1]); tz == "" {
				tz = conf.StripQuotes(m[3])
			}
		}
		if tz == "" && strings.Contains(strings.Join(b, "\n"), "/etc/localtime") {
			tz = hostZone()
		}
	}
	if !tzNameRe.MatchString(tz) || tz == "Local" {
		return "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return "UTC"
	}
	return tz
}

func hostZone() string {
	if out, err := sh.C("timedatectl", "show", "-p", "Timezone", "--value").NoErr().Out(); err == nil && out != "" {
		return out
	}
	return strings.TrimSpace(conf.Read("/etc/timezone"))
}

func envValue(env, key string) string {
	v := ""
	for _, l := range strings.Split(env, "\n") {
		if s, ok := strings.CutPrefix(strings.TrimSpace(l), key+"="); ok {
			v = strings.TrimSpace(conf.StripQuotes(s))
		}
	}
	return v
}

// SetEnv changes a value in an .env file or adds it at the end
func SetEnv(env, key, val string) string {
	line := key + `="` + val + `"`
	lines := strings.Split(env, "\n")
	done := false
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), key+"=") {
			lines[i], done = line, true
		}
	}
	if done {
		return strings.Join(lines, "\n")
	}
	if env != "" && !strings.HasSuffix(env, "\n") {
		env += "\n"
	}
	return env + line + "\n"
}

// eachSchedule passes every schedule through fn, those of turned off jobs too
func eachSchedule(content string, fn func(string) string) string {
	lines := strings.Split(content, "\n")
	for i, l := range lines {
		if m := schedRe.FindStringSubmatch(l); m != nil {
			if old := value(m[2]); old != "" {
				if s := fn(old); s != old {
					lines[i] = m[1] + s
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

// NormalizeFile turns every schedule in crons.ini into the 5 field form
func NormalizeFile(content string) string { return eachSchedule(content, Normalize) }

// WithSeconds puts the seconds back, the cron container of an account that still has one reads the first field as seconds
func WithSeconds(content string) string {
	return eachSchedule(content, func(s string) string {
		if !strings.HasPrefix(s, "@") && len(strings.Fields(s)) == 5 {
			return "0 " + s
		}
		return s
	})
}

// Unsupported is the first active line only ofelia knows, like [job-local] or environment, "" when docker-crons can run the whole file
func Unsupported(content string) string {
	for _, l := range joined(content) {
		l = strings.TrimSpace(l)
		if l == "" || l[0] == '#' || l[0] == ';' {
			continue
		}
		if l[0] == '[' {
			if _, ok := header(l); !ok {
				return l
			}
			continue
		}
		key, _, _ := strings.Cut(l, "=")
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "schedule", "container", "command", "user", "no-overlap", "tty":
		default:
			return l
		}
	}
	return ""
}
