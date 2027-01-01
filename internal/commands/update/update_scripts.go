// ##############################################################################
// Script Name: internal/commands/update/update_scripts.go
// Description: Runs the UPDATE.sh of every version between the installed and the new one, and remembers the ones left.
// Usage: opencli update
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
package update

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/text"
)

const scriptMaxTries = 3 // a script that keeps failing isn't run every night forever

var scriptsURL = "https://raw.githubusercontent.com/stefanpejcic/OpenPanel/refs/heads/main/UPDATES/"

// vars so tests can change them
var (
	// one "version failed-tries" per line, written before the new version is, so an update that's stopped halfway goes on from here
	pendingFile  = "/etc/openpanel/upgrade/pending_scripts"
	startedFile  = "/etc/openpanel/upgrade/started"
	fetchScript  = fetchUpdateScript
	touchLock    = func() { touch(updateLock) }
	releaseRe    = rx.New(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	scriptsRetry = 3 * time.Second
)

type pendingScript struct {
	version string
	tries   int
}

type scriptResult int

const (
	scriptDone    scriptResult = iota // ran, or the version has none
	scriptFailed                      // ran and didn't finish
	scriptUnknown                     // GitHub didn't answer, so it may exist
)

// versionsBetween lists the releases after from up to to, oldest first
func versionsBetween(from, to string, tags func() []string) ([]string, error) {
	f, t := strings.Split(from, "."), strings.Split(to, ".")
	if len(f) == 3 && len(t) == 3 && f[0] == t[0] && f[1] == t[1] {
		var out []string
		for p := text.Atoi(f[2]) + 1; p <= text.Atoi(t[2]); p++ {
			out = append(out, fmt.Sprintf("%s.%s.%d", f[0], f[1], p))
		}
		return out, nil
	}
	// 2.0 to 2.1 or 3.0: only the released versions tell where 2.0 ended
	seen := map[string]bool{to: true}
	all := tags()
	for _, v := range all {
		if releaseRe.MatchString(v) && compareVersions(from, v) == -1 && compareVersions(v, to) == -1 {
			seen[v] = true
		}
	}
	// 2.1.0 can follow 2.0.40 directly, only a list without the new version itself isn't the real one
	if !slices.Contains(all, to) {
		return nil, fmt.Errorf("could not get the list of versions between %s and %s", from, to)
	}
	var out []string
	for v := range seen {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return versionBefore(out[i], out[j]) })
	return out, nil
}

func readPending() []pendingScript {
	var out []pendingScript
	for _, l := range conf.Lines(pendingFile) {
		f := strings.Fields(l)
		if len(f) == 0 || !releaseRe.MatchString(f[0]) {
			continue
		}
		p := pendingScript{version: f[0]}
		if len(f) > 1 {
			p.tries, _ = strconv.Atoi(f[1])
		}
		out = append(out, p)
	}
	return out
}

