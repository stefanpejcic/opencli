// Package mailforward sends IMAP and POP3 logins of moved mailboxes to their new server, sending and receiving stay as they were.
package mailforward

import (
	"errors"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

const container = "openadmin_mailserver"

// vars for tests
var (
	Accounts = "/usr/local/mail/openmail/docker-data/dms/config/postfix-accounts.cf"
	wait     = 45 * time.Second
	poll     = time.Second
	// Loaded is what a mailserver's dovecot uses right now, email:hash:... per line
	Loaded = func() string {
		return sh.C("podman", "exec", container, "cat", "/etc/dovecot/userdb").NoErr().Timeout(15 * time.Second).Str()
	}
)

var fieldsRe = regexp.MustCompile(` ?\bproxy=y host=\S+ starttls=any-cert`)

func fields(ip string) string { return "proxy=y host=" + ip + " starttls=any-cert" }

func domainOf(address string) string { return address[strings.LastIndex(address, "@")+1:] }

// setLine changes one email|hash|uid|fields line
func setLine(l, ip string) string {
	f := strings.SplitN(l, "|", 4)
	for len(f) < 4 {
		f = append(f, "")
	}
	f[3] = strings.TrimSpace(fieldsRe.ReplaceAllString(f[3], ""))
	if ip != "" {
		f[3] = strings.TrimSpace(f[3] + " " + fields(ip))
	}
	if ip == "" && f[3] == "" {
		return strings.TrimRight(strings.Join(f[:3], "|"), "|")
	}
	return strings.Join(f, "|")
}

// edit changes the lines pick wants and returns how many
func edit(pick func(address, hash string) bool, ip string) (int, error) {
	defer conf.Lock(Accounts)()
	b, err := os.ReadFile(Accounts)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	lines := strings.Split(string(b), "\n")
	n := 0
	for i, l := range lines {
		f := strings.Split(l, "|")
		if len(f) < 2 || strings.HasPrefix(l, "#") || !pick(f[0], f[1]) || ip == "" && !fieldsRe.MatchString(l) {
			continue
		}
		if s := setLine(l, ip); s != l {
			lines[i] = s
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	return n, conf.WriteFileKeep(Accounts, strings.Join(lines, "\n"), false)
}

// applied waits until dovecot has the change, the mailserver looks at its files every 2 seconds, and returns the logins it's for
func applied(want map[string]bool, ip string) ([]string, bool) {
	for end := time.Now().Add(wait); ; time.Sleep(poll) {
		var names []string
		done := map[string]bool{}
		loaded := Loaded()
		if loaded == "" && ip == "" {
			return nil, true // it isn't running and reads the file when it starts
		}
		for _, l := range strings.Split(loaded, "\n") {
			name, _, _ := strings.Cut(l, ":")
			forwarded := fieldsRe.MatchString(l)
			if ip != "" && !strings.Contains(l, fields(ip)) || ip == "" && forwarded {
				continue
			}
			if want[name] {
				done[name] = true
			} else if ip == "" || !want[owner(l)] { // aliases log in too
				continue
			}
			names = append(names, name)
		}
		if len(done) >= len(want) {
			return names, true
		}
		if time.Now().After(end) {
			return nil, false
		}
	}
}

var homeRe = regexp.MustCompile(`/var/mail/([^/:]+)/([^/:]+)/home`)

// owner is the mailbox a userdb line opens
func owner(l string) string {
	if m := homeRe.FindStringSubmatch(l); m != nil {
		return m[2] + "@" + m[1]
	}
	return ""
}

// a session that's already open stays where it is until it's closed, mail programs come back by themselves
const kick = `while read -r name; do doveadm kick "$name"; doveadm proxy kick "$name"; done >/dev/null 2>&1`

// Reconnect closes the open sessions of these logins
func Reconnect(names []string) {
	sh.C("podman", "exec", "-i", container, "sh", "-c", kick).Stdin(strings.Join(names, "\n") + "\n").Quiet().Timeout(2 * time.Minute).Run()
}

var errNotApplied = errors.New("the mailserver didn't take the change")

// On forwards the domains' mailboxes to the server with this ip, there is its Loaded. A mailbox with another password there stays here.
func On(domains []string, ip, there string) (on, skipped int, err error) {
	if net.ParseIP(ip) == nil || strings.Contains(ip, ":") {
		return 0, 0, errors.New(ip + " isn't an IPv4 address")
	}
	known := map[string]string{}
	for _, l := range strings.Split(there, "\n") {
		if f := strings.SplitN(l, ":", 3); len(f) == 3 && !fieldsRe.MatchString(l) {
			known[f[0]] = f[1]
		}
	}
	want := map[string]bool{}
	_, err = edit(func(address, hash string) bool {
		if !slices.Contains(domains, domainOf(address)) {
			return false
		}
		if known[address] != hash {
			skipped++
			return false
		}
		want[address] = true
		return true
	}, ip)
	if err != nil || len(want) == 0 {
		return 0, skipped, err
	}
	names, ok := applied(want, ip)
	if !ok {
		edit(func(address, _ string) bool { return want[address] }, "")
		return 0, skipped, errNotApplied
	}
	Reconnect(names)
	return len(want), skipped, nil
}

// Off lets the domains' mailboxes be opened here again and returns how many changed
func Off(domains []string) (int, error) {
	want := map[string]bool{}
	n, err := edit(func(address, _ string) bool {
		if slices.Contains(domains, domainOf(address)) {
			want[address] = true
			return true
		}
		return false
	}, "")
	if n == 0 || err != nil {
		return n, err
	}
	names, ok := applied(want, "")
	if !ok {
		return n, errNotApplied
	}
	Reconnect(names)
	return n, nil
}

// Answers tells if a server takes encrypted logins on its IMAP or POP3 port
func Answers(ip, port string) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(ip, port), 10*time.Second)
	if err != nil {
		return false
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(15 * time.Second))
	buf := make([]byte, 2048)
	ask, good := "a STARTTLS\r\n", "a OK"
	if port == "110" {
		ask, good = "STLS\r\n", "+OK"
	}
	if n, err := c.Read(buf); err != nil || n == 0 {
		return false
	}
	c.Write([]byte(ask))
	n, _ := c.Read(buf)
	return strings.HasPrefix(string(buf[:n]), good)
}
