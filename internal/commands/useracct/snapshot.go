// ##############################################################################
// Script Name: internal/commands/useracct/snapshot.go
// Description: The account itself for Backups v2, in the same form user-backup writes it and user-restore reads it.
// Usage: imported by command packages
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

package useracct

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"opencli/internal/backupsv2"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/tenantfs"
	"opencli/internal/text"
)

func init() { backupsv2.AccountData = CollectAccount }

// CollectAccount writes the plan, domains, mail accounts, FTP accounts and home settings of an account into dir, without websites, databases and mail
func CollectAccount(ctx, dir string) error {
	row := text.FirstLine(backupQ("SELECT u.id, u.username, p.id, p.name, p.feature_set FROM users u JOIN plans p ON p.id = u.plan_id WHERE u.server = '" + db.Escape(ctx) + "';"))
	f := strings.SplitN(row, "\t", 5)
	if len(f) < 5 || !text.IsInt(f[0]) {
		return errors.New("the account or its plan could not be read from the database")
	}
	id := accountIDs{userID: f[0], ctx: ctx, planID: f[2], planName: f[3], featureSet: f[4], uid: sysUID(ctx), gid: sysGID(ctx)}
	if id.uid == "" {
		return errors.New("the account has no system user")
	}
	id.domainIDs = backupQ("SELECT domain_id FROM domains WHERE user_id = " + id.userID + ";")
	b := &backupJob{username: f[1], quiet: true, logFile: os.DevNull}
	b.collect(dir, id, false)
	if !nonEmptyFile(dir+"/db/user.sql") || !nonEmptyFile(dir+"/db/plan.sql") || !nonEmptyFile(dir+"/manifest.env") {
		return errors.New("the account could not be read from the database")
	}
	return collectHome(ctx, dir)
}

// collectHome copies the settings in the home folder and makes the volumes an account starts with, empty
func collectHome(ctx, dir string) error {
	home, err := tenantfs.OpenDir("/home/"+ctx, "/home/"+ctx)
	if err != nil {
		return err
	}
	defer home.Close()
	if err := os.Mkdir(dir+"/homedir", 0o755); err != nil {
		return err
	}
	if err := copyOpen(home, ".", dir+"/homedir", "--exclude=./docker-data", "--exclude=./sockets/*/*", "--exclude=./.cache", "--exclude=./mail", "--exclude=./resource_usage.txt", "--exclude=./core.*"); err != nil {
		return err
	}
	for _, v := range []string{"html_data", "webserver_data", "mail_data"} {
		for _, p := range []string{"docker-data", "docker-data/volumes", "docker-data/volumes/" + ctx + "_" + v, "docker-data/volumes/" + ctx + "_" + v + "/_data"} {
			st, err := home.Lstat(p)
			if err != nil || !st.IsDir() {
				break
			}
			s, to := st.Sys().(*syscall.Stat_t), dir+"/homedir/"+p
			if err := os.Mkdir(to, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			os.Chown(to, int(s.Uid), int(s.Gid))
			os.Chmod(to, st.Mode()&(os.ModePerm|os.ModeSetgid))
		}
	}
	// domains-add makes no web server files for a domain that is being restored
	vhosts := "docker-data/volumes/" + ctx + "_webserver_data/_data"
	if !conf.IsDir(dir + "/homedir/" + vhosts) {
		return nil
	}
	return copyOpen(home, vhosts, dir+"/homedir/"+vhosts)
}

// copyOpen copies a folder through its handle, tar doesn't follow links below it
func copyOpen(root *os.Root, from, to string, exclude ...string) error {
	h, err := root.Open(from)
	if err != nil {
		return err
	}
	defer h.Close()
	in := exec.Command("tar", append(append([]string{"-C", "/proc/self/fd/3", "--numeric-owner", "--acls", "--xattrs"}, exclude...), "-cf", "-", ".")...)
	in.ExtraFiles = []*os.File{h}
	out := exec.Command("tar", "-C", to, "--numeric-owner", "--acls", "--xattrs", "-xf", "-")
	// 1 is a file that changed while it was read
	if a, b := pipe2(in, out); a > 1 || b != 0 {
		return errors.New("the home settings could not be copied")
	}
	return nil
}

// RemapOwners gives restored files to the account's ids on this server, work is what CollectAccount wrote
func RemapOwners(work, ctx string, paths ...string) {
	r := &restoreJob{context: ctx, quiet: true, logFile: os.DevNull, work: work, man: map[string]string{}}
	r.parseManifest()
	rng := func(line string) string {
		f := strings.SplitN(line, ":", 3)
		if len(f) < 3 {
			return ""
		}
		return f[1] + ":" + f[2]
	}
	here := func(file string) string {
		for _, l := range conf.Lines(file) {
			if strings.HasPrefix(l, ctx+":") {
				return rng(l)
			}
		}
		return ""
	}
	r.srcSubUID, r.dstSubUID = rng(text.FirstLine(conf.Read(work+"/system/subuid.user"))), here("/etc/subuid")
	r.srcSubGID, r.dstSubGID = rng(text.FirstLine(conf.Read(work+"/system/subgid.user"))), here("/etc/subgid")
	if r.man["SOURCE_UID"] == sysUID(ctx) && r.man["SOURCE_GID"] == sysGID(ctx) && r.srcSubUID == r.dstSubUID && r.srcSubGID == r.dstSubGID {
		return
	}
	for _, p := range paths {
		r.remapIDs(p)
	}
}

// PackAccount turns what CollectAccount wrote into an archive user-restore takes
func PackAccount(work, archive string) error {
	c := exec.Command("tar", "-C", work, "--numeric-owner", "--acls", "--xattrs", "-czf", archive, ".")
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("could not pack the account: %s", strings.TrimSpace(string(out)))
	}
	return nil
}
