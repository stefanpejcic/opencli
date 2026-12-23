// ##############################################################################
// Script Name: internal/broker/broker.go
// Description: Runs allowed opencli commands as root on the host for the OpenPanel container.
// Usage: opencli broker (server) | OPENCLI_BROKER=<socket> opencli <command> (client)
// Author: Stefan Pejcic
// Created: 21.12.2026
// Last Modified: 21.12.2026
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

// Package broker lets the OpenPanel container run a fixed list of opencli commands on the host without the root podman socket
package broker

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"opencli/internal/grant"
)

const (
	// Dir is created once at boot and never removed, the panel container mounts it and a recreated dir wouldn't show up there
	Dir    = "/run/openpanel/broker"
	Socket = Dir + "/broker.sock"
	// GrantsFile keeps the registered grants over a broker restart, root only
	GrantsFile = "/run/openpanel/broker-grants/grants.json"
	// EnvVar set in the OpenPanel image turns opencli into a client of the socket it names
	EnvVar = "OPENCLI_BROKER"
	// PanelUser is the host user the panel container will run as, root is allowed until then
	PanelUser = "openpanel"
)

// frame types, client to broker: args, stdin chunk, stdin closed; broker to client: stdout, stderr, exit code, refusal
const (
	fArgs   byte = 'A'
	fStdin  byte = 'I'
	fClose  byte = 'C'
	fStdout byte = 'O'
	fStderr byte = 'E'
	fExit   byte = 'X'
	fRefuse byte = 'R'
)

const (
	maxFrame      = 1 << 20
	maxArgsBytes  = 64 << 10
	maxConcurrent = 64
	// maxConns bounds the open connections, well above maxConcurrent so grant requests get through while commands run
	maxConns = 512
	// opencli exits 126 when the broker refused the command, same as a shell for "found but not allowed to run"
	RefusedCode = 126
)

var (
	// Binary is what the broker runs, tests point it elsewhere
	Binary = "/usr/local/opencli/opencli"
	errBig = errors.New("frame too large")
)

func writeFrame(w io.Writer, t byte, p []byte) error {
	hdr := make([]byte, 5)
	hdr[0] = t
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(p)))
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(p)
	return err
}

func readFrame(r io.Reader) (byte, []byte, error) {
	hdr := make([]byte, 5)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > maxFrame {
		return 0, nil, errBig
	}
	p := make([]byte, n)
	_, err := io.ReadFull(r, p)
	return hdr[0], p, err
}

// lockedWriter keeps stdout and stderr frames from interleaving mid-frame
type lockedWriter struct {
	mu *sync.Mutex
	c  net.Conn
	t  byte
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for off := 0; off < len(p); off += maxFrame {
		end := min(off+maxFrame, len(p))
		if err := writeFrame(w.c, w.t, p[off:end]); err != nil {
			return off, err
		}
	}
	return len(p), nil
}

// allowedPeers is root and, once it exists, the openpanel user, tests swap it
var allowedPeers = func() map[uint32]bool {
	ok := map[uint32]bool{0: true}
	if u, err := user.Lookup(PanelUser); err == nil {
		if id, err := strconv.ParseUint(u.Uid, 10, 32); err == nil {
			ok[uint32(id)] = true
		}
	}
	return ok
}

func peerUID(c net.Conn) (uint32, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return cred.Uid, nil
}

// Serve listens on socket until the listener fails, one goroutine per request
func Serve(socket string, logf func(string, ...any)) error {
	if err := grant.Ensure(); err != nil {
		logf("grant keys: %v", err)
	}
	Grants.Load(GrantsFile, time.Now())
	if err := os.MkdirAll(filepath.Dir(socket), 0o750); err != nil {
		return err
	}
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer ln.Close()
	gid := 0
	if g, err := user.LookupGroup(PanelUser); err == nil {
		gid, _ = strconv.Atoi(g.Gid)
	}
	_ = os.Chown(socket, 0, gid)
	_ = os.Chmod(socket, 0o660)
	logf("broker listening on %s", socket)

	conns := make(chan struct{}, maxConns)
	for {
		c, err := ln.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		conns <- struct{}{}
		go func() {
			defer func() { <-conns }()
			handle(c, logf)
		}()
	}
}

// cmdSlots bounds the commands running at once. It's taken once the request is known to be a command:
// taken at accept, 64 slow commands left logins waiting for their grant until the panel gave up after 30s
var cmdSlots = make(chan struct{}, maxConcurrent)

