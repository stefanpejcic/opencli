// Package domainlock keeps which services of a domain are suspended and locks its email, the website is suspended in its caddy file.
package domainlock

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"opencli/internal/conf"
	"opencli/internal/mailforward"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

const (
	Web  = "web"
	Mail = "mail"
	FTP  = "ftp"
)

// vars for tests
var (
	Dir      = "/etc/openpanel/caddy/suspended_domains/"
	vhosts   = "/etc/openpanel/caddy/domains/"
	sendList = "/usr/local/mail/openmail/docker-data/dms/config/postfix-send-access.cf"
	apply    = func(domains []string) {
		sh.Opencli(append([]string{"email-setup-bg", "domain-lock"}, domains...)...).Quiet().Background()
	}
)

// State is what's suspended besides the website
type State struct {
	Services []string `json:"services"`
	By       string   `json:"by"`
	Reason   string   `json:"reason,omitempty"`
	Comment  string   `json:"comment,omitempty"`
	// app containers stopped with the website, and the account they're in
	Stopped []string `json:"stopped,omitempty"`
	Context string   `json:"context,omitempty"`
	// the whole account is suspended, email is locked without the domain itself being suspended
	Account bool `json:"account,omitempty"`
}

// MailOff tells if email of the domain is locked, by its own or by the account's suspension
func (s State) MailOff() bool { return s.Has(Mail) || s.Account }

func (s State) empty() bool { return len(s.Services)+len(s.Stopped) == 0 && !s.Account }

func (s State) Has(service string) bool { return slices.Contains(s.Services, service) }

func file(domain string) string { return Dir + filepath.Base(domain) + ".json" }

// Read takes a state file, one from an archive can hold anything
func Read(path string) State {
	var s State
	if json.Unmarshal([]byte(conf.Read(path)), &s) != nil {
		return State{}
	}
	s.Services = slices.DeleteFunc(s.Services, func(n string) bool { return n != Mail && n != FTP })
	s.Stopped = slices.DeleteFunc(s.Stopped, func(n string) bool { return !nameRe.MatchString(n) })
	if s.By != "admin" {
		s.By = "user"
	}
	return s
}

