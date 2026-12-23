package useracct

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const wafFresh = "http://example.com {\n  route {\n    coraza_waf {\n        directives `\n" +
	"            Include /etc/openpanel/caddy/coraza_rules.conf\n" +
	"            Include /etc/openpanel/caddy/coreruleset/rules/*.conf\n" +
	"            SecRuleEngine On\n" +
	"            SecRuleRemoveById 007\n" +
	"            SecRuleRemoveByTag example\n" +
	"            SecAuditLogFormat json\n" +
	"        `\n    }\n    reverse_proxy http://127.0.0.1:1\n  }\n}\n"

func wafPlugins(t *testing.T, names ...string) {
	t.Helper()
	old := wafPluginsDir
	t.Cleanup(func() { wafPluginsDir = old })
	wafPluginsDir = t.TempDir() + "/"
	for _, n := range names {
		dir := wafPluginsDir + n + "-rule-exclusions-plugin/plugins/"
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, stage := range []string{"config", "before", "after"} {
			if n == "wordpress" && stage == "after" {
				continue
			}
			if err := os.WriteFile(filepath.Join(dir, n+"-rule-exclusions-"+stage+".conf"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestWAFRoundTrip(t *testing.T) {
	wafPlugins(t, "wordpress", "phpmyadmin")
	want := wafSettings{
		mode:     "DetectionOnly",
		level:    `SecAction "id:10100,phase:1,pass,nolog,setvar:tx.blocking_paranoia_level=2,setvar:tx.inbound_anomaly_score_threshold=5,setvar:tx.outbound_anomaly_score_threshold=4"`,
		profiles: []string{"wordpress", "phpmyadmin"},
		rules:    []string{"920350", "941100"},
		tags:     []string{"attack-sqli"},
	}
	out, missing := applyWAF(wafFresh, want, true)
	if len(missing) != 0 {
		t.Errorf("missing %v", missing)
	}
	if got := readWAF(out); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	rules, after := strings.Index(out, "/coreruleset/rules/"), strings.Index(out, "phpmyadmin-rule-exclusions-after.conf")
	if p := strings.Index(out, wafPatchesInclude); p < 0 || p > rules || after < rules {
		t.Errorf("wrong order around the CRS rules:\n%s", out)
	}
	if strings.Count(out, "SecRuleRemoveById") != 1 || !strings.Contains(out, "SecRuleRemoveById 007 920350 941100\n") {
		t.Errorf("rule list is wrong:\n%s", out)
	}
}

func TestWAFDefaultsChangeNothing(t *testing.T) {
	wafPlugins(t)
	if out, _ := applyWAF(wafFresh, readWAF(wafFresh), true); out != wafFresh {
		t.Errorf("changed a default domain:\n%s", out)
	}
	// a suspended placeholder or a broken archive has no directives
	if out, _ := applyWAF(wafFresh, readWAF("example.com {\n  respond ok\n}\n"), true); out != wafFresh {
		t.Error("nothing to restore should change nothing")
	}
}

func TestWAFMode(t *testing.T) {
	off := strings.Replace(wafFresh, "SecRuleEngine On", "SecRuleEngine Off", 1)
	if out, _ := applyWAF(wafFresh, readWAF(off), true); !strings.Contains(out, "SecRuleEngine Off") {
		t.Error("a domain with the firewall off should come back off")
	}
	if out, _ := applyWAF(off, readWAF(wafFresh), false); out != off {
		t.Error("a backup can't turn the WAF on where the server has it off")
	}
	// an account with waf.disabled gets new domains with Off
	for _, mode := range []string{"On", "DetectionOnly"} {
		if out, _ := applyWAF(off, wafSettings{mode: mode}, true); !strings.Contains(out, "SecRuleEngine "+mode+"\n") {
			t.Errorf("a domain with %s should keep it when the account has the WAF off for new domains", mode)
		}
	}
}

func TestWAFMissingPlugin(t *testing.T) {
	wafPlugins(t)
	out, missing := applyWAF(wafFresh, wafSettings{profiles: []string{"drupal"}}, true)
	if !reflect.DeepEqual(missing, []string{"drupal"}) || out != wafFresh {
		t.Errorf("missing %v, an include without its file stops caddy:\n%s", missing, out)
	}
}

func TestWAFIgnoresEverythingElse(t *testing.T) {
	bad := "SecRuleRemoveById 1-999999\nSecRuleEngine On\n" + // outside the directives
		"directives `\n" + strings.Join([]string{
		"Include /etc/shadow",
		"Include /x/evil-rule-exclusions-plugin/plugins/../../../etc/passwd",
		"Include /x/wordpress-rule-exclusions-plugin/plugins/drupal-rule-exclusions-before.conf",
		"SecRule ARGS \"@rx .\" \"id:1,exec:/bin/sh\"",
		"SecAction \"id:10100,phase:1,pass,nolog,exec:/bin/sh\"",
		"SecRuleRemoveById 949110 959100 980130 1-999999 920350` }",
		"SecRuleRemoveByTag \"a`b\" {env.X}",
		"SecRuleEngine Off ` } file_server {",
		"SecAuditLog /etc/cron.d/x",
	}, "\n") + "\n`\n"
	if got := readWAF(bad); !reflect.DeepEqual(got, wafSettings{}) {
		t.Errorf("took %+v from a hostile file", got)
	}
}
