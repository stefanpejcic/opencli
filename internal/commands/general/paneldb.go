// ##############################################################################
// Script Name: internal/commands/general/paneldb.go
// Description: Give the OpenPanel container its own login to the panel database, without password hashes and 2FA keys.
// Usage: opencli db-panel-user [--off]
// Author: Stefan Pejcic
// Created: 22.12.2026
// Last Modified: 22.12.2026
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

package general

import (
	"fmt"

	"opencli/internal/cli"
	"opencli/internal/paneldb"
)

func init() {
	cli.Register(&cli.Command{
		Name:   "db-panel-user",
		Desc:   "Give the OpenPanel container its own login to the panel database, without password hashes and 2FA keys.",
		Usage:  "opencli db-panel-user [--off]",
		Hidden: true,
		Run: func(args []string) int {
			var changed bool
			var err error
			switch {
			case len(args) == 0:
				changed, err = paneldb.Ensure(false)
			case len(args) == 1 && args[0] == "--off":
				changed, err = paneldb.Off()
			default:
				fmt.Println("Usage: opencli db-panel-user [--off]")
				return 1
			}
			if err != nil {
				fmt.Println("[✘] " + err.Error())
				return 1
			}
			// updates look for "changed", OpenPanel reads the file when it starts
			if changed {
				fmt.Println("changed")
			} else {
				fmt.Println("present")
			}
			return 0
		},
	})
}