var nameRe = rx.New(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// Stopped are the app containers of an account that stay off while their websites are suspended
func Stopped(context string) []string {
	var out []string
	files, _ := filepath.Glob(Dir + "*.json")
	for _, f := range files {
		if s := Read(f); s.Context == context {
			out = append(out, s.Stopped...)
		}
	}
	return out
}

// DropStopped forgets a container for all domains of the account, it's started again
func DropStopped(context, name string) {
	files, _ := filepath.Glob(Dir + "*.json")
	for _, f := range files {
		if s := Read(f); s.Context == context && slices.Contains(s.Stopped, name) {
			s.Stopped = slices.DeleteFunc(s.Stopped, func(n string) bool { return n == name })
			Save(strings.TrimSuffix(filepath.Base(f), ".json"), s)
		}
	}
}

func Load(domain string) State { return Read(file(domain)) }

func Save(domain string, s State) error {
	if s.empty() {
		err := os.Remove(file(domain))
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	os.MkdirAll(Dir, 0o755)
	return conf.WriteTmp(file(domain), append(b, '\n'), 0o644)
}

// a ! after the hash matches no password and dovecot still says it's wrong, in front of it the login fails as a server error
const mark = "!"

// Hash is a mailbox's hash with the lock put on or taken off
func Hash(hash string, lock bool) string {
	hash = strings.TrimRight(hash, mark)
	if lock && hash != "" {
		return hash + mark
	}
	return hash
}

// SetAccountMail locks email of all domains of an account, or opens what isn't suspended for the domain itself
func SetAccountMail(domains []string, lock bool) error {
	var changed []string
	for _, d := range domains {
		s := Load(d)
		if s.Account == lock {
			continue
		}
		s.Account = lock
		if err := Save(d, s); err != nil {
			return err
		}
		changed = append(changed, d)
	}
	if len(changed) == 0 {
		return nil
	}
	err := SetMail(changed...)
	if err != nil && !lock {
		// still marked, the next unsuspend tries again
		for _, d := range changed {
			s := Load(d)
			s.Account = true
			Save(d, s)
		}
	}
	return err
}

// SetMail stops or allows logging in to the domains' mailboxes and sending from them as their saved state says, email still arrives
func SetMail(domains ...string) error {
	off := map[string]bool{}
	for _, d := range domains {
		off[strings.ToLower(d)] = Load(d).MailOff()
	}
	if err := writeSendList(); err != nil {
		return err
	}
	if err := setAliases(off); err != nil {
		return err
	}
	unlock := conf.Lock(mailforward.Accounts)
	defer unlock()
	b, err := os.ReadFile(mailforward.Accounts)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	lines := strings.Split(string(b), "\n")
	for i, l := range lines {
		f := strings.Split(l, "|")
		if lock, ok := off[domainOf(f[0])]; ok && len(f) > 1 {
			f[1] = Hash(f[1], lock)
			lines[i] = setRedirects(strings.Join(f, "|"), lock)
		}
	}
	if err := conf.WriteFileKeep(mailforward.Accounts, strings.Join(lines, "\n"), true); err != nil {
		return err
	}
	unlock()
	apply(domains)
	return nil
}

const (
	listStart = "# domains with suspended email, written by opencli domains-suspend"
	listEnd   = "# end of domains with suspended email"
)

// writeSendList rejects senders of the suspended domains, postfix matches subdomains too so the ones hosted here are let through
func writeSendList() error {
	files, _ := filepath.Glob(Dir + "*.json")
	var block []string
	for _, f := range files {
		d := strings.TrimSuffix(filepath.Base(f), ".json")
		if !Read(f).MailOff() {
			continue
		}
		block = append(block, d+" REJECT")
		subs, _ := filepath.Glob(vhosts + "*." + d + ".conf")
		for _, s := range subs {
			if sub := strings.TrimSuffix(filepath.Base(s), ".conf"); !Load(sub).MailOff() {
				block = append(block, sub+" DUNNO")
			}
		}
	}
	sort.Strings(block)
	block = slices.Compact(block)
	old := conf.Read(sendList)
	var out []string
	in := false
	for _, l := range strings.Split(strings.TrimSuffix(old, "\n"), "\n") {
		switch {
		case l == listStart:
			in = true
		case l == listEnd:
			in = false
		case !in && (l != "" || old != ""):
			out = append(out, l)
		}
	}
	if len(block) > 0 {
		out = append(append(append(out, listStart), block...), listEnd)
	}
	text := strings.Join(out, "\n")
	if text != "" {
		text += "\n"
	}
	if text == old || !conf.IsDir(filepath.Dir(sendList)) {
		return nil
	}
	if !conf.IsFile(sendList) {
		return os.WriteFile(sendList, []byte(text), 0o644)
	}
	return conf.WriteFileKeep(sendList, text, false)
}

var webByAdmin = rx.New(`(?m)^# suspended_by: admin`)

var webSuspended = rx.New(`(?m)^# suspended_by:`)

// WebSuspended tells if a domain shows the suspended page
func WebSuspended(domain string) bool {
	return webSuspended.MatchString(conf.Read(vhosts + filepath.Base(domain) + ".conf"))
}

// ByAdmin tells if an administrator suspended anything of the domain
func ByAdmin(domain string) bool {
	st := Load(domain)
	return len(st.Services) > 0 && st.By == "admin" || webByAdmin.MatchString(conf.Read(vhosts+filepath.Base(domain)+".conf"))
}

// Forget is for a deleted domain
func Forget(domain string) {
	if s := Load(domain); !s.empty() {
		setAliases(map[string]bool{strings.ToLower(domain): false}) // deleting looks for the whole lines
		os.Remove(file(domain))
		writeSendList()
	}
}
