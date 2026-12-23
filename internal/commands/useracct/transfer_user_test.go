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
