package backupsv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"opencli/internal/conf"
)

func webdav(host string) Config {
	c := Defaults()
	c.Enabled = true
	c.Destination = Destination{"webdav", map[string]string{"WEBDAV_URL": "https://" + host, "WEBDAV_USERNAME": "u", "WEBDAV_PASSWORD": "hunter22"}}
	return c
}

func TestResellerLimits(t *testing.T) {
	old := lookupHost
	defer func() { lookupHost = old }()
	lookupHost = func(h string) ([]netip.Addr, error) {
		return map[string][]netip.Addr{
			"good.example.com":  {netip.MustParseAddr("2600::1"), netip.MustParseAddr("8.8.8.8")},
			"inner.example.com": {netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("10.0.0.5")},
		}[h], nil
	}
	reseller := func(c Config) Config { c.reseller = "bob"; return c }
	local := webdav("x")
	local.Destination = Destination{"local", map[string]string{"LOCAL_PATH": "/backup"}}
	if err := local.Validate(); err != nil {
		t.Errorf("admin local: %v", err)
	}
	if reseller(local).Validate() == nil {
		t.Error("reseller may use a local folder")
	}
	for _, p := range []string{"/", "/home/x", "/etc", "/var/lib/openpanel", "relative", "/backup/../etc", "/a:b"} {
		local.Destination.Values["LOCAL_PATH"] = p
		if local.Validate() == nil {
			t.Errorf("local path %s was taken", p)
		}
	}
	if err := reseller(webdav("good.example.com")).Validate(); err != nil {
		t.Error(err)
	}
	if h, _ := reseller(webdav("good.example.com")).pins(); !slices.Equal(h, []string{"good.example.com:8.8.8.8"}) {
		t.Errorf("pins %v", h)
	}
	for _, h := range []string{"inner.example.com", "127.0.0.1", "10.1.2.3", "192.168.1.1", "169.254.169.254", "100.64.0.1", "[::1]", "[fd00::1]", "[::ffff:10.0.0.1]", "missing.example.com", "0.0.0.0"} {
		if reseller(webdav(h)).Validate() == nil {
			t.Errorf("reseller may use %s", h)
		}
		if err := webdav(h).Validate(); err != nil {
			t.Errorf("admin may not use %s: %v", h, err)
		}
	}
	s3 := webdav("x")
	s3.Destination = Destination{"s3", map[string]string{"AWS_S3_BUCKET_NAME": "b", "AWS_ACCESS_KEY_ID": "a", "AWS_SECRET_ACCESS_KEY": "s", "AWS_ENDPOINT": "10.0.0.1:9000"}}
	if s3.Validate() != nil || reseller(s3).Validate() == nil {
		t.Error("private S3 endpoint")
	}
	for name, set := range map[string]func(*Limits){"cpu": func(l *Limits) { l.CPU = "4" }, "memory": func(l *Limits) { l.Memory = "8g" }, "parallel": func(l *Limits) { l.Parallel = 9 }} {
		c := webdav("good.example.com")
		set(&c.Limits)
		if c.Validate() != nil || reseller(c).Validate() == nil {
			t.Errorf("limit %s", name)
		}
	}
	n := webdav("good.example.com")
	n.Notify.URLs = []string{"https://10.0.0.1/hook"}
	if err := reseller(n).send(n.Notify.URLs[0], "a", "b"); err == nil {
		t.Error("a reseller's notification went to a private address")
	}
}

func TestEnrollNew(t *testing.T) {
	Dir = t.TempDir()
	if on, err := EnrollNew("example", ""); on || err != nil {
		t.Errorf("nothing is set up: %v %v", on, err)
	}
	c := webdav("dav.example.com")
	c.Enabled = false
	SaveConfig(c)
	if on, _ := EnrollNew("example", "bob"); on || LoadEnrolled("example").Enabled {
		t.Error("turned on while the settings are off")
	}
	c.Enabled = true
	SaveConfig(c)
	if on, err := EnrollNew("example", "bob"); !on || err != nil || !LoadEnrolled("example").Enabled || !TakesOver("example") {
		t.Errorf("%v %v %+v", on, err, LoadEnrolled("example"))
	}
}

