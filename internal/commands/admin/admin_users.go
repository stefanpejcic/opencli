// ##############################################################################
// Script Name: internal/commands/admin/admin_users.go
// Description: Manage OpenAdmin service and Administrators.
// Usage: opencli admin <command> [options]
// Author: Stefan Pejcic
// Created: 01.11.2023
// Last Modified: 20.11.2026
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

package admin

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"opencli/internal/cli"
	"opencli/internal/cluster"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/notify"
	"opencli/internal/ojson"
	"opencli/internal/pubip"
	"opencli/internal/reseller"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/text"
)

var ipv4Re = rx.New(`^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$`)

func hash(password string) string {
	b := make([]byte, 8)
	rand.Read(b)
	return sh.C("openssl", "passwd", "-6", "-salt", hex.EncodeToString(b), "-stdin").Stdin(password + "\n").Str()
}

var nameRe = rx.New(`^[a-zA-Z0-9_]{5,30}$`)
var passRe = rx.New(`^[^[:space:]]{6,30}$`)

// only letters and numbers allowed, added this check in 0.2.8
func validateName(input, field string) {
	// https://github.com/stefanpejcic/OpenPanel/issues/442
	if strings.HasPrefix(input, "$$") {
		fmt.Println("ERROR: " + field + " cannot start with '$$' as it may cause unintended behavior.")
		fmt.Println("       docs: https://openpanel.com/docs/articles/accounts/forbidden-usernames/#openadmin")
		cli.Exit(1)
	}
	if !nameRe.MatchString(input) {
		fmt.Println("ERROR: " + field + " is invalid. It must contain only letters and numbers, and be between 5 and 30 characters.")
		fmt.Println("       docs: https://openpanel.com/docs/articles/accounts/forbidden-usernames/#openadmin")
		cli.Exit(1)
	}
}

// same rule as OpenAdmin, so a password set from the UI or API also works here
func validatePassword(input string) {
	if strings.HasPrefix(input, "$$") {
		fmt.Println("ERROR: Password cannot start with '$$' as it may cause unintended behavior.")
		fmt.Println("       docs: https://openpanel.com/docs/opencli/admin/#create-new-admin")
		cli.Exit(1)
	}
	if !passRe.MatchString(input) {
		fmt.Println("ERROR: Password is invalid. It must be between 6 and 30 characters and can't contain spaces.")
		fmt.Println("       docs: https://openpanel.com/docs/opencli/admin/#create-new-admin")
		cli.Exit(1)
	}
}

func communityExit(msg string) {
	fmt.Println(red + "Error" + reset + ": " + msg)
	fmt.Println(enterpriseLink)
	cli.Exit(1)
}

