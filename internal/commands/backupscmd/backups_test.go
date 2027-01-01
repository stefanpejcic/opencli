package backupscmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	v2 "opencli/internal/backupsv2"
	"opencli/internal/cli"
	"opencli/internal/conf"
)

func setup(t *testing.T) {
	tmp := t.TempDir()
	v2.Dir, v2.StateDir, v2.KeysDir, conf.LockDir = tmp+"/v2", tmp+"/state", tmp+"/keys", tmp+"/lock"
	readAccounts = func() ([]account, error) {
		return []account{{"ann", "ann", ""}, {"ben", "ben", "bob"}, {"SUSPENDED_20270101000000_cat", "cat", "bob"}, {"dan", "dan", "eve"}}, nil
	}
}

func TestResellerSeesOnlyOwnAccounts(t *testing.T) {
	setup(t)
	out, err := accountsList([]string{"--reseller=bob"})
	if rows := out.([]accountRow); err != nil || len(rows) != 2 || rows[0].Username != "ben" || rows[0].Source != "none" {
		t.Fatalf("%v %+v", err, out)
	}
	if out, _ := accountsList([]string{"--reseller="}); len(out.([]accountRow)) != 0 {
		t.Error("an empty reseller name lists accounts")
	}
	id := "--snapshot=" + strings.Repeat("a", 64)
	for _, name := range []string{"enable", "disable", "pause", "resume", "run", "cancel", "list", "files", "restore", "download", "delete", "prune", "check", "unlock", "reindex", "stats", "log"} {
		c := cli.Lookup("backups-" + name)
		for _, r := range []string{"--reseller=bob", "--reseller="} {
			for _, u := range []string{"ann", "dan", "nobody"} {
				if code := c.Run([]string{"--account=" + u, r, id, "--type=files", "--json"}); code != 1 {
					t.Errorf("backups-%s let %q work on %s", name, r, u)
				}
				if _, err := pick([]string{"--account=" + u, r}); err == nil || !strings.Contains(err.Error(), "does not exist") {
					t.Errorf("%s %s: %v", u, r, err)
				}
			}
		}
	}
	if a, err := pick([]string{"--account=cat", "--reseller=bob"}); err != nil || a.ctx != "cat" {
		t.Errorf("suspended account: %v", err)
	}
	for _, args := range [][]string{{"--all", "--reseller=bob"}, {"--account=ben", "--reseller=bob"}} {
		if _, err := key(args); err == nil {
			t.Error("a reseller can read keys")
		}
	}
	for _, args := range [][]string{{"import", "--reseller=bob"}, {"get", "--reseller=../admin"}, {"get", "--reseller="}} {
		if _, err := config(args); err == nil {
			t.Errorf("taken: %v", args)
		}
	}
	if _, err := run([]string{"--due", "--reseller=bob"}); err == nil {
		t.Error("a reseller can run everybody's backups")
	}
}