func TestConfigSecrets(t *testing.T) {
	Dir = t.TempDir()
	c := webdav("dav.example.com")
	c.Notify.URLs = []string{"telegram://123:abc@telegram?chats=5"}
	if err := SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(Dir + "/admin.json"); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	saved, ok, err := LoadConfig("")
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	b, _ := json.Marshal(saved.Masked())
	if bytes.Contains(b, []byte("hunter22")) || bytes.Contains(b, []byte("abc")) {
		t.Errorf("a secret got out: %s", b)
	}
	back, err := DecodeConfig(b, "", saved)
	if err != nil || back.Destination.Values["WEBDAV_PASSWORD"] != "hunter22" || back.Notify.URLs[0] != c.Notify.URLs[0] {
		t.Errorf("%v %+v", err, back)
	}
	if _, err := DecodeConfig(b, "", Defaults()); err == nil {
		t.Error("a mask with nothing saved was taken")
	}
	for _, bad := range []string{`{"destination":{"type":"webdav","values":{"RCLONE_CONFIG":"x"}}}`, `{"flags":["--x"]}`, `{"destination":{"type":"webdav","values":{"WEBDAV_URL":"https://a\nb"}}}`, `{"schedule":"every day"}`} {
		if _, err := DecodeConfig([]byte(bad), "", Defaults()); err == nil {
			t.Errorf("taken: %s", bad)
		}
	}
	// the reseller's settings count only while they are on
	r := webdav("8.8.8.8")
	r.reseller = "bob"
	r.Enabled = false
	SaveConfig(r)
	if c, ok, _ := For("bob"); !ok || c.Source() != "admin" {
		t.Errorf("off: %v %v", ok, c.Source())
	}
	r.Enabled = true
	SaveConfig(r)
	if c, _, _ := For("bob"); c.Source() != "reseller" {
		t.Error("the reseller's own settings were not used")
	}
}

func TestSchedule(t *testing.T) {
	at := func(s string) time.Time { v, _ := time.ParseInLocation("2006-01-02 15:04", s, time.Local); return v }
	for _, c := range []struct {
		cron, last, now string
		want            bool
	}{
		{"0 3 * * *", "2027-01-01 03:00", "2027-01-01 23:00", false},
		{"0 3 * * *", "2027-01-01 03:00", "2027-01-02 03:00", true},
		{"0 3 * * *", "2027-01-01 02:00", "2027-01-01 09:00", true},
		{"*/15 * * * *", "2027-01-01 03:01", "2027-01-01 03:14", false},
		{"*/15 * * * *", "2027-01-01 03:01", "2027-01-01 03:15", true},
		{"0 0 * * 7", "2027-01-01 00:00", "2027-01-03 00:00", true},
		{"0 0 13 * 5", "2027-01-02 00:00", "2027-01-08 00:00", true},
		{"59 23 31 2 *", "2026-01-01 00:00", "2027-01-01 00:00", false},
	} {
		s, err := ParseSchedule(c.cron)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Due(at(c.last), at(c.now)); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "5-1 * * * *", "*/0 * * * *", "a * * * *", "* * 0 * *"} {
		if _, err := ParseSchedule(bad); err == nil {
			t.Errorf("taken: %q", bad)
		}
	}
}

func TestFromOld(t *testing.T) {
	c, notes, err := FromOld("WEBDAV_URL=\"https://dav.example.com\"\nWEBDAV_USERNAME=u\nWEBDAV_PASSWORD=p\nBACKUP_RETENTION_DAYS=\"9\"\nBACKUP_EXCLUDE_REGEXP=\"\\.log$\"\n", "0 5 * * *", nil)
	if err != nil || c.Enabled || c.Destination.Type != "webdav" || c.Retention.Days != 9 || c.Schedule != "0 5 * * *" || c.ExcludeRegexp == "" {
		t.Errorf("%v %v %+v", err, notes, c)
	}
	if c, _, _ := FromOld("WEBDAV_URL=https://dav.example.com\n", "59 23 31 2 *", nil); c.Schedule != "0 3 * * *" {
		t.Errorf("the off schedule was taken over: %s", c.Schedule)
	}
}

