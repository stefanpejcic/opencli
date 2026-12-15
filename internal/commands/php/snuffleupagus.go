// ##############################################################################
// Script Name: internal/commands/php/snuffleupagus.go
// Description: View or change Snuffleupagus (off, log only or block) for a user's php-fpm versions.
// Usage: opencli php-snuffleupagus <USERNAME> [<PHP_VERSION> off|log|block] | --check [FILE] | --reload
// Author: Stefan Pejcic
// Created: 15.12.2026
// Last Modified: 15.12.2026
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

package php

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/phplisten"
	"opencli/internal/podman"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "php-snuffleupagus",
		Desc:  "View or change Snuffleupagus (off, log only or block) for a user's php-fpm versions.",
		Usage: "opencli php-snuffleupagus <USERNAME> [<PHP_VERSION> off|log|block] | --check [FILE] | --reload",
		Run:   snuffleupagus,
	})
}

// same layout the panel's php_snuffleupagus module writes, see openpanel-configuration php/snuffleupagus/README.md
const (
	spShared   = "/etc/openpanel/php/snuffleupagus"
	spIniInCtr = "/usr/local/etc/php/conf.d/zz-snuffleupagus.ini"
	spHeader   = `# Your own Snuffleupagus rules for PHP %s, loaded before the OpenPanel rules.
# The first rule that matches a call wins, so an .allow() here beats an OpenPanel .drop().
# Use .function("name"), not .function_r(): a regex on the name checks every PHP call and slows your sites down.
# Syntax: https://snuffleupagus.readthedocs.io/config.html
`
)

var (
	spVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
	spServiceRe = regexp.MustCompile(`^(\s+)(php-fpm-([0-9]+\.[0-9]+)):\s*$`)
)

func snuffleupagusUsage() int {
	fmt.Print(`Usage: opencli php-snuffleupagus <USERNAME> [<PHP_VERSION> off|log|block]
       opencli php-snuffleupagus --check [FILE] | --reload

  without a version it lists every php-fpm version of the user
  off       Snuffleupagus is not loaded
  log       dangerous calls are only written to the PHP log
  block     dangerous calls are stopped
  --check   check the server-wide rules in ` + spShared + `/rules.d/ together with OpenPanel's, or only FILE
  --reload  check them, then reload every php-fpm that runs Snuffleupagus in block mode so they apply

The user's own rules are in /home/<context>/snuffleupagus/<PHP_VERSION>/user.rules
`)
	return 1
}

func spMounts(version, mode string) []string {
	return []string{
		spShared + "/snuffleupagus_lin_" + version + ".so:/usr/local/lib/php/extensions/snuffleupagus.so:ro",
		spShared + ":" + spShared + ":ro",
		spShared + "/" + mode + ".ini:" + spIniInCtr + ":ro",
		"./snuffleupagus/" + version + ":/etc/snuffleupagus:ro",
	}
}

func spOurs(item string) bool {
	item = strings.Trim(item, `"'`)
	return strings.Contains(item, spShared) || strings.HasPrefix(item, "./snuffleupagus/")
}

