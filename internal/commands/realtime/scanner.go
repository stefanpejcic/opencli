// ##############################################################################
// Script Name: internal/commands/realtime/scanner.go
// Description: Real-time malware scanning: the ImunifyAV, ClamAV and maldet scanners.
// Usage: opencli malware-realtime <status [--json]|enable [--scanner=<name>] [--action=<name>]|disable|scanner <auto|imunify|clamav|maldet>|action <quarantine|notify>|exclude <list|add <folder>|remove <folder>>|notify-user <yes|no>>
// Author: Stefan Pejcic
// Created: 30.11.2026
// Last Modified: 30.11.2026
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

package realtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"opencli/internal/clamav"
	"opencli/internal/conf"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

type hit struct {
	path, sig string
}

// scanner is one engine the watcher can hand changed files to
type scanner interface {
	name() string
	// ready is nil when the engine is installed and answering
	ready() error
	// scan returns what it found, an engine that reports on its own later returns nothing
	scan(t []target, ext extSet) ([]hit, int, error)
}

var scannerNames = []string{"imunify", "clamav", "maldet"}

func scannerByName(n string) scanner {
	switch n {
	case "imunify":
		return imunifyScanner{}
	case "clamav":
		return clamavScanner{}
	case "maldet":
		return maldetScanner{}
	}
	return nil
}

// pickScanner resolves auto to the first engine that is ready, ImunifyAV first as its PHP signatures are the best of the three
func pickScanner(want string) (scanner, error) {
	if want != "" && want != "auto" {
		s := scannerByName(want)
		if s == nil {
			return nil, fmt.Errorf("unknown scanner %q, use one of: auto, %s", want, strings.Join(scannerNames, ", "))
		}
		if err := s.ready(); err != nil {
			return nil, fmt.Errorf("%s: %v", want, err)
		}
		return s, nil
	}
	for _, n := range scannerNames {
		if s := scannerByName(n); s.ready() == nil {
			return s, nil
		}
	}
	return nil, errors.New("no scanner is available: install ImunifyAV (opencli imunify install), enable ClamAV, or install maldet")
}

// ImunifyAV, the free one reports and ImunifyAV+ also cleans, both take the same queue command

type imunifyScanner struct{}

func (imunifyScanner) name() string { return "imunify" }

func (imunifyScanner) ready() error {
	if !sh.Has("imunify-antivirus") {
		return errors.New("ImunifyAV is not installed")
	}
	if imunifyLicense() == "" {
		return errors.New("ImunifyAV is installed but its agent doesn't answer")
	}
	return nil
}

// imunifyLicense is license_type from rstatus: imunifyAV for the free one, imunifyAVPlus with cleanup
func imunifyLicense() string {
	out, _ := sh.C("imunify-antivirus", "rstatus", "--json").Timeout(30 * time.Second).NoErr().Out()
	var v struct {
		LicenseType string `json:"license_type"`
	}
	if json.Unmarshal([]byte(out), &v) != nil {
		return ""
	}
	return v.LicenseType
}

// imunifyCleans is true when the license lets ImunifyAV remove malware itself
func imunifyCleans(license string) bool {
	l := strings.ToLower(license)
	return l != "" && l != "imunifyav"
}

func (imunifyScanner) scan(t []target, _ extSet) ([]hit, int, error) {
	t = group(t)
	if len(t) == 0 {
		return nil, 0, nil
	}
	paths := make([]string, len(t))
	for i, x := range t {
		paths[i] = x.path
	}
	// written first so the notify hook already knows these scans are ours when the first one starts
	recordQueued(paths)
	args := append([]string{"malware", "on-demand", "queue", "put"}, paths...)
	out, err := sh.C("imunify-antivirus", args...).Timeout(2 * time.Minute).Combined()
	if err != nil {
		return nil, 0, fmt.Errorf("imunify-antivirus queue put: %s", firstLine(out, err))
	}
	return nil, len(paths), nil
}

// ClamAV, the clamd container the Malware Scanner module already runs

type clamavScanner struct{}

const clamContainer = "clamav"

func (clamavScanner) name() string { return "clamav" }

func (clamavScanner) ready() error {
	// a stopped one is started by the first scan
	return clamav.Available()
}

// clamHeld keeps ClamAV up for as long as real-time scanning uses it
var clamHeld struct {
	sync.Mutex
	release func()
}

func holdClamav() error {
	clamHeld.Lock()
	defer clamHeld.Unlock()
	if clamHeld.release != nil {
		return nil
	}
	release, err := clamav.Acquire(nil)
	if err == nil {
		clamHeld.release = release
	}
	return err
}

