// Script Name: internal/commands/server/migrate_software.go
// Description: The part of server-migrate that moves security software, swap and SSH settings.
// Usage: opencli server-migrate -h <DESTINATION_IP> --user root --password <DESTINATION_PASSWORD>
// Author: Stefan Pejcic
// Created: 02.01.2027
// Last Modified: 02.01.2027
// Company: OpenPanel, LLC.
// Copyright (c) openpanel.com

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

const (
	migrateImunifyDir = "/etc/sysconfig/imunify360"
	migrateMaldetDir  = "/usr/local/maldetect"
	migrateRealtime   = "openpanel-realtime-scan"
)

func migrateActive(unit string) bool {
	return sh.C("systemctl", "is-active", "--quiet", unit).Quiet().OK()
}

// install runs an installer there with its output in the log, one that fails doesn't stop the migration
func (m *migration) install(name, command string) bool {
	fmt.Printf("Installing %s on %s ...\n", name, m.host)
	if m.ssh(command+" </dev/null 2>&1").Stdin("").Run() == nil {
		return true
	}
	fmt.Printf("[!] %s could not be installed on %s.\n", name, m.host)
	m.notes = append(m.notes, name)
	return false
}

func (m *migration) copySoftware() {
	if sh.Has("imunify360-agent") && m.install("ImunifyAV", "opencli imunify install && command -v imunify360-agent >/dev/null") {
		m.copyImunify()
	}
	if sh.Has("crowdsec") && m.install("CrowdSec", "opencli crowdsec install") {
		m.copyCrowdsec()
	}
	if conf.IsDir(migrateMaldetDir) {
		m.copyMaldet()
	}
	// its settings came with /etc/openpanel, it needs one of the scanners above
	if migrateActive(migrateRealtime) && m.ssh("opencli malware-realtime enable </dev/null").Stdin("").Run() != nil {
		m.notes = append(m.notes, "real-time malware scanning")
	}
}

// into the file that is there, its owner has another id on the new server
func (m *migration) putFile(path string) {
	if conf.IsFile(path) {
		_ = m.ssh("[ -f " + path + " ] && cat > " + path).Stdin(conf.Read(path)).Quiet().Run()
	}
}

func (m *migration) copyImunify() {
	fmt.Println("Copying the settings of ImunifyAV ...")
	m.putFile(migrateImunifyDir + "/imunify360.config")
	m.putFile(migrateImunifyDir + "/malware-filters-admin-conf/ignored.txt")
	for _, p := range migrateIgnored(sh.C("imunify360-agent", "malware", "ignore", "list", "--limit", "10000", "--json").NoErr().Str()) {
		_ = m.ssh("imunify360-agent malware ignore add " + shellQuote(p)).Stdin("").Quiet().Run()
	}
	then := "systemctl restart imunify-antivirus"
	if !migrateActive("imunify-antivirus") {
		then = "opencli imunify stop"
	}
	_ = m.ssh("imunify360-agent malware rebuild patterns; " + then).Stdin("").Quiet().Run()
}

