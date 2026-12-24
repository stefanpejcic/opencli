// ##############################################################################
// Script Name: internal/commands/waf/waf_patches_test.go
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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const patchRule = "# CVE-2026-1 - x\nSecRule ARGS:action \"@streq x\" \\\n    \"id:41000000,phase:2,deny,status:403,log,\\\nmsg:'x',tag:'CVE-2026-1'\"\n"

const wpVhost = "a.example.com {\n    coraza_waf {\n        directives `\n" +
	"            Include /etc/openpanel/caddy/coreruleset/crs-setup.conf.example\n" +
	"            Include /etc/openpanel/caddy/coreruleset-plugins/wordpress-rule-exclusions-plugin/plugins/wordpress-rule-exclusions-before.conf\n" +
	"            Include /etc/openpanel/caddy/coreruleset/rules/*.conf\n" +
	"            SecRuleEngine On\n        `\n    }\n}\n"

// temp dirs with one WordPress and one plain domain, a fake download site and no caddy
func patchScratch(t *testing.T, rules string) (wp, plain string, reloads *int) {
	t.Helper()
	dir := t.TempDir()
	domains := filepath.Join(dir, "domains")
	os.MkdirAll(domains, 0o755)
	wp, plain = filepath.Join(domains, "wp.conf"), filepath.Join(domains, "plain.conf")
	os.WriteFile(wp, []byte(wpVhost), 0o644)
	os.WriteFile(plain, []byte(strings.Replace(wpVhost, "wordpress-rule-exclusions-plugin", "drupal-rule-exclusions-plugin", 1)), 0o644)
	n := 0
	oDir, oConfs, oDl, oCheck, oReload := patchesDir, patchConfDirs, patchDownload, patchesChecked, patchesReload
	patchesDir, patchConfDirs = filepath.Join(dir, "vp"), []string{domains}
	patchesChecked, patchesReload = func() error { return nil }, func() { n++ }
	serve(rules, sha(rules))
	t.Cleanup(func() {
		patchesDir, patchConfDirs, patchDownload, patchesChecked, patchesReload = oDir, oConfs, oDl, oCheck, oReload
	})
	return wp, plain, &n
}

func serve(rules, sum string) {
	patchDownload = func(url, file string) bool {
		body := rules
		if strings.HasSuffix(url, "manifest.json") {
			body = `{"version":"1","sha256":"` + sum + `"}`
		}
		return os.WriteFile(file, []byte(body), 0o644) == nil
	}
}

func read(t *testing.T, f string) string {
	t.Helper()
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// only the WordPress domain gets the include, above the CRS rules, and a second run changes and reloads nothing
func TestUpdatePatches(t *testing.T) {
	wp, plain, reloads := patchScratch(t, patchRule)
	if err := updatePatches(); err != nil {
		t.Fatal(err)
	}
	s := read(t, wp)
	if strings.Count(s, patchesInclude) != 1 || strings.Index(s, patchesInclude) > strings.Index(s, "/coreruleset/rules/") || strings.Index(s, patchesInclude) < strings.Index(s, "exclusions-before") {
		t.Fatalf("include in the wrong place:\n%s", s)
	}
	if strings.Contains(read(t, plain), patchesInclude) {
		t.Fatal("a domain without the WordPress profile got the patches")
	}
	if read(t, patchesFile()) != patchRule || *reloads != 1 {
		t.Fatalf("rules not installed, %d reloads", *reloads)
	}
	if err := updatePatches(); err != nil || *reloads != 1 || read(t, wp) != s {
		t.Fatalf("second run changed something: %v, %d reloads", err, *reloads)
	}
}

// rules caddy refuses leave the old rules and the domain confs as they were
func TestUpdatePatchesRollsBack(t *testing.T) {
	wp, _, reloads := patchScratch(t, patchRule)
	patchesChecked = func() error { return errors.New("bad rule") }
	if err := updatePatches(); err == nil {
		t.Fatal("no error")
	}
	if read(t, wp) != wpVhost || patchesState() != "missing" || *reloads != 0 {
		t.Fatalf("first install not undone, state %s", patchesState())
	}
	patchesChecked = func() error { return nil }
	updatePatches()
	next := strings.ReplaceAll(patchRule, "41000000", "41000010")
	serve(next, sha(next))
	patchesChecked = func() error { return errors.New("bad rule") }
	if err := updatePatches(); err == nil || read(t, patchesFile()) != patchRule {
		t.Fatalf("old rules not kept: %v", err)
	}
}

// a broken or foreign file never reaches the domains
func TestUpdatePatchesRefusesBadFiles(t *testing.T) {
	patchScratch(t, patchRule)
	serve(patchRule, sha("other"))
	if err := updatePatches(); err == nil {
		t.Fatal("accepted a wrong checksum")
	}
	for _, bad := range []string{
		"", "<html></html>", "# nothing\n", patchRule + "SecRuleEngine Off\n",
		strings.ReplaceAll(patchRule, "41000000", "949110"),
	} {
		serve(bad, sha(bad))
		if err := updatePatches(); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if patchesState() != "missing" {
		t.Fatal("a refused file was installed")
	}
}

// off survives updates, also when it was turned off before the first download
func TestPatchesOffAndOn(t *testing.T) {
	wp, _, reloads := patchScratch(t, patchRule)
	disablePatches()
	updatePatches()
	if patchesState() != "off" {
		t.Fatalf("state %s, want off", patchesState())
	}
	if err := enablePatches(); err != nil || patchesState() != "on" || !strings.Contains(read(t, wp), patchesInclude) {
		t.Fatalf("not on: %v", err)
	}
	*reloads = 0
	disablePatches()
	if patchesState() != "off" || *reloads != 1 {
		t.Fatalf("state %s, %d reloads", patchesState(), *reloads)
	}
	if err := enablePatches(); err != nil || read(t, patchesFile()) != patchRule || *reloads != 2 {
		t.Fatalf("rules not back on: %v, %d reloads", err, *reloads)
	}
}

func TestPatchesAreNotDownloadedWithoutWordPress(t *testing.T) {
	oDir, oConfs, oDl := patchesDir, patchConfDirs, patchDownload
	t.Cleanup(func() { patchesDir, patchConfDirs, patchDownload = oDir, oConfs, oDl })
	dir := t.TempDir()
	patchesDir, patchConfDirs = dir+"/patches", []string{dir}
	if err := os.WriteFile(dir+"/a.example.com.conf", []byte(vhost), 0o600); err != nil {
		t.Fatal(err)
	}
	patchDownload = func(url, _ string) bool {
		t.Error("downloaded " + url)
		return false
	}
	if err := updatePatches(); err != nil || patchesState() != "missing" {
		t.Errorf("err %v, state %s", err, patchesState())
	}
}
