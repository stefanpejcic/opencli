// ##############################################################################
// Script Name: internal/commands/waf/waf_patches.go
// Description: Manage CorazaWAF
// Usage: opencli waf <status|enable|disable|domain|user|plugins|ruleset|tags|ids|update|reload|stats|count> [options]
// Author: Stefan Pejcic
// Created: 16.12.2026
// Last Modified: 16.12.2026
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

package waf

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"opencli/internal/conf"
	"opencli/internal/podman"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

// the OpenPanel Rule Set: rules for single WordPress CVEs, built and tested by github.com/stefanpejcic/virtual-patching
const patchesURL = "https://virtual-patching.openpanel.com"

// the glob matches nothing while patches are off or not downloaded, a plain path would stop caddy from loading any domain
const patchesInclude = "Include /etc/openpanel/caddy/virtual-patching/wordpress/*.conf"

// swapped in tests
var (
	patchesDir     = "/etc/openpanel/caddy/virtual-patching"
	patchConfDirs  = []string{domainsDir, suspendedDir}
	patchDownload  = download
	patchesChecked = func() error {
		if !podman.IsRunning("caddy") {
			return nil
		}
		if out, err := sh.C("podman", "exec", "caddy", "caddy", "validate", "--config", caddyfile).Combined(); err != nil {
			return errors.New(caddyError(out))
		}
		return nil
	}
	patchesReload = func() { sh.Opencli("waf", "reload").Quiet().Background() }
)

func patchesFile() string     { return patchesDir + "/wordpress/wordpress.conf" }
func patchesManifest() string { return patchesDir + "/manifest.json" }

// on, off (turned off by the admin) or missing (never downloaded)
func patchesState() string {
	switch {
	case conf.IsFile(patchesFile()):
		return "on"
	case conf.IsFile(patchesFile() + ".disabled"):
		return "off"
	}
	return "missing"
}

var (
	patchContinued = rx.New(`\\\r?\n[ \t]*`)
	patchID        = rx.New(`\bid:(\d+)`)
	patchCVE       = rx.New(`tag:'(CVE-\d{4}-\d+)'`)
)