func TestFromOldWithoutDestination(t *testing.T) {
	c, _, err := FromOld("SSH_PORT=22\nBACKUP_RETENTION_DAYS=5\n", "59 23 31 2 *", nil)
	if err != nil || c.Enabled || c.Destination.Type != "" || c.Retention.Days != 5 {
		t.Errorf("%v %+v", err, c)
	}
}

// engine is an account in a temp folder with a fake podman, calls has every restic command
func engine(t *testing.T) (calls *[]string, home string) {
	tmp := t.TempDir()
	Dir, StateDir, KeysDir = tmp+"/v2", tmp+"/state", tmp+"/keys"
	conf.LockDir = tmp + "/lock"
	dbWait = 0
	bindRoot = tmp + "/run"
	bindMount = func(f *os.File, target string) error {
		real, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
		os.Remove(target)
		if err == nil {
			err = os.Symlink(real, target)
		}
		return err
	}
	unbind = func(string) {}
	homes, zonesDir, caddyDomains = tmp+"/home", tmp+"/zones", tmp+"/caddy"
	home = homes + "/acc"
	for _, d := range []string{zonesDir, caddyDomains, home + "/docker-data/volumes/acc_html_data/_data/example.com", home + "/docker-data/volumes/acc_webserver_data/_data", tmp + "/mail/example.com/info/cur"} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(home+"/docker-data/volumes/acc_html_data/_data/example.com/index.php", []byte("one"), 0o644)
	os.WriteFile(tmp+"/mail/example.com/info/cur/1", []byte("mail"), 0o644)
	mailDir = func(_, d string) string { return tmp + "/mail/" + d }
	domainsOf = func(string) ([]string, error) { return []string{"example.com"}, nil }
	isRunning = func(_, svc string) bool { return svc == "mysql" }
	hasStopped = func(string, string) bool { return false }
	applyConfigs = func(string, string, []string) {}
	dbExec = func(_, _ string, _ io.Reader, w io.Writer, args ...string) error {
		if strings.Contains(strings.Join(args, " "), "SHOW DATABASES") {
			io.WriteString(w, "mysql\nshop\n")
			return nil
		}
		io.WriteString(w, "-- dump\n")
		return nil
	}
	calls = &[]string{}
	runContainer = func(args, env []string, out, _ io.Writer) int {
		i := slices.Index(args, "--cleanup-cache")
		rest := args[i+1:]
		for strings.HasPrefix(rest[0], "--") || !slices.Contains([]string{"backup", "forget", "prune", "check", "snapshots", "ls", "stats", "restore", "init", "unlock", "dump", "diff"}, rest[0]) {
			rest = rest[1:]
		}
		*calls = append(*calls, strings.Join(rest, " "))
		switch rest[0] {
		case "backup":
			io.WriteString(out, `{"message_type":"summary","snapshot_id":"`+strings.Repeat("a", 64)+`"}`+"\n")
		case "snapshots":
			io.WriteString(out, `[{"id":"`+strings.Repeat("a", 64)+`","time":"2027-01-01T03:00:00Z"}]`)
		case "stats":
			io.WriteString(out, `{"total_size":5}`)
		}
		for _, a := range args {
			if strings.Contains(a, "hunter22") {
				t.Errorf("a password is in the arguments: %s", a)
			}
		}
		return 0
	}
	return calls, home
}

func did(calls []string, name string) bool {
	return slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, name) })
}

