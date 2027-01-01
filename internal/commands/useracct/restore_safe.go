package useracct

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/rx"
	"opencli/internal/tenantfs"
	"opencli/internal/text"
)

// an archive can come from a reseller or from an account's own backup, so nothing in it may name a place, an id or another account here

var (
	restoreContainerRe = rx.New(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	restoreMailHashRe  = rx.New(`^(\{[A-Za-z0-9.-]+\})?[A-Za-z0-9./$=+,_-]+!*$`)
	restoreQuotaRe     = rx.New(`^[0-9]+$`)
	restoreMailDest    = `[A-Za-z0-9._%+=-]+@[A-Za-z0-9.-]+`

	// what may follow the address, dovecot and postfix take more than a value there
	restoreMailVals = map[string]*rx.Regexp{
		"postfix-regex":          rx.New(`^/\S+/[ \t]+` + restoreMailDest + `([, \t]+` + restoreMailDest + `)*[ \t]*$`),
		"postfix-virtual":        rx.New(`^[^ \t|]+[ \t]+` + restoreMailDest + `([, \t]+` + restoreMailDest + `)*[ \t]*$`),
		"dovecot-quotas":         rx.New(`^[^ \t:|]+:[0-9]+[KkMmGgTt]?[Bb]?$`),
		"postfix-receive-access": rx.New(`^[^ \t|]+[ \t]+REJECT[ \t]*$`),
		"postfix-send-access":    rx.New(`^[^ \t|]+[ \t]+REJECT[ \t]*$`),
	}
)

// restoreFTPLine is a users.list line, the FTP server creates its users from it with these ids and it sees every home
func restoreFTPLine(user, hash, dir, gid, quota string) string {
	l := user + "|" + hash + "|" + dir + "|" + gid + "|" + gid
	if restoreQuotaRe.MatchString(quota) {
		l += "|" + quota
	}
	return l
}

// restoreSiteOK wants a site of the domain and plain names, the panel uses these in commands of the account
func restoreSiteOK(name, domain string, path, container, typ sqlVal) bool {
	if domain == "" || (name != domain && !strings.HasPrefix(name, domain+"/")) || strings.Contains(name, "..") {
		return false
	}
	for _, v := range []string{name, path.s, container.s, typ.s} {
		if strings.ContainsAny(v, "\x00\r\n`$\"'\\;|&<>") {
			return false
		}
	}
	return !strings.Contains(path.s, "..") && !strings.HasPrefix(path.s, "-") &&
		(container.null || container.s == "" || container.s == "NULL" || restoreContainerRe.MatchString(container.s))
}

// checkContextFree stops a restore whose system user is another account's or the server's own
func (r *restoreJob) checkContextFree() {
	if msg := contextConflict(contextState{
		username: r.username, context: r.context, force: r.force, reseller: r.resellerName != "",
		owner:   restoreQ("SELECT username FROM users WHERE server='" + db.Escape(r.context) + "' LIMIT 1;"),
		current: restoreQ("SELECT server FROM users WHERE username='" + db.Escape(r.username) + "' LIMIT 1;"),
		uid:     sysUID(r.context), home: conf.Exists("/home/" + r.context),
	}); msg != "" {
		r.die(msg)
	}
}

type contextState struct {
	username, context, owner, current, uid string
	home, force, reseller                  bool
}

func contextConflict(c contextState) string {
	switch {
	case c.owner != "" && c.owner != c.username:
		return "System user '" + c.context + "' belongs to another account on this server, restore with --new-username=NAME."
	case c.current != "" && c.current != c.context:
		return "Account '" + c.username + "' on this server uses system user '" + c.current + "', restore with --new-username=NAME."
	case c.uid != "" && text.Atoi(c.uid) < 1000:
		return "'" + c.context + "' is a system user of this server, restore with --new-username=NAME."
	case c.owner == "" && (c.uid != "" || c.home) && (!c.force || c.reseller):
		return "System user or home folder '" + c.context + "' already exists on this server and isn't an account's, restore with --new-username=NAME."
	}
	return ""
}

// dedicatedIPOK is true for an address of this server that no other account has, it's written into Caddy files
func (r *restoreJob) dedicatedIPOK(file string) bool {
	ip := ipJSONFile(file)
	if r.resellerName != "" || net.ParseIP(ip) == nil {
		return false
	}
	files, _ := filepath.Glob(conf.UsersDir + "/*/ip.json")
	for _, f := range files {
		if filepath.Base(filepath.Dir(f)) != r.username && ipJSONFile(f) == ip {
			return false
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(net.ParseIP(ip)) {
			return true
		}
	}
	return false
}

func ipJSONFile(file string) string {
	ip, _ := jqRaw(file, "ip", "")
	return ip
}

// cleanRestoredHome removes sockets, podman state of the old server and mariadb's tc log, through a handle on the home so a link in it can't lead out
func cleanRestoredHome(home, ctx string) {
	st, err := os.Lstat(home)
	if err != nil || !st.IsDir() {
		return
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return
	}
	defer root.Close()
	// so containers can later start without permission issues
	for _, pat := range []string{"sockets/*/*.sock", "sockets/*/*.pid"} {
		ms, _ := fs.Glob(root.FS(), pat)
		for _, f := range ms {
			if st, err := root.Lstat(f); err == nil && !st.IsDir() {
				root.Remove(f)
			}
		}
	}
	// MARIADB ERROR: Bad magic header in tc log
	root.Remove("docker-data/volumes/" + ctx + "_mysql_data/_data/tc.log")
	// containers get recreated from the volumes, the rest points at image layers of the source server
	if ents, err := fs.ReadDir(root.FS(), "docker-data"); err == nil {
		for _, e := range ents {
			if e.Name() != "volumes" {
				root.RemoveAll("docker-data/" + e.Name())
			}
		}
	}
}

// renameRestoredHome changes the account name in the files podman and the panel read, volumes have it in their names too
func renameRestoredHome(home, from, to string) error {
	root, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	var errs []error
	vols := "docker-data/volumes"
	ents, _ := fs.ReadDir(root.FS(), vols)
	for _, e := range ents {
		if n, ok := strings.CutPrefix(e.Name(), from+"_"); ok {
			errs = append(errs, root.Rename(vols+"/"+e.Name(), vols+"/"+to+"_"+n))
		}
	}
	old, dir := "/home/"+from+"/", "/home/"+to+"/"
	edit := func(name string, fn func(string) string) {
		st, err := root.Lstat(name)
		if err != nil || !st.Mode().IsRegular() {
			return
		}
		b, err := root.ReadFile(name)
		if err == nil {
			// written in place, the owner stays
			err = root.WriteFile(name, []byte(fn(string(b))), st.Mode().Perm())
		}
		errs = append(errs, err)
	}
	edit(".config/containers/storage.conf", func(s string) string { return strings.ReplaceAll(s, old, dir) })
	edit(".env", func(s string) string {
		for _, k := range []string{"USERNAME", "CONTEXT"} {
			s = strings.ReplaceAll("\n"+s, "\n"+k+`="`+from+`"`, "\n"+k+`="`+to+`"`)[1:]
		}
		return s
	})
	if l, err := root.Readlink("files"); err == nil && strings.HasPrefix(l, old) {
		st, _ := root.Lstat("files")
		sys := st.Sys().(*syscall.Stat_t)
		root.Remove("files")
		errs = append(errs, root.Symlink(strings.ReplaceAll(strings.Replace(l, old, dir, 1), "/volumes/"+from+"_", "/volumes/"+to+"_"), "files"),
			root.Lchown("files", int(sys.Uid), int(sys.Gid)))
	}
	return errors.Join(errs...)
}

var homeUIDRe = regexp.MustCompile(`(?m)^USER_ID=.*$`)

// setHomeUID writes the account's user ID on this server to .env, the containers find the account's Podman by it
func setHomeUID(home, uid string) error {
	root, err := os.OpenRoot(home)
	if err != nil || uid == "" {
		return err
	}
	defer root.Close()
	st, err := root.Lstat(".env")
	if err != nil || !st.Mode().IsRegular() {
		return nil
	}
	b, err := root.ReadFile(".env")
	if err != nil {
		return err
	}
	// written in place, the owner stays
	return root.WriteFile(".env", homeUIDRe.ReplaceAll(b, []byte(`USER_ID="`+uid+`"`)), st.Mode().Perm())
}

// restoreReserveKB stays free while an archive is extracted
var restoreReserveKB int64 = 1 << 20

func (r *restoreJob) extract(log *os.File) (full bool, err error) {
	return tarGuarded(r.work, log, "-C", r.work, "--acls", "--xattrs", "--xattrs-exclude=security.*", "--xattrs-exclude=trusted.*", "-xzf", r.archive)
}

// tarGuarded stops tar before it fills the disk or runs it out of inodes, an archive can be far bigger than its header says
func tarGuarded(dir string, log *os.File, args ...string) (full bool, err error) {
	low := func() bool {
		var s syscall.Statfs_t
		if syscall.Statfs(dir, &s) != nil {
			return false
		}
		free := int64(s.Bavail) * s.Bsize / 1024
		return free < restoreReserveKB || (s.Files > 0 && s.Ffree < s.Files/50)
	}
	if low() {
		return true, errors.New("disk full")
	}
	c := exec.Command("tar", args...)
	if log != nil {
		c.Stderr = log
	}
	if err := c.Start(); err != nil {
		return false, err
	}
	var stopped atomic.Bool
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if low() {
					stopped.Store(true)
					c.Process.Kill()
					return
				}
			}
		}
	}()
	err = c.Wait()
	close(done)
	return stopped.Load(), err
}

