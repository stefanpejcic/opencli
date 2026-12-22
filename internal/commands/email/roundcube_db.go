// ##############################################################################
// Script Name: internal/commands/email/roundcube_db.go
// Description: Keeps the database of Roundcube on the host, outside of its container.
// Usage: opencli email-server install, opencli email-webmail client
// Author: Stefan Pejcic
// Created: 22.12.2026
// Last Modified: 22.12.2026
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
	"fmt"
	"os"
	"path/filepath"

	"opencli/internal/conf"
	"opencli/internal/sh"
	wm "opencli/internal/webmail"
)

const roundcubeUID = 33 // www-data in the roundcube image

// roundcubeDBDir makes the folder, closed for everyone but root since roundcube keeps the database file writable for others
func roundcubeDBDir() (string, error) {
	dir := mailDir + "/docker-data/roundcube"
	if err := os.MkdirAll(dir+"/db", 0o755); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	return dir + "/db", os.Chown(dir+"/db", roundcubeUID, roundcubeUID)
}

// keepRoundcubeDB mounts the database from the host, and first copies the one an existing container has, which has to be stopped
func keepRoundcubeDB() error {
	dir, err := roundcubeDBDir()
	if err != nil {
		return err
	}
	if !wm.HasRoundcubeDB(srvCompose) && sh.OK("podman", "container", "exists", "openadmin_roundcube") {
		// an earlier copy isn't overwritten
		if conf.IsFile(dir + "/sqlite.db") {
			return fmt.Errorf("%s already has a database, but %s doesn't use it", dir, srvCompose)
		}
		if err := sh.C("podman", "cp", "openadmin_roundcube:/var/roundcube/db/.", dir+"/").Quiet().Run(); err != nil {
			return fmt.Errorf("could not copy the Roundcube database out of its container: %w", err)
		}
		filepath.WalkDir(dir, func(p string, _ os.DirEntry, err error) error {
			if err == nil {
				os.Lchown(p, roundcubeUID, roundcubeUID)
			}
			return nil
		})
	}
	wm.AddRoundcubeDB(srvCompose)
	return nil
}
