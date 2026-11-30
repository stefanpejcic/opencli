// ##############################################################################
// Script Name: internal/commands/realtime/paths.go
// Description: Real-time malware scanning: path filters and batching of changed files.
// Usage: opencli malware-realtime <status [--json]|enable [--scanner=<name>] [--action=<name>]|disable|scanner <auto|imunify|clamav|maldet>|action <quarantine|notify>>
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
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	homeBase = "/home"
	// more changed files than this in one folder and the folder is scanned as a whole
	perDirLimit = 5
	// more targets than this in one batch and they collapse to the site folders
	batchLimit = 20
	// a pending list this long is collapsed so a huge extract can't eat memory
	pendingLimit = 20000
	// cap on files taken from one moved-in folder for the scanners that want a file list
	walkLimit = 20000
)

const defaultExtensions = "php,php3,php4,php5,php7,php8,phtml,pht,phar,phps,inc,js,mjs,html,htm,shtml,svg,htaccess,pl,py,cgi,sh,so,exe,ico,suspected"

// same folders ImunifyAV watches, group 1 is the account's context
var volRe = regexp.MustCompile(`^(/home/([^/]+)/docker-data/volumes/[^/]+_html_data/_data)(?:/(.*))?$`)

type target struct {
	path string
	dir  bool
}

// volume splits a host path into the html volume root, the context and the path inside the volume
func volume(p string) (root, ctx, rel string, ok bool) {
	m := volRe.FindStringSubmatch(p)
	if m == nil {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

// skipped is true for our own quarantine and for node_modules
func skipped(rel string) bool {
	return rel == ".quarantine" || strings.HasPrefix(rel, ".quarantine/") || strings.Contains("/"+rel+"/", "/node_modules/")
}

// watched is true for a path inside an account's html volume that isn't skipped
func watched(p string) bool {
	_, _, rel, ok := volume(p)
	return ok && !skipped(rel)
}

type extSet struct {
	all bool
	set map[string]bool
}

func parseExtensions(list string) extSet {
	e := extSet{set: map[string]bool{}}
	for _, x := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' }) {
		x = strings.ToLower(strings.TrimPrefix(x, "."))
		if x == "*" {
			e.all = true
		}
		if x != "" {
			e.set[x] = true
		}
	}
	return e
}

// want checks the part after the last dot, so .htaccess matches htaccess
func (e extSet) want(name string) bool {
	if e.all {
		return true
	}
	i := strings.LastIndexByte(name, '.')
	return i >= 0 && e.set[strings.ToLower(name[i+1:])]
}

type pendingItem struct {
	first, last time.Time
	dir         bool
}

// pending holds changed paths until they've been quiet for delay, a file written in pieces is scanned once
type pending struct {
	mu     sync.Mutex
	delay  time.Duration
	maxAge time.Duration
	items  map[string]*pendingItem
}

func newPending(delay time.Duration) *pending {
	return &pending{delay: delay, maxAge: 5 * delay, items: map[string]*pendingItem{}}
}

func (p *pending) add(path string, dir bool, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if it := p.items[path]; it != nil {
		it.last = now
		it.dir = it.dir || dir
		return
	}
	if len(p.items) >= pendingLimit {
		p.collapseLocked(now)
	}
	p.items[path] = &pendingItem{first: now, last: now, dir: dir}
}

// collapseLocked swaps every pending path for its site folder
func (p *pending) collapseLocked(now time.Time) {
	sites := map[string]*pendingItem{}
	for path, it := range p.items {
		s := siteDir(path)
		if cur := sites[s]; cur == nil || it.first.Before(cur.first) {
			sites[s] = &pendingItem{first: it.first, last: now, dir: true}
		}
	}
	p.items = sites
}

// due removes and returns what has been quiet for delay or waiting longer than maxAge
func (p *pending) due(now time.Time) []target {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []target
	for path, it := range p.items {
		if now.Sub(it.last) >= p.delay || now.Sub(it.first) >= p.maxAge {
			out = append(out, target{path, it.dir})
			delete(p.items, path)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}

func (p *pending) size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.items)
}

// siteDir is the first folder under the volume root, the volume root itself for files directly in it
func siteDir(p string) string {
	root, _, rel, ok := volume(p)
	if !ok {
		return filepath.Dir(p)
	}
	if i := strings.IndexByte(rel, '/'); i > 0 {
		return root + "/" + rel[:i]
	}
	return root
}

// dedupe drops repeats and anything that sits inside a folder that is already a target
func dedupe(in []target) []target {
	sort.Slice(in, func(i, j int) bool { return in[i].path < in[j].path })
	var dirs []string
	for _, t := range in {
		if t.dir {
			dirs = append(dirs, t.path)
		}
	}
	var out []target
	seen := map[string]bool{}
	for _, t := range in {
		if seen[t.path] {
			continue
		}
		inside := false
		for _, d := range dirs {
			if d != t.path && strings.HasPrefix(t.path, d+"/") {
				inside = true
				break
			}
		}
		if !inside {
			seen[t.path] = true
			out = append(out, t)
		}
	}
	return out
}

// group keeps the scan count low for scanners that run one scan per path
func group(in []target) []target {
	in = dedupe(in)
	perDir := map[string]int{}
	for _, t := range in {
		if !t.dir {
			perDir[filepath.Dir(t.path)]++
		}
	}
	var out []target
	for _, t := range in {
		if !t.dir && perDir[filepath.Dir(t.path)] > perDirLimit {
			out = append(out, target{filepath.Dir(t.path), true})
			continue
		}
		out = append(out, t)
	}
	out = dedupe(out)
	if len(out) <= batchLimit {
		return out
	}
	var sites []target
	for _, t := range out {
		sites = append(sites, target{siteDir(t.path), true})
	}
	return dedupe(sites)
}

// expand turns folder targets into the files in them, for scanners that take a file list
func expand(in []target, ext extSet) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] && len(out) < walkLimit {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, t := range dedupe(in) {
		if !t.dir {
			if st, err := os.Lstat(t.path); err == nil && st.Mode().IsRegular() {
				add(t.path)
			}
			continue
		}
		filepath.WalkDir(t.path, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if !watched(p) {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type().IsRegular() && ext.want(d.Name()) {
				add(p)
			}
			if len(out) >= walkLimit {
				return filepath.SkipAll
			}
			return nil
		})
	}
	return out
}
