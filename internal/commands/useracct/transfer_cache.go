// ##############################################################################
// Script Name: internal/commands/useracct/transfer_cache.go
// Description: Brings what redis, valkey and memcached keep in memory over to the destination and fills varnish there.
// Usage: imported by user-transfer
// Author: Stefan Pejcic
// Created: 25.12.2026
// Last Modified: 25.12.2026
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

package useracct

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"opencli/internal/podman"
	"opencli/internal/sh"
)

const (
	cacheWait = 10 * time.Second // visitors wait meanwhile, a cache isn't worth more

	redisOut = `C=$(command -v valkey-cli || command -v redis-cli) || exit 1
[ "$("$C" DBSIZE)" != 0 ] && [ "$("$C" SAVE)" = OK ] || exit 1
cat "$("$C" CONFIG GET dir | tail -n1)/$("$C" CONFIG GET dbfilename | tail -n1)"`
	// saving is off there, so the restart after this loads the file and doesn't write over it
	redisIn = `C=$(command -v valkey-cli || command -v redis-cli) || exit 1
for i in $(seq 50); do [ "$("$C" PING 2>/dev/null)" = PONG ] && break; sleep 0.1; done
cat > "$("$C" CONFIG GET dir | tail -n1)/$("$C" CONFIG GET dbfilename | tail -n1)"`
	memcachedPipe = `exec nc 127.0.0.1 11211`
)

// saveCaches runs when no request is left here, logins and carts are often only in there
func (t *transferJob) saveCaches(containers []string) string {
	dir, err := os.MkdirTemp("", "op-caches-")
	if err != nil {
		return ""
	}
	for _, n := range containers {
		if n != "redis" && n != "valkey" && n != "memcached" {
			continue
		}
		f, err := os.OpenFile(dir+"/"+n, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			continue
		}
		if n == "memcached" {
			err = readMemcached(podman.User(t.context, "exec", "-i", n, "sh", "-c", memcachedPipe).Timeout(cacheWait), f)
		} else {
			err = podman.User(t.context, "exec", n, "sh", "-c", redisOut).Stdout(f).NoErr().Timeout(cacheWait).Run()
		}
		f.Close()
		if err != nil {
			os.Remove(dir + "/" + n)
		}
	}
	return dir
}

// restoreCaches starts the caches before the website, a failure only means it starts with an empty one
func (t *transferJob) restoreCaches(dir string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		n := e.Name()
		f, err := os.Open(dir + "/" + n)
		if err != nil {
			continue
		}
		t.remoteCompose("podman-compose up -d " + n)
		if n == "memcached" {
			time.Sleep(500 * time.Millisecond)
			err = writeMemcached(t.ssh(t.execThere(n, memcachedPipe)).Timeout(cacheWait), f)
		} else {
			err = t.ssh(t.execThere(n, redisIn)).StdinReader(f).Quiet().Timeout(cacheWait).Run()
			if err == nil && !t.ssh(t.podmanThere("restart -t 5 "+n)).Stdin("").Quiet().Timeout(30*time.Second).OK() {
				err = errors.New("restart failed")
			}
		}
		f.Close()
		if err != nil {
			t.log("[!] Warning: " + n + " starts empty on the destination: " + err.Error())
		} else {
			t.log("Copied what " + n + " had in memory.")
		}
	}
}

// memTalk runs fn over a connection to memcached
func memTalk(c *sh.Cmd, fn func(w io.Writer, r *bufio.Reader) error) error {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := c.StdinReader(inR).Stdout(outW).NoErr().Run()
		inR.CloseWithError(io.ErrClosedPipe)
		outW.CloseWithError(io.EOF)
		done <- err
	}()
	err := fn(inW, bufio.NewReaderSize(outR, 1<<16))
	io.WriteString(inW, "quit\r\n")
	inW.Close()
	go io.Copy(io.Discard, outR)
	<-done
	return err
}

// readMemcached writes every item as a set command, noreply so they can all be sent at once
func readMemcached(c *sh.Cmd, to io.Writer) error {
	return memTalk(c, func(w io.Writer, r *bufio.Reader) error {
		io.WriteString(w, "lru_crawler metadump all\r\n")
		exp := map[string]string{}
		var keys []string
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				return err
			}
			l = strings.TrimSpace(l)
			if l == "END" {
				break
			}
			if !strings.HasPrefix(l, "key=") {
				return errors.New("memcached answered " + l)
			}
			f := strings.Fields(l)
			key, err := url.PathUnescape(strings.TrimPrefix(f[0], "key="))
			if err != nil || strings.ContainsAny(key, " \r\n\t\x00") {
				continue
			}
			e := "0"
			for _, x := range f[1:] {
				if v, ok := strings.CutPrefix(x, "exp="); ok && v != "-1" {
					e = v
				}
			}
			exp[key], keys = e, append(keys, key)
		}
		for part := range slices.Chunk(keys, 50) {
			io.WriteString(w, "get "+strings.Join(part, " ")+"\r\n")
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return err
				}
				f := strings.Fields(l)
				if len(f) == 1 && f[0] == "END" {
					break
				}
				if len(f) < 4 || f[0] != "VALUE" {
					return errors.New("memcached answered " + strings.TrimSpace(l))
				}
				n, err := strconv.Atoi(f[3])
				if err != nil || n < 0 || n > 1<<30 {
					return errors.New("bad item size")
				}
				if _, err := fmt.Fprintf(to, "set %s %s %s %d noreply\r\n", f[1], f[2], exp[f[1]], n); err != nil {
					return err
				}
				if _, err := io.CopyN(to, r, int64(n)+2); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func writeMemcached(c *sh.Cmd, from io.Reader) error {
	return memTalk(c, func(w io.Writer, r *bufio.Reader) error {
		if _, err := io.Copy(w, from); err != nil {
			return err
		}
		// its answer comes after everything before it was stored
		io.WriteString(w, "version\r\n")
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				return err
			}
			if strings.HasPrefix(l, "VERSION") {
				return nil
			}
		}
	})
}

// popularPages are the most visited pages in a caddy access log
func popularPages(r io.Reader, limit int) []string {
	hits := map[string]int{}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var l struct {
			Status  int
			Request struct{ Method, URI string }
		}
		if json.Unmarshal(sc.Bytes(), &l) == nil && l.Status == 200 && l.Request.Method == "GET" && strings.HasPrefix(l.Request.URI, "/") {
			hits[l.Request.URI]++
		}
	}
	pages := make([]string, 0, len(hits))
	for p := range hits {
		pages = append(pages, p)
	}
	sort.Slice(pages, func(i, j int) bool {
		if hits[pages[i]] != hits[pages[j]] {
			return hits[pages[i]] > hits[pages[j]]
		}
		return pages[i] < pages[j]
	})
	return pages[:min(limit, len(pages))]
}

// warmVarnish asks for the popular pages on the destination, varnish can't export its cache
func (t *transferJob) warmVarnish(domains []string) {
	var b strings.Builder
	for _, d := range domains {
		out, _ := sh.C("tail", "-n", "5000", "/var/log/caddy/domlogs/"+d+"/access.log").NoErr().Raw()
		for _, p := range popularPages(strings.NewReader(out), 30) {
			b.WriteString("curl --noproxy '*' -gsk -o /dev/null -m 20 --resolve " + shellQuote(d+":443:127.0.0.1") + " -- " + shellQuote("https://"+d+p) + "\n")
		}
	}
	if b.Len() > 0 {
		t.ssh("nohup sh -s >/dev/null 2>&1").Stdin(b.String()).Quiet().Background()
	}
}
