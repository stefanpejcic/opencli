// ##############################################################################
// Script Name: cmd/opencli-fsagent/main.go
// Description: Small binary with only the file agent of one account, openpanel-fsagent@<username>.service runs it.
// Usage: opencli-fsagent start <username>
// Author: Stefan Pejcic
// Created: 31.12.2026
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

package main

import (
	"fmt"
	"os"

	"opencli/internal/fsagent"
)

var version = "dev"

func main() {
	args := os.Args[1:]
	switch {
	case len(args) == 1 && args[0] == "--version":
		fmt.Println(version)
	case len(args) == 2 && args[0] == "start" && fsagent.ValidUser(args[1]):
		os.Exit(fsagent.Start(args[1]))
	case len(args) == 2 && args[0] == "run" && fsagent.ValidUser(args[1]):
		os.Exit(fsagent.RunAccount(args[1]))
	default:
		fmt.Fprintln(os.Stderr, "Usage: opencli-fsagent start <username>")
		os.Exit(1)
	}
}
