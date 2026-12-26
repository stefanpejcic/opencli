// Package ftplock turns an account's FTP logins off and on without touching their passwords.
package ftplock

import (
	"os"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/domainlock"
	"opencli/internal/sh"
)

// Dir holds a users.list per account, a var for tests
var Dir = "/etc/openpanel/ftp/users/"

// rebuilds the combined list, a var since a test binary would start itself here
var refresh = func() { sh.Opencli("ftp-users").Quiet().Run() }

// a ! in front of the hash matches no password, start_vsftpd.sh puts the same field back when the container is made again
const mark = "!"

// Locked tells if a hash from users.list is turned off
func Locked(hash string) bool { return strings.HasPrefix(hash, mark) }

// Hash is the hash with the lock put on or taken off
func Hash(hash string, lock bool) string {
	hash = strings.TrimLeft(hash, mark)
	if lock {
		return mark + hash
	}
	return hash
}

// stdin has "name hash" lines, usernames and hashes have no spaces; sessions are named "vsftpd: <ip>/<user>: ..."
const apply = `while read -r name hash; do
    usermod -p "$hash" "$name"
    [ "$1" = lock ] || continue
    ps -o pid,args | grep -F "/$name: " | grep "vsftpd:" | grep -v grep | awk '{print $1}' | xargs -r kill 2>/dev/null
done`

// Set locks or unlocks every FTP login of an account and returns how many changed, a suspended domain's logins stay locked
func Set(ctx string, lock bool) (int, error) {
	return set(ctx, lock, func(domain string) bool { return lock || !domainlock.Load(domain).Has(domainlock.FTP) })
}

// SetDomain does it for the logins of one domain
func SetDomain(ctx, name string, lock bool) (int, error) {
	return set(ctx, lock, func(domain string) bool { return strings.EqualFold(domain, name) })
}

// locking also ends their open connections
func set(ctx string, lock bool, pick func(domain string) bool) (int, error) {
	list := Dir + ctx + "/users.list"
	b, err := os.ReadFile(list)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var in strings.Builder
	lines := strings.Split(string(b), "\n")
	n := 0
	for i, l := range lines {
		f := strings.Split(l, "|")
		if len(f) < 2 || f[0] == "" || Locked(f[1]) == lock || !pick(f[0][strings.LastIndex(f[0], "@")+1:]) {
			continue
		}
		f[1] = Hash(f[1], lock)
		lines[i] = strings.Join(f, "|")
		in.WriteString(f[0] + " " + f[1] + "\n")
		n++
	}
	if n == 0 {
		return 0, nil
	}
	if err := conf.WriteFileKeep(list, strings.Join(lines, "\n"), false); err != nil {
		return 0, err
	}
	mode := "unlock"
	if lock {
		mode = "lock"
	}
	// a stopped server reads the list when it starts
	if sh.C("podman", "container", "inspect", "openadmin_ftp", "--format", "{{.State.Running}}").NoErr().Timeout(10*time.Second).Str() == "true" {
		err = sh.C("podman", "exec", "-i", "openadmin_ftp", "sh", "-c", apply, "_", mode).Stdin(in.String()).Quiet().Timeout(time.Minute).Run()
	}
	refresh()
	return n, err
}