func TestFailedDumpKeepsOldBackups(t *testing.T) {
	calls, _ := engine(t)
	run := func() Result {
		*calls = nil
		j, err := Open("acc", "backup", webdav("dav.example.com"), nil)
		if err != nil {
			t.Fatal(err)
		}
		j.state.LastPrune = time.Now().AddDate(-1, 0, 0)
		j.state.Target = j.Config.target(j.key.Folder)
		res := j.Run()
		j.Close(res.Status, res.Detail)
		return res
	}
	if res := run(); res.Status != "ok" || !did(*calls, "forget") || !did(*calls, "prune") || !did(*calls, "check") {
		t.Fatalf("good run: %+v %v", res, *calls)
	}
	good := dbExec
	dbExec = func(c, s string, in io.Reader, w io.Writer, args ...string) error {
		if args[0] == "mysqldump" {
			io.WriteString(w, "half")
			return errors.New("table is broken")
		}
		return good(c, s, in, w, args...)
	}
	res := run()
	if res.Status != "failed" || !strings.Contains(res.Detail, "shop") || !did(*calls, "backup") {
		t.Errorf("%+v", res)
	}
	if did(*calls, "forget") || did(*calls, "prune") {
		t.Errorf("old backups were touched after a failed dump: %v", *calls)
	}
	if s := Snapshots("acc"); len(s) != 1 || !s[0].Incomplete {
		t.Errorf("not marked: %+v", s)
	}
	j, _ := Open("acc", "prune", webdav("dav.example.com"), nil)
	if j.Forget() == nil {
		t.Error("a cleanup by hand removed good backups after a failed one")
	}
	j.Close("failed", "")
	if h := History("acc", 10); len(h) != 3 || h[0].Action != "prune" || h[1].Status != "failed" {
		t.Errorf("%+v", h)
	}
	if LoadState("acc").LastError == "" {
		t.Error("no last error")
	}
}

