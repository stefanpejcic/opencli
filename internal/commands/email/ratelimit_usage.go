package email

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/ojson"
	"opencli/internal/sh"
)

type rlCounter struct {
	user        string
	limit, used int
	until       int64
	domains     []string
}

var (
	rlRateRuleRe = regexp.MustCompile(`^id=limit_(.+)_rate ; \w+=~\.\+@([^ $]+)\$? ;`)
	rlRateActRe  = regexp.MustCompile(`rate\(op_account/([0-9]+)/`)
	rlDumpRe     = regexp.MustCompile(`%op_account=(\S+)\s+-> %limit_\S+_rate\+([0-9]+)_3600\s+-> \$(count|until)\s+-> '([0-9]+)`)
)

// rlCounters lists every limit in the rules, accounts share one counter per limit so domains with a custom limit get their own entry
func rlCounters(rules, dump string, now int64) []*rlCounter {
	type key struct {
		user  string
		limit int
	}
	byKey := map[key]*rlCounter{}
	var out []*rlCounter
	user, domain := "", ""
	for _, l := range strings.Split(rules, "\n") {
		if strings.HasPrefix(l, "id=") {
			user, domain = "", ""
			if m := rlRateRuleRe.FindStringSubmatch(l); m != nil {
				user, domain = m[1], m[2]
			}
			continue
		}
		m := rlRateActRe.FindStringSubmatch(l)
		if user == "" || m == nil {
			continue
		}
		limit, _ := strconv.Atoi(m[1])
		k := key{user, limit}
		if byKey[k] == nil {
			byKey[k] = &rlCounter{user: user, limit: limit}
			out = append(out, byKey[k])
		}
		byKey[k].domains = append(byKey[k].domains, domain)
	}
	for _, m := range rlDumpRe.FindAllStringSubmatch(dump, -1) {
		limit, _ := strconv.Atoi(m[2])
		c := byKey[key{m[1], limit}]
		if c == nil {
			continue
		}
		n, _ := strconv.ParseInt(m[4], 10, 64)
		if m[3] == "count" {
			c.used = int(n)
		} else {
			c.until = n
		}
	}
	for _, c := range out {
		sort.Strings(c.domains)
		// postfwd drops an expired counter only when the next email comes in
		if c.until <= now {
			c.used, c.until = 0, 0
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].user < out[j].user })
	return out
}

func rlUsageReport(user string, asJSON bool) int {
	dump, err := sh.C("podman", "exec", "postfwd", "/usr/sbin/postfwd1", "--dumpcache", "--server_socket=tcp:127.0.0.1:10040").Timeout(15 * time.Second).Out()
	if err != nil || strings.TrimSpace(dump) == "" {
		cli.Fail("ERROR: Could not read the counters, the postfwd container is not running. Check with: opencli email-server postfwd")
	}
	rows := []any{}
	for _, c := range rlCounters(conf.Read(rlOutput), dump, time.Now().Unix()) {
		if user != "" && c.user != user {
			continue
		}
		if asJSON {
			rows = append(rows, ojson.New().Set("username", c.user).Set("limit", c.limit).Set("used", c.used).Set("resets_at", c.until).Set("domains", c.domains))
			continue
		}
		reset := ""
		if c.until > 0 {
			reset = ", resets at " + time.Unix(c.until, 0).Format("15:04")
		}
		fmt.Printf("%s: %d of %d emails this hour%s (%s)\n", c.user, c.used, c.limit, reset, strings.Join(c.domains, ", "))
		rows = append(rows, nil)
	}
	if asJSON {
		fmt.Println(ojson.Compact(rows))
	} else if len(rows) == 0 {
		fmt.Println("No hourly email limits set.")
	}
	return 0
}
