// ##############################################################################
// Script Name: internal/commands/backupscmd/kit.go
// Description: Moves the backups of an account between servers and brings lost accounts back.
// Usage: opencli backups-<kit|handoff|takeover|recover> --account=USERNAME [--json]
// Author: Stefan Pejcic
// Created: 01.01.2027
// Last Modified: 01.01.2027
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

package backupscmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	v2 "opencli/internal/backupsv2"
	"opencli/internal/cli"
	"opencli/internal/commands/useracct"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
)

var errAdminOnly = errors.New("only the administrator can do this")

func plain(name string) string {
	if strings.HasPrefix(name, "SUSPENDED_") && len(name) > 25 {
		return name[25:]
	}
	return name
}

// planOf is swapped in tests
var planOf = func(ctx string) string {
	return db.Value("SELECT p.name FROM plans p JOIN users u ON u.plan_id = p.id WHERE u.server = '" + db.Escape(ctx) + "' LIMIT 1")
}

func kitAccount(a account) v2.KitAccount {
	return v2.KitAccount{Username: plain(a.name), Context: a.ctx, Owner: a.owner, Plan: planOf(a.ctx)}
}

// kit shows keys, so a reseller never gets one
func kit(args []string) (any, error) {
	if _, limited := cli.Value(args, "--reseller="); limited {
		return nil, errAdminOnly
	}
	if cli.HasFlag(args, "--deleted") {
		return v2.DeletedKits(), nil
	}
	if !cli.HasFlag(args, "--all") {
		a, err := pick(args)
		if err != nil {
			return nil, err
		}
		return v2.MakeKit(kitAccount(a))
	}
	all, err := readAccounts()
	if err != nil {
		return nil, err
	}
	out := []v2.Kit{}
	for _, a := range all {
		if _, err := v2.LoadKey(a.ctx); errors.Is(err, os.ErrNotExist) {
			continue
		}
		k, err := v2.MakeKit(kitAccount(a))
		if err != nil {
			// the kits of the others are still needed
			fmt.Fprintf(os.Stderr, "%s: %v\n", a.name, err)
			continue
		}
		out = append(out, k)
	}
	return out, nil
}

func handoff(args []string) (any, error) {
	if _, limited := cli.Value(args, "--reseller="); limited {
		return nil, errAdminOnly
	}
	a, err := pick(args)
	if err != nil {
		return nil, err
	}
	defer conf.Lock("backups-v2-enroll/" + a.ctx)()
	if cli.HasFlag(args, "--undo") {
		was, err := v2.UndoHandoff(a.ctx)
		if err == nil && !was {
			return "The backups of " + a.name + " were not handed over, nothing was changed.", nil
		}
		return "The backups of " + a.name + " continue on this server.", err
	}
	return v2.Handoff(kitAccount(a), 2*time.Minute)
}

func stdinKit() (v2.Kit, error) {
	b, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	if err != nil {
		return v2.Kit{}, err
	}
	return v2.ReadKit(b)
}

func takeover(args []string) (any, error) {
	if _, limited := cli.Value(args, "--reseller="); limited {
		return nil, errAdminOnly
	}
	a, err := pick(args)
	if err != nil {
		return nil, err
	}
	k, err := stdinKit()
	if err != nil {
		return nil, err
	}
	if k.Key == nil {
		return "The account was never backed up on the other server, there is nothing to take over.", nil
	}
	defer stopOnSignal()()
	note, err := installKit(a, k)
	if err != nil {
		return nil, err
	}
	msg := "The backups of " + a.name + " continue here."
	if note != "" {
		msg += " " + note
	}
	c, err := readingFor(a)
	if err != nil {
		return nil, err
	}
	// the account is taken over even when the destination doesn't answer now
	j, err := v2.Open(a.ctx, "takeover", c, nil)
	if err == nil {
		n := 0
		n, err = j.Reindex()
		_, err = finish(j, fmt.Sprintf("Taken over, %d backups.", n), err)
	}
	if err != nil {
		return msg + " The list of older backups could not be read yet, run a reindex: " + err.Error(), nil
	}
	return msg, nil
}

