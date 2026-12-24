// ##############################################################################
// Script Name: internal/commands/fsagentcmd/fsagentcmd.go
// Description: File agent of one account, the OpenPanel container uses it for the account's files instead of file capabilities.
// Usage: opencli fs-agent <username>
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

package fsagentcmd

import (
	"errors"
	"fmt"
	"log"
	"net"
	"opencli/internal/grant"
	"opencli/internal/landlock"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/fsagent"
	"opencli/internal/rx"
)

func init() {
	cli.Register(&cli.Command{
		Name:   "fs-agent",
		Desc:   "File agent of one account for the OpenPanel container, started by openpanel-fsagent@<username>.socket",
		Usage:  "opencli fs-agent <username> | --system | --ping <socket>",
		Hidden: true,
		Run:    run,
	})
}

var userRE = rx.New(`^[a-z0-9_][a-z0-9_.-]{0,63}$`)

func run(args []string) int {
	if len(args) == 1 && args[0] == "--system" {
		return runSystem()
	}
	if len(args) == 2 && args[0] == "--ping" {
		return ping(args[1])
	}
	if len(args) != 1 || !userRE.MatchString(args[0]) {
		fmt.Fprintln(os.Stderr, "Usage: opencli fs-agent <username>")
		return 1
	}
	// runs as the account in its user namespace, root here is the account itself
	if os.Getuid() != 0 {
		fmt.Fprintln(os.Stderr, "opencli fs-agent runs inside the account's user namespace: podman unshare opencli fs-agent <username>")
		return 1
	}
	logger := log.New(os.Stderr, "", 0)
	// podman unshare moves it out of the service's cgroup, so a stop only kills the parent: die with it, or a stale agent keeps taking connections
	ppid := os.Getppid()
	const prSetPdeathsig = 1
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetPdeathsig, uintptr(syscall.SIGKILL), 0); errno != 0 || os.Getppid() != ppid || ppid == 1 {
		logger.Println("fs-agent: parent is gone")
		return 1
	}
	home := "/home/" + args[0]
	// tests point it elsewhere, the namespace is what limits the agent anyway
	if h := os.Getenv("OPENCLI_FSAGENT_HOME"); h != "" {
		home = h
	}
	a, err := fsagent.New(home)
	if err != nil {
		logger.Println("fs-agent:", err)
		return 1
	}
	a.Logf = logger.Printf
	l, err := fsagent.Listener()
	if err != nil {
		logger.Println("fs-agent:", err)
		return 1
	}
	// quits after 10 minutes without the panel, the socket starts it again
	if err := a.Serve(l, 10*time.Minute); err != nil {
		logger.Println("fs-agent:", err)
		return 1
	}
	return 0
}

// runSystem is openpanel-fsagent-system.service, root on the panel's write dirs outside homes
func runSystem() int {
	logger := log.New(os.Stderr, "", 0)
	if os.Getuid() != 0 {
		logger.Println("fs-agent --system runs as root")
		return 1
	}
	a, err := fsagent.NewSystem(fsagent.SystemDirs)
	if err != nil {
		logger.Println("fs-agent:", err)
		return 1
	}
	a.Logf = logger.Printf
	// root, but from here on the kernel lets it open only what it serves, whatever a request talks it into
	if err := landlock.Restrict(systemRules()); errors.Is(err, landlock.ErrUnsupported) {
		logger.Println("fs-agent:", err)
	} else if err != nil {
		logger.Println("fs-agent:", err)
		return 1
	}
	l, err := fsagent.Listener()
	if err != nil {
		logger.Println("fs-agent:", err)
		return 1
	}
	if err := a.Serve(l, 10*time.Minute); err != nil {
		logger.Println("fs-agent:", err)
		return 1
	}
	return 0
}

// systemRules are the dirs the system agent serves and what the mariadb client needs to look up who owns a domain
func systemRules() []landlock.Rule {
	var r []landlock.Rule
	for _, d := range fsagent.SystemDirs {
		r = append(r, landlock.Rule{Path: d, Access: landlock.Full})
	}
	// SystemHomeFiles, written in place
	r = append(r, landlock.Rule{Path: "/home", Access: landlock.Edit}, landlock.Rule{Path: "/dev/null", Access: landlock.Edit})
	for _, p := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc/ld.so.cache", "/etc/nsswitch.conf", "/etc/passwd", "/etc/group", "/etc/hosts",
		"/etc/resolv.conf", "/etc/localtime", "/etc/ssl", "/etc/pki", "/etc/crypto-policies", "/etc/my.cnf", "/etc/my.cnf.d", "/etc/mysql", "/etc/openpanel/mysql",
		"/etc/alternatives", grant.PubFile, grant.EnforceFile, filepath.Dir(grant.RevokedFile)} {
		r = append(r, landlock.Rule{Path: p, Access: landlock.Read})
	}
	return r
}

// ping asks the agent on socket for its home, the update and installer check an agent answers before the panel loses its caps
func ping(socket string) int {
	c, err := net.DialTimeout("unix", socket, 10*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fs-agent:", err)
		return 1
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	uc := c.(*net.UnixConn)
	if err := fsagent.WriteFrame(uc, fsagent.Request{Op: "ping"}); err != nil {
		fmt.Fprintln(os.Stderr, "fs-agent:", err)
		return 1
	}
	var resp fsagent.Response
	if _, err := fsagent.ReadFrame(uc, &resp); err != nil || resp.Errno != 0 {
		fmt.Fprintln(os.Stderr, "fs-agent: no answer", err, resp.Msg)
		return 1
	}
	fmt.Println(resp.Str)
	return 0
}
