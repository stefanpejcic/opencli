package useracct

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func envFile(mysql, http, https, proxy string) string {
	return "# MYSQL_PORT\nMYSQL_PORT=\"127.0.0.1:" + mysql + ":3306\"\nHTTP_PORT=\"127.0.0.1:" + http + ":80\"\nHTTPS_PORT=\"127.0.0.1:" + https + ":443\"\n#PROXY_HTTP_PORT=\"127.0.0.1:" + proxy + ":80\" \nPGADMIN_PORT=\"8080:80\"\n"
}

func TestMovedAccountGetsFreePorts(t *testing.T) {
	run := func(ana, prev string) (string, string) {
		d := t.TempDir()
		for u, e := range map[string]string{"bob": envFile("40001", "40003", "40004", "40005"), "ana": ana} {
			os.MkdirAll(d+"/"+u, 0o755)
			os.WriteFile(d+"/"+u+"/.env", []byte(e), 0o644)
		}
		if prev != "" {
			os.WriteFile(d+"/openpanel_ports_ana", []byte(prev), 0o644)
		}
		// ss sees this machine's own ports
		os.WriteFile(d+"/ss", []byte("#!/bin/bash\necho 'LISTEN 0 1 127.0.0.1:40009 0.0.0.0:*'\n"), 0o755)
		c := exec.Command("bash", "-s")
		c.Stdin = strings.NewReader("CONTEXT='ana'\n" + strings.Replace(trPorts, "/run/lock/", d+"/", 1))
		c.Env = append(os.Environ(), "TR_HOME="+d, "TR_RUN="+d, "PATH="+d+":"+os.Getenv("PATH"))
		out, err := c.CombinedOutput()
		b, _ := os.ReadFile(d + "/ana/.env")
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return string(out), string(b)
	}
	// 40003 and 40005 are bob's, 40009 is in use by something else, 40006 would be taken by its own https
	out, env := run(envFile("40003", "40005", "40006", "40007"), "")
	if env != envFile("40008", "40010", "40006", "40007") || out != "40003 40008\n40005 40010\n" {
		t.Fatalf("%s%s", out, env)
	}
	if out, env = run(envFile("41001", "41003", "41004", "41005"), ""); out != "" || env != envFile("41001", "41003", "41004", "41005") {
		t.Fatalf("free ports changed: %s%s", out, env)
	}
	// moved again: the ports it has there stay, its site config there already uses them
	if out, env = run(envFile("40003", "40005", "40006", "40007"), envFile("40020", "40021", "40022", "40023")); env != envFile("40020", "40021", "40022", "40023") {
		t.Fatalf("%s%s", out, env)
	}
	// a new port can be another one's old
	cmd := exec.Command("sed", "-E", portSed("40003 40005\n40005 40010\n"))
	cmd.Stdin = strings.NewReader("reverse_proxy http://127.0.0.1:40003 {\nreverse_proxy https://127.0.0.1:40005 {\nx 127.0.0.1:400031\n")
	b, err := cmd.Output()
	if want := "reverse_proxy http://127.0.0.1:40005 {\nreverse_proxy https://127.0.0.1:40010 {\nx 127.0.0.1:400031\n"; err != nil || string(b) != want {
		t.Fatalf("%v %q", err, b)
	}
}

func TestNewAccountPortsAreAboveEveryone(t *testing.T) {
	d := t.TempDir()
	defer func(o string) { addHomes = o }(addHomes)
	addHomes = d
	for u, e := range map[string]string{"old": envFile("40001", "40003", "40004", "40005"), "moved": envFile("33001", "33003", "33004", "33005")} {
		os.MkdirAll(d+"/"+u, 0o755)
		os.WriteFile(d+"/"+u+"/.env", []byte(e), 0o644)
	}
	if p := addFindPorts(); p[0] != "40006" || p[4] != "40010" {
		t.Fatal(p)
	}
}

func TestMovedAccountDatabasePort(t *testing.T) {
	const off, on = "MYSQL_PORT=\"127.0.0.1:41001:3306\"\n", "MYSQL_PORT=\"41001:3306\"\n"
	const hidden, shown = "MYSQL_PUBLISH=\"\"\n", "MYSQL_PUBLISH=\"${MYSQL_PORT}\"\n"
	pg := strings.NewReplacer("MYSQL", "POSTGRES", "3306", "5432", "41001", "41002").Replace
	for name, c := range map[string]struct{ template, env, want string }{
		"same version, off":       {"ports: \"${MYSQL_PUBLISH:-}\"", off + hidden, off + hidden},
		"same version, on":        {"ports: \"${MYSQL_PUBLISH:-}\"", on + shown, on + shown},
		"back from an old server": {"ports: \"${MYSQL_PUBLISH:-}\"", off + shown, off + hidden},
		"to an old server":        {"- \"${MYSQL_PORT}\"", off + hidden, off + shown},
		"account made before":     {"ports: \"${MYSQL_PUBLISH:-}\"", off, off},
	} {
		d := t.TempDir()
		os.MkdirAll(d+"/ana", 0o755)
		os.WriteFile(d+"/ana/.env", []byte(c.env+pg(c.env)), 0o644)
		os.WriteFile(d+"/template", []byte(c.template+pg(c.template)), 0o644)
		os.WriteFile(d+"/ss", []byte("#!/bin/bash\n"), 0o755)
		cmd := exec.Command("bash", "-s")
		cmd.Stdin = strings.NewReader("CONTEXT='ana'\n" + strings.Replace(trPorts, "/run/lock/", d+"/", 1))
		cmd.Env = append(os.Environ(), "TR_HOME="+d, "TR_RUN="+d, "TR_TEMPLATE="+d+"/template", "PATH="+d+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", name, err, out)
		}
		if b, _ := os.ReadFile(d + "/ana/.env"); string(b) != c.want+pg(c.want) {
			t.Errorf("%s: %q, want %q", name, b, c.want+pg(c.want))
		}
	}
}
