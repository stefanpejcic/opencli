// ##############################################################################
// Script Name: internal/commands/docker/crons_verify.go
// Description: Checks before an account is moved to docker-crons.
// Usage: opencli docker-crons migrate <username|--all>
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

package docker

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"opencli/internal/crons"
	"opencli/internal/podman"
	"opencli/internal/rx"
)

var (
	// replaced in tests
	cronOldLog = func(ctx string) string {
		out, _ := podman.User(ctx, "logs", "--tail", "5000", "cron").Timeout(60 * time.Second).Combined()
		return out
	}
	cronJobWait   = 10 * time.Minute
	cronStampWait = 130 * time.Second

	cronLogLineRe = rx.New(`^(\S+) .*\[Job "([^"]*" \([0-9a-f]+)\)\] (Started|Finished) `)
)

// oldCronGoing reads the log of the old container and tells if a job that started in the last hours is still running
func oldCronGoing(log string, now time.Time) bool {
	open := map[string]bool{}
	for _, l := range strings.Split(log, "\n") {
		m := cronLogLineRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		delete(open, m[2])
		if t, err := time.Parse(time.RFC3339, m[1]); m[3] == "Started" && err == nil && now.Sub(t) < 6*time.Hour {
			open[m[2]] = true
		}
	}
	return len(open) > 0
}

// cronRunnerAlive waits until the system cron has really started docker-crons, nothing is moved before that
func cronRunnerAlive() bool {
	for end := time.Now().Add(cronStampWait); ; time.Sleep(2 * time.Second) {
		if st, err := os.Stat(cronStamp()); err == nil && time.Since(st.ModTime()) < 150*time.Second {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// probe runs "true" in every container the jobs use, the same way a job is run
func (a *cronAccount) probe(jobs []crons.Job, list []cronContainer) error {
	done := map[string]bool{}
	for _, j := range jobs {
		up := false
		for _, c := range list {
			up = up || c.named(j.Container)
		}
		if done[j.Container] || !up {
			continue
		}
		done[j.Container] = true
		res := make(chan error, 1)
		go func() {
			_, _, err := a.exec(crons.Job{Container: j.Container, Command: "true", User: j.User}, list)
			res <- err
		}()
		select {
		case err := <-res:
			// a container without "true" still answered
			if err != nil && !strings.Contains(err.Error(), "not found") && !strings.Contains(err.Error(), "no such file") && !errors.As(err, new(cronExit)) {
				return fmt.Errorf("a test command in %s did not run: %v", j.Container, err)
			}
		case <-time.After(time.Minute):
			return errors.New("a test command in " + j.Container + " did not end")
		}
	}
	return nil
}
