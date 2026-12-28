// ##############################################################################
// Script Name: internal/commands/domains/transfer_compose.go
// Description: Moves application containers between compose files for domains-transfer.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 27.12.2026
// Last Modified: 27.12.2026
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

package domains

import (
	"regexp"
	"slices"
	"strings"
)

// xferServiceLines finds a service in a compose file, to is the line after its last one
func xferServiceLines(lines []string, name string) (from, to int, ok bool) {
	in := false
	from = -1
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " "))
		if from >= 0 {
			if indent <= 2 {
				return from, to, true
			}
			to = i + 1
			continue
		}
		if indent == 0 {
			in = strings.TrimSpace(strings.SplitN(l, "#", 2)[0]) == "services:"
			continue
		}
		if in && indent == 2 && t == name+":" {
			from, to = i, i+1
		}
	}
	return from, to, from >= 0
}

func xferService(compose, name string) string {
	lines := strings.Split(compose, "\n")
	from, to, ok := xferServiceLines(lines, name)
	if !ok {
		return ""
	}
	return strings.Join(lines[from:to], "\n") + "\n"
}

func xferDropService(compose, name string) string {
	lines := strings.Split(compose, "\n")
	from, to, ok := xferServiceLines(lines, name)
	if !ok {
		return compose
	}
	return strings.Join(append(slices.Clone(lines[:from]), lines[to:]...), "\n")
}

// xferAddService puts a service at the start of the services, the file's other sections stay where they are
func xferAddService(compose, service string) (string, bool) {
	lines := strings.Split(compose, "\n")
	i := slices.IndexFunc(lines, func(l string) bool {
		return strings.TrimSpace(strings.SplitN(l, "#", 2)[0]) == "services:" && !strings.HasPrefix(l, " ")
	})
	if i < 0 {
		return compose, false
	}
	out := append(slices.Clone(lines[:i+1]), strings.TrimRight(service, "\n"))
	return strings.Join(append(out, lines[i+1:]...), "\n"), true
}

var (
	xferServiceKeyRe = regexp.MustCompile(`^    ([A-Za-z_-]+):[ \t]*(.*)$`)
	xferServiceOK    = []string{"image", "container_name", "hostname", "restart", "command", "entrypoint", "working_dir", "stop_signal", "stop_grace_period", "security_opt",
		"environment", "deploy", "volumes", "networks", "depends_on", "healthcheck", "labels", "expose", "logging", "tty", "stdin_open", "init", "mem_limit", "cpus", "pids_limit", "read_only", "tmpfs"}
	xferItemRe   = regexp.MustCompile(`^\s+-\s+["']?([^"'\s]+)`)
	xferDependRe = regexp.MustCompile(`^      ([A-Za-z0-9._-]+):[ \t]*$`)
	xferVarRe    = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)`)
)

// xferServiceProblem says why a service can't run in another account, only what the panel's own app templates use is taken along
func xferServiceProblem(service string) string {
	key := ""
	for i, l := range strings.Split(service, "\n") {
		t := strings.TrimSpace(l)
		if i == 0 || t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if m := xferServiceKeyRe.FindStringSubmatch(l); m != nil {
			key = m[1]
			if !slices.Contains(xferServiceOK, key) {
				return "its " + key + " setting can't be taken along"
			}
			if (key == "volumes" || key == "networks" || key == "security_opt" || key == "depends_on") && m[2] != "" && !strings.HasPrefix(m[2], "#") {
				return "its " + key + " are not a plain list"
			}
			continue
		}
		m := xferItemRe.FindStringSubmatch(l)
		if m == nil {
			if key == "volumes" || key == "networks" || key == "security_opt" {
				return "its " + key + " are not a plain list"
			}
			if d := xferDependRe.FindStringSubmatch(l); key == "depends_on" && d != nil && !sharedServiceRe.MatchString(d[1]) {
				return "it depends on " + d[1]
			}
			continue
		}
		switch key {
		case "volumes":
			if !strings.HasPrefix(m[1], "html_data:") {
				return "it stores data in " + strings.SplitN(m[1], ":", 2)[0]
			}
		case "networks":
			if m[1] != "www" && m[1] != "db" {
				return "it uses the network " + m[1]
			}
		case "security_opt":
			if !strings.HasPrefix(m[1], "no-new-privileges") {
				return "its security_opt can't be taken along"
			}
		case "depends_on":
			if !sharedServiceRe.MatchString(m[1]) {
				return "it depends on " + m[1]
			}
		}
	}
	return ""
}

// xferEnvLines are the .env lines a service uses and the other file doesn't have
func xferEnvLines(service, from, to string) []string {
	key := func(l string) string {
		k, _, ok := strings.Cut(l, "=")
		if !ok {
			return ""
		}
		return strings.TrimSpace(k)
	}
	have := map[string]bool{}
	for _, l := range strings.Split(to, "\n") {
		have[key(l)] = true
	}
	used := map[string]bool{}
	for _, m := range xferVarRe.FindAllStringSubmatch(service, -1) {
		used[m[1]] = true
	}
	var out []string
	for _, l := range strings.Split(from, "\n") {
		if k := key(l); used[k] && !have[k] {
			out = append(out, l)
		}
	}
	return out
}

// xferDropLines removes each of the lines once
func xferDropLines(s string, drop []string) string {
	lines := strings.Split(s, "\n")
	for _, d := range drop {
		if i := slices.Index(lines, d); i >= 0 {
			lines = slices.Delete(lines, i, i+1)
		}
	}
	return strings.Join(lines, "\n")
}

// xferNotIn are the lines that s doesn't have yet
func xferNotIn(s string, add []string) []string {
	have := strings.Split(s, "\n")
	return slices.DeleteFunc(slices.Clone(add), func(l string) bool { return slices.Contains(have, l) })
}

func xferAppendLines(s string, add []string) string {
	if len(add) == 0 {
		return s
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s + strings.Join(add, "\n") + "\n"
}
