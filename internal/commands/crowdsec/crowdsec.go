// ##############################################################################
// Script Name: internal/commands/crowdsec/crowdsec.go
// Description: Install and manage CrowdSec (IP reputation and blocking).
// Usage: opencli crowdsec [status|install|uninstall|start|stop|sharing|refresh] [--json]
// Author: Stefan Pejcic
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

package crowdsec

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/ojson"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "crowdsec",
		Desc:  "Install and manage CrowdSec (IP reputation and blocking).",
		Usage: "opencli crowdsec [status|install|uninstall|start|stop|sharing|refresh] [--json]",
		Docs:  "https://docs.openpanel.com",
		Run:   crowdsec,
	})
}

const (
	csDir       = "/etc/crowdsec"
	csLocal     = csDir + "/config.yaml.local"
	csCreds     = csDir + "/local_api_credentials.yaml"
	csOnline    = csDir + "/online_api_credentials.yaml"
	csAcquis    = csDir + "/acquis.d/openpanel-caddy.yaml"
	csSSHAcquis = csDir + "/acquis.d/setup.sshd.yaml"
	csBouncer   = csDir + "/bouncers/crowdsec-firewall-bouncer.yaml"
	bouncerUnit = "crowdsec-firewall-bouncer"
	bouncerPkg  = "crowdsec-firewall-bouncer-nftables"
	refreshUnit = "openpanel-crowdsec-refresh"
	allowlist   = "openpanel"
	csfAllow    = "/etc/csf/csf.allow"
	servicesJS  = "/etc/openpanel/openadmin/config/services.json"
	firstPort   = 8189
)

var (
	portRe    = regexp.MustCompile(`(?m)^\s*listen_uri:\s*127\.0\.0\.1:(\d+)`)
	sharingRe = regexp.MustCompile(`(?m)^\s*sharing:\s*(true|false)`)
	// what the hub gives for a caddy web server, wordpress included since most sites run it
	collections = []string{"crowdsecurity/caddy", "crowdsecurity/base-http-scenarios", "crowdsecurity/http-cve", "crowdsecurity/wordpress"}
)

func usage() {
	fmt.Println("Usage: opencli crowdsec [status|install|uninstall|start|stop|sharing|refresh] [--json]")
	fmt.Println()
	fmt.Println("  status [--json]     Show if CrowdSec and its firewall bouncer are running, and how many IPs are blocked.")
	fmt.Println("  install             Install CrowdSec with the nftables firewall bouncer and set it up for OpenPanel.")
	fmt.Println("  uninstall           Remove CrowdSec, the firewall bouncer and their OpenPanel setup.")
	fmt.Println("  start | stop        Start or stop CrowdSec and the firewall bouncer.")
	fmt.Println("  sharing [on|off]    Show or change if attacker IPs seen on this server are reported to CrowdSec.")
	fmt.Println("  refresh             Copy the CSF allow list into CrowdSec and pick up logs of new domains.")
}

func installed() bool { return sh.Has("cscli") }

func active(unit string) bool {
	return sh.C("systemctl", "is-active", "--quiet", unit).Quiet().OK()
}

func cscli(args ...string) *sh.Cmd { return sh.C("cscli", args...) }

// 8080 is roundcube on most servers, so the local api gets its own port
func freePort() int {
	for p := firstPort; p < firstPort+50; p++ {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err == nil {
			l.Close()
			return p
		}
	}
	return firstPort
}

func localPort() int {
	if m := portRe.FindStringSubmatch(conf.Read(csLocal)); m != nil {
		p, _ := strconv.Atoi(m[1])
		return p
	}
	return 0
}

func sharingOn() bool {
	m := sharingRe.FindStringSubmatch(conf.Read(csLocal))
	return m == nil || m[1] == "true"
}

// crowdsec merges config.yaml.local over config.yaml, package updates never touch it
func writeLocal(port int, sharing bool) {
	os.MkdirAll(csDir, 0o755)
	os.WriteFile(csLocal, []byte(fmt.Sprintf(`# managed by opencli crowdsec
api:
  server:
    listen_uri: 127.0.0.1:%d
    online_client:
      sharing: %t
`, port, sharing)), 0o600)
}

// the packages write these on install, older ones still put 8080 in
func fixPort(port int) {
	addr := "127.0.0.1:" + strconv.Itoa(port)
	re := regexp.MustCompile(`127\.0\.0\.1:\d+`)
	for _, p := range []string{csCreds, csBouncer} {
		old := conf.Read(p)
		if old == "" {
			continue
		}
		lines := strings.Split(old, "\n")
		for i, l := range lines {
			if strings.HasPrefix(l, "url:") || strings.HasPrefix(l, "api_url:") {
				lines[i] = re.ReplaceAllString(l, addr)
			}
		}
		if s := strings.Join(lines, "\n"); s != old {
			os.WriteFile(p, []byte(s), 0o600)
		}
	}
}

