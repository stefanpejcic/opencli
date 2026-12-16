// ##############################################################################
// Script Name: internal/waflog/waflog.go
// Description: Reads, copies and purges a domain's entries in the Coraza WAF audit logs, the shared all.log and the older per-domain files.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 16.12.2026
// Last Modified: 16.12.2026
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

package waflog

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Dir is swapped in tests
var Dir = "/var/log/caddy/coraza_waf"

// SharedName is the log every domain writes to, one WAF instance per distinct rule set instead of one per domain
const SharedName = "all.log"

func Shared() string { return Dir + "/" + SharedName }

// Legacy is the per-domain log from before all.log, still read until logrotate drops it
func Legacy(domain string) string { return Dir + "/" + domain + ".log" }

var serverID = []byte(`"server_id":"`)

// Host is the entry's server_id, caddy puts the request host there without the port
func Host(line []byte) string {
	i := bytes.Index(line, serverID)
	if i < 0 {
		return ""
	}
	rest := line[i+len(serverID):]
	j := bytes.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return string(rest[:j])
}

// Belongs is true when the entry came through this domain's site block, the template serves the domain and its www.
func Belongs(line []byte, domain string) bool {
	h := Host(line)
	return h != "" && (strings.EqualFold(h, domain) || strings.EqualFold(h, "www."+domain))
}

// owner finds which of the wanted domains (keyed lowercase) a host belongs to, the exact name wins over the www. form
func owner(want map[string]string, host string) (string, bool) {
	h := strings.ToLower(host)
	if d, ok := want[h]; ok {
		return d, true
	}
	if strings.HasPrefix(h, "www.") {
		d, ok := want[h[4:]]
		return d, ok
	}
	return "", false
}

// each calls fn for every non-empty line of a plain or gzipped file
func each(path string, fn func(line []byte)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	}
	br := bufio.NewReaderSize(r, 256*1024)
	for {
		line, err := br.ReadBytes('\n')
		if l := bytes.TrimSpace(line); len(l) > 0 {
			fn(l)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// ByDomain reads the current logs once and returns each domain's entries, oldest first, per-domain file before all.log
func ByDomain(domains []string) map[string][][]byte {
	out := map[string][][]byte{}
	want := map[string]string{}
	for _, d := range domains {
		want[strings.ToLower(d)] = d
		each(Legacy(d), func(l []byte) { out[d] = append(out[d], append([]byte(nil), l...)) })
	}
	each(Shared(), func(l []byte) {
		if d, ok := owner(want, Host(l)); ok {
			out[d] = append(out[d], append([]byte(nil), l...))
		}
	})
	return out
}

// Lines is one domain's current entries, oldest first
func Lines(domain string) [][]byte { return ByDomain([]string{domain})[domain] }

// Size is how many bytes of the current logs belong to the domain
func Size(domain string) int64 {
	var n int64
	for _, l := range Lines(domain) {
		n += int64(len(l)) + 1
	}
	return n
}

// Extract writes the domain's current entries to dst in the per-domain format, false when it has none
func Extract(domain, dst string) (bool, error) {
	lines := Lines(domain)
	if len(lines) == 0 {
		return false, nil
	}
	var b bytes.Buffer
	for _, l := range lines {
		b.Write(l)
		b.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(dst, b.Bytes(), 0o640)
}

// Purge drops the domains' per-domain files and their entries in all.log and its rotations, so a new owner of the name doesn't see them
func Purge(domains ...string) error {
	if len(domains) == 0 {
		return nil
	}
	gone := map[string]string{}
	ents, _ := os.ReadDir(Dir)
	for _, d := range domains {
		gone[strings.ToLower(d)] = d
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), d+".log") {
				os.Remove(Dir + "/" + e.Name())
			}
		}
	}
	drop := func(l []byte) bool {
		_, ok := owner(gone, Host(l))
		return ok
	}
	var first error
	for _, e := range ents {
		if e.Name() != SharedName && !strings.HasPrefix(e.Name(), SharedName+".") {
			continue
		}
		if err := filterFile(Dir+"/"+e.Name(), e.Name() == SharedName, drop); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// filterFile removes the lines drop picks, all.log is rewritten in place because caddy keeps it open for appending, rotations go through a temp file
func filterFile(path string, inPlace bool, drop func([]byte) bool) error {
	if inPlace {
		return filterInPlace(path, drop)
	}
	var kept bytes.Buffer
	dropped := false
	if err := each(path, func(l []byte) {
		if drop(l) {
			dropped = true
			return
		}
		kept.Write(l)
		kept.WriteByte('\n')
	}); err != nil || !dropped {
		return err
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, st.Mode().Perm())
	if err != nil {
		return err
	}
	var w io.Writer = out
	var gz *gzip.Writer
	if strings.HasSuffix(path, ".gz") {
		gz = gzip.NewWriter(out)
		w = gz
	}
	_, err = w.Write(kept.Bytes())
	if gz != nil {
		if cerr := gz.Close(); err == nil {
			err = cerr
		}
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// filterInPlace keeps the inode caddy appends to, lines caddy wrote while we filtered are put back after the kept ones
func filterInPlace(path string, drop func([]byte) bool) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	var kept bytes.Buffer
	dropped := false
	for _, l := range bytes.SplitAfter(data, []byte("\n")) {
		if t := bytes.TrimSpace(l); len(t) > 0 && drop(t) {
			dropped = true
			continue
		}
		kept.Write(l)
	}
	if !dropped {
		return nil
	}
	if st, err := f.Stat(); err == nil && st.Size() > int64(len(data)) {
		tail := make([]byte, st.Size()-int64(len(data)))
		if n, _ := f.ReadAt(tail, int64(len(data))); n > 0 {
			kept.Write(tail[:n])
		}
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err = f.WriteAt(kept.Bytes(), 0)
	return err
}
