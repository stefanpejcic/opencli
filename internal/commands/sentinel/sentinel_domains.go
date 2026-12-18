// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_domains.go
// Description: Check system services, traffic and resource usage, and log/send custom notifications on request.
// Usage: opencli sentinel [--startup] [--report] [--action=<name> --title=<title> --message=<msg> [--severity=<level>] [--details=<json> [--merge-key=<key>]] [--no-send]]
// Author: Stefan Pejcic
// Created: 30.11.2026
// Last Modified: 30.11.2026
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

package sentinel

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"opencli/internal/db"
	"opencli/internal/ojson"
)

const (
	rblDomainsWorkers = 8
	// stays well under taskTimeout, lookups not reached by then are reported as left over
	rblDomainsBudget = 5 * time.Minute
	// a list that fails this many lookups is dropped for the rest of the run
	rblDomainsMaxFails = 10
)

// a domain blocklist, test is a name it always lists and reason says why an answer's last octet is a listing, "" when it isn't one
type rblDomainList struct {
	zone, label, test, prefix string
	reason                    func(last int) string
}

var rblDomainLists = []rblDomainList{
	{"dbl.spamhaus.org", "Spamhaus DBL", "dbltest.com", "127.0.1.", dblReason},
	{"multi.surbl.org", "SURBL", "surbl-org-permanent-test-point.com", "127.0.0.", surblReason},
	{"multi.uribl.com", "URIBL", "test.uribl.com", "127.0.0.", uriblReason},
}

var dblCodes = map[int]string{2: "spam", 4: "phishing", 5: "malware", 6: "botnet controller", 102: "hacked site used for spam", 103: "abused redirector", 104: "hacked site used for phishing", 105: "hacked site used for malware", 106: "hacked site used as botnet controller"}

// 127.0.1.255 is DBL's answer to a query it won't take, like an IP
func dblReason(last int) string {
	if s, ok := dblCodes[last]; ok {
		return s
	}
	if last >= 2 && last < 200 {
		return "listed"
	}
	return ""
}

// SURBL answers are bits, 127.0.0.1 means it refused the query and no real listing sets every bit
func surblReason(last int) string {
	if last == 1 || last == 255 {
		return ""
	}
	var why []string
	for _, b := range []struct {
		bit  int
		name string
	}{{8, "phishing"}, {16, "malware"}, {64, "spam"}, {128, "hacked site"}} {
		if last&b.bit != 0 {
			why = append(why, b.name)
		}
	}
	return strings.Join(why, ", ")
}

// only URIBL's black list counts, grey and red also hold new and unknown domains, 127.0.0.1 and 127.0.0.255 mean it refused the query
func uriblReason(last int) string {
	if last != 1 && last != 255 && last&2 != 0 {
		return "spam"
	}
	return ""
}

// rblDomainReason is why the list has the name, "" when answer isn't a listing
func rblDomainReason(l rblDomainList, answer string) string {
	if !strings.HasPrefix(answer, l.prefix) {
		return ""
	}
	last, err := strconv.Atoi(strings.TrimPrefix(answer, l.prefix))
	if err != nil {
		return ""
	}
	return l.reason(last)
}

