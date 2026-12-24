// ##############################################################################
// Script Name: internal/commands/crowdsec/crowdsec.go
// Description: Install and manage CrowdSec (IP reputation and blocking).
// Usage: opencli crowdsec [status|install|uninstall|start|stop|sharing|refresh] [--json]
// Author: Stefan Pejcic
// Created: 30.11.2026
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

package crowdsec

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"opencli/internal/cli"
	"opencli/internal/color"
	"opencli/internal/conf"
	"opencli/internal/ojson"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "crowdsec",
		Desc:  "Install and manage CrowdSec (IP reputation and blocking).",
		Usage: "opencli crowdsec [status|install|uninstall|start|stop|sharing|refresh] [--json]",
		Docs:  "https://openpanel.com/docs/opencli/crowdsec/",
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
	loginWL     = "/etc/openpanel/openadmin/ssh_whitelist.conf"
	servicesJS  = "/etc/openpanel/openadmin/config/services.json"
	// below 1024 only root can bind, so no hosting account can sit on the port the root bouncer trusts
	firstPort    = 818
	installTries = 4
	unprivStart  = "/proc/sys/net/ipv4/ip_unprivileged_port_start"
	repoRPM      = "/etc/yum.repos.d/crowdsec_crowdsec.repo"
	repoAPT      = "/etc/apt/sources.list.d/crowdsec_crowdsec.list"
	repoKeyring  = "/etc/apt/keyrings/crowdsec_crowdsec-archive-keyring.gpg"
	repoGPGKey   = "https://packagecloud.io/crowdsec/crowdsec/gpgkey"
	repoRPMBody  = `[crowdsec_crowdsec]
name=crowdsec_crowdsec
baseurl=https://packagecloud.io/crowdsec/crowdsec/rpm_any/rpm_any/$basearch
repo_gpgcheck=1
gpgcheck=1
enabled=1
gpgkey=https://packagecloud.io/crowdsec/crowdsec/gpgkey
       https://packagecloud.io/crowdsec/crowdsec/gpgkey/crowdsec-crowdsec-C822EDD6B39954A1.pub.gpg
       https://packagecloud.io/crowdsec/crowdsec/gpgkey/crowdsec-crowdsec-FED78314A2468CCF.pub.gpg
sslverify=1
metadata_expire=300
`
	repoAPTBody = "deb [signed-by=" + repoKeyring + "] https://packagecloud.io/crowdsec/crowdsec/any/ any main\n"
)

var (
	portRe        = regexp.MustCompile(`(?m)^\s*listen_uri:\s*127\.0\.0\.1:(\d+)`)
	sharingRe     = regexp.MustCompile(`(?m)^\s*sharing:\s*(true|false)`)
	listenLineRe  = regexp.MustCompile(`(?m)^(\s*listen_uri:[ \t]*)\S*`)
	sharingLineRe = regexp.MustCompile(`(?m)^(\s*sharing:[ \t]*)\S*`)
	apiKeyRe      = regexp.MustCompile(`(?m)^api:`)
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
	fmt.Println("  refresh             Copy the CSF allow list, OpenAdmin's login whitelist and the server's own IPs into CrowdSec and pick up logs of new domains.")
}

// a package whose setup script failed leaves cscli behind too, that one has to be installed again
func installed() bool { return sh.Has("cscli") && !halfInstalled(dpkgState("crowdsec")) }

// dpkgState is e.g. "install ok installed", empty on servers without dpkg or the package
func dpkgState(name string) string {
	if !sh.Has("dpkg-query") {
		return ""
	}
	return strings.TrimSpace(sh.C("dpkg-query", "-W", "-f", "${Status}", name).NoErr().Str())
}

// halfInstalled is true for unpacked, half-configured and other states between not installed and installed
func halfInstalled(state string) bool {
	return state != "" && !strings.HasSuffix(state, " installed") && !strings.HasSuffix(state, " config-files") && !strings.HasSuffix(state, " not-installed")
}

// the setup script skips registration when these files exist, also when it failed before it wrote anything in them
func dropEmptyCreds(files ...string) {
	for _, f := range files {
		if st, err := os.Stat(f); err == nil && st.Size() == 0 {
			os.Remove(f)
		}
	}
}

// installPkg tries again when it fails: the crowdsec package downloads its rules and a GeoIP database while it installs, one dropped connection fails all of it
func installPkg(name string) bool {
	for i := 1; ; i++ {
		ok := false
		if halfInstalled(dpkgState(name)) {
			dropEmptyCreds(csCreds, csOnline)
			ok = sh.C("dpkg", "--configure", name).Env("DEBIAN_FRONTEND=noninteractive").OK()
		} else {
			ok = pkg("install", name)
		}
		if ok || i == installTries {
			return ok
		}
		fmt.Printf("Installing %s did not finish, trying again in %d seconds (%d of %d)...\n", name, i*15, i+1, installTries)
		time.Sleep(time.Duration(i*15) * time.Second)
	}
}

