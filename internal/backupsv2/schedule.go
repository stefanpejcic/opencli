// ##############################################################################
// Script Name: internal/backupsv2/schedule.go
// Description: Cron expressions of the backup schedule.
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

package backupsv2

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

// Schedule has the allowed values of every cron field as bits
type Schedule struct {
	min, hour, dom, month, dow uint64
	anyDom, anyDow             bool
}

var errSchedule = errors.New("the schedule is not a valid cron expression")

var scheduleNames = map[string]string{
	"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@weekly": "0 0 * * 0", "@monthly": "0 0 1 * *",
}

func ParseSchedule(s string) (Schedule, error) {
	if v, ok := scheduleNames[strings.TrimSpace(s)]; ok {
		s = v
	}
	f := strings.Fields(s)
	if len(f) != 5 {
		return Schedule{}, errSchedule
	}
	var out Schedule
	for i, r := range []struct {
		to       *uint64
		min, max int
	}{{&out.min, 0, 59}, {&out.hour, 0, 23}, {&out.dom, 1, 31}, {&out.month, 1, 12}, {&out.dow, 0, 7}} {
		bits, err := cronField(f[i], r.min, r.max)
		if err != nil {
			return Schedule{}, err
		}
		*r.to = bits
	}
	if out.dow&(1<<7) != 0 {
		out.dow |= 1
	}
	out.anyDom, out.anyDow = strings.HasPrefix(f[2], "*"), strings.HasPrefix(f[4], "*")
	return out, nil
}

func cronField(s string, min, max int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(s, ",") {
		span, stepText, hasStep := strings.Cut(part, "/")
		step, lo, hi := 1, min, max
		var err error
		if hasStep {
			if step, err = strconv.Atoi(stepText); err != nil || step < 1 {
				return 0, errSchedule
			}
		}
		if span != "*" {
			a, b, isRange := strings.Cut(span, "-")
			if lo, err = strconv.Atoi(a); err != nil {
				return 0, errSchedule
			}
			if isRange {
				if hi, err = strconv.Atoi(b); err != nil {
					return 0, errSchedule
				}
			} else if !hasStep {
				hi = lo
			}
		}
		if lo < min || hi > max || lo > hi {
			return 0, errSchedule
		}
		for i := lo; i <= hi; i += step {
			bits |= 1 << i
		}
	}
	return bits, nil
}

func (s Schedule) matches(t time.Time) bool {
	dom, dow := s.dom&(1<<t.Day()) != 0, s.dow&(1<<int(t.Weekday())) != 0
	// cron runs on either day when both are limited
	day := dom && dow
	if !s.anyDom && !s.anyDow {
		day = dom || dow
	}
	return s.min&(1<<t.Minute()) != 0 && s.hour&(1<<t.Hour()) != 0 && s.month&(1<<int(t.Month())) != 0 && day
}

// Due tells if the schedule came up after last, a server that was off catches up once
func (s Schedule) Due(last, now time.Time) bool {
	from := last.Truncate(time.Minute).Add(time.Minute)
	if old := now.AddDate(0, 0, -32).Truncate(time.Minute); from.Before(old) {
		from = old
	}
	for t := from; !t.After(now); t = t.Add(time.Minute) {
		if s.matches(t) {
			return true
		}
	}
	return false
}