func TestImportOnce(t *testing.T) {
	setup(t)
	tmp := t.TempDir()
	oldEnv, cronFile, usersCore, homes = tmp+"/backup.env", tmp+"/cron", tmp+"/core", tmp+"/home"
	key := "-----BEGIN RSA PRIVATE KEY-----\nYWJj\n-----END RSA PRIVATE KEY-----\n"
	put := func(p, s string) {
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(s), 0o600)
	}
	put(oldEnv, "SSH_HOST_NAME=sftp.example.com\nSSH_USER=bk\nSSH_HOST_PUBLIC_KEY=\"ssh-ed25519 AAAA\"\nSSH_IDENTITY_FILE=/var/www/html/id_rsa\nBACKUP_RETENTION_DAYS=9\n")
	put(cronFile, "0 1 * * 0 root /usr/local/bin/opencli backup && echo\n30 4 * * * root /usr/local/bin/opencli docker-backup && echo x\n")
	for _, u := range []string{"ann", "ben"} {
		put(usersCore+"/"+u+"/admin.backups", "")
		put(homes+"/"+u+"/docker-data/volumes/"+u+"_html_data/_data/id_rsa", key)
	}
	// the shipped file, nobody ever set backups up
	env, _ := os.ReadFile(oldEnv)
	put(oldEnv, "BACKUP_RETENTION_DAYS=-1\nNOTIFICATION_LEVEL=error\n")
	if _, err := config([]string{"import"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := v2.LoadConfig(""); ok {
		t.Error("settings were saved without a destination")
	}
	put(oldEnv, string(env))
	if _, err := config([]string{"import"}); err != nil {
		t.Fatal(err)
	}
	c, ok, err := v2.LoadConfig("")
	if !ok || err != nil || c.Enabled || c.Schedule != "30 4 * * *" || c.Retention.Days != 9 || c.Destination.Values["SSH_IDENTITY"] != key {
		t.Fatalf("%v %v %+v", ok, err, c)
	}
	// the administrator changes them, and the update script runs again with another backup.env
	c.Schedule, c.Enabled = "15 2 * * *", true
	if err := v2.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(v2.Dir + "/admin.json")
	put(oldEnv, "WEBDAV_URL=https://dav.example.com\n")
	if code := cli.Lookup("backups-config").Run([]string{"import", "--json"}); code != 0 {
		t.Errorf("second import: exit %d", code)
	}
	if after, _ := os.ReadFile(v2.Dir + "/admin.json"); string(after) != string(before) {
		t.Errorf("the second import changed the settings: %s", after)
	}
	os.Remove(oldEnv)
	if code := cli.Lookup("backups-config").Run([]string{"import", "--json"}); code != 0 {
		t.Errorf("import without backup.env: exit %d", code)
	}
	// two accounts with their own keys can't both be right
	put(homes+"/ben/docker-data/volumes/ben_html_data/_data/id_rsa", "other PRIVATE KEY")
	if k, err := oldKey("/var/www/html/id_rsa"); err == nil {
		t.Errorf("picked %q", k)
	}
}

func TestDue(t *testing.T) {
	setup(t)
	all, _ := readAccounts()
	now := time.Date(2027, 1, 5, 4, 0, 0, 0, time.Local)
	for _, a := range all {
		v2.SaveEnrolled(a.ctx, v2.Enrolled{Enabled: true, Since: now.Add(-2 * time.Hour)})
	}
	names := func() (out []string) {
		for _, a := range due(all, now) {
			out = append(out, a.name)
		}
		return
	}
	if n := names(); len(n) != 0 {
		t.Errorf("due with no settings: %v", n)
	}
	c := v2.Defaults()
	c.Enabled = true
	c.Destination = v2.Destination{Type: "local", Values: map[string]string{"LOCAL_PATH": "/backup"}}
	if err := v2.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	if n := names(); !slices.Equal(n, []string{"ann", "ben", "dan"}) {
		t.Errorf("due: %v", n)
	}
	v2.SaveEnrolled("ann", v2.Enrolled{Enabled: true, Paused: true})
	v2.SaveEnrolled("ben", v2.Enrolled{Enabled: true, Since: now.Add(-30 * time.Minute)})
	if n := names(); !slices.Equal(n, []string{"dan"}) {
		t.Errorf("paused or not their time yet: %v", n)
	}
	// a run that could not start waits for the next time too
	v2.NoteFailure("dan", errNowhere)
	if n := due(all, time.Now()); len(n) > 0 && n[0].name == "dan" && time.Now().Hour() != 3 {
		t.Errorf("tried again at once: %v", n)
	}
}

func TestOldBackupsStop(t *testing.T) {
	setup(t)
	if v2.TakesOver("ann") {
		t.Error("nothing is set up")
	}
	v2.SaveEnrolled("ann", v2.Enrolled{Enabled: true})
	if v2.TakesOver("ann") {
		t.Error("the old backups stop before the first good new one")
	}
	v2.SaveEnrolled("ann", v2.Enrolled{Enabled: true, OldOff: true})
	if !v2.TakesOver("ann") {
		t.Error("both systems are on")
	}
	if _, err := enroll("disable")([]string{"--account=ann"}); err != nil || v2.TakesOver("ann") {
		t.Errorf("the old backups don't come back: %v", err)
	}
}

func TestOldBackupsStayForPartialOnes(t *testing.T) {
	setup(t)
	c := v2.Defaults()
	c.Destination = v2.Destination{Type: "local", Values: map[string]string{"LOCAL_PATH": "/backup"}}
	try := func(in v2.Include) bool {
		v2.SaveEnrolled("ann", v2.Enrolled{Enabled: true})
		c.Include = in
		j, err := v2.Open("ann", "backup", c, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer j.Close("ok", "")
		switchOld(account{name: "ann", ctx: "ann"}, j)
		return v2.TakesOver("ann")
	}
	all := v2.Defaults().Include
	if !try(all) {
		t.Error("the old backups stay next to complete new ones")
	}
	for i, off := range []func(*v2.Include){func(i *v2.Include) { i.Files = false }, func(i *v2.Include) { i.Databases = false }, func(i *v2.Include) { i.Emails = false },
		func(i *v2.Include) { i.DNS = false }, func(i *v2.Include) { i.Vhosts = false }, func(i *v2.Include) { i.Crons = false }} {
		in := all
		off(&in)
		if try(in) || len(in.Missing()) != 1 {
			t.Errorf("%d: the old backups are off and %v is not saved anywhere", i, in.Missing())
		}
	}
	// nothing at all
	c.Include, c.Enabled = v2.Include{}, true
	if c.Validate() == nil {
		t.Error("backups with nothing in them can be turned on")
	}
	c.Enabled = false
	j, err := v2.Open("ben", "backup", c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res := j.Run(); res.Status != "failed" {
		t.Errorf("an empty backup is %s", res.Status)
	}
	j.Close("failed", "")
}

func TestUserPanelAnswers(t *testing.T) {
	setup(t)
	c := v2.Defaults()
	c.Destination = v2.Destination{Type: "local", Values: map[string]string{"LOCAL_PATH": "/backup"}}
	secret := v2.DestError{Err: errors.New("bk@sftp.example.com: Permission denied")}
	said := func() string {
		r, w, _ := os.Pipe()
		old := os.Stdout
		os.Stdout = w
		answer("backups-list", []string{"--json"}, func([]string) (any, error) { return nil, fmt.Errorf("restore: %w", secret) })
		os.Stdout = old
		w.Close()
		b, _ := io.ReadAll(r)
		return string(b)
	}
	if !strings.Contains(said(), "sftp.example.com") {
		t.Error("the administrator doesn't see the reason")
	}
	j, err := v2.Open("ann", "backup", c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCLI_CALLER", "openpanel")
	if s := said(); strings.Contains(s, "sftp.example.com") {
		t.Errorf("a user sees the destination: %s", s)
	}
	if _, err := cancel([]string{"--account=ann"}); err == nil {
		t.Error("a user stopped the administrator's backup")
	}
	b, _ := status([]string{"--account=ann"})
	if s := fmt.Sprintf("%+v", b); !strings.Contains(s, "Progress:0x") {
		t.Errorf("no progress: %s", s)
	}
	j.Close("ok", "")
}

func TestRestoreArguments(t *testing.T) {
	setup(t)
	for _, k := range []string{"", "vhosts", "emails", "x"} {
		if _, err := kindOf([]string{"--type=" + k}); err == nil {
			t.Errorf("type %q", k)
		}
	}
	if k, _ := kindOf([]string{"--type=vhost"}); k != "vhosts" {
		t.Errorf("vhost is %q", k)
	}
	if got := items([]string{"--item=a", "--item=b c"}); !slices.Equal(got, []string{"a", "b c"}) {
		t.Errorf("%q", got)
	}
}