// purgeLeftovers forgets packages removed without their configuration, dpkg doesn't put files back that were deleted from /etc and crowdsec doesn't start without them
func purgeLeftovers() {
	for name, file := range map[string]string{"crowdsec": csDir + "/config.yaml", bouncerPkg: csBouncer} {
		if strings.HasSuffix(dpkgState(name), " config-files") && !conf.Exists(file) {
			sh.C("dpkg", "--purge", name).Quiet().Run()
		}
	}
}

func active(unit string) bool {
	return sh.C("systemctl", "is-active", "--quiet", unit).Quiet().OK()
}

func cscli(args ...string) *sh.Cmd { return sh.C("cscli", args...) }

// ports below this need root, 1024 unless someone lowered it
func privLimit() int {
	n, err := strconv.Atoi(strings.TrimSpace(conf.Read(unprivStart)))
	if err != nil || n > 1024 {
		return 1024
	}
	return n
}

// 8080 is roundcube on most servers, so the local api gets its own root-only port
func freePort() (int, error) {
	limit := privLimit()
	for p := firstPort; p < limit; p++ {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err == nil {
			l.Close()
			return p, nil
		}
	}
	if limit <= firstPort {
		return 0, fmt.Errorf("every user can bind ports from %d up (net.ipv4.ip_unprivileged_port_start), so there is no root-only port for the CrowdSec local API", limit)
	}
	return 0, fmt.Errorf("no free port between %d and %d for the CrowdSec local API", firstPort, limit-1)
}

// keeps the configured port while it's still root-only, servers set up with 8189 move to a low one
func lapiPort() (int, error) {
	if p := localPort(); p > 0 && p < privLimit() {
		return p, nil
	}
	return freePort()
}