func pkg(action string, names ...string) bool {
	switch {
	case sh.Has("dnf"):
		return sh.C("dnf", append([]string{action, "-y"}, names...)...).OK()
	case sh.Has("yum"):
		return sh.C("yum", append([]string{action, "-y"}, names...)...).OK()
	case sh.Has("apt-get"):
		return sh.C("apt-get", append([]string{action, "-y"}, names...)...).Env("DEBIAN_FRONTEND=noninteractive").OK()
	}
	fmt.Println("Unsupported package manager. Only dnf, yum and apt-get are supported.")
	return false
}

func addRepo() bool {
	if conf.Exists("/etc/yum.repos.d/crowdsec_crowdsec.repo") || conf.Exists("/etc/apt/sources.list.d/crowdsec_crowdsec.list") {
		return true
	}
	fmt.Println("Adding the CrowdSec package repository...")
	script := "/tmp/crowdsec-repo-install.sh"
	defer os.Remove(script)
	if !sh.C("curl", "-fsSL", "--max-time", "30", "-o", script, "https://install.crowdsec.net").OK() {
		return false
	}
	return sh.C("bash", script).NoOut().OK()
}

func install() int {
	port := localPort()
	if port == 0 {
		port = freePort()
		writeLocal(port, true)
	}
	if !installed() {
		if !addRepo() || !pkg("install", "crowdsec") || !installed() {
			cli.Errf("[ERROR] Installing CrowdSec failed - please check the above output.")
			return 1
		}
	} else {
		fmt.Println("CrowdSec already installed, skipping...")
	}
	fixPort(port)
	sh.C("systemctl", "enable", "crowdsec").Quiet().Run()
	sh.C("systemctl", "restart", "crowdsec").Run()

	if !sh.Has("crowdsec-firewall-bouncer") {
		fmt.Println("Installing the firewall bouncer...")
		if !pkg("install", bouncerPkg) {
			cli.Errf("[ERROR] Installing the CrowdSec firewall bouncer failed - please check the above output.")
			return 1
		}
	} else {
		fmt.Println("Firewall bouncer already installed, skipping...")
	}
	fixPort(port)

	fmt.Println("Installing parsers and scenarios for Caddy, HTTP attacks and WordPress...")
	cscli("hub", "update").Quiet().Run()
	cscli(append([]string{"collections", "install"}, collections...)...).Quiet().Run()

	fmt.Println("Pointing CrowdSec at the domain access logs and the SSH journal...")
	writeAcquis()
	writeRefreshUnit()

	fmt.Println("Copying the CSF allow list into CrowdSec...")
	syncAllowlist()

	sh.C("systemctl", "restart", "crowdsec").Run()
	sh.C("systemctl", "enable", bouncerUnit).Quiet().Run()
	sh.C("systemctl", "restart", bouncerUnit).Run()

	addService()
	if !active("crowdsec") || !active(bouncerUnit) {
		cli.Errf("[ERROR] CrowdSec is installed but not running, check: journalctl -u crowdsec -u %s", bouncerUnit)
		return 1
	}
	fmt.Println("Install completed!")
	return 0
}

// rsyslog drops messages once anything floods it, so ssh comes straight from the journal
const sshAcquis = `# managed by opencli crowdsec
source: journalctl
journalctl_filter:
  - SYSLOG_IDENTIFIER=sshd
  - SYSLOG_IDENTIFIER=sshd-session
labels:
  type: syslog
`

func writeAcquis() bool {
	os.MkdirAll(csDir+"/acquis.d", 0o755)
	changed := false
	write := func(p, content string) {
		if conf.Read(p) != content {
			os.WriteFile(p, []byte(content), 0o644)
			changed = true
		}
	}
	write(csAcquis, `# managed by opencli crowdsec
source: file
filenames:
  - /var/log/caddy/domlogs/*/access.log
labels:
  type: caddy
`)
	// replaces the package's file version, keeping both would count every attempt twice
	if sh.Has("journalctl") {
		write(csSSHAcquis, sshAcquis)
	}
	return changed
}