func newUser(username, password, flag, planArg string) bool {
	plan := ""
	if p, ok := strings.CutPrefix(planArg, "--plan="); ok {
		plan = p
	}
	if username == "" || password == "" {
		fmt.Println("ERROR: Invalid 'opencli admin new' command - please provide username and password.")
		usage()
	}
	if flag == "--reseller" {
		if licenseKey() == "" {
			communityExit("The OpenPanel Community Edition does not support Reseller users. To create multiple Administrator and Reseller accounts, please upgrade to the Enterprise Edition.")
		}
		if plan != "" && reseller.PlanFile(plan) == "" {
			fmt.Fprintln(os.Stderr, red+"Error"+reset+": Reseller plan '"+plan+"' not found.")
			cli.Exit(1)
		}
	}
	validateName(username, "Username")
	validatePassword(password)

	pwHash := hash(password)
	// check total user count and license
	if licenseKey() == "" && text.Atoi(sq("SELECT COUNT(*) FROM user;")) >= 1 {
		communityExit("The OpenPanel Community Edition supports only a single Admin user. To enable multiple Administrator and Reseller accounts, please upgrade to the Enterprise Edition.")
	}
	if text.Atoi(sq("SELECT COUNT(*) FROM user WHERE username='"+esc(username)+"';")) > 0 {
		fmt.Println(red + "Error" + reset + ": Username '" + username + "' already exists.")
		cli.Exit(1)
	}
	role := "user"
	switch flag {
	case "--reseller":
		role = "reseller"
	case "--super":
		// cluster_<name> accounts are made by a multi-server master to log its admins in, they don't count
		if text.Atoi(sq(`SELECT COUNT(*) FROM user WHERE role = 'admin' AND username NOT LIKE 'cluster\_%' ESCAPE '\';`)) != 0 {
			fmt.Println("Super Admin user already exists. Cannot create another super admin.")
			cli.Exit(1)
		}
		role = "admin"
	}
	insert := "INSERT INTO user (username, password_hash, role) VALUES ('" + esc(username) + "', '" + esc(pwHash) + "', '" + role + "');"
	create := "CREATE TABLE IF NOT EXISTS user (id INTEGER PRIMARY KEY, username TEXT UNIQUE NOT NULL, password_hash TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'user', is_active BOOLEAN DEFAULT 1 NOT NULL, totp_secret TEXT, totp_enabled BOOLEAN DEFAULT 0 NOT NULL);"
	if out, err := sh.C("sqlite3", dbFile, create, insert).Combined(); err != nil {
		fmt.Println("User not created: " + out)
		return false
	}
	switch flag {
	case "--reseller":
		os.Remove(reseller.Dir + "/" + username + ".json")
		reseller.LimitsFile(username)
		fmt.Printf("Reseller user '%s' created.\n", username)
		if plan != "" {
			updateReseller([]string{username, "--plan=" + plan})
		}
		sentinel("reseller_create", "Reseller created", "Reseller administrator account '"+username+"' has been created.")
	case "--super":
		fmt.Printf("Super Administrator '%s' created.\n", username)
	default:
		fmt.Printf("Admin User '%s' created.\n", username)
		sentinel("admin_create", "Administrator created", "Administrator account '"+username+"' has been created.")
	}
	return true
}

func toNum(v any) (json.Number, bool) {
	s := strings.TrimSpace(ojson.Text(v))
	if _, err := strconv.ParseFloat(s, 64); err != nil || s == "" {
		return "", false
	}
	return json.Number(ojson.Compact(json.Number(s))), true
}

func numArr(v any) []any {
	arr, _ := v.([]any)
	out := []any{}
	for _, it := range arr {
		if n, ok := toNum(it); ok {
			out = append(out, n)
		}
	}
	return out
}

// sorted, without duplicates
func uniqueNums(items []any) []any {
	sort.SliceStable(items, func(i, j int) bool {
		a, _ := strconv.ParseFloat(ojson.Text(items[i]), 64)
		b, _ := strconv.ParseFloat(ojson.Text(items[j]), 64)
		return a < b
	})
	out := []any{}
	for i, it := range items {
		if i > 0 {
			a, _ := strconv.ParseFloat(ojson.Text(it), 64)
			b, _ := strconv.ParseFloat(ojson.Text(items[i-1]), 64)
			if a == b {
				continue
			}
		}
		out = append(out, it)
	}
	return out
}

// 0 when the plan file has no such key
func planVal(o *ojson.Object, k string) string {
	v, _ := o.Get(k)
	if v == nil || v == false {
		return "0"
	}
	return ojson.Text(v)
}

// settingFlag splits --ns1=value and the like
func settingFlag(arg string) (reseller.Setting, string, bool) {
	k, v, ok := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
	if ok && strings.HasPrefix(arg, "--") {
		for _, s := range reseller.Settings {
			if s.Key == k {
				return s, v, true
			}
		}
	}
	return reseller.Setting{}, "", false
}

// a var for tests
var digA = func(host string) string {
	return sh.C("dig", "+short", "+time=3", "+tries=1", "@8.8.8.8", host, "A").NoErr().Str()
}

