// ##############################################################################
// Script Name: internal/commands/general/usage_report.go
// Description: Send yesterday's anonymous module usage to the OpenPanel project.
// Usage: opencli usage-report [--dry-run|--wait]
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
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "usage-report",
		Desc:  "Send yesterday's anonymous module usage to the OpenPanel project.",
		Usage: "opencli usage-report [--dry-run|--wait]",
		Run:   usageReport,
	})
}

// vars for tests
var (
	// where reports go, nothing is sent while it's empty
	usageReportURL = ""

	usageConfig       = conf.Panel
	usageDir          = "/etc/openpanel/openpanel/usage"
	usageHome         = "/home"
	usageFeaturesJSON = "/etc/openpanel/openadmin/config/features.json"
	usagePluginsList  = "/etc/openpanel/openpanel/plugins/plugins.yml"
	usageRootEnv      = conf.RootEnv
	usageNow          = time.Now
	usageSleep        = time.Sleep
	usageAccountRows  = func() ([][]string, error) {
		out, err := db.Query("SELECT id, server FROM users")
		return db.Split(out), err
	}
)

const (
	// missed days older than this aren't sent anymore
	usageMaxDays = 7
	// a server whose features.json lags or that runs a private plugin, its name could tell who the provider is
	usageOther = "plugin:other"
)

// built-in modules without a line in features.json
var usageBuiltin = []string{"websites", "imunifyav", "email_track", "bot_control", "dotnet", "gavran", "php_snuffleupagus"}

// parts of every page, they say nothing about what people use
var usageSkipped = []string{"dashboard", "helpers", "search", "favorites"}

type usageFeature struct {
	Users  int            `json:"users"`
	Uses   int            `json:"uses"`
	Writes int            `json:"writes"`
	Errors int            `json:"errors"`
	Via    map[string]int `json:"via"`
}

type usagePayload struct {
	Schema      int                      `json:"schema"`
	InstallID   string                   `json:"install_id"`
	Day         string                   `json:"day"`
	Version     string                   `json:"version"`
	Edition     string                   `json:"edition"`
	Accounts    string                   `json:"accounts"`
	ActiveUsers int                      `json:"active_users"`
	OptedOut    int                      `json:"opted_out"`
	Enabled     []string                 `json:"enabled"`
	Features    map[string]*usageFeature `json:"features"`
}

func usageIDFile() string   { return filepath.Join(usageDir, "install_id") }
func usageSentFile() string { return filepath.Join(usageDir, "sent") }

func usageSharing() bool {
	return conf.Get(usageConfig, "usage_stats") == "on" && conf.Get(usageConfig, "usage_stats_share") == "on"
}

func usageReport(args []string) int {
	dryRun := cli.HasFlag(args, "--dry-run")
	for _, a := range args {
		if a != "--dry-run" && a != "--wait" {
			fmt.Println("Usage: opencli usage-report [--dry-run|--wait]")
			return 1
		}
	}
	yesterday := usageNow().AddDate(0, 0, -1).Format(time.DateOnly)
	if dryRun {
		p, err := usagePayloadFor(yesterday)
		if errors.Is(err, os.ErrNotExist) {
			fmt.Println("Nothing was counted on " + yesterday + ", so there is no report for it.")
			return 0
		}
		if err != nil {
			fmt.Println("Error: " + err.Error())
			return 1
		}
		p.InstallID = strings.TrimSpace(conf.Read(usageIDFile()))
		if p.InstallID == "" {
			p.InstallID = "random, made with the first report"
		}
		out, _ := json.MarshalIndent(p, "", "  ")
		fmt.Println(string(out))
		return 0
	}
	if !usageSharing() {
		forgetUsageID()
		fmt.Println("Sharing usage stats is off, nothing sent.")
		return 0
	}
	if usageReportURL == "" {
		fmt.Println("There is no address to send usage reports to yet, nothing sent.")
		return 0
	}
	// cron passes this so all servers don't report in the same second
	if cli.HasFlag(args, "--wait") {
		usageSleep(mathrand.N(30 * time.Minute))
	}
	return sendUsageReports(yesterday)
}

// forgetUsageID makes a later opt in start as a new, unrelated install
func forgetUsageID() {
	os.Remove(usageIDFile())
	os.Remove(usageSentFile())
}

func sendUsageReports(yesterday string) int {
	last := strings.TrimSpace(conf.Read(usageSentFile()))
	lastDay, err := time.Parse(time.DateOnly, last)
	if err != nil {
		// days from before the admin agreed stay here, the first report is about today
		if err := os.WriteFile(usageSentFile(), []byte(yesterday+"\n"), 0o640); err != nil {
			fmt.Println("Error: " + err.Error())
			return 1
		}
		fmt.Println("Sharing was just turned on, the first report goes out tomorrow.")
		return 0
	}
	end, _ := time.Parse(time.DateOnly, yesterday)
	first := lastDay.AddDate(0, 0, 1)
	if oldest := end.AddDate(0, 0, 1-usageMaxDays); first.Before(oldest) {
		first = oldest
	}
	id, err := usageInstallID()
	if err != nil {
		fmt.Println("Error: " + err.Error())
		return 1
	}
	sent := 0
	for d := first; !d.After(end); d = d.AddDate(0, 0, 1) {
		day := d.Format(time.DateOnly)
		p, err := usagePayloadFor(day)
		if err == nil {
			p.InstallID = id
			if err = postUsage(p); err == nil {
				sent++
			}
		} else if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err != nil {
			fmt.Printf("Error: report for %s: %v. It goes with the next run.\n", day, err)
			return 1
		}
		if err := os.WriteFile(usageSentFile(), []byte(day+"\n"), 0o640); err != nil {
			fmt.Println("Error: " + err.Error())
			return 1
		}
	}
	fmt.Printf("Sent %d usage report(s).\n", sent)
	return 0
}