func installKit(a account, k v2.Kit) (string, error) {
	defer conf.Lock("backups-v2-enroll/" + a.ctx)()
	note, _, err := k.Install(a.ctx)
	if err == nil {
		v2.DropOldState(a.ctx)
	}
	return note, err
}

var newNameRe = rx.New(`^[a-z0-9]{3,20}$`)

// these do the work on the server and are swapped in tests
var (
	systemUserExists = func(ctx string) bool {
		return conf.Exists("/home/"+ctx) || sh.C("getent", "passwd", ctx).Quiet().OK()
	}
	makeAccount = func(work, archive, as string) error {
		if err := useracct.PackAccount(work, archive); err != nil {
			return err
		}
		args := []string{"user-restore", "--file", archive, "--quiet"}
		if as != "" {
			args = append(args, "--new-username="+as)
		}
		out, err := sh.Opencli(args...).Combined()
		if err != nil {
			lines := strings.Split(strings.TrimSpace(out), "\n")
			return errors.New("the account could not be made: " + strings.TrimSpace(lines[len(lines)-1]))
		}
		return nil
	}
	isReseller = func(name string) bool {
		return sh.C("sqlite3", "/etc/openpanel/openadmin/users.db", "SELECT COUNT(*) FROM user WHERE username='"+strings.ReplaceAll(name, "'", "''")+"' AND role='reseller'").NoErr().Str() == "1"
	}
)

func recoverAccount(args []string) (any, error) {
	if _, limited := cli.Value(args, "--reseller="); limited {
		return nil, errAdminOnly
	}
	name, _ := cli.Value(args, "--account=")
	as, renamed := cli.Value(args, "--as=")
	if name == "" {
		return nil, errors.New("--account=USERNAME is missing")
	}
	k, err := stdinKit()
	if err != nil {
		return nil, err
	}
	if k.Account.Username != name && k.Account.Context != name {
		return nil, fmt.Errorf("the kit is for %s, not for %s", k.Account.Username, name)
	}
	if k.Key == nil {
		return nil, errors.New("the account was never backed up, there is nothing to make it from")
	}
	ctx, user := k.Account.Context, k.Account.Username
	if renamed {
		if !newNameRe.MatchString(as) {
			return nil, errors.New("the new name can have 3 to 20 lowercase letters and digits")
		}
		ctx, user = as, as
	}
	all, err := readAccounts()
	if err != nil {
		return nil, err
	}
	original := false
	for _, a := range all {
		if plain(a.name) == user || a.ctx == ctx || a.ctx == user || plain(a.name) == ctx {
			return nil, fmt.Errorf("account %s already exists, use backups-restore for it", user)
		}
		original = original || a.ctx == k.Account.Context
	}
	if systemUserExists(ctx) {
		return nil, fmt.Errorf("there is a system user or a home folder named %s on this server", ctx)
	}

	defer stopOnSignal()()
	_, undo, err := k.Install(ctx)
	if err != nil {
		return nil, err
	}
	// nothing may be backed up into it while it is half made
	on := v2.LoadEnrolled(ctx)
	v2.SaveEnrolled(ctx, v2.Enrolled{})
	c, _, err := v2.ForReading(ctx, k.Account.Owner)
	if err != nil {
		undo()
		return nil, err
	}
	j, err := v2.Open(ctx, "recover", c, echo(args))
	if err != nil {
		undo()
		return nil, err
	}
	made, warnings, err := rebuild(j, k, args, ctx, as)
	if err != nil {
		j.Say("ERROR: %v", err)
		j.Close("failed", err.Error())
		if !made {
			undo()
			return nil, fmt.Errorf("%w. Nothing was made", err)
		}
		return nil, fmt.Errorf("the account %s was made but not everything was restored: %w", user, err)
	}
	status, msg := "ok", "Account "+user+" was made again from the backups."
	if len(warnings) > 0 {
		status, msg = "warning", msg+" Check these: "+strings.Join(warnings, "; ")+"."
	}
	j.Close(status, msg)
	v2.DropOldState(ctx)
	if original {
		// two accounts can't write into the same backups, the copy gets its own from the first run
		if err := v2.Retire(v2.Kit{Account: v2.KitAccount{Context: ctx}}); err != nil {
			return nil, err
		}
		if err := v2.SaveEnrolled(ctx, v2.Enrolled{Enabled: on.Enabled, Paused: on.Paused, Since: time.Now()}); err != nil {
			return nil, err
		}
		return msg + " The original is still here, so the new account starts its own backups.", nil
	}
	on.Since = time.Now()
	if err := v2.SaveEnrolled(ctx, on); err != nil {
		return nil, err
	}
	v2.Unretire(k.Key.Folder)
	return msg, nil
}

