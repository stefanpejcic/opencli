// ##############################################################################
// Script Name: internal/commands/waf/waf_reload.go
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
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"opencli/internal/podman"
	"opencli/internal/sh"
)

const caddyfile = "/etc/caddy/Caddyfile"

// puts a comment line on top of the directives of every waf handler in an adapted caddy config
func markRules(cfg []byte, rev string) ([]byte, int, error) {
	dec := json.NewDecoder(bytes.NewReader(cfg))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, 0, err
	}
	n := 0
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			if h, _ := t["handler"].(string); h == "waf" {
				if d, ok := t["directives"].(string); ok {
					t["directives"] = "# rules " + rev + "\n" + d
					n++
				}
			}
			for _, c := range t {
				walk(c)
			}
		case []any:
			for _, c := range t {
				walk(c)
			}
		}
	}
	walk(root)
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(root); err != nil {
		return nil, 0, err
	}
	return out.Bytes(), n, nil
}

func firstErrorLine(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(strings.ToLower(l), "error") {
			return l
		}
	}
	return strings.TrimSpace(out)
}

// caddy reuses a compiled WAF while the directives text is the same, so changed rule files only load with different text
var reloadRules = func() bool {
	if !podman.IsRunning("caddy") {
		return true
	}
	cfg, err := sh.C("podman", "exec", "caddy", "caddy", "adapt", "--config", caddyfile).NoErr().Raw()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Caddy could not read its configuration, kept the running one.")
		return false
	}
	rev := strconv.FormatInt(time.Now().Unix(), 10)
	marked, n, err := markRules([]byte(cfg), rev)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Caddy configuration could not be parsed: %v\n", err)
		return false
	}
	// no waf handler in the config, a normal reload is enough
	if n == 0 {
		if out, err := sh.C("podman", "exec", "caddy", "caddy", "reload", "--config", caddyfile).Timeout(15 * time.Minute).Combined(); err != nil {
			fmt.Fprintf(os.Stderr, "Caddy did not reload, kept the running configuration: %s\n", firstErrorLine(out))
			return false
		}
		return true
	}
	tmp := "/tmp/waf-rules-" + rev + "-" + strconv.Itoa(os.Getpid()) + ".json"
	script := "cat > " + tmp + " && caddy reload --config " + tmp + "; rc=$?; rm -f " + tmp + "; exit $rc"
	out, err := sh.C("podman", "exec", "-i", "caddy", "sh", "-c", script).Stdin(string(marked)).Timeout(15 * time.Minute).Combined()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Caddy did not load the rules, kept the running ones: %s\n", firstErrorLine(out))
		return false
	}
	// back on the Caddyfile text, or the next reload for any domain would compile every WAF again
	sh.C("podman", "exec", "caddy", "caddy", "reload", "--config", caddyfile).Timeout(15 * time.Minute).Quiet().Run()
	return true
}

// compiling the rules for every domain can take a while, so the update only checks them and loads them in the background
func applyUpdatedRules() {
	if !podman.IsRunning("caddy") {
		return
	}
	if out, err := sh.C("podman", "exec", "caddy", "caddy", "validate", "--config", caddyfile).Combined(); err != nil {
		fmt.Println("Caddy does not accept the updated rules and keeps running the previous ones: " + firstErrorLine(out))
		fmt.Println("Fix this before Caddy is restarted, it will not start with rules it refuses.")
		return
	}
	sh.Opencli("waf", "reload").Quiet().Background()
	fmt.Println("Caddy is loading the updated rules in the background.")
}

func reloadRulesCmd() int {
	fmt.Println("Reloading Caddy so it reads the WAF rule files again..")
	if !reloadRules() {
		return 1
	}
	fmt.Println("WAF rules reloaded.")
	return 0
}
