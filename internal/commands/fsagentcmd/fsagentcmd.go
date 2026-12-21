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
	"fmt"
	"log"
	"os"
	"regexp"
	"time"

	"opencli/internal/cli"
	"opencli/internal/fsagent"
)

func init() {
	cli.Register(&cli.Command{
		Name:   "fs-agent",
		Desc:   "File agent of one account for the OpenPanel container, started by openpanel-fsagent@<username>.socket",
		Usage:  "opencli fs-agent <username>",
		Hidden: true,
		Run:    run,
	})
}

var userRE = regexp.MustCompile(`^[a-z0-9_][a-z0-9_.-]{0,63}$`)

func run(args []string) int {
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