// nsElsewhere returns the nameservers that don't resolve to any of ips, with what they resolve to
func nsElsewhere(hosts, ips []string) (bad [][2]string) {
	for _, h := range hosts {
		got := strings.Fields(digA(h))
		if !slices.ContainsFunc(got, func(ip string) bool { return slices.Contains(ips, ip) }) {
			bad = append(bad, [2]string{h, strings.Join(got, " ")})
		}
	}
	return bad
}

// syncOwned writes settingsOf's branding, nameservers and theme into every account owned by owner
func syncOwned(owner, settingsOf string) {
	db.Require()
	syncContexts(db.Cmd("SELECT server FROM users WHERE owner='"+db.Escape(owner)+"';", "-N", "-B").NoErr().Str(), settingsOf)
}

func syncContexts(ctxs, settingsOf string) {
	for _, c := range strings.Split(ctxs, "\n") {
		if env := "/home/" + c + "/.env"; c != "" && isFile(env) && !reseller.SyncEnv(env, settingsOf) {
			fmt.Fprintln(os.Stderr, "Warning: could not save the reseller's settings in "+env)
		}
	}
}

// syncAccount is for after an owner was changed outside of opencli
func syncAccount(arg string) bool {
	if name, ok := strings.CutPrefix(arg, "--reseller="); ok && name != "" {
		syncOwned(name, name)
		return true
	}
	if arg == "" {
		fmt.Println("Usage: opencli admin sync-account <username | --reseller=<name>>")
		return false
	}
	db.Require()
	if !reseller.SyncAccount(arg) {
		fmt.Printf("Error: could not save the settings of the owner of '%s'.\n", arg)
		return false
	}
	return true
}

// accountNameservers prints the ones the account's reseller set, nothing when it's the server's
func accountNameservers(username string) {
	db.Require()
	owner := db.Cmd("SELECT IFNULL(owner,'') FROM users WHERE username='"+db.Escape(username)+"' LIMIT 1;", "-N", "-B").NoErr().Str()
	for _, n := range reseller.Nameservers(owner) {
		fmt.Println(n)
	}
}

