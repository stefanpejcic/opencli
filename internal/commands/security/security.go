// ##############################################################################
// Script Name: internal/commands/security/security.go
// Description: One status report for every security layer on the server.
// Usage: opencli security status [--json]
// Author: Stefan Pejcic
// Created: 04.12.2026
// Last Modified: 07.12.2026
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

package security

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"opencli/internal/cli"
)

const usageLine = "opencli security status [--json] [--only=<layer,layer>]"

func init() {
	cli.Register(&cli.Command{
		Name:  "security",
		Desc:  "Status of every security layer on the server",
		Usage: usageLine,
		Run:   run,
	})
}

// Layer states, worst first in the text report
const (
	stOn      = "on"      // working as it should
	stPartial = "partial" // on, but not everywhere
	stWarn    = "warn"    // on or available, but set up unsafely
	stOff     = "off"     // installed, switched off
	stMissing = "missing" // not installed
	stUnknown = "unknown" // the tool did not answer in time
)

// Layer is one row of the report; Facts carry the numbers the page builds its text from
type Layer struct {
	ID       string         `json:"id"`
	State    string         `json:"state"`
	MemoryMB int            `json:"memory_mb,omitempty"`
	TookMS   int64          `json:"took_ms"`
	Facts    map[string]any `json:"facts"`
}

type report struct {
	CheckedAt string  `json:"checked_at"`
	TookMS    int64   `json:"took_ms"`
	Layers    []Layer `json:"layers"`
}

type collector struct {
	id  string
	run func() Layer
}

// collectors run in parallel, each one has its own timeouts inside
var collectors = []collector{
	{"firewall", firewall}, {"brute_force", bruteForce}, {"blocklists", blocklists},
	{"waf", waf}, {"waf_rules", wafRules}, {"bot_control", botControl},
	{"realtime_scan", realtimeScan}, {"imunify_scan", imunifyScan}, {"clamav", clamav}, {"auto_repair", autoRepair},
	{"rbl_server", rblServer},
	{"os_updates", osUpdates}, {"os", osLayer}, {"ssh", sshLogin},
	{"admin_access", adminAccess}, {"api_access", apiAccess},
	{"ssl", sslLayer}, {"ssh_sessions", sshSessions},
}

// pick keeps the collectors named in a comma separated list, OpenAdmin asks for the ones a saved setting changed
func pick(all []collector, only string) []collector {
	var out []collector
	for _, c := range all {
		for _, id := range strings.Split(only, ",") {
			if strings.TrimSpace(id) == c.id {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func run(args []string) int {
	if cli.Arg(args, 0) != "status" {
		fmt.Println("Usage: " + usageLine)
		return 1
	}
	run := collectors
	if only, ok := cli.Value(args, "--only="); ok {
		if run = pick(collectors, only); len(run) == 0 {
			var ids []string
			for _, c := range collectors {
				ids = append(ids, c.id)
			}
			fmt.Println("ERROR: no such layer, use one or more of: " + strings.Join(ids, ", "))
			return 1
		}
	}
	r := collect(run)
	if cli.HasFlag(args, "--json") {
		b, _ := json.MarshalIndent(r, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	printText(r)
	return 0
}

func collect(collectors []collector) report {
	start := time.Now()
	out := make([]Layer, len(collectors))
	var wg sync.WaitGroup
	for i, c := range collectors {
		wg.Add(1)
		go func(i int, c collector) {
			defer wg.Done()
			t := time.Now()
			defer func() { out[i].TookMS = time.Since(t).Milliseconds() }()
			defer func() {
				// one broken check must not take the whole report down
				if e := recover(); e != nil {
					out[i] = Layer{ID: c.id, State: stMissing, Facts: map[string]any{"error": fmt.Sprint(e)}}
				}
			}()
			out[i] = c.run()
		}(i, c)
	}
	wg.Wait()
	for i := range out {
		if out[i].Facts == nil {
			out[i].Facts = map[string]any{}
		}
	}
	return report{CheckedAt: time.Now().UTC().Format(time.RFC3339), TookMS: time.Since(start).Milliseconds(), Layers: out}
}

func printText(r report) {
	rank := map[string]int{stWarn: 0, stPartial: 1, stOff: 2, stUnknown: 3, stMissing: 4, stOn: 5}
	ls := append([]Layer(nil), r.Layers...)
	sort.SliceStable(ls, func(i, j int) bool { return rank[ls[i].State] < rank[ls[j].State] })
	on := 0
	for _, l := range ls {
		if l.State == stOn {
			on++
		}
	}
	fmt.Fprintf(os.Stdout, "%d of %d layers on (checked in %dms)\n\n", on, len(ls), r.TookMS)
	for _, l := range ls {
		var keys []string
		for k := range l.Facts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%v", k, l.Facts[k]))
		}
		fmt.Printf("%-8s %-16s %s\n", l.State, l.ID, strings.Join(parts, " "))
	}
}
