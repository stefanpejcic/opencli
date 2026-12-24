package general

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"opencli/internal/conf"
	"opencli/internal/db"
)

// usageTotals is what the server hosts in plain numbers, no names in it
type usageTotals struct {
	Users      int    `json:"users"`
	Resellers  int    `json:"resellers"`
	Plans      int    `json:"plans"`
	Domains    int    `json:"domains"`
	Websites   int    `json:"websites"`
	MailServer bool   `json:"mail_server"`
	Mailboxes  int    `json:"mailboxes"`
	Cluster    string `json:"cluster"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	CPUCores   int    `json:"cpu_cores"`
	RAMGB      int    `json:"ram_gb"`
	TwoFactor  int    `json:"two_factor"`
	AutoUpdate bool   `json:"auto_update"`
	OwnTheme   bool   `json:"own_theme"`

	SiteTypes map[string]int `json:"site_types"`
	// like wordpress:6.9.1
	AppVersions   map[string]int `json:"app_versions"`
	DomainEndings map[string]int `json:"domain_endings"`
	PHPVersions   map[string]int `json:"php_versions"`
	WebServers    map[string]int `json:"web_servers"`
	Databases     map[string]int `json:"databases"`
	// image tags accounts have set, like redis:8.6-alpine
	Images         map[string]int `json:"images"`
	DomainsPerUser map[string]int `json:"domains_per_user"`
	// how many users use that many modules, rows per user would be profiles of people
	ModulesPerUser map[string]int `json:"modules_per_user"`
}

// vars for tests
var (
	usageMailAccounts = "/usr/local/mail/openmail/docker-data/dms/config/postfix-accounts.cf"
	usageOSRelease    = "/etc/os-release"
	usageMeminfo      = "/proc/meminfo"
	usageClusterState = "/etc/openpanel/openadmin/cluster/cluster.json"
	usageRows         = func(sql string) ([][]string, error) {
		out, err := db.Query(sql)
		return db.Split(out), err
	}
)

var (
	usageSiteTypes  = []string{"wordpress", "websitebuilder", "drupal", "joomla", "opencart", "nextcloud", "prestashop", "matomo", "moodle", "mediawiki", "flarum", "sofawiki", "phpbb", "ojs", "dokuwiki", "tinyphotogallery", "tinyfilemanager", "mautic", "nodejs", "python", "ruby", "java", "dotnet", "n8n", "docker", "static", "php"}
	usageWebServers = []string{"nginx", "apache", "openresty", "openlitespeed", "litespeed"}
	usageDatabases  = []string{"mysql", "mariadb", "percona"}

	usageEndingRe  = regexp.MustCompile(`^(xn--[a-z0-9-]{1,40}|[a-z]{2,24})$`)
	usagePHPRe     = regexp.MustCompile(`^\d\.\d{1,2}$`)
	usageOSRe      = regexp.MustCompile(`^[a-z]{2,20}( \d{1,3}(\.\d{1,3}){0,2})?$`)
	usageRoleRe    = regexp.MustCompile(`"role": *"(master|slave)"`)
	usageEnvLineRe = regexp.MustCompile(`(?m)^(WEB_SERVER|MYSQL_TYPE)=["']?([A-Za-z]+)`)
	usageImageRe   = regexp.MustCompile(`(?m)^(APACHE|ELASTICSEARCH|LITESPEED|MEMCACHED|MONGODB|MYSQL|NGINX|OPENLITESPEED|OPENRESTY|OPENSEARCH|POSTGRES|REDIS|TOR|VALKEY|VARNISH)_VERSION=["']?([^"'\s]+)`)
	usageTagRe     = regexp.MustCompile(`^(latest|stable|alpine|\d+(\.\d+){0,3})(-alpine|-lsphp\d{2})?$`)
	usageAppRe     = regexp.MustCompile(`^\d+(\.\d+){0,3}$`)
)

// knownOr keeps values users can change by hand out of the report
func knownOr(list []string, v string, prefix bool) string {
	v = strings.ToLower(strings.TrimSpace(v))
	for _, k := range list {
		if v == k || (prefix && strings.HasPrefix(v, k)) {
			return k
		}
	}
	return "other"
}

func matchOr(re *regexp.Regexp, v string) string {
	if re.MatchString(v) {
		return v
	}
	return "other"
}

// usageTotalsFor counts what the server has now, homes is user id > folder of the accounts that didn't opt out
func usageTotalsFor(homes map[string]string) (*usageTotals, error) {
	t := &usageTotals{Cluster: "standalone", OS: usageOSName(), Arch: runtime.GOARCH, CPUCores: runtime.NumCPU(), RAMGB: usageRAM(),
		SiteTypes: map[string]int{}, DomainEndings: map[string]int{}, PHPVersions: map[string]int{}, WebServers: map[string]int{}, Databases: map[string]int{}, ModulesPerUser: map[string]int{},
		AppVersions: map[string]int{}, Images: map[string]int{}, DomainsPerUser: map[string]int{},
		AutoUpdate: conf.Get(usageConfig, "autoupdate") == "on", OwnTheme: conf.Unquote(conf.Get(usageConfig, "template")) != ""}
	if m := usageRoleRe.FindStringSubmatch(conf.Read(usageClusterState)); m != nil {
		t.Cluster = m[1]
	}
	counts, err := usageRows("SELECT (SELECT COUNT(*) FROM plans), (SELECT COUNT(DISTINCT owner) FROM users WHERE owner IS NOT NULL AND owner <> ''), (SELECT COUNT(*) FROM users WHERE twofa_enabled = 1)")
	if err != nil {
		return nil, err
	}
	if len(counts) > 0 && len(counts[0]) > 2 {
		t.Plans, t.Resellers, t.TwoFactor = atoi(counts[0][0]), atoi(counts[0][1]), atoi(counts[0][2])
	}
	domains, err := usageRows("SELECT user_id, domain_url, php_version FROM domains")
	if err != nil {
		return nil, err
	}
	hosted, perUser := map[string]bool{}, map[string]int{}
	for _, d := range domains {
		if len(d) < 3 {
			continue
		}
		if _, ok := homes[d[0]]; !ok {
			continue
		}
		name := strings.ToLower(d[1])
		hosted[name] = true
		t.Domains++
		perUser[d[0]]++
		t.DomainEndings[matchOr(usageEndingRe, name[strings.LastIndex(name, ".")+1:])]++
		t.PHPVersions[matchOr(usagePHPRe, d[2])]++
	}
	for id := range homes {
		t.DomainsPerUser[domainsGroup(perUser[id])]++
	}
	sites, err := usageRows("SELECT d.user_id, s.type, IFNULL(s.version, '') FROM sites s JOIN domains d ON d.domain_id = s.domain_id")
	if err != nil {
		return nil, err
	}
	for _, s := range sites {
		if len(s) < 3 {
			continue
		}
		if _, ok := homes[s[0]]; ok {
			t.Websites++
			kind := knownOr(usageSiteTypes, s[1], true)
			t.SiteTypes[kind]++
			if kind != "docker" && kind != "other" {
				t.AppVersions[kind+":"+matchOr(usageAppRe, s[2])]++
			}
		}
	}
	for _, home := range homes {
		if home == "" {
			continue
		}
		env, err := readUsageDay(filepath.Join(usageHome, filepath.Base(home), ".env"))
		if err != nil {
			continue
		}
		for _, m := range usageEnvLineRe.FindAllSubmatch(env, -1) {
			if string(m[1]) == "WEB_SERVER" {
				t.WebServers[knownOr(usageWebServers, string(m[2]), false)]++
			} else {
				t.Databases[knownOr(usageDatabases, string(m[2]), false)]++
			}
		}
		for _, m := range usageImageRe.FindAllSubmatch(env, -1) {
			t.Images[strings.ToLower(string(m[1]))+":"+matchOr(usageTagRe, string(m[2]))]++
		}
	}
	if raw, err := os.ReadFile(usageMailAccounts); err == nil {
		t.MailServer = true
		for sc := bufio.NewScanner(bytes.NewReader(raw)); sc.Scan(); {
			addr, _, _ := strings.Cut(sc.Text(), "|")
			if _, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(addr)), "@"); ok && hosted[domain] {
				t.Mailboxes++
			}
		}
	}
	return t, nil
}

func domainsGroup(n int) string {
	switch {
	case n <= 1:
		return []string{"0", "1"}[n]
	case n <= 5:
		return "2-5"
	case n <= 20:
		return "6-20"
	}
	return "21+"
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return n
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func usageOSName() string {
	return matchOr(usageOSRe, strings.TrimSpace(conf.Env(usageOSRelease, "ID")+" "+conf.Env(usageOSRelease, "VERSION_ID")))
}

// usageRAM is rounded to whole GB
func usageRAM() int {
	for _, l := range strings.Split(conf.Read(usageMeminfo), "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[0] == "MemTotal:" {
			return (atoi(f[1]) + 512*1024) / (1024 * 1024)
		}
	}
	return 0
}

// modulesPerUser puts users in groups by how many modules they opened that day
func modulesPerUser(users map[string]map[string]bool) map[string]int {
	perUser := map[string]int{}
	for _, ids := range users {
		for id := range ids {
			perUser[id]++
		}
	}
	out := map[string]int{}
	for _, n := range perUser {
		switch {
		case n <= 3:
			out["1-3"]++
		case n <= 10:
			out["4-10"]++
		default:
			out["11+"]++
		}
	}
	return out
}