func writePending(list []pendingScript) error {
	if len(list) == 0 {
		if err := os.Remove(pendingFile); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	var b strings.Builder
	for _, p := range list {
		fmt.Fprintf(&b, "%s %d\n", p.version, p.tries)
	}
	os.MkdirAll(filepath.Dir(pendingFile), 0o755)
	if err := os.WriteFile(pendingFile+".tmp", []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(pendingFile+".tmp", pendingFile)
}

// mergePending adds versions to the ones left from an earlier update
func mergePending(old []pendingScript, versions []string) []pendingScript {
	have := map[string]bool{}
	for _, p := range old {
		have[p.version] = true
	}
	for _, v := range versions {
		if !have[v] {
			old = append(old, pendingScript{version: v})
			have[v] = true
		}
	}
	sort.SliceStable(old, func(i, j int) bool { return versionBefore(old[i].version, old[j].version) })
	return old
}

// pendingFor are the ones for versions up to version, a failed update can leave newer ones behind
func pendingFor(version string) (now, later []pendingScript) {
	for _, p := range readPending() {
		if compareVersions(p.version, version) == 1 {
			later = append(later, p)
		} else {
			now = append(now, p)
		}
	}
	return now, later
}

// startedVersion is the version an update was installing when it was stopped, "" when the last one got to its end
func startedVersion() (version string, tries int) {
	f := strings.Fields(conf.Read(startedFile))
	if len(f) < 2 || !releaseRe.MatchString(f[0]) {
		return "", 0
	}
	return f[0], text.Atoi(f[1])
}

// markStarted remembers what is being installed until markEnded, version says nothing about the steps after it
func markStarted(version string) {
	was, tries := startedVersion()
	if was != version {
		tries = 0
	}
	os.MkdirAll(filepath.Dir(startedFile), 0o755)
	os.WriteFile(startedFile, []byte(fmt.Sprintf("%s %d\n", version, tries+1)), 0o600)
}

func markEnded() { os.Remove(startedFile) }

// scriptsTime is how much longer an update may take for n scripts
func scriptsTime(n int) int { return n * updateTimeout }

// runPendingScripts runs what's left up to version, each one is taken off the list as soon as it's done
func (u *updater) runPendingScripts(version string) {
	todo, later := pendingFor(version)
	if len(todo) == 0 {
		writePending(later)
		return
	}
	u.log(fmt.Sprintf("Running update scripts from %s to %s", todo[0].version, todo[len(todo)-1].version))
	var left []pendingScript
	save := func(rest []pendingScript) {
		if err := writePending(append(append(append([]pendingScript{}, left...), rest...), later...)); err != nil {
			u.updateError("Failed to write " + pendingFile + ": " + err.Error())
		}
	}
	for i, p := range todo {
		touchLock() // its age is how sentinel and the next update tell this one is still going
		switch u.runVersionSpecificScript(p.version) {
		case scriptFailed:
			p.tries++
			if p.tries < scriptMaxTries {
				left = append(left, p)
			} else {
				u.updateError(fmt.Sprintf("The %s update script failed %d times and isn't tried again, run it by hand when the cause is fixed", p.version, p.tries))
			}
		case scriptUnknown:
			// later scripts count on the earlier ones, and they'd fail to download too
			save(todo[i:])
			u.updateError(fmt.Sprintf("Could not download the %s update script, the next opencli update goes on from it", p.version))
			return
		}
		save(todo[i+1:])
	}
}

func (u *updater) runVersionSpecificScript(version string) scriptResult {
	tmp, err := os.CreateTemp("", "tmp.")
	if err != nil {
		u.updateError("Failed to create a temporary file: " + err.Error())
		return scriptUnknown
	}
	script := tmp.Name()
	tmp.Close()
	defer os.Remove(script)
	url := scriptsURL + version + "/UPDATE.sh"
	exists, err := fetchScript(url, script)
	if err != nil {
		u.warn(err.Error())
		return scriptUnknown
	}
	if !exists {
		return scriptDone
	}
	u.log("Running the " + version + " update script")
	lf := u.logWriter()
	// from a file with stdin closed: piped into bash, a command in the script that reads stdin (apt-get) ate the rest of it and bash went on mid-line
	c := sh.C("bash", script).Timeout(updateTimeout * time.Second)
	if lf != nil {
		c.Stdout(lf).Stderr(lf)
		defer lf.Close()
	} else {
		c.Quiet()
	}
	switch code := c.Code(); code {
	case 0:
		return scriptDone
	case 124:
		u.updateError(fmt.Sprintf("The %s update script timed out after %d seconds and its remaining steps did not run, run it again: wget -O - %s | bash", version, updateTimeout, url))
	default:
		u.updateError(fmt.Sprintf("The %s update script failed with exit code %d, run it again: wget -O - %s | bash", version, code, url))
	}
	return scriptFailed
}

// fetchUpdateScript downloads url, only a 404 means there's no script, anything else that isn't the file is an error
func fetchUpdateScript(url, dest string) (exists bool, err error) {
	// a slave asks the master first, it may have no internet access of its own
	if code, ok := masterDownload(url, dest); ok {
		return code == 0, nil
	}
	for try := 0; try < 3; try++ {
		if try > 0 {
			time.Sleep(scriptsRetry)
		}
		if exists, err = getScript(url, dest); err == nil {
			return exists, nil
		}
	}
	return false, err
}

func getScript(url, dest string) (bool, error) {
	resp, err := httpClient(15*time.Second, time.Minute, true).Get(url)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("%s answered %s", url, resp.Status)
	}
	f, err := os.Create(dest)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if _, err := io.Copy(f, resp.Body); err != nil {
		return false, err
	}
	return true, nil
}

// finishScripts runs the scripts an earlier update to version left
func (u *updater) finishScripts(version string) int {
	u.startLog(version)
	u.runPendingScripts(version)
	if len(u.errors) > 0 {
		u.writeNotification("warning", "OpenPanel update completed with errors", fmt.Sprintf("Update scripts left from the update to version %s were run, but %d step(s) failed: %s", version, len(u.errors), strings.Join(u.errors, "; ")), u.logFile)
		return 1
	}
	resolveUpdateAlerts()
	u.writeNotification("info", "OpenPanel update finished", "The steps left from the update to version "+version+" are done.", u.logFile)
	u.log("Update scripts completed successfully!")
	return 0
}