// crowdsec only tails log files that exist when it loads, and csf.allow changes should carry over
func writeRefreshUnit() {
	os.WriteFile("/etc/systemd/system/"+refreshUnit+".path", []byte(`[Unit]
Description=Refresh CrowdSec when domains or the CSF allow list change

[Path]
PathChanged=/var/log/caddy/domlogs
PathChanged=`+csfAllow+`

[Install]
WantedBy=multi-user.target
`), 0o644)
	os.WriteFile("/etc/systemd/system/"+refreshUnit+".service", []byte(`[Unit]
Description=Refresh CrowdSec when domains or the CSF allow list change

[Service]
Type=oneshot
ExecStartPre=/bin/sleep 5
ExecStart=/usr/local/bin/opencli crowdsec refresh
`), 0o644)
	sh.C("systemctl", "daemon-reload").Run()
	sh.C("systemctl", "enable", "--now", refreshUnit+".path").Quiet().Run()
}

// plain IPs and ranges from csf.allow, advanced rules like tcp|in|d=22|s=1.2.3.4 are skipped
func csfAllowed() []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range conf.Lines(csfAllow) {
		f := strings.Fields(strings.SplitN(l, "#", 2)[0])
		if len(f) == 0 {
			continue
		}
		v := f[0]
		if _, _, err := net.ParseCIDR(v); err != nil && net.ParseIP(v) == nil {
			continue
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func syncAllowlist() {
	want := csfAllowed()
	have := map[string]bool{}
	raw, err := cscli("allowlists", "inspect", allowlist, "-o", "json").NoErr().Out()
	if err != nil {
		cscli("allowlists", "create", allowlist, "-d", "IPs from the CSF allow list, kept in sync by opencli crowdsec").Quiet().Run()
	} else {
		var cur struct {
			Items []struct {
				Value string `json:"value"`
			} `json:"items"`
		}
		json.Unmarshal([]byte(raw), &cur)
		for _, it := range cur.Items {
			have[it.Value] = true
		}
	}
	var add, drop []string
	for _, v := range want {
		if !have[v] {
			add = append(add, v)
		}
		delete(have, v)
	}
	for v := range have {
		drop = append(drop, v)
	}
	if len(add) > 0 {
		cscli(append([]string{"allowlists", "add", allowlist}, add...)...).Quiet().Run()
	}
	if len(drop) > 0 {
		cscli(append([]string{"allowlists", "remove", allowlist}, drop...)...).Quiet().Run()
	}
}

func refresh() int {
	if !installed() {
		fmt.Println("CrowdSec is not installed.")
		return 1
	}
	syncAllowlist()
	// servers installed before the journal switch get it here
	writeAcquis()
	if active("crowdsec") {
		sh.C("systemctl", "reload", "crowdsec").Run()
	}
	return 0
}

func servicesList() ([]any, bool) {
	v, err := ojson.Parse(conf.Read(servicesJS))
	arr, ok := v.([]any)
	return arr, err == nil && ok
}

// shows it in openadmin > services > status
func addService() {
	arr, ok := servicesList()
	if !ok {
		fmt.Println("Invalid JSON format in " + servicesJS)
		return
	}
	for _, it := range arr {
		if o, ok := it.(*ojson.Object); ok && o.Str("name") == "CrowdSec" {
			return
		}
	}
	arr = append(arr, ojson.New().Set("name", "CrowdSec").Set("type", "system").Set("real_name", "crowdsec"))
	os.WriteFile(servicesJS, []byte(ojson.Pretty(arr)+"\n"), 0o644)
}

func removeService() {
	arr, ok := servicesList()
	if !ok {
		return
	}
	out := []any{}
	for _, it := range arr {
		if o, ok := it.(*ojson.Object); ok && o.Str("name") == "CrowdSec" {
			continue
		}
		out = append(out, it)
	}
	os.WriteFile(servicesJS, []byte(ojson.Pretty(out)+"\n"), 0o644)
}

func uninstall() int {
	fmt.Println("Stopping CrowdSec...")
	sh.C("systemctl", "disable", "--now", refreshUnit+".path").Quiet().Run()
	os.Remove("/etc/systemd/system/" + refreshUnit + ".path")
	os.Remove("/etc/systemd/system/" + refreshUnit + ".service")
	sh.C("systemctl", "disable", "--now", bouncerUnit).Quiet().Run()
	sh.C("systemctl", "disable", "--now", "crowdsec").Quiet().Run()
	sh.C("systemctl", "daemon-reload").Run()

	fmt.Println("Removing packages...")
	pkg("remove", bouncerPkg, "crowdsec")
	// the bouncer leaves its tables behind when it's killed instead of stopped
	if sh.Has("nft") {
		sh.C("nft", "delete", "table", "ip", "crowdsec").Quiet().Run()
		sh.C("nft", "delete", "table", "ip6", "crowdsec6").Quiet().Run()
	}
	fmt.Println("Removing configuration...")
	os.RemoveAll(csDir)
	os.RemoveAll("/var/lib/crowdsec")
	os.Remove("/etc/yum.repos.d/crowdsec_crowdsec.repo")
	os.Remove("/etc/apt/sources.list.d/crowdsec_crowdsec.list")
	removeService()
	fmt.Println("Uninstall complete.")
	return 0
}

func setSharing(v string) int {
	if !installed() {
		fmt.Println("CrowdSec is not installed.")
		return 1
	}
	if v == "" {
		if sharingOn() {
			fmt.Println("Sharing is on: attacker IPs seen on this server are reported to CrowdSec.")
		} else {
			fmt.Println("Sharing is off: nothing is reported to CrowdSec.")
		}
		return 0
	}
	if v != "on" && v != "off" {
		usage()
		return 1
	}
	port := localPort()
	if port == 0 {
		port = freePort()
	}
	writeLocal(port, v == "on")
	fixPort(port)
	sh.C("systemctl", "restart", "crowdsec").Run()
	fmt.Println("Sharing turned " + v + ".")
	return 0
}

// active bans by where they came from: this server's own detections, or lists pulled from crowdsec
func blocked() (local, community int) {
	raw, err := cscli("metrics", "show", "decisions", "-o", "json").NoErr().Out()
	if err != nil {
		return
	}
	var m struct {
		Decisions map[string]map[string]map[string]int `json:"decisions"`
	}
	json.Unmarshal([]byte(raw), &m)
	for _, origins := range m.Decisions {
		for origin, types := range origins {
			for _, n := range types {
				if origin == "CAPI" || origin == "lists" {
					community += n
				}
			}
		}
	}
	// one ip can trip several scenarios at once, so count addresses instead of decisions
	var alerts []struct {
		Decisions []struct {
			Value    string `json:"value"`
			Duration string `json:"duration"`
		} `json:"decisions"`
	}
	if raw, err := cscli("decisions", "list", "-o", "json").NoErr().Out(); err == nil {
		json.Unmarshal([]byte(raw), &alerts)
	}
	seen := map[string]bool{}
	for _, a := range alerts {
		for _, d := range a.Decisions {
			if !strings.HasPrefix(d.Duration, "-") {
				seen[d.Value] = true
			}
		}
	}
	return len(seen), community
}

func status(asJSON bool) int {
	inst := installed()
	run := inst && active("crowdsec")
	bnc := inst && active(bouncerUnit)
	reg := inst && strings.Contains(conf.Read(csOnline), "login:")
	share := inst && sharingOn()
	local, community := 0, 0
	version := ""
	if run {
		local, community = blocked()
	}
	if inst {
		// first line is "version: v1.8.2-rpm-..."
		if f := strings.Fields(cscli("version").ErrToOut().Str()); len(f) > 1 {
			version = strings.SplitN(strings.TrimPrefix(f[1], "v"), "-", 2)[0]
		}
	}
	if asJSON {
		fmt.Println(ojson.Compact(ojson.New().
			Set("installed", inst).
			Set("running", run).
			Set("bouncer_running", bnc).
			Set("registered", reg).
			Set("sharing", share).
			Set("version", version).
			Set("blocked_local", local).
			Set("blocked_community", community)))
		return 0
	}
	if !inst {
		fmt.Println("CrowdSec is not installed. Install it with: opencli crowdsec install")
		return 0
	}
	say := func(what string, on bool) {
		if on {
			fmt.Println(what + " is running.")
		} else {
			fmt.Println(what + " is not running.")
		}
	}
	say("CrowdSec "+version, run)
	say("Firewall bouncer", bnc)
	if share {
		fmt.Println("Sharing is on.")
	} else {
		fmt.Println("Sharing is off.")
	}
	if run {
		fmt.Printf("Blocked IPs: %d found on this server, %d from CrowdSec blocklists.\n", local, community)
	}
	return 0
}

func crowdsec(args []string) int {
	switch cli.Arg(args, 0) {
	case "status":
		return status(cli.HasFlag(args, "--json"))
	case "install":
		return install()
	case "uninstall":
		return uninstall()
	case "start":
		sh.C("systemctl", "start", "crowdsec", bouncerUnit).Run()
		return 0
	case "stop":
		sh.C("systemctl", "stop", bouncerUnit, "crowdsec").Run()
		return 0
	case "sharing":
		return setSharing(cli.Arg(args, 1))
	case "refresh":
		return refresh()
	}
	usage()
	return 1
}