func updateReseller(args []string) bool {
	username, allowed, maxAcc, maxDisk, plan := "", "", "", "", ""
	set := map[string]string{}
	nsSet := false
	for _, a := range args {
		if s, v, ok := settingFlag(a); ok {
			v, err := s.Normalize(v)
			if err != nil {
				fmt.Fprintln(os.Stderr, "Error: "+err.Error())
				return false
			}
			set[s.Key] = v
			nsSet = nsSet || strings.HasPrefix(s.Key, "ns")
			continue
		}
		switch {
		case strings.HasPrefix(a, "--plan="):
			plan = a[strings.Index(a, "=")+1:]
		case strings.HasPrefix(a, "--allowed_plans="):
			allowed = a[strings.Index(a, "=")+1:]
		case strings.HasPrefix(a, "--max_accounts="):
			maxAcc = a[strings.Index(a, "=")+1:]
		case strings.HasPrefix(a, "--max_disk_blocks="):
			maxDisk = a[strings.Index(a, "=")+1:]
		default:
			if username == "" {
				username = a
			}
		}
	}
	if username == "" || !strings.Contains(sq("SELECT 1 FROM user WHERE username='"+esc(username)+"' AND role='reseller';"), "1") {
		fmt.Fprintf(os.Stderr, "Error: Reseller '%s' does not exist.\n", username)
		return false
	}
	file := reseller.LimitsFile(username)
	unlock := conf.Lock(file)
	defer unlock()

	own := ""
	if allowed != "" {
		allowed = reseller.PlansJSON(allowed)
		av, _ := ojson.Parse(allowed)
		al, _ := av.([]any)
		ov, _ := ojson.Parse(reseller.OwnPlans(file))
		kept := []any{}
		ownArr, _ := ov.([]any)
		// plans the admin removed by hand stop being the reseller's own
		for _, p := range ownArr {
			for _, x := range al {
				if ojson.Compact(x) == ojson.Compact(p) {
					kept = append(kept, p)
					break
				}
			}
		}
		own = ojson.Compact(kept)
	}
	if plan != "" {
		planFile := reseller.PlanFile(plan)
		if planFile == "" {
			fmt.Fprintf(os.Stderr, "Error: Reseller plan '%s' not found.\n", plan)
			return false
		}
		po, _ := reseller.Load(planFile)
		if po == nil {
			po = ojson.New()
		}
		// explicit flags win over the plan's values
		if maxAcc == "" {
			maxAcc = planVal(po, "max_accounts")
		}
		if maxDisk == "" {
			maxDisk = planVal(po, "max_disk_blocks")
		}
		// keep the plans the reseller created, the plan file only lists the admin's ones
		if allowed == "" {
			own = reseller.OwnPlans(file)
			ov, _ := ojson.Parse(own)
			ownArr, _ := ov.([]any)
			pa, _ := po.Get("allowed_plans")
			allowed = ojson.Compact(uniqueNums(append(numArr(pa), ownArr...)))
		}
		// refuse a downgrade below what the reseller already uses
		db.Require()
		cur := db.Cmd("SELECT COUNT(*) FROM users WHERE owner='"+db.Escape(username)+"';", "-N", "-B").NoErr().Str()
		disk := "0"
		if ro, err := reseller.Load(file); err == nil {
			if v, ok := ro.Get("current_disk_blocks"); ok && v != nil && v != false {
				if n, ok := toNum(v); ok {
					disk = string(n)
				}
			}
		}
		if text.IsInt(maxAcc) && text.Atoi(maxAcc) > 0 && text.Atoi(cur) > text.Atoi(maxAcc) {
			fmt.Fprintf(os.Stderr, "Error: Reseller '%s' has %s accounts, plan '%s' allows only %s. Remove accounts first.\n", username, cur, plan, maxAcc)
			return false
		}
		diskInt := disk
		if i := strings.LastIndex(diskInt, "."); i >= 0 {
			diskInt = diskInt[:i]
		}
		if text.IsInt(maxDisk) && text.Atoi(maxDisk) > 0 && text.Atoi(diskInt) > text.Atoi(maxDisk) {
			fmt.Fprintf(os.Stderr, "Error: Reseller '%s' uses %s disk blocks, plan '%s' allows only %s. Free up disk space first.\n", username, disk, plan, maxDisk)
			return false
		}
	}

	// only touch fields whose flag was actually passed, so e.g. --logo_url alone doesn't wipe the rest
	fail := func() {
		os.Remove(file + ".tmp")
		fmt.Printf("Error: failed to update reseller '%s' (invalid value?).\n", username)
		cli.Exit(1)
	}
	o, err := reseller.Load(file)
	if err != nil {
		fail()
	}
	setJSON := func(k, raw string) {
		v, err := ojson.Parse(raw)
		if err != nil {
			if k == "max_accounts" || k == "max_disk_blocks" {
				fmt.Fprint(os.Stderr, "jq: invalid JSON text passed to --argjson\nUse jq --help for help with command-line options,\nor see the jq manpage, or online docs  at https://jqlang.org\n")
			}
			fail()
		}
		o.Set(k, v)
	}
	if maxAcc != "" {
		setJSON("max_accounts", maxAcc)
	}
	if maxDisk != "" {
		setJSON("max_disk_blocks", maxDisk)
	}
	if allowed != "" {
		setJSON("allowed_plans", allowed)
	}
	if own != "" {
		setJSON("own_plans", own)
	}
	if plan != "" {
		o.Set("reseller_plan", plan)
	}
	for k, v := range set {
		o.Set(k, v)
	}
	// a zone needs two, and one alone would mix with the server's
	if nsSet && (o.Str("ns1") == "" || o.Str("ns2") == "") && o.Str("ns1")+o.Str("ns2")+o.Str("ns3")+o.Str("ns4") != "" {
		fmt.Fprintln(os.Stderr, "Error: Set both ns1 and ns2, or leave all nameservers empty to use the server's.")
		return false
	}
	os.WriteFile(file+".tmp", []byte(ojson.Pretty(o)+"\n"), 0o644)
	os.Rename(file+".tmp", file)
	unlock()
	fmt.Printf("Reseller %s updated successfully.\n", username)
	if len(set) > 0 {
		syncOwned(username, username)
	}
	if hosts := reseller.Nameservers(username); nsSet && len(hosts) > 0 {
		for _, b := range nsElsewhere(hosts, append(strings.Fields(sh.Str("hostname", "-I")), pubip.Get())) {
			if b[1] == "" {
				fmt.Printf("Warning: nameserver %s doesn't resolve yet, add its A record and glue record at the domain registrar.\n", b[0])
			} else {
				fmt.Printf("Warning: nameserver %s resolves to %s, not to this server.\n", b[0], b[1])
			}
		}
	}
	return true
}

