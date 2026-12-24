// ##############################################################################
// Script Name: internal/commands/general/lookup.go
// Description: Fetch public data through the master of a cluster, for the panel on a slave.
// Usage: opencli cluster-lookup <url>
// Author: Stefan Pejcic
// Created: 24.12.2026
// Last Modified: 24.12.2026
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
	"os"
	"time"

	"opencli/internal/cli"
	"opencli/internal/cluster"
)

func init() {
	cli.Register(&cli.Command{
		Name:   "cluster-lookup",
		Desc:   "Fetch public data through the master of a cluster",
		Usage:  "opencli cluster-lookup <url>",
		Run:    clusterLookup,
		Hidden: true,
	})
}

// clusterLookup prints the master's copy: 3 means this isn't a slave, 4 that the file doesn't exist, 1 that the master couldn't help
func clusterLookup(args []string) int {
	if len(args) != 1 {
		return 1
	}
	if cluster.SlaveBin() == "" {
		return 3
	}
	body, found, ok := cluster.MasterFetch(args[0], 12*time.Second)
	switch {
	case !ok:
		return 1
	case !found:
		return 4
	}
	os.Stdout.Write(body)
	return 0
}