// migrateIgnored reads the paths out of ImunifyAV's ignore list
func migrateIgnored(raw string) []string {
	var list struct {
		Items []struct {
			Path string `json:"path"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(raw), &list) != nil {
		return nil
	}
	var out []string
	for _, i := range list.Items {
		if strings.HasPrefix(i.Path, "/") {
			out = append(out, i.Path)
		}
	}
	return out
}

// copyCrowdsec leaves out what belongs to one install: its version's config, its keys and its port
func (m *migration) copyCrowdsec() {
	fmt.Println("Copying the settings and bans of CrowdSec ...")
	_ = m.rsyncCmd("--exclude=/config.yaml", "--exclude=/config.yaml.local", "--exclude=/*_api_credentials.yaml", "--exclude=/bouncers/", "/etc/crowdsec/", m.dest()+":/etc/crowdsec/").Run()
	sharing := "on"
	if strings.Contains(strings.Join(strings.Fields(conf.Read("/etc/crowdsec/config.yaml.local")), ""), "sharing:false") {
		sharing = "off"
	}
	if bans := migrateBans(sh.C("cscli", "decisions", "list", "-o", "json").NoErr().Str()); bans != "" {
		_ = m.ssh("cscli decisions import -i - --format json").Stdin(bans).Quiet().Run()
	}
	then := "systemctl is-active --quiet crowdsec"
	if !migrateActive("crowdsec") {
		then = "opencli crowdsec stop"
	}
	if m.ssh("cscli hub update >/dev/null 2>&1; opencli crowdsec sharing "+sharing+"; systemctl restart crowdsec; "+then).Stdin("").Quiet().Run() != nil {
		m.notes = append(m.notes, "CrowdSec (it doesn't run with the copied settings, check there: journalctl -u crowdsec)")
	}
}

// migrateBans turns the list of this server's own bans into what cscli imports, the community ones download by themselves
func migrateBans(raw string) string {
	type ban struct {
		Duration string `json:"duration"`
		Scope    string `json:"scope"`
		Value    string `json:"value"`
		Reason   string `json:"reason"`
		Type     string `json:"type"`
	}
	var alerts []struct {
		Decisions []struct {
			ban
			Scenario string `json:"scenario"`
			Origin   string `json:"origin"`
		} `json:"decisions"`
	}
	if json.Unmarshal([]byte(raw), &alerts) != nil {
		return ""
	}
	var out []ban
	for _, a := range alerts {
		for _, d := range a.Decisions {
			if d.Value == "" || strings.HasPrefix(d.Duration, "-") || (d.Origin != "cscli" && d.Origin != "crowdsec" && d.Origin != "cscli-import") {
				continue
			}
			b := d.ban
			b.Reason = d.Scenario
			out = append(out, b)
		}
	}
	if len(out) == 0 {
		return ""
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// copyMaldet takes the whole install, it's scripts with their signatures, settings and quarantine
func (m *migration) copyMaldet() {
	fmt.Println("Copying Maldet ...")
	ok := m.rsyncCmd(migrateMaldetDir+"/", m.dest()+":"+migrateMaldetDir+"/").Run() == nil
	for _, f := range []string{"/usr/local/sbin/maldet", "/usr/local/sbin/lmd", "/etc/cron.daily/maldet", "/etc/cron.d/maldet_pub", "/usr/lib/systemd/system/maldet.service", "/etc/default/maldet", "/etc/sysconfig/maldet"} {
		if _, err := os.Lstat(f); err == nil {
			_ = m.ssh("mkdir -p " + f[:strings.LastIndex(f, "/")]).Stdin("").Quiet().Run()
			ok = m.rsyncCmd(f, m.dest()+":"+f).Run() == nil && ok
		}
	}
	script := "systemctl daemon-reload; command -v maldet >/dev/null || [ -x /usr/local/sbin/maldet ]"
	if migrateActive("maldet") {
		script = "command -v inotifywait >/dev/null || { apt-get install -y inotify-tools || dnf install -y inotify-tools || yum install -y inotify-tools; }; systemctl daemon-reload; systemctl enable --now maldet"
	}
	if m.ssh(script+" >/dev/null 2>&1").Stdin("").Quiet().Run() != nil || !ok {
		m.notes = append(m.notes, "Maldet")
	}
}

// migrateSwapSize is the swap on disk in MB, zram is made by the system itself
const migrateSwapSize = `swapon --show=NAME,SIZE --bytes --noheadings 2>/dev/null | awk '$1 !~ /zram/ {n+=$2} END {print int(n/1048576)}'`

// migrateSwap grows the swap of the new server to WANT, it never makes it smaller
const migrateSwap = `have=$(` + migrateSwapSize + `)
# the kernel takes a page for itself, so a file is never counted whole
[ "$have" -ge $((WANT-8)) ] && exit 0
own=$(swapon --show=NAME,SIZE --bytes --noheadings 2>/dev/null | awk '$1=="/swapfile" {print int($2/1048576)}'); own=${own:-0}
size=$((WANT-have+own))
free=$(df --output=avail -m / | tail -n 1)
[ $((free+own-1024)) -ge "$size" ] || { echo "not enough disk"; exit 1; }
if [ "$own" -gt 0 ]; then swapoff /swapfile || exit 1; fi
rm -f /swapfile
on() { chmod 600 /swapfile && mkswap /swapfile >/dev/null && swapon /swapfile; }
# a file from fallocate can't be used as swap on every filesystem
{ fallocate -l "${size}M" /swapfile && on; } 2>/dev/null || { rm -f /swapfile; nice -n19 ionice -c3 dd if=/dev/zero of=/swapfile bs=1M count="$size" status=none && on; } || { rm -f /swapfile; echo "it can't be turned on"; exit 1; }
grep -qE '^/swapfile[[:space:]]' /etc/fstab || echo '/swapfile none swap sw 0 0' >> /etc/fstab
`

func (m *migration) copySwap() {
	want, _ := strconv.Atoi(sh.Bash(migrateSwapSize).NoErr().Str())
	if want == 0 {
		return
	}
	fmt.Printf("Setting swap to %d MB ...\n", want)
	if out, err := m.ssh("WANT=" + strconv.Itoa(want) + "\n" + migrateSwap).Stdin("").Out(); err != nil {
		fmt.Println("[!] Swap was not set: " + out)
		m.notes = append(m.notes, "swap")
	}
}

// migrateSSHKeys are the ones that mean the same on any server, paths and addresses of this one aren't
var migrateSSHKeys = map[string]string{
	"port": "Port", "permitrootlogin": "PermitRootLogin", "passwordauthentication": "PasswordAuthentication", "pubkeyauthentication": "PubkeyAuthentication",
	"kbdinteractiveauthentication": "KbdInteractiveAuthentication", "maxauthtries": "MaxAuthTries", "logingracetime": "LoginGraceTime",
	"clientaliveinterval": "ClientAliveInterval", "clientalivecountmax": "ClientAliveCountMax", "x11forwarding": "X11Forwarding", "allowtcpforwarding": "AllowTcpForwarding",
	"allowusers": "AllowUsers", "allowgroups": "AllowGroups", "denyusers": "DenyUsers", "denygroups": "DenyGroups",
}

// migrateSSHBlock makes config lines from sshd -T and gives the first port
func migrateSSHBlock(effective string) (block, port string) {
	var b strings.Builder
	for _, l := range strings.Split(effective, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), " ")
		name := migrateSSHKeys[strings.ToLower(k)]
		if name == "" || v == "" {
			continue
		}
		if name == "Port" && port == "" {
			port = v
		}
		b.WriteString(name + " " + v + "\n")
	}
	return b.String(), port
}

// migrateSSHApply puts BLOCK on top of sshd_config, where the first value wins, and takes it back unless this server answers ok after the restart
const migrateSSHApply = `cfg=/etc/ssh/sshd_config
[ -f "$cfg" ] || { echo "REFUSED there is no $cfg"; exit 1; }
old=$(mktemp -d) && cp -a /etc/ssh/. "$old/" || { echo "REFUSED no backup could be made"; exit 1; }
restart() {
    u=sshd; systemctl cat ssh >/dev/null 2>&1 && u=ssh
    systemctl reset-failed "$u" ssh.socket >/dev/null 2>&1
    if systemctl is-active --quiet ssh.socket; then systemctl daemon-reload; systemctl restart ssh.socket || return 1; fi
    systemctl restart "$u"
}
back() {
    cat "$old/sshd_config" > "$cfg"
    for f in "$old"/sshd_config.d/*.conf; do [ -f "$f" ] && cat "$f" > "/etc/ssh/sshd_config.d/${f##*/}"; done
    rm -rf "$old"
}
sed -i '/^# from the old server, start$/,/^# from the old server, end$/d' "$cfg"
# sshd listens on every Port it finds
for f in "$cfg" /etc/ssh/sshd_config.d/*.conf; do [ -f "$f" ] && sed -i -E 's/^[[:space:]]*Port[[:space:]=]/#&/I' "$f"; done
rest=$(cat "$cfg"; echo .)
{ printf '# from the old server, start\n%s# from the old server, end\n' "$BLOCK"; printf '%s' "${rest%.}"; } > "$cfg"
mkdir -p /run/sshd
if ! why=$(sshd -t 2>&1); then back; echo "REFUSED $why" | head -n 1; exit 1; fi
if command -v semanage >/dev/null 2>&1; then printf '%s' "$BLOCK" | awk '$1=="Port" {print $2}' | while read -r p; do semanage port -a -t ssh_port_t -p tcp "$p" </dev/null >/dev/null 2>&1; done; fi
if ! restart; then back; restart; echo "REFUSED SSH didn't start with them"; exit 1; fi
echo APPLIED
if read -r -t 60 answer && [ "$answer" = ok ]; then rm -rf "$old"; echo KEPT; else back; restart; echo REVERTED; fi
`

const migrateSSHKeysScript = `umask 077; mkdir -p ~/.ssh; touch ~/.ssh/authorized_keys
[ -z "$(tail -c1 ~/.ssh/authorized_keys)" ] || echo >> ~/.ssh/authorized_keys
while IFS= read -r l; do [ -z "$l" ] || grep -qxF -- "$l" ~/.ssh/authorized_keys || printf '%s\n' "$l" >> ~/.ssh/authorized_keys; done`

// waitFor closes found once the output has the word
type waitFor struct {
	mu    sync.Mutex
	b     bytes.Buffer
	word  string
	found chan struct{}
	once  sync.Once
}

func (w *waitFor) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.b.Write(p)
	if strings.Contains(w.b.String(), w.word) {
		w.once.Do(func() { close(w.found) })
	}
	return len(p), nil
}

// migrateSSHAnswers is swapped in tests
var migrateSSHAnswers = func(host, port string) bool {
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(time.Second) {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 5*time.Second)
		if err != nil {
			continue
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		b := make([]byte, 4)
		n, _ := c.Read(b)
		_ = c.Close()
		if string(b[:n]) == "SSH-" {
			return true
		}
	}
	return false
}

// copySSH is the last step, the password this migration logs in with may not work after it
func (m *migration) copySSH() {
	block, port := migrateSSHBlock(sh.C("sshd", "-T").NoErr().Str())
	if port == "" {
		fmt.Println("[!] SSH settings were not copied, sshd -T doesn't work on this server.")
		return
	}
	fmt.Println("Copying SSH keys and settings ...")
	if keys := conf.Read("/root/.ssh/authorized_keys"); keys != "" {
		if m.ssh(migrateSSHKeysScript).Stdin(strings.TrimRight(keys, "\n")+"\n").Run() != nil {
			fmt.Println("[!] SSH keys were not copied, so the SSH settings stay as they are on " + m.host + ".")
			return
		}
	}
	r, w, err := os.Pipe()
	if err != nil {
		return
	}
	out := &waitFor{word: "APPLIED", found: make(chan struct{})}
	ended := make(chan struct{})
	go func() {
		defer func() { _ = w.Close() }()
		select {
		case <-out.found:
			if migrateSSHAnswers(m.host, port) {
				_, _ = w.WriteString("ok\n")
			}
		case <-ended:
		}
	}()
	// this connection stays open while sshd restarts, so the change can be taken back through it
	_ = m.ssh("BLOCK=" + shellQuote(block) + "\n" + migrateSSHApply).StdinReader(r).Stdout(out).Timeout(3 * time.Minute).Run()
	close(ended)
	_ = r.Close()
	out.mu.Lock()
	got := out.b.String()
	out.mu.Unlock()
	switch {
	case strings.Contains(got, "KEPT"):
		fmt.Printf("[OK] SSH on %s has the settings of this server now and listens on port %s.\n", m.host, port)
		for _, l := range conf.Lines("/etc/ssh/sshd_config") {
			if f := strings.Fields(l); len(f) > 0 && strings.EqualFold(f[0], "Match") {
				fmt.Println("[!] The Match blocks of /etc/ssh/sshd_config were not copied.")
				break
			}
		}
	case strings.Contains(got, "REFUSED"):
		_, why, _ := strings.Cut(got, "REFUSED ")
		fmt.Printf("[!] SSH settings were not copied, the old ones are back on %s: %s\n", m.host, strings.TrimSpace(why))
	default:
		fmt.Printf("[!] SSH settings were not copied, %s didn't answer on port %s with them, so the old ones are back. Open that port in its firewall and set them under Server > SSH.\n", m.host, port)
	}
}
