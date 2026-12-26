package domainlock

import (
	"os"
	"strings"

	"opencli/internal/conf"
	"opencli/internal/mailforward"
)

var virtual = "/usr/local/mail/openmail/docker-data/dms/config/postfix-virtual.cf" // a var for tests

const aliasMark = "#suspended "

func domainOf(address string) string {
	return strings.ToLower(address[strings.LastIndex(address, "@")+1:])
}

// aliasLine splits "alias target,target"
func aliasLine(l string) (alias string, targets []string) {
	f := strings.FieldsFunc(l, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' })
	if len(f) < 2 || strings.HasPrefix(f[0], "#") {
		return "", nil
	}
	return f[0], f[1:]
}

// holdAliases keeps only the targets on this server for a domain's aliases, the whole line stays above as a comment
func holdAliases(text, domain string, here func(domain string) bool) string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		alias, targets := aliasLine(l)
		if alias == "" || domainOf(alias) != strings.ToLower(domain) {
			out = append(out, l)
			continue
		}
		var stay []string
		for _, t := range targets {
			if here(domainOf(t)) {
				stay = append(stay, t)
			}
		}
		if len(stay) == len(targets) {
			out = append(out, l)
			continue
		}
		out = append(out, aliasMark+l)
		if len(stay) > 0 {
			out = append(out, alias+" "+strings.Join(stay, ","))
		}
	}
	return strings.Join(out, "\n")
}

// WholeAliases puts the original lines back, for one domain or for all when it's empty
func WholeAliases(text, domain string) string {
	var out []string
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		l, held := strings.CutPrefix(lines[i], aliasMark)
		alias, _ := aliasLine(l)
		if !held || alias == "" || domain != "" && domainOf(alias) != strings.ToLower(domain) {
			out = append(out, lines[i])
			continue
		}
		out = append(out, l)
		if i+1 < len(lines) {
			if next, _ := aliasLine(lines[i+1]); next == alias {
				i++
			}
		}
	}
	return strings.Join(out, "\n")
}

// setAliases stops or allows forwarding from the domains' aliases to other servers
func setAliases(off map[string]bool) error {
	b, err := os.ReadFile(virtual)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	boxes := map[string]bool{}
	for _, l := range conf.Lines(mailforward.Accounts) {
		address, _, _ := strings.Cut(l, "|")
		boxes[domainOf(address)] = true
	}
	text := string(b)
	for domain, lock := range off {
		text = WholeAliases(text, domain)
		if lock {
			text = holdAliases(text, domain, func(d string) bool {
				return boxes[d] || !strings.Contains(d, "/") && conf.IsFile(vhosts+d+".conf")
			})
		}
	}
	return conf.WriteFileKeep(virtual, text, true)
}

// filters of a mailbox can forward too, without this right they keep the message in the mailbox
const noRedirects = "userdb_sieve_max_redirects=0"

func setRedirects(l string, lock bool) string {
	f := strings.SplitN(l, "|", 4)
	if !lock && (len(f) < 4 || !strings.Contains(f[3], noRedirects)) {
		return l
	}
	for len(f) < 4 {
		f = append(f, "")
	}
	f[3] = strings.Join(strings.Fields(strings.ReplaceAll(f[3], noRedirects, "")), " ")
	if lock {
		f[3] = strings.TrimSpace(f[3] + " " + noRedirects)
	}
	if f[3] == "" {
		return strings.TrimRight(strings.Join(f[:3], "|"), "|")
	}
	return strings.Join(f, "|")
}