// featuresDir has a folder with the feature sets of each reseller
const featuresDir = "/etc/openpanel/openpanel/features/"

func rename(oldName, newName string) bool {
	eo, en := esc(oldName), esc(newName)
	exists := text.Atoi(sq("SELECT COUNT(*) FROM user WHERE username='" + eo + "';"))
	role := sq("SELECT role FROM user WHERE username='" + eo + "';")
	taken := text.Atoi(sq("SELECT COUNT(*) FROM user WHERE username='" + en + "';"))
	if exists <= 0 {
		fmt.Println(red + "Error" + reset + ": User '" + oldName + "' not found.")
		return false
	}
	if taken > 0 {
		fmt.Println(red + "Error" + reset + ": Username '" + newName + "' already taken.")
		return false
	}
	sq("UPDATE user SET username='" + en + "' WHERE username='" + eo + "';")
	fmt.Printf("User '%s' renamed to '%s'.\n", oldName, newName)
	if re, err := regexp.Compile(`\b` + oldName + `\b`); err == nil {
		if b, err := os.ReadFile(loginLog); err == nil {
			writeKeep(loginLog, re.ReplaceAllLiteralString(string(b), newName))
		}
	}
	act := "/var/log/openpanel/admin/activity/"
	if isFile(act + oldName + ".log") {
		os.Rename(act+oldName+".log", act+newName+".log")
	}
	if role == "reseller" {
		os.Rename("/etc/openpanel/features/"+oldName, "/etc/openpanel/features/"+newName)
		os.Rename(featuresDir+oldName, featuresDir+newName)
		os.Rename(reseller.Dir+"/"+oldName+".json", reseller.Dir+"/"+newName+".json")
		os.Rename(reseller.NotifySettings(oldName), reseller.NotifySettings(newName))
		os.Rename(notify.ResellerLog(oldName), notify.ResellerLog(newName))
		os.Rename(notify.ResellerLimits(oldName), notify.ResellerLimits(newName))
		os.Remove(notify.ResellerLog(oldName) + ".lock")
		db.Require()
		db.Cmd("UPDATE users SET owner='" + db.Escape(newName) + "' WHERE owner='" + db.Escape(oldName) + "';").Quiet().Run()
		sentinel("reseller_rename", "Reseller renamed", "Reseller account '"+oldName+"' has been renamed to '"+newName+"'.")
	} else {
		sentinel("admin_rename", "Administrator renamed", "Administrator account '"+oldName+"' has been renamed to '"+newName+"'.")
	}
	return true
}

func writeKeep(path, content string) {
	conf.SedFile(path, func([]string) []string { return strings.Split(strings.TrimSuffix(content, "\n"), "\n") })
}

func updatePassword(username, password string) bool {
	e := esc(username)
	exists := text.Atoi(sq("SELECT COUNT(*) FROM user WHERE username='" + e + "';"))
	pwHash := hash(password)
	if exists <= 0 {
		fmt.Println(red + "Error" + reset + ": User '" + username + "' not found.")
		return false
	}
	sq("UPDATE user SET password_hash='" + esc(pwHash) + "' WHERE username='" + e + "';")
	sentinel("admin_password", "Administrator password changed", "Administrator account '"+username+"' has password changed.")
	bar := strings.Repeat("=", 63)
	fmt.Printf("Password for user '%s' changed.\n\n%s\n", username, bar)
	status()
	fmt.Printf("\n- username: %s\n- password: %s\n\n%s\n", username, password, bar)
	return true
}