// crowdsec must own the port before the bouncer is pointed at it
func waitListener(port int) bool {
	for i := 0; i < 20; i++ {
		out := sh.C("ss", "-Hltnp", "sport = :"+strconv.Itoa(port)).NoErr().Str()
		if strings.Contains(out, `"crowdsec"`) {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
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
	os.WriteFile(csLocal, []byte(localConfig(conf.Read(csLocal), port, sharing)), 0o600)
}

// only our two keys change, whatever else the admin put in the file stays
func localConfig(old string, port int, sharing bool) string {
	const head = "# managed by opencli crowdsec\n"
	block := fmt.Sprintf("api:\n  server:\n    listen_uri: 127.0.0.1:%d\n    online_client:\n      sharing: %t\n", port, sharing)
	if strings.TrimSpace(old) == "" {
		return head + block
	}
	if listenLineRe.MatchString(old) && sharingLineRe.MatchString(old) {
		s := listenLineRe.ReplaceAllString(old, fmt.Sprintf("${1}127.0.0.1:%d", port))
		return sharingLineRe.ReplaceAllString(s, fmt.Sprintf("${1}%t", sharing))
	}
	if !apiKeyRe.MatchString(old) {
		return strings.TrimRight(old, "\n") + "\n" + block
	}
	// an api: section without our keys can't be edited line by line, keep a copy and start over
	os.WriteFile(csLocal+".bak", []byte(old), 0o600)
	fmt.Println("Could not update " + csLocal + " in place, the previous version was saved as " + csLocal + ".bak")
	return head + block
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

// writes the packagecloud repo ourselves instead of running crowdsec's install script as root, the packages stay gpg-checked
func addRepo() bool {
	if conf.Exists(repoRPM) || conf.Exists(repoAPT) {
		return true
	}
	fmt.Println("Adding the CrowdSec package repository...")
	switch {
	case sh.Has("dnf") || sh.Has("yum"):
		return os.WriteFile(repoRPM, []byte(repoRPMBody), 0o644) == nil
	case sh.Has("apt-get"):
		if !sh.Has("gpg") && !pkg("install", "gnupg") {
			return false
		}
		dir, err := os.MkdirTemp("", "crowdsec-key-")
		if err != nil {
			return false
		}
		defer os.RemoveAll(dir)
		key := dir + "/gpgkey"
		if !sh.C("curl", "-fsSL", "--proto", "=https", "--max-time", "30", "-o", key, repoGPGKey).OK() {
			return false
		}
		os.MkdirAll("/etc/apt/keyrings", 0o755)
		if !sh.C("gpg", "--dearmor", "--yes", "-o", repoKeyring, key).OK() {
			return false
		}
		os.Chmod(repoKeyring, 0o644)
		if os.WriteFile(repoAPT, []byte(repoAPTBody), 0o644) != nil {
			return false
		}
		return sh.C("apt-get", "update", "-q").OK()
	}
	fmt.Println("Unsupported package manager. Only dnf, yum and apt-get are supported.")
	return false
}

func install() int {
	purgeLeftovers()
	port, err := lapiPort()
	if err != nil {
		cli.Errf("[ERROR] %v", err)
		return 1
	}
	if port != localPort() {
		writeLocal(port, sharingOn())
	}
	if !installed() {
		if !addRepo() || !installPkg("crowdsec") || !installed() {
			cli.Errf("[ERROR] Installing CrowdSec failed - please check the above output. To continue where it stopped, run: opencli crowdsec install")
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
		if !installPkg(bouncerPkg) {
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

	fmt.Println("Copying the CSF allow list, OpenAdmin's login whitelist and the server's own IPs into CrowdSec...")
	syncAllowlist()

	sh.C("systemctl", "restart", "crowdsec").Run()
	if !waitListener(port) {
		sh.C("systemctl", "stop", bouncerUnit).Quiet().Run()
		cli.Errf("[ERROR] CrowdSec is not listening on 127.0.0.1:%d, the firewall bouncer was not started. Check: journalctl -u crowdsec", port)
		return 1
	}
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

// crowdsec only tails log files that exist when it loads, and changes of the two allow lists should carry over
func writeRefreshUnit() {
	path, service := "/etc/systemd/system/"+refreshUnit+".path", "/etc/systemd/system/"+refreshUnit+".service"
	pathBody := `[Unit]
Description=Refresh CrowdSec when domains, the CSF allow list or OpenAdmin's login whitelist change

[Path]
PathChanged=/var/log/caddy/domlogs
PathChanged=` + csfAllow + `
PathChanged=` + loginWL + `

[Install]
WantedBy=multi-user.target
`
	serviceBody := `[Unit]
Description=Refresh CrowdSec when domains, the CSF allow list or OpenAdmin's login whitelist change

[Service]
Type=oneshot
ExecStartPre=/bin/sleep 5
ExecStart=/usr/local/bin/opencli crowdsec refresh
`
	if conf.Read(path) == pathBody && conf.Read(service) == serviceBody {
		return
	}
	os.WriteFile(path, []byte(pathBody), 0o644)
	os.WriteFile(service, []byte(serviceBody), 0o644)
	sh.C("systemctl", "daemon-reload").Run()
	sh.C("systemctl", "enable", refreshUnit+".path").Quiet().Run()
	// a running path unit only watches a newly added file after a restart
	sh.C("systemctl", "restart", refreshUnit+".path").Quiet().Run()
}

// plain IPs and ranges from csf.allow or OpenAdmin's login whitelist, advanced csf rules like tcp|in|d=22|s=1.2.3.4 are skipped
func listedIPs(file string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range conf.Lines(file) {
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

// public addresses on this server, sites calling themselves through them must never get the server banned
func ownIPs() []string {
	addrs, _ := net.InterfaceAddrs()
	var out []string
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || !n.IP.IsGlobalUnicast() || n.IP.IsPrivate() {
			continue
		}
		out = append(out, n.IP.String())
	}
	return out
}

func allowed() []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range slices.Concat(listedIPs(csfAllow), listedIPs(loginWL), ownIPs()) {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func syncAllowlist() {
	want := allowed()
	have := map[string]bool{}
	raw, err := cscli("allowlists", "inspect", allowlist, "-o", "json").NoErr().Out()
	if err != nil {
		cscli("allowlists", "create", allowlist, "-d", "The CSF allow list, OpenAdmin's login whitelist and this server's own IPs, kept in sync by opencli crowdsec").Quiet().Run()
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
	// servers set up before the login whitelist was watched get the new unit here
	writeRefreshUnit()
	syncAllowlist()
	// servers installed before the journal switch get it here
	writeAcquis()
	// and the move off 8189 to a root-only port
	if p := localPort(); p == 0 || p >= privLimit() {
		port, err := lapiPort()
		if err != nil {
			cli.Errf("[ERROR] %v", err)
			return 1
		}
		if err := applyLAPI(port, sharingOn()); err != nil {
			cli.Errf("[ERROR] %v", err)
			return 1
		}
		return 0
	}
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
	if sh.Has("dpkg-query") {
		// purge, dpkg remembers removed packages and the next install would come without the files deleted below
		for _, name := range []string{bouncerPkg, "crowdsec"} {
			if st := dpkgState(name); st != "" && !strings.HasSuffix(st, " not-installed") {
				pkg("purge", name)
			}
		}
	} else {
		pkg("remove", bouncerPkg, "crowdsec")
	}
	// the bouncer leaves its tables behind when it's killed instead of stopped
	if sh.Has("nft") {
		sh.C("nft", "delete", "table", "ip", "crowdsec").Quiet().Run()
		sh.C("nft", "delete", "table", "ip6", "crowdsec6").Quiet().Run()
	}
	fmt.Println("Removing configuration...")
	os.RemoveAll(csDir)
	os.RemoveAll("/var/lib/crowdsec")
	os.Remove(repoRPM)
	os.Remove(repoAPT)
	os.Remove(repoKeyring)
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
	port, err := lapiPort()
	if err != nil {
		cli.Errf("[ERROR] %v", err)
		return 1
	}
	if err := applyLAPI(port, v == "on"); err != nil {
		cli.Errf("[ERROR] %v", err)
		return 1
	}
	fmt.Println("Sharing turned " + v + ".")
	return 0
}

// rewrites the local config, restarts crowdsec and only lets the bouncer back on once crowdsec owns the port
func applyLAPI(port int, sharing bool) error {
	writeLocal(port, sharing)
	fixPort(port)
	sh.C("systemctl", "restart", "crowdsec").Run()
	if !waitListener(port) {
		sh.C("systemctl", "stop", bouncerUnit).Quiet().Run()
		return fmt.Errorf("CrowdSec is not listening on 127.0.0.1:%d, the firewall bouncer was stopped. Check: journalctl -u crowdsec", port)
	}
	if active(bouncerUnit) || sh.C("systemctl", "is-enabled", "--quiet", bouncerUnit).Quiet().OK() {
		sh.C("systemctl", "restart", bouncerUnit).Run()
	}
	return nil
}

// active bans by where they came from: this server's own detections, or lists pulled from crowdsec
func blocked() (local, community int) {
	// both cscli calls take about 0.2s, so they run side by side
	var raw, list string
	var err, listErr error
	var wg sync.WaitGroup
	wg.Go(func() { raw, err = cscli("metrics", "show", "decisions", "-o", "json").NoErr().Out() })
	wg.Go(func() { list, listErr = cscli("decisions", "list", "-o", "json").NoErr().Out() })
	wg.Wait()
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
	if listErr == nil {
		json.Unmarshal([]byte(list), &alerts)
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
	reg := inst && strings.Contains(conf.Read(csOnline), "login:")
	share := inst && sharingOn()
	local, community := 0, 0
	version := ""
	bnc := false
	// each check is its own systemctl or cscli process, run them at once
	var wg sync.WaitGroup
	if inst {
		wg.Go(func() { bnc = active(bouncerUnit) })
		wg.Go(func() {
			// first line is "version: v1.8.2-rpm-..."
			if f := strings.Fields(cscli("version").ErrToOut().Str()); len(f) > 1 {
				version = strings.SplitN(strings.TrimPrefix(f[1], "v"), "-", 2)[0]
			}
		})
	}
	if run {
		wg.Go(func() { local, community = blocked() })
	}
	wg.Wait()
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
			fmt.Println(what + " is " + color.Green("running") + ".")
		} else {
			fmt.Println(what + " is " + color.Red("not running") + ".")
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

func start() int {
	if !installed() {
		fmt.Println("CrowdSec is not installed.")
		return 1
	}
	sh.C("systemctl", "start", "crowdsec").Run()
	// same rule as install: the bouncer only comes up once crowdsec owns the port
	if !waitListener(localPort()) {
		cli.Errf("[ERROR] CrowdSec did not start, check: journalctl -u crowdsec")
		return 1
	}
	sh.C("systemctl", "start", bouncerUnit).Run()
	if !active("crowdsec") || !active(bouncerUnit) {
		cli.Errf("[ERROR] The firewall bouncer did not start, check: journalctl -u %s", bouncerUnit)
		return 1
	}
	fmt.Println("CrowdSec started.")
	return 0
}

func stop() int {
	if !installed() {
		fmt.Println("CrowdSec is not installed.")
		return 1
	}
	sh.C("systemctl", "stop", bouncerUnit, "crowdsec").Run()
	if active("crowdsec") || active(bouncerUnit) {
		cli.Errf("[ERROR] CrowdSec is still running, check: systemctl status crowdsec %s", bouncerUnit)
		return 1
	}
	fmt.Println("CrowdSec stopped.")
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
		return start()
	case "stop":
		return stop()
	case "sharing":
		return setSharing(cli.Arg(args, 1))
	case "refresh":
		return refresh()
	}
	usage()
	return 1
}