func handle(c net.Conn, logf func(string, ...any)) {
	defer c.Close()
	var wmu sync.Mutex
	refuse := func(msg string) {
		wmu.Lock()
		defer wmu.Unlock()
		_ = writeFrame(c, fRefuse, []byte(msg))
	}

	uid, err := peerUID(c)
	if err != nil || !allowedPeers()[uid] {
		logf("refused connection from uid %d: %v", uid, err)
		refuse("not allowed")
		return
	}

	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	t, p, err := readFrame(c)
	if err == nil && t == fAuth {
		var r AuthRequest
		rep := AuthReply{Err: "bad request"}
		if json.Unmarshal(p, &r) == nil {
			rep = Auth(r)
		}
		if rep.Err != "" && r.Op != "register" && r.Op != "autoupdate" {
			logf("auth %s for %q refused: %s", r.Op, short(r.User), rep.Err)
		}
		if r.Op == "register" && rep.Err == "" {
			if err := Grants.Save(GrantsFile, time.Now()); err != nil {
				logf("save grants: %v", err)
			}
		}
		wmu.Lock()
		_ = writeFrame(c, fAuth, authReply(rep))
		wmu.Unlock()
		return
	}
	if err != nil || t != fArgs || len(p) > maxArgsBytes {
		refuse("bad request")
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	var args []string
	if err := json.Unmarshal(p, &args); err != nil {
		refuse("bad request")
		return
	}
	if len(args) == 0 {
		refuse("bad request")
		return
	}

	var stdout io.Writer = lockedWriter{&wmu, c, fStdout}
	var filter *ownLines
	// with grants on, a command that names an account's things runs only for an account that logged in
	if grant.Enforced() {
		if err := CheckOwner(args, &Grants); err != nil {
			logf("refused %q: %v", redact(args), err)
			refuse("refused: " + err.Error())
			return
		}
		if listsAll(args) {
			if filter, err = newOwnLines(stdout, &Grants); err != nil {
				logf("refused %q: %v", redact(args), err)
				refuse("refused: " + err.Error())
				return
			}
			stdout = filter
		}
	}

	// the child checks the allowlist with the binary on disk now, so an opencli update brings new commands without restarting the broker
	select {
	case cmdSlots <- struct{}{}:
	default:
		logf("all %d command slots busy, %q waits", maxConcurrent, redact(args))
		cmdSlots <- struct{}{}
	}
	defer func() { <-cmdSlots }()
	cmd := exec.Command(Binary, append([]string{"broker", "--exec"}, args...)...)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "LANG=C.UTF-8", "OPENCLI_CALLER=openpanel"}
	cmd.Dir = "/"
	// own process group so a cancelled request takes its children with it, Background() ones use setsid and stay
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = stdout
	cmd.Stderr = lockedWriter{&wmu, c, fStderr}
	// a grandchild that kept our pipes open mustn't hold the answer back
	cmd.WaitDelay = 3 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		refuse("broker error")
		return
	}
	if err := cmd.Start(); err != nil {
		logf("start %s: %v", args[0], err)
		refuse("broker could not start opencli")
		return
	}

	done := make(chan struct{})
	go func() {
		// stdin frames until the client closes stdin, a dropped connection kills the command like a cancelled exec would
		defer stdin.Close()
		for {
			t, p, err := readFrame(c)
			if err != nil {
				select {
				case <-done:
				default:
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
					time.AfterFunc(5*time.Second, func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
				}
				return
			}
			switch t {
			case fStdin:
				if _, err := stdin.Write(p); err != nil {
					// the command stopped reading, keep draining so a disconnect is still noticed
					continue
				}
			case fClose:
				_ = stdin.Close()
			}
		}
	}()

	code := 0
	defer func() {
		if code == RefusedCode {
			logf("refused %q", redact(args))
		}
	}()
	if err := cmd.Wait(); err != nil {
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int(ws.Signal())
			} else {
				code = ee.ExitCode()
			}
		default:
			code = 1
		}
	}
	close(done)
	if filter != nil {
		filter.Flush()
	}
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(code))
	wmu.Lock()
	_ = writeFrame(c, fExit, b)
	wmu.Unlock()
}

// Client sends args to the broker and plays its answer back as if opencli ran here
func Client(socket string, args []string) int {
	var c net.Conn
	var err error
	// the broker may still be starting right after boot or an update
	for i := 0; i < 30; i++ {
		if c, err = net.Dial("unix", socket); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "opencli: broker not reachable at %s: %v\n", socket, err)
		return 1
	}
	defer c.Close()
	var wmu sync.Mutex
	b, _ := json.Marshal(args)
	if err := writeFrame(c, fArgs, b); err != nil {
		fmt.Fprintf(os.Stderr, "opencli: broker: %v\n", err)
		return 1
	}
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				wmu.Lock()
				werr := writeFrame(c, fStdin, buf[:n])
				wmu.Unlock()
				if werr != nil {
					return
				}
			}
			if err != nil {
				wmu.Lock()
				_ = writeFrame(c, fClose, nil)
				wmu.Unlock()
				return
			}
		}
	}()
	for {
		t, p, err := readFrame(c)
		if err != nil {
			fmt.Fprintf(os.Stderr, "opencli: broker connection lost: %v\n", err)
			return 1
		}
		switch t {
		case fStdout:
			_, _ = os.Stdout.Write(p)
		case fStderr:
			_, _ = os.Stderr.Write(p)
		case fRefuse:
			fmt.Fprintln(os.Stderr, string(p))
			return RefusedCode
		case fExit:
			if len(p) != 4 {
				return 1
			}
			return int(binary.BigEndian.Uint32(p))
		}
	}
}
