// ##############################################################################
// Script Name: internal/commands/domains/transfer_check_test.go
// Description: Tests for domains-transfer --check.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 27.12.2026
// Last Modified: 27.12.2026
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package domains

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func xferWrite(t *testing.T, files map[string]string) {
	t.Helper()
	for p, s := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// xferFixture: ana has example.com with a WordPress, a node app on its subdomain and other.com which stays, bob is empty
func xferFixture(t *testing.T) (ana, bob *xferAccount, dir string) {
	dir = t.TempDir()
	h, e, z, m, d, s, q, st := xferHomes, xferEtc, xferZones, xferMail, xferDisk, xferSigned, xferQuota, xferStore
	t.Cleanup(func() {
		xferHomes, xferEtc, xferZones, xferMail, xferDisk, xferSigned, xferQuota, xferStore = h, e, z, m, d, s, q, st
	})
	xferHomes, xferEtc, xferZones, xferMail = dir+"/home", dir+"/etc", dir+"/zones", dir+"/mail"
	xferDisk = func(string) int64 { return 1 << 40 }
	xferQuota = func(string) int64 { return -1 }
	xferStore = func() string { return dir + "/store/" }
	xferSigned = func(zone string) bool { return zone == "example.com" }
	ana = &xferAccount{name: "ana", ctx: "ana", limits: map[string]int{},
		domains: []xferDomain{{"app.example.com", "/var/www/html/app", "8.4", "2"}, {"example.com", "/var/www/html/example.com", "8.4", "1"}, {"other.com", "/var/www/html/other.com", "8.3", "3"}},
		sites:   []xferSite{{"example.com", "wordpress", "", "1"}, {"app.example.com", "nodejs", "node_app", "2"}, {"other.com", "wordpress", "", "3"}}}
	bob = &xferAccount{name: "bob", ctx: "bob", limits: map[string]int{}}
	html, sql, web := ana.volume("html_data"), ana.volume("mysql_data"), ana.volume("webserver_data")
	compose := "services:\n  apache:\n    image: a\n  php-fpm-8.4:\n    image: p\n"
	xferWrite(t, map[string]string{
		html + "/example.com/wp-config.php": "<?php\n// define('DB_NAME', 'old');\ndefine( 'DB_NAME', 'ana_wp' );\ndefine('DB_USER', \"ana_u\");\ndefine('DB_PASSWORD', 'it\\'s \"p$1\" \\\\ x');\ndefine('DB_HOST', 'mysql');\n",
		html + "/other.com/wp-config.php":   "<?php\ndefine('DB_NAME', 'ana_other');\ndefine('DB_USER', 'ana_o');\ndefine('DB_PASSWORD', 'o');\n",
		html + "/app/index.js":              "x",
		sql + "/ana_wp/wp_posts.ibd":        "0123456789",
		sql + "/ana_other/wp_posts.ibd":     "1",
		sql + "/mysql/user.ibd":             "1",
		web + "/example.com.conf":           "ProxyPass fcgi://php-fpm-8.4:9000\n",
		web + "/app.example.com.conf":       "ProxyPass / http://node_app:3000/\n",
		web + "/other.com.conf":             "ProxyPass fcgi://php-fpm-8.3:9000\n",
		ana.home() + "/.env":                "WEB_SERVER=\"apache\"\nMYSQL_TYPE=mysql\n",
		bob.home() + "/.env":                "WEB_SERVER=\"apache\"\nMYSQL_TYPE=mysql\n",
		ana.home() + "/docker-compose.yml":  compose + "  node_app:\n    image: n\nnetworks:\n  www:\n",
		bob.home() + "/docker-compose.yml":  compose,
		ana.home() + "/crons.ini": "[job-exec \"wp\"]\nschedule = @hourly\ncontainer = php-fpm-8.4\ncommand = php /var/www/html/example.com/wp-cron.php\n\n" +
			"#[job-exec \"node\"]\n#container = node_app\n#command = date\n\n[job-exec \"similar\"]\ncontainer = php-fpm-8.4\ncommand = php /var/www/html/example.community/x.php\n\n" +
			"[job-exec \"other\"]\ncontainer = php-fpm-8.3\ncommand = curl https://other.com/\n",
		ana.home() + "/git/repos.json":                    `[{"name":"theme","target_dir":"/var/www/html/example.com/wp-content"},{"name":"x","target_dir":"/var/www/html/other.com"}]`,
		dir + "/etc/caddy/domains/example.com.conf":       "example.com {\n  redir https://new.example/{uri}\n  import ratelimit_ip x\n  SecRuleEngine On\n}\n",
		dir + "/etc/caddy/domains/app.example.com.conf":   "app.example.com {\n  import ratelimit app.example.com\n  SecRuleEngine Off\n}\n",
		dir + "/zones/example.com.zone":                   "home 300 IN A 1.2.3.4 ; webcall=abc updated=x\n",
		dir + "/mail/postfix-accounts.cf":                 "info@example.com|h|1\nsales@app.example.com|h|1\nme@other.com|h|1\nx@notexample.com|h|1\n",
		dir + "/mail/postfix-virtual.cf":                  "hello@example.com info@example.com\nhi@other.com me@other.com\n",
		dir + "/mail/postfix-regex.cf":                    "/*@example.com/ info@example.com\n",
		dir + "/mail/opendkim/keys/example.com/mail.priv": "k",
		dir + "/etc/ftp/users/ana/users.list":             "dev@example.com|h|/var/www/html/example.com|1|1|\nme@other.com|h|/var/www/html/other.com|1|1|\n",
	})
	return ana, bob, dir
}

func xferDetails(p *xferPlan, key string) string {
	for _, it := range p.items {
		if it.key == key {
			return strings.Join(it.details, " | ")
		}
	}
	return ""
}

func TestTransferPlanListsWhatMoves(t *testing.T) {
	ana, bob, _ := xferFixture(t)
	p := planTransfer("example.com", ana, bob, false)
	for key, want := range map[string]string{
		"domains":       "app.example.com | example.com",
		"websites":      "example.com (wordpress) | app.example.com (nodejs)",
		"databases":     "ana_wp (10 B, user ana_u)",
		"php":           "8.4",
		"vhosts":        "app.example.com | example.com",
		"containers":    "node_app",
		"crons":         "wp | node",
		"dns":           "example.com, 1 Dynamic DNS, DNSSEC",
		"emails":        "info@example.com | sales@app.example.com",
		"aliases":       "hello@example.com",
		"mail_settings": "default address of example.com | DKIM key of example.com",
		"ftp":           "dev@example.com",
		"proxy":         "app.example.com: SSL, access log | example.com: redirect to https://new.example/, WAF on, custom rate limit, SSL, access log",
	} {
		if got := xferDetails(p, key); got != want {
			t.Errorf("%s:\n got %s\nwant %s", key, got, want)
		}
	}
	if !strings.Contains(xferDetails(p, "files"), "/var/www/html/app (1 B, 1 files)") {
		t.Errorf("files: %s", xferDetails(p, "files"))
	}
	if len(p.blockers) != 0 {
		t.Errorf("blockers: %q", p.blockers)
	}
	if d := p.dbs[0]; d.pass != `it's "p$1" \ x` || d.host != "mysql" {
		t.Errorf("password %q host %q", d.pass, d.host)
	}
	if s := strings.Join(p.warnings, "\n"); !strings.Contains(s, "Git repositories don't move") || !strings.Contains(s, "theme") {
		t.Errorf("warnings: %s", s)
	}
	// nothing of other.com may show up anywhere
	if s := p.json(); strings.Contains(s, "other") {
		t.Errorf("other.com stays: %s", s)
	}
	var out struct {
		Possible bool `json:"possible"`
		Items    []struct {
			Key     string   `json:"key"`
			Count   int      `json:"count"`
			Details []string `json:"details"`
		} `json:"items"`
		Blockers []string `json:"blockers"`
	}
	if err := json.Unmarshal([]byte(p.json()), &out); err != nil || !out.Possible || len(out.Items) != len(p.items) || out.Blockers == nil {
		t.Errorf("%v %+v", err, out)
	}
}

func TestTransferPlanBlockers(t *testing.T) {
	has := func(t *testing.T, list []string, want string) {
		t.Helper()
		if !strings.Contains(strings.Join(list, "\n"), want) {
			t.Errorf("no %q in %q", want, list)
		}
	}
	t.Run("same user", func(t *testing.T) {
		ana, _, _ := xferFixture(t)
		has(t, planTransfer("example.com", ana, ana, false).blockers, "already belongs to ana")
	})
	t.Run("suspended and limits", func(t *testing.T) {
		ana, bob, _ := xferFixture(t)
		bob.suspended = true
		bob.domains = []xferDomain{{"bob.com", "/var/www/html/bob.com", "8.4", "9"}}
		bob.limits = map[string]int{"domains": 1, "websites": 1, "emails": 1, "ftp": 1, "databases": 1}
		b := planTransfer("example.com", ana, bob, false).blockers
		has(t, b, "bob is suspended")
		has(t, b, "allows 1 domains, it has 1 and 1 would be added")
		has(t, b, "allows 1 websites")
		has(t, b, "allows 1 emails")
		if s := strings.Join(b, " "); strings.Contains(s, " ftp") || strings.Contains(s, " databases") {
			t.Errorf("one of each fits: %s", s)
		}
	})
	t.Run("files and disk", func(t *testing.T) {
		ana, bob, _ := xferFixture(t)
		xferWrite(t, map[string]string{bob.volume("html_data") + "/example.com/index.html": "x"})
		xferDisk = func(string) int64 { return 5 }
		b := planTransfer("example.com", ana, bob, false).blockers
		has(t, b, "bob already has files in /var/www/html/example.com")
		has(t, b, "Not enough disk space")
	})
	t.Run("subdomain alone", func(t *testing.T) {
		ana, bob, _ := xferFixture(t)
		has(t, planTransfer("app.example.com", ana, bob, false).blockers, "is a subdomain of example.com")
		p := planTransfer("app.example.com", ana, bob, true)
		has(t, p.warnings, "only ana can edit them")
		if len(p.blockers) != 0 || xferDetails(p, "domains") != "app.example.com" || xferDetails(p, "databases") != "" {
			t.Errorf("%q %+v", p.blockers, p.items)
		}
	})
	t.Run("containers and postgres", func(t *testing.T) {
		ana, bob, _ := xferFixture(t)
		xferWrite(t, map[string]string{
			bob.home() + "/.env":                          "WEB_SERVER=nginx\n",
			bob.home() + "/docker-compose.yml":            "services:\n  node_app:\n    image: n\n",
			ana.home() + "/docker-compose.yml":            "services:\n  node_app:\n    image: n\n    volumes:\n      - ./:/all\n",
			ana.volume("html_data") + "/example.com/x":    "",
			ana.volume("html_data") + "/example.com/.env": "DB_CONNECTION=pgsql\nDB_DATABASE=pg\n",
		})
		os.Remove(ana.volume("html_data") + "/example.com/wp-config.php")
		b := planTransfer("example.com", ana, bob, false).blockers
		has(t, b, "have different webservers")
		has(t, b, "already has a container named node_app")
		has(t, b, "it stores data in ./")
		has(t, b, "PostgreSQL database pg")
	})
	t.Run("quota and mail in homes", func(t *testing.T) {
		ana, bob, _ := xferFixture(t)
		xferQuota = func(string) int64 { return 3 }
		xferStore = func() string { return "user_dir" }
		b := planTransfer("example.com", ana, bob, false).blockers
		has(t, b, "The disk limit of bob leaves 3 B")
		has(t, b, "Emails are stored in the home folders")
	})
	t.Run("whole web root", func(t *testing.T) {
		ana, bob, _ := xferFixture(t)
		ana.domains[1].docroot = "/var/www/html"
		has(t, planTransfer("example.com", ana, bob, false).blockers, "only a folder inside /var/www/html can move")
	})
}

func TestXferRedirect(t *testing.T) {
	for line, want := range map[string]string{"redir https://a.com": "https://a.com", "    redir @op_redir_bare https://a.com/x{uri} 301": "https://a.com/x{uri}", "import /etc/openpanel/caddy/redirects.conf": ""} {
		got := ""
		if m := xferRedirRe.FindStringSubmatch(line); m != nil {
			got = m[1]
		}
		if got != want {
			t.Errorf("%q: %q", line, got)
		}
	}
}

func TestTransferPlanSamePort(t *testing.T) {
	ana, bob, dir := xferFixture(t)
	ports := "WEB_SERVER=\"apache\"\nMYSQL_TYPE=mysql\nHTTP_PORT=\"127.0.0.1:%s:80\"\nHTTPS_PORT=\"127.0.0.1:%s:443\"\n"
	xferWrite(t, map[string]string{ana.home() + "/.env": fmt.Sprintf(ports, "1", "2"), bob.home() + "/.env": fmt.Sprintf(ports, "3", "4"), dir + "/home/eve/.env": fmt.Sprintf(ports, "5", "6")})
	if p := planTransfer("example.com", ana, bob, false); strings.Contains(strings.Join(p.blockers, " "), "same port") {
		t.Errorf("%q", p.blockers)
	}
	xferWrite(t, map[string]string{dir + "/home/eve/.env": fmt.Sprintf(ports, "3", "6")})
	if p := planTransfer("example.com", ana, bob, false); !strings.Contains(strings.Join(p.blockers, " "), "bob and eve have the same port") {
		t.Errorf("%q", p.blockers)
	}
}

func TestTransferPlanWarnings(t *testing.T) {
	ana, bob, dir := xferFixture(t)
	xferWrite(t, map[string]string{
		bob.volume("mysql_data") + "/ana_wp/x.ibd":                 "1",
		ana.volume("html_data") + "/other.com/wp-config.php":       "<?php\ndefine('DB_NAME', 'ana_wp');\ndefine('DB_USER', 'ana_u');\ndefine('DB_PASSWORD', 'x');\n",
		bob.home() + "/.env":                                       "WEB_SERVER=apache\nMYSQL_TYPE=mariadb\n",
		bob.home() + "/docker-compose.yml":                         "services:\n  apache:\n    image: a\n",
		ana.home() + "/php.ini/8.4.ini":                            "memory_limit = 512M\npost_max_size = 64M\n",
		bob.home() + "/php.ini/8.4.ini":                            "memory_limit = 128M\npost_max_size = 64M\n",
		dir + "/etc/openpanel/core/users/ana/ip.json":              `{"ip":"203.0.113.9"}`,
		dir + "/etc/ftp/users/ana/users.list":                      "dev@example.com|h|/var/www/html/shared|1|1|\n",
		ana.volume("webserver_data") + "/other.com.conf.suspended": "ProxyPass / http://node_app:3000/\n",
	})
	all := strings.Join(planTransfer("example.com", ana, bob, false).warnings, "\n")
	for _, want := range []string{
		"already has a database named ana_wp",
		"ana_wp is also used by /var/www/html/other.com",
		"ana runs mysql and bob runs mariadb",
		"memory_limit 128M (now 512M)",
		"node_app is also used by other.com",
		"changes from 203.0.113.9 to the shared one",
		"dev@example.com opens /var/www/html/shared",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in\n%s", want, all)
		}
	}
	if strings.Contains(all, "post_max_size") {
		t.Error("post_max_size is the same")
	}
}