// restoreExternalMail brings back mailboxes that were in a shared mail folder, only of the domains this restore added and into this server's own mail folder
func (r *restoreJob) restoreExternalMail() {
	archive := r.work + "/mail_external/mail.tar"
	if !restoreRegular(archive) || len(r.domains) == 0 {
		return
	}
	store, _ := conf.Raw(conf.AdminINI, "email_storage_location")
	store = strings.TrimSuffix(text.Xargs(store), "/")
	home := "/home/" + r.context
	if !strings.HasPrefix(store, "/") {
		store = home + "/mail"
		if tenantfs.Mkdir(home, store) != nil {
			r.warn("The mail folder in the home is not a real folder, email from the archive is not restored.")
			return
		}
	}
	r.log("Restoring external mail → " + store + " ...")
	out := r.work + "/mail_external/files"
	if os.Mkdir(out, 0o700) != nil {
		return
	}
	lf, _ := os.OpenFile(r.logFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	full, err := tarGuarded(out, lf, "-C", out, "--numeric-owner", "--acls", "--xattrs", "--xattrs-exclude=security.*", "--xattrs-exclude=trusted.*", "--strip-components=1", "-xf", archive)
	lf.Close()
	if full {
		r.warn("Not enough disk space for the email in the archive, it is not restored.")
		return
	}
	if err != nil {
		r.warn("External mail restore failed.")
	}
	for d := range r.domains {
		src, dst := out+"/"+d, store+"/"+d
		if st, err := os.Lstat(src); err != nil || !st.IsDir() {
			continue
		}
		if _, err := os.Lstat(dst); err == nil && r.resellerName != "" {
			r.warn("A mail folder of '" + d + "' already exists on this server, email from the archive is not restored.")
			continue
		}
		onlyFiles(src)
		os.MkdirAll(store, 0o755)
		if err := cpAContents(src, dst); err != nil {
			r.warn("Email of '" + d + "' could not be restored completely: " + err.Error())
		}
		r.remapIDs(dst)
	}
}

// onlyFiles removes links and special files, the mail server would follow them into other mailboxes
func onlyFiles(dir string) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !d.Type().IsRegular() {
			os.Remove(p)
		}
		return nil
	})
}
