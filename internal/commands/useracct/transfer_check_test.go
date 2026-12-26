package useracct

import (
	"os/exec"
	"strings"
	"testing"
)

const tgb = int64(1) << 30

func TestEvalTransfer(t *testing.T) {
	needs := func() trNeeds {
		return trNeeds{context: "bob", username: "bob", store: "/var/mail/", arch: "x86_64", home: 10 * tgb, mail: 5 * tgb, homeFiles: 100, mailFiles: 50,
			addresses: 2, domains: 1, zones: 1, ftp: 1, cpu: 0.5, ram: tgb, planLimits: "5|1", dstLimits: "5|1", dstDomains: 3}
	}
	target := func() map[string]string {
		return map[string]string{"home": "1 107374182400 85899345920 1000 900", "mail": "1 107374182400 85899345920 1000 900", "store": "/var/mail/", "arch": "x86_64",
			"cpus": "4", "load": "1.0", "ram_total": "8589934592", "ram_free": "6442450944", "podman": "1", "mail_installed": "1", "dns_on": "1",
			"ct_caddy": "running", "ct_openadmin_mailserver": "running", "ct_openpanel_dns": "running", "ct_openadmin_ftp": "running"}
	}
	for name, c := range map[string]struct {
		change      func(*trNeeds, map[string]string)
		block, warn string
	}{
		"all good":       {},
		"home and mail":  {change: func(_ *trNeeds, d map[string]string) { d["home"] = "1 107374182400 12884901888 0 0" }, block: "Not enough disk space"},
		"mail disk":      {change: func(_ *trNeeds, d map[string]string) { d["mail"] = "2 10737418240 1073741824 0 0" }, block: "the account's email"},
		"tight":          {change: func(_ *trNeeds, d map[string]string) { d["home"] = "1 107374182400 21474836480 0 0" }, warn: "% full"},
		"inodes":         {change: func(_ *trNeeds, d map[string]string) { d["home"] = "1 107374182400 85899345920 1000 120" }, block: "inodes"},
		"leftover":       {change: func(_ *trNeeds, d map[string]string) { d["taken"] = "1" }, block: "already exists"},
		"forced":         {change: func(n *trNeeds, d map[string]string) { d["taken"] = "1"; n.force, n.contextOwner = true, "bob" }},
		"someone else's": {change: func(n *trNeeds, d map[string]string) { d["taken"] = "1"; n.force, n.contextOwner = true, "alice" }, block: "belongs to the account alice"},
		"domain":         {change: func(n *trNeeds, _ map[string]string) { n.takenDomains = []string{"a.com"} }, warn: "left out: a.com"},
		"domain live":    {change: func(n *trNeeds, _ map[string]string) { n.takenDomains, n.live = []string{"a.com"}, true }, block: "a.com"},
		"no mail server": {change: func(_ *trNeeds, d map[string]string) {
			delete(d, "ct_openadmin_mailserver")
			delete(d, "mail_installed")
		}, warn: "isn't installed"},
		"caddy down":      {change: func(_ *trNeeds, d map[string]string) { d["ct_caddy"] = "exited" }, warn: "Caddy"},
		"podman down":     {change: func(_ *trNeeds, d map[string]string) { delete(d, "podman") }, block: "Podman"},
		"ram":             {change: func(_ *trNeeds, d map[string]string) { d["ram_free"] = "1073741824" }, warn: "RAM"},
		"cpu":             {change: func(_ *trNeeds, d map[string]string) { d["load"] = "3.8" }, warn: "CPU"},
		"mail store":      {change: func(_ *trNeeds, d map[string]string) { d["store"] = "user_dir" }, warn: "different place"},
		"plan":            {change: func(n *trNeeds, _ map[string]string) { n.dstLimits = "1|1" }, warn: "other limits"},
		"first dns there": {change: func(n *trNeeds, d map[string]string) { n.dstDomains = 0; delete(d, "ct_openpanel_dns") }},
	} {
		n, d := needs(), target()
		if c.change != nil {
			c.change(&n, d)
		}
		b, w := evalTransfer(n, d)
		for _, x := range []struct {
			got  []string
			want string
		}{{b, c.block}, {w, c.warn}} {
			if x.want == "" && len(x.got) > 0 || x.want != "" && (len(x.got) != 1 || !strings.Contains(x.got[0], x.want)) {
				t.Errorf("%s: want %q, got %q", name, x.want, x.got)
			}
		}
	}
}

func TestCheckScriptRuns(t *testing.T) {
	out, err := exec.Command("bash", "-c", "CONTEXT=root\nSRC_STORE=/no/such/dir\n"+trCheck).Output()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(l, "=")
		got[k] = v
	}
	if got["end"] != "1" || got["taken"] != "1" || parseSpace(got["home"]).total == 0 || parseSpace(got["mail"]).total == 0 || got["ram_total"] == "" || got["cpus"] == "" {
		t.Fatalf("got %s", out)
	}
}

func TestAverageStats(t *testing.T) {
	cpu, ram := averageStats(`{"memory":{"used":{"bytes":100}},"cpu":{"usage":{"pct":50,"human":"1.0 cores"}}}
junk
{"memory":{"used":{"bytes":300}},"cpu":{"usage":{"pct":50,"human":"2.0 cores"}}}`)
	if cpu != 1.5 || ram != 200 {
		t.Fatalf("got %v %v", cpu, ram)
	}
}
