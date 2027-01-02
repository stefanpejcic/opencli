package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeMigrate puts stand-ins for podman, ssh and rsync first in PATH, every call ends up in the log
func fakeMigrate(t *testing.T, sshScript string) func() string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\necho \""+name+" $*\" >> "+log+"\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("sshpass", sshScript)
	write("podman", "")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return func() string { b, _ := os.ReadFile(log); return string(b) }
}

func TestMigrateAppliesPlans(t *testing.T) {
	log := fakeMigrate(t, "exit 0\n")
	m := &migration{host: "h", user: "root"}
	m.applyPlans()
	if got := log(); !strings.Contains(got, "plan-apply $id --all") || len(m.errors) != 0 {
		t.Fatalf("%v\n%s", m.errors, got)
	}
}

func TestMigrateReportsLimitsThatFailed(t *testing.T) {
	fakeMigrate(t, "echo '- Memory:     [WARN] Not applied: x'\n")
	m := &migration{host: "h", user: "root"}
	m.applyPlans()
	if len(m.errors) != 1 {
		t.Fatal(m.errors)
	}
}

func TestMigrateReportsDatabaseThatDidNotStart(t *testing.T) {
	fakeMigrate(t, "exit 1\n")
	m := &migration{host: "h", user: "root", databases: map[string][]string{"ana": {"mariadb"}}}
	m.copyDatabases("ana")
	m.copyDatabases("petar")
	if len(m.errors) != 1 || !strings.Contains(m.errors[0], "ana") {
		t.Fatal(m.errors)
	}
}

func TestMigrateTimezoneIsSafe(t *testing.T) {
	for v, want := range map[string]bool{"Europe/Belgrade": true, "Etc/GMT+1": true, "": false, "x; reboot": false} {
		if migrateTimezone.MatchString(v) != want {
			t.Errorf("%q", v)
		}
	}
}

func TestMigrateSSHBlock(t *testing.T) {
	block, port := migrateSSHBlock("port 2222\nport 22\nlistenaddress 1.2.3.4:2222\npermitrootlogin without-password\nallowusers ana\nallowusers petar\nhostkey /etc/ssh/x\nbanner none\n")
	if want := "Port 2222\nPort 22\nPermitRootLogin without-password\nAllowUsers ana\nAllowUsers petar\n"; block != want || port != "2222" {
		t.Fatalf("%q %q", block, port)
	}
}

// sshServer is a folder that stands for /etc/ssh, with sshd and systemctl that only look at it
func sshServer(t *testing.T, systemctl string) (dir string, run func(block, answer string) string) {
	t.Helper()
	dir = t.TempDir()
	bin := t.TempDir()
	put := func(p, body string, mode os.FileMode) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	put(dir+"/sshd_config", "Include "+dir+"/sshd_config.d/*.conf\nPort 22\nPasswordAuthentication yes\n\n", 0o600)
	put(dir+"/sshd_config.d/50-cloud.conf", "port 2022\n", 0o644)
	put(bin+"/sshd", "#!/bin/bash\ngrep -q Bad "+dir+"/sshd_config && { echo 'line 2: Bad option'; exit 1; }\nexit 0\n", 0o755)
	put(bin+"/systemctl", "#!/bin/bash\n"+systemctl+"\nexit 0\n", 0o755)
	script := strings.NewReplacer("/etc/ssh", dir, "mkdir -p /run/sshd", "true", "semanage", "no-semanage").Replace(migrateSSHApply)
	return dir, func(block, answer string) string {
		c := exec.Command("bash", "-c", "BLOCK="+shellQuote(block)+"\n"+script)
		c.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		c.Stdin = strings.NewReader(answer)
		out, _ := c.CombinedOutput()
		return string(out)
	}
}

func readSSH(t *testing.T, dir string) string {
	t.Helper()
	a, err := os.ReadFile(dir + "/sshd_config")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(dir + "/sshd_config.d/50-cloud.conf")
	return string(a) + "|" + string(b)
}

func TestMigrateSSHKeepsSettingsThatWork(t *testing.T) {
	dir, run := sshServer(t, "")
	for range 2 {
		if out := run("Port 2222\nPermitRootLogin no\n", "ok\n"); !strings.Contains(out, "KEPT") {
			t.Fatal(out)
		}
	}
	got := readSSH(t, dir)
	want := "# from the old server, start\nPort 2222\nPermitRootLogin no\n# from the old server, end\nInclude " + dir + "/sshd_config.d/*.conf\n#Port 22\nPasswordAuthentication yes\n\n|#port 2022\n"
	if got != want {
		t.Fatalf("%q\n%q", got, want)
	}
}