func manageUser(action, username string) bool {
	e := esc(username)
	if !strings.Contains(sq("SELECT 1 FROM user WHERE username='"+e+"';"), "1") {
		fmt.Println(red + "Error" + reset + ": User '" + username + "' does not exist.")
		return false
	}
	active, label, sa, title := "1", "unsuspended", "admin_unsuspend", "Administrator unsuspended"
	if action == "suspend" {
		if strings.Contains(sq("SELECT 1 FROM user WHERE username='"+e+"' AND role='admin';"), "1") {
			fmt.Println(red + "Error" + reset + ": Cannot suspend user '" + username + "' with 'admin' role.")
			return false
		}
		active, label, sa, title = "0", "suspended", "admin_suspend", "Administrator suspended"
	}
	sq("UPDATE user SET is_active='" + active + "' WHERE username='" + e + "';")
	fmt.Printf("User '%s' %s successfully.\n", username, label)
	sentinel(sa, title, "Administrator account '"+username+"' has been "+label+".")
	if !strings.Contains(sq("SELECT 1 FROM user WHERE username='"+e+"' AND role='reseller';"), "1") {
		return true
	}
	if action == "suspend" {
		suspendOwned(username)
	} else {
		unsuspendOwned(username)
	}
	return true
}

func setList(file, key string, vals []string, dropEmpty bool) {
	arr := []any{}
	for _, v := range vals {
		arr = append(arr, v)
	}
	reseller.Update(file, func(o *ojson.Object) {
		if dropEmpty && len(arr) == 0 {
			o.Delete(key)
		} else {
			o.Set(key, arr)
		}
	})
}

func listOf(file, key string) []string {
	o, err := reseller.Load(file)
	if err != nil {
		return nil
	}
	v, _ := o.Get(key)
	arr, _ := v.([]any)
	var out []string
	for _, it := range arr {
		out = append(out, ojson.Text(it))
	}
	return out
}

// suspends the reseller's active accounts and remembers them, so unsuspend doesn't wake ones the reseller suspended themselves
func suspendOwned(username string) {
	db.Require()
	users, err := db.Cmd(`SELECT username FROM users WHERE owner='`+db.Escape(username)+`' AND username NOT LIKE 'SUSPENDED\_%';`, "-N", "-B").Out()
	if err != nil {
		return
	}
	var done []string
	for _, u := range strings.Split(users, "\n") {
		if u == "" {
			continue
		}
		if sh.Opencli("user-suspend", u, "-y").Quiet().OK() {
			done = append(done, u)
		} else {
			fmt.Printf("Warning: could not suspend account '%s'.\n", u)
		}
	}
	file := reseller.LimitsFile(username)
	merged := append(listOf(file, "suspended_with_reseller"), done...)
	sort.Strings(merged)
	var uniq []string
	for i, s := range merged {
		if i == 0 || s != merged[i-1] {
			uniq = append(uniq, s)
		}
	}
	setList(file, "suspended_with_reseller", uniq, false)
	fmt.Printf("Suspended %d account(s) owned by '%s'.\n", len(done), username)
}

func unsuspendOwned(username string) {
	file := reseller.LimitsFile(username)
	var failed []string
	for _, u := range listOf(file, "suspended_with_reseller") {
		if u == "" {
			continue
		}
		if !sh.Opencli("user-unsuspend", u).Quiet().OK() {
			failed = append(failed, u)
		}
	}
	// failed ones stay listed so the next unsuspend retries them
	setList(file, "suspended_with_reseller", failed, true)
	if len(failed) > 0 {
		fmt.Println("Warning: could not unsuspend these accounts: " + strings.Join(failed, " "))
	}
}

var suspendedRe = rx.New(`^SUSPENDED_[0-9]{14}_`)