func usageInstallID() (string, error) {
	if id := strings.TrimSpace(conf.Read(usageIDFile())); id != "" {
		return id, nil
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	return id, os.WriteFile(usageIDFile(), []byte(id+"\n"), 0o640)
}

func postUsage(p *usagePayload) error {
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, usageReportURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "opencli")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errors.New("the server answered " + resp.Status)
	}
	return nil
}

// usagePayloadFor adds up one day without anything that points at a user or the server
func usagePayloadFor(day string) (*usagePayload, error) {
	raw, err := os.ReadFile(filepath.Join(usageDir, day+".json"))
	if err != nil {
		return nil, err
	}
	// feature > user id > session, jwt, mcp_token or ai_assistant > uses, writes, errors
	var counts map[string]map[string]map[string][3]int
	if err := json.Unmarshal(raw, &counts); err != nil {
		return nil, fmt.Errorf("%s.json is not readable: %w", day, err)
	}
	rows, err := usageAccountRows()
	if err != nil {
		return nil, fmt.Errorf("could not read the accounts: %w", err)
	}
	included := map[string]bool{}
	optedOut := 0
	for _, r := range rows {
		if len(r) < 2 {
			continue
		}
		if r[1] != "" && usageOptedOut(r[1]) {
			optedOut++
			continue
		}
		included[r[0]] = true
	}

	names := newUsageNames()
	p := &usagePayload{Schema: 1, Day: day, Version: usageVersion(), Edition: "community", Accounts: accountRange(len(rows)),
		OptedOut: optedOut, Enabled: []string{}, Features: map[string]*usageFeature{}}
	if conf.Get(usageConfig, "key") != "" {
		p.Edition = "enterprise"
	}
	for _, m := range strings.Split(conf.Unquote(conf.Get(usageConfig, "enabled_modules")), ",") {
		if m = strings.TrimSpace(m); m == "" || slices.Contains(usageSkipped, m) {
			continue
		}
		if n := names.public(m); !slices.Contains(p.Enabled, n) {
			p.Enabled = append(p.Enabled, n)
		}
	}
	slices.Sort(p.Enabled)

	active := map[string]bool{}
	users := map[string]map[string]bool{}
	for feature, byUser := range counts {
		if slices.Contains(usageSkipped, feature) {
			continue
		}
		name := names.public(feature)
		for id, vias := range byUser {
			if !included[id] {
				continue
			}
			f := p.Features[name]
			if f == nil {
				f = &usageFeature{Via: map[string]int{}}
				p.Features[name], users[name] = f, map[string]bool{}
			}
			for via, n := range vias {
				f.Uses += n[0]
				f.Writes += n[1]
				f.Errors += n[2]
				if n[0] > 0 {
					f.Via[via] += n[0]
					users[name][id], active[id] = true, true
				}
			}
		}
	}
	for name, ids := range users {
		p.Features[name].Users = len(ids)
	}
	p.ActiveUsers = len(active)
	return p, nil
}

func usageOptedOut(server string) bool {
	_, err := os.Lstat(filepath.Join(usageHome, filepath.Base(server), "analytics.optout"))
	return err == nil
}

// accountRange is rough on purpose, an exact count would make a server easier to recognise
func accountRange(n int) string {
	switch {
	case n <= 20:
		return "1-20"
	case n <= 100:
		return "21-100"
	case n <= 500:
		return "101-500"
	}
	return "500+"
}

var usageVersionRe = regexp.MustCompile(`^\d+(\.\d+){1,3}$`)

// usageVersion drops a custom image tag, only release numbers go out
func usageVersion() string {
	if v := conf.Env(usageRootEnv, "VERSION"); usageVersionRe.MatchString(v) {
		return v
	}
	return "other"
}

type usageNames map[string]bool

var usagePluginRe = regexp.MustCompile(`(?m)^\s*-?\s*folder:\s*["']?([a-z0-9_-]+)`)

// newUsageNames knows the built-in modules and the plugins of the official list
func newUsageNames() usageNames {
	out := usageNames{}
	for _, n := range usageBuiltin {
		out[n] = true
	}
	var features []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal([]byte(conf.Read(usageFeaturesJSON)), &features) == nil {
		for _, f := range features {
			out[f.Name] = true
		}
	}
	for _, m := range usagePluginRe.FindAllStringSubmatch(conf.Read(usagePluginsList), -1) {
		out[m[1]] = true
	}
	return out
}

func (u usageNames) public(name string) string {
	if u[name] {
		return name
	}
	return usageOther
}
