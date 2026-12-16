// ##############################################################################
// Script Name: internal/commands/waf/waf_test.go
// Description: Manage CorazaWAF
// Usage: opencli waf <status|enable|disable|domain|user|plugins|ruleset|tags|ids|update|reload|stats|count> [options]
// Author: Stefan Pejcic
// Created: 30.11.2026
// Last Modified: 09.12.2026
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

const vhost = "example.com {\n    coraza_waf {\n        directives `\n            SecRuleEngine Off\n        `\n    }\n}\n"

var errRefused = errors.New("Error: adapting config")

func stubReload(t *testing.T, err error) *int {
	t.Helper()
	calls := 0
	old := reloadCaddyWait
	reloadCaddyWait = func() error { calls++; return err }
	t.Cleanup(func() { reloadCaddyWait = old })
	return &calls
}

func writeVhosts(t *testing.T, names ...string) []string {
	t.Helper()
	dir := t.TempDir()
	var files []string
	for _, n := range names {
		f := filepath.Join(dir, n+".conf")
		if err := os.WriteFile(f, []byte(vhost), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	return files
}

// the change stays when caddy takes the config
func TestSwitchEngineKeepsChange(t *testing.T) {
	calls := stubReload(t, nil)
	files := writeVhosts(t, "a.example.com", "b.example.com")
	if err := switchEngine(files, "On"); err != nil {
		t.Fatalf("switchEngine: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("reload ran %d times, want 1", *calls)
	}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if !strings.Contains(string(b), "            SecRuleEngine On\n") {
			t.Fatalf("%s not switched:\n%s", f, b)
		}
	}
}

// every file goes back when caddy refuses the config
func TestSwitchEngineRestoresOnRefusal(t *testing.T) {
	stubReload(t, errRefused)
	files := writeVhosts(t, "a.example.com", "b.example.com")
	if err := switchEngine(files, "On"); err != errRefused {
		t.Fatalf("switchEngine = %v, want caddy's error", err)
	}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if string(b) != vhost {
			t.Fatalf("%s not restored:\n%s", f, b)
		}
	}
}

// no vhost on disk means there is nothing for caddy to load
func TestSwitchEngineSkipsReloadWithoutFiles(t *testing.T) {
	calls := stubReload(t, errRefused)
	if err := switchEngine([]string{filepath.Join(t.TempDir(), "missing.conf")}, "On"); err != nil {
		t.Fatalf("switchEngine: %v", err)
	}
	if *calls != 0 {
		t.Fatalf("reload ran %d times, want 0", *calls)
	}
}

// the message comes out of caddy's JSON log line, other output is passed on as it is
func TestCaddyError(t *testing.T) {
	out := `{"level":"info","ts":1.5,"msg":"using config from file"}` + "\n" + `{"level":"error","ts":1.6,"msg":"adapting config using caddyfile: /etc/x.conf:2: unrecognized directive: nope"}`
	if got := caddyError(out); got != "adapting config using caddyfile: /etc/x.conf:2: unrecognized directive: nope" {
		t.Fatalf("caddyError = %q", got)
	}
	if got := caddyError("Error: no such container caddy\n"); got != "Error: no such container caddy" {
		t.Fatalf("caddyError = %q", got)
	}
}

// only waf handlers get the marker, at any depth, and the rest of the config is left alone
func TestMarkRules(t *testing.T) {
	cfg := `{"apps":{"http":{"servers":{"srv0":{"listen":[":443"],"routes":[{"handle":[{"handler":"subroute","routes":[{"handle":[{"handler":"waf","directives":"\n  Include /rules/*.conf\n  SecRuleEngine On\n"},{"handler":"reverse_proxy","upstreams":[{"dial":"127.0.0.1:32779"}],"directives":"not a waf"}]}]}]}],"max_header_bytes":1048576}}}}}`
	out, n, err := markRules([]byte(cfg), "1796040000")
	if err != nil {
		t.Fatalf("markRules: %v", err)
	}
	if n != 1 {
		t.Fatalf("marked %d handlers, want 1", n)
	}
	s := string(out)
	if !strings.Contains(s, `"directives":"# rules 1796040000\n\n  Include /rules/*.conf\n  SecRuleEngine On\n"`) {
		t.Fatalf("waf directives not marked:\n%s", s)
	}
	if !strings.Contains(s, `"directives":"not a waf"`) || !strings.Contains(s, `"max_header_bytes":1048576`) {
		t.Fatalf("other values changed:\n%s", s)
	}
}

// a config that isn't JSON is an error, never an empty reload
func TestMarkRulesBadJSON(t *testing.T) {
	if _, _, err := markRules([]byte("Error: adapting config"), "1"); err == nil {
		t.Fatal("markRules accepted bad JSON")
	}
}
