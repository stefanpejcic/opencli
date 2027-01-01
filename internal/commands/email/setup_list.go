package email

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"opencli/internal/podman"
	"opencli/internal/sh"
)

// one doveadm for all mailboxes, "setup email list" starts one for each and needs 20 seconds for 500
const suListCmd = `. /etc/dms-settings 2>/dev/null; cat /tmp/docker-mailserver/postfix-accounts.cf || exit 1; echo "== aliases"; cat /tmp/docker-mailserver/postfix-virtual.cf 2>/dev/null; echo; echo "== quota $ENABLE_QUOTAS"; [ "$ENABLE_QUOTAS" != 1 ] || doveadm -f tab quota get -A 2>/dev/null; exit 0`

// fastEmailList is the output of "setup email list", "" when it can't be made this way
func fastEmailList() string {
	if !podman.CanExec(container) {
		return ""
	}
	out, err := sh.C("podman", "exec", container, "bash", "-c", suListCmd).Timeout(60 * time.Second).NoErr().Raw()
	if err != nil {
		return ""
	}
	return formatEmailList(out)
}

func formatEmailList(raw string) string {
	accounts, rest, ok := strings.Cut(raw, "== aliases\n")
	virtual, quota, ok2 := strings.Cut(rest, "== quota ")
	if !ok || !ok2 {
		return ""
	}
	mode, quota, _ := strings.Cut(quota, "\n")
	used := map[string]string{}
	for _, l := range strings.Split(quota, "\n") {
		// user, quota name, type, value, limit, percent
		if f := strings.Split(l, "\t"); len(f) == 6 && f[2] == "STORAGE" {
			used[strings.ToLower(f[0])] = fmt.Sprintf(" ( %s / %s ) [%s%%]", suKiB(f[3]), suKiB(f[4]), f[5])
		}
	}
	if mode == "1" && len(used) == 0 {
		return ""
	}
	aliases := map[string][]string{}
	for _, l := range strings.Split(virtual, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && !strings.HasPrefix(f[0], "#") {
			for _, to := range strings.Split(strings.Join(f[1:], ","), ",") {
				if to = strings.ToLower(to); to != "" {
					aliases[to] = append(aliases[to], f[0])
				}
			}
		}
	}
	var b strings.Builder
	for _, l := range strings.Split(accounts, "\n") {
		l = strings.TrimSpace(l)
		name, _, ok := strings.Cut(l, "|")
		if !ok || strings.HasPrefix(l, "#") {
			continue
		}
		q := used[strings.ToLower(name)]
		if q == "" && mode == "1" {
			// dovecot doesn't know a new account yet, the same line setup prints for it
			q = " ( 0 / ~ ) [0%]"
		}
		b.WriteString("* " + name + q + "\n")
		if a := aliases[strings.ToLower(name)]; len(a) > 0 {
			b.WriteString("    [ aliases -> " + strings.Join(a, ", ") + " ]\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// suKiB is numfmt --to=iec of a number of KiB, "-" is no limit
func suKiB(v string) string {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return "~"
	}
	if n <= 0 {
		return "0"
	}
	// numfmt rounds away from zero
	units, div := "KMGTP", int64(1)
	i := 0
	for i < len(units)-1 && n >= 1024*div {
		div *= 1024
		i++
	}
	if t := (n*10 + div - 1) / div; t < 100 {
		return fmt.Sprintf("%d.%d%c", t/10, t%10, units[i])
	}
	t := (n + div - 1) / div
	if t >= 1024 && i < len(units)-1 {
		return fmt.Sprintf("1.0%c", units[i+1])
	}
	return fmt.Sprintf("%d%c", t, units[i])
}