func spIndent(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

// spBlock is the line range of a php-fpm service, end is exclusive
func spBlock(lines []string, version string) (start, end, indent int, ok bool) {
	inServices := false
	for i, l := range lines {
		if strings.TrimRight(l, " ") == "services:" {
			inServices = true
			continue
		}
		if !inServices {
			continue
		}
		if l != "" && spIndent(l) == 0 && !strings.HasPrefix(l, "#") {
			inServices = false
			continue
		}
		m := spServiceRe.FindStringSubmatch(l)
		if m == nil || m[3] != version {
			continue
		}
		indent = len(m[1])
		end = len(lines)
		for j := i + 1; j < len(lines); j++ {
			t := strings.TrimSpace(lines[j])
			if t != "" && !strings.HasPrefix(t, "#") && spIndent(lines[j]) <= indent {
				end = j
				break
			}
		}
		return i, end, indent, true
	}
	return 0, 0, 0, false
}

// spVolumes is the list items under the service's volumes key, from is the volumes: line, -1 when there isn't one
func spVolumes(lines []string, start, end, indent int) (from int, items []int) {
	from = -1
	for i := start + 1; i < end; i++ {
		if strings.TrimSpace(lines[i]) == "volumes:" && spIndent(lines[i]) > indent {
			from = i
			key := spIndent(lines[i])
			for j := i + 1; j < end; j++ {
				t := strings.TrimSpace(lines[j])
				if t == "" || strings.HasPrefix(t, "#") {
					continue
				}
				if spIndent(lines[j]) <= key && !strings.HasPrefix(t, "- ") {
					break
				}
				if strings.HasPrefix(t, "- ") {
					items = append(items, j)
				}
			}
			return
		}
	}
	return
}

// spModeOf reads off, log or block from the ini mounted into conf.d
func spModeOf(lines []string, version string) (mode string, found bool) {
	start, end, indent, ok := spBlock(lines, version)
	if !ok {
		return "", false
	}
	_, items := spVolumes(lines, start, end, indent)
	for _, i := range items {
		l := lines[i]
		if !strings.Contains(l, ":"+spIniInCtr) {
			continue
		}
		switch {
		case strings.Contains(l, "/enforce.ini:"):
			return "block", true
		case strings.Contains(l, "/simulation.ini:"):
			return "log", true
		}
	}
	return "off", true
}

// spSetMode drops our mounts from the service and adds them back for mode, iniMode is enforce, simulation or "" for off
func spSetMode(lines []string, version, iniMode string) ([]string, error) {
	start, end, indent, ok := spBlock(lines, version)
	if !ok {
		return nil, errors.New("php-fpm-" + version + " is not in docker-compose.yml")
	}
	from, items := spVolumes(lines, start, end, indent)
	drop := map[int]bool{}
	itemPrefix := strings.Repeat(" ", indent+4) + "- "
	if len(items) > 0 {
		l := lines[items[0]]
		itemPrefix = l[:spIndent(l)] + "- "
	}
	for _, i := range items {
		if spOurs(strings.TrimPrefix(strings.TrimSpace(lines[i]), "- ")) {
			drop[i] = true
		}
	}
	var add []string
	if iniMode != "" {
		for _, m := range spMounts(version, iniMode) {
			add = append(add, itemPrefix+m)
		}
	}
	out := make([]string, 0, len(lines)+len(add)+1)
	switch {
	case from >= 0:
		// new items go after the last remaining one
		last := from
		for _, i := range items {
			if !drop[i] {
				last = i
			}
		}
		for i := range lines {
			if drop[i] {
				continue
			}
			out = append(out, lines[i])
			if i == last {
				out = append(out, add...)
			}
		}
	case len(add) > 0:
		out = append(out, lines[:start+1]...)
		out = append(out, strings.Repeat(" ", indent+4)+"volumes:")
		out = append(out, add...)
		out = append(out, lines[start+1:]...)
	default:
		out = append(out, lines...)
	}
	return out, nil
}

func snuffleupagus(args []string) int {
	if len(args) < 1 || args[0] == "-h" || args[0] == "--help" {
		return snuffleupagusUsage()
	}
	switch args[0] {
	case "--check":
		if !spCheck(cli.Arg(args, 1)) {
			return 1
		}
		return 0
	case "--reload":
		if !spCheck("") {
			fmt.Println("Nothing reloaded, fix the rules first.")
			return 1
		}
		spReloadAll()
		return 0
	}
	username, version, action := args[0], cli.Arg(args, 1), cli.Arg(args, 2)
	if version != "" && (action == "" || !spVersionRe.MatchString(version)) {
		return snuffleupagusUsage()
	}
	iniMode := ""
	switch action {
	case "", "off":
	case "log":
		iniMode = "simulation"
	case "block":
		iniMode = "enforce"
	default:
		return snuffleupagusUsage()
	}

	db.Require()
	info := strings.TrimSpace(db.Plain("SELECT id, server FROM users WHERE username = '"+db.Escape(username)+"'", "-D", db.Database, "-sN").NoErr().Str())
	fields := strings.Fields(info)
	if len(fields) == 0 {
		fmt.Printf("ERROR: user %s does not exist.\n", username)
		return 1
	}
	context := username
	if len(fields) > 1 && fields[1] != "default" && fields[1] != "NULL" {
		context = fields[1]
	}
	composeFile := "/home/" + context + "/docker-compose.yml"
	if !conf.IsFile(composeFile) {
		fmt.Printf("ERROR: %s is missing.\n", composeFile)
		return 1
	}
	lines := conf.Lines(composeFile)

	if version == "" {
		var versions []string
		for _, l := range lines {
			if m := spServiceRe.FindStringSubmatch(l); m != nil {
				versions = append(versions, m[3])
			}
		}
		sort.Slice(versions, func(i, j int) bool { return spLess(versions[j], versions[i]) })
		running := podman.Ctx(context, "ps", "--format", "{{.Names}}").NoErr().Str()
		fmt.Printf("%-8s %-10s %-8s %s\n", "PHP", "MODE", "RUNNING", "")
		for _, v := range versions {
			mode, _ := spModeOf(lines, v)
			note := ""
			if !conf.IsFile(spShared + "/snuffleupagus_lin_" + v + ".so") {
				mode, note = "-", "no Snuffleupagus build for this version"
			}
			fmt.Printf("%-8s %-10s %-8s %s\n", v, mode, yesNo(containsLine(running, "php-fpm-"+v)), note)
		}
		return 0
	}

	if strings.Contains(strings.ToLower(phplisten.EnvValue(context, "WEB_SERVER")), "litespeed") {
		fmt.Println("ERROR: Snuffleupagus is not supported on LiteSpeed or OpenLiteSpeed.")
		return 1
	}
	if iniMode != "" && !conf.IsFile(spShared+"/snuffleupagus_lin_"+version+".so") {
		fmt.Printf("ERROR: there is no Snuffleupagus build for PHP %s, run 'opencli update --force' to fetch the latest files.\n", version)
		return 1
	}
	current, found := spModeOf(lines, version)
	if !found {
		fmt.Printf("ERROR: php-fpm-%s is not in %s.\n", version, composeFile)
		return 1
	}
	if current == action {
		fmt.Printf("Snuffleupagus for PHP %s of user '%s' is already: %s\n", version, username, action)
		return 0
	}

	if iniMode != "" {
		if err := spUserRules(context, version); err != nil {
			fmt.Printf("ERROR: could not create the rules folder: %v\n", err)
			return 1
		}
	}
	next, err := spSetMode(lines, version, iniMode)
	if err != nil {
		fmt.Println("ERROR: " + err.Error())
		return 1
	}
	if err := conf.WriteInPlaceOwned(composeFile, strings.Join(next, "\n")+"\n"); err != nil {
		fmt.Printf("ERROR: could not write %s: %v\n", composeFile, err)
		return 1
	}
	fmt.Printf("Snuffleupagus for PHP %s of user '%s' set to: %s\n", version, username, action)

	// a stopped service picks the mounts up on its next start
	svc := "php-fpm-" + version
	if !podman.CtxIsRunning(context, svc) {
		fmt.Printf("%s is not running, the change applies when it starts.\n", svc)
		return 0
	}
	out, err := podman.ComposeCtx(context, "up", "-d", "--no-deps", "--force-recreate", svc).Dir("/home/" + context).Combined()
	if err != nil {
		fmt.Printf("ERROR: recreating %s failed: %s\n", svc, strings.TrimSpace(out))
		return 1
	}
	fmt.Printf("%s recreated.\n", svc)
	return 0
}

// spUserRules makes ~/snuffleupagus/X.Y/user.rules owned by the user, an existing file is kept
func spUserRules(context, version string) error {
	home := "/home/" + context
	dir := home + "/snuffleupagus/" + version
	if err := tenantfs.Mkdir(home, dir); err != nil {
		return err
	}
	if _, err := tenantfs.Read(home, dir+"/user.rules"); err != nil {
		if err := tenantfs.Write(home, dir+"/user.rules", 0o644, []byte(fmt.Sprintf(spHeader, version))); err != nil {
			return err
		}
	}
	uid, err := podman.UID(context)
	if err != nil {
		return err
	}
	owner := strconv.Itoa(uid) + ":" + strconv.Itoa(uid)
	return tenantfs.ChownR(home, home+"/snuffleupagus", owner)
}

// spCheck loads rules.d and enforce.rules the way enforce.ini does, in a throwaway php-fpm container, without allow_broken so a mistake is printed; file checks a draft on its own
func spCheck(file string) bool {
	rules := spShared + "/rules.d/*.rules," + spShared + "/enforce.rules"
	mounts := []string{"-v", spShared + ":" + spShared + ":ro"}
	if file != "" {
		if !conf.IsFile(file) {
			fmt.Println("ERROR: " + file + " does not exist.")
			return false
		}
		mounts = append(mounts, "-v", file+":/tmp/draft.rules:ro")
		rules = "/tmp/draft.rules"
	}
	var versions []string
	sos, _ := filepath.Glob(spShared + "/snuffleupagus_lin_*.so")
	for _, l := range sos {
		if v := strings.TrimSuffix(strings.TrimPrefix(l, spShared+"/snuffleupagus_lin_"), ".so"); spVersionRe.MatchString(v) {
			versions = append(versions, v)
		}
	}
	if len(versions) == 0 {
		fmt.Println("ERROR: no Snuffleupagus builds in " + spShared + ", run 'opencli update --force'.")
		return false
	}
	sort.Slice(versions, func(i, j int) bool { return spLess(versions[j], versions[i]) })
	v := versions[0]
	args := append([]string{"run", "--rm", "--network", "none"}, mounts...)
	args = append(args,
		"-v", spShared+"/snuffleupagus_lin_"+v+".so:/usr/local/lib/php/extensions/snuffleupagus.so:ro",
		"docker.io/openpanel/php-fpm:"+v, "php", "-n",
		"-d", "extension=/usr/local/lib/php/extensions/snuffleupagus.so",
		"-d", "sp.configuration_file="+rules,
		"-r", `echo "RULES_OK";`)
	out, _ := sh.C("podman", args...).Combined()
	if strings.Contains(out, "RULES_OK") && !strings.Contains(out, "[snuffleupagus]") {
		fmt.Printf("Rules are valid (checked with PHP %s).\n", v)
		return true
	}
	fmt.Println("ERROR: the rules have a mistake, Snuffleupagus would turn itself off for every user in block mode:")
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(l, "[snuffleupagus]") || strings.Contains(l, "Error") {
			fmt.Println("  " + strings.ReplaceAll(strings.TrimSpace(l), "/tmp/draft.rules", file))
		}
	}
	return false
}

