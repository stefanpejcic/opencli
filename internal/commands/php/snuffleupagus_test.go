package php

import (
	"strings"
	"testing"
)

const spCompose = `services:
  php-fpm-8.4:
    image: openpanel/php-fpm:8.4
    volumes:
      - /etc/openpanel/php/ioncube/ioncube_loader_lin_8.4.so:/usr/local/lib/php/extensions/ioncube_loader.so:ro
      - ./www:/var/www/html
    restart: unless-stopped

  php-fpm-8.5:
    image: openpanel/php-fpm:8.5
    restart: unless-stopped

networks:
  www:
`

func TestSnuffleupagusCompose(t *testing.T) {
	lines := strings.Split(spCompose, "\n")
	if m, ok := spModeOf(lines, "8.4"); !ok || m != "off" {
		t.Fatalf("8.4 starts as %q %v", m, ok)
	}
	if _, ok := spModeOf(lines, "7.4"); ok {
		t.Fatal("found a service that isn't there")
	}

	on, err := spSetMode(lines, "8.4", "enforce")
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := spModeOf(on, "8.4"); m != "block" {
		t.Fatalf("8.4 is %q after block", m)
	}
	got := strings.Join(on, "\n")
	if !strings.Contains(got, "      - ./www:/var/www/html\n      - /etc/openpanel/php/snuffleupagus/snuffleupagus_lin_8.4.so:") {
		t.Errorf("mounts not added after the existing ones:\n%s", got)
	}
	if !strings.Contains(got, "      - ./snuffleupagus/8.4:/etc/snuffleupagus:ro\n    restart:") {
		t.Errorf("restart key moved:\n%s", got)
	}

	logMode, _ := spSetMode(on, "8.4", "simulation")
	if m, _ := spModeOf(logMode, "8.4"); m != "log" || strings.Count(strings.Join(logMode, "\n"), "snuffleupagus_lin_8.4") != 1 {
		t.Errorf("switching to log left %q or duplicated mounts", m)
	}

	off, _ := spSetMode(logMode, "8.4", "")
	if strings.Join(off, "\n") != spCompose {
		t.Errorf("off didn't give the original file back:\n%s", strings.Join(off, "\n"))
	}

	// a service with no volumes key gets one
	on85, _ := spSetMode(lines, "8.5", "simulation")
	if m, _ := spModeOf(on85, "8.5"); m != "log" {
		t.Errorf("8.5 without volumes is %q", m)
	}
	if m, _ := spModeOf(on85, "8.4"); m != "off" {
		t.Errorf("8.4 changed along with 8.5: %q", m)
	}
}

func TestSnuffleupagusRuleFunctions(t *testing.T) {
	text := `# sp.disable_function.function("commented").drop();
sp.disable_function.function("system").filename_r("/uploads/").drop();
sp.disable_function.function("system").param("command").value("x").drop();
sp.disable_function.function("PDO::query").drop(); sp.disable_function.function("main>base64_decode").drop();
sp.disable_function.function("include").filename_r("/uploads/").drop();
sp.eval_blacklist.list("system,exec");`
	names, regex := spRuleFunctions(text)
	if regex || strings.Join(names, ",") != "system,PDO::query,base64_decode" {
		t.Fatalf("got %v %v", names, regex)
	}
	if _, regex := spRuleFunctions(`sp.disable_function.function_r("^(a|b)$").drop();`); !regex {
		t.Fatal("function_r not found")
	}
}
