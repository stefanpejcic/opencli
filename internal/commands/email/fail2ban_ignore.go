package email

import (
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

// webmail and user containers reach dovecot/postfix through the public IP, so the mailserver sees them all as the podman gateway
var srvFail2banJail = mailDir + "/docker-data/dms/config/fail2ban-jail.cf"

// srvMailNetworks returns the subnets and gateways of the mailserver container's networks
func srvMailNetworks() (subnets, gateways []string) {
	out := sh.C("podman", "inspect", container, "--format",
		"{{range .NetworkSettings.Networks}}{{.IPAddress}}/{{.IPPrefixLen}} {{.Gateway}}\n{{end}}").NoErr().Str()
	return srvParseNetworks(out)
}

func srvParseNetworks(out string) (subnets, gateways []string) {
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		if _, n, err := net.ParseCIDR(f[0]); err == nil {
			subnets = append(subnets, n.String())
		}
		if len(f) > 1 && net.ParseIP(f[1]) != nil {
			gateways = append(gateways, f[1])
		}
	}
	return
}

// srvMergeIgnoreIP adds cidrs to ignoreip in the [DEFAULT] section, keeping whatever else the admin has in the file
func srvMergeIgnoreIP(content string, cidrs []string) (string, bool) {
	base := []string{"127.0.0.1/8", "::1"}
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	if content == "" {
		lines = nil
	}
	defStart, ignoreAt := -1, -1
	section := ""
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			section = strings.ToUpper(strings.Trim(t, "[]"))
			if section == "DEFAULT" && defStart < 0 {
				defStart = i
			}
			continue
		}
		if section == "DEFAULT" && ignoreAt < 0 {
			if k, _, ok := strings.Cut(t, "="); ok && strings.TrimSpace(k) == "ignoreip" {
				ignoreAt = i
			}
		}
	}

	if ignoreAt >= 0 {
		_, v, _ := strings.Cut(lines[ignoreAt], "=")
		have := strings.Fields(strings.ReplaceAll(v, ",", " "))
		added := false
		for _, c := range cidrs {
			if !srvHasField(have, c) {
				have = append(have, c)
				added = true
			}
		}
		if !added {
			return content, false
		}
		lines[ignoreAt] = "ignoreip = " + strings.Join(have, " ")
		return strings.Join(lines, "\n") + "\n", true
	}

	vals := append([]string{}, base...)
	for _, c := range cidrs {
		if !srvHasField(vals, c) {
			vals = append(vals, c)
		}
	}
	add := []string{"# webmail reaches the mailserver through the podman gateway, banning it locks every webmail login", "ignoreip = " + strings.Join(vals, " ")}
	if defStart >= 0 {
		lines = append(lines[:defStart+1], append(add, lines[defStart+1:]...)...)
	} else {
		lines = append(append([]string{"[DEFAULT]"}, add...), lines...)
	}
	return strings.Join(lines, "\n") + "\n", true
}

func srvHasField(fields []string, v string) bool {
	for _, f := range fields {
		if f == v {
			return true
		}
	}
	return false
}

// srvFail2banIgnore keeps the mailserver networks in fail2ban's ignoreip and lifts any ban already on their gateways
func srvFail2banIgnore(verbose bool) bool {
	subnets, gateways := srvMailNetworks()
	if len(subnets) == 0 {
		if verbose {
			fmt.Println("Mailserver is not running, start it first: opencli email-server start")
		}
		return false
	}
	old := conf.Read(srvFail2banJail)
	merged, changed := srvMergeIgnoreIP(old, subnets)
	if changed {
		os.MkdirAll(mailDir+"/docker-data/dms/config/", 0o755)
		if err := os.WriteFile(srvFail2banJail, []byte(merged), 0o644); err != nil {
			fmt.Println("Error: could not write " + srvFail2banJail + ": " + err.Error())
			return false
		}
		// DMS only copies the file on container start, so put it in place for the running one too
		sh.C("podman", "exec", container, "cp", "/tmp/docker-mailserver/fail2ban-jail.cf", "/etc/fail2ban/jail.d/user-jail.local").Timeout(10 * time.Second).Quiet().Run()
	}
	if sh.C("podman", "exec", container, "test", "-S", "/var/run/fail2ban/fail2ban.sock").Timeout(10 * time.Second).Quiet().OK() {
		if changed {
			sh.C("podman", "exec", container, "fail2ban-client", "reload").Timeout(60 * time.Second).Quiet().Run()
		}
		for _, gw := range gateways {
			sh.C("podman", "exec", container, "fail2ban-client", "unban", gw).Timeout(10 * time.Second).Quiet().Run()
		}
	}
	if verbose {
		fmt.Println("fail2ban ignores: " + strings.Join(subnets, " "))
	}
	return true
}
