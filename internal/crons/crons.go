// ##############################################################################
// Script Name: internal/crons/crons.go
// Description: Reads crons.ini and standard crontab schedules.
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
	"hash/fnv"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Job is one enabled [job-exec] block
type Job struct {
	Name      string
	Schedule  string
	Container string
	Command   string
	User      string
	NoOverlap bool
}

// Parse reads the enabled jobs, the file keeps ofelia's format and quoting so older ones work as they are
func Parse(content string) []Job {
	var jobs []Job
	in, cur := false, 0
	content = strings.ReplaceAll(content, "\r\n", "\n")
	for _, line := range joined(content) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			name, ok := header(line)
			if in = ok; ok {
				// two blocks with one name are one job, the later values win
				if cur = slices.IndexFunc(jobs, func(j Job) bool { return j.Name == name }); cur < 0 {
					cur = len(jobs)
					jobs = append(jobs, Job{Name: name, User: "root"})
				}
			}
			continue
		}
		if !in {
			continue
		}
		j := &jobs[cur]
		key, val, hasVal := strings.Cut(line, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		val = value(val)
		switch key {
		case "schedule":
			j.Schedule = val
		case "container":
			j.Container = val
		case "command":
			j.Command = val
		case "user":
			j.User = val
		case "no-overlap":
			switch strings.ToLower(val) {
			case "true", "yes", "on", "1":
				j.NoOverlap = true
			default:
				j.NoOverlap = !hasVal
			}
		}
	}
	return jobs
}

// joined puts a line that ends with a backslash together with the next one, two of them are just a backslash
func joined(content string) (out []string) {
	more := false
	for _, l := range strings.Split(content, "\n") {
		end := len(l) - len(strings.TrimRight(l, "\\"))
		if end%2 == 1 {
			l = l[:len(l)-1]
		}
		if more {
			out[len(out)-1] += l
		} else {
			out = append(out, l)
		}
		more = end%2 == 1
	}
	return out
}

func header(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, "[job-exec")
	end := strings.LastIndex(rest, `"`)
	start := strings.Index(rest, `"`)
	if !ok || start < 0 || end <= start || strings.TrimSpace(rest[:start]) != "" || !strings.HasPrefix(strings.TrimSpace(rest[end+1:]), "]") {
		return "", false
	}
	return strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(rest[start+1 : end]), true
}

// value drops the quotes and a trailing comment the way the ini parser in ofelia does
func value(s string) string {
	var b strings.Builder
	keep, quoted, esc := 0, false, false
	for _, c := range strings.TrimSpace(s) {
		switch {
		case esc:
			esc = false
			switch c {
			case 'n':
				c = '\n'
			case 't':
				c = '\t'
			case '"', '\\':
			default:
				b.WriteByte('\\') // ofelia refuses the whole file here
			}
			b.WriteRune(c)
			keep = b.Len()
		case c == '\\':
			esc = true
		case c == '"':
			quoted = !quoted
			keep = b.Len()
		case !quoted && (c == '#' || c == ';'):
			return b.String()[:keep]
		default:
			b.WriteRune(c)
			if quoted || c != ' ' && c != '\t' {
				keep = b.Len()
			}
		}
	}
	return b.String()[:keep]
}

// Args splits a command like ofelia's job-exec, there's no shell so & or $ in a URL stay as they are
func Args(s string) []string {
	var out []string
	r := []rune(s)
	closing := map[rune]rune{'{': '}', '[': ']', '(': ')'}
	for i := 0; i < len(r); {
		if isSpace(r[i]) {
			i++
			continue
		}
		var tok []rune
		quote := rune(0)
		switch c := r[i]; {
		case c == '"' || c == '\'' || c == '`':
			quote = c
			if i++; i == len(r) {
				return out
			}
		case strings.ContainsRune("|><#", c):
			return append(out, string(r[i:]))
		case closing[c] != 0:
			// a bracketed word keeps its spaces
			stack, q := []rune{closing[c]}, rune(0)
			tok = append(tok, c)
			for i++; i < len(r) && len(stack) > 0; i++ {
				c := r[i]
				if c == '\\' && q != '`' {
					if i+1 < len(r) {
						i++
						tok = append(tok, r[i])
					}
					continue
				}
				tok = append(tok, c)
				switch {
				case q != 0:
					if c == q {
						q = 0
					}
				case c == stack[len(stack)-1]:
					stack = stack[:len(stack)-1]
				case c == '"' || c == '\'' || c == '`':
					q = c
				case closing[c] != 0:
					stack = append(stack, closing[c])
				}
			}
			out = append(out, string(tok))
			continue
		}
		// a lone backslash at the end is nothing
		if r[i] == '\\' && i == len(r)-1 && quote != '`' {
			return out
		}
		for ; i < len(r); i++ {
			c := r[i]
			if c == '\\' && quote != '`' {
				if i+1 < len(r) {
					i++
					tok = append(tok, r[i])
				}
				continue
			}
			if quote == 0 && isSpace(c) || quote != 0 && c == quote {
				i++
				break
			}
			tok = append(tok, c)
		}
		out = append(out, string(tok))
	}
	return out
}