func TestMigrateSSHTakesItBack(t *testing.T) {
	for name, c := range map[string]struct{ systemctl, block, answer, says string }{
		"no answer on the new port": {"", "Port 2222\n", "", "REVERTED"},
		"sshd refuses it":           {"", "Port 2222\nBad yes\n", "ok\n", "REFUSED line 2"},
		"ssh doesn't start":         {`[ "$1" = restart ] && exit 1`, "Port 2222\n", "ok\n", "REFUSED SSH didn't start"},
	} {
		dir, run := sshServer(t, c.systemctl)
		before := readSSH(t, dir)
		if out := run(c.block, c.answer); !strings.Contains(out, c.says) || strings.Contains(out, "KEPT") {
			t.Errorf("%s: %s", name, out)
		}
		if got := readSSH(t, dir); got != before {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestMigrateSSHSaysOkOnlyWhenThePortAnswers(t *testing.T) {
	old := migrateSSHAnswers
	t.Cleanup(func() { migrateSSHAnswers = old })
	for _, up := range []bool{true, false} {
		log := fakeMigrate(t, `case "$*" in *APPLIED*) echo APPLIED; read -r a; echo "answer [$a]" >> "${0%/*}/log"; [ "$a" = ok ] && echo KEPT || echo REVERTED;; *) cat >/dev/null;; esac`+"\n")
		bin := strings.SplitN(os.Getenv("PATH"), ":", 2)[0]
		if err := os.WriteFile(bin+"/sshd", []byte("#!/bin/bash\necho port 2222\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		migrateSSHAnswers = func(_, port string) bool { return up && port == "2222" }
		(&migration{host: "h", user: "root"}).copySSH()
		if want := map[bool]string{true: "answer [ok]", false: "answer []"}[up]; !strings.Contains(log(), want) {
			t.Errorf("up %v: %s", up, log())
		}
	}
}

func TestMigrateSSHKeysAreAddedOnce(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(home+"/.ssh", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(home+"/.ssh/authorized_keys", []byte("ssh-rsa A there"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c := exec.Command("bash", "-c", migrateSSHKeysScript)
		c.Env = append(os.Environ(), "HOME="+home)
		c.Stdin = strings.NewReader("ssh-rsa A there\nssh-ed25519 B here\n")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	if b, _ := os.ReadFile(home + "/.ssh/authorized_keys"); string(b) != "ssh-rsa A there\nssh-ed25519 B here\n" {
		t.Fatalf("%q", b)
	}
}

func TestMigrateBans(t *testing.T) {
	got := migrateBans(`[{"decisions":[{"duration":"3h","origin":"cscli","scenario":"manual","scope":"Ip","type":"ban","value":"203.0.113.9"},{"duration":"3h","origin":"CAPI","scope":"Ip","type":"ban","value":"203.0.113.8"},{"duration":"-1s","origin":"crowdsec","scope":"Ip","type":"ban","value":"203.0.113.7"}]}]`)
	if got != `[{"duration":"3h","scope":"Ip","value":"203.0.113.9","reason":"manual","type":"ban"}]` {
		t.Fatal(got)
	}
	for _, empty := range []string{"", "null", "[]", "No active decisions"} {
		if migrateBans(empty) != "" {
			t.Errorf("%q", empty)
		}
	}
}

func TestMigrateIgnoredPaths(t *testing.T) {
	if got := migrateIgnored(`{"items":[{"path":"/home/a b"},{"path":"x"}]}`); len(got) != 1 || got[0] != "/home/a b" {
		t.Fatal(got)
	}
}

func TestMigrateFailedInstallIsNamedAndGoesOn(t *testing.T) {
	fakeMigrate(t, "exit 1\n")
	m := &migration{host: "h", user: "root"}
	if m.install("CrowdSec", "x") || len(m.notes) != 1 || len(m.errors) != 0 {
		t.Fatal(m.notes, m.errors)
	}
}

// the swap tools are stand-ins, have is what swapon shows as "NAME MB" pairs
func TestMigrateSwapSizes(t *testing.T) {
	for name, c := range map[string]struct {
		have, want, file string
		ok               bool
	}{
		"none there":         {"", "4096", "4096M", true},
		"enough already":     {"/dev/vda2 4095", "4096", "", true},
		"zram doesn't count": {"/dev/zram0 9000", "2048", "2048M", true},
		"file is made anew":  {"/swapfile 1024", "4096", "4096M", true},
		"adds to a disk":     {"/dev/vda2 1024", "4096", "3072M", true},
		"no room":            {"", "90000", "", false},
	} {
		bin, root := t.TempDir(), t.TempDir()
		put := func(n, body string) {
			if err := os.WriteFile(bin+"/"+n, []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		f := strings.Fields(c.have + " - 0")
		put("swapon", `[ "$1" = --show=NAME,SIZE ] && [ "`+f[0]+`" != - ] && echo "`+f[0]+` $((`+f[1]+`*1048576))"; exit 0`)
		put("swapoff", "exit 0")
		put("mkswap", "exit 0")
		put("df", "echo Avail; echo 50000")
		put("fallocate", `echo "$2" > `+root+`/size; touch "$3"`)
		if err := os.WriteFile(root+"/fstab", nil, 0o644); err != nil {
			t.Fatal(err)
		}
		script := strings.NewReplacer(`"/swapfile"`, `"/swapfile"`, "/etc/fstab", root+"/fstab", "chmod 600 /swapfile", "chmod 600 "+root+"/swapfile", "rm -f /swapfile", "rm -f "+root+"/swapfile", `"${size}M" /swapfile`, `"${size}M" `+root+"/swapfile").Replace(migrateSwap)
		cmd := exec.Command("bash", "-c", "WANT="+c.want+"\n"+script)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		size, _ := os.ReadFile(root + "/size")
		if (err == nil) != c.ok || strings.TrimSpace(string(size)) != c.file {
			t.Errorf("%s: %v %q %s", name, err, size, out)
		}
	}
}