var rblDomainRe = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`)

// first labels of two part suffixes like co.uk
var rblSuffixLabels = map[string]bool{"co": true, "com": true, "net": true, "org": true, "gov": true, "edu": true, "ac": true, "or": true, "ne": true}

// rblDomainNames is every name to look up with the hosted domains it covers, lists hold the registered domain so parents of a subdomain are checked too
func rblDomainNames(hosted []string) map[string][]string {
	out := map[string][]string{}
	for _, d := range hosted {
		d = strings.ToLower(strings.Trim(strings.TrimSpace(d), "."))
		if !rblDomainRe.MatchString(d) || net.ParseIP(d) != nil {
			continue
		}
		for _, n := range rblParents(d) {
			l := strings.Split(n, ".")
			if len(l) == 2 && len(l[1]) == 2 && rblSuffixLabels[l[0]] {
				continue
			}
			seen := false
			for _, have := range out[n] {
				seen = seen || have == d
			}
			if !seen {
				out[n] = append(out[n], d)
			}
		}
	}
	return out
}

// rblDomainHit is one listing as stored in the day's JSON and as a line for the alert
func rblDomainHit(l rblDomainList, name, answer, why string, covered []string, owner map[string]string) (*ojson.Object, string) {
	users, domains := []any{}, []any{}
	seen := map[string]bool{}
	for _, d := range covered {
		domains = append(domains, d)
		if u := owner[d]; u != "" && !seen[u] {
			seen[u] = true
			users = append(users, u)
		}
	}
	who := ""
	if len(users) == 1 {
		who = fmt.Sprintf(", user %v", users[0])
	} else if len(users) > 1 {
		who = fmt.Sprintf(", %d users", len(users))
	}
	covers := ""
	if len(covered) > 1 || (len(covered) == 1 && covered[0] != name) {
		covers = fmt.Sprintf(", covers %d hosted domain(s)", len(covered))
	}
	return ojson.New().Set("name", name).Set("list", l.label).Set("zone", l.zone).Set("answer", answer).Set("reason", why).Set("domains", domains).Set("users", users),
		fmt.Sprintf("- %s on %s: %s%s%s", name, l.label, why, who, covers)
}

// rblDomainRefused is true for an answer that says the list won't take the query, which tells nothing about the name
func rblDomainRefused(answer string) bool {
	return strings.HasPrefix(answer, "127.255.255.") || (strings.HasPrefix(answer, "127.") && (strings.HasSuffix(answer, ".1") || strings.HasSuffix(answer, ".255")))
}

// a list picked for this run, done counts the names it really answered for and fails the lookups it didn't
type rblDomainPicked struct {
	list        rblDomainList
	query       func(name string) (string, bool)
	done, fails atomic.Int32
}

// rblDomainLookups asks every list about every name within budget, name by name so no list is starved by a slow one, and returns the listings with how many lookups got no usable answer
func rblDomainLookups(lists []*rblDomainPicked, names []string, budget time.Duration) ([]rblDomainFound, int) {
	type job struct {
		p    *rblDomainPicked
		name string
	}
	jobs := make(chan job)
	var mu sync.Mutex
	var found []rblDomainFound
	deadline := time.Now().Add(budget)
	var wg sync.WaitGroup
	for i := 0; i < rblDomainsWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if !time.Now().Before(deadline) || j.p.fails.Load() >= rblDomainsMaxFails {
					continue
				}
				answer, ok := j.p.query(j.name + "." + j.p.list.zone)
				if !ok || rblDomainRefused(answer) {
					answer, ok = j.p.query(j.name + "." + j.p.list.zone)
				}
				if !ok || rblDomainRefused(answer) {
					j.p.fails.Add(1)
					continue
				}
				j.p.done.Add(1)
				if why := rblDomainReason(j.p.list, answer); why != "" {
					mu.Lock()
					found = append(found, rblDomainFound{j.p.list, j.name, answer, why})
					mu.Unlock()
				}
			}
		}()
	}
	for _, n := range names {
		for _, p := range lists {
			jobs <- job{p, n}
		}
	}
	close(jobs)
	wg.Wait()
	leftOver := 0
	for _, p := range lists {
		leftOver += len(names) - int(p.done.Load())
	}
	return found, leftOver
}

type rblDomainFound struct {
	list              rblDomainList
	name, answer, why string
}

// rblDropCovered sorts the listings and drops a subdomain when its parent is on the same list, lists answer for every name under a listed domain
func rblDropCovered(found []rblDomainFound) []rblDomainFound {
	sort.Slice(found, func(a, b int) bool {
		return found[a].name+" "+found[a].list.zone < found[b].name+" "+found[b].list.zone
	})
	var out []rblDomainFound
	for _, f := range found {
		covered := false
		for _, o := range found {
			covered = covered || (o.list.zone == f.list.zone && strings.HasSuffix(f.name, "."+o.name))
		}
		if !covered {
			out = append(out, f)
		}
	}
	return out
}

// once a day: is a hosted domain on a domain blocklist, a hacked site or mailbox that spams or phishes usually ends up there
func (r *run) checkDomainBlocklists() {
	title := "Hosted domains are on a blocklist"
	if optRBL == "no" {
		r.warn++
		r.printf("%s Domain blocklist checks are disabled.\n", cWarn)
		return
	}
	today := time.Now().Format("2006-01-02")
	if readTrim(lockFileForRBLDomains) == today {
		r.pass++
		r.printf("%s Domain blocklists already checked today.\n", cOK)
		return
	}
	owner := map[string]string{}
	var hosted []string
	for _, row := range db.Rows("SELECT d.domain_url, u.username FROM domains d JOIN users u ON u.id = d.user_id") {
		if len(row) >= 2 && row[0] != "" {
			d := strings.ToLower(row[0])
			owner[d] = row[1]
			hosted = append(hosted, d)
		}
	}
	names := rblDomainNames(hosted)
	if len(names) == 0 {
		r.pass++
		r.printf("%s No domains to check on the domain blocklists.\n", cOK)
		r.resolveNotification(title, false)
		return
	}
	os.MkdirAll(filepath.Dir(lockFileForRBLDomains), 0o755)
	os.MkdirAll(rblDomainsDataDir, 0o755)
	os.WriteFile(lockFileForRBLDomains, []byte(today+"\n"), 0o644)

	var lists []*rblDomainPicked
	var unchecked []string
	for _, l := range rblDomainLists {
		query, ok := rblPickQuery(l.test+"."+l.zone, func(a string) bool { return rblDomainReason(l, a) != "" }, rblZoneServers(l.zone), rblDirectQuery, rblSystemQuery)
		if !ok {
			unchecked = append(unchecked, l.label)
			continue
		}
		lists = append(lists, &rblDomainPicked{list: l, query: query})
	}

	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	found, leftOver := rblDomainLookups(lists, sorted, rblDomainsBudget)

	checked := []any{}
	var unfinished []string
	for _, p := range lists {
		switch {
		case p.fails.Load() >= rblDomainsMaxFails:
			unchecked = append(unchecked, p.list.label)
		case int(p.done.Load()) < len(sorted):
			unfinished = append(unfinished, p.list.label)
		default:
			checked = append(checked, p.list.label)
		}
	}
	listed := []any{}
	var lns []string
	for _, f := range rblDropCovered(found) {
		hit, line := rblDomainHit(f.list, f.name, f.answer, f.why, names[f.name], owner)
		listed = append(listed, hit)
		lns = append(lns, line)
	}
	uncheckedAny := []any{}
	for _, u := range append(append([]string{}, unchecked...), unfinished...) {
		uncheckedAny = append(uncheckedAny, u)
	}
	os.WriteFile(rblDomainsDataDir+"/"+today+".json", []byte(ojson.Pretty(ojson.New().Set("day", today).Set("domains", len(hosted)).Set("names", len(names)).Set("lists", checked).Set("unchecked", uncheckedAny).Set("left_over", leftOver).Set("listed", listed).Set("checked_at", time.Now().Format("2006-01-02 15:04:05")))+"\n"), 0o644)
	old, _ := filepath.Glob(rblDomainsDataDir + "/*.json")
	for _, f := range old {
		if st, err := os.Stat(f); err == nil && time.Since(st.ModTime()) >= 91*24*time.Hour {
			os.Remove(f)
		}
	}

	skipped := ""
	if len(unchecked) > 0 {
		skipped = fmt.Sprintf(" %s could not be checked, it refuses or doesn't answer queries from this server.", strings.Join(unchecked, ", "))
	}
	if len(unfinished) > 0 {
		skipped += fmt.Sprintf(" Not finished on %s, %d lookups failed or didn't fit in the time for the check.", strings.Join(unfinished, ", "), leftOver)
	}
	if len(listed) == 0 {
		// an alert is only cleared by a run that looked up every name on every list
		if skipped != "" {
			r.warn++
			r.printf("%s No listing found for %d hosted domains, but only %d of %d domain blocklists were checked in full.%s\n", cWarn, len(hosted), len(checked), len(rblDomainLists), skipped)
			return
		}
		r.resolveNotification(title, false)
		r.pass++
		r.printf("%s None of %d hosted domains is on any of %d domain blocklists.\n", cOK, len(hosted), len(checked))
		return
	}
	r.warn++
	r.printf("%s Hosted domains have %d listing(s) on domain blocklists.%s\n", cWarn, len(listed), skipped)
	more := ""
	if len(lns) > 20 {
		more = fmt.Sprintf("- and %d more, the full list is in %s/%s.json\n", len(lns)-20, rblDomainsDataDir, today)
		lns = lns[:20]
	}
	r.writeNotification("warning", "security", title, fmt.Sprintf("Domains hosted on this server are on a domain blocklist. Mail that mentions them may be rejected and security tools may warn visitors:\n%s\n%sUsually a hacked website or mailbox sent spam or hosts a phishing page. Scan the account for malware and clean it first, then ask for removal on the list's website (Spamhaus DBL: check.spamhaus.org, SURBL: surbl.org, URIBL: uribl.com).", strings.Join(lns, "\n"), more),
		ojson.Compact(ojson.New().Set("kind", "rbl_domains").Set("listed", listed).Set("names", len(names))))
}
