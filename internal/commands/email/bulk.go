// ##############################################################################
// Script Name: internal/commands/email/bulk.go
// Description: One change for many mailboxes at once.
// Usage: opencli email-bulk (internal, reads JSON on stdin)
// Author: Stefan Pejcic
// Created: 29.12.2026
// Last Modified: 29.12.2026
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

package email

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"opencli/internal/cli"
	"opencli/internal/podman"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:   "email-bulk",
		Desc:   "One change for many mailboxes, JSON on stdin and stdout.",
		Usage:  `echo '{"action":"quota","value":"2G","emails":["a@example.com"]}' | opencli email-bulk`,
		Hidden: true,
		Run:    emailBulk,
	})
}

type bulkRequest struct {
	Action string   `json:"action"`
	Value  string   `json:"value"`
	Emails []string `json:"emails"`
}

type bulkResult struct {
	Email string `json:"email"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// what setup gets before the address, a password goes over stdin so it's in no process list
var bulkSetup = map[string][]string{
	"password":         {"email", "update"},
	"quota":            {"quota", "set"},
	"quota_del":        {"quota", "del"},
	"restrict_send":    {"email", "restrict", "add", "send"},
	"restrict_receive": {"email", "restrict", "add", "receive"},
	"allow_send":       {"email", "restrict", "del", "send"},
	"allow_receive":    {"email", "restrict", "del", "receive"},
	"delete":           {"email", "del", "-n"},
	"delete_data":      {"email", "del", "-y"},
}

var bulkQuotaRe = rx.New(`^([0-9]+[BkMGT]|0)$`)

// first line of stdin is the value, then one address per line, answers with exit code, address and the last line setup printed
const bulkScript = `IFS= read -r value
kind=$1; shift
case $kind in quota | quota_del)
  source /usr/local/lib/dms/helpers/index.sh >/dev/null 2>&1
  source /etc/dms-settings >/dev/null 2>&1
  set +e +u
  if [ "${ACCOUNT_PROVISIONER:-FILE}" = FILE ] && declare -F _create_lock _db_has_entry_with_key _manage_dovecot_quota_update _manage_dovecot_quota_delete >/dev/null; then
    _create_lock >/dev/null 2>&1
    while IFS= read -r a; do
      rc=0 out=
      if ! _db_has_entry_with_key "$a" /tmp/docker-mailserver/postfix-accounts.cf; then rc=1 out="'$a' does not exist"
      elif [ $kind = quota ]; then out=$(_manage_dovecot_quota_update "$a" "$value" 2>&1) || rc=1
      else out=$(_manage_dovecot_quota_delete "$a" 2>&1) || rc=1; fi
      printf '%s\t%s\t%s\n' "$rc" "$a" "$(printf '%s' "$out" | tail -n 1 | tr -d '\t\r')"
    done
    exit 0
  fi ;;
esac
while IFS= read -r a; do
  case $kind in
    password) out=$(printf '%s\n%s\n' "$value" "$value" | setup "$@" "$a" 2>&1); rc=$? ;;
    quota) out=$(setup "$@" "$a" "$value" 2>&1 </dev/null); rc=$? ;;
    *) out=$(setup "$@" "$a" 2>&1 </dev/null); rc=$? ;;
  esac
  printf '%s\t%s\t%s\n' "$rc" "$a" "$(printf '%s' "$out" | grep -v 'Aborting$' | tail -n 1 | tr -d '\t\r')"