func dropClamav() {
	clamHeld.Lock()
	defer clamHeld.Unlock()
	if clamHeld.release != nil {
		clamHeld.release()
		clamHeld.release = nil
	}
}

func (clamavScanner) scan(t []target, ext extSet) ([]hit, int, error) {
	files := expand(t, ext)
	if len(files) == 0 {
		return nil, 0, nil
	}
	if err := holdClamav(); err != nil {
		return nil, len(files), err
	}
	// without the events flag every scan leaves two podman lines in the service's journal, and conmon warns about every list it can't send in one piece
	out, err := sh.C("podman", "--events-backend=none", "--log-level=error", "exec", "-i", clamContainer, "clamdscan", "--fdpass", "--infected", "--no-summary", "--file-list=/dev/stdin").
		Stdin(strings.Join(files, "\n") + "\n").Timeout(30 * time.Minute).Combined()
	if code := sh.Code(err); code >= 2 {
		gone, bad := clamGone(out)
		if code != 2 || gone == 0 || bad != "" {
			if bad == "" {
				bad = firstLine(out, err)
			}
			// the next try checks clamd again and starts it if it's gone
			dropClamav()
			return nil, len(files), fmt.Errorf("clamdscan: %s", bad)
		}
		return parseClam(out), len(files) - gone, nil
	}
	return parseClam(out), len(files), nil
}

const clamNoAccess = "ERROR: Can't access file "

// clamGone counts the files that were deleted after the list was made, clamdscan exits with 2 for each of them but still scans the rest. bad is the first line that is a real problem, like a file that is there and can't be read.
func clamGone(out string) (gone int, bad string) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasSuffix(line, " FOUND") {
			continue
		}
		if path, ok := strings.CutPrefix(line, clamNoAccess); ok {
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				gone++
				continue
			}
		}
		return gone, strings.TrimSpace(line)
	}
	return gone, ""
}

// parseClam reads "path: Signature FOUND" lines
func parseClam(out string) []hit {
	var hits []hit
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasSuffix(line, " FOUND") {
			continue
		}
		i := strings.LastIndex(line, ": ")
		if i < 0 {
			continue
		}
		hits = append(hits, hit{line[:i], strings.TrimSuffix(line[i+2:], " FOUND")})
	}
	return hits
}

// Linux Malware Detect

type maldetScanner struct{}

const maldetSess = "/usr/local/maldetect/sess"

func maldetBin() string {
	if sh.Has("maldet") {
		return "maldet"
	}
	if conf.IsFile("/usr/local/sbin/maldet") {
		return "/usr/local/sbin/maldet"
	}
	return ""
}

func (maldetScanner) name() string { return "maldet" }

func (maldetScanner) ready() error {
	if maldetBin() == "" {
		return errors.New("maldet is not installed")
	}
	return nil
}

var maldetReportRe = rx.New(`maldet --report ([0-9]+-[0-9]+\.[0-9]+)`)

func (maldetScanner) scan(t []target, ext extSet) ([]hit, int, error) {
	files := expand(t, ext)
	if len(files) == 0 {
		return nil, 0, nil
	}
	list, err := os.CreateTemp(runDir, "maldet-list-")
	if err != nil {
		return nil, 0, err
	}
	defer os.Remove(list.Name())
	list.WriteString(strings.Join(files, "\n") + "\n")
	list.Close()
	out, err := sh.C(maldetBin(), "--file-list", list.Name()).Timeout(30 * time.Minute).Combined()
	m := maldetReportRe.FindStringSubmatch(out)
	if m == nil {
		// no report line and no error means maldet had nothing it could scan
		if err != nil {
			return nil, len(files), fmt.Errorf("maldet: %s", firstLine(out, err))
		}
		return nil, len(files), nil
	}
	b, err := os.ReadFile(maldetSess + "/session.hits." + m[1])
	if err != nil {
		b, _ = os.ReadFile(maldetSess + "/session." + m[1])
	}
	return parseMaldet(string(b)), len(files), nil
}

// parseMaldet reads "signature : /path" lines, a quarantined hit carries " => /new/place" after the path
func parseMaldet(text string) []hit {
	var hits []hit
	for _, line := range strings.Split(text, "\n") {
		i := strings.Index(line, " : /")
		if i <= 0 || strings.ContainsAny(line[:i], " \t") {
			continue
		}
		p := line[i+3:]
		if j := strings.Index(p, " => "); j >= 0 {
			p = p[:j]
		}
		hits = append(hits, hit{strings.TrimSpace(p), line[:i]})
	}
	return hits
}

func firstLine(out string, err error) string {
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	if err != nil {
		return err.Error()
	}
	return "no output"
}