// rebuild makes the account and fills it, made tells if it exists when something fails
func rebuild(j *v2.Job, k v2.Kit, args []string, ctx, as string) (made bool, warnings []string, err error) {
	if _, err := j.Reindex(); err != nil {
		return false, nil, err
	}
	var s v2.Snapshot
	if id, ok := cli.Value(args, "--snapshot="); ok {
		if s, err = v2.Find(ctx, id); err != nil {
			return false, nil, err
		}
	} else {
		for _, x := range v2.Snapshots(ctx) {
			if !x.Incomplete {
				s = x
				break
			}
		}
		if s.ID == "" {
			return false, nil, errors.New("there is no complete backup of this account, choose one with --snapshot")
		}
	}
	tmp, err := os.MkdirTemp(v2.StateDir, "recover-")
	if err != nil {
		return false, nil, err
	}
	defer os.RemoveAll(tmp)
	work := tmp + "/account"
	if err := os.Mkdir(work, 0o700); err != nil {
		return false, nil, err
	}
	j.Say("Making the account from backup %.8s of %s", s.ID, s.Time.Format("2006-01-02 15:04"))
	if err := j.Extract(s, work); err != nil {
		return false, nil, err
	}
	if err := makeAccount(work, tmp+"/account.tar.gz", as); err != nil {
		all, _ := readAccounts()
		for _, a := range all {
			made = made || a.ctx == ctx
		}
		return made, nil, err
	}
	if k.Account.Owner != "" && !isReseller(k.Account.Owner) {
		if db.Exec("UPDATE users SET owner = NULL WHERE server = '"+db.Escape(ctx)+"'") == nil {
			warnings = append(warnings, "reseller "+k.Account.Owner+" is not on this server, the account belongs to the administrator")
		}
	}
	step := func(what string, err error) error {
		if errors.Is(err, v2.ErrCancelled) {
			return err
		}
		if err != nil {
			j.Say("ERROR: %s: %v", what, err)
			warnings = append(warnings, what+": "+err.Error())
		}
		return nil
	}
	mail := j.MailFolders(s)
	// DNS, crons, web server settings and the rest came with the account, with this server's address
	for _, x := range []struct {
		what string
		run  func() error
	}{
		{"files", func() error { _, err := j.Restore(s, "files", nil, false); return err }},
		{"database users", func() error { return j.RestoreUsers(s) }},
		{"databases", func() error { _, err := j.Restore(s, "database", nil, false); return err }},
		{"mail", func() error { _, err := j.Restore(s, "mailbox", nil, false); return err }},
	} {
		if err := step(x.what, x.run()); err != nil {
			return true, warnings, err
		}
	}
	useracct.RemapOwners(work, ctx, append(mail, tenantfs.Volume(ctx, "html_data"))...)
	sh.Opencli("user-quota", "--update", ctx).Quiet().Run()
	return true, warnings, nil
}