func isSpace(c rune) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

var errSchedule = errors.New("invalid schedule")

var aliases = map[string]string{"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *", "@weekly": "0 0 * * 0",
	"@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *"}

// Normalize is the 5 field crontab form of a schedule, the seconds of an older 6 field one are dropped
func Normalize(s string) string {
	f := strings.Fields(s)
	if len(f) == 2 && f[0] == "@every" {
		if d, err := time.ParseDuration(f[1]); err == nil && d > 0 && d%time.Minute != 0 {
			return "@every " + strconv.Itoa(everyMinutes(d)) + "m"
		}
	}
	if len(f) == 6 && !strings.HasPrefix(f[0], "@") {
		f = f[1:]
	}
	return strings.Join(f, " ")
}

func everyMinutes(d time.Duration) int {
	return max(1, int((d+time.Minute-1)/time.Minute))
}

// Due is true when the schedule has a run in t's minute, t has to be in the account's time zone
func Due(schedule string, t time.Time, seed string) (bool, error) {
	s := Normalize(schedule)
	if d, ok := strings.CutPrefix(s, "@every "); ok {
		dur, err := time.ParseDuration(strings.TrimSpace(d))
		if err != nil || dur <= 0 {
			return false, errSchedule
		}
		// counted from the epoch so no last run has to be kept, the seed spreads the accounts out
		n := int64(everyMinutes(dur))
		h := fnv.New32a()
		h.Write([]byte(seed))
		return (t.Unix()/60+int64(h.Sum32()))%n == 0, nil
	}
	if a, ok := aliases[strings.ToLower(s)]; ok {
		s = a
	}
	f := strings.Fields(s)
	if len(f) != 5 {
		return false, errSchedule
	}
	var m [5]uint64
	for i, b := range bounds {
		var err error
		if m[i], err = field(f[i], b); err != nil {
			return false, err
		}
	}
	if m[4]&(1<<7) != 0 {
		m[4] |= 1 // 7 is Sunday too
	}
	has := func(i, v int) bool { return m[i]&(1<<uint(v)) != 0 }
	if !has(0, t.Minute()) || !has(1, t.Hour()) || !has(3, int(t.Month())) {
		return false, nil
	}
	dom, dow := has(2, t.Day()), has(4, int(t.Weekday()))
	if star(f[2]) || star(f[4]) {
		return dom && dow, nil
	}
	return dom || dow, nil
}

// star is true for a field that doesn't limit anything. */2 does, so with it a day of month and a day of week
// are either-or like two plain ones, the Cron Jobs page shows the next runs the same way
func star(f string) bool {
	return slices.ContainsFunc(strings.Split(f, ","), func(p string) bool {
		p = strings.TrimSuffix(p, "/1")
		return p == "*" || p == "?"
	})
}

type bound struct {
	lo, hi int
	names  string
}

var bounds = [5]bound{{0, 59, ""}, {0, 23, ""}, {1, 31, ""}, {1, 12, "janfebmaraprmayjunjulaugsepoctnovdec"}, {0, 7, "sunmontuewedthufrisat"}}

func (b bound) num(s string) (int, error) {
	if len(s) == 3 && b.names != "" {
		if i := strings.Index(b.names, strings.ToLower(s)); i >= 0 && i%3 == 0 {
			return i/3 + b.lo, nil
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < b.lo || n > b.hi {
		return 0, errSchedule
	}
	return n, nil
}

func field(s string, b bound) (uint64, error) {
	var out uint64
	for _, part := range strings.Split(s, ",") {
		rng, stepS, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			var err error
			if step, err = strconv.Atoi(stepS); err != nil || step < 1 {
				return 0, errSchedule
			}
		}
		lo, hi := b.lo, b.hi
		if b.hi == 7 {
			hi = 6
		}
		if rng != "*" && rng != "?" {
			from, to, isRange := strings.Cut(rng, "-")
			var err error
			if lo, err = b.num(from); err != nil {
				return 0, err
			}
			if isRange {
				if hi, err = b.num(to); err != nil || hi < lo {
					return 0, errSchedule
				}
			} else if !hasStep {
				hi = lo
			}
		}
		for v := lo; v <= hi; v += step {
			out |= 1 << uint(v)
		}
	}
	if bits.OnesCount64(out) == 0 {
		return 0, errSchedule
	}
	return out, nil
}