// spReloadAll sends USR2 to every running php-fpm in block mode, the rules folder is mounted so a reload is enough
func spReloadAll() {
	db.Require()
	rows := db.Plain("SELECT username, server FROM users", "-D", db.Database, "-sN").NoErr().Str()
	reloaded := 0
	for _, row := range strings.Split(rows, "\n") {
		f := strings.Fields(row)
		if len(f) == 0 {
			continue
		}
		context := f[0]
		if len(f) > 1 && f[1] != "default" && f[1] != "NULL" {
			context = f[1]
		}
		lines := conf.Lines("/home/" + context + "/docker-compose.yml")
		for _, l := range lines {
			m := spServiceRe.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			if mode, _ := spModeOf(lines, m[3]); mode != "block" || !podman.CtxIsRunning(context, m[2]) {
				continue
			}
			if podman.Ctx(context, "exec", m[2], "kill", "-USR2", "1").NoErr().OK() {
				reloaded++
				fmt.Printf("- %s %s reloaded\n", context, m[2])
			} else {
				fmt.Printf("- %s %s: reload failed\n", context, m[2])
			}
		}
	}
	fmt.Printf("Reloaded %d php-fpm services.\n", reloaded)
}

func spLess(a, b string) bool {
	am, an, _ := strings.Cut(a, ".")
	bm, bn, _ := strings.Cut(b, ".")
	x, _ := strconv.Atoi(am)
	y, _ := strconv.Atoi(bm)
	if x != y {
		return x < y
	}
	x, _ = strconv.Atoi(an)
	y, _ = strconv.Atoi(bn)
	return x < y
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