// the file goes into every WordPress domain, so anything but SecRule lines with ids from our range is refused
func checkPatches(content string) error {
	ids := 0
	for _, l := range strings.Split(patchContinued.ReplaceAllString(content, ""), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if !strings.HasPrefix(l, "SecRule ") {
			return errors.New("unexpected directive: " + strings.Fields(l)[0])
		}
		if m := patchID.FindStringSubmatch(l); m != nil {
			if n, _ := strconv.Atoi(m[1]); n < 41000000 || n > 41099999 {
				return errors.New("rule ID outside of the OpenPanel range: " + m[1])
			}
			ids++
		}
	}
	if ids == 0 {
		return errors.New("no rules in the file")
	}
	return nil
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// fetchPatches returns the newest rules and manifest, rules are empty when current already has them
func fetchPatches(current string) (rules, manifest string, err error) {
	tmp, err := os.MkdirTemp("", "virtual-patching-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(tmp)
	if !patchDownload(patchesURL+"/manifest.json", tmp+"/manifest.json") {
		return "", "", errors.New("could not download " + patchesURL + "/manifest.json")
	}
	manifest = conf.Read(tmp + "/manifest.json")
	var m struct {
		SHA256 string `json:"sha256"`
	}
	if json.Unmarshal([]byte(manifest), &m) != nil || len(m.SHA256) != 64 {
		return "", "", errors.New("the manifest is not valid")
	}
	if current != "" && sha(current) == m.SHA256 {
		return "", manifest, nil
	}
	if !patchDownload(patchesURL+"/wordpress.conf", tmp+"/wordpress.conf") {
		return "", "", errors.New("could not download " + patchesURL + "/wordpress.conf")
	}
	rules = conf.Read(tmp + "/wordpress.conf")
	if sha(rules) != m.SHA256 {
		return "", "", errors.New("the downloaded rules don't match their checksum")
	}
	return rules, manifest, checkPatches(rules)
}

// withPatches puts the include right above the CRS rules in every block that has the WordPress profile, same place as the panel
func withPatches(content string) string {
	var out []string
	wordpress := false
	for _, l := range strings.SplitAfter(content, "\n") {
		s := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(s, "directives `"):
			wordpress = false
		case s == patchesInclude:
			continue
		case strings.HasPrefix(s, "Include") && strings.Contains(s, "/wordpress-rule-exclusions-plugin/plugins/"):
			wordpress = true
		case wordpress && strings.HasPrefix(s, "Include") && strings.Contains(s, "/coreruleset/rules/"):
			out = append(out, l[:len(l)-len(strings.TrimLeft(l, " \t"))]+patchesInclude+"\n")
		}
		out = append(out, l)
	}
	return strings.Join(out, "")
}

// includePatches updates the domain confs, returns the old content of the changed ones and how many domains use the patches
func includePatches() (changed map[string]string, used int) {
	changed = map[string]string{}
	for _, dir := range patchConfDirs {
		files, _ := filepath.Glob(dir + "/*.conf")
		for _, f := range files {
			old := conf.Read(f)
			s := withPatches(old)
			if s != old && conf.WriteFileKeep(f, s, true) == nil {
				changed[f] = old
			}
			if strings.Contains(s, patchesInclude) {
				used++
			}
		}
	}
	return changed, used
}

func writePatches(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// not .conf until it's complete, caddy can reload at any moment
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// wordpressUsed is true when a domain has the WordPress profile, the only ones that load these rules
func wordpressUsed() bool {
	for _, dir := range patchConfDirs {
		files, _ := filepath.Glob(dir + "/*.conf")
		for _, f := range files {
			if strings.Contains(conf.Read(f), "/wordpress-rule-exclusions-plugin/plugins/") {
				return true
			}
		}
	}
	return false
}

// updatePatches downloads newer rules and loads them, caddy refusing them puts everything back
func updatePatches() error {
	if patchesState() == "off" {
		fmt.Println("OpenPanel Rule Set is turned off, nothing to update.")
		return nil
	}
	if !wordpressUsed() {
		fmt.Println("No domain uses the WordPress profile, the OpenPanel Rule Set isn't downloaded.")
		return nil
	}
	old := conf.Read(patchesFile())
	rules, manifest, err := fetchPatches(old)
	if err != nil {
		return err
	}
	if rules != "" {
		if err := writePatches(patchesFile(), rules); err != nil {
			return err
		}
	}
	changed, used := includePatches()
	if used > 0 && (rules != "" || len(changed) > 0) {
		if err := patchesChecked(); err != nil {
			for f, s := range changed {
				conf.WriteFileKeep(f, s, true)
			}
			if rules != "" && old == "" {
				os.Remove(patchesFile())
			} else if rules != "" {
				writePatches(patchesFile(), old)
			}
			return fmt.Errorf("Caddy did not accept the new rules, kept the previous ones: %w", err)
		}
		patchesReload()
		fmt.Println("Caddy is loading the new rules in the background.")
	}
	writePatches(patchesManifest(), manifest)
	if rules == "" {
		fmt.Println("OpenPanel Rule Set is up to date.")
	} else {
		fmt.Println("OpenPanel Rule Set updated.")
	}
	return nil
}

func enablePatches() error {
	off := patchesFile() + ".disabled"
	if patchesState() == "off" {
		// an empty file only remembers the choice, there are no rules in it
		if conf.Read(off) == "" {
			os.Remove(off)
		} else if err := os.Rename(off, patchesFile()); err != nil {
			return err
		} else if _, used := includePatches(); used > 0 {
			if err := patchesChecked(); err != nil {
				os.Rename(patchesFile(), off)
				return fmt.Errorf("Caddy did not accept the rules, the rule set stays off: %w", err)
			}
			patchesReload()
		}
	}
	err := updatePatches()
	if err != nil && patchesState() == "on" {
		// the rules from before are back on, only the update didn't work
		fmt.Fprintln(os.Stderr, "Update failed, using the rules already on the server:", err)
		err = nil
	}
	if err == nil {
		fmt.Println("OpenPanel Rule Set is on for domains with the WordPress profile.")
	}
	return err
}

func disablePatches() error {
	off := patchesFile() + ".disabled"
	switch patchesState() {
	case "on":
		if err := os.Rename(patchesFile(), off); err != nil {
			return err
		}
		if _, used := includePatches(); used > 0 {
			patchesReload()
		}
	case "missing":
		if err := writePatches(off, ""); err != nil {
			return err
		}
	}
	fmt.Println("OpenPanel Rule Set is off.")
	return nil
}

func showPatches() {
	switch patchesState() {
	case "off":
		fmt.Println("OpenPanel Rule Set is off.")
		return
	case "missing":
		fmt.Println("OpenPanel Rule Set is not downloaded, that happens when a domain gets the WordPress profile.")
		return
	}
	text := conf.Read(patchesFile())
	cves := map[string]bool{}
	for _, m := range patchCVE.FindAllStringSubmatch(text, -1) {
		cves[m[1]] = true
	}
	var m struct {
		Version string `json:"version"`
	}
	json.Unmarshal([]byte(conf.Read(patchesManifest())), &m)
	used := 0
	files, _ := filepath.Glob(patchConfDirs[0] + "/*.conf")
	for _, f := range files {
		if strings.Contains(conf.Read(f), patchesInclude) {
			used++
		}
	}
	fmt.Println("OpenPanel Rule Set is on.")
	fmt.Println("Version: " + m.Version)
	fmt.Printf("Rules:   %d for %d CVEs\n", len(patchID.FindAllString(text, -1)), len(cves))
	fmt.Printf("Domains: %d with the WordPress profile\n", used)
}

func patchesCmd(action string) int {
	var err error
	switch action {
	case "", "status":
		showPatches()
	case "enable":
		if !wafModule() {
			fmt.Fprintln(os.Stderr, "Error: CorazaWAF is not enabled, enable it first with: opencli waf enable")
			return 1
		}
		err = enablePatches()
	case "disable":
		err = disablePatches()
	case "update":
		if !conf.ModuleEnabled("waf") {
			fmt.Println("CorazaWAF is not enabled, nothing to update.")
			return 0
		}
		err = updatePatches()
	default:
		fmt.Println("Invalid action, available: opencli waf ruleset <status|enable|disable|update>")
		return 1
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		return 1
	}
	return 0
}
