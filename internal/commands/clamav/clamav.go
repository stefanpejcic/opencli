// ##############################################################################
// Script Name: internal/commands/clamav/clamav.go
// Description: Shows the state of the ClamAV malware scanner and starts it, it stops by itself when nothing is scanned
// Usage: opencli clamav <status [--json]|start|idle-stop>
// Author: Stefan Pejcic
// Created: 31.12.2026
// Last Modified: 31.12.2026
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

package clamav

import (
	"encoding/json"
	"fmt"

	"opencli/internal/clamav"
	"opencli/internal/cli"
)

const usage = "opencli clamav <status [--json]|start|idle-stop>"

func init() {
	cli.Register(&cli.Command{
		Name:  "clamav",
		Desc:  "Shows the state of the ClamAV malware scanner and starts it, it stops by itself when nothing is scanned.",
		Usage: usage,
		Docs:  "https://openpanel.com/docs/opencli/clamav/",
		Run:   run,
	})
}

func run(args []string) int {
	switch cli.Arg(args, 0) {
	case "status":
		status(cli.HasFlag(args, "--json"))
		return 0
	case "start":
		release, err := clamav.Acquire(func(s string) { fmt.Println(clamav.StepText[s]) })
		if err != nil {
			fmt.Println("ERROR: " + err.Error() + ".")
			return 1
		}
		release()
		if m := clamav.IdleMinutes(); m > 0 {
			fmt.Printf("ClamAV is running, it stops %d minutes after the last scan.\n", m)
		} else {
			fmt.Println("ClamAV is running.")
		}
		return 0
	case "idle-stop":
		if clamav.StopIdle() {
			fmt.Println("ClamAV stopped, nothing is being scanned. The next scan starts it again.")
		}
		return 0
	}
	fmt.Println("Usage: " + usage)
	return 1
}

func status(asJSON bool) {
	s := clamav.Current()
	if asJSON {
		b, _ := json.MarshalIndent(s, "", "  ")
		fmt.Println(string(b))
		return
	}
	switch s.State {
	case "running":
		fmt.Println("ClamAV: running")
	case "starting":
		fmt.Println("ClamAV: starting, clamd doesn't answer yet")
	case "stopped":
		fmt.Println("ClamAV: stopped, starts when a scan needs it")
	case "down":
		fmt.Println("ClamAV: not running, the next scan starts it")
	default:
		fmt.Println("ClamAV: off (" + s.Reason + ")")
	}
	if s.OnDemand {
		fmt.Printf("Stops: %d minutes after the last scan\n", s.IdleMinutes)
	} else {
		fmt.Println("Stops: never (CLAMAV_IDLE_STOP=0)")
	}
	if s.InUse {
		fmt.Println("In use: yes, by a scan or real-time scanning")
	} else {
		fmt.Println("In use: no")
	}
	if s.Signatures != "" {
		fmt.Println("Signatures from: " + s.Signatures)
	}
}