func TestOneJobPerAccount(t *testing.T) {
	engine(t)
	j, err := Open("acc", "backup", webdav("dav.example.com"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open("acc", "restore", webdav("dav.example.com"), nil); !errors.Is(err, ErrBusy) {
		t.Errorf("second job: %v", err)
	}
	if LoadState("acc").Busy() == nil {
		t.Error("not shown as running")
	}
	j.Close("ok", "")
	if LoadState("acc").Busy() != nil {
		t.Error("still shown as running")
	}
}

// snapshot puts an index for one backup on the disk
func snapshot(t *testing.T, list ...Entry) Snapshot {
	j := &Job{Ctx: "acc", Log: &bytes.Buffer{}}
	os.MkdirAll(accountState("acc"), 0o700)
	s := Snapshot{ID: strings.Repeat("a", 64), Types: []string{"files", "vhosts", "dns", "crons"}, Databases: []DBInfo{{"shop", "mysql", 8}}, Mailboxes: []MailInfo{{Name: "info@example.com"}}}
	writeJSON(snapshotsFile("acc"), []Snapshot{s})
	old := runContainer
	runContainer = func(_, _ []string, out, _ io.Writer) int {
		for _, e := range list {
			kind := "file"
			if e.Dir {
				kind = "dir"
			}
			b, _ := json.Marshal(map[string]any{"message_type": "node", "type": kind, "path": "/backup" + e.Path, "size": e.Bytes})
			out.Write(append(b, '\n'))
		}
		return 0
	}
	defer func() { runContainer = old }()
	if err := j.index(s.ID, &Meta{Exclude: []string{"*.log"}, Regexp: `\.tmp$`}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRestoreStaysInTheAccount(t *testing.T) {
	calls, home := engine(t)
	html := home + "/docker-data/volumes/acc_html_data/_data"
	s := snapshot(t, Entry{Path: "/html", Dir: true}, Entry{Path: "/html/example.com", Dir: true}, Entry{Path: "/html/example.com/index.php"}, Entry{Path: "/mysql/shop.sql", Bytes: 8},
		Entry{Path: "/vhosts/example.com.conf", Bytes: 5}, Entry{Path: "/crons.ini", Bytes: 5}, Entry{Path: "/dns/example.com.zone", Bytes: 5})
	open := func() *Job {
		j, err := Open("acc", "restore", webdav("dav.example.com"), nil)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	for _, it := range []string{"/html/../mysql/shop.sql", "/mysql/shop.sql", "html/example.com", "/html/other.com", "/etc/passwd"} {
		j := open()
		if _, err := j.Restore(s, "files", []string{it}, false); err == nil {
			t.Errorf("restored %s", it)
		}
		j.Close("", "")
	}
	for kind, it := range map[string]string{"mailbox": "x@other.com", "dns": "other.com", "vhosts": "../../x", "database": "mysql"} {
		j := open()
		if _, err := j.Restore(s, kind, []string{it}, false); err == nil {
			t.Errorf("restored %s %s", kind, it)
		}
		j.Close("", "")
	}
	// only the website folder is in the container, and not by its path in the home
	os.WriteFile(html+"/example.com/keep.tmp", nil, 0o644)
	*calls = nil
	var mounts []string
	fake := runContainer
	runContainer = func(args, env []string, out, e io.Writer) int {
		for i, a := range args {
			if a == "-v" && strings.Contains(args[i+1], "/backup/") {
				mounts = append(mounts, args[i+1])
			}
		}
		return fake(args, env, out, e)
	}
	j := open()
	if _, err := j.Restore(s, "files", []string{"/html/example.com"}, true); err != nil {
		t.Fatal(err)
	}
	j.Close("", "")
	if len(mounts) != 1 || mounts[0] != bindRoot+"/acc/0:/backup/html" {
		t.Errorf("mounts %v", mounts)
	}
	if c := (*calls)[0]; !strings.Contains(c, "--delete") || !strings.Contains(c, "--exclude=*.log") || !strings.Contains(c, "--exclude=/keep.tmp") {
		t.Errorf("files that were never backed up would be deleted: %s", c)
	}
	// the volume folder itself is a link out of the account
	os.Rename(html, html+"2")
	os.Symlink("/etc", html)
	j = open()
	if _, err := j.Restore(s, "files", nil, false); err == nil {
		t.Error("a linked volume was written to")
	}
	j.Close("", "")

	// config files that are links
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("root"), 0o600)
	os.Symlink(secret, home+"/docker-data/volumes/acc_webserver_data/_data/example.com.conf")
	os.Symlink(secret, home+"/crons.ini")
	os.Symlink(secret, zonesDir+"/example.com.zone")
	for _, kind := range []string{"vhosts", "crons", "dns"} {
		j = open()
		if _, err := j.Restore(s, kind, nil, false); err == nil {
			t.Errorf("%s was written through a link", kind)
		}
		j.Close("", "")
	}
	if b, _ := os.ReadFile(secret); string(b) != "root" {
		t.Errorf("a file outside was changed: %q", b)
	}
}

func TestDatabaseComesBackWhenRestoreFails(t *testing.T) {
	engine(t)
	s := snapshot(t, Entry{Path: "/mysql/shop.sql", Bytes: 8})
	fake := runContainer
	runContainer = func(args, env []string, out, e io.Writer) int {
		if slices.Contains(args, "dump") {
			io.WriteString(out, "new dump")
			return 0
		}
		return fake(args, env, out, e)
	}
	var in []string
	good := dbExec
	dbExec = func(c, svc string, r io.Reader, w io.Writer, args ...string) error {
		if r != nil {
			b, _ := io.ReadAll(r)
			in = append(in, string(b))
			if string(b) == "new dump" {
				return errors.New("syntax error")
			}
		}
		return good(c, svc, r, w, args...)
	}
	j, _ := Open("acc", "restore", webdav("dav.example.com"), nil)
	_, err := j.Restore(s, "database", []string{"shop"}, false)
	j.Close("", "")
	if err == nil || !strings.Contains(err.Error(), "put back") || !slices.Equal(in, []string{"new dump", "-- dump\n"}) {
		t.Errorf("%v %q", err, in)
	}
}

func TestConfigRules(t *testing.T) {
	for z, ok := range map[string]bool{"$TTL 1h\r\n@ IN A 192.0.2.1\n": true, "$INCLUDE /etc/passwd\n": false, "$generate 1-9 a\n": false, "a\rb": false} {
		if _, err := zoneText([]byte(z)); (err == nil) != ok {
			t.Errorf("%q: %v", z, err)
		}
	}
	for c, bad := range map[string]bool{"[job-exec \"a\"]\ncommand = ls": false, "[job-run \"a\"]": true, "[job-local \"a\"]": true, "Image = x": true} {
		if cronForbidden.MatchString(c) != bad {
			t.Errorf("%q", c)
		}
	}
	for _, c := range [][3]string{{"/example.com/cache", "/example.com", "/cache"}, {"/a/b", "/c", ""}, {"*.log", "/c", "*.log"}, {"/*/cache/x", "/example.com", "/cache/x"}, {"/a", "", "/a"}} {
		if got, _ := under(c[0], c[1]); got != c[2] {
			t.Errorf("%v: %q", c, got)
		}
	}
}
