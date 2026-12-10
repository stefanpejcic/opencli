// ##############################################################################
// Script Name: internal/commands/email/smtpblock.go
// Description: Block websites from sending mail straight to other mail servers on port 25 (CSF SMTP_BLOCK).
// Usage: opencli email-smtp-block [status|on|off|allow <user>|remove <user>] [--json]
// Author: Archil Gogia
// Created: 30.11.2026
// Last Modified: 30.11.2026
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

package email

import (
	"encoding/json"
	"fmt"
	"os/user"
	"regexp"
	"strings"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "email-smtp-block",
		Desc:  "Block websites from sending mail straight to other mail servers on port 25",
		Usage: "opencli email-smtp-block [status|on|off|allow <user>|remove <user>] [--json]",
		Run:   smtpBlock,
	})
}

// users' containers go out through a pasta process owned by the account, so CSF's owner match catches them while the rootful mailserver keeps delivering
var smtpBlockCSF = "/etc/csf/csf.conf"

// only port 25: SMTP plugins that log in to Gmail, SendGrid and others use 465 or 587
const smtpBlockPorts = "25"

var (
	smtpBlockUserRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	smtpBlockKeyRe  = regexp.MustCompile(`^([A-Z0-9_]+)\s*=\s*"(.*)"`)
)

type smtpBlockState struct {
	Enabled     bool     `json:"enabled"`
	Ports       string   `json:"ports"`
	AllowUsers  []string `json:"allow_users"`
	AllowGroups []string `json:"allow_groups"`
}

func smtpBlockUsage() {
	fmt.Println("Usage: opencli email-smtp-block [status|on|off|allow <user>|remove <user>] [--json]")
	fmt.Println("")
	fmt.Println("  status          Show whether the block is on (default)")
	fmt.Println("  on              Block outgoing connections to port 25 for every account")
	fmt.Println("  off             Allow them again")
	fmt.Println("  allow <user>    Let one account connect to port 25 while the block is on")
	fmt.Println("  remove <user>   Take an account off that list")
	fmt.Println("")
	fmt.Println("Websites can still send through the OpenPanel mail server, and on ports 465 and 587.")
	cli.Exit(1)
}

func smtpBlock(args []string) int {
	asJSON := cli.HasFlag(args, "--json")
	var pos []string
	for _, a := range args {
		if !strings.HasPrefix(a, "--") {
			pos = append(pos, a)
		}
	}
	action := "status"
	if len(pos) > 0 {
		action = pos[0]
	}
	if action == "-h" || action == "help" {
		smtpBlockUsage()
	}
	if !conf.Exists(smtpBlockCSF) {
		cli.Errf("Error: CSF is not installed (%s not found).", smtpBlockCSF)
		return 1
	}

	switch action {
	case "status":
		st := smtpBlockRead()
		if asJSON {
			b, _ := json.Marshal(st)
			fmt.Println(string(b))
			return 0
		}
		smtpBlockPrint(st)
		return 0
	case "on":
		before := smtpBlockRead()
		if before.Enabled && before.Ports == smtpBlockPorts {
			fmt.Println("Outgoing port 25 is already blocked.")
			return 0
		}
		smtpBlockSet(map[string]string{"SMTP_BLOCK": "1", "SMTP_PORTS": smtpBlockPorts})
		if !smtpBlockReload() {
			return 1
		}
		fmt.Println("Outgoing port 25 is now blocked for every account. Websites can still send through the OpenPanel mail server, and on ports 465 and 587.")
	case "off":
		if !smtpBlockRead().Enabled {
			fmt.Println("Outgoing port 25 is not blocked.")
			return 0
		}
		smtpBlockSet(map[string]string{"SMTP_BLOCK": "0"})
		if !smtpBlockReload() {
			return 1
		}
		fmt.Println("Outgoing port 25 is no longer blocked.")
	case "allow", "remove":
		if len(pos) < 2 {
			smtpBlockUsage()
		}
		name := pos[1]
		if !smtpBlockUserRe.MatchString(name) {
			cli.Errf("Error: '%s' is not a valid username.", name)
			return 1
		}
		if _, err := user.Lookup(name); err != nil && action == "allow" {
			cli.Errf("Error: user '%s' does not exist.", name)
			return 1
		}
		st := smtpBlockRead()
		list, changed := smtpBlockListEdit(st.AllowUsers, name, action == "allow")
		if !changed {
			if action == "allow" {
				fmt.Printf("'%s' can already connect to port 25.\n", name)
			} else {
				fmt.Printf("'%s' is not on the list.\n", name)
			}
			return 0
		}
		smtpBlockSet(map[string]string{"SMTP_ALLOWUSER": strings.Join(list, ",")})
		if st.Enabled && !smtpBlockReload() {
			return 1
		}
		if action == "allow" {
			fmt.Printf("'%s' can connect to port 25 while the block is on.\n", name)
		} else {
			fmt.Printf("'%s' is blocked like the other accounts again.\n", name)
		}
	default:
		smtpBlockUsage()
	}
	return 0
}

