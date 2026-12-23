// ##############################################################################
// Script Name: internal/commands/brokercmd/brokercmd.go
// Description: Runs the broker the OpenPanel container uses instead of the root podman socket.
// Usage: opencli broker [--check <command> [args]] | opencli broker --exec <command> [args]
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

package brokercmd

import (
	"fmt"
	"log"
	"os"
	"syscall"

	"opencli/internal/broker"
	"opencli/internal/cli"
	"opencli/internal/mail"
)

func init() {
	cli.Register(&cli.Command{
		Name:   "broker",
		Desc:   "Run the broker that lets the OpenPanel container use opencli without root podman.",
		Usage:  "opencli broker [--check <command> [args]] | opencli broker --exec <command> [args]",
		Hidden: true,
		Run:    run,
	})
}

func run(args []string) int {
	// --exec is what the broker runs for each request: the allowlist check, then the command itself in place of this process
	if len(args) > 0 && args[0] == "--exec" {
		if err := broker.Check(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "opencli broker refused this command: "+err.Error())
			return broker.RefusedCode
		}
		self, err := os.Executable()
		if err != nil {
			self = broker.Binary
		}
		err = syscall.Exec(self, append([]string{self}, args[1:]...), os.Environ())
		fmt.Fprintln(os.Stderr, "opencli broker: exec:", err)
		return 1
	}
	// --check shows whether the panel may run a command, for debugging a refused one
	if len(args) > 0 && args[0] == "--check" {
		if err := broker.Check(args[1:]); err != nil {
			fmt.Println("refused:", err)
			return 1
		}
		fmt.Println("allowed")
		return 0
	}
	l := log.New(os.Stderr, "", 0)
	// the panel sends its emails with the token in openpanel.config and can only read that file
	mail.EnsureToken()
	if err := broker.Serve(broker.Socket, l.Printf); err != nil {
		l.Printf("broker stopped: %v", err)
		return 1
	}
	return 0
}