func TestFindDatabase(t *testing.T) {
	ana, _, dir := xferFixture(t)
	html := ana.volume("html_data")
	xferWrite(t, map[string]string{
		html + "/joomla/configuration.php":          "<?php\nclass JConfig {\n\tpublic $dbtype = 'mysqli';\n\tpublic $user = 'u1';\n\tpublic $db = 'd1';\n}\n",
		html + "/drupal/sites/default/settings.php": "<?php\n/**\n *   'database' => 'databasename',\n */\n$databases['default']['default'] = array (\n  'database' => 'd2',\n  'username' => 'u2',\n  'driver' => 'mysql',\n);\n",
		html + "/laravel/.env":                      "APP=x\n#DB_DATABASE=no\nDB_CONNECTION=pgsql\nDB_DATABASE=\"d3\"\nDB_USERNAME=u3\n",
		html + "/moodle/config.php":                 "<?php\n$CFG->dbtype    = 'mariadb';\n$CFG->dbname    = 'd4';\n$CFG->dbuser    = 'u4';\n",
		html + "/up/wp-config.php":                  "<?php\ndefine('DB_NAME', 'd5');\n",
		html + "/up/public/wp-settings.php":         "<?php\n",
		html + "/presta/app/config/parameters.php":  "<?php return array (\n  'parameters' => array (\n    'database_name' => 'd6',\n    'database_user' => 'u6',\n",
		html + "/none/index.php":                    "<?php\n",
		dir + "/secret/wp-config.php":               "<?php\ndefine('DB_NAME', 'leak');\n",
	})
	os.Symlink(dir+"/secret", html+"/evil")
	for sub, want := range map[string]string{"joomla": "d1 u1", "drupal": "d2 u2", "laravel": "d3 u3 pg", "moodle": "d4 u4", "up/public": "d5 ", "presta": "d6 u6", "none": " ", "evil": " ", "../../../secret": " "} {
		d, pg := ana.findDatabase(xferWebRoot + "/" + sub)
		if d == nil {
			d = &xferDB{}
		}
		got := d.name + " " + d.user
		if pg {
			got += " pg"
		}
		if got != want {
			t.Errorf("%s: got %q want %q", sub, got, want)
		}
	}
}

func TestXferMentions(t *testing.T) {
	for c, want := range map[string]bool{
		"curl https://example.com/cron": true, "wget -q example.com": true, "cd /srv/example.com && x": true, "echo example.com.": true,
		"curl https://blog.example.com/": false, "php /var/www/html/myexample.com/a.php": false, "ls example.community": false, "ls example.com-old": false, "curl example.com.rs": false,
	} {
		if got := xferMentions(c, "example.com"); got != want {
			t.Errorf("%q: %v", c, got)
		}
	}
}