func smtpBlockRead() smtpBlockState {
	vals := smtpBlockValues(conf.Lines(smtpBlockCSF))
	return smtpBlockState{
		Enabled:     vals["SMTP_BLOCK"] == "1",
		Ports:       vals["SMTP_PORTS"],
		AllowUsers:  smtpBlockSplit(vals["SMTP_ALLOWUSER"]),
		AllowGroups: smtpBlockSplit(vals["SMTP_ALLOWGROUP"]),
	}
}

func smtpBlockPrint(st smtpBlockState) {
	state := "off"
	if st.Enabled {
		state = "on"
	}
	fmt.Printf("Outgoing port 25 block: %s\n", state)
	fmt.Printf("Blocked ports:          %s\n", st.Ports)
	fmt.Printf("Allowed accounts:       %s\n", smtpBlockOrNone(st.AllowUsers))
	fmt.Printf("Allowed groups:         %s\n", smtpBlockOrNone(st.AllowGroups))
}

func smtpBlockOrNone(l []string) string {
	if len(l) == 0 {
		return "none"
	}
	return strings.Join(l, ", ")
}

// smtpBlockValues reads KEY = "value" lines, a commented line doesn't count
func smtpBlockValues(lines []string) map[string]string {
	out := map[string]string{}
	for _, l := range lines {
		if m := smtpBlockKeyRe.FindStringSubmatch(strings.TrimSpace(l)); m != nil {
			out[m[1]] = m[2]
		}
	}
	return out
}

// smtpBlockSetLines replaces each key's line in place, or appends it when csf.conf doesn't have it
func smtpBlockSetLines(lines []string, set map[string]string) []string {
	done := map[string]bool{}
	for i, l := range lines {
		if m := smtpBlockKeyRe.FindStringSubmatch(strings.TrimSpace(l)); m != nil {
			if v, ok := set[m[1]]; ok {
				lines[i] = fmt.Sprintf(`%s = "%s"`, m[1], v)
				done[m[1]] = true
			}
		}
	}
	for _, k := range []string{"SMTP_BLOCK", "SMTP_PORTS", "SMTP_ALLOWUSER"} {
		if v, ok := set[k]; ok && !done[k] {
			lines = append(lines, fmt.Sprintf(`%s = "%s"`, k, v))
		}
	}
	return lines
}

func smtpBlockSet(set map[string]string) {
	conf.SedFile(smtpBlockCSF, func(lines []string) []string { return smtpBlockSetLines(lines, set) })
}

func smtpBlockSplit(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// smtpBlockListEdit adds or removes name, the bool says whether the list changed
func smtpBlockListEdit(list []string, name string, add bool) ([]string, bool) {
	var out []string
	found := false
	for _, u := range list {
		if u == name {
			found = true
			if !add {
				continue
			}
		}
		out = append(out, u)
	}
	if add && !found {
		out = append(out, name)
	}
	return out, add != found
}

func smtpBlockReload() bool {
	if !sh.Has("csf") {
		cli.Errf("Error: csf command not found, the change is saved in %s but not applied.", smtpBlockCSF)
		return false
	}
	if out, err := sh.C("csf", "-r").Combined(); err != nil {
		cli.Errf("Error: csf -r failed: %v\n%s", err, out)
		return false
	}
	return true
}