done`

var ansiRe = rx.New(`\x1b\[[0-9;]*m`)

// time, level and script name the mailserver puts in front of an error
var bulkLogRe = rx.New(`^[0-9-]+ [0-9:+]+ +[A-Z]+ +[a-z-]+: +`)

// bulkExec is a var for tests
var bulkExec = func(script, stdin string, args ...string) (string, error) {
	return sh.C("podman", append([]string{"exec", "-i", container, "bash", "-c", script, "bash"}, args...)...).
		Stdin(stdin).NoErr().Timeout(30 * time.Minute).Raw()
}

func bulkAnswers(out string) map[string]bulkResult {
	got := map[string]bulkResult{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.SplitN(l, "\t", 3)
		if len(f) < 3 {
			continue
		}
		r := bulkResult{Email: f[1], OK: f[0] == "0"}
		if !r.OK {
			if r.Error = strings.TrimSpace(bulkLogRe.ReplaceAllString(ansiRe.ReplaceAllString(f[2], ""), "")); r.Error == "" {
				r.Error = "The mailserver refused the change."
			}
		}
		got[f[1]] = r
	}
	return got
}

func bulkRun(req bulkRequest) ([]bulkResult, bool) {
	setupArgs, known := bulkSetup[req.Action]
	if !known || req.Action == "password" && (req.Value == "" || strings.ContainsAny(req.Value, "\r\n")) ||
		req.Action == "quota" && !bulkQuotaRe.MatchString(req.Value) {
		return nil, false
	}
	results := make([]bulkResult, len(req.Emails))
	var send []string
	for i, e := range req.Emails {
		e = strings.ToLower(strings.TrimSpace(e))
		results[i].Email = e
		if !suEmailRe.MatchString(e) || strings.HasPrefix(e, "-") || suBadAddress(append(slices.Clone(setupArgs), e)) != "" {
			results[i].Error = "Not a valid email address."
		} else if !slices.Contains(send, e) {
			send = append(send, e)
		}
	}
	if len(send) == 0 {
		return results, true
	}
	value := ""
	if req.Action == "password" || req.Action == "quota" {
		value = req.Value
	}
	out, err := bulkExec(bulkScript, value+"\n"+strings.Join(send, "\n")+"\n", append([]string{req.Action}, setupArgs...)...)
	got := bulkAnswers(out)
	for i := range results {
		if results[i].Error != "" {
			continue
		}
		if r, ok := got[results[i].Email]; ok {
			results[i] = r
		} else if err != nil {
			results[i].Error = "The mailserver stopped before this one was done."
		} else {
			results[i].Error = "The mailserver gave no answer."
		}
	}
	return results, true
}

// emailBulk exits 3 without changing anything when the one by one way has to be used
func emailBulk([]string) int {
	emailGate()
	var req bulkRequest
	if json.NewDecoder(os.Stdin).Decode(&req) != nil || !podman.CanExec(container) {
		return 3
	}
	results, ok := bulkRun(req)
	if !ok {
		return 3
	}
	var done []string
	for _, r := range results {
		if r.OK && !slices.Contains(done, r.Email) {
			done = append(done, r.Email)
		}
	}
	if len(done) > 0 {
		bulkAfter(req.Action, done)
	}
	json.NewEncoder(os.Stdout).Encode(results)
	return 0
}

// bulkAfter is what email-setup does after each change, once for all of them
func bulkAfter(action string, emails []string) {
	switch action {
	case "restrict_send", "restrict_receive", "allow_send", "allow_receive":
		if action == "restrict_send" {
			suEnforceSendList()
		}
		sh.C("podman", "exec", container, "postfix", "reload").Quiet().Run()
		return
	}
	domains, owners := map[string]*suState{}, map[string]*suState{}
	var uids []string
	for _, e := range emails {
		d := e[strings.LastIndex(e, "@")+1:]
		if domains[d] == nil {
			domains[d] = &suState{}
			domains[d].lookup(e)
			if o := domains[d].owner; o != "" && owners[o] == nil {
				owners[o] = domains[d]
			}
		}
		if uid := domains[d].opUID; action == "password" && suDigitsRe.MatchString(uid) {
			suSetUID(e, uid)
			uids = append(uids, e+"="+uid)
		}
	}
	if action == "password" {
		if len(uids) > 0 {
			sh.Opencli(append([]string{"email-setup-bg", "uids"}, uids...)...).Quiet().Background()
		}
		return
	}
	if all, err := sh.Opencli("email-setup", "email", "list").NoErr().Out(); err == nil {
		for _, s := range owners {
			s.saveEmailsFile(all)
		}
	}
	if strings.HasPrefix(action, "delete") {
		sh.Opencli("email-default_sync").NoOut().Run()
	}
}

// suWaitOwners checks email=uid pairs a few at a time, updating a password drops the uid for a moment
func suWaitOwners(pairs []string) {
	slots := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, p := range pairs {
		email, uid, _ := strings.Cut(p, "=")
		if _, err := strconv.Atoi(uid); err != nil || !suEmailRe.MatchString(email) {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			suWaitOwner(email, uid)
		})
	}
	wg.Wait()
}