// owned accounts would keep running with an owner that no longer exists, so they move to admin or get deleted with --with-users
func handleOwned(username, withUsers string) bool {
	db.Require()
	owner := db.Escape(username)
	users, err := db.Cmd("SELECT username FROM users WHERE owner='"+owner+"';", "-N", "-B").Out()
	if err != nil {
		fmt.Println(red + "Error" + reset + ": Could not list the accounts owned by '" + username + "'.")
		return false
	}
	if users == "" {
		return true
	}
	if withUsers != "--with-users" {
		ctxs := db.Cmd("SELECT server FROM users WHERE owner='"+owner+"';", "-N", "-B").NoErr().Str()
		if db.Cmd("UPDATE users SET owner=NULL WHERE owner='"+owner+"';").Run() != nil {
			fmt.Println(red + "Error" + reset + ": Could not move the accounts owned by '" + username + "' to admin.")
			return false
		}
		syncContexts(ctxs, "")
		fmt.Println("Accounts owned by '" + username + "' now belong to admin: " + strings.ReplaceAll(users+"\n", "\n", " "))
		return true
	}
	var failed []string
	for _, u := range strings.Split(users, "\n") {
		if u == "" {
			continue
		}
		// user-delete takes the original name, also for suspended accounts
		u = suspendedRe.ReplaceAllString(u, "")
		if !sh.Opencli("user-delete", u, "-y").Quiet().OK() {
			failed = append(failed, u)
		}
	}
	if len(failed) > 0 {
		fmt.Println(red + "Error" + reset + ": Could not delete these accounts owned by '" + username + "': " + strings.Join(failed, " ") + ". The reseller was not deleted.")
		return false
	}
	fmt.Println("Deleted all accounts owned by '" + username + "'.")
	return true
}

func deleteUser(username, withUsers string) bool {
	e := esc(username)
	exists := text.Atoi(sq("SELECT COUNT(*) FROM user WHERE username='" + e + "';"))
	isAdmin := text.Atoi(sq("SELECT COUNT(*) FROM user WHERE username='" + e + "' AND role='admin';"))
	if exists <= 0 {
		fmt.Println(red + "Error" + reset + ": User '" + username + "' does not exist.")
		return false
	}
	if isAdmin > 0 {
		fmt.Println(red + "Error" + reset + ": Cannot delete user '" + username + "' with 'admin' role.")
		return false
	}
	if !handleOwned(username, withUsers) {
		return false
	}
	os.Remove(reseller.Dir + "/" + username + ".json")
	os.Remove(reseller.NotifySettings(username))
	os.Remove(notify.ResellerLog(username))
	os.Remove(notify.ResellerLog(username) + ".lock")
	os.Remove(notify.ResellerLimits(username))
	// todo: also delete plans assigned only to this user
	if nameRe.MatchString(username) {
		os.RemoveAll("/etc/openpanel/features/" + username)
		os.RemoveAll(featuresDir + username)
	}
	// sqlite gives this id to the next admin, who must not get these passkeys or settings
	sq("DELETE FROM webauthn_credential WHERE user_id IN (SELECT id FROM user WHERE username='" + e + "');")
	sq("DELETE FROM user_pref WHERE user_id IN (SELECT id FROM user WHERE username='" + e + "');")
	sq("DELETE FROM user WHERE username='" + e + "';")
	os.Remove("/var/log/openpanel/admin/activity/" + username + ".log")
	// a master also drops the account its sso made for this admin on every slave
	if cluster.Slaves() != "" {
		var errb strings.Builder
		if sh.C(cluster.Bin(), "cluster-exec", "forget-admin", username).NoOut().Stderr(&errb).Timeout(time.Minute).Run() != nil {
			fmt.Println("Warning: could not remove cluster_" + username + " from these servers:\n" + strings.TrimRight(errb.String(), "\n"))
		}
	}
	fmt.Printf("User '%s' deleted successfully.\n", username)
	sentinel("admin_delete", "Administrator deleted", "Administrator account '"+username+"' has been deleted.")
	return true
}
