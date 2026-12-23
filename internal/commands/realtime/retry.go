// ##############################################################################
// Script Name: internal/commands/realtime/retry.go
// Description: Real-time malware scanning: retries for files whose scan failed.
// Usage: opencli malware-realtime <status [--json]|enable [--scanner=<name>] [--action=<name>]|disable|scanner <auto|imunify|clamav|maldet>|action <quarantine|notify>|exclude <list|add <folder>|remove <folder>>>
// Author: Stefan Pejcic
// Created: 04.12.2026
// Last Modified: 04.12.2026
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
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	// first retry after retryFirst, doubling up to retryMax, given up after retryFor
	retryFirst = 30 * time.Second
	retryMax   = 15 * time.Minute
	retryFor   = 24 * time.Hour
)

type retryItem struct {
	first, next time.Time
	tries       int
	dir         bool
}

// retries holds files whose scan failed, so a scanner that's down for hours doesn't lose them
type retries struct {
	mu    sync.Mutex
	items map[string]*retryItem
}

func newRetries() *retries { return &retries{items: map[string]*retryItem{}} }

func retryDelay(tries int) time.Duration {
	d := retryFirst
	for i := 1; i < tries && d < retryMax; i++ {
		d *= 2
	}
	return min(d, retryMax)
}

// failed schedules the next try for each target and returns the ones that have waited longer than retryFor
func (r *retries) failed(batch []target, now time.Time) (gaveUp []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range batch {
		it := r.items[t.path]
		if it == nil {
			if len(r.items) >= pendingLimit {
				r.collapseLocked()
			}
			it = &retryItem{first: now}
			r.items[t.path] = it
		}
		it.tries++
		it.dir = it.dir || t.dir
		if now.Sub(it.first) >= retryFor {
			gaveUp = append(gaveUp, t.path)
			delete(r.items, t.path)
			continue
		}
		it.next = now.Add(retryDelay(it.tries))
	}
	sort.Strings(gaveUp)
	return gaveUp
}

// collapseLocked swaps every path for its site folder, same as the pending list does
func (r *retries) collapseLocked() {
	sites := map[string]*retryItem{}
	for path, it := range r.items {
		s := siteDir(path)
		if cur := sites[s]; cur == nil || it.first.Before(cur.first) {
			sites[s] = &retryItem{first: it.first, next: it.next, tries: it.tries, dir: true}
		}
	}
	r.items = sites
}

// due returns what is ready for another try, still held until done or failed says how it went
func (r *retries) due(now time.Time) []target {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []target
	for path, it := range r.items {
		if !now.Before(it.next) {
			out = append(out, target{path, it.dir})
			// pushed back so the next tick doesn't send it again while the scan runs
			it.next = now.Add(retryMax)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}

// dropGone forgets files that were deleted while they waited, so they aren't counted as waiting
func (r *retries) dropGone() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for path := range r.items {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			delete(r.items, path)
		}
	}
}

// done forgets paths that were scanned, also when the scan came from a new change and not from a retry
func (r *retries) done(batch []target) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range batch {
		delete(r.items, t.path)
	}
}

func (r *retries) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.items)
}

type savedRetry struct {
	Path  string `json:"path"`
	First int64  `json:"first"`
	Tries int    `json:"tries"`
	Dir   bool   `json:"dir,omitempty"`
}

func (r *retries) save(file string) {
	r.mu.Lock()
	items := make([]savedRetry, 0, len(r.items))
	for path, it := range r.items {
		items = append(items, savedRetry{path, it.first.Unix(), it.tries, it.dir})
	}
	r.mu.Unlock()
	if len(items) == 0 {
		os.Remove(file)
		return
	}
	raw, _ := json.Marshal(items)
	os.MkdirAll(filepath.Dir(file), 0o700)
	tmp := file + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		os.Rename(tmp, file)
	}
}

// load puts back what save wrote, each file gets one try right after the restart
func (r *retries) load(file string, now time.Time) int {
	var items []savedRetry
	raw, err := os.ReadFile(file)
	os.Remove(file)
	if err != nil || json.Unmarshal(raw, &items) != nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, it := range items {
		if !watched(it.Path) || len(r.items) >= pendingLimit {
			continue
		}
		first := time.Unix(it.First, 0)
		if first.After(now) {
			first = now
		}
		r.items[it.Path] = &retryItem{first: first, next: now, tries: it.Tries, dir: it.Dir}
		n++
	}
	return n
}
