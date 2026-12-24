// ##############################################################################
// Script Name: internal/commands/general/helpers.go
// Description: Small helpers shared by the general commands.
// Usage: imported by the general commands
// Author: Stefan Pejcic
// Created: 20.11.2026
// Last Modified: 20.11.2026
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

package general

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"opencli/internal/conf"
	"opencli/internal/hostcert"
	"opencli/internal/rx"
)

// sedFile edits a file line by line, prints sed's error and returns false when it can't be read
func sedFile(path string, edit func(lines []string) []string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sed: can't read %s: No such file or directory\n", path)
		return false
	}
	s := string(b)
	nl := strings.HasSuffix(s, "\n")
	s = strings.TrimSuffix(s, "\n")
	var lines []string
	if s != "" || nl {
		lines = strings.Split(s, "\n")
	}
	lines = edit(lines)
	out := strings.Join(lines, "\n")
	if nl && len(lines) > 0 {
		out += "\n"
	}
	writeKeep(path, out)
	return true
}

func writeKeep(path, content string) { conf.WriteFileKeep(path, content, false) }

// sedRange applies fn to the lines from one matching start to one matching end
func sedRange(lines []string, start, end *regexp.Regexp, fn func(string) string) []string {
	in := false
	for i, l := range lines {
		if !in {
			if start.MatchString(l) {
				in = true
				lines[i] = fn(l)
			}
			continue
		}
		lines[i] = fn(l)
		if end.MatchString(l) {
			in = false
		}
	}
	return lines
}

var ipv4Re = rx.New(`^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$`)

// between returns the lines between two marker lines
func between(lines []string, start, end string) []string {
	var out []string
	flag := false
	for _, l := range lines {
		if strings.Contains(l, start) {
			flag = true
			continue
		}
		if strings.Contains(l, end) {
			flag = false
		}
		if flag {
			out = append(out, l)
		}
	}
	return out
}

var blankRe = rx.New(`^\s*$`)
var commentRe = rx.New(`^\s*#`)

// firstContentLine is the first line that isn't empty or a comment
func firstContentLine(lines []string) string {
	for _, l := range lines {
		if blankRe.MatchString(l) || commentRe.MatchString(l) {
			continue
		}
		return l
	}
	return ""
}

// hasCert checks the letsencrypt and custom cert pairs caddy uses for a domain
func hasCert(domain string) bool {
	return hostcert.Has(domain)
}

// subFirst replaces the first match, repl is literal
func subFirst(re *regexp.Regexp, s, repl string) string {
	loc := re.FindStringIndex(s)
	if loc == nil {
		return s
	}
	return s[:loc[0]] + repl + s[loc[1]:]
}

// grepCut is the value of every key= line
func grepCut(path, key string) string {
	var vals []string
	for _, l := range conf.Lines(path) {
		if strings.HasPrefix(l, key+"=") {
			vals = append(vals, l[len(key)+1:])
		}
	}
	return strings.TrimRight(strings.Join(vals, "\n"), "\n")
}
