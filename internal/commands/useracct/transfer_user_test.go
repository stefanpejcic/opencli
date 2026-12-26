package useracct

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// an account moved to a server where its ids are taken gets its own group, not the one of the account that has them
func TestMovedAccountGetsItsOwnGroup(t *testing.T) {
	d := t.TempDir()
	src := d + "/transfer_ana"
	os.Mkdir(src, 0o755)
	w := func(p, s string, m os.FileMode) { os.WriteFile(filepath.Join(d, p), []byte(s), m) }
	w("transfer_ana/passwd.user", "ana:x:1003:1003::/home/ana:/bin/sh\n", 0o600)
	w("passwd", "bob:x:1002:1003::/home/bob:/bin/sh\n", 0o600)
	w("group", "bob:x:1003:\n", 0o600)
	w("getent", "#!/bin/bash\nif [ -n \"$2\" ]; then grep \"^$2:\" "+d+"/$1; else cat "+d+"/$1; fi\n", 0o755)
	w("groupadd", "#!/bin/bash\ngrep -q \":$2:\" "+d+"/group && exit 4\necho \"$3:x:$2:\" >> "+d+"/group\n", 0o755)
	w("useradd", "#!/bin/bash\necho \"${@: -1} $2 $4\" >> "+d+"/made\n", 0o755)
	w("id", "#!/bin/bash\nexit 1\n", 0o755)
	w("usermod", "#!/bin/bash\n", 0o755)
	script := strings.ReplaceAll(bashHeredoc(trCopyUser, map[string]string{"CONTEXT": "ana"}), "/root/", d+"/")
	c := exec.Command("bash", "-s")
	c.Stdin = strings.NewReader(script)
	c.Env = append(os.Environ(), "PATH="+d+":"+os.Getenv("PATH"))
	out, _ := c.CombinedOutput()
	made, _ := os.ReadFile(d + "/made")
	m, _ := os.ReadFile(d + "/ana_uid_map.txt")
	if string(made) != "ana 1004 1004\n" || string(m) != "ana:1003:1004:1004:1003:/home/ana\n" {
		t.Fatalf("made %q, map %q\n%s", made, m, out)
	}
}

// FTP accounts keep working with the account's new id, and a folder that's a link isn't followed
func TestTransferFTP(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("chown needs root")
	}
	d := t.TempDir()
	data := d + "/home/ana/docker-data/volumes/ana_html_data/_data"
	for _, p := range []string{data + "/a.com", d + "/etc/ftp/users/ana", d + "/other", d + "/bin"} {
		os.MkdirAll(p, 0o755)
	}
	os.Symlink(d+"/other", data+"/link")
	list := d + "/etc/ftp/users/ana/users.list"
	os.WriteFile(list, []byte("a@a.com|$6$x$y|/var/www/html/a.com|1003|1003|500\nb@a.com|$6$x$y|/var/www/html/new|1003|1003\nc@a.com|$6$x$y|/var/www/html/link/x|1003|1003\n"), 0o644)
	os.WriteFile(d+"/bin/podman", []byte("#!/bin/bash\necho \"$*\" >> "+d+"/ran\n[ \"$1\" = inspect ] && echo running\n[ \"$3\" = id ] && exit 1\nexit 0\n"), 0o755)
	os.WriteFile(d+"/bin/stat", []byte("#!/bin/bash\necho 1004\n"), 0o755)
	script := bashHeredoc(trFTP, map[string]string{"CONTEXT": "ana"})
	script = strings.ReplaceAll(strings.ReplaceAll(script, "/etc/openpanel/", d+"/etc/"), "/home/", d+"/home/")
	c := exec.Command("bash", "-s")
	c.Stdin = strings.NewReader(script)
	c.Env = append(os.Environ(), "PATH="+d+"/bin:"+os.Getenv("PATH"))
	out, err := c.CombinedOutput()
	got, _ := os.ReadFile(list)
	if err != nil || string(got) != "a@a.com|$6$x$y|/var/www/html/a.com|1004|1004|500\nb@a.com|$6$x$y|/var/www/html/new|1004|1004\nc@a.com|$6$x$y|/var/www/html/link/x|1004|1004\n" {
		t.Errorf("list %q %v\n%s", got, err, out)
	}
	ran, _ := os.ReadFile(d + "/ran")
	if _, err := os.Stat(d + "/other/x"); err == nil || strings.Contains(string(ran), "c@a.com --badname") {
		t.Errorf("the link was followed: %s", ran)
	}
	if !strings.Contains(string(ran), "a@a.com --badname") || !strings.Contains(string(ran), "b@a.com --badname") {
		t.Errorf("accounts are missing: %s", ran)
	}
}
